package recovery

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"late/internal/common"
)

// ckSeqCounter hands out a fresh session ID per call so that "exactly one
// record was written" is provable: no two method tests can share a journal
// file, no append from a sibling subtest can land in the file under test.
var ckSeqCounter uint64

// ckSink points the package-level DefaultDir seam at <t.TempDir()>/recovery
// (the jrnlDir pattern, so ~/.local/share is never touched) and returns a
// journal opened on a fresh session ID plus that ID. The journal is closed on
// cleanup, so a test cannot leak a descriptor into a later one.
//
// The directory is created here (unlike jrnlDir, which leaves it absent to pin
// that Open creates it): this helper is for the sink's tests, and Open is what
// the sink's callers do first.
func ckSink(t *testing.T) (*Journal, string) {
	t.Helper()

	dir := filepath.Join(t.TempDir(), "recovery")
	orig := DefaultDir
	DefaultDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { DefaultDir = orig })

	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("MkdirAll(%s): %v", dir, err)
	}
	id := fmt.Sprintf("ck-%d-%s", atomic.AddUint64(&ckSeqCounter, 1),
		strings.NewReplacer("/", "-", " ", "-").Replace(t.Name()))

	j, err := Open(id)
	if err != nil {
		t.Fatalf("Open(%q): %v", id, err)
	}
	t.Cleanup(func() { _ = j.Close() })
	return j, id
}

// ckRead reads id's journal back through the package's own read path and fails
// unless a single sink call produced exactly n records.
func ckRead(t *testing.T, id string, n int) []Record {
	t.Helper()
	recs, err := Read(id)
	if err != nil {
		t.Fatalf("Read(%q): %v", id, err)
	}
	if len(recs) != n {
		t.Fatalf("Read(%q) = %d records (%+v), want exactly %d", id, len(recs), recs, n)
	}
	return recs
}

// ckField is one expectation about the record a sink method wrote. A field with
// no expectation set is checked separately by ckCheck's "must stay empty" pass,
// so listing a field here always means "this exact value".
type ckField struct {
	name     string
	str      *string
	num      *int
	strs     *[]string
	todos    *[]TodoState
	contains *string // the field must merely CONTAIN this text, not equal it
	skipZero bool    // the kind legitimately carries a non-empty default
}

func ckStr(name, want string) ckField {
	v := want
	return ckField{name: name, str: &v}
}

func ckNum(name string, want int) ckField {
	v := want
	return ckField{name: name, num: &v}
}

func ckStrs(name string, want ...string) ckField {
	v := append([]string(nil), want...)
	return ckField{name: name, strs: &v}
}

func ckTodos(name string, want ...TodoState) ckField {
	v := append([]TodoState(nil), want...)
	return ckField{name: name, todos: &v}
}

// ckContains expects a field that cannot be pinned to an exact value because it
// is derived at run time — a stack frame, a timestamp — and whose only stable
// property is that it contains some text. Naming the field here ALSO opts it
// out of ckCheck's "every field not listed must stay empty" pass, which is what
// makes an assertion about such a field possible at all.
func ckContains(name, want string) ckField {
	v := want
	return ckField{name: name, contains: &v}
}

func (f ckField) check(t *testing.T, r Record) {
	t.Helper()
	switch {
	case f.str != nil:
		if got := ckString(r, f.name); got != *f.str {
			t.Errorf("%s = %q, want %q", f.name, got, *f.str)
		}
	case f.num != nil:
		if got := ckNumber(r, f.name); got != *f.num {
			t.Errorf("%s = %d, want %d", f.name, got, *f.num)
		}
	case f.strs != nil:
		if got := r.ToolCallIDs; !equalStrings(got, *f.strs) {
			t.Errorf("%s = %q, want %q", f.name, got, *f.strs)
		}
	case f.todos != nil:
		if got := r.Todos; !equalTodos(got, *f.todos) {
			t.Errorf("%s = %+v, want %+v", f.name, got, *f.todos)
		}
	case f.contains != nil:
		if got := ckString(r, f.name); !strings.Contains(got, *f.contains) {
			t.Errorf("%s = %q, want it to contain %q", f.name, got, *f.contains)
		}
	default:
		t.Errorf("test bug: no expectation set for %q", f.name)
	}
}

