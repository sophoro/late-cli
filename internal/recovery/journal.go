// Package recovery implements the crash-recovery journal: one append-only
// JSONL file per session, under <LateDataDir()>/recovery/<sessionID>.journal.jsonl,
// recording the durable facts a dead process cannot otherwise prove — which
// turn was committed, which tool calls were in flight when it stopped, which
// subagents started and finished, and what the todo list looked like.
//
// It mirrors the proven append-only shape of internal/compaction's ShadowLog
// and Store (one whole JSON object per single Write call on an O_APPEND
// descriptor, so concurrent writers interleave whole lines rather than
// half-objects, and torn tails are repaired read-side), with one deliberate
// difference: this log IS fsynced, for the record kinds that matter. The
// compaction stores skip fsync because their contents are re-derivable
// conveniences; the journal is the recovery authority, and the record that
// says "child #3 finished with this result" is worthless if it evaporates with
// the page cache.
//
// The dependency arrows here point at nothing but the standard library and
// late/internal/pathutil: internal/session declares its own minimal consumer
// interface (session.RecoverySink) rather than importing this package, and this
// package must never import session, tui, config or compaction — any of those
// would close a cycle.
package recovery

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"late/internal/pathutil"
)

// Record kinds (Record.Kind). The set is closed and stable: it is the
// vocabulary of the on-disk format, and the reconcile-side analysis keys off it.
const (
	// RunKindStarted marks the beginning of a run for a session, carrying the
	// working dir (the project root `late recover` filters on) and the history
	// length the run resumed from.
	RunKindStarted = "run_started"
	// RunKindFinished marks a clean end of run: a journal whose last kind is
	// RunKindFinished describes nothing that needs recovering.
	RunKindFinished = "run_finished"
	// RunKindTurnCommitted marks an assistant message with tool_calls that has
	// reached the history while none of its tool results have: the exact window
	// a crash opens between the two commit sites in internal/executor. It
	// carries ToolCallIDs so the cut-off batch can be named.
	RunKindTurnCommitted = "turn_committed"
	// RunKindToolResult marks one tool call's result (success or failure) —
	// the fact whose absence makes a resumed request 400.
	RunKindToolResult = "tool_result"
	// RunKindSubagentStarted marks a spawned child, carrying its ID, agent
	// type and (truncated) goal.
	RunKindSubagentStarted = "subagent_started"
	// RunKindSubagentFinished marks a child's death, carrying its final
	// output — the string that otherwise lives only in a runner closure.
	RunKindSubagentFinished = "subagent_finished"
	// RunKindSubagentStalled marks a child that was stopped as stalled — it
	// went quiet for too long and was cancelled so its parent's turn could
	// continue. The reason (which threshold tripped, and doing what) travels in
	// the existing Err field rather than in a new on-disk field: the record
	// format stays additive, and a journal written before this kind existed
	// still decodes byte-for-byte. A stalled record RESOLVES its child — the
	// child is reported as stalled, not as still running — unless a later
	// subagent_finished shows it came back.
	RunKindSubagentStalled = "subagent_stalled"
	// RunKindTodos snapshots the whole todo list; the last record wins.
	RunKindTodos = "todos"
	// RunKindInterrupted marks an orderly shutdown (SIGTERM/SIGHUP or the
	// exit-time checkpoint). It never arrives for a killed process, which is
	// precisely what distinguishes "stopped" from "died" in a report.
	RunKindInterrupted = "interrupted"
	// RunKindCrashed marks an unrecovered panic, journalled before the panic is
	// re-raised.
	RunKindCrashed = "crashed"
)

// Truncation budgets, applied by the sink at append time (never here, so a
// caller writing a Record directly is not silently edited). They are exported
// because the sink and its tests assert against them.
const (
	// RecordGoalBudget bounds a subagent goal.
	RecordGoalBudget = 400
	// RecordOutputBudget bounds a subagent's final output — by far the largest
	// payload the journal carries.
	RecordOutputBudget = 4000
	// RecordResultBudget bounds a tool result.
	RecordResultBudget = 1000
)

// journalSuffix is the filename suffix of every journal. It is two elements
// long (".journal.jsonl") so a journal never collides with, nor is mistaken
// for, a session history or sidecar of the same ID.
const journalSuffix = ".journal.jsonl"

// maxLineBytes bounds one journal line as seen by the reader. A record carries
// at most RecordOutputBudget bytes of text plus JSON overhead, so 8 MiB is not
// a real limit — it is the defensive cap against a corrupted or hostile file
// that compaction's shadow reader also applies.
const maxLineBytes = 8 << 20

