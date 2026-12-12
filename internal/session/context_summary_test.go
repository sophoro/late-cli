package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"late/internal/client"
)

// Tests for ApplyContextSummary — the history surgery that lets a summarised
// agent CONTINUE instead of ending the run. The two properties that dominate
// here are (a) nothing below the replacement range ever changes (index 0 is
// the byte-identical prompt-cache anchor asserted elsewhere in the package)
// and (b) a rejection is a pure no-op.

const ctxSummaryPrompt = "PINNED SYSTEM PROMPT — byte-identical across every history surgery"

// ctxSummaryFixture is a six-message transcript shaped like a real subagent
// run: system prompt, user goal, an assistant tool-call turn with its result,
// a pure-prose assistant turn (the surface compactableContent refuses), and a
// trailing user turn.
func ctxSummaryFixture() []client.ChatMessage {
	return []client.ChatMessage{
		{Role: "system", Content: client.TextContent(ctxSummaryPrompt), Timestamp: "2024-01-01T00:00:00Z"},
		{Role: "user", Content: client.TextContent("first task: read the repo"), Timestamp: "2024-01-01T00:00:01Z"},
		{
			Role:             "assistant",
			Content:          client.TextContent("I will list the files first."),
			ReasoningContent: "considered several approaches",
			ToolCalls: []client.ToolCall{{
				ID:       "tc-1",
				Type:     "function",
				Function: client.FunctionCall{Name: "bash", Arguments: `{"command":"ls"}`},
			}},
			Timestamp: "2024-01-01T00:00:02Z",
		},
		{Role: "tool", ToolCallID: "tc-1", Content: client.TextContent("main.go\nsession.go"), Timestamp: "2024-01-01T00:00:03Z"},
		{Role: "assistant", Content: client.TextContent("Narrative plan the elider must never touch."), Timestamp: "2024-01-01T00:00:04Z"},
		{Role: "user", Content: client.TextContent("next task: fix the flaky test"), Timestamp: "2024-01-01T00:00:05Z"},
	}
}

// ctxSummaryStored builds the same marker-prefixed content
// ApplyContextSummary stores, so tests can plant a pre-existing summary.
func ctxSummaryStored(text string) client.ChatMessage {
	return client.ChatMessage{
		Role:    "user",
		Content: client.TextContent(ContextSummaryMarker + "\n" + text),
	}
}

func ctxSummaryDigest() client.ChatMessage {
	return client.ChatMessage{Role: "user", Content: client.TextContent("DIGEST: read the repo, listed files, plan agreed.")}
}

// ctxSummaryJSON marshals messages to their on-disk wire form: two histories
// that marshal to the same string are byte-identical, which is exactly the
// invariant under test (a field-by-field compare would miss a field the
// marshaller adds or drops).
func ctxSummaryJSON(t *testing.T, msgs []client.ChatMessage) string {
	t.Helper()
	data, err := json.Marshal(msgs)
	if err != nil {
		t.Fatalf("marshal history for byte-identity compare: %v", err)
	}
	return string(data)
}

func ctxSummaryMsgJSON(t *testing.T, msg client.ChatMessage) string {
	t.Helper()
	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal message for byte-identity compare: %v", err)
	}
	return string(data)
}

