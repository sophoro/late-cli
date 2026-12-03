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

// The footer's compaction indicator. Everything here is driven from the
// pushed CompactionFacts snapshot plus the two flags the Update goroutine
// owns (CompactionRunning, Compactor) — the chip must be pure formatting, so
// a test only ever sets fields and reads rendered text (see Step 14 of the
// plan: the render path does no I/O and takes no locks).
//
// Pinning convention: the exact chip strings below are the contract. Where
// the formatter truncates (formatTokenCount's integer division), the test
// pins what actually renders, not what a nicer formatter would produce.

// newCompactionChipModel returns a sized status-bar model with a wired
// compaction pipeline, so chip row 2 ("no backend") stays inert unless a
// test deliberately clears m.Compactor. The left section is fixed (no
// auto-detected branch of arbitrary length) so the chip's fit check is
// deterministic wherever the suite runs.
func newCompactionChipModel(t *testing.T) Model {
	t.Helper()
	m := newStatusBarModel(t, &mockOrchestrator{})
	m.ShowCWD = false
	m.GitBranch = ""
	m.Compactor = okRunner(session.CompactionReport{})
	return m
}

// plainChip returns the chip's visible text.
func plainChip(m Model) string { return ansi.Strip(m.compactionChip()) }

// 1. A run in flight outranks every other state.
func TestCompactionChipRunningOutranksEveryOtherState(t *testing.T) {
	m := newCompactionChipModel(t)
	root := m.GetAgentState(m.Root.ID())
	root.AutocompactDisarmed = true
	m.JevAutocompact = true
	// Every competing row at once: no backend (2), fail-open (3),
	// disarmed (4), shadow numbers (5) and savings (6).
	m.Compactor = nil
	m.Compaction = CompactionFacts{
		Mode:        config.CompactionModeEnabled,
		Degraded:    true,
		TokensSaved: 4200,
		StoreSize:   12,
		Decisions:   1234,
	}
	m.CompactionRunning = true

	if got := plainChip(m); got != "compacting…" {
		t.Fatalf("chip = %q, want compacting… (an in-flight run masks everything)", got)
	}
	bar := ansi.Strip(m.statusBarView())
	if !strings.Contains(bar, "compacting…") {
		t.Fatalf("status bar = %q, want the in-flight chip", bar)
	}
	for _, leaked := range []string{"jev", "⚠"} {
		if strings.Contains(bar, leaked) {
			t.Errorf("status bar = %q, no other compaction row may render while a run is in flight (found %q)", bar, leaked)
		}
	}
}

// 2. The mode says compaction is live but no pipeline was wired.
func TestCompactionChipWarnsWhenNoBackendIsWired(t *testing.T) {
	for _, mode := range []string{config.CompactionModeEnabled, config.CompactionModeShadow} {
		m := newCompactionChipModel(t)
		m.Compactor = nil // main.go could not resolve a scorer
		m.Compaction = CompactionFacts{Mode: mode, Decisions: 12, TokensSaved: 4200, StoreSize: 12}

		if got := plainChip(m); got != "jev ⚠ no backend" {
			t.Errorf("mode %q: chip = %q, want %q", mode, got, "jev ⚠ no backend")
		}
		if bar := ansi.Strip(m.statusBarView()); !strings.Contains(bar, "jev ⚠ no backend") {
			t.Errorf("mode %q: status bar = %q", mode, bar)
		}
	}
}

// 3. Auth-poison / backend down: scoring is fail-open for the session. The
// Compactor is non-nil so row 2 cannot be what answers.
func TestCompactionChipWarnsOnFailOpen(t *testing.T) {
	m := newCompactionChipModel(t)
	m.JevAutocompact = true
	m.GetAgentState(m.Root.ID()).AutocompactDisarmed = true // row 4 must not win
	m.Compaction = CompactionFacts{
		Mode:        config.CompactionModeEnabled,
		Degraded:    true,
		Reason:      "auth rejected by the scoring backend",
		TokensSaved: 4200,
		StoreSize:   12,
	}

	if got := plainChip(m); got != "jev ⚠ fail-open" {
		t.Fatalf("chip = %q, want %q", got, "jev ⚠ fail-open")
	}
	if bar := ansi.Strip(m.statusBarView()); !strings.Contains(bar, "jev ⚠ fail-open") {
		t.Fatalf("status bar = %q", bar)
	}
	if strings.Contains(ansi.Strip(m.statusBarView()), "disarmed") {
		t.Errorf("the persistent fail-open row must outrank the disarmed row")
	}

	// The reason text belongs to the info bar only; the chip stays short.
	if strings.Contains(plainChip(m), "auth rejected") {
		t.Errorf("chip = %q, must not carry free-form reason text", plainChip(m))
	}
}