// ckString reads a named string field. Naming fields keeps a method's
// expectation table flat, and the panic on an unknown name makes a typo in this
// file fail loudly instead of vacuously.
func ckString(r Record, name string) string {
	switch name {
	case "Kind":
		return r.Kind
	case "SessionID":
		return r.SessionID
	case "TS":
		return r.TS
	case "WorkingDir":
		return r.WorkingDir
	case "HistoryPath":
		return r.HistoryPath
	case "ToolCallID":
		return r.ToolCallID
	case "ToolName":
		return r.ToolName
	case "ChildID":
		return r.ChildID
	case "AgentType":
		return r.AgentType
	case "Goal":
		return r.Goal
	case "Output":
		return r.Output
	case "Result":
		return r.Result
	case "Err":
		return r.Err
	}
	panic("unknown string field: " + name)
}

func ckNumber(r Record, name string) int {
	switch name {
	case "HistoryLen":
		return r.HistoryLen
	case "Turn":
		return r.Turn
	}
	panic("unknown int field: " + name)
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func equalTodos(a, b []TodoState) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ckCheck asserts that exactly one record reached id's journal, that it carries
// kind, and that it says nothing beyond the fields named in want: the parts no
// sink argument supplies (Seq, TS, SessionID) are pinned too, and every string
// field not named must still be empty.
func ckCheck(t *testing.T, id, kind string, want map[string]ckField) Record {
	t.Helper()

	rec := ckRead(t, id, 1)[0]
	if rec.Kind != kind {
		t.Errorf("Kind = %q, want %q", rec.Kind, kind)
	}
	if rec.SessionID != id {
		t.Errorf("SessionID = %q, want the journal's own session ID %q (sink.sessionID derives it from the file name)", rec.SessionID, id)
	}
	if rec.Seq != 1 {
		t.Errorf("Seq = %d, want 1 (one append to a fresh journal)", rec.Seq)
	}
	if rec.TS == "" {
		t.Error(`TS = "", want Append to stamp RFC3339Nano UTC when the caller leaves it empty`)
	}
	if rec.Turn != 0 {
		t.Errorf("Turn = %d, want 0: no sink method sets Turn", rec.Turn)
	}
	if kind != RunKindTurnCommitted && rec.ToolCallIDs != nil {
		t.Errorf("ToolCallIDs = %q, want nil on kind %q", rec.ToolCallIDs, kind)
	}
	if kind != RunKindTodos && rec.Todos != nil {
		t.Errorf("Todos = %+v, want nil on kind %q", rec.Todos, kind)
	}
	for _, name := range []string{"WorkingDir", "HistoryPath", "ToolCallID", "ToolName", "ChildID",
		"AgentType", "Goal", "Output", "Result", "Err"} {
		if _, expected := want[name]; expected {
			continue
		}
		if got := ckString(rec, name); got != "" {
			t.Errorf("%s = %q, want empty on kind %q", got, name, kind)
		}
	}
	for _, f := range want {
		f.check(t, rec)
	}
	return rec
}

// TestCheckpointerWritesOneRecordPerMethod is the sink's contract: one live
// event in, exactly one journal line out, carrying that kind's fields and
// nothing else.
func TestCheckpointerWritesOneRecordPerMethod(t *testing.T) {
	t.Run("RunStarted", func(t *testing.T) {
		j, id := ckSink(t)
		hist := filepath.Join(t.TempDir(), id+".json")
		NewCheckpointer(j).RunStarted(id, "/work/project", hist, 12)
		rec := ckCheck(t, id, RunKindStarted, map[string]ckField{
			"WorkingDir":  ckStr("WorkingDir", "/work/project"),
			"HistoryPath": ckStr("HistoryPath", hist),
			"HistoryLen":  ckNum("HistoryLen", 12),
			"SessionID":   ckStr("SessionID", id),
		})
		// The round trip is the whole point of the field: what Read hands a
		// caller is the path the run was writing to, and the on-disk line
		// actually carries the key (a `json:"-"` slip would pass the struct
		// assertion and still lose the link).
		if raw := jrnlReadRaw(t, j.Path()); !strings.Contains(raw, `"history_path":`) {
			t.Errorf("run_started line has no history_path key: %s", raw)
		}
		if rec.HistoryPath != hist {
			t.Errorf("round-tripped HistoryPath = %q, want %q", rec.HistoryPath, hist)
		}
	})

	t.Run("RunStarted without a history file omits the key", func(t *testing.T) {
		// A run that has not chosen a history file yet writes "", and the
		// omitempty tag keeps the line byte-identical to the pre-field format
		// — which is exactly why an OLD journal decodes as "no link" rather
		// than as a corrupt one.
		j, id := ckSink(t)
		NewCheckpointer(j).RunStarted(id, "/work/project", "", 3)
		ckCheck(t, id, RunKindStarted, map[string]ckField{
			"WorkingDir": ckStr("WorkingDir", "/work/project"),
			"HistoryLen": ckNum("HistoryLen", 3),
			"SessionID":  ckStr("SessionID", id),
		})
		if raw := jrnlReadRaw(t, j.Path()); strings.Contains(raw, "history_path") {
			t.Errorf(`empty HistoryPath must be omitted (old files stay byte-identical), got: %s`, raw)
		}
	})

	t.Run("RunFinished", func(t *testing.T) {
		j, id := ckSink(t)
		NewCheckpointer(j).RunFinished(7)
		ckCheck(t, id, RunKindFinished, map[string]ckField{
			"HistoryLen": ckNum("HistoryLen", 7),
		})
	})

	t.Run("TurnCommitted", func(t *testing.T) {
		j, id := ckSink(t)
		NewCheckpointer(j).TurnCommitted([]string{"call-a", "call-b"}, 4)
		ckCheck(t, id, RunKindTurnCommitted, map[string]ckField{
			"ToolCallIDs": ckStrs("ToolCallIDs", "call-a", "call-b"),
			"HistoryLen":  ckNum("HistoryLen", 4),
		})
	})

	t.Run("ToolResult", func(t *testing.T) {
		j, id := ckSink(t)
		NewCheckpointer(j).ToolResult("call-9", "bash", "exit 0", nil)
		ckCheck(t, id, RunKindToolResult, map[string]ckField{
			"ToolCallID": ckStr("ToolCallID", "call-9"),
			"ToolName":   ckStr("ToolName", "bash"),
			"Result":     ckStr("Result", "exit 0"),
		})
	})

	t.Run("ToolResult failure is journalled as a failure", func(t *testing.T) {
		// Err set AND Result kept: what `late recover` needs is which call has
		// its role:"tool" message, whether that message says "success" or
		// "permission denied".
		j, id := ckSink(t)
		NewCheckpointer(j).ToolResult("call-err", "bash", "stderr text", fmt.Errorf("exit status 2"))
		ckCheck(t, id, RunKindToolResult, map[string]ckField{
			"ToolCallID": ckStr("ToolCallID", "call-err"),
			"ToolName":   ckStr("ToolName", "bash"),
			"Result":     ckStr("Result", "stderr text"),
			"Err":        ckStr("Err", "exit status 2"),
		})
	})

	t.Run("SubagentStarted", func(t *testing.T) {
		j, id := ckSink(t)
		NewCheckpointer(j).SubagentStarted("child-3", "scout", "map the repo")
		ckCheck(t, id, RunKindSubagentStarted, map[string]ckField{
			"ChildID":   ckStr("ChildID", "child-3"),
			"AgentType": ckStr("AgentType", "scout"),
			"Goal":      ckStr("Goal", "map the repo"),
		})
	})

	t.Run("SubagentFinished", func(t *testing.T) {
		j, id := ckSink(t)
		NewCheckpointer(j).SubagentFinished("child-3", "scout", "17 files", nil)
		ckCheck(t, id, RunKindSubagentFinished, map[string]ckField{
			"ChildID":   ckStr("ChildID", "child-3"),
			"AgentType": ckStr("AgentType", "scout"),
			"Output":    ckStr("Output", "17 files"),
		})
	})

	t.Run("SubagentFinished with an error", func(t *testing.T) {
		j, id := ckSink(t)
		NewCheckpointer(j).SubagentFinished("child-4", "scout", "partial work", fmt.Errorf("child timed out"))
		ckCheck(t, id, RunKindSubagentFinished, map[string]ckField{
			"ChildID":   ckStr("ChildID", "child-4"),
			"AgentType": ckStr("AgentType", "scout"),
			"Output":    ckStr("Output", "partial work"),
			"Err":       ckStr("Err", "child timed out"),
		})
	})

	t.Run("SubagentStalled", func(t *testing.T) {
		// The reason rides in Err — there is no dedicated on-disk field for it,
		// so that the format stays what it was for journals written before this
		// kind existed.
		j, id := ckSink(t)
		NewCheckpointer(j).SubagentStalled("child-5", "scout", "no sign of life for 15m0s while streaming")
		ckCheck(t, id, RunKindSubagentStalled, map[string]ckField{
			"ChildID":   ckStr("ChildID", "child-5"),
			"AgentType": ckStr("AgentType", "scout"),
			"Err":       ckStr("Err", "no sign of life for 15m0s while streaming"),
		})
	})

	t.Run("SubagentStalled with no reason", func(t *testing.T) {
		// An empty reason must not fabricate an error string: `late recover`
		// prints Err verbatim when it is set.
		j, id := ckSink(t)
		NewCheckpointer(j).SubagentStalled("child-6", "scout", "")
		rec := ckCheck(t, id, RunKindSubagentStalled, map[string]ckField{
			"ChildID":   ckStr("ChildID", "child-6"),
			"AgentType": ckStr("AgentType", "scout"),
		})
		if rec.Err != "" {
			t.Errorf("Err = %q, want empty", rec.Err)
		}
	})

	t.Run("Todos", func(t *testing.T) {
		j, id := ckSink(t)
		NewCheckpointer(j).Todos([]common.TodoItem{
			{Text: "read", Done: true},
			{Text: "write", Done: false},
		})
		ckCheck(t, id, RunKindTodos, map[string]ckField{
			"Todos": ckTodos("Todos",
				TodoState{Text: "read", Done: true},
				TodoState{Text: "write", Done: false}),
		})
	})

	t.Run("Interrupted", func(t *testing.T) {
		j, id := ckSink(t)
		NewCheckpointer(j).Interrupted("signal: terminated")
		ckCheck(t, id, RunKindInterrupted, map[string]ckField{
			"Output": ckStr("Output", "signal: terminated"),
		})
	})

	t.Run("Crashed", func(t *testing.T) {
		j, id := ckSink(t)
		NewCheckpointer(j).Crashed("kaboom")
		// Output carries the first stack frame — the only location information a
		// dead process cannot otherwise provide. Called directly from here, that
		// is this test's own frame, so it is pinned with ckContains rather than
		// ckStr: naming it in the want map is also what stops ckCheck's "fields
		// not listed must stay empty" pass from demanding the opposite.
		ckCheck(t, id, RunKindCrashed, map[string]ckField{
			"Err":    ckStr("Err", "kaboom"),
			"Output": ckContains("Output", "sink_test.go"),
		})
	})
}

// TestCheckpointerNilSafety pins that a session holding NewCheckpointer(nil) —
// no data dir, a failed Open, a test — behaves exactly as it did before
// journals existed: every method is a swallowed no-op, never a panic, and
// nothing reaches the file system.
func TestCheckpointerNilSafety(t *testing.T) {
	dir := jrnlDir(t)

	// NewCheckpointer(nil) must return nil so a caller can write
	// SetRecoverySink(NewCheckpointer(cj)) unconditionally.
	if got := NewCheckpointer(nil); got != nil {
		t.Errorf("NewCheckpointer(nil) = %+v, want a nil *Checkpointer", got)
	}

	// A nil *Checkpointer stored in an interface is a NON-nil interface holding
	// a nil pointer; nothing here may dereference without a guard.
	var nilSink *Checkpointer
	if nilSink != nil {
		t.Fatal("test bug: nilSink is not nil")
	}

	sinks := map[string]*Checkpointer{
		"nil receiver":           nilSink,
		"nil journal":            {j: nil},
		"zero value":             {},
		"nil from NewCheckpoint": NewCheckpointer(nil),
	}
	for name, c := range sinks {
		callAllSinkMethods(t, name, c)
		if got := c.LastSeq(); got != 0 {
			t.Errorf("%s: LastSeq() = %d, want 0", name, got)
		}
	}

	// A sink that was never given a journal must not conjure one out of
	// DefaultDir.
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the nil sinks created %s (stat err = %v)", dir, err)
	}
}

