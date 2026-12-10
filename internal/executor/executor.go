package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"late/internal/client"
	"late/internal/common"
	"late/internal/pathutil"
	"late/internal/session"
	"late/internal/skill"
	"late/internal/tool"
)

// --- Stream Accumulator ---

// StreamAccumulator collects streaming deltas into coherent content.
// This replaces the duplicated accumulation logic in tui/state.go (GenerationState.Append)
// and agent/agent.go (manual accumulation loop).
type StreamAccumulator struct {
	Content      string
	Reasoning    string
	ToolCalls    []client.ToolCall
	Usage        client.Usage
	FinishReason string
	// Timings and Progress hold the latest speed numbers the server sent for
	// the current stream (llama.cpp); zero / nil when it sends none.
	Timings  client.Timings
	Progress *client.PromptProgress
}

// Append merges a single streaming delta into the accumulated state.
func (a *StreamAccumulator) Append(res common.StreamResult) {
	a.Content += res.Content
	a.Reasoning += res.ReasoningContent

	if res.Usage.TotalTokens > 0 {
		a.Usage = res.Usage
	}

	if res.FinishReason != "" {
		a.FinishReason = res.FinishReason
	}
	if res.Timings != (client.Timings{}) {
		a.Timings = res.Timings
	}
	if res.Progress != nil {
		a.Progress = res.Progress
	}

	for _, delta := range res.ToolCalls {
		index := delta.Index
		// Locate the slot BY ITS INDEX FIELD, not by slice position:
		// providers are not required to number tool calls from zero, and
		// fragments may interleave (e.g. 1-based numbering with deltas for
		// call 1 and call 2 alternating). Position-based lookup treated the
		// index as a slice offset, so such fragments landed as orphaned
		// entries (no ID, no name) or spliced into another call's slot.
		// Matching on the Index field merges fragments by identity; a delta
		// whose index matches no existing slot is appended as a new entry,
		// preserving the data. Lookup only ever ranges over the slice, so a
		// malformed index can never index out of range.
		slot := -1
		for i := range a.ToolCalls {
			if a.ToolCalls[i].Index == index {
				slot = i
				break
			}
		}
		if slot >= 0 {
			a.ToolCalls[slot].Function.Arguments += delta.Function.Arguments
			if delta.Function.Name != "" {
				a.ToolCalls[slot].Function.Name = delta.Function.Name
			}
			if delta.ID != "" {
				a.ToolCalls[slot].ID = delta.ID
			}
		} else {
			a.ToolCalls = append(a.ToolCalls, delta)
		}
	}
}

// Reset clears all accumulated state.
func (a *StreamAccumulator) Reset() {
	a.Content = ""
	a.Reasoning = ""
	a.ToolCalls = nil
	a.FinishReason = ""
	a.Timings = client.Timings{}
	a.Progress = nil
}

// --- Tool Execution ---

// MinCompactToolResultChars is the tool-result size above which
// ExecuteToolCalls offers the result to the compaction stage (staged
// rollout stage 2 of the jev-compaction port). Smaller results enter
// history untouched: scoring them costs latency and their segments are
// rarely worth eliding.
const MinCompactToolResultChars = 4000

// ToolResultCompactor is the compaction stage consulted by ExecuteToolCalls
// before a tool result enters history. Implemented by *compaction.Pipeline
// (CompactToolResult). Install it with SetToolResultCompactor when
// compaction-mode is shadow or enabled; leave it unset for off.
type ToolResultCompactor interface {
	CompactToolResult(ctx context.Context, toolName, result string) string
}

// ToolCallObserver is the optional supersession extension (P3) of the
// compaction stage: it observes EVERY executed tool call — name plus raw
// argument JSON — whether or not the result gets compacted, because an
// edit prints nothing yet still makes earlier outputs stale.
// *compaction.Pipeline implements it; observeToolCall below consults it
// whenever a compactor is installed.
type ToolCallObserver interface {
	ObserveToolCall(callID, toolName, argsJSON string)
}

// observeToolCall hands one finished tool call to the compactor's
// observer (when it has one). Never fails the tool loop.
func observeToolCall(tc client.ToolCall) {
	toolResultCompactorMu.RLock()
	obs, _ := toolResultCompactor.(ToolCallObserver)
	toolResultCompactorMu.RUnlock()
	if obs != nil {
		obs.ObserveToolCall(tc.ID, tc.Function.Name, tc.Function.Arguments)
	}
}

var (
	toolResultCompactorMu sync.RWMutex
	toolResultCompactor   ToolResultCompactor
)

// SetToolResultCompactor installs c as the process-wide compaction stage for
// ExecuteToolCalls — the root agent and every subagent share it, mirroring
// the shared pipeline it wraps. Pass nil to switch compaction off.
func SetToolResultCompactor(c ToolResultCompactor) {
	toolResultCompactorMu.Lock()
	defer toolResultCompactorMu.Unlock()
	toolResultCompactor = c
}

