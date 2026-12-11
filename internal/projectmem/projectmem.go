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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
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
//
// The four trailing fields are optional facets — context that makes a fact
// findable later — and every one of them is omitempty, which is what keeps
// this record compatible in both directions: a line written before they
// existed still parses (they come back empty) and a line written without them
// stays byte-for-byte as compact as it was. They never carry authority of
// their own; Text remains the fact, the facets are only addresses.
type Learning struct {
	TS     string `json:"ts"`
	Source string `json:"source"`
	Text   string `json:"text"`
	// Key names a LOGICAL SLOT rather than a record. Appending a second
	// record with the same Key supersedes the earlier one AT READ TIME, so
	// the log stays append-only — nothing is rewritten and the older fact
	// remains in place as the audit trail — while the VIEW stays mutable.
	// That is how "this constraint changed" gets recorded without ever
	// running a compaction pass over learnings.jsonl. Note that the actual
	// supersede COLLAPSING (newest record per Key wins, older ones shadowed)
	// belongs to the retrieval layer, not to this package: nothing here
	// removes or rewrites a superseded line. An empty Key means a plain
	// append-only fact, which is the shape every pre-existing record has.
	Key string `json:"key,omitempty"`
	// Kind is the fact's role, drawn from the vocabulary below; anything
	// unrecognised is stored as "" (see ValidKind), so a hallucinated kind
	// costs a facet and never costs a write.
	Kind string `json:"kind,omitempty"`
	// Paths lists the repo-relative files this fact is about, which is the
	// handle a focus set (dirty files, the plan file, the prompt's terms)
	// matches against. Normalised to slash form and never absolute — see
	// NormalizePaths.
	Paths []string `json:"paths,omitempty"`
	// Tags are free-form lowercase labels for the facets Paths cannot
	// express: a subsystem, a tool, a phase of the work.
	Tags []string `json:"tags,omitempty"`
}

// Fact is what a caller records: the text plus the context that makes it
// findable later. All the context fields are optional; a Fact with only Text
// is exactly what AppendLearning has always written.
type Fact struct {
	Text  string
	Key   string
	Kind  string
	Paths []string
	Tags  []string
}

// The kind vocabulary. A kind is a hint about how a fact should be used, not a
// type: "constraint" is something a later run must obey, "gotcha" is something
// that already cost time, "decision" is a choice not to revisit,
// "verification" is how correctness was demonstrated.
const (
	KindConstraint   = "constraint"
	KindGotcha       = "gotcha"
	KindDecision     = "decision"
	KindVerification = "verification"
	KindOther        = "other"
)

// ValidKind lowercases s and returns it when it is one of the kinds above, and
// "" otherwise. Unrecognised values are discarded rather than rejected: a
// caller — especially an agent — that invents a kind must not have its fact
// refused over a bad label, and a stored junk kind would only pollute every
// later filter. Dropping it loses a facet, which is the correct price.
func ValidKind(s string) string {
	switch k := strings.ToLower(strings.TrimSpace(s)); k {
	case KindConstraint, KindGotcha, KindDecision, KindVerification, KindOther:
		return k
	default:
		return ""
	}
}

// Facet budgets. A record is already capped at LearningBudget = 1000 B of
// text, and a line's JSON envelope costs roughly 40 B more ({"ts":"…","source":
// "…","text":"…"} plus escaping), so the facets must not be able to dominate
// the line they annotate: Key ≤ 64 B (≈6%), Paths ≤ 8 × 200 B and Tags ≤ 16 ×
// 40 B of content worst case, which keeps a maximally-faceted record inside
// ~2.8 KiB on disk while a normal one — text plus a key and a path or two —
// stays within a whisker of the 1 KiB it cost before these fields existed.
// The caps are deliberately far below LearningBudget: facets are addresses, and
// an address longer than the fact it points at is a bug in the caller.
const (
	// KeyBudget caps a normalised key in bytes.
	KeyBudget = 64
	// PathBudget caps one path entry in bytes.
	PathBudget = 200
	// MaxPaths caps how many paths one record may carry.
	MaxPaths = 8
	// MaxTags caps how many tags one record may carry.
	MaxTags = 16
)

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
// It is AppendFact with no facets and is kept as the surface its existing
// callers (internal/tool/project_memory.go, cmd/late/project.go) use, so its
// signature and its durability are unchanged: a fact with only text is exactly
// what this function has always written. Callers that know a key, a kind, a
// path or a tag should use AppendFact and record what they already know.
//
// Crash/multi-writer contract (the reason this is not a read-modify-write):
// exactly ONE Write call carries the whole marshalled line, on an O_APPEND
// descriptor, followed by Sync(). Concurrent writers — several subagents of
// one batch finishing at once — therefore interleave whole records, never
// halves of two records; a crash leaves either a complete last line or a torn
// trailing one that TailLearnings skips. The fsync is why a finished
// subagent's learning survives a kill of the parent process.
func AppendLearning(root, source, text string) error {
	_, _, err := AppendFact(root, source, Fact{Text: text})
	return err
}

