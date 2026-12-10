package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"late/internal/client"
	"late/internal/common"
	"late/internal/orchestrator"
	"late/internal/projectmem"
	"late/internal/session"
	"late/internal/tool"
)

// TestNewSubagentOrchestratorWithGemmaThinking verifies that the gemmaThinking
// parameter correctly prepends the <|think|> token to the system prompt
func TestNewSubagentOrchestratorWithGemmaThinking(t *testing.T) {
	// Create a mock client
	cfg := client.Config{BaseURL: "http://localhost:9931"}
	c := client.NewClient(cfg)

	// Create a mock parent session. Spawning a subagent reserves the parent's
	// next child sequence via NextChildID → UpdateSubagentSeq, which persists
	// the parent's .meta.json sidecar into the sessions dir — redirect the
	// sessions dir to a temp dir so nothing lands in the real user dir.
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	mockHistoryPath := filepath.Join(tmp, "mock-session.json")
	mockHistory := []client.ChatMessage{}
	mockSession := session.New(c, mockHistoryPath, mockHistory, "mock system prompt", true)
	parent := orchestrator.NewBaseOrchestrator("parent", mockSession, nil, 100)

	// Test with gemmaThinking = true
	enabledTools := map[string]bool{"bash": true}
	child, err := NewSubagentOrchestrator(
		c,
		"test goal",
		[]string{},
		"coder",
		enabledTools,
		false, // injectCWD
		true,  // gemmaThinking
		100,   // maxTurns
		"",    // parentSessionID
		false, // saveSubagentHistory
		parent,
		nil, // messenger
	)

	if err != nil {
		t.Fatalf("Failed to create subagent orchestrator: %v", err)
	}

	// Get the session from the child orchestrator
	childBase, ok := child.(*orchestrator.BaseOrchestrator)
	if !ok {
		t.Fatalf("Expected BaseOrchestrator, got %T", child)
	}

	sess := childBase.Session()

	// Check that the system prompt has the <|think|> prefix
	systemPrompt := sess.SystemPrompt()
	if !strings.HasPrefix(systemPrompt, "<|think|>") {
		t.Errorf("Expected system prompt to start with '<|think|>', got: %s", systemPrompt[:min(50, len(systemPrompt))]+"...")
	}

	// Test with gemmaThinking = false
	child2, err := NewSubagentOrchestrator(
		c,
		"test goal",
		[]string{},
		"coder",
		enabledTools,
		false, // injectCWD
		false, // gemmaThinking
		100,   // maxTurns
		"",    // parentSessionID
		false, // saveSubagentHistory
		parent,
		nil, // messenger
	)

	if err != nil {
		t.Fatalf("Failed to create subagent orchestrator: %v", err)
	}

	childBase2, ok := child2.(*orchestrator.BaseOrchestrator)
	if !ok {
		t.Fatalf("Expected BaseOrchestrator, got %T", child2)
	}

	sess2 := childBase2.Session()

	// Check that the system prompt does NOT have the <|think|> prefix
	systemPrompt2 := sess2.SystemPrompt()
	if strings.HasPrefix(systemPrompt2, "<|think|>") {
		t.Errorf("Expected system prompt NOT to start with '<|think|>', got: %s", systemPrompt2[:min(50, len(systemPrompt2))]+"...")
	}
}

