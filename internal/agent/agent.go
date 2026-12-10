package agent

import (
	"encoding/json"
	"fmt"
	"late/internal/assets"
	"late/internal/client"
	"late/internal/common"
	"late/internal/executor"
	"late/internal/orchestrator"
	"late/internal/projectmem"
	"late/internal/session"
	"late/internal/tui"
	"os"
	"strings"
	"sync"
)

// projectMemoryMu guards projectMemoryRoot, the process-wide project-memory
// root installed by the binary at startup.
//
// A package-level knob rather than another positional parameter of
// NewSubagentOrchestrator on purpose: this function already takes twelve
// arguments and every caller in cmd/late and its tests would have to change.
// The shape follows internal/executor's process-wide setters
// (SetToolResultCompactor, SetHandoffPercentProvider): set once before any
// spawn, replaceable, read under a lock because subagents spawn concurrently.
var (
	projectMemoryMu   sync.RWMutex
	projectMemoryRoot string
)

// SetProjectMemoryRoot installs the project root whose .late/ memory is
// rendered into every subagent prompt. An empty root — the default — switches
// the feature off, so every caller that never sets it sees exactly the prompts
// it sees today. Set it once, before the first spawn; concurrent spawns read
// the value under a lock.
func SetProjectMemoryRoot(root string) {
	projectMemoryMu.Lock()
	defer projectMemoryMu.Unlock()
	projectMemoryRoot = root
}

// ProjectMemoryRoot returns the installed project-memory root, "" when the
// feature is off.
func ProjectMemoryRoot() string {
	projectMemoryMu.RLock()
	defer projectMemoryMu.RUnlock()
	return projectMemoryRoot
}

// NewSubagentOrchestrator creates a new BaseOrchestrator for a subagent.
func NewSubagentOrchestrator(
	c *client.Client,
	goal string,
	ctxFiles []string,
	agentType string,
	enabledTools map[string]bool,
	injectCWD bool,
	gemmaThinking bool,
	maxTurns int,
	parentSessionID string,
	saveSubagentHistory bool,
	parent common.Orchestrator,
	messenger tui.Messenger,
) (common.Orchestrator, error) {
	// 1. Determine System Prompt
	configs := assets.GetSubagents()
	var config *assets.SubagentConfig
	for _, c := range configs {
		if c.Name == agentType {
			temp := c
			config = &temp
			break
		}
	}

	if config == nil {
		return nil, fmt.Errorf("unknown agent type: %s", agentType)
	}
	if saveSubagentHistory && parentSessionID != "" {
		if _, err := session.SubagentHistoryDir(parentSessionID); err != nil {
			return nil, fmt.Errorf("failed to resolve subagent history path: %w", err)
		}
	}

	content, err := assets.PromptsFS.ReadFile(config.PromptFile)
	if err != nil {
		return nil, fmt.Errorf("failed to load embedded subagent prompt: %w", err)
	}
	systemPrompt := string(content)

	if injectCWD {
		cwd, err := os.Getwd()
		if err == nil {
			systemPrompt = common.ReplacePlaceholders(systemPrompt, map[string]string{
				"${{CWD}}": cwd,
			})
		}
	}

	if gemmaThinking {
		systemPrompt = "<|think|>" + systemPrompt
	}

	// Mint the child ID up-front so it can be embedded in the subagent history
	// path. The parent must be a *BaseOrchestrator: its mutex-protected counter
	// is the only ID source that cannot collide under concurrent spawns.
	baseParent, ok := parent.(*orchestrator.BaseOrchestrator)
	if !ok {
		return nil, fmt.Errorf("subagent parent must be a *orchestrator.BaseOrchestrator")
	}
	id, err := baseParent.NextChildID(agentType)
	if err != nil {
		return nil, err
	}

	// 2. Setup Subagent Session (Isolated History; persisted only when opted in)
	var subagentHistoryPath string
	if saveSubagentHistory && parentSessionID != "" {
		path, err := session.SubagentHistoryPath(parentSessionID, id)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve subagent history path: %w", err)
		}
		subagentHistoryPath = path
	}
	sess := session.NewSubagentSession(c, subagentHistoryPath, []client.ChatMessage{}, systemPrompt)

	// Inherit all tools from parent (including MCP tools)
	if parent != nil && parent.Registry() != nil {
		for _, t := range parent.Registry().All() {
			// Skip subagent spawning and planning tools to prevent recursion/confusion
			name := t.Name()
			if name == "spawn_subagent" || name == "spawn_subagents" || name == "batch_spawn_subagents" || name == "write_implementation_plan" ||
				name == "create_todos" || name == "list_todos" || name == "finish_todo" {
				continue
			}
			sess.Registry.Register(t)
		}
	}

	// Register explicitly allowed tools for the subagent
	subagentTools := make(map[string]bool)
	for _, t := range config.AllowedTools {
		if enabledTools[t] { // only enable if it's also enabled globally
			subagentTools[t] = true
		}
	}

	// Todo tools are orchestrator-only: never register them for subagents,
	// even if a subagent config lists them in allowed_tools.
	for _, name := range []string{"create_todos", "list_todos", "finish_todo"} {
		delete(subagentTools, name)
	}
	role := config.Name
	if role == "" {
		role = agentType
	}
	executor.RegisterTools(sess.Registry, subagentTools, formatRoleName(role))

	// 3. Construct Initial Context. Unreadable ctx_files are NAMED, not
	// silently skipped: a dropped entry used to leave "Context Files:" with
	// nothing under it while the model believed the file's contents were
	// attached — a silent context loss the child then rediscovered (or
	// reported as done). The annotation keeps the spawn alive and tells the
	// child exactly which path is missing.
	initialMsg := fmt.Sprintf("Goal: %s", goal)
	if len(ctxFiles) > 0 {
		initialMsg += "\n\nContext Files:\n"
		for _, f := range ctxFiles {
			content, err := os.ReadFile(f)
			if err == nil {
				initialMsg += fmt.Sprintf("- %s:\n```\n%s\n```\n", f, string(content))
			} else {
				initialMsg += fmt.Sprintf("- %s: (could not be read: %v)\n", f, err)
			}
		}
	}
	// Shared project memory is appended LAST — after the caller-chosen context
	// files, which are specific to this task and therefore stay closest to the
	// goal that leads the message. Appended only when there is something to
	// say: an empty section must not add a heading or stray blank lines.
	if mem := projectMemorySection(ProjectMemoryRoot()); mem != "" {
		initialMsg += "\n\n" + mem
	}
	initialMsg = strings.TrimRight(initialMsg, "\r\n")

	if err := sess.AddUserMessage(initialMsg); err != nil {
		return nil, fmt.Errorf("failed to add initial message: %w", err)
	}

	mws := parent.Middlewares()

	if messenger != nil {
		mws = []common.ToolMiddleware{
			tui.TUIConfirmMiddleware(messenger, sess.Registry),
		}
	}

	child := orchestrator.NewBaseOrchestrator(id, sess, mws, maxTurns)
	child.SetContext(parent.Context())

	if p, ok := parent.(*orchestrator.BaseOrchestrator); ok {
		p.AddChild(child)
		// recovery: the child ID is durable, so a lone subagent_started with no
		// matching finish lets `late recover` name the exact session whose work
		// was lost. The RAW agentType is journaled, not the config-derived role:
		// the runner in cmd/late/main.go only knows agentType, and Start/Finish
		// must pair on the same string.
		baseParent.Session().RecoverySink().SubagentStarted(id, agentType, goal)
	}

	return child, nil
}

