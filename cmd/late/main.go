package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"late/internal/agent"
	"late/internal/common"
	"late/internal/executor"
	"late/internal/git"
	"late/internal/orchestrator"
	"math"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"late/internal/assets"
	"late/internal/client"
	"late/internal/compaction"
	appconfig "late/internal/config"
	"late/internal/configenv"
	"late/internal/helptext"
	"late/internal/liveness"
	"late/internal/mcp"
	"late/internal/pathutil"
	"late/internal/plugin"
	"late/internal/projectmem"
	"late/internal/recovery"
	"late/internal/session"
	"late/internal/stall"
	"late/internal/subagent"
	"late/internal/tool"
	"late/internal/trust"
	"late/internal/tui"

	"encoding/json"
	"text/tabwriter"

	tea "charm.land/bubbletea/v2"
	"charm.land/glamour/v2"
	"golang.org/x/term"
)

// askForUserApprovalUsage is the -h description of -ask-for-user-approval.
//
// This string must contain no back-quoted word: flag.PrintDefaults renders
// the first back-quoted word as the flag's value name, which would advertise
// this boolean flag as taking an argument.
const askForUserApprovalUsage = "Require explicit user approval before running potentially dangerous commands (default; overrides config.json permission-mode)."

// pluginInlineTool adapts a plugin.InlineTool (defined in internal/plugin/tools.go)
// into a common.Tool so the CLI's session registry can dispatch invocations to
// plugin-declared runners. It exists because upstream repurposed
// tool.ScriptTool for skill dispatch only; for arbitrary plugin-defined tools,
// we wrap them here.
//
// The wrapper synthesizes a client.ToolCall from the executor's (args
// json.RawMessage) payload by stitching in the registered name — args is
// strictly the JSON parameters (e.g. {"path": "/foo"}) the model emitted;
// the function name is provided by the registry at dispatch time, so we
// surface the wrapped name rather than re-parse it from args.
type pluginInlineTool struct {
	name        string
	description string
	parameters  json.RawMessage
	runner      func(ctx context.Context, call client.ToolCall) (string, error)
}

func (p pluginInlineTool) Name() string                { return p.name }
func (p pluginInlineTool) ToolSource() string          { return "plugin" }
func (p pluginInlineTool) Description() string         { return p.description }
func (p pluginInlineTool) Parameters() json.RawMessage { return p.parameters }

// RequiresConfirmation always returns true: an inline tool runs an
// arbitrary plugin script, so it must go through the normal user
// confirmation flow like skill scripts (tool.ScriptTool) and MCP tools
// (tool adapter). The plugin docs promise exactly this — plugin-example.md:
// "user confirmation still prompts the user".
func (p pluginInlineTool) RequiresConfirmation(args json.RawMessage) bool {
	return true
}
func (p pluginInlineTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	return p.runner(ctx, client.ToolCall{
		Type:     "function",
		Function: client.FunctionCall{Name: p.name, Arguments: string(args)},
	})
}
func (p pluginInlineTool) CallString(args json.RawMessage) string {
	return fmt.Sprintf("Calling plugin tool %q...", p.name)
}

// compactionApplyPolicyFor answers "may this agent's oversized tool results be
// rewritten?" for a process where the root and its children can be configured
// differently. Denial is not "skip compaction": the pipeline still scores and
// shadow-logs the result, only the rewrite is withheld.
func compactionApplyPolicyFor(rootMode, childMode string) func(string) bool {
	if childMode == rootMode {
		// No split configured: everyone gets today's single answer.
		applies := rootMode == appconfig.CompactionModeEnabled
		return func(string) bool { return applies }
	}
	return func(agentID string) bool {
		// The root's answer is the ROOT's mode, always: model.CompactionApplies
		// is policy(common.MainAgentID) and drives the one-shot 413 recovery on
		// the root's history, so a child mode must never be able to switch the
		// root off (or on). TestCompactionApplyPolicyRootInvariant pins it.
		if agentID == common.MainAgentID {
			return rootMode == appconfig.CompactionModeEnabled
		}
		return childMode == appconfig.CompactionModeEnabled
	}
}

// compactionRelocationArmed: there is ONE pipeline and therefore ONE armed
// state (EnableRelocation), so it is armed whenever EITHER agent may apply.
// Per-agent denial is the apply policy's job, not disarming's: disarm on the
// root alone and children silently lose the relocation they asked for.
// Two pipelines are not the answer — observeToolCall feeds every agent's calls
// into one shared SupersessionIndex, so a second instance would leave that
// index empty and IsSuperseded would answer from the wrong pipeline.
func compactionRelocationArmed(rootMode, childMode string) bool {
	return rootMode == appconfig.CompactionModeEnabled || childMode == appconfig.CompactionModeEnabled
}

// historyShadowFor is the HISTORY walk's sibling of compactionApplyPolicyFor:
// it answers "is this walk report-only?" for the agent whose history is being
// compacted, not for whoever happens to own the settings holder.
//
// WHY IT HAS TO EXIST. `live` carries the ROOT's mode and therefore one
// `shadow` answer, while one pipeline and one set of executor hooks serve both
// agents. So `params.shadow = s.shadow` gave a subagent the ROOT's verdict: a
// run configured root=shadow / subagents=enabled scored a child's oversized
// history, wrote the would-save numbers to the shadow log, and elided nothing —
// silently, on the path that matters most for subagents.
//
// WHY THE ROOT'S ANSWER IS A LIVE READ OF THE HOLDER. live.commit re-modes the
// ROOT and nothing else, and "a mid-session edit reaches the next walk without a
// restart" is the holder's whole reason to exist (TestHistoryRunnerReadsTheHolder
// NotItsBirth pins it for the nil-resolver path). A resolver frozen from the
// startup mode strings would silently break that, so the root arm reads
// live.snapshot() per call. The same rule then covers the no-split case for
// children for free: when childMode equals the root's current mode — the common
// run, where no child knob was set at all, because CompactionModeFor falls back
// to the root's mode — both agents get exactly the holder's answer, i.e.
// byte-for-byte today's behaviour, live edits included.
//
// Only a REAL split uses the child's own mode, and it is frozen on purpose: no
// live edit can move it (commit sets the root's mode), and if the root is later
// edited onto the child's stage the two converge on their own.
//
// The child's answer is `mode != enabled`, mirroring liveCompaction.snapshot()
// (compaction_live.go, `shadow: l.mode != appconfig.CompactionModeEnabled`)
// rather than `mode == shadow`, so that a child explicitly configured "off" —
// which CompactionModeFor does allow while the root is shadow, and which wires
// no pipeline of its own — stays report-only instead of gaining a rewrite the
// pipeline was never armed for.
//
// A per-call decision is also what keeps this to ONE pipeline: observeToolCall
// feeds every agent's tool calls into one shared SupersessionIndex, so a second
// pipeline per mode would leave that index empty for whichever agent does not
// own it and IsSuperseded would answer from the wrong pipeline.
func historyShadowFor(live *liveCompaction, childMode string) func(isSubagent bool) bool {
	return func(isSubagent bool) bool {
		root := live.snapshot() // nil holder is documented report-only, so this is nil-safe
		if !isSubagent || childMode == root.mode {
			return root.shadow
		}
		return childMode != appconfig.CompactionModeEnabled
	}
}

// subagentSummaryEnabled is the ONE answer to "may a subagent spend a request on
// a continuation digest?" — the startup notice and the hook installation both
// read it, so the line the user sees and the hook that is wired cannot drift
// apart. It is a named helper rather than a bare appConfig.SubagentSummaryEnabled()
// at two sites because the accessor's nil-is-on rule (an unset key means the
// behaviour the user gets out of the box) is exactly the kind of default a second
// call site would re-type wrongly.
func subagentSummaryEnabled(cfg *appconfig.Config) bool {
	return cfg.SubagentSummaryEnabled()
}

// continuationSummaryModel picks the model that writes a continuation digest:
// config.json "summary-model" when it names one, otherwise `agentModel`, the
// model the agent is already running. The empty case is the expensive one —
// condensing re-reads the whole history it is summarising inside a turn that is
// already the expensive one — which is what "summary-model" exists to avoid, so
// the fallback is stated here once instead of being re-derived at the request.
func continuationSummaryModel(summaryModel, agentModel string) string {
	if named := strings.TrimSpace(summaryModel); named != "" {
		return named
	}
	return agentModel
}

// Budgets for the digest request, as distinct from the digest itself:
// executor.Summarise clamps the narrative it keeps to 4096 characters (~1K
// tokens), but the INPUT it renders is sized by the budgetTokens argument, and
// that request has to fit inside the very window being summarised.
const (
	// continuationSummaryBudgetDivisor keeps the transcript handed to the
	// summariser well under the declared window: a digest request that is itself
	// near the limit cannot be sent, and the history it summarises already is.
	continuationSummaryBudgetDivisor = 8
	// continuationSummaryMinBudgetTokens is the floor. It sits above
	// executor's own minSummaryTokens (128) gate on purpose, so a tiny declared
	// window degrades to a small digest rather than to a skipped stage.
	continuationSummaryMinBudgetTokens = 512
	// continuationSummaryMaxBudgetTokens caps it, so a 1M-token context does not
	// turn "one cheap digest" into a 100k-token request.
	continuationSummaryMaxBudgetTokens = 8000
	// continuationSummaryMaxOutputTokens is the request's output cap. The
	// narrative is clamped to 4096 characters by executor.Summarise regardless,
	// so this is generous headroom (≈1.5x), not a limit a good digest hits.
	continuationSummaryMaxOutputTokens = 1500
)

// continuationSummaryInputBudget turns the declared context window into the
// token budget for the digest request. An undeclared window (0/-1: a backend
// that never advertised one and no context-size-tokens entry) takes the floor
// rather than a guess at something large — the request must fit in the window,
// and the floor is the only number here that certainly does.
//
// Caveat worth stating: the window measured is the AGENT's client, not the
// summary model's. When "summary-model" names a smaller-window model this budget
// is too generous for it, and the provider's own rejection is what catches that
// (it fails into the free local digest, exactly like any other failed call).
func continuationSummaryInputBudget(contextSizeTokens int) int {
	if contextSizeTokens <= 0 {
		return continuationSummaryMinBudgetTokens
	}
	budget := contextSizeTokens / continuationSummaryBudgetDivisor
	if budget < continuationSummaryMinBudgetTokens {
		return continuationSummaryMinBudgetTokens
	}
	if budget > continuationSummaryMaxBudgetTokens {
		return continuationSummaryMaxBudgetTokens
	}
	return budget
}

// subagentSummaryStartupLine renders the one startup notice for the continuation
// stage, or "" when there is nothing to print. `percent` is a parameter, not a
// literal, because the number must be the resolver's answer
// (appConfig.ResolveSubagentSummaryPercent(), 70 by default) — a re-typed 70 here
// would keep advertising "at 70%" to a user who configured 85.
func subagentSummaryStartupLine(enabled bool, percent int) string {
	if !enabled {
		return ""
	}
	return fmt.Sprintf("subagent continuation summaries: on (at %d%% of context)\n", percent)
}

// The compaction tiers compactionTier can pick: what compaction is actually
// able to do right now. They are strings (not a bool pair) because there are
// four honest answers and a test must be able to name them.
const (
	// compactionTierDisabled: compaction-mode "off", nothing runs at all.
	compactionTierDisabled = "disabled"
	// compactionTierReportOnly: scoring is unavailable or not wanted, so the
	// run shadow-logs and frees nothing. Today's behaviour.
	compactionTierReportOnly = "report-only"
	// compactionTierRulesOnly: the backend is unreachable and
	// compaction-degrade asked to keep working, so relocation runs on the
	// built-in rules scorer.
	compactionTierRulesOnly = "rules-only"
	// compactionTierFull: a scorer resolved; the normal pipeline runs.
	compactionTierFull = "full"
)

// compactionTier is the degrade decision: what compaction can actually do right
// now, given which scorer resolved. A ladder, because the honest answer to "the
// scoring backend is down" is not one behaviour — it depends on whether the user
// asked to keep freeing space or to stop touching history.
//
// It is a pure function because main() never runs under test: this is the only
// seam where the ladder can be pinned. backendErr is the resolution failure
// text, used only for the notice (empty is fine when scoringOK).
func compactionTier(degrade, mode string, scoringOK bool, backendErr string) (tier string, notice string) {
	switch mode {
	case appconfig.CompactionModeOff:
		return compactionTierDisabled, ""
	case appconfig.CompactionModeShadow:
		// Asked to measure only: nothing to degrade.
		return compactionTierReportOnly, ""
	}
	if scoringOK {
		return compactionTierFull, ""
	}
	if degrade == appconfig.CompactionDegradeOff {
		return compactionTierReportOnly, ""
	}
	// "lossy": keep relocating on the built-in rules scorer. The notice says
	// what is degraded (the rules judge less accurately than the backend),
	// what that costs (compaction may free less than usual), and how to get
	// the scored path back — and it names the config key that opts out.
	notice = "Warning: the compaction scoring backend is unavailable (" + backendErr + ")\n" +
		"  compaction is running on the built-in rules scorer instead.\n" +
		"  The rules are less accurate about what is safe to move, so compaction may free\n" +
		"  less than usual; relocation, the record store and expand/recall still work.\n" +
		"  Fix the scoring backend (JEV_API and its key vars, or config.json\n" +
		"  compaction-backend), or set config.json compaction-degrade to \"off\" to go back\n" +
		"  to report-only and leave history alone.\n"
	return compactionTierRulesOnly, notice
}

// compactionModelPinningWarning answers the two questions a pinned decisions
// model id raises that ResolveCompactionModel cannot see, because both depend
// on WHICH scorer this run resolved. It returns "" when there is nothing to
// say, and takes the two backend names separately because startup learns them
// at different points: configuredBackend is config.json compaction-backend
// ("" on the env path), resolvedBackend is the backend actually resolved ("
// until a resolution succeeds).
func compactionModelPinningWarning(model, configuredBackend, resolvedBackend string) string {
	if model == "" {
		return ""
	}
	switch configuredBackend {
	case appconfig.CompactionBackendOffline, appconfig.CompactionBackendStale:
		// No scorer means no request, so the pin cannot matter — but the
		// operator who just typed it needs to hear that now, not infer it from
		// a footer that says "offline".
		return fmt.Sprintf("config.json compaction-model %q is unused this run: compaction-backend %q resolves no remote scorer, so no model id is ever sent", model, configuredBackend)
	}
	if resolvedBackend != "" && resolvedBackend != compaction.BackendOpenRouter && strings.Contains(model, "/") {
		// An ~owner/name-style id is one gateway's namespace. Sending it to a
		// different scorer is almost always a mistake, and it fails open: loud
		// in the footer, silent in everything that stops being compacted.
		return fmt.Sprintf("pinned compaction-model %q looks provider-scoped (an ~owner/name-style id belongs to one gateway) while this run resolved the %q scorer: the request will likely be rejected and compaction will fail open. Pin the %q scorer's own model id, or select openrouter", model, resolvedBackend, resolvedBackend)
	}
	return ""
}