// TestNewSubagentOrchestratorGemmaThinkingWithCWD verifies that gemmaThinking
// works correctly together with injectCWD
func TestNewSubagentOrchestratorGemmaThinkingWithCWD(t *testing.T) {
	cfg := client.Config{BaseURL: "http://localhost:9931"}
	c := client.NewClient(cfg)

	// Spawning a subagent persists the parent's .meta.json sidecar (see
	// TestNewSubagentOrchestratorWithGemmaThinking) — redirect the sessions
	// dir to a temp dir.
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	// Create a mock parent session
	mockHistoryPath := filepath.Join(tmp, "mock-session.json")
	mockHistory := []client.ChatMessage{}
	mockSession := session.New(c, mockHistoryPath, mockHistory, "mock system prompt", true)
	parent := orchestrator.NewBaseOrchestrator("parent", mockSession, nil, 100)

	enabledTools := map[string]bool{"bash": true}
	child, err := NewSubagentOrchestrator(
		c,
		"test goal",
		[]string{},
		"coder",
		enabledTools,
		true,  // injectCWD
		true,  // gemmaThinking
		100,   // maxTurns
		"",    // parentSessionID
		false, // saveSubagentHistory
		parent,
		nil, // messenger
	)

	if err != nil {
		t.Fatalf("Failed to create subagent orchestrator: %v", err)
	}

	childBase, ok := child.(*orchestrator.BaseOrchestrator)
	if !ok {
		t.Fatalf("Expected BaseOrchestrator, got %T", child)
	}

	sess := childBase.Session()
	systemPrompt := sess.SystemPrompt()

	// Verify <|think|> is at the very beginning
	if !strings.HasPrefix(systemPrompt, "<|think|>") {
		t.Errorf("Expected system prompt to start with '<|think|>'")
	}

	// Verify ${{CWD}} was replaced with actual CWD
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Failed to get CWD: %v", err)
	}

	if !strings.Contains(systemPrompt, cwd) {
		t.Errorf("Expected system prompt to contain CWD '%s'", cwd)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// TestNewSubagentOrchestratorID verifies that the created subagent ID contains its agent type
func TestNewSubagentOrchestratorID(t *testing.T) {
	// Spawning a subagent persists the parent's .meta.json sidecar (see
	// TestNewSubagentOrchestratorWithGemmaThinking) — redirect the sessions
	// dir to a temp dir.
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	cfg := client.Config{BaseURL: "http://localhost:9931"}
	c := client.NewClient(cfg)
	mockSession := session.New(c, filepath.Join(tmp, "mock-session.json"), []client.ChatMessage{}, "mock system prompt", true)
	parent := orchestrator.NewBaseOrchestrator("parent", mockSession, nil, 100)

	child, err := NewSubagentOrchestrator(
		c,
		"test goal",
		[]string{},
		"coder",
		map[string]bool{"bash": true},
		false,
		false,
		100,
		"",
		false,
		parent,
		nil,
	)
	if err != nil {
		t.Fatalf("Failed to create subagent: %v", err)
	}

	if !strings.Contains(child.ID(), "coder") {
		t.Errorf("Expected child ID to contain 'coder', got %s", child.ID())
	}
}

// TestNewSubagentOrchestrator_ConcurrentSpawn is the FR2 regression test:
// concurrent spawns against a shared parent must never mint duplicate child IDs.
func TestNewSubagentOrchestrator_ConcurrentSpawn(t *testing.T) {
	// Each spawn persists the parent's .meta.json sidecar (see
	// TestNewSubagentOrchestratorWithGemmaThinking) — 16 concurrent spawns
	// would hammer the real sessions dir without the redirect.
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	cfg := client.Config{BaseURL: "http://localhost:9931"}
	c := client.NewClient(cfg)

	// Create a shared mock parent session and orchestrator
	mockSession := session.New(c, filepath.Join(tmp, "mock-session.json"), []client.ChatMessage{}, "mock system prompt", true)
	parent := orchestrator.NewBaseOrchestrator("parent", mockSession, nil, 10)

	const numSpawn = 16
	var wg sync.WaitGroup
	var mu sync.Mutex
	ids := make([]string, 0, numSpawn)

	for i := 0; i < numSpawn; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()

			child, err := NewSubagentOrchestrator(
				c,
				"goal",
				nil,
				"researcher",
				map[string]bool{}, // enabledTools
				false,             // injectCWD
				false,             // gemmaThinking
				10,                // maxTurns
				"",                // parentSessionID
				false,             // saveSubagentHistory
				parent,
				nil, // messenger
			)
			if err != nil {
				t.Errorf("Failed to create subagent orchestrator: %v", err)
				return
			}

			mu.Lock()
			ids = append(ids, child.ID())
			mu.Unlock()
		}()
	}
	wg.Wait()

	if len(ids) != numSpawn {
		t.Fatalf("Expected %d spawned orchestrators, got %d", numSpawn, len(ids))
	}

	// Assert all IDs are unique (no collisions)
	seen := make(map[string]bool, numSpawn)
	for _, id := range ids {
		if seen[id] {
			t.Errorf("Duplicate child ID minted by concurrent spawns: %s", id)
		}
		seen[id] = true
	}

	if n := len(parent.Children()); n != numSpawn {
		t.Errorf("Expected parent to have %d children, got %d", numSpawn, n)
	}
}