// 4. The auto-trigger already fired for this conversation and has not
// re-armed. Read off the ROOT state: the chip is a session-level indicator,
// and the auto-trigger only ever rewrites the root session.
func TestCompactionChipShowsDisarmedFromRootState(t *testing.T) {
	root := &focusTestOrchestrator{id: common.MainAgentID}
	child := &focusTestOrchestrator{id: "coder-subagent-0", parent: root}
	m := newStatusBarModel(t, root)
	m.ShowCWD = false // the left section must not decide this by accident
	m.Compactor = okRunner(session.CompactionReport{})
	m.JevAutocompact = true
	m.JevAutocompactPercent = 99
	m.Compaction = CompactionFacts{Mode: config.CompactionModeEnabled}
	m.Focused = child // a subagent is focused; the chip is still session-level

	m.GetAgentState(root.ID()).AutocompactDisarmed = true
	if got := plainChip(m); got != "jev ⚠ disarmed" {
		t.Fatalf("chip = %q, want %q", got, "jev ⚠ disarmed")
	}
	if bar := ansi.Strip(m.statusBarView()); !strings.Contains(bar, "jev ⚠ disarmed") {
		t.Fatalf("status bar = %q, want the disarmed chip while a subagent is focused", bar)
	}

	// Negative case: only a NON-ROOT state is disarmed. The chip must not
	// claim the session is unprotected.
	m.GetAgentState(root.ID()).AutocompactDisarmed = false
	m.GetAgentState(child.ID()).AutocompactDisarmed = true
	if got := plainChip(m); got != "jev ▸99%" {
		t.Fatalf("chip = %q, a disarmed subagent state must not raise the session-level warning", got)
	}
	if bar := ansi.Strip(m.statusBarView()); strings.Contains(bar, "disarmed") {
		t.Errorf("status bar = %q, must not warn from a subagent's state", bar)
	}

	// The warning is only meaningful while the auto-trigger is configured.
	m.GetAgentState(child.ID()).AutocompactDisarmed = false
	m.GetAgentState(root.ID()).AutocompactDisarmed = true
	m.JevAutocompact = false
	if got := plainChip(m); got != "jev on" {
		t.Fatalf("chip = %q, with jev-autocompact off there is nothing disarmed to report", got)
	}
}

// 5. Shadow mode saves nothing, so it reports what it has looked at.
func TestCompactionChipShadowCountsDecisions(t *testing.T) {
	m := newCompactionChipModel(t)
	m.Compaction = CompactionFacts{Mode: config.CompactionModeShadow, Decisions: 1234}

	// formatTokenCount truncates (integer division): 1234 decisions is "1k".
	if got := plainChip(m); got != "shadow·1k" {
		t.Fatalf("chip = %q, want %q (integer division, NOT 1.2k)", got, "shadow·1k")
	}
	if strings.Contains(plainChip(m), "1.2k") {
		t.Errorf("chip = %q, must not round up", plainChip(m))
	}

	m.Compaction.Expands = 3 // retried reads: the false-positive signal
	if got := plainChip(m); got != "shadow·1k↩3" {
		t.Fatalf("chip = %q, want %q", got, "shadow·1k↩3")
	}
	if bar := ansi.Strip(m.statusBarView()); !strings.Contains(bar, "shadow·1k↩3") {
		t.Fatalf("status bar = %q", bar)
	}

	m.Compaction.Expands = 0
	if got := plainChip(m); strings.Contains(got, "↩") {
		t.Fatalf("chip = %q, no expand marker without expands", got)
	}

	// Below 1k the count is shown raw.
	m.Compaction.Decisions = 12
	if got := plainChip(m); got != "shadow·12" {
		t.Fatalf("chip = %q, want %q", got, "shadow·12")
	}
}

