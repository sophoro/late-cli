// Package projectmem implements project-level memory: durable curated notes
// and an append-only learning log stored under <projectRoot>/.late/, plus a
// small state sidecar.
//
// It deliberately writes ONLY inside that directory — never config.json,
// never the user's data dir — and it touches nothing at package import time:
// every write is the result of an explicit call by a caller that asked for it.
//
// Durability follows the two patterns this repo already relies on:
//
//   - Full-file rewrites (NOTES.md, state.json) go through the atomic
//     temp-file → Chmod → Sync → Close → os.Rename → dir-fsync sequence of
//     internal/session's SaveSessionMeta, so a crash leaves either the old
//     file or the new one, never a half-written one.
//   - learnings.jsonl is append-only JSONL: one whole record per single Write
//     call on an O_APPEND descriptor (the crash-atomic shape of
//     internal/compaction's Store.persistLocked), fsynced here because this is
//     the multi-writer surface — any number of concurrent subagents append to
//     the same file, and the record that just described a finished child must
//     survive the parent's death. Torn tails are repaired read-side:
//     TailLearnings skips anything it cannot parse.
package projectmem

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"late/internal/git"
)

// dirName is the project-local directory every file of this package lives in.
// It matches the existing project-local convention (pathutil's
// LateProjectMCPConfigPath, LateProjectSkillsDir, LateProjectPluginsDir).
const dirName = ".late"

// defaultTailBytes bounds the read window of TailLearnings when the caller
// does not choose one. It is a window, not a cap on the file: the file may
// grow without limit and only this many trailing bytes are ever read.
const defaultTailBytes = 256 << 10

// notesTempPattern / stateTempPattern are the os.CreateTemp patterns of the
// two atomic rewrites. Both are "prefix-*.tmp" so a crashed write leaves a
// recognisable name, and both live in the same directory as the target so the
// rename stays on one filesystem.
const (
	notesTempPattern = "notes-*.md.tmp"
	stateTempPattern = "state-*.json.tmp"
)

// lineBreaks collapses every line break to a single space. json.Marshal
// already escapes U+0000–U+001F, so a marshalled record can never emit a raw
// newline (verified against encoding/json's string escaper, which maps
// '\n' → \n and '\r' → \r and every other control rune to \u00xx); oneLine is
// still applied so the guarantee is explicit at the write site rather than
// inherited from the encoder, and so the human-readable text stays one line
// when it is read back and rendered.
var lineBreaks = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ")

// Learning is one entry of learnings.jsonl: a single line an agent (the main
// one or a subagent) recorded for its successors. Source is "main" or a child
// session ID, which is what makes a learning attributable across a batch.
type Learning struct {
	TS     string `json:"ts"`
	Source string `json:"source"`
	Text   string `json:"text"`
}

// StateSchemaVersion is the current schema version written into state.json.
const StateSchemaVersion = 1

