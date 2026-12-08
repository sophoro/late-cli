package executor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"late/internal/client"
	"late/internal/common"
	"late/internal/session"
)

// Context-exhaustion safeguard (Phase B): the executor's programmatic hook
// into session history compaction, mirroring the process-wide registration
// pattern of the other executor hooks.
//
// Detection lives in internal/client (formatError classifies a provider
// response as *client.ContextExceededError when the status AND body name the
// token limit) and in the executor's finish_reason=length discriminator. The
// retry tiers treat the sentinel as fail-fast (stream_retry.go): resending
// the identical request cannot succeed. Recovery instead runs through the
// compactor installed here: RunLoop calls it, and when the run actually
// freed something it retries the request through the normal attempt
// machinery — a failed attempt commits nothing to history, so the retry is
// a clean re-request over the shrunken conversation.
//
// Upstream main has no history-compaction pipeline yet (see the compaction
// PR): nothing installs a compactor, so the safeguard today degrades to
// detection + no-retry-waste + the typed guidance below. The compaction PR
// installs a closure wrapping session.CompactContext here and the recovery
// path lights up unchanged.

// ContextCompactionRequest identifies which session's history to compact
// (root orchestrator or a subagent) and whether the call is an emergency
// recovery after the provider rejected or truncated the request.
type ContextCompactionRequest struct {
	Session              *session.Session
	Emergency            bool
	TargetPercent        int // Optional target % for aggressive compaction/eviction (e.g. 65); 0 = default
	TruncateTailToTokens int // If > 0, invoke TruncateOversizedToolResults(store, target) directly
}

// ContextCompactor runs one full-history context compaction pass for the
// target session. It is the executor-facing face of session history compaction
// — cmd/late installs a closure wrapping the history runner so the executor
// layer never imports the compaction pipeline's scorer or store wiring. The
// returned report tells the caller whether the pass actually freed something
// (TokensSaved > 0 or MessagesCompacted > 0): a report-only (shadow-mode) run
// cannot recover an over-limit request, and the executor must know.
type ContextCompactor func(ctx context.Context, req ContextCompactionRequest) (CompactionReport, error)

// CompactionReport summarizes one compaction pass for the guard: it is the
// subset of the compaction PR's session.CompactionReport the executor
// needs. Keeping it executor-local keeps this branch buildable standalone;
// the compaction PR's integration maps its report onto it.
type CompactionReport struct {
	// TokensSaved is the estimated token delta the pass achieved.
	TokensSaved int
	// MessagesCompacted counts messages rewritten by the pass.
	MessagesCompacted int
	// ShadowOnly marks a report-only run: it computed would-save numbers
	// and rewrote nothing, so it cannot recover an over-limit request.
	ShadowOnly bool
}

// ErrCompactionUnavailable is returned by the installed compactor closure
// when recovery is impossible: compaction is off (no pipeline), or the
// pipeline has no scorer. The executor's guard distinguishes it from a
// compaction ATTEMPT that failed mid-walk (those can still have freed
// something — a partially rewritten history stays consistent) so the
// surfaced guidance is accurate.
var ErrCompactionUnavailable = errors.New("context compaction unavailable")

// maxContextCompactionRounds caps the reactive compaction+retry rounds per
// RunLoop invocation (B4): one failed request → compaction → retry is the
// recovery; a second is the safety margin for a provider that reports the
// limit at a level the first pass could not clear (the frozen prefix keeps
// ~25% of history byte-identical, so a first pass may free too little).
// Two compactions that still leave the request over the limit mean the
// window is simply gone: fail with the typed guidance instead of spinning.
const maxContextCompactionRounds = 2

var (
	contextCompactorMu     sync.RWMutex
	contextCompactor       ContextCompactor
	handoffPercentProvider func() int
	// minFreedPercentProvider is the dynamic lookup for the minimum-freed
	// floor (compaction-min-freed-percent). It lives in this same var block so
	// the one RWMutex covers every process-wide guard hook (D14/Concurrency).
	minFreedPercentProvider func() int
	subagentHandoffHook     func(sessionID string)
	// compactionNoticeHook reports every compaction the guard mediates to the
	// surface that shows it inline (the TUI transcript, via cmd/late). It lives in
	// this same var block so the one RWMutex covers every process-wide guard hook,
	// exactly like the two above it.
	compactionNoticeHook func(common.CompactionNotice)
)

const (
	defaultHandoffPercent = 80
	minHandoffPercent     = 50
	maxHandoffPercent     = 90
)

