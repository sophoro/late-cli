package tui

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"late/internal/common"
	"late/internal/config"
)

// stallRootAndChild builds a root orchestrator with one coder child, focused on
// the root — the shape the cross-agent warnings exist for.
func stallRootAndChild(t *testing.T) (Model, *focusTestOrchestrator, *focusTestOrchestrator) {
	t.Helper()
	root := &focusTestOrchestrator{id: common.MainAgentID}
	child := &focusTestOrchestrator{id: "coder-subagent-0", parent: root}
	root.children = []common.Orchestrator{child}
	return newStatusBarModel(t, root), root, child
}

// sendStall pushes a common.StallEvent through the real Update path.
func sendStall(t *testing.T, m Model, ev common.StallEvent) Model {
	t.Helper()
	updated, _ := m.Update(OrchestratorEventMsg{Event: ev})
	out, ok := updated.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want Model", updated)
	}
	return out
}

// TestStallEventMarksTheChildWithoutChangingItsState is the core of the feature:
// the watchdog's notice has to be visible, and it must not pretend the agent
// ended. The three AppState fields carry the episode, the status text names it,
// and State is untouched — the child still occupies a slot, a tab and a busy
// animation.
func TestStallEventMarksTheChildWithoutChangingItsState(t *testing.T) {
	m, _, child := stallRootAndChild(t)

	m.GetAgentState(child.ID()).State = StateStreaming

	m = sendStall(t, m, common.StallEvent{ID: child.ID(), Quiet: 4 * time.Minute, Phase: "streaming", Stopped: true})

	s := m.GetAgentState(child.ID())
	if !s.Stalled {
		t.Fatal("Stalled = false after StallEvent")
	}
	if s.StalledQuiet != 4*time.Minute {
		t.Errorf("StalledQuiet = %v, want 4m", s.StalledQuiet)
	}
	if s.StalledPhase != "streaming" {
		t.Errorf("StalledPhase = %q, want %q", s.StalledPhase, "streaming")
	}
	if s.State != StateStreaming {
		t.Errorf("State = %v after a stall notice, want it left at %v: a quiet child is still a live child and still holds its slot", s.State, StateStreaming)
	}
	if s.StatusText != "quiet 4m (streaming)" {
		t.Errorf("StatusText = %q, want %q", s.StatusText, "quiet 4m (streaming)")
	}
}

// TestStallStatusTextIsCompactAndOmitsAMissingPhase pins the two rendering rules
// of the stall's status text: the duration is shortened (it is a threshold
// crossing read at the watchdog's tick, so padding it to the second would
// advertise precision it does not have) and a phase the watchdog did not report
// never prints as an empty parenthesis.
func TestStallStatusTextIsCompactAndOmitsAMissingPhase(t *testing.T) {
	m, _, child := stallRootAndChild(t)

	m = sendStall(t, m, common.StallEvent{ID: child.ID(), Quiet: 2*time.Hour + 5*time.Minute, Phase: "tool bash"})
	if got := m.GetAgentState(child.ID()).StatusText; got != "quiet 2h05m (tool bash)" {
		t.Errorf("StatusText = %q, want %q", got, "quiet 2h05m (tool bash)")
	}

	m = sendStall(t, m, common.StallEvent{ID: child.ID(), Quiet: 30 * time.Second})
	if got := m.GetAgentState(child.ID()).StatusText; got != "quiet 30s" {
		t.Errorf("StatusText = %q, want %q with no empty parens", got, "quiet 30s")
	}
}

