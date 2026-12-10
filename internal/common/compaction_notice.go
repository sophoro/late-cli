// CompactionNotice is the value type for "a compaction pass just happened, and
// here is what it did", carried to the surfaces that show it inline.
//
// WHY IT LIVES IN common: it is produced deep in the executor, handed over in
// cmd/late, and rendered by internal/tui — and internal/tui must not import
// internal/executor. This is the same route RetryEvent already takes: a plain
// value in common crosses the boundary so neither side has to know the other,
// and the AgentID (the orchestrator id the same package puts on the context)
// is what routes a subagent's notice to the subagent's own transcript.
//
// It is TRANSIENT UI SIGNAL: never persisted, and never written into session
// history. A history write invalidates the frozen prompt-cache prefix — the
// very cost a compaction pass is judged against — and taxes every later
// request with its tokens, so this line exists only at render time. The
// durable record of a lossy pass remains the eviction marker EvictOldestTurns
// already inserts into history; the durable record of a lossless one is the
// inline [[elided …]] pointers.
//
// It is PURE DATA on purpose: no Text(), no formatting, no render method.
// Wording is a presentation decision and belongs with the renderer
// (internal/tui); producers only report what happened. The Kind constants are
// here for the same reason in the other direction — one spelling both the
// producer and the renderer compile against, so neither can drift.

package common

// CompactionNotice Kind values. A notice always names the mechanism that ran,
// because the mechanisms differ in what they cost: elision is reversible in
// place, eviction removes whole turns, and the last three are decisions not to
// touch history at all — a line claiming a compaction happened when the pass
// only reported, declined, or failed would be a lie about the user's context.
const (
	// CompactionNoticeElide is a lossless JEV pass: segments relocated into
	// store, history rewritten with pointers, everything expandable.
	CompactionNoticeElide = "elide"
	// CompactionNoticeEvict is the emergency fallback: oldest turns archived
	// into store and replaced by a marker (ArchiveID expands them).
	CompactionNoticeEvict = "evict"
	// CompactionNoticeTruncate is the oversized-tool-result pass: long tool
	// outputs archived, previews left in place with a pointer.
	CompactionNoticeTruncate = "truncate"
	// CompactionNoticeShadow is a report-only pass (compaction-mode: shadow):
	// the numbers a mutating run would have produced, nothing applied.
	CompactionNoticeShadow = "shadow"
	// CompactionNoticeDeclined is the cache-economics guard refusing a pass
	// before it mutated anything.
	CompactionNoticeDeclined = "declined"
	// CompactionNoticeFailed is a pass that stopped with an error; the counts
	// describe what it completed before stopping.
	CompactionNoticeFailed = "failed"
	// CompactionNoticeEscalated is not a pass but the decision after one: the
	// pass freed less than MinFreedPercent of the window, so compacting
	// stopped rather than pay another re-prefill (handoff, or no retry).
	CompactionNoticeEscalated = "escalated"
)

// CompactionNotice describes one completed compaction pass, for surfaces that
// show it inline. Zero values mean "unknown/not applicable", and the renderer
// drops the clause rather than guessing: a ContextWindow of 0 has no
// percentage to report, and an empty ArchiveID has nothing to expand.
type CompactionNotice struct {
	AgentID string // common.GetOrchestratorID(ctx) — routes to the right transcript
	Kind    string // one of the CompactionNotice* constants above
	// Emergency marks a pass forced by an actual context overflow (the 413 /
	// too-large path) rather than proactive pressure — the lossy mechanisms
	// are emergency ones.
	Emergency bool
	// TokensSaved is TokensBefore - TokensAfter for the messages this pass
	// owned; TokensBefore/TokensAfter are the history sums either side of it.
	// ContextWindow is the model's declared window (0 when unknown), the
	// denominator for "how much of the room did this recover".
	TokensSaved, TokensBefore, TokensAfter, ContextWindow int
	// SegmentsElided counts relocated segments; MessagesCompacted counts
	// messages rewritten, and — because a mutating run folds emergency
	// eviction into it — includes archived turns. EvictedTurns is the part of
	// that total which is archived turns (see session.CompactionReport).
	SegmentsElided, MessagesCompacted, EvictedTurns int
	// Provenance of what this pass removed, per mechanism. TokensSaved answers
	// "how much came back" but not "how much of it was prior reasoning" — the
	// difference between a strip the reader might want to re-read and one they
	// plainly do not. ReasoningStripped/ReasoningBytes count the prior-turn
	// assistant reasoning this pass cleared (count + exact bytes of the text
	// removed); WriteArgsElided/WriteArgsBytes count the historical write_file /
	// target_edit argument payloads relocated to the store instead of dropped.
	// These are BYTES REMOVED, not bytes retained: a figure no feature owns can
	// never leak into them, and StoreSize/ArchiveID stay the authority on what
	// is still recoverable.
	ReasoningStripped, ReasoningBytes int
	WriteArgsElided, WriteArgsBytes   int
	// ArchiveID is the store id of archived material: the `expand id=` a human
	// or the model uses to get the text back.
	ArchiveID string
	// MinFreedPercent is the floor in force when Kind == CompactionNoticeEscalated
	// — the share of the window the pass had to clear to keep going.
	MinFreedPercent int
	// HandedOff is the escalated line's ending: true means the remainder of the
	// run was handed off to the orchestrator, false means the request was simply
	// not retried. It is only meaningful with Kind == CompactionNoticeEscalated.
	//
	// It CANNOT be inferred from AgentID, which is why it is its own field: the
	// ROOT agent has an orchestrator id too (common.MainAgentID), so a non-empty
	// AgentID does not mean "this is a subagent". AgentID answers WHO the notice
	// is addressed to — the TUI routes on it, and it must stay populated for the
	// root as well — while HandedOff records WHAT THE EXECUTOR DECIDED to do next,
	// which only the deciding site knows. Both the reactive give-up and the
	// pre-flight Stage-2 skip can fire for either kind of session, and only the
	// subagent has a handoff target; the root returns a typed verdict and stops.
	HandedOff bool
}