// minEffectiveFreedTokens floor constants. They MIRROR
// appconfig.DefaultCompactionMinFreedPercent / MinCompactionMinFreedPercent /
// MaxCompactionMinFreedPercent (12, 1, 50) exactly as the trio above mirrors
// appconfig's compaction-handoff-percent constants: internal/executor must
// not import internal/config, so the resolved value crosses the layer boundary
// only through SetMinFreedPercentProvider and these bounds are the local copy
// used to distrust an out-of-range provider. `1` restores the pre-rule
// behaviour ("any savings earns a retry").
const (
	defaultMinFreedPercent = 12
	minMinFreedPercent     = 1
	maxMinFreedPercent     = 50
)

// SetHandoffPercentProvider installs a dynamic lookup for the configurable
// pre-flight compaction and subagent graceful-handoff percentage (50..90).
func SetHandoffPercentProvider(fn func() int) {
	contextCompactorMu.Lock()
	defer contextCompactorMu.Unlock()
	handoffPercentProvider = fn
}

func getHandoffPercent() int {
	contextCompactorMu.RLock()
	fn := handoffPercentProvider
	contextCompactorMu.RUnlock()
	if fn == nil {
		return defaultHandoffPercent
	}
	v := fn()
	if v < minHandoffPercent || v > maxHandoffPercent {
		return defaultHandoffPercent
	}
	return v
}

// SetMinFreedPercentProvider installs a dynamic lookup for the configurable
// minimum-freed floor (1..50): the smallest percentage of the model's context
// window a guard-mediated compaction pass must reclaim for another pass — or a
// retried request — to be worth the prompt-cache break it caused.
func SetMinFreedPercentProvider(fn func() int) {
	contextCompactorMu.Lock()
	defer contextCompactorMu.Unlock()
	minFreedPercentProvider = fn
}

func getMinFreedPercent() int {
	contextCompactorMu.RLock()
	fn := minFreedPercentProvider
	contextCompactorMu.RUnlock()
	if fn == nil {
		return defaultMinFreedPercent
	}
	v := fn()
	if v < minMinFreedPercent || v > maxMinFreedPercent {
		return defaultMinFreedPercent
	}
	return v
}

// minEffectiveFreedTokens is the floor, in tokens, a guard-mediated pass must
// clear for another pass or another request to be worth its cache break. An
// unknown window returns 0: no declared window, no fraction, and the guard
// stays dark rather than escalate blind (same discipline as the TUI's
// auto-compact trigger, which never fires on an undisclosed window).
//
// The floor is the configured percentage of the WINDOW, never of the estimated
// usage: "what share of the window did this pass reclaim" is the question the
// rule answers, and a percentage of a shrinking usage would lower the bar as
// the bar is being measured.
func minEffectiveFreedTokens(ctxSize int) int {
	if ctxSize <= 0 {
		return 0
	}
	floor := ctxSize * getMinFreedPercent() / 100
	if floor < 1 {
		return 1
	}
	return floor
}

// SetSubagentHandoffHook installs a callback invoked whenever a subagent ends
// via a graceful context-window handoff so the TUI counters stay updated.
func SetSubagentHandoffHook(fn func(sessionID string)) {
	contextCompactorMu.Lock()
	defer contextCompactorMu.Unlock()
	subagentHandoffHook = fn
}

func notifySubagentHandoff(sessionID string) {
	contextCompactorMu.RLock()
	fn := subagentHandoffHook
	contextCompactorMu.RUnlock()
	if fn != nil {
		fn(sessionID)
	}
}

// SetCompactionNoticeHook installs a callback invoked once per compaction pass
// the guard mediates, and once per escalation decision it makes — the transcript
// line that says what happened to a session's context. It is registered exactly
// like SetSubagentHandoffHook above: process-wide, replaceable with nil, and
// guarded by the same mutex.
//
// The value type is common.CompactionNotice rather than an executor type because
// the consumer is internal/tui, which must not import this package — the same
// reason RetryEvent crosses on a common type.
func SetCompactionNoticeHook(fn func(common.CompactionNotice)) {
	contextCompactorMu.Lock()
	defer contextCompactorMu.Unlock()
	compactionNoticeHook = fn
}

