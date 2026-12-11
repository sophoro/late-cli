package tui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"late/internal/client"
	"late/internal/common"
	"late/internal/config"
	"late/internal/session"
)

// pressTab drives the real focus-cycling key handler (case "tab" in update.go)
// instead of assigning m.Focused, so the assertions below cover the handler's
// own bookkeeping too — and, because Update has a VALUE receiver, the result is
// reassigned rather than discarded.
func pressTab(t *testing.T, m Model) Model {
	t.Helper()
	updated, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	next, ok := updated.(Model)
	if !ok {
		t.Fatalf("tab Update returned %T, want tui.Model", updated)
	}
	return next
}

// Tab-switching is the user-visible moment where the two scopes in line 3 are
// easiest to mix up. Mode, backend health, the threshold and every counter
// describe one pipeline and one record store, so they must read identically on
// every tab; the in-flight badge, the disarm badge and the /expand affordance
// belong to ONE agent's session, so they must follow m.Focused. A freshly
// spawned subagent inherits nothing: the orchestrator's disarmed auto-compaction
// trigger is a fact about the orchestrator's own context window, and showing it
// on the subagent's tab would tell the user that tab is out of room when it is
// empty — and would hide the "jev enabled" reading they need to trust there.
// The reverse half matters just as much: tabbing away and back must not lose the
// orchestrator's own state either — and the state re-checked on the way back is
// BOTH per-agent badges, so a run is armed here rather than leaving the
// in-flight badge asserted only by absence.
func TestTabSwitchRerendersPerAgentCompactionState(t *testing.T) {
	root := &focusTestOrchestrator{id: common.MainAgentID}
	child := &focusTestOrchestrator{id: "coder-subagent-0", parent: root}
	root.children = []common.Orchestrator{child}

	m := newStatusBarModel(t, root)
	m.ShowInfoBar = true
	m.Width = 120
	m.Compactor = okRunner(session.CompactionReport{})
	m.JevAutocompact = true
	m.JevAutocompactPercent = 90
	m.Compaction = CompactionFacts{Mode: config.CompactionModeEnabled}

	m.GetAgentState(root.ID()).AutocompactDisarmed = true

	if got := plainCompactionBar(m); !strings.Contains(got, "jev ⚠ disarmed") {
		t.Fatalf("the root's own disarmed trigger must badge the root tab: %q", got)
	}

	// Arm a run owned by the ROOT before the first tab switch. Without a run in
	// flight the "compacting" half of the leak check below could never fail, and
	// the round trip would only prove the disarm badge survives it.
	m.beginCompactionRun(root.ID())
	// Deliberate, and the reason the disarm assertion moves below: the badge
	// switch is FIRST-MATCH-WINS, so while a pass is in flight the in-flight
	// badge occupies the slot and "jev ⚠ disarmed" is not rendered even though
	// the root's trigger is still disarmed. Pinning that here means a later
	// reader cannot mistake the missing disarm badge for a leak — and the
	// subagent's silence below is measured against a bar that really does carry
	// a run badge somewhere.
	if got := plainCompactionBar(m); !strings.Contains(got, "jev compacting…") {
		t.Fatalf("the run's own tab must show the in-flight badge: %q", got)
	} else if strings.Contains(got, "disarmed") {
		t.Fatalf("the in-flight badge must replace the disarm badge on the owner's tab, not stack with it: %q", got)
	}

	m = pressTab(t, m)
	if m.Focused.ID() != child.ID() {
		t.Fatalf("tab must move focus to the subagent, got %q", m.Focused.ID())
	}
	got := plainCompactionBar(m)
	if !strings.Contains(got, "jev enabled") {
		t.Fatalf("a fresh subagent tab must read its own healthy state: %q", got)
	}
	// The in-flight half is the one that used to be vacuous: the root's pass is
	// running RIGHT NOW, so this tab has to prove it does not advertise a pass
	// that belongs to the orchestrator.
	for _, leaked := range []string{"disarmed", "compacting"} {
		if strings.Contains(got, leaked) {
			t.Errorf("subagent tab leaked the orchestrator's %q state: %q", leaked, got)
		}
	}

	m = pressTab(t, m)
	if m.Focused.ID() != root.ID() {
		t.Fatalf("tab must cycle back to the root, got %q", m.Focused.ID())
	}
	// The run is still in flight across the round trip: the owner's badge comes
	// back, which is only possible because focus is a lookup key and never the
	// run's identity.
	if got = plainCompactionBar(m); !strings.Contains(got, "jev compacting…") {
		t.Fatalf("tabbing away and back must not lose the root's in-flight badge: %q", got)
	}

	// End the run so the badge slot is free again, then re-check the OTHER
	// per-agent badge through the same round trip: the root's disarm must still
	// be there, and the subagent must still have nothing to report.
	m.endCompactionRun()
	if m.CompactionRunning || m.compactionOwnerID != "" {
		t.Fatalf("endCompactionRun must clear the guard and the owner together, got %v/%q", m.CompactionRunning, m.compactionOwnerID)
	}
	if got = plainCompactionBar(m); !strings.Contains(got, "jev ⚠ disarmed") {
		t.Fatalf("tabbing away and back must not lose the root's own disarm: %q", got)
	}

	m = pressTab(t, m)
	got = plainCompactionBar(m)
	if !strings.Contains(got, "jev enabled") {
		t.Fatalf("a fresh subagent tab must read its own healthy state: %q", got)
	}
	for _, leaked := range []string{"disarmed", "compacting"} {
		if strings.Contains(got, leaked) {
			t.Errorf("subagent tab leaked the orchestrator's %q state: %q", leaked, got)
		}
	}
}

