package tui

import (
	"strings"
	"testing"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"late/internal/common"
	"late/internal/config"
	"late/internal/session"
)

func newCompactionBarModel(t *testing.T) Model {
	t.Helper()
	m := newStatusBarModel(t, &mockOrchestrator{})
	m.ShowCWD = false
	m.GitBranch = ""
	m.ShowInfoBar = true
	m.Width = 140
	m.Compactor = okRunner(session.CompactionReport{})
	m.CompactionHandoffPercent = config.DefaultCompactionHandoffPercent
	return m
}

func plainCompactionBar(m Model) string {
	return ansi.Strip(m.compactionBarView())
}

func TestCompactionBarStatusAndInfoBarsStayClean(t *testing.T) {
	m := newCompactionBarModel(t)
	m.Width = 175
	m.CompactionRunning = true
	m.JevAutocompact = true
	m.JevAutocompactPercent = 95
	m.Compaction = CompactionFacts{
		Mode:            config.CompactionModeEnabled,
		Backend:         "stale",
		TokensSaved:     4200,
		SegmentsElided:  12,
		StoreSize:       8,
		Runs:            3,
		FrozenPrefix:    10,
		Handoffs:        2,
		Threshold:       0.35,
		Decisions:       50,
		ElidedDecisions: 10,
	}

	line1 := ansi.Strip(m.statusBarView())
	line2 := ansi.Strip(m.infoBarView())
	for _, unwanted := range []string{"jev", "compacting", "shadow·", "handoff"} {
		if strings.Contains(line1, unwanted) {
			t.Errorf("line 1 statusBarView leaked %q: %q", unwanted, line1)
		}
		if strings.Contains(line2, unwanted) {
			t.Errorf("line 2 infoBarView leaked %q: %q", unwanted, line2)
		}
	}

	line3 := plainCompactionBar(m)
	for _, want := range []string{"jev compacting…", "stale", "−4k·12", "store 8", "runs 3", "frozen 10", "auto 95%", "handoff 80%", "handoffs 2", "thr 0.35", "/compaction"} {
		if !strings.Contains(line3, want) {
			t.Errorf("line 3 compactionBarView missing %q: %q", want, line3)
		}
	}
}

func TestCompactionBarStatesAndPriority(t *testing.T) {
	t.Run("off or unwired renders subtle line 3 with handoff threshold", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			facts CompactionFacts
		}{
			{"off", CompactionFacts{Mode: config.CompactionModeOff, Handoffs: 1}},
			{"unwired", CompactionFacts{}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				m := newCompactionBarModel(t)
				m.Compaction = tc.facts
				m.CompactionHandoffPercent = 75
				plain := plainCompactionBar(m)
				if !strings.Contains(plain, "jev off") || !strings.Contains(plain, "handoff 75%") || !strings.Contains(plain, "/compaction") {
					t.Fatalf("unexpected off line 3: %q", plain)
				}
				if tc.facts.Handoffs > 0 && !strings.Contains(plain, "handoffs 1") {
					t.Fatalf("missing handoffs count on off line 3: %q", plain)
				}
			})
		}
	})

	t.Run("no backend warning", func(t *testing.T) {
		m := newCompactionBarModel(t)
		m.Compactor = nil
		m.Compaction = CompactionFacts{Mode: config.CompactionModeEnabled}
		if got := plainCompactionBar(m); !strings.Contains(got, "jev ⚠ no backend") {
			t.Fatalf("got %q, want no-backend badge", got)
		}
	})

	t.Run("fail-open keeps reason across narrowing", func(t *testing.T) {
		m := newCompactionBarModel(t)
		m.Width = 72
		m.Compaction = CompactionFacts{
			Mode:        config.CompactionModeEnabled,
			Backend:     "openrouter",
			Degraded:    true,
			Reason:      "auth rejected",
			TokensSaved: 4200,
			StoreSize:   12,
			Runs:        3,
		}
		plain := plainCompactionBar(m)
		if !strings.Contains(plain, "jev ⚠ fail-open") || !strings.Contains(plain, "⚠ auth rejected") {
			t.Fatalf("degraded line 3 dropped badge or reason: %q", plain)
		}
	})

	t.Run("disarmed checks root agent only", func(t *testing.T) {
		root := &focusTestOrchestrator{id: common.MainAgentID}
		child := &focusTestOrchestrator{id: "coder-subagent-0", parent: root}
		m := newStatusBarModel(t, root)
		m.ShowInfoBar = true
		m.Width = 120
		m.Compactor = okRunner(session.CompactionReport{})
		m.JevAutocompact = true
		m.JevAutocompactPercent = 90
		m.Compaction = CompactionFacts{Mode: config.CompactionModeEnabled}
		m.Focused = child

		m.GetAgentState(root.ID()).AutocompactDisarmed = true
		if got := plainCompactionBar(m); !strings.Contains(got, "jev ⚠ disarmed") {
			t.Fatalf("expected root disarmed badge while subagent focused: %q", got)
		}

		m.GetAgentState(root.ID()).AutocompactDisarmed = false
		m.GetAgentState(child.ID()).AutocompactDisarmed = true
		if got := plainCompactionBar(m); strings.Contains(got, "disarmed") || !strings.Contains(got, "jev enabled") {
			t.Fatalf("subagent disarmed state must not raise session disarmed badge: %q", got)
		}
	})

	t.Run("shadow metrics and tripwires", func(t *testing.T) {
		m := newCompactionBarModel(t)
		m.Compaction = CompactionFacts{
			Mode:            config.CompactionModeShadow,
			Backend:         "offline",
			Decisions:       1234,
			ElidedDecisions: 400,
			Expands:         3,
			Tripwires:       2,
		}
		plain := plainCompactionBar(m)
		for _, want := range []string{"jev shadow", "tripped 2", "offline", "cand 1k (32%) · exp 3"} {
			if !strings.Contains(plain, want) {
				t.Errorf("shadow line 3 missing %q: %q", want, plain)
			}
		}
	})
}