// maybeCompactToolResult returns the (possibly compacted) form of result for
// history. Fail-safe: an oversized result of the expand or recall tool is
// never re-compacted (both exist to return originals — compacting them
// again would make them unreachable), and results at or under the size
// threshold pass through untouched.
func maybeCompactToolResult(ctx context.Context, toolName, result string) string {
	toolResultCompactorMu.RLock()
	c := toolResultCompactor
	toolResultCompactorMu.RUnlock()
	if c == nil || len(result) <= MinCompactToolResultChars ||
		toolName == tool.ExpandToolName || toolName == tool.RecallToolName {
		return result
	}
	return c.CompactToolResult(ctx, toolName, result)
}

// runToolCall invokes one wrapped tool runner with panic containment: a
// panicking tool implementation (a buggy builtin, plugin, or MCP bridge) is
// converted into a regular error return instead of unwinding the executor's
// run-loop goroutine — an unwind that would kill the whole process, taking
// the root agent, every other subagent, and the TUI down with it. The
// recover is deliberately scoped to the SINGLE tool call, so all harness
// bookkeeping around it (in-flight-tool registration, per-call contexts,
// history commits, the remaining calls in the batch) runs outside the
// panicking stack and stays untouched.
func runToolCall(runner common.ToolRunner, ctx context.Context, tc client.ToolCall) (result string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("tool %s panicked: %v", tc.Function.Name, r)
		}
	}()
	return runner(ctx, tc)
}

// ExecuteToolCalls runs a slice of tool calls against the session.
// It uses the provided middlewares to wrap the base tool execution.
// Results are added to the session history.
func ExecuteToolCalls(ctx context.Context, sess *session.Session, toolCalls []client.ToolCall, middlewares []common.ToolMiddleware) error {
	// Base execution logic
	baseRunner := func(ctx context.Context, tc client.ToolCall) (string, error) {
		t := sess.Registry.Get(tc.Function.Name)
		if t == nil {
			return fmt.Sprintf("Error: tool '%s' not found", tc.Function.Name), nil
		}
		return sess.ExecuteTool(ctx, tc)
	}

	// Wrap with middlewares (in reverse order so first middleware is outermost)
	runner := baseRunner
	for i := len(middlewares) - 1; i >= 0; i-- {
		runner = middlewares[i](common.ToolRunner(runner))
	}

	for _, tc := range toolCalls {
		// Fail-closed: if no confirmation middleware is provided, do not
		// execute shell commands (they must be explicitly approved by a
		// middleware such as the TUI confirm middleware).
		if len(middlewares) == 0 {
			if t := sess.Registry.Get(tc.Function.Name); t != nil {
				if _, ok := t.(*tool.ShellTool); ok {
					result := "shell command requires explicit approval before execution"
					// recovery: deliberately NOT journalled. The tool never
					// ran, so recording a result here would hide the very
					// dangling-call state recovery must detect and repair.
					if err := sess.AddToolResultMessage(tc.ID, result); err != nil {
						return err
					}
					continue
				}
			}
		}

		result, err := runToolCall(runner, ctx, tc)
		// keep the panic-derived failure typed before the save below shadows err
		toolErr := err
		if err != nil {
			result = fmt.Sprintf("Error executing tool %s: %v", tc.Function.Name, err)
		}
		// Supersession (P3): every finished call feeds the pipeline's
		// relation index (edits print nothing but still stale earlier
		// outputs), and the call id rides the compaction context so the
		// records relocation stores attribute back to this call.
		observeToolCall(tc)
		// Compaction (stage 2): oversized results may be relocated into the
		// compaction store before they enter history. Shadow mode scores and
		// logs without changing the result; off mode has no compactor
		// installed and passes through.
		result = maybeCompactToolResult(common.WithToolCallID(ctx, tc.ID), tc.Function.Name, result)
		if err := sess.AddToolResultMessage(tc.ID, result); err != nil {
			return err
		}
		// recovery: journalled only AFTER the result is durable, so a crash
		// before the save leaves the call dangling (and repairable) instead of
		// falsely answered. toolErr keeps a panic/failure recorded as a failure.
		sess.RecoverySink().ToolResult(tc.ID, tc.Function.Name, result, toolErr)
	}
	journalTodos(sess)
	return nil
}

// --- Tool Registration ---

