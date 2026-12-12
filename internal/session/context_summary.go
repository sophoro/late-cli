package session

import (
	"fmt"
	"strings"
	"time"

	"late/internal/client"
)

// Summary-and-continue history surgery.
//
// Compaction (compact.go) only ever RELOCATES content inside messages that
// already exist: it elides segments into the store and leaves an
// [[elided …]] pointer where the run stood. Two surfaces are structurally
// outside its reach:
//
//   - the frozen prefix, whose bytes are the prompt-cache anchor and are
//     never re-scored or rewritten below CompactionHighWater; and
//   - the messages compactableContent refuses to touch — every user turn and
//     every pure-prose assistant turn (no ToolCalls), which is conversation
//     narrative rather than recoverable work output.
//
// When a long-running subagent reaches its context ceiling, those two
// surfaces are exactly what is left to reclaim, and elision cannot shrink
// them at all. The only remaining move is to rewrite history: collapse a
// range of messages into one summary message so the transcript continues
// instead of ending. ApplyContextSummary is that surgery — the history half
// of summarise-and-continue; producing the summary text is someone else's
// job (the caller supplies the message).
//
// The safety properties it exists to provide:
//
//   - The system prompt at index 0 is untouchable (from >= 1), so the
//     provider prompt-cache anchor and every byte below the replacement
//     range survive verbatim.
//   - Nothing is half-applied: every rejection returns before the swap, and
//     the swap itself happens under historyMu, so a concurrent reader either
//     sees the old history or the new one, never a torn middle.
//   - It is mutually exclusive with every compaction path via the same
//     TryBeginCompaction gate, because a summary rewriting a range while a
//     compaction walk scores that range would silently re-score rewritten
//     bytes and advance a high-water mark over messages that no longer exist.
//   - The stored message is self-identifying (ContextSummaryMarker), and a
//     range that already holds a summary is refused — the loop-safety guard
//     lives at the storage layer, where a caller cannot forget it.

// ContextSummaryMarker is the wire-format prefix that marks a history message
// as a system-authored context summary written by ApplyContextSummary.
//
// It is a STABLE ON-DISK FORMAT: summarised sessions already saved by older
// builds contain this exact byte sequence at the start of the summary
// message's content, and IsContextSummary detects summaries by it. Changing
// the marker text orphans those saved sessions — they would load as ordinary
// turns, the summary-of-a-summary guard would stop firing for them, and a
// re-summarisation pass would happily swallow its own previous digest. Treat
// this constant as frozen as the system prompt it sits next to.
const ContextSummaryMarker = "[context summary]"

// contextSummaryRoles is the set of roles a stored summary message may
// carry: exactly the roles this package's request sanitizer and the
// OpenAI-compatible wire format understand. Callers should prefer "user" —
// retrieve.go's retrievedContextRole precedent — because a role="system"
// turn in the middle of a conversation is precisely what StartStream takes
// care not to emit; "system" is permitted here rather than forbidden so a
// provider that does accept mid-conversation system turns can be targeted.
var contextSummaryRoles = map[string]bool{
	"system":    true,
	"user":      true,
	"assistant": true,
	"tool":      true,
}

// IsContextSummary reports whether msg is (or claims to be) a system-authored
// context summary, by testing its text content for the ContextSummaryMarker
// prefix ApplyContextSummary stores. Leading whitespace is ignored so a
// variant cannot slip past the guard and then fail to be detected after a
// save/load round trip; the marker must start the content — a digest that
// merely mentions it further down is an ordinary message.
//
// Detection is deliberately content-addressed rather than role- or
// flag-addressed: there is no dedicated role for summaries (roles are a
// provider wire concept), and a flag would not survive the JSON history file,
// where only the message's own bytes round-trip.
func IsContextSummary(msg client.ChatMessage) bool {
	return strings.HasPrefix(strings.TrimSpace(msg.Content.String()), ContextSummaryMarker)
}