func main() {
	// Parse flags
	helpReq := flag.Bool("help", false, "Show this help and exit.")
	systemPromptReq := flag.String("system-prompt", "", "Replace the built-in system prompt with this text.")
	systemPromptFileReq := flag.String("system-prompt-file", "", "Replace the built-in system prompt with a file's contents (highest priority).")
	useToolsReq := flag.Bool("use-tools", true, "Offer tools to the main agent at all.")
	enableBashReq := flag.Bool("enable-bash", true, "Enable the bash tool.")
	injectCWDReq := flag.Bool("inject-cwd", true, "Replace ${{CWD}} in the system prompt with the working directory.")
	injectSubagentsReq := flag.Bool("inject-subagents", true, "Add the '## Available Subagents' list to the system prompt (at ${{SUBAGENTS}}, else appended).")
	enableSubagentsReq := flag.Bool("enable-subagents", true, "Allow the agent to spawn subagents.")
	limitPlannerReq := flag.Bool("limit-orchestrator-as-planner", false, "Limit the orchestrator to a pure planner: planning, todos, and skill tools remain available, spawn_subagent is forced on, and direct file, shell, search, or external/MCP tool access is removed.")
	gemmaThinkingReq := flag.Bool("gemma-thinking", false, "Prepend the Gemma <|think|> token to the system prompt.")
	subagentMaxTurns := flag.Int("subagent-max-turns", 500, "Maximum turns per subagent.")
	// LATE_MAX_STREAM_RETRIES optionally overrides the default retry budget
	// for LLM stream errors; an explicit -max-stream-retries flag wins over it.
	maxStreamRetriesDefault := executor.DefaultMaxStreamRetries
	if v := os.Getenv("LATE_MAX_STREAM_RETRIES"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil {
			maxStreamRetriesDefault = parsed
		} else {
			fmt.Fprintf(os.Stderr, "Warning: ignoring invalid LATE_MAX_STREAM_RETRIES %q: %v\n", v, err)
		}
	}
	maxStreamRetries := flag.Int("max-stream-retries", maxStreamRetriesDefault, "Retries for LLM stream errors with backoff; 0 disables. Env: LATE_MAX_STREAM_RETRIES")
	// LATE_LOOP_THRESHOLD optionally overrides the default loop-detection
	// threshold; an explicit -loop-threshold flag wins over it.
	loopThresholdDefault := executor.DefaultLoopThreshold
	if v := os.Getenv("LATE_LOOP_THRESHOLD"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil {
			loopThresholdDefault = parsed
		} else {
			fmt.Fprintf(os.Stderr, "Warning: ignoring invalid LATE_LOOP_THRESHOLD %q: %v\n", v, err)
		}
	}
	loopThreshold := flag.Int("loop-threshold", loopThresholdDefault, "Warn, then stop, after this many identical tool-call turns in a row; 0 disables. Env: LATE_LOOP_THRESHOLD")
	saveSubagentHistoriesReq := flag.Bool("save-subagent-histories", false, "Persist subagent histories to disk (overrides session and config).")
	enableSqzReq := flag.Bool("enable-sqz", false, "Compress bash tool output with the external 'sqz' binary if available.")
	appendSystemPromptReq := flag.String("append-system-prompt", "", "Append this text to the final system prompt.")
	versionReq := flag.Bool("version", false, "Print the version and exit.")
	unsupervisedReq := flag.Bool("i-promise-i-have-backups-and-will-not-file-issues", false, "UNSUPPORTED: run every tool without user confirmation.")
	flag.BoolVar(unsupervisedReq, "yolo", false, "Alias for -i-promise-i-have-backups-and-will-not-file-issues.")
	askForUserApprovalReq := flag.Bool("ask-for-user-approval", false, askForUserApprovalUsage)
	safeMode := flag.Bool("safe-mode", false, "ignore every project-local .late source (plugins, skills, MCP servers, allowlists); never prompt")
	trustFolder := flag.Bool("trust-folder", false, "mark the current folder as trusted, load .late normally; never prompt")
	enableImagesReq := flag.Bool("enable-images", false, "Force-enable image attachments even if the backend does not advertise vision support.")
	continueReq := flag.Bool("continue", false, "Resume the most recently updated session, regardless of which project directory it was started in.")
	continueProjectReq := flag.Bool("continue-project", false, "Resume the most recently updated session for the current project (git repo root of the working directory, or the working directory outside a repo); mutually exclusive with -continue.")
	// -recover is the recovery counterpart of -continue/-continue-project: it
	// resumes from the crash journal instead of from a history file alone.
	recoverReq := flag.Bool("recover", false, "Resume with crash recovery: pick a journaled session, synthesise a tool result for every tool call it committed but never answered, and restore its todo list. The journal itself is never modified. See 'late recover'.")
	projectMemoryReq := flag.Bool("project-memory", true, "Enable project-level memory: inject .late/NOTES.md and recent learnings into the main and subagent prompts and register the project_memory tool. Disable with -project-memory=false; Env: LATE_PROJECT_MEMORY=off disables it too.")
	showCWDReq := flag.Bool("show-cwd", true, "Show the git branch / working directory in the status bar.")
	vteCompatReq := flag.String("vte-compat", "", "Background fix for VTE terminals (GNOME Terminal, Ptyxis, Tilix): auto (on when $VTE_VERSION is set), on or off. Env: LATE_VTE_COMPAT.")
	themeReq := flag.String("theme", "", "Plugin theme id ('plugin:name' or bare name); Env: LATE_THEME.")
	promptReq := flag.String("prompt", "", "Start the agent immediately with this prompt.")
	logitBiasReq := flag.String("logit-bias", "", "Main-agent token bias: JSON object or comma-separated TOKEN_ID:BIAS pairs.")
	suppressThinkingWordsReq := flag.Bool("suppress-thinking-words", false, "Bias anti-overthinking tokens (requires the same model for main agent and subagents).")
	subagentLogitBiasReq := flag.String("subagent-logit-bias", "", "Subagent token bias: JSON object or comma-separated TOKEN_ID:BIAS pairs.")
	// Compaction (staged rollout of the jev-compaction port): off = no
	// scoring at all; shadow = score tool outputs + shadow log only
	// (default, no behavior change); enabled = additionally relocate
	// low-scoring segments out of oversized tool results (registers the
	// expand tool so originals stay retrievable).
	compactionModeReq := flag.String("compaction-mode", "", "Tool-output compaction stage: off, shadow (score + shadow log only), or enabled (also relocate low-scoring segments; adds the expand tool). Overrides config.json compaction-mode. Default: shadow.")
	compactionThresholdReq := flag.Float64("compaction-threshold", compaction.DefaultRelocationThreshold, "Score (0-1] below which tool-output segments are elided when -compaction-mode=enabled. Overrides config.json compaction-threshold.")
	replayShadowReq := flag.String("replay-shadow", "", "Replay the default shadow log at the given comma-separated thresholds (e.g. 0.10,0.35,0.50): print the kept/relocated/tokens-saved/still-missed table plus the false-negative rate, then exit. Read-only; the TUI does not start.")
	calibrateReq := flag.Bool("calibrate-compaction", false, "Fit per-source keep thresholds to what the agent actually used (expand/hit outcomes in the default shadow log): print the fitted default plus the per-tool overrides as paste-ready compaction-threshold / compaction-thresholds JSON, then exit. Read-only; the TUI does not start.")
	calibrateSamplesReq := flag.String("calibrate-samples", "", "With -calibrate-compaction: read usage samples from this JSONL file ({\"source\",\"kind\",\"score\",\"tokens\",\"used\"} per line) instead of the shadow log.")
	calibrateMaxLossReq := flag.Float64("calibrate-max-loss", 0.1, "With -calibrate-compaction: largest share (0-1) of used segments the fitted thresholds may still elide.")
	calibrateMinUsedReq := flag.Int("calibrate-min-used", 10, "With -calibrate-compaction: fewest used samples a group needs for its own threshold; thinner groups inherit.")
	calibrateCurveReq := flag.Bool("calibrate-curve", false, "With -calibrate-compaction: also print the per-group elided/lost curves behind the fit.")
	// Compaction setup flow (assess -> plan -> apply, see compaction_plan.go).
	// The dispatch that consumes them is the single block below the last
	// compaction knob resolution (search for runCompactionSetupCLI), which is
	// deliberately AFTER every knob is resolved and OUTSIDE the
	// compaction-mode != off pipeline check: -compaction-assess is the command
	// a fresh install runs, and a run that turned compaction off is exactly the
	// run asking what to set it to.
	compactionSetupReq := flag.Bool("compaction-setup", false, "Open the interactive config/compaction menu: judge the shadow log, propose the compaction settings for the resolved backend, confirm, then write them. Needs a terminal; the TUI does not start.")
	compactionAssessReq := flag.Bool("compaction-assess", false, "Judge the default shadow log and print the recommendation — the suggested mode and thresholds, why, and the plan that would be written — then exit. Read-only; the TUI does not start.")
	compactionAssessJSONReq := flag.Bool("compaction-assess-json", false, "With -compaction-assess: print the same report as machine-readable JSON (schema_version 1) instead of the text table. A format, not a mode. Read-only; the TUI does not start.")
	compactionSetupApplyReq := flag.Bool("compaction-setup-apply", false, "Non-interactive: build the compaction setup plan from the same evidence and write it to config.json, overriding the keys it proposes, printing what changed, then exit. The write is REFUSED — and nothing at all is written — when the destination cannot persist it (a read-only mount or a container copy). The TUI does not start.")
	compactionSetupProjectConfigReq := flag.Bool("compaction-setup-project-config", false, "With -compaction-setup-apply or -compaction-setup: write the plan to the PROJECT config layer instead of the user layer — it selects the write destination, it does not change the plan. The write is REFUSED when that layer cannot persist it (a read-only mount or a container copy). The TUI does not start.")
	checkCompactionReq := flag.Bool("check-compaction", false, "Run the compaction preflight against the resolved System One backend — real requests checking (1) decisions answers and parse, (2) the gate relocates something from a real tool output, (3) a pointer expands back byte for byte — print the per-stage report and exit (0 pass, 1 fail; the TUI does not start). Pairs with -compaction-mode. With config.json compaction-backend \"offline\" the same three stages run against the deterministic local scripted scorer: no key, no network.")
	maxAsyncSubagentsReq := flag.Int("max-async-subagents", 0, "Maximum number of concurrent subagents (default: 1, or from config)")
	autoSwitchViewOnSpawnReq := flag.Bool("auto-switch-view-on-spawn", false, "Switch the view to a newly spawned subagent automatically (default: off, or from config).")

	writeUsage := func() { writeHelp(os.Stderr, flag.CommandLine) }
	flag.Usage = writeUsage
	// Two of the flag package's answers leave the process from INSIDE Parse():
	// an undefined -h prints usage and exits 0 (flag.ErrHelp under the default
	// ExitOnError), and any other complaint prints its own line plus usage and
	// exits 2. A rule asked after such a call is a rule the offending command
	// line never hears — which is exactly `late --trust-folder --safe-mode -h`:
	// help would answer while the request contradicts itself. So parse under
	// ContinueOnError with the usage func muted (the package still prints its
	// own error line for a bad flag), judge the command line, then print what
	// the package would have printed and leave with the code it would have
	// used: 0 for a help request, 2 for a bad command line. (The package-level
	// flag.Parse() cannot do this: it discards the error and assumes
	// ExitOnError.)
	flag.CommandLine.Init(os.Args[0], flag.ContinueOnError)
	flag.Usage = func() {}
	parseErr := flag.CommandLine.Parse(os.Args[1:])
	flag.Usage = writeUsage

	tool.SetSqzEnabled(*enableSqzReq)

	// A command line the flag package rejected outranks everything below: its
	// message is already on stderr, so only the muted usage block is added here.
	if parseErr != nil && !errors.Is(parseErr, flag.ErrHelp) {
		writeUsage()
		os.Exit(2)
	}

	// -safe-mode and -trust-folder are opposite answers to the same question,
	// so asking for both is ambiguous (same rule and messaging as the
	// --continue/--continue-project pair below).
	//
	// This check runs FIRST among the rules main() asks — ahead of -version and
	// of the -h help request the flag package used to answer itself, which is
	// where upstream asks it later: the trust gate further down is the gate for
	// every project-local `.late` consumer (including the project memory
	// resolved just under it), so a contradictory command line has to fail
	// before anything derives a `.late` path or prints anything else.
	// `late --trust-folder --safe-mode -h` therefore reports the contradiction
	// and exits 1 instead of printing help for a question it was given no valid
	// way to answer.
	trustOpts := trustOptions{safeMode: *safeMode, trustFolder: *trustFolder}
	if err := validateTrustFlags(trustOpts); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	// The -h shortcut, taken back from the flag package so the rule above gets
	// first say: print the help block and leave 0, exactly as before.
	if parseErr != nil {
		writeUsage()
		os.Exit(0)
	}

	if *versionReq {
		// Full one-line build identity: version + stamped commit/build
		// date, degrading to the bare dev banner for a plain `go build`.
		fmt.Println(common.VersionDisplay())
		return
	}

	if *helpReq {
		writeUsage()
		return
	}

	// --- the compaction setup flags are judged HERE, before anything can exit --
	//
	// The three diagnostics below (-replay-shadow, -calibrate-compaction, and
	// -check-compaction further down, after the config load) each print their
	// own report and leave the process. They used to win a command line that
	// also asked for a compaction setup command: `late -compaction-setup-apply
	// -check-compaction` ran the preflight, exited with the PREFLIGHT's status
	// and wrote no plan — silently, and a CI script reading that exit code
	// believed it had configured something. `docs/jev-compaction.md` documents
	// exit 2 for an ambiguous command line; this is where it earns that.
	//
	// THE POSITION IS THE FIX. validateCompactionSetupFlags owns every rule
	// (compaction_cli.go remains the only place combinations are judged; the
	// dispatch block far below calls the same function again for direct
	// callers), but a rule asked after the diagnostics have exited is a rule
	// nobody hears — so the early call sits in the same slot as the other
	// early flag validation (validateContinueFlags, below), ahead of every
	// branch that can leave. TestCompactionSetupDiagnosticCheckOrderInMain
	// pins that order, because nothing else here can: main() never runs under
	// `go test`, so moving this call ten lines down breaks the bug's fix and
	// every test.
	//
	// It is pure — no config load, no shadow-log read, nothing written — and
	// prints NOTHING unless the command line both names a setup flag and names
	// a diagnostic. A plain -replay-shadow / -calibrate-compaction /
	// -check-compaction run therefore stays byte-for-byte the run it was.
	if problems := validateCompactionSetupFlags(compactionSetupFlags{
		setup:               *compactionSetupReq,
		assess:              *compactionAssessReq,
		assessJSON:          *compactionAssessJSONReq,
		apply:               *compactionSetupApplyReq,
		projectConfig:       *compactionSetupProjectConfigReq,
		replayShadow:        *replayShadowReq,
		calibrateCompaction: *calibrateReq,
		checkCompaction:     *checkCompactionReq,
	}); len(problems) > 0 {
		for _, problem := range problems {
			fmt.Fprintf(os.Stderr, "Error: %s\n", problem)
		}
		// 2 = the flag package's own code for a bad command line, and the code
		// runCompactionSetupCLI returns for the same problems: one ambiguous
		// command line, one exit status, whichever call noticed it.
		os.Exit(2)
	}

	// -replay-shadow: read-only offline replay of the default shadow log —
	// one kept/relocated/tokens-saved/still-missed row per given threshold
	// (re-decided from the recorded scores, no scorer round trip) plus the
	// false-negative rate — then exit without starting the TUI.
	//
	// This branch deliberately runs BEFORE appconfig.LoadConfig: the replay
	// consumes only the shadow log, never config.json, and LoadConfig has
	// side effects a read-only diagnostic must not take — it CREATES a
	// default config.json when the file is missing and tightens the config
	// dir/file permissions. The price is that the startup config warnings
	// (invalid compaction-mode, compaction-threshold-percent, …) are not
	// printed on this path; they surface on any normal run or
	// -check-compaction (which resolves the config below). If a replay ever
	// needs to honor a config setting, move this branch below the
	// LoadConfig block and accept the side effects.
	if *replayShadowReq != "" {
		thresholds, err := parseReplayThresholds(*replayShadowReq)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		if err := runReplayShadow(thresholds); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	// -calibrate-compaction: the read-only sibling of -replay-shadow — fit
	// keep thresholds to the (score, used) pairs the shadow log recorded
	// (or an explicit samples JSONL) and print the GateConfig-shaped
	// result, then exit. Same pre-LoadConfig placement and reasoning: the
	// fit consumes only the log file.
	if *calibrateReq {
		if err := runCalibrate(*calibrateSamplesReq, *calibrateMaxLossReq, *calibrateMinUsedReq, *calibrateCurveReq); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	// --continue and --continue-project are mutually exclusive: both select
	// the session to resume, so asking for two is ambiguous (same rule and
	// messaging style as the permission flags).
	if err := validateContinueFlags(*continueReq, *continueProjectReq); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	// Project memory is decided once here so every later site sees one answer
	// instead of re-reading the environment. An empty root means "off", and every
	// injection site skips itself on that test. This site runs BEFORE the
	// project-trust gate (trust is not resolved until after the config load), so
	// decision D5 — an untrusted folder touches no project-local `.late` state —
	// is applied there, immediately after trust.SetProjectLocalDisabled, by
	// clearing this same root.
	projectMemoryEnabled := *projectMemoryReq && projectmem.Enabled(os.Getenv("LATE_PROJECT_MEMORY"))
	var pmRootForRun string
	if r, ok := resolveProjectMemoryRoot(projectMemoryEnabled); ok {
		pmRootForRun = r
	}

	var loadedHistoryPath string
	// recoverSessionID is the journal we are recovering from; empty when
	// resuming normally.
	var recoverSessionID string
	var resumedSessionTitle string
	var loadedSessionMeta *session.SessionMeta

	if flag.NArg() > 0 && flag.Arg(0) == "recover" {
		os.Exit(handleRecoverCommand(flag.Args()[1:], os.Stdout, os.Stderr))
	}
	if flag.NArg() > 0 && flag.Arg(0) == "project" {
		os.Exit(handleProjectCommand(flag.Args()[1:], os.Stdout, os.Stderr))
	}

	switch {
	case *recoverReq:
		// -recover beats -continue: the journal knows more about a crashed run
		// than "most recently updated" does.
		entries, err := recovery.List()
		if err != nil {
			fmt.Fprintf(os.Stderr, "recover: %v\n", err)
			os.Exit(1)
		}
		if len(entries) == 0 {
			fmt.Fprintln(os.Stderr, "recover: no crash journals found; run 'late recover list' to inspect, or plain 'late -continue' to resume normally.")
			os.Exit(1)
		}
		chosen := entries[0]
		if len(entries) > 1 {
			fmt.Fprintf(os.Stderr, "recover: using the most recent journal %s (%d older; 'late recover list' shows them all)\n", chosen.SessionID, len(entries)-1)
		}
		if hp, ok := recovery.HistoryPathFor(chosen.SessionID); ok {
			loadedHistoryPath = hp
			recoverSessionID = chosen.SessionID
		} else {
			// A journal written before history_path existed, or one whose start
			// record was lost: fall back to the normal picker rather than guess.
			fmt.Fprintln(os.Stderr, "recover: that journal does not record its history file; resuming from the latest session history instead.")
		}
	case *continueReq:
		// --continue: resume the most recently updated session overall,
		// regardless of the project directory it was started in.
		meta, err := resolveContinueSession()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error getting latest session: %v\n", err)
			os.Exit(1)
		}
		if meta == nil {
			fmt.Fprintln(os.Stderr, "No sessions found to continue.")
			fmt.Fprintln(os.Stderr, "Use `late session list` to see saved sessions, or `late session load <id>` to resume one directly.")
			os.Exit(1)
		}
		loadedHistoryPath = meta.HistoryPath
		resumedSessionTitle = fmt.Sprintf("Resumed session: %s (%s)", meta.ID, meta.Title)
		loadedSessionMeta = meta
	case *continueProjectReq:
		// --continue-project: resume the most recently updated session of
		// the current project (git repo root of the working directory, or
		// the working directory outside a repo). It works from inside a
		// subdirectory because the repo root is matched, not the CWD.
		meta, err := resolveContinueProjectSession()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error getting latest session: %v\n", err)
			os.Exit(1)
		}
		if meta == nil {
			if projectDir, dirErr := resolveContinueProjectDir(); dirErr == nil {
				fmt.Fprintf(os.Stderr, "No sessions found to continue in project %s.\n", projectDir)
			} else {
				fmt.Fprintln(os.Stderr, "No sessions found to continue in the current project.")
			}
			fmt.Fprintln(os.Stderr, "Use `late session list` to see sessions started in other projects, or `late session load <id>` to resume one directly.")
			os.Exit(1)
		}
		loadedHistoryPath = meta.HistoryPath
		resumedSessionTitle = fmt.Sprintf("Resumed session: %s (%s)", meta.ID, meta.Title)
		loadedSessionMeta = meta
	case flag.NArg() > 0 && flag.Arg(0) == "session":
		sessCmdResult := handleSessionCommand(flag.Args()[1:])
		if sessCmdResult.ShouldExit {
			return
		}
		loadedHistoryPath = sessCmdResult.HistoryPath
		loadedSessionMeta = sessCmdResult.Meta
	}

	if flag.NArg() > 0 && flag.Arg(0) == "worktree" {
		shouldExit := handleWorktreeCommand(flag.Args()[1:])
		if shouldExit {
			return
		}
	}

	// `late config` inspects the configuration layers itself, so it dispatches
	// BEFORE LoadConfig below: LoadConfig CREATES a default config.json when
	// the file is missing (internal/config/config.go:455-475), and an
	// inspector that only wants to know which file is in force must never
	// materialise one. The same placement is what lets `late config path` work
	// on a machine that has no config yet, with nothing to load and no TUI to
	// start.
	if flag.NArg() > 0 && flag.Arg(0) == "config" {
		os.Exit(handleConfigCommand(flag.Args()[1:], os.Stdout, os.Stderr))
	}

	// `late expand` reads the compaction archive directly, so — exactly like
	// `late config` above — it dispatches BEFORE LoadConfig: LoadConfig
	// CREATES a default config.json when one is missing, and a command that
	// only wants its archived bytes must never materialise one (nor require
	// a backend, a key, or a session).
	if flag.NArg() > 0 && flag.Arg(0) == "expand" {
		os.Exit(handleExpandCommand(flag.Args()[1:], os.Stdout, os.Stderr))
	}

	// Load App configuration. A load error means the run proceeds with
	// degraded defaults (LoadConfig already wraps the error with the exact
	// config path); keep the message so the TUI status bar can surface it
	// before backend discovery reports.
	appConfig, err := appconfig.LoadConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: Failed to load app config: %v\n", err)
	}
	// configEnv is detected exactly once here, next to LoadConfig, and passed
	// down by value: Detect measures writability with a real probe file, so it
	// must never run inside the TUI package, inside Update/View, or on any
	// other path that can be taken per frame. The answer cannot change during
	// a run, and the read-only diagnostics above (-replay-shadow,
	// -calibrate-compaction) exit before this line and stay silent.
	configEnv := configenv.Detect()
	configLoadWarning := initialBootstrapStatus(err, configEnv)
	// Resolved before the project-trust gate so its screen gets the same VTE
	// workaround as the main TUI. This is the last config-derived knob taken
	// before that gate: trustOptions.vteCompat reads the value resolved here.
	vteCompat, vteErr := appconfig.ResolveVTECompat(appConfig, *vteCompatReq, os.LookupEnv)
	if vteErr != nil {
		fmt.Fprintf(os.Stderr, "Warning: %v\n", vteErr)
	}
	// Stall control for spawned subagents. A child is a synchronous call inside
	// the parent's own turn, so without this a child whose provider connection
	// goes quiet (open socket, no bytes, therefore no error and no retry) parks
	// the whole run. 0 disables the corresponding control.
	stallPolicy := stall.Policy{
		Notice:    time.Duration(appconfig.ResolveSubagentStallNotice(appConfig)) * time.Second,
		ModelStop: time.Duration(appconfig.ResolveSubagentStallTimeout(appConfig)) * time.Second,
		ToolStop:  time.Duration(appconfig.ResolveSubagentToolStallTimeout(appConfig)) * time.Second,
		Now:       time.Now,
	}
	maxAsyncSubagents := appconfig.ResolveMaxAsyncSubagents(appConfig, *maxAsyncSubagentsReq)
	// Slot headroom: children and the orchestrator share the inference
	// server's KV-cache pool, so a batch that can fill every slot puts the
	// orchestrator's cached prefix at risk. inference-slots is 0 (unknown)
	// unless the operator stated it, and then nothing is said.
	if appConfig != nil && appConfig.InferenceSlots > 0 {
		if notice := slotHeadroomNotice(appConfig.InferenceSlots, maxAsyncSubagents); notice != "" {
			fmt.Fprintf(os.Stderr, "Note: %s\n", notice)
		}
	}
	// spawn_subagents replaces spawn_subagent when more than one subagent may run at once.
	enableSubagents := *enableSubagentsReq || *limitPlannerReq
	batchSpawnEnabled := enableSubagents && maxAsyncSubagents > 1 &&
		appConfig != nil && appConfig.BatchSubagentsEnabled()

	// Project-trust gate.
	//
	// This is the FIRST thing that happens once the working directory is
	// known, and it must stay above every consumer of `.late`: the plugin
	// subcommand block below (SetProjectDir/Discover), mcp.LoadMCPConfig,
	// the main-path SetProjectDir/Discover and RegisterPluginSkills,
	// executor.RegisterTools, pluginManager.CallOnSessionStartHooks (which
	// EXECUTES project code) and the bootstrap goroutine's MCP connects.
	// A repository's `.late` is executable content, so "which folders may
	// run code from here?" has to be answered before any of them load.
	cwd, _ := os.Getwd()

	trustDecision, trustNotice, trustErr := resolveProjectTrust(cwd, trustOptions{
		safeMode:    *safeMode,
		trustFolder: *trustFolder,
		// LATE_TRUST_EPHEMERAL=1 (set by late-podman) keeps -trust-folder
		// from writing the trust store; it does nothing on its own.
		ephemeral: os.Getenv("LATE_TRUST_EPHEMERAL") == "1",
		// `late plugin ...` has no UI to prompt with, so it resolves
		// non-interactively instead.
		interactive: !isPluginSubcommand(),
		vteCompat:   vteCompat,
	})

	// "Quit" on the gate ends the run before anything is loaded.
	if errors.Is(trustErr, errTrustGateQuit) {
		return
	}

	// Degraded beats aborted: a trust decision that could not be reached
	// (unreadable store, failed gate) proceeds in safe mode with a notice on
	// stderr rather than killing the run, so late stays usable.
	safeModeActive := trustDecision == trust.DecisionSafe
	if trustErr != nil {
		fmt.Fprintf(os.Stderr, "Warning: %v\n", trustErr)
		fmt.Fprintf(os.Stderr, "Warning: project-local .late extensions are disabled for this run\n")
		safeModeActive = true
	}
	// One switch, read by internal/mcp, internal/executor and
	// internal/tool: it hides the project-local MCP config, skills and
	// approval allowlists for the whole process.
	trust.SetProjectLocalDisabled(safeModeActive)

	// Decision D5: an untrusted folder reads and writes NO project-local state.
	// The gate above already hides the project-local MCP config, skills and
	// allowlists; project memory is the one remaining `.late` consumer with a
	// root resolved BEFORE this point, so it is switched off here by clearing
	// that root. Every consumer (the prompt-injection block, runMemoryFocus,
	// tool.ProjectMemoryTool, saveProjectMemoryState,
	// agent.SetProjectMemoryRoot) already treats an empty root as "off", and
	// memoryDirtyPaths documents "" as the path that must not touch `.late` —
	// so clearing is the whole switch, and a notice is all the user sees.
	if pmRootForRun != "" && trust.ProjectLocalDisabled() {
		fmt.Fprintf(os.Stderr, "Note: project memory is off for this run — %s is not a trusted folder\n", trust.ProjectLocalDirName)
		pmRootForRun = ""
	}

	// The notice explains an automatic or degraded outcome (safe mode without
	// being asked, trust that could not be persisted, ...). The alt-screen
	// program does not exist yet, so stderr is the only place it can go —
	// and it goes there before any TUI paints over the screen.
	if trustNotice != "" {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", trustNotice)
	}

	projectPluginsDir := filepath.Join(cwd, common.LateProjectPluginsDir())

	// Plugin command handler — dispatches before TUI startup
	var pluginManager *plugin.PluginManager
	if flag.NArg() > 0 && flag.Arg(0) == "plugin" {
		pluginsDir, err := common.LatePluginsDir()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to get plugins directory: %v\n", err)
		} else {
			pm := plugin.NewPluginManager(pluginsDir)
			// Global plugins are always discovered; only the project-local
			// directory is gated on trust. This single guard is what stops
			// project plugins, their skills, hooks, inline tools, slash
			// commands, themes and MCP servers all at once.
			if !safeModeActive {
				if _, err := os.Stat(projectPluginsDir); err == nil {
					pm.SetProjectDir(projectPluginsDir)
				}
			}
			if err := pm.Discover(); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to discover plugins: %v\n", err)
			}
			pluginManager = pm
			if plugin.HandlePluginCommand(pm, flag.Args()[1:]) {
				return
			}
		}
	}

	if flag.NArg() > 0 && flag.Arg(0) == "subagent" {
		if handleSubagentCommand(flag.Args()[1:], appConfig) {
			return
		}
	}

	subagentRegistry, subagentWarnings := subagent.DiscoverDefault(cwd, knownModelRefs(appConfig), knownExternalToolNames(appConfig))
	for _, w := range subagentWarnings {
		loc := w.Path
		if loc == "" {
			loc = w.Subagent
		}
		fmt.Fprintf(os.Stderr, "Warning (%s): %s\n", loc, w.Message)
	}

	// Determine system prompt
	// Priority: --system-prompt-file > --system-prompt > LATE_SYSTEM_PROMPT env var
	var systemPrompt string

	if *systemPromptFileReq != "" {
		content, err := os.ReadFile(*systemPromptFileReq)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error reading system prompt file: %v\n", err)
			os.Exit(1)
		}
		systemPrompt = string(content)
	} else if *systemPromptReq != "" {
		systemPrompt = *systemPromptReq
	} else if envPrompt := os.Getenv("LATE_SYSTEM_PROMPT"); envPrompt != "" {
		systemPrompt = envPrompt
	} else {
		content, _ := assets.PromptsFS.ReadFile("prompts/instruction-orchestrator.md")
		systemPrompt = common.ApplyOptionalSection(string(content), "batch", batchSpawnEnabled)
		systemPrompt = common.ApplyOptionalSection(systemPrompt, "single", !batchSpawnEnabled)
		systemPrompt = common.ApplyOptionalSection(systemPrompt, "planner", *limitPlannerReq)
		systemPrompt = common.ApplyOptionalSection(systemPrompt, "default", !*limitPlannerReq)
	}

	systemPrompt = injectSubagentsSection(systemPrompt, subagentRegistry.FormatOrchestratorSection(), *injectSubagentsReq && enableSubagents && *useToolsReq)
	systemPrompt = common.ReplacePlaceholders(systemPrompt, map[string]string{
		"${{MAX_ASYNC_SUBAGENTS}}": fmt.Sprintf("%d", maxAsyncSubagents),
	})

	if *injectCWDReq {
		cwd, err := os.Getwd()
		if err == nil {
			systemPrompt = common.ReplacePlaceholders(systemPrompt, map[string]string{
				"${{CWD}}": cwd,
			})
		}
	}

	if *gemmaThinkingReq {
		systemPrompt = "<|think|>" + systemPrompt
	}
	// Ambient retrieval tier: decide ONCE which learnings this run is about, and
	// inject those. pmFocusForRun is the same value the block below renders and
	// the value children inherit further down, so the injected prefix, the log
	// and a child's fallback all trace back to one FocusSet.
	//
	// WHY exactly once, here and nowhere else: this block is appended to the
	// SYSTEM PROMPT, which is the cached prefix of every request in the session.
	// Re-selecting per turn would rank against a set of dirty files that moves
	// between turns and invalidate that cache on every keystroke — and
	// internal/projectmem deliberately pins a clock-free deterministic render
	// (RenderBlockForFocus depends only on its arguments plus the file bytes) so
	// that a stable FocusSet over stable files is byte-identical. A FocusSet
	// value plus the state of the log is therefore what makes a prompt-cache
	// miss debuggable rather than a coin flip.
	//
	// Appended, never spliced into the built-in body, so -system-prompt and
	// -system-prompt-file replace the built-in prompt without silently
	// disabling project memory.
	//
	// Degradation: runMemoryFocus cannot fail (it recovers and returns the zero
	// FocusSet), and the zero FocusSet is RenderBlockForFocus' documented no-focus
	// path — byte-identical to the old RenderBlock call. Focus selection can
	// therefore only ever improve the injected block; it can never block, error
	// or change a run that project memory was off for.
	var pmFocusForRun projectmem.FocusSet
	if pmRootForRun != "" {
		pmFocusForRun = runMemoryFocus(pmRootForRun, cwd, *promptReq)
		if block := projectmem.RenderBlockForFocus(pmRootForRun, pmFocusForRun, projectmem.NotesBudget); block != "" {
			systemPrompt += "\n\n" + block
		}
	}

	if !*enableBashReq {
		systemPrompt = common.ReplacePlaceholders(systemPrompt,
			map[string]string{
				"${{NOTICE}}": "Bash is disabled. You must not attempt to use execute any bash commands. Doing so will result in an error.",
			})
	}

	if runtime.GOOS == "windows" {
		systemPrompt += "\n\n## Platform Note\nYou are running on **Windows** and commands execute in **PowerShell**. Prefer PowerShell-native commands and syntax:\n- Prefer `Get-ChildItem` (or `dir`) for directory listing\n- Prefer `Get-Content` for reading files\n- Prefer `Remove-Item` for deleting files/directories\n- Prefer `Copy-Item` and `Move-Item` for copy/move operations\n- Prefer `New-Item -ItemType Directory` for explicit directory creation\n- Use PowerShell quoting/escaping rules and avoid Unix-only shell syntax\n- Do NOT use bash/sh-specific features unless explicitly required"
	}

	if *appendSystemPromptReq != "" {
		systemPrompt = systemPrompt + *appendSystemPromptReq
	}

	// Sessions setup

	// Define history path with timestamp-based session ID
	sessionsDir, err := session.SessionDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to get session directory: %v\n", err)
		os.Exit(1)
	}
	sessionID := fmt.Sprintf("session-%s", time.Now().Format("20060102-150405"))
	historyPath := filepath.Join(sessionsDir, sessionID+".json")

	if loadedHistoryPath != "" {
		historyPath = loadedHistoryPath
	}

	// Effective session ID for this run — derived from the FINAL history path so
	// resumed sessions keep their original ID (the sessionID var above is a fresh
	// timestamp even on resume). Used to place subagent histories under the right
	// per-session folder. The helper falls back to "" for empty or unsafe IDs,
	// which disables subagent history persistence (in-memory fallback) instead of
	// writing files outside the session folder.
	effectiveSessionID := deriveEffectiveSessionID(historyPath)

	// Load existing history. A corrupt/unreadable file is backed up
	// (LoadHistoryRecovering) before the first save can overwrite it, and
	// the run degrades to an empty history with a loud warning — silently
	// starting over (the old behavior) also silently destroyed the user's
	// session on the next save.
	historyRecoveredEmpty := false
	history, err := session.LoadHistoryRecovering(historyPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: failed to load history %s (%v); starting with an empty history (the previous bytes were backed up alongside it if they could be read)\n", historyPath, err)
		history = []client.ChatMessage{}
		historyRecoveredEmpty = true
	}
	// recoveredTodos carries the journaled todo snapshot from the history-loading
	// phase to the registry phase: the journal is read before the tool registry
	// exists (main.go builds it after RegisterTools), so the snapshot has to
	// outlive the block that produced it. Nil unless -recover found a todos record.
	var recoveredTodos []recovery.TodoState
	if recoverSessionID != "" {
		// A run died with tool calls committed to history but no results for
		// them, and backends reject such a history (HTTP 400) — which is exactly
		// why a crashed session cannot be resumed with plain -continue.
		// Synthesise the missing results from the journal so it is sendable.
		if records, rerr := recovery.Read(recoverSessionID); rerr != nil {
			fmt.Fprintf(os.Stderr, "recover: could not read journal %s (%v); continuing unrepaired\n", recoverSessionID, rerr)
		} else {
			report := recovery.Analyze(records)
			var repairedN int
			history, repairedN = recovery.Repair(history, report)
			fmt.Fprintf(os.Stderr, "recover: session %s: synthesised %d tool result(s); %d turn(s) had been committed\n", recoverSessionID, repairedN, report.TurnsCommitted)
			// The todo list lives only in the registry's shared slice, so
			// restoring it has to wait for the registry; keep the snapshot.
			recoveredTodos = report.Todos
			if repairedN > 0 || len(report.Todos) > 0 {
				history = append(history, client.ChatMessage{Role: "user", Content: client.TextContent(recoverySummary(report, repairedN))})
			}
		}
	}
	// Initialize MCP client
	mcpClient := mcp.NewClient()
	defer mcpClient.Close()

	// Load MCP configuration
	config, err := mcp.LoadMCPConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: Failed to load MCP config: %v\n", err)
	}

	// Plugin discovery and surface registration
	var (
		skillsDir string
		skillsErr error
	)
	if pluginManager == nil {
		pluginsDir, err := common.LatePluginsDir()
		if err == nil {
			pm := plugin.NewPluginManager(pluginsDir)
			// Set the project-local dir only when this folder is trusted:
			// see the trust gate above. Global plugins are unaffected.
			if !safeModeActive {
				if _, statErr := os.Stat(projectPluginsDir); statErr == nil {
					pm.SetProjectDir(projectPluginsDir)
				}
			}
			if err := pm.Discover(); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: failed to discover plugins: %v\n", err)
			} else {
				// Keep the manager even with zero plugins so plugin command
				// dispatch and hooks remain safely available.
				pluginManager = pm
				// Reconcile skill links even when this project has no plugins.
				skillsDir, skillsErr = pathutil.LateSkillsDir()
				if skillsErr == nil {
					if err := pm.RegisterPluginSkills(skillsDir); err != nil {
						fmt.Fprintf(os.Stderr, "Warning: failed to register plugin skills: %v\n", err)
					}
				}
				if pm.Count() > 0 {
					// Connect plugin MCP servers
					pluginMCP := pm.BuildMCPConfigMap()
					if len(pluginMCP) > 0 && config == nil {
						config = &mcp.MCPConfig{McpServers: make(map[string]mcp.MCPServer)}
					}
					if len(pluginMCP) > 0 && config != nil {
						for name, srv := range pluginMCP {
							config.McpServers[name] = mcp.MCPServer{
								Command:       srv.Command,
								Args:          srv.Args,
								Env:           srv.Env,
								URL:           srv.URL,
								TransportType: srv.TransportType,
								Disabled:      srv.Disabled,
								Dir:           srv.Dir,
							}
						}
					}
				}
			}
		}
	}
	// Surface an invalid compaction-threshold-percent the same way the
	// invalid permission-mode is reported: warn once and use the default.
	if _, compactionWarning := appconfig.ResolveCompactionThreshold(appConfig); compactionWarning != "" {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", compactionWarning)
	}
	// Same warn-and-fall-back pattern for the auto-compaction threshold.
	if _, _, autocompactWarning := appconfig.ResolveAutocompact(appConfig); autocompactWarning != "" {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", autocompactWarning)
	}
	// Per-model jev-autocompact-percent overrides use the same key inside
	// each models[] entry; an out-of-range per-model value warns and falls
	// back to the global threshold (it cannot fail the models[] key walk —
	// that covers key names, not value ranges).
	for _, modelWarning := range appConfig.AutocompactWarnings() {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", modelWarning)
	}

	enabledTools := make(map[string]bool)
	if appConfig != nil {
		for toolName, enabled := range appConfig.EnabledTools {
			enabledTools[toolName] = enabled
		}
	}
	enabledExternalTools := make(map[string]common.ExternalTool)
	if appConfig != nil {
		for name, externalTool := range appConfig.EnabledExternalTools {
			if strings.TrimSpace(name) != "" && strings.TrimSpace(externalTool.Path) != "" {
				enabledExternalTools[name] = externalTool
			}
		}
	}

	// Parse explicit user logit bias overrides if provided
	var explicitUserLogitBias map[string]int
	if *logitBiasReq != "" {
		parsed, err := client.ParseLogitBias(*logitBiasReq)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error parsing --logit-bias: %v\n", err)
			os.Exit(1)
		}
		explicitUserLogitBias = parsed
	}

	var explicitSubagentLogitBias map[string]int
	if *subagentLogitBiasReq != "" {
		parsed, err := client.ParseLogitBias(*subagentLogitBiasReq)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error parsing --subagent-logit-bias: %v\n", err)
			os.Exit(1)
		}
		explicitSubagentLogitBias = parsed
	}

	// Resolve subagent history persistence opt-in
	// (explicit CLI flag > saved session preference > config file).
	saveSubagentHistoriesCLI := false
	autoSwitchViewOnSpawnCLI := false
	subagentMaxTurnsCLI := false
	flag.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "save-subagent-histories":
			saveSubagentHistoriesCLI = true
		case "auto-switch-view-on-spawn":
			autoSwitchViewOnSpawnCLI = true
		case "subagent-max-turns":
			subagentMaxTurnsCLI = true
		}
	})
	var storedSubagentHistoryPreference *bool
	if loadedSessionMeta != nil {
		storedSubagentHistoryPreference = loadedSessionMeta.SaveSubagentHistories
	}
	saveSubagentHistories := appconfig.ResolveSaveSubagentHistories(appConfig, saveSubagentHistoriesCLI, *saveSubagentHistoriesReq, storedSubagentHistoryPreference)
	autoSwitchViewOnSpawn := appconfig.ResolveAutoSwitchViewOnSpawn(appConfig, autoSwitchViewOnSpawnCLI, *autoSwitchViewOnSpawnReq)

	// Resolve the effective permission mode
	// (explicit CLI flag > config.json permission-mode > ask-for-user-approval).
	permissionMode, permissionModeWarning, err := appconfig.ResolvePermissionMode(appConfig, *askForUserApprovalReq, *unsupervisedReq)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	if permissionModeWarning != "" {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", permissionModeWarning)
	}

	// Initialize Core Components
	resolvedOpenAIConfig := appconfig.ResolveOpenAISettings(appConfig)
	resolvedClientConfig := client.Config{
		BaseURL:      resolvedOpenAIConfig.BaseURL,
		APIKey:       resolvedOpenAIConfig.APIKey,
		Model:        resolvedOpenAIConfig.Model,
		EnableImages: *enableImagesReq,
		LogitBias:    explicitUserLogitBias,
		AppVersion:   common.Version,
	}
	if appConfig != nil {
		if setting, ok := appConfig.GetModelForAgent("orchestrator"); ok {
			resolvedClientConfig.BaseURL = setting.URL
			resolvedClientConfig.APIKey = setting.Key
			resolvedClientConfig.Model = setting.Model
		}
	}
	resolvedSubagentConfig := appconfig.ResolveSubagentSettings(appConfig, resolvedOpenAIConfig)

	// Resolve the todos side pane: closed until the first todos are created
	// (then it opens by itself), unless config.json "show-todo-pane" says
	// otherwise. Width handling happens in the TUI (see model.ShowTodoPane).
	showTodoPane := appConfig.ResolveShowTodoPane()
	autoOpenTodoPane := appConfig.AutoOpenTodoPane()

	// Validate --suppress-thinking-words: only allowed in homogeneous setups
	if err := validateSuppressThinkingWords(*suppressThinkingWordsReq, resolvedClientConfig.Model, resolvedSubagentConfig.Model, appConfig, subagentRegistry); err != nil {
		fmt.Fprintf(os.Stderr, "Error: --suppress-thinking-words is currently only supported when orchestrator and subagents use the same model: %v\n", err)
		os.Exit(1)
	}

	c := client.NewClient(resolvedClientConfig)
	// An explicit context-size-tokens declaration wins over discovery: it is
	// applied BEFORE any request (and before DiscoverBackend can run) and
	// the client never lets a probe result clobber it. Without it the
	// context size stays -1 for providers that never advertise their window,
	// and the predictive compaction heuristic stays dark. Declared on the
	// root client; the subagent client below mirrors its own routed entry.
	if appConfig != nil {
		if setting, ok := appConfig.GetModelForAgent("orchestrator"); ok {
			if ctxSize, ok := setting.ContextSizeOverride(); ok {
				c.SetContextSize(ctxSize)
			}
		} else if appConfig.ContextSizeTokens > 0 {
			// Single-model setups have no agent_models entry: the top-level
			// declaration still reaches the client instead of being silently
			// dropped.
			c.SetContextSize(appConfig.ContextSizeTokens)
		}
	}

	// Initialize Subagent Client
	subagentClient := c
	if len(explicitSubagentLogitBias) > 0 || len(explicitUserLogitBias) > 0 ||
		resolvedSubagentConfig.BaseURL != resolvedClientConfig.BaseURL ||
		resolvedSubagentConfig.APIKey != resolvedClientConfig.APIKey ||
		resolvedSubagentConfig.Model != resolvedClientConfig.Model {
		subagentClient = client.NewClient(client.Config{
			BaseURL:      resolvedSubagentConfig.BaseURL,
			APIKey:       resolvedSubagentConfig.APIKey,
			Model:        resolvedSubagentConfig.Model,
			EnableImages: *enableImagesReq,
			LogitBias:    explicitSubagentLogitBias,
			AppVersion:   common.Version,
		})
		if appConfig != nil {
			if setting, ok := appConfig.GetModelForAgent("subagent"); ok {
				if ctxSize, ok := setting.ContextSizeOverride(); ok {
					subagentClient.SetContextSize(ctxSize)
				}
			} else if appConfig.ContextSizeTokens > 0 {
				// Same single-model fallback as the root client: the
				// subagent shares the declared window unless it has its
				// own routed entry.
				subagentClient.SetContextSize(appConfig.ContextSizeTokens)
			}
		}
	}

	// Flag overrides
	if !*enableBashReq {
		enabledTools["bash"] = false
	}

	// MCP and inline plugin tools are COLLECTED here and registered by
	// buildRegistries below, which wires both the orchestrator session
	// registry and the shared subagent registry (MCP, external, plugin and
	// skill-script tools are inherited by every child).
	var mcpTools []tool.Tool
	// MCP tool names are now namespaced as "{server}__{tool}" (sanitized —
	// e.g. "graph-rag__list_files"). For backwards compatibility with
	// configs that disable tools by bare name (e.g. "list_files": false),
	// we check the namespaced name first, then fall back to the bare name
	// so existing configs keep working without modification.
	//
	// usedToolNames records every name registered below (MCP first, then
	// inline) so inline tools are deduped against MCP names too — without
	// this, a plugin's inline tool can silently overwrite an MCP-backed
	// tool that sanitizes to the same namespaced name.
	usedToolNames := make(map[string]bool)
	for _, t := range mcpClient.GetTools() {
		if mcpToolEnabled(t, enabledTools) {
			mcpTools = append(mcpTools, t)
			usedToolNames[t.Name()] = true
		}
	}

	var inlineTools []pluginInlineTool
	// Register inline plugin tools (declared in the manifest's `late.tools`
	// field). Each inline tool is run as a local script via runHook and
	// hooks into the same ToolMiddleware chain as MCP-backed tools so
	// onToolCall hooks, confirmations, and tool-result reporting all work
	// uniformly for plugin-declared tools.
	if pluginManager != nil {
		for _, t := range pluginManager.GetInlineTools(usedToolNames) {
			if !toolEnabled(enabledTools, t.Name) {
				continue
			}
			inlineTools = append(inlineTools, pluginInlineTool{name: t.Name, description: t.Description, parameters: t.Parameters, runner: t.Runner})
		}
	}

	// Upstream's single builder for BOTH registries: the orchestrator session
	// registry (planner-filtered, and stripped down to planner + skill tools
	// under --limit-orchestrator-as-planner) and the shared SUBAGENT tool
	// registry every child inherits MCP/external/plugin/skill-script tools
	// from. It also applies the fork's planner tool set (write_file and
	// target_edit are off for the orchestrator).
	sess, subagentTools, pluginToolNames := buildRegistries(c, historyPath, history, systemPrompt, *useToolsReq, enabledTools, enabledExternalTools, mcpTools, inlineTools, *limitPlannerReq)
	if loadedSessionMeta != nil {
		sess.SetSubagentMetadata(loadedSessionMeta.SubagentSeq, loadedSessionMeta.SaveSubagentHistories)
		if loadedSessionMeta.WorkingDir != "" {
			sess.SetWorkingDir(loadedSessionMeta.WorkingDir)
		}
		// Restore the compaction high-water mark so the frozen prefix stays
		// append-only across restarts: resumed sessions never re-score or
		// rewrite messages a previous run already froze. Legacy sidecars
		// without the field carry zero — the count-based prefix then applies.
		// Never trust a stale high-water mark when history recovery cleared
		// or truncated the file.
		hw := loadedSessionMeta.CompactionHighWater
		if historyRecoveredEmpty {
			hw = 0
		} else if hw > len(history) {
			hw = len(history)
		}
		sess.SetCompactionHighWater(hw)
	} else {
		sess.SetSubagentMetadata(0, &saveSubagentHistories)
	}
	// The crash journal is what makes a dead run recoverable: with no sink every
	// executor hook is a no-op, so this install IS the feature. A journal failure
	// costs recoverability and nothing else, so it warns and never aborts a run.
	recoveryCheckpoint := recovery.NewCheckpointer(mustOpenRecoveryJournal(effectiveSessionID))
	sess.SetRecoverySink(recoveryCheckpoint)
	recoveryCheckpoint.RunStarted(effectiveSessionID, cwd, historyPath, len(history))
	// A journal must also say how the run ENDED, otherwise every session looks
	// crashed and 'late recover list' cries wolf. exitCode makes the last exit
	// path a return so these defers actually run: os.Exit elsewhere in main all
	// happen before a journal exists (subcommand and diagnostic paths), so they
	// have nothing to report.
	exitCode := 0
	defer func() { os.Exit(exitCode) }()
	// Registered BEFORE finishRecoveryRun so that, with defers running LIFO, this
	// one runs AFTER it: the journal's final seq is only knowable once the
	// terminal record has been appended. Reordering these two lines would write a
	// seq that is one record short and make every status read look like a crash.
	defer saveProjectMemoryState(pmRootForRun, effectiveSessionID, recoveryCheckpoint)
	defer finishRecoveryRun(recoveryCheckpoint, sess, &exitCode)
	stopSignalWatch := watchTermination(recoveryCheckpoint, &exitCode)
	defer stopSignalWatch()
	// Fork-only registry entries, applied once the shared registries exist.
	if pmRootForRun != "" {
		sess.Registry.Register(tool.ProjectMemoryTool{Root: pmRootForRun})
	}
	if recoverSessionID != "" {
		restoreRecoveredTodos(sess.Registry, recoveredTodos)
	}

	// Compaction (staged rollout stage 2 of the jev-compaction port).
	// Mode resolution: the -compaction-mode flag beats config.json
	// compaction-mode; both are validated against the same three values
	// (invalid → warn + shadow, the safe default).
	compactionMode, compactionModeWarning := appconfig.ResolveCompactionMode(appConfig)
	if *compactionModeReq != "" {
		if appconfig.IsValidCompactionMode(*compactionModeReq) {
			compactionMode = *compactionModeReq
			compactionModeWarning = ""
		} else {
			compactionMode = appconfig.DefaultCompactionMode
			compactionModeWarning = fmt.Sprintf("ignoring invalid -compaction-mode %q; using %q",
				*compactionModeReq, appconfig.DefaultCompactionMode)
		}
	}
	if compactionModeWarning != "" {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", compactionModeWarning)
	}
	// Subagents may be configured to a different stage than the root
	// (config.json subagent-compaction-mode). Unset or invalid falls back to
	// the ROOT's resolved mode — including the -compaction-mode override above
	// — so a run that names no child knob behaves exactly as it did before.
	subagentCompactionMode, subagentCompactionWarning := appconfig.CompactionModeFor(
		appConfig, appConfig.SubagentCompactionMode, compactionMode)
	subagentCompactionExplicit := appConfig.SubagentCompactionMode != "" &&
		appconfig.IsValidCompactionMode(appConfig.SubagentCompactionMode)
	if subagentCompactionWarning != "" {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", subagentCompactionWarning)
	}
	// Root "off" wires no pipeline at all (the block below is gated on the root
	// mode alone), so an explicit child mode cannot be honoured. Say so instead
	// of letting a config that names the knob silently do nothing.
	if compactionMode == appconfig.CompactionModeOff && subagentCompactionExplicit &&
		subagentCompactionMode != appconfig.CompactionModeOff {
		fmt.Fprintf(os.Stderr, "Warning: subagent compaction mode is ignored because compaction mode is %q; subagents follow the main agent\n", appconfig.CompactionModeOff)
	}

	// Retrieval read side (Step 17): compaction-retrieval scores the record
	// store's digest against the current task before every stream request
	// and stages the top-k relevant records into the outgoing request's work
	// area (ephemeral — never the frozen prefix, never persisted). Resolved
	// with the same warn-on-invalid pattern as the other compaction knobs;
	// the warning fires for the inert combinations (mode not "enabled",
	// where the store never fills).
	//
	// Only the WARNING is kept as a local: the knob's VALUE lives in the holder
	// (newLiveCompaction resolves it out of this same config), so main() holds
	// nothing but the warn-and-fall-back line.
	_, compactionRetrievalWarning := appconfig.ResolveCompactionRetrieval(appConfig)
	if compactionRetrievalWarning != "" {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", compactionRetrievalWarning)
	}

	// Profiling knobs (profile-at-admission): the gate wiring below applies
	// them. Resolved here, next to the other compaction knobs, with the
	// same warn-and-fall-back pattern.
	compactionProfile, compactionProfileWarning := appconfig.ResolveCompactionProfile(appConfig)
	if compactionProfileWarning != "" {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", compactionProfileWarning)
	}
	compactionInjectionPercent, compactionInjectionWarning := appconfig.ResolveCompactionInjectionThresholdPercent(appConfig)
	if compactionInjectionWarning != "" {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", compactionInjectionWarning)
	}
	compactionGateOn, compactionGateOnWarning := appconfig.ResolveCompactionGateOn(appConfig)
	if compactionGateOnWarning != "" {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", compactionGateOnWarning)
	}
	compactionProtectedRoles, compactionRolesWarning := appconfig.ResolveCompactionProtectedRoles(appConfig)
	if compactionRolesWarning != "" {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", compactionRolesWarning)
	}
	compactionThresholds, compactionThresholdsWarning := appconfig.ResolveCompactionThresholds(appConfig)
	if compactionThresholdsWarning != "" {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", compactionThresholdsWarning)
	}

	// Backend selection (Step 18): config.json compaction-backend points
	// scoring at a specific scorer. The only value today is "offline" — the
	// deterministic scripted scorer (no API key, no network; demos and tests
	// only, its scores are content hashes). A set value WINS over the
	// environment: JEV_API and auto-detection are consulted only when the
	// entry is absent, because the config entry is the explicit statement
	// about where scoring happens. Invalid values warn and fall back to the
	// env-based path.
	compactionBackendName, compactionBackendWarning := appconfig.ResolveCompactionBackend(appConfig)
	if compactionBackendWarning != "" {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", compactionBackendWarning)
	}

	// Model pinning: config.json compaction-model / JEV_MODEL pin the decisions
	// model id. It is resolved here, next to the backend selection it qualifies,
	// and BEFORE any backend is resolved, because four separate sites resolve a
	// backend this run (the pipeline, the setup probe, the preflight seam and
	// -check-compaction) and all four must send — and report — one identical id.
	// Folding the pin in at the top is what keeps -check-compaction from vetting
	// a model the session would never have used. Empty means the resolved
	// backend's compiled-in id, so the default path is untouched.
	compactionModel, compactionModelWarning := appconfig.ResolveCompactionModel(appConfig)
	if compactionModelWarning != "" {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", compactionModelWarning)
	}

	// Two questions a pin raises that the resolver cannot see, because they
	// depend on WHICH scorer this run resolved. The configured-backend case is
	// knowable right here, before anything resolves.
	if w := compactionModelPinningWarning(compactionModel, compactionBackendName, ""); w != "" {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", w)
	}


	// Degrade ladder: what compaction does if the scoring backend turns out to
	// be unreachable. Resolved here, next to the backend selection it
	// qualifies, and consumed below at the point the resolution actually
	// fails — the failure is not knowable at startup with any more precision.
	compactionDegrade, compactionDegradeWarning := appconfig.ResolveCompactionDegrade(appConfig)
	if compactionDegradeWarning != "" {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", compactionDegradeWarning)
	}

	// -check-compaction: run the compaction preflight (Step 16) against the
	// backend THIS run would resolve and exit — the TUI never starts. The
	// mode resolution above is deliberately shared with the normal startup
	// path (the check must vet exactly the backend the session would use),
	// and -compaction-mode pairs with the flag, so an invalid mode warns
	// here the same way it would in a real run. The check itself exercises
	// scoring, the gate, and expansion — a superset of what shadow mode does
	// — so it applies in every mode: it is the "would have caught the
	// too-small local backend before integration" tool. With the offline
	// backend selected in config.json the same stages run against the
	// scripted scorer — no key, no network, and they pass by construction.
	if *checkCompactionReq {
		if compactionBackendName == appconfig.CompactionBackendStale {
			fmt.Println(`compaction preflight: backend "stale" requires no remote scorer — judge-free supersession/staleness compaction OK`)
			os.Exit(0)
		}
		os.Exit(runCompactionCheck(compactionBackendName == appconfig.CompactionBackendOffline, compactionModel))
	}

	// Elision threshold: segments scoring strictly below it are relocated
	// out of oversized tool results when compaction-mode is enabled
	// (default per the upstream repo's own shadow-log replay data).
	// Precedence: an explicitly passed -compaction-threshold flag >
	// config.json compaction-threshold > the 0.35 default. The resolver
	// receives the flag value only when it was explicitly passed
	// (flag.Visit — config loads after flag.Parse, so this is the only
	// reliable explicit-flag signal); 0 otherwise, so the config entry can
	// win over the flag's built-in default.
	compactionThresholdFlagValue := 0.0
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "compaction-threshold" {
			compactionThresholdFlagValue = *compactionThresholdReq
		}
	})
	compactionThreshold, compactionThresholdWarning := appconfig.ResolveCompactionScoreThreshold(appConfig, compactionThresholdFlagValue)
	if compactionThresholdWarning != "" {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", compactionThresholdWarning)
	}

	// Gate safety knobs (reference-parity semantics for the elide decision).
	// Max elide fraction: a scorer that wants to drop more than this share
	// of an output's tokens is distrusted and nothing is elided. Protected
	// floor: stacktrace and diff segments are only elided below this score.
	compactionMaxElidePercent, maxElideWarning := appconfig.ResolveCompactionMaxElidePercent(appConfig)
	if maxElideWarning != "" {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", maxElideWarning)
	}
	compactionProtectedFloorPercent, protectedFloorWarning := appconfig.ResolveCompactionProtectedFloor(appConfig)
	if protectedFloorWarning != "" {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", protectedFloorWarning)
	}
	compactionCacheEconomics, compactionCacheWarning := appconfig.ResolveCompactionCacheEconomics(appConfig)
	if compactionCacheWarning != "" {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", compactionCacheWarning)
	}

	// liveCompaction is the single source of truth for the compaction knobs from
	// here on: the history walk and the executor guard read a snapshot of it per
	// invocation and the live editor mutates it, so an edit takes effect on the
	// next walk without a restart (and, through the process-global executor hooks,
	// for every subagent). Everything it needs is a pure function of config.json
	// EXCEPT the two values below, which are the flag-aware ones — the
	// -compaction-mode override and the explicitly-passed -compaction-threshold
	// this run folded into compactionMode / compactionThreshold above — layered on
	// exactly as the -compaction-setup dispatch below layers them, so the process,
	// the plan and the menu resolve one identical snapshot.
	//
	// It is built here, after the last knob and before the setup dispatch, because
	// a holder constructed from a half-resolved config is the drift
	// compaction_plan.go exists to prevent. It is built unconditionally, including
	// for mode "off" and for a run that exits into a diagnostic, because a holder
	// with no pipeline attached is simply unwired (live.wired() says so) rather
	// than wrong, and the live editor needs a non-nil holder in every run to
	// answer "why can this not be applied now?".
	//
	// configEnv and appConfig are ARGUMENTS here rather than attach() ones for
	// exactly that reason: they describe the run, not a pipeline, and attach runs
	// only inside the pipeline block below. This line is also the ordering
	// invariant in one place — configEnv is main()'s single configenv.Detect()
	// measurement (taken above, next to LoadConfig) handed straight down, and
	// nothing the holder reads later may call Detect or LoadConfig again. So a
	// `-compaction-mode off` run has a real destination its editor can save to,
	// instead of resolving a zero Environment and claiming no config directory
	// could be resolved.
	live := newLiveCompaction(appConfig, configEnv, compactionMode, compactionThreshold)

	// --- the compaction setup flow: -compaction-assess / -compaction-setup /
	// -compaction-setup-apply (and their two modifiers) ----------------------
	//
	// ONE dispatch block for all five flags, calling ONE function
	// (runCompactionSetupCLI, compaction_cli.go), so the whole flow — usage
	// errors, the single assessment, the three modes — is testable without
	// running main(). TestCompactionSetupDispatchOrderInMain pins where this
	// sits, because the position IS the behaviour:
	//
	//   - AFTER the last compaction knob is resolved, so the plan describes
	//     exactly what this command line resolves. Nothing here re-resolves or
	//     re-defaults a knob: that is the drift compaction_plan.go exists to
	//     prevent, and a plan that disagrees with the run that printed it is
	//     worse than no plan.
	//   - BEFORE, and OUTSIDE, the compaction-mode != off pipeline check below.
	//     -compaction-assess must work when mode is "off": a fresh install has
	//     nothing scored and still needs the actionable report, and the run that
	//     turned compaction off is precisely the run asking what to set it to.
	//     The pipeline is nothing this path wants anyway — an assessment reads a
	//     log file and scores nothing.
	//
	// It does not call appconfig.LoadConfig (the config was loaded above and
	// every knob came from it; the runners read their destination BY HAND so a
	// read-only assess cannot materialise the file it came to inspect), it does
	// not start the TUI, and it does not print a banner before the report —
	// -compaction-assess -compaction-assess-json is a machine-readable
	// artefact. configEnv is the single configenv.Detect() result main() already
	// measured above (Detect probes the directory with a real file, so it runs
	// exactly once per process); this path just hands that measurement down.
	//
	// The three diagnostic fields ride along even though the early check at the
	// top of main() already refused every combination that mixes them with a
	// setup flag: runCompactionSetupCLI validates the command line it is handed,
	// so this struct says what the command line WAS rather than what survived a
	// filter. Nothing prints twice — reaching this call with a conflict would
	// mean the early check had already exited.
	setupFlags := compactionSetupFlags{
		setup:               *compactionSetupReq,
		assess:              *compactionAssessReq,
		assessJSON:          *compactionAssessJSONReq,
		apply:               *compactionSetupApplyReq,
		projectConfig:       *compactionSetupProjectConfigReq,
		replayShadow:        *replayShadowReq,
		calibrateCompaction: *calibrateReq,
		checkCompaction:     *checkCompactionReq,
	}
	if setupFlags.requested() {
		// The snapshot buildPlan reads. Everything that is a pure function of
		// config comes from resolveCompactionKnobsFrom (compaction_plan.go) —
		// the SAME call the interactive `late config` menu makes, so the plan
		// and the menu cannot drift from this command line's own answers, and
		// neither can re-type a default. On top of it go ONLY the four facts a
		// config cannot supply: the mode this command line forced, the threshold
		// flag value the lines above folded into compactionThreshold, the knob
		// names flag.Visit says were passed, and whether this environment can
		// score at all. Nothing else is re-derived here, and nothing here
		// re-resolves or re-defaults a knob.
		setupResolved := resolveCompactionKnobsFrom(appConfig)
		setupResolved.mode = compactionMode           // includes the -compaction-mode flag override above
		setupResolved.threshold = compactionThreshold // includes the -compaction-threshold flag value above
		setupResolved.flagOverrides = compactionFlagOverrides()
		setupResolved.backendErr = compactionSetupBackendErr(setupResolved.backend, setupResolved.model)

		// The fit's two inputs are the SAME flags -calibrate-compaction uses,
		// and they are taken from the command line ONLY when explicitly passed:
		// unset maxLoss is math.NaN(), which is compaction.Assess' own spelling
		// for "no value" (assess.go treats NaN and anything outside [0,1] as
		// unset). It cannot be 0, because a max-loss budget of 0 is a real
		// request — "not one used segment may be elided" — and silently
		// presenting that as the default would fit against a budget nobody
		// chose. minUsed follows the engine's other rule: below 1 is unset.
		setupMaxLoss := math.NaN()
		setupMinUsed := 0
		flag.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "calibrate-max-loss":
				setupMaxLoss = *calibrateMaxLossReq
			case "calibrate-min-used":
				setupMinUsed = *calibrateMinUsedReq
			}
		})

		// runCompactionSetupCLI never calls os.Exit; main() owns the process
		// exit, so the same code path runs under a test.
		os.Exit(runCompactionSetupCLI(os.Stdout, os.Stderr, configEnv, setupFlags, setupResolved, setupMaxLoss, setupMinUsed))
	}

	// The TUI's /jev-compact-context command and auto-trigger reuse this
	// pipeline (its scoring client) and elide store; both stay nil when
	// compaction is off or no backend resolved, which disables them.
	var (
		compactionPipeline  *compaction.Pipeline
		compactionStore     *compaction.Store
		compactionShadowLog *compaction.ShadowLog
		// compactionApplyPolicy is the per-agent "may this agent's oversized
		// tool results be rewritten?" answer, installed on the executor below.
		// Declared here (not at its assignment site) because the TUI's
		// CompactionApplies flag reads it far below the pipeline block, and it
		// stays nil when no pipeline was ever built.
		compactionApplyPolicy func(string) bool
		// compactionBackend is the resolved backend behind the pipeline,
		// captured for the Step 16 startup probe; nil when compaction is
		// off, no backend resolved, or the offline scripted scorer is
		// selected (nothing to probe — there is no network to reach).
		compactionBackend *compaction.ResolvedBackend
	)
	if compactionMode != appconfig.CompactionModeOff {
		// Scoring source: the offline scripted scorer (compaction-backend
		// "offline") or, when the config entry is absent/invalid, the
		// env-resolved System One backend as before. The config entry wins:
		// an "offline" session never resolves a backend, never needs a key,
		// and never sends a request.
		compactionOffline := compactionBackendName == appconfig.CompactionBackendOffline
		compactionStale := compactionBackendName == appconfig.CompactionBackendStale
		var (
			backend   compaction.ResolvedBackend
			scoringOK bool
			// compactionBackendErr is the no-scorer reason from the resolution
			// below, kept out here so the subagent fallback can report the very
			// same failure the root's downgrade warning names.
			compactionBackendErr error
		)
		// compactionRulesOnly marks the rules-only tier: the backend is
		// unreachable and compaction-degrade chose to keep freeing space, so
		// the pipeline runs on the built-in rules scorer while the mode stays
		// "enabled". Declared here (not inside the tier block above) because
		// the pipeline builder below is what consumes it.
		compactionRulesOnly := false
		if compactionOffline || compactionStale {
			scoringOK = true
		} else {
			resolved, backendErr := compaction.ResolveBackendEnvWithModel("", compactionModel)
			compactionBackendErr = backendErr
			if backendErr != nil {
				// The scorer is unreachable. ONE tier decides this for both
				// agents: the resolution above is the single scorer serving
				// the root and its children, so the child inherits the answer
				// rather than asking for its own (see the mode block below —
				// it follows the root's FINAL mode, and in the rules-only
				// tier that mode is still "enabled", which is exactly what the
				// children get to run on).
				tier, notice := compactionTier(compactionDegrade, compactionMode, false, backendErr.Error())
				if tier == compactionTierRulesOnly {
					// compaction-degrade = "lossy": keep the mode at "enabled"
					// and put the built-in rules scorer under the pipeline.
					// NOT downgrading is the point — compactionRelocationArmed
					// below reads compactionMode, so a "shadow" downgrade would
					// disarm relocation AND skip registering the record store
					// and the expand/recall tools, losing retrieval with it.
					// compactionBackend stays nil: there is nothing to probe.
					fmt.Fprint(os.Stderr, notice)
					scoringOK = true
					compactionRulesOnly = true
				} else if compactionMode == appconfig.CompactionModeEnabled {
					// compaction-degrade = "off": relocation without a backend
					// would fail-open every oversized result (nothing ever
					// elided): warn and drop to the shadow stage per the staged
					// rollout.
					fmt.Fprintf(os.Stderr, "Warning: compaction-mode %q needs a System One backend (%v); falling back to %q\n",
						appconfig.CompactionModeEnabled, backendErr, appconfig.CompactionModeShadow)
					compactionMode = appconfig.CompactionModeShadow
				} else {
					fmt.Fprintf(os.Stderr, "Warning: compaction-mode %q has no System One backend (%v)\n",
						appconfig.CompactionModeShadow, backendErr)
				}
			} else {
				backend = resolved
				scoringOK = true

				// The pin is live and the scorer resolved for it; say so only when
				// the id looks like another gateway's namespace.
				if w := compactionModelPinningWarning(compactionModel, "", resolved.Backend.Name); w != "" {
					fmt.Fprintf(os.Stderr, "Warning: %s\n", w)
				}

			}
		}
		// An inherited child mode follows the root's FINAL mode (it may have just
		// been downgraded); an explicitly-configured one falls back on its own, so
		// it never advertises a mode it cannot honour.
		if !subagentCompactionExplicit {
			subagentCompactionMode = compactionMode
		} else if !scoringOK && subagentCompactionMode == appconfig.CompactionModeEnabled {
			fmt.Fprintf(os.Stderr, "Warning: subagent compaction mode needs a scoring backend (%v); subagents fall back to %q\n", compactionBackendErr, appconfig.CompactionModeShadow)
			subagentCompactionMode = appconfig.CompactionModeShadow
		}
		// The pipeline only exists behind usable scoring: without it every
		// decisions call would burn retries and fail-open, so this run
		// proceeds with compaction off instead (the warning above explains).
		// Offline scoring is always usable — that is the point of the demo
		// path.
		if scoringOK {
			shadowLog, shadowErr := compaction.NewShadowLog()
			if shadowErr != nil {
				// Logging is best-effort: scoring (and relocation) still
				// run without it.
				fmt.Fprintf(os.Stderr, "Warning: compaction shadow log unavailable (%v); continuing without it\n", shadowErr)
				shadowLog = nil
			}
			compactionShadowLog = shadowLog
			var pipeline *compaction.Pipeline
			if compactionStale {
				pipeline = compaction.NewStalePipeline(compaction.PipelineOptions{Shadow: shadowLog})
			} else if compactionOffline {
				// Step 18 demo path: the same segmentation, gate, pointers,
				// and store over the deterministic scripted scorer. Demos
				// and tests only — the scripted scores are content hashes,
				// not essentialness judgments, and must never become a
				// production default.
				pipeline = compaction.NewOfflinePipeline(compaction.PipelineOptions{Shadow: shadowLog})
			} else if compactionRulesOnly {
				// compaction-degrade "lossy": the backend did not resolve, so
				// the pipeline runs on the built-in rules scorer instead of
				// giving up on compaction. Same segmentation, gate, pointers
				// and store as every other path — only the judge is weaker,
				// which is why the notice above says compaction may free less
				// than usual. compactionBackend is deliberately left nil:
				// there is no endpoint for the Step 16 probe to check.
				pipeline = compaction.NewOfflinePipeline(compaction.PipelineOptions{Shadow: shadowLog})
			} else {
				compactionBackend = &backend
				pipeline = compaction.NewPipeline(backend, "", shadowLog, compaction.PipelineOptions{})
			}
			// GateConfig: the reference-parity elision safety semantics —
			// keep threshold, elide-fraction tripwire, and protected-kind
			// floors — threaded from config.json (defaults mirror the
			// reference pipeline.py). These seven locals are the authority at
			// startup: they are the warn-on-invalid resolutions this run
			// printed its warnings for, so they are layered onto the holder
			// rather than re-derived from it, and the gate then comes from
			// compactionGateFrom — the one builder the live-apply path uses
			// too, so startup and a mid-session edit cannot fork a gate.
			// KeepThreshold is the SAME resolved compactionThreshold that
			// EnableRelocation below gets — one source of truth for the
			// elision cutoff (flag > config > default); newLiveCompaction is
			// what put that flag-aware value on the snapshot, since a
			// config.json-only resolution could not know a flag outranked it.
			live.applyStartupKnobs(startupCompactionKnobs{
				gateOn:           compactionGateOn,
				protectedRoles:   compactionProtectedRoles,
				thresholds:       compactionThresholds,
				maxElide:         compactionMaxElidePercent,
				protectedFloor:   compactionProtectedFloorPercent,
				injectionPercent: compactionInjectionPercent,
				profile:          compactionProfile,
			})
			gate := compactionGateFrom(live.knobState())
			pipeline.ApplyGateConfig(gate)
			// Armed whenever EITHER agent may apply: children need the store and
			// the retrieval tools even when the root asked for shadow.
			if compactionRelocationArmed(compactionMode, subagentCompactionMode) {
				// The record store persists elided originals across
				// restarts: [[elided …]] pointers saved into a session
				// history must still resolve after `late` exits, so
				// relocation is backed by the append-only JSONL store at
				// compaction.DefaultStorePath instead of a throwaway
				// in-memory map. Open failure degrades to the in-memory
				// store — compaction keeps working, pointers merely stop
				// surviving restarts (the shadow-log warning pattern).
				store := openCompactionStore()
				// Outcomes: the expand tool attributes every expand back to
				// the record and its contributing segment ids through the
				// shadow log attached here (Step 13's false-negative
				// ledger). Nil-safe — a missing shadow log simply disables
				// outcome logging.
				store = store.WithShadowLog(compactionShadowLog)
				pipeline.EnableRelocation(store, compactionThreshold)
				// The expand tool returns relocated originals. Registered on
				// the main registry before any spawn: subagents inherit it
				// (and the same store) from the parent registry.
				sess.Registry.Register(tool.ExpandTool{Store: store, Notes: pipeline})
				// Recall (P4): the description-shaped search over the same
				// store (reference registers it only in the gate-"on"
				// mode — elided originals are exactly its subject).
				sess.Registry.Register(&tool.RecallTool{Backend: pipeline, Task: sess.CompactionTask})
				compactionStore = store
			}
			// Hand the PIPELINE-ERA handles to the holder so a live edit has
			// something to re-apply to: the pipeline (ApplyGateConfig /
			// EnableRelocation), the elide store, the root session and registry
			// (expand and recall, which children inherit at spawn), which scorer
			// is actually in force, and the startup shadow log a lazily-opened
			// store still needs. The Environment and appConfig are NOT here —
			// they belong to the run and were handed to newLiveCompaction above,
			// so a run that never reaches this line still has a destination and a
			// document to save to.
			//
			// The backend name is read off the PIPELINE, not out of
			// `compactionBackend`, because the two surfaces that print it must
			// not be able to disagree: the footer chip renders
			// pipeline.Status().Backend and the editor's compaction-backend row
			// renders what this holder was told. On the offline scripted path no
			// ResolvedBackend exists at all (compactionBackend stays nil), so
			// deriving the name from it handed the holder "" — the row then said
			// "none resolved" a few lines above a footer correctly saying
			// "offline". Status() is the same string in both cases: NewPipeline
			// stores the resolved backend's name there and NewOfflinePipeline
			// stores OfflineBackendName, and "" now means only what it has always
			// meant, nothing resolved.
			//
			// This runs before tea.NewProgram takes model by value, which is
			// what makes the holder's unlocked field writes safe: every reader
			// of these fields (the TUI loop, the bootstrap goroutine, the
			// startup probe, a history walk) starts after that point.
			// The model comes off the pipeline for the same reason the name
			// does: the scorer model row and the request bytes are one fact.
			live.attach(pipeline, compactionStore, sess, sess.Registry, pipeline.Status().Backend,
				compactionOffline, pipeline.Status().Model, compactionShadowLog)
			// expand/recall are registered only in enabled mode, and they are
			// NEVER unregistered afterwards (switching a live session to shadow
			// must not orphan the [[elided …]] pointers already written into its
			// history). So this records a fact about the process, not about the
			// current mode; a later apply re-arms idempotently instead.
			live.setToolsRegistered(compactionRelocationArmed(compactionMode, subagentCompactionMode))
			// Shared by the root agent and every subagent: ExecuteToolCalls
			// consults it for both (shadow mode scores and logs without
			// changing results).
			executor.SetToolResultCompactor(pipeline)
			// Assignment (not :=): the hoisted declaration above is the one the
			// CompactionApplies invariant reads below.
			compactionApplyPolicy = compactionApplyPolicyFor(compactionMode, subagentCompactionMode)
			executor.SetCompactionApplyPolicy(compactionApplyPolicy)
			compactionPipeline = pipeline
		}
	}
	// The mode the holder reports is the mode this process really runs at, and
	// THIS is the point where that is final: the block above may have downgraded
	// "enabled" to "shadow" because no System One backend resolved (the
	// fallback inside `if compactionMode != appconfig.CompactionModeOff`), and a
	// holder built earlier — newLiveCompaction runs before the fallback exists —
	// still carries the requested mode. Recording anything else here would make
	// the editor offer an "enabled" the pipeline cannot honour and would mark the
	// run as applying compaction when every walk is report-only. It also has to
	// sit after the attach above, which is the only writer of pipeline/store and
	// therefore the only thing deciding live.wired().
	live.setMode(compactionMode)
	// One truthful line when the two agents really do run different stages:
	// the footer's mode is the root's, and without this a split would look
	// like a single answer. Printed only on a genuine split.
	if subagentCompactionMode != compactionMode {
		fmt.Fprintf(os.Stderr, "Compaction: main %q, subagents %q\n", compactionMode, subagentCompactionMode)
	}
	// Cost honesty: this feature spends money, so it is announced at startup,
	// and only when it can actually run — no pipeline means no store means the
	// stage never fires, and printing "on" would advertise a spend that cannot
	// happen.
	if line := subagentSummaryStartupLine(subagentSummaryEnabled(appConfig) && compactionPipeline != nil,
		appConfig.ResolveSubagentSummaryPercent()); line != "" {
		fmt.Fprintf(os.Stderr, "%s", line)
	}

	// Resolve theme: --theme flag > $LATE_THEME > config.json > bundled base.
	themeID := *themeReq
	if themeID == "" {
		themeID = os.Getenv("LATE_THEME")
	}
	if themeID == "" && appConfig != nil && appConfig.Theme != "" {
		themeID = appConfig.Theme
	}
	themeBytes := tui.LateTheme
	if themeID != "" && themeID != "default" && pluginManager != nil {
		if info, err := pluginManager.GetTheme(themeID); err == nil && info != nil {
			if merged, mErr := tui.ResolveRenderTheme(info.ID, info.Glamour); mErr == nil {
				themeBytes = merged
				themeID = info.ID
				fmt.Fprintf(os.Stderr, "Applied plugin theme: %s\n", info.ID)
			} else {
				themeID = "default"
			}
		} else {
			if err != nil {
				fmt.Fprintf(os.Stderr, "Theme lookup failed for %q: %v\n", themeID, err)
			}
			themeID = "default"
		}
	} else {
		themeID = "default"
	}
	// Initialize common renderer
	renderer, _ := glamour.NewTermRenderer(
		glamour.WithStylesFromJSONBytes(themeBytes),
		glamour.WithWordWrap(80),
		glamour.WithPreservedNewLines(),
	)

	// Create root orchestrator
	// We'll add middlewares later once the program is started
	// Context-exhaustion safeguard (Phase B): install the executor's
	// programmatic compaction hook so a stream request the provider rejects
	// (or truncates) for context exhaustion is recovered in-process — the
	// executor compacts the ROOT session's history and retries the request,
	// instead of surfacing the deterministic failure to the user.
	//
	// Upstream main has no history-compaction pipeline yet (see the
	// compaction PR): there is nothing here that can shrink history, so the
	// hook is installed as a typed failure. The executor's detection, the
	// no-retry-waste classification, the finish_reason=length discriminator,
	// and the guidance surface are all live; only the automatic SHRINK is
	// inert, and the surfaced error says exactly why ("auto-compaction
	// unavailable") instead of a bare failure. The compaction PR replaces
	// this closure with one wrapping the history runner (mutating mode
	// only), and recovery starts working with no executor change.
	// Process-wide like every executor hook (root + subagents share it).
	executor.SetContextCompactor(func(ctx context.Context, req executor.ContextCompactionRequest) (executor.CompactionReport, error) {
		if req.TruncateTailToTokens > 0 && req.Session != nil {
			rep, err := req.Session.TruncateOversizedToolResults(nil, req.TruncateTailToTokens)
			return executor.CompactionReport{
				TokensSaved:       rep.TokensSaved,
				MessagesCompacted: rep.MessagesEvicted,
			}, err
		}
		return executor.CompactionReport{}, executor.ErrCompactionUnavailable
	})

	rootAgent := orchestrator.NewBaseOrchestrator(common.MainAgentID, sess, nil, 0)
	// "" here is the documented OFF switch for the subagent prompt injection.
	agent.SetProjectMemoryRoot(pmRootForRun)
	// The same FocusSet the injected block above was ranked with, so a child
	// spawned with NO ctx_files and no goal of its own still inherits what this
	// session is about instead of falling back to the undifferentiated tail. A
	// child that does name files derives its own focus per spawn in
	// internal/agent and ignores this one — the session set is the fallback, not
	// the default. Order matters only with the setter above:
	// SetProjectMemoryRoot("") clears the focus too, so the root goes in first
	// and an off run ends up with both halves off.
	agent.SetProjectMemoryFocus(pmFocusForRun)

	model := tui.NewModel(rootAgent, renderer, appConfig)
	// Advertise safe mode in the status bar for the whole session, so the
	// user always knows project code from this folder is not being run.
	model.SafeMode = safeModeActive
	model.PluginToolRegistries = []*common.ToolRegistry{subagentTools}
	if !*limitPlannerReq {
		model.PluginToolRegistries = append(model.PluginToolRegistries, sess.Registry)
	}
	model.SetActiveThemeStyles(themeBytes)
	if themeID != "" {
		model.SelectedTheme = themeID
	}
	model.ApplyOrchestratorModel = func(setting appconfig.ModelSetting) tea.Cmd {
		return func() tea.Msg {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			// Either both biases or none should be sent: only pass logit biases
			// if the switched model matches the configured orchestrator model.
			var bias map[string]int
			if setting.Model == resolvedClientConfig.Model {
				bias = c.LogitBias()
			}
			sess.SetClient(newModelClient(ctx, setting, *enableImagesReq, bias))
			return nil
		}
	}
	// The /model picker's sibling seam: where the one above applies a choice,
	// this one answers "what else could I choose?". internal/tui owns no HTTP
	// client — it never has, and the picker deadlocked once when work ran on the
	// Update goroutine — so the endpoint query is injected here and runs on the
	// picker's tea.Cmd. The client is THROWAWAY on purpose: the picker is asking
	// about an endpoint, not switching to it, and sess must keep the client it
	// has until the user actually saves.
	//
	// The deadline is 8s (the CLI's list-models uses 10s, plan D3: the caller
	// owns the bound because client.Config.Timeout is dead and the shared
	// http.Client is deliberately unbounded for streaming). Every failure —
	// including a panic inside the client — comes back as an error the picker
	// prints beside the configured list, which stays usable.
	model.ListEndpointModels = func(ctx context.Context, setting appconfig.ModelSetting) ([]string, error) {
		if ctx == nil {
			ctx = context.Background()
		}
		ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		probe := client.NewClient(client.Config{
			BaseURL:    setting.URL,
			APIKey:     setting.Key,
			AppVersion: common.Version,
		})
		cards, err := probe.ListModels(ctx)
		if err != nil {
			// Never (empty, nil) and never a panic: the picker distinguishes
			// "this endpoint serves nothing" from "I could not look", and the
			// sentence it prints is this error.
			return nil, err
		}
		ids := make([]string, 0, len(cards))
		for _, card := range cards {
			// card.ID is already sanitized inside the client (D4): the ids are
			// rendered in the TUI AND become a models[] entry when selected, so
			// the client's filter (unsafe characters dropped, whitespace
			// collapsed to single spaces) has to have run before this point,
			// which is why no re-cleaning happens here.
			if card.ID != "" {
				ids = append(ids, card.ID)
			}
		}
		if len(ids) == 0 {
			return nil, errors.New("endpoint advertised no usable models")
		}
		return ids, nil
	}
	// The /compaction editor's two seams into the running process — the
	// sibling of ApplyOrchestratorModel directly above. That picker is this
	// TUI's existing precedent for a surface that writes config.json AND
	// re-applies what it wrote to the live session (sess.SetClient, no
	// restart); these two are the same seam for the compaction knobs: draft
	// reads what the holder is applying right now, commit applies a draft and
	// optionally saves it. They do NOT run on the same goroutine, and the picker
	// is the precedent for that half too: draft is called inline on the TUI's
	// Update goroutine as the screen opens, while commit runs on the tea.Cmd the
	// editor's `a`/`y` returns (tui.applyCommit) — because a commit re-applies
	// the gate on the pipeline and both that status publish and the footer push
	// hand their result to p.Send, whose only reader is the Update goroutine a
	// commit would otherwise be blocking.
	//
	// `live` is never nil here — newLiveCompaction builds the holder
	// unconditionally, before the pipeline block — so these method values are
	// always valid, and a run that wired no pipeline answers with refusals
	// rather than panicking (the holder's own nil-safety is a second layer, not
	// the reason).
	model.CompactionLiveSnapshot = live.draft
	model.CommitCompaction = live.commit

	// The subagent roster for the /subagents view: upstream's picker surface,
	// fed by the fork's discovered registry (project + user + built-in specs).
	subagentSpecs := subagentRegistry.All()
	tuiSubagents := make([]tui.SubagentEntry, 0, len(subagentSpecs))
	for _, spec := range subagentSpecs {
		tuiSubagents = append(tuiSubagents, tui.SubagentEntry{
			Name:            spec.Name,
			Description:     spec.Description,
			Source:          string(spec.Source),
			SourcePath:      spec.SourcePath,
			Async:           spec.Async,
			MaxTurns:        spec.MaxTurns,
			Model:           spec.Model,
			Tools:           spec.Tools,
			ToolsSpecified:  spec.ToolsSpecified,
			DisallowedTools: spec.DisallowedTools,
			SystemPrompt:    spec.SystemPrompt,
			BuiltIn:         spec.BuiltIn,
		})
	}
	model.SetSubagents(tuiSubagents)
	model.DefaultSubagentModel = resolvedSubagentConfig.Model

	if appConfig != nil {
		if setting, ok := appConfig.GetModelForAgent("orchestrator"); ok {
			model.ModelName = setting.Model
		} else {
			model.ModelName = resolvedOpenAIConfig.Model
		}
	} else {
		model.ModelName = resolvedOpenAIConfig.Model
	}
	model.SubagentInfo = model.FormatSubagentInfo()

	// Register plugin command handler + message hook into the TUI.
	if pluginManager != nil {
		if pluginManager.HasMessageSendHooks() {
			model.MessageHook = func(text string) string {
				return pluginManager.HookedMessage(context.Background(), text)
			}
		}
		model.CommandHandler = pluginManager.HandleCommand
	}

	// Compaction facts: the one authoritative copy of the numbers the footer's
	// jev chip renders (tui.CompactionFacts). cmd/late owns them outright —
	// internal/tui never accumulates and never calls into internal/compaction
	// (whose cheap-looking accessors decode whole files under a mutex), so
	// every value the bar shows is pushed from here: the seed below, the
	// pipeline status sink, the shadow tally tick, and the shared history
	// runner's wrapper.
	//
	// compactionPush is the same local-var indirection diagSink uses (declared
	// just below, assigned once the program exists): the runner, the seed and
	// the wrappers are wired long before tea.NewProgram is called, so p.Send
	// cannot be captured where those closures are built — only assigned later
	// and read through this variable when they fire. The write is ordered
	// before every goroutine that can read it (the TUI loop, the bootstrap
	// goroutine, the startup probe), exactly like diagSink's.
	var compactionPush func(tui.CompactionFacts)
	// compactionNoticePush is the same indirection for the transcript notices: the
	// executor's compaction hook is installed long before tea.NewProgram exists (it
	// must be in place before SetContextCompactor, so no pass can be missed), so it
	// reads this variable when a pass fires rather than capturing a p that does not
	// exist yet. nil until p does — hence the guard in the hook below, which is what
	// keeps a run with no attached program (or a pass during bootstrap) from
	// panicking on a nil program.
	var compactionNoticePush func(common.CompactionNotice)
	// compactionFactsMu guards the facts value alone. Runs finish on executor
	// or TUI goroutines, the pipeline's status sink fires on whichever
	// goroutine tripped it, and the shadow tick has its own, so the value
	// needs a lock even though its only consumer (the TUI) is single-celled.
	var compactionFactsMu sync.Mutex
	var compactionFacts tui.CompactionFacts
	// pushCompaction applies mut, snapshots the WHOLE value under the lock,
	// and delivers the copy AFTER releasing it: the real sink re-enters the
	// program through p.Send, and holding a lock across a UI send is how a
	// push triggered from inside another push self-deadlocks (the pipeline's
	// own publishStatus discipline, mirrored here).
	pushCompaction := func(mut func(*tui.CompactionFacts)) {
		compactionFactsMu.Lock()
		mut(&compactionFacts)
		snapshot := compactionFacts
		compactionFactsMu.Unlock()
		if compactionPush != nil {
			compactionPush(snapshot)
		}
	}
	// The holder needs the very same push so commit() can refresh the footer's
	// Mode row, and it cannot be handed one where the holder is built: the
	// live.attach call sits far above in the pipeline block, and pushCompaction
	// does not exist until here — so it is assigned now and read through the
	// field, exactly like the compactionPush indirection above. The write is
	// ordered before every goroutine that can read it: l.push is read only by
	// commit(), which runs on the command goroutine a commit key returns
	// (tui.applyCommit), and that command cannot exist until the TUI can submit a
	// message — which is after this assignment, and after tea.NewProgram below.
	live.setPush(pushCompaction)
	executor.SetHandoffPercentProvider(live.handoffPercentValue)
	// Same route for the minimum-freed floor: the guard asks the holder per
	// pass, so no second copy of the config value exists anywhere to drift.
	executor.SetMinFreedPercentProvider(live.minFreedPercentValue)
	executor.SetSubagentHandoffHook(func(_ string) {
		pushCompaction(func(f *tui.CompactionFacts) { f.Handoffs++ })
	})
	// Every compaction the guard mediates also gets a line in the transcript, in
	// its own colour (internal/tui renders common.CompactionNotice verbatim — the
	// view never computes anything, and never imports the executor). Installed
	// HERE, before SetContextCompactor below, so there is no window in which a pass
	// can run with no reporter attached; the executor emits from inside
	// runContextCompaction, so pre-flight, reactive, the root's Stage 3B and every
	// subagent all report exactly once, with no call site to remember.
	//
	// It sends rather than pushes-through-pushCompaction: the footer's counters and
	// the transcript's line are different state on different cadences (one is a
	// since-launch tally, the other an append), and the notice must not be subject
	// to the facts mutex — p.Send is the same unbuffered hand-off the facts push
	// makes, and holding a lock across it is the self-deadlock pushCompaction's
	// contract exists to avoid.
	executor.SetCompactionNoticeHook(func(n common.CompactionNotice) {
		if compactionNoticePush != nil {
			compactionNoticePush(n)
		}
	})

	// History compaction for /jev-compact-context + the auto-trigger: the
	// session's CompactContext shares the pipeline's scoring client and its
	// elide-id space (the same store the expand tool reads). Shadow mode
	// reports without mutating; enabled mode persists the compacted history.
	if compactionPipeline != nil {
		if compactionStore == nil {
			// Shadow mode: the history walk still mints pointer ids for its
			// honest report, so it needs a store even though nothing is
			// applied; a fresh one keeps those ids out of the (absent)
			// expand tool's id space.
			compactionStore = compaction.NewStore()
		}
		isProtectedRole := func(callID string) bool {
			knobs := live.knobState()
			if !knobs.profile {
				return false
			}
			rolesForProtect := knobs.protectedRoles
			if len(rolesForProtect) == 0 {
				rolesForProtect = []string{"change_site"}
			}
			return compactionPipeline.IsProtectedRoleForCall(callID, rolesForProtect, 0.3)
		}
		staleOnly := compactionPipeline.IsStaleOnly()
		outdatedFn := func(callID string) string {
			return compactionPipeline.OutdatedReason(callID, true)
		}
		// Per-agent report-only answer for the history walk, built from the two
		// modes that are FINAL here (subagentCompactionMode has already followed or
		// fallen back with the root inside the pipeline block above). When the two
		// modes are equal — every run that sets no subagent-compaction-mode, and
		// every run whose child inherited the root — it answers the holder's single
		// verdict for BOTH agents, which is today's behaviour exactly, live mode
		// edits included; only a real split changes anything. It is threaded to both
		// history constructors below because one pipeline serves both agents.
		// model.CompactionApplies is deliberately untouched: it stays
		// policy(MainAgentID), the ROOT's answer for the one-shot 413 recovery.
		historyShadow := historyShadowFor(live, subagentCompactionMode)
		historyRunner := newHistoryCompactionRunner(sess, compactionPipeline.HistoryScorer(), compactionStore,
			live, compactionShadowLog,
			defaultCompactionRecencyWindow, compactionPipeline.IsSuperseded, historyShadow,
			withHistoryOutdatedAndProtection(staleOnly, outdatedFn, isProtectedRole),
			withHistoryCacheEconomics(compactionCacheEconomics))
		// ONE wrapper around the ONE shared runner, and it is the wrapper —
		// not the inner runner — that every caller gets: the manual
		// /jev-compact-context command and the auto-trigger through
		// model.Compactor, the context guard through the SetContextCompactor
		// below. That is what makes the since-launch counters exact: three
		// triggers, one accumulation site, no double counting and no trigger
		// counted twice. Accumulating inside historyCompactionRunner instead
		// would tie the totals to however many closures happen to wrap it.
		compactedRunner := countCompactionRun(historyRunner, compactionStore, pushCompaction)
		model.Compactor = compactedRunner
		// Upstream's context-exhaustion safeguard (internal/executor/
		// context_guard.go) expects the compaction port to install its
		// history runner here so the executor can compact-and-retry once
		// when a provider response names the token limit (or a turn ends
		// with finish_reason=length). The executor-local CompactionReport
		// mirrors the session's; a shadow-mode run reports ShadowOnly so
		// the guard knows nothing was actually freed and surfaces the
		// guidance instead of retry-storming. This is the token-level
		// companion of the byte-level 413 one-shot below (which only fires
		// for a bare 413 whose body does not name the limit).
		//
		// It installs the session-aware runner on purpose: root and subagents
		// each pass their own session (and Emergency flag) into RunLoop's
		// safeguard so a subagent compacts its own history rather than the root's,
		// while still feeding the shared footer counters.
		executor.SetContextCompactor(newExecutorContextCompactor(
			sess,
			compactionPipeline.HistoryScorer(),
			compactionStore,
			live,
			compactionShadowLog,
			defaultCompactionRecencyWindow,
			compactionPipeline.IsSuperseded,
			pushCompaction,
			historyShadow,
			withHistoryOutdatedAndProtection(staleOnly, outdatedFn, isProtectedRole),
		))
		if compactionStore != nil {
			// Same handle as the pipeline and the expand tool: two OpenStore handles
			// on one path are unsafe (no file locking, divergent maps, colliding ids).
			// In shadow mode this may be the run's in-memory fallback handle: archives
			// stay readable through the TUI expand view for the session's life but do
			// not persist and have no expand tool. Installing it still beats declining.
			executor.SetContextElideStore(compactionStore)
		}
		// COST: one extra completion request per continuation digest, at most two per
		// subagent, sent at the worst possible moment — the subagent is already out of
		// context and would otherwise hand off and stop. Model is `summary-model`, or
		// the subagent's own model when unset. The token budget is computed from the
		// AGENT's client window, not the summary model's, so a smaller-window
		// summary-model is caught only by the provider's own rejection.
		if subagentSummaryEnabled(appConfig) {
			executor.SetSummariseCondensedProvider(func(ctx context.Context, items []executor.SummarisableItem, kind executor.SummaryKind) (executor.Summary, error) {
				if !subagentSummaryEnabled(appConfig) {
					// Per-call backstop: a live config edit can flip this mid-run and
					// this closure outlives the install decision.
					return executor.Summary{}, errors.New("continuation summaries disabled")
				}
				model := continuationSummaryModel(appConfig.SummaryModel, resolvedSubagentConfig.Model)
				chat := func(ctx context.Context, system, user string) (string, error) {
					resp, err := subagentClient.ChatCompletion(ctx, client.ChatCompletionRequest{
						Model: model,
						// One message: ChatCompletionRequest has no MaxTokens
						// field, so the cap travels in ExtraBody and the
						// summariser's system text is folded into the user turn.
						Messages:  []client.ChatMessage{{Role: "user", Content: client.TextContent(system + "\n\n" + user)}},
						ExtraBody: map[string]any{"max_tokens": continuationSummaryMaxOutputTokens},
						// Local attribution only (json:"-"). This digest runs
						// inside a process-wide summariser closure, where no
						// child session is in scope, so it gets the plain
						// subagent tag rather than a per-agent one.
						Tag: session.RequestTagSubagent,
					})
					if err != nil {
						return "", err
					}
					if len(resp.Choices) == 0 {
						return "", errors.New("continuation summary: provider returned no choices")
					}
					return resp.Choices[0].Message.Content.String(), nil
				}
				// SkipNone deliberately: the only signal visible here is whether an
				// API key is set, and an empty key is normal for local endpoints, so
				// SkipNoProvider would disable digests for exactly the users whose
				// summaries are free. A request that cannot be made errors into the
				// executor's free local digest.
				summary, skip, err := executor.Summarise(ctx, chat, items, kind,
					continuationSummaryInputBudget(subagentClient.ContextSize()), executor.SkipNone)
				if err != nil {
					return executor.Summary{}, err
				}
				if skip != executor.SkipNone {
					return executor.Summary{}, fmt.Errorf("continuation summary skipped (%s)", skip)
				}
				return summary, nil
			})
		}
		// The TUI's one-shot 413 payload-recovery compaction only fires when
		// compaction can actually shrink history: mode "enabled" (after the
		// shadow fallback above, which downgrades to shadow when the
		// backend is unavailable — compactionMode is re-read here, so the
		// fallback is honored), not shadow report-only runs.
		//
		// Ordering invariant: this assignment runs before tea.NewProgram
		// below, and the TUI can only observe a 413 after a run starts —
		// which requires a submitted message through the live program. So
		// no event can trigger the recovery before the flag is set: the
		// startup race is closed by construction, not by synchronization.
		// INVARIANT: CompactionApplies == policy(MainAgentID). Its only behavioural
		// consumer is the one-shot 413 recovery that compacts the ROOT's history, so
		// it must track the root's answer and never the child's — otherwise the gate
		// can fire a pass the policy refuses.
		model.CompactionApplies = compactionApplyPolicy != nil && compactionApplyPolicy(common.MainAgentID)
	}

	// The TUI's expand view reads the SAME *compaction.Store handle the expand
	// tool was registered against above, so hit/expand counters stay on one
	// handle: a second OpenStore here would render a listing whose counters
	// disagree with the tool's, and would let the two copies overwrite each
	// other on persist. Placement is after the block above because that block
	// is where compactionStore becomes FINAL (the real store, or the shadow-mode
	// fallback NewStore()); a nil handle is fine and is exactly what the TUI
	// renders as an honest empty listing, not as an error.
	model.ExpandStore = compactionStore

	// Seed the footer facts from values that are FINAL at this point — above
	// all compactionMode (including any enabled->shadow fallback), the store
	// size, and the pipeline's initial Status() — and copy them directly onto
	// model.Compaction before tea.NewProgram(model, ...) takes model by value.
	// That gives frame 1 the exact initial state (including "no backend" or
	// "offline") without a synchronous p.Send before p.Run().
	seedBackend := ""
	if compactionBackend != nil {
		seedBackend = compactionBackend.Backend.Name
	}
	compactionFacts = seedCompactionFacts(compactionMode, seedBackend, compactionThreshold, compactionStore, compactionPipeline)
	// The two-mode badge is a caller-side fact: seedCompactionFacts knows the
	// root's mode, and only the caller knows the child may differ. Left empty
	// when they match, which keeps the badge byte-identical for every existing
	// configuration.
	if subagentCompactionMode != "" && subagentCompactionMode != compactionMode {
		compactionFacts.SubagentMode = subagentCompactionMode
	}
	model.Compaction = compactionFacts

	// Retrieval hooks (Step 17): BaseOrchestrator runs the hook at every
	// turn start — right before that turn's stream request — so each agent
	// (root and every subagent, which each own a session) stages retrieved
	// context into its own request's work area. The hook owns its errors:
	// a failed retrieval warns once and the turn proceeds without it; the
	// next turns retry, so one flaky scoring round never disables the
	// feature for the session.
	var retrievalWarnOnce sync.Once
	var retrievalHookFor func(s *session.Session) func(context.Context)
	// diagSink reads the mid-session diagnostics sink at hook-run time: diag
	// (below, after the TUI program exists) assigns it, so closures created
	// here — before the program starts — route their warnings through the
	// live TUI instead of raw stderr. The write happens before p.Run() and
	// before any agent run can start (runs begin only when the TUI submits
	// a message), so the assignment happens-before every read. nil (CLI
	// flows, bootstrap) keeps the os.Stderr fallback.
	var diagSink func(msg string)
	// THE GUARD IS THE PIPELINE, NOT THE KNOB, AND THAT IS DELIBERATE.
	// compaction-retrieval is a live knob: the editor can turn it on in the
	// middle of a session. There is no re-registration path — SetRetrievalHook
	// is called once per orchestrator, on the root here and on each child at
	// its spawn, and nothing calls it again — so a hook that was never
	// installed cannot be added later, and gating installation on the startup
	// value made the knob inert (flipping it live changed nothing for the root
	// or for any child). So the hook is installed whenever there is a pipeline
	// to retrieve through, and the KNOB IS CHECKED PER TURN inside it
	// (live.retrievalEnabled()), which is the only place a mid-session edit can
	// still be seen: one read covers the root AND every future subagent,
	// because each child inherits this same closure. While the knob is off the
	// hook returns immediately, so the whole cost of always installing it is
	// one mutex-guarded bool read per turn.
	//
	// What the guard still rules out: a run with no pipeline (mode "off", or
	// no resolvable scorer) installs no hook at all, so InjectRetrieved is
	// never reached with nothing to score against — it is only ever called
	// through the pipeline attached here and the store that block created
	// (never a nil pair, and never on a run that has no record store).
	//
	// compactionRetrieval is therefore no longer an installation condition.
	// The resolver call in the knob block above stays because its
	// warn-on-invalid startup message is still wanted, and the VALUE this hook
	// asks about is read from the holder (newLiveCompaction →
	// resolveCompactionKnobsFrom → the same ResolveCompactionRetrieval on the
	// same config — there is no flag override for this knob), so main() keeps
	// no local for it at all.
	if compactionPipeline != nil {
		retrievalHookFor = func(s *session.Session) func(context.Context) {
			return func(ctx context.Context) {
				if !live.retrievalEnabled() {
					return
				}
				if _, err := s.InjectProactiveRecall(ctx, compactionPipeline, compactionStore); err != nil {
					retrievalWarnOnce.Do(func() {
						if diagSink != nil {
							diagSink(fmt.Sprintf("Warning: compaction retrieval skipped (%v); later turns retry\n", err))
							return
						}
						common.LogErrorf("compaction", "retrieval skipped: %v", err)
					})
				}
			}
		}
		rootAgent.SetRetrievalHook(retrievalHookFor(sess))
	}

	// The holder's diagnostics sink: the live editor opens the persistent record
	// store lazily (compaction_live_tui.go's commit, on a shadow→enabled switch
	// long after startup), and that path's warnings must reach the live TUI
	// rather than paint raw stderr over the alternate screen. The closure reads
	// the diagSink VARIABLE at call time and falls back to os.Stderr when it is
	// nil — the retrieval hook's indirection, needed here for the same reason:
	// the sink itself does not exist until the tea program does, further down.
	// The write to the holder's field is ordered before every goroutine that can
	// read it (commit() runs on the command goroutine a commit key returns, and
	// no such command exists until a message can be submitted, which is after
	// this assignment), the argument diagSink and
	// compactionPush each make for themselves.
	live.setDiag(func(msg string) {
		if diagSink != nil {
			diagSink(msg)
			return
		}
		fmt.Fprintf(os.Stderr, "%s", msg)
	})

	// Register plugin slash commands + theme catalog so plugin commands fire
	// when the user presses Enter.
	if pluginManager != nil && pluginManager.Count() > 0 {
		model.SetPluginCommands(pluginManager.PluginCommands())

		// Map plugin.ThemeInfo to tui.ThemeEntry so the /themes picker and
		// inline `/themes <name>` can resolve plugin themes at runtime.
		// Always include DefaultThemeEntry first so users can revert.
		pluginThemes := pluginManager.AllThemes()
		if len(pluginThemes) > 0 {
			entries := make([]tui.ThemeEntry, 0, len(pluginThemes)+1)
			entries = append(entries, tui.DefaultThemeEntry)
			for _, info := range pluginThemes {
				entries = append(entries, tui.ThemeEntry{
					ID:         info.ID,
					PluginName: info.PluginName,
					ThemeName:  info.ThemeName,
					Glamour:    info.Glamour,
				})
			}
			model.SetThemes(entries)
		}
	}

	// Fire OnSessionStart hooks for every enabled plugin in parallel. This
	// runs once, before the orchestrator is dispatched, so plugin scripts
	// can warm caches, register tools, or print startup announcements.
	if pluginManager != nil {
		pluginManager.CallOnSessionStartHooks()
	}

	model.ShowCWD = *showCWDReq
	model.VTECompat = vteCompat
	model.AutoSwitchViewOnSpawn = autoSwitchViewOnSpawn
	// Set ShowTodoPane BEFORE the SetSize calls below: SetSize -> updateLayout
	// reserves the side-pane width for terminals >= 85 cols and silently
	// closes the pane again below that threshold — the same guard as the
	// /todos command, without a startup toast. Users on narrow terminals
	// can open it with /todos later, which shows the standard toast. If the
	// size cannot be detected here, the initial WindowSizeMsg runs the same
	// updateLayout path.
	model.ShowTodoPane = showTodoPane
	model.TodoPaneAuto = autoOpenTodoPane
	model.LazyHistory = true

	model.PermissionMode = permissionMode

	pOpts := []tea.ProgramOption{
		tea.WithFPS(tui.FrameRate),
	}
	if w, h, err := term.GetSize(int(os.Stdout.Fd())); err == nil && w > 0 && h > 0 {
		model.SetSize(w, h)
		pOpts = append(pOpts, tea.WithWindowSize(w, h))
	} else if w, h, err := term.GetSize(int(os.Stdin.Fd())); err == nil && w > 0 && h > 0 {
		model.SetSize(w, h)
		pOpts = append(pOpts, tea.WithWindowSize(w, h))
	}

	// The initial status-bar text is either a warning about this run's config
	// (a load error, or a provenance note for a config the user cannot durably
	// write) or "" when nothing is wrong. It has to be on the model before the
	// program starts so the first paint says something true; the async
	// BootstrapStatusMsg traffic below replaces it as soon as backend discovery
	// reports. The "Starting..." placeholder lives HERE, not inside
	// initialBootstrapStatus: the same configLoadWarning value is passed to
	// runBootstrap and on to finalBootstrapStatus, which raises a 10-second
	// warning toast for any non-empty text it is given.
	if configLoadWarning != "" {
		model.BootstrapStatus = configLoadWarning
	} else {
		model.BootstrapStatus = "Starting..."
	}
	// Hand the provenance value main() measured once above to the TUI. /config
	// renders from it and from nothing else — it must not call configenv.Detect
	// itself, because Detect measures writability by creating and unlinking a
	// probe file, and a slash command the user can press at any time is the
	// last place that belongs. Assigned before tea.NewProgram takes model by
	// value, exactly like model.Compaction above.
	model.ConfigEnvironment = configEnv
	p := tea.NewProgram(model, pOpts...)

	// diag is the mid-session diagnostics sink: hook timeouts/errors, hook
	// stderr, dropped-progress-event notices, and the compaction pipeline's
	// one-time warnings (the auth-poison note, the retrieval-skip notice)
	// are delivered to the live TUI as DiagnosticMsg warning toasts instead
	// of raw fmt.Fprintf(os.Stderr, ...) writes, which paint text over the
	// alt-screen (duplicated footer rows, displaced agent-name line). The
	// trailing newline the stderr formatting carries is trimmed here so the
	// toast text is clean. Sources without a sink installed (CLI flows,
	// pre-TUI bootstrap) still fall back to os.Stderr. Every diagnostic is
	// ALSO appended to the durable critical-error log
	// (~/.local/share/late/late-errors.log): a toast disappears with the
	// terminal, the file does not — best-effort, never fails the caller.
	diag := func(msg string) {
		common.LogError("diagnostic", strings.TrimRight(msg, "\n"))
		p.Send(tui.DiagnosticMsg{Text: strings.TrimRight(msg, "\n")})
	}
	// Publish the sink to closures created before the program existed (see
	// diagSink above), and give the compaction pipeline's one-time
	// auth-poison warning the same route: it can fire mid-session (first
	// scoring call after a key is revoked) and must not paint raw stderr
	// over the alt-screen either.
	diagSink = diag
	// Same indirection, same reason, for the compaction facts: the runner
	// wrapper was built before p existed (see pushCompaction above) and reads
	// compactionPush only when a run or background transition fires. Assigning
	// it HERE — before the shadow tally tick, TUI integration goroutine, and
	// startup probe — ensures every live transition reaches p.Run().
	//
	// Initial facts (including compactionPipeline.Status()) were already seeded
	// onto model.Compaction before tea.NewProgram; never call pushCompaction /
	// p.Send synchronously on main() before p.Run(), because Bubble Tea's
	// message channel is unbuffered and blocks until p.Run() starts draining it.
	compactionPush = func(f tui.CompactionFacts) {
		p.Send(tui.CompactionStatusMsg{Facts: f})
	}
	// Same indirection, same publish point, for the transcript notices: assigned
	// before p.Run(), so the goroutines that can fire the hook (the TUI loop, a
	// subagent's RunLoop) only ever read a non-nil closure. The instant is stamped
	// HERE rather than in the executor — the executor reports the pass, the view
	// decides where to file it — and it is the same RFC3339 shape a history message's
	// timestamp carries, which is what lets the transcript interleave the line with
	// the messages around it instead of pinning it under all of them.
	compactionNoticePush = func(n common.CompactionNotice) {
		p.Send(tui.CompactionNoticeMsg{Notice: n, At: time.Now().Format(time.RFC3339)})
	}
	if compactionPipeline != nil {
		compactionPipeline.SetWarningSink(diag)
		// Live compaction state (auth-poison, relocation armed, backend down)
		// arrives as facts, never as a render-time Status() call: the sink
		// fires on a transition, on the goroutine that caused it, with no
		// pipeline lock held — which is exactly why the push here must not
		// hold compactionFactsMu across p.Send either (pushCompaction's
		// contract).
		compactionPipeline.SetStatusSink(func(st compaction.PipelineStatus) {
			pushCompaction(func(f *tui.CompactionFacts) { applyPipelineStatus(f, st, compactionThreshold) })
		})
		compactionPipeline.SetAdmissionSink(func(ev compaction.AdmissionEvent) {
			pushCompaction(func(f *tui.CompactionFacts) { applyAdmissionEvent(f, ev) })
		})
	}
	// Shadow tally tick: in shadow mode the decision counters move without
	// any run (every scored tool output appends), and SessionTally is the
	// O(1) in-memory view, so a 2s poll is the cheapest way to keep the
	// chip's "shadow·N" honest. It runs ONLY in shadow mode: in enabled mode
	// nothing moves between runs, so a tick would be an idle wakeup bought for
	// nothing. It is equally inert when the shadow log could not be opened
	// (nil) — there is then nothing to count.
	//
	// Lifetime is the program's: shadowTickDone closes when main returns —
	// i.e. after p.Run() has returned — so no goroutine outlives the TUI and
	// no ticker keeps firing once the alt-screen is gone (p.Send would be a
	// no-op by then anyway; the close is what stops the loop). Nothing here
	// writes stderr: the alt-screen owns the terminal, which is why diag
	// exists.
	if compactionShadowLog != nil && compactionMode == appconfig.CompactionModeShadow {
		shadowTickDone := make(chan struct{})
		defer close(shadowTickDone)
		go func() {
			ticker := time.NewTicker(2 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-shadowTickDone:
					return
				case <-ticker.C:
					tally := compactionShadowLog.SessionTally()
					pushCompaction(func(f *tui.CompactionFacts) {
						f.Decisions = tally.Decisions
						f.ElidedDecisions = tally.ElidedDecisions
						f.Expands = tally.Expands
						f.Hits = tally.Hits
					})
				}
			}
		}()
	}

	// toolSync serializes plugin/MCP tool-registry refreshes triggered by
	// MCP servers' own tools/list_changed notifications (wired via
	// mcpClient.OnToolsChanged below). It recomputes the full current tool/
	// command/theme set and diffs it against the last set sent to the TUI.
	toolSync := &pluginToolSync{prev: append([]string(nil), pluginToolNames...)}
	mcpClient.OnToolsChanged = func() {
		toolSync.refresh(p, mcpClient, pluginManager, enabledTools)
	}

	// bootstrapReady closes when runBootstrap's MCP connections and backend
	// discovery finish. The root orchestrator's run waits on it (inside its
	// worker goroutine) so the first request advertises tools registered
	// during bootstrap; subagent orchestrators never get the gate and never
	// wait. The --prompt path is unaffected: StartPromptMsg is sent after
	// runBootstrap returns, so the gate is already closed there.
	bootstrapReady := make(chan struct{})
	rootAgent.SetBootstrapGate(bootstrapReady)

	// Show and clear the "waiting for bootstrap" status line while the
	// first request sits on the gate. The orchestrator's own reportf
	// diagnostics surface as toasts, which the bootstrap status line
	// hides, so the waiting indication must be a status message. false
	// fires on gate close, stop, and timeout alike, and the final
	// bootstrap status (Active:false) is sent after
	// close(bootstrapReady), so the line always clears.
	rootAgent.SetBootstrapGateWaitNotifier(func(isWaiting bool) {
		if isWaiting {
			p.Send(tui.BootstrapStatusMsg{Text: bootstrapGateWaitStatusText, Active: true})
		} else {
			p.Send(tui.BootstrapStatusMsg{Text: ""}) // Active:false → clears status line
		}
	})

	// Wire TUI integration
	go func() {
		// Set messenger first
		p.Send(tui.SetMessengerMsg{Messenger: p})

		// Install the diagnostics sink now that the program is live: every
		// mid-session diagnostic source reports through the TUI instead of
		// raw stderr (see diag above). Subagent orchestrators are separate
		// instances created per spawn — the runner below installs the same
		// sink on each child.
		if pluginManager != nil {
			pluginManager.SetDiagnostics(diag)
		}
		rootAgent.SetDiagnostics(diag)
		tool.SetDiagnostics(diag)
		if len(subagentWarnings) > 0 {
			diag(fmt.Sprintf("Subagent discovery had %d warning(s): %s (run 'late subagent validate')", len(subagentWarnings), subagentWarnings[0].Message))
		}

		if resumedSessionTitle != "" {
			p.Send(tui.BootstrapStatusMsg{
				Text:   resumedSessionTitle,
				Active: false,
			})
		}

		// Create context with InputProvider
		ctx := context.WithValue(context.Background(), common.InputProviderKey, tui.NewTUIInputProvider(p))
		switch permissionMode {
		case appconfig.PermissionModeUnsupervised:
			ctx = context.WithValue(ctx, common.SkipConfirmationKey, true)
		}
		ctx = context.WithValue(ctx, common.MaxStreamRetriesKey, *maxStreamRetries)
		ctx = context.WithValue(ctx, common.LoopThresholdKey, *loopThreshold)
		rootAgent.SetContext(ctx)

		// Set middlewares (see buildMiddlewares for ordering rationale).
		rootAgent.SetMiddlewares(buildMiddlewares(pluginManager, p, sess.Registry))

		// Start forwarding events from the root agent to the TUI
		ForwardOrchestratorEvents(p, rootAgent)

		// Wait only in this background goroutine: the TUI remains usable while
		// connections and discovery finish, but --prompt needs their results.
		runBootstrap(p, mcpClient, config, c, subagentClient, sess, subagentTools, enabledTools, pluginManager, toolSync, *suppressThinkingWordsReq, *limitPlannerReq, explicitUserLogitBias, explicitSubagentLogitBias, configLoadWarning, bootstrapReady)

		if *promptReq != "" {
			p.Send(tui.StartPromptMsg(*promptReq))
		}
	}()

	// Startup compaction probe (Step 16): one cheap ScoreBatch with a single
	// small item against the resolved backend, in its own goroutine so the
	// first paint never waits for the backend. A failure never tears the
	// pipeline down — scoring is fail-open by contract and shadow mode is
	// harmless — it warns once on stderr, surfaces the reason in the status
	// bar, and, ONLY for a typed auth rejection, disables the session's
	// scoring through the same path a live 401 takes (the probe's client is
	// a throwaway, so without this the live pipeline would learn on its
	// first real scoring call against a backend that can only say 401). The
	// probe is deliberately NOT logged as a shadow decision: it is not a
	// scoring decision, and one probe line per launch would pollute the
	// replay ledger.
	if compactionPipeline != nil && compactionBackend != nil {
		probeBackend := *compactionBackend
		go runStartupCompactionProbe(context.Background(), compactionPipeline, probeBackend, func(msg any) {
			p.Send(msg)
		})
	}

	// Planner mode forces subagents on (see registerSpawnTool), so the runner
	// is built unconditionally. registerSpawnTool owns the single-vs-batch
	// choice and the enable/limit gating.
	runner := func(ctx context.Context, goal string, ctxFiles []string, agentType string) (result string, runErr error) {
		var childID string
		// journalDone is set on the paths that write their own durable record
		// (a contained child panic), so the deferred finish below cannot log the
		// same child twice with two different stories about how it ended.
		var journalDone bool
		// recovery: pairs with the subagent_started record written in
		// internal/agent/agent.go, matched by child ID. Deferred so the durable
		// record survives every exit path, including a panicking child, which
		// currently leaves no trace at all. childID stays empty when construction
		// failed — that run never emitted a start, and a Finish with an empty ID
		// would fabricate an orphan.
		defer func() {
			if rec := recover(); rec != nil {
				if childID != "" && !journalDone {
					sess.RecoverySink().SubagentFinished(childID, agentType, "", fmt.Errorf("panic: %v", rec))
				}
				panic(rec) // re-panic unwrapped: preserve existing behaviour exactly
			}
			if childID != "" && !journalDone {
				sess.RecoverySink().SubagentFinished(childID, agentType, result, runErr)
			}
		}()
		// Upstream's spec resolution: an unknown agent type is an error rather
		// than a silent built-in fallback, and a spec's own `model:` ref routes
		// through GetModelByRef when the agent type has no agent_models entry.
		spec, ok := subagentRegistry.Get(agentType)
		if !ok {
			return "", fmt.Errorf("unknown agent type: %s", agentType)
		}

		var (
			routedSetting appconfig.ModelSetting
			hasRoute      bool
		)
		if appConfig != nil {
			if setting, ok := appConfig.GetModelForAgent(agentType); ok {
				routedSetting = setting
				hasRoute = true
			} else if spec.Model != "" {
				if setting, ok := appConfig.GetModelByRef(spec.Model); ok {
					routedSetting = setting
					hasRoute = true
				}
			}
		}

		currentSubagentClient := subagentClient
		if hasRoute {
			var biasForSubagent map[string]int
			if routedSubagentGetsSubagentBias(routedSetting.Model, resolvedSubagentConfig.Model, resolvedClientConfig.Model, *suppressThinkingWordsReq) {
				biasForSubagent = subagentClient.LogitBias()
			}
			currentSubagentClient = newModelClient(ctx, routedSetting, *enableImagesReq, biasForSubagent)
			// Fork behaviour newModelClient cannot know about: a run that
			// declares context-size-tokens at the TOP level (no per-agent
			// models[] entry carrying its own window) still has to hand that
			// declared window to a routed child, or the child's predictive
			// compaction heuristic stays dark. Setting it after discovery is
			// safe — the setter marks the value explicit, which is exactly
			// what stops discovery from overwriting it.
			if _, ok := routedSetting.ContextSizeOverride(); !ok && appConfig != nil && appConfig.ContextSizeTokens > 0 {
				currentSubagentClient.SetContextSize(appConfig.ContextSizeTokens)
			}
		}

		effectiveMaxTurns := *subagentMaxTurns
		if !subagentMaxTurnsCLI && spec.MaxTurns > 0 {
			effectiveMaxTurns = spec.MaxTurns
		}

		// The ONLY spawn entry point that carries both halves of this run's
		// wiring: the fork's retrieval handles (record store, pipeline notes
		// and recall backend, so a child can expand [[elided …]] pointers) and
		// upstream's resolved spec registry + shared subagent tool registry.
		child, err := agent.NewSubagentOrchestratorWithRegistryAndOptions(
			agent.SubagentOptions{Store: compactionStore, Notes: compactionPipeline, Recall: compactionPipeline},
			currentSubagentClient,
			goal,
			ctxFiles,
			agentType,
			enabledTools,
			*injectCWDReq,
			*gemmaThinkingReq,
			effectiveMaxTurns,
			effectiveSessionID,
			saveSubagentHistories,
			rootAgent,
			p,
			subagentRegistry,
			subagentTools,
		)
		if err != nil {
			return "", err
		}
		// The child ID is minted inside the constructor and is only learnable
		// afterwards, so the deferred recovery record can only be attributed
		// from here on.
		childID = child.ID()
		child.SetMiddlewares(buildMiddlewares(pluginManager, p, child.Registry()))

		// Retrieval read side (Step 17): children get the same per-turn
		// hook as the root agent — the work-area injection is per-agent
		// session, while the record store and pipeline are shared. The
		// nil test is the only condition and it needs no knob test: the
		// closure itself asks live.retrievalEnabled() on every turn, so a
		// child spawned while the knob is OFF installs the hook and simply
		// no-ops (and one spawned after a live edit retrieves from its
		// first turn, with nothing to re-register).
		if retrievalHookFor != nil {
			if bo, ok := child.(*orchestrator.BaseOrchestrator); ok {
				bo.SetRetrievalHook(retrievalHookFor(bo.Session()))
			}
		}

		// Diagnostics sink: the child is its own BaseOrchestrator
		// instance, so without this its mid-session diagnostics would
		// fall back to raw os.Stderr and paint text over the alt-screen.
		if bo, ok := child.(*orchestrator.BaseOrchestrator); ok {
			bo.SetDiagnostics(diag)
		}

		// The guarded run: `err` keeps its meaning (the child's own failure) and
		// `res` keeps holding the child's text, so the three branches below read
		// exactly as they did before. The type assertion is the guard — a child
		// that cannot report liveness or be cancelled is run unguarded, because
		// there is nothing a watchdog could do about it.
		var res string
		var guarded stall.Result
		if handle, ok := child.(childHandle); ok {
			guarded = runChildGuarded(ctx, handle, stallPolicy, func(snap liveness.Snapshot) {
				// p.Send targets an unbuffered Bubble Tea channel whose only reader is
				// the Update goroutine; a notice that blocks would delay the next tick
				// and therefore the stop itself.
				go p.Send(tui.OrchestratorEventMsg{Event: common.StallEvent{
					ID: childID, Quiet: snap.Quiet, Phase: snap.Phase,
				}})
			})
			res, err = guarded.Output, guarded.Err
		} else {
			res, err = child.Execute("")
		}

		if guarded.Panicked {
			// Deliberately NOT re-panicked. In the batch path this closure
			// already runs on its own goroutine (internal/tool/subagent.go:374),
			// and this closure's own defer re-panics with nothing above it to
			// recover, so a panicking child there currently takes the whole
			// process down. Containing it here turns one dead child into a tool
			// result the parent can read and decide about. The durable record is
			// written now, with the panic as its error, and journalDone stops the
			// deferred finish from logging the same child a second time.
			sess.RecoverySink().SubagentFinished(childID, agentType, "", guarded.Err)
			journalDone = true
			return fmt.Sprintf("The subagent panicked and did not finish. Child id: %s\n\nPanic: %v\n\nPartial output, if any, was lost. Decide whether to re-spawn it with a narrower goal or continue without it.", childID, guarded.Err), nil
		}

		if guarded.Stopped {
			// MUST stay above the child.IsStopRequested() branch below: the
			// watchdog cancels through the child's own stop token, so that branch
			// would report an automatic stop as a user cancellation, and the
			// parent would then refuse to re-spawn work it believes a human
			// called off. Reported as a tool result with a NIL error on purpose --
			// an error here would end the parent's turn, which is exactly the
			// outcome the watchdog exists to prevent.
			out := stripStoppedByUser(guarded.Output)
			// The reason is re-derived from the policy rather than carried on the
			// result, so the wording the parent sees and the thresholds that
			// fired cannot drift apart.
			_, reason := stallPolicy.Decide(liveness.Snapshot{Quiet: guarded.Quiet, Phase: guarded.Phase})
			sess.RecoverySink().SubagentStalled(childID, agentType, reason)
			middle := "It was interrupted automatically so this run could continue."
			if guarded.Abandoned {
				middle = "The tool ignored cancellation, so the run continued without it; a trace was written to the error log."
			}
			body := "Partial output follows:\n\n" + out
			if out == "" {
				body = "It had not produced any output yet."
			}
			return fmt.Sprintf("Subagent %s stopped: no sign of life for %s while %s. %s\n\n%s\n\nDecide whether to re-spawn it with a narrower goal, continue without it, or ask the user.",
				childID, guarded.Quiet, guarded.Phase, middle, body), nil
		}

		if err != nil {
			// A child that failed after reporting something is not a child with
			// nothing to show: the partial work is the useful half, so it goes to
			// the parent as a result instead of being discarded by an error. Only
			// a child that produced nothing at all keeps the plain error return.
			if strings.TrimSpace(res) != "" {
				return fmt.Sprintf("The subagent ended with an error: %v\n\nWork it had already reported:\n\n%s", err, res), nil
			}
			return "", err
		}

		if child.IsStopRequested() {
			return fmt.Sprintf("The subagent task was explicitly cancelled by the user. Final output before cancellation:\n\n%s", res), nil
		}
		if bo, ok := child.(*orchestrator.BaseOrchestrator); ok && bo.Session().ContextHandedOff() {
			return fmt.Sprintf("Subagent %s reached its context budget (%d%%) and handed off its progress cleanly before hitting the context limit. Spawn a fresh subagent if remaining work is needed.\n\n%s",
				child.ID(), live.handoffPercentValue(), strings.TrimSpace(res)), nil
		}

		return fmt.Sprintf("The subagent successfully completed its task. Final result:\n\n%s", res), nil
	}

	registerSpawnTool(sess, *enableSubagentsReq, *limitPlannerReq, batchSpawnEnabled,
		tool.SpawnSubagentTool{Runner: runner, Subagents: subagentRegistry.All},
		tool.SpawnSubagentsTool{Runner: runner, MaxConcurrent: maxAsyncSubagents, Subagents: subagentRegistry.All})

	if _, err := p.Run(); err != nil {
		fmt.Printf("Unspecified error: %v", err)
		// Returned, not os.Exit'd, so the recovery defers above record the
		// outcome; an error exit is not a clean finish, so the journal says so.
		exitCode = 1
		return
	}
}

