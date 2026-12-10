package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"late/internal/client"
	"late/internal/common"
	"late/internal/compaction"
	"late/internal/tool"
)

// Full-history context compaction.
//
// CompactContext is the core both the /jev-compact-context command and the
// auto-trigger call: it walks the session history, segments every eligible
// message after the frozen prefix, scores the segments against the ongoing
// task, and relocates low-scoring segments into the elided-original store,
// replacing them in place with [[elided …]] pointer lines that the expand
// tool resolves. It reuses the compaction port's segmentation and scoring
// contract (internal/compaction) but owns the history walk, because the
// pipeline's tool-output path (CompactToolOutput) works one tool result at a
// time and knows nothing about history structure.
//
// Invariants (the upstream jev-compaction design):
//
//   - Frozen prefix: the work walk starts at index max(high-water mark,
//     max(1, len(history)/4)) and never below it, so the prompt-cache
//     anchor — the system prompt at index 0 plus the earliest exchanges —
//     stays byte-identical across compactions. The high-water mark is the
//     per-session, monotonic message index every completed mutating walk
//     has covered; it persists in the session meta sidecar
//     (CompactionHighWater), so the prefix is append-only across runs AND
//     restarts: it never shrinks, and messages below it are never scored or
//     rewritten. A walk that would mutate a message below the mark (a stale
//     mark over a shrunken history) fails loudly with ErrFrozenPrefix and
//     changes nothing — the reference's FrozenPrefixError analog.
//   - Existing pointers are preserved: [[elided …]] pointer lines inside a
//     partially-compacted message (e.g., from tool-result admission) are kept
//     verbatim — never re-segmented, never re-scored, never nested — while any
//     non-pointer text regions around them exceeding minCompactChars remain
//     compactable. Messages holding only pointers (and <= minCompactChars of
//     non-pointer text) are skipped without touching the scorer.
//   - Only a completing mutating walk advances the high-water mark (to the
//     history length it covered): shadow runs mutate nothing and report
//     only, mid-walk scorer aborts leave the mark where it was, and a
//     failed mark persistence rolls the in-memory advance back.
//   - User messages are never compacted. Pure-prose assistant messages are
//     never compacted either: an assistant message with NO tool calls
//     (decisions, explanations, plans) is the conversation's narrative, not
//     recoverable work output, and stays byte-identical. Compaction
//     candidates are tool results and assistant messages WITH ToolCalls
//     (whose Content annotates the calls). Assistant ToolCalls are
//     structurally required and are never touched: only Content shrinks.
//   - Tool results produced by protected tools (activate_skill — see
//     compaction.ProtectedTool — and expand, tool.ExpandToolName) are never
//     compacted: the former IS the instructions the agent was told to
//     follow, and eliding it would silently strip the guidance out of the
//     conversation; the latter holds bytes the agent explicitly asked back,
//     so eliding them would undo a request the agent just made.
//   - Segments are scored against the ongoing task (the last user message);
//     a segment scoring strictly below its elide floor is elided into the
//     store, and each run of consecutive elided segments is replaced by one
//     [[elided …]] pointer line standing exactly where the run stood —
//     content-addressed (compaction.ContentID with salt "" and the "r"
//     prefix), carrying the run's [first, last] line range and a 120-char
//     escaped summary. compaction.Reconstruct over the rewritten message
//     and the store is the byte-for-byte inverse of the rewrite.
//   - With a gate (CompactionOptions.Gate, the pipeline's GateConfig the
//     walk shares with the tool-output path) the elide floor is per kind —
//     protected kinds (stacktrace, diff) only elide below their own, much
//     lower, floor (compaction.GateFloorFor) — and the max-elide-fraction
//     tripwire runs per message: a scorer that wants to elide more than the
//     fraction of a message's tokens is distrusted and that message keeps
//     everything (report.Tripwires; the shadow log when one is threaded).
//     A nil gate keeps the legacy flat-threshold walk.
//   - Fail-open: a scorer error that still answers every requested id (the
//     pipeline's contract — unscoreable items come back as keep-scores)
//     does not stop the walk: those scores are used, the scorer's errors
//     accumulate and surface at the end via errors.Join. The walk stops
//     mid-flight only when the scorer returns no usable scores for a
//     message, or when the scorer reports an auth-class failure
//     (compaction.KindAuth — a bad or missing API key, which no later
//     message can score either): that stops the walk immediately with the
//     typed error instead of firing one doomed request per message.
//     Messages already rewritten stay rewritten (their pointers and stored
//     originals are valid) and the returned error reports how far the walk
//     got. Compaction never breaks a session.
//   - Shadow mode (compaction-mode "shadow") runs the full scoring walk and
//     computes the honest would-save report without mutating history.
//
// The scorer and the store are passed in (dependency injection): the session
// never constructs the compaction pipeline — the TUI/main holds it and hands
// CompactContext its scoring client and original-text store.
//
// ErrFrozenPrefix is the fail-loud sentinel for a frozen-prefix violation:
// a walk asked to score or rewrite a message below the persisted high-water
// mark. Like the reference's FrozenPrefixError it fires before anything is
// changed — a violating run leaves the history, the store, and the mark
// exactly as they were.
var ErrFrozenPrefix = errors.New("compaction: would mutate the frozen prefix")

// ErrBudgetExceeded is returned when emergency eviction/truncation cannot bring
// history within the requested token budget.
var ErrBudgetExceeded = errors.New("compaction: context still exceeds target budget")

// EvictionMarkerPrefix identifies synthetic user marker messages emitted by EvictOldestTurns.
const EvictionMarkerPrefix = "[context eviction:"

const (
	// minCompactChars is the content size above which a post-frozen-prefix
	// assistant or tool-result message becomes a compaction candidate. It is
	// the segment default: a message shorter than one maximum segment offers
	// no elidable granularity.
	minCompactChars = compaction.DefaultMaxSegChars

	// defaultFrozenPercent is the share of history messages (by count) the
	// frozen prefix keeps byte-identical.
	defaultFrozenPercent = 25

	// compactionTaskFallback is the derived task when the history contains
	// no user message to score against.
	compactionTaskFallback = "general context compaction"

	// maxTaskChars caps the derived task so one giant prompt does not become
	// a giant scoring request.
	maxTaskChars = 500

	// keepScoreFallback is the defensive fail-open score for a segment whose
	// id is missing from the scorer's answer map: fully essential, keep.
	// (compaction.DecisionClient.ScoreBatch fills every id; this only guards
	// against a non-conforming HistoryScorer.)
	keepScoreFallback = 1.0

	// defaultWriteArgsProtectTail keeps the most recent N history messages'
	// write_file / target_edit argument payloads inline so the model retains
	// immediate visibility of recent edits.
	defaultWriteArgsProtectTail = 4

	// emergencyProtectTail keeps at least the trailing 2 history messages'
	// reasoning and write-tool arguments intact even during RewalkFrozen
	// emergency recovery.
	emergencyProtectTail = 2

	// evictionMarkerPrefix marks a synthetic user message emitted by
	// EvictOldestTurns so subsequent evictions absorb and replace it instead
	// of stacking markers.
	evictionMarkerPrefix = EvictionMarkerPrefix
)

// HistoryScorer scores one batch of segments against an ongoing task. It is
// satisfied by compaction.DecisionClient (the pipeline's scoring client);
// tests inject map-based stubs. Like the pipeline's contract, an error
// return that still carries a score for every requested id is the fail-open
// shape (unscoreable items answered as keep-scores): CompactContext keeps
// walking with those scores and surfaces the errors at the end. An error
// with scores missing means the batch could not be scored — CompactContext
// stops the walk rather than eliding on unusable answers.
type HistoryScorer interface {
	ScoreBatch(ctx context.Context, task string, items map[string]compaction.Item) (map[string]float64, error)
}

// autoCompactionMetaKey carries auto-trigger context usage metadata through
// Compactor contexts without altering tui.CompactionRunner's signature.
type autoCompactionMetaKey struct{}

// WithAutoCompactionMeta marks ctx as a proactive auto-compaction trigger at
// the given context usage percentage (0-100).
func WithAutoCompactionMeta(ctx context.Context, usagePercent int) context.Context {
	return context.WithValue(ctx, autoCompactionMetaKey{}, usagePercent)
}

// AutoCompactionMeta reports the context usage percentage attached by
// WithAutoCompactionMeta and whether ctx came from auto-compaction.
func AutoCompactionMeta(ctx context.Context) (usagePercent int, isAuto bool) {
	if ctx == nil {
		return 0, false
	}
	v, ok := ctx.Value(autoCompactionMetaKey{}).(int)
	return v, ok
}

type checkedElideStore interface {
	PutRecordChecked(rec compaction.Record) error
}