// 6. Applied savings next to the retrievable-record count.
func TestCompactionChipShowsAppliedSavings(t *testing.T) {
	m := newCompactionChipModel(t)
	m.JevAutocompact = true // row 7 must not win over savings
	m.Compaction = CompactionFacts{
		Mode:        config.CompactionModeEnabled,
		TokensSaved: 4200,
		StoreSize:   12,
	}

	// Pinned real output: formatTokenCount divides by 1000 without rounding,
	// so 4200 tokens render as "4k" (never "4.2k").
	if got := plainChip(m); got != "jev −4k·12" {
		t.Fatalf("chip = %q, want %q", got, "jev −4k·12")
	}
	if bar := ansi.Strip(m.statusBarView()); !strings.Contains(bar, "jev −4k·12") {
		t.Fatalf("status bar = %q", bar)
	}
}

// 7. Armed and idle: the threshold the auto-trigger waits for; otherwise the
// feature runs only when asked.
func TestCompactionChipArmedShowsThresholdOtherwiseOn(t *testing.T) {
	m := newCompactionChipModel(t)
	m.Compaction = CompactionFacts{Mode: config.CompactionModeEnabled}

	m.JevAutocompact = true
	m.JevAutocompactPercent = 99
	if got := plainChip(m); got != "jev ▸99%" {
		t.Fatalf("chip = %q, want %q", got, "jev ▸99%")
	}
	if bar := ansi.Strip(m.statusBarView()); !strings.Contains(bar, "jev ▸99%") {
		t.Fatalf("status bar = %q", bar)
	}

	m.JevAutocompact = false
	if got := plainChip(m); got != "jev on" {
		t.Fatalf("chip = %q, want %q", got, "jev on")
	}
	if bar := ansi.Strip(m.statusBarView()); !strings.Contains(bar, "jev on") {
		t.Fatalf("status bar = %q", bar)
	}
}

// 8. Hidden when compaction is off or was never wired: its absence is the
// answer, and a footer indicator for a feature the user turned off is noise.
func TestCompactionChipHiddenWhenOffOrUnwired(t *testing.T) {
	for _, tc := range []struct {
		name  string
		facts CompactionFacts
	}{
		{"off", CompactionFacts{Mode: config.CompactionModeOff, TokensSaved: 4200, Decisions: 1234, Degraded: true}},
		{"unwired (empty mode)", CompactionFacts{TokensSaved: 4200, Decisions: 1234, Degraded: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newCompactionChipModel(t)
			m.ShowCWD = false // keep the left section out of the "jev" search
			m.JevAutocompact = true
			m.Compaction = tc.facts

			if got := m.compactionChip(); got != "" {
				t.Errorf("compactionChip() = %q, want empty", got)
			}
			bar := ansi.Strip(m.statusBarView())
			for _, unwanted := range []string{"jev", "shadow·", "compacting"} {
				if strings.Contains(bar, unwanted) {
					t.Errorf("status bar = %q, unexpected %q while compaction is %s", bar, unwanted, tc.name)
				}
			}
		})
	}
}

// 9a. Below compactionChipMinWidth the chip is dropped outright, mirroring
// the perf chip's narrow-terminal rule so the two never clutter a small
// terminal together.
func TestCompactionChipDroppedOnNarrowTerminals(t *testing.T) {
	m := newCompactionChipModel(t)
	m.ShowCWD = false // the left section must not decide this by accident
	m.Compaction = CompactionFacts{Mode: config.CompactionModeEnabled, TokensSaved: 4200, StoreSize: 12}
	m.GetAgentState(m.Focused.ID()).CumulativeTokenCount = 70 // 70% of the mock's 100-token context

	bar := ansi.Strip(m.statusBarView())
	if !strings.Contains(bar, "jev −4k·12") {
		t.Fatalf("a wide bar should carry the chip: %q", bar)
	}
	// Immediately left of the context bar: "jev ▸99%" reads as the usage the
	// auto-trigger fires on.
	if chip, ctx := strings.Index(bar, "jev −4k·12"), strings.Index(bar, "(70/100)"); ctx >= 0 && chip >= ctx {
		t.Errorf("status bar = %q, want the chip before the context bar", bar)
	}
	m.SetSize(compactionChipMinWidth-1, 30)
	if bar := ansi.Strip(m.statusBarView()); strings.Contains(bar, "jev") {
		t.Errorf("a narrow bar must stay uncluttered: %q", bar)
	}
	m.SetSize(compactionChipMinWidth, 30)
	if bar := ansi.Strip(m.statusBarView()); !strings.Contains(bar, "jev −4k·12") {
		t.Errorf("the chip should come back at exactly compactionChipMinWidth (%d): %q", compactionChipMinWidth, bar)
	}
}