// A compaction notice carries the id of the agent whose history it elided, and
// the /expand affordance it refreshes is derived from that same agent's
// transcript — never from m.Focused, because the notice arrives on the
// executor's goroutine while the user may be looking at any tab at all. The
// failure this pins is cross-agent clobbering: a root pass writing the root's
// pointer list into the focused subagent's state would advertise an /expand
// target that is not in that transcript, and would overwrite the subagent's own
// affordance with it. Both directions are checked, and the child's hint is
// compared against the exact text captured before the root's notice landed.
func TestCompactionNoticeRoutesExpandHintToItsAgent(t *testing.T) {
	root := &focusTestOrchestrator{id: common.MainAgentID}
	child := &focusTestOrchestrator{id: "coder-subagent-0", parent: root}
	root.children = []common.Orchestrator{child}
	// Distinct pointers per transcript, so a hint can be attributed to its owner.
	root.history = []client.ChatMessage{{Role: "assistant", Content: client.TextContent(expandPointer(t, expandTestID))}}
	child.history = []client.ChatMessage{{Role: "assistant", Content: client.TextContent(expandPointer(t, expandTestOther))}}

	m := newStatusBarModel(t, root)
	m.ShowInfoBar = true
	m.Width = 120
	m.Compactor = okRunner(session.CompactionReport{})
	m.JevAutocompact = true
	m.JevAutocompactPercent = 90
	m.Compaction = CompactionFacts{Mode: config.CompactionModeEnabled}

	m.Focused = child
	// compactionNoticeTarget deliberately does NOT create an AppState (a notice
	// for a torn-down agent must be dropped, not resurrected), so both targets
	// have to exist before their notices are sent.
	m.GetAgentState(child.ID())
	m.GetAgentState(root.ID())

	sendNotice := func(m Model, agentID string) Model {
		t.Helper()
		updated, _ := m.Update(CompactionNoticeMsg{
			Notice: common.CompactionNotice{AgentID: agentID, Kind: common.CompactionNoticeElide, TokensSaved: 12},
			At:     time.Now().Format(time.RFC3339),
		})
		next, ok := updated.(Model)
		if !ok {
			t.Fatalf("notice Update returned %T, want tui.Model", updated)
		}
		return next
	}

	m = sendNotice(m, child.ID())

	childHint := m.AgentStates[child.ID()].ExpandHint
	if childHint == "" || !strings.Contains(childHint, "/expand") {
		t.Fatalf("the elided agent's own tab must gain its /expand affordance, got %q", childHint)
	}
	if got := m.AgentStates[root.ID()].ExpandHint; got != "" {
		t.Fatalf("a subagent's pass must not write the root's affordance: %q", got)
	}

	// The mirror notice, routed by an empty id (the root), while the CHILD is
	// still the focused tab.
	m = sendNotice(m, "")

	rootHint := m.AgentStates[root.ID()].ExpandHint
	if rootHint == "" || !strings.Contains(rootHint, expandTestID) {
		t.Fatalf("the root's notice must name the root's own pointer, got %q", rootHint)
	}
	if got := m.AgentStates[child.ID()].ExpandHint; got != childHint {
		t.Errorf("a notice about one agent must never rewrite another agent's affordance: child hint changed from %q to %q", childHint, got)
	}
}

