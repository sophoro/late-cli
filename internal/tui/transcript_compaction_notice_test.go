package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"late/internal/client"
	"late/internal/common"
	"late/internal/session"
)

// The durable half of "every compaction shows up in the transcript": the eviction
// marker a lossy pass ALREADY wrote into history must be drawn as a compaction
// line, not as a prompt card. The marker is a synthetic user message, so the
// default renderer would otherwise wrap it in a human prompt bubble — claiming the
// user said something they did not — and the fix must not rewrite the marker's
// bytes, which are the durable record of what was lost and of the `expand id=`
// that returns it.
func TestEvictionMarkerRendersAsCompactionNotice(t *testing.T) {
	marker := session.EvictionMarkerPrefix + " 4 earlier messages archived (~1830 tokens); use expand tool with id=a1b2c3 if details needed]"
	m, _ := newViewportBenchmarkModel([]client.ChatMessage{
		{Role: "user", Content: client.TextContent(marker)},
	})
	m.SetSize(120, 40)
	content := testTranscriptContent(m)
	plain := ansi.Strip(content)

	if !strings.Contains(plain, compactionGlyphPass) {
		t.Errorf("the eviction marker must carry the compaction glyph, got:\n%s", plain)
	}
	// The counts, the tokens and the expand id are the whole point of the line.
	for _, want := range []string{"4 earlier messages archived", "1830", "id=a1b2c3"} {
		if !strings.Contains(plain, want) {
			t.Errorf("the marker must survive verbatim; %q is missing from:\n%s", want, plain)
		}
	}
	// Not a prompt card: the user card is the only thing in the transcript that
	// draws that left rail, and none of this text is a prompt.
	if strings.Contains(content, "│") {
		t.Errorf("the eviction marker must not be drawn as a prompt card:\n%s", plain)
	}
	// And in the compaction colour rather than the default message chrome.
	if !strings.Contains(content, noticeStyleSGR()) {
		t.Error("the eviction marker must be drawn in compactionNoticeStyle")
	}
}

// noticeStyleSGR is the escape sequence compactionNoticeStyle opens a run with.
// Comparing the SEQUENCE rather than a hex literal keeps the assertion about the
// style, so a palette change moves the code and the test together.
func noticeStyleSGR() string {
	out := compactionNoticeStyle.Render("x")
	out = strings.TrimSuffix(out, "\x1b[0m")
	out = strings.TrimSuffix(out, "\x1b[m")
	return strings.TrimSuffix(out, "x")
}

// A notice is a fact about one INSTANT and the transcript is a timeline.
// Appending is the wrong shape: notices outlive the moment they report, so an
// appended line would sit under every message typed afterwards and read as "the
// last thing that happened", forever.
func TestCompactionNoticesInterleaveByTimestamp(t *testing.T) {
	first := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	mark := func(offset time.Duration) string { return first.Add(offset).Format(time.RFC3339) }

	m, s := newViewportBenchmarkModel([]client.ChatMessage{
		{Role: "assistant", Content: client.TextContent("MESSAGE_BEFORE"), Timestamp: mark(0)},
		{Role: "assistant", Content: client.TextContent("MESSAGE_AFTER"), Timestamp: mark(2 * time.Hour)},
	})
	m.SetSize(140, 40)

	appendCompactionNotice(s, common.CompactionNotice{
		Kind: common.CompactionNoticeElide, SegmentsElided: 3,
		TokensSaved: 900, TokensBefore: 9000, TokensAfter: 8100, ContextWindow: 20000,
	}, mark(time.Hour))
	content := ansi.Strip(testTranscriptContent(m))

	before, notice, after := strings.Index(content, "MESSAGE_BEFORE"), strings.Index(content, "lossless elision"), strings.Index(content, "MESSAGE_AFTER")
	if before < 0 || notice < 0 || after < 0 {
		t.Fatalf("a notice or a history message is missing from:\n%s", content)
	}
	if !(before < notice && notice < after) {
		t.Errorf("a notice older than MESSAGE_AFTER must sit between the messages (before=%d notice=%d after=%d)", before, notice, after)
	}

	// And one that happened after everything still lands below the last message.
	appendCompactionNotice(s, common.CompactionNotice{Kind: common.CompactionNoticeDeclined}, mark(3*time.Hour))
	content = ansi.Strip(testTranscriptContent(m))
	if strings.LastIndex(content, "compaction declined") < strings.Index(content, "MESSAGE_AFTER") {
		t.Errorf("a notice newer than every message must sit below them:\n%s", content)
	}
}