// setSessionDirForTest points session.SessionDir at dir for the duration of
// the test, restoring the previous value on cleanup.
func setSessionDirForTest(t *testing.T, dir string) {
	t.Helper()
	oldDir := session.SessionDir
	session.SessionDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { session.SessionDir = oldDir })
}

// walkRegularFiles returns the paths of all regular files under root.
func walkRegularFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Failed to walk %s: %v", root, err)
	}
	return files
}

// TestNewSubagentOrchestrator_PersistsWhenOptedIn verifies that with
// saveSubagentHistory=true the subagent's initial goal message is persisted to
// <SessionDir()>/<parentSessionID>/subagents/<childID>.json, and that subagent
// sessions never write a .meta.json sidecar.
func TestNewSubagentOrchestrator_PersistsWhenOptedIn(t *testing.T) {
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	cfg := client.Config{BaseURL: "http://localhost:9931"}
	c := client.NewClient(cfg)

	mockSession := session.New(c, "/tmp/mock-session.json", []client.ChatMessage{}, "mock system prompt", true)
	parent := orchestrator.NewBaseOrchestrator("parent", mockSession, nil, 10)

	const goal = "persist me"
	_, err := NewSubagentOrchestrator(
		c,
		goal,
		[]string{},
		"researcher",
		map[string]bool{}, // enabledTools
		false,             // injectCWD
		false,             // gemmaThinking
		10,                // maxTurns
		"session-test",    // parentSessionID
		true,              // saveSubagentHistory
		parent,
		nil, // messenger
	)
	if err != nil {
		t.Fatalf("Failed to create subagent orchestrator: %v", err)
	}

	historyPath := filepath.Join(tmp, "session-test", "subagents", "researcher-subagent-0.json")
	if _, err := os.Stat(historyPath); err != nil {
		t.Fatalf("Expected subagent history file %s to exist: %v", historyPath, err)
	}

	data, err := os.ReadFile(historyPath)
	if err != nil {
		t.Fatalf("Failed to read subagent history file: %v", err)
	}

	var msgs []client.ChatMessage
	if err := json.Unmarshal(data, &msgs); err != nil {
		t.Fatalf("Failed to unmarshal subagent history file: %v", err)
	}
	if len(msgs) < 1 {
		t.Fatalf("Expected at least 1 message in subagent history, got %d", len(msgs))
	}

	foundGoal := false
	for _, msg := range msgs {
		if strings.Contains(msg.Content.String(), goal) {
			foundGoal = true
			break
		}
	}
	if !foundGoal {
		t.Errorf("Expected a message containing goal %q, got %d messages", goal, len(msgs))
	}
	if strings.HasSuffix(msgs[0].Content.String(), "\n") {
		t.Errorf("Initial goal message should not have trailing newlines, got: %q", msgs[0].Content.String())
	}

	// The parent sequence reservation writes its root metadata sidecar. Subagent
	// sessions themselves must never write nested .meta.json sidecars.
	rootMetaPath := filepath.Join(tmp, "mock-session.meta.json")
	for _, f := range walkRegularFiles(t, tmp) {
		if strings.HasSuffix(f, ".meta.json") && f != rootMetaPath {
			t.Errorf("Unexpected .meta.json file written by subagent session: %s", f)
		}
	}
}

