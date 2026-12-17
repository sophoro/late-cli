package recovery

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// jrnlDir points the package-level DefaultDir seam at a fresh, deliberately
// NOT-YET-CREATED "recovery" directory inside the caller's temp dir, and
// restores the original var on cleanup — the seam pattern of injectSessionDir
// (cmd/late/main_test.go:107), which the session package's SessionDir var uses
// too. Every test in this file calls it first, so no test can ever write under
// ~/.local/share. Leaving the directory absent on purpose is what lets several
// tests pin that the read-only paths (Read, List, Prune, JournalPath) never
// create it, and that Open does.
func jrnlDir(t *testing.T) string {
	t.Helper()

	dir := filepath.Join(t.TempDir(), "recovery")
	orig := DefaultDir
	DefaultDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { DefaultDir = orig })

	return dir
}

// jrnlReadRaw returns the whole journal file as a string, for the tests that
// assert on bytes rather than parsed records (torn tails, whole-line writes).
func jrnlReadRaw(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	return string(data)
}

// jrnlSize is the size of path in bytes (0 for a file that must not exist is a
// test failure, so a missing file is fatal here).
func jrnlSize(t *testing.T, path string) int64 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat(%s): %v", path, err)
	}
	return fi.Size()
}

// jrnlWriteRaw lays out a journal file by hand — the only way to manufacture
// the shapes a crash produces (torn tails, foreign lines) without a code path
// that would repair them on the way in.
func jrnlWriteRaw(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("MkdirAll(%s): %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
}

// jrnlPathForTest resolves a session's journal path, failing the test rather
// than returning an error the caller would have to switch on. Tests that lay a
// file down by hand need it BEFORE any Open, since the read-only paths never
// create the directory.
func jrnlPathForTest(t *testing.T, sessionID string) string {
	t.Helper()
	path, err := JournalPath(sessionID)
	if err != nil {
		t.Fatalf("JournalPath(%q): %v", sessionID, err)
	}
	return path
}

// TestJournalAppendReadRoundTrip pins the core promise: five records of five
// different kinds appended in order come back from Read in the same order, with
// Seq 1..5, a fresh RFC3339Nano UTC stamp where the caller left TS empty, and
// every populated field intact. The last assertion is the strict one: parsing
// the file and re-encoding what Read returned reproduces each on-disk line
// EXACTLY, byte for byte.
func TestJournalAppendReadRoundTrip(t *testing.T) {
	dir := jrnlDir(t)
	const id = "session-20260101-a1b2c3"

	j, err := Open(id)
	if err != nil {
		t.Fatalf("Open(%q): %v", id, err)
	}
	defer func() { _ = j.Close() }()

	if want := filepath.Join(dir, id+".journal.jsonl"); j.Path() != want {
		t.Errorf("Path() = %q, want %q", j.Path(), want)
	}

	const callerTS = "2026-01-01T10:20:30.123456789Z"
	written := []Record{
		{
			// A caller-supplied TS must be preserved verbatim, never restamped.
			Kind:       RunKindStarted,
			TS:         callerTS,
			SessionID:  id,
			WorkingDir: "/home/dev/project",
			HistoryLen: 4,
		},
		{
			Kind:        RunKindTurnCommitted,
			SessionID:   id,
			Turn:        3,
			ToolCallIDs: []string{"call_alpha", "call_beta", "call_gamma"},
			HistoryLen:  7,
		},
		{
			Kind:       RunKindToolResult,
			SessionID:  id,
			Turn:       3,
			ToolCallID: "call_alpha",
			ToolName:   "bash",
			Result:     "exit 0\nsecond line of output",
			Err:        "exit status 1",
		},
		{
			Kind:      RunKindSubagentFinished,
			SessionID: id,
			ChildID:   "child-7",
			AgentType: "researcher",
			Goal:      "read the journal and report",
			Output:    "done \"quoted\"\ttab\nnewline — unicode survives ✓",
		},
		{
			Kind: RunKindTodos,
			Todos: []TodoState{
				{Text: "write the journal", Done: true},
				{Text: "test the journal", Done: false},
			},
			Turn: 4,
		},
	}
	for i, r := range written {
		if err := j.Append(r); err != nil {
			t.Fatalf("Append(record %d, %s): %v", i+1, r.Kind, err)
		}
	}
	if got := j.LastSeq(); got != 5 {
		t.Errorf("LastSeq() = %d after 5 appends, want 5", got)
	}

	got, err := Read(id)
	if err != nil {
		t.Fatalf("Read(%q): %v", id, err)
	}
	if len(got) != len(written) {
		t.Fatalf("Read returned %d records, want %d", len(got), len(written))
	}

	for i := range got {
		if want := int64(i + 1); got[i].Seq != want {
			t.Errorf("record %d: Seq = %d, want %d", i+1, got[i].Seq, want)
		}
		if got[i].Kind != written[i].Kind {
			t.Errorf("record %d: Kind = %q, want %q (write order not preserved)", i+1, got[i].Kind, written[i].Kind)
		}
		if got[i].TS == "" {
			t.Fatalf("record %d: TS is empty, want an RFC3339Nano stamp", i+1)
		}
		if !strings.HasSuffix(got[i].TS, "Z") {
			t.Errorf("record %d: TS = %q, want a UTC stamp ending in Z", i+1, got[i].TS)
		}
		if _, err := time.Parse(time.RFC3339Nano, got[i].TS); err != nil {
			t.Errorf("record %d: TS %q does not parse as RFC3339Nano: %v", i+1, got[i].TS, err)
		}
		if i == 0 && got[i].TS != callerTS {
			t.Errorf("record 1: TS = %q, want the caller-supplied %q unchanged", got[i].TS, callerTS)
		}

		expect := written[i]
		expect.Seq = int64(i + 1)
		if i != 0 {
			expect.TS = got[i].TS // stamped at append time; compared only for parseability above
		}
		if !reflect.DeepEqual(got[i], expect) {
			t.Errorf("record %d (%s) did not survive the JSON round trip:\n got  %+v\n want %+v", i+1, expect.Kind, got[i], expect)
		}
	}

	// Byte-for-byte: what Read parsed, re-marshalled, must equal the line on
	// disk. A field that were dropped, renamed or re-typed would break this.
	raw := jrnlReadRaw(t, j.Path())
	if n := strings.Count(raw, "\n"); n != len(written) {
		t.Errorf("journal has %d newlines, want %d (exactly one Write of data+newline per record)", n, len(written))
	}
	lines := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")
	if len(lines) != len(written) {
		t.Fatalf("journal has %d lines, want %d\n%s", len(lines), len(written), raw)
	}
	for i, line := range lines {
		re, err := json.Marshal(got[i])
		if err != nil {
			t.Fatalf("re-marshal record %d: %v", i+1, err)
		}
		if line != string(re) {
			t.Errorf("line %d is not the exact encoding of the parsed record:\n on disk: %s\n re-made : %s", i+1, line, re)
		}
	}
}

// preExistingRecordKeys is the on-disk vocabulary as it stood BEFORE the
// subagent_stalled kind was added. It is deliberately a literal copy of the
// old field set rather than something derived from Record by reflection: the
// point is that a stalled record introduces no key of its own (its reason rides
// in the err field every failure-ish kind already used), and a reflection-based
// list would grow silently in the same commit that broke it.
var preExistingRecordKeys = map[string]bool{
	"seq": true, "kind": true, "ts": true, "session_id": true,
	"working_dir": true, "history_path": true, "turn": true,
	"tool_call_id": true, "tool_name": true, "tool_call_ids": true,
	"child_id": true, "agent_type": true,
	"goal": true, "output": true, "result": true, "err": true,
	"todos": true, "history_len": true,
}

// TestJournalSubagentStalledRoundTrip pins the on-disk contract of the new kind
// from both directions: a subagent_stalled record comes back through Read with
// its reason in Err (there is no dedicated field, by design), and a journal
// written by a binary that never heard of the kind still parses.
func TestJournalSubagentStalledRoundTrip(t *testing.T) {
	t.Run("a stalled record survives write and read", func(t *testing.T) {
		jrnlDir(t)
		const id = "session-20260101-stalled"
		const reason = "no sign of life for 15m0s while tool bash — quoted \"unicode\" ✓"

		j, err := Open(id)
		if err != nil {
			t.Fatalf("Open(%q): %v", id, err)
		}
		written := []Record{
			{Kind: RunKindStarted, SessionID: id, WorkingDir: "/work", HistoryLen: 2},
			{Kind: RunKindSubagentStarted, ChildID: "child-2", AgentType: "coder", Goal: "run the suite"},
			{Kind: RunKindSubagentStalled, ChildID: "child-2", AgentType: "coder", Err: reason},
		}
		for _, r := range written {
			if err := j.Append(r); err != nil {
				t.Fatalf("Append(%s): %v", r.Kind, err)
			}
		}
		if err := j.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		got, err := Read(id)
		if err != nil {
			t.Fatalf("Read(%q): %v", id, err)
		}
		if len(got) != len(written) {
			t.Fatalf("Read returned %d records, want %d", len(got), len(written))
		}
		last := got[len(got)-1]
		if last.Kind != RunKindSubagentStalled {
			t.Errorf("last Kind = %q, want %q", last.Kind, RunKindSubagentStalled)
		}
		// The reason is the payload. Losing it would leave `late recover` able
		// to say only that something stopped, not why.
		if last.Err != reason {
			t.Errorf("Err = %q, want the reason %q unchanged", last.Err, reason)
		}
		if last.ChildID != "child-2" || last.AgentType != "coder" {
			t.Errorf("child identity = %q/%q, want child-2/coder", last.ChildID, last.AgentType)
		}
		// A stall is not a finish and must not smuggle an output or a goal in.
		if last.Output != "" || last.Goal != "" || last.Result != "" {
			t.Errorf("a stalled record carries Output/Goal/Result = %q/%q/%q, want all empty",
				last.Output, last.Goal, last.Result)
		}
		if last.Seq != 3 {
			t.Errorf("Seq = %d, want 3", last.Seq)
		}

		// And the line on disk is exactly the re-encoding of what was parsed, so
		// no field was dropped or invented between the two.
		raw := jrnlReadRaw(t, jrnlPathForTest(t, id))
		lines := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")
		if len(lines) != len(written) {
			t.Fatalf("journal has %d lines, want %d\n%s", len(lines), len(written), raw)
		}
		re, err := json.Marshal(got[len(got)-1])
		if err != nil {
			t.Fatalf("re-marshal: %v", err)
		}
		if lines[len(lines)-1] != string(re) {
			t.Errorf("the stalled line is not the exact encoding of the parsed record:\n on disk: %s\n re-made : %s",
				lines[len(lines)-1], re)
		}
		if !strings.Contains(lines[len(lines)-1], `"kind":"`+RunKindSubagentStalled+`"`) {
			t.Errorf("the stalled line does not name the kind verbatim: %s", lines[len(lines)-1])
		}

		// No key on that line is new: the format is additive at the KIND level
		// only, so an older reader can still parse the file it never expected.
		var keys map[string]json.RawMessage
		if err := json.Unmarshal([]byte(lines[len(lines)-1]), &keys); err != nil {
			t.Fatalf("unmarshal the stalled line: %v", err)
		}
		for key := range keys {
			if !preExistingRecordKeys[key] {
				t.Errorf("the stalled line introduces a new on-disk key %q; the reason must ride in %q (all keys: %v)",
					key, "err", sortedKeys(keys))
			}
		}
	})

	t.Run("a journal written without the new kind still parses", func(t *testing.T) {
		jrnlDir(t)
		const id = "session-20260101-prestall"
		path := jrnlPathForTest(t, id)

		// Laid down by hand, in the exact shape a binary from before the kind
		// wrote: old kinds only, no subagent_stalled line, and no field that did
		// not already exist.
		jrnlWriteRaw(t, path,
			`{"seq":1,"kind":"run_started","ts":"2026-01-01T10:00:00Z","session_id":"`+id+`","working_dir":"/work","history_len":2}`+"\n"+
				`{"seq":2,"kind":"subagent_started","ts":"2026-01-01T10:01:00Z","session_id":"`+id+`","child_id":"child-1","agent_type":"scout","goal":"read it"}`+"\n"+
				`{"seq":3,"kind":"subagent_finished","ts":"2026-01-01T10:02:00Z","session_id":"`+id+`","child_id":"child-1","agent_type":"scout","output":"done"}`+"\n")

		got, err := Read(id)
		if err != nil {
			t.Fatalf("Read(%q): %v", id, err)
		}
		if len(got) != 3 {
			t.Fatalf("Read returned %d records, want 3: %+v", len(got), got)
		}
		wantKinds := []string{RunKindStarted, RunKindSubagentStarted, RunKindSubagentFinished}
		for i, want := range wantKinds {
			if got[i].Kind != want {
				t.Errorf("record %d: Kind = %q, want %q", i+1, got[i].Kind, want)
			}
			if got[i].Seq != int64(i+1) {
				t.Errorf("record %d: Seq = %d, want %d", i+1, got[i].Seq, i+1)
			}
		}
		if got[1].ChildID != "child-1" || got[1].Goal != "read it" {
			t.Errorf("the started record lost fields: %+v", got[1])
		}
		if got[2].Output != "done" {
			t.Errorf("the finished record lost its output: %+v", got[2])
		}
		// And it analyzes as a fully-accounted-for child: the new counters stay
		// at zero rather than reading an absent stall as an unfinished child.
		rep := Analyze(got)
		if rep.SubagentsFinished != 1 || rep.SubagentsStalled != 0 || rep.SubagentsUnfinished != 0 {
			t.Errorf("a pre-stall journal analyzed as finished=%d stalled=%d unfinished=%d, want 1/0/0",
				rep.SubagentsFinished, rep.SubagentsStalled, rep.SubagentsUnfinished)
		}
	})

	t.Run("an unknown kind does not poison the records around it", func(t *testing.T) {
		// The mirror of the case above: a journal whose writer knows kinds this
		// binary does not. Read skips nothing and errors on nothing; Analyze
		// simply has nothing to say about the stranger.
		jrnlDir(t)
		const id = "session-20260101-unknown"
		jrnlWriteRaw(t, jrnlPathForTest(t, id),
			`{"seq":1,"kind":"subagent_started","session_id":"`+id+`","child_id":"c1"}`+"\n"+
				`{"seq":2,"kind":"subagent_restarted_in_a_fork","session_id":"`+id+`","child_id":"c1"}`+"\n")
		got, err := Read(id)
		if err != nil {
			t.Fatalf("Read(%q): %v", id, err)
		}
		if len(got) != 2 {
			t.Fatalf("Read returned %d records, want 2 (an unknown kind is data, not damage)", len(got))
		}
		rep := Analyze(got)
		if rep.SubagentsUnfinished != 1 || rep.SubagentsStalled != 0 {
			t.Errorf("unfinished=%d stalled=%d, want 1/0: an unrecognised record resolves nothing",
				rep.SubagentsUnfinished, rep.SubagentsStalled)
		}
	})
}

// sortedKeys returns the keys of m in order, for a failure message that must
// show the whole line's vocabulary rather than a map's random one.
func sortedKeys(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestJournalOpenContinuesSeqAfterClose pins the crash-resume guarantee that
// makes Seq a usable total order: reopening a journal seeds the counter from
// the highest Seq on disk, so LastSeq is the previous run's last record and the
// first append of the new run is last+1 — never a restart at 1.
func TestJournalOpenContinuesSeqAfterClose(t *testing.T) {
	jrnlDir(t)
	const id = "session-20260101-resume"

	j, err := Open(id)
	if err != nil {
		t.Fatalf("Open(%q): %v", id, err)
	}
	for i := 0; i < 5; i++ {
		if err := j.Append(Record{Kind: RunKindToolResult, ToolCallID: fmt.Sprintf("call-%d", i), ToolName: "bash"}); err != nil {
			t.Fatalf("Append %d: %v", i+1, err)
		}
	}
	if got := j.LastSeq(); got != 5 {
		t.Fatalf("LastSeq() before close = %d, want 5", got)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}

	// "Restart the process": a brand-new handle on the same session ID.
	j2, err := Open(id)
	if err != nil {
		t.Fatalf("Open(%q) after a close: %v", id, err)
	}
	defer func() { _ = j2.Close() }()

	if got := j2.LastSeq(); got != 5 {
		t.Errorf("LastSeq() on reopen = %d, want 5 (the counter must seed from disk, not restart at 0/1)", got)
	}
	if err := j2.Append(Record{Kind: RunKindInterrupted, Err: "signal: terminated"}); err != nil {
		t.Fatalf("Append after reopen: %v", err)
	}
	if got := j2.LastSeq(); got != 6 {
		t.Errorf("LastSeq() after the post-reopen append = %d, want 6", got)
	}

	got, err := Read(id)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(got) != 6 {
		t.Fatalf("Read returned %d records, want 6 (the 5 old ones plus the new one)", len(got))
	}
	for i, r := range got {
		if want := int64(i + 1); r.Seq != want {
			t.Errorf("record %d: Seq = %d, want %d (Seq must be dense and continuous across restarts)", i+1, r.Seq, want)
		}
	}
	if last := got[5]; last.Kind != RunKindInterrupted || last.Err != "signal: terminated" {
		t.Errorf("the post-reopen record = %+v, want kind %q with err %q", last, RunKindInterrupted, "signal: terminated")
	}

	// A third generation sees the second one's work too.
	if err := j2.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}
	j3, err := Open(id)
	if err != nil {
		t.Fatalf("Open(%q) a third time: %v", id, err)
	}
	defer func() { _ = j3.Close() }()
	if got := j3.LastSeq(); got != 6 {
		t.Errorf("LastSeq() on the second reopen = %d, want 6", got)
	}
}

// TestJournalTornTailSkippedByReadAndOpenResumes pins the crash residue
// handling. Which case is being pinned, stated explicitly: journal.go's Open
// calls terminateTornTail, which — when the file is non-empty and does not end
// in a newline — appends exactly one '\n' and NOTHING ELSE. The journal is
// never truncated and never rewritten in place, so the damaged line stays on
// disk exactly as it was and stays unreadable forever. Consequently:
//
//   - Read (which never touches the file) skips the fragment and returns no
//     error, both before and after the Open;
//   - Open succeeds and does NOT restart the sequence (it seeds from the two
//     readable records, so LastSeq is 2, not 0 and not 9 — the fragment's
//     "seq":9 is never trusted because the fragment never parses);
//   - because the torn tail was terminated, the record appended after the Open
//     lands on a fresh line and IS readable — Read then returns 3 records, the
//     third being the new Seq 3. (Without terminateTornTail the new record
//     would weld onto the fragment and both would be lost; that is the failure
//     mode this test would catch.)
func TestJournalTornTailSkippedByReadAndOpenResumes(t *testing.T) {
	dir := jrnlDir(t)
	const id = "session-20260101-torn0"
	path := filepath.Join(dir, id+".journal.jsonl")

	const torn = `{"seq":9,"kind":"too`
	twoWhole := `{"seq":1,"kind":"run_started","ts":"2026-01-01T00:00:00Z","working_dir":"/srv/app"}` + "\n" +
		`{"seq":2,"kind":"tool_result","ts":"2026-01-01T00:00:01Z","tool_call_id":"call_a","result":"ok"}` + "\n"
	jrnlWriteRaw(t, path, twoWhole+torn)
	sizeBefore := int64(len(twoWhole) + len(torn))
	if got := jrnlSize(t, path); got != sizeBefore {
		t.Fatalf("fixture size = %d, want %d", got, sizeBefore)
	}

	// Read-side repair, read-only: the fragment is skipped, no error, and the
	// file is untouched.
	got, err := Read(id)
	if err != nil {
		t.Fatalf("Read with a torn tail: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("Read returned %d records, want 2 (the torn fragment must be skipped)", len(got))
	}
	if got[0].Seq != 1 || got[1].Seq != 2 {
		t.Errorf("Seqs = %d,%d, want 1,2", got[0].Seq, got[1].Seq)
	}
	if got[1].ToolCallID != "call_a" || got[1].Result != "ok" {
		t.Errorf("record 2 = %+v, want the tool_result as written", got[1])
	}
	for _, r := range got {
		if r.Seq == 9 {
			t.Errorf("the torn fragment surfaced as a record: %+v", r)
		}
	}
	if got := jrnlSize(t, path); got != sizeBefore {
		t.Errorf("Read changed the journal size from %d to %d; Read must never rewrite the file", sizeBefore, got)
	}

	// Open must succeed anyway, seed from what is readable, and terminate the
	// tail with exactly one byte.
	j, err := Open(id)
	if err != nil {
		t.Fatalf("Open with a torn tail: %v", err)
	}
	if got := j.LastSeq(); got != 2 {
		t.Errorf("LastSeq() after opening a torn journal = %d, want 2 (seeded from the readable records, not restarted at 0 and not taken from the unparseable fragment)", got)
	}
	if after := jrnlSize(t, path); after != sizeBefore+1 {
		t.Errorf("Open changed the journal size by %d bytes, want exactly +1 (a single appended newline, never a rewrite)", after-sizeBefore)
	}
	rawAfterOpen := jrnlReadRaw(t, path)
	if !strings.HasSuffix(rawAfterOpen, "\n") {
		t.Errorf("the journal does not end with a newline after Open:\n%q", rawAfterOpen)
	}
	if !strings.HasPrefix(rawAfterOpen, twoWhole) {
		t.Errorf("Open rewrote the head of the journal; the first %d bytes must be untouched\n got: %q", len(twoWhole), rawAfterOpen)
	}
	if n := strings.Count(rawAfterOpen, torn); n != 1 {
		t.Errorf("the torn fragment appears %d times, want it left in place exactly once (the repair is append-only)", n)
	}

	// The record appended after the crash lands on its own line and reads back.
	if err := j.Append(Record{Kind: RunKindSubagentFinished, ChildID: "child-1", Output: "finished after restart"}); err != nil {
		t.Fatalf("Append after reopening a torn journal: %v", err)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}

	got, err = Read(id)
	if err != nil {
		t.Fatalf("Read after appending past a torn tail: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("Read returned %d records, want 3 (2 readable + the new one; the torn fragment must still be skipped)", len(got))
	}
	if want := int64(3); got[2].Seq != want {
		t.Errorf("the post-crash record has Seq %d, want %d", got[2].Seq, want)
	}
	if got[2].Kind != RunKindSubagentFinished || got[2].ChildID != "child-1" || got[2].Output != "finished after restart" {
		t.Errorf("the post-crash record = %+v, want the subagent_finished record as appended", got[2])
	}
	// The whole file is still line-structured: 3 whole lines + 1 damaged one.
	lines := strings.Split(strings.TrimSuffix(jrnlReadRaw(t, path), "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("journal has %d lines, want 4 (2 whole + the torn fragment + 1 new whole)\n%q", len(lines), strings.Join(lines, "|"))
	}
	if lines[2] != torn {
		t.Errorf("line 3 = %q, want the untouched fragment %q", lines[2], torn)
	}
	if !strings.HasPrefix(lines[3], `{"seq":3,"kind":"subagent_finished"`) {
		t.Errorf("line 4 = %q, want it to start a fresh line with the new record", lines[3])
	}
}

// TestJournalPathValidation pins the sanitisation that keeps every journal
// inside DefaultDir(). The ID reaches this package from path-derived values, so
// everything but a single safe path element is refused BEFORE any joining — and
// nothing is created on the way. Note "a..b": the rule rejects any ID
// CONTAINING "..", which is stricter than "is a traversal"; real IDs
// (session-YYYYMMDD-xxxxxx) are unaffected. The explicit backslash check is
// what makes `a\b` unsafe on Unix too, where filepath.Base would leave it
// alone. (The filepath.Base(id) != id clause is a redundant belt on Unix — any
// ID reaching it has already failed the separator checks — so the cases below
// cover it only through the separators it exists for on other platforms.)
func TestJournalPathValidation(t *testing.T) {
	dir := jrnlDir(t)

	rejects := []struct {
		name string
		id   string
	}{
		{"empty", ""},
		{"forward slash", "a/b"},
		{"absolute path", "/etc/passwd"},
		{"nested id", "recovery/session-20260101-a1b2c3"},
		{"backslash", `a\b`},
		{"windows absolute", `C:\Users\dev\evil`},
		{"trailing slash", "session-20260101-a1b2c3/"},
		{"dotdot alone", ".."},
		{"dotdot prefix", "../outside"},
		{"dotdot embedded", "sub/../outside"},
		{"dotdot in name", "a..b"},
		{"dotdot suffix", "session.."},
		{"nul byte", "session\x00id"},
		{"leading nul", "\x00session"},
	}

	for _, tc := range rejects {
		t.Run(tc.name, func(t *testing.T) {
			got, err := JournalPath(tc.id)
			if err == nil {
				t.Fatalf("JournalPath(%q) = %q, want an error", tc.id, got)
			}
			if got != "" {
				t.Errorf("JournalPath(%q) returned path %q alongside error %v, want an empty path", tc.id, got, err)
			}
			if !strings.Contains(err.Error(), "recovery:") {
				t.Errorf("JournalPath(%q) error %q is not prefixed with the package name", tc.id, err)
			}
			// The same guard must sit on every entry point that takes an ID.
			if _, err := Open(tc.id); err == nil {
				t.Errorf("Open(%q) succeeded, want the same validation error", tc.id)
			}
			if _, err := Read(tc.id); err == nil {
				t.Errorf("Read(%q) succeeded, want the same validation error", tc.id)
			}
			if err := Delete(tc.id); err == nil {
				t.Errorf("Delete(%q) succeeded, want the same validation error", tc.id)
			}
		})
	}

	t.Run("accepts a realistic id", func(t *testing.T) {
		const id = "session-20260101-a1b2c3"
		got, err := JournalPath(id)
		if err != nil {
			t.Fatalf("JournalPath(%q): %v", id, err)
		}
		if want := filepath.Join(dir, id+".journal.jsonl"); got != want {
			t.Errorf("JournalPath(%q) = %q, want exactly %q", id, got, want)
		}
		if base := filepath.Base(got); base != id+".journal.jsonl" {
			t.Errorf("JournalPath(%q) basename = %q, want %q", id, base, id+".journal.jsonl")
		}
		if filepath.Dir(got) != dir {
			t.Errorf("JournalPath(%q) dir = %q, want DefaultDir %q", id, filepath.Dir(got), dir)
		}
		// JournalPath must not create anything at all.
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("JournalPath created %s (stat err = %v); it must not touch the file system", dir, err)
		}
	})

	t.Run("default dir is reported, not created", func(t *testing.T) {
		got, err := DefaultDir()
		if err != nil {
			t.Fatalf("DefaultDir(): %v", err)
		}
		if got != dir {
			t.Errorf("DefaultDir() = %q, want %q", got, dir)
		}
	})
}

// TestFsyncKindTruthTable pins the durability policy, which IS the asymmetry:
// of the ten kinds, exactly the six nothing else in the system holds are
// Sync()ed, and the four reconstructible or merely-informational ones (plus any
// unknown kind, which falls to the default arm) are not.
func TestFsyncKindTruthTable(t *testing.T) {
	cases := []struct {
		kind string
		want bool
	}{
		// The ten constants, exhaustively — the closed vocabulary.
		{RunKindStarted, false},         // reconstructible from the sidecar
		{RunKindTurnCommitted, false},   // the history file already fsynced it
		{RunKindSubagentStarted, false}, // nothing unrecoverable happened yet
		{RunKindSubagentStalled, false}, // the process is alive; the tool result it triggers is fsynced
		{RunKindToolResult, true},       // its absence makes the next request 400
		{RunKindSubagentFinished, true}, // the output lives only in a closure
		{RunKindTodos, true},            // the list is purely in memory
		{RunKindInterrupted, true},      // written at the moment of death
		{RunKindCrashed, true},          // written at the moment of death
		{RunKindFinished, true},         // tells "ended clean" from "killed"
		{"", false},                     // unknown kinds never pay an fsync
		{"bogus_kind", false},
		{"TOOL_RESULT", false}, // the switch is exact, not case-folded
	}

	var kinds []string
	var fsynced int
	for _, tc := range cases {
		if tc.kind == "" || tc.kind == "bogus_kind" || tc.kind == "TOOL_RESULT" {
			continue
		}
		kinds = append(kinds, tc.kind)
		if tc.want {
			fsynced++
		}
	}
	if len(kinds) != 10 {
		t.Fatalf("the table covers %d of the ten RunKind* constants, want all 10: %v", len(kinds), kinds)
	}
	if fsynced != 6 {
		t.Errorf("the table marks %d kinds fsynced, want 6", fsynced)
	}

	for _, tc := range cases {
		if got := fsyncKind(tc.kind); got != tc.want {
			t.Errorf("fsyncKind(%q) = %v, want %v", tc.kind, got, tc.want)
		}
	}
}

// TestReadMissingJournalIsNotAnError pins that "nothing recorded yet" is the
// normal case, not a failure: (nil, nil) — literally a nil slice — and, since
// Read is a read-only path, no file and no directory left behind.
func TestReadMissingJournalIsNotAnError(t *testing.T) {
	dir := jrnlDir(t)
	const id = "session-20260101-absent"

	got, err := Read(id)
	if err != nil {
		t.Fatalf("Read(%q) on a missing journal: %v", id, err)
	}
	if got != nil {
		t.Errorf("Read(%q) = %#v, want nil (a missing journal is (nil, nil), not an empty slice)", id, got)
	}
	if len(got) != 0 {
		t.Errorf("Read(%q) returned %d records, want 0", id, len(got))
	}
	path := filepath.Join(dir, id+".journal.jsonl")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("Read created %s (stat err = %v); a read must not create the journal", path, err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("Read created %s (stat err = %v); a read must not create the journal dir either", dir, err)
	}

	// An empty existing file is the same answer.
	jrnlWriteRaw(t, path, "")
	got, err = Read(id)
	if err != nil {
		t.Fatalf("Read on an empty journal: %v", err)
	}
	if got != nil {
		t.Errorf("Read on an empty journal = %#v, want nil", got)
	}

	// Foreign and blank lines are skipped exactly like torn ones, and the
	// records around them survive.
	jrnlWriteRaw(t, path,
		`{"seq":1,"kind":"run_started"}`+"\n"+
			"\n"+
			"   \n"+
			`not json at all`+"\n"+
			`{"seq":`+"\n"+
			`{"seq":2,"kind":"run_finished"}`+"\n")
	got, err = Read(id)
	if err != nil {
		t.Fatalf("Read with junk lines: %v", err)
	}
	if len(got) != 2 || got[0].Kind != RunKindStarted || got[1].Kind != RunKindFinished {
		t.Errorf("Read with junk lines returned %+v, want the two parseable records in order", got)
	}
}

// TestListOrdersNewestFirstAndNeverCreatesDir pins the enumerator: newest
// ModTime first (SessionID breaking exact ties, so the order is deterministic),
// journals only, correct Entry fields — and, crucially for a read-only command,
// an absent directory is an empty NON-nil slice with no directory created.
func TestListOrdersNewestFirstAndNeverCreatesDir(t *testing.T) {
	dir := jrnlDir(t)

	got, err := List()
	if err != nil {
		t.Fatalf("List() with an absent journal dir: %v", err)
	}
	if got == nil {
		t.Fatal("List() with an absent journal dir returned nil, want an empty non-nil slice")
	}
	if len(got) != 0 {
		t.Errorf("List() with an absent journal dir returned %d entries, want 0", len(got))
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("List created %s (stat err = %v); a read-only enumeration must never create the directory", dir, err)
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("MkdirAll(%s): %v", dir, err)
	}

	now := time.Now()
	const (
		newest  = "session-20260102-zzzzzz" // -30m
		tieMid1 = "session-20260101-bbbbbb" // -1h, ties with tieMid2
		tieMid2 = "session-20260101-cccccc" // -1h
		oldest  = "session-20260101-aaaaaa" // -5h
	)
	mod := map[string]time.Time{
		newest:  now.Add(-30 * time.Minute),
		tieMid1: now.Add(-time.Hour),
		tieMid2: now.Add(-time.Hour),
		oldest:  now.Add(-5 * time.Hour),
	}
	sizes := map[string]int64{}
	for id, when := range mod {
		path := filepath.Join(dir, id+".journal.jsonl")
		content := fmt.Sprintf(`{"seq":1,"kind":"run_started","session_id":%q}`+"\n", id)
		jrnlWriteRaw(t, path, content)
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatalf("Chtimes(%s): %v", path, err)
		}
		sizes[id] = int64(len(content))
	}

	// Noise that must never surface: a foreign extension, a bare name, and a
	// DIRECTORY wearing the journal suffix.
	jrnlWriteRaw(t, filepath.Join(dir, "notes.txt"), "not a journal\n")
	jrnlWriteRaw(t, filepath.Join(dir, "session-20260103-nested"), "not a journal either\n")
	if err := os.MkdirAll(filepath.Join(dir, "session-20260104-dir.journal.jsonl"), 0o700); err != nil {
		t.Fatalf("MkdirAll(dir entry): %v", err)
	}

	got, err = List()
	if err != nil {
		t.Fatalf("List(): %v", err)
	}
	wantOrder := []string{newest, tieMid1, tieMid2, oldest}
	if len(got) != len(wantOrder) {
		t.Fatalf("List returned %d entries, want %d: %v", len(got), len(wantOrder), entryIDs(got))
	}
	for i, id := range wantOrder {
		if got[i].SessionID != id {
			t.Errorf("entry %d: SessionID = %q, want %q (order was %v, want newest-first with SessionID tie-breaking)", i, got[i].SessionID, id, entryIDs(got))
		}
		if want := filepath.Join(dir, id+".journal.jsonl"); got[i].Path != want {
			t.Errorf("entry %d: Path = %q, want %q", i, got[i].Path, want)
		}
		if got[i].Size != sizes[id] {
			t.Errorf("entry %d: Size = %d, want %d", i, got[i].Size, sizes[id])
		}
		if !got[i].ModTime.Equal(mod[id]) {
			t.Errorf("entry %d: ModTime = %v, want %v", i, got[i].ModTime, mod[id])
		}
	}
	if !got[0].ModTime.After(got[len(got)-1].ModTime) {
		t.Errorf("List is not newest-first: %v then %v", got[0].ModTime, got[len(got)-1].ModTime)
	}
}

func entryIDs(entries []Entry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.SessionID
	}
	return out
}

// TestPruneRemovesJournalsOlderThanOldestKept pins the retention boundary
// without waiting 30 days: OldestKept is a var precisely so it can be shrunk
// here (defer-restore, plus OldestKeptDuration reading the same var). An aged
// journal goes, a fresh one stays, the count says exactly how many went, and an
// absent directory is (0, nil) without creating anything.
func TestPruneRemovesJournalsOlderThanOldestKept(t *testing.T) {
	dir := jrnlDir(t)

	orig := OldestKept
	defer func() { OldestKept = orig }()
	OldestKept = time.Hour
	if got := OldestKeptDuration(); got != time.Hour {
		t.Errorf("OldestKeptDuration() = %v, want the shrunk OldestKept (time.Hour)", got)
	}

	// Nothing pruned, nothing created, no error.
	if n, err := Prune(); n != 0 || err != nil {
		t.Errorf("Prune() with an absent journal dir = (%d, %v), want (0, nil)", n, err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("Prune created %s (stat err = %v); it must not create the directory", dir, err)
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("MkdirAll(%s): %v", dir, err)
	}
	const (
		aged  = "session-20260101-aged00"
		fresh = "session-20260102-fresh0"
	)
	agedPath := filepath.Join(dir, aged+".journal.jsonl")
	freshPath := filepath.Join(dir, fresh+".journal.jsonl")
	jrnlWriteRaw(t, agedPath, `{"seq":1,"kind":"run_finished"}`+"\n")
	jrnlWriteRaw(t, freshPath, `{"seq":1,"kind":"run_started"}`+"\n")

	old := time.Now().Add(-30 * time.Hour) // well past the shrunk OldestKept
	if err := os.Chtimes(agedPath, old, old); err != nil {
		t.Fatalf("Chtimes(%s): %v", agedPath, err)
	}

	n, err := Prune()
	if err != nil {
		t.Fatalf("Prune(): %v", err)
	}
	if n != 1 {
		t.Errorf("Prune() removed %d journals, want 1", n)
	}
	if _, err := os.Stat(agedPath); !os.IsNotExist(err) {
		t.Errorf("the aged journal %s survived Prune (stat err = %v)", agedPath, err)
	}
	if _, err := os.Stat(freshPath); err != nil {
		t.Errorf("the fresh journal %s was removed: %v", freshPath, err)
	}
	if content := jrnlReadRaw(t, freshPath); !strings.Contains(content, RunKindStarted) {
		t.Errorf("the fresh journal's content changed: %q", content)
	}

	// A second pass has nothing left to do.
	if n, err := Prune(); n != 0 || err != nil {
		t.Errorf("the second Prune() = (%d, %v), want (0, nil)", n, err)
	}

	// List no longer reports the pruned one.
	entries, err := List()
	if err != nil {
		t.Fatalf("List() after Prune: %v", err)
	}
	if ids := entryIDs(entries); len(ids) != 1 || ids[0] != fresh {
		t.Errorf("List() after Prune = %v, want just [%s]", ids, fresh)
	}
}

// TestNilJournalAndZeroValueAreSafe pins that a session without a journal —
// never opened, or one whose Open failed — behaves exactly as it did before
// journals existed: every accessor is a guard, every write is a nil no-op, and
// nothing is created.
func TestNilJournalAndZeroValueAreSafe(t *testing.T) {
	dir := jrnlDir(t)

	var nilj *Journal
	if err := nilj.Append(Record{Kind: RunKindTodos, Todos: []TodoState{{Text: "x"}}}); err != nil {
		t.Errorf("(*Journal)(nil).Append() = %v, want nil", err)
	}
	if got := nilj.Path(); got != "" {
		t.Errorf("(*Journal)(nil).Path() = %q, want \"\"", got)
	}
	if got := nilj.LastSeq(); got != 0 {
		t.Errorf("(*Journal)(nil).LastSeq() = %d, want 0", got)
	}
	if err := nilj.Close(); err != nil {
		t.Errorf("(*Journal)(nil).Close() = %v, want nil", err)
	}

	// A zero-value handle has no descriptor: Append must be a no-op that neither
	// counts nor writes, and Close must not fail on a nil file.
	zero := &Journal{}
	if err := zero.Append(Record{Kind: RunKindToolResult, ToolCallID: "call_x"}); err != nil {
		t.Errorf("(&Journal{}).Append() = %v, want nil", err)
	}
	if got := zero.LastSeq(); got != 0 {
		t.Errorf("(&Journal{}).Append() advanced LastSeq to %d, want 0 (nothing was written)", got)
	}
	if got := zero.Path(); got != "" {
		t.Errorf("(&Journal{}).Path() = %q, want \"\"", got)
	}
	if err := zero.Close(); err != nil {
		t.Errorf("(&Journal{}).Close() = %v, want nil", err)
	}

	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the nil/zero handle paths created %s (stat err = %v)", dir, err)
	}
}

// TestJournalCloseIsIdempotentAndBlocksAppends pins that the two closers (the
// exit-time checkpoint and the signal watcher) can both run: the second Close
// is nil, not "file already closed", and an Append afterwards is a silent no-op
// rather than a panic or a write to a dead fd.
func TestJournalCloseIsIdempotentAndBlocksAppends(t *testing.T) {
	jrnlDir(t)
	const id = "session-20260101-close0"

	j, err := Open(id)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := j.Append(Record{Kind: RunKindInterrupted, Err: "sigterm"}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	path := j.Path()
	sizeBefore := jrnlSize(t, path)

	if err := j.Close(); err != nil {
		t.Fatalf("first Close(): %v", err)
	}
	if err := j.Close(); err != nil {
		t.Errorf("second Close() = %v, want nil (Close must be idempotent)", err)
	}

	// Append after Close must not panic, must not error, and must write nothing.
	if err := j.Append(Record{Kind: RunKindCrashed, Err: "panic after shutdown"}); err != nil {
		t.Errorf("Append after Close() = %v, want nil", err)
	}
	if got := jrnlSize(t, path); got != sizeBefore {
		t.Errorf("Append after Close grew the journal from %d to %d bytes; it must write nothing", sizeBefore, got)
	}
	if got := j.LastSeq(); got != 1 {
		t.Errorf("LastSeq() after a blocked Append = %d, want 1", got)
	}

	got, err := Read(id)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(got) != 1 || got[0].Kind != RunKindInterrupted {
		t.Errorf("Read after Close = %+v, want exactly the one interrupted record", got)
	}

	// A new handle on the same session still works and still continues the Seq.
	j2, err := Open(id)
	if err != nil {
		t.Fatalf("Open after Close: %v", err)
	}
	defer func() { _ = j2.Close() }()
	if got := j2.LastSeq(); got != 1 {
		t.Errorf("LastSeq() on reopen = %d, want 1", got)
	}
	if err := j2.Append(Record{Kind: RunKindStarted, WorkingDir: "/srv/app"}); err != nil {
		t.Fatalf("Append on the reopened handle: %v", err)
	}
	got, err = Read(id)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(got) != 2 || got[1].Seq != 2 {
		t.Errorf("Read after the reopen+append = %+v, want 2 records with the last at Seq 2", got)
	}
}

// TestOpenJournalFileModesArePrivate pins that a journal — which carries tool
// output, subagent transcripts and todo text — is private to the user: the
// directory Open creates is 0700 and the journal file itself is 0600, asserted
// on the raw mode bits from the inode, not on Go's FileMode abstraction alone.
//
// syscall.Stat_t is POSIX-only; the package's tests run on Linux and macOS
// (CI's test job is ubuntu-latest), and this skips on anything else.
func TestOpenJournalFileModesArePrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits do not exist on windows")
	}
	dir := jrnlDir(t)
	const id = "session-20260101-modes0"

	j, err := Open(id)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := j.Append(Record{Kind: RunKindToolResult, Result: "secret output"}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	defer func() { _ = j.Close() }()

	modeOf := func(t *testing.T, path string) fs.FileMode {
		t.Helper()
		var st syscall.Stat_t
		if err := syscall.Stat(path, &st); err != nil {
			t.Fatalf("Stat(%s): %v", path, err)
		}
		return fs.FileMode(st.Mode & 0o777)
	}

	if got := modeOf(t, dir); got != 0o700 {
		t.Errorf("journal dir mode = %#o, want 0700", got)
	}
	if got := modeOf(t, j.Path()); got != 0o600 {
		t.Errorf("journal file mode = %#o, want 0600", got)
	}
	// Go's own view must agree (and must not report a set-user-id or group/world
	// bit to the rest of the program).
	fi, err := os.Stat(j.Path())
	if err != nil {
		t.Fatalf("os.Stat: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("os.Stat().Mode().Perm() = %#o, want 0600", perm)
	}
	if !fi.Mode().IsRegular() {
		t.Errorf("the journal is not a regular file: %v", fi.Mode())
	}

	// Reopening an existing journal must not widen the modes either.
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	j2, err := Open(id)
	if err != nil {
		t.Fatalf("Open (second): %v", err)
	}
	defer func() { _ = j2.Close() }()
	if got := modeOf(t, j2.Path()); got != 0o600 {
		t.Errorf("journal file mode after reopen = %#o, want 0600", got)
	}
}

// TestConcurrentAppendsWriteWholeLines pins the two claims of the mutex +
// single-Write append design: goroutine safety (this must pass `go test -race`)
// and per-line atomicity — 80 concurrent appends produce 80 whole, parseable
// lines with 80 distinct, consecutive Seq values, and not one half-object.
func TestConcurrentAppendsWriteWholeLines(t *testing.T) {
	jrnlDir(t)
	const id = "session-20260101-race000"
	const writers, perWriter = 16, 5
	const total = writers * perWriter

	j, err := Open(id)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				rec := Record{
					Kind:       RunKindToolResult,
					SessionID:  id,
					ToolCallID: fmt.Sprintf("call-%02d-%d", w, i),
					ToolName:   "bash",
					Result:     strings.Repeat("x", 4096),
					Err:        "exit status 1",
				}
				if err := j.Append(rec); err != nil {
					t.Errorf("Append from writer %d record %d: %v", w, i, err)
				}
			}
		}(w)
	}
	wg.Wait()

	if got := j.LastSeq(); got != total {
		t.Errorf("LastSeq() after %d concurrent appends = %d, want %d", total, got, total)
	}
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	path := j.Path()

	// Every line is whole: the file ends in a newline, has exactly `total`
	// lines, and each one starts with '{' and ends with '}'.
	raw := jrnlReadRaw(t, path)
	if !strings.HasSuffix(raw, "\n") {
		t.Error("the journal does not end with a newline after concurrent appends")
	}
	if n := strings.Count(raw, "\n"); n != total {
		t.Errorf("the journal has %d newlines, want %d (one whole line per record)", n, total)
	}
	lines := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")
	if len(lines) != total {
		t.Fatalf("the journal has %d lines, want %d", len(lines), total)
	}
	for i, line := range lines {
		if !strings.HasPrefix(line, "{") || !strings.HasSuffix(line, "}") {
			t.Fatalf("line %d is not a whole JSON object (interleaved write): %.80q...", i+1, line)
		}
		var probe Record
		if err := json.Unmarshal([]byte(line), &probe); err != nil {
			t.Fatalf("line %d does not parse: %v", i+1, err)
		}
	}

	// Read sees exactly `total` records whose Seq values are distinct and
	// consecutive — no reuse, no gap, whatever the interleaving was.
	got, err := Read(id)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(got) != total {
		t.Fatalf("Read returned %d records, want %d", len(got), total)
	}
	seen := make(map[int64]bool, total)
	min, max := got[0].Seq, got[0].Seq
	payload := make(map[string]bool, total)
	for _, r := range got {
		if seen[r.Seq] {
			t.Errorf("Seq %d appears more than once (record: %+v)", r.Seq, r)
		}
		seen[r.Seq] = true
		if r.Seq < min {
			min = r.Seq
		}
		if r.Seq > max {
			max = r.Seq
		}
		if r.Kind != RunKindToolResult || len(r.Result) != 4096 {
			t.Errorf("record %+v lost fields under concurrency", r)
		}
		if r.ToolCallID != "" {
			payload[r.ToolCallID] = true
		}
	}
	if len(seen) != total {
		t.Errorf("got %d distinct Seq values, want %d", len(seen), total)
	}
	if span := max - min + 1; span != total {
		t.Errorf("Seq values %d..%d span %d, want exactly %d (a set of %d consecutive integers)", min, max, span, total, total)
	}
	if len(payload) != total {
		t.Errorf("only %d distinct tool_call_ids survived, want %d", len(payload), total)
	}
}

