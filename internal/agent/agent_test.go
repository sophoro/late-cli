package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"late/internal/client"
	"late/internal/common"
	"late/internal/orchestrator"
	"late/internal/projectmem"
	"late/internal/session"
	"late/internal/subagent"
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
		nil, // subagentRegistry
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
		nil, // subagentRegistry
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
		nil, // subagentRegistry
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
				nil, // subagentRegistry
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
		nil, // subagentRegistry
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
		nil, // subagentRegistry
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
		nil, // subagentRegistry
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
			nil, // subagentRegistry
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

	first, err := NewSubagentOrchestrator(c, "first goal", nil, "researcher", map[string]bool{}, false, false, 10, "session-test", true, parent, nil, nil)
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

	second, err := NewSubagentOrchestrator(c, "second goal", nil, "coder", map[string]bool{}, false, false, 10, "session-test", true, resumedParent, nil, nil)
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
		nil, // toolRegistry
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

	child, err := NewSubagentOrchestrator(c, "the goal", nil, "coder", map[string]bool{}, false, false, 10, "", false, parent, nil, nil)
	if err != nil {
		t.Fatalf("NewSubagentOrchestrator() error = %v", err)
	}

	initial := child.(*orchestrator.BaseOrchestrator).Session().HistorySnapshot()[0].Content.String()
	if initial != "Goal: the goal" {
		t.Errorf("initial message = %q, want exactly %q", initial, "Goal: the goal")
	}
}