func TestStallDuration(t *testing.T) {
	cases := []struct {
		in   time.Duration
		want string
	}{
		{0, "0s"},
		{45 * time.Second, "45s"},
		{59 * time.Second, "59s"},
		{60 * time.Second, "1m"},
		{4 * time.Minute, "4m"},
		{90 * time.Second, "1m30s"},
		{2 * time.Hour, "2h"},
		{2*time.Hour + 5*time.Minute, "2h05m"},
		{-30 * time.Second, "0s"},
	}
	for _, tc := range cases {
		if got := stallDuration(tc.in); got != tc.want {
			t.Errorf("stallDuration(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestContentEventClearsStall: the notice describes a silence that has broken.
// Leaving it set would keep calling a working agent quiet, so the next thing the
// agent produces — including prompt-evaluation progress, which is the provider
// visibly working — clears the markers and the "quiet …" line.
func TestContentEventClearsStall(t *testing.T) {
	m, root, child := stallRootAndChild(t)

	m.GetAgentState(child.ID()).State = StateStreaming
	m = sendStall(t, m, common.StallEvent{ID: child.ID(), Quiet: 4 * time.Minute, Phase: "streaming"})

	// Another agent speaking is not this agent's sign of life.
	updated, _ := m.Update(OrchestratorEventMsg{Event: common.ContentEvent{ID: root.ID(), Content: "parent chatter"}})
	m = updated.(Model)
	if !m.GetAgentState(child.ID()).Stalled {
		t.Fatal("another agent's content cleared this child's stall")
	}

	updated, _ = m.Update(OrchestratorEventMsg{Event: common.ContentEvent{ID: child.ID(), Content: "still here"}})
	m = updated.(Model)

	s := m.GetAgentState(child.ID())
	if s.Stalled {
		t.Fatal("Stalled still set after the agent produced content")
	}
	if s.StalledQuiet != 0 || s.StalledPhase != "" {
		t.Errorf("stall details linger (quiet=%v phase=%q), want them cleared with the marker", s.StalledQuiet, s.StalledPhase)
	}
	if strings.HasPrefix(s.StatusText, "quiet ") {
		t.Errorf("StatusText = %q, want the stall line gone once the agent is talking again", s.StatusText)
	}
	if s.State != StateStreaming {
		t.Errorf("State = %v, want %v", s.State, StateStreaming)
	}
}

// TestTerminalStatusEventClearsStall covers the other exit: once the child's
// turn has ended — finished, failed or simply idle — "quiet" is no longer the
// interesting fact about it, and a stale stall marker would keep counting it in
// the info bar's "N stalled" for the rest of the session.
func TestTerminalStatusEventClearsStall(t *testing.T) {
	for _, status := range []string{"idle", "closed", "error"} {
		t.Run(status, func(t *testing.T) {
			m, _, child := stallRootAndChild(t)

			m.GetAgentState(child.ID()).State = StateStreaming
			m = sendStall(t, m, common.StallEvent{ID: child.ID(), Quiet: 4 * time.Minute, Phase: "streaming"})
			if !m.GetAgentState(child.ID()).Stalled {
				t.Fatal("setup: the stall marker was not set")
			}

			ev := common.StatusEvent{ID: child.ID(), Status: status}
			if status == "error" {
				ev.Error = errors.New("provider went away")
			}
			updated, _ := m.Update(OrchestratorEventMsg{Event: ev})
			m = updated.(Model)

			s := m.GetAgentState(child.ID())
			if s.Stalled {
				t.Fatalf("Stalled still set after the terminal %q status", status)
			}
			if s.StalledQuiet != 0 || s.StalledPhase != "" {
				t.Errorf("stall details linger (quiet=%v phase=%q) after %q", s.StalledQuiet, s.StalledPhase, status)
			}
			if strings.HasPrefix(s.StatusText, "quiet ") {
				t.Errorf("StatusText = %q after %q, want the stall line replaced", s.StatusText, status)
			}
			if _, _, stalled := m.runningSubagents(); stalled != 0 {
				t.Errorf("the info bar would still count %d stalled after %q", stalled, status)
			}
		})
	}
}

// TestInfoBarAppendsStalledCountOnlyWhenNonZero pins the whole point of the row
// change: a stalled child is visible, and a session without one is rendered
// byte for byte as it was before — including the string infobar_test.go pins.
func TestInfoBarAppendsStalledCountOnlyWhenNonZero(t *testing.T) {
	cfg := &config.Config{
		Models:      []config.ModelSetting{{ID: "provider-a", URL: "https://a.example/v1", Key: "k", Model: "gpt-test"}},
		AgentModels: map[string]string{"researcher": "provider-a"},
	}
	m := NewModel(&mockOrchestrator{}, nil, cfg)
	m.ShowInfoBar = true
	m.Width = 160
	m.ModelName = "fallback-model"
	m.PermissionMode = config.PermissionModeAskForUserApproval
	m.Focused = &typedOrchestrator{mockOrchestrator{}, "researcher-subagent-0"}

	m.GetAgentState("researcher-subagent-0").State = StateStreaming
	m.GetAgentState("coder-subagent-1").State = StateThinking
	m.GetAgentState("coder-subagent-2").State = StateConfirmTool

	cleanStyled := m.infoBarView()
	clean := ansi.Strip(cleanStyled)
	if !strings.Contains(clean, "subagents 2 running, 1 awaiting approval") {
		t.Fatalf("expected the pinned subagents segment in %q", clean)
	}
	if strings.Contains(clean, "stalled") {
		t.Fatalf("the stalled tail must never print with nothing stalled: %q", clean)
	}

	m.GetAgentState("coder-subagent-1").Stalled = true
	m.GetAgentState("coder-subagent-1").StalledQuiet = 4 * time.Minute
	m.GetAgentState("coder-subagent-1").StalledPhase = "streaming"
	withStall := ansi.Strip(m.infoBarView())
	if !strings.Contains(withStall, "subagents 2 running, 1 awaiting approval, 1 stalled") {
		t.Errorf("expected \", 1 stalled\" appended to the segment, got %q", withStall)
	}

	// The stalled tail never prints at zero — including after the stall clears,
	// when the row must be indistinguishable from a session that never stalled.
	m.GetAgentState("coder-subagent-1").clearStall()
	if gotStyled, got := m.infoBarView(), ansi.Strip(m.infoBarView()); gotStyled != cleanStyled || got != clean {
		t.Errorf("info bar is not byte-identical once nothing is stalled:\n before %q\n  after %q", cleanStyled, gotStyled)
	}
}

// TestInfoBarCountsAStalledChildThatIsNotRunning: the count is read from the
// marker, not from State, so a child the watchdog stopped is still reported
// even in the moment its state has already settled.
func TestInfoBarCountsAStalledChildThatIsNotRunning(t *testing.T) {
	m := NewModel(&mockOrchestrator{}, nil, &config.Config{})
	m.ShowInfoBar = true
	m.Width = 160
	m.Focused = &typedOrchestrator{mockOrchestrator{}, common.MainAgentID}

	m.GetAgentState("coder-subagent-0").State = StateIdle
	m.GetAgentState("coder-subagent-0").Stalled = true

	plain := ansi.Strip(m.infoBarView())
	if !strings.Contains(plain, "subagents 1 stalled") {
		t.Errorf("expected the stalled-only segment, got %q", plain)
	}
}

// TestStallWarningLineNamesANonFocusedChild is the visibility half: a stalled
// child used to look exactly like a busy one, so row 1 has to name it, say how
// long it has been silent and what it was stuck on — and say how to get there,
// in the same shape as the approval warning beside it.
func TestStallWarningLineNamesANonFocusedChild(t *testing.T) {
	m, _, child := stallRootAndChild(t)

	if plain := ansi.Strip(m.statusBarView()); strings.Contains(plain, "quiet for") {
		t.Errorf("the warning must not appear with nothing stalled: %q", plain)
	}

	m.GetAgentState(child.ID()).State = StateStreaming
	m = sendStall(t, m, common.StallEvent{ID: child.ID(), Quiet: 4 * time.Minute, Phase: "streaming"})

	plain := ansi.Strip(m.statusBarView())
	if !strings.Contains(plain, "⚠ coder #0 quiet for 4m (streaming) · tab to switch") {
		t.Errorf("expected the stalled-child warning naming the subagent, got %q", plain)
	}
	// It is a warning, not a routine status: same style as the approval line.
	if !strings.Contains(m.statusBarView(), statusWarningStyle.Render("⚠ coder #0 quiet for 4m (streaming) · tab to switch")) {
		t.Error("the stalled warning should be rendered with the warning style used by the approval line")
	}
}

// TestStallWarningLineSuppressedForTheFocusedAgent: the focused agent already
// says "quiet 4m (streaming)" in its own status row, and "tab to switch" would
// point at the tab the reader is on.
func TestStallWarningLineSuppressedForTheFocusedAgent(t *testing.T) {
	m, _, child := stallRootAndChild(t)

	m.GetAgentState(child.ID()).State = StateStreaming
	m = sendStall(t, m, common.StallEvent{ID: child.ID(), Quiet: 4 * time.Minute, Phase: "streaming"})
	m.Focused = child

	plain := ansi.Strip(m.statusBarView())
	if strings.Contains(plain, "· tab to switch") {
		t.Errorf("the cross-agent warning must not show for the focused agent: %q", plain)
	}
	if !strings.Contains(plain, "quiet 4m (streaming)") {
		t.Errorf("the focused agent's own status row should still carry the stall: %q", plain)
	}
}

// TestStallWarningLineNeverNamesTheRoot: the root agent's own stream has no
// watchdog in this build (stopping the root's turn needs a user gesture), and a
// root marker — from a stale event or a stray push — must not invent advice to
// tab to the agent already on screen.
func TestStallWarningLineNeverNamesTheRoot(t *testing.T) {
	m, root, _ := stallRootAndChild(t)

	m.GetAgentState(root.ID()).Stalled = true
	m.GetAgentState(root.ID()).StalledQuiet = 3 * time.Minute
	m.GetAgentState(root.ID()).StalledPhase = "thinking"

	if plain := ansi.Strip(m.statusBarView()); strings.Contains(plain, "quiet for") {
		t.Errorf("the root agent must never be reported as a stalled child: %q", plain)
	}
	if id := m.otherAgentStalled(); id != "" {
		t.Errorf("otherAgentStalled() = %q, want %q for a stalled root", id, "")
	}
}

// TestStallWarningTextShape keeps the composed string pinned independently of
// the bar's layout math, so a glyph or separator change fails here rather than
// silently reflowing row 1.
func TestStallWarningTextShape(t *testing.T) {
	if got, want := stallWarningText("coder-subagent-0", 4*time.Minute, "streaming"), "⚠ coder #0 quiet for 4m (streaming) · tab to switch"; got != want {
		t.Errorf("stallWarningText = %q, want %q", got, want)
	}
	if got, want := stallWarningText("researcher-subagent-12", 90*time.Second, ""), "⚠ researcher #12 quiet for 1m30s · tab to switch"; got != want {
		t.Errorf("stallWarningText = %q, want %q (no empty parens)", got, want)
	}
}