// AppendFact writes one learning and reports whether it was WRITTEN. It
// returns the stored Learning either way: when the text duplicates a record
// already inside the dedup window it returns that existing entry and false,
// without writing anything — re-recording the same constraint must not
// consume budget or make the same fact look more authoritative than it is.
//
// Dedup is deliberately a bounded best-effort guard over the recent window and
// NOT a uniqueness constraint: it reads TailLearnings' default 256 KiB tail,
// so the log can legitimately still contain an older duplicate that has
// scrolled out of that window (see the normaliseForDedup comment for what
// counts as a duplicate). That is acceptable because the log is a log; the
// guard exists to stop the common failure — one agent re-deriving a fact a
// sibling wrote a minute ago — not to make the file set-like.
//
// Crash/multi-writer contract, unchanged from AppendLearning and the reason
// this is not a read-modify-write even though it reads first: exactly ONE
// Write call carries the whole marshalled line, on an O_APPEND descriptor,
// followed by Sync(). Concurrent writers — several subagents of one batch
// finishing at once — therefore interleave whole records, never halves of two
// records; a crash leaves either a complete last line or a torn trailing one
// that TailLearnings skips. The fsync is why a finished subagent's learning
// survives a kill of the parent process. Two writers of the same text racing
// inside one window may both write, because the dedup read is not locked: that
// is the documented cost of keeping the write path lock-free.
func AppendFact(root, source string, f Fact) (Learning, bool, error) {
	stored := Learning{
		TS:     time.Now().UTC().Format(time.RFC3339Nano),
		Source: oneLine(source),
		// Truncate first, then flatten: oneLine only ever shortens or keeps
		// the length, so the budget holds either way round, and truncation
		// stays on a rune boundary.
		Text:  oneLine(truncateUTF8(f.Text, LearningBudget)),
		Key:   NormalizeKey(f.Key),
		Kind:  ValidKind(f.Kind),
		Paths: NormalizePaths(f.Paths),
		Tags:  NormalizeTags(f.Tags),
	}

	// Best-effort dedup: an unreadable log must never block a write, so a
	// failed read is treated as "no known duplicate".
	if existing, ok := findDuplicate(root, stored.Text); ok {
		return existing, false, nil
	}

	line, err := json.Marshal(stored)
	if err != nil {
		return Learning{}, false, fmt.Errorf("failed to marshal learning: %w", err)
	}
	line = append(line, '\n')

	dir := Dir(root)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return Learning{}, false, fmt.Errorf("failed to create project memory directory: %w", err)
	}

	path := LearningsPath(root)
	fh, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return Learning{}, false, fmt.Errorf("failed to open %s: %w", path, err)
	}
	if _, err := fh.Write(line); err != nil {
		_ = fh.Close()
		return Learning{}, false, fmt.Errorf("failed to append to %s: %w", path, err)
	}
	if err := fh.Sync(); err != nil {
		_ = fh.Close()
		return Learning{}, false, fmt.Errorf("failed to sync %s: %w", path, err)
	}
	if err := fh.Close(); err != nil {
		return Learning{}, false, fmt.Errorf("failed to close %s: %w", path, err)
	}
	return stored, true, nil
}

// findDuplicate reports whether a record whose normalised text equals the
// candidate's is already inside the default dedup window, returning the newest
// such record. The window is TailLearnings(root, 0, 0), i.e. the newest
// MaxLearnings records inside the trailing 256 KiB — the same window the
// injection path reads, so "already recorded" means "already recorded where it
// would be shown", and the guard costs one bounded tail read instead of a scan
// of a file that is never compacted.
func findDuplicate(root, text string) (Learning, bool) {
	want, ok := dedupHash(text)
	if !ok {
		return Learning{}, false
	}
	entries, err := TailLearnings(root, 0, 0)
	if err != nil {
		return Learning{}, false
	}
	// Entries are oldest→newest, so the last match is the newest record of
	// this fact — the one a reader would keep after supersede collapsing.
	for _, e := range entries {
		if h, ok := dedupHash(e.Text); ok && h == want {
			return e, true
		}
	}
	return Learning{}, false
}

// dedupHash is the fingerprint of a learning's identity: the sha256 of its
// text after normaliseForDedup. ok is false only for text that normalises to
// nothing, which must never be treated as a duplicate of anything.
func dedupHash(text string) (string, bool) {
	norm := normaliseForDedup(text)
	if norm == "" {
		return "", false
	}
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:]), true
}

