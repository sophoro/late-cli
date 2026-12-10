package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"late/internal/client"
	"late/internal/common"
	"late/internal/recovery"
	"late/internal/tool"
)

// isolateJournalDir points the journal at a temp dir for one test and puts the
// real one back afterwards.
func isolateJournalDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "journals")
	orig := recovery.DefaultDir
	recovery.DefaultDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { recovery.DefaultDir = orig })
	return dir
}

// TestRecoverRepairSynthesisesMissingToolResults is the crash->recover
// round-trip that plain -continue cannot survive: a run journalled a turn whose
// two tool calls were never answered, so the history it left behind has
// assistant tool_calls with no matching tool messages, and backends reject that
// with a 400. Recovery must synthesise the missing results from the journal.
func TestRecoverRepairSynthesisesMissingToolResults(t *testing.T) {
	isolateJournalDir(t)

	const id = "recover-repair-test"
	j, err := recovery.Open(id)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	cp := recovery.NewCheckpointer(j)
	cp.RunStarted(id, "/tmp", "/tmp/h.json", 2)
	cp.TurnCommitted([]string{"call_a", "call_b"}, 2)
	cp.Todos([]common.TodoItem{{Text: "land the fix", Done: true}, {Text: "write tests"}})

	records, err := recovery.Read(id)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	report := recovery.Analyze(records)
	if len(report.DanglingToolCalls) != 2 {
		t.Fatalf("DanglingToolCalls = %v, want the two unanswered calls", report.DanglingToolCalls)
	}

	history := []client.ChatMessage{
		{Role: "user", Content: client.TextContent("go")},
		{Role: "assistant", ToolCalls: []client.ToolCall{
			{ID: "call_a", Type: "function", Function: client.FunctionCall{Name: "bash", Arguments: `{"command":"ls"}`}},
			{ID: "call_b", Type: "function", Function: client.FunctionCall{Name: "read_file", Arguments: `{}`}},
		}},
	}

	repaired, n := recovery.Repair(history, report)
	if n != 2 {
		t.Fatalf("Repair synthesised %d results, want 2", n)
	}
	if len(repaired) != len(history)+2 {
		t.Fatalf("repaired history is %d messages, want %d", len(repaired), len(history)+2)
	}
	seen := map[string]bool{}
	for _, m := range repaired[2:] {
		if m.Role != "tool" {
			t.Errorf("synthesised message role = %q, want tool", m.Role)
		}
		if !strings.Contains(m.Content.UIString(), recovery.CrashedToolCallNote) {
			t.Errorf("synthesised result does not say the call was interrupted: %q", m.Content.UIString())
		}
		seen[m.ToolCallID] = true
	}
	if !seen["call_a"] || !seen["call_b"] {
		t.Errorf("results are not keyed to the dangling ids: %v", seen)
	}

	// Every tool call now has exactly one result, which is the invariant the
	// backends enforce.
	counts := map[string]int{}
	for _, m := range repaired {
		for _, tc := range m.ToolCalls {
			counts[tc.ID]++
		}
		if m.Role == "tool" {
			counts[m.ToolCallID]++
		}
	}
	for id, c := range counts {
		if c != 2 {
			t.Errorf("tool call %s has %d messages, want one call + one result", id, c)
		}
	}

	// The run-level note is what the synthesised results cannot say: which tool
	// was running and what the todo list was.
	note := recoverySummary(report, n)
	if !strings.Contains(note, "[recovery]") {
		t.Errorf("note is missing its marker: %q", note)
	}
	if !strings.Contains(note, "2 committed tool call(s)") {
		t.Errorf("note does not state how many calls were repaired: %q", note)
	}
	if !strings.Contains(note, "[x]") || !strings.Contains(note, "[ ]") {
		t.Errorf("note does not render both todo states:\n%s", note)
	}
	if !strings.Contains(note, "land the fix") || !strings.Contains(note, "write tests") {
		t.Errorf("note lost the todo text:\n%s", note)
	}
	if !strings.Contains(note, "re-verify instead of replaying") {
		t.Errorf("note does not warn against blind replay:\n%s", note)
	}
}

// TestRecoverySummaryOmitsEmptySections keeps the note honest when a journal has
// no todos or no last tool: it must not emit empty scaffolding, because the note
// is paid for on every model call.
func TestRecoverySummaryOmitsEmptySections(t *testing.T) {
	note := recoverySummary(recovery.Report{}, 0)
	if strings.Contains(note, "Todo list") {
		t.Errorf("empty report still rendered a todo list:\n%s", note)
	}
	if strings.Contains(note, "Last tool:") {
		t.Errorf("empty report still named a last tool:\n%s", note)
	}
	if !strings.Contains(note, "re-verify") {
		t.Errorf("note lost the re-verify guidance:\n%s", note)
	}
}

// captureStderr runs fn with os.Stderr redirected to a pipe and returns
// everything it printed. Warning text is part of the contract, so it has to be
// read rather than assumed.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stderr
	os.Stderr = w
	done := make(chan string, 1)
	go func() {
		var b strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := r.Read(buf)
			b.Write(buf[:n])
			if err != nil {
				break
			}
		}
		done <- b.String()
	}()
	fn()
	os.Stderr = saved
	_ = w.Close()
	out := <-done
	_ = r.Close()
	return out
}