// TestNewSubagentOrchestrator_ChildFocusRendersRelevanceTier pins the SUBAGENT
// retrieval tier at the one seam that makes it fire at all.
//
// ctx_files arrive ABSOLUTE — the spawn tool's arguments, an editor buffer, the
// CLI cwd — while a learning is KEYED by a repo-relative path, because
// projectmem.NormalizePaths refuses to store an absolute one. childMemoryFocus
// hands DeriveFocusSet the same root the block is rendered against, so the two
// spellings meet. Drop that conversion and every ctx_file is discarded by
// normaliseFocusPaths, so the child's focus keeps only its goal's terms: with
// the disjoint goal below, nothing clears the score floor, the spawn silently
// degrades to the undifferentiated recency tail, and the relevance section never
// renders for a child that was in fact spawned against the very file a learning
// names. Verified against the pre-fix derivation: no Root → paths=[] → no
// header. So the second subtest pins the other half: an unranked child gets
// recency, under the recency header and NEVER under the relevance one.
func TestNewSubagentOrchestrator_ChildFocusRendersRelevanceTier(t *testing.T) {
	const (
		// Duplicated rather than imported, exactly like memoryBlockHeader: these
		// two constants are unexported in projectmem, and WHICH of them labels a
		// section is the whole claim under test.
		relevanceBlockHeader = "## Learnings relevant to this task" // projectmem.relevanceHeader
		recentBlockHeader    = "## Recent learnings"                // projectmem.learningsHeader

		// The learning the child must be shown, keyed by the REPO-RELATIVE
		// spelling of the file it will be handed as an ABSOLUTE ctx_file.
		ctxRel   = "internal/tui/state.go"
		factText = "the tui render cache goes stale on resize"

		// A facet-free neighbour sharing no token with goalText. Its ceiling is
		// kindBoost + recencyCap = 0.9, strictly under the 1.0 score floor, so it
		// can only ever reach the recency section.
		otherText = "an unrelated note about flag parsing order"

		// Deliberately DISJOINT from both records, word for word: then the only
		// signal that can possibly clear the score floor is the ctx_file path
		// overlap. That is what makes the first subtest a regression test for the
		// absolute→relative conversion instead of an incidental pass — with no
		// Root to relativise against, no row clears 1.0 and the header vanishes.
		goalText = "touch up this file"
	)

	// seedMemory plants one pathed, kinded fact plus one facet-free neighbour in
	// a fresh root — the pair the relevance tier has to tell apart.
	seedMemory := func(t *testing.T, root string) {
		t.Helper()
		if err := projectmem.SaveNotes(root, "Durable note for children.\n"); err != nil {
			t.Fatalf("SaveNotes() error = %v", err)
		}
		if _, _, err := projectmem.AppendFact(root, "main", projectmem.Fact{
			Text:  factText,
			Key:   "render-cache-stale",
			Kind:  projectmem.KindConstraint,
			Paths: []string{ctxRel},
		}); err != nil {
			t.Fatalf("AppendFact() error = %v", err)
		}
		if err := projectmem.AppendLearning(root, "main", otherText); err != nil {
			t.Fatalf("AppendLearning() error = %v", err)
		}
	}

	// ctxFileFor writes one ctx_file under root in the shape a real spawn uses:
	// absolute (that is the point) and readable.
	ctxFileFor := func(t *testing.T, root, rel string) string {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("MkdirAll(%s) error = %v", filepath.Dir(p), err)
		}
		if err := os.WriteFile(p, []byte("package tui"), 0o600); err != nil {
			t.Fatalf("WriteFile(%s) error = %v", p, err)
		}
		return p
	}

	// childInitialMessage spawns one child through the real wiring — the same
	// idiom as TestNewSubagentOrchestrator_AppendsProjectMemory, including the
	// sessions-dir redirect a spawn needs to reserve its ID — and returns the
	// first message, which is the block the child actually receives.
	childInitialMessage := func(t *testing.T, goalText string, ctxFiles []string) string {
		t.Helper()
		tmp := t.TempDir()
		setSessionDirForTest(t, tmp)

		c := client.NewClient(client.Config{BaseURL: "http://localhost:9931"})
		mockSession := session.New(c, filepath.Join(tmp, "mock-session.json"), []client.ChatMessage{}, "mock system prompt", true)
		parent := orchestrator.NewBaseOrchestrator("parent", mockSession, nil, 10)

		child, err := NewSubagentOrchestrator(
			c,
			goalText,
			ctxFiles,
			"coder",
			map[string]bool{}, // enabledTools
			false,             // injectCWD
			false,             // gemmaThinking
			10,                // maxTurns
			"",                // parentSessionID
			false,             // saveSubagentHistory
			parent,
			nil, // messenger
			nil, // toolRegistry
		)
		if err != nil {
			t.Fatalf("NewSubagentOrchestrator() error = %v", err)
		}
		msgs := child.(*orchestrator.BaseOrchestrator).Session().HistorySnapshot()
		if len(msgs) == 0 {
			t.Fatal("child session has no initial message")
		}
		return msgs[0].Content.String()
	}

	// sectionOf returns one "## …" section, from its header to the next header
	// (or the end), so a test can prove WHICH section a row was presented under
	// rather than that a string appears somewhere in the prompt.
	sectionOf := func(s, header string) string {
		i := strings.Index(s, header)
		if i < 0 {
			return ""
		}
		rest := s[i+len(header):]
		if j := strings.Index(rest, "\n## "); j >= 0 {
			return s[i : i+len(header)+j]
		}
		return s[i:]
	}

	t.Run("an absolute ctx_file selects the learning keyed by its relative form", func(t *testing.T) {
		root := t.TempDir()
		seedMemory(t, root)
		ctxFile := ctxFileFor(t, root, ctxRel)
		setProjectMemoryRootForTest(t, root)

		// The conversion at its source: the absolute ctx_file must reach the
		// child's focus set as the repo-relative handle the log stores.
		f := childMemoryFocus(goalText, []string{ctxFile})
		if f.Empty() {
			t.Fatalf("childMemoryFocus(%q, [%s]) = empty focus: the child has no retrieval signal at all", goalText, ctxFile)
		}
		var relativised bool
		for _, p := range f.Paths {
			if p == ctxRel {
				relativised = true
			}
		}
		if !relativised {
			t.Errorf("childMemoryFocus paths = %v, want %q among them: the ABSOLUTE ctx_file must reach the focus set in the repo-relative form the log stores", f.Paths, ctxRel)
		}

		initial := childInitialMessage(t, goalText, []string{ctxFile})

		// The child must receive EXACTLY the block the production expression
		// renders for its own goal + ctx_files — not the unfocused one.
		block := projectMemorySectionFor(ProjectMemoryRoot(), f)
		if block == "" {
			t.Fatal(`projectMemorySectionFor() = "", want a rendered block`)
		}
		if !strings.HasSuffix(initial, block) {
			t.Errorf("the child's message does not end with the block the per-child focus renders.\nblock:\n%s\ninitial:\n%s", block, initial)
		}

		rel := sectionOf(initial, relevanceBlockHeader)
		if rel == "" {
			t.Fatalf("no %q section in the child's initial message:\n%s", relevanceBlockHeader, initial)
		}
		if !strings.Contains(rel, factText) {
			t.Errorf("the learning naming the ctx_file is not under the relevance header:\n%s", rel)
		}
		if strings.Contains(rel, otherText) {
			t.Errorf("the facet-free neighbour must not be presented as relevant:\n%s", rel)
		}
		if recent := sectionOf(initial, recentBlockHeader); !strings.Contains(recent, otherText) {
			t.Errorf("the neighbour should still reach the recency section:\n%s", initial)
		}
		ctxIdx := strings.Index(initial, "Context Files:")
		relIdx := strings.Index(initial, relevanceBlockHeader)
		recentIdx := strings.Index(initial, recentBlockHeader)
		if !(ctxIdx >= 0 && ctxIdx < relIdx && relIdx < recentIdx) {
			t.Errorf("want context files < relevance < recent, got %d < %d < %d", ctxIdx, relIdx, recentIdx)
		}
	})

	t.Run("a child nothing matches gets recency, never a relevance claim", func(t *testing.T) {
		root := t.TempDir()
		seedMemory(t, root)
		// The SAME call, with a ctx_file that names nothing: goalText already
		// contributes no term either record matches, so the path overlap is the
		// only thing that could have made this child's block ranked, and taking
		// it away must take the header with it.
		ctxFile := ctxFileFor(t, root, "docs/never-mentioned.md")
		setProjectMemoryRootForTest(t, root)

		initial := childInitialMessage(t, goalText, []string{ctxFile})

		if !strings.Contains(initial, memoryBlockHeader) {
			t.Fatalf("memory stopped being injected at all:\n%s", initial)
		}
		if strings.Contains(initial, relevanceBlockHeader) {
			t.Errorf("recency was labelled relevance: %q appeared with nothing clearing the score floor:\n%s", relevanceBlockHeader, initial)
		}
		if !strings.Contains(initial, recentBlockHeader) {
			t.Errorf("the recency tail must still be injected when nothing is relevant:\n%s", initial)
		}

		// An empty memory stays empty through BOTH entry points, focused or not:
		// a focus set has no bearing on "there is nothing here".
		if got := projectMemorySection(""); got != "" {
			t.Errorf(`projectMemorySection("") = %q, want ""`, got)
		}
		if got := projectMemorySection(t.TempDir()); got != "" {
			t.Errorf("projectMemorySection(empty dir) = %q, want %q", got, "")
		}
		if got := projectMemorySectionFor(t.TempDir(), childMemoryFocus(goalText, []string{ctxFile})); got != "" {
			t.Errorf("projectMemorySectionFor(empty dir, focused) = %q, want %q", got, "")
		}
	})

	t.Run("the child block still fits half the notes budget", func(t *testing.T) {
		root := t.TempDir()
		seedMemory(t, root)
		// A NOTES.md far past the child's budget on top of a relevance selection
		// that WOULD be shown: the half-budget promise has to hold under the
		// pressure that makes fitBlock drop relevance rows and truncate notes.
		if err := projectmem.SaveNotes(root, strings.Repeat("x", 40000)); err != nil {
			t.Fatalf("SaveNotes() error = %v", err)
		}
		ctxFile := ctxFileFor(t, root, ctxRel)
		setProjectMemoryRootForTest(t, root)

		block := projectMemorySectionFor(root, childMemoryFocus(goalText, []string{ctxFile}))
		if block == "" {
			t.Fatal(`projectMemorySectionFor() = "", want a rendered block`)
		}
		if budget := projectmem.NotesBudget / 2; len(block) > budget {
			t.Errorf("child block len = %d, want <= %d (projectmem.NotesBudget/2)", len(block), budget)
		}
	})

	t.Run("two identical calls render identical bytes", func(t *testing.T) {
		root := t.TempDir()
		seedMemory(t, root)
		ctxFile := ctxFileFor(t, root, ctxRel)
		setProjectMemoryRootForTest(t, root)

		first := projectMemorySectionFor(root, childMemoryFocus(goalText, []string{ctxFile}))
		second := projectMemorySectionFor(root, childMemoryFocus(goalText, []string{ctxFile}))
		if !strings.Contains(first, relevanceBlockHeader) {
			t.Fatalf("comparing two renders for equality is worthless unless the first is the focused block, got:\n%s", first)
		}
		if first != second {
			t.Errorf("two identical child renders differ, busting the prompt-cache contract:\n--- first ---\n%s\n--- second ---\n%s", first, second)
		}
	})
}