// RegisterTools registers the common tool set on a session's registry.
// If isPlanning is true, it only registers read-only tools and the planning tool.
// Otherwise, it registers the full set of coding tools.
func RegisterTools(reg *tool.Registry, enabledTools map[string]bool, role ...string) {
	if enabledTools == nil {
		enabledTools = make(map[string]bool)
	}

	roleName := ""
	if len(role) > 0 {
		roleName = strings.TrimSpace(role[0])
	}

	if enabledTools["read_file"] {
		reg.Register(tool.NewReadFileTool())
	}
	if enabledTools["search_content"] || enabledTools["search_tool"] {
		reg.Register(&tool.SearchContentTool{})
	}
	if enabledTools["find_files"] || enabledTools["search_tool"] {
		reg.Register(&tool.FindFilesTool{})
	}
	if enabledTools["bash"] {
		reg.Register(&tool.ShellTool{
			HasWriteTools: enabledTools["write_file"] || enabledTools["target_edit"],
			Role:          roleName,
		})
	}
	if enabledTools["write_implementation_plan"] {
		reg.Register(tool.WriteImplementationPlanTool{})
	}
	if enabledTools["write_file"] {
		reg.Register(tool.WriteFileTool{})
	}
	if enabledTools["target_edit"] {
		reg.Register(tool.NewTargetEditTool())
	}

	// Register Todo planning tools (orchestrator-only, not inherited by subagents)
	if enabledTools["create_todos"] || enabledTools["list_todos"] || enabledTools["finish_todo"] {
		var todos []tool.Todo
		var mu sync.Mutex
		if enabledTools["create_todos"] {
			reg.Register(tool.CreateTodosTool{Todos: &todos, Mu: &mu})
		}
		if enabledTools["list_todos"] {
			reg.Register(tool.ListTodosTool{Todos: &todos, Mu: &mu})
		}
		if enabledTools["finish_todo"] {
			reg.Register(tool.FinishTodoTool{Todos: &todos, Mu: &mu})
		}
	}

	// Register Skills
	skillDirs := []string{}
	if userSkillsDir, err := pathutil.LateSkillsDir(); err == nil {
		skillDirs = append(skillDirs, userSkillsDir)
	}
	skillDirs = append(skillDirs, pathutil.LateProjectSkillsDir())

	skills, err := skill.DiscoverSkills(skillDirs)
	if err == nil && len(skills) > 0 {
		skillMap := make(map[string]*skill.Skill)
		for _, s := range skills {
			name := s.ID
			if name == "" {
				name = s.Metadata.Name
			}
			skillMap[name] = s
		}
		reg.Register(tool.ActivateSkillTool{
			Skills: skillMap,
			Reg:    reg,
		})
		reg.Register(tool.SkillReadReferenceTool{
			Skills: skillMap,
		})
	}
}

func RegisterExternalTools(reg *tool.Registry, enabledExternalTools map[string]common.ExternalTool) {
	if reg == nil || len(enabledExternalTools) == 0 {
		return
	}

	keys := make([]string, 0, len(enabledExternalTools))
	for name := range enabledExternalTools {
		keys = append(keys, name)
	}
	sort.Strings(keys)

	for _, name := range keys {
		externalTool := enabledExternalTools[name]
		path := externalTool.Path
		if strings.TrimSpace(name) == "" || strings.TrimSpace(path) == "" {
			continue
		}
		// OpenAI-compatible endpoints reject tool names
		// outside [A-Za-z0-9_-] and names over 64 characters, so
		// the raw config key is registered under its sanitized form.
		sanitized := common.SanitizeToolName(name)
		if sanitized == "" {
			continue
		}
		// First wins: never overwrite a tool that already owns the
		// name (built-in, earlier external tool, or another config
		// key that sanitizes to the same name).
		if reg.Get(sanitized) != nil {
			continue
		}
		// Pin a project-relative path to an absolute path once, at
		// registration: the late process never chdirs after startup, so
		// the current working directory is the project directory.
		// Resolving here (not at exec time) keeps a later per-call cwd
		// from redirecting exec to a different binary than the one
		// configured. Entries whose path fails to resolve are skipped,
		// and bare single-segment names (e.g. "gofmt") are left
		// as-is to keep resolving via PATH at exec time.
		if !filepath.IsAbs(path) && strings.ContainsRune(path, os.PathSeparator) {
			abs, err := filepath.Abs(path)
			if err != nil {
				continue
			}
			path = abs
		}
		reg.Register(tool.NewExternalBinaryTool(sanitized, path, externalTool.Description))
	}
}

// --- Consume Stream ---

// ConsumeStream drains a stream channel pair into a StreamAccumulator.
// It calls onChunk (if non-nil) for each delta, enabling real-time UI updates.
// Returns the final accumulated state or an error.
func ConsumeStream(
	ctx context.Context,
	outCh <-chan common.StreamResult,
	errCh <-chan error,
	onChunk func(common.StreamResult),
) (*StreamAccumulator, error) {
	acc := &StreamAccumulator{}

	for res := range outCh {
		acc.Append(res)
		if onChunk != nil {
			onChunk(res)
		}

		// Check for context cancellation (stop request)
		select {
		case <-ctx.Done():
			// Context cancelled - stop streaming but return accumulated data
			return acc, nil
		default:
			// Continue streaming
		}
	}

	// Check for stream error
	select {
	case err, ok := <-errCh:
		if ok && err != nil {
			return acc, fmt.Errorf("stream error: %w", err)
		}
	default:
	}

	return acc, nil
}

// --- Full Run Loop (Blocking) ---

// RunLoop handles the core, blocking event loop for autonomous agents.
// It forces the sequence: inference stream -> verifiable accumulation -> history commit -> safe tool execution.
// If the deterministic tool extraction yields zero calls, the loop securely collapses and returns execution control.
// onRetry fires per failed stream attempt that will be retried; onRecover
// fires exactly once per turn whose retries ended in a successful stream
// (i.e. the retry actually produced a response).