// TestNewSubagentOrchestrator_RejectsUnsafeParentSessionID verifies that an
// unsafe parentSessionID (e.g. "..") is rejected at history path resolution
// before anything is written to the session directory (defense in depth;
// Phase 2 makes this unreachable from production).
func TestNewSubagentOrchestrator_RejectsUnsafeParentSessionID(t *testing.T) {
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	cfg := client.Config{BaseURL: "http://localhost:9931"}
	c := client.NewClient(cfg)

	mockSession := session.New(c, "/tmp/mock-session.json", []client.ChatMessage{}, "mock system prompt", true)
	parent := orchestrator.NewBaseOrchestrator("parent", mockSession, nil, 10)

	const goal = "persist me"
	_, err := NewSubagentOrchestrator(
		c,
		goal,
		[]string{},
		"coder",
		map[string]bool{}, // enabledTools
		false,             // injectCWD
		false,             // gemmaThinking
		10,                // maxTurns
		"..",              // parentSessionID
		true,              // saveSubagentHistory
		parent,
		nil, // messenger
	)
	if err == nil {
		t.Fatalf("Expected error for unsafe parentSessionID, got nil")
	}
	if !strings.Contains(err.Error(), "failed to resolve subagent history path") {
		t.Errorf("Expected error to contain %q, got: %v", "failed to resolve subagent history path", err)
	}

	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatalf("Failed to read temp sessions dir: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("Expected zero entries in temp sessions dir, got %d: %v", len(entries), entries)
	}
}

// TestNewSubagentOrchestrator_InMemoryByDefault verifies that with
// saveSubagentHistory=false the subagent session is fully in-memory: nothing
// (not even a directory artifact) is written to the session directory.
func TestNewSubagentOrchestrator_InMemoryByDefault(t *testing.T) {
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	cfg := client.Config{BaseURL: "http://localhost:9931"}
	c := client.NewClient(cfg)

	mockSession := session.New(c, "/tmp/mock-session.json", []client.ChatMessage{}, "mock system prompt", true)
	parent := orchestrator.NewBaseOrchestrator("parent", mockSession, nil, 10)

	_, err := NewSubagentOrchestrator(
		c,
		"test goal",
		[]string{},
		"researcher",
		map[string]bool{}, // enabledTools
		false,             // injectCWD
		false,             // gemmaThinking
		10,                // maxTurns
		"session-test",    // parentSessionID
		false,             // saveSubagentHistory
		parent,
		nil, // messenger
	)
	if err != nil {
		t.Fatalf("Failed to create subagent orchestrator: %v", err)
	}

	rootMetaPath := filepath.Join(tmp, "mock-session.meta.json")
	for _, f := range walkRegularFiles(t, tmp) {
		if f != rootMetaPath {
			t.Errorf("Expected only root metadata when saveSubagentHistory=false, found: %s", f)
		}
	}
}

// TestNewSubagentOrchestrator_SecondSpawnGetsNextID verifies that two spawns
// against the same parent mint distinct child IDs, producing two separate
// history files (no overwrite/collision).
func TestNewSubagentOrchestrator_SecondSpawnGetsNextID(t *testing.T) {
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	cfg := client.Config{BaseURL: "http://localhost:9931"}
	c := client.NewClient(cfg)

	mockSession := session.New(c, "/tmp/mock-session.json", []client.ChatMessage{}, "mock system prompt", true)
	parent := orchestrator.NewBaseOrchestrator("parent", mockSession, nil, 10)

	const goal = "persist me"
	spawn := func() {
		_, err := NewSubagentOrchestrator(
			c,
			goal,
			[]string{},
			"researcher",
			map[string]bool{}, // enabledTools
			false,             // injectCWD
			false,             // gemmaThinking
			10,                // maxTurns
			"session-test",    // parentSessionID
			true,              // saveSubagentHistory
			parent,
			nil, // messenger
		)
		if err != nil {
			t.Fatalf("Failed to create subagent orchestrator: %v", err)
		}
	}

	spawn()
	spawn()

	subagentsDir := filepath.Join(tmp, "session-test", "subagents")
	for _, name := range []string{"researcher-subagent-0.json", "researcher-subagent-1.json"} {
		p := filepath.Join(subagentsDir, name)
		if _, err := os.Stat(p); err != nil {
			t.Errorf("Expected subagent history file %s to exist: %v", p, err)
		}
	}
}