// --- Per-child retrieval tools (SubagentOptions) ---

// stubExpandStore is a minimal tool.ExpandStore for registry-wiring tests. The
// `name` field exists so a failure can say WHICH handle answered: the whole
// point of the no-duplicate pin is telling the parent's store from the one the
// spawn brought, and a test that cannot tell them apart cannot fail usefully.
type stubExpandStore struct {
	name string
	text string
}

func (s *stubExpandStore) Get(string) (string, bool) {
	if s.text == "" {
		return "", false
	}
	return s.text, true
}

// stubExpandNotes is a minimal tool.ExpandNotes.
type stubExpandNotes struct{ note string }

func (s *stubExpandNotes) SupersedeNote(string) string { return s.note }

// stubRecallBackend is a minimal tool.RecallBackend that answers with its own
// name, for the same reason as stubExpandStore.name.
type stubRecallBackend struct{ name string }

func (s *stubRecallBackend) RecallForAgent(_ context.Context, _, _, _, _, _ string) (string, error) {
	return s.name, nil
}

// retrievalParent builds a parent whose registry holds NOTHING but a plain read
// tool: no expand, no recall. That absence is the point of every test below —
// once root is report-only it registers neither tool, so a child that has to be
// able to expand its own elisions cannot get the tools from inheritance at all.
// The sessions dir is redirected because every spawn reserves the parent's next
// child ID through the .meta.json sidecar.
func retrievalParent(t *testing.T) (common.Orchestrator, *client.Client) {
	t.Helper()
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	c := client.NewClient(client.Config{BaseURL: "http://localhost:9931"})
	mockSession := session.New(c, filepath.Join(tmp, "mock-session.json"), []client.ChatMessage{}, "mock system prompt", true)
	mockSession.Registry.Register(tool.NewReadFileTool())
	return orchestrator.NewBaseOrchestrator(common.MainAgentID, mockSession, nil, 10), c
}