func RunLoop(
	ctx context.Context,
	sess *session.Session,
	maxTurns int,
	extraBody map[string]any,
	onStartTurn func(),
	onEndTurn func(),
	onStreamChunk func(common.StreamResult),
	onRetry func(event common.RetryEvent),
	onRecover func(),
	middlewares []common.ToolMiddleware,
) (string, error) {
	var lastContent string

	// Retry budgets for failing LLM stream calls, resolved once per run.
	// Two independent tiers: infrastructure failures (transport errors,
	// 408/429/5xx) draw from the classic maxRetries budget, while HTTP 400
	// bad-body rejections draw from the much smaller, dedicated badBodyBudget.
	maxRetries := maxStreamRetriesFromContext(ctx)
	badBodyBudget := maxBadBodyRetriesFromContext(ctx)

	// A global disable (--max-stream-retries=0 / negative, or the ctx key)
	// must silence BOTH tiers: the bad-body tier has its own default
	// budget, which would otherwise keep retrying HTTP 400s despite the
	// advertised "retries disabled" contract. An explicit bad-body budget
	// still applies whenever the global budget is positive.
	if maxRetries <= 0 {
		badBodyBudget = 0
	}

	// estTurnTokens caches the current turn's baseline token estimate across
	// retry attempts that did not mutate history.
	estTurnTokens := 0

	// Detects the model repeating identical tool calls with identical results.
	loops := newLoopDetector(loopThresholdFromContext(ctx))

	for i := 0; maxTurns <= 0 || i < maxTurns; i++ {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if onStartTurn != nil {
			onStartTurn()
		}
		estTurnTokens = 0

		// Inner attempt loop around the stream call only: retries never
		// consume a turn (the turn counter above is untouched). Each attempt
		// starts a fresh stream and ConsumeStream builds a fresh accumulator;
		// a failed attempt commits nothing to history. Failures tier into two
		// independent retry budgets: infrastructure failures (transport
		// errors, 408/429/5xx) share the classic maxRetries budget, while
		// HTTP 400 body-parse rejections get their own small dedicated
		// badBodyBudget, because strict OpenAI-compatible gateways often fail
		// transiently while reading the request body. The two budgets use
		// independent counters, so 400 retries never consume infrastructure
		// retry budget and vice versa.
		var acc *StreamAccumulator
		var err error
		infraAttempts, badBodyAttempts := 0, 0
		// contextRounds counts compaction+retry rounds taken for
		// context-exhaustion failures in THIS turn's attempt loop — the
		// deterministic-failure recovery path (see below), independent of
		// the retry tiers. Capped at maxContextCompactionRounds: two
		// compactions that still leave the request over the limit mean the
		// window is gone; a third compaction would not change that.
		contextRounds := 0
		var recoveryFired bool
		for {
			// Pre-attempt guard (retries only): if the context died while we
			// were waiting in a previous backoff (both select cases below can
			// be ready and the timer may win), do not call StartStream with a
			// dead ctx. Handle it as a cancel, not a new attempt.
			if infraAttempts+badBodyAttempts > 0 && ctx.Err() != nil {
				return "", err
			}

			// Pre-flight hard context budget guard: whenever the model's window
			// is known, enforce calibrated token usage under the configurable
			// handoff threshold / hard input budget on EVERY turn before calling
			// StartStream. Subagents cleanly summarize & hand off if compaction
			// cannot keep them under threshold; the root agent never fires a
			// doomed over-budget request.
			if estTurnTokens == 0 {
				estTurnTokens = sess.EstimatedTokens()
			}
			if ctxSize := sess.Client().ContextSize(); ctxSize > 0 {
				handoffSummary, handedOff, budgetErr := enforcePreFlightContextBudget(ctx, sess, ctxSize, onStreamChunk)
				if budgetErr != nil {
					return "", budgetErr
				}
				if handedOff {
					return handoffSummary, nil
				}
				estTurnTokens = sess.EstimatedTokens()
			}

			var onConnect func()
			if (infraAttempts+badBodyAttempts) > 0 && onRecover != nil {
				onConnect = func() {
					if !recoveryFired {
						recoveryFired = true
						onRecover()
					}
				}
			}

			streamCh, errCh := sess.StartStream(ctx, extraBody, onConnect)
			acc, err = ConsumeStream(ctx, streamCh, errCh, onStreamChunk)
			if err == nil && acc.FinishReason == "length" {
				// A stream can "succeed" while still being a context
				// exhaustion verdict: providers that truncate instead of
				// rejecting end the stream with finish_reason=length and a
				// usage total at (or near) the window. Classify it exactly
				// like an HTTP-level context rejection so the same
				// compaction+retry safeguard applies; the output-truncation
				// continuation below only handles the remaining case (a
				// max_tokens cap on a non-full context).
				ctxSize := sess.Client().ContextSize()
				if ctxSize > 0 && acc.Usage.TotalTokens > 0 &&
					float64(acc.Usage.TotalTokens) >= float64(ctxSize)*0.95 {
					err = &client.ContextExceededError{Reason: "finish_reason=length"}
				}
			}
			if err == nil {
				break
			}

			// Context-exhaustion safeguard (Phase B4): the request is
			// deterministic-failing — the conversation does not fit the
			// model's window, so the retry tiers must not burn budgets on
			// it (classifyStreamError maps the sentinel to retryClassNone).
			// Recovery instead compacts history and retries the request
			// through this same attempt machinery: the failed attempt
			// committed nothing (ConsumeStream errors return before any
			// history write, and a finish_reason=length exhaustion never
			// reached the commit below), so history is intact and the
			// retry is a clean re-request over the shrunken conversation.
			//
			// Only a run that freed ENOUGH earns the retry (see
			// freedEnoughForWindow): a shadow report or a failed walk cannot
			// shrink the request at all, and a pass that freed only a sliver
			// of the window cannot pay for the prompt-cache break it just
			// caused — the `continue` below IS that re-prefill, the next
			// request being sent with a rewritten prefix at cache-write
			// prices. So a marginal pass ends the ladder here instead of
			// buying another doomed round: a subagent escalates to its
			// graceful handoff (a summary is less lossy than evicting more of
			// a context that just proved it has nothing loose), and the root —
			// which has no handoff target — stops spending and says which
			// fraction it refused to chase. No backoff: nothing about the
			// failure is transient.
			if isContextExceeded(err) {
				cs := sess.Client().ContextSize()
				if contextRounds < maxContextCompactionRounds {
					contextRounds++
					outcome := runContextCompaction(ctx, ContextCompactionRequest{Session: sess, Emergency: true})
					estTurnTokens = 0
					if outcome.freedEnoughForWindow(cs) {
						if onRetry != nil {
							onRetry(common.RetryEvent{
								ID:          common.GetOrchestratorID(ctx),
								Attempt:     contextRounds,
								MaxAttempts: maxContextCompactionRounds,
								Delay:       0,
								Err:         fmt.Errorf("%w (%s)", err, normalizeContextGuidance(outcome.summary())),
							})
						}
						continue
					}
					// One escalated line, and only where the FLOOR is what stopped
					// the ladder: the pass ran, completed, and freed something that
					// still did not buy back its own cache break. A failed or
					// report-only pass frees nothing and is already reported as
					// such by its own notice — a line claiming "freed N of W, below
					// the floor" for a pass that freed nothing would be quoting a
					// number the pass never produced.
					if outcome.err == nil && !outcome.report.ShadowOnly && outcome.freedSomething() {
						notifyEscalatedCompaction(ctx, sess, outcome, cs)
					}
					if sess.IsSubagent() {
						return performSubagentHandoff(ctx, sess, onStreamChunk, cs, inputBudgetFor(cs)), nil
					}
					if outcome.freedSomething() {
						return "", contextExceededFreedTooLittle(err, outcome, cs)
					}
					return "", contextExceededGuidance(err, outcome)
				}
				if sess.IsSubagent() {
					return performSubagentHandoff(ctx, sess, onStreamChunk, cs, inputBudgetFor(cs)), nil
				}
			}

			// Terminal per tier: budget exhausted for this failure's class or
			// a non-retryable failure. Propagates byte-identically to the
			// pre-retry behavior.
			//
			// Server-requested Retry-After: both retry tiers can carry a
			// *client.StatusError (429/408/5xx in the infra tier, 400 in the
			// bad-body tier), so the error chain is inspected once here and
			// the requested delay — 0 when absent or invalid — is combined
			// with the local jittered backoff below. effectiveRetryDelay
			// guarantees the wait is never shorter than the server asked
			// (capped at retryAfterCeiling) and the existing timer select
			// keeps it cancelable.
			var retryAfter time.Duration
			var se *client.StatusError
			if errors.As(err, &se) {
				retryAfter = se.RetryAfter
			}
			var delay time.Duration
			switch classifyStreamError(err) {
			case retryClassNone:
				// Non-retryable failure, same as before.
				return "", err
			case retryClassInfra:
				if infraAttempts >= maxRetries {
					return "", err
				}
				infraAttempts++
				delay = effectiveRetryDelay(streamRetryDelay(infraAttempts), retryAfter)
				if onRetry != nil {
					onRetry(common.RetryEvent{
						ID:          common.GetOrchestratorID(ctx),
						Attempt:     infraAttempts,
						MaxAttempts: maxRetries,
						// Effective delay: max(local jittered backoff,
						// server-requested Retry-After, capped).
						Delay: delay,
						Err:   err,
					})
				}
			case retryClassBadBody:
				if badBodyAttempts >= badBodyBudget {
					return "", err
				}
				badBodyAttempts++
				delay = effectiveRetryDelay(streamRetryDelay(badBodyAttempts), retryAfter)
				if onRetry != nil {
					onRetry(common.RetryEvent{
						ID:          common.GetOrchestratorID(ctx),
						Attempt:     badBodyAttempts,
						MaxAttempts: badBodyBudget,
						// Effective delay, same combination as the infra tier.
						Delay: delay,
						Err:   err,
					})
				}
			}

			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
				// Backoff elapsed: loop around for a fresh StartStream and a
				// fresh accumulator via ConsumeStream.
			case <-ctx.Done():
				timer.Stop()
				// CANCEL SEMANTICS: a stop during the backoff sleep must land
				// on the same path as a mid-stream cancel (TUI "Stopped", no
				// error box). Returning the underlying stream error is safe
				// because BaseOrchestrator's error branch checks ctx.Err()
				// and routes canceled runs to the stop path instead of
				// emitting StatusEvent{error}.
				return "", err
			}
		}

		// The attempt loop above exits only via break-on-success or an early
		// return, so reaching here means an attempt finally produced a
		// response. If at least one retry happened in this turn, signal
		// recovery exactly once: the turn-start callback fired before the
		// retries, so no thinking event will announce it.
		if (infraAttempts+badBodyAttempts) > 0 && onRecover != nil && !recoveryFired {
			// Signal recovery if not already fired upon connect (e.g. mock session).
			onRecover()
		}
		if acc.Usage.PromptTokens > 0 {
			sess.RecordPromptUsage(acc.Usage.PromptTokens, estTurnTokens)
		}

		if acc.FinishReason == "length" {
			// Deterministic context exhaustion was already classified inside
			// the attempt loop (the safeguard ran the compactor and retried,
			// or the run ended with its guidance). Reaching the commit path
			// with a length finish means the context is NOT full: the
			// provider cut the OUTPUT at a max_tokens cap. The pre-existing
			// continuation behavior applies — save the partial response and
			// ask the model to continue more concisely.
			if err := sess.AddAssistantMessageWithTools(acc.Content, acc.Reasoning, nil); err != nil {
				return "", fmt.Errorf("failed to save history: %w", err)
			}
			if err := sess.AddUserMessage(common.TruncatedNoticePrefix + " due to length limit. Please continue, but be more concise.]"); err != nil {
				return "", fmt.Errorf("failed to save history: %w", err)
			}
			continue
		}

		// If stopped, the last tool call might be partially streamed and thus invalid JSON.
		// We shouldn't save corrupted tool calls to the session history.
		if ctx.Err() != nil {
			var validCalls []client.ToolCall
			for _, tc := range acc.ToolCalls {
				// A simple check: if the arguments are valid JSON, keeping it is probably safe.
				// Otherwise, it was cut off mid-stream.
				if json.Valid([]byte(tc.Function.Arguments)) {
					validCalls = append(validCalls, tc)
				}
			}
			acc.ToolCalls = validCalls
		}

		if err := sess.AddAssistantMessageWithTools(acc.Content, acc.Reasoning, acc.ToolCalls); err != nil {
			return "", fmt.Errorf("failed to save history: %w", err)
		}
		// recovery: the turn is durable from this point on, so its tool_call
		// ids are journalled BEFORE any of them executes. A crash in the
		// window between this save and the first ToolResult below is exactly
		// the dangling-call state recovery repairs. Deliberately after the
		// save: a turn that never reached disk must never be journalled.
		sess.RecoverySink().TurnCommitted(toolCallIDs(acc.ToolCalls), len(sess.History))

		if onEndTurn != nil {
			onEndTurn()
		}

		if len(acc.ToolCalls) == 0 {
			return acc.Content, nil
		}

		lastContent = acc.Content

		// If a stop was requested, break the loop before executing tools
		select {
		case <-ctx.Done():
			return lastContent + "\n\n(Stopped by user)", nil
		default:
		}

		if err := ExecuteToolCalls(ctx, sess, acc.ToolCalls, middlewares); err != nil {
			return "", err
		}

		if loops.enabled() && ctx.Err() == nil {
			switch loops.record(turnSignature(acc.ToolCalls, lastToolResults(sess, len(acc.ToolCalls)))) {
			case loopNudge:
				if err := sess.AddUserMessage(loopNudgeMessage); err != nil {
					return "", fmt.Errorf("failed to save history: %w", err)
				}
			case loopStop:
				return "", ErrRepeatedToolCalls
			}
		}

		// Also check after tool execution in case user requested stop during a long tool
		select {
		case <-ctx.Done():
			return lastContent + "\n\n(Stopped by user)", nil
		default:
		}
	}

	return lastContent + "\n\n(Terminated due to max turns limit)", nil
}