// notifyCompactionNotice hands one notice to the installed hook, if any. The
// closure is read under the read lock and CALLED after releasing it: no lock may
// be held across a callback that re-enters the program (cmd/late's hook sends on
// the TUI's unbuffered channel), which is the discipline every hook here follows.
func notifyCompactionNotice(notice common.CompactionNotice) {
	contextCompactorMu.RLock()
	fn := compactionNoticeHook
	contextCompactorMu.RUnlock()
	if fn != nil {
		fn(notice)
	}
}

// compactionNoticeFrom builds the notice for one guard-mediated pass. Kind comes
// from the REQUEST and the REPORT, because that pair is what says which lever ran:
// TruncateTailToTokens is the oversized-tool-result pass (Stage 3B), Emergency is
// the ladder's aggressive step, and a report with archived turns is the only
// evidence of eviction the executor holds. A shadow run and an error overwrite
// everything else — a report-only pass rewrote nothing, and calling a failed pass
// by the mechanism it intended would describe work that did not happen.
//
// ContextWindow is read off the session's own client (nil-session and nil-client
// guarded): the window is per-agent here, since a subagent may point at a
// different model than the root, and 0 means "no declared window", which the
// renderer renders without any percentage clause rather than inventing one.
func compactionNoticeFrom(ctx context.Context, req ContextCompactionRequest, o contextCompactionOutcome) common.CompactionNotice {
	notice := common.CompactionNotice{
		AgentID:           common.GetOrchestratorID(ctx),
		Kind:              common.CompactionNoticeElide,
		Emergency:         req.Emergency,
		TokensSaved:       o.report.TokensSaved,
		MessagesCompacted: o.report.MessagesCompacted,
	}
	switch {
	case o.err != nil:
		// An error overwrites the intended lever: naming the pass by what it was
		// going to do would describe work that did not happen.
		notice.Kind = common.CompactionNoticeFailed
	case o.report.ShadowOnly:
		// Report-only rewrote nothing, whatever lever was requested.
		notice.Kind = common.CompactionNoticeShadow
	case req.TruncateTailToTokens > 0:
		notice.Kind = common.CompactionNoticeTruncate
	}
	// The remaining case is elide — INCLUDING an Emergency request. The guard's
	// port type (CompactionReport) carries no archived-turn count, so a request
	// that was ALLOWED to evict cannot be REPORTED as having evicted: the line
	// would claim "N turns archived" for a pass that only relocated segments.
	// req.Emergency is still carried on the notice's own flag, so a renderer can
	// say "the aggressive step" without inventing an eviction; when the port
	// grows an EvictedTurns field, the evict Kind belongs here.
	if o.err == nil && !o.report.ShadowOnly {
		notice.Kind = common.CompactionNoticeElide
		if req.TruncateTailToTokens > 0 {
			notice.Kind = common.CompactionNoticeTruncate
		}
	}
	if req.Session != nil {
		if c := req.Session.Client(); c != nil {
			notice.ContextWindow = c.ContextSize()
		}
	}
	// A client that never discovered a window reports -1, its own "unknown"
	// sentinel. The notice's contract is 0 = no declared window, and the renderer
	// keys its whole percentage clause off that, so the sentinel is normalised
	// HERE rather than leaking a negative denominator that would print as a
	// negative percentage.
	if notice.ContextWindow < 0 {
		notice.ContextWindow = 0
	}
	return notice
}

func outputReserveFor(ctxSize int) int {
	if ctxSize <= 0 {
		return 0
	}
	reserve := ctxSize * 10 / 100
	switch {
	case ctxSize >= 20480:
		if reserve < 2048 {
			reserve = 2048
		} else if reserve > 16384 {
			reserve = 16384
		}
	case ctxSize >= 4096:
		if reserve < 512 {
			reserve = 512
		} else if reserve > 4096 {
			reserve = 4096
		}
	default:
		if reserve < 1 {
			reserve = 1
		}
	}
	return reserve
}

func inputBudgetFor(ctxSize int) int {
	if ctxSize <= 0 {
		return 0
	}
	b := ctxSize - outputReserveFor(ctxSize)
	if b < 1 {
		return 1
	}
	return b
}

const handoffPromptText = "[CONTEXT LIMIT HANDOFF REQUIRED]\nYou have reached the subagent context window threshold. Tools are disabled for this final turn.\nWrite a concise, information-dense handoff summary for the orchestrator so no progress is lost and a fresh subagent can seamlessly resume if needed. Use these exact sections:\n\n## Completed Work\n## Files Modified\n## Key Findings\n## Remaining Work & Next Steps"

