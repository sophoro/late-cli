package tui

import (
	"fmt"
	"strings"
	"testing"

	"late/internal/config"
	"late/internal/session"
)

// A compaction pass that rewrites history breaks the frozen prompt-cache
// prefix, so the next request is a full re-prefill. Below
// compaction-min-freed-percent of the context window the pass has not bought
// back that re-prefill, and another pass pays it again for the same marginal
// gain — so the status bar says so and the auto-compaction trigger stays
// disarmed on the ROOT state (the state the trigger watches) even though the
// status text lands on the FOCUSED state.
//
// The fixtures' context window is the mock's 100 tokens
// (mockOrchestrator.MaxTokens), so with the default floor of 12 the boundary is
// exactly TokensSaved 12: below it the pass is marginal, at it the pass is
// effective.

// freedTooLittleStatusWant renders the Step 4.1 wording for a marginal pass.
// Kept as an explicit literal copy of the handler's format string so the tests
// pin the user-visible sentence rather than re-deriving it from the code under
// test.
func freedTooLittleStatusWant(saved, window, minFreedPct int) string {
	return fmt.Sprintf("compacted: saved ~%d of %d tokens (below the %d%% floor) — another pass would break the prompt cache again for too little room, so auto-compaction stays off until usage drops; /new or delegate the remainder",
		saved, window, minFreedPct)
}

// normalCompactionStatusWant renders the long-standing default wording, the one
// TestCompactionResultStatuses and TestJevCompactContextEndToEnd pin.
func normalCompactionStatusWant(saved, elided, scored, scanned int) string {
	return fmt.Sprintf("compacted: saved ~%d tokens, %d segments elided (scored %d/%d messages)… (estimate — the next request's usage refreshes the bar)",
		saved, elided, scored, scanned)
}

// focusSubagent points Focused at an agent other than the root, as the real TUI
// does while the user watches a subagent's tab, and returns both ids. The rule
// must still disarm the root while the message lands on the subagent.
func focusSubagent(m Model) (Model, string, string) {
	m.Focused = &typedOrchestrator{mockOrchestrator{}, "researcher-subagent-0"}
	return m, m.Root.ID(), m.Focused.ID()
}

// TestCompactionResultFreedTooLittleEscalatesStatus pins the new status line and
// the root disarm when a completed, history-rewriting pass frees less than the
// floor — while a DIFFERENT agent is focused, which is the asymmetry the
// handler documents (the run always rewrites the root session, the status lands
// on the focused agent, so the disarm has to follow the trigger and not the
// text).
func TestCompactionResultFreedTooLittleEscalatesStatus(t *testing.T) {
	m := NewModel(&mockOrchestrator{}, nil, &config.Config{})
	m.SetSize(80, 24)
	m, rootID, focusedID := focusSubagent(m)
	if rootID == focusedID {
		t.Fatal("fixture must focus an agent distinct from the root")
	}
	if m.GetAgentState(rootID).AutocompactDisarmed {
		t.Fatal("precondition: the root must start armed")
	}
	m.CompactionRunning = true

	// 5 of 100 tokens is 5%, under the default 12% floor.
	updated, cmd := m.Update(compactionResultMsg{report: session.CompactionReport{
		TokensSaved: 5, SegmentsElided: 1, MessagesScored: 4, MessagesScanned: 4,
	}})
	next := updated.(Model)

	// The pass DID rewrite history, so the context bar must still refresh: the
	// new case may not swallow that command.
	if cmd == nil {
		t.Fatal("a marginal but mutating run must still return the token-refresh command")
	}

	want := freedTooLittleStatusWant(5, 100, config.DefaultCompactionMinFreedPercent)
	got := next.GetAgentState(focusedID).StatusText
	if got != want {
		t.Fatalf("focused StatusText = %q, want %q", got, want)
	}
	if strings.Contains(got, "\n") {
		t.Fatalf("the status must stay on one line, got %q", got)
	}
	// The sentence has to be actionable on its own terms.
	for _, needle := range []string{"prompt cache", "auto-compaction stays off", "/new", "delegate"} {
		if !strings.Contains(got, needle) {
			t.Fatalf("status must mention %q, got %q", needle, got)
		}
	}

	// D8: the disarm lands on the watched root, not on the agent showing the
	// message.
	if !next.GetAgentState(rootID).AutocompactDisarmed {
		t.Fatal("a marginal run must leave the ROOT state disarmed")
	}
	if next.GetAgentState(focusedID).AutocompactDisarmed {
		t.Fatal("the focused agent's trigger flag must not be what the rule writes")
	}
}