// toolCallIDs returns the ids of an assistant turn's tool calls, or nil when
// there were none, so the recovery journal can later tell which calls were
// committed but never answered.
func toolCallIDs(calls []client.ToolCall) []string {
	if len(calls) == 0 {
		return nil
	}
	ids := make([]string, 0, len(calls))
	for _, tc := range calls {
		if tc.ID == "" {
			continue
		}
		ids = append(ids, tc.ID)
	}
	return ids
}

// journalTodos snapshots the orchestrator todo list into the recovery journal.
// It runs ONCE PER TOOL BATCH (not per message, and not per tool call): the
// list changes at most a few times per turn, and a snapshot per batch bounds
// journal growth while still surviving a crash. The snapshot is required
// because the list lives only in memory (a shared *[]tool.Todo owned by the
// todo tools) and is lost with the process; the last record wins.
func journalTodos(sess *session.Session) {
	if sess == nil || sess.Registry == nil {
		return
	}
	sink := sess.RecoverySink()
	for _, t := range sess.Registry.All() {
		if p, ok := t.(common.TodoProvider); ok {
			sink.Todos(p.GetTodos())
			return
		}
	}
}

// lastToolResults returns the contents of the last n tool-result messages in
// history, oldest first.
func lastToolResults(sess *session.Session, n int) []string {
	out := make([]string, 0, n)
	for i := len(sess.History) - 1; i >= 0 && len(out) < n; i-- {
		if sess.History[i].Role == "tool" {
			out = append(out, sess.History[i].Content.String())
		}
	}
	for l, r := 0, len(out)-1; l < r; l, r = l+1, r-1 {
		out[l], out[r] = out[r], out[l]
	}
	return out
}

