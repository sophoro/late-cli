package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"late/internal/recovery"
)

// runRecover drives handleRecoverCommand the way main() does and hands back the
// exit code plus both streams separately — the split IS the contract under test
// (stdout is the report, stderr is the explanation of a mistake), so a helper
// that merged them would hide exactly the bugs this file looks for.
func runRecover(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = handleRecoverCommand(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

// recoverDir points recovery.DefaultDir at a fresh, deliberately NOT-YET-CREATED
// directory inside the caller's temp dir and restores the var on cleanup — the
// seam pattern of injectSessionDir (main_test.go:107) and of internal/recovery's
// own jrnlDir. Every case here calls it first, so no test can write under the
// real data dir. Leaving the directory absent is on purpose: it lets the empty
// case also pin that the read-only paths never create it.
func recoverDir(t *testing.T) string {
	t.Helper()

	dir := t.TempDir() + "/recovery"
	orig := recovery.DefaultDir
	recovery.DefaultDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { recovery.DefaultDir = orig })

	return dir
}

// recoverSeed lays a journal down through the real writer (recovery.Open +
// Append, so Seq and the JSONL shape are the production ones) and returns the
// journal path. Timestamps are supplied by the caller rather than stamped by
// Append: the tests assert on the rendered "last ts", which must not depend on
// the wall clock.
func recoverSeed(t *testing.T, id string, recs ...recovery.Record) string {
	t.Helper()

	j, err := recovery.Open(id)
	if err != nil {
		t.Fatalf("Open(%q): %v", id, err)
	}
	for _, r := range recs {
		if r.SessionID == "" {
			r.SessionID = id
		}
		if err := j.Append(r); err != nil {
			t.Fatalf("Append(%s): %v", r.Kind, err)
		}
	}
	if err := j.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	path, err := recovery.JournalPath(id)
	if err != nil {
		t.Fatalf("JournalPath(%q): %v", id, err)
	}
	return path
}

// recoverMidTurnJournal is the shape a kill -9 leaves behind: a run that started
// with a goal and a working dir, committed a three-call turn, answered ONE of
// those calls, finished a subagent, snapshotted its todos, and never wrote
// run_finished. Two calls are therefore dangling.
func recoverMidTurnJournal(t *testing.T, id string) string {
	t.Helper()
	return recoverSeed(t, id,
		recovery.Record{Kind: recovery.RunKindStarted, Seq: 0, TS: "2026-01-01T10:00:00Z",
			WorkingDir: "/home/dev/project", Goal: "fix the flaky test", HistoryLen: 4},
		recovery.Record{Kind: recovery.RunKindTurnCommitted, TS: "2026-01-01T10:05:00Z", Turn: 3,
			ToolCallIDs: []string{"call_alpha", "call_beta", "call_gamma"}},
		recovery.Record{Kind: recovery.RunKindToolResult, TS: "2026-01-01T10:06:00Z",
			ToolCallID: "call_alpha", ToolName: "bash", Result: "exit 0", Err: "exit status 1"},
		recovery.Record{Kind: recovery.RunKindSubagentFinished, TS: "2026-01-01T10:08:00Z",
			ChildID: "child-1", AgentType: "researcher", Output: "done"},
		recovery.Record{Kind: recovery.RunKindTodos, TS: "2026-01-01T10:09:00Z",
			Todos: []recovery.TodoState{{Text: "write the fix", Done: true}, {Text: "run the suite"}}},
	)
}

// TestRecoverListEmpty pins the empty state: the exact sentence, exit 0 (a
// machine whose sessions all ended well is not a failure), and nothing on
// stderr. It also pins that a listing on a machine that never journalled does
// not CREATE the directory — the read-only rule.
func TestRecoverListEmpty(t *testing.T) {
	dir := recoverDir(t)

	code, stdout, stderr := runRecover(t)
	if code != 0 {
		t.Fatalf("bare `late recover` on an empty dir: code = %d, want 0 (stderr %q)", code, stderr)
	}
	if strings.TrimSpace(stdout) != "No recovery journals found." {
		t.Errorf("stdout = %q, want the empty-listing sentence", stdout)
	}
	if stderr != "" {
		t.Errorf("stderr = %q, want nothing", stderr)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("listing created %s (err %v); a read-only command must not", dir, err)
	}

	// `list` spelled out behaves identically.
	code, stdout, stderr = runRecover(t, "list")
	if code != 0 || strings.TrimSpace(stdout) != "No recovery journals found." {
		t.Errorf("list: code = %d stdout = %q (stderr %q)", code, stdout, stderr)
	}
}

// TestRecoverListShowsRows pins the row contract: one line per journal with its
// session id, rendered last ts, the three counters, and a CRASHED marker for the
// journal that has no run_finished record — plus newest-first ordering and the
// trailing count.
func TestRecoverListShowsRows(t *testing.T) {
	recoverDir(t)
	recoverMidTurnJournal(t, "session-20260101-crashed")
	clean := recoverSeed(t, "session-20260102-clean",
		recovery.Record{Kind: recovery.RunKindStarted, TS: "2026-01-02T09:00:00Z", WorkingDir: "/home/dev/other"},
		recovery.Record{Kind: recovery.RunKindFinished, TS: "2026-01-02T09:30:00Z"},
	)
	// Age the clean journal so newest-first is a real assertion and not a
	// side effect of seeding order.
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(clean, old, old); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	code, stdout, stderr := runRecover(t, "list")
	if code != 0 {
		t.Fatalf("code = %d, want 0 (stderr %q)", code, stderr)
	}
	if stderr != "" {
		t.Errorf("stderr = %q, want nothing", stderr)
	}
	for _, want := range []string{
		"session-20260101-crashed",
		"CRASHED",
		"2026-01-01 10:09:00", // the last record's ts, rendered
		"turns=1",
		"tool-results=1",
		"subagents=1",
		"session-20260102-clean",
		"2 journal(s), 1 crashed",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("listing is missing %q:\n%s", want, stdout)
		}
	}
	crashedRow, cleanRow := strings.Index(stdout, "session-20260101-crashed"), strings.Index(stdout, "session-20260102-clean")
	if crashedRow > cleanRow {
		t.Errorf("not newest-first (crashed at %d, clean at %d):\n%s", crashedRow, cleanRow, stdout)
	}
	// The clean journal must not carry the marker.
	for _, line := range strings.Split(stdout, "\n") {
		if strings.Contains(line, "session-20260102-clean") && strings.Contains(line, "CRASHED") {
			t.Errorf("a clean journal is marked CRASHED: %q", line)
		}
	}
}

