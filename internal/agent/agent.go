package agent

import (
	"encoding/json"
	"fmt"
	"late/internal/client"
	"late/internal/common"
	"late/internal/executor"
	"late/internal/orchestrator"
	"late/internal/projectmem"
	"late/internal/session"
	"late/internal/subagent"
	"late/internal/tool"
	"late/internal/tui"
	"os"
	"strings"
	"sync"
)

// projectMemoryMu guards the process-wide project-memory holder: the root whose
// .late/ memory is rendered into every subagent prompt, and the session focus
// set that decides WHICH learnings that render surfaces.
//
// ONE lock for both, deliberately: root and focus are two halves of one decision
// ("what memory does a child get, selected for what?"), the OFF switch has to
// clear both together, and a second package-level knob with a second mutex would
// only add a window in which the two disagree.
//
// A package-level knob rather than another positional parameter of
// NewSubagentOrchestrator on purpose: this function already takes twelve
// arguments and every caller in cmd/late and its tests would have to change.
// The shape follows internal/executor's process-wide setters
// (SetToolResultCompactor, SetHandoffPercentProvider): set once before any
// spawn, replaceable, read under a lock because subagents spawn concurrently.
var (
	projectMemoryMu    sync.RWMutex
	projectMemoryRoot  string
	projectMemoryFocus projectmem.FocusSet
)

// SetProjectMemoryRoot installs the project root whose .late/ memory is
// rendered into every subagent prompt. An empty root — the default — switches
// the feature off, so every caller that never sets it sees exactly the prompts
// it sees today. Set it once, before the first spawn; concurrent spawns read
// the value under a lock.
//
// "" also clears the installed focus set, because "off" has to mean exactly one
// thing: a focus set left behind by an earlier SetProjectMemoryFocus would
// otherwise outlive the memory it selects from, and the round trip
// root → "" → root would silently resume with a stale topic (the pinned
// TestSetProjectMemoryRootRoundTrip reading of "off").
func SetProjectMemoryRoot(root string) {
	projectMemoryMu.Lock()
	defer projectMemoryMu.Unlock()
	projectMemoryRoot = root
	if root == "" {
		projectMemoryFocus = projectmem.FocusSet{}
	}
}

// ProjectMemoryRoot returns the installed project-memory root, "" when the
// feature is off.
func ProjectMemoryRoot() string {
	projectMemoryMu.RLock()
	defer projectMemoryMu.RUnlock()
	return projectMemoryRoot
}

// SetProjectMemoryFocus installs the SESSION-wide focus set — the ambient
// retrieval focus of the orchestrator run, derived once by cmd/late from the
// plan file and the user's initial prompt. It is the fallback for a child that
// has nothing to derive its own focus from: a spawn with no ctx_files and an
// empty goal still gets memory selected for what the run is about, rather than
// the undifferentiated tail.
//
// f is stored by value, but its Terms map is shared with the caller, so the
// caller must treat a FocusSet it installed as immutable — which
// projectmem.DeriveFocusSet's output is (and which the child path below never
// mutates either: it builds a fresh set per spawn). The zero FocusSet means "no
// focus" and renders the block RenderBlock has always produced.
func SetProjectMemoryFocus(f projectmem.FocusSet) {
	projectMemoryMu.Lock()
	defer projectMemoryMu.Unlock()
	projectMemoryFocus = f
}

// projectMemoryFocusSet returns the installed session focus set — the zero
// FocusSet when none was installed, which is the same as the feature having no
// declared topic. Unexported on purpose: the focus is only meaningful together
// with a root at the injection site, and exporting it would invite a caller to
// rank memory against a root it did not install.
func projectMemoryFocusSet() projectmem.FocusSet {
	projectMemoryMu.RLock()
	defer projectMemoryMu.RUnlock()
	return projectMemoryFocus
}