// registryNames returns a registry's tool names sorted, so a test can compare
// two children's registries as SETS. The registry stores tools in a map, so a
// "duplicate" is not two entries — it is a silent REPLACEMENT (Register is a
// bare map assignment), which only a wiring/identity check can catch.
func registryNames(t *testing.T, reg *tool.Registry) []string {
	t.Helper()
	names := make([]string, 0, len(reg.All()))
	for _, tl := range reg.All() {
		names = append(names, tl.Name())
	}
	sort.Strings(names)
	return names
}

// TestNewSubagentOrchestratorWith_RegistersRetrievalTheParentLacks is the reason
// SubagentOptions exists: with a parent that has NEITHER expand NOR recall, the
// child's own registry must still carry both, wired to the handles the spawn
// brought.
func TestNewSubagentOrchestratorWith_RegistersRetrievalTheParentLacks(t *testing.T) {
	const goal = "make the retrieval tools per-child"

	parent, c := retrievalParent(t)
	// The premise. If a future parent grows these tools by inheritance again,
	// this test stops testing anything unless it says so out loud.
	for _, name := range []string{tool.ExpandToolName, tool.RecallToolName} {
		if parent.Registry().Get(name) != nil {
			t.Fatalf("test premise broken: the parent registry already has %s", name)
		}
	}

	store := &stubExpandStore{name: "child-store", text: "the relocated original"}
	notes := &stubExpandNotes{note: "superseded"}
	backend := &stubRecallBackend{name: "child-backend"}

	child, err := NewSubagentOrchestratorWith(
		SubagentOptions{Store: store, Notes: notes, Recall: backend},
		c,
		goal,
		nil,
		"coder",
		map[string]bool{"read_file": true},
		false,
		false,
		10,
		"",
		false,
		parent,
		nil,
		nil,
	)
	if err != nil {
		t.Fatalf("NewSubagentOrchestratorWith() error = %v", err)
	}

	childReg := child.Registry()
	expandT := childReg.Get(tool.ExpandToolName)
	recallT := childReg.Get(tool.RecallToolName)
	if expandT == nil {
		t.Errorf("child registry has no %q although the spawn brought a store: %v", tool.ExpandToolName, registryNames(t, childReg))
	}
	if recallT == nil {
		t.Errorf("child registry has no %q although the spawn brought a backend: %v", tool.RecallToolName, registryNames(t, childReg))
	}

	// The tools land on the CHILD's registry and nowhere else: registration must
	// not reach back into the parent's (or any other agent's) tool set.
	for _, name := range []string{tool.ExpandToolName, tool.RecallToolName} {
		if parent.Registry().Get(name) != nil {
			t.Errorf("registering retrieval for the child put %q on the PARENT registry too", name)
		}
	}

	// Wiring, not just presence: a registered-but-unwired expand is the same
	// silent loss as no expand at all.
	et, ok := expandT.(tool.ExpandTool)
	if !ok {
		t.Fatalf("child %q is %T, want tool.ExpandTool", tool.ExpandToolName, expandT)
	}
	if et.Store != tool.ExpandStore(store) {
		t.Errorf("child expand Store = %v, want the store the options carried", et.Store)
	}
	if et.Notes != tool.ExpandNotes(notes) {
		t.Errorf("child expand Notes = %v, want the notes the options carried", et.Notes)
	}
	got, err := expandT.Execute(context.Background(), json.RawMessage(`{"id":"r:1a2b3c4d"}`))
	if err != nil {
		t.Fatalf("child expand Execute() error = %v", err)
	}
	if got != "the relocated original" {
		t.Errorf("child expand returned %q, want the store's text", got)
	}

	rt, ok := recallT.(*tool.RecallTool)
	if !ok {
		t.Fatalf("child %q is %T, want *tool.RecallTool", tool.RecallToolName, recallT)
	}
	if rt.Backend != tool.RecallBackend(backend) {
		t.Errorf("child recall Backend = %v, want the backend the options carried", rt.Backend)
	}
	// The task digest is the CHILD's own session, mirroring what root wires for
	// itself: a child's recall must rerank against the job it was spawned for.
	if rt.Task == nil {
		t.Fatal("child recall Task = nil, want the child session's own task digest")
	}
	if task := rt.Task(); !strings.Contains(task, goal) {
		t.Errorf("child recall task digest = %q, want it to carry the child goal %q", task, goal)
	}
}