func enforcePreFlightContextBudget(ctx context.Context, sess *session.Session, ctxSize int, onStreamChunk func(common.StreamResult)) (string, bool, error) {
	if ctxSize <= 0 || sess == nil {
		return "", false, nil
	}
	handoffPct := getHandoffPercent()
	inputBudget := inputBudgetFor(ctxSize)
	softLimit := ctxSize * handoffPct / 100
	if softLimit > inputBudget {
		softLimit = inputBudget
	}
	if softLimit < 1 {
		softLimit = 1
	}

	if sess.CalibratedEstimatedTokens() < softLimit {
		return "", false, nil
	}

	// Stage 1: standard pre-flight compaction. Its outcome is remembered so
	// Stage 2 can be judged: a pass that never ran (no compactor installed) is
	// pre-seeded with ErrCompactionUnavailable and is therefore never judged
	// marginal — there is nothing to conclude from a pass that did not happen.
	compactor := getContextCompactor()
	stageOne := contextCompactionOutcome{err: ErrCompactionUnavailable}
	if compactor != nil {
		stageOne = runContextCompaction(ctx, ContextCompactionRequest{Session: sess, Emergency: false})
	}

	// Stage 2: aggressive emergency compaction targeting below handoffPct.
	//
	// A SUBAGENT skips Stage 2 once Stage 1 COMPLETED and freed less than
	// compaction-min-freed-percent of the window. Stage 2 is the expensive
	// lever — cache-guard bypass, frozen-prefix re-walk, emergency eviction —
	// and eviction is strictly MORE lossy than the Stage 3A summary waiting
	// below it: archiving the oldest turns of a context that just proved it has
	// nothing loose pays a second re-prefill to lose real work. So the subagent
	// goes straight to the graceful handoff, which is the escalation target.
	//
	// The ROOT keeps Stage 2 unconditionally: it has no handoff target, so
	// removing its last lever would convert turns that were merely tight into a
	// *client.ContextExceededError — trading a recoverable turn for a hard
	// failure to save one request.
	//
	// An ERRORED Stage 1 also keeps Stage 2 (for both): a failed walk proved
	// nothing about how loose the context is, and Stage 2 carries
	// BypassTripwire/RewalkFrozen/emergency eviction — levers Stage 1 never
	// reached. Only a pass that ran to completion and still freed too little
	// counts as evidence.
	//
	// The skip is decided ONCE, into a name, and the transcript notice is emitted
	// from that same predicate rather than re-derived: a line claiming the ladder
	// stopped for the floor reason when the code skipped it for some other reason
	// would be worse than no line, so there is exactly one expression to read.
	stageTwoSkipped := compactor != nil && sess.IsSubagent() && stageOne.ranButFreedTooLittle(ctxSize)
	if sess.CalibratedEstimatedTokens() >= softLimit && compactor != nil && !stageTwoSkipped {
		targetPct := min(handoffPct-15, 65)
		if targetPct < 35 {
			targetPct = 35
		}
		runContextCompaction(ctx, ContextCompactionRequest{
			Session:       sess,
			Emergency:     true,
			TargetPercent: targetPct,
		})
	}
	if stageTwoSkipped && sess.CalibratedEstimatedTokens() >= softLimit {
		// One escalated line: the pass already reported itself through
		// runContextCompaction, and this says what the decision was — Stage 2 did
		// not run, and the remainder goes to Stage 3A's handoff below. stageTwoSkipped
		// already requires sess.IsSubagent(), so this site is the handoff branch by
		// construction and notifyEscalatedCompaction reports HandedOff: true.
		notifyEscalatedCompaction(ctx, sess, stageOne, ctxSize)
	}

	// Stage 3A: subagents gracefully summarize progress via a single no-tools
	// turn and hand back to the orchestrator when still at/above softLimit.
	if sess.IsSubagent() && sess.CalibratedEstimatedTokens() >= softLimit {
		return performSubagentHandoff(ctx, sess, onStreamChunk, ctxSize, inputBudget), true, nil
	}

	// Stage 3B: root orchestrator enforces hard input ceiling using lossless
	// oversized tool-result archival and never calls StartStream past budget.
	if !sess.IsSubagent() && sess.CalibratedEstimatedTokens() >= inputBudget {
		truncTarget := max(1, inputBudget-inputBudget/10)
		if getContextCompactor() != nil {
			runContextCompaction(ctx, ContextCompactionRequest{
				Session:              sess,
				TruncateTailToTokens: truncTarget,
			})
		}
		if sess.CalibratedEstimatedTokens() >= inputBudget {
			_, _ = sess.TruncateOversizedToolResults(nil, truncTarget)
		}
		if after := sess.CalibratedEstimatedTokens(); after >= inputBudget {
			return "", false, &client.ContextExceededError{
				Reason: fmt.Sprintf("pre-flight context budget exceeded (~%d calibrated tokens >= %d input budget of %d window); compaction could not free enough space",
					after, inputBudget, ctxSize),
			}
		}
	}

	return "", false, nil
}