func putRecordChecked(store ElideStore, rec compaction.Record) error {
	if store == nil {
		return nil
	}
	if cs, ok := store.(checkedElideStore); ok {
		return cs.PutRecordChecked(rec)
	}
	store.PutRecord(rec)
	return nil
}

// stagingElideStore buffers ElideStore writes in memory during a speculative
// or lock-free compaction walk so an aborted or declined run leaves the real Store intact.
type stagingElideStore struct {
	backing ElideStore
	puts    []struct{ id, text string }
	records []compaction.Record
}

func (s *stagingElideStore) NextID() string {
	return s.backing.NextID()
}

func (s *stagingElideStore) Put(id, text string) {
	s.puts = append(s.puts, struct{ id, text string }{id: id, text: text})
}

func (s *stagingElideStore) PutRecord(rec compaction.Record) {
	s.records = append(s.records, rec)
}

func (s *stagingElideStore) flush() error {
	for _, p := range s.puts {
		s.backing.Put(p.id, p.text)
	}
	for _, r := range s.records {
		if err := putRecordChecked(s.backing, r); err != nil {
			return err
		}
	}
	s.puts = nil
	s.records = nil
	return nil
}

// ElideStore is the write side of the elided-original store CompactContext
// relocates runs into: PutRecord stores each elided run's full record under
// the pointer's id so the expand tool can retrieve it (tool.ExpandStore
// reads the text back) and Step 13's outcomes can attribute it (origin,
// token count, summary, contributing segment ids). New pointers are
// content-addressed (compaction.ContentID, "r:<8hex>" — same run text, same
// id, same record), so puts are idempotent: an existing id keeps its first
// record. NextID remains only for legacy "elide-<n>" ids minted by older
// builds; new code never calls it. One store is one id space; production
// wiring backs it with the compaction pipeline's store so tool-output and
// history pointers share it.
type ElideStore interface {
	NextID() string
	Put(id, text string)
	PutRecord(rec compaction.Record)
}

// CompactStore is the in-memory original-text store backing history
// compaction: CompactContext Puts every elided run's original under its
// content id, and the expand tool Gets it back — it satisfies
// tool.ExpandStore directly. Put is idempotent (an existing id keeps its
// first record); NextID mints legacy "elide-<n>" ids only. Safe for
// concurrent use.
type CompactStore struct {
	mu        sync.Mutex
	originals map[string]string
	next      int
}

// NewCompactStore returns an empty original-text store.
func NewCompactStore() *CompactStore {
	return &CompactStore{originals: make(map[string]string)}
}

// NextID mints the next legacy elide-pointer id ("elide-<n>", 1-based).
func (s *CompactStore) NextID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next++
	return fmt.Sprintf("elide-%d", s.next)
}

// Put stores text under id. Idempotent: an existing id keeps its first
// record (content ids hash the text, so two runs with the same id carry the
// same text anyway).
func (s *CompactStore) Put(id, text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.originals == nil {
		s.originals = make(map[string]string)
	}
	if _, exists := s.originals[id]; exists {
		return
	}
	s.originals[id] = text
}

// PutRecord stores a record's text under its id. The in-memory session
// store keeps originals only — origin, kind, and counter metadata are the
// file-backed compaction store's business (main.go wires the same
// *compaction.Store into the history walk in enabled mode) — and nothing
// here relies on them: shadow runs never store, and tests only read text
// back. Idempotent like Put.
func (s *CompactStore) PutRecord(rec compaction.Record) {
	s.Put(rec.ID, rec.Text)
}

// Get returns the original stored for id (the tool.ExpandStore read side).
// An unknown id reports ("", false).
func (s *CompactStore) Get(id string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	text, ok := s.originals[id]
	return text, ok
}

// Len reports how many records the store holds (tests and diagnostics).
func (s *CompactStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.originals)
}

// The expand tool reads history-elided originals straight from this store.
var _ tool.ExpandStore = (*CompactStore)(nil)

// The compaction pipeline's scoring client is the production HistoryScorer.
var _ HistoryScorer = (*compaction.DecisionClient)(nil)

// CompactionOptions tunes CompactContext; zero values are production
// defaults.
type CompactionOptions struct {
	// Threshold is the score strictly below which a segment is elided.
	// Values outside (0, 1] fall back to compaction.DefaultRelocationThreshold
	// (0.35), matching Pipeline.EnableRelocation.
	Threshold float64
	// FrozenPercent is the share of history messages (by count) kept
	// byte-identical in the frozen prefix. Values outside (0, 100] fall back
	// to defaultFrozenPercent (25); 100 freezes everything (a no-op run).
	FrozenPercent int
	// ShadowOnly computes the would-save report without mutating history or
	// storing originals (compaction-mode "shadow").
	ShadowOnly bool
	// Gate, when non-nil, applies the pipeline's GateConfig safety semantics
	// to the walk — the same protections the tool-output path gets from
	// ApplyGateConfig: a segment is elided only below its kind's protected
	// floor (compaction.GateFloorFor) instead of the flat Threshold, and the
	// max-elide-fraction tripwire runs per MESSAGE: a message whose elided
	// tokens would exceed MaxElideFraction elides nothing and records the
	// tripwire (report.Tripwires, plus the shadow log via ShadowLog). A nil
	// Gate keeps the legacy flat-threshold behavior. A gate whose
	// KeepThreshold is outside (0, 1] falls back to the normalized Threshold
	// for unprotected kinds — the effective floor is never unset.
	Gate *compaction.GateConfig
	// ShadowLog receives the walk's tripwire shadow entries when Gate's
	// max-elide-fraction tripwire fires (best-effort: an append failure
	// never fails the run; nil skips shadow logging for the walk's
	// tripwires — the run summary itself remains the caller's append, as
	// main.go's runner does).
	ShadowLog *compaction.ShadowLog
	// BypassTripwire disables the per-message Gate.MaxElideFraction veto. It
	// is intended only for emergency ContextExceededError recovery, where
	// refusing to compact a 100%-stale message forces an immediate unrecoverable
	// failure. Protected-kind floors (GateFloorFor), the frozen prefix,
	// protected tools, and pure-prose assistant protections remain active.
	BypassTripwire bool
	// RecencyWindow leaves the trailing N history messages unfrozen when
	// advancing CompactionHighWater at the end of a completed mutating walk,
	// so outputs that were still relevant on an earlier pass can be
	// re-evaluated once later turns make them stale. Zero freezes through the
	// entire covered history length (legacy behavior).
	RecencyWindow int
	// RewalkFrozen allows an emergency walk to revisit messages below
	// CompactionHighWater starting at index 1 (preserving index 0 / system
	// prompt byte-identical). Intended only for emergency ContextExceededError
	// recovery when the uncovered tail alone cannot free enough room.
	RewalkFrozen bool
	// IsSuperseded optionally reports whether a tool call's output has been
	// superseded by a later call whose replacement is already in context
	// (Compaction Pipeline's SupersessionIndex). Non-protected tool results
	// matching IsSuperseded elide directly without spending scorer calls or
	// tripping MaxElideFraction.
	IsSuperseded func(callID string) bool
	// OutdatedReason optionally returns why callID is out of date ("" when
	// current) for both superseded and stale-after-edit relations. When set,
	// it takes precedence over IsSuperseded and embeds the staleness reason in
	// the elided pointer's summary.
	OutdatedReason func(callID string) string
	// StaleOnly runs judge-free compaction (compaction-backend "stale"):
	// scorer.ScoreBatch is never called (scorer may be nil). Only outdated
	// tool outputs (plus StripOldReasoning and ElideOldWriteArgs) compact.
	StaleOnly bool
	// IsProtectedRole optionally reports whether callID produced a protected
	// role output (e.g. "change_site"). Non-outdated tool results matching it
	// are kept out of scored elision until a later edit/write tool call
	// appears in history.
	IsProtectedRole func(callID string) bool
	// ExpandProtectTail protects expand tool results only while they fall
	// within the trailing N history messages (i >= len(History)-ExpandProtectTail).
	// When <= 0 (default), expand results remain permanently protected.
	// activate_skill results stay permanently protected regardless.
	ExpandProtectTail int
	// StripOldReasoning clears ReasoningContent on assistant messages from
	// completed earlier turns (strictly before the last user message on normal
	// runs to keep active-turn interleaved thinking intact, or outside
	// emergencyProtectTail when RewalkFrozen is true).
	StripOldReasoning bool
	// ElideOldWriteArgs relocates large (> minCompactChars) string payloads
	// inside completed write_file ("content") and target_edit ("search",
	// "replace") ToolCalls arguments into store on older assistant messages,
	// keeping Function.Arguments valid JSON with [[elided …]] pointer values.
	ElideOldWriteArgs bool
	// Economics, when non-nil (on proactive auto-compaction runs), checks
	// whether the token savings pay back the cache-write invalidation cost
	// before committing mutations, unless ContextUsagePercent meets or exceeds
	// Economics.EffectivePressurePercent().
	Economics           *compaction.CacheEconomics
	CurrentTurn         int
	ContextUsagePercent int
}