// Six is the whole store on purpose: an older notice's numbers have been made
// stale by the turns since, and a running log of passes is what the footer chip
// and the shadow log are for.
func TestCompactionNoticesKeepTheLastSix(t *testing.T) {
	m, s := newViewportBenchmarkModel([]client.ChatMessage{
		{Role: "assistant", Content: client.TextContent("hello")},
	})
	m.SetSize(100, 40)
	for i := 1; i <= 7; i++ {
		appendCompactionNotice(s, common.CompactionNotice{
			Kind: common.CompactionNoticeElide, SegmentsElided: i, TokensSaved: 10, ContextWindow: 100,
		}, time.Now().Format(time.RFC3339))
	}
	if len(s.CompactionNotices) != maxCompactionNotices {
		t.Fatalf("stored %d notices, want the cap of %d", len(s.CompactionNotices), maxCompactionNotices)
	}
	if got := s.CompactionNotices[0].SegmentsElided; got != 2 {
		t.Errorf("the OLDEST notice must be the one dropped, got segments=%d", got)
	}
	content := ansi.Strip(testTranscriptContent(m))
	if strings.Contains(content, "1 segments") {
		t.Errorf("the dropped notice still renders:\n%s", content)
	}
	if !strings.Contains(content, "7 segments") {
		t.Errorf("the newest notice must still render:\n%s", content)
	}
}

// No declared window means no fraction: a percentage of an unknown denominator is
// an invented number, and "(0 → 0 · 0.0% of 0 window)" is noise. The same
// dark-trigger discipline the floor rule itself uses.
func TestCompactionNoticeOmitsWindowClause(t *testing.T) {
	m, _ := newViewportBenchmarkModel(nil)
	line := m.compactionNoticeText(common.CompactionNotice{
		Kind: common.CompactionNoticeElide, SegmentsElided: 4, TokensSaved: 900,
	})
	if !strings.Contains(line, "4 segments") || !strings.Contains(line, "−900 tokens") {
		t.Errorf("the mechanism and the saving must still be stated, got %q", line)
	}
	for _, forbidden := range []string{"%", "window"} {
		if strings.Contains(line, forbidden) {
			t.Errorf("no window clause when ContextWindow == 0; %q leaked into %q", forbidden, line)
		}
	}
	withWindow := m.compactionNoticeText(common.CompactionNotice{
		Kind: common.CompactionNoticeElide, SegmentsElided: 4,
		TokensSaved: 2400, TokensBefore: 20000, TokensAfter: 17600, ContextWindow: 20000,
	})
	if !strings.Contains(withWindow, "window") || !strings.Contains(withWindow, "12.0%") {
		t.Errorf("a known window must produce the fraction clause, got %q", withWindow)
	}
}