// historyHeadBytes bounds what HistoryPathFor reads of a journal: one
// run_started line is a few hundred bytes, so 8 KiB is generous headroom while
// still proving the function looks at the head of the file rather than parsing
// a journal that a long session may have grown to megabytes.
const historyHeadBytes = 8 << 10

// TodoState is one item of a RunKindTodos snapshot. It mirrors tool.Todo (and
// session.TodoSnapshot) field for field; the conversion happens at the call
// site so that neither internal/tool nor internal/session has to know that
// this package exists.
type TodoState struct {
	Text string `json:"text"`
	Done bool   `json:"done"`
}

// Record is one JSON object per line of a journal. Seq is the writer's
// monotonic position within this journal (never reused; seeded on reopen from
// the highest Seq on disk), Kind names the event, and TS is the RFC3339Nano UTC
// stamp applied at append time when the caller left it empty. Every other field
// is kind-specific and omitted from the JSON when empty, so a run_started line
// stays short and a tool_result line carries only what it knows.
//
// The budgets above are the writer's contract for Goal/Output/Result; this
// struct does not enforce them (the sink truncates on a rune boundary before
// appending, because json.Marshal would otherwise emit replacement chars).
type Record struct {
	Seq  int64  `json:"seq"`
	Kind string `json:"kind"`

	TS        string `json:"ts,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	// WorkingDir is the project root on RunKindStarted — the value
	// `late recover -project` filters on.
	WorkingDir string `json:"working_dir,omitempty"`
	// HistoryPath is the session history file this run was writing to — the
	// only link between a journal and the JSON that `-continue`/`-recover`
	// reads, so a journal without it cannot be turned into a resume.
	HistoryPath string `json:"history_path,omitempty"`
	Turn        int    `json:"turn,omitempty"`

	ToolCallID  string   `json:"tool_call_id,omitempty"`
	ToolName    string   `json:"tool_name,omitempty"`
	ToolCallIDs []string `json:"tool_call_ids,omitempty"`

	ChildID   string `json:"child_id,omitempty"`
	AgentType string `json:"agent_type,omitempty"`

	Goal   string `json:"goal,omitempty"`
	Output string `json:"output,omitempty"`
	Result string `json:"result,omitempty"`
	Err    string `json:"err,omitempty"`

	Todos []TodoState `json:"todos,omitempty"`

	HistoryLen int `json:"history_len,omitempty"`
}

// OldestKept is how long a journal file is retained for `late recover -prune`
// (30 days). It is a var, not a const, so tests can shrink it: the prune
// boundary is behaviour worth pinning without a 30-day test.
var OldestKept = 30 * 24 * time.Hour

// OldestKeptDuration returns OldestKept. The function form is what callers
// use; the var behind it stays the test seam.
func OldestKeptDuration() time.Duration {
	return OldestKept
}

// DefaultDir returns the directory holding every journal:
// <pathutil.LateDataDir()>/recovery (Windows keeps everything under the config
// dir, exactly like the compaction logs, because LateDataDir decides that).
//
// It is a package-level var so tests can point the whole package at a temp dir
// — the seam pattern of session.SessionDir (internal/session/models.go:36),
// which cmd/late's tests already rely on. Nothing here creates the directory:
// Open does, and the read-only paths (Read, List, Prune) deliberately do not.
var DefaultDir = func() (string, error) {
	d, err := pathutil.LateDataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "recovery"), nil
}

// JournalPath returns the journal file of one session:
// <DefaultDir()>/<sessionID>.journal.jsonl.
//
// The session ID is sanitised BEFORE any joining because it reaches this
// package from path-derived values (a loaded history file name, an operator's
// -session argument), and a journal must never be written outside DefaultDir:
// the empty string, anything containing a path separator (either slash, on
// every platform), anything containing ".." and anything that is not a single
// path element are rejected. Nothing is created by this function.
func JournalPath(sessionID string) (string, error) {
	if sessionID == "" {
		return "", fmt.Errorf("recovery: session ID is empty")
	}
	if strings.ContainsRune(sessionID, 0) {
		return "", fmt.Errorf("recovery: session ID contains a NUL byte")
	}
	// The separator checks are explicit for both slashes rather than trusting
	// filepath.Base: on Unix filepath.Base(`a\b`) is `a\b`, so a backslash
	// would otherwise travel into the joined path unmolested.
	if strings.ContainsAny(sessionID, `/\`) {
		return "", fmt.Errorf("recovery: session ID %q contains a path separator", sessionID)
	}
	if strings.Contains(sessionID, "..") {
		return "", fmt.Errorf("recovery: session ID %q contains %q", sessionID, "..")
	}
	if filepath.Base(sessionID) != sessionID {
		return "", fmt.Errorf("recovery: session ID %q is not a single path element", sessionID)
	}
	dir, err := DefaultDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, sessionID+journalSuffix), nil
}

// Journal is an append handle on one session's journal.
//
// Appends are goroutine-safe (mu) and crash-atomic per line (one Write call on
// an O_APPEND descriptor, so concurrent late processes — a main agent and its
// subagents sharing a process, or two processes on one journal — interleave
// whole lines). The descriptor is held open for the Journal's lifetime, and
// durability is per record: Sync is issued only for the kinds fsyncKind
// selects, instead of opening with O_SYNC and fsyncing every line including the
// reconstructible ones.
type Journal struct {
	mu     sync.Mutex
	f      *os.File
	path   string
	seq    int64
	closed bool
}

// Open opens the journal of sessionID, creating <DefaultDir()> with 0700 (the
// file itself with 0600) and seeding the sequence counter from the highest Seq
// already on disk. Seeding is what makes resume monotonic: a journal reopened
// after a crash continues at last+1 instead of restarting at 1, so Seq stays a
// valid total order across restarts and a persisted "last journal seq" keeps
// meaning something.
//
// The seeding scan tolerates both a missing file (nothing recorded yet) and a
// torn trailing line (the residue of a kill mid-append); neither is an error.
// A torn tail that also lost its terminating newline is closed with a single
// appended '\n' — one byte, still an append, never a rewrite — so the first
// record written after the crash cannot weld itself onto the corpse of the last
// one and be lost with it.
//
// Callers that cannot afford a failure warn to stderr and continue with a nil
// sink: a non-writable data dir must never stop a run.
func Open(sessionID string) (*Journal, error) {
	path, err := JournalPath(sessionID)
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("recovery: create journal dir %s: %w", dir, err)
	}
	if err := terminateTornTail(path); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("recovery: open journal %s: %w", path, err)
	}
	j := &Journal{f: f, path: path}
	// Tolerate everything the reader tolerates here: a journal whose existing
	// content cannot be read must still accept appends (starting above
	// whatever was readable) rather than refuse to run.
	if recs, err := readFile(path); err == nil {
		for _, r := range recs {
			if r.Seq > j.seq {
				j.seq = r.Seq
			}
		}
	}
	return j, nil
}

// terminateTornTail appends a single newline to path when the file exists, is
// non-empty and does not end with one. That is the whole repair: the file is
// never truncated and never rewritten in place, the damaged line is left
// exactly as it is (and stays unreadable, which is honest), and the append
// stream simply resumes on a fresh line.
func terminateTornTail(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("recovery: stat journal %s: %w", path, err)
	}
	if fi.Size() == 0 {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("recovery: open journal %s: %w", path, err)
	}
	buf := make([]byte, 1)
	if _, err := f.ReadAt(buf, fi.Size()-1); err != nil && err != io.EOF {
		f.Close()
		return fmt.Errorf("recovery: read journal tail %s: %w", path, err)
	}
	f.Close()
	if buf[0] == '\n' {
		return nil
	}
	tf, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("recovery: open journal %s: %w", path, err)
	}
	if _, err := tf.Write([]byte{'\n'}); err != nil {
		tf.Close()
		return fmt.Errorf("recovery: terminate journal tail %s: %w", path, err)
	}
	return tf.Close()
}

// Path returns the journal file path. Nil-safe ("" for a nil handle), because
// the handle is optional everywhere it is held and a cheap accessor must not
// depend on the caller remembering a guard.
func (j *Journal) Path() string {
	if j == nil {
		return ""
	}
	return j.path
}

// LastSeq returns the Seq of the last record this handle wrote — or, before any
// append, the highest Seq found when the journal was opened. Nil-safe (0).
func (j *Journal) LastSeq() int64 {
	if j == nil {
		return 0
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.seq
}

// Append writes one record as a single journal line. It stamps Seq (the next
// position in this journal) and TS (RFC3339Nano UTC, when the caller left it
// empty) and returns without writing anything when the receiver or its file is
// nil: a session started without a journal — or with one that failed to open —
// must behave exactly as it did before journals existed, so every path through
// here is a safe no-op rather than a panic.
//
// The record is marshalled BEFORE the write, so a marshal failure cannot leave
// a torn line behind. Exactly one Write call emits data+"\n".
//
// Durability is per kind (see fsyncKind): the line always reaches the OS, and
// only the kinds carrying unrecoverable facts are pushed to the platter.
func (j *Journal) Append(r Record) error {
	if j == nil || j.f == nil {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed || j.f == nil {
		return nil
	}
	j.seq++
	r.Seq = j.seq
	if r.TS == "" {
		r.TS = time.Now().UTC().Format(time.RFC3339Nano)
	}
	data, err := json.Marshal(r)
	if err != nil {
		// Nothing was written, so the counter has not really advanced;
		// rewinding keeps Seq dense across a caller that retries.
		j.seq--
		return fmt.Errorf("recovery: encode journal record: %w", err)
	}
	if _, err := j.f.Write(append(data, '\n')); err != nil {
		j.seq--
		return fmt.Errorf("recovery: append journal %s: %w", j.path, err)
	}
	if fsyncKind(r.Kind) {
		if err := j.f.Sync(); err != nil {
			// The line IS on the file (in the page cache); the failure is only
			// about surviving a machine crash. Report it, keep the sequence
			// intact, and let the caller warn.
			return fmt.Errorf("recovery: sync journal %s: %w", j.path, err)
		}
	}
	return nil
}

// Close closes the underlying file. Nil-safe and idempotent, and a later
// Append on a closed handle is a no-op rather than a write to a bad fd — the
// exit-time checkpoint and the signal watcher both close the journal, and
// whichever runs second must not fail or corrupt anything.
func (j *Journal) Close() error {
	if j == nil {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.f == nil {
		return nil
	}
	f := j.f
	j.f = nil
	j.closed = true
	if err := f.Close(); err != nil {
		return fmt.Errorf("recovery: close journal %s: %w", j.path, err)
	}
	return nil
}

// fsyncKind reports whether a record of kind k is Sync()ed on append.
//
// The set is deliberately asymmetric, and the asymmetry IS the durability
// policy:
//
//   - fsynced: tool_result, subagent_finished, todos, interrupted, crashed,
//     run_finished. Each is a fact nothing else in the system holds. A tool
//     result is the message whose absence makes every OpenAI-compatible
//     backend 400 the next request; a finished subagent's output exists only in
//     a runner closure; the todo list is purely in memory; interrupted and
//     crashed are by definition written at the moment of death and would die
//     with it; run_finished is what lets `late recover` tell a session that
//     ended cleanly from one that was killed.
//   - not fsynced: run_started, turn_committed, subagent_started and
//     subagent_stalled. The first two are reconstructible from what is already
//     durable — run_started's content (working dir, resumed history length) is
//     in the session sidecar, and a committed turn is by definition an assistant
//     message that reached the history file, which the executor's own save path
//     fsyncs. Paying an fsync for them would buy no fact that is not already on
//     disk somewhere else, and turn_committed fires once per turn on the hot
//     path. subagent_started joins them because nothing has gone wrong yet when
//     it is written — losing it costs `late recover` one "still running" line,
//     not a fact anything depends on. subagent_stalled behaves exactly like it
//     on purpose: a stall is an intervention, not a death, so the process is by
//     definition still alive and its own next fsynced record (the tool result
//     carrying the stall notice to the parent, the child's eventual
//     subagent_finished) lands alongside it. A stall that is followed by a
//     SIGKILL inside the page-cache window is reported as unfinished instead of
//     stalled — the weaker but true reading, and strictly better than the
//     silence this record replaces.
//
// What the guarantee is NOT: SIGKILL cannot be handled by definition, and
// neither can a power loss before a Sync. The journal therefore promises
// "fsynced records survive", not "everything survives". Concretely, `kill -9`
// loses the un-fsynced tail — the in-flight turn's turn_committed, plus any
// earlier record still sitting in the page cache — while every fsynced record,
// including a tool_result written microseconds before the kill, is on disk.
// Reports must state that difference rather than imply a stronger promise.
func fsyncKind(k string) bool {
	switch k {
	case RunKindToolResult, RunKindSubagentFinished, RunKindTodos,
		RunKindInterrupted, RunKindCrashed, RunKindFinished:
		return true
	default:
		return false
	}
}

// Read returns sessionID's journal records in file order — appends are
// serialized whole lines, so file order is chronological.
//
// Torn-tail repair is read-side and read-only: every line is unmarshalled
// independently and anything that fails to parse is skipped, so the damaged
// residue of a crash mid-append cannot poison the records written before it.
// The file itself is never rewritten. A missing journal is (nil, nil): most
// sessions never crash, and "nothing recorded" is not an error.
func Read(sessionID string) ([]Record, error) {
	path, err := JournalPath(sessionID)
	if err != nil {
		return nil, err
	}
	return readFile(path)
}

// readFile parses one journal file. Blank lines are skipped, unparseable lines
// are skipped, and a missing file is (nil, nil). A genuine I/O error
// part-way through (a read failure, as opposed to bad content) is reported.
func readFile(path string) ([]Record, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("recovery: open journal %s: %w", path, err)
	}
	defer f.Close()

	var recs []Record
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), maxLineBytes)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var r Record
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			// Torn or foreign line: skip it and keep scanning, so only the
			// damaged record is lost — never the ones after it.
			continue
		}
		recs = append(recs, r)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("recovery: read journal %s: %w", path, err)
	}
	return recs, nil
}

// HistoryPathFor returns the history file a journal claims to have been
// writing, reading ONLY the first record of the journal, never the whole
// file. ok=false when the journal is missing, empty, has a torn/invalid
// first line, does not start with a run_started record, or predates the
// history_path field — callers must then fall back to the normal session
// picker rather than guess, which is why "" is reported as not-ok.
func HistoryPathFor(sessionID string) (string, bool) {
	// JournalPath is the validator: it rejects the empty ID, traversal and
	// absolute-looking IDs before anything touches the file system, so this
	// read-only path cannot be aimed outside DefaultDir.
	path, err := JournalPath(sessionID)
	if err != nil {
		return "", false
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()

	head, err := io.ReadAll(io.LimitReader(f, historyHeadBytes))
	if err != nil || len(head) == 0 {
		return "", false
	}
	// Only a NEWLINE-TERMINATED first line is evidence. A head without one is
	// either a journal whose single line is longer than the read window or the
	// torn residue of a kill mid-append; neither may be trusted as a path.
	nl := bytes.IndexByte(head, '\n')
	if nl < 0 {
		return "", false
	}
	var r Record
	if err := json.Unmarshal(bytes.TrimSpace(head[:nl]), &r); err != nil {
		return "", false
	}
	if r.Kind != RunKindStarted || r.HistoryPath == "" {
		return "", false
	}
	return r.HistoryPath, true
}

// Entry is one journal file as List sees it, without parsing its contents.
type Entry struct {
	// SessionID is the filename with its ".journal.jsonl" suffix stripped —
	// the ID to pass to Read, Delete and Open.
	SessionID string
	// Path is the journal file.
	Path string
	// ModTime is the file's modification time: the moment of the last append,
	// which is what Prune ages on and what List orders by.
	ModTime time.Time
	// Size is the file size in bytes.
	Size int64
}

// List enumerates the journals in DefaultDir(), newest modification time first
// (SessionID breaks ties, so the order is deterministic even for identical
// timestamps).
//
// It never creates the directory — a read-only command must not leave a
// data-dir subdirectory behind on a machine that never ran a journal — and an
// absent directory is an empty (non-nil) slice, not an error.
func List() ([]Entry, error) {
	dir, err := DefaultDir()
	if err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return []Entry{}, nil
		}
		return nil, fmt.Errorf("recovery: read journal dir %s: %w", dir, err)
	}
	out := make([]Entry, 0, len(ents))
	for _, e := range ents {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, journalSuffix) {
			continue
		}
		path := filepath.Join(dir, name)
		fi, err := e.Info()
		if err != nil {
			if os.IsNotExist(err) {
				// Vanished between enumeration and stat: not our business.
				continue
			}
			return nil, fmt.Errorf("recovery: stat journal %s: %w", path, err)
		}
		out = append(out, Entry{
			SessionID: strings.TrimSuffix(name, journalSuffix),
			Path:      path,
			ModTime:   fi.ModTime(),
			Size:      fi.Size(),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].ModTime.Equal(out[j].ModTime) {
			return out[i].ModTime.After(out[j].ModTime)
		}
		return out[i].SessionID < out[j].SessionID
	})
	return out, nil
}

// Delete removes one session's journal. A missing file is not an error (there
// is nothing to clean up); an unsafe session ID is.
func Delete(sessionID string) error {
	path, err := JournalPath(sessionID)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("recovery: delete journal %s: %w", path, err)
	}
	return nil
}

// Prune deletes every journal last modified more than OldestKept ago and
// returns how many were removed. Journals young enough, or that vanished
// mid-pass, are ignored; a genuine removal failure stops the walk and is
// returned together with the count already removed, so a partial prune is both
// reported and visible in the count.
func Prune() (int, error) {
	entries, err := List()
	if err != nil {
		return 0, err
	}
	cutoff := time.Now().Add(-OldestKept)
	var removed int
	for _, e := range entries {
		if e.ModTime.After(cutoff) {
			continue
		}
		if err := os.Remove(e.Path); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return removed, fmt.Errorf("recovery: prune journal %s: %w", e.Path, err)
		}
		removed++
	}
	return removed, nil
}