// CompactionReport summarizes one CompactContext run. In shadow mode the
// counts are what a mutating run would have done (honest staging: the same
// numbers a real run reports, nothing applied).
type CompactionReport struct {
	// MessagesScanned is the number of history messages the walk examined —
	// everything after the frozen prefix.
	MessagesScanned int
	// MessagesScored is the number of messages whose segments were actually
	// scored, including fail-open-scored ones (a scorer error answered with
	// a complete keep-score map still counts the message as scored).
	MessagesScored int
	// MessagesCompacted is the number of messages actually rewritten (or
	// would-be rewritten in shadow mode).
	MessagesCompacted int
	// SegmentsElided is the number of segments relocated into the store.
	SegmentsElided int
	// The two history-side features — the prior-turn reasoning strip and the
	// historical write-argument elision — report separately from the segment
	// walk, and their Bytes fields are BYTES REMOVED: they count what was
	// taken out of a message, never what remains in it. Keeping them split
	// per feature is the point, because a figure that is not attributed to a
	// feature (a bare StoreSize or TokensSaved) can never leak into one of
	// these; together with the counts they answer "how much was hidden, and
	// how?" the same way a pointer's bytes=/kind=/for= clauses answer it for
	// a single archived run.
	// ReasoningStripped is how many messages had prior-turn reasoning cleared.
	ReasoningStripped int
	// ReasoningBytes is the exact size of the reasoning content removed.
	ReasoningBytes int
	// WriteArgsElided is how many historical write-tool invocations had their
	// arguments replaced by a placeholder.
	WriteArgsElided int
	// WriteArgsBytes is the exact size of the argument payloads removed.
	WriteArgsBytes int
	// TokensBefore is the summed EstimateMessageTokens of the whole history
	// before the run.
	TokensBefore int
	// TokensAfter is the same sum after the run (the would-be sum in shadow
	// mode).
	TokensAfter int
	// TokensSaved is TokensBefore - TokensAfter.
	TokensSaved int
	// StoreSize is the total byte size of the original texts this run
	// relocated into the store (what they would be in shadow mode).
	StoreSize int
	// ShadowOnly reports whether the run mutated anything.
	ShadowOnly bool
	// TaskHash is the compaction.HashTask digest of the scoring task this
	// run scored against (the derived ongoing task, never its text). The
	// shadow log's per-run summary lines group under it, the same way the
	// per-segment decision lines do.
	TaskHash string
	// Tripwires is the number of messages where the gate's
	// max-elide-fraction tripwire fired: the scorer wanted to elide more
	// than Gate.MaxElideFraction of the message's tokens, so NOTHING was
	// elided in that message (the tool-output path's CompactResult.Tripwire
	// analog, per message). Zero without a gate or when no message tripped.
	Tripwires int
	// FrozenPrefix is how many leading history messages were frozen out of
	// scoring scope at the start of this run (the persisted high-water mark).
	// It is what makes a "nothing to do" report explain itself: the low-scoring
	// material may simply be inside the prefix no run is allowed to re-score.
	FrozenPrefix int
	// DeclinedByCacheEconomics is true when a proactive cache-guarded walk
	// found that the cache-write invalidation cost outweighed expected savings
	// below window pressure, so history and store were left untouched.
	DeclinedByCacheEconomics bool
	// EvictedTurns is how many oldest turns the emergency fallback archived on
	// this run. CompactContext itself leaves it zero — the fallback lives with
	// the caller, in cmd/late's runSessionHistoryCompaction — and that caller
	// ADDS the eviction count into MessagesCompacted, so once the fold happens
	// this field is the only place the split survives. It has to: "4 turns
	// archived" and "12 segments elided" are different promises (archiving
	// removes whole turns the walk deliberately kept, and it is lossy), and a
	// surface that only sees the combined number cannot tell a reader which of
	// the two their history just went through.
	EvictedTurns int
	// ArchiveID is the store id the archived material went in under — the
	// `expand id=` a human or the model uses to get it back (the
	// oversized-tool archive id when the truncation pass ran last, as that is
	// the id covering the most recent loss). Empty when nothing was archived.
	// It exists for the same reason as EvictedTurns: the same caller computes
	// it as a local and then drops it, so nothing downstream could ever say
	// "archived, and here is how to retrieve it" — the eviction marker in
	// history carries the id for a turn archive, but no report did, and a
	// report is what a live transcript line is built from.
	ArchiveID string
}

