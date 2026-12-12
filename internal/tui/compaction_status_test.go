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

// twoTabCompactionModel is the two-tab fixture for the state that follows the
// tab (in-flight badge, disarm badge, /expand affordance): an orchestrator and
// one coder subagent, with a healthy enabled pipeline so the badge switch is
// decided by the per-agent state alone. It starts focused on the CHILD, because
// that is the case the bug got wrong — a fresh subagent tab must not wear the
// orchestrator's state.
func twoTabCompactionModel(t *testing.T) (m Model, root, child *focusTestOrchestrator) {
	t.Helper()
	root = &focusTestOrchestrator{id: common.MainAgentID}
	child = &focusTestOrchestrator{id: "coder-subagent-0", parent: root}
	m = newStatusBarModel(t, root)
	m.ShowInfoBar = true
	m.Width = 120
	m.Compactor = okRunner(session.CompactionReport{})
	m.JevAutocompact = true
	m.JevAutocompactPercent = 90
	m.Compaction = CompactionFacts{Mode: config.CompactionModeEnabled}
	m.Focused = child
	return m, root, child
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

	// The disarm badge is read off the FOCUSED agent's own state. The trigger
	// itself still only watches (and only ever rewrites) the root session, so a
	// new subagent tab has nothing disarmed on it: it must read "jev enabled"
	// until its own trigger fires, and the orchestrator's disarm must stay on
	// the orchestrator's own tab.
	t.Run("disarmed follows the focused agent", func(t *testing.T) {
		m, root, child := twoTabCompactionModel(t)
		m.GetAgentState(root.ID()).AutocompactDisarmed = true

		if got := plainCompactionBar(m); strings.Contains(got, "disarmed") || !strings.Contains(got, "jev enabled") {
			t.Fatalf("subagent tab must not inherit the orchestrator's disarmed trigger: %q", got)
		}

		m.Focused = root
		if got := plainCompactionBar(m); !strings.Contains(got, "jev ⚠ disarmed") {
			t.Fatalf("expected the root's own disarmed badge while the root is focused: %q", got)
		}

		m.GetAgentState(root.ID()).AutocompactDisarmed = false
		m.GetAgentState(child.ID()).AutocompactDisarmed = true
		m.Focused = child
		if got := plainCompactionBar(m); !strings.Contains(got, "jev ⚠ disarmed") {
			t.Fatalf("each agent reports its own arm, so a disarmed subagent must badge its own tab: %q", got)
		}
	})

	// The in-flight badge belongs to the agent the run is rewriting, not to
	// every tab: CompactionRunning stays the single global in-flight guard, and
	// compactionOwnerID only says which tab wears the badge.
	t.Run("compacting badge belongs to the run's owner", func(t *testing.T) {
		m, root, child := twoTabCompactionModel(t)

		m.beginCompactionRun(root.ID())
		m.Focused = root
		if got := plainCompactionBar(m); !strings.Contains(got, "jev compacting…") {
			t.Fatalf("the run's own tab must show the in-flight badge: %q", got)
		}
		m.Focused = child
		if got := plainCompactionBar(m); strings.Contains(got, "compacting") || !strings.Contains(got, "jev enabled") {
			t.Fatalf("a tab with no run must not show the in-flight badge: %q", got)
		}

		m.beginCompactionRun(child.ID())
		if got := plainCompactionBar(m); !strings.Contains(got, "jev compacting…") {
			t.Fatalf("the badge must move to the new owner's tab: %q", got)
		}
		m.Focused = root
		if got := plainCompactionBar(m); strings.Contains(got, "compacting") || !strings.Contains(got, "jev enabled") {
			t.Fatalf("the previous owner must drop the badge once it no longer owns the run: %q", got)
		}

		m.endCompactionRun()
		if m.CompactionRunning {
			t.Error("endCompactionRun must clear the in-flight guard")
		}
		for _, o := range []common.Orchestrator{root, child} {
			m.Focused = o
			if got := plainCompactionBar(m); strings.Contains(got, "compacting") {
				t.Errorf("a finished run must leave no badge on %q: %q", o.ID(), got)
			}
		}
	})

	// A run with NO recorded owner is read as the ROOT's, never as every
	// agent's: this fallback is what the line-count and width-invariant tests
	// (which set CompactionRunning directly and focus the root) rely on.
	t.Run("blank owner falls back to the root tab", func(t *testing.T) {
		m, root, child := twoTabCompactionModel(t)
		m.CompactionRunning = true // no beginCompactionRun: compactionOwnerID stays empty

		m.Focused = root
		if got := plainCompactionBar(m); !strings.Contains(got, "jev compacting…") {
			t.Fatalf("an ownerless run must badge the root tab: %q", got)
		}
		m.Focused = child
		if got := plainCompactionBar(m); strings.Contains(got, "compacting") {
			t.Fatalf("an ownerless run must not badge a subagent tab: %q", got)
		}
	})

	// The /expand affordance points at pointers in ONE transcript, so it is
	// stored per agent and rendered only while that agent is focused.
	t.Run("expand hint is per agent", func(t *testing.T) {
		m, root, child := twoTabCompactionModel(t)
		m.GetAgentState(root.ID()).ExpandHint = "3 archived runs · /expand to list them"

		m.Focused = root
		if got := plainCompactionBar(m); !strings.Contains(got, "archived") {
			t.Fatalf("the root tab must advertise its own /expand targets: %q", got)
		}
		m.Focused = child
		if got := plainCompactionBar(m); strings.Contains(got, "archived") {
			t.Fatalf("a subagent tab must not advertise pointers from another agent's transcript: %q", got)
		}

		m.GetAgentState(child.ID()).ExpandHint = "1 archived run · /expand to list them"
		if got := plainCompactionBar(m); !strings.Contains(got, "archived") {
			t.Fatalf("the child's own hint must render on the child's tab: %q", got)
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

// Byte sizes are not token counts, so they do not wear formatTokenCount's
// formatting: binary units, one decimal, a trimmed ".0" on exact multiples, and no
// thousands separators (a comma-grouped figure reads back as a token count).
func TestHumanBytes(t *testing.T) {
	cases := []struct {
		in   int
		want string
	}{
		{-5, "0 B"}, // a negative payload cannot exist; it must not print "-5 B"
		{0, "0 B"},
		{512, "512 B"},
		{1023, "1023 B"},
		{1024, "1 KB"},
		{2048, "2 KB"},      // not "2.0 KB"
		{12_345, "12.1 KB"}, // not "12,345 B" — no thousands separators
		{1_048_576, "1 MB"},
		{12_345_678, "11.8 MB"},
	}
	for _, tc := range cases {
		if got := humanBytes(tc.in); got != tc.want {
			t.Errorf("humanBytes(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// The bar says how many originals the store holds; `retained` is how big they
// are — what `expand` can actually hand back. It is conditional on a real byte
// total, because "retained 0 B" under a non-empty store is a contradiction, and
// the record count alone is the honest figure when the size is unknown.
func TestCompactionBarRetainedBytesOnlyWhenKnown(t *testing.T) {
	m := newCompactionBarModel(t)
	m.Width = 175

	m.Compaction = CompactionFacts{
		Mode:       config.CompactionModeEnabled,
		StoreSize:  8,
		StoreBytes: 2048,
	}
	withBytes := plainCompactionBar(m)
	if !strings.Contains(withBytes, "store 8") {
		t.Errorf("the record count must still render: %q", withBytes)
	}
	if !strings.Contains(withBytes, "retained 2 KB") {
		t.Errorf("StoreBytes > 0 must render the retained size: %q", withBytes)
	}

	m.Compaction = CompactionFacts{
		Mode:      config.CompactionModeEnabled,
		StoreSize: 8,
	}
	without := plainCompactionBar(m)
	if !strings.Contains(without, "store 8") {
		t.Errorf("the record count must render without a byte total: %q", without)
	}
	if strings.Contains(without, "retained") {
		t.Errorf("StoreBytes == 0 must render no retained clause: %q", without)
	}
}

// compactionBadgeOf extracts the badge — the FIRST segment of the rendered bar,
// split on the bar's own two-space separator. The two-mode badge's inner
// separator is a single-spaced " · ", so it survives the split intact.
func compactionBadgeOf(t *testing.T, m Model) string {
	t.Helper()
	return strings.TrimSpace(strings.Split(plainCompactionBar(m), "  ·  ")[0])
}

// dimBadgeStyle reproduces the badge's muted rendering (the bar's local `dim`
// style) so a pin can compare the badge's actual ANSI bytes, not just its text.
func dimBadgeStyle(s string) string {
	return lipgloss.NewStyle().Foreground(mutedTextColor).Background(appBgColor).Render(s)
}

// goodBadgeStyle is the same for the green "applying" badge.
func goodBadgeStyle(s string) string {
	return statusSuccessStyle.Render(s)
}

// The resolved compaction mode is PER AGENT: the root can be report-only while
// child agents apply real relocations through the same shared pipeline. A badge
// printing one mode for the process is then a lie about one of them, so both
// must appear.
func TestCompactionBarBadgeNamesBothModes(t *testing.T) {
	m := newCompactionBarModel(t)
	m.Width = 175

	m.Compaction = CompactionFacts{Mode: config.CompactionModeShadow, SubagentMode: config.CompactionModeEnabled}
	plain := plainCompactionBar(m)
	for _, want := range []string{"jev shadow (main)", "enabled (subagents)"} {
		if !strings.Contains(plain, want) {
			t.Errorf("root-shadow / subagent-enabled bar missing %q: %q", want, plain)
		}
	}

	// The other way round: applying root, report-only children.
	m.Compaction = CompactionFacts{Mode: config.CompactionModeEnabled, SubagentMode: config.CompactionModeShadow}
	plain = plainCompactionBar(m)
	for _, want := range []string{"jev enabled (main)", "shadow (subagents)"} {
		if !strings.Contains(plain, want) {
			t.Errorf("root-enabled / subagent-shadow bar missing %q: %q", want, plain)
		}
	}

	// An off root with applying children is the same class of blend.
	m.Compaction = CompactionFacts{Mode: config.CompactionModeOff, SubagentMode: config.CompactionModeEnabled}
	if plain = plainCompactionBar(m); !strings.Contains(plain, "jev off (main)") || !strings.Contains(plain, "enabled (subagents)") {
		t.Errorf("root-off / subagent-enabled bar must show both: %q", plain)
	}

	// And the two-mode badge must still honour the bar's layout contract.
	m.Compaction = CompactionFacts{Mode: config.CompactionModeShadow, SubagentMode: config.CompactionModeEnabled}
	for _, w := range []int{24, 50, 80, 120, 180} {
		m.SetSize(w, 30)
		row := m.compactionBarView()
		if strings.Contains(row, "\n") {
			t.Fatalf("width %d: two-mode badge wrapped: %q", w, row)
		}
		if got := lipgloss.Width(row); got != w {
			t.Fatalf("width %d: rendered width=%d, want %d", w, got, w)
		}
	}
}

// The byte-for-byte pin: SubagentMode is additive, so an empty one (children
// follow the root) and one equal to Mode must render EXACTLY the historical
// badge — no "(main)" qualifier, no suffix, same ANSI. Every existing badge and
// status-string test reads that string; changing it here is what makes them all
// fail at once.
func TestCompactionBarBadgeByteIdenticalWhenModesAgree(t *testing.T) {
	cases := []struct {
		name    string
		mode    string
		sub     string
		want    string
		history func(string) string
	}{
		{"shadow empty", config.CompactionModeShadow, "", "jev shadow", dimBadgeStyle},
		{"shadow equal", config.CompactionModeShadow, config.CompactionModeShadow, "jev shadow", dimBadgeStyle},
		{"enabled empty", config.CompactionModeEnabled, "", "jev enabled", goodBadgeStyle},
		{"enabled equal", config.CompactionModeEnabled, config.CompactionModeEnabled, "jev enabled", goodBadgeStyle},
		{"off empty", config.CompactionModeOff, "", "jev off", dimBadgeStyle},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newCompactionBarModel(t)
			m.Width = 175
			m.Compaction = CompactionFacts{Mode: tc.mode}
			baseline := m.compactionBarView()
			m.Compaction = CompactionFacts{Mode: tc.mode, SubagentMode: tc.sub}
			got := m.compactionBarView()

			if got != baseline {
				t.Errorf("SubagentMode=%q changed the whole bar:\n baseline %q\n      got %q", tc.sub, baseline, got)
			}
			if badge := compactionBadgeOf(t, m); badge != tc.want {
				t.Errorf("badge = %q, want exactly %q", badge, tc.want)
			}
			// Byte-level: the historical styled badge is present verbatim.
			if hist := tc.history(tc.want); !strings.Contains(got, hist) {
				t.Errorf("row does not carry the historical badge bytes %q: %q", hist, got)
			}
			if strings.Contains(plainCompactionBar(m), "(main)") || strings.Contains(plainCompactionBar(m), "(subagents)") {
				t.Errorf("one-mode badge must name no agent: %q", plainCompactionBar(m))
			}
		})
	}
}