// /new resets every agent's JEV bookkeeping, not just the focused agent's. The
// pointers an /expand hint advertises live in session history, and /new drops
// all of it, so a hint left behind on ANY tab would keep offering to restore
// output the conversation no longer references — and a disarmed trigger left
// behind would keep auto-compaction off for a session that starts with an empty
// context. Both per-agent flags are asserted for both agents, so the clear loop
// cannot regress to clearing only m.Focused or only the root.
func TestNewConversationClearsPerAgentExpandHint(t *testing.T) {
	root := &focusTestOrchestrator{id: common.MainAgentID}
	child := &focusTestOrchestrator{id: "coder-subagent-0", parent: root}
	root.children = []common.Orchestrator{child}

	m := newStatusBarModel(t, root)
	m.ShowInfoBar = true
	m.Width = 120

	for _, o := range []common.Orchestrator{root, child} {
		s := m.GetAgentState(o.ID())
		s.ExpandHint = "3 archived runs · /expand to list them"
		s.AutocompactDisarmed = true
	}

	m.Input.SetValue("/new")
	m = pressEnter(t, m)

	for _, o := range []common.Orchestrator{root, child} {
		s := m.AgentStates[o.ID()]
		if s == nil {
			t.Fatalf("agent %q lost its state across /new", o.ID())
		}
		if s.ExpandHint != "" {
			t.Errorf("%q still advertises /expand after /new: %q", o.ID(), s.ExpandHint)
		}
		if s.AutocompactDisarmed {
			t.Errorf("%q must be re-armed by /new", o.ID())
		}
	}
}