// CompactContext compacts the session history in place (unless
// opts.ShadowOnly) per the package doc. scorer scores segments; store
// receives the elided originals. A nil store leaves relocation disarmed —
// like the pipeline with relocation off, nothing is elided, because a
// pointer whose original cannot be stored must never enter history. The
// returned error is non-nil when the scorer reported failures: a walk that
// completed on fail-open scores joins those scorer errors at the end, and a
// walk that had to stop (no usable scores for a message) reports how far it
// got. A walk that would mutate a message below the persisted high-water
// mark fails with ErrFrozenPrefix before changing anything. With
// opts.Gate the walk runs the pipeline's gate protections (per-kind floors
// and the per-message max-elide-fraction tripwire; see CompactionOptions);
// a nil Gate keeps the legacy flat-threshold walk. The report covers
// everything completed either way, and already-rewritten messages stay
// rewritten; history persistence is the caller's job (SaveHistory), while a
// completing mutating run persists the advanced high-water mark itself
// (SessionMeta.CompactionHighWater).
func (s *Session) CompactContext(ctx context.Context, scorer HistoryScorer, store ElideStore, opts CompactionOptions) (CompactionReport, error) {
	var report CompactionReport
	if scorer == nil && !opts.StaleOnly {
		// A wiring bug, reported as an all-zero report: the walk never
		// started, so there is no scoring scope to report — no frozen
		// prefix included (computing one would read a history this path
		// never touches).
		return report, fmt.Errorf("context compaction: no scorer provided")
	}
	// Zero values are production defaults (mirrors Pipeline.EnableRelocation
	// and the frozen-prefix default).
	if opts.Threshold <= 0 || opts.Threshold > 1 {
		opts.Threshold = compaction.DefaultRelocationThreshold
	}
	if opts.FrozenPercent <= 0 || opts.FrozenPercent > 100 {
		opts.FrozenPercent = defaultFrozenPercent
	}
	report.ShadowOnly = opts.ShadowOnly

	// Gate normalization: a gate whose KeepThreshold is unset or out of
	// range falls back to the walk's normalized Threshold for unprotected
	// kinds — the effective floor is never unset (mirrors resolvedGate,
	// whose keep is always the pipeline's armed threshold). The copy keeps
	// the caller's config untouched.
	if opts.Gate != nil && (opts.Gate.KeepThreshold <= 0 || opts.Gate.KeepThreshold > 1) {
		g := *opts.Gate
		g.KeepThreshold = opts.Threshold
		opts.Gate = &g
	}

	// The frozen prefix is append-only: it starts at the persisted high-water
	// mark — every completed mutating walk covered the history below it, so
	// those bytes are the prompt-cache anchor — and only grows to the
	// count-based floor, never shrinks.
	//
	// Concurrency: the whole history walk is serialized against concurrent
	// appenders (the Add* helpers hold historyMu for the slice write) by
	// holding historyMu for the walk's read AND write sections. msg is an
	// in-place pointer into the shared slice (msg.Content is swapped inside
	// the loop), so a concurrent append growing the slice could otherwise
	// reallocate the backing array mid-walk and race the write. The walk
	// runs once per compaction call (not per request), so the held lock
	// blocks appends for scorer round trips — the correctness requirement
	// wins; concurrent runs simply wait. The pre-walk metadata (mark, frozen
	// floor, start length, token totals, task) is snapshotted under the same
	// lock so report numbers and the walk bound come from one consistent
	// history state. Persistence is ordered history-file-first, mark-second,
	// both under this lock (see the tail of the walk): the caller's own
	// SaveHistory afterwards is idempotent and additionally covers the
	// partially-mutated history of a mid-walk abort, whose persistence this
	// walk deliberately does not attempt.
	// Phase A (Snapshot under historyMu): capture immutable work copy and
	// pre-walk baseline without holding historyMu across network scorer HTTP
	// calls, BPE tokenization, or disk I/O.
	s.historyMu.Lock()
	mark := s.CompactionHighWater()
	if mark > len(s.History) {
		s.historyMu.Unlock()
		return report, fmt.Errorf("compaction: high-water mark %d is beyond the %d-message history: %w", mark, len(s.History), ErrFrozenPrefix)
	}
	frozen := max(mark, frozenPrefix(len(s.History), opts.FrozenPercent))
	if opts.RewalkFrozen && len(s.History) > 0 {
		frozen = 1
	}
	report.FrozenPrefix = frozen
	startLen := len(s.History)
	report.MessagesScanned = startLen - frozen
	work := cloneChatMessages(s.History)
	origPrefix := cloneChatMessages(s.History)
	report.TokensBefore = historyMessageTokens(work)
	report.TokensAfter = report.TokensBefore
	task := compactionTaskWithStep(work, s.activeTodoText())
	s.historyMu.Unlock()

	report.TaskHash = compaction.HashTask(task)

	if store == nil {
		return report, nil
	}

	stagedStore := &stagingElideStore{backing: store}
	writeStore := ElideStore(stagedStore)
	firstMutatedIdx := -1

	scored := 0
	var walkErrs []error

	lastUserIdx := -1
	for i := len(work) - 1; i >= 0; i-- {
		if work[i].Role == "user" {
			lastUserIdx = i
			break
		}
	}

	originTool := make(map[string]string)
	completedToolCalls := make(map[string]bool)
	for i := range work {
		if work[i].Role == "tool" && work[i].ToolCallID != "" {
			completedToolCalls[work[i].ToolCallID] = true
		}
		for _, tc := range work[i].ToolCalls {
			if tc.ID != "" && tc.Function.Name != "" {
				originTool[tc.ID] = tc.Function.Name
			}
		}
	}

	commitWalk := func(abortedMidWalk bool) (stale bool, flushErr error, saveErr error, markErr error) {
		s.historyMu.Lock()
		defer s.historyMu.Unlock()

		if len(s.History) < startLen || !chatMessagesPrefixEqual(s.History[:startLen], origPrefix) {
			return true, nil, nil, nil
		}

		if !opts.ShadowOnly && report.MessagesCompacted > 0 {
			if err := stagedStore.flush(); err != nil {
				return false, err, nil, nil
			}
			merged := make([]client.ChatMessage, 0, len(s.History))
			merged = append(merged, work[:startLen]...)
			merged = append(merged, s.History[startLen:]...)
			s.History = merged
			s.historyGen.Add(1)
		}

		if !opts.ShadowOnly && !abortedMidWalk {
			s.persistMu.Lock()
			histPath := s.HistoryPath
			if histPath != "" {
				if err := saveHistoryFn(histPath, s.History); err != nil {
					saveErr = err
				}
			}
			s.persistMu.Unlock()

			advanceTo := startLen
			if opts.RecencyWindow > 0 {
				advanceTo = startLen - opts.RecencyWindow
				if advanceTo < frozen {
					advanceTo = frozen
				}
			}
			if saveErr == nil && advanceTo > mark {
				if err := s.updateCompactionHighWaterLocked(advanceTo, s.History, histPath); err != nil {
					markErr = err
				}
			}
		}
		return false, nil, saveErr, markErr
	}

	// zeroReportForDiscard blanks the figures of a run whose mutations are
	// rolled back (a stale history, a failed store flush, or cache economics
	// declining the walk) so a discarded run never reports savings it did not
	// deliver. It clears one field at a time on purpose: a figure that is not
	// individually attributed cannot be re-added by a later fold and so cannot
	// leak past the rollback. That trap applies to every new provenance
	// counter — the history-side tallies ReasoningStripped, ReasoningBytes,
	// WriteArgsElided and WriteArgsBytes are listed here for exactly that
	// reason, and the next one added must be listed too.
	zeroReportForDiscard := func() {
		report.MessagesCompacted = 0
		report.SegmentsElided = 0
		report.ReasoningStripped = 0
		report.ReasoningBytes = 0
		report.WriteArgsElided = 0
		report.WriteArgsBytes = 0
		report.TokensAfter = report.TokensBefore
		report.TokensSaved = 0
		report.StoreSize = 0
	}

	for i := frozen; i < len(work); i++ {
		if !opts.RewalkFrozen && i < mark {
			return report, fmt.Errorf("compaction: message %d sits below the high-water mark %d: %w", i, mark, ErrFrozenPrefix)
		}
		msg := &work[i]
		msgCompacted := false

		// Feature 2: strip ReasoningContent from completed prior turns (or
		// non-tail assistant turns in RewalkFrozen emergency recovery).
		if opts.StripOldReasoning && msg.Role == "assistant" && msg.ReasoningContent != "" {
			stripEligible := (!opts.RewalkFrozen && lastUserIdx >= 0 && i < lastUserIdx) ||
				(opts.RewalkFrozen && i < len(work)-emergencyProtectTail)
			if stripEligible {
				report.TokensAfter -= common.EstimateTokenCount(msg.ReasoningContent)
				// Count what this message actually lost: the strip zeroes the
				// content rather than dropping the message, and only reaches
				// prior turns, so the last assistant turn's reasoning is never
				// in these two figures.
				report.ReasoningStripped++
				report.ReasoningBytes += len(msg.ReasoningContent)
				if !opts.ShadowOnly {
					msg.ReasoningContent = ""
				}
				msgCompacted = true
			}
		}

		// Feature 3: relocate oversized write_file / target_edit payloads in
		// older completed ToolCalls arguments while keeping valid JSON.
		if opts.ElideOldWriteArgs && msg.Role == "assistant" && len(msg.ToolCalls) > 0 {
			writeTail := max(opts.RecencyWindow, defaultWriteArgsProtectTail)
			if opts.RewalkFrozen {
				writeTail = emergencyProtectTail
			}
			if i < len(work)-writeTail {
				updated, savedTok, elidedArgFields, storedArgBytes, elidedArgCalls, removedArgBytes, changed := elideWriteToolCallArgs(msg.ToolCalls, completedToolCalls, writeStore, opts.ShadowOnly)
				if changed {
					report.TokensAfter -= savedTok
					report.SegmentsElided += elidedArgFields
					report.StoreSize += storedArgBytes
					report.WriteArgsElided += elidedArgCalls
					report.WriteArgsBytes += removedArgBytes
					if !opts.ShadowOnly {
						msg.ToolCalls = updated
					}
					msgCompacted = true
				}
			}
		}

		// Feature 1: activate_skill stays permanently protected; expand results
		// stay protected while within ExpandProtectTail (or permanently when <= 0).
		skipContent := false
		if msg.Role == "tool" {
			if name, ok := originTool[msg.ToolCallID]; ok && protectedHistoryTool(name, i, len(work), opts.ExpandProtectTail) {
				skipContent = true
			}
		}

		if !skipContent && compactableContent(msg) {
			pieces, segs := segmentMessagePreservingPointers(msg.Content.Text, minCompactChars)
			if len(segs) > 0 {
				outdatedWhy := ""
				if msg.Role == "tool" && msg.ToolCallID != "" {
					if opts.OutdatedReason != nil {
						outdatedWhy = opts.OutdatedReason(msg.ToolCallID)
					} else if opts.IsSuperseded != nil && opts.IsSuperseded(msg.ToolCallID) {
						outdatedWhy = "superseded"
					}
				}
				superseded := outdatedWhy != ""
				skipElide := (!superseded && opts.StaleOnly) ||
					(!superseded && msg.Role == "tool" && msg.ToolCallID != "" &&
						opts.IsProtectedRole != nil && opts.IsProtectedRole(msg.ToolCallID) &&
						!hasLaterEditTool(work, i))

				if !skipElide {
					var scores map[string]float64
					if !superseded {
						items := make(map[string]compaction.Item, len(segs))
						for _, seg := range segs {
							items[seg.ID] = compaction.Item{Text: seg.Text, Tokens: seg.Tokens}
						}
						var err error
						scores, err = scorer.ScoreBatch(ctx, task, items)
						if err != nil {
							var ae *compaction.Error
							if errors.As(err, &ae) && ae.Kind == compaction.KindAuth {
								if msgCompacted {
									report.MessagesCompacted++
								}
								report.TokensSaved = report.TokensBefore - report.TokensAfter
								stale, flushErr, _, _ := commitWalk(true)
								if stale {
									zeroReportForDiscard()
								}
								if flushErr != nil {
									zeroReportForDiscard()
									return report, errors.Join(fmt.Errorf("context compaction stopped after %d messages: %w", scored, err), flushErr)
								}
								return report, fmt.Errorf("context compaction stopped after %d messages: %w", scored, err)
							}
							if !scoresComplete(items, scores) {
								if msgCompacted {
									report.MessagesCompacted++
								}
								report.TokensSaved = report.TokensBefore - report.TokensAfter
								stale, flushErr, _, _ := commitWalk(true)
								if stale {
									zeroReportForDiscard()
								}
								if flushErr != nil {
									zeroReportForDiscard()
									return report, errors.Join(fmt.Errorf("context compaction stopped after %d messages: %w", scored, err), flushErr)
								}
								return report, fmt.Errorf("context compaction stopped after %d messages: %w", scored, err)
							}
							walkErrs = append(walkErrs, err)
						}
						scored++
						report.MessagesScored++
					}

					origin := compaction.Origin{Source: compaction.OriginSourceHistory}
					if msg.Role == "tool" && msg.ToolCallID != "" {
						origin.Ref = msg.ToolCallID
						if name, ok := originTool[msg.ToolCallID]; ok {
							origin.Source = compaction.OriginSourceToolPrefix + name
						}
					}

					var (
						pointers   []string
						msgRecords []compaction.Record
						stored     int
						elidedSegs int
						b          strings.Builder
						run        []compaction.Segment
					)
					flushRun := func() {
						if len(run) == 0 {
							return
						}
						er := compaction.BuildElidedRun(run, "")
						if outdatedWhy != "" && outdatedWhy != "superseded" {
							summary := "out of date (" + outdatedWhy + "); " + er.Summary
							if len([]rune(summary)) > compaction.SummaryMaxChars {
								summary = compaction.Summarise(summary, compaction.SummaryMaxChars)
							}
							er.Summary = summary
							// BuildElidedRun already rendered the enriched
							// bytes=/kind=/for= clauses; only the description is
							// overridden here, so re-render the line rather than
							// reuse er.Pointer.
							er.Pointer = compaction.PointerLine(compaction.PointerInfo{
								ID:          er.ID,
								StartLine:   run[0].LineStart,
								EndLine:     run[len(run)-1].LineEnd,
								Bytes:       er.Bytes,
								Kind:        er.Kind,
								Purpose:     er.Purpose,
								Tokens:      er.Tokens,
								Description: er.Summary,
							})
						}
						pointers = append(pointers, er.Pointer)
						stored += len(er.Text)
						elidedSegs += er.Segments
						if !opts.ShadowOnly {
							names := compaction.ExtractNames(er.Text, compaction.DefaultNameLimit)
							if len(names) == 0 {
								names = nil
							}
							msgRecords = append(msgRecords, compaction.Record{
								ID:          er.ID,
								Text:        er.Text,
								Kind:        compaction.RecordKindElidedSegment,
								Origin:      origin,
								Tokens:      er.Tokens,
								CreatedTurn: 0,
								Summary:     er.Summary,
								SegmentIDs:  er.SegmentIDs,
								Names:       names,
							})
						}
						b.WriteString(er.Pointer)
						b.WriteString("\n")
						run = run[:0]
					}

					var elide []bool
					if superseded {
						elide = make([]bool, len(segs))
						for k := range elide {
							elide[k] = true
						}
					} else {
						segScores := make([]float64, len(segs))
						segFloors := make([]float64, len(segs))
						for k, seg := range segs {
							score, ok := scores[seg.ID]
							if !ok {
								score = keepScoreFallback
							}
							segScores[k] = score
							if opts.Gate != nil {
								segFloors[k] = compaction.GateFloorFor(*opts.Gate, seg.Kind)
							} else {
								segFloors[k] = opts.Threshold
							}
						}
						elide = compaction.AtomicElideDecisions(segs, segScores, segFloors)

						if opts.Gate != nil && opts.Gate.MaxElideFraction > 0 && !opts.BypassTripwire {
							var totalTokens, elidedTokens int
							for k, seg := range segs {
								totalTokens += seg.Tokens
								if elide[k] {
									elidedTokens += seg.Tokens
								}
							}
							if totalTokens > 0 && float64(elidedTokens) > opts.Gate.MaxElideFraction*float64(totalTokens) {
								for k := range elide {
									elide[k] = false
								}
								report.Tripwires++
								if opts.ShadowLog != nil {
									_ = opts.ShadowLog.Append(compaction.ShadowEntry{
										TS:       time.Now(),
										TaskHash: report.TaskHash,
										Tokens:   totalTokens,
										Type:     compaction.EntryTypeTripwire,
										Action:   compaction.TripwireAction,
									})
								}
							}
						}
					}

					for _, p := range pieces {
						if p.segIdx < 0 {
							flushRun()
							b.WriteString(p.literal)
							continue
						}
						if !elide[p.segIdx] {
							flushRun()
							b.WriteString(segs[p.segIdx].Text)
							continue
						}
						run = append(run, segs[p.segIdx])
					}
					flushRun()
					if len(pointers) > 0 {
						compacted := b.String()
						oldTok := common.EstimateTokenCount(msg.Content.Text)
						newTok := common.EstimateTokenCount(compacted)
						if newTok < oldTok {
							report.SegmentsElided += elidedSegs
							report.StoreSize += stored
							report.TokensAfter -= oldTok - newTok
							if !opts.ShadowOnly {
								for _, rec := range msgRecords {
									writeStore.PutRecord(rec)
								}
								msg.Content = client.TextContent(compacted)
							}
							msgCompacted = true
						}
					}
				}
			}
		}

		if msgCompacted {
			if firstMutatedIdx < 0 {
				firstMutatedIdx = i
			}
			report.MessagesCompacted++
		}
	}

	report.TokensSaved = report.TokensBefore - report.TokensAfter
	if opts.Economics != nil && !opts.ShadowOnly && !opts.RewalkFrozen && firstMutatedIdx >= 0 {
		tailTokens := historyMessageTokens(origPrefix[firstMutatedIdx:])
		turn := opts.CurrentTurn
		if turn <= 0 {
			for _, m := range origPrefix {
				if m.Role == "assistant" {
					turn++
				}
			}
		}
		pressure := opts.ContextUsagePercent >= opts.Economics.EffectivePressurePercent()
		pays, _, _ := compaction.CompactionPays(report.TokensSaved, tailTokens, turn, *opts.Economics)
		if !pressure && !pays {
			zeroReportForDiscard()
			report.DeclinedByCacheEconomics = true
			return report, errors.Join(walkErrs...)
		}
	}

	stale, flushErr, saveErr, markErr := commitWalk(false)
	if stale {
		zeroReportForDiscard()
		return report, errors.Join(walkErrs...)
	}
	if flushErr != nil {
		zeroReportForDiscard()
		walkErrs = append(walkErrs, fmt.Errorf("storing compacted originals: %w", flushErr))
		return report, errors.Join(walkErrs...)
	}
	if saveErr != nil {
		walkErrs = append(walkErrs, fmt.Errorf("saving compacted history: %w", saveErr))
	}
	if markErr != nil {
		walkErrs = append(walkErrs, fmt.Errorf("persisting compaction high-water mark: %w", markErr))
	}
	return report, errors.Join(walkErrs...)
}