func TestCompactionBarSingleLineWidthAndBackgroundInvariant(t *testing.T) {
	m := newCompactionBarModel(t)
	m.JevAutocompact = true
	m.JevAutocompactPercent = 95

	states := []struct {
		name    string
		running bool
		facts   CompactionFacts
	}{
		{"off", false, CompactionFacts{Mode: config.CompactionModeOff}},
		{"running", true, CompactionFacts{Mode: config.CompactionModeEnabled}},
		{"fail-open", false, CompactionFacts{Mode: config.CompactionModeEnabled, Degraded: true, Reason: "scoring backend timeout 401 unauthorized"}},
		{"error", false, CompactionFacts{Mode: config.CompactionModeEnabled, LastErr: "rate limit"}},
		{"shadow", false, CompactionFacts{Mode: config.CompactionModeShadow, Backend: "offline", Decisions: 1234, ElidedDecisions: 500, Expands: 4}},
		{"enabled", false, CompactionFacts{Mode: config.CompactionModeEnabled, Backend: "stale", TokensSaved: 987_654, SegmentsElided: 42, StoreSize: 99, Runs: 7, FrozenPrefix: 24, Handoffs: 3, Threshold: 0.35}},
	}

	for _, w := range []int{24, 50, 80, 120, 180} {
		m.SetSize(w, 30)
		for _, st := range states {
			m.CompactionRunning = st.running
			m.Compaction = st.facts
			row := m.compactionBarView()
			if strings.Contains(row, "\n") {
				t.Fatalf("width %d state %q: wrapped onto multiple lines: %q", w, st.name, row)
			}
			if got := lipgloss.Width(row); got != w {
				t.Fatalf("width %d state %q: rendered width=%d, want %d", w, st.name, got, w)
			}
			if !strings.Contains(row, "48;2;11;12;14") {
				t.Fatalf("width %d state %q: missing appBgColor background", w, st.name)
			}
			if other := strings.Count(row, "48;") - strings.Count(row, "48;2;11;12;14"); other != 0 {
				t.Fatalf("width %d state %q: non-appBgColor background sequence count=%d", w, st.name, other)
			}
		}
	}
}

func TestCompactionBarHiddenWhenInfoBarOffOrPickerOpen(t *testing.T) {
	m := newCompactionBarModel(t)
	m.ShowInfoBar = false
	if got := m.compactionBarView(); got != "" {
		t.Fatalf("expected empty compactionBarView when ShowInfoBar=false, got %q", got)
	}
	m.ShowInfoBar = true
	m.ShowFilePicker = true
	if got := m.compactionBarView(); got != "" {
		t.Fatalf("expected empty compactionBarView when ShowFilePicker=true, got %q", got)
	}
}

func TestCompactionStatusMsgStoresFactsVerbatim(t *testing.T) {
	m := newCompactionBarModel(t)
	lastRun := time.Unix(1_700_000_000, 0)
	pushed := CompactionFacts{
		Mode:            config.CompactionModeEnabled,
		Backend:         "openrouter",
		Degraded:        true,
		Reason:          "auth rejected",
		Threshold:       0.35,
		Runs:            3,
		TokensSaved:     4200,
		SegmentsElided:  17,
		StoreSize:       12,
		FrozenPrefix:    44,
		Tripwires:       2,
		Handoffs:        3,
		LastErr:         "scorer down",
		LastRun:         lastRun,
		Decisions:       1234,
		ElidedDecisions: 400,
		Expands:         5,
		Hits:            1,
	}

	updated, _ := m.Update(CompactionStatusMsg{Facts: pushed})
	next, ok := updated.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want tui.Model", updated)
	}
	if next.Compaction != pushed {
		t.Errorf("stored facts = %+v, want verbatim %+v", next.Compaction, pushed)
	}
	if !next.screenDirty {
		t.Error("CompactionStatusMsg must mark screenDirty")
	}

	plain := plainCompactionBar(next)
	if !strings.Contains(plain, "jev ⚠ fail-open") || !strings.Contains(plain, "handoffs 3") {
		t.Errorf("rendered bar after push = %q", plain)
	}

	updated, _ = next.Update(CompactionStatusMsg{Facts: CompactionFacts{Mode: config.CompactionModeOff}})
	after := updated.(Model)
	if after.Compaction.TokensSaved != 0 || after.Compaction.Handoffs != 0 {
		t.Errorf("facts leaked across overwrite: %+v", after.Compaction)
	}
}