func performSubagentHandoff(ctx context.Context, sess *session.Session, onStreamChunk func(common.StreamResult), ctxSize, inputBudget int) string {
	// One handoff per session. This function is reachable from the pre-flight
	// ladder AND from two reactive branches, and it is not idempotent: a second
	// entry would fire a SECOND no-tools StartStreamNoTools — another full
	// re-prefill, paid for by the very context that is already gone. The check
	// is deliberately AHEAD of the defer below so a repeat entry neither
	// re-marks nor re-notifies: the TUI's handoff counter counts handoffs, not
	// attempts to make one. The already-produced summary is rebuilt from local
	// history, which is exactly what the first entry committed on success.
	if sess.ContextHandedOff() {
		return buildLocalHandoffDigest(sess)
	}

	defer func() {
		sess.MarkContextHandedOff()
		notifySubagentHandoff(common.GetOrchestratorID(ctx))
	}()

	if ctxSize > 0 && inputBudget > 0 {
		promptHeadroom := min(512, max(16, inputBudget/10))
		promptBudget := max(1, inputBudget-promptHeadroom)
		if sess.CalibratedEstimatedTokens() >= promptBudget {
			truncTarget := max(1, promptBudget-promptHeadroom)
			if getContextCompactor() != nil {
				runContextCompaction(ctx, ContextCompactionRequest{
					Session:              sess,
					TruncateTailToTokens: truncTarget,
				})
			}
			if sess.CalibratedEstimatedTokens() >= promptBudget {
				_, _ = sess.TruncateOversizedToolResults(nil, truncTarget)
			}
		}
	}

	canStream := (ctxSize <= 0 || sess.CalibratedEstimatedTokens() < inputBudget) && ctx.Err() == nil && sess.Client() != nil
	if canStream {
		_ = sess.AddUserMessage(handoffPromptText)
		streamCh, errCh := sess.StartStreamNoTools(ctx, nil)
		acc, err := ConsumeStream(ctx, streamCh, errCh, onStreamChunk)
		if err == nil && strings.TrimSpace(acc.Content) != "" {
			_ = sess.AddAssistantMessageWithTools(acc.Content, acc.Reasoning, nil)
			return acc.Content
		}
	}

	return buildLocalHandoffDigest(sess)
}