// protectedHistoryTool reports whether a tool result produced by toolName
// at msgIdx must not have its Content compacted: activate_skill is always
// protected, and expand results are protected while within expandProtectTail
// (or permanently when expandProtectTail <= 0).
func protectedHistoryTool(toolName string, msgIdx, historyLen, expandProtectTail int) bool {
	if compaction.ProtectedTool(toolName) {
		return true
	}
	if toolName == tool.ExpandToolName {
		return expandProtectTail <= 0 || msgIdx >= historyLen-expandProtectTail
	}
	return false
}

// hasLaterEditTool reports whether any assistant message strictly after idx
// in history issued a write/edit tool call.
func hasLaterEditTool(history []client.ChatMessage, idx int) bool {
	for j := idx + 1; j < len(history); j++ {
		if history[j].Role != "assistant" {
			continue
		}
		for _, tc := range history[j].ToolCalls {
			if compaction.IsWriteTool(tc.Function.Name) {
				return true
			}
		}
	}
	return false
}

// scoresComplete reports whether scores answers every id in items — the
// pipeline's fail-open contract shape (compaction.DecisionClient.ScoreBatch
// fills every id, unscoreable items with keep-scores, even when it also
// reports errors). A missing id means the scorer had nothing usable for that
// segment.
func scoresComplete(items map[string]compaction.Item, scores map[string]float64) bool {
	for id := range items {
		if _, ok := scores[id]; !ok {
			return false
		}
	}
	return true
}

// frozenPrefix computes how many leading history messages are never
// compacted: max(1, len(history)*percent/100), rounded down, capped at the
// history length. The floor of 1 always keeps message[0] — the system
// prompt — inside the prefix (prompt-cache preservation); for histories of
// twelve or more messages at the default 25% the prefix is a quarter of the
// messages, rounded down.
func frozenPrefix(n, percent int) int {
	if n <= 0 {
		return 0
	}
	frozen := n * percent / 100
	if frozen < 1 {
		frozen = 1
	}
	if frozen > n {
		frozen = n
	}
	return frozen
}

