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
	if len(enum) != 5 {
		t.Fatalf("expected 5 actions in enum, got %v", action["enum"])
	}
	// "search" is appended, so the existing order is unchanged for anything a
	// saved conversation already asked for.
	for i, want := range []string{"read", "append", "note", "status", "search"} {
		if enum[i] != want {
			t.Fatalf("expected action %d to be %q, got %v", i, want, action["enum"])
		}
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
	// The facet tally describes records, so an empty log must not grow one —
	// nor the advice that goes with it. "0 with a key" would read as though
	// there were records to re-facet.
	lacksAll(t, result, "Facets on the records read", "record file-scoped facts")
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

// seedFacetedLog writes the two records the search tests need: one keyed,
// path-scoped, tagged fact and one unlabelled neighbour that must NOT come back
// from a matched search. The pair is deliberately the probe's shape — the
// identifier-plus-tag query is what clears the retrieve score floor, so the
// ranked branch is asserted on a genuinely ranked result instead of on a
// fallback that only looks ranked.
func seedFacetedLog(t *testing.T, root string) {
	t.Helper()
	if _, _, err := projectmem.AppendFact(root, common.MainAgentID, projectmem.Fact{
		Text:  "AutocompactDisarmed is honoured by the tui renderer",
		Key:   "disarm-flag",
		Kind:  projectmem.KindConstraint,
		Paths: []string{"internal/tui/state.go"},
		Tags:  []string{"tui"},
	}); err != nil {
		t.Fatalf("seed fact failed: %v", err)
	}
	if err := projectmem.AppendLearning(root, common.MainAgentID, "an unrelated note about flag parsing order"); err != nil {
		t.Fatalf("seed learning failed: %v", err)
	}
}

// containsAll / lacksAll keep the assertion lists readable: most of what these
// actions promise is a set of phrases in one reply, and reporting WHICH phrase
// went missing is the whole value of a failure here.
func containsAll(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Fatalf("reply missing %q:\n%s", w, out)
		}
	}
}

func lacksAll(t *testing.T, out string, absent ...string) {
	t.Helper()
	for _, a := range absent {
		if strings.Contains(out, a) {
			t.Fatalf("reply must not contain %q:\n%s", a, out)
		}
	}
}

// A search that matches is labelled relevance; a search whose candidates all
// fall below the score floor is a tail of the log and must be labelled as one.
// Ranked==false presented as "relevant" is the failure mode the whole
// Ranked/Note pair exists to prevent, so both headers are pinned, in both
// directions.
func TestProjectMemorySearchRanksHitsAndLabelsRecency(t *testing.T) {
	root := t.TempDir()
	tool := ProjectMemoryTool{Root: root}
	seedFacetedLog(t, root)

	// The query names a term that lives INSIDE the learning, as part of the
	// identifier "AutocompactDisarmed": identifier splitting is what makes a
	// half-remembered symbol find the record.
	out, err := tool.Execute(mainCtx(), json.RawMessage(`{"action":"search","query":"AutocompactDisarmed tui"}`))
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	containsAll(t, out,
		"# Project memory search",
		"Query: text=AutocompactDisarmed tui limit=8", // the caller's own query, echoed
		"Ranked by relevance (best first).",
		"AutocompactDisarmed is honoured by the tui renderer",
		// The facets are part of the answer, so a writer can see what it stored.
		"facets: (key=disarm-flag kind=constraint paths=internal/tui/state.go tags=tui)",
		"why: ",
		"term:autocompactdisarmed",
	)
	lacksAll(t, out, "NOT ranked by relevance", "an unrelated note about flag parsing order")
	if !strings.Contains(out, "Matches: 1 of 2 candidate(s)") {
		t.Fatalf("expected exactly one hit out of two candidates:\n%s", out)
	}

	// Nothing clears the floor. The reply is still a list — that is what makes
	// the header load-bearing — and the Note must carry the reason verbatim.
	out, err = tool.Execute(mainCtx(), json.RawMessage(`{"action":"search","query":"zzqqx nonexistentterm"}`))
	if err != nil {
		t.Fatalf("search failed: %v", err)
	}
	containsAll(t, out,
		"NOT ranked by relevance — recency fallback. Do not read this order as relevance.",
		"Note: no candidate cleared the score floor",
		"why: recency",
	)
	lacksAll(t, out, "Ranked by relevance (best first).")
}