// compactionFlagOverrides names the compaction KNOBS this run took out of
// config.json's hands: every explicitly-passed flag whose name starts with
// "compaction-", which is the same flag.Visit signal the threshold resolution
// above uses for -compaction-threshold (flag.Parse already ran, and Visit walks
// the flags that were actually set, in lexicographic name order, so two runs of
// the same command line list the same names in the same order).
//
// The five setup/assess flags are excluded on purpose (isCompactionSetupFlagName):
// they say what the run DOES — judge the log, open the menu, write the plan,
// pick the layer — and none of them holds a value config.json holds. buildPlan
// renders one advisory per name here ("flag -X was passed on the command line,
// so it overrides config.json for this run"), so listing -compaction-assess
// would put a sentence about a flag that overrides nothing into a report whose
// whole job is to be believed.
func compactionFlagOverrides() []string {
	var names []string
	flag.Visit(func(f *flag.Flag) {
		if !strings.HasPrefix(f.Name, "compaction-") || isCompactionSetupFlagName(f.Name) {
			return
		}
		names = append(names, f.Name)
	})
	return names
}

// compactionSetupBackendErr answers, for a setup run, the question the pipeline
// block below answers for a session: is a scoring backend actually usable here?
// It mirrors that block's own branch rather than inventing a rule — with
// config.json compaction-backend "offline" nothing is resolved at all (the
// scripted scorer needs no key and no network, so there is no error to report),
// and otherwise the SAME compaction.ResolveBackendEnv("") call main() makes
// below decides.
//
// This path never reaches that later call: it exits before the pipeline block,
// and mode is deliberately not gated on `!= off` either (an "off" run is the one
// asking what to turn on). buildPlan still needs the answer, because proposing
// to persist a mode this environment cannot support would write a config the
// very next run would downgrade with a warning. The resolved backend VALUE is
// thrown away on purpose — resolving reads env vars and a key file and dials
// nothing, and an assessment names the backend the caller resolved, not a
// provider it inferred.
func compactionSetupBackendErr(backendName, model string) error {
	if backendName == appconfig.CompactionBackendOffline || backendName == appconfig.CompactionBackendStale {
		return nil
	}
	if _, err := compaction.ResolveBackendEnvWithModel("", model); err != nil {
		return err
	}
	return nil
}