// compactableContent reports whether msg is a compaction candidate: a
// tool-result message, or an assistant message WITH tool calls, whose
// text-only content exceeds minCompactChars.
//
// User messages are never compacted. Pure-prose assistant messages — an
// assistant message with NO tool calls: decisions, explanations, plans — are
// never compacted either: they are the conversation's narrative, not
// recoverable work output, and the agent's later reasoning builds on them
// verbatim. Only tool results and the content annotating assistant tool
// calls are work output that the store can hold and the expand tool can
// restore. Multimodal messages pass through untouched (parts cannot be
// rebuilt losslessly here); shorter messages offer no elidable granularity.
func compactableContent(msg *client.ChatMessage) bool {
	switch msg.Role {
	case "tool":
		// Tool results are the compaction surface: recoverable from the
		// store through the expand tool.
	case "assistant":
		// Assistant content is compactable only when it annotates tool
		// calls; pure prose stays byte-identical.
		if len(msg.ToolCalls) == 0 {
			return false
		}
	default:
		return false
	}
	if len(msg.Content.Parts) != 0 {
		return false
	}
	return len(msg.Content.Text) > minCompactChars
}

// compactionTask derives the ongoing-task description the scorer scores
// against: the last user message's content truncated to maxTaskChars runes,
// or compactionTaskFallback when the history has no user message.
func compactionTask(history []client.ChatMessage) string {
	return compactionTaskWithStep(history, "")
}

// compactionTaskWithStep refines the scoring task for long multi-step runs:
// when an active unfinished todo exists or multiple assistant turns have
// elapsed since the last user message, it combines the user goal with the
// current active step so completed work naturally cools down. Single-turn
// histories without an active todo keep the exact last-user-message task.
func compactionTaskWithStep(history []client.ChatMessage, activeTodo string) string {
	lastUserIdx := -1
	userText := ""
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role == "user" {
			txt := history[i].Content.String()
			if strings.HasPrefix(txt, evictionMarkerPrefix) {
				continue
			}
			lastUserIdx = i
			userText = txt
			break
		}
	}
	if lastUserIdx < 0 {
		if activeTodo != "" {
			return formatTaskWithStep("", activeTodo)
		}
		if step := latestAssistantStep(history); step != "" {
			return formatTaskWithStep("", step)
		}
		return compactionTaskFallback
	}
	if activeTodo != "" {
		return formatTaskWithStep(userText, activeTodo)
	}
	assistantTurns := 0
	for i := lastUserIdx + 1; i < len(history); i++ {
		if history[i].Role == "assistant" {
			assistantTurns++
		}
	}
	if assistantTurns < 2 {
		return truncateRunes(userText, maxTaskChars)
	}
	if step := latestAssistantStep(history[lastUserIdx+1:]); step != "" {
		return formatTaskWithStep(userText, step)
	}
	return truncateRunes(userText, maxTaskChars)
}

func formatTaskWithStep(userText, step string) string {
	goal := truncateRunes(strings.TrimSpace(userText), 200)
	cur := truncateRunes(strings.TrimSpace(step), 280)
	if goal == "" {
		return truncateRunes("Current step: "+cur, maxTaskChars)
	}
	return truncateRunes(goal+"\nCurrent step: "+cur, maxTaskChars)
}

func latestAssistantStep(tail []client.ChatMessage) string {
	for i := len(tail) - 1; i >= 0; i-- {
		msg := tail[i]
		if msg.Role != "assistant" {
			continue
		}
		text := stripPointerLines(msg.Content.String())
		text = strings.Join(strings.Fields(text), " ")
		if text != "" {
			return text
		}
		if len(msg.ToolCalls) > 0 {
			names := make([]string, 0, len(msg.ToolCalls))
			for _, tc := range msg.ToolCalls {
				if tc.Function.Name != "" {
					names = append(names, tc.Function.Name)
				}
			}
			if len(names) > 0 {
				return "calling " + strings.Join(names, ", ")
			}
		}
	}
	return ""
}

func stripPointerLines(text string) string {
	spans := compaction.FindPointerLineSpans(text)
	if len(spans) == 0 {
		return text
	}
	var b strings.Builder
	pos := 0
	for _, sp := range spans {
		b.WriteString(text[pos:sp[0]])
		b.WriteByte(' ')
		pos = sp[1]
	}
	b.WriteString(text[pos:])
	return b.String()
}

func (s *Session) activeTodoText() string {
	if s == nil || s.Registry == nil {
		return ""
	}
	t := s.Registry.Get("list_todos")
	if t == nil {
		return ""
	}
	provider, ok := t.(interface{ GetTodos() []common.TodoItem })
	if !ok {
		return ""
	}
	for _, item := range provider.GetTodos() {
		if !item.Done {
			if txt := strings.TrimSpace(item.Text); txt != "" {
				return txt
			}
		}
	}
	return ""
}

func (s *Session) compactionTaskLocked() string {
	return compactionTaskWithStep(s.History, s.activeTodoText())
}

// truncateRunes cuts s to at most max runes, rune-safe and without a suffix.
func truncateRunes(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max])
}

// historyMessageTokens sums EstimateMessageTokens over the history. The
// system prompt lives outside the history (Session.systemPrompt) and is
// never touched, so it is not part of the before/after math.
func historyMessageTokens(history []client.ChatMessage) int {
	total := 0
	for _, msg := range history {
		total += common.EstimateMessageTokens(msg)
	}
	return total
}

// CompactionTask exports the scorer's task derivation for wiring that
// lives outside the session package (the recall tool's task digest).
func (s *Session) CompactionTask() string {
	s.historyMu.Lock()
	defer s.historyMu.Unlock()
	return s.compactionTaskLocked()
}

// compactPiece is either a verbatim literal span (segIdx == -1, e.g. an
// existing [[elided …]] pointer line or untouched interstitial whitespace) or
// a reference to segs[segIdx] produced from a non-pointer region.
type compactPiece struct {
	literal string
	segIdx  int
}

// segmentMessagePreservingPointers segments only the non-pointer regions of
// text when text already carries [[elided …]] pointers (such as admission
// pointers). Existing pointer lines are returned as verbatim literal pieces so
// they are never passed to the scorer or nested inside new pointers, while
// segment IDs, byte offsets, 1-based line numbers, and paragraph atomicity
// groups are kept disjoint across regions. Messages without enough non-pointer
// text (> maxSegChars) return (nil, nil) so pointer-only messages skip scoring.
func segmentMessagePreservingPointers(text string, maxSegChars int) ([]compactPiece, []compaction.Segment) {
	pointerSpans := compaction.FindPointerLineSpans(text)
	if len(pointerSpans) == 0 {
		segs := compaction.SegmentSegments(text, maxSegChars)
		if len(segs) == 0 {
			return nil, nil
		}
		pieces := make([]compactPiece, 0, len(segs)+2)
		if segs[0].StartByte > 0 {
			pieces = append(pieces, compactPiece{literal: text[:segs[0].StartByte], segIdx: -1})
		}
		for i := range segs {
			pieces = append(pieces, compactPiece{segIdx: i})
		}
		if lastEnd := segs[len(segs)-1].EndByte; lastEnd < len(text) {
			pieces = append(pieces, compactPiece{literal: text[lastEnd:], segIdx: -1})
		}
		return pieces, segs
	}

	pointerBytes := 0
	for _, sp := range pointerSpans {
		pointerBytes += sp[1] - sp[0]
	}
	if len(text)-pointerBytes <= maxSegChars {
		return nil, nil
	}

	var (
		pieces    []compactPiece
		segs      []compaction.Segment
		pos       int
		cursor    int
		newlines  int
		nextSegID int
		nextGroup int
	)

	appendRegion := func(regionStart, regionEnd int) {
		if regionStart >= regionEnd {
			return
		}
		regionText := text[regionStart:regionEnd]
		regionSegs := compaction.SegmentSegments(regionText, maxSegChars)
		if len(regionSegs) == 0 {
			pieces = append(pieces, compactPiece{literal: regionText, segIdx: -1})
			return
		}
		newlines += strings.Count(text[cursor:regionStart], "\n")
		cursor = regionStart
		if regionSegs[0].StartByte > 0 {
			pieces = append(pieces, compactPiece{literal: regionText[:regionSegs[0].StartByte], segIdx: -1})
		}
		maxGroupInRegion := 0
		for _, seg := range regionSegs {
			nextSegID++
			seg.ID = fmt.Sprintf("seg-%d", nextSegID)
			seg.StartByte += regionStart
			seg.EndByte += regionStart
			seg.LineStart += newlines
			seg.LineEnd += newlines
			if seg.Group > 0 {
				if seg.Group > maxGroupInRegion {
					maxGroupInRegion = seg.Group
				}
				seg.Group += nextGroup
			}
			segs = append(segs, seg)
			pieces = append(pieces, compactPiece{segIdx: len(segs) - 1})
		}
		nextGroup += maxGroupInRegion
		if lastEnd := regionSegs[len(regionSegs)-1].EndByte; lastEnd < len(regionText) {
			pieces = append(pieces, compactPiece{literal: regionText[lastEnd:], segIdx: -1})
		}
	}

	for _, sp := range pointerSpans {
		appendRegion(pos, sp[0])
		pieces = append(pieces, compactPiece{literal: text[sp[0]:sp[1]], segIdx: -1})
		pos = sp[1]
	}
	appendRegion(pos, len(text))

	if len(segs) == 0 {
		return nil, nil
	}
	return pieces, segs
}