// 9b. When the left section is long the chip is the segment that yields —
// never the context bar or the attachment count.
func TestCompactionChipYieldsToLongLeftSection(t *testing.T) {
	m := newCompactionChipModel(t)
	m.Compaction = CompactionFacts{Mode: config.CompactionModeEnabled, TokensSaved: 4200, StoreSize: 12}
	m.GetAgentState(m.Focused.ID()).CumulativeTokenCount = 70 // 70% of the mock's 100-token context
	m.AttachedFiles = []string{"a.go"}
	m.ShowCWD = true
	m.GitBranch = "feat/a-really-long-branch-name-for-squeezing"
	m.ToastMessage = "attachment added"
	m.ToastExpireTime = time.Now().Add(time.Minute).UnixMilli()

	bar := ansi.Strip(m.statusBarView())
	if strings.Contains(bar, "jev") {
		t.Fatalf("the chip must drop on a crowded row, never the context bar: %q", bar)
	}
	for _, mustSurvive := range []string{"[", "%", "(70/100)", "1 files"} {
		if !strings.Contains(bar, mustSurvive) {
			t.Errorf("status bar = %q, the crowded row must keep %q", bar, mustSurvive)
		}
	}
	// And it must survive on the row proper: dropping the chip may not push
	// the rest of the footer onto a second screen line.
	if lines := strings.Split(m.statusBarView(), "\n"); len(lines) != 2 {
		t.Errorf("crowded footer is %d lines, want 2 (border + row): %q", len(lines), bar)
	}
}

// 10. The row never wraps: statusBarView has no final ansi.Truncate, so an
// over-long right section would push the footer onto a second screen row.
func TestCompactionChipNeverWrapsStatusBar(t *testing.T) {
	m := newCompactionChipModel(t)
	// Fix the left section so the layout math is environment-independent
	// (no auto-detected git branch of arbitrary length).
	m.ShowCWD = false
	m.GitBranch = ""
	m.GetAgentState(m.Focused.ID()).CumulativeTokenCount = 70
	m.AttachedFiles = []string{"a.go", "b.go"}

	states := []struct {
		name    string
		running bool
		facts   CompactionFacts
	}{
		{"running", true, CompactionFacts{Mode: config.CompactionModeEnabled}},
		{"fail-open", false, CompactionFacts{Mode: config.CompactionModeEnabled, Degraded: true}},
		{"widest savings", false, CompactionFacts{Mode: config.CompactionModeEnabled, TokensSaved: 987_654_321, StoreSize: 999_999}},
		{"shadow", false, CompactionFacts{Mode: config.CompactionModeShadow, Decisions: 1234, Expands: 4}},
		{"armed", false, CompactionFacts{Mode: config.CompactionModeEnabled}},
	}
	for _, w := range []int{80, 96, 100, 120} {
		m.SetSize(w, 30)
		for _, st := range states {
			m.CompactionRunning = st.running
			m.Compaction = st.facts
			bar := m.statusBarView()
			plain := ansi.Strip(bar)
			lines := strings.Split(plain, "\n")
			if len(lines) != 2 {
				t.Errorf("width %d, state %q: footer is %d lines, want 2 (border + row): %q", w, st.name, len(lines), bar)
			}
			for i, line := range strings.Split(bar, "\n") {
				if got := lipgloss.Width(line); got > m.Width {
					t.Errorf("width %d, state %q: line %d is %d columns, over the %d-column window", w, st.name, i, got, m.Width)
				}
			}
			// Not a vacuous pass: from compactionChipMinWidth up, the chip the
			// state asks for is really on the row.
			if w >= compactionChipMinWidth {
				if chip := plainChip(m); chip == "" || !strings.Contains(plain, chip) {
					t.Errorf("width %d, state %q: chip %q is not on the row: %q", w, st.name, chip, plain)
				}
			}
		}
	}
}