// callAllSinkMethods calls every public sink method on c and fails the test if
// anything panics. The defer is per call, so the method named in the failure is
// the one that panicked.
func callAllSinkMethods(t *testing.T, name string, c *Checkpointer) {
	t.Helper()

	call := func(label string, f func()) {
		t.Helper()
		defer func() {
			if p := recover(); p != nil {
				t.Errorf("%s: %s panicked: %v", name, label, p)
			}
		}()
		f()
	}

	call("RunStarted", func() { c.RunStarted("sess", "/work", "/sessions/sess.json", 1) })
	call("RunFinished", func() { c.RunFinished(1) })
	call("TurnCommitted", func() { c.TurnCommitted([]string{"a"}, 1) })
	call("ToolResult", func() { c.ToolResult("a", "bash", "out", nil) })
	call("ToolResult-with-error", func() { c.ToolResult("a", "bash", "out", fmt.Errorf("boom")) })
	call("SubagentStarted", func() { c.SubagentStarted("c1", "scout", "goal") })
	call("SubagentFinished", func() { c.SubagentFinished("c1", "scout", "out", nil) })
	call("SubagentFinished-with-error", func() { c.SubagentFinished("c1", "scout", "out", fmt.Errorf("boom")) })
	call("SubagentStalled", func() { c.SubagentStalled("c1", "scout", "quiet 15m while streaming") })
	call("SubagentStalled-empty-reason", func() { c.SubagentStalled("c1", "scout", "") })
	call("Todos", func() { c.Todos([]common.TodoItem{{Text: "t"}}) })
	call("Todos-nil", func() { c.Todos(nil) })
	call("Interrupted", func() { c.Interrupted("reason") })
	call("Crashed", func() { c.Crashed("panic value") })
}