// TestRecoverShowMidTurn pins the digest of a mid-turn death: the progress
// counters, the dangling calls stated as committed-but-never-answered, the todo
// checklist, and the one actionable line naming the recorded working dir and the
// number of tool results a resume would synthesise.
func TestRecoverShowMidTurn(t *testing.T) {
	recoverDir(t)
	recoverMidTurnJournal(t, "session-20260101-crashed")

	code, stdout, stderr := runRecover(t, "show", "session-20260101-crashed")
	if code != 0 {
		t.Fatalf("code = %d, want 0 (stderr %q)", code, stderr)
	}
	if stderr != "" {
		t.Errorf("stderr = %q, want nothing", stderr)
	}
	for _, want := range []string{
		"recovery report: session session-20260101-crashed",
		"fix the flaky test",
		"/home/dev/project",
		"started      2026-01-01 10:00:00 (resumed from 4 message(s))",
		"last         2026-01-01 10:09:00 (seq 5)",
		"WITHOUT a clean end",
		"turns committed    1",
		"tool results       1",
		"subagents finished 1",
		"name  bash",
		"error exit status 1",
		// The finding, in plain words: these calls are in the history and have
		// no result, so the next request is a 400.
		"dangling tool calls (2) — committed to the history, never answered:",
		"- call_beta",
		"- call_gamma",
		"[x] write the fix",
		"[ ] run the suite",
		"RECOVERY ADVICE",
		`Run "late -recover" in /home/dev/project to resume this session with 2 synthesised tool result(s).`,
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("digest is missing %q:\n%s", want, stdout)
		}
	}
	// call_alpha was answered, so it must not appear as dangling.
	if strings.Contains(stdout, "- call_alpha") {
		t.Errorf("an answered call is listed as dangling:\n%s", stdout)
	}
}