// TestHistoryPathForFirstRecordOnly pins the one function that turns a journal
// back into a resume: it reports the history file the run claimed to be writing,
// and it reports it ONLY when the first record actually says so.
//
// Every ("", false) case exists because a guessed path is worse than no path: a
// caller that invented one would append a resumed run to somebody else's
// history, so an uncertain answer must be reported as no answer.
func TestHistoryPathForFirstRecordOnly(t *testing.T) {
	dir := jrnlDir(t)
	const id = "session-20260101-hp"
	const hist = "/home/dev/.local/share/late/sessions/session-20260101-hist.json"

	path := filepath.Join(dir, id+journalSuffix)
	started := `{"seq":1,"kind":"run_started","session_id":"` + id +
		`","working_dir":"/work","history_path":"` + hist + `","history_len":7}` + "\n"

	t.Run("first record is a run_started that names the file", func(t *testing.T) {
		jrnlWriteRaw(t, path, started)
		got, ok := HistoryPathFor(id)
		if !ok || got != hist {
			t.Errorf("HistoryPathFor() = (%q, %v), want (%q, true)", got, ok, hist)
		}
	})

	t.Run("an old journal without the field is not-ok", func(t *testing.T) {
		// The record must still DECODE — the omitempty tag is what keeps a
		// pre-field journal readable rather than corrupt — but "predates
		// history_path" is an absent answer, not the empty path a caller might
		// go on to join or create.
		jrnlWriteRaw(t, path,
			`{"seq":1,"kind":"run_started","session_id":"`+id+`","working_dir":"/work","history_len":7}`+"\n")
		recs, err := Read(id)
		if err != nil {
			t.Fatalf("Read(%q): %v", id, err)
		}
		if len(recs) != 1 {
			t.Fatalf("Read(%q) = %d records, want 1", id, len(recs))
		}
		if recs[0].HistoryPath != "" {
			t.Errorf("HistoryPath = %q, want the zero value for a journal written before the field existed", recs[0].HistoryPath)
		}
		if recs[0].WorkingDir != "/work" || recs[0].HistoryLen != 7 {
			t.Errorf("the old record lost its own fields: %+v", recs[0])
		}
		if got, ok := HistoryPathFor(id); ok || got != "" {
			t.Errorf("HistoryPathFor() = (%q, %v), want (\"\", false) when the journal predates the field", got, ok)
		}
	})

	t.Run("a run_started with an empty history_path is not-ok", func(t *testing.T) {
		// A run that had not chosen a history file yet writes "" (and omits the
		// key); reading it back must not become ok=true with a path of "".
		jrnlWriteRaw(t, path,
			`{"seq":1,"kind":"run_started","session_id":"`+id+`","working_dir":"/work","history_path":"","history_len":0}`+"\n")
		if got, ok := HistoryPathFor(id); ok || got != "" {
			t.Errorf("HistoryPathFor() = (%q, %v), want (\"\", false)", got, ok)
		}
	})

	// None of the shapes below proves which file the run was writing.
	for _, tc := range []struct {
		name    string
		content string
	}{
		{"empty journal", ""},
		{"torn first line with no terminating newline",
			`{"seq":1,"kind":"run_started","history_path":"` + hist + `"`},
		{"blank line before the record",
			"\n" + `{"seq":1,"kind":"run_started","history_path":"` + hist + `"}` + "\n"},
		{"unparseable first line",
			`{"seq":1,"kind":"run_started","history_path":` + "\n" +
				`{"seq":2,"kind":"run_started","history_path":"` + hist + `"}` + "\n"},
		{"first record is not run_started",
			`{"seq":1,"kind":"tool_result","tool_call_id":"c1","history_path":"` + hist + `"}` + "\n" +
				`{"seq":2,"kind":"run_started","history_path":"` + hist + `"}` + "\n"},
		{"run_started only arrives later in the file",
			`{"seq":1,"kind":"turn_committed","tool_call_ids":["c1"]}` + "\n" +
				`{"seq":2,"kind":"run_started","history_path":"` + hist + `"}` + "\n"},
		{"first line runs past the head window",
			`{"seq":1,"kind":"run_started","history_path":"` + hist + `","output":"` +
				strings.Repeat("x", historyHeadBytes) + `"}` + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jrnlWriteRaw(t, path, tc.content)
			if got, ok := HistoryPathFor(id); ok || got != "" {
				t.Errorf("HistoryPathFor() = (%q, %v), want (\"\", false)", got, ok)
			}
		})
	}

	t.Run("an unsafe session ID never reaches the filesystem", func(t *testing.T) {
		// JournalPath is the validator, and HistoryPathFor inherits its
		// refusals by calling it instead of interpolating the ID itself.
		for _, bad := range []string{"", "../escape", "a/b", `a\b`, "..", "a\x00b", "."} {
			if got, ok := HistoryPathFor(bad); ok || got != "" {
				t.Errorf("HistoryPathFor(%q) = (%q, %v), want (\"\", false)", bad, got, ok)
			}
		}
	})
}