// compactionCheckTimeout bounds the whole -check-compaction preflight (three
// stages of real requests against the backend, one attempt each; the offline
// backend's stages are local and finish in microseconds) and
// compactionProbeTimeout bounds the light startup probe. Generous enough for
// a slow local gateway, short enough that a dead endpoint cannot hang the
// flag or the startup path.
//
// config_menu.go's Preflight step passes compactionCheckTimeout too: the menu
// runs the SAME preflight as the flag, so it must give it the same time and
// give up on the same deadline — a step that waited longer would be a second,
// different check.
const (
	compactionCheckTimeout = 90 * time.Second
	compactionProbeTimeout = 30 * time.Second
)

// compactionPreflightReport runs the compaction preflight against the backend
// the normal startup path resolves — the same compaction.ResolveBackendEnv("")
// call the pipeline wiring makes — and returns the report TEXT plus the verdict:
// true when every stage passed. It prints nothing and touches no file: the
// report is a value, so the surfaces that can show it are the ones that decide
// how (the flag prints it to stdout and turns the verdict into an exit code,
// the config menu's Preflight step captures it into its clipped frame).
//
// A missing backend or key is stage 0's failure: the report then says what to
// configure instead of starting a run that cannot score anything. With offline
// (config.json compaction-backend "offline") the same three stages run against
// the deterministic scripted scorer instead: no backend is resolved, no key is
// consulted, no request is sent, and the stages pass by construction — the demo
// path's self-test.
//
// `timeout` bounds the whole thing and is the ONLY thing that bounds it: the
// stages send one real request each and a dead endpoint would otherwise wait on
// its own OS-level TCP patience. -check-compaction passes
// compactionCheckTimeout, and so does the menu, because a preflight that gave up
// earlier on one surface would answer a different question there.
func compactionPreflightReport(offline bool, model string, timeout time.Duration) (string, bool) {
	if offline {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		results, usage, ok := compaction.RunPreflightOffline(ctx)
		return compaction.FormatCheckReport(results, ok) + compaction.FormatUsageLine(usage), ok
	}
	backend, backendErr := compaction.ResolveBackendEnvWithModel("", model)
	if backendErr != nil {
		return compaction.FormatCheckReport(noBackendCheckResults(backendErr), false), false
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	results, usage, ok := compaction.RunPreflight(ctx, backend, "", nil)
	return compaction.FormatCheckReport(results, ok) + compaction.FormatUsageLine(usage), ok
}

// compactionPreflight is the seam onto that report, and BOTH surfaces call it:
// runCompactionCheck below, and config_menu.go's Preflight step. One seam rather
// than one per surface is what lets a test substitute the very report the flag
// prints — which is the only way to prove the menu shows what -check-compaction
// shows instead of a paraphrase of it, and to pin the verdict→exit mapping for
// the FAIL half without a backend that fails on command.
var compactionPreflight = compactionPreflightReport

// runCompactionCheck is the -check-compaction wrapper: print the report, exit 0
// when every stage passed and 1 otherwise. It adds nothing to the text — not a
// header, not a re-format — because the report is the product and its tests pin
// its bytes.
func runCompactionCheck(offline bool, model string) int {
	report, ok := compactionPreflight(offline, model, compactionCheckTimeout)
	fmt.Print(report)
	if !ok {
		return 1
	}
	return 0
}

// noBackendCheckResults builds the stage-0 failure report for a run with no
// resolved compaction backend: the three real stages cannot run without one,
// and the detail carries the guidance plus the resolver's typed reason (which
// backend was tried and what each was missing).
func noBackendCheckResults(backendErr error) []compaction.CheckResult {
	return []compaction.CheckResult{{
		Stage:  compaction.CheckStageBackend,
		OK:     false,
		Detail: fmt.Sprintf("no compaction backend configured (set the provider key or run with -compaction-mode pointing at a gateway): %v", backendErr),
	}}
}

// warnCompactionStore delivers one store-open degradation notice to `warn`, or
// to os.Stderr when `warn` is nil. It is the whole reason the store family
// below has a sink variant: inside the TUI's alternate screen a raw
// fmt.Fprintf(os.Stderr, …) paints over the display (duplicated footer rows, a
// displaced agent-name line), which is exactly what diagSink exists to prevent —
// and a caller without a sink (startup, a CLI flow, a test) must keep the
// byte-identical stderr warning it always printed.
func warnCompactionStore(warn func(string), msg string) {
	if warn != nil {
		warn(msg)
		return
	}
	fmt.Fprintf(os.Stderr, "%s", msg)
}

// openCompactionStore opens the persistent elided-record store at the
// default path (compaction.DefaultStorePath), degrading to the in-memory
// store — with a stderr warning — when the path cannot be resolved or the
// file cannot be opened. Compaction must keep working even when its
// persistence layer fails, exactly like the shadow log: the session loses
// only cross-restart pointer resolution, nothing else.
//
// Startup's call site is a plain run before the alt screen exists, so it keeps
// this stderr form; the live editor reaches for openCompactionStoreWithSink
// instead. Same body either way — this is the sink-free wrapper, not a copy.
func openCompactionStore() *compaction.Store {
	return openCompactionStoreWithSink(nil)
}

// openCompactionStoreWithSink is openCompactionStore for a caller that must not
// write stderr because the alternate screen owns the terminal: BOTH degradation
// warnings (the unresolvable path and the unopenable file) go to `warn` with the
// exact bytes the stderr write used, trailing newline included. A nil `warn`
// falls back to os.Stderr, which is what makes openCompactionStore's startup
// behaviour byte-identical rather than merely similar. The durable
// common.LogErrorf line is written in either case: a toast is ephemeral, the
// error log is not, and that file is not the screen.
func openCompactionStoreWithSink(warn func(string)) *compaction.Store {
	path, err := compaction.DefaultStorePath()
	if err != nil {
		warnCompactionStore(warn, fmt.Sprintf("Warning: compaction record store path unavailable (%v); continuing in-memory — elided originals will not survive restarts\n", err))
		common.LogErrorf("compaction-store", "record store path unavailable: %v", err)
		return compaction.NewStore()
	}
	return openCompactionStoreAtWithSink(path, warn)
}

// openCompactionStoreAt is openCompactionStore for an explicit path; split
// out so tests can exercise the degrade-to-in-memory fallback without
// touching the real user store.
func openCompactionStoreAt(path string) *compaction.Store {
	return openCompactionStoreAtWithSink(path, nil)
}

// openCompactionStoreAtWithSink is the body of the family: open the store at
// `path`, and on failure warn through `warn` (nil => os.Stderr, same bytes as
// ever) and degrade to the in-memory store.
func openCompactionStoreAtWithSink(path string, warn func(string)) *compaction.Store {
	store, err := compaction.OpenStore(path)
	if err != nil {
		warnCompactionStore(warn, fmt.Sprintf("Warning: compaction record store unavailable (%v); continuing in-memory — elided originals will not survive restarts\n", err))
		common.LogErrorf("compaction-store", "record store unavailable at %s: %v", path, err)
		return compaction.NewStore()
	}
	return store
}

// parseReplayThresholds parses a -replay-shadow value: a comma-separated
// list of keep thresholds in (0, 1], e.g. "0.10,0.35,0.50". Surrounding
// whitespace is tolerated. Empty entries, non-numeric values, and
// out-of-range thresholds are errors — the caller asked for an explicit
// replay, so silently clamping would misrepresent it.
func parseReplayThresholds(s string) ([]float64, error) {
	var out []float64
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("invalid -replay-shadow value %q: empty threshold", s)
		}
		th, err := strconv.ParseFloat(part, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid -replay-shadow threshold %q: %v", part, err)
		}
		if th <= 0 || th > 1 {
			return nil, fmt.Errorf("invalid -replay-shadow threshold %v: must be in (0, 1]", th)
		}
		out = append(out, th)
	}
	return out, nil
}