// TestRecoverShowCleanJournal pins the other half of the advice block: a journal
// that ended cleanly is told to clear itself, not to resume.
func TestRecoverShowCleanJournal(t *testing.T) {
	recoverDir(t)
	recoverSeed(t, "session-20260102-clean",
		recovery.Record{Kind: recovery.RunKindStarted, TS: "2026-01-02T09:00:00Z", WorkingDir: "/home/dev/other"},
		recovery.Record{Kind: recovery.RunKindFinished, TS: "2026-01-02T09:30:00Z"},
	)

	code, stdout, _ := runRecover(t, "show", "session-20260102-clean")
	if code != 0 {
		t.Fatalf("code = %d, want 0", code)
	}
	if !strings.Contains(stdout, "cleanly (run_finished recorded)") {
		t.Errorf("no clean-end line:\n%s", stdout)
	}
	if !strings.Contains(stdout, `late recover clear session-20260102-clean`) {
		t.Errorf("no clear advice for a clean journal:\n%s", stdout)
	}
	if strings.Contains(stdout, "late -recover") {
		t.Errorf("a clean journal is told to resume:\n%s", stdout)
	}
}

// TestRecoverShowJSON pins the machine surface: exactly one indented document on
// stdout with schema_version 1 first, nothing on stderr, and a body that
// unmarshals back into recovery.Report carrying the SAME dangling set.
func TestRecoverShowJSON(t *testing.T) {
	recoverDir(t)
	recoverMidTurnJournal(t, "session-20260101-crashed")

	code, stdout, stderr := runRecover(t, "show", "session-20260101-crashed", "--json")
	if code != 0 {
		t.Fatalf("code = %d, want 0 (stderr %q)", code, stderr)
	}
	if stderr != "" {
		t.Errorf("stderr = %q, want nothing (--json prints the document and nothing else)", stderr)
	}
	if !strings.HasPrefix(stdout, "{\n  \"schema_version\": 1,") {
		t.Errorf("document does not open with schema_version 1:\n%s", stdout)
	}
	if !strings.HasSuffix(stdout, "}\n") {
		t.Errorf("document must end with a newline after the closing brace:\n%q", stdout)
	}

	var rep recovery.Report
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("unmarshal into recovery.Report: %v\n%s", err, stdout)
	}
	if rep.SessionID != "session-20260101-crashed" {
		t.Errorf("session_id = %q", rep.SessionID)
	}
	if got, want := strings.Join(rep.DanglingToolCalls, ","), "call_beta,call_gamma"; got != want {
		t.Errorf("dangling_tool_calls = %q, want %q", got, want)
	}
	if rep.EndedCleanly || rep.TurnsCommitted != 1 || rep.ToolResultsRecorded != 1 || rep.SubagentsFinished != 1 {
		t.Errorf("counters round-tripped wrong: %+v", rep)
	}
	if rep.LastToolName != "bash" || rep.LastToolErr != "exit status 1" {
		t.Errorf("last tool round-tripped wrong: %+v", rep)
	}
	// repaired_count is a fact about a history handed to Repair, so a diagnostic
	// that repairs nothing must report zero.
	if !strings.Contains(stdout, `"repaired_count": 0`) {
		t.Errorf("repaired_count must stay 0 (this command never repairs):\n%s", stdout)
	}
}