// Every mechanism reads differently because they cost differently: an elision is
// expandable in place, an eviction removed whole turns, and the last three are
// decisions NOT to touch history at all. Flattening them into "compacted" would
// hide the difference between recoverable and gone.
func TestCompactionNoticeWordingPerKind(t *testing.T) {
	m, _ := newViewportBenchmarkModel(nil)
	cases := []struct {
		kind   string
		notice common.CompactionNotice
		want   []string
		never  []string
	}{
		{kind: "elide", notice: common.CompactionNotice{
			Kind: common.CompactionNoticeElide, SegmentsElided: 6, EvictedTurns: 2, ArchiveID: "zz9",
			TokensSaved: 2400, TokensBefore: 20000, TokensAfter: 17600, ContextWindow: 20000,
		}, want: []string{compactionGlyphPass, "lossless elision", "6 segments", "2 turns archived", "expand id=zz9", "−2k tokens", "12.0% of 20k window"},
			never: []string{compactionGlyphStop}},
		{kind: "evict", notice: common.CompactionNotice{
			Kind: common.CompactionNoticeEvict, Emergency: true, EvictedTurns: 3, ArchiveID: "e1",
			TokensSaved: 3000, ContextWindow: 10000,
		}, want: []string{compactionGlyphPass, "emergency eviction", "3 turns archived", "expand id=e1"},
			never: []string{compactionGlyphStop}},
		{kind: "truncate", notice: common.CompactionNotice{
			Kind: common.CompactionNoticeTruncate, ArchiveID: "t7", TokensSaved: 800, ContextWindow: 8000,
		}, want: []string{compactionGlyphPass, "oversized tool results archived", "expand id=t7"}},
		{kind: "shadow", notice: common.CompactionNotice{Kind: common.CompactionNoticeShadow, TokensSaved: 1_200_000},
			want:  []string{"report-only", "would save ~1.2m tokens", "nothing rewritten", "compaction-mode: shadow"},
			never: []string{"context compacted"}},
		{kind: "declined", notice: common.CompactionNotice{Kind: common.CompactionNoticeDeclined},
			want: []string{"compaction declined", "cache break-even guard", "nothing rewritten"}},
		{kind: "failed", notice: common.CompactionNotice{Kind: common.CompactionNoticeFailed},
			want: []string{"compaction failed"}},
		{kind: "escalated", notice: common.CompactionNotice{
			Kind: common.CompactionNoticeEscalated, TokensSaved: 100, ContextWindow: 10000, MinFreedPercent: 12,
		}, want: []string{compactionGlyphStop, "compaction stopped", "freed 100 of 10k", "<12% floor", "request not retried"},
			never: []string{compactionGlyphPass, "handed off"}},
		// The root's own escalated line: AgentID is POPULATED (the root has an
		// orchestrator id, common.MainAgentID) and HandedOff is false, because the
		// root has nothing to hand off to — it stops. Keying the ending on AgentID
		// instead of HandedOff is precisely the bug this pins.
		{kind: "escalated root with an id", notice: common.CompactionNotice{
			Kind: common.CompactionNoticeEscalated, AgentID: common.MainAgentID,
			TokensSaved: 220, ContextWindow: 32000, MinFreedPercent: 15,
		}, want: []string{compactionGlyphStop, "request not retried", "freed 220 of 32k", "<15% floor"},
			never: []string{compactionGlyphPass, "handed off"}},
		{kind: "escalated subagent handed off", notice: common.CompactionNotice{
			Kind: common.CompactionNoticeEscalated, AgentID: "explore-subagent-1", HandedOff: true,
			TokensSaved: 220, ContextWindow: 32000, MinFreedPercent: 15,
		}, want: []string{compactionGlyphStop, "remainder handed off to the orchestrator", "freed 220 of 32k", "<15% floor"},
			never: []string{compactionGlyphPass, "not retried"}},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			line := m.compactionNoticeText(tc.notice)
			for _, want := range tc.want {
				if !strings.Contains(line, want) {
					t.Errorf("%s notice must contain %q, got %q", tc.kind, want, line)
				}
			}
			for _, never := range tc.never {
				if strings.Contains(line, never) {
					t.Errorf("%s notice must not contain %q, got %q", tc.kind, never, line)
				}
			}
			if strings.Contains(line, "\n") {
				t.Errorf("a notice is one line, got %q", line)
			}
		})
	}
}

// Uniform rows and no leaked SGR state: the notice reaches the screen through the
// same row normalizer as everything else, and one row with an unstyled space is a
// white gutter in VTE.
func TestCompactionNoticeRowsAreUniformAndLeakFree(t *testing.T) {
	const width = 90
	mark := time.Now().Format(time.RFC3339)
	m := NewModel(&mockOrchestrator{history: []client.ChatMessage{
		{Role: "user", Content: client.TextContent("fill the window with a long enough prompt to force wrapping in the transcript"), Timestamp: mark},
	}}, nil, nil)
	m.Width = width
	m.Height = 30
	m.Viewport.SetWidth(width)
	m.Viewport.SetHeight(25)
	m.updateViewport()
	root := m.GetAgentState(m.Root.ID())
	for _, n := range []common.CompactionNotice{
		{Kind: common.CompactionNoticeElide, SegmentsElided: 12, TokensSaved: 4200, TokensBefore: 31000, TokensAfter: 26800, ContextWindow: 32000},
		{Kind: common.CompactionNoticeEscalated, TokensSaved: 220, ContextWindow: 32000, MinFreedPercent: 15},
		{Kind: common.CompactionNoticeShadow, TokensSaved: 900},
	} {
		appendCompactionNotice(root, n, mark)
	}
	renderTestTranscript(&m)

	rows := m.GetAgentState(m.Focused.ID()).Transcript.rows
	if len(rows) == 0 {
		t.Fatal("no transcript rows")
	}
	for i, row := range rows {
		if got := ansi.StringWidth(row); got != width {
			t.Fatalf("row %d is %d cells wide, want %d: %q", i, got, width, ansi.Strip(row))
		}
	}
	validateNoVTELeaks(t, "Compaction Notices", m.View().Content)
}