// The badge only means anything if it lands on the tab whose dispatch caused
// the pass, so WHICH id a run records as its owner is a decision, not a detail
// — and it is a different decision per dispatch site, for a real reason:
//
//   - /jev-compact-context is something the user asked for ON A TAB, so the run
//     belongs to the focused agent (update.go: beginCompactionRun(m.Focused.ID())).
//     A run that ignored focus would badge the root for a pass the user started
//     while looking at a subagent, and leave the tab they pressed Enter on
//     silent.
//   - jev-autocompact and the 413 payload-recovery trigger are both reactions to
//     the ROOT's usage and the ROOT's request, and the pass rewrites the root
//     session, so both must belong to the root (beginCompactionRun(m.Root.ID()))
//     even while a subagent is focused. Attributing them to the focused tab
//     would blame a subagent for the orchestrator's full context window — and
//     would put the "compacting…" badge on a tab that is not being rewritten.
//
// Reading only the badge would pin none of this (a swap of m.Focused.ID() and
// m.Root.ID() at these three sites would keep every other test green), so the
// owner field itself is asserted here, and the rendered tab is asserted along
// with it.
func TestCompactionRunOwnerFollowsTheDispatchingAgent(t *testing.T) {
	// A healthy enabled pipeline focused on a SUBAGENT: the per-agent badge is
	// decided by the run's owner alone, and the fixture's 100-token mock window
	// is what the auto-compact threshold is a percentage of.
	setup := func(t *testing.T) (Model, *focusTestOrchestrator, *focusTestOrchestrator) {
		t.Helper()
		root := &focusTestOrchestrator{id: common.MainAgentID}
		child := &focusTestOrchestrator{id: "coder-subagent-0", parent: root}
		root.children = []common.Orchestrator{child}

		m := newStatusBarModel(t, root)
		m.ShowInfoBar = true
		m.Width = 120
		m.Compactor = okRunner(session.CompactionReport{})
		m.JevAutocompact = true
		m.JevAutocompactPercent = 90
		m.Compaction = CompactionFacts{Mode: config.CompactionModeEnabled}
		m.Focused = child
		return m, root, child
	}

	t.Run("manual dispatch belongs to the focused subagent", func(t *testing.T) {
		m, root, child := setup(t)

		m.Input.SetValue("/jev-compact-context")
		updated, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		next, ok := updated.(Model)
		if !ok {
			t.Fatalf("dispatch Update returned %T, want tui.Model", updated)
		}
		// The run must still be handed off to a command: an owner recorded for a
		// pass that never ran would badge a tab forever.
		if cmd == nil {
			t.Fatal("dispatch must return the compaction command")
		}
		if !next.CompactionRunning {
			t.Fatal("dispatch must arm the in-flight guard")
		}
		if next.compactionOwnerID != child.ID() {
			t.Fatalf("a pass started on the subagent tab must be owned by that tab, got %q, want %q", next.compactionOwnerID, child.ID())
		}
		if got := plainCompactionBar(next); !strings.Contains(got, "jev compacting…") {
			t.Fatalf("the dispatching tab must show its own in-flight badge: %q", got)
		}
		// And the badge must NOT also appear on the root: one run, one tab.
		next.Focused = root
		if got := plainCompactionBar(next); strings.Contains(got, "compacting") {
			t.Fatalf("a subagent's pass must not badge the root tab: %q", got)
		}

		next.endCompactionRun()
	})

	t.Run("the auto-compact trigger belongs to the root", func(t *testing.T) {
		m, root, child := setup(t)
		if m.Focused.ID() != child.ID() {
			t.Fatalf("precondition: a subagent must be the focused tab, got %q", m.Focused.ID())
		}

		// Push the ROOT's usage over 90% of its 100-token window — the trigger's
		// own usage source — while a subagent is the focused tab.
		rootState := m.GetAgentState(root.ID())
		rootState.CumulativeTokenCount = 95
		if cmd := m.maybeJevAutoCompact(rootState); cmd == nil {
			t.Fatal("precondition: crossing the configured percent must fire the trigger")
		}
		if !m.CompactionRunning {
			t.Fatal("firing must arm the in-flight guard")
		}
		if m.compactionOwnerID != root.ID() {
			t.Fatalf("the trigger rewrites the root's session, so the run must be owned by the root, got %q", m.compactionOwnerID)
		}
		// The focused subagent must stay silent: its own context is not what is
		// being compacted.
		if got := plainCompactionBar(m); strings.Contains(got, "compacting") {
			t.Fatalf("a root-triggered pass must not badge the focused subagent tab: %q", got)
		}
		m.Focused = root
		if got := plainCompactionBar(m); !strings.Contains(got, "jev compacting…") {
			t.Fatalf("the root tab must carry its own trigger's badge: %q", got)
		}

		m.endCompactionRun()
		if got := plainCompactionBar(m); strings.Contains(got, "compacting") {
			t.Fatalf("an auto pass that has ended must badge no tab at all, root included: %q", got)
		}
	})

	t.Run("the 413 payload-recovery trigger belongs to the root", func(t *testing.T) {
		m, root, _ := setup(t)
		// Recovery is inert unless compaction can actually shrink history.
		m.CompactionApplies = true

		rootState := m.GetAgentState(root.ID())
		if cmd := m.maybePayloadRecoveryCompaction(rootState); cmd == nil {
			t.Fatal("precondition: a 413 must fire one recovery pass")
		}
		if m.compactionOwnerID != root.ID() {
			t.Fatalf("a rejected root request must be recovered on the root's tab, got owner %q", m.compactionOwnerID)
		}
		// Focus is still the subagent, and it must not wear the root's recovery.
		if got := plainCompactionBar(m); strings.Contains(got, "compacting") {
			t.Fatalf("payload recovery must not badge the focused subagent tab: %q", got)
		}

		m.endCompactionRun()
	})
}