func TestNewSubagentOrchestrator_ResumedParentUsesNextHistoryPath(t *testing.T) {
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	c := client.NewClient(client.Config{BaseURL: "http://localhost:9931"})
	historyPath := filepath.Join(tmp, "session-test.json")
	saveHistories := true
	parentSession := session.New(c, historyPath, nil, "mock system prompt", true)
	parentSession.SetSubagentMetadata(0, &saveHistories)
	parent := orchestrator.NewBaseOrchestrator("parent", parentSession, nil, 10)

	first, err := NewSubagentOrchestrator(c, "first goal", nil, "researcher", map[string]bool{}, false, false, 10, "session-test", true, parent, nil)
	if err != nil {
		t.Fatalf("first NewSubagentOrchestrator() error = %v", err)
	}
	if first.ID() != "researcher-subagent-0" {
		t.Fatalf("first child ID = %q, want researcher-subagent-0", first.ID())
	}

	firstHistoryPath := filepath.Join(tmp, "session-test", "subagents", "researcher-subagent-0.json")
	firstHistory, err := os.ReadFile(firstHistoryPath)
	if err != nil {
		t.Fatalf("ReadFile(first child history) error = %v", err)
	}

	meta, err := session.LoadSessionMeta("session-test")
	if err != nil {
		t.Fatalf("LoadSessionMeta() error = %v", err)
	}
	resumedSession := session.New(c, historyPath, nil, "mock system prompt", true)
	resumedSession.SetSubagentMetadata(meta.SubagentSeq, meta.SaveSubagentHistories)
	resumedParent := orchestrator.NewBaseOrchestrator("parent", resumedSession, nil, 10)

	second, err := NewSubagentOrchestrator(c, "second goal", nil, "coder", map[string]bool{}, false, false, 10, "session-test", true, resumedParent, nil)
	if err != nil {
		t.Fatalf("resumed NewSubagentOrchestrator() error = %v", err)
	}
	if second.ID() != "coder-subagent-1" {
		t.Errorf("resumed child ID = %q, want coder-subagent-1", second.ID())
	}
	if _, err := os.Stat(filepath.Join(tmp, "session-test", "subagents", "coder-subagent-1.json")); err != nil {
		t.Errorf("second child history was not created: %v", err)
	}
	updatedFirstHistory, err := os.ReadFile(firstHistoryPath)
	if err != nil {
		t.Fatalf("ReadFile(first child history after resume) error = %v", err)
	}
	if string(updatedFirstHistory) != string(firstHistory) {
		t.Error("resumed child creation overwrote the original child history")
	}
}

// TestSubagentRegistryHasNoTodoTools verifies that a spawned subagent NEVER
// receives todo tools in its registry, even when enabledTools includes them.
func TestSubagentRegistryHasNoTodoTools(t *testing.T) {
	// Spawning a subagent persists the parent's .meta.json sidecar (see
	// TestNewSubagentOrchestratorWithGemmaThinking) — redirect the sessions
	// dir to a temp dir.
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	cfg := client.Config{BaseURL: "http://localhost:9931"}
	c := client.NewClient(cfg)

	mockSession := session.New(c, filepath.Join(tmp, "mock-session.json"), []client.ChatMessage{}, "mock system prompt", true)
	parent := orchestrator.NewBaseOrchestrator("parent", mockSession, nil, 100)

	enabledTools := map[string]bool{
		"read_file":    true,
		"create_todos": true,
		"list_todos":   true,
		"finish_todo":  true,
	}

	child, err := NewSubagentOrchestrator(
		c,
		"test goal",
		[]string{},
		"coder",
		enabledTools,
		false,
		false,
		100,
		"",
		false,
		parent,
		nil,
	)
	if err != nil {
		t.Fatalf("Failed to create subagent orchestrator: %v", err)
	}

	childBase, ok := child.(*orchestrator.BaseOrchestrator)
	if !ok {
		t.Fatalf("Expected BaseOrchestrator, got %T", child)
	}

	sess := childBase.Session()

	if sess.Registry.Get("create_todos") != nil {
		t.Fatalf("expected subagent registry to NOT contain create_todos")
	}
	if sess.Registry.Get("list_todos") != nil {
		t.Fatalf("expected subagent registry to NOT contain list_todos")
	}
	if sess.Registry.Get("finish_todo") != nil {
		t.Fatalf("expected subagent registry to NOT contain finish_todo")
	}
	if sess.Registry.Get("read_file") == nil {
		t.Fatalf("expected subagent registry to contain read_file")
	}
}