// runReplayShadow prints the replay table (one row per threshold, re-decided
// from the log's recorded scores without any scorer round trip) plus the
// false-negative rate line for the default shadow log, then returns; the
// caller exits. Strictly read-only: a missing log is reported as "nothing
// scored yet" and nothing is created — the only constructor reached,
// NewShadowLogAt, runs after a stat confirmed the file exists (its parent
// mkdir is then a no-op) and nothing appends to it.
func runReplayShadow(thresholds []float64) error {
	path, err := compaction.DefaultShadowPath()
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			fmt.Printf("No shadow log at %s — nothing scored yet (compaction modes shadow and enabled write it).\n", path)
			return nil
		}
		return err
	}
	shadowLog, err := compaction.NewShadowLogAt(path)
	if err != nil {
		return err
	}
	// ONE read for both numbers. ReplayTable and FalseNegativeRate each decoded
	// the whole log on their own, so on a log a live session is still appending
	// to the table and the rate could describe two different files; a Snapshot
	// gives the replay rows and the rate reading the same entries, and the rate
	// arrives with the counts that say whether it measured anything (its own
	// zero denominator is not a measurement — see formatReplayTable).
	snap, err := shadowLog.Snapshot()
	if err != nil {
		return err
	}
	rows := compaction.ReplayRowsFromEntries(snap.Entries, thresholds)
	ffr := compaction.FalseNegativeReadingFromEntries(snap.Entries)
	fmt.Printf("Shadow log: %s\n\n", path)
	fmt.Print(formatReplayTable(rows, ffr))
	return nil
}