// The bar's per-agent lookup is a render path, and the render path must not
// write: buildScreen has a VALUE receiver but shares m.AgentStates, so a
// GetAgentState call anywhere inside View inserts an entry into the live model
// (before the fix the bar read m.GetAgentState(m.Root.ID()), which resurrected
// state as a side effect of drawing a frame). Three things depend on that
// purity: a torn-down subagent's state must not come back to life every frame
// and be repainted from stale values; View must stay safe against state the
// Update goroutine deliberately dropped (the same reason
// compactionNoticeTarget refuses to create states); and drawing must not change
// what the NEXT frame reads. So the entry count is asserted before and after
// every render-path call, with the child never touched by the test — the entry
// the fix would create is exactly the one being counted.
func TestCompactionBarDoesNotCreateAgentStates(t *testing.T) {
	root := &focusTestOrchestrator{id: common.MainAgentID}
	child := &focusTestOrchestrator{id: "coder-subagent-0", parent: root}
	root.children = []common.Orchestrator{child}

	m := newStatusBarModel(t, root)
	m.ShowInfoBar = true
	m.Width = 120
	m.Compactor = okRunner(session.CompactionReport{})
	m.JevAutocompact = true
	m.JevAutocompactPercent = 90
	m.Compaction = CompactionFacts{Mode: config.CompactionModeEnabled}

	// The child's state is deliberately NEVER touched, and the run is owned by
	// the ROOT while the CHILD is focused: the lookup then has every reason to
	// want a state for each of the two ids it resolves.
	m.Focused = child
	m.beginCompactionRun(root.ID())

	if _, ok := m.AgentStates[child.ID()]; ok {
		t.Fatal("precondition: the subagent must start with no AppState entry")
	}
	before := len(m.AgentStates)

	// The whole render path, then the two helpers it goes through, called
	// directly so a future refactor cannot move the insert out of the counted
	// window.
	if got := plainCompactionBar(m); !strings.Contains(got, "jev enabled") {
		t.Fatalf("the subagent tab must read its own healthy state while the root's run is in flight: %q", got)
	}
	if got := m.compactionViewFor(child.ID()); got.Running || got.Disarmed || got.ExpandHint != "" {
		t.Errorf("a run owned by the root must leave the child's view entirely empty, got %+v", got)
	}
	if got := m.compactionRunAgentID(); got != root.ID() {
		t.Errorf("compactionRunAgentID() = %q, want the run's owner %q", got, root.ID())
	}
	// The owner's own render too: the root lookup is the one that used to call
	// GetAgentState unconditionally.
	m.Focused = root
	if got := plainCompactionBar(m); !strings.Contains(got, "jev compacting…") {
		t.Fatalf("the root tab must show its own in-flight badge: %q", got)
	}

	if got := len(m.AgentStates); got != before {
		t.Errorf("the render path created %d AppState entries (was %d, now %d): View must read m.AgentStates directly", got-before, before, got)
	}
	if _, ok := m.AgentStates[child.ID()]; ok {
		t.Errorf("drawing the subagent's tab resurrected its AppState; a torn-down agent must stay out of the map")
	}
}

// The in-flight guard and the display owner are a pair, and the result handler
// is where the pair is un-armed (endCompactionRun). Clearing only
// CompactionRunning would leave compactionOwnerID pointing at a finished run,
// and every later lookup that consults the owner — the badge fallback included
// — would read a pass that is over. Asserting the guard alone cannot catch
// that: this test asserts the field itself, plus the rendered consequence on
// BOTH tabs.
func TestCompactionResultClearsTheRunOwner(t *testing.T) {
	root := &focusTestOrchestrator{id: common.MainAgentID}
	child := &focusTestOrchestrator{id: "coder-subagent-0", parent: root}
	root.children = []common.Orchestrator{child}

	m := newStatusBarModel(t, root)
	m.ShowInfoBar = true
	m.Width = 120
	m.Compactor = okRunner(session.CompactionReport{})
	m.JevAutocompact = true
	m.JevAutocompactPercent = 90
	m.Compaction = CompactionFacts{Mode: config.CompactionModeEnabled}
	m.Focused = child

	// A real run owned by the subagent, so the badge is provably up before the
	// result lands — and the tab that ends up showing the completion status is
	// not the root, which is the case a stale owner would otherwise keep painting.
	m.beginCompactionRun(child.ID())
	if got := plainCompactionBar(m); !strings.Contains(got, "jev compacting…") {
		t.Fatalf("precondition: the owner's tab must show the badge before the result: %q", got)
	}

	// The completed pass, delivered exactly as the pipeline delivers it (epoch
	// 0, an applied report that clears the cache-economics floor).
	updated, _ := m.Update(compactionResultMsg{report: session.CompactionReport{
		TokensSaved: 40, SegmentsElided: 3, MessagesScored: 4, MessagesScanned: 4,
	}})
	next, ok := updated.(Model)
	if !ok {
		t.Fatalf("result Update returned %T, want tui.Model", updated)
	}
	if next.CompactionRunning {
		t.Fatal("the result message must clear the in-flight guard")
	}
	if next.compactionOwnerID != "" {
		t.Errorf("the result message must clear the run's display owner too, got %q — a stale owner keeps painting a badge for a pass that is over", next.compactionOwnerID)
	}
	// Both tabs, because a lingering owner could name either one.
	for _, o := range []common.Orchestrator{root, child} {
		next.Focused = o
		if got := plainCompactionBar(next); strings.Contains(got, "compacting") {
			t.Errorf("a completed run must leave no badge on %q: %q", o.ID(), got)
		}
	}
}