func TestSubagentRegistryDoesNotInheritSpawnTools(t *testing.T) {
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	c := client.NewClient(client.Config{BaseURL: "http://localhost:9931"})
	mockSession := session.New(c, filepath.Join(tmp, "mock-session.json"), []client.ChatMessage{}, "mock system prompt", true)
	mockSession.Registry.Register(tool.SpawnSubagentTool{})
	mockSession.Registry.Register(tool.SpawnSubagentsTool{})
	parent := orchestrator.NewBaseOrchestrator(common.MainAgentID, mockSession, nil, 100)

	child, err := NewSubagentOrchestrator(
		c,
		"test goal",
		nil,
		"coder",
		map[string]bool{"read_file": true},
		false,
		false,
		100,
		"",
		false,
		parent,
		nil,
	)
	if err != nil {
		t.Fatalf("Failed to create subagent orchestrator: %v", err)
	}

	childReg := child.Registry()
	for _, forbidden := range []string{"spawn_subagent", "spawn_subagents", "batch_spawn_subagents"} {
		if childReg.Get(forbidden) != nil {
			t.Fatalf("expected subagent registry NOT to contain %s", forbidden)
		}
	}
}

// memoryBlockHeader is projectmem's block header, duplicated rather than
// imported because the constant is unexported there.
const memoryBlockHeader = "# Project memory"

// setProjectMemoryRootForTest installs root as the process-wide project-memory
// root for the duration of the test, restoring the previous value on cleanup —
// the default is "" (feature off) and no test may leak a root into another.
func setProjectMemoryRootForTest(t *testing.T, root string) {
	t.Helper()
	prev := ProjectMemoryRoot()
	SetProjectMemoryRoot(root)
	t.Cleanup(func() { SetProjectMemoryRoot(prev) })
}

// writeMemoryFile writes one file of a fake project memory tree, creating
// <root>/.late when needed. It bypasses projectmem's own writers so a test can
// plant bytes the package would never produce (a corrupt learnings tail).
func writeMemoryFile(t *testing.T, root, name, body string) {
	t.Helper()
	dir := filepath.Join(root, ".late")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("MkdirAll(%s) error = %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile(%s) error = %v", name, err)
	}
}

// TestProjectMemorySectionOff pins the default: an empty root is the feature
// being off, and off means no section at all — not an empty heading.
func TestProjectMemorySectionOff(t *testing.T) {
	if got := projectMemorySection(""); got != "" {
		t.Errorf("projectMemorySection(\"\") = %q, want \"\"", got)
	}
}

// TestProjectMemorySectionEmptyDir asserts a project with no .late/ at all —
// and one that has the directory but nothing worth saying — renders nothing.
func TestProjectMemorySectionEmptyDir(t *testing.T) {
	root := t.TempDir()
	if got := projectMemorySection(root); got != "" {
		t.Errorf("projectMemorySection(empty dir) = %q, want \"\"", got)
	}

	writeMemoryFile(t, root, "NOTES.md", "   \n\n")
	if got := projectMemorySection(root); got != "" {
		t.Errorf("projectMemorySection(whitespace-only notes) = %q, want \"\"", got)
	}
}

// TestProjectMemorySectionRendersNotesAndLearnings is the happy path: both the
// curated note and the append-only tail must reach the prompt.
func TestProjectMemorySectionRendersNotesAndLearnings(t *testing.T) {
	root := t.TempDir()
	const note = "Durable decision: this repo builds with `make test`."
	if err := projectmem.SaveNotes(root, note+"\n"); err != nil {
		t.Fatalf("SaveNotes() error = %v", err)
	}
	const learnings = 3
	for i := 0; i < learnings; i++ {
		text := fmt.Sprintf("learning number %d", i)
		if err := projectmem.AppendLearning(root, "main", text); err != nil {
			t.Fatalf("AppendLearning() error = %v", err)
		}
	}

	got := projectMemorySection(root)
	if !strings.HasPrefix(got, memoryBlockHeader) {
		t.Errorf("section does not start with the memory header, got:\n%s", got)
	}
	if !strings.Contains(got, note) {
		t.Errorf("section is missing the note %q, got:\n%s", note, got)
	}
	if !strings.Contains(got, "learning number 2") || !strings.Contains(got, "learning number 0") {
		t.Errorf("section is missing the learnings, got:\n%s", got)
	}
	if !strings.Contains(got, root) {
		t.Errorf("section does not name the project root %q, got:\n%s", root, got)
	}
	// RenderBlock's contract: no trailing newline, because the caller adds the
	// separator and the prompt must not gain a blank line.
	if strings.HasSuffix(got, "\n") {
		t.Errorf("section has a trailing newline, got %q", got[len(got)-20:])
	}
}