// newContextSummaryMessage validates a caller-supplied summary and returns
// the message as it will be stored: content replaced by
// ContextSummaryMarker+"\n"+the caller's text, and a Timestamp stamped when
// the caller did not supply one (the same convention appendMessage uses, so
// the TUI transcript renders a time prefix for the summary turn too).
//
// Everything rejected here is rejected BEFORE any history state is touched,
// and each rejection is a real hazard rather than hygiene:
//
//   - an unknown role would be sent to the provider as garbage;
//   - empty (or whitespace-only) content would store a marker that carries no
//     digest — the range it replaced would be gone with nothing to replace it;
//   - Content.Parts would defeat the wire format outright:
//     client.MessageContent.MarshalJSON emits Parts and DROPS Text, so the
//     marker would vanish from the saved file and IsContextSummary could
//     never find it again after a reload;
//   - ToolCalls / ToolCallID would make the digest announce tool calls that
//     nobody issued: SanitizeForRequest would then have to fabricate a
//     tool result for every one of them on every later request;
//   - a summary whose text already carries the marker is a summary of a
//     summary — a digest summarised again degrades to noise, and accepting it
//     is how a summarise-and-continue loop would feed itself.
func newContextSummaryMessage(summary client.ChatMessage) (client.ChatMessage, error) {
	if !contextSummaryRoles[summary.Role] {
		return client.ChatMessage{}, fmt.Errorf("context summary: invalid role %q: want one of system, user, assistant, tool", summary.Role)
	}
	if len(summary.Content.Parts) > 0 {
		return client.ChatMessage{}, fmt.Errorf("context summary: summary must be text-only, got %d content part(s): parts are marshalled INSTEAD of the text field, which would drop the %s marker from the saved history", len(summary.Content.Parts), ContextSummaryMarker)
	}
	if strings.TrimSpace(summary.Content.Text) == "" {
		return client.ChatMessage{}, fmt.Errorf("context summary: summary content is empty: refusing to replace a range with a marker that carries no digest")
	}
	if IsContextSummary(summary) {
		return client.ChatMessage{}, fmt.Errorf("context summary: summary content already starts with %s: refusing to summarise a summary", ContextSummaryMarker)
	}
	if len(summary.ToolCalls) > 0 {
		return client.ChatMessage{}, fmt.Errorf("context summary: summary must not carry tool calls (%d): a digest announcing unissued tool calls forces SanitizeForRequest to fabricate a result for each one", len(summary.ToolCalls))
	}
	if summary.ToolCallID != "" {
		return client.ChatMessage{}, fmt.Errorf("context summary: summary must not carry a tool_call_id (%q): a digest is not a tool result", summary.ToolCallID)
	}

	stored := summary
	stored.Content = client.TextContent(ContextSummaryMarker + "\n" + summary.Content.Text)
	if stored.Timestamp == "" {
		stored.Timestamp = time.Now().Format(time.RFC3339)
	}
	return stored, nil
}

// ApplyContextSummary replaces messages[from:to] with a single summary message,
// the history-surgery half of summarise-and-continue. Elision can only shrink
// the middle and tail of a transcript; this is what shrinks the frozen head and
// the pure-prose turns that compactableContent refuses to touch.
//
// The stored message is summary's, with its content rewritten to
// ContextSummaryMarker + "\n" + summary's text (see newContextSummaryMessage),
// so a later pass can always tell a digest from a conversation turn.
//
// Rejections never mutate: from < 1 (index 0 is the system prompt, the
// byte-identical prompt-cache anchor), to <= from, to > len(history), a range
// that already contains a summary, and any malformed summary.
//
// Concurrency: the whole call holds the same per-session compaction gate
// every other compaction path takes (TryBeginCompaction, non-emergency so it
// fails fast instead of queueing behind a walk), released on every return
// path; and the read-validate-build-swap runs under historyMu as one
// critical section with no I/O inside it, so a concurrent reader never
// observes a half-rewritten history and a concurrent appender either lands
// before or after the swap. Unlike CompactContext, which must hold historyMu
// across scorer HTTP calls and therefore stages a work copy and re-checks
// for staleness at commit time, this path needs neither: there is nothing
// slow between reading the history and swapping it.
//
// After the swap the history generation is bumped exactly the way the
// append/truncate paths bump it, so an in-flight PersistHistory or
// mid-turn snapshot that captured the pre-summary state skips its write
// instead of reverting the surgery on disk; the compaction high-water mark is
// clamped to the new length (see applyContextSummarySwap); and the result is
// persisted through PersistHistory followed by UpdateSessionMetadata — the
// history file first, the metadata second, matching saveAndNotify and
// CompactContext's documented ordering. An in-memory session (empty
// HistoryPath) persists nothing at all, the same early-out saveAndNotify
// uses, so summarising a subagent that opted out of history files does not
// create one. A persistence failure is reported, not rolled back: the
// in-memory history is already correct and the agent must keep working —
// wiping a good digest to undo a disk error would fail the run twice.
func (s *Session) ApplyContextSummary(summary client.ChatMessage, from, to int) error {
	if s == nil {
		return fmt.Errorf("context summary: no session")
	}

	// Validate and build the stored message first: a malformed summary is a
	// caller bug and must not have to wait for the compaction gate to report
	// it, and it certainly must not touch history.
	stored, err := newContextSummaryMessage(summary)
	if err != nil {
		return err
	}

	release, ok := s.TryBeginCompaction(false)
	if !ok {
		return fmt.Errorf("context summary: another compaction is running on this session; refusing to rewrite history underneath it")
	}
	defer release()

	if err := s.swapContextSummary(from, to, stored); err != nil {
		return err
	}

	// Persistence. HistoryPath is read under persistMu because that is how
	// the sibling writers (PopLastUserMessage, CompactContext) read it.
	s.persistMu.Lock()
	histPath := s.HistoryPath
	s.persistMu.Unlock()
	if histPath == "" {
		return nil // in-memory session: nothing to persist
	}
	if err := s.PersistHistory(); err != nil {
		return fmt.Errorf("saving summarised history: %w", err)
	}
	// PersistHistory deliberately does NOT refresh the .meta.json sidecar,
	// and this path moved metadata: the clamped high-water mark is exactly
	// what the resume path restores from the sidecar (SessionMeta
	// .CompactionHighWater), so without this write a resumed session would
	// reload the stale mark and every later CompactContext would fail with
	// ErrFrozenPrefix. UpdateSessionMetadata is a no-op for subagent
	// sessions, which never own a sidecar.
	if err := s.UpdateSessionMetadata(); err != nil {
		return fmt.Errorf("persisting clamped compaction high-water mark: %w", err)
	}
	return nil
}