// SetContextCompactor installs c as the process-wide context-exhaustion
// compactor consulted by RunLoop's safeguard. The root agent and every
// subagent call it with their own session (and Emergency flag) in
// ContextCompactionRequest, mirroring SetToolResultCompactor's process-wide
// hook registration. Pass nil to disable the safeguard — RunLoop then surfaces
// ErrContextExceeded with its recovery guidance untouched.
func SetContextCompactor(c ContextCompactor) {
	contextCompactorMu.Lock()
	defer contextCompactorMu.Unlock()
	contextCompactor = c
}

// getContextCompactor returns the installed compactor (nil when none).
func getContextCompactor() ContextCompactor {
	contextCompactorMu.RLock()
	defer contextCompactorMu.RUnlock()
	return contextCompactor
}

// contextCompactionOutcome summarizes one guard-mediated compaction run for
// the TUI status surface and the run's durable error log.
type contextCompactionOutcome struct {
	report CompactionReport
	err    error
}

// summary renders the one-line status for the compaction the guard ran:
// the token delta and the message count, plus the failure reason when the
// run did not complete. The wording matches the TUI's compaction status
// style ("saved ~N tokens") so the two surfaces read consistently.
func (o contextCompactionOutcome) summary() string {
	if o.err != nil {
		if errors.Is(o.err, ErrCompactionUnavailable) {
			return "context limit hit — auto-compaction unavailable (compaction-mode off or no scorer)"
		}
		return fmt.Sprintf("context limit hit — auto-compaction failed: %v", o.err)
	}
	if o.report.ShadowOnly {
		// A shadow run reports honestly and rewrites nothing: it cannot
		// recover the request, and the summary must not pretend it did.
		return fmt.Sprintf("context limit hit — compaction is report-only (would save ~%d tokens); enable compaction-mode to apply", o.report.TokensSaved)
	}
	return fmt.Sprintf("context limit hit — auto-compacted (saved ~%d tokens, %d messages compacted)", o.report.TokensSaved, o.report.MessagesCompacted)
}

// freedNothingSummary is the outcome wording for a run that completed but
// released nothing — the give-up branch's "why" line.
const freedNothingSummary = "auto-compaction ran but freed nothing"

// freedSomething reports whether a completed run actually shrank the
// conversation: the executor may only spend a retry on a request whose
// token count strictly decreased. Shadow-mode reports never free anything.
func (o contextCompactionOutcome) freedSomething() bool {
	return o.err == nil && !o.report.ShadowOnly && o.report.TokensSaved > 0
}

// freedEnoughForWindow reports whether a completed pass reclaimed at least
// minEffectiveFreedTokens(ctxSize) — the share of the window that pays for the
// prompt-cache break the pass itself caused. It is deliberately a wrapper
// around freedSomething(), never a modification of it: "did the token count go
// down" and "did it go down ENOUGH to be worth paying for again" are different
// questions, and the first one is pinned independently.
//
// The denominator is the model's context WINDOW and the numerator is the pass's
// OWN report: TokensSaved is history-only, while CalibratedEstimatedTokens()
// includes the system prompt and the tool definitions — overhead no history pass
// can attribute to itself. So the ratio reads exactly as the rule intends:
// "what share of the window did this pass reclaim".
func (o contextCompactionOutcome) freedEnoughForWindow(ctxSize int) bool {
	return o.freedSomething() && o.report.TokensSaved >= minEffectiveFreedTokens(ctxSize)
}

// ranButFreedTooLittle reports a pass that COMPLETED and is known to have
// freed too little to matter. An errored or unavailable pass is not judged:
// it never proved anything about how loose the context is, and the aggressive
// stage still holds levers (cache-guard bypass, frozen re-walk, emergency
// eviction) a failed standard pass never reached.
func (o contextCompactionOutcome) ranButFreedTooLittle(ctxSize int) bool {
	return o.err == nil && !o.freedEnoughForWindow(ctxSize)
}