// tailRunes returns the last n runes of s so a failure message does not dump
// 4 KB of accents into the test log.
func tailRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		r = r[len(r)-n:]
	}
	return string(r)
}

// TestSinkTruncationRuneSafe exercises every text payload the sink shapes. The
// input is 3000 two-byte runes, so each budget cuts mid-rune:
// len(injected) <= budget proves the ellipsis is reserved INSIDE the budget,
// and utf8.ValidString proves the cut landed on a rune boundary rather than
// splitting one (which json.Marshal would rewrite as U+FFFD).
func TestSinkTruncationRuneSafe(t *testing.T) {
	long := strings.Repeat("é", 3000) // 6000 bytes, all multi-byte, no rune near any limit

	cases := []struct {
		name   string
		budget int
		write  func(c *Checkpointer)
		read   func(r Record) string
	}{
		{"goal", RecordGoalBudget,
			func(c *Checkpointer) { c.SubagentStarted("c1", "scout", long) },
			func(r Record) string { return r.Goal }},
		{"output", RecordOutputBudget,
			func(c *Checkpointer) { c.SubagentFinished("c1", "scout", long, nil) },
			func(r Record) string { return r.Output }},
		{"result", RecordResultBudget,
			func(c *Checkpointer) { c.ToolResult("id", "bash", long, nil) },
			func(r Record) string { return r.Result }},
		{"tool error", RecordErrBudget,
			func(c *Checkpointer) { c.ToolResult("id", "bash", "", fmt.Errorf("%s", long)) },
			func(r Record) string { return r.Err }},
		{"stall reason", RecordErrBudget,
			func(c *Checkpointer) { c.SubagentStalled("c1", "scout", long) },
			func(r Record) string { return r.Err }},
		{"interrupt reason", RecordOutputBudget,
			func(c *Checkpointer) { c.Interrupted(long) },
			func(r Record) string { return r.Output }},
		{"panic value", RecordErrBudget,
			func(c *Checkpointer) { c.Crashed(long) },
			func(r Record) string { return r.Err }},
		{"working dir", RecordGoalBudget,
			func(c *Checkpointer) { c.RunStarted("ck-working-dir", long, "/sessions/ck-working-dir.json", 0) },
			func(r Record) string { return r.WorkingDir }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			j, id := ckSink(t)
			tc.write(NewCheckpointer(j))
			got := tc.read(ckRead(t, id, 1)[0])

			if len(got) > tc.budget {
				t.Errorf("len(injected) = %d bytes, want <= budget %d", len(got), tc.budget)
			}
			if !utf8.ValidString(got) {
				t.Errorf("truncated payload is invalid UTF-8 (a rune was split): tail %q", tailRunes(got, 12))
			}
			if body := strings.TrimSuffix(got, "..."); !utf8.ValidString(body) {
				t.Errorf("payload before the marker is invalid UTF-8: tail %q", tailRunes(body, 12))
			}
			if !strings.HasSuffix(got, "...") {
				t.Errorf("payload tail %q: want the ellipsis marker on a string this long", tailRunes(got, 12))
			}
			if !strings.HasPrefix(got, "ééé") {
				t.Errorf("payload tail %q: want the caller's own head text, not a rewrite", tailRunes(got, 12))
			}
			// The head must fill the budget minus the marker, up to a boundary:
			// a payload that stops far short is a truncation bug of its own.
			if want := tc.budget - 3 - utf8.RuneLen('é'); len(got) < want {
				t.Errorf("len(injected) = %d, want >= %d (budget 3 bytes of marker and one rune of slack)", len(got), want)
			}
		})
	}
}