// Notices are per-agent: the pass happened inside one conversation, and a
// subagent's compaction has no business appearing in the root's transcript.
func TestCompactionNoticeMsgRoutesToItsAgent(t *testing.T) {
	root := &focusTestOrchestrator{id: "root"}
	child := &focusTestOrchestrator{id: "sub-1", parent: root}
	root.children = []common.Orchestrator{child}
	m := NewModel(root, nil, nil)
	m.SetSize(100, 40)
	m.GetAgentState("root")
	m.GetAgentState("sub-1")

	at := time.Now().Format(time.RFC3339)
	updated, _ := m.Update(CompactionNoticeMsg{Notice: common.CompactionNotice{
		AgentID: "sub-1", Kind: common.CompactionNoticeElide, SegmentsElided: 1,
	}, At: at})
	mm := updated.(Model)
	if got := len(mm.AgentStates["sub-1"].CompactionNotices); got != 1 {
		t.Errorf("subagent got %d notices, want 1", got)
	}
	if got := len(mm.AgentStates["root"].CompactionNotices); got != 0 {
		t.Errorf("the root absorbed a subagent's notice (%d), want 0", got)
	}

	// Empty AgentID: the pass was not somebody's subagent's run, so it is the
	// root's — which is also exactly what the TUI's own producer sends.
	updated, _ = mm.Update(CompactionNoticeMsg{Notice: common.CompactionNotice{
		Kind: common.CompactionNoticeElide, SegmentsElided: 2,
	}, At: at})
	mm = updated.(Model)
	if got := len(mm.AgentStates["root"].CompactionNotices); got != 1 {
		t.Errorf("empty AgentID must land on the root, got %d", got)
	}

	// An agent that is gone stays gone: the notice is dropped rather than
	// resurrecting a state-map entry for an orchestrator no longer in the tree.
	before := len(mm.AgentStates)
	updated, _ = mm.Update(CompactionNoticeMsg{Notice: common.CompactionNotice{
		AgentID: "ghost", Kind: common.CompactionNoticeElide,
	}, At: at})
	mm = updated.(Model)
	if len(mm.AgentStates) != before {
		t.Errorf("a notice for a finished agent created a state entry: %d → %d", before, len(mm.AgentStates))
	}
	if s, ok := mm.AgentStates["ghost"]; ok && len(s.CompactionNotices) > 0 {
		t.Error("a notice for a finished agent was stored")
	}

	// And an ESCALATED subagent notice still routes by AgentID. The handoff is the
	// subagent's, so its line is the subagent's; the root must not absorb it even
	// though the root's own escalated line says something different (the routing
	// key is AgentID, the ending is HandedOff — the two are independent).
	updated, _ = mm.Update(CompactionNoticeMsg{Notice: common.CompactionNotice{
		AgentID: "sub-1", Kind: common.CompactionNoticeEscalated, HandedOff: true,
		TokensSaved: 100, ContextWindow: 10000, MinFreedPercent: 12,
	}, At: at})
	mm = updated.(Model)
	subNotices := mm.AgentStates["sub-1"].CompactionNotices
	if got := len(subNotices); got != 2 {
		t.Fatalf("subagent escalated notice routed %d notices there, want 2 (the elide plus this one)", got)
	}
	if got := len(mm.AgentStates["root"].CompactionNotices); got != 1 {
		t.Errorf("the root absorbed a subagent's escalated notice (%d notices, want its own 1)", got)
	}
	// The line the subagent's transcript draws is the handoff wording, and the
	// root's is still the not-retried wording: one field per question.
	if line := m.compactionNoticeText(subNotices[1].CompactionNotice); !strings.Contains(line, "handed off") {
		t.Errorf("the subagent's escalated line lost its handoff: %q", line)
	}
}