// 11. Numbers grow, the chip does not: the cap is what keeps the footer from
// reflowing as the tallies climb through digit counts.
func TestCompactionChipWidthStaysCappedAsCountersGrow(t *testing.T) {
	m := newCompactionChipModel(t)
	m.Compaction = CompactionFacts{Mode: config.CompactionModeEnabled}

	for _, facts := range []CompactionFacts{
		{Mode: config.CompactionModeEnabled, TokensSaved: 1, StoreSize: 0},
		{Mode: config.CompactionModeEnabled, TokensSaved: 42, StoreSize: 9},
		{Mode: config.CompactionModeEnabled, TokensSaved: 4200, StoreSize: 12},
		{Mode: config.CompactionModeEnabled, TokensSaved: 123_456, StoreSize: 1234},
		{Mode: config.CompactionModeEnabled, TokensSaved: 987_654_321, StoreSize: 999_999},
		{Mode: config.CompactionModeEnabled, TokensSaved: 1_234_567_890, StoreSize: 12_345_678},
		{Mode: config.CompactionModeShadow, Decisions: 1},
		{Mode: config.CompactionModeShadow, Decisions: 12},
		{Mode: config.CompactionModeShadow, Decisions: 12_345, Expands: 6},
		{Mode: config.CompactionModeShadow, Decisions: 987_654_321, Expands: 999_999},
		{Mode: config.CompactionModeEnabled, Degraded: true},
	} {
		m.Compaction = facts
		chip := m.compactionChip()
		if got := lipgloss.Width(chip); got > compactionChipMaxCols {
			t.Errorf("chip %q is %d columns, over compactionChipMaxCols = %d",
				ansi.Strip(chip), got, compactionChipMaxCols)
		}
	}

	// Past the cap the chip is clipped with an ellipsis rather than
	// silently widened.
	m.Compaction = CompactionFacts{Mode: config.CompactionModeEnabled, TokensSaved: 987_654_321, StoreSize: 999_999}
	chip := m.compactionChip()
	if got := lipgloss.Width(chip); got != compactionChipMaxCols {
		t.Errorf("an over-cap chip is %d columns, want exactly %d", got, compactionChipMaxCols)
	}
	if plain := ansi.Strip(chip); !strings.HasSuffix(plain, "…") {
		t.Errorf("an over-cap chip = %q, want it clipped with an ellipsis", plain)
	}
}

// 12. Message plumbing: the pushed snapshot is stored verbatim (the TUI never
// merges or accumulates), and the update path drives the footer repaint.
func TestCompactionStatusMsgStoresFactsVerbatim(t *testing.T) {
	m := newCompactionChipModel(t)
	m.Compaction = CompactionFacts{Mode: config.CompactionModeShadow, Decisions: 12}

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
		t.Errorf("stored facts = %+v, want the snapshot verbatim %+v", next.Compaction, pushed)
	}
	if !next.screenDirty {
		t.Error("the snapshot must mark the screen dirty so the footer repaints")
	}
	if got := next.GetAgentState(next.Focused.ID()).StatusText; got != "Ready" {
		t.Errorf("the snapshot is display-only and must not touch agent status text, got %q", got)
	}

	// The chip and the info-bar segment render straight from what landed.
	if got := plainChip(next); got != "jev ⚠ fail-open" {
		t.Errorf("chip after push = %q, want %q", got, "jev ⚠ fail-open")
	}
	next.ShowInfoBar = true
	info := ansi.Strip(next.compactionInfoText())
	// Pinned layout: the warning is the part right after the mode, so a fully
	// populated degraded snapshot still reports it inside the cap; the parts
	// behind it (backend here, then savings/store/frozen/scored) are what the
	// 40-column clip eats.
	const degradedPush = "jev enabled · ⚠ auth rejected · openrou…"
	if info != degradedPush {
		t.Errorf("info text after push = %q, want %q", info, degradedPush)
	}
	if got := lipgloss.Width(info); got > compactionInfoMaxCols {
		t.Errorf("info text is %d columns, over compactionInfoMaxCols = %d", got, compactionInfoMaxCols)
	}
	if !strings.Contains(info, "⚠") {
		t.Errorf("info text = %q, the degrade warning must survive the segment cap", info)
	}
	next.Compaction = CompactionFacts{Mode: config.CompactionModeEnabled, Degraded: true, Reason: "auth rejected"}
	if info := ansi.Strip(next.compactionInfoText()); info != "jev enabled · ⚠ auth rejected" {
		t.Errorf("info text with room = %q, want %q", info, "jev enabled · ⚠ auth rejected")
	}

	// A later push replaces the snapshot wholesale (nothing accumulates).
	updated, _ = next.Update(CompactionStatusMsg{Facts: CompactionFacts{Mode: config.CompactionModeOff}})
	after := updated.(Model)
	if after.Compaction.TokensSaved != 0 || after.Compaction.Decisions != 0 || after.Compaction.Reason != "" {
		t.Errorf("facts survived the next push: %+v", after.Compaction)
	}
	if got := after.compactionChip(); got != "" {
		t.Errorf("chip after pushing an off snapshot = %q, want empty", got)
	}
}