// TestProjectMemorySectionCorruptLearningsStillRendersNotes pins the
// best-effort contract: a torn or hand-mangled learnings tail must not cost
// the subagent its curated notes, and must not panic.
func TestProjectMemorySectionCorruptLearningsStillRendersNotes(t *testing.T) {
	root := t.TempDir()
	const note = "Notes survive a corrupt tail."
	writeMemoryFile(t, root, "NOTES.md", note+"\n")
	writeMemoryFile(t, root, "learnings.jsonl", "{not json")

	got := projectMemorySection(root)
	if !strings.Contains(got, note) {
		t.Errorf("notes missing after a corrupt learnings tail, got:\n%s", got)
	}
}

// TestProjectMemorySectionCorruptNotesStaysBestEffort covers the other half: a
// directory where nothing parses still yields either nothing or a section —
// never a panic and never an error path.
func TestProjectMemorySectionCorruptNotesStaysBestEffort(t *testing.T) {
	root := t.TempDir()
	writeMemoryFile(t, root, "NOTES.md", "\xff\xfe binary bytes\x00")
	writeMemoryFile(t, root, "learnings.jsonl", "\x00\x01 not jsonl\n")

	if got := projectMemorySection(root); got != "" && !strings.HasPrefix(got, memoryBlockHeader) {
		t.Errorf("section is neither empty nor a memory block: %q", got)
	}
}

// TestProjectMemorySectionHonoursBudget pins the subagent budget: NOTES.md is
// read under projectmem's own read guard, but the RENDERED block must fit the
// smaller budget passed here (projectmem.NotesBudget/2), not the 8 KiB the
// orchestrator pays for.
func TestProjectMemorySectionHonoursBudget(t *testing.T) {
	root := t.TempDir()
	const noteBytes = 40000
	if err := projectmem.SaveNotes(root, strings.Repeat("x", noteBytes)); err != nil {
		t.Fatalf("SaveNotes() error = %v", err)
	}
	if err := projectmem.AppendLearning(root, "main", "a learning that must also fit"); err != nil {
		t.Fatalf("AppendLearning() error = %v", err)
	}

	got := projectMemorySection(root)
	if got == "" {
		t.Fatal("projectMemorySection() = \"\", want a rendered block")
	}
	if budget := projectmem.NotesBudget / 2; len(got) > budget {
		t.Errorf("section len = %d, want <= %d (projectmem.NotesBudget/2)", len(got), budget)
	}
}

// TestProjectMemorySectionMissingDirIsNotAnError asserts a root that does not
// exist (a stale -project root, a deleted checkout) degrades to no section.
func TestProjectMemorySectionMissingDirIsNotAnError(t *testing.T) {
	root := filepath.Join(t.TempDir(), "does-not-exist")
	if got := projectMemorySection(root); got != "" {
		t.Errorf("projectMemorySection(missing root) = %q, want \"\"", got)
	}
}

// TestSetProjectMemoryRootRoundTrip covers the exported knob: it defaults to
// off, a root round-trips, "" switches it back off, and concurrent readers and
// writers are safe under -race (spawns are concurrent).
func TestSetProjectMemoryRootRoundTrip(t *testing.T) {
	setProjectMemoryRootForTest(t, "") // restore the default for this test

	const root = "/tmp/some-project"
	SetProjectMemoryRoot(root)
	if got := ProjectMemoryRoot(); got != root {
		t.Errorf("ProjectMemoryRoot() = %q, want %q", got, root)
	}
	SetProjectMemoryRoot("")
	if got := ProjectMemoryRoot(); got != "" {
		t.Errorf("ProjectMemoryRoot() = %q after reset, want \"\"", got)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); SetProjectMemoryRoot(t.TempDir()) }()
		go func() { defer wg.Done(); _ = ProjectMemoryRoot() }()
	}
	wg.Wait()
}