// TestCompactionResultFreedEnoughKeepsNormalStatus pins that clearing the floor
// (including exactly at it) leaves today's wording and today's re-arm semantics
// alone: the trigger may fire again, because another pass is worth paying for.
func TestCompactionResultFreedEnoughKeepsNormalStatus(t *testing.T) {
	for _, saved := range []int{12, 13, 50, 100} {
		t.Run(fmt.Sprintf("saved-%d", saved), func(t *testing.T) {
			m := NewModel(&mockOrchestrator{}, nil, &config.Config{})
			m.SetSize(80, 24)
			m, rootID, focusedID := focusSubagent(m)
			m.CompactionRunning = true

			updated, cmd := m.Update(compactionResultMsg{report: session.CompactionReport{
				TokensSaved: saved, SegmentsElided: 2, MessagesScored: 3, MessagesScanned: 3,
			}})
			next := updated.(Model)

			want := normalCompactionStatusWant(saved, 2, 3, 3)
			if got := next.GetAgentState(focusedID).StatusText; got != want {
				t.Fatalf("StatusText = %q, want the unchanged default %q", got, want)
			}
			if next.GetAgentState(rootID).AutocompactDisarmed {
				t.Fatal("an effective pass must not disarm the trigger beyond its own crossing")
			}
			if cmd == nil {
				t.Fatal("the token-refresh command must still be returned")
			}
		})
	}
}

// TestCompactionResultFreedTooLittleLeavesExistingCasesAlone pins the four runs
// the rule must NOT judge: a report-only shadow pass and a guard decline rewrote
// nothing (so they broke no cache), an unknown window gives no fraction to
// compute (D6 — the rule is inert rather than escalating blind), and a failed
// run proved nothing about how loose the context is.
func TestCompactionResultFreedTooLittleLeavesExistingCasesAlone(t *testing.T) {
	cases := []struct {
		name string
		// mutate rewires the model before the result is delivered.
		mutate func(m *Model)
		msg    compactionResultMsg
		want   string
	}{
		{
			// 5 tokens would be marginal if a shadow report were judged — it
			// is not: nothing was rewritten, so nothing broke the cache.
			name: "shadow report below the floor",
			msg: compactionResultMsg{report: session.CompactionReport{
				ShadowOnly: true, TokensSaved: 5, SegmentsElided: 7,
				MessagesScanned: 8, MessagesScored: 8,
			}},
			want: "shadow report: would save ~5 tokens, 7 segments elided (scored 8/8 messages; enable compaction-mode to apply)",
		},
		{
			name: "cache guard decline below the floor",
			msg: compactionResultMsg{report: session.CompactionReport{
				DeclinedByCacheEconomics: true, TokensSaved: 5,
			}},
			want: "compaction skipped (cache break-even guard)",
		},
		{
			// D6: ContextSize -1 / unlimited. No declared window, no
			// fraction, so the trigger stays dark rather than escalate blind.
			name: "unknown context window",
			mutate: func(m *Model) {
				m.Root = &unknownCtxOrchestrator{mockOrchestrator{}}
			},
			msg: compactionResultMsg{report: session.CompactionReport{
				TokensSaved: 1, SegmentsElided: 1, MessagesScored: 2, MessagesScanned: 2,
			}},
			want: normalCompactionStatusWant(1, 1, 2, 2),
		},
		{
			name: "no context window at all",
			mutate: func(m *Model) {
				m.Root = nil
			},
			msg: compactionResultMsg{report: session.CompactionReport{
				TokensSaved: 1, SegmentsElided: 1, MessagesScored: 2, MessagesScanned: 2,
			}},
			want: normalCompactionStatusWant(1, 1, 2, 2),
		},
		{
			name: "failed run",
			msg: compactionResultMsg{
				report: session.CompactionReport{TokensSaved: 5, MessagesScanned: 12, MessagesScored: 3},
				err:    fmt.Errorf("scorer down"),
			},
			want: "compaction failed after scoring 3/12 messages: scorer down",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := NewModel(&mockOrchestrator{}, nil, &config.Config{})
			m.SetSize(80, 24)
			m, rootID, focusedID := focusSubagent(m)
			if tc.mutate != nil {
				tc.mutate(&m)
			}
			m.CompactionRunning = true

			updated, _ := m.Update(tc.msg)
			next := updated.(Model)
			if got := next.GetAgentState(focusedID).StatusText; got != tc.want {
				t.Fatalf("StatusText = %q, want %q", got, tc.want)
			}
			// The existing cases keep today's re-arm semantics: this rule is
			// the only new writer of the flag.
			if next.GetAgentState(rootID).AutocompactDisarmed {
				t.Fatal("an unjudged run must leave the root trigger armed")
			}
		})
	}
}