func TestApplyContextSummaryHappyPath(t *testing.T) {
	before := ctxSummaryFixture()
	s := New(nil, "", cloneChatMessages(before), ctxSummaryPrompt, false)
	beforeSnap := s.HistorySnapshot()
	beforeJSON := ctxSummaryJSON(t, beforeSnap)
	beforeGen := s.HistoryGen()

	if err := s.ApplyContextSummary(ctxSummaryDigest(), 1, 4); err != nil {
		t.Fatalf("ApplyContextSummary: %v", err)
	}

	after := s.HistorySnapshot()
	if ctxSummaryJSON(t, after) == beforeJSON {
		t.Fatal("ApplyContextSummary reported success but left the history untouched")
	}
	wantLen := len(before) - (4 - 1) + 1
	if len(after) != wantLen {
		t.Fatalf("history length = %d, want %d (%v)", len(after), wantLen, summaryTexts(after))
	}

	// The frozen prompt: index 0 unchanged, byte for byte, and still the
	// system prompt.
	if got, want := ctxSummaryMsgJSON(t, after[0]), ctxSummaryMsgJSON(t, beforeSnap[0]); got != want {
		t.Errorf("history[0] changed:\n got %s\nwant %s", got, want)
	}
	if after[0].Role != "system" || after[0].Content.String() != ctxSummaryPrompt {
		t.Errorf("history[0] = %q/%q, want system prompt verbatim", after[0].Role, after[0].Content.String())
	}

	// Exactly one summary message sits at index `from`.
	if got, want := after[1].Content.String(), ContextSummaryMarker+"\n"+ctxSummaryDigest().Content.Text; got != want {
		t.Errorf("summary content = %q, want %q", got, want)
	}
	if after[1].Role != "user" {
		t.Errorf("summary role = %q, want the caller's role %q", after[1].Role, "user")
	}
	if !IsContextSummary(after[1]) {
		t.Errorf("stored summary is not detected by IsContextSummary: %q", after[1].Content.String())
	}
	if after[1].Timestamp == "" {
		t.Errorf("stored summary has no timestamp; the surgery should stamp it like appendMessage does")
	}
	if strings.Contains(after[1].Content.String(), "I will list the files first.") {
		t.Errorf("replaced range survived inside the summary: %q", after[1].Content.String())
	}

	// Everything after `to` is preserved in order, byte-identical.
	tail := after[2:]
	wantTail := beforeSnap[4:]
	if len(tail) != len(wantTail) {
		t.Fatalf("tail length = %d, want %d", len(tail), len(wantTail))
	}
	for i := range tail {
		if got, want := ctxSummaryMsgJSON(t, tail[i]), ctxSummaryMsgJSON(t, wantTail[i]); got != want {
			t.Errorf("tail[%d] changed:\n got %s\nwant %s", i, got, want)
		}
	}
	if got := tail[len(tail)-1].Content.String(); got != "next task: fix the flaky test" {
		t.Errorf("last message = %q, want the live user turn preserved", got)
	}

	// Caches must invalidate the way every other mutation invalidates them.
	if s.HistoryGen() <= beforeGen {
		t.Errorf("HistoryGen = %d, want > %d after the swap", s.HistoryGen(), beforeGen)
	}
}

