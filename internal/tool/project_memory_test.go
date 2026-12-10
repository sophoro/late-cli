package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"late/internal/common"
	"late/internal/projectmem"
)

// subagentCtx is the orchestrator context a child session runs with.
func subagentCtx() context.Context {
	return context.WithValue(context.Background(), common.OrchestratorIDKey, "coder-subagent-0")
}

// mainCtx is the orchestrator context of the root agent.
func mainCtx() context.Context {
	return context.WithValue(context.Background(), common.OrchestratorIDKey, common.MainAgentID)
}

// countLearningLines counts the rendered "- [ts] source: text" lines of a
// "read" result (the notes body never renders with that prefix).
func countLearningLines(out string) int {
	n := 0
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "- [") {
			n++
		}
	}
	return n
}

func TestProjectMemoryNameAndSchema(t *testing.T) {
	tool := ProjectMemoryTool{Root: t.TempDir()}
	if tool.Name() != "project_memory" {
		t.Fatalf("unexpected name: %s", tool.Name())
	}
	if tool.RequiresConfirmation(json.RawMessage(`{"action":"note","text":"x"}`)) {
		t.Fatalf("project_memory must not require confirmation")
	}
	if got := tool.CallString(json.RawMessage(`{"action":"append"}`)); !strings.Contains(got, "append") {
		t.Fatalf("expected CallString to name the action, got: %s", got)
	}
	// The description must warn about the two destructive-ish actions.
	desc := tool.Description()
	for _, want := range []string{".late", "REPLACE", "append", "subagent"} {
		if !strings.Contains(desc, want) {
			t.Fatalf("description missing %q:\n%s", want, desc)
		}
	}
	// Parameters: action is a required enum, text/limit optional.
	var schema struct {
		Type       string                    `json:"type"`
		Properties map[string]map[string]any `json:"properties"`
		Required   []string                  `json:"required"`
	}
	if err := json.Unmarshal(tool.Parameters(), &schema); err != nil {
		t.Fatalf("parameters are not valid JSON: %v", err)
	}
	action, ok := schema.Properties["action"]
	if !ok {
		t.Fatalf("parameters missing 'action': %s", tool.Parameters())
	}
	enum, _ := action["enum"].([]any)
	if len(enum) != 4 {
		t.Fatalf("expected 4 actions in enum, got %v", action["enum"])
	}
	if len(schema.Required) != 1 || schema.Required[0] != "action" {
		t.Fatalf("expected action to be the only required property, got %v", schema.Required)
	}
	if _, ok := schema.Properties["text"]; !ok {
		t.Fatalf("parameters missing optional 'text'")
	}
	if _, ok := schema.Properties["limit"]; !ok {
		t.Fatalf("parameters missing optional 'limit'")
	}
}

func TestProjectMemoryNoRoot(t *testing.T) {
	for _, root := range []string{"", "   "} {
		tool := ProjectMemoryTool{Root: root}
		result, err := tool.Execute(mainCtx(), json.RawMessage(`{"action":"read"}`))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !strings.Contains(result, "no project root was configured") {
			t.Fatalf("expected unavailable message, got: %s", result)
		}
	}
	// The guard must run before anything else: no ".late" may appear in cwd.
	if _, err := os.Stat(projectmem.Dir("")); !os.IsNotExist(err) {
		t.Fatalf("expected no relative .late directory to be created, stat err: %v", err)
	}
}

func TestProjectMemoryInvalidParameters(t *testing.T) {
	tool := ProjectMemoryTool{Root: t.TempDir()}
	if _, err := tool.Execute(mainCtx(), json.RawMessage(`{"action":`)); err == nil {
		t.Fatalf("expected an error for malformed args")
	}
}