// TestHistoryPathForMissingJournalIsNotAnErrorAndCreatesNothing covers the most
// common call: `late recover` asking about a session that never journalled.
func TestHistoryPathForMissingJournalIsNotAnErrorAndCreatesNothing(t *testing.T) {
	dir := jrnlDir(t)

	got, ok := HistoryPathFor("session-that-never-ran")
	if ok || got != "" {
		t.Errorf("HistoryPathFor() = (%q, %v), want (\"\", false) for a journal that does not exist", got, ok)
	}
	// A read-only query must not leave a data-dir subdirectory behind.
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("HistoryPathFor created %s (stat err = %v)", dir, err)
	}
}

// TestHistoryPathForReadsOnlyTheHead writes a journal far larger than the head
// window in which the FIRST record is the run_started and a SECOND one sits far
// later carrying a different path. Getting the first path back from a file the
// size of a real session's is the assertion: the function cannot have needed —
// and must not have spent time on — anything past the head, and it must not be
// taken in by a later run_started.
func TestHistoryPathForReadsOnlyTheHead(t *testing.T) {
	jrnlDir(t)
	const id = "session-20260101-big"
	const first = "/data/sessions/first.json"
	const later = "/data/sessions/later-wrong.json"

	j, err := Open(id)
	if err != nil {
		t.Fatalf("Open(%q): %v", id, err)
	}
	if err := j.Append(Record{
		Kind: RunKindStarted, WorkingDir: "/work", HistoryPath: first, HistoryLen: 3,
	}); err != nil {
		t.Fatalf("Append run_started: %v", err)
	}
	const records = 200
	for i := 0; i < records; i++ {
		rec := Record{
			Kind:       RunKindToolResult,
			ToolCallID: fmt.Sprintf("call-%03d", i),
			ToolName:   "bash",
			Result:     strings.Repeat("r", 512),
		}
		if i == records/2 {
			rec = Record{Kind: RunKindStarted, WorkingDir: "/other", HistoryPath: later, HistoryLen: i}
		}
		if err := j.Append(rec); err != nil {
			t.Fatalf("Append record %d: %v", i, err)
		}
	}
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if size := jrnlSize(t, j.Path()); size <= historyHeadBytes {
		t.Fatalf("journal is %d bytes, want well over the %d-byte head window for this test to mean anything",
			size, historyHeadBytes)
	}
	got, ok := HistoryPathFor(id)
	if !ok || got != first {
		t.Errorf("HistoryPathFor() = (%q, %v), want (%q, true): the first record is the answer, and the tail must not be consulted",
			got, ok, first)
	}
}