func TestApplyContextSummaryRejectionsAreNoOps(t *testing.T) {
	cases := []struct {
		name    string
		history []client.ChatMessage
		summary client.ChatMessage
		from    int
		to      int
	}{
		{"from_zero", nil, ctxSummaryDigest(), 0, 4},
		{"from_negative", nil, ctxSummaryDigest(), -1, 4},
		{"to_equals_from", nil, ctxSummaryDigest(), 2, 2},
		{"to_before_from", nil, ctxSummaryDigest(), 4, 2},
		{"to_past_end", nil, ctxSummaryDigest(), 1, len(ctxSummaryFixture()) + 1},
		{"empty_summary", nil, client.ChatMessage{Role: "user"}, 1, 4},
		{"whitespace_summary", nil, client.ChatMessage{Role: "user", Content: client.TextContent("   \n\t ")}, 1, 4},
		{"role_empty", nil, client.ChatMessage{Role: "", Content: client.TextContent("digest")}, 1, 4},
		{"role_unknown", nil, client.ChatMessage{Role: "sys", Content: client.TextContent("digest")}, 1, 4},
		{"role_wrong_case", nil, client.ChatMessage{Role: "User", Content: client.TextContent("digest")}, 1, 4},
		{"summary_of_summary", nil, client.ChatMessage{Role: "user", Content: client.TextContent(ContextSummaryMarker + "\nalready a digest")}, 1, 4},
		{"summary_marker_with_leading_space", nil, client.ChatMessage{Role: "user", Content: client.TextContent(" " + ContextSummaryMarker + "\nalready a digest")}, 1, 4},
		{"summary_with_parts", nil, client.ChatMessage{Role: "user", Content: client.MessageContent{Text: "digest", Parts: []client.ContentPart{{Type: client.ContentPartText, Text: "digest"}}}}, 1, 4},
		{"summary_with_tool_calls", nil, client.ChatMessage{Role: "assistant", Content: client.TextContent("digest"), ToolCalls: []client.ToolCall{{ID: "tc-x", Function: client.FunctionCall{Name: "bash", Arguments: "{}"}}}}, 1, 4},
		{"summary_with_tool_call_id", nil, client.ChatMessage{Role: "tool", ToolCallID: "tc-1", Content: client.TextContent("digest")}, 1, 4},
		{"range_contains_existing_summary", append(ctxSummaryFixture()[:3], ctxSummaryStored("an earlier digest"), ctxSummaryFixture()[4]), ctxSummaryDigest(), 1, 5},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			history := tc.history
			if history == nil {
				history = ctxSummaryFixture()
			}
			s := New(nil, "", cloneChatMessages(history), ctxSummaryPrompt, false)
			beforeSnap := s.HistorySnapshot()
			beforeJSON := ctxSummaryJSON(t, beforeSnap)
			beforeGen := s.HistoryGen()
			s.SetCompactionHighWater(len(beforeSnap))
			beforeMark := s.CompactionHighWater()

			err := s.ApplyContextSummary(tc.summary, tc.from, tc.to)
			if err == nil {
				t.Fatalf("ApplyContextSummary(%d, %d) = nil error, want rejection", tc.from, tc.to)
			}
			if afterJSON := ctxSummaryJSON(t, s.HistorySnapshot()); afterJSON != beforeJSON {
				t.Errorf("rejection mutated history:\n got %s\nwant %s", afterJSON, beforeJSON)
			}
			if got := s.HistoryGen(); got != beforeGen {
				t.Errorf("rejection bumped HistoryGen: got %d, want %d", got, beforeGen)
			}
			if got := s.CompactionHighWater(); got != beforeMark {
				t.Errorf("rejection moved the high-water mark: got %d, want %d", got, beforeMark)
			}
		})
	}
}

// TestApplyContextSummaryRefusesFromZero pins the prompt-cache invariant on
// its own: from == 0 is otherwise a perfectly well-formed range, and it is
// still the one refusal that must never be granted.
func TestApplyContextSummaryRefusesFromZero(t *testing.T) {
	s := New(nil, "", cloneChatMessages(ctxSummaryFixture()), ctxSummaryPrompt, false)
	beforeSnap := s.HistorySnapshot()

	// from == 0, to == len(history): the range itself is valid, only the
	// frozen prompt makes it illegal.
	if to := len(beforeSnap); to <= 0 {
		t.Fatalf("fixture too short to test: %d", to)
	}
	err := s.ApplyContextSummary(ctxSummaryDigest(), 0, len(beforeSnap))
	if err == nil {
		t.Fatal("from = 0 accepted: the system prompt is replaceable")
	}
	if got, want := ctxSummaryMsgJSON(t, s.HistorySnapshot()[0]), ctxSummaryMsgJSON(t, beforeSnap[0]); got != want {
		t.Errorf("history[0] changed on the from = 0 rejection:\n got %s\nwant %s", got, want)
	}
	if got := s.HistorySnapshot()[0].Content.String(); got != ctxSummaryPrompt {
		t.Errorf("history[0] = %q, want the pinned prompt", got)
	}

	// The very same call with from = 1 is accepted — the refusal is about
	// index 0, not about the shape of the range.
	if err := s.ApplyContextSummary(ctxSummaryDigest(), 1, len(beforeSnap)); err != nil {
		t.Fatalf("the identical range from index 1 must be accepted: %v", err)
	}
	if got, want := ctxSummaryMsgJSON(t, s.HistorySnapshot()[0]), ctxSummaryMsgJSON(t, beforeSnap[0]); got != want {
		t.Errorf("history[0] changed on the accepted from = 1 call:\n got %s\nwant %s", got, want)
	}
}