// swapContextSummary validates the range against the live history and
// performs the replacement as one historyMu critical section. All its
// rejections happen before the first write, so an error return leaves
// history byte-identical.
func (s *Session) swapContextSummary(from, to int, stored client.ChatMessage) error {
	// historyMu is the lock every other history mutator takes for its slice
	// write (appends, truncations, pops, the compaction commit). The lock
	// order is historyMu -> compactionMu, which is the order Rewind and
	// PopLastUserMessage already use when they clamp the mark while holding
	// historyMu; nothing here takes them in the opposite order.
	s.historyMu.Lock()
	defer s.historyMu.Unlock()

	n := len(s.History)
	if from < 1 {
		return fmt.Errorf("context summary: from = %d: the summary range must start at index 1 or later; history[0] is the system prompt and is never replaced", from)
	}
	if to <= from {
		return fmt.Errorf("context summary: to = %d must be greater than from = %d: the range [%d:%d] is empty", to, from, from, to)
	}
	if to > n {
		return fmt.Errorf("context summary: to = %d is past the end of the %d-message history", to, n)
	}
	for i := from; i < to; i++ {
		if IsContextSummary(s.History[i]) {
			return fmt.Errorf("context summary: range [%d:%d] already contains a context summary at index %d: refusing to summarise a summary", from, to, i)
		}
	}

	// Build the whole replacement slice before touching s.History: readers
	// hold either the old header or the new one, never a partially rewritten
	// array. The message structs are copied by value into a fresh backing
	// array (as EvictOldestTurns and the CompactContext commit do); their
	// slice fields still alias the originals, which is safe here because this
	// path never writes through a field in place — the hazard that comment in
	// AppendToLastMessage guards is an in-place Parts[i].Text write, and there
	// is none.
	merged := make([]client.ChatMessage, 0, n-(to-from)+1)
	merged = append(merged, s.History[:from]...)
	merged = append(merged, stored)
	merged = append(merged, s.History[to:]...)

	s.History = merged
	s.historyGen.Add(1) // invalidates stale in-flight snapshots (see persistHistorySnapshot)

	// Keep the frozen prefix coherent with the history it froze. A summary is
	// SHORTER than the range it replaced, so a mark that was in range before
	// (a completed mutating walk sets it to the history length it covered)
	// can now point past the end — and nothing else will ever lower it, since
	// the mark is monotonic and only raised. That is not cosmetic:
	// CompactContext refuses the entire run with ErrFrozenPrefix when
	// mark > len(history), so an unclamped summary would make the session
	// uncompactable for the rest of its life, exactly when it needs
	// compaction most, and a resumed session would restore the stale mark
	// from the meta sidecar and hit the same wall. ClampCompactionHighWater
	// only LOWERS, so a mark at or below the new length — including one
	// covering the untouched head below `from`, index 0 included — is
	// preserved exactly as it was.
	s.ClampCompactionHighWater(len(merged))
	return nil
}
