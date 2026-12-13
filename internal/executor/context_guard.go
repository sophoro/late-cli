package executor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"late/internal/client"
	"late/internal/common"
	"late/internal/compaction"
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
	// ElideStore is where text the guard removes is PARKED before it leaves
	// history, so it stays readable through the expand tool instead of being
	// destroyed. It is the store argument for the truncation stages and the
	// archive target of the Stage 3A′ continuation digest. No store is reachable
	// from a session, so it crosses the layer boundary on the request, stamped
	// by the executor from the process-wide hook installed with
	// SetContextElideStore (cmd/late points it at the same store the compaction
	// pipeline and the expand tool share). nil is today's behaviour: a
	// truncation can then only shorten text in place, and the continuation stage
	// declines rather than delete a range it cannot archive.
	ElideStore session.ElideStore
	// SummariseCondensed asks a model to condense items for the given kind. nil
	// means no summariser is wired, which is the default and reproduces today's
	// behaviour byte for byte. Set by cmd/late only when the agent is allowed to
	// spend tokens on it.
	//
	// A func field, not an interface: the executor must not import anything new,
	// and the caller's permission decision (which agent may pay for a digest) is
	// a closure concern, exactly like the per-agent apply policy in executor.go.
	SummariseCondensed func(ctx context.Context, items []SummarisableItem, kind SummaryKind) (Summary, error)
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
//
// The executor REPORTS more than it DECIDES on. Exactly three fields —
// TokensSaved, MessagesCompacted, ShadowOnly — drive recovery below
// (freedSomething, freedEnoughForWindow, ranButFreedTooLittle); every other
// field carries the pass's own figures onward to the transcript line this
// guard is the sole producer of. A zero in one of those reporting fields means
// "the pass reported nothing of that kind" — never "assume a value", and never
// a number a decision may lean on.
type CompactionReport struct {
	// TokensSaved is the estimated token delta the pass achieved.
	TokensSaved int
	// MessagesCompacted counts messages rewritten by the pass.
	MessagesCompacted int
	// ShadowOnly marks a report-only run: it computed would-save numbers
	// and rewrote nothing, so it cannot recover an over-limit request.
	ShadowOnly bool

	// --- Reporting fields: what the pass actually did, for the transcript
	// line this guard is the sole producer of (compactionNoticeFrom). None of
	// them is read by a recovery decision — freedSomething, freedEnoughForWindow
	// and ranButFreedTooLittle answer "did the conversation shrink" from
	// TokensSaved/MessagesCompacted/ShadowOnly alone, and they must stay that
	// way. They are here because the pass's own report is the ONLY source of
	// these numbers, and the guard sits between that report and the line.
	SegmentsElided                    int    // segments relocated into the store
	TokensBefore                      int    // history token sum before the pass
	TokensAfter                       int    // history token sum after the pass
	EvictedTurns                      int    // whole turns archived by the emergency fallback
	ArchiveID                         string // store id holding archived material (`expand id=`)
	ReasoningStripped, ReasoningBytes int
	WriteArgsElided, WriteArgsBytes   int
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
	// summariseCondensedProvider is the dynamic source of the request field of
	// the same name: the model-backed condenser Stage 3A′ spends. It is nil by
	// default, which is what keeps the whole stage inert (and every existing
	// ladder byte-identical) until cmd/late wires one for the agents that are
	// allowed to pay for it.
	summariseCondensedProvider func(ctx context.Context, items []SummarisableItem, kind SummaryKind) (Summary, error)
	// contextElideStore is the relocation target threaded on every request the
	// executor builds for a stage that removes text. nil means "no store wired",
	// i.e. today's lossy truncation.
	contextElideStore session.ElideStore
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

// compactionNoticeFrom builds the notice for one guard-mediated pass. The notice
// carries the pass's own counts — the history sums either side of the run,
// relocated segments, archived turns, the archive id, and the per-mechanism
// provenance — copied straight out of the report, which is the only place those
// figures exist. Kind comes from the REQUEST and the REPORT, because that pair is
// what says which lever ran: TruncateTailToTokens is the oversized-tool-result
// pass (Stage 3B), Emergency is the ladder's aggressive step, and the report's
// archived-turn count — which the port now carries — is the evidence of eviction,
// so an emergency pass that removed whole turns is no longer reported as a
// lossless elision. A shadow run and an error overwrite everything else — a
// report-only pass rewrote nothing, and calling a failed pass by the mechanism it
// intended would describe work that did not happen.
//
// ContextWindow is read off the session's own client (nil-session and nil-client
// guarded): the window is per-agent here, since a subagent may point at a
// different model than the root, and 0 means "no declared window", which the
// renderer renders without any percentage clause rather than inventing one.
func compactionNoticeFrom(ctx context.Context, req ContextCompactionRequest, o contextCompactionOutcome) common.CompactionNotice {
	notice := common.CompactionNotice{
		AgentID:           common.GetOrchestratorID(ctx),
		Emergency:         req.Emergency,
		TokensSaved:       o.report.TokensSaved,
		TokensBefore:      o.report.TokensBefore,
		TokensAfter:       o.report.TokensAfter,
		MessagesCompacted: o.report.MessagesCompacted,
		SegmentsElided:    o.report.SegmentsElided,
		EvictedTurns:      o.report.EvictedTurns,
		ArchiveID:         o.report.ArchiveID,
		ReasoningStripped: o.report.ReasoningStripped,
		ReasoningBytes:    o.report.ReasoningBytes,
		WriteArgsElided:   o.report.WriteArgsElided,
		WriteArgsBytes:    o.report.WriteArgsBytes,
	}
	// One table, one order, and the same order internal/tui's own producer uses
	// (update.go compactionNoticeFromReport): an error names neither lever, a
	// report-only pass rewrote nothing whatever was requested, and among the
	// mutating mechanisms the LOSSY one wins the wording, because "whole turns
	// archived" is the fact a reader must not miss under a promise that
	// everything is expandable.
	switch {
	case o.err != nil:
		notice.Kind = common.CompactionNoticeFailed
	case o.report.ShadowOnly:
		notice.Kind = common.CompactionNoticeShadow
	case o.report.EvictedTurns > 0:
		notice.Kind = common.CompactionNoticeEvict
	case req.TruncateTailToTokens > 0:
		notice.Kind = common.CompactionNoticeTruncate
	default:
		notice.Kind = common.CompactionNoticeElide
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
		// recover the request, and the summary must not pretend it did. The
		// load-bearing fact is that NOTHING was removed, so the freed-zero can
		// never be read as "we tried and failed"; the line names the pass for
		// what it was (a measurement) and carries no instruction, because
		// whoever reads it may be a subagent, whose compaction mode is
		// inherited and therefore not something it can change from inside the
		// run. This stays consistent with freedNothingSummary below (the
		// terminal give-up line for the same run) and with the escalated
		// notice, which is only ever emitted for a pass that really freed
		// something and therefore never quotes a shadow pass's would-save.
		return fmt.Sprintf("context limit hit — nothing was removed: this pass measured rather than tidied (compaction-mode: shadow, would save ~%d tokens)", o.report.TokensSaved)
	}
	return fmt.Sprintf("context limit hit — auto-compacted (saved ~%d tokens, %d messages compacted)", o.report.TokensSaved, o.report.MessagesCompacted)
}

// freedNothingSummary is the outcome wording for a run that completed but
// released nothing — the give-up branch's "why" line. It is what a report-only
// run surfaces terminally too (contextExceededGuidance overrides summary() for
// every completed pass that freed nothing), and it stays accurate for one:
// nothing was released, whether the pass was declined or simply found nothing.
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

// ranButFreedTooLittle reports a pass that COMPLETED, was PERMITTED TO MUTATE,
// and is known to have freed too little to matter — the only outcome that says
// anything about how loose the context is.
//
// An errored or unavailable pass is not judged: it never proved anything about
// how loose the context is, and the aggressive stage still holds levers
// (cache-guard bypass, frozen re-walk, emergency eviction) a failed standard
// pass never reached.
//
// A shadow / report-only pass is not judged either, for the same reason seen
// from the other side: it was FORBIDDEN to free anything, so its zero measures
// its own permissions rather than the looseness of the history. freedSomething()
// is false by construction for it, whatever its would-save numbers claim, and
// under the shipped default mode every subagent's Stage 1 completes exactly that
// way — treating that absence of action as "nothing loose here" would skip the
// aggressive pass for every subagent and send it to the terminal handoff on the
// strength of a run that was never allowed to act. The !o.report.ShadowOnly term
// is what requires a pass that could actually mutate; it leaves
// freedSomething()/freedEnoughForWindow() answering their own two questions
// untouched, and it deliberately does NOT set err, so a shadow run stays
// "completed" everywhere else (its notice is Kind shadow, not failed).
func (o contextCompactionOutcome) ranButFreedTooLittle(ctxSize int) bool {
	return o.err == nil && !o.report.ShadowOnly && !o.freedEnoughForWindow(ctxSize)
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
// Both sites therefore only ever fire for a pass that could ACTUALLY mutate: the
// reactive one requires freedSomething(), and the pre-flight one reaches this only
// through ranButFreedTooLittle, which excludes a report-only run. That is what
// keeps the renderer's "freed N of W, below the floor" honest — a shadow run's
// would-save number can never be quoted as a reclaimed one, nor its forced zero
// as a shortfall.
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

// SetSummariseCondensedProvider installs fn as the process-wide source of
// ContextCompactionRequest.SummariseCondensed — the model-backed condenser the
// Stage 3A′ continuation digest spends. cmd/late installs it (nil to switch the
// stage off), and the closure it installs is where the PER-AGENT permission
// decision lives: only an agent allowed to spend tokens on a digest should get a
// non-nil answer. Registered exactly like every other hook here, under the same
// RWMutex.
func SetSummariseCondensedProvider(fn func(ctx context.Context, items []SummarisableItem, kind SummaryKind) (Summary, error)) {
	contextCompactorMu.Lock()
	defer contextCompactorMu.Unlock()
	summariseCondensedProvider = fn
}

func getContextSummariser() func(ctx context.Context, items []SummarisableItem, kind SummaryKind) (Summary, error) {
	contextCompactorMu.RLock()
	defer contextCompactorMu.RUnlock()
	return summariseCondensedProvider
}

// SetContextElideStore installs store as the process-wide relocation target
// threaded onto the requests the executor builds for stages that remove text —
// the oversized-tool-result truncation and the Stage 3A′ continuation digest.
// cmd/late points it at the same store the compaction pipeline writes and the
// expand tool reads, which is what makes a removed span recoverable; pass nil to
// leave the guard without one, in which case the continuation stage declines and
// a truncation degrades to today's in-place shortening.
func SetContextElideStore(store session.ElideStore) {
	contextCompactorMu.Lock()
	defer contextCompactorMu.Unlock()
	contextElideStore = store
}

func getContextElideStore() session.ElideStore {
	contextCompactorMu.RLock()
	defer contextCompactorMu.RUnlock()
	return contextElideStore
}

// --- Stage 3A′: summarise-and-continue -------------------------------------

const (
	// continueKeptTail is how many trailing messages a continuation digest never
	// touches: the exchange the subagent is working on RIGHT NOW is the one thing
	// it cannot afford to lose, and it is also the cheapest part of the history
	// to keep — elision and eviction already reach it.
	continueKeptTail = 4

	// maxContinueSummaries is the bound on how many context summaries ONE
	// history may carry. It is counted over the history on every call rather
	// than read from a counter, because a counter resets per call while the
	// history keeps its digests: the only trustworthy bound on how many
	// summaries a session already has is the history itself. At the bound the
	// stage stops trying, so a run that keeps hitting the window ends via the
	// terminal handoff instead of digesting digests.
	maxContinueSummaries = 2
)

// summariseToContinue is Stage 3A′: before giving up on a subagent, condense
// the part of its history that elision can never shrink — the frozen head and
// the pure-prose turns — and let the run keep going. The terminal handoff was
// the only model-written text we ever produced, and it ended the run.
//
// It returns (true, freed) only when a digest was actually stored, and
// (false, 0) on EVERY refusal, so the caller's terminal path runs exactly as it
// did before. Nothing here half-applies: the range is measured, condensed,
// archived and swapped, and any step that declines does so before the first
// write (session.ApplyContextSummary is itself all-or-nothing).
//
// The refusals, in the order they are cheap to check:
//
//   - not a subagent (or no session): the root's conversation belongs to the
//     user, this costs money, and no root-side change is in scope. The decision
//     reads the session, never a new global.
//   - no SummariseCondensed wired: today's behaviour, byte for byte.
//   - no declared window: no window means no floor, and the guard stays dark
//     rather than summarise blind (the same discipline as minEffectiveFreedTokens).
//   - the history already carries maxContinueSummaries digests.
//   - no eligible contiguous range (see continuationRange).
//   - no ElideStore: the range could not be archived, so replacing it would be
//     a deletion. Declining is the honest answer; see archiveReplacedRange for
//     exactly what IS recoverable afterwards.
//   - the digest would free less than minEffectiveFreedTokens(window): one
//     re-prefill is paid per summary, so a marginal summary is a net loss.
func summariseToContinue(ctx context.Context, req ContextCompactionRequest) (bool, int) {
	sess := req.Session
	if sess == nil || !sess.IsSubagent() {
		return false, 0
	}
	if req.SummariseCondensed == nil {
		return false, 0
	}
	if ctx.Err() != nil {
		return false, 0
	}
	ctxSize := 0
	if c := sess.Client(); c != nil {
		ctxSize = c.ContextSize()
	}
	if ctxSize <= 0 {
		return false, 0
	}
	floor := minEffectiveFreedTokens(ctxSize)

	history := sess.HistorySnapshot()
	if countContextSummaries(history) >= maxContinueSummaries {
		return false, 0
	}
	from, to, ok := continuationRange(history)
	if !ok {
		return false, 0
	}
	victims := history[from:to]
	freedBefore := tokenEstimateMessages(victims)
	if freedBefore < floor {
		// Not worth the model call either: no digest of this range can pay for
		// the re-prefill it would cause.
		return false, 0
	}

	items := summarisableItems(victims, toolNamesByCallID(history))
	if len(items) == 0 {
		return false, 0
	}
	summary, err := req.SummariseCondensed(ctx, items, SummaryContinuation)
	if err != nil || summaryNarrativeEmpty(summary) {
		// A failed or empty answer must not cost the run its state. The local
		// digest is free, deterministic and carries the same Facts, so the
		// difference between a working model and a broken one is only prose.
		summary = LocalDigest(items, SummaryContinuation)
	}
	// FACTS ARE NEVER THE MODEL'S: whatever came back, the stored facts are the
	// Go-computed ones. A weak, truncated or hostile model cannot lose which
	// files this run edited.
	summary.Facts = ExtractFacts(items)

	// STORE, DO NOT DISCARD. ApplyContextSummary replaces the range with one
	// message and keeps no copy of what it replaced, so every replaced turn is
	// parked in the request's elide store first and its ids are written into the
	// digest. The precise limit of what that recovers: the TEXT of each replaced
	// message (assistant prose plus its tool-call arguments, tool results, user
	// turns) and nothing else — roles survive only as a label in the digest, and
	// timestamps and tool_call ids do not. Without a store the range would simply
	// vanish, so the stage declines instead.
	if req.ElideStore == nil {
		return false, 0
	}
	archived := planArchivedTurns(victims)
	text := renderContinuationDigest(summary, archived)

	freed := freedBefore - len(text)/transcriptCharPerToken
	if freed < floor {
		// The digest is itself new context: the honest saving subtracts it.
		return false, 0
	}

	// Archive BEFORE the swap: a Put that lands and an Apply that then fails
	// leaves text in the store that is still in history (harmless, and ids are
	// content-addressed and idempotent), whereas the reverse order would leave a
	// replaced range with nowhere to read from.
	for _, a := range archived {
		req.ElideStore.Put(a.id, a.text)
	}
	msg := client.ChatMessage{Role: "user", Content: client.TextContent(text)}
	if err := sess.ApplyContextSummary(msg, from, to); err != nil {
		return false, 0
	}
	return true, freed
}

// continuationRange picks the [from,to) span a continuation digest may replace.
//
// It takes the OLDEST eligible run, because that is precisely what the other
// levers cannot reach: elision only shrinks large tool results, and eviction is
// refused once its own floor is not cleared — while the head of the transcript
// and its plain-prose turns stay byte-identical and unshrinkable forever. It
// stops continueKeptTail messages short of the end, never swallows an existing
// digest or a mid-conversation system turn, and never starts at 0 (history[0] is
// the frozen prompt anchor, and ApplyContextSummary refuses it; refusing here
// too means one early, readable NO rather than an error from downstream).
func continuationRange(history []client.ChatMessage) (int, int, bool) {
	limit := len(history) - continueKeptTail
	if limit < 2 {
		return 0, 0, false // nothing but the frozen head and the live tail
	}
	from := 1
	for from < limit && session.IsContextSummary(history[from]) {
		from++ // start AFTER an existing digest: a range may never contain one
	}
	to := from
	for to < limit {
		m := history[to]
		if session.IsContextSummary(m) || m.Role == "system" {
			break
		}
		to++
	}
	from, to = closeToolCallGroups(history, from, to)
	if to <= from {
		return 0, 0, false
	}
	return from, to, true
}

// closeToolCallGroups adjusts [from,to) so the replacement never splits a
// tool-call group. Strict OpenAI-compatible endpoints reject a tool result whose
// tool_call_id names no call in the request, and an assistant turn left without
// its results forces SanitizeForRequest to invent an interrupted placeholder for
// every one of them — so a result whose call is outside the range is dropped
// from the head, and a trailing assistant is pulled in ONLY together with every
// result it issued, or dropped.
func closeToolCallGroups(history []client.ChatMessage, from, to int) (int, int) {
	issued := map[string]bool{}
	for i := from; i < to; i++ {
		for _, tc := range history[i].ToolCalls {
			if tc.ID != "" {
				issued[tc.ID] = true
			}
		}
	}
	for from < to && history[from].Role == "tool" && !issued[history[from].ToolCallID] {
		from++
	}
	for to < len(history) && history[to].Role == "tool" && issued[history[to].ToolCallID] {
		to++
	}
	for to > from && unansweredTailCall(history, from, to) {
		to--
	}
	return from, to
}

// unansweredTailCall reports whether the message ending the range is an
// assistant turn carrying a call whose result is not inside the range.
func unansweredTailCall(history []client.ChatMessage, from, to int) bool {
	last := history[to-1]
	if last.Role != "assistant" || len(last.ToolCalls) == 0 {
		return false
	}
	answered := map[string]bool{}
	for i := from; i < to; i++ {
		if history[i].Role == "tool" {
			answered[history[i].ToolCallID] = true
		}
	}
	for _, tc := range last.ToolCalls {
		if tc.ID == "" || !answered[tc.ID] {
			return true
		}
	}
	return false
}

// toolNamesByCallID maps every tool_call id in the snapshot to the tool that
// issued it, so a tool-result message can be attributed when it is rendered for
// the summariser (the call and the result are separate history entries).
func toolNamesByCallID(msgs []client.ChatMessage) map[string]string {
	out := map[string]string{}
	for _, m := range msgs {
		for _, tc := range m.ToolCalls {
			if tc.ID != "" && tc.Function.Name != "" {
				out[tc.ID] = tc.Function.Name
			}
		}
	}
	return out
}

// summarisableItems renders the replaced range for the summariser: prose turns
// as themselves, tool calls as items carrying the tool NAME plus its JSON
// arguments (that is where ExtractFacts reads an edited path from), and tool
// results as items named after the tool that produced them. A nil originTool is
// tolerated: an unattributed result simply loses its label, not its text.
func summarisableItems(msgs []client.ChatMessage, originTool map[string]string) []SummarisableItem {
	items := make([]SummarisableItem, 0, len(msgs))
	for _, m := range msgs {
		for _, tc := range m.ToolCalls {
			items = append(items, SummarisableItem{
				Role:     "assistant",
				ToolName: tc.Function.Name,
				Content:  tc.Function.Arguments,
			})
		}
		txt := m.Content.String()
		if txt == "" {
			continue
		}
		role := m.Role
		if role == "" {
			role = "user"
		}
		toolName := ""
		if m.Role == "tool" {
			toolName = originTool[m.ToolCallID]
		}
		items = append(items, SummarisableItem{Role: role, ToolName: toolName, Content: txt})
	}
	return items
}

// archivedTurn is one replaced message parked in the elide store under its
// content id.
type archivedTurn struct {
	id   string
	role string
	text string
}

// planArchivedTurns mints the store entry for every non-empty message in the
// range. Ids are content-addressed with the same scheme the elision pipeline
// uses (ContentID of the text, salted by role, "r:" prefix), so they parse as
// pointers everywhere a pointer parses, and re-planning identical text cannot
// mint a second record for it.
func planArchivedTurns(msgs []client.ChatMessage) []archivedTurn {
	out := make([]archivedTurn, 0, len(msgs))
	seen := map[string]bool{}
	for _, m := range msgs {
		text := archivedTurnText(m)
		if strings.TrimSpace(text) == "" {
			continue
		}
		id := compaction.ContentID(text, m.Role, "r")
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, archivedTurn{id: id, role: m.Role, text: text})
	}
	return out
}

// archivedTurnText is everything a history entry actually carries that a reader
// would want back: its text, plus any tool calls it issued (a handoff-worthy
// assistant turn often carries an edit in its arguments and nothing in its
// prose).
func archivedTurnText(m client.ChatMessage) string {
	if len(m.ToolCalls) == 0 {
		return m.Content.String()
	}
	var b strings.Builder
	b.WriteString(m.Content.String())
	for _, tc := range m.ToolCalls {
		fmt.Fprintf(&b, "\n[tool_call %s(%s)]", tc.Function.Name, tc.Function.Arguments)
	}
	return b.String()
}

// renderContinuationDigest builds the single stored message that replaces the
// range: the three narrative sections, then the harness-computed Facts (they
// are the part a model cannot be trusted with, so they are stored, not just
// kept in a field), then the ids the replaced originals were parked under.
func renderContinuationDigest(s Summary, archived []archivedTurn) string {
	var b strings.Builder
	b.WriteString("CONTINUATION CONTEXT SUMMARY: the older turns of this run were condensed into this message so it can keep working inside its context window. ")
	b.WriteString("The Facts block is computed by the harness from the replaced turns and is authoritative; the sections above it are a digest, so re-read a file rather than trusting a line you are unsure of.\n\n")
	writeDigestSection(&b, "Completed Work", s.CompletedWork)
	writeDigestSection(&b, "Key Findings", s.KeyFindings)
	writeDigestSection(&b, "Remaining Work & Next Steps", s.RemainingWork)
	writeDigestSection(&b, "Facts (computed, not authored)", factsText(s.Facts))
	if len(archived) > 0 {
		b.WriteString("## Replaced originals (recoverable via expand)\n")
		for _, a := range archived {
			role := a.role
			if role == "" {
				role = "message"
			}
			fmt.Fprintf(&b, "- id=%s (%s)\n", a.id, role)
		}
	}
	return b.String()
}

func writeDigestSection(b *strings.Builder, heading, body string) {
	fmt.Fprintf(b, "## %s\n", heading)
	if strings.TrimSpace(body) == "" {
		b.WriteString("(none recorded)\n")
	} else {
		b.WriteString(strings.TrimSpace(body))
		b.WriteString("\n")
	}
}

// countContextSummaries counts the digests already in a history — the bound the
// never-stack rule reads, because it is the only number that survives a new call.
func countContextSummaries(msgs []client.ChatMessage) int {
	n := 0
	for _, m := range msgs {
		if session.IsContextSummary(m) {
			n++
		}
	}
	return n
}

// summaryNarrativeEmpty reports whether a model answer wrote nothing usable, in
// which case the local digest is strictly better than storing an empty section
// set.
func summaryNarrativeEmpty(s Summary) bool {
	return strings.TrimSpace(s.CompletedWork) == "" &&
		strings.TrimSpace(s.KeyFindings) == "" &&
		strings.TrimSpace(s.RemainingWork) == ""
}

// tokenEstimateMessages is the same len/4-style estimate the summarise path
// uses: an estimate for budget arithmetic ("did this replacement pay for
// itself"), never for correctness.
func tokenEstimateMessages(msgs []client.ChatMessage) int {
	n := 0
	for _, m := range msgs {
		n += len(m.Role) + len(m.Content.String()) + len(m.ToolCallID)
		for _, tc := range m.ToolCalls {
			n += len(tc.Function.Name) + len(tc.Function.Arguments) + len(tc.ID)
		}
	}
	return n / transcriptCharPerToken
}