func TestIsContextSummaryRoundTrip(t *testing.T) {
	s := New(nil, "", cloneChatMessages(ctxSummaryFixture()), ctxSummaryPrompt, false)
	if err := s.ApplyContextSummary(ctxSummaryDigest(), 1, 4); err != nil {
		t.Fatalf("ApplyContextSummary: %v", err)
	}
	stored := s.HistorySnapshot()[1]
	if !IsContextSummary(stored) {
		t.Errorf("IsContextSummary = false for the stored message %q", stored.Content.String())
	}
	// The digest body is preserved after the marker.
	if body := strings.TrimPrefix(stored.Content.String(), ContextSummaryMarker+"\n"); body != ctxSummaryDigest().Content.Text {
		t.Errorf("digest body after the marker = %q, want %q", body, ctxSummaryDigest().Content.Text)
	}

	if IsContextSummary(client.ChatMessage{Role: "user", Content: client.TextContent("a plain turn")}) {
		t.Error("IsContextSummary = true for a plain turn")
	}
	if IsContextSummary(client.ChatMessage{Role: "user", Content: client.TextContent("the agent typed " + ContextSummaryMarker + " mid-sentence")}) {
		t.Error("IsContextSummary = true for a turn that merely mentions the marker (it must START with it)")
	}
	if IsContextSummary(client.ChatMessage{}) {
		t.Error("IsContextSummary = true for the zero message")
	}
}

func TestApplyContextSummaryClampsHighWater(t *testing.T) {
	t.Run("stale watermark beyond the new end is clamped", func(t *testing.T) {
		s := New(nil, "", cloneChatMessages(ctxSummaryFixture()), ctxSummaryPrompt, false)
		// A completed mutating walk would have marked the whole history.
		s.SetCompactionHighWater(len(ctxSummaryFixture()))
		beforeGen := s.HistoryGen()

		if err := s.ApplyContextSummary(ctxSummaryDigest(), 2, len(ctxSummaryFixture())); err != nil {
			t.Fatalf("ApplyContextSummary: %v", err)
		}
		newLen := len(s.HistorySnapshot())
		if got := s.CompactionHighWater(); got > newLen {
			t.Errorf("high-water mark = %d after shrinking to %d messages; CompactContext would fail the whole run with ErrFrozenPrefix", got, newLen)
		}
		if got := s.CompactionHighWater(); got != newLen {
			t.Errorf("high-water mark = %d, want the clamp to the new length %d", got, newLen)
		}
		if s.HistoryGen() <= beforeGen {
			t.Errorf("HistoryGen = %d, want it advanced past %d", s.HistoryGen(), beforeGen)
		}
	})

	t.Run("mark covering the untouched head is preserved", func(t *testing.T) {
		s := New(nil, "", cloneChatMessages(ctxSummaryFixture()), ctxSummaryPrompt, false)
		s.SetCompactionHighWater(1) // only the prompt is frozen
		if err := s.ApplyContextSummary(ctxSummaryDigest(), 1, 4); err != nil {
			t.Fatalf("ApplyContextSummary: %v", err)
		}
		if got := s.CompactionHighWater(); got != 1 {
			t.Errorf("high-water mark = %d, want 1: the clamp only lowers, it must never lift protection off the frozen head", got)
		}
	})
}