// A notice with no instant is honest about it and goes to the bottom; inventing a
// time would file a real event at a fake moment. A notice older than every entry
// goes above them, which is where it happened.
func TestInsertNoticesInOrderWithoutTimestamps(t *testing.T) {
	entries := []transcriptEntry{
		{index: 0, role: "assistant", content: "ONE", timestamp: "2026-01-02T10:00:00Z"},
		{index: 1, role: "assistant", content: "TWO"},
	}
	got := insertNoticesInOrder(entries, []compactionNoticeView{
		{text: "UNDATED"},
		{text: "OLDER", at: time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)},
	})
	if len(got) != 4 {
		t.Fatalf("got %d entries, want 4", len(got))
	}
	if got[0].content != "OLDER" {
		t.Errorf("a notice older than every entry must sit above them, got %q first", got[0].content)
	}
	if got[3].content != "UNDATED" {
		t.Errorf("an undated notice must go last, got %q", got[3].content)
	}
	for _, e := range got {
		if e.role == "compaction" && e.index != -1 {
			t.Errorf("a notice entry must not claim a history index: %+v", e)
		}
	}
}

// The formatter is the footer's own, so the transcript line and the context bar
// cannot disagree about what the same number means.
func TestCompactionNoticeCountsUseTheFooterFormatter(t *testing.T) {
	m, _ := newViewportBenchmarkModel(nil)
	line := m.compactionNoticeText(common.CompactionNotice{
		Kind: common.CompactionNoticeEvict, Emergency: true, EvictedTurns: 4, ArchiveID: "ab12",
		TokensSaved: 1_500_000, TokensBefore: 2_000_000, TokensAfter: 500_000, ContextWindow: 2_000_000,
	})
	for _, want := range []string{"1.5m tokens", "75.0% of 2.0m window", "2.0m → 500k"} {
		if !strings.Contains(line, want) {
			t.Errorf("%q missing from %q", want, line)
		}
	}
}

// Provenance: the token total says HOW MUCH came back, not what it was. An elide
// pass that cleared prior reasoning and one that relocated write arguments are
// different events — the first is text the reader might want back, the second is
// text that is provably still in the store — so both are named, and only when the
// producer actually reports them.
func TestCompactionNoticeElideLineCarriesProvenance(t *testing.T) {
	m, _ := newViewportBenchmarkModel(nil)
	line := m.compactionNoticeText(common.CompactionNotice{
		Kind: common.CompactionNoticeElide, SegmentsElided: 6, EvictedTurns: 2, ArchiveID: "zz9",
		TokensSaved: 2400, TokensBefore: 20000, TokensAfter: 17600, ContextWindow: 20000,
		ReasoningStripped: 3, ReasoningBytes: 2048,
		WriteArgsElided: 4, WriteArgsBytes: 12_345,
	})
	want := "⤓ context compacted · lossless elision · 6 segments → store (expand to restore)" +
		" + 2 turns archived (expand id=zz9)" +
		" · 2k tok reasoning stripped (3 turns)" +
		" · 4 write args archived (12.1 KB)" +
		" · −2k tokens (20k → 17k · 12.0% of 20k window)"
	if line != want {
		t.Errorf("elide provenance line mismatch\n got: %q\nwant: %q", line, want)
	}
}

// And the same line with nothing to report must be BYTE-IDENTICAL to the line
// this format always produced: the provenance clauses are conditional, so an
// older producer (or a pass that stripped nothing) cannot sprout a
// "0 tok reasoning stripped" tail. The expected string is the elide case of
// TestCompactionNoticeWordingPerKind, spelled out in full.
func TestCompactionNoticeElideLineUnchangedWithoutProvenance(t *testing.T) {
	m, _ := newViewportBenchmarkModel(nil)
	line := m.compactionNoticeText(common.CompactionNotice{
		Kind: common.CompactionNoticeElide, SegmentsElided: 6, EvictedTurns: 2, ArchiveID: "zz9",
		TokensSaved: 2400, TokensBefore: 20000, TokensAfter: 17600, ContextWindow: 20000,
	})
	want := "⤓ context compacted · lossless elision · 6 segments → store (expand to restore)" +
		" + 2 turns archived (expand id=zz9)" +
		" · −2k tokens (20k → 17k · 12.0% of 20k window)"
	if line != want {
		t.Errorf("zero provenance must not change the line\n got: %q\nwant: %q", line, want)
	}
}