// TestRecoverShowRepairPlansWithoutWriting pins the read-only rule where it is
// most tempting: --repair prints what WOULD be synthesised, says it wrote
// nothing, and leaves the journal byte-for-byte unchanged with no new files in
// the directory.
func TestRecoverShowRepairPlansWithoutWriting(t *testing.T) {
	dir := recoverDir(t)
	path := recoverMidTurnJournal(t, "session-20260101-crashed")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	code, stdout, stderr := runRecover(t, "show", "session-20260101-crashed", "--repair")
	if code != 0 {
		t.Fatalf("code = %d, want 0 (stderr %q)", code, stderr)
	}
	for _, want := range []string{
		"NOTHING WRITTEN",
		"would synthesise 2 tool result(s)",
		"call_beta",
		"call_gamma",
		recovery.CrashedToolCallNote,
		`Run "late -recover" in /home/dev/project`,
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("repair plan is missing %q:\n%s", want, stdout)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile after: %v", err)
	}
	if string(after) != string(before) {
		t.Errorf("--repair edited the journal:\nbefore %q\nafter  %q", before, after)
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	if len(ents) != 1 {
		t.Errorf("--repair left %d entries in %s, want the one journal", len(ents), dir)
	}
}

// TestRecoverClearRemoves pins that clear deletes the journal, confirms with the
// path it removed, and that a second clear of the same id is an error rather
// than a confident "cleared" for an id that never had one.
func TestRecoverClearRemoves(t *testing.T) {
	recoverDir(t)
	path := recoverMidTurnJournal(t, "session-20260101-crashed")

	code, stdout, stderr := runRecover(t, "clear", "session-20260101-crashed")
	if code != 0 {
		t.Fatalf("code = %d, want 0 (stderr %q)", code, stderr)
	}
	if !strings.Contains(stdout, "Removed recovery journal for session \"session-20260101-crashed\"") ||
		!strings.Contains(stdout, path) {
		t.Errorf("confirmation missing the id or the path:\n%s", stdout)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("journal still exists after clear (err %v)", err)
	}

	// Second clear: the id is now meaningless, and silence-would-succeed is how
	// a typo is never discovered.
	code, stdout, stderr = runRecover(t, "clear", "session-20260101-crashed")
	if code != 1 {
		t.Fatalf("second clear: code = %d, want 1 (stdout %q)", code, stdout)
	}
	if stdout != "" {
		t.Errorf("a failed clear wrote to stdout: %q", stdout)
	}
	if !strings.Contains(stderr, "no recovery journal") {
		t.Errorf("stderr = %q, want the reason", stderr)
	}
}

// TestRecoverPruneAged pins that prune removes the aged journal, keeps the young
// one, and prints both the count and the retention window it applied.
func TestRecoverPruneAged(t *testing.T) {
	recoverDir(t)
	aged := recoverSeed(t, "session-20250101-old",
		recovery.Record{Kind: recovery.RunKindStarted, TS: "2025-01-01T09:00:00Z"},
		recovery.Record{Kind: recovery.RunKindFinished, TS: "2025-01-01T09:30:00Z"},
	)
	fresh := recoverMidTurnJournal(t, "session-20260101-crashed")
	// Age it past the window with the mtime, which is exactly what Prune ages on
	// — no need to move the package's OldestKept var.
	old := time.Now().Add(-recovery.OldestKeptDuration() - 24*time.Hour)
	if err := os.Chtimes(aged, old, old); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	code, stdout, stderr := runRecover(t, "prune")
	if code != 0 {
		t.Fatalf("code = %d, want 0 (stderr %q)", code, stderr)
	}
	if !strings.Contains(stdout, "Removed 1 recovery journal(s)") {
		t.Errorf("count missing:\n%s", stdout)
	}
	if !strings.Contains(stdout, "30d") {
		t.Errorf("the retention window is not printed:\n%s", stdout)
	}
	if _, err := os.Stat(aged); !os.IsNotExist(err) {
		t.Errorf("the aged journal survived prune (err %v)", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Errorf("the young journal was pruned: %v", err)
	}
}

// TestRecoverUsageErrors pins the usage surface: help on stdout with exit 0, and
// every mistake — unknown verb, missing id, bad flag, extra argument — as usage
// on stderr with exit 2 and NOTHING on stdout.
func TestRecoverUsageErrors(t *testing.T) {
	recoverDir(t)

	code, stdout, stderr := runRecover(t, "help")
	if code != 0 || stdout == "" || stderr != "" {
		t.Errorf("`recover help`: code = %d stdout %d bytes stderr %q", code, len(stdout), stderr)
	}
	if !strings.Contains(stdout, "Usage: late recover") || !strings.Contains(stdout, "never edits a history") {
		t.Errorf("help text incomplete:\n%s", stdout)
	}
	if code, stdout, stderr = runRecover(t, "-h"); code != 0 || stdout == "" || stderr != "" {
		t.Errorf("`recover -h`: code = %d stdout %d bytes stderr %q", code, len(stdout), stderr)
	}

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"unknown subcommand", []string{"explode"}},
		{"show without an id", []string{"show"}},
		{"show with two ids", []string{"show", "a", "b"}},
		{"show with a bad flag", []string{"show", "a", "--jsonn"}},
		{"clear without an id", []string{"clear"}},
		{"list with an argument", []string{"list", "extra"}},
		{"prune with an argument", []string{"prune", "extra"}},
	} {
		code, stdout, stderr = runRecover(t, tc.args...)
		if code != 2 {
			t.Errorf("%s: code = %d, want 2 (stderr %q)", tc.name, code, stderr)
		}
		if stdout != "" {
			t.Errorf("%s: wrote to stdout: %q", tc.name, stdout)
		}
		if !strings.Contains(stderr, "Usage: late recover") {
			t.Errorf("%s: stderr has no usage:\n%s", tc.name, stderr)
		}
	}
}