// SubagentOptions is the OPTIONAL tail of a subagent spawn: the handles a child
// needs to be given retrieval for the tool output ITS OWN compaction will
// relocate.
//
// It exists because per-agent compaction turned inheritance into an accident
// that no longer holds. A child used to receive expand and recall for free
// from the inheritance loop below — root registered both on its own registry
// (it was in "enabled" mode, the only mode in which relocation exists) and
// "copy every parent tool except the skip-list" handed them down. Once root
// goes "shadow" it registers NEITHER, so children would silently LOSE the
// ability to fetch back content that their own compaction relocated, while
// their histories kept filling with [[elided id=…]] pointers they could never
// resolve. Content you hide must be fetchable by whoever it was hidden from,
// so the capability now travels with the spawn instead of with the parent's
// mode.
//
// Every field is optional and the ZERO VALUE IS TODAY: a zero SubagentOptions
// registers nothing at all, which is precisely what every existing caller sees —
// including cmd/late/main.go, which keeps calling the 13-parameter
// NewSubagentOrchestrator until the wiring step lands.
type SubagentOptions struct {
	// Store is the compaction record store the child's `expand` reads back
	// through. ALREADY-OPEN HANDLE ONLY — a caller must hand over the process's
	// single store (the one cmd/late opened at startup and gave to
	// pipeline.EnableRelocation) and NEVER a path: compaction.OpenStore(path)
	// mints an INDEPENDENT handle with its own in-memory record map and its own
	// legacy `elide-<n>` counter, and there is no file locking, so two handles
	// on one file diverge in memory and then interleave colliding legacy ids
	// into the same append-only JSONL. One handle is mutex-safe for the root and
	// every child; two handles are not safe at all. This package therefore has
	// no path field and opens nothing.
	Store tool.ExpandStore

	// Notes renders the supersession/staleness note `expand` prints above an
	// original that later work has overtaken. Optional — tool.ExpandTool treats
	// a nil Notes as "no note". In practice this is the SAME
	// *compaction.Pipeline as Recall; it is a separate field because the two
	// capabilities are two separate interfaces and a caller holding only one of
	// them must be able to pass only that one.
	Notes tool.ExpandNotes

	// Recall is the scoring backend behind the child's `recall` (again normally
	// the same *compaction.Pipeline: one pipeline, one shared supersession
	// index and one record store for the whole process). Nil registers no
	// recall tool, because a recall tool with no backend can only answer
	// "nothing to recall" and advertising it would be a lie to the model.
	Recall tool.RecallBackend
}

// NewSubagentOrchestrator creates a new BaseOrchestrator for a built-in subagent
// with no retrieval options: exactly the spawn as it has always behaved,
// including a child that inherits expand/recall only if the parent's registry
// happens to have them.
//
// toolRegistry is the shared subagent tool registry the child inherits
// non-builtin tools (MCP, external, plugin, skill scripts) from.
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
	toolRegistry *common.ToolRegistry,
) (common.Orchestrator, error) {
	return newSubagentOrchestrator(SubagentOptions{}, nil, toolRegistry, c, goal, ctxFiles, agentType, enabledTools,
		injectCWD, gemmaThinking, maxTurns, parentSessionID, saveSubagentHistory, parent, messenger)
}

// NewSubagentOrchestratorWith creates a new BaseOrchestrator for a subagent and
// gives it retrieval for what its own compaction may relocate. The options are
// the FIRST parameter and everything after them is the existing
// NewSubagentOrchestrator list unchanged, so wiring cmd/late is a matter of
// prepending a literal rather than threading two more positional arguments
// through a call site that already has thirteen.
//
// A zero opts is NewSubagentOrchestrator, byte for byte: the options add tools,
// and only when they carry the handle for the tool in question. A caller that
// has discovery results as well as options wants
// NewSubagentOrchestratorWithRegistryAndOptions.
func NewSubagentOrchestratorWith(
	opts SubagentOptions,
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
	toolRegistry *common.ToolRegistry,
) (common.Orchestrator, error) {
	return newSubagentOrchestrator(opts, nil, toolRegistry, c, goal, ctxFiles, agentType, enabledTools,
		injectCWD, gemmaThinking, maxTurns, parentSessionID, saveSubagentHistory, parent, messenger)
}