// formatReplayTable renders the replay rows as an aligned table — threshold,
// kept, relocated, tokens saved, still missed — followed by the
// false-negative rate line. Split from runReplayShadow so tests can pin the
// exact rendering.
//
// The rate line is rendered by FalseNegativeReading.RateLine, which prints
// "n/a (reason)" instead of a numeric zero whenever the rate has no denominator
// or no possible numerator: in shadow mode nothing is relocated, so no expand
// can ever name a relocated segment, and "0.0%" there reads as "this threshold
// was tested and never fires" when nothing was tested at all (docs Step 3.4
// names that exact trap). A measured rate renders exactly as it always did.
func formatReplayTable(rows []compaction.ReplayRow, ffr compaction.FalseNegativeReading) string {
	var b strings.Builder
	tw := tabwriter.NewWriter(&b, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "threshold\tkept\trelocated\ttokens saved\tstill missed")
	for _, r := range rows {
		fmt.Fprintf(tw, "%.2f\t%d\t%d\t%d\t%d\n", r.Threshold, r.Kept, r.Relocated, r.TokensSaved, r.StillMissed)
	}
	tw.Flush()
	fmt.Fprintf(&b, "\n%s\n", ffr.RateLine())
	return b.String()
}

// runCalibrate is the -calibrate-compaction entry point: gather usage
// samples (an explicit JSONL file, or rebuilt from the default shadow log),
// fit thresholds to them, and print the GateConfig-shaped result. The fit
// is read-only — nothing is written anywhere.
func runCalibrate(samplesPath string, maxLoss float64, minUsed int, showCurve bool) error {
	var samples []compaction.UsageSample
	if samplesPath != "" {
		loaded, err := compaction.LoadUsageSamples(samplesPath)
		if err != nil {
			return err
		}
		samples = loaded
	} else {
		path, err := compaction.DefaultShadowPath()
		if err != nil {
			return err
		}
		if _, err := os.Stat(path); err != nil {
			if os.IsNotExist(err) {
				fmt.Printf("No shadow log at %s — nothing scored yet (compaction modes shadow and enabled write it).\n", path)
				return nil
			}
			return err
		}
		shadowLog, err := compaction.NewShadowLogAt(path)
		if err != nil {
			return err
		}
		samples, err = shadowLog.UsageSamples()
		if err != nil {
			return err
		}
	}
	if len(samples) == 0 {
		fmt.Println("No admit decisions to calibrate from — score some tool output first (compaction-mode shadow or enabled).")
		return nil
	}
	used := 0
	for _, s := range samples {
		if s.Used {
			used++
		}
	}
	fmt.Printf("Usage samples: %d segments, %d used (max loss %.0f%%, min used %d)\n\n",
		len(samples), used, maxLoss*100, minUsed)
	def, overrides, err := compaction.FitThresholds(samples, maxLoss, minUsed, nil)
	if err != nil {
		return err
	}
	if showCurve {
		sources := map[string]bool{}
		for _, s := range samples {
			sources[s.Source] = true
		}
		groups := []string{"*"}
		for g := range sources {
			groups = append(groups, g)
		}
		sort.Strings(groups[1:])
		fmt.Print(compaction.RenderCurve(samples, groups))
		fmt.Println()
	}
	out, err := json.MarshalIndent(map[string]any{"keep_threshold": def, "thresholds": overrides}, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(out))
	fmt.Println("\nPaste as config.json \"compaction-threshold\" and \"compaction-thresholds\".")
	return nil
}

// toExecutorCompactionReport maps a session history-compaction report onto
// the executor context-guard port (internal/executor/context_guard.go).
// ShadowOnly in particular must survive the trip: a report-only run frees
// nothing, and a guard that lost the flag would spend a retry round
// re-sending the identical over-limit request. Kept as a named function so
// the seam test (compaction_seam_test.go) pins the mapping directly.
//
// THREE fields decide recovery — TokensSaved, MessagesCompacted, ShadowOnly,
// the ones the guard's retry and escalation logic reads — and the rest are
// reported straight through, because the transcript's compaction line is drawn
// from this port and the guard is its only producer for the passes it mediates:
// anything dropped here is a figure the line can never print. FrozenPrefix
// stays out because it is footer display state with no place in a recovery
// contract; it reaches the footer via recordCompactionRun, which reads the
// session report directly. Any new session.CompactionReport field the
// transcript line names must be added to executor.CompactionReport AND to this
// map in the same commit — cmd/late/compaction_seam_test.go pins the mapping.
func toExecutorCompactionReport(r session.CompactionReport) executor.CompactionReport {
	return executor.CompactionReport{
		TokensSaved:       r.TokensSaved,
		MessagesCompacted: r.MessagesCompacted,
		ShadowOnly:        r.ShadowOnly,
		SegmentsElided:    r.SegmentsElided,
		TokensBefore:      r.TokensBefore,
		TokensAfter:       r.TokensAfter,
		EvictedTurns:      r.EvictedTurns,
		ArchiveID:         r.ArchiveID,
		ReasoningStripped: r.ReasoningStripped,
		ReasoningBytes:    r.ReasoningBytes,
		WriteArgsElided:   r.WriteArgsElided,
		WriteArgsBytes:    r.WriteArgsBytes,
	}
}

// toExecutorTruncationReport maps the oversized-tool-result pass onto the same
// executor port. It is its own function because that pass reports a different
// type (session.EvictionReport) and its archive id is the whole point of the
// line: "oversized tool results archived" without `expand id=` names a loss and
// hides the way back. EvictedTurns stays zero on purpose - this mechanism
// archives tool OUTPUTS, not whole turns - so the notice's Kind still comes from
// the request, and SegmentsElided stays zero because no segment walk ran.
func toExecutorTruncationReport(r session.EvictionReport) executor.CompactionReport {
	return executor.CompactionReport{
		TokensSaved:       r.TokensSaved,
		TokensBefore:      r.TokensBefore,
		TokensAfter:       r.TokensAfter,
		MessagesCompacted: r.MessagesEvicted,
		ArchiveID:         r.ArchiveID,
	}
}

// countCompactionRun wraps the ONE shared history-compaction runner so the
// footer's since-launch counters accumulate exactly once per run: the manual
// /jev-compact-context command, the auto-trigger and the executor's context
// guard are all handed THIS wrapper, so there is one accumulation site for
// three triggers — which is the only reason the numbers cannot double-count
// or miss a run (see the wiring above model.Compactor).
//
// Error-neutral by contract: the inner (report, err) is returned untouched,
// and a facts update can never fail a compaction — a display number is not
// worth losing the run the user asked for, and the executor guard's
// retry/recovery decision must see exactly what the walk reported.
//
// A shadow run counts as a Run but adds no savings: its TokensSaved is a
// would-save number, and adding would-be frees to "saved" is precisely the
// lie the chip exists to prevent. StoreSize is read from the live store
// instead of accumulated: the store is the truth about what is retrievable —
// content-addressed puts collapse duplicates, and its records outlive /new,
// which resets history but not the store. `StoreBytes` is read alongside
// `StoreSize` for the same reason — it describes what is retrievable now, not
// what a run spent. FrozenPrefix only ever moves on an
// applied run (a shadow walk advances no high-water mark), so it is
// overwritten, not added.
func recordCompactionRun(report session.CompactionReport, err error, store *compaction.Store, updateFrozenPrefix bool, push func(mut func(*tui.CompactionFacts))) {
	if push == nil {
		return
	}
	push(func(f *tui.CompactionFacts) {
		f.Runs++
		if !report.ShadowOnly {
			f.TokensSaved += report.TokensSaved
			f.SegmentsElided += report.SegmentsElided
			if store != nil {
				f.StoreSize = store.Len()
				f.StoreBytes = store.Bytes()
			}
			if updateFrozenPrefix {
				f.FrozenPrefix = report.FrozenPrefix
			}
		}
		// A tripwire is a veto the gate exercised even when it kept
		// everything: the count is the evidence that the scorer was
		// distrusted, so it accumulates in both modes.
		f.Tripwires += report.Tripwires
		f.LastRun = time.Now()
		f.LastErr = ""
		if err != nil {
			f.LastErr = err.Error()
		}
	})
}

func countCompactionRun(inner tui.CompactionRunner, store *compaction.Store, push func(mut func(*tui.CompactionFacts))) tui.CompactionRunner {
	return func(ctx context.Context) (session.CompactionReport, error) {
		report, err := inner(ctx)
		recordCompactionRun(report, err, store, true, push)
		return report, err
	}
}

// applyPipelineStatus maps the pipeline's live compaction state onto the
// footer facts. It is a function, not inline sink code, because it runs
// twice: on every transition the pipeline reports AND once right after the
// sink is installed — a poison applied before the sink existed (the startup
// probe) emits no transition of its own, so without that first push the bar
// would advertise a fail-open session as healthy until the session ended.
//
// displayThreshold exists because PipelineStatus.Threshold is the ARMED
// relocation threshold and reports 0 for a pipeline that was never armed —
// every pure shadow session — while the info bar must still show the floor
// the user actually configured (main's own resolved compactionThreshold).
func applyPipelineStatus(f *tui.CompactionFacts, st compaction.PipelineStatus, displayThreshold float64) {
	// An unnamed scorer (a pipeline built straight from a scorer, tests)
	// must not erase the name the backend resolution already established.
	if st.Backend != "" {
		f.Backend = st.Backend
	}
	f.Degraded = st.AuthDisabled || st.BackendDown
	switch {
	case st.AuthDisabled:
		// The one-shot poison toast expires; this line does not.
		f.Reason = st.AuthReason
	case st.BackendDown:
		f.Reason = "backend unavailable"
	default:
		f.Reason = ""
	}
	if st.Threshold > 0 {
		f.Threshold = st.Threshold
	} else {
		f.Threshold = displayThreshold
	}
}

// seedCompactionFacts builds the initial CompactionFacts snapshot before
// tea.NewProgram starts so the TUI renders the right compaction state on
// frame 1 without a synchronous p.Send before p.Run().
func seedCompactionFacts(mode, resolvedBackendName string, threshold float64, store *compaction.Store, pipeline *compaction.Pipeline) tui.CompactionFacts {
	if mode == "" || mode == appconfig.CompactionModeOff {
		return tui.CompactionFacts{}
	}
	if pipeline == nil {
		return tui.CompactionFacts{Mode: mode}
	}
	f := tui.CompactionFacts{
		Mode:      mode,
		Backend:   resolvedBackendName,
		Threshold: threshold,
	}
	if store != nil {
		f.StoreSize = store.Len()
		f.StoreBytes = store.Bytes()
	}
	applyPipelineStatus(&f, pipeline.Status(), threshold)
	return f
}

// applyAdmissionEvent folds one live tool-result admission pass (from the root
// agent or any subagent) into the footer facts so the status chip ("jev −Nk·M")
// and info bar reflect tool-output compaction immediately without waiting for
// a full-history compaction run.
func applyAdmissionEvent(f *tui.CompactionFacts, ev compaction.AdmissionEvent) {
	if ev.TokensSaved > 0 {
		f.TokensSaved += ev.TokensSaved
	}
	if ev.SegmentsElided > 0 {
		f.SegmentsElided += ev.SegmentsElided
	}
	if ev.StoreSize > 0 {
		f.StoreSize = ev.StoreSize
	}
	if ev.Tripwire {
		f.Tripwires++
	}
}

// historyCompactionRunner adapts the live session for the TUI's
// /jev-compact-context command and auto-trigger: each call runs one
// session.CompactContext pass — scoring history segments against the ongoing
// task with the pipeline's decision client and relocating low scorers into
// the shared elide store — and persists the mutated history the same way the
// orchestrator's own SaveHistory call sites do. Shadow runs (compaction-mode
// "shadow") compute the honest would-save report without touching history,
// so they skip persistence. threshold mirrors the pipeline's elision
// threshold so both compaction paths make the same keep/elide calls.
// shadowLog receives one "history-run" summary line per run — shadow or
// mutating, failed or clean — so runs are auditable next to the per-segment
// decisions they produced; it may be nil (logging is unavailable), and an
// append failure is a stderr warning, never a run failure. gate is the
// pipeline's GateConfig: with it the walk makes the same per-kind-floor and
// max-elide-fraction-tripwire calls the tool-output path makes (and threads
// the shadow log down for the walk's own tripwire entries); nil keeps the
// legacy flat-threshold walk (tests that pin that behavior pass nil).
// defaultCompactionRecencyWindow keeps the trailing N messages unfrozen
// after each history compaction pass so outputs that were still relevant on
// an earlier turn can be re-evaluated once later steps make them stale.
const defaultCompactionRecencyWindow = 6

// defaultExpandProtectTail keeps recent expand results inline for N messages
// before letting subsequent compaction passes relocate them again.
const defaultExpandProtectTail = 8

type historyCompactionParams struct {
	shadow              bool
	threshold           float64
	shadowLog           *compaction.ShadowLog
	gate                *compaction.GateConfig
	bypassTripwire      bool
	rewalkFrozen        bool
	recencyWindow       int
	isSuperseded        func(string) bool
	outdatedReason      func(string) string
	staleOnly           bool
	isProtectedRole     func(string) bool
	expandProtectTail   int
	stripOldReasoning   bool
	elideOldWriteArgs   bool
	allowEmergencyEvict bool
	targetPercent       int
	economics           *compaction.CacheEconomics
	contextUsagePercent int
	trigger             string
}

type historyCompactionOption func(*historyCompactionParams)

func withHistoryOutdatedAndProtection(staleOnly bool, outdatedReason func(string) string, isProtectedRole func(string) bool) historyCompactionOption {
	return func(p *historyCompactionParams) {
		p.staleOnly = staleOnly
		p.outdatedReason = outdatedReason
		p.isProtectedRole = isProtectedRole
	}
}

func withHistoryCacheEconomics(econ *compaction.CacheEconomics) historyCompactionOption {
	return func(p *historyCompactionParams) {
		p.economics = econ
	}
}

func runStartupCompactionProbe(ctx context.Context, pipeline *compaction.Pipeline, backend compaction.ResolvedBackend, send func(any)) {
	probeCtx, cancel := context.WithTimeout(ctx, compactionProbeTimeout)
	defer cancel()
	if err := compaction.ProbeBackend(probeCtx, backend, ""); err != nil {
		common.LogErrorf("compaction", "backend probe failed: %v", err)
		if send != nil {
			send(tui.BootstrapStatusMsg{
				Text:    "compaction: backend probe failed — scoring fails open",
				Warning: true,
			})
		}
		var ce *compaction.Error
		if errors.As(err, &ce) && ce.Kind == compaction.KindAuth && pipeline != nil {
			pipeline.DisableAuth(ce.Error())
		}
		return
	}
	if send != nil {
		send(tui.BootstrapStatusMsg{Text: "compaction: backend probe OK", Active: false})
	}
}

func runSessionHistoryCompaction(ctx context.Context, sess *session.Session, scorer session.HistoryScorer, store session.ElideStore, p historyCompactionParams) (session.CompactionReport, error) {
	releaseCompaction, acquired := sess.TryBeginCompaction(p.allowEmergencyEvict)
	if !acquired {
		return session.CompactionReport{}, nil
	}
	defer releaseCompaction()

	started := time.Now()
	report, err := sess.CompactContext(ctx, scorer, store, session.CompactionOptions{
		Threshold:           p.threshold,
		ShadowOnly:          p.shadow,
		Gate:                p.gate,
		ShadowLog:           p.shadowLog,
		BypassTripwire:      p.bypassTripwire,
		RewalkFrozen:        p.rewalkFrozen,
		RecencyWindow:       p.recencyWindow,
		IsSuperseded:        p.isSuperseded,
		OutdatedReason:      p.outdatedReason,
		StaleOnly:           p.staleOnly,
		IsProtectedRole:     p.isProtectedRole,
		ExpandProtectTail:   p.expandProtectTail,
		StripOldReasoning:   p.stripOldReasoning,
		ElideOldWriteArgs:   p.elideOldWriteArgs,
		Economics:           p.economics,
		ContextUsagePercent: p.contextUsagePercent,
	})
	evictedCount := 0
	archiveID := ""
	if p.allowEmergencyEvict && !p.shadow {
		needEvict := err != nil || (report.TokensSaved <= 0 && report.MessagesCompacted == 0)
		targetFree := 0
		ctxSize := 0
		if sess.Client() != nil {
			ctxSize = sess.Client().ContextSize()
		}
		evictTargetPct := 70
		if p.targetPercent > 0 && p.targetPercent < 100 {
			evictTargetPct = p.targetPercent
		}
		if ctxSize > 0 {
			if curTokens := sess.CalibratedEstimatedTokens(); curTokens > ctxSize*90/100 || (p.targetPercent > 0 && curTokens > ctxSize*p.targetPercent/100) {
				needEvict = true
				if curTokens-ctxSize*evictTargetPct/100 > targetFree {
					targetFree = curTokens - ctxSize*evictTargetPct/100
				}
			}
		}
		if needEvict {
			evRep, evErr := sess.EvictOldestTurns(store, targetFree)
			evictedCount = evRep.MessagesEvicted
			if evRep.ArchiveID != "" {
				archiveID = evRep.ArchiveID
			}
			if evRep.MessagesEvicted > 0 && evRep.TokensSaved > 0 {
				if err != nil {
					common.LogErrorf("compaction", "emergency turn eviction recovered after JEV compaction failure: %v", err)
					err = nil
				}
				if report.TokensBefore == 0 {
					report.TokensBefore = evRep.TokensBefore
				}
				report.TokensAfter = evRep.TokensAfter
				report.TokensSaved = report.TokensBefore - report.TokensAfter
				report.MessagesCompacted += evRep.MessagesEvicted
			}
			if evErr != nil {
				err = errors.Join(err, evErr)
			}
		}
		if ctxSize > 0 && sess.CalibratedEstimatedTokens() > ctxSize*90/100 {
			truncRep, truncErr := sess.TruncateOversizedToolResults(store, ctxSize*evictTargetPct/100)
			if truncRep.ArchiveID != "" {
				archiveID = truncRep.ArchiveID
			}
			if truncRep.TokensSaved > 0 {
				if err != nil && errors.Is(err, session.ErrBudgetExceeded) {
					err = nil
				}
				if report.TokensBefore == 0 {
					report.TokensBefore = truncRep.TokensBefore
				}
				report.TokensAfter = truncRep.TokensAfter
				report.TokensSaved = report.TokensBefore - report.TokensAfter
				report.MessagesCompacted += truncRep.MessagesEvicted
			}
			if truncErr != nil {
				err = errors.Join(err, truncErr)
			}
		}
		if ctxSize > 0 && sess.EstimatedTokens() > ctxSize && !errors.Is(err, session.ErrBudgetExceeded) {
			err = errors.Join(err, session.ErrBudgetExceeded)
		}
	}
	// Both fallback locals are final at this brace, so this is where they reach
	// the report. The consumer is the TUI's transcript compaction notice: it is
	// the only surface that has to be able to say "4 turns archived (expand
	// id=…)", and the eviction branch above ADDS its count into
	// MessagesCompacted, so once that fold has happened the split — and the
	// archive id the archived material went in under — is unrecoverable from the
	// report. Both branches are covered here (turn eviction and the
	// oversized-result truncation, whose archive id overwrites the first), and a
	// run that never reaches either reports the honest zeros.
	report.EvictedTurns = evictedCount
	report.ArchiveID = archiveID
	if !p.shadow {
		// The walk mutated (or partially mutated — a mid-walk scorer
		// failure leaves consistent pointers and stored originals)
		// history: persist it even when err != nil. PersistHistory reads
		// the history under historyMu (a plain session.SaveHistory of
		// sess.History raced the snapshot ticker's copy) and is
		// generation-checked; for a fully-walked session it rewrites the
		// same bytes the walk itself just persisted, and is a no-op for
		// in-memory subagents without a HistoryPath.
		if saveErr := sess.PersistHistory(); saveErr != nil {
			err = errors.Join(err, fmt.Errorf("saving compacted history: %w", saveErr))
		}
	}
	if err != nil {
		// Durable record of the failure (walk aborts, save failures):
		// the toast/TUI notice is ephemeral, the error log is not.
		// Best-effort — never fails the run.
		common.LogErrorf("compaction", "history compaction run failed (shadow=%v): %v", p.shadow, err)
	}
	if p.shadowLog != nil {
		trigger := p.trigger
		if trigger == "" {
			switch {
			case p.allowEmergencyEvict:
				trigger = "emergency"
			case p.contextUsagePercent > 0:
				trigger = "auto"
			default:
				trigger = "manual"
			}
		}
		run := compaction.RunSummary{
			Shadow:            p.shadow,
			Scanned:           report.MessagesScanned,
			Scored:            report.MessagesScored,
			Elided:            report.SegmentsElided,
			TokensBefore:      report.TokensBefore,
			TokensAfter:       report.TokensAfter,
			TokensSaved:       report.TokensSaved,
			Trigger:           trigger,
			DurationMS:        time.Since(started).Milliseconds(),
			FrozenPrefix:      sess.CompactionHighWater(),
			Evicted:           evictedCount,
			ArchiveID:         archiveID,
			ReasoningStripped: report.ReasoningStripped,
			ReasoningBytes:    report.ReasoningBytes,
			WriteArgsElided:   report.WriteArgsElided,
			WriteArgsBytes:    report.WriteArgsBytes,
		}
		if err != nil {
			run.Err = err.Error()
		}
		// Best-effort: a logging failure must never fail the compaction
		// itself, so it only surfaces via file logging.
		if appendErr := p.shadowLog.AppendRun(report.TaskHash, run); appendErr != nil {
			common.LogErrorf("compaction", "compaction run summary not logged: %v", appendErr)
		}
	}
	return report, err
}