// TestRecoverUnknownSessionIsAnError pins the difference between a usage mistake
// (exit 2, before any I/O) and a session that simply has no journal (exit 1),
// and that a session id containing a path is rejected as a usage error rather
// than walked.
func TestRecoverUnknownSessionIsAnError(t *testing.T) {
	recoverDir(t)

	code, stdout, stderr := runRecover(t, "show", "session-that-never-ran")
	if code != 1 {
		t.Fatalf("code = %d, want 1 (stderr %q)", code, stderr)
	}
	if stdout != "" || !strings.Contains(stderr, "no recovery journal for session") {
		t.Errorf("stdout = %q stderr = %q", stdout, stderr)
	}

	for _, bad := range []string{"../escape", "a/b", ""} {
		if code, stdout, stderr = runRecover(t, "show", bad); code != 2 {
			t.Errorf("show %q: code = %d, want 2 (stderr %q)", bad, code, stderr)
		} else if stdout != "" {
			t.Errorf("show %q wrote to stdout: %q", bad, stdout)
		}
	}
}

// recoverChildFateJournal is a run that spawned three children and did not
// account for all of them: one finished, one was stopped for going quiet, and
// one started and was never heard from again. That last one is the blind spot
// this fixture exists to test — before the unfinished count existed, its journal
// reported only "subagents finished 1" and the missing child was invisible.
func recoverChildFateJournal(t *testing.T, id string) string {
	t.Helper()
	return recoverSeed(t, id,
		recovery.Record{Kind: recovery.RunKindStarted, TS: "2026-01-03T09:00:00Z",
			WorkingDir: "/home/dev/kids", Goal: "spawn three and report"},
		recovery.Record{Kind: recovery.RunKindSubagentStarted, TS: "2026-01-03T09:01:00Z",
			ChildID: "child-1", AgentType: "researcher", Goal: "read the suite"},
		recovery.Record{Kind: recovery.RunKindSubagentFinished, TS: "2026-01-03T09:05:00Z",
			ChildID: "child-1", AgentType: "researcher", Output: "3 failures"},
		recovery.Record{Kind: recovery.RunKindSubagentStarted, TS: "2026-01-03T09:02:00Z",
			ChildID: "child-2", AgentType: "coder"},
		recovery.Record{Kind: recovery.RunKindSubagentStalled, TS: "2026-01-03T09:22:00Z",
			ChildID: "child-2", AgentType: "coder",
			Err: "no sign of life for 15m0s while tool bash"},
		recovery.Record{Kind: recovery.RunKindSubagentStarted, TS: "2026-01-03T09:23:00Z",
			ChildID: "child-3", AgentType: "scout"},
	)
}