// NewSubagentOrchestratorWithRegistry creates a new BaseOrchestrator for a subagent
// resolved from registry (defaulting to built-in specs when registry is nil).
// Non-builtin tools are inherited from toolRegistry, filtered by the spec.
//
// It is the zero-SubagentOptions form of
// NewSubagentOrchestratorWithRegistryAndOptions: a child spawned through this
// entry point gets no retrieval handles of its own, exactly as before the
// options existed.
func NewSubagentOrchestratorWithRegistry(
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
	registry *subagent.Registry,
	toolRegistry *common.ToolRegistry,
) (common.Orchestrator, error) {
	return NewSubagentOrchestratorWithRegistryAndOptions(SubagentOptions{}, c, goal, ctxFiles, agentType, enabledTools,
		injectCWD, gemmaThinking, maxTurns, parentSessionID, saveSubagentHistory, parent, messenger, registry, toolRegistry)
}

// NewSubagentOrchestratorWithRegistryAndOptions is the only spawn entry point
// that takes BOTH the resolved registry and the optional retrieval handles, so a
// caller that knows about project/user subagents never has to give up
// SubagentOptions — and a caller that sets the options never has to fall back to
// the built-in registry.
func NewSubagentOrchestratorWithRegistryAndOptions(
	opts SubagentOptions,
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
	registry *subagent.Registry,
	toolRegistry *common.ToolRegistry,
) (common.Orchestrator, error) {
	return newSubagentOrchestrator(opts, registry, toolRegistry, c, goal, ctxFiles, agentType, enabledTools,
		injectCWD, gemmaThinking, maxTurns, parentSessionID, saveSubagentHistory, parent, messenger)
}