// historyCompactionRunner is the flat-parameter form of the history walk: it
// captures shadow/threshold/gate BY VALUE, exactly as the production wiring did
// before liveCompaction existed. Nothing in a real run builds a runner this way
// — main.go uses newHistoryCompactionRunner, which reads the holder per
// invocation — and only the walk tests call it, which is what lets them pin one
// fixed mode/threshold/gate (including a nil gate, the legacy flat-threshold
// walk) without building a holder. Do not wire it into a startup path: a runner
// built here is frozen at the moment of capture and cannot see an edit.
func historyCompactionRunner(sess *session.Session, scorer session.HistoryScorer, store session.ElideStore, shadow bool, threshold float64, shadowLog *compaction.ShadowLog, gate *compaction.GateConfig) func(context.Context) (session.CompactionReport, error) {
	return func(ctx context.Context) (session.CompactionReport, error) {
		return runSessionHistoryCompaction(ctx, sess, scorer, store, historyCompactionParams{
			shadow:    shadow,
			threshold: threshold,
			shadowLog: shadowLog,
			gate:      gate,
		})
	}
}

// newHistoryCompactionRunner builds the /jev-compact-context + auto-trigger
// runner.
//
// Every knob is read from the holder PER INVOCATION, not captured at startup:
// `s := live.snapshot()` is what makes a mid-session settings edit reach the
// next walk without a restart (and, through the process-global executor hooks,
// every subagent). The old signature took `shadow bool, threshold float64,
// gate *compaction.GateConfig` and froze all three into this closure the moment
// main() returned from it.
//
// &s.gate is safe PRECISELY because s is a per-call local. session.CompactContext
// dereferences the gate for every scored segment (internal/session/compact.go
// ~:672 GateFloorFor(*opts.Gate, …) and ~:679 opts.Gate.MaxElideFraction) from
// executor goroutines, with no lock of its own — which is exactly why the shared
// *compaction.GateConfig startup used to hand out could never be mutated safely
// while a walk was in flight. live.snapshot() copies the gate out under the
// holder's mutex, so each walk owns its own immutable copy, and a live edit that
// replaces the holder's gate mid-walk is simply invisible to that walk.
//
// live *liveCompaction replaces the `shadow bool, threshold float64,
// gate *compaction.GateConfig` triple this used to capture. shadowLog stays a
// plain argument: a log HANDLE is a process resource opened once at startup (and
// nil when it could not be opened), not a knob an editor can change.
//
// shadowFor is the per-agent report-only answer built by historyShadowFor: it is
// asked which agent `sess` is (session.IsSubagent) on every call, because `live`
// only knows the ROOT's mode. nil means "no per-agent split is known" and keeps
// s.shadow for everyone, which is exactly the behaviour before the split existed
// — that is what the tests and any caller without a resolved child mode pass.
func newHistoryCompactionRunner(sess *session.Session, scorer session.HistoryScorer, store session.ElideStore, live *liveCompaction, shadowLog *compaction.ShadowLog, recencyWindow int, isSuperseded func(string) bool, shadowFor func(isSubagent bool) bool, extraOpts ...historyCompactionOption) func(context.Context) (session.CompactionReport, error) {
	return func(ctx context.Context) (session.CompactionReport, error) {
		s := live.snapshot()
		params := historyCompactionParams{
			shadow:            s.shadow,
			threshold:         s.threshold,
			shadowLog:         shadowLog,
			gate:              &s.gate, // per-call local: the holder's mutex + snapshot is what makes handing out a *GateConfig safe (the shared one was read UNGUARDED by CompactContext). VERIFIED ZERO-VS-NIL: on a path where no gate was ever set (a nil holder's snapshot) this is a pointer to a ZERO compaction.GateConfig rather than the nil the old parameter was, and it is equivalent today only because session.CompactContext normalises an unset KeepThreshold to the walk threshold and treats a 0 MaxElideFraction as a closed tripwire — a future reader of another gate field (GateOn, ProtectedRoles) would see ""/nil here instead of a nil pointer, so re-check this if that ever matters.
			recencyWindow:     recencyWindow,
			isSuperseded:      isSuperseded,
			expandProtectTail: defaultExpandProtectTail,
			stripOldReasoning: true,
			elideOldWriteArgs: true,
		}
		for _, opt := range extraOpts {
			if opt != nil {
				opt(&params)
			}
		}
		if shadowFor != nil {
			// Per-target override, last, so the configured split outranks the
			// holder's single answer (no historyCompactionOption touches shadow
			// today, so nothing here competes with it). In production `sess` is the
			// root session and this returns the holder's own verdict; a caller that
			// reuses the runner for a child gets the CHILD's verdict.
			params.shadow = shadowFor(sess.IsSubagent())
		}
		if usagePct, isAuto := session.AutoCompactionMeta(ctx); isAuto {
			params.contextUsagePercent = usagePct
			params.trigger = "auto"
		} else {
			// Cache break-even guard applies only to proactive auto-compaction,
			// never manual /jev-compact-context runs.
			params.economics = nil
			params.trigger = "manual"
		}
		return runSessionHistoryCompaction(ctx, sess, scorer, store, params)
	}
}

// newExecutorContextCompactor returns the process-wide executor safeguard
// compactor. It compacts req.Session (falling back to rootSess when nil),
// enables expand expiry, prior-turn reasoning stripping, write-arg elision,
// and — on reactive Emergency recovery — tripwire bypass, frozen re-walk, and
// last-resort oldest-turn eviction, updating the TUI footer facts while
// updating FrozenPrefix only for root.
//
// Like newHistoryCompactionRunner it reads mode/threshold/gate from the holder on
// EVERY call rather than from captured values, so one edit covers the manual
// command, the auto-trigger and this guard. &s.gate is per-call for the same
// reason documented there: CompactContext reads the gate unguarded, and a
// snapshot copy is what lets the holder be mutated at all.
//
// shadowFor is the per-agent report-only answer (historyShadowFor), asked of the
// session actually being compacted — `target`, i.e. `req.Session` or the root
// when that is nil — because this is THE process-wide hook every subagent's
// oversized history flows through, while the holder carries only the ROOT's
// mode. nil keeps s.shadow for every target, as before the split existed.
func newExecutorContextCompactor(rootSess *session.Session, scorer session.HistoryScorer, store *compaction.Store, live *liveCompaction, shadowLog *compaction.ShadowLog, recencyWindow int, isSuperseded func(string) bool, push func(mut func(*tui.CompactionFacts)), shadowFor func(isSubagent bool) bool, extraOpts ...historyCompactionOption) executor.ContextCompactor {
	return func(ctx context.Context, req executor.ContextCompactionRequest) (executor.CompactionReport, error) {
		target := req.Session
		if target == nil {
			target = rootSess
		}
		if req.TruncateTailToTokens > 0 {
			rep, err := target.TruncateOversizedToolResults(store, req.TruncateTailToTokens)
			return toExecutorTruncationReport(rep), err
		}
		s := live.snapshot()
		params := historyCompactionParams{
			shadow:              s.shadow,
			threshold:           s.threshold,
			shadowLog:           shadowLog,
			gate:                &s.gate, // per-call local — see newHistoryCompactionRunner: snapshot() is why a *GateConfig may be handed to an unguarded reader. VERIFIED ZERO-VS-NIL there and restated here: a snapshot from a holder that never had a gate hands CompactContext a pointer to a ZERO GateConfig, not the nil this parameter used to be, and it reads the same only because an unset KeepThreshold is normalised to the walk threshold and a 0 MaxElideFraction is a closed tripwire — re-check if any reader ever grows a nil-only meaning (GateOn, ProtectedRoles read ""/nil here).
			bypassTripwire:      req.Emergency,
			rewalkFrozen:        req.Emergency,
			recencyWindow:       recencyWindow,
			isSuperseded:        isSuperseded,
			expandProtectTail:   defaultExpandProtectTail,
			stripOldReasoning:   true,
			elideOldWriteArgs:   true,
			allowEmergencyEvict: req.Emergency,
			targetPercent:       req.TargetPercent,
			trigger: func() string {
				if req.Emergency {
					return "emergency"
				}
				return "proactive"
			}(),
		}
		for _, opt := range extraOpts {
			if opt != nil {
				opt(&params)
			}
		}
		if shadowFor != nil {
			// THE GAP THIS CLOSES: this hook serves the root AND every subagent,
			// and `target` is the child's own session for a child's overflow, while
			// s.shadow above is the ROOT's verdict. Ask per target so a
			// root=shadow / subagents=enabled run actually elides in the child.
			// Last, so the configured split outranks any option (none today touches
			// shadow).
			params.shadow = shadowFor(target.IsSubagent())
		}
		report, err := runSessionHistoryCompaction(ctx, target, scorer, store, params)
		recordCompactionRun(report, err, store, target == rootSess, push)
		return toExecutorCompactionReport(report), err
	}
}

// deriveEffectiveSessionID derives this run's session ID from the FINAL
// history path so resumed sessions keep their original ID. It returns ""
// for empty or unsafe results (a crafted meta file could claim an ID like
// ".."), which disables subagent history persistence for the run
// (in-memory fallback) instead of writing files outside the session folder.
func deriveEffectiveSessionID(historyPath string) string {
	id := strings.TrimSuffix(filepath.Base(historyPath), ".json")
	if id == "" || id == "." || id == ".." {
		return ""
	}
	return id
}

// bootstrapGateWaitStatusText is the status-line text the root
// orchestrator's gate-wait notifier shows while the first request waits on
// the bootstrap gate; the orchestrator clears it when the wait ends.
const bootstrapGateWaitStatusText = "Waiting for MCP servers and backend discovery to finish..."

// initialBootstrapStatus returns the WARNING-OR-ERROR text about this run's
// configuration, or "" when there is nothing to warn about. A failed app-config
// load returns the "config error: ..." warning (the error already names the
// exact config path) and outranks the provenance cases below it. With a clean
// load it reports a one-line provenance warning ONLY for the surprising
// environments — a config that is a container copy (the write succeeds and
// --rm discards it), one mounted read-only (every save fails), or a workspace
// project file that shadows the user config this run — because those are
// exactly the cases where /model, /infobar and /themes appear to work and the
// setting is then silently lost or never read again. The durable answer is
// `late config where` and the in-TUI /config view, which the user consults on
// purpose.
//
// The result has TWO consumers, which is why a healthy setup must yield "":
// main() paints it as the initial status-bar text before the program starts,
// and it is also handed to finalBootstrapStatus, which treats ANY non-empty
// text as a problem and raises a 10-second warning toast with it (prefixing it
// onto the logit-bias toast when one is queued). A provenance line therefore
// appears immediately at startup AND is repeated as a warning toast once
// discovery finishes — which is the intent for a real warning and would be
// noise for anything else. The "Starting..." placeholder belongs to the caller:
// only main() can tell "no warning" apart from "no text", and it must not
// smuggle the placeholder into a value finalBootstrapStatus reads as a problem.
func initialBootstrapStatus(loadErr error, env configenv.Environment) string {
	if loadErr != nil {
		return fmt.Sprintf("config error: %v", loadErr)
	}
	switch {
	case env.Durability == configenv.EphemeralCopy:
		// Name where the edit belongs: the project file, when it exists or its
		// directory can take one; otherwise there is nothing to write in here.
		if project, ok := env.Layer(configenv.LayerProject); ok && (env.ProjectExists || project.Writable) {
			return "config is a container copy — edits are discarded when this run ends; write " + env.ProjectPath
		}
		return "config is a container copy — edits are discarded when this run ends; edit it on the host"
	case env.Durability == configenv.ReadOnlyMount:
		msg := "config is read-only here — settings changed in this session will not persist"
		if detail := inForceConfigClause(env); detail != "" {
			return msg + "; " + detail
		}
		return msg
	case env.ProjectShadowing:
		userConf := env.LoadedPath
		if userConf == "" {
			userConf = "~/.config/late/config.json"
		}
		return fmt.Sprintf("config comes from %s; %s is not used in this run", env.ProjectPath, userConf)
	default:
		// DurableHome with nothing shadowed: NO warning. Returning any
		// placeholder here would surface as a spurious "⚠ ..." toast at the end
		// of backend discovery (see finalBootstrapStatus).
		return ""
	}
}

// inForceConfigClause returns the mechanism half of the explanation configenv
// wrote for the layer actually in force (container before user). configenv's
// explanations read "mechanism; consequence" or "mechanism, so consequence", and
// the provenance line already carries the consequence, so only the leading
// clause is quoted: the status bar paints one line and must not spend it on two
// sentences. Returns "" when no in-force layer explained itself.
func inForceConfigClause(env configenv.Environment) string {
	for _, layer := range []configenv.Layer{configenv.LayerContainer, configenv.LayerUser} {
		li, ok := env.Layer(layer)
		if !ok || !li.InForce || li.Explain == "" {
			continue
		}
		if i := strings.IndexAny(li.Explain, ";,"); i > 0 {
			return li.Explain[:i]
		}
		return li.Explain
	}
	return ""
}

func newModelClient(ctx context.Context, setting appconfig.ModelSetting, enableImages bool, logitBias map[string]int) *client.Client {
	c := client.NewClient(client.Config{
		BaseURL:      setting.URL,
		APIKey:       setting.Key,
		Model:        setting.Model,
		EnableImages: enableImages,
		LogitBias:    logitBias,
		AppVersion:   common.Version,
	})
	// An explicit context-size-tokens declaration must be applied BEFORE
	// DiscoverBackend: the setter marks the value explicit, so discovery
	// still identifies the backend but never overwrites the declared
	// window. Applied after the (harmless) constructor either way — the
	// guard inside DiscoverBackend makes the ordering race-free.
	if ctxSize, ok := setting.ContextSizeOverride(); ok {
		c.SetContextSize(ctxSize)
	}
	c.DiscoverBackend(ctx)
	return c
}

// injectSubagentsSection adds the "## Available Subagents" list (roster lines
// from FormatOrchestratorSection) to prompt. It goes where ${{SUBAGENTS}}
// sits (the built-in prompt has it); a prompt without the placeholder (a
// custom one) gets it appended. Disabled, the placeholder is removed and
// nothing is added.
func injectSubagentsSection(prompt, roster string, enabled bool) string {
	const placeholder = "${{SUBAGENTS}}"
	if !enabled {
		return strings.ReplaceAll(prompt, placeholder, "")
	}
	section := "## Available Subagents\n" + roster
	if strings.Contains(prompt, placeholder) {
		return strings.ReplaceAll(prompt, placeholder, section)
	}
	trimmed := strings.TrimRight(prompt, "\n")
	if trimmed == "" {
		return section + "\n"
	}
	return trimmed + "\n\n" + section + "\n"
}

func validateSuppressThinkingWords(suppressThinkingWords bool, orchestratorModel, subagentModel string, appConfig *appconfig.Config, subagentRegistry *subagent.Registry) error {
	if !suppressThinkingWords {
		return nil
	}
	if subagentRegistry == nil {
		builtIns, _ := subagent.BuiltInSpecs()
		subagentRegistry = subagent.NewRegistry(builtIns, nil)
	}
	// A routed subagent (agent_models entry, or a spec `model` that resolves)
	// runs its own model; only the unrouted ones fall back to the default
	// subagent model (subagentModel). This mirrors the runner's client choice.
	// Checking subagentModel unconditionally would reject routed-only setups,
	// where it is unset but never used.
	usesDefaultSubagentModel := false
	for _, sub := range subagentRegistry.All() {
		if setting, ok := appConfig.GetModelForAgent(sub.Name); ok {
			if setting.Model != orchestratorModel {
				return fmt.Errorf("subagent %q uses a different model (%q vs %q)", sub.Name, setting.Model, orchestratorModel)
			}
			continue
		}
		if appConfig != nil && sub.Model != "" {
			if setting, ok := appConfig.GetModelByRef(sub.Model); ok {
				if setting.Model != orchestratorModel {
					return fmt.Errorf("subagent %q uses a different model (%q vs %q)", sub.Name, setting.Model, orchestratorModel)
				}
				continue
			}
		}
		usesDefaultSubagentModel = true
	}
	if usesDefaultSubagentModel && orchestratorModel != subagentModel {
		return fmt.Errorf("orchestrator and subagents use different models (%q vs %q)", orchestratorModel, subagentModel)
	}
	return nil
}

// routedSubagentGetsSubagentBias reports whether a subagent routed (through
// agent_models or its spec's `model`) to routedModel inherits the subagent
// client's logit bias.
// That bias is built for the default subagent model; with
// --suppress-thinking-words it also carries the thinking-word bias,
// tokenized for the orchestrator's model, and validateSuppressThinkingWords
// guarantees every routed subagent runs that model. Matching only against
// the default subagent model would drop the bias in agent_models-only
// setups, where that model is unset.
func routedSubagentGetsSubagentBias(routedModel, defaultSubagentModel, orchestratorModel string, suppressThinkingWords bool) bool {
	if routedModel == defaultSubagentModel {
		return true
	}
	return suppressThinkingWords && routedModel == orchestratorModel
}

// buildMiddlewares assembles the tool-call middleware chain for rootAgent and subagents.
// Middlewares are applied innermost-last, so the plugin onToolCall hooks
// run FIRST (outermost), then the TUI confirmation, then the onToolResult
// hooks. Confirmation must see the arguments AFTER plugins mutated them —
// otherwise a plugin could change the arguments after the user approved
// the call.
func buildMiddlewares(pluginManager *plugin.PluginManager, p tui.Messenger, registry *common.ToolRegistry) []common.ToolMiddleware {
	mws := []common.ToolMiddleware{}
	if pluginManager != nil {
		mws = append(mws, pluginManager.BuildHookMiddlewares(func(ctx context.Context, tc client.ToolCall) bool {
			return tui.ToolRequiresConfirmation(ctx, registry, tc)
		})...)
	}
	mws = append(mws, tui.TUIConfirmMiddleware(p, registry))
	if pluginManager != nil {
		mws = append(mws, pluginManager.BuildToolResultMiddlewares()...)
	}
	return mws
}

// pluginToolSync serializes tool/command/theme refreshes sent to the TUI.
// An MCP server's own tools/list_changed notification (wired via
// mcp.Client.OnToolsChanged) can trigger it to recompute the current set.
// Without the mutex, concurrent refreshes could interleave and send a
// diff computed against a stale `prev`.
type pluginToolSync struct {
	mu   sync.Mutex
	prev []string
}

// refresh recomputes the full current tool set (MCP + inline, with
// cross-source name collisions resolved the same way as the initial
// registration in main()), plus the current plugin commands/themes, and
// sends one PluginChangeMsg diffed against the last set this synced. The
// full command/theme set is always included — never a partial message —
// so a tools-only trigger (an MCP tool list change) can't blank out
// plugin commands/themes in the TUI.
func (s *pluginToolSync) refresh(p *tea.Program, mcpClient *mcp.Client, pluginManager *plugin.PluginManager, enabledTools map[string]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	used := make(map[string]bool)
	var added []common.Tool
	for _, t := range mcpClient.GetTools() {
		if !mcpToolEnabled(t, enabledTools) {
			continue
		}
		added = append(added, t)
		used[t.Name()] = true
	}

	var cmds []string
	var entries []tui.ThemeEntry
	if pluginManager != nil {
		for _, t := range pluginManager.GetInlineTools(used) {
			if !toolEnabled(enabledTools, t.Name) {
				continue
			}
			added = append(added, pluginInlineTool{
				name:        t.Name,
				description: t.Description,
				parameters:  t.Parameters,
				runner:      t.Runner,
			})
		}

		cmds = pluginManager.PluginCommands()
		pluginThemes := pluginManager.AllThemes()
		if len(pluginThemes) > 0 {
			entries = make([]tui.ThemeEntry, 0, len(pluginThemes)+1)
			entries = append(entries, tui.DefaultThemeEntry)
			for _, info := range pluginThemes {
				entries = append(entries, tui.ThemeEntry{
					ID:         info.ID,
					PluginName: info.PluginName,
					ThemeName:  info.ThemeName,
					Glamour:    info.Glamour,
				})
			}
		}
	}

	p.Send(tui.PluginChangeMsg{
		Commands:     cmds,
		Themes:       entries,
		RemovedTools: s.prev,
		AddedTools:   added,
	})
	s.prev = s.prev[:0]
	for _, t := range added {
		s.prev = append(s.prev, t.Name())
	}
}

// mcpToolEnabled preserves raw-name settings even when the exposed MCP
// name has been sanitized, truncated, or deduplicated.
func mcpToolEnabled(t tool.Tool, enabledTools map[string]bool) bool {
	if enabled, ok := enabledTools[t.Name()]; ok {
		return enabled
	}
	if named, ok := t.(interface{ BareName() string }); ok {
		if enabled, exists := enabledTools[named.BareName()]; exists {
			return enabled
		}
	}
	return toolEnabled(enabledTools, t.Name())
}

// toolEnabled checks exact names before legacy aliases. Unknown tools
// default to enabled.
func toolEnabled(enabledTools map[string]bool, name string) bool {
	if v, ok := enabledTools[name]; ok {
		return v
	}
	if idx := strings.Index(name, "__"); idx >= 0 {
		legacy := name[:idx] + ":" + name[idx+2:]
		if v, ok := enabledTools[legacy]; ok {
			return v
		}
	}
	if v, ok := enabledTools[common.BareToolName(name)]; ok {
		return v
	}
	// Old config keys may contain punctuation removed from exposed names.
	// A disabled matching alias wins when multiple raw keys sanitize alike.
	for raw, enabled := range enabledTools {
		if !enabled && common.SanitizeToolName(raw) == common.BareToolName(name) {
			return false
		}
	}
	return true
}

func linkSkillScriptInheritance(orchestratorRegistry, subagentRegistry *tool.Registry) {
	for _, reg := range []*tool.Registry{orchestratorRegistry, subagentRegistry} {
		activate, ok := reg.Get("activate_skill").(tool.ActivateSkillTool)
		if !ok {
			continue
		}
		activate.SubagentReg = subagentRegistry
		reg.Register(activate)
	}
}

type sessionCommandResult struct {
	HistoryPath string
	Meta        *session.SessionMeta
	ShouldExit  bool
}

// validateContinueFlags enforces that at most one of --continue and
// --continue-project is passed: both select the session to resume, so
// requesting both is ambiguous. The messaging mirrors the permission-flag
// exclusivity error.
func validateContinueFlags(continueFlag, continueProjectFlag bool) error {
	if continueFlag && continueProjectFlag {
		return fmt.Errorf("continue flags are mutually exclusive; pass at most one of -continue, -continue-project")
	}
	return nil
}

// resolveContinueSession returns the session to resume for --continue: the
// most recently updated session overall, regardless of which project
// directory it was started in. It returns (nil, nil) when no sessions exist.
func resolveContinueSession() (*session.SessionMeta, error) {
	return session.GetLatestSession()
}

// resolveContinueProjectDir returns the project directory that scopes
// --continue-project: the git repository root containing the current working
// directory (so the flag also works from inside a subdirectory), or the
// working directory itself when it is not inside a git repository.
func resolveContinueProjectDir() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("determining current directory: %w", err)
	}
	if root, ok := git.RepoRoot(cwd); ok {
		return root, nil
	}
	return cwd, nil
}

// resolveContinueProjectSession returns the session to resume for
// --continue-project: the most recently updated session whose recorded
// project directory is the current project. It returns (nil, nil) when no
// matching session exists.
func resolveContinueProjectSession() (*session.SessionMeta, error) {
	projectDir, err := resolveContinueProjectDir()
	if err != nil {
		return nil, err
	}
	return session.GetLatestSessionForDir(projectDir)
}

// sessionHelpRows is the `late session` verb table. It is a package-level var
// so bare `late session`, `late session -h` and the unknown-command path all
// render the same rows rather than three hand-padded copies.
var sessionHelpRows = []helptext.Row{
	{Name: "list [-v]", Desc: "List all saved sessions (use -v for verbose/detailed view)"},
	{Name: "load <id>", Desc: "Load a session by ID (can use prefix)"},
	{Name: "delete <id>", Desc: "Delete a session by ID"},
}

// sessionHelpUsage prints the `late session` usage block. Padding, wrapping and
// the description column come from helptext.WriteRows, so the strings below are
// content only — no alignment spaces.
func sessionHelpUsage() {
	fmt.Println("Usage: late session <list|load|delete> [args...]")
	fmt.Println("")
	fmt.Println("Commands:")
	helptext.WriteRows(os.Stdout, sessionHelpRows)
}

// handleSessionCommand processes session subcommands.
func handleSessionCommand(args []string) sessionCommandResult {
	if len(args) == 0 {
		sessionHelpUsage()
		return sessionCommandResult{}
	}

	// Parse flags for specific commands
	verbose := false
	commandArgs := args

	switch args[0] {
	case "list":
		// Parse flags for list command
		fs := flag.NewFlagSet("list", flag.ContinueOnError)
		// Our own one-line usage instead of the flag package's "Usage of list:"
		// header plus PrintDefaults table: the subcommand's single -v flag does
		// not need a flag-package-shaped block, and this is the same shape the
		// error paths below print.
		fs.Usage = func() { fmt.Fprintln(fs.Output(), "Usage: late session list [-v]") }
		verbosePtr := fs.Bool("v", false, "Verbose output")
		_ = fs.Parse(args[1:])
		verbose = *verbosePtr
		commandArgs = fs.Args()
	case "load", "delete":
		// These commands don't use flags, just pass through
		// commandArgs should be args[1:] to skip the command name
		if len(args) > 1 {
			commandArgs = args[1:]
		} else {
			commandArgs = []string{}
		}
	}

	switch args[0] {
	case "list":
		handleSessionList(verbose)
		return sessionCommandResult{ShouldExit: true}
	case "load":
		if len(commandArgs) < 1 {
			fmt.Println("Error: session ID required")
			fmt.Println("Usage: late session load <id>")
			os.Exit(1)
		}
		meta := handleSessionLoad(commandArgs[0])
		return sessionCommandResult{HistoryPath: meta.HistoryPath, Meta: meta}
	case "delete":
		if len(commandArgs) < 1 {
			fmt.Println("Error: session ID required")
			fmt.Println("Usage: late session delete <id>")
			os.Exit(1)
		}
		handleSessionDelete(commandArgs[0])
		return sessionCommandResult{ShouldExit: true}
	case "-h", "--help", "help":
		// An explicit help request is an answer, not an unknown verb: print the
		// usage block and exit (the caller in main() returns on ShouldExit)
		// instead of falling through into the TUI.
		sessionHelpUsage()
		return sessionCommandResult{ShouldExit: true}
	default:
		fmt.Printf("Unknown session command: %s\n", args[0])
		handleSessionCommand([]string{})
		return sessionCommandResult{ShouldExit: true}
	}
}

// handleSessionList displays all saved sessions
func handleSessionList(verbose bool) {
	metas, err := session.ListSessions()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error listing sessions: %v\n", err)
		os.Exit(1)
	}

	if len(metas) == 0 {
		fmt.Println("No sessions found.")
		fmt.Println("")
		fmt.Println("Use 'late session load <id>' to load a saved session or start a new session with 'late'.")
		return
	}

	fmt.Println("Available sessions:")
	for _, meta := range metas {
		fmt.Print(strings.TrimSpace(session.FormatSessionDisplay(meta, verbose)) + "\n")
	}
	fmt.Println(session.FormatResumePrompt())
}

// handleSessionLoad returns metadata for the given session ID.
func handleSessionLoad(id string) *session.SessionMeta {
	meta, err := session.LoadSessionMeta(id)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error loading session: %v\n", err)
		os.Exit(1)
	}
	if meta == nil {
		fmt.Fprintf(os.Stderr, "Session not found: %s\n", id)
		fmt.Println("")
		fmt.Println("Use 'late session list' to see available sessions.")
		os.Exit(1)
	}

	fmt.Printf("Resuming session: %s (%s)\n", meta.ID, meta.Title)
	time.Sleep(500 * time.Millisecond) // Give user a moment to see what's happening
	return meta
}