// TestRecoverShowsUnfinishedAndStalledChildren pins the child-fate surface: one
// finished child, one stalled child and one unresolved child render as three
// separate facts, with the finished line byte-identical to what it always said.
func TestRecoverShowsUnfinishedAndStalledChildren(t *testing.T) {
	recoverDir(t)
	const id = "session-20260103-children"
	recoverChildFateJournal(t, id)

	code, stdout, stderr := runRecover(t, "show", id)
	if code != 0 {
		t.Fatalf("code = %d, want 0 (stderr %q)", code, stderr)
	}
	if stderr != "" {
		t.Errorf("stderr = %q, want nothing", stderr)
	}
	for _, want := range []string{
		// The pre-existing line, byte for byte: no rewording, no reordering.
		"  subagents finished 1\n",
		"  subagents unfinished 1 -- started but never finished; their work may be partially applied\n",
		"  subagents stalled    1 -- stopped automatically after going quiet; their work may be partially applied\n",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("digest is missing %q:\n%s", want, stdout)
		}
	}
	// Exactly one line each: a stalled child must not ALSO be counted unfinished,
	// so neither count may appear twice under any wording.
	for _, prefix := range []string{"  subagents finished ", "  subagents unfinished ", "  subagents stalled "} {
		n := 0
		for _, line := range strings.Split(stdout, "\n") {
			if strings.HasPrefix(line, prefix) {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%q appears on %d lines, want exactly 1:\n%s", prefix, n, stdout)
		}
	}

	// Terminal-safe wording: printable ASCII only. An em dash or an ellipsis here
	// reaches a user over ssh and a tmux pane, where the glyph can arrive as "?".
	for _, line := range strings.Split(stdout, "\n") {
		if !strings.HasPrefix(line, "  subagents unfinished ") && !strings.HasPrefix(line, "  subagents stalled ") {
			continue
		}
		for _, r := range line {
			if r < 0x20 || r > 0x7E {
				t.Errorf("child-fate line is not printable ASCII (%U in %q):\n%s", r, line, stdout)
				break
			}
		}
	}

	// The listing carries the same two facts on the row, so `late recover` alone
	// is enough to spot a session that lost a child.
	code, stdout, stderr = runRecover(t, "list")
	if code != 0 || stderr != "" {
		t.Fatalf("list: code = %d stderr %q", code, stderr)
	}
	var row string
	for _, line := range strings.Split(stdout, "\n") {
		if strings.Contains(line, id) {
			row = line
		}
	}
	if row == "" {
		t.Fatalf("listing has no row for %s:\n%s", id, stdout)
	}
	for _, want := range []string{"subagents=1", "unfinished=1", "stalled=1", "CRASHED"} {
		if !strings.Contains(row, want) {
			t.Errorf("row %q is missing %q", row, want)
		}
	}

	// And the machine surface, since `--json` is what scripts read.
	code, stdout, stderr = runRecover(t, "show", id, "--json")
	if code != 0 || stderr != "" {
		t.Fatalf("--json: code = %d stderr %q", code, stderr)
	}
	var rep recovery.Report
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, stdout)
	}
	if rep.SubagentsFinished != 1 || rep.SubagentsStalled != 1 || rep.SubagentsUnfinished != 1 {
		t.Errorf("counters = finished %d stalled %d unfinished %d, want 1/1/1:\n%s",
			rep.SubagentsFinished, rep.SubagentsStalled, rep.SubagentsUnfinished, stdout)
	}
	for _, key := range []string{`"subagents_finished": 1`, `"subagents_stalled": 1`, `"subagents_unfinished": 1`} {
		if !strings.Contains(stdout, key) {
			t.Errorf("--json document is missing %s:\n%s", key, stdout)
		}
	}
}

// TestRecoverIsQuietAboutAccountedChildren pins the other half: a session whose
// children were all accounted for says nothing new. The listing row is compared
// against the exact bytes it rendered before these counts existed.
func TestRecoverIsQuietAboutAccountedChildren(t *testing.T) {
	recoverDir(t)
	recoverMidTurnJournal(t, "session-20260101-crashed")

	code, stdout, _ := runRecover(t, "show", "session-20260101-crashed")
	if code != 0 {
		t.Fatalf("code = %d", code)
	}
	if !strings.Contains(stdout, "  subagents finished 1\n") {
		t.Errorf("the finished line changed:\n%s", stdout)
	}
	for _, banned := range []string{"unfinished", "stalled"} {
		if strings.Contains(stdout, banned) {
			t.Errorf("a journal with no %s child still printed it:\n%s", banned, stdout)
		}
	}

	code, stdout, _ = runRecover(t, "list")
	if code != 0 {
		t.Fatalf("list: code = %d", code)
	}
	// Exactly the row shape this command has always produced: id, ts, the three
	// original counters, the state marker. No suffix, no extra space.
	wantRow := fmt.Sprintf("%-40s %s  turns=%-3d tool-results=%-3d subagents=%-2d %s",
		"session-20260101-crashed", "2026-01-01 10:09:00", 1, 1, 1, "CRASHED")
	var row string
	for _, line := range strings.Split(stdout, "\n") {
		if strings.Contains(line, "session-20260101-crashed") {
			row = line
		}
	}
	if row != wantRow {
		t.Errorf("row changed for an accounted-for session:\n got  %q\n want %q", row, wantRow)
	}
}