// elideWriteToolCallArgs elides oversized (> minCompactChars) string payload
// fields inside completed write_file ("content") and target_edit ("search",
// "replace") arguments, keeping Function.Arguments valid JSON and cloning calls
// before mutating. Alongside the per-field tallies it reports the per-CALL
// provenance of what this pass removed: elidedCalls counts the invocations
// whose arguments were actually replaced, and elidedArgsBytes sums the size of
// the ORIGINAL argument payloads those calls carried (measured before
// replacement) — bytes removed, not bytes left behind.
func elideWriteToolCallArgs(calls []client.ToolCall, completed map[string]bool, store ElideStore, shadowOnly bool) (updated []client.ToolCall, tokensSaved, elidedFields, storedBytes, elidedCalls, elidedArgsBytes int, changed bool) {
	if store == nil || len(calls) == 0 {
		return calls, 0, 0, 0, 0, 0, false
	}

	targetKeysFor := func(name string) []string {
		switch strings.ToLower(name) {
		case "write_file":
			return []string{"content"}
		case "target_edit":
			return []string{"search", "replace"}
		default:
			return nil
		}
	}

	for idx, tc := range calls {
		if tc.ID == "" || !completed[tc.ID] {
			continue
		}
		keys := targetKeysFor(tc.Function.Name)
		if len(keys) == 0 || len(tc.Function.Arguments) <= minCompactChars {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(tc.Function.Arguments), &obj); err != nil || obj == nil {
			continue
		}

		var pending []compaction.Record
		for _, k := range keys {
			val, ok := obj[k].(string)
			if !ok || len(val) <= minCompactChars || len(compaction.FindPointers(val)) > 0 {
				continue
			}
			tok := common.EstimateTokenCount(val)
			summary := compaction.Summarise(val, compaction.SummaryMaxChars)
			id := compaction.ContentID(val, "arg:"+tc.Function.Name, "r")
			ptr := compaction.FormatPointer(compaction.Pointer{
				ID:      id,
				Tokens:  tok,
				Summary: summary,
			})
			obj[k] = ptr
			names := compaction.ExtractNames(val, compaction.DefaultNameLimit)
			if len(names) == 0 {
				names = nil
			}
			pending = append(pending, compaction.Record{
				ID:      id,
				Text:    val,
				Kind:    compaction.RecordKindElidedSegment,
				Origin:  compaction.Origin{Source: compaction.OriginSourceToolPrefix + tc.Function.Name, Ref: tc.ID},
				Tokens:  tok,
				Summary: summary,
				Names:   names,
			})
		}
		if len(pending) == 0 {
			continue
		}
		marshaled, err := json.Marshal(obj)
		if err != nil {
			continue
		}
		newArgs := string(marshaled)
		oldTok := common.EstimateTokenCount(tc.Function.Arguments)
		newTok := common.EstimateTokenCount(newArgs)
		if newTok >= oldTok {
			continue
		}

		if !shadowOnly {
			var flushFail bool
			for _, rec := range pending {
				if err := putRecordChecked(store, rec); err != nil {
					flushFail = true
					break
				}
			}
			if flushFail {
				continue
			}
		}
		if !changed {
			updated = make([]client.ToolCall, len(calls))
			copy(updated, calls)
			changed = true
		}
		updated[idx].Function.Arguments = newArgs
		tokensSaved += oldTok - newTok
		elidedFields += len(pending)
		// This call's arguments were really replaced (every guard above let it
		// through): count it once, and charge it the ORIGINAL payload size —
		// tc is the pre-mutation copy, so len(tc.Function.Arguments) is what
		// left context, not what the placeholder leaves behind.
		elidedCalls++
		elidedArgsBytes += len(tc.Function.Arguments)
		for _, rec := range pending {
			storedBytes += len(rec.Text)
		}
	}
	return updated, tokensSaved, elidedFields, storedBytes, elidedCalls, elidedArgsBytes, changed
}

// EvictionReport summarizes one last-resort EvictOldestTurns pass.
type EvictionReport struct {
	MessagesEvicted int
	TokensBefore    int
	TokensAfter     int
	TokensSaved     int
	ArchiveID       string
}