// newSubagentOrchestrator is the single body behind every exported constructor.
// There is deliberately no second implementation of the spawn: the entry points
// may differ ONLY by the registry the spec is resolved from and by the tools
// retrieval registration, and keeping one body is what makes that a fact of the
// code rather than a claim in a comment.
func newSubagentOrchestrator(
	opts SubagentOptions,
	registry *subagent.Registry,
	toolRegistry *common.ToolRegistry,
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
	// 1. Resolve Subagent Spec
	if registry == nil {
		builtIns, err := subagent.BuiltInSpecs()
		if err != nil {
			return nil, fmt.Errorf("failed to load built-in subagents: %w", err)
		}
		registry = subagent.NewRegistry(builtIns, nil)
	}

	spec, ok := registry.Get(agentType)
	if !ok {
		return nil, fmt.Errorf("unknown agent type: %s", agentType)
	}
	if saveSubagentHistory && parentSessionID != "" {
		if _, err := session.SubagentHistoryDir(parentSessionID); err != nil {
			return nil, fmt.Errorf("failed to resolve subagent history path: %w", err)
		}
	}

	systemPrompt := spec.SystemPrompt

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
	// Refine the child's request label from the plain "subagent" default to the
	// agent type, so client.Sample.Tag can name WHICH child shared the
	// endpoint with the orchestrator. agentType is validated ASCII
	// (^[a-z0-9][a-z0-9_-]{0,47}$), so it is safe inside a tag, and the label
	// never reaches the wire (ChatCompletionRequest.Tag is json:"-").
	sess.SetRequestTag(session.RequestTagSubagent + ":" + agentType)

	// Register strictly capability-scoped built-in tools (global cap AND spec allowlist)
	builtinNames := []string{"read_file", "write_file", "target_edit", "bash", "search_content", "find_files"}
	subagentBuiltins := make(map[string]bool, len(builtinNames))
	builtinSet := make(map[string]bool, len(builtinNames))
	for _, name := range builtinNames {
		builtinSet[name] = true
		globallyEnabled := enabledTools[name]
		if (name == "search_content" || name == "find_files") && enabledTools["search_tool"] {
			globallyEnabled = true
		}
		if globallyEnabled && spec.AllowsTool(name, "builtin") {
			subagentBuiltins[name] = true
		}
	}

	role := spec.Name
	if role == "" {
		role = agentType
	}
	executor.RegisterBuiltinTools(sess.Registry, subagentBuiltins, formatRoleName(role))

	// Register skills only when permitted by the subagent spec and not globally disabled
	allowActivate := spec.AllowsTool("activate_skill", "skill")
	if v, set := enabledTools["activate_skill"]; set && !v {
		allowActivate = false
	}
	allowReadRef := spec.AllowsTool("skill_read_reference", "skill")
	if v, set := enabledTools["skill_read_reference"]; set && !v {
		allowReadRef = false
	}
	if allowActivate || allowReadRef {
		executor.RegisterSkillTools(sess.Registry)
		if !allowActivate {
			sess.Registry.Unregister("activate_skill")
		}
		if !allowReadRef {
			sess.Registry.Unregister("skill_read_reference")
		}
	}

	// Inherit non-builtin tools (MCP, external, plugin, skill scripts) from the
	// shared subagent tool registry — not the parent's, which lacks them in
	// planner mode — only when permitted by spec.
	if toolRegistry != nil {
		for _, t := range toolRegistry.All() {
			name := t.Name()
			if subagent.IsHardBlockedTool(name) {
				continue
			}
			if builtinSet[name] || name == "activate_skill" || name == "skill_read_reference" {
				continue
			}
			origin := ""
			if o, ok := t.(common.ToolOrigin); ok {
				origin = o.ToolSource()
			}
			if spec.AllowsTool(name, origin) {
				sess.Registry.Register(t)
			}
		}
	}

	// Retrieval for what THIS child's compaction may relocate. Registered after
	// the allow-list so nothing downstream can shadow it, and skipped whenever
	// the child already has the tool (inherited, or a zero SubagentOptions) —
	// see registerSubagentRetrieval for why the ordering and the guard matter.
	// The task digest is the CHILD's own session (the mirror of what root wires
	// for itself in cmd/late), so a child's recall reranks against the job it
	// was spawned for, not against the orchestrator's prompt.
	registerSubagentRetrieval(sess.Registry, opts, sess.CompactionTask)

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
	if mem := projectMemorySectionFor(ProjectMemoryRoot(), childMemoryFocus(goal, ctxFiles)); mem != "" {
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

// registerSubagentRetrieval gives the child its OWN expand and recall, on the
// child's own per-session registry, when the spawn carried the handles for
// them. This is the compensation for root going report-only: see
// SubagentOptions for the failure mode it prevents.
//
// Idempotent by construction, and it has to be checked rather than assumed:
// tool.Registry.Register is a bare map assignment (internal/common/tools.go),
// so registering a second `expand` would silently REPLACE the instance the
// parent handed down — a different wiring under the same name, with no error
// anywhere and no way for a later run to tell which one ran. The existing name
// therefore always wins, the same "first wins" rule
// executor.RegisterExternalTools applies to a built-in.
//
// The two tools are registered independently: a caller holding only a store
// still gets `expand`, which is the half its own pointer lines strictly require
// (and tool.ExpandTool tolerates a nil Notes). What is never registered is a
// tool with nothing behind it — a nil Store or nil Recall registers nothing, so
// the zero SubagentOptions leaves the registry exactly as inheritance alone
// would have left it.
func registerSubagentRetrieval(reg *tool.Registry, opts SubagentOptions, task func() string) {
	if reg == nil {
		return
	}
	if opts.Store != nil && reg.Get(tool.ExpandToolName) == nil {
		reg.Register(tool.ExpandTool{Store: opts.Store, Notes: opts.Notes})
	}
	if opts.Recall != nil && reg.Get(tool.RecallToolName) == nil {
		reg.Register(&tool.RecallTool{Backend: opts.Recall, Task: task})
	}
}

// projectMemorySection renders the shared project memory for a subagent prompt
// with NO focus set. It is the pinned legacy behaviour — the exact bytes
// projectmem.RenderBlock has always produced at the subagent budget — and is
// kept as the one-line delegation below rather than as a second renderer, so
// "no focus" has one definition here instead of two that can drift.
//
// See projectMemorySectionFor for the full contract; a real spawn goes through
// childMemoryFocus and calls that one directly.
func projectMemorySection(root string) string {
	return projectMemorySectionFor(root, projectmem.FocusSet{})
}

// projectMemorySectionFor renders the shared project memory for a subagent
// prompt, selecting learnings for `f`. It is deliberately best-effort: project
// memory is a convenience, so an unreadable NOTES.md or a corrupt learnings
// tail degrades to no section rather than failing a run that was otherwise
// fine. An empty root means the feature is off (-project-memory=false /
// LATE_PROJECT_MEMORY=off); an EMPTY focus set means the run declared no topic,
// which projectmem.RenderBlockForFocus renders byte-identically to RenderBlock.
//
// The reads are LoadNotes(root, projectmem.NotesBudget) followed by the
// learnings tail — RenderBlockForFocus performs that pair and swallows the read
// errors itself (they are reported by `late project status`, which is the
// surface that exists to diagnose them), so this helper has no error to return
// and a subagent prompt can never fail because of them. It also returns "" when
// there is nothing to render, which is what lets the caller skip the section
// entirely.
//
// The render budget is HALF the orchestrator's — projectmem.NotesBudget/2 —
// because a subagent works on one narrow task: shared memory that was sized
// for the orchestrator's own prompt would dominate a child's much shorter one
// and crowd out the goal and context files it was spawned for. The relevance
// section that a non-empty focus set adds is capped inside projectmem at
// min(RelevanceBudget, budget/4) of THAT half — a quarter of the child's half,
// i.e. 1 KiB — so selecting for relevance can never evict the curated notes.
func projectMemorySectionFor(root string, f projectmem.FocusSet) string {
	if root == "" {
		return ""
	}
	return projectmem.RenderBlockForFocus(root, f, projectmem.NotesBudget/2)
}

// childMemoryFocus derives the focus set for ONE child from the two things a
// spawn owns: its goal (as text) and its ctx_files (as paths).
//
// Per child, never shared, because that pair is the highest-value relevance
// signal the process has: a subagent is spawned against specific files for one
// specific job, so the learnings worth showing it are the ones naming those
// files, not the ones naming whatever the orchestrator's prompt happened to
// mention. The process-wide session focus is used only as the FALLBACK for a
// child that said nothing at all — an Empty() derivation, e.g. a goal-less
// spawn, or one whose ctx_files were all paths OUTSIDE the project root and so
// have no repo-relative form at all — which is what keeps a bare
// `spawn_subagent{goal: ""}` from degrading to the undifferentiated tail.
//
// THE ROOT PASSED HERE IS THE CONVERSION POINT, and it is the whole reason the
// child tier can fire at all: ctx_files arrive ABSOLUTE
// ("/workspace/internal/tui/state.go" — the spawn tool's arguments, an editor
// buffer, the CLI cwd), while a learning is keyed by a REPO-RELATIVE path
// because projectmem.NormalizePaths refuses to store an absolute one. Handed
// over unmapped, every ctx_file was dropped by the normaliser, the child's
// focus set came out Empty(), and the spawn silently fell back to the session
// focus — i.e. the child-specific relevance tier never ranked anything.
// projectmem.RelativizePath (applied inside DeriveFocusSet via FocusOptions.Root)
// is what makes the two spellings meet; the root is the same one the mutex-
// guarded holder already publishes, read through its accessor so this cannot
// disagree with the root the section is rendered against. A path outside that
// root still yields "" and is rejected, so nothing leaks a home layout.
//
// DeriveFocusSet does no git, no clock and no config work (its only possible
// filesystem touch is RelativizePath's best-effort EvalSymlinks retry for an
// absolute path that did not match the root directly — see there), so this
// costs a goal's worth of tokenising on the spawn path. The recover is
// the degradation law in code: focus selection may only ever IMPROVE the
// injected block, and a panic inside it must cost a child its relevance section
// rather than its spawn — the runner in cmd/late re-panics, so an escaping
// panic here would take the process down over a prompt nicety.
func childMemoryFocus(goal string, ctxFiles []string) (f projectmem.FocusSet) {
	defer func() {
		if r := recover(); r != nil {
			// No focus at all is the OLD behaviour: RenderBlockForFocus with an
			// empty set is RenderBlock, byte for byte.
			f = projectmem.FocusSet{}
		}
	}()
	f = projectmem.DeriveFocusSet(projectmem.FocusOptions{
		Root:  ProjectMemoryRoot(),
		Paths: ctxFiles,
		Texts: []string{goal},
	})
	if f.Empty() {
		return projectMemoryFocusSet()
	}
	return f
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