// TestRecoverRestoresTodosIntoRegistry is the other half of -recover: the journal
// can describe the todo list perfectly and the user still sees an empty panel if
// the snapshot never lands in the slice the live tools close over. So the todo
// snapshot goes through the real journal write path, the real read/analyse path,
// and then into a registry wired exactly like executor.RegisterTools wires it —
// one shared []tool.Todo behind both todo tools.
func TestRecoverRestoresTodosIntoRegistry(t *testing.T) {
	isolateJournalDir(t)

	const id = "recover-todos-test"
	j, err := recovery.Open(id)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	cp := recovery.NewCheckpointer(j)
	cp.RunStarted(id, "/tmp", "/tmp/history.json", 2)
	cp.TurnCommitted([]string{"call_a"}, 2)
	cp.Todos([]common.TodoItem{{Text: "land the fix", Done: true}, {Text: "write the regression test"}})

	records, err := recovery.Read(id)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	report := recovery.Analyze(records)
	if len(report.Todos) != 2 {
		t.Fatalf("report.Todos = %v, want the two journalled items", report.Todos)
	}
	// The done flags are the part the user notices when the panel comes back
	// wrong, and they are the part a JSON round trip is most likely to drop.
	if !report.Todos[0].Done {
		t.Errorf("done flag of %q lost across the journal round trip", report.Todos[0].Text)
	}
	if report.Todos[1].Done {
		t.Errorf("done flag of %q inverted across the journal round trip", report.Todos[1].Text)
	}

	// One slice, one mutex, two tools: this is the sharing that makes a single
	// write visible to every reader, so the test must not give either tool its
	// own storage.
	var todos []tool.Todo
	var mu sync.Mutex
	reg := common.NewToolRegistry()
	reg.Register(tool.CreateTodosTool{Todos: &todos, Mu: &mu})
	reg.Register(tool.ListTodosTool{Todos: &todos, Mu: &mu})

	restoreRecoveredTodos(reg, report.Todos)

	// Asserted through list_todos rather than create_todos: the TUI progress
	// panel and compaction both read this same provider, so a restore that is
	// only visible on the write side would be worthless.
	list, ok := reg.Get("list_todos").(tool.ListTodosTool)
	if !ok {
		t.Fatalf("list_todos is %T, want tool.ListTodosTool", reg.Get("list_todos"))
	}
	got := list.GetTodos()
	wantTexts := []string{"land the fix", "write the regression test"}
	wantDone := []bool{true, false}
	if len(got) != len(wantTexts) {
		t.Fatalf("list_todos sees %d item(s) %v, want %d", len(got), got, len(wantTexts))
	}
	for i := range wantTexts {
		if got[i].Text != wantTexts[i] {
			t.Errorf("item %d text = %q, want %q", i, got[i].Text, wantTexts[i])
		}
		if got[i].Done != wantDone[i] {
			t.Errorf("item %d done = %v, want %v", i, got[i].Done, wantDone[i])
		}
	}

	// And the shared backing slice itself, so a refactor that quietly gives
	// create_todos a slice of its own cannot pass this test.
	mu.Lock()
	shared := len(todos)
	mu.Unlock()
	if shared != len(wantTexts) {
		t.Errorf("shared todo slice holds %d item(s), want %d", shared, len(wantTexts))
	}

	t.Run("empty snapshot leaves an existing list alone", func(t *testing.T) {
		// A journal with no snapshot must not be read as "clear the list": the
		// list may have been built by the run that is recovering.
		var existing []tool.Todo
		var m sync.Mutex
		r := common.NewToolRegistry()
		r.Register(tool.CreateTodosTool{Todos: &existing, Mu: &m})
		r.Register(tool.ListTodosTool{Todos: &existing, Mu: &m})
		tool.CreateTodosTool{Todos: &existing, Mu: &m}.LoadTodos([]tool.Todo{{Text: "sentinel"}})

		for _, empty := range [][]recovery.TodoState{nil, {}} {
			out := captureStderr(t, func() { restoreRecoveredTodos(r, empty) })
			if out != "" {
				t.Errorf("empty snapshot printed: %q", out)
			}
			items := tool.ListTodosTool{Todos: &existing, Mu: &m}.GetTodos()
			if len(items) != 1 || items[0].Text != "sentinel" {
				t.Fatalf("empty snapshot clobbered the list: %v", items)
			}
		}
	})

	t.Run("missing create_todos warns on exactly one line", func(t *testing.T) {
		// The todo tools can be switched off by config while the journal still
		// has a snapshot. Losing the restore is survivable; losing the news is
		// not, and the news must be one line because multi-line warnings read as
		// errors in a piped session.
		var shared []tool.Todo
		var m sync.Mutex
		r := common.NewToolRegistry()
		r.Register(tool.ListTodosTool{Todos: &shared, Mu: &m})

		out := captureStderr(t, func() { restoreRecoveredTodos(r, report.Todos) })
		if !strings.Contains(out, "create_todos") {
			t.Errorf("warning does not name the missing tool: %q", out)
		}
		lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
		if len(lines) != 1 || lines[0] == "" {
			t.Errorf("warning is %d line(s), want exactly one: %q", len(lines), out)
		}
	})

	// A registry where "create_todos" resolves to some other tool type is not
	// reproducible here without inventing a Tool implementation of our own: the
	// registry keys tools by their own Name(), so no existing tool can be filed
	// under that name. Skipped on purpose rather than faked.

	t.Run("nil registry is not a panic", func(t *testing.T) {
		// A nil registry means the run never built tools at all; recovery has
		// nothing to write into and must not take the process down with it.
		out := captureStderr(t, func() { restoreRecoveredTodos(nil, report.Todos) })
		if out != "" {
			t.Errorf("nil registry printed: %q", out)
		}
	})
}