// State is the sidecar that lets a later run know what the previous one did
// without re-reading the whole journal: which session wrote last, how far the
// crash journal had advanced, and how much memory was injected.
type State struct {
	SchemaVersion     int       `json:"schema_version"`
	ProjectRoot       string    `json:"project_root"`
	LastSessionID     string    `json:"last_session_id"`
	LastJournalSeq    int64     `json:"last_journal_seq"`
	InjectedLearnings int       `json:"injected_learnings"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// Root returns the project root for cwd: the git repository root when cwd is
// inside one (git.RepoRoot, the same identity rule -continue-project uses),
// otherwise the cleaned cwd. It never fails and never returns the empty
// string — project identity must not be able to abort a run, and every path
// helper below trusts its argument.
func Root(cwd string) string {
	if root, ok := git.RepoRoot(cwd); ok && root != "" {
		return filepath.Clean(root)
	}
	// Clean("") is ".", so even a nonsensical cwd yields a usable path.
	return filepath.Clean(cwd)
}

// Enabled reports whether project memory is on for this run, given the raw
// value of LATE_PROJECT_MEMORY. Unset means ON: the feature is a default,
// not an opt-in, and the flag (-project-memory) is what a user reaches for
// to turn it off. Only an explicit negative turns it off, so a stray
// LATE_PROJECT_MEMORY=1 or a stray space cannot silently disable it.
func Enabled(rawValue string) bool {
	switch strings.ToLower(strings.TrimSpace(rawValue)) {
	case "off", "false", "0", "no", "none", "disabled":
		return false
	default:
		return true
	}
}

// Dir returns the project memory directory (<root>/.late). It does not create
// anything.
func Dir(root string) string {
	return filepath.Join(root, dirName)
}

// NotesPath returns <root>/.late/NOTES.md, the curated memory file.
func NotesPath(root string) string {
	return filepath.Join(Dir(root), "NOTES.md")
}

// LearningsPath returns <root>/.late/learnings.jsonl, the append-only log.
func LearningsPath(root string) string {
	return filepath.Join(Dir(root), "learnings.jsonl")
}

// StatePath returns <root>/.late/state.json.
func StatePath(root string) string {
	return filepath.Join(Dir(root), "state.json")
}

// HandoffPath returns <root>/.late/HANDOFF.md, the human-facing handoff note.
// Nothing reads it into a prompt yet; it exists so the convention has a path.
func HandoffPath(root string) string {
	return filepath.Join(Dir(root), "HANDOFF.md")
}

// LoadNotes reads NOTES.md, reading at most budget bytes (budget <= 0 means
// NotesBudget — an unlimited read is not offered). The file is opened and
// wrapped in io.LimitReader rather than read with os.ReadFile: a NOTES.md that
// grew without bound must not be able to blow up a prompt. A missing file is
// not an error — it is an empty memory — and yields ("", nil).
func LoadNotes(root string, budget int) (string, error) {
	if budget <= 0 {
		budget = NotesBudget
	}
	f, err := os.Open(NotesPath(root))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("failed to open project notes: %w", err)
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, int64(budget)))
	if err != nil {
		return "", fmt.Errorf("failed to read project notes: %w", err)
	}
	return string(data), nil
}

// SaveNotes rewrites NOTES.md in full (it is a curated document, not a log).
// The directory is created with 0700 and the file lands at 0600 through the
// atomic write path.
func SaveNotes(root, text string) error {
	return writeAtomic(Dir(root), NotesPath(root), notesTempPattern, []byte(text))
}

// AppendLearning appends one learning to learnings.jsonl.
//
// Crash/multi-writer contract (the reason this is not a read-modify-write):
// exactly ONE Write call carries the whole marshalled line, on an O_APPEND
// descriptor, followed by Sync(). Concurrent writers — several subagents of
// one batch finishing at once — therefore interleave whole records, never
// halves of two records; a crash leaves either a complete last line or a torn
// trailing one that TailLearnings skips. The fsync is why a finished
// subagent's learning survives a kill of the parent process.
func AppendLearning(root, source, text string) error {
	entry := Learning{
		TS:     time.Now().UTC().Format(time.RFC3339Nano),
		Source: oneLine(source),
		// Truncate first, then flatten: oneLine only ever shortens or keeps
		// the length, so the budget holds either way round, and truncation
		// stays on a rune boundary.
		Text: oneLine(truncateUTF8(text, LearningBudget)),
	}

	line, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("failed to marshal learning: %w", err)
	}
	line = append(line, '\n')

	dir := Dir(root)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("failed to create project memory directory: %w", err)
	}

	path := LearningsPath(root)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("failed to open %s: %w", path, err)
	}
	if _, err := f.Write(line); err != nil {
		_ = f.Close()
		return fmt.Errorf("failed to append to %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("failed to sync %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("failed to close %s: %w", path, err)
	}
	return nil
}

// TailLearnings returns at most maxEntries learnings in oldest→newest order,
// reading only the trailing maxBytes of the file (maxEntries <= 0 means
// MaxLearnings, maxBytes <= 0 means the package default window).
//
// It must never read the whole file: learnings.jsonl is append-only and is
// never compacted, so the only bounded way to read it is from the end. The
// window almost certainly starts in the middle of a line, so everything up to
// and including the first newline inside the window is dropped — that leading
// fragment belongs to an earlier record that is, by definition, older than the
// entries asked for. Each remaining line is unmarshalled independently and an
// unparseable one (a torn tail from a crash, or a hand-edited line) is skipped
// rather than failing the read.
func TailLearnings(root string, maxEntries, maxBytes int) ([]Learning, error) {
	if maxEntries <= 0 {
		maxEntries = MaxLearnings
	}
	if maxBytes <= 0 {
		maxBytes = defaultTailBytes
	}

	f, err := os.Open(LearningsPath(root))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to open project learnings: %w", err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("failed to stat project learnings: %w", err)
	}

	// Window: the last maxBytes of the file, or the whole file when smaller.
	start := int64(0)
	if size := info.Size(); size > int64(maxBytes) {
		start = size - int64(maxBytes)
		if _, err := f.Seek(start, io.SeekStart); err != nil {
			return nil, fmt.Errorf("failed to seek project learnings: %w", err)
		}
	}

	data, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)))
	if err != nil {
		return nil, fmt.Errorf("failed to read project learnings: %w", err)
	}

	if start > 0 {
		// Drop the partial leading line: it belongs to an older record.
		idx := bytes.IndexByte(data, '\n')
		if idx < 0 {
			// The whole window is one unterminated fragment: no complete
			// record is readable inside maxBytes.
			return nil, nil
		}
		data = data[idx+1:]
	}

	var out []Learning
	for _, raw := range bytes.Split(data, []byte("\n")) {
		raw = bytes.TrimSpace(raw)
		if len(raw) == 0 {
			continue
		}
		var entry Learning
		if err := json.Unmarshal(raw, &entry); err != nil {
			continue // torn tail or hand-edited line
		}
		out = append(out, entry)
	}
	if len(out) > maxEntries {
		out = out[len(out)-maxEntries:]
	}
	return out, nil
}

// LoadState reads state.json. A missing file is an empty history and a corrupt
// file is worthless but not fatal: both yield the zero State with a nil error,
// because the sidecar is an optimisation and must never be able to stop a run.
func LoadState(root string) (State, error) {
	data, err := os.ReadFile(StatePath(root))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return State{}, nil
		}
		return State{}, fmt.Errorf("failed to read project state: %w", err)
	}
	var st State
	if err := json.Unmarshal(data, &st); err != nil {
		return State{}, nil
	}
	return st, nil
}

// SaveState writes state.json atomically, creating <root>/.late if needed.
func SaveState(root string, st State) error {
	if st.SchemaVersion == 0 {
		st.SchemaVersion = StateSchemaVersion
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal project state: %w", err)
	}
	return writeAtomic(Dir(root), StatePath(root), stateTempPattern, data)
}

// writeAtomic writes data to path by creating a temp file in dir (so the
// rename cannot cross filesystems), then Write → Chmod 0600 → Sync → Close →
// os.Rename → syncDir. The deferred os.Remove reclaims the temp file on every
// failure path, so a failed write leaves no residue next to the real file.
//
// This is internal/session's SaveSessionMeta sequence copied verbatim in
// shape; see syncDir for why the helper is duplicated rather than shared.
func writeAtomic(dir, path, tempPattern string, data []byte) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("failed to create project memory directory: %w", err)
	}

	tmpFile, err := os.CreateTemp(dir, tempPattern)
	if err != nil {
		return fmt.Errorf("failed to create temp file: %w", err)
	}
	defer os.Remove(tmpFile.Name())

	if _, err := tmpFile.Write(data); err != nil {
		tmpFile.Close()
		return fmt.Errorf("failed to write to temp file: %w", err)
	}
	if err := tmpFile.Chmod(0o600); err != nil {
		tmpFile.Close()
		return fmt.Errorf("failed to chmod temp file: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		tmpFile.Close()
		return fmt.Errorf("failed to sync temp file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("failed to close temp file: %w", err)
	}

	if err := os.Rename(tmpFile.Name(), path); err != nil {
		return fmt.Errorf("failed to rename temp file: %w", err)
	}
	syncDir(dir)

	return nil
}

// syncDir fsyncs a directory so that the rename above is durable: renaming a
// file updates the directory entry, and without the fsync the rename itself
// can be lost on power loss.
//
// Deliberate 8-line duplication: the identical helper is unexported in
// internal/session (persistence.go:20, used by models.go's SaveSessionMeta).
// Exporting it there to share eight lines would widen package session's API
// for no functional gain, so it is copied instead. If a third package ever
// needs it, move it to internal/common rather than copying again.
func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

// oneLine replaces every CR/LF with a space so a record stays one physical
// line by construction (see lineBreaks for the encoder-level guarantee this
// makes explicit at the write site).
func oneLine(s string) string {
	if !strings.ContainsAny(s, "\r\n") {
		return s
	}
	return lineBreaks.Replace(s)
}

// truncateUTF8 truncates s to at most maxBytes BYTES without ever splitting a
// multi-byte rune, appending "..." when it truncates. Semantics are copied
// from internal/session's unexported truncateUTF8 (ttystyle.go:30), with one
// difference that matters here: that helper caps a rune count for terminal
// display, while a learnings record is capped on disk, so this caps bytes —
// and reserves room for the ellipsis so the result still fits the budget.
func truncateUTF8(s string, maxBytes int) string {
	const ellipsis = "..."
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	limit := maxBytes - len(ellipsis)
	if limit < 0 {
		limit = 0
	}
	cut := 0
	for i, r := range s {
		w := utf8.RuneLen(r)
		if w < 0 {
			break // invalid UTF-8: stop before the replacement rune
		}
		if i+w > limit {
			break
		}
		cut = i + w
	}
	return s[:cut] + ellipsis
}