// TestSinkTodosConversion pins that a snapshot keeps the caller's order and the
// caller's Done flags — a plan whose progress is scrambled is worse than no
// snapshot at all — plus the two caps.
func TestSinkTodosConversion(t *testing.T) {
	t.Run("order and Done flags survive", func(t *testing.T) {
		j, id := ckSink(t)
		NewCheckpointer(j).Todos([]common.TodoItem{
			{Text: "first", Done: true},
			{Text: "second", Done: false},
			{Text: "third", Done: true},
			{Text: "fourth", Done: false},
		})
		got := ckRead(t, id, 1)[0].Todos
		want := []TodoState{
			{Text: "first", Done: true},
			{Text: "second", Done: false},
			{Text: "third", Done: true},
			{Text: "fourth", Done: false},
		}
		if !equalTodos(got, want) {
			t.Errorf("Todos = %+v, want %+v", got, want)
		}
	})

	t.Run("entry count is capped at RecordTodoMaxEntries", func(t *testing.T) {
		j, id := ckSink(t)
		items := make([]common.TodoItem, 250)
		for i := range items {
			items[i] = common.TodoItem{Text: fmt.Sprintf("item-%03d", i), Done: i%3 == 0}
		}
		NewCheckpointer(j).Todos(items)

		got := ckRead(t, id, 1)[0].Todos
		if len(got) != RecordTodoMaxEntries {
			t.Fatalf("len(Todos) = %d, want the cap %d (250 items in)", len(got), RecordTodoMaxEntries)
		}
		// The FIRST entries survive: a truncated plan still shows where to resume.
		for i := range got {
			want := TodoState{Text: fmt.Sprintf("item-%03d", i), Done: i%3 == 0}
			if got[i] != want {
				t.Fatalf("Todos[%d] = %+v, want %+v", i, got[i], want)
			}
		}
	})

	t.Run("item text is capped at RecordTodoTextBudget", func(t *testing.T) {
		j, id := ckSink(t)
		NewCheckpointer(j).Todos([]common.TodoItem{{Text: strings.Repeat("é", 3000), Done: true}})
		got := ckRead(t, id, 1)[0].Todos
		if len(got) != 1 {
			t.Fatalf("len(Todos) = %d, want 1", len(got))
		}
		if len(got[0].Text) > RecordTodoTextBudget {
			t.Errorf("len(Text) = %d, want <= %d", len(got[0].Text), RecordTodoTextBudget)
		}
		if !utf8.ValidString(got[0].Text) {
			t.Error("todo text was cut mid-rune: invalid UTF-8 after truncation")
		}
		if !got[0].Done {
			t.Error("Done = false, want true: the text cap must not lose the flag")
		}
	})

	t.Run("an empty snapshot writes no record", func(t *testing.T) {
		j, id := ckSink(t)
		c := NewCheckpointer(j)
		c.Todos(nil)
		c.Todos([]common.TodoItem{})

		recs, err := Read(id)
		if err != nil {
			t.Fatalf("Read(%q): %v", id, err)
		}
		if len(recs) != 0 {
			t.Errorf("an empty todo snapshot wrote %d record(s): %+v. An empty list is not a snapshot, and because the LAST todos record wins, writing one silently erases the last real plan from every report.", len(recs), recs)
		}
	})
}