// TestApplyContextSummaryPersistsMarkerRoundTrip covers the whole point of the
// marker being a wire format: it has to still be there after the session is
// saved and reloaded, and the clamped high-water mark has to come back with it.
func TestApplyContextSummaryPersistsMarkerRoundTrip(t *testing.T) {
	tmpDir := t.TempDir()
	oldSessionDir := SessionDir
	SessionDir = func() (string, error) { return tmpDir, nil }
	t.Cleanup(func() { SessionDir = oldSessionDir })

	historyPath := filepath.Join(tmpDir, "session-summarise.json")
	if err := SaveHistory(historyPath, ctxSummaryFixture()); err != nil {
		t.Fatalf("SaveHistory(seed): %v", err)
	}
	loaded, err := LoadHistory(historyPath)
	if err != nil {
		t.Fatalf("LoadHistory(seed): %v", err)
	}
	s := New(nil, historyPath, loaded, ctxSummaryPrompt, false)
	s.SetCompactionHighWater(len(loaded))

	if err := s.ApplyContextSummary(ctxSummaryDigest(), 1, 4); err != nil {
		t.Fatalf("ApplyContextSummary: %v", err)
	}

	reloaded, err := LoadHistory(historyPath)
	if err != nil {
		t.Fatalf("LoadHistory: %v", err)
	}
	if len(reloaded) != 4 {
		t.Fatalf("persisted history has %d messages, want 4: %v", len(reloaded), summaryTexts(reloaded))
	}
	if got, want := ctxSummaryMsgJSON(t, reloaded[0]), ctxSummaryMsgJSON(t, loaded[0]); got != want {
		t.Errorf("persisted history[0] changed:\n got %s\nwant %s", got, want)
	}
	if !IsContextSummary(reloaded[1]) {
		t.Fatalf("marker did not survive the save/reload round trip: %q", reloaded[1].Content.String())
	}
	if got, want := reloaded[1].Content.String(), ContextSummaryMarker+"\n"+ctxSummaryDigest().Content.Text; got != want {
		t.Errorf("persisted summary = %q, want %q", got, want)
	}
	if got := reloaded[len(reloaded)-1].Content.String(); got != "next task: fix the flaky test" {
		t.Errorf("persisted tail = %q, want the live user turn", got)
	}

	// The reloaded marker keeps the loop-safety guard alive across a restart:
	// a summarise-and-continue pass must refuse to swallow it again.
	resumed := New(nil, historyPath, reloaded, ctxSummaryPrompt, false)
	if err := resumed.ApplyContextSummary(ctxSummaryDigest(), 1, 3); err == nil {
		t.Error("a reloaded summary was re-summarised: the guard only works while the process lives")
	}

	// The clamped mark is what a resume restores from the meta sidecar; if it
	// came back stale, the resumed session would be uncompactable.
	meta, err := LoadSessionMeta(filepath.Base(historyPath)[:len(filepath.Base(historyPath))-len(".json")])
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if meta.CompactionHighWater > len(reloaded) {
		t.Errorf("persisted high-water mark = %d for a %d-message history; the next CompactContext would abort with ErrFrozenPrefix", meta.CompactionHighWater, len(reloaded))
	}
	if meta.MessageCount != len(reloaded) {
		t.Errorf("persisted MessageCount = %d, want %d", meta.MessageCount, len(reloaded))
	}
}

// TestApplyContextSummaryInMemorySessionPersistsNothing pins the early-out:
// summarising a session with no history file must not create one (subagents
// run in memory unless history saving was opted into).
func TestApplyContextSummaryInMemorySessionPersistsNothing(t *testing.T) {
	tmpDir := t.TempDir()
	oldSessionDir := SessionDir
	SessionDir = func() (string, error) { return tmpDir, nil }
	t.Cleanup(func() { SessionDir = oldSessionDir })

	s := New(nil, "", cloneChatMessages(ctxSummaryFixture()), ctxSummaryPrompt, false)
	if err := s.ApplyContextSummary(ctxSummaryDigest(), 1, 4); err != nil {
		t.Fatalf("ApplyContextSummary: %v", err)
	}
	if len(s.HistorySnapshot()) != 4 {
		t.Fatalf("in-memory history not summarised")
	}
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("in-memory session wrote %d file(s) to %s, want none", len(entries), tmpDir)
	}
}