// projectMemorySection renders the shared project memory for a subagent
// prompt. It is deliberately best-effort: project memory is a convenience,
// so an unreadable NOTES.md or a corrupt learnings tail degrades to no
// section rather than failing a run that was otherwise fine. An empty root
// means the feature is off (-project-memory=false / LATE_PROJECT_MEMORY=off).
//
// The reads are LoadNotes(root, projectmem.NotesBudget) followed by
// TailLearnings(root, projectmem.MaxLearnings, 0) — projectmem.RenderBlock
// performs exactly that pair and swallows both errors itself (they are
// reported by `late project status`, which is the surface that exists to
// diagnose them), so this helper has no error to return and a subagent prompt
// can never fail because of them. RenderBlock also returns "" when there is
// nothing to render, which is what lets the caller skip the section entirely.
//
// The render budget is HALF the orchestrator's — projectmem.NotesBudget/2 —
// because a subagent works on one narrow task: shared memory that was sized
// for the orchestrator's own prompt would dominate a child's much shorter one
// and crowd out the goal and context files it was spawned for.
func projectMemorySection(root string) string {
	if root == "" {
		return ""
	}
	return projectmem.RenderBlock(root, projectmem.NotesBudget/2)
}

func FormatToolConfirmPrompt(tc client.ToolCall) string {
	var jsonObj map[string]interface{}
	args := tc.Function.Arguments
	if err := json.Unmarshal([]byte(args), &jsonObj); err == nil {
		pretty, _ := json.MarshalIndent(jsonObj, "", "  ")
		args = string(pretty)
	}
	return fmt.Sprintf("Execute **%s**:\n\n```json\n%s\n```", tc.Function.Name, args)
}

func formatRoleName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	b := name[0]
	if b >= 'a' && b <= 'z' {
		return string(b-'a'+'A') + name[1:]
	}
	return name
}