// A known window and no totals is a real combination — the guard path narrows the
// session report to a handful of fields, so TokensSaved and ContextWindow survive
// and the before/after sums do not — and it must NOT print `0 → 0`. That reads as
// a history that was empty and stayed empty, which contradicts the 27k the very
// same line just reported freeing. The share of the window is still fully
// supported by TokensSaved/ContextWindow, so the parenthetical keeps exactly that
// much and nothing more.
func TestCompactionNoticeNeverPrintsZeroTotals(t *testing.T) {
	m, _ := newViewportBenchmarkModel(nil)
	line := m.compactionNoticeText(common.CompactionNotice{
		Kind: common.CompactionNoticeElide, SegmentsElided: 4,
		TokensSaved: 27000, ContextWindow: 131072,
		// TokensBefore / TokensAfter deliberately left zero: no totals.
	})
	for _, want := range []string{"−27k tokens", "20.6%", "131k window"} {
		if !strings.Contains(line, want) {
			t.Errorf("the saving and its share of the window must still be stated; %q missing from %q", want, line)
		}
	}
	for _, forbidden := range []string{"0 → 0", "→ 0", " 0 tokens"} {
		if strings.Contains(line, forbidden) {
			t.Errorf("a producer with no totals must not invent zero totals; %q leaked into %q", forbidden, line)
		}
	}
}

// `0 segments → store (expand to restore)` makes two claims, and a producer that
// reported no segment walk falsifies both: nothing was relocated, so there is
// nothing for "expand to restore" to give back. The elide line now names whichever
// lever actually reported work and reserves `nothing relocated` for the pass that
// relocated nothing at all.
func TestCompactionNoticeElideLineDropsEmptyElisionClause(t *testing.T) {
	m, _ := newViewportBenchmarkModel(nil)
	cases := []struct {
		kind   string
		notice common.CompactionNotice
		want   []string
		never  []string
	}{
		{kind: "no segments and no other lever", notice: common.CompactionNotice{
			Kind: common.CompactionNoticeElide, SegmentsElided: 0, TokensSaved: 300, ContextWindow: 131072,
		}, want: []string{"nothing relocated"},
			// The restore promise is the part that matters: it is a claim about
			// relocated material, and with zero segments it is false.
			never: []string{"segments → store", "expand to restore"}},
		{kind: "no segments, write-arg archival did the work", notice: common.CompactionNotice{
			Kind: common.CompactionNoticeElide, SegmentsElided: 0,
			WriteArgsElided: 4, WriteArgsBytes: 900,
			TokensSaved: 27000, TokensBefore: 118000, TokensAfter: 91000, ContextWindow: 131072,
		}, want: []string{"4 write args archived", "−27k tokens (118k → 91k · 20.6% of 131k window)"},
			// The shape of the reported bug: the 27k came from write-arg archival,
			// not from a segment walk. That clause names it, so the line says
			// nothing about segments — no `0 segments`, and no restore promise for
			// material the walk never touched.
			never: []string{"0 segments", "expand to restore", "nothing relocated"}},
		{kind: "a real segment walk still says so", notice: common.CompactionNotice{
			Kind: common.CompactionNoticeElide, SegmentsElided: 6,
			TokensSaved: 2400, TokensBefore: 20000, TokensAfter: 17600, ContextWindow: 20000,
		}, want: []string{"6 segments → store (expand to restore)"}},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			line := m.compactionNoticeText(tc.notice)
			for _, want := range tc.want {
				if !strings.Contains(line, want) {
					t.Errorf("%s notice must contain %q, got %q", tc.kind, want, line)
				}
			}
			for _, never := range tc.never {
				if strings.Contains(line, never) {
					t.Errorf("%s notice must not contain %q, got %q", tc.kind, never, line)
				}
			}
		})
	}
}

// And the lossy mechanism keeps its own wording: an emergency pass that archived
// whole turns is not a "lossless elision", and it must not borrow the elide
// line's restore promise. Its handle is the `expand id=` on the archived clause,
// which is why the eviction line renders that and nothing about segments.
func TestCompactionNoticeEvictLineIsNotLosslessElision(t *testing.T) {
	m, _ := newViewportBenchmarkModel(nil)
	line := m.compactionNoticeText(common.CompactionNotice{
		Kind: common.CompactionNoticeEvict, EvictedTurns: 3, ArchiveID: "a1",
		TokensSaved: 27000, TokensBefore: 118000, TokensAfter: 91000, ContextWindow: 131072,
	})
	if !strings.Contains(line, "3 turns archived (expand id=a1)") {
		t.Errorf("an eviction must name what it archived and where it went, got %q", line)
	}
	for _, forbidden := range []string{"lossless elision", "segments → store", "nothing relocated"} {
		if strings.Contains(line, forbidden) {
			t.Errorf("an emergency eviction must not claim %q, got %q", forbidden, line)
		}
	}
}