// TestInterruptedAndCrashedFieldsRoundTrip states the Analyze contract as a
// test: Analyze reads an interrupt reason out of an interrupted record's Output
// and out of a crashed record's Err. If the sink ever files either somewhere
// else, "why did this run die" silently becomes "".
func TestInterruptedAndCrashedFieldsRoundTrip(t *testing.T) {
	t.Run("interrupt reason lives in Output", func(t *testing.T) {
		j, id := ckSink(t)
		NewCheckpointer(j).Interrupted("exit-time checkpoint")
		r := ckRead(t, id, 1)[0]
		if r.Output != "exit-time checkpoint" {
			t.Errorf("Output = %q, want %q (Analyze reads the reason from Output)", r.Output, "exit-time checkpoint")
		}
		if r.Err != "" {
			t.Errorf("Err = %q, want empty: Err is the crash field, and a shutdown reason there would masquerade as a panic", r.Err)
		}
		if got := Analyze([]Record{r}).InterruptReason; got != "exit-time checkpoint" {
			t.Errorf("Analyze().InterruptReason = %q, want %q", got, "exit-time checkpoint")
		}
	})

	t.Run("panic value lives in Err", func(t *testing.T) {
		j, id := ckSink(t)
		NewCheckpointer(j).Crashed("runtime error: index out of range [3] with length 2")
		r := ckRead(t, id, 1)[0]
		if r.Err != "runtime error: index out of range [3] with length 2" {
			t.Errorf("Err = %q, want the panic value verbatim (Analyze falls back to Err)", r.Err)
		}
		if got := Analyze([]Record{r}).InterruptReason; got != r.Err {
			t.Errorf("Analyze().InterruptReason = %q, want %q", got, r.Err)
		}
		if r.Output == "" {
			t.Error(`Output = "", want the stack frame there`)
		}
	})

	t.Run("an error panic value is formatted, not type-printed", func(t *testing.T) {
		j, id := ckSink(t)
		NewCheckpointer(j).Crashed(fmt.Errorf("wrapped: %w", fmt.Errorf("inner")))
		if got := ckRead(t, id, 1)[0].Err; got != "wrapped: inner" {
			t.Errorf("Err = %q, want %q", got, "wrapped: inner")
		}
	})
}