// normaliseForDedup reduces a learning's text to the identity used to spot a
// re-record: trimmed, every run of whitespace (including the spaces oneLine
// left behind from a CR/LF) collapsed to a single space, and lowercased.
//
// This is exactly WHY dedup is best-effort: it catches the same fact written
// again — the same sentence with different spacing, casing or a trailing
// period-free variant — and it does not catch a paraphrase. "never call
// GetAgentState from View" matches itself however it is typed; "do not call
// GetAgentState in the render path" does not match it at all, and no cheap
// normalisation can. Dedup therefore guards against repetition, not against
// redundancy, and callers must not read a miss as proof the fact is new.
func normaliseForDedup(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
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
//
// Returned records may carry Key/Kind/Paths/Tags — they are part of Learning
// and are filled in when the line has them; records written before those
// fields existed simply have them empty, which every consumer must treat as
// "unlabelled", never as "unknown".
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

// NormalizeKey reduces a caller-supplied key to its canonical slot name:
// trimmed, lowercased, spaces and underscores turned into "-", runs of "-"
// collapsed to one, and truncated on a RUNE boundary to KeyBudget. It exists
// so "Build Order", "build_order" and "build--order" are the same slot —
// supersede only works if the writer cannot invent a second spelling of a key
// it already used. "" in, "" out, because an empty key means "append-only
// fact", which is a meaningful choice rather than a value to repair.
func NormalizeKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return ""
	}
	replacer := strings.NewReplacer(" ", "-", "_", "-", "\t", "-")
	s = replacer.Replace(s)
	// Collapse runs of "-" produced by the replacement above and by the
	// caller's own spelling. (Note: a tab inside the key would already have
	// been flattened by oneLine at the write site, so it appears here only
	// for callers that use NormalizeKey directly.)
	for strings.Contains(s, "--") {
		s = strings.ReplaceAll(s, "--", "-")
	}
	s = strings.Trim(s, "-")
	if s == "" {
		return ""
	}
	return oneLine(truncateUTF8(s, KeyBudget))
}

// NormalizePaths canonicalises a fact's file list: at most MaxPaths entries,
// each in slash form, trimmed, ≤ PathBudget, and de-duplicated case-sensitively
// with the original order preserved.
//
// Two classes of entry are dropped rather than repaired:
//
//   - An ABSOLUTE path, because a shared memory file must not leak the user's
//     home layout ("/home/alex/…") to whoever reads the memory later, and an
//     absolute path is meaningless to the next machine anyway.
//   - Any entry containing "..", because a traversal segment is either an
//     escape attempt or a path that is not repo-relative, and both are equally
//     useless as a retrieval handle.
//
// A leading "./" is stripped so "./x" and "x" are the same path. Both rejections
// run BEFORE truncation, deliberately: truncateUTF8 marks a cut with "...", so
// truncating first would hand every over-budget path a literal ".." and reject
// the legitimate long ones for the wrong reason. A stored path may therefore
// end in the ellipsis, which is the point — it reads as "this was cut", and it
// cannot escape the directory it names.
func NormalizePaths(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		p := filepath.ToSlash(strings.TrimSpace(raw))
		if p == "" {
			continue
		}
		if filepath.IsAbs(p) || strings.HasPrefix(p, "/") {
			continue // leaks the user's layout; not a repo-relative handle
		}
		if strings.Contains(p, "..") {
			continue
		}
		p = strings.TrimPrefix(p, "./")
		if p == "" {
			continue
		}
		p = oneLine(truncateUTF8(p, PathBudget))
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
		if len(out) == MaxPaths {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// tagValueBudget caps one normalised tag in RUNES (not bytes): a tag is a
// label, and 40 runes is already far more than a subsystem name deserves.
const tagValueBudget = 40

// NormalizeTags canonicalises a fact's labels: at most MaxTags, lowercased,
// kept only when every rune is a letter, a digit, '_' or '-', truncated to 40
// RUNES, and de-duplicated with the order preserved.
//
// An invalid tag is dropped whole rather than scrubbed, because a partially
// cleaned label ("podman!" → "podman") silently creates a second spelling of
// an existing tag, and tag equality is the only thing that makes a label
// filterable. A caller who passes 40 tags gets the first 16: the cap is a
// guard against a writer describing the whole repository in the tag field.
func NormalizeTags(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		t := strings.ToLower(strings.TrimSpace(raw))
		if t == "" {
			continue
		}
		valid := true
		for _, r := range t {
			if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' {
				valid = false
				break
			}
		}
		if !valid {
			continue
		}
		// Rune-boundary cut: walk runes so a multi-byte label is never split.
		if utf8.RuneCountInString(t) > tagValueBudget {
			t = string([]rune(t)[:tagValueBudget])
		}
		t = oneLine(t)
		if t == "" {
			continue
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
		if len(out) == MaxTags {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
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