// TestApplyContextSummaryBusyGate: the surgery is mutually exclusive with
// every compaction path; a contended gate is an error, never a concurrent
// rewrite.
func TestApplyContextSummaryBusyGate(t *testing.T) {
	s := New(nil, "", cloneChatMessages(ctxSummaryFixture()), ctxSummaryPrompt, false)
	release, ok := s.TryBeginCompaction(false)
	if !ok {
		t.Fatal("could not acquire the compaction gate on a fresh session")
	}
	before := ctxSummaryJSON(t, s.HistorySnapshot())
	beforeGen := s.HistoryGen()

	err := s.ApplyContextSummary(ctxSummaryDigest(), 1, 4)
	if err == nil {
		release()
		t.Fatal("ApplyContextSummary mutated while another compaction held the gate")
	}
	if got := ctxSummaryJSON(t, s.HistorySnapshot()); got != before {
		t.Errorf("history mutated while the gate was held:\n got %s\nwant %s", got, before)
	}
	release()

	// The gate is released on every return path, including the rejection ones:
	// a refused call must not wedge the session.
	if err := s.ApplyContextSummary(ctxSummaryDigest(), 1, 99); err == nil {
		t.Fatal("out-of-range call should have failed")
	}
	again, ok := s.TryBeginCompaction(false)
	if !ok {
		t.Fatal("compaction gate leaked after a rejected ApplyContextSummary")
	}
	again()

	if err := s.ApplyContextSummary(ctxSummaryDigest(), 1, 4); err != nil {
		t.Fatalf("ApplyContextSummary after the gate was released: %v", err)
	}
	if len(s.HistorySnapshot()) != 4 {
		t.Errorf("post-release summary not applied: %v", summaryTexts(s.HistorySnapshot()))
	}
	if s.HistoryGen() <= beforeGen {
		t.Errorf("HistoryGen = %d, want > %d", s.HistoryGen(), beforeGen)
	}
}

// TestApplyContextSummaryConcurrent runs the surgery against live appenders
// and a rival summariser: the swap must be atomic with respect to readers,
// exactly one summariser may win, and the prompt must survive. go test -race
// is what this test exists for.
func TestApplyContextSummaryConcurrent(t *testing.T) {
	const appenders = 4
	const perAppender = 5

	s := New(nil, "", cloneChatMessages(ctxSummaryFixture()), ctxSummaryPrompt, false)
	before := s.HistorySnapshot()
	beforeJSON0 := ctxSummaryMsgJSON(t, before[0])

	var wg sync.WaitGroup
	for a := 0; a < appenders; a++ {
		wg.Add(1)
		go func(a int) {
			defer wg.Done()
			for i := 0; i < perAppender; i++ {
				if err := s.AddUserMessage("concurrent append"); err != nil {
					t.Errorf("AddUserMessage: %v", err)
				}
			}
		}(a)
	}

	var mu sync.Mutex
	applied, refused := 0, 0
	for r := 0; r < 2; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := s.ApplyContextSummary(ctxSummaryDigest(), 1, 3)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				applied++
			} else {
				refused++
			}
		}()
	}
	wg.Wait()

	if applied != 1 {
		t.Fatalf("ApplyContextSummary successes = %d (refused %d), want exactly 1", applied, refused)
	}
	if refused != 1 {
		t.Errorf("ApplyContextSummary refusals = %d, want 1 (the rival must be refused, not silently applied)", refused)
	}

	after := s.HistorySnapshot()
	if got, want := ctxSummaryMsgJSON(t, after[0]), beforeJSON0; got != want {
		t.Errorf("history[0] changed under concurrency:\n got %s\nwant %s", got, want)
	}
	if !IsContextSummary(after[1]) {
		t.Errorf("the winning summary is not at index 1: %q", after[1].Content.String())
	}
	// Appends land at the tail, so the net length is deterministic however the
	// two writers interleave: -2 replaced +1 digest + all appends.
	if got, want := len(after), len(before)-2+1+appenders*perAppender; got != want {
		t.Errorf("history length = %d, want %d", got, want)
	}
	// Every message the surgery reports is a real message, and exactly one
	// summary exists — the storage-layer guard is what keeps it that way.
	summaries := 0
	for _, m := range after {
		if IsContextSummary(m) {
			summaries++
		}
	}
	if summaries != 1 {
		t.Errorf("found %d summaries in history, want exactly 1", summaries)
	}
}

func summaryTexts(msgs []client.ChatMessage) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		txt := m.Content.String()
		if len(txt) > 48 {
			txt = txt[:48] + "…"
		}
		out = append(out, m.Role+":"+txt)
	}
	return out
}