// runContextCompaction invokes the installed compactor. A nil compactor yields
// an outcome carrying ErrCompactionUnavailable, so callers handle
// "no hook installed" and "hook ran but cannot recover" through one path.
// Failures are not logged here: the executor layer has no diagnostics sink
// (raw stderr would paint over the TUI's alt-screen), and the outcome is
// always surfaced to the caller — both the retry status line and the
// terminal error carry the compaction summary verbatim.
//
// The transcript notice is emitted HERE rather than at the call sites, and that
// placement is the design: every stage of the ladder — pre-flight 1, pre-flight
// 2, the reactive round, the root's Stage 3B truncation, every subagent — funnels
// through this one function, so exactly one line appears per pass that RAN, with
// no producer to remember at each of the five sites. The nil-compactor return
// deliberately reports nothing: a pass that never ran has no outcome to
// announce, and a line for it would claim a compaction the session never had
// (which is what the "Stage 2 was skipped ⇒ no notice" test pins).
func runContextCompaction(ctx context.Context, req ContextCompactionRequest) contextCompactionOutcome {
	c := getContextCompactor()
	if c == nil {
		return contextCompactionOutcome{err: ErrCompactionUnavailable}
	}
	report, err := c(ctx, req)
	outcome := contextCompactionOutcome{report: report, err: err}
	notifyCompactionNotice(compactionNoticeFrom(ctx, req, outcome))
	return outcome
}

// notifyEscalatedCompaction reports the decision that ENDED the ladder, as
// distinct from the pass that triggered it: the last pass freed less than
// compaction-min-freed-percent of the window, so the guard stopped compacting
// instead of paying another re-prefill for the same marginal gain.
//
// Emitted from the two escalation sites (the pre-flight Stage-2 skip and the
// reactive give-up), never from runContextCompaction: it is not a pass, and the
// renderer draws it with its own glyph for exactly that reason. The pass line and
// this line together are the honest story — one says what was reclaimed, the other
// says why nothing further ran and where the remainder went.
//
// sess is required, not a convenience: the reactive site sits BEFORE the
// sess.IsSubagent() branch and therefore fires for the root as well as for a
// subagent, and the two end differently — the subagent hands the remainder to the
// orchestrator, the root returns a typed verdict and stops. That is what HandedOff
// records, and it cannot be read off AgentID: the root carries common.MainAgentID,
// so a non-empty AgentID is true of both. AgentID is still populated for both
// because the TUI routes the notice with it (an empty id falls back to the root,
// which happens to be right for the root and WRONG for a subagent).
// A nil session is treated as the root — there is no handoff target to name.
func notifyEscalatedCompaction(ctx context.Context, sess *session.Session, o contextCompactionOutcome, ctxSize int) {
	notifyCompactionNotice(common.CompactionNotice{
		AgentID:           common.GetOrchestratorID(ctx),
		Kind:              common.CompactionNoticeEscalated,
		Emergency:         true,
		TokensSaved:       o.report.TokensSaved,
		MessagesCompacted: o.report.MessagesCompacted,
		ContextWindow:     ctxSize,
		MinFreedPercent:   getMinFreedPercent(),
		HandedOff:         sess != nil && sess.IsSubagent(),
	})
}

// contextExceededGuidance renders the terminal error surfaced when the
// guard cannot recover: the typed guidance (what happened, the manual
// recovery steps) plus the observed compaction outcome so the user knows
// WHY the automatic path gave up.
func contextExceededGuidance(err error, outcome contextCompactionOutcome) error {
	summary := outcome.summary()
	if outcome.err == nil && !outcome.freedSomething() {
		summary = freedNothingSummary
	}
	return fmt.Errorf("%w: %s", err, summary)
}

// contextExceededFreedTooLittle is the verdict when a pass freed something and
// still did not buy back its cache break: "freed nothing" would be a lie, and
// "retry" is exactly the re-prefill being refused. It therefore names the
// freed tokens, the window, and the percentage floor, and says the ladder
// stopped. contextExceededGuidance stays as-is — a different reason deserves
// its own line, since telling a user to compact again is precisely what just
// proved not worth it.
func contextExceededFreedTooLittle(err error, outcome contextCompactionOutcome, ctxSize int) error {
	freed := outcome.report.TokensSaved
	pct := 0
	if ctxSize > 0 {
		pct = freed * 100 / ctxSize
	}
	return fmt.Errorf("%w: auto-compaction freed ~%d of %d tokens (%d%% of the window, below the %d%% minimum) — too little to pay back the prompt-cache break it caused, so no further compaction pass or retried request was issued",
		err, freed, ctxSize, pct, getMinFreedPercent())
}

// isContextExceeded reports whether err is (or wraps) the typed sentinel.
func isContextExceeded(err error) bool {
	return errors.Is(err, client.ErrContextExceeded)
}

// normalizeContextGuidance collapses whitespace runs in a summary so the
// one-line status stays one line.
func normalizeContextGuidance(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