// status must be a pure read: asking where the memory lives cannot itself
// bring the memory directory into being.
func TestProjectMemoryStatusCreatesNothing(t *testing.T) {
	root := t.TempDir()
	tool := ProjectMemoryTool{Root: root}

	result, err := tool.Execute(mainCtx(), json.RawMessage(`{"action":"status"}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, want := range []string{root, projectmem.NotesPath(root), projectmem.LearningsPath(root), projectmem.StatePath(root)} {
		if !strings.Contains(result, want) {
			t.Fatalf("status output missing %q:\n%s", want, result)
		}
	}
	if !strings.Contains(result, "does not exist") {
		t.Fatalf("expected status to report missing files:\n%s", result)
	}
	if !strings.Contains(result, "Learnings recorded: 0") {
		t.Fatalf("expected zero learnings:\n%s", result)
	}
	if !strings.Contains(result, "Last session: (none)") || !strings.Contains(result, "Last updated: (never)") {
		t.Fatalf("expected empty state to render as none/never:\n%s", result)
	}
	if _, err := os.Stat(projectmem.Dir(root)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("status must not create %s (err=%v)", projectmem.Dir(root), err)
	}
	t.Logf("result:\n%s", result)
}

func TestProjectMemoryNoteRefusedForSubagent(t *testing.T) {
	root := t.TempDir()
	tool := ProjectMemoryTool{Root: root}

	result, err := tool.Execute(subagentCtx(), json.RawMessage(`{"action":"note","text":"subagent note"}`))
	if err != nil {
		t.Fatalf("expected nil error from the guard, got: %v", err)
	}
	if !strings.Contains(result, "restricted to the main agent") {
		t.Fatalf("expected main-agent restriction, got: %s", result)
	}
	// Rejected means nothing was written, not "written then reported".
	if _, err := os.Stat(projectmem.NotesPath(root)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("NOTES.md must not be written by a subagent (err=%v)", err)
	}
}

func TestProjectMemoryNoteAllowedForMainAgent(t *testing.T) {
	root := t.TempDir()
	tool := ProjectMemoryTool{Root: root}

	result, err := tool.Execute(mainCtx(), json.RawMessage(`{"action":"note","text":"Build with make build."}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result, "Replaced NOTES.md") {
		t.Fatalf("expected success message, got: %s", result)
	}
	data, err := os.ReadFile(projectmem.NotesPath(root))
	if err != nil {
		t.Fatalf("NOTES.md was not written: %v", err)
	}
	if string(data) != "Build with make build." {
		t.Fatalf("unexpected NOTES.md content: %q", string(data))
	}
}

// An empty note is refused, and the curated document survives it: a truncated
// tool call must never be able to wipe the memory of every previous run.
func TestProjectMemoryNoteEmptyRefusedKeepsExistingNotes(t *testing.T) {
	root := t.TempDir()
	tool := ProjectMemoryTool{Root: root}

	if err := projectmem.SaveNotes(root, "CURATED CONTENT"); err != nil {
		t.Fatalf("seed failed: %v", err)
	}

	result, err := tool.Execute(mainCtx(), json.RawMessage(`{"action":"note","text":"   "}`))
	if err != nil {
		t.Fatalf("expected nil error for the empty-note refusal, got: %v", err)
	}
	if !strings.Contains(result, "complete new contents") {
		t.Fatalf("expected a message demanding the full document, got: %s", result)
	}
	data, err := os.ReadFile(projectmem.NotesPath(root))
	if err != nil {
		t.Fatalf("NOTES.md disappeared: %v", err)
	}
	if string(data) != "CURATED CONTENT" {
		t.Fatalf("NOTES.md was modified: %q", string(data))
	}
}

func TestProjectMemoryNoteReadRoundTrip(t *testing.T) {
	root := t.TempDir()
	tool := ProjectMemoryTool{Root: root}

	const notes = "Project uses SQLite; migrations must run before tests."
	if _, err := tool.Execute(mainCtx(), json.RawMessage(fmt.Sprintf(`{"action":"note","text":%q}`, notes))); err != nil {
		t.Fatalf("note failed: %v", err)
	}

	result, err := tool.Execute(mainCtx(), json.RawMessage(`{"action":"read"}`))
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	if !strings.Contains(result, notes) {
		t.Fatalf("read did not return the notes:\n%s", result)
	}
	// Nothing recorded yet: the learnings section must say so out loud.
	if !strings.Contains(result, "no learnings recorded yet") {
		t.Fatalf("expected an explicit empty-learnings message:\n%s", result)
	}
}

func TestProjectMemoryReadEmptyNotes(t *testing.T) {
	root := t.TempDir()
	tool := ProjectMemoryTool{Root: root}

	result, err := tool.Execute(mainCtx(), json.RawMessage(`{"action":"read"}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result, "no curated notes yet") {
		t.Fatalf("expected an explicit empty-notes message:\n%s", result)
	}
	if _, err := os.Stat(projectmem.Dir(root)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read must not create the memory directory (err=%v)", err)
	}
}

func TestProjectMemoryAppendWritesOneLearning(t *testing.T) {
	root := t.TempDir()
	tool := ProjectMemoryTool{Root: root}

	result, err := tool.Execute(subagentCtx(), json.RawMessage(`{"action":"append","text":"  go test needs -tags integration  "}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result, "Recorded learning") {
		t.Fatalf("expected success message, got: %s", result)
	}

	data, err := os.ReadFile(projectmem.LearningsPath(root))
	if err != nil {
		t.Fatalf("learnings.jsonl was not written: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected exactly 1 learning line, got %d: %q", len(lines), string(data))
	}
	var entry projectmem.Learning
	if err := json.Unmarshal([]byte(lines[0]), &entry); err != nil {
		t.Fatalf("learning line is not valid JSON: %v (%q)", err, lines[0])
	}
	// The source is the orchestrator ID: the child session ID here.
	if entry.Source != "coder-subagent-0" {
		t.Fatalf("expected source to be the child session ID, got %q", entry.Source)
	}
	if entry.Text != "go test needs -tags integration" {
		t.Fatalf("expected the text to be trimmed, got %q", entry.Text)
	}
	if entry.TS == "" {
		t.Fatalf("expected a timestamp on the record")
	}

	// And it comes back through "read" attributed to its author.
	out, err := tool.Execute(mainCtx(), json.RawMessage(`{"action":"read"}`))
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	if !strings.Contains(out, "go test needs -tags integration") || !strings.Contains(out, "coder-subagent-0") {
		t.Fatalf("read did not render the learning:\n%s", out)
	}
}

// The main agent's own learnings must be attributable as "main", which is what
// makes a mixed batch readable afterwards.
func TestProjectMemoryAppendSourceIsMain(t *testing.T) {
	root := t.TempDir()
	tool := ProjectMemoryTool{Root: root}

	if _, err := tool.Execute(mainCtx(), json.RawMessage(`{"action":"append","text":"root observation"}`)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	entries, err := projectmem.TailLearnings(root, 10, 0)
	if err != nil {
		t.Fatalf("tail failed: %v", err)
	}
	if len(entries) != 1 || entries[0].Source != common.MainAgentID {
		t.Fatalf("expected one learning sourced %q, got %+v", common.MainAgentID, entries)
	}
}

func TestProjectMemoryAppendEmptyWritesNothing(t *testing.T) {
	root := t.TempDir()
	tool := ProjectMemoryTool{Root: root}

	result, err := tool.Execute(subagentCtx(), json.RawMessage(`{"action":"append","text":" \n "}`))
	if err != nil {
		t.Fatalf("expected nil error for the empty-append refusal, got: %v", err)
	}
	if !strings.Contains(result, "requires 'text'") {
		t.Fatalf("expected a message naming the missing text, got: %s", result)
	}
	if _, err := os.Stat(projectmem.Dir(root)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an empty append must write nothing (err=%v)", err)
	}
}

func TestProjectMemoryUnknownAction(t *testing.T) {
	root := t.TempDir()
	tool := ProjectMemoryTool{Root: root}

	for _, args := range []string{`{"action":"teleport"}`, `{}`} {
		result, err := tool.Execute(mainCtx(), json.RawMessage(args))
		if err != nil {
			t.Fatalf("unexpected error for %s: %v", args, err)
		}
		for _, want := range []string{"read", "append", "note", "status"} {
			if !strings.Contains(result, want) {
				t.Fatalf("unknown-action message for %s missing %q: %s", args, want, result)
			}
		}
	}
}

// clampLimit decides how much of an append-only, never-compacted log a single
// read may pull, so both ends of the range matter.
func TestClampLimit(t *testing.T) {
	cases := []struct {
		in   int
		want int
	}{{0, projectmem.MaxLearnings}, {-7, projectmem.MaxLearnings}, {1, 1}, {12, 12}, {200, 200}, {5000, 200}}
	for _, c := range cases {
		if got := clampLimit(c.in); got != c.want {
			t.Fatalf("clampLimit(%d) = %d, want %d", c.in, got, c.want)
		}
	}
}

// A log longer than the default must be truncated to MaxLearnings, and an
// explicit limit must be honoured exactly.
func TestProjectMemoryReadLimit(t *testing.T) {
	root := t.TempDir()
	tool := ProjectMemoryTool{Root: root}

	const seeded = 40
	for i := 0; i < seeded; i++ {
		if err := projectmem.AppendLearning(root, "main", fmt.Sprintf("learning %02d", i)); err != nil {
			t.Fatalf("seed %d failed: %v", i, err)
		}
	}

	// Default: exactly MaxLearnings, and the newest ones (so the window is
	// taken from the end of the file, not the beginning).
	result, err := tool.Execute(mainCtx(), json.RawMessage(`{"action":"read"}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := countLearningLines(result); got != projectmem.MaxLearnings {
		t.Fatalf("default limit: expected %d learnings, got %d:\n%s", projectmem.MaxLearnings, got, result)
	}
	if !strings.Contains(result, "learning 39") || strings.Contains(result, "learning 09\n") {
		t.Fatalf("default limit must show the newest entries and drop the oldest:\n%s", result)
	}

	// Explicit small limit.
	result, err = tool.Execute(mainCtx(), json.RawMessage(`{"action":"read","limit":1}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := countLearningLines(result); got != 1 {
		t.Fatalf("limit=1: expected 1 learning, got %d:\n%s", got, result)
	}
	if !strings.Contains(result, "learning 39") {
		t.Fatalf("limit=1 must keep the newest entry:\n%s", result)
	}

	// Oversized limits are clamped, not honoured: the file must stay a tail read.
	result, err = tool.Execute(mainCtx(), json.RawMessage(`{"action":"read","limit":5000}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := countLearningLines(result); got != seeded {
		t.Fatalf("limit=5000: expected all %d seeded learnings (clamped to 200), got %d", seeded, got)
	}
}

// The whole "read" reply is the one output path with no per-item bound, so it
// is capped end to end: an aggressive limit pays with a notice that quantifies
// the loss, while the ordinary default read of the very same log is never cut.
func TestProjectMemoryReadReplyIsCapped(t *testing.T) {
	root := t.TempDir()
	tool := ProjectMemoryTool{Root: root}

	const seeded = 200
	padding := strings.Repeat("x", 1000) // ~1 KiB per record, the on-disk budget
	for i := 0; i < seeded; i++ {
		if err := projectmem.AppendLearning(root, "main", fmt.Sprintf("learning %03d %s", i, padding)); err != nil {
			t.Fatalf("seed %d failed: %v", i, err)
		}
	}

	// The aggressive shape: limit 200 of ~1 KiB entries is ~205 KB unbounded,
	// and must come back at the cap with the omission spelled out.
	result, err := tool.Execute(mainCtx(), json.RawMessage(`{"action":"read","limit":200}`))
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	if !strings.Contains(result, "[truncated") {
		t.Fatalf("expected a truncation notice, got %d bytes ending:\n%s", len(result), result[len(result)-min(200, len(result)):])
	}
	if len(result) > maxReadBytes+256 {
		t.Fatalf("reply is %d bytes, want at most %d (cap + notice)", len(result), maxReadBytes+256)
	}
	if !strings.Contains(result, "bytes omitted") {
		t.Fatalf("the notice must state how much was omitted")
	}
	if !utf8.ValidString(result) {
		t.Fatal("the capped reply is not valid UTF-8")
	}
	if n := countLearningLines(result); n == 0 {
		t.Fatalf("the cap must still deliver content, got %d learning lines", n)
	}
	t.Logf("limit=200 reply: %d bytes over %d learning line(s)", len(result), countLearningLines(result))

	// The default shape (limit omitted) must never be cut: 8 KiB of notes plus
	// MaxLearnings entries fits well under the cap, so ordinary reads of this
	// same oversized log stay silent.
	result, err = tool.Execute(mainCtx(), json.RawMessage(`{"action":"read"}`))
	if err != nil {
		t.Fatalf("default read failed: %v", err)
	}
	if strings.Contains(result, "[truncated") {
		t.Fatalf("a default read (%d bytes, %d entries) must not be truncated:\n%s",
			len(result), projectmem.MaxLearnings, result)
	}
	if got := countLearningLines(result); got != projectmem.MaxLearnings {
		t.Fatalf("default read: expected %d learnings, got %d", projectmem.MaxLearnings, got)
	}
	t.Logf("default reply: %d bytes over %d learning line(s)", len(result), countLearningLines(result))
}

func TestProjectMemoryStatusAfterWrites(t *testing.T) {
	root := t.TempDir()
	tool := ProjectMemoryTool{Root: root}

	if _, err := tool.Execute(mainCtx(), json.RawMessage(`{"action":"note","text":"Some notes."}`)); err != nil {
		t.Fatalf("note failed: %v", err)
	}
	if err := projectmem.AppendLearning(root, "main", "one learning"); err != nil {
		t.Fatalf("seed failed: %v", err)
	}
	if err := projectmem.SaveState(root, projectmem.State{LastSessionID: "sess-42"}); err != nil {
		t.Fatalf("state seed failed: %v", err)
	}

	result, err := tool.Execute(mainCtx(), json.RawMessage(`{"action":"status"}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result, "Learnings recorded: 1") {
		t.Fatalf("expected 1 learning recorded:\n%s", result)
	}
	if !strings.Contains(result, "Last session: sess-42") {
		t.Fatalf("expected the state's last session id:\n%s", result)
	}
	if !strings.Contains(result, "Last updated: (never)") {
		t.Fatalf("expected a zero UpdatedAt to render as never:\n%s", result)
	}
	// Byte sizes are reported for the files that exist.
	if !strings.Contains(result, fmt.Sprintf("(%d bytes)", len("Some notes."))) {
		t.Fatalf("expected the notes byte size:\n%s", result)
	}
}

func TestLoadTodosReplacesListWithoutAliasing(t *testing.T) {
	var todos []Todo
	var mu sync.Mutex
	tool := CreateTodosTool{Todos: &todos, Mu: &mu}

	items := []Todo{{Text: "Restore A", Done: true}, {Text: "Restore B", Done: false}}
	tool.LoadTodos(items)

	if len(todos) != 2 || todos[0].Text != "Restore A" || !todos[0].Done || todos[1].Text != "Restore B" || todos[1].Done {
		t.Fatalf("todos not restored correctly: %+v", todos)
	}

	// The caller's backing array must not be the stored one: mutating it
	// afterwards cannot rewrite the live plan.
	items[0].Text = "MUTATED"
	items[0].Done = false
	if todos[0].Text != "Restore A" || !todos[0].Done {
		t.Fatalf("LoadTodos aliased the caller's slice: %+v", todos)
	}

	// A later call replaces rather than appends.
	tool.LoadTodos([]Todo{{Text: "Only"}})
	if len(todos) != 1 || todos[0].Text != "Only" {
		t.Fatalf("expected the list to be replaced, got: %+v", todos)
	}
}

func TestLoadTodosClearsWithEmptySlice(t *testing.T) {
	var todos []Todo
	var mu sync.Mutex
	tool := CreateTodosTool{Todos: &todos, Mu: &mu}

	tool.LoadTodos([]Todo{{Text: "A"}, {Text: "B"}})
	if len(todos) != 2 {
		t.Fatalf("expected 2 todos, got: %+v", todos)
	}
	tool.LoadTodos([]Todo{})
	if len(todos) != 0 {
		t.Fatalf("expected an empty slice to clear the list, got: %+v", todos)
	}
	// A nil batch clears as well: whether the stored slice ends up nil or
	// empty is an implementation detail, what must hold is that the list is
	// left with nothing in it.
	tool.LoadTodos(nil)
	if len(todos) != 0 {
		t.Fatalf("expected nil to clear the list too, got: %+v", todos)
	}
}

// A zero tool has no list to load into; crash recovery must not be able to
// panic on it.
func TestLoadTodosNilSafe(t *testing.T) {
	var zero CreateTodosTool
	zero.LoadTodos([]Todo{{Text: "ignored"}})
	zero.LoadTodos(nil)

	// Without a mutex either, and with no root, nothing panics.
	var todos []Todo
	CreateTodosTool{Todos: &todos}.LoadTodos([]Todo{{Text: "no mutex"}})
	if len(todos) != 1 || todos[0].Text != "no mutex" {
		t.Fatalf("expected the list to load without a mutex, got: %+v", todos)
	}
}

func TestProjectMemoryWritesStayInsideRoot(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "sub")
	if err := os.Mkdir(nested, 0o755); err != nil {
		t.Fatalf("mkdir failed: %v", err)
	}
	tool := ProjectMemoryTool{Root: nested}

	if _, err := tool.Execute(mainCtx(), json.RawMessage(`{"action":"append","text":"nested"}`)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err := os.Stat(projectmem.LearningsPath(nested)); err != nil {
		t.Fatalf("expected the learning under the configured root: %v", err)
	}
	if _, err := os.Stat(projectmem.Dir(root)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("writes escaped the configured root (err=%v)", err)
	}
}