// 12b. The degrade warning is the one part clipping may never hide. It is
// emitted immediately after the mode, so the snapshot a long-running degraded
// session actually is in — backend, savings, store, frozen prefix and scored
// decisions all populated, which used to fill the cap before the trailing
// reason was reached — still reports it, and a long provider/pipeline error is
// bounded by its own sub-cap instead of swallowing the segment.
func TestCompactionInfoTextNeverClipsAwayTheDegradeWarning(t *testing.T) {
	m := newCompactionChipModel(t)
	m.ShowInfoBar = true

	// Every counter live at once, degraded: this is the snapshot the old
	// trailing-order layout clipped to "jev enabled · openrouter · −4k 3runs ·
	// …" — silently fail-open and the row said nothing about it.
	m.Compaction = CompactionFacts{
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
		Decisions:       1234,
		ElidedDecisions: 400,
		Expands:         5,
		Hits:            1,
	}
	info := ansi.Strip(m.compactionInfoText())
	if got := lipgloss.Width(info); got > compactionInfoMaxCols {
		t.Errorf("degraded info text %q is %d columns, over compactionInfoMaxCols = %d",
			info, got, compactionInfoMaxCols)
	}
	if !strings.Contains(info, "⚠ auth rejected") {
		t.Errorf("degraded info text = %q, want the auth-poison warning inside the cap", info)
	}
	// The position is the actual guarantee: first part after the mode, so no
	// other part can consume its room.
	if !strings.HasPrefix(info, "jev enabled · ⚠ auth rejected") {
		t.Errorf("degraded info text = %q, want the warning emitted immediately after the mode", info)
	}
	if be, warn := strings.Index(info, "openrouter"), strings.Index(info, "⚠"); be >= 0 && be < warn {
		t.Errorf("degraded info text = %q, the backend part must sit behind the warning, not ahead of it", info)
	}
	// And the row really carries it end to end, not just from the formatter.
	if plain := ansi.Strip(m.infoBarView()); !strings.Contains(plain, "⚠ auth rejected") {
		t.Errorf("info bar = %q, want the degrade warning on the row", plain)
	}

	// A long free-form provider error gets compactionReasonMaxCols to itself:
	// alone it leaves the mode part intact…
	const longReason = "scoring backend rejected the api key: 401 unauthorized (billing)"
	m.Compaction = CompactionFacts{Mode: config.CompactionModeEnabled, Degraded: true, Reason: longReason}
	info = ansi.Strip(m.compactionInfoText())
	if want := lipgloss.Width("jev enabled · ⚠ ") + compactionReasonMaxCols; lipgloss.Width(info) != want {
		t.Errorf("long-reason info text = %q (%d columns), want the reason clipped to compactionReasonMaxCols (%d)",
			info, lipgloss.Width(info), want)
	}
	if !strings.HasPrefix(info, "jev enabled · ⚠ ") || !strings.HasSuffix(info, "…") {
		t.Errorf("long-reason info text = %q, want the mode kept and the reason clipped with an ellipsis", info)
	}
	// …and fully populated it still cannot push the mode or the warning out.
	m.Compaction = CompactionFacts{
		Mode: config.CompactionModeEnabled, Backend: "openrouter", Degraded: true, Reason: longReason,
		Runs: 3, TokensSaved: 4200, StoreSize: 12, FrozenPrefix: 44, Decisions: 1234, ElidedDecisions: 400,
	}
	info = ansi.Strip(m.compactionInfoText())
	if got := lipgloss.Width(info); got > compactionInfoMaxCols {
		t.Errorf("long-reason info text %q is %d columns, over compactionInfoMaxCols = %d", info, got, compactionInfoMaxCols)
	}
	if !strings.HasPrefix(info, "jev enabled · ⚠ scoring backend ") {
		t.Errorf("long-reason info text = %q, want the mode part and the warning kept, everything behind them clipped", info)
	}

	// Both warning sources keep working, including the no-text fallback.
	for _, tc := range []struct {
		name  string
		facts CompactionFacts
		want  string
	}{
		{"degraded reason", CompactionFacts{Mode: config.CompactionModeEnabled, Degraded: true, Reason: "auth rejected"}, "⚠ auth rejected"},
		{"degraded falls back to LastErr", CompactionFacts{Mode: config.CompactionModeEnabled, Degraded: true, LastErr: "scorer down"}, "⚠ scorer down"},
		{"degraded with no text at all", CompactionFacts{Mode: config.CompactionModeShadow, Degraded: true}, "⚠ backend unavailable"},
		{"clean run with a stored LastErr", CompactionFacts{Mode: config.CompactionModeEnabled, LastErr: "run failed: HTTP 429"}, "⚠ run failed: HTTP 429"},
	} {
		m.Compaction = tc.facts
		if info := ansi.Strip(m.compactionInfoText()); !strings.Contains(info, tc.want) {
			t.Errorf("%s: info text = %q, want it to carry %q", tc.name, info, tc.want)
		}
	}
}