// TestNewSubagentOrchestratorWith_PartialOptionsRegistersOnlyWhatIsWired pins
// the per-field independence: a caller holding a store but no scoring backend
// gets a working `expand` (the half its own pointer lines strictly require) and
// NO `recall` — a recall tool whose Backend is nil can only answer "nothing to
// recall", and advertising it would lie to the model.
func TestNewSubagentOrchestratorWith_PartialOptionsRegistersOnlyWhatIsWired(t *testing.T) {
	parent, c := retrievalParent(t)

	store := &stubExpandStore{name: "store-only", text: "original"}
	child, err := NewSubagentOrchestratorWith(
		SubagentOptions{Store: store}, // no Recall, no Notes
		c, "goal", nil, "coder", map[string]bool{}, false, false, 10, "", false, parent, nil, nil)
	if err != nil {
		t.Fatalf("NewSubagentOrchestratorWith() error = %v", err)
	}

	childReg := child.Registry()
	if childReg.Get(tool.ExpandToolName) == nil {
		t.Errorf("child registry has no %q although the options carried a store: %v", tool.ExpandToolName, registryNames(t, childReg))
	}
	if childReg.Get(tool.RecallToolName) != nil {
		t.Errorf("child registry has a %q with no backend behind it", tool.RecallToolName)
	}

	// And the other way round: a backend with no store yields recall only, since
	// a nil-store expand would be an error-returning tool too.
	other, err := NewSubagentOrchestratorWith(
		SubagentOptions{Recall: &stubRecallBackend{name: "backend-only"}},
		c, "goal", nil, "coder", map[string]bool{}, false, false, 10, "", false, parent, nil, nil)
	if err != nil {
		t.Fatalf("NewSubagentOrchestratorWith() error = %v", err)
	}
	otherReg := other.Registry()
	if otherReg.Get(tool.ExpandToolName) != nil {
		t.Errorf("child registry has a %q with no store behind it", tool.ExpandToolName)
	}
	if otherReg.Get(tool.RecallToolName) == nil {
		t.Errorf("child registry has no %q although the options carried a backend: %v", tool.RecallToolName, registryNames(t, otherReg))
	}
}