func buildLocalHandoffDigest(sess *session.Session) string {
	history := sess.HistorySnapshot()
	var b strings.Builder
	b.WriteString("## Completed Work\n")
	b.WriteString("- Subagent stopped at context threshold before completing additional turns.\n")

	var assistantSnippets []string
	var toolCalls []string
	var elidedIDs []string
	seenTools := make(map[string]struct{})
	seenIDs := make(map[string]struct{})

	for _, msg := range history {
		if msg.Role == "assistant" {
			if txt := strings.TrimSpace(msg.Content.String()); txt != "" {
				if len(txt) > 300 {
					txt = strings.ToValidUTF8(txt[:300], "") + "..."
				}
				assistantSnippets = append(assistantSnippets, txt)
			}
			for _, tc := range msg.ToolCalls {
				desc := tc.Function.Name
				if args := strings.TrimSpace(tc.Function.Arguments); args != "" && len(args) <= 120 {
					desc += "(" + args + ")"
				}
				if _, ok := seenTools[desc]; !ok {
					seenTools[desc] = struct{}{}
					toolCalls = append(toolCalls, desc)
				}
			}
		}
		txt := msg.Content.String()
		for _, field := range strings.Fields(txt) {
			if strings.HasPrefix(field, "id=") {
				id := strings.TrimRight(strings.TrimPrefix(field, "id="), "],.;")
				if id != "" {
					if _, ok := seenIDs[id]; !ok {
						seenIDs[id] = struct{}{}
						elidedIDs = append(elidedIDs, id)
					}
				}
			}
		}
	}

	b.WriteString("\n## Key Findings\n")
	if len(assistantSnippets) == 0 {
		b.WriteString("- No completed assistant prose was recorded before handoff.\n")
	} else {
		start := len(assistantSnippets) - 3
		if start < 0 {
			start = 0
		}
		for _, s := range assistantSnippets[start:] {
			fmt.Fprintf(&b, "- %s\n", strings.Join(strings.Fields(s), " "))
		}
	}

	if len(toolCalls) > 0 {
		b.WriteString("\n## Recent Tool Activity\n")
		start := len(toolCalls) - 8
		if start < 0 {
			start = 0
		}
		for _, t := range toolCalls[start:] {
			fmt.Fprintf(&b, "- %s\n", t)
		}
	}

	if len(elidedIDs) > 0 {
		b.WriteString("\n## Archived Records (recoverable via expand)\n")
		for _, id := range elidedIDs {
			fmt.Fprintf(&b, "- id=%s\n", id)
		}
	}

	b.WriteString("\n## Remaining Work & Next Steps\n")
	b.WriteString("- Review the summary above and spawn a fresh subagent if further investigation or edits are required.\n")
	return b.String()
}