// TestTurnCommittedCopiesToolCallIDs pins the copy: the executor keeps owning
// its batch slice, re-slices and reuses it, and a journalled turn must go on
// saying what was actually committed at the time.
func TestTurnCommittedCopiesToolCallIDs(t *testing.T) {
	j, id := ckSink(t)
	c := NewCheckpointer(j)

	// Deliberately over-capacity: writing into the caller's spare capacity is
	// the aliasing a plain `ids = toolCallIDs` would let through.
	ids := append(make([]string, 0, 8), "call-a", "call-b", "call-c")
	c.TurnCommitted(ids, 6)

	ids[0] = "MUTATED"
	ids[1] = "MUTATED"
	ids[2] = "MUTATED"
	ids = append(ids, "call-d")
	_ = ids

	rec := ckCheck(t, id, RunKindTurnCommitted, map[string]ckField{
		"ToolCallIDs": ckStrs("ToolCallIDs", "call-a", "call-b", "call-c"),
		"HistoryLen":  ckNum("HistoryLen", 6),
	})
	if len(rec.ToolCallIDs) != 3 {
		t.Errorf("len(ToolCallIDs) = %d, want 3: appending past the caller's length must not extend the record", len(rec.ToolCallIDs))
	}
	if got := Analyze([]Record{rec}).DanglingToolCalls; equalStrings(got, []string{"MUTATED", "MUTATED", "MUTATED"}) {
		t.Error("the report names the caller's mutated slice instead of the committed batch")
	}
}