// TestNewSubagentOrchestrator_AppendsProjectMemory is the wiring test: with a
// root installed, the child's first message carries the memory block AFTER the
// context-files block (and the goal still leads the message).
func TestNewSubagentOrchestrator_AppendsProjectMemory(t *testing.T) {
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	root := t.TempDir()
	const note = "Durable note for children."
	if err := projectmem.SaveNotes(root, note+"\n"); err != nil {
		t.Fatalf("SaveNotes() error = %v", err)
	}
	if err := projectmem.AppendLearning(root, "main", "A learning for children."); err != nil {
		t.Fatalf("AppendLearning() error = %v", err)
	}
	setProjectMemoryRootForTest(t, root)

	ctxDir := t.TempDir()
	ctxFile := filepath.Join(ctxDir, "ctx.txt")
	if err := os.WriteFile(ctxFile, []byte("ctx body"), 0o600); err != nil {
		t.Fatalf("WriteFile(ctx) error = %v", err)
	}

	c := client.NewClient(client.Config{BaseURL: "http://localhost:9931"})
	mockSession := session.New(c, filepath.Join(tmp, "mock-session.json"), []client.ChatMessage{}, "mock system prompt", true)
	parent := orchestrator.NewBaseOrchestrator("parent", mockSession, nil, 10)

	child, err := NewSubagentOrchestrator(
		c,
		"the goal",
		[]string{ctxFile},
		"coder",
		map[string]bool{}, // enabledTools
		false,             // injectCWD
		false,             // gemmaThinking
		10,                // maxTurns
		"",                // parentSessionID
		false,             // saveSubagentHistory
		parent,
		nil, // messenger
	)
	if err != nil {
		t.Fatalf("NewSubagentOrchestrator() error = %v", err)
	}

	msgs := child.(*orchestrator.BaseOrchestrator).Session().HistorySnapshot()
	if len(msgs) == 0 {
		t.Fatal("child session has no initial message")
	}
	initial := msgs[0].Content.String()

	goalIdx := strings.Index(initial, "Goal: the goal")
	ctxIdx := strings.Index(initial, "Context Files:")
	memIdx := strings.Index(initial, memoryBlockHeader)
	if goalIdx < 0 || ctxIdx < 0 || memIdx < 0 {
		t.Fatalf("initial message is missing a part:\n%s", initial)
	}
	if !(goalIdx < ctxIdx && ctxIdx < memIdx) {
		t.Errorf("want goal < context files < memory, got %d < %d < %d", goalIdx, ctxIdx, memIdx)
	}
	if !strings.Contains(initial, note) || !strings.Contains(initial, "A learning for children.") {
		t.Errorf("memory content missing from the initial message:\n%s", initial)
	}
	if strings.HasSuffix(initial, "\n") || strings.Contains(initial, memoryBlockHeader+"\n\n\n") {
		t.Errorf("initial message gained stray whitespace:\n%q", initial[len(initial)-40:])
	}
}

// TestNewSubagentOrchestrator_NoProjectMemoryByDefault pins that an unset root
// leaves the initial message exactly as it was before the feature existed: no
// header, no separator, no trailing blank line.
func TestNewSubagentOrchestrator_NoProjectMemoryByDefault(t *testing.T) {
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)
	setProjectMemoryRootForTest(t, "")

	c := client.NewClient(client.Config{BaseURL: "http://localhost:9931"})
	mockSession := session.New(c, filepath.Join(tmp, "mock-session.json"), []client.ChatMessage{}, "mock system prompt", true)
	parent := orchestrator.NewBaseOrchestrator("parent", mockSession, nil, 10)

	child, err := NewSubagentOrchestrator(c, "the goal", nil, "coder", map[string]bool{}, false, false, 10, "", false, parent, nil)
	if err != nil {
		t.Fatalf("NewSubagentOrchestrator() error = %v", err)
	}

	initial := child.(*orchestrator.BaseOrchestrator).Session().HistorySnapshot()[0].Content.String()
	if initial != "Goal: the goal" {
		t.Errorf("initial message = %q, want exactly %q", initial, "Goal: the goal")
	}
}