// TestNewSubagentOrchestrator_ZeroOptionsReproduceToday is the no-regression
// pin: the zero SubagentOptions registers NOTHING. Both the untouched 13-param
// constructor and the new one handed a zero struct must produce exactly the
// registry inheritance alone produces — no expand, no recall, and no other
// difference either.
func TestNewSubagentOrchestrator_ZeroOptionsReproduceToday(t *testing.T) {
	parent, c := retrievalParent(t)

	plain, err := NewSubagentOrchestrator(
		c, "goal", nil, "coder", map[string]bool{"read_file": true},
		false, false, 10, "", false, parent, nil, nil)
	if err != nil {
		t.Fatalf("NewSubagentOrchestrator() error = %v", err)
	}
	withZero, err := NewSubagentOrchestratorWith(
		SubagentOptions{},
		c, "goal", nil, "coder", map[string]bool{"read_file": true},
		false, false, 10, "", false, parent, nil, nil)
	if err != nil {
		t.Fatalf("NewSubagentOrchestratorWith(zero) error = %v", err)
	}

	for _, name := range []string{tool.ExpandToolName, tool.RecallToolName} {
		if plain.Registry().Get(name) != nil {
			t.Errorf("the 13-param spawn registered %q; inheritance alone must not", name)
		}
		if withZero.Registry().Get(name) != nil {
			t.Errorf("NewSubagentOrchestratorWith(zero) registered %q; the zero options must register nothing", name)
		}
	}

	// The stronger claim: the two constructors yield the SAME tool set, so the
	// options parameter is inert when it is empty rather than merely invisible to
	// these two names.
	want := registryNames(t, plain.Registry())
	got := registryNames(t, withZero.Registry())
	if strings.Join(want, ",") != strings.Join(got, ",") {
		t.Errorf("zero options changed the child registry:\n 13-param: %v\n with zero: %v", want, got)
	}
	if len(got) == 0 {
		t.Fatalf("both registries are empty; this comparison proves nothing (%v)", got)
	}
}

// TestNewSubagentOrchestratorWith_KeepsTheInheritedRetrievalTools covers the
// idempotence half. Registry.Register is a bare map assignment, so registering
// the child's own pair over an inherited one would SILENTLY REPLACE the parent's
// wiring under the same name — no error, and no way for a later run to tell
// which handles served the call. The inherited instance must win.
//
// The fixture spawns `inheritor`, a wildcard spec, rather than the built-in
// `coder`: upstream made inheritance spec-filtered (the child inherits the
// caller's toolRegistry only through Spec.AllowsTool, and coder's `tools:` list
// names the six built-ins plus skills/mcp/plugin/external), so an `expand`
// handed over by the parent is now filtered OUT before registerSubagentRetrieval
// ever sees it. Asserting "the inherited instance wins" therefore needs a spec
// that lets the inherited tool through — otherwise this test would pin nothing
// but the fact that the options filled an empty registry slot.
func TestNewSubagentOrchestratorWith_KeepsTheInheritedRetrievalTools(t *testing.T) {
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	c := client.NewClient(client.Config{BaseURL: "http://localhost:9931"})
	mockSession := session.New(c, filepath.Join(tmp, "mock-session.json"), []client.ChatMessage{}, "mock system prompt", true)

	parentStore := &stubExpandStore{name: "parent-store", text: "the original the parent wired"}
	parentRecall := &tool.RecallTool{Backend: &stubRecallBackend{name: "parent-backend"}}
	mockSession.Registry.Register(tool.ExpandTool{Store: parentStore})
	mockSession.Registry.Register(parentRecall)
	parent := orchestrator.NewBaseOrchestrator(common.MainAgentID, mockSession, nil, 10)

	// Deliberately DIFFERENT handles: if the child's registration replaced the
	// inherited ones, these are what would answer.
	childStore := &stubExpandStore{name: "child-store", text: "the handle the spawn brought"}

	// The parent's registry is handed over as the spawn's toolRegistry: upstream
	// replaced "copy every tool off the parent" with "inherit the non-builtin
	// tools from the registry the caller passes" (the parent's own registry is
	// the wrong source in planner mode), and inheritance is filtered by the
	// spec — hence the wildcard `inheritor` spec below, without which the
	// parent's `expand` would be dropped before the spawn could keep it.
	builtIns, err := subagent.BuiltInSpecs()
	if err != nil {
		t.Fatalf("BuiltInSpecs() error = %v", err)
	}
	registry := subagent.NewRegistry(append(builtIns, subagent.Spec{
		Name:           "inheritor",
		Description:    "Inherits every non-hard-blocked tool",
		Tools:          []string{"*"},
		ToolsSpecified: true,
		SystemPrompt:   "Inherit and report.",
		Source:         subagent.SourceUser,
	}), nil)

	child, err := NewSubagentOrchestratorWithRegistryAndOptions(
		SubagentOptions{Store: childStore, Recall: &stubRecallBackend{name: "child-backend"}},
		c, "goal", nil, "inheritor", map[string]bool{}, false, false, 10, "", false, parent, nil, registry, mockSession.Registry)
	if err != nil {
		t.Fatalf("NewSubagentOrchestratorWith() error = %v", err)
	}

	childReg := child.Registry()
	inheritedExpand, ok := childReg.Get(tool.ExpandToolName).(tool.ExpandTool)
	if !ok {
		t.Fatalf("child %q is %T, want the inherited tool.ExpandTool", tool.ExpandToolName, childReg.Get(tool.ExpandToolName))
	}
	if inheritedExpand.Store != tool.ExpandStore(parentStore) {
		t.Errorf("the child's %q was replaced by the spawn's own store: got %v, want the inherited %v",
			tool.ExpandToolName, inheritedExpand.Store, parentStore)
	}
	got, err := childReg.Get(tool.ExpandToolName).Execute(context.Background(), json.RawMessage(`{"id":"r:1a2b3c4d"}`))
	if err != nil {
		t.Fatalf("child expand Execute() error = %v", err)
	}
	if got != "the original the parent wired" {
		t.Errorf("child expand answered %q — the spawn's handle replaced the inherited one", got)
	}

	gotRecall, ok := childReg.Get(tool.RecallToolName).(*tool.RecallTool)
	if !ok {
		t.Fatalf("child %q is %T, want the inherited *tool.RecallTool", tool.RecallToolName, childReg.Get(tool.RecallToolName))
	}
	if gotRecall != parentRecall {
		t.Errorf("the child's %q was replaced by the spawn's own backend instance", tool.RecallToolName)
	}

	// Nothing was ADDED alongside them either: the registry stores tools by name,
	// so a second registration cannot show up as a duplicate entry — the way to
	// see it is that the options must leave the tool SET untouched when the
	// parent already supplied both names.
	baseline, err := NewSubagentOrchestratorWithRegistry(
		c, "goal", nil, "inheritor", map[string]bool{}, false, false, 10, "", false, parent, nil, registry, mockSession.Registry)
	if err != nil {
		t.Fatalf("NewSubagentOrchestratorWithRegistry() error = %v", err)
	}
	want := registryNames(t, baseline.Registry())
	withOpts := registryNames(t, childReg)
	if strings.Join(want, ",") != strings.Join(withOpts, ",") {
		t.Errorf("options changed the tool set of a child that already inherited both tools:\n baseline: %v\n with opts: %v", want, withOpts)
	}
	if !containsName(withOpts, tool.ExpandToolName) || !containsName(withOpts, tool.RecallToolName) {
		t.Errorf("the inherited tools vanished from the child registry: %v", withOpts)
	}
}