// TestCompactionResultFreedFloorReadsAppConfig pins the floor's source: it is
// resolved from Model.AppConfig on every result (no second plumbing path), so
// `compaction-min-freed-percent: 1` restores the pre-rule "any savings earns a
// retry" reading, and an out-of-range value falls back to the default through
// the resolver rather than being trusted raw.
func TestCompactionResultFreedFloorReadsAppConfig(t *testing.T) {
	cases := []struct {
		name      string
		cfg       *config.Config
		saved     int
		wantTooLo bool
	}{
		{
			// 5 of 100 is 5%: under the default 12%, over the configured 1%.
			name:      "floor 1 restores the normal message",
			cfg:       &config.Config{CompactionMinFreedPercent: 1},
			saved:     5,
			wantTooLo: false,
		},
		{
			name:      "default floor flags the same run",
			cfg:       &config.Config{},
			saved:     5,
			wantTooLo: true,
		},
		{
			// 51 is out of the 1..50 range: the resolver falls back to 12, so
			// the raw value must not be read as "51% floor".
			name:      "out-of-range floor falls back to the default",
			cfg:       &config.Config{CompactionMinFreedPercent: 51},
			saved:     13,
			wantTooLo: false,
		},
		{
			name:      "raised floor flags a 20 percent pass",
			cfg:       &config.Config{CompactionMinFreedPercent: 25},
			saved:     20,
			wantTooLo: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := NewModel(&mockOrchestrator{}, nil, tc.cfg)
			m.SetSize(80, 24)
			m, rootID, focusedID := focusSubagent(m)
			m.CompactionRunning = true

			updated, _ := m.Update(compactionResultMsg{report: session.CompactionReport{
				TokensSaved: tc.saved, SegmentsElided: 1, MessagesScored: 2, MessagesScanned: 2,
			}})
			next := updated.(Model)
			got := next.GetAgentState(focusedID).StatusText

			floor, _ := config.ResolveCompactionMinFreedPercent(tc.cfg)
			if tc.wantTooLo {
				if want := freedTooLittleStatusWant(tc.saved, 100, floor); got != want {
					t.Fatalf("StatusText = %q, want the marginal wording %q", got, want)
				}
				if !next.GetAgentState(rootID).AutocompactDisarmed {
					t.Fatal("the marginal run must leave the root disarmed")
				}
				return
			}
			if want := normalCompactionStatusWant(tc.saved, 1, 2, 2); got != want {
				t.Fatalf("StatusText = %q, want the normal wording %q", got, want)
			}
			if next.GetAgentState(rootID).AutocompactDisarmed {
				t.Fatal("a pass clearing the configured floor must not disarm the root")
			}
		})
	}
}

// TestCompactionResultFreedTooLittleStopsTheAutoTrigger closes the loop the
// disarm exists for, on a MANUAL run: the trigger never fired, so nothing had
// disarmed it, and it is the marginal RESULT that must do so — otherwise the
// next usage update spends another full re-prefill on a context that just proved
// it has nothing loose. Re-arm semantics stay exactly as documented: usage that
// really does fall re-arms the trigger.
func TestCompactionResultFreedTooLittleStopsTheAutoTrigger(t *testing.T) {
	m := NewModel(&mockOrchestrator{}, nil, &config.Config{JevAutocompact: true})
	m.SetSize(80, 24)
	m.Compactor = okRunner(session.CompactionReport{TokensSaved: 5, SegmentsElided: 1})

	rootState := m.GetAgentState(m.Root.ID())
	rootState.CumulativeTokenCount = 95 // above the 90% re-arm level, below the 99% trigger
	if cmd := m.maybeJevAutoCompact(rootState); cmd != nil {
		t.Fatal("precondition: 95% must not cross the 99% trigger")
	}
	if rootState.AutocompactDisarmed {
		t.Fatal("precondition: the trigger must start armed")
	}

	// The manual /jev-compact-context result, epoch 0, freeing 5 of 100 tokens.
	updated, cmd := m.Update(compactionResultMsg{report: session.CompactionReport{
		TokensSaved: 5, SegmentsElided: 1, MessagesScored: 2, MessagesScanned: 2,
	}})
	next := updated.(Model)
	rootState = next.GetAgentState(next.Root.ID())
	if !strings.Contains(rootState.StatusText, "below the 12% floor") {
		t.Fatalf("status = %q, want the marginal wording", rootState.StatusText)
	}
	if !rootState.AutocompactDisarmed {
		t.Fatal("a marginal manual pass must disarm the trigger the auto path would otherwise reuse")
	}
	if cmd == nil {
		t.Fatal("the context bar must still refresh — history was rewritten")
	}

	// Usage unchanged: the trigger holds rather than firing another doomed pass.
	if cmd := next.maybeJevAutoCompact(rootState); cmd != nil {
		t.Fatal("the trigger must not fire again while usage stays above the re-arm level")
	}
	// Usage genuinely falls: the documented escape hatch re-arms it.
	rootState.CumulativeTokenCount = 50
	if cmd := next.maybeJevAutoCompact(rootState); cmd != nil {
		t.Fatal("below the re-arm level the trigger must not fire, only re-arm")
	}
	if rootState.AutocompactDisarmed {
		t.Fatal("usage below the re-arm level must re-arm the trigger")
	}
}