// TestTurnCommittedEmptyBatch pins that a turn with no tool calls writes no ids
// field at all rather than an empty list a report would have to special-case.
func TestTurnCommittedEmptyBatch(t *testing.T) {
	t.Run("nil ids", func(t *testing.T) {
		j, id := ckSink(t)
		NewCheckpointer(j).TurnCommitted(nil, 3)
		rec := ckCheck(t, id, RunKindTurnCommitted, map[string]ckField{
			"HistoryLen": ckNum("HistoryLen", 3),
		})
		if rec.ToolCallIDs != nil {
			t.Errorf("ToolCallIDs = %#v, want nil", rec.ToolCallIDs)
		}
	})

	t.Run("empty ids", func(t *testing.T) {
		j, id := ckSink(t)
		NewCheckpointer(j).TurnCommitted([]string{}, 3)
		rec := ckCheck(t, id, RunKindTurnCommitted, map[string]ckField{
			"HistoryLen": ckNum("HistoryLen", 3),
		})
		if rec.ToolCallIDs != nil {
			t.Errorf("ToolCallIDs = %#v, want nil", rec.ToolCallIDs)
		}
	})

	t.Run("blank ids are reported as nothing dangling", func(t *testing.T) {
		j, id := ckSink(t)
		NewCheckpointer(j).TurnCommitted([]string{"", ""}, 3)
		// The sink copies what it was handed verbatim (it is not the validator);
		// what must hold is that a blank id can never reach a report as a gap.
		if got := Analyze(ckRead(t, id, 1)).DanglingToolCalls; got != nil {
			t.Errorf("Analyze().DanglingToolCalls = %q, want nil for blank ids", got)
		}
	})
}

// TestCheckpointerAppendsInSequence is "one record per call" from the other
// side: ten events on one journal produce ten lines, Seq 1..10 in call order,
// and LastSeq reports the journal's position for cmd/late to persist.
func TestCheckpointerAppendsInSequence(t *testing.T) {
	j, id := ckSink(t)
	c := NewCheckpointer(j)

	c.RunStarted(id, "/work", filepath.Join("/sessions", id+".json"), 0)
	c.TurnCommitted([]string{"a"}, 1)
	c.ToolResult("a", "bash", "ok", nil)
	c.SubagentStarted("c1", "scout", "g")
	c.SubagentStalled("c1", "scout", "quiet 900s while streaming")
	c.SubagentFinished("c1", "scout", "o", nil)
	c.Todos([]common.TodoItem{{Text: "t"}})
	c.Interrupted("reason")
	c.Crashed("boom")
	c.RunFinished(10)

	want := []string{RunKindStarted, RunKindTurnCommitted, RunKindToolResult,
		RunKindSubagentStarted, RunKindSubagentStalled, RunKindSubagentFinished, RunKindTodos,
		RunKindInterrupted, RunKindCrashed, RunKindFinished}

	got := ckRead(t, id, 10)
	for i, r := range got {
		if r.Kind != want[i] {
			t.Errorf("record %d: Kind = %q, want %q", i, r.Kind, want[i])
		}
		if r.Seq != int64(i+1) {
			t.Errorf("record %d: Seq = %d, want %d", i, r.Seq, i+1)
		}
		if r.SessionID != id {
			t.Errorf("record %d: SessionID = %q, want %q", i, r.SessionID, id)
		}
	}
	if seq := c.LastSeq(); seq != 10 {
		t.Errorf("LastSeq() = %d, want 10", seq)
	}
	// The full lifecycle of one child is what Analyze pairs: started, stalled,
	// then finished, and the finished record is the last word (neither unfinished
	// nor stalled).
	rep := Analyze(got)
	if rep.SubagentsFinished != 1 || rep.SubagentsStalled != 0 || rep.SubagentsUnfinished != 0 {
		t.Errorf("the started -> stalled -> finished sequence analyzed as finished=%d stalled=%d unfinished=%d, want 1/0/0",
			rep.SubagentsFinished, rep.SubagentsStalled, rep.SubagentsUnfinished)
	}
}