// The `path` filter is matched against stored paths, which are always
// repo-relative, so the absolute path an agent is actually holding has to be
// converted (the late fix this pins) — and a path that cannot be converted has
// to be refused rather than dropped, because a dropped filter silently answers a
// wider question than the one asked.
func TestProjectMemorySearchPathFilter(t *testing.T) {
	root := t.TempDir()
	tool := ProjectMemoryTool{Root: root}
	seedFacetedLog(t, root)

	// ABSOLUTE INSIDE THE ROOT == the repo-relative form the fact was stored with.
	abs := filepath.Join(root, "internal/tui/state.go")
	out, err := tool.Execute(mainCtx(), json.RawMessage(fmt.Sprintf(`{"action":"search","path":%q}`, abs)))
	if err != nil {
		t.Fatalf("search by absolute path failed: %v", err)
	}
	containsAll(t, out,
		"Query: path=internal/tui/state.go", // echoed RELATIVE: that is what filtered the log
		"Note: filtered by path:internal/tui/state.go",
		"AutocompactDisarmed is honoured by the tui renderer",
		"Matches: 1 of 2 candidate(s)",
		"NOT ranked by relevance", // a path filter alone is not a ranking
	)
	lacksAll(t, out, abs)

	// OUTSIDE THE ROOT: refused, and unmistakably not a search result.
	out, err = tool.Execute(mainCtx(), json.RawMessage(`{"action":"search","path":"/etc/passwd"}`))
	if err != nil {
		t.Fatalf("the outside-root path must be a plain refusal, not an error: %v", err)
	}
	containsAll(t, out,
		`Search path "/etc/passwd" is outside the project root`,
		root,
		"nothing was searched",
		"repo-relative",
	)
	// No search reply may leak out: if the filter were merely ignored, this would
	// come back as a normal (wider) search and look like an answer.
	lacksAll(t, out, "# Project memory search", "Matches:", "AutocompactDisarmed", "an unrelated note")
}

// A faceted append must persist what survived normalisation and say so: the key
// is what supersede matches on, so an echo of the REQUEST rather than the stored
// record would advertise an update path that does not exist. An unknown kind
// costs the facet and never the write.
func TestProjectMemoryAppendPersistsFacets(t *testing.T) {
	root := t.TempDir()
	tool := ProjectMemoryTool{Root: root}

	// The realistic caller: a pretty key, an invented kind, an absolute path
	// inside the root, a path outside it, and a tag that is not a tag.
	args := fmt.Sprintf(`{"action":"append","text":"podman test copies .late/ back into the workspace","key":"Abs Key_Two","kind":"contrain","paths":[%q,"x/y.go","/etc/passwd"],"tags":["Go","bad tag!"]}`,
		filepath.Join(root, "cmd/late/project.go"))
	out, err := tool.Execute(subagentCtx(), json.RawMessage(args))
	if err != nil {
		t.Fatalf("faceted append failed: %v", err)
	}
	containsAll(t, out,
		"Recorded learning:", // the write SUCCEEDED despite the dropped kind
		"key=abs-key-two",    // canonical spelling, which is what supersede needs
		"paths=cmd/late/project.go,x/y.go",
		"tags=go",
		`kind "contrain" is not constraint|gotcha|decision|verification|other, so it was dropped`,
	)
	lacksAll(t, out, "kind=contrain") // never echo a facet that was not stored

	// A VALID kind is kept, and no warning rides along.
	out, err = tool.Execute(subagentCtx(), json.RawMessage(`{"action":"append","text":"run the podman suite with PKG set","key":"podman-sync","kind":"gotcha","paths":["test/late-podman-test.sh"],"tags":["test"]}`))
	if err != nil {
		t.Fatalf("append with a valid kind failed: %v", err)
	}
	containsAll(t, out, "Recorded learning:", "key=podman-sync", "kind=gotcha", "paths=test/late-podman-test.sh", "tags=test")
	lacksAll(t, out, "was dropped")

	// On disk: the facets are there, the absolute path is stored RELATIVE, the
	// outside path is gone, and the rejected kind left no trace at all.
	entries, err := projectmem.TailLearnings(root, 10, 0)
	if err != nil {
		t.Fatalf("tail failed: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 records, got %d: %+v", len(entries), entries)
	}
	first, second := entries[0], entries[1]
	if first.Key != "abs-key-two" || first.Kind != "" {
		t.Fatalf("expected key abs-key-two and an UNLABELLED kind, got %+v", first)
	}
	if strings.Join(first.Paths, ",") != "cmd/late/project.go,x/y.go" {
		t.Fatalf("absolute path was not stored relative (or the outside path survived): %+v", first.Paths)
	}
	if strings.Join(first.Tags, ",") != "go" {
		t.Fatalf("expected only the normalisable tag, got %+v", first.Tags)
	}
	if second.Key != "podman-sync" || second.Kind != projectmem.KindGotcha {
		t.Fatalf("expected the valid kind to persist, got %+v", second)
	}
	for _, l := range entries {
		for _, p := range l.Paths {
			if strings.HasPrefix(p, "/") || p == "" {
				t.Fatalf("a shared memory file must not store %q as an absolute path: %+v", p, l.Paths)
			}
		}
	}
	raw, err := os.ReadFile(projectmem.LearningsPath(root))
	if err != nil {
		t.Fatalf("learnings.jsonl was not written: %v", err)
	}
	if strings.Contains(string(raw), "contrain") {
		t.Fatalf("the rejected kind must not be stored at all:\n%s", raw)
	}
}