// handleSessionDelete removes a session
func handleSessionDelete(id string) {
	// TODO: remove
	meta, err := session.LoadSessionMeta(id)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error loading session: %v\n", err)
		os.Exit(1)
	}
	if meta == nil {
		fmt.Fprintf(os.Stderr, "Session not found: %s\n", id)
		fmt.Println("")
		fmt.Println("Use 'late session list' to see available sessions.")
		os.Exit(1)
	}

	// Delete metadata
	sessionsDir, err := session.SessionDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error getting session directory: %v\n", err)
		os.Exit(1)
	}
	metaPath := filepath.Join(sessionsDir, meta.ID+".meta.json")
	if err := os.Remove(metaPath); err != nil {
		fmt.Fprintf(os.Stderr, "Error deleting metadata: %v\n", err)
		os.Exit(1)
	}

	// Delete history file
	if err := os.Remove(meta.HistoryPath); err != nil {
		fmt.Fprintf(os.Stderr, "Error deleting history: %v\n", err)
		os.Exit(1)
	}

	// Delete the session's subagent history folder (hierarchical layout). No-op for
	// legacy flat sessions without a folder. Non-fatal: the session itself is already
	// gone, so don't block the success message on leftover artifacts.
	if err := session.RemoveSessionFolder(meta.ID); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: Failed to delete subagent history folder: %v\n", err)
	}

	fmt.Printf("Deleted session: %s\n", meta.Title)
}

// worktreeHelpRows is the `late worktree` verb table, shared by the no-args
// usage block, the unknown-command path and `late worktree -h` so the three
// cannot drift.
var worktreeHelpRows = []helptext.Row{
	{Name: "list", Desc: "List all worktrees"},
	{Name: "create <path> [branch]", Desc: "Create a new worktree at given path (defaults to current branch)"},
	{Name: "remove <path>", Desc: "Remove a worktree"},
	{Name: "active", Desc: "Show current worktree"},
}

// worktreeHelpUsage prints the `late worktree` usage block. helptext.WriteRows
// owns the padding and the description column, so the rows above hold content
// only.
func worktreeHelpUsage() {
	fmt.Println("Usage: late worktree <command> [args...]")
	fmt.Println("")
	fmt.Println("Commands:")
	helptext.WriteRows(os.Stdout, worktreeHelpRows)
}

// handleWorktreeCommand processes worktree subcommands
// Returns: true if a valid command was handled, false otherwise
func handleWorktreeCommand(args []string) bool {
	if len(args) == 0 {
		// Returning false here is existing intended behaviour: bare
		// `late worktree` prints the usage block and carries on into the TUI.
		// Only an explicit help request (below) exits.
		worktreeHelpUsage()
		return false
	}

	switch args[0] {
	case "list":
		handleWorktreeList()
		return true
	case "create":
		if len(args) < 2 {
			fmt.Println("Error: path required for create command")
			fmt.Println("Usage: late worktree create <path> [branch]")
			return true
		}
		path := args[1]
		branch := ""
		if len(args) >= 3 {
			branch = args[2]
		}
		handleWorktreeCreate(path, branch)
		return true
	case "remove":
		if len(args) < 2 {
			fmt.Println("Error: path required for remove command")
			fmt.Println("Usage: late worktree remove <path>")
			return true
		}
		handleWorktreeRemove(args[1])
		return true
	case "active":
		handleWorktreeActive()
		return true
	case "-h", "--help", "help":
		// An explicit help request must NOT reach the TUI: returning true makes
		// the caller in main() return instead of continuing to LoadConfig and
		// starting the program.
		worktreeHelpUsage()
		return true
	default:
		fmt.Printf("Unknown worktree command: %s\n", args[0])
		worktreeHelpUsage()
		return false
	}
}

// handleWorktreeList displays all git worktrees
func handleWorktreeList() {
	worktrees, err := git.ListWorktrees()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error listing worktrees: %v\n", err)
		os.Exit(1)
	}

	if len(worktrees) == 0 {
		fmt.Println("No worktrees found.")
		return
	}

	fmt.Println("Git worktrees:")
	for _, wt := range worktrees {
		fmt.Printf("  %s", wt.Path)
		if wt.IsDetached {
			fmt.Printf(" (detached from %s)", wt.Branch)
		} else {
			fmt.Printf(" (%s)", wt.Branch)
		}
		if wt.Status != "" {
			fmt.Printf(" - %s", wt.Status)
		}
		fmt.Println()
	}
}

// handleWorktreeCreate creates a new worktree at the specified path
func handleWorktreeCreate(path string, branch string) {
	// If branch not specified, use current branch
	if branch == "" {
		cmd := exec.Command("git", "rev-parse", "--abbrev-ref", "HEAD")
		output, err := cmd.Output()
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error getting current branch: %v\n", err)
			os.Exit(1)
		}
		branch = strings.TrimSpace(string(output))
	}

	// Create the worktree
	if err := git.CreateWorktree(path, branch); err != nil {
		fmt.Fprintf(os.Stderr, "Error creating worktree: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Created worktree at %s (branch: %s)\n", path, branch)
}

// handleWorktreeRemove removes an existing worktree
func handleWorktreeRemove(path string) {
	if err := git.RemoveWorktree(path); err != nil {
		fmt.Fprintf(os.Stderr, "Error removing worktree: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Removed worktree at %s\n", path)
}

// handleWorktreeActive shows the currently active worktree
func handleWorktreeActive() {
	path, err := git.GetActiveWorktree()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error getting active worktree: %v\n", err)
		os.Exit(1)
	}

	fmt.Println(path)
}

// ForwardOrchestratorEvents is a helper that recursively forwards all events from an orchestrator
// to the Bubble Tea program.
func ForwardOrchestratorEvents(p *tea.Program, o common.Orchestrator) {
	go func() {
		for event := range o.Events() {
			p.Send(tui.OrchestratorEventMsg{Event: event})
			if added, ok := event.(common.ChildAddedEvent); ok {
				ForwardOrchestratorEvents(p, added.Child)
			}
		}
	}()
}

// buildRegistries builds the two tool registries exactly as main wires them: the
// orchestrator session registry (planner-filtered) and the shared subagent registry,
// which always keeps external, MCP, and inline plugin tools.
func buildRegistries(c *client.Client, historyPath string, history []client.ChatMessage, systemPrompt string, useTools bool, enabledTools map[string]bool, enabledExternalTools map[string]common.ExternalTool, mcpTools []tool.Tool, inlineTools []pluginInlineTool, limitPlanner bool) (*session.Session, *tool.Registry, []string) {
	// Main agent is a planner: explicitly enable planner tools and disable coding tools
	mainTools := make(map[string]bool)
	for k, v := range enabledTools {
		if limitPlanner {
			mainTools[k] = false
		} else {
			mainTools[k] = v
		}
	}
	mainTools["write_implementation_plan"] = true
	mainTools["create_todos"] = true
	mainTools["list_todos"] = true
	mainTools["finish_todo"] = true
	mainTools["write_file"] = false
	mainTools["target_edit"] = false

	subagentRegistry := tool.NewRegistry()
	executor.RegisterTools(subagentRegistry, mainTools, "Subagent")
	executor.RegisterExternalTools(subagentRegistry, enabledExternalTools)

	sess := session.New(c, historyPath, history, systemPrompt, useTools)
	executor.RegisterTools(sess.Registry, mainTools, "Orchestrator")
	if !limitPlanner {
		executor.RegisterExternalTools(sess.Registry, enabledExternalTools)
	}
	linkSkillScriptInheritance(sess.Registry, subagentRegistry)

	// Register MCP tools into the subagent registry and (outside planner mode) the
	// session registry.
	//
	// pluginToolNames records every plugin-provided tool registered here so
	// toolSync tracks the initial tool set.
	var pluginToolNames []string
	for _, t := range mcpTools {
		subagentRegistry.Register(t)
		if !limitPlanner {
			sess.Registry.Register(t)
		}
		pluginToolNames = append(pluginToolNames, t.Name())
	}

	// Register inline plugin tools the same way.
	for _, t := range inlineTools {
		subagentRegistry.Register(t)
		if !limitPlanner {
			sess.Registry.Register(t)
		}
		pluginToolNames = append(pluginToolNames, t.name)
	}

	return sess, subagentRegistry, pluginToolNames
}

// registerSpawnTool registers the spawn tool the root orchestrator gets. Planner
// mode forces subagents on, so spawn_subagent is available even when
// --enable-subagents is off.
func registerSpawnTool(sess *session.Session, enableSubagentsReq, limitPlanner, batchSpawnEnabled bool, spawnSingle tool.Tool, spawnMulti tool.Tool) {
	if !(enableSubagentsReq || limitPlanner) {
		return
	}
	spawn := spawnSingle
	if batchSpawnEnabled {
		spawn = spawnMulti
	}
	sess.Registry.Register(spawn)

	// The orchestrator has no write tools; point its bash description at the
	// spawn tool so file changes go to a subagent instead of being attempted
	// through bash first. Re-registered as a copy rather than mutated in place.
	if sh, ok := sess.Registry.Get("bash").(*tool.ShellTool); ok && !sh.HasWriteTools {
		updated := *sh
		updated.SpawnTool = spawn.Name()
		sess.Registry.Register(&updated)
	}
}

// runBootstrap runs startup work (MCP connections and LLM backend discovery)
// concurrently in the background so the TUI renders immediately. It streams live
// animated status updates into the UI and completes when all tasks finish.
func runBootstrap(p *tea.Program, mcpClient *mcp.Client, config *mcp.MCPConfig, c *client.Client, subagentClient *client.Client, sess *session.Session, subagentRegistry *tool.Registry, enabledTools map[string]bool, pluginManager *plugin.PluginManager, toolSync *pluginToolSync, suppressThinkingWords bool, limitPlanner bool, explicitUserLogitBias, explicitSubagentLogitBias map[string]int, configLoadWarning string, bootstrapReady chan struct{}) {
	var (
		wg             sync.WaitGroup
		mu             sync.Mutex
		connected      int
		failed         []string
		logitBiasToast *tui.ToastMsg
	)

	sendMsg := func(msg tea.Msg) {
		if p != nil {
			p.Send(msg)
		}
	}

	hasMCP := config != nil && len(config.McpServers) > 0

	// Initial notification inside TUI
	if hasMCP {
		sendMsg(tui.BootstrapStatusMsg{
			Text:   "Connecting MCP servers & discovering backend...",
			Active: true,
		})
	} else {
		sendMsg(tui.BootstrapStatusMsg{
			Text:   "Discovering model backend...",
			Active: true,
		})
	}

	// Task 1: MCP Server Connections (concurrent)
	if hasMCP {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = mcpClient.ConnectFromConfigConcurrent(context.Background(), config, func(r mcp.ServerConnectResult) {
				mu.Lock()
				defer mu.Unlock()
				if r.Err != nil {
					failed = append(failed, r.Name)
					sendMsg(tui.BootstrapStatusMsg{
						Text:    fmt.Sprintf("MCP %s failed: %v", r.Name, r.Err),
						Warning: true,
						Active:  true,
					})
					return
				}
				for _, a := range r.Adapters {
					if mcpToolEnabled(a, enabledTools) {
						if subagentRegistry != nil {
							subagentRegistry.Register(a)
						}
						if !limitPlanner {
							sess.Registry.Register(a)
						}
					}
				}
				if toolSync != nil {
					toolSync.refresh(p, mcpClient, pluginManager, enabledTools)
				}
				connected++
				sendMsg(tui.BootstrapStatusMsg{
					Text:   fmt.Sprintf("MCP: %s connected", r.Name),
					Active: true,
				})
			})
		}()
	}

	// Task 2: Main LLM Backend Discovery (concurrent)
	wg.Add(1)
	go func() {
		defer wg.Done()
		b := c.DiscoverBackend(context.Background())
		ctxSize := c.ContextSize()
		ctxText := ""
		if ctxSize > 0 {
			ctxText = fmt.Sprintf(" (%dk ctx)", ctxSize/1024)
		}
		sendMsg(tui.BootstrapStatusMsg{
			Text:        fmt.Sprintf("Backend: %s%s", b, ctxText),
			Active:      true,
			RefreshView: true,
		})

		if suppressThinkingWords {
			if c.IsLlamaCPP() {
				resolveCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				resolved, err := client.ResolveThinkingBiases(resolveCtx, c.BaseURL(), c.APIKey(), c.HTTPClient())
				if err != nil {
					mu.Lock()
					logitBiasToast = &tui.ToastMsg{
						Text:    "Logit bias failed: tokenize error",
						Warning: true,
					}
					mu.Unlock()
				} else {
					c.SetLogitBias(client.MergeLogitBiases(resolved, explicitUserLogitBias))
					if subagentClient != c {
						subagentClient.SetLogitBias(client.MergeLogitBiases(resolved, explicitSubagentLogitBias))
					}
					mu.Lock()
					logitBiasToast = &tui.ToastMsg{
						Text: "Applied logit biases",
					}
					mu.Unlock()
				}
			} else {
				mu.Lock()
				logitBiasToast = &tui.ToastMsg{
					Text:    "Logit bias failed: not llama.cpp",
					Warning: true,
				}
				mu.Unlock()
			}
		} else if len(explicitUserLogitBias) > 0 || len(explicitSubagentLogitBias) > 0 {
			mu.Lock()
			logitBiasToast = &tui.ToastMsg{
				Text: "Applied logit biases",
			}
			mu.Unlock()
		}
	}()

	// Task 3: Subagent LLM Backend Discovery (if distinct client)
	if subagentClient != c {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = subagentClient.DiscoverBackend(context.Background())
		}()
	}

	// Wait for all background bootstrap tasks to finish
	wg.Wait()
	close(bootstrapReady)

	// Build final summary
	mu.Lock()
	totalMCP := connected + len(failed)
	var (
		parts []string
		warn  bool
	)
	if totalMCP > 0 {
		if len(failed) == 0 {
			unit := "server"
			if totalMCP != 1 {
				unit = "servers"
			}
			parts = append(parts, fmt.Sprintf("MCP: %d %s ready", connected, unit))
		} else {
			parts = append(parts, fmt.Sprintf("MCP: %d/%d (failed: %s)", connected, totalMCP, strings.Join(failed, ", ")))
			warn = true
		}
	}

	backendType := c.Backend()
	ctxSize := c.ContextSize()
	if backendType != "" && backendType != client.BackendUnknown {
		if ctxSize > 0 {
			parts = append(parts, fmt.Sprintf("Backend: %s (%dk)", backendType, ctxSize/1024))
		} else {
			parts = append(parts, fmt.Sprintf("Backend: %s", backendType))
		}
	}
	mu.Unlock()

	summary := "Ready"
	if len(parts) > 0 {
		summary = strings.Join(parts, " • ")
	}

	sendMsg(finalBootstrapStatus(summary, warn, configLoadWarning, logitBiasToast))
}

func finalBootstrapStatus(summary string, warn bool, configLoadWarning string, logitBiasToast *tui.ToastMsg) tui.BootstrapStatusMsg {
	nextToast := logitBiasToast
	if configLoadWarning != "" {
		nextToast = &tui.ToastMsg{
			Text:     configLoadWarning,
			Warning:  true,
			Duration: 10 * time.Second,
		}
		if logitBiasToast != nil {
			nextToast.Text += " • " + logitBiasToast.Text
		}
	}
	return tui.BootstrapStatusMsg{
		Text:        summary,
		Warning:     warn,
		Active:      false,
		RefreshView: true,
		NextToast:   nextToast,
	}
}

// resolveProjectMemoryRoot decides where this run's shared project memory
// lives. ok=false means the feature is off, so every call site skips its
// injection rather than half-enabling it. When on, projectmem.Root walks up
// from the working directory and falls back to that directory itself, so
// there is no "on but nowhere to write" state.
func resolveProjectMemoryRoot(enabled bool) (string, bool) {
	if !enabled {
		return "", false
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", false
	}
	return projectmem.Root(cwd), true
}

// planFileName is the file write_implementation_plan writes: the orchestrator
// prompt (internal/assets/prompts/instruction-orchestrator.md) tells the agent
// to save its plan to ${{CWD}}/implementation_plan.md, so a session that has
// planned anything at all has a file with this name next to it. It is the one
// artifact a planning run is guaranteed to be about, which makes it worth a
// focus path even on a run started without -prompt.
const planFileName = "implementation_plan.md"

// memoryDirtyPathCap is how many dirty files runMemoryFocus asks git for.
//
// It is small on purpose, because it is a cap on a HINT. projectmem keeps the
// FIRST retrieveMaxFocusPaths (32) focus paths, so this budget plus the plan
// file's has to leave room for it — asking for 32 here would let a big working
// tree push the one artifact a planning run is guaranteed to be about out of the
// set that ranks the injected block. Appending dirty paths AFTER the plan-file
// candidate (rather than before) is the other half of the same protection: the
// order, not just the number, is what keeps the plan file in.
const memoryDirtyPathCap = 16

// runMemoryFocus derives this run's ambient retrieval focus from what is
// cheaply available at the injection point in main():
//
//   - the plan file's NAME (never its body) when it exists — one os.Stat, no
//     read, so no plan-sized blob of prose is tokenised into the query;
//   - the dirty files of the project, from git (see memoryDirtyPaths): the
//     working tree's own statement of what is in play, which the plan file and
//     the prompt cannot make up for on a run started without either;
//   - the user's initial prompt, when the process was handed one by -prompt.
//
// WHAT IT COSTS: at most ONE `git status` subprocess, bounded by internal/git's
// own deadline (750 ms plus a 250 ms pipe grace), and it is not spent on a
// project that cannot answer anything — memoryDirtyPaths skips the spawn
// entirely when the memory log is missing or empty, so a fresh project pays no
// git at all. Everything else here is a single os.Stat per candidate.
//
// Every failure path lands on the same place: the zero `FocusSet`. git.DirtyPaths
// returns nil for any failure (not a repo, no git binary, git erroring, a status
// that ran out of time), memoryFocusPaths returns nil for a missing plan, and the
// recover below catches anything else. A zero FocusSet is
// projectmem.RenderBlockForFocus' documented no-focus path, which renders
// BYTE-IDENTICALLY to the block from before this tier existed — so the prompt
// cache of a run that got no focus is exactly the cache it would have had with
// the tier removed. Focus can only ever improve the injected block; it cannot
// block, error, or change the bytes of a run project memory was off for.
//
// It is a function rather than inline for the same reason
// resolveProjectMemoryRoot is: the injection site must not be able to fail, so
// every degradation lives behind this one recover.
//
// Root is passed through to DeriveFocusSet (it IS pmRootForRun at the only call
// site): that is what lets an ABSOLUTE candidate become repo-relative instead of
// being silently dropped by projectmem.NormalizePaths, so a focus path computed
// from a cwd is usable even when memoryFocusPaths could not build a relative
// form itself. (Dirty paths need no such help — git already reports them
// repo-relative, from wherever it was asked.)
func runMemoryFocus(root, cwd, prompt string) (f projectmem.FocusSet) {
	defer func() {
		// Focus is an enrichment of the injected block. Any panic (a nil path,
		// a future helper that misbehaves) leaves the ZERO FocusSet, which is
		// RenderBlockForFocus' no-focus path — byte-identical to the block from
		// before this tier existed. Never an error, never a blocked run: memory
		// that cannot be read must look unranked, exactly like LoadState's law.
		if r := recover(); r != nil {
			f = projectmem.FocusSet{}
		}
	}()
	var texts []string
	if strings.TrimSpace(prompt) != "" {
		texts = []string{prompt}
	}
	// Order is load-bearing: the plan file FIRST, dirty paths appended.
	// projectmem keeps the first retrieveMaxFocusPaths candidates, so a working
	// tree with dozens of dirty files must not be able to crowd out the one
	// artifact a planning run is guaranteed to be about.
	paths := memoryFocusPaths(root, cwd)
	paths = append(paths, memoryDirtyPaths(root)...)
	return projectmem.DeriveFocusSet(projectmem.FocusOptions{
		Root:  root, // == pmRootForRun: the only root this run knows
		Paths: paths,
		Texts: texts,
	})
}

// memoryDirtyPaths returns the working tree's own answer to "what is in play?",
// asked of the PROJECT ROOT rather than the process cwd: git reports repo-relative
// paths from anywhere inside the repository, but the root is the only directory
// this function is certain is the repository the memory log describes, and
// pmRootForRun is exactly that (projectmem.Root walks up to it).
//
// The one os.Stat below is the whole cost of a project with nothing to rank. A
// missing or zero-length learnings.jsonl means the log holds no learning, so no
// dirty path could match anything, so spawning git to compute a signal nobody can
// consume is pure startup tax — and it is the common case for exactly the fresh
// projects that have the least use for it. Anything else (a real log of any size)
// pays the single bounded `git status` internal/git promises.
//
// An empty root is the documented project-memory-off switch, and it must not
// reach git at all: LearningsPath("") would stat a relative ".late" in the cwd.
func memoryDirtyPaths(root string) []string {
	if root == "" {
		return nil
	}
	if info, err := os.Stat(projectmem.LearningsPath(root)); err != nil || info.Size() == 0 {
		return nil
	}
	return git.DirtyPaths(root, memoryDirtyPathCap)
}

// memoryFocusPaths returns the repo-relative focus paths available at startup:
// the plan file, when it exists — looked for in the working directory first
// (where write_implementation_plan puts it) and then at the project-memory root,
// which is where it is when the run started in a subdirectory of the repo.
//
// The path handed back is RELATIVE TO THE PROJECT ROOT on purpose:
// projectmem.NormalizePaths DROPS absolute paths (a shared memory must not leak
// a home layout), so an absolute path would be silently thrown away rather than
// matching anything. No usable relative form falls back to the bare file name,
// which is still the honest repo-relative handle for a plan file.
//
// One os.Stat per candidate directory, no file reads, no errors: a missing or
// unreadable plan is simply no focus path, which lands the run on the empty
// focus set and the old block.
func memoryFocusPaths(root, cwd string) []string {
	last := ""
	for _, dir := range []string{cwd, root} {
		if dir == "" || dir == last {
			continue
		}
		last = dir
		path := filepath.Join(dir, planFileName)
		if info, err := os.Stat(path); err != nil || info.IsDir() {
			continue
		}
		if root != "" {
			if rel, err := filepath.Rel(root, path); err == nil {
				rel = filepath.ToSlash(rel)
				if rel != "." && rel != ".." && !strings.HasPrefix(rel, "../") {
					return []string{rel}
				}
			}
		}
		return []string{planFileName}
	}
	return nil
}

// mustOpenRecoveryJournal opens the crash journal for a session, returning
// nil on failure: NewCheckpointer(nil) yields a nil checkpointer whose every
// method is a no-op, which is precisely the degradation a journal problem
// should cause — recoverability, and nothing else.
func mustOpenRecoveryJournal(sessionID string) *recovery.Journal {
	j, err := recovery.Open(sessionID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: crash journal unavailable (%v); this run cannot be recovered\n", err)
		return nil
	}
	return j
}

// recoverySummary renders the run-level picture a repaired session is still
// missing. Each synthesised tool result already says "interrupted by a crash"
// at the point of loss; this adds what else matters: which tool was running
// and what the todo list was. Phrased as fact rather than instruction,
// because a partially-applied edit is not safe to replay blindly.
func recoverySummary(report recovery.Report, repaired int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[recovery] The previous run of this session ended abnormally and was repaired before resuming: %d committed tool call(s) had no result and are marked interrupted. ", repaired)
	if report.LastToolName != "" {
		fmt.Fprintf(&b, "Last tool: %s. ", report.LastToolName)
	}
	if report.InterruptReason != "" {
		fmt.Fprintf(&b, "Interrupted: %s. ", report.InterruptReason)
	}
	b.WriteString("Side effects of interrupted tools may or may not have happened, so re-verify instead of replaying them.")
	if len(report.Todos) > 0 {
		b.WriteString(" Todo list as last journalled:\n")
		for _, t := range report.Todos {
			box := "[ ]"
			if t.Done {
				box = "[x]"
			}
			fmt.Fprintf(&b, "  %s %s\n", box, t.Text)
		}
	}
	return b.String()
}

// restoreRecoveredTodos puts the journaled todo snapshot back into the live todo
// list, which is the promise -recover makes in its own flag text and in
// `late recover`'s help. It runs after executor.RegisterTools because the list
// lives in the shared slice that the todo tools close over, and that slice does
// not exist until the registry is built — restoring earlier would have nowhere
// to write.
//
// The lookup targets "create_todos" rather than "list_todos" on purpose:
// create_todos owns the write side (LoadTodos), and both list_todos and the TUI
// progress panel read the very same *[]Todo, so one write makes the restored
// plan visible everywhere at once. The tool is registered as a value whose
// receivers are values over shared pointers, so the copy Get returns still
// writes through to the shared slice.
func restoreRecoveredTodos(reg *tool.Registry, todos []recovery.TodoState) {
	// A run without -recover, or one whose journal had no todo snapshot, has
	// nothing to restore; say nothing rather than claim a restore of zero items.
	if reg == nil || len(todos) == 0 {
		return
	}
	// Get reports a missing tool as a nil Tool rather than a false bool, so the
	// lookup and the presence test are one step here.
	t := reg.Get("create_todos")
	if t == nil {
		// The todo tools can be switched off via the enabled-tools map, and the
		// journal does not know that. Losing the restore is survivable; losing
		// the fact that it was lost is not — hence one loud line. One line,
		// because multi-line warnings read as errors in a piped session.
		fmt.Fprintln(os.Stderr, "recover: todo list not restored: the create_todos tool is not registered")
		return
	}
	create, ok := t.(tool.CreateTodosTool)
	if !ok {
		fmt.Fprintf(os.Stderr, "recover: todo list not restored: create_todos is a %T, not the todo tool this run expects\n", t)
		return
	}
	items := make([]tool.Todo, len(todos))
	for i, td := range todos {
		items[i] = tool.Todo{Text: td.Text, Done: td.Done}
	}
	create.LoadTodos(items)
	fmt.Fprintf(os.Stderr, "recover: restored %d todo(s) into the live todo list ('list_todos', TUI panel)\n", len(items))
}

// saveProjectMemoryState records, in the project's own .late/state.json, which
// session wrote last and how far the crash journal had advanced by the time
// this run finished. It is what makes `late project status` able to answer
// "did anything here die?" without re-reading every journal in the data dir.
//
// The seq is only meaningful once the journal's TERMINAL record exists
// (run_finished / interrupted / crashed), which is why the caller registers this
// as a defer that runs after finishRecoveryRun rather than calling it inline.
//
// InjectedLearnings is deliberately left at zero: nothing in this run counts how
// many learnings it injected, and inventing a number by re-reading the file
// would report "what is on disk now" as if it were "what went into the prompt".
// A field that is quietly wrong is worse than one that is visibly unset.
func saveProjectMemoryState(root, sessionID string, cp *recovery.Checkpointer) {
	// Project memory off (no resolved root) or an anonymous session: there is no
	// sidecar to update and no harm in not writing one.
	if root == "" || sessionID == "" {
		return
	}
	// Read-modify-write so a state.json written by another project tool (or an
	// older run with a different schema) keeps the fields this run does not own.
	prev, err := projectmem.LoadState(root)
	if err != nil {
		prev = projectmem.State{}
	}
	st := projectmem.State{
		SchemaVersion:  prev.SchemaVersion,
		ProjectRoot:    prev.ProjectRoot,
		LastSessionID:  sessionID,
		LastJournalSeq: cp.LastSeq(),
		UpdatedAt:      time.Now().UTC(),
	}
	if err := projectmem.SaveState(root, st); err != nil {
		// Project memory must never change what the agent does next, and a run
		// that cannot write a sidecar has still completed its real work: warn,
		// one line, and carry on.
		fmt.Fprintf(os.Stderr, "warning: could not update project memory state: %v\n", err)
	}
}

// finishRecoveryRun closes the crash journal with the run's outcome. It runs
// as main's last act. A panicking run is recorded and then re-panicked:
// journalling must never swallow a crash or change what the user sees, and
// the deferred os.Exit registered before this one does not run for a panic
// anyway (Go prints the trace and dies), which is exactly right.
func finishRecoveryRun(cp *recovery.Checkpointer, sess *session.Session, exitCode *int) {
	if v := recover(); v != nil {
		cp.Crashed(v)
		panic(v)
	}
	if *exitCode == 0 {
		cp.RunFinished(len(sess.HistorySnapshot()))
		return
	}
	cp.Interrupted(fmt.Sprintf("exited with status %d", *exitCode))
}

// watchTermination records an inbound SIGINT/SIGTERM in the journal before
// the process dies, so a Ctrl-C mid-tool-call is distinguishable from a hard
// kill and from a clean quit. It re-raises the same signal after journalling
// so the process still dies exactly as the signal kills it; the channel is
// buffered so a signal arriving during the append cannot be lost, and the
// goroutine handles exactly one signal and then stops. The re-raise and the
// signal list are build-tagged (raise_unix.go / raise_other.go) so this file
// stays free of syscall.
func watchTermination(cp *recovery.Checkpointer, exitCode *int) func() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, terminationSignals...)
	go func() {
		sig, ok := <-ch
		if !ok {
			return
		}
		cp.Interrupted("signal: " + sig.String())
		*exitCode = 130
		signal.Stop(ch)
		// Re-raise with the default disposition so the exit is the signal's
		// own, and so nothing about the terminal's state changes.
		if !raiseSignal(sig) {
			// No portable re-raise: exit with the conventional 128+signum
			// status so the shell still sees an interrupt.
			os.Exit(*exitCode)
		}
	}()
	return func() { signal.Stop(ch); close(ch) }
}