// 13. Every styled run carries the app background: sanitizeVTE repaints the
// row background after each SGR reset, so a chip painted without it would
// stripe a foreign colour across the whole status row.
func TestCompactionChipPaintsAppBackground(t *testing.T) {
	m := newCompactionChipModel(t)
	m.JevAutocompact = true
	m.GetAgentState(m.Root.ID()).AutocompactDisarmed = true

	states := []struct {
		name      string
		running   bool
		disarmed  bool
		noBackend bool
		facts     CompactionFacts
	}{
		{"running", true, false, false, CompactionFacts{Mode: config.CompactionModeEnabled}},
		{"no backend", false, false, true, CompactionFacts{Mode: config.CompactionModeEnabled}},
		{"fail-open", false, false, false, CompactionFacts{Mode: config.CompactionModeEnabled, Degraded: true}},
		{"disarmed", false, true, false, CompactionFacts{Mode: config.CompactionModeEnabled}},
		{"shadow", false, false, false, CompactionFacts{Mode: config.CompactionModeShadow, Decisions: 1234, Expands: 2}},
		{"savings", false, false, false, CompactionFacts{Mode: config.CompactionModeEnabled, TokensSaved: 4200, StoreSize: 12}},
		{"armed", false, false, false, CompactionFacts{Mode: config.CompactionModeEnabled}},
		{"over-cap clip", false, false, false, CompactionFacts{Mode: config.CompactionModeEnabled, TokensSaved: 987_654_321, StoreSize: 999_999}},
	}
	for _, st := range states {
		m.CompactionRunning = st.running
		m.Compaction = st.facts
		m.GetAgentState(m.Root.ID()).AutocompactDisarmed = st.disarmed
		if st.noBackend {
			m.Compactor = nil
		} else if m.Compactor == nil {
			m.Compactor = okRunner(session.CompactionReport{})
		}

		chip := m.compactionChip()
		if chip == "" {
			t.Fatalf("state %q: no chip to check", st.name)
		}
		if !strings.Contains(chip, "48;2;11;12;14") { // appBgColor #0B0C0E
			t.Errorf("state %q: chip %q is not painted with the app background", st.name, chip)
		}
		// The chip may not set any OTHER background: one app-bg sequence per
		// styled run and nothing else.
		if other := strings.Count(chip, "48;") - strings.Count(chip, "48;2;11;12;14"); other != 0 {
			t.Errorf("state %q: chip %q paints %d background(s) that are not appBgColor", st.name, chip, other)
		}
	}
}

func TestCompactionAdmissionOnlySavingsOmitsZeroRuns(t *testing.T) {
	m := newCompactionChipModel(t)
	m.Compaction = CompactionFacts{
		Mode:        config.CompactionModeEnabled,
		TokensSaved: 4200,
		StoreSize:   5,
		Runs:        0,
	}
	if got := plainChip(m); got != "jev −4k·5" {
		t.Fatalf("chip = %q, want %q", got, "jev −4k·5")
	}
	info := ansi.Strip(m.compactionInfoText())
	if strings.Contains(info, "0runs") {
		t.Fatalf("info text = %q, must omit 0runs for admission-only savings", info)
	}
	if !strings.Contains(info, "jev enabled · −4k · 5 stored") {
		t.Fatalf("info text = %q, want %q", info, "jev enabled · −4k · 5 stored")
	}
}