// A duplicated text is not appended, and the reply has to say so: reporting
// "Recorded" would leave the agent believing its updated wording (new key, new
// paths) exists when nothing at all was written.
func TestProjectMemoryAppendDuplicateIsReportedAndWritesNothing(t *testing.T) {
	root := t.TempDir()
	tool := ProjectMemoryTool{Root: root}

	const text = "CGO_ENABLED=0 is required for the release build"
	first, err := tool.Execute(subagentCtx(), json.RawMessage(fmt.Sprintf(`{"action":"append","text":%q}`, text)))
	if err != nil {
		t.Fatalf("first append failed: %v", err)
	}
	containsAll(t, first, "Recorded learning:")

	before, err := os.ReadFile(projectmem.LearningsPath(root))
	if err != nil {
		t.Fatalf("learnings.jsonl was not written: %v", err)
	}
	linesBefore := len(strings.Split(strings.TrimRight(string(before), "\n"), "\n"))

	// Whitespace cannot smuggle a duplicate past the check: the tool trims
	// before comparing.
	dup, err := tool.Execute(subagentCtx(), json.RawMessage(fmt.Sprintf(`{"action":"append","text":"  %s  "}`, text)))
	if err != nil {
		t.Fatalf("expected nil error from the duplicate refusal, got: %v", err)
	}
	containsAll(t, dup,
		"Already recorded at [",
		"nothing was written",
		"the same fact is in the log (from coder-subagent-0)",
		"append the new wording with the same 'key'",
	)
	lacksAll(t, dup, "Recorded learning:")
	// The timestamp quoted back is the ORIGINAL record's, which is the only
	// useful thing to quote: it is where the fact already sits.
	entries, err := projectmem.TailLearnings(root, 10, 0)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected the log to hold exactly 1 record, got %+v (err=%v)", entries, err)
	}
	if !strings.Contains(dup, "["+entries[0].TS+"]") {
		t.Fatalf("expected the original record's timestamp %q back:\n%s", entries[0].TS, dup)
	}

	after, err := os.ReadFile(projectmem.LearningsPath(root))
	if err != nil {
		t.Fatalf("learnings.jsonl disappeared: %v", err)
	}
	if linesAfter := len(strings.Split(strings.TrimRight(string(after), "\n"), "\n")); linesAfter != linesBefore {
		t.Fatalf("a duplicate append changed the log from %d to %d lines:\n%s", linesBefore, linesAfter, after)
	}
}

// status tallies the facets retrieval has to work with, because a log with no
// paths can only ever be found by text.
func TestProjectMemoryStatusReportsFacetTally(t *testing.T) {
	root := t.TempDir()
	tool := ProjectMemoryTool{Root: root}

	// One record per facet combination: key+paths, kind only, and a bare fact.
	if _, _, err := projectmem.AppendFact(root, common.MainAgentID, projectmem.Fact{
		Text:  "keyed and pathed fact",
		Key:   "build-order",
		Paths: []string{"Makefile"},
	}); err != nil {
		t.Fatalf("seed 1 failed: %v", err)
	}
	if _, _, err := projectmem.AppendFact(root, common.MainAgentID, projectmem.Fact{
		Text: "kinded fact",
		Kind: projectmem.KindVerification,
	}); err != nil {
		t.Fatalf("seed 2 failed: %v", err)
	}
	if err := projectmem.AppendLearning(root, common.MainAgentID, "a bare fact with no facets at all"); err != nil {
		t.Fatalf("seed 3 failed: %v", err)
	}

	result, err := tool.Execute(mainCtx(), json.RawMessage(`{"action":"status"}`))
	if err != nil {
		t.Fatalf("status failed: %v", err)
	}
	containsAll(t, result,
		"Learnings recorded: 3",
		"Facets on the records read: 1 with a key, 1 with a kind, 1 with paths",
		"record file-scoped facts with 'paths'",
	)
}