// EvictOldestTurns is the last-resort emergency fallback when lossless JEV
// compaction still cannot fit history into the model's context window. It
// archives the oldest atomic turn groups (preserving leading system prompt and
// at least the trailing two non-marker turn units, and never splitting an
// assistant(ToolCalls)->tool group) into store, replaces them with a single
// compact user marker carrying the archive pointer, and clamps
// CompactionHighWater safely.
func (s *Session) EvictOldestTurns(store ElideStore, targetTokensToFree int) (EvictionReport, error) {
	s.historyMu.Lock()
	defer s.historyMu.Unlock()

	tokensBefore := historyMessageTokens(s.History)
	startIdx := 0
	if len(s.History) > 0 && s.History[0].Role == "system" {
		startIdx = 1
	}

	type turnUnit struct {
		start  int
		end    int
		tokens int
		marker bool
	}
	var units []turnUnit
	for i := startIdx; i < len(s.History); {
		if s.History[i].Role == "assistant" {
			end := i + 1
			for end < len(s.History) && s.History[end].Role == "tool" {
				end++
			}
			tok := 0
			for k := i; k < end; k++ {
				tok += common.EstimateMessageTokens(s.History[k])
			}
			units = append(units, turnUnit{start: i, end: end, tokens: tok})
			i = end
			continue
		}
		tok := common.EstimateMessageTokens(s.History[i])
		isMarker := s.History[i].Role == "user" && strings.HasPrefix(s.History[i].Content.String(), evictionMarkerPrefix)
		units = append(units, turnUnit{start: i, end: i + 1, tokens: tok, marker: isMarker})
		i++
	}

	const minKeepUnits = 2
	keptNonMarker := 0
	maxEvictUnitIdx := 0
	for k := len(units) - 1; k >= 0; k-- {
		if !units[k].marker {
			keptNonMarker++
			if keptNonMarker == minKeepUnits {
				maxEvictUnitIdx = k
				break
			}
		}
	}
	if maxEvictUnitIdx <= 0 {
		if targetTokensToFree > 0 && tokensBefore > targetTokensToFree {
			return EvictionReport{TokensBefore: tokensBefore, TokensAfter: tokensBefore}, ErrBudgetExceeded
		}
		return EvictionReport{TokensBefore: tokensBefore, TokensAfter: tokensBefore}, nil
	}

	if targetTokensToFree <= 0 {
		targetTokensToFree = max(1, tokensBefore*25/100)
	}

	evictUnitEnd := 0
	evictedTokens := 0
	evictedRealMsgs := 0
	for evictUnitEnd < maxEvictUnitIdx {
		u := units[evictUnitEnd]
		evictedTokens += u.tokens
		if !u.marker {
			evictedRealMsgs += u.end - u.start
		}
		evictUnitEnd++
		if evictedRealMsgs > 0 && evictedTokens >= targetTokensToFree {
			break
		}
	}
	if evictedRealMsgs == 0 {
		return EvictionReport{TokensBefore: tokensBefore, TokensAfter: tokensBefore}, nil
	}

	evictEnd := units[evictUnitEnd-1].end

	var arch strings.Builder
	for idx := startIdx; idx < evictEnd; idx++ {
		m := s.History[idx]
		fmt.Fprintf(&arch, "=== [%d] %s", idx, m.Role)
		if m.ToolCallID != "" {
			fmt.Fprintf(&arch, " (%s)", m.ToolCallID)
		}
		arch.WriteString(" ===\n")
		if text := m.Content.String(); text != "" {
			arch.WriteString(text)
			if !strings.HasSuffix(text, "\n") {
				arch.WriteByte('\n')
			}
		}
		for _, tc := range m.ToolCalls {
			fmt.Fprintf(&arch, "tool_call %s(%s): %s\n", tc.Function.Name, tc.ID, tc.Function.Arguments)
		}
		if m.ReasoningContent != "" {
			fmt.Fprintf(&arch, "reasoning: %s\n", m.ReasoningContent)
		}
	}
	archiveText := arch.String()

	var archiveID string
	var markerText string
	var archiveRec *compaction.Record
	if store != nil {
		archTokens := common.EstimateTokenCount(archiveText)
		summary := compaction.Summarise(archiveText, compaction.SummaryMaxChars)
		archiveID = compaction.ContentID(archiveText, "evict", "r")
		names := compaction.ExtractNames(archiveText, compaction.DefaultNameLimit)
		if len(names) == 0 {
			names = nil
		}
		rec := compaction.Record{
			ID:      archiveID,
			Text:    archiveText,
			Kind:    compaction.RecordKindElidedSegment,
			Origin:  compaction.Origin{Source: compaction.OriginSourceHistory},
			Tokens:  archTokens,
			Summary: summary,
			Names:   names,
		}
		archiveRec = &rec
		ptrLine := compaction.FormatPointer(compaction.Pointer{
			ID:      archiveID,
			Tokens:  archTokens,
			Summary: summary,
		})
		markerText = fmt.Sprintf("%s %d earlier messages archived (~%d tokens); use expand tool with id=%s if details are needed]\n%s",
			evictionMarkerPrefix, evictedRealMsgs, evictedTokens, archiveID, ptrLine)
	} else {
		markerText = fmt.Sprintf("%s %d earlier messages omitted (~%d tokens) to fit context window]",
			evictionMarkerPrefix, evictedRealMsgs, evictedTokens)
	}

	markerMsg := client.ChatMessage{
		Role:      "user",
		Content:   client.TextContent(markerText),
		Timestamp: time.Now().Format(time.RFC3339),
	}
	newHistory := make([]client.ChatMessage, 0, startIdx+1+len(s.History)-evictEnd)
	newHistory = append(newHistory, s.History[:startIdx]...)
	newHistory = append(newHistory, markerMsg)
	newHistory = append(newHistory, s.History[evictEnd:]...)

	tokensAfter := historyMessageTokens(newHistory)
	if tokensAfter >= tokensBefore {
		return EvictionReport{TokensBefore: tokensBefore, TokensAfter: tokensBefore}, nil
	}

	if archiveRec != nil {
		if err := putRecordChecked(store, *archiveRec); err != nil {
			return EvictionReport{TokensBefore: tokensBefore, TokensAfter: tokensBefore}, fmt.Errorf("archiving evicted turns: %w", err)
		}
	}

	prevHistory := cloneChatMessages(s.History)
	prevMark := s.CompactionHighWater()

	s.History = newHistory
	s.historyGen.Add(1)

	removedCount := evictEnd - startIdx
	if prevMark > startIdx {
		var newMark int
		if prevMark <= evictEnd {
			newMark = startIdx + 1
		} else {
			newMark = prevMark - (removedCount - 1)
		}
		if newMark > len(s.History) {
			newMark = len(s.History)
		}
		s.ClampCompactionHighWater(newMark)
	}

	if s.HistoryPath != "" {
		s.persistMu.Lock()
		histPath := s.HistoryPath
		var metaErr error
		if !s.skipMetadata {
			metaErr = SaveSessionMeta(s.generateSessionMetaLocked(s.History, histPath))
		}
		if metaErr != nil {
			s.persistMu.Unlock()
			s.History = prevHistory
			s.SetCompactionHighWater(prevMark)
			s.historyGen.Add(1)
			return EvictionReport{TokensBefore: tokensBefore, TokensAfter: tokensBefore}, fmt.Errorf("updating session metadata before eviction: %w", metaErr)
		}
		saveErr := saveHistoryFn(histPath, s.History)
		s.persistMu.Unlock()
		if saveErr != nil {
			s.History = prevHistory
			s.SetCompactionHighWater(prevMark)
			s.historyGen.Add(1)
			if !s.skipMetadata {
				_ = SaveSessionMeta(s.generateSessionMetaLocked(prevHistory, histPath))
			}
			return EvictionReport{TokensBefore: tokensBefore, TokensAfter: tokensBefore}, fmt.Errorf("saving evicted history: %w", saveErr)
		}
	}

	return EvictionReport{
		MessagesEvicted: evictedRealMsgs,
		TokensBefore:    tokensBefore,
		TokensAfter:     tokensAfter,
		TokensSaved:     tokensBefore - tokensAfter,
		ArchiveID:       archiveID,
	}, nil
}

// TruncateOversizedToolResults is a last-resort emergency shrinker called when
// EvictOldestTurns leaves a session above targetBudgetTokens (e.g. a giant
// tool result inside the trailing 2 turns). Protected activate_skill results
// are never touched, originals are archived in store before truncation, and
// Role/ToolCallID pairing plus valid UTF-8 are preserved.
func (s *Session) TruncateOversizedToolResults(store ElideStore, targetBudgetTokens int) (EvictionReport, error) {
	s.historyMu.Lock()
	defer s.historyMu.Unlock()

	tokensBefore := historyMessageTokens(s.History)
	rep := EvictionReport{TokensBefore: tokensBefore, TokensAfter: tokensBefore}
	if targetBudgetTokens <= 0 || tokensBefore <= targetBudgetTokens {
		return rep, nil
	}

	originTool := make(map[string]string)
	for i := range s.History {
		for _, tc := range s.History[i].ToolCalls {
			if tc.ID != "" && tc.Function.Name != "" {
				originTool[tc.ID] = tc.Function.Name
			}
		}
	}

	type cand struct {
		idx    int
		tokens int
	}
	var cands []cand
	for i := range s.History {
		m := s.History[i]
		if m.Role != "tool" || len(m.Content.Parts) != 0 || len(m.Content.Text) <= minCompactChars {
			continue
		}
		if name, ok := originTool[m.ToolCallID]; ok && compaction.ProtectedTool(name) {
			continue
		}
		cands = append(cands, cand{idx: i, tokens: common.EstimateTokenCount(m.Content.Text)})
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].tokens > cands[j].tokens })

	work := cloneChatMessages(s.History)
	curTokens := tokensBefore
	modified := 0
	for _, c := range cands {
		if curTokens <= targetBudgetTokens {
			break
		}
		orig := work[c.idx].Content.Text
		preview := truncateRunes(strings.ToValidUTF8(orig, "\ufffd"), 512)
		var replacement string
		if store != nil {
			origTokens := common.EstimateTokenCount(orig)
			summary := compaction.Summarise(orig, compaction.SummaryMaxChars)
			id := compaction.ContentID(orig, "emergency-tool", "r")
			names := compaction.ExtractNames(orig, compaction.DefaultNameLimit)
			if len(names) == 0 {
				names = nil
			}
			origin := compaction.Origin{Source: compaction.OriginSourceHistory, Ref: work[c.idx].ToolCallID}
			if name, ok := originTool[work[c.idx].ToolCallID]; ok {
				origin.Source = compaction.OriginSourceToolPrefix + name
			}
			if err := putRecordChecked(store, compaction.Record{
				ID:      id,
				Text:    orig,
				Kind:    compaction.RecordKindElidedSegment,
				Origin:  origin,
				Tokens:  origTokens,
				Summary: summary,
				Names:   names,
			}); err != nil {
				return rep, fmt.Errorf("archiving oversized tool output: %w", err)
			}
			ptr := compaction.FormatPointer(compaction.Pointer{ID: id, Tokens: origTokens, Summary: summary})
			replacement = preview + "\n\n... [truncated oversized tool output to fit context budget]\n" + ptr
			rep.ArchiveID = id
		} else {
			replacement = preview + "\n\n... [truncated oversized tool output to fit context budget]"
		}
		newTok := common.EstimateTokenCount(replacement)
		if newTok >= c.tokens {
			continue
		}
		work[c.idx].Content = client.TextContent(replacement)
		curTokens -= c.tokens - newTok
		modified++
	}

	if modified == 0 {
		if curTokens > targetBudgetTokens {
			return rep, ErrBudgetExceeded
		}
		return rep, nil
	}

	prevHistory := cloneChatMessages(s.History)
	s.History = work
	s.historyGen.Add(1)
	if s.HistoryPath != "" {
		s.persistMu.Lock()
		histPath := s.HistoryPath
		saveErr := saveHistoryFn(histPath, s.History)
		s.persistMu.Unlock()
		if saveErr != nil {
			s.History = prevHistory
			s.historyGen.Add(1)
			return rep, fmt.Errorf("saving emergency-truncated history: %w", saveErr)
		}
	}

	rep.MessagesEvicted = modified
	rep.TokensAfter = historyMessageTokens(s.History)
	rep.TokensSaved = tokensBefore - rep.TokensAfter
	if rep.TokensAfter > targetBudgetTokens {
		return rep, ErrBudgetExceeded
	}
	return rep, nil
}