// containsName reports whether names includes name.
func containsName(names []string, name string) bool {
	for _, s := range names {
		if s == name {
			return true
		}
	}
	return false
}

type stubOriginTool struct {
	name   string
	origin string
}

func (s stubOriginTool) Name() string                                             { return s.name }
func (s stubOriginTool) Description() string                                      { return s.name }
func (s stubOriginTool) Parameters() json.RawMessage                              { return json.RawMessage(`{"type":"object"}`) }
func (s stubOriginTool) Execute(context.Context, json.RawMessage) (string, error) { return "ok", nil }
func (s stubOriginTool) RequiresConfirmation(json.RawMessage) bool                { return false }
func (s stubOriginTool) CallString(json.RawMessage) string                        { return s.name }
func (s stubOriginTool) ToolSource() string                                       { return s.origin }

func TestNewSubagentOrchestratorWithRegistry_StrictToolScoping(t *testing.T) {
	tmp := t.TempDir()
	setSessionDirForTest(t, tmp)

	c := client.NewClient(client.Config{BaseURL: "http://localhost:9931"})
	mockSession := session.New(c, filepath.Join(tmp, "mock-session.json"), []client.ChatMessage{}, "mock system prompt", true)

	// Register parent tools including bash (which reviewer must NOT inherit!), MCP, plugin, external.
	mockSession.Registry.Register(&tool.ShellTool{Role: "Orchestrator"})
	mockSession.Registry.Register(tool.NewReadFileTool())
	mockSession.Registry.Register(tool.WriteImplementationPlanTool{})
	mockSession.Registry.Register(stubOriginTool{name: "foo__query", origin: "mcp"})
	mockSession.Registry.Register(stubOriginTool{name: "bar__ping", origin: "mcp"})
	mockSession.Registry.Register(stubOriginTool{name: "demo__greet", origin: "plugin"})
	mockSession.Registry.Register(stubOriginTool{name: "gofmt", origin: "external"})

	parent := orchestrator.NewBaseOrchestrator(common.MainAgentID, mockSession, nil, 100)

	builtIns, err := subagent.BuiltInSpecs()
	if err != nil {
		t.Fatalf("BuiltInSpecs() error = %v", err)
	}
	specs := append(builtIns,
		subagent.Spec{
			Name:           "reviewer",
			Description:    "Reviews code",
			Tools:          []string{"read_file", "mcp:foo__*"},
			ToolsSpecified: true,
			SystemPrompt:   "Review carefully in ${{CWD}}.",
			Source:         subagent.SourceProject,
		},
		subagent.Spec{
			Name:           "pure-thinker",
			Description:    "No tools",
			Tools:          []string{},
			ToolsSpecified: true,
			SystemPrompt:   "Reason only.",
			Source:         subagent.SourceUser,
		},
		subagent.Spec{
			Name:            "wildcard-no-bash",
			Description:     "All except bash",
			Tools:           []string{"*"},
			ToolsSpecified:  true,
			DisallowedTools: []string{"bash"},
			SystemPrompt:    "No shell.",
			Source:          subagent.SourceUser,
		},
	)
	reg := subagent.NewRegistry(specs, nil)

	enabledTools := map[string]bool{
		"read_file":      true,
		"write_file":     true,
		"target_edit":    true,
		"bash":           true,
		"search_content": true,
		"find_files":     true,
	}

	t.Run("custom reviewer gets exact prompt and strictly scoped tools", func(t *testing.T) {
		child, err := NewSubagentOrchestratorWithRegistry(c, "audit diff", nil, "reviewer", enabledTools, true, false, 50, "", false, parent, nil, reg, mockSession.Registry)
		if err != nil {
			t.Fatalf("NewSubagentOrchestratorWithRegistry() error = %v", err)
		}
		if !strings.HasPrefix(child.ID(), "reviewer-subagent-") {
			t.Errorf("unexpected child ID %q", child.ID())
		}
		if strings.Contains(child.SystemPrompt(), "${{CWD}}") {
			t.Errorf("expected CWD placeholder to be replaced in %q", child.SystemPrompt())
		}

		childReg := child.Registry()
		if childReg.Get("read_file") == nil {
			t.Errorf("expected read_file")
		}
		if childReg.Get("foo__query") == nil {
			t.Errorf("expected mcp foo__query")
		}
		for _, denied := range []string{"bash", "write_file", "bar__ping", "demo__greet", "gofmt", "write_implementation_plan"} {
			if childReg.Get(denied) != nil {
				t.Errorf("reviewer must NOT have tool %q", denied)
			}
		}
	})

	t.Run("explicit empty tools yields zero tools", func(t *testing.T) {
		child, err := NewSubagentOrchestratorWithRegistry(c, "think", nil, "pure-thinker", enabledTools, false, false, 10, "", false, parent, nil, reg, mockSession.Registry)
		if err != nil {
			t.Fatalf("NewSubagentOrchestratorWithRegistry() error = %v", err)
		}
		if all := child.Registry().All(); len(all) != 0 {
			t.Errorf("expected 0 tools for pure-thinker, got %d", len(all))
		}
	})

	t.Run("disallowed_tools strips bash from wildcard", func(t *testing.T) {
		child, err := NewSubagentOrchestratorWithRegistry(c, "edit", nil, "wildcard-no-bash", enabledTools, false, false, 10, "", false, parent, nil, reg, mockSession.Registry)
		if err != nil {
			t.Fatalf("NewSubagentOrchestratorWithRegistry() error = %v", err)
		}
		if child.Registry().Get("bash") != nil {
			t.Errorf("expected bash to be stripped by disallowed_tools")
		}
		if child.Registry().Get("write_file") == nil || child.Registry().Get("foo__query") == nil || child.Registry().Get("gofmt") == nil {
			t.Errorf("expected non-disallowed tools to be available")
		}
	})

	t.Run("built-in coder inherits mcp, plugin, and external tools", func(t *testing.T) {
		child, err := NewSubagentOrchestratorWithRegistry(c, "code", nil, "coder", enabledTools, false, false, 10, "", false, parent, nil, reg, mockSession.Registry)
		if err != nil {
			t.Fatalf("NewSubagentOrchestratorWithRegistry() error = %v", err)
		}
		for _, want := range []string{"read_file", "write_file", "target_edit", "bash", "foo__query", "bar__ping", "demo__greet", "gofmt"} {
			if child.Registry().Get(want) == nil {
				t.Errorf("coder missing expected tool %q", want)
			}
		}
		if child.Registry().Get("write_implementation_plan") != nil {
			t.Errorf("coder must not inherit write_implementation_plan")
		}
	})
}
