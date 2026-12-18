package tui

import (
	"context"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"late/internal/config"
	"late/internal/session"
)

// compactBusyRefusal is the exact sentence /jev-compact-context shows while an
// agent is busy. Pinned verbatim: it is the user-visible contract of the gate,
// and it names the two ways out (wait, or stop it).
const compactBusyRefusal = "cannot compact the conversation while an agent is running — wait for it to finish, or stop it first"

// busyGateFixture is an isolated model with a working Compactor and the focused
// agent parked in `state`. It builds its own state rather than reusing another
// fixture's so the busy/idle boundary is explicit here.
//
// The returned *int counts how many times the Compactor was actually invoked;
// the closure survives the by-value Update, so a dispatch that handed off a pass
// is observable after the fact.
func busyGateFixture(t *testing.T, state ValidationState) (Model, *int) {
	t.Helper()

	m := NewModel(&mockOrchestrator{}, nil, &config.Config{})
	m.SetSize(120, 40)

	runs := new(int)
	m.Compactor = func(context.Context) (session.CompactionReport, error) {
		*runs++
		return session.CompactionReport{TokensSaved: 25, SegmentsElided: 2}, nil
	}
	m.GetAgentState(m.Focused.ID()).State = state
	return m, runs
}

func stateLabel(state ValidationState) string {
	switch state {
	case StateIdle:
		return "idle"
	case StateThinking:
		return "thinking"
	case StateStreaming:
		return "streaming"
	case StateConfirmTool:
		return "confirm-tool"
	case StateConfirmSubagent:
		return "confirm-subagent"
	case StateStopping:
		return "stopping"
	case StateContextWarning:
		return "context-warning"
	}
	return "unknown"
}

// dispatchCompact presses Enter on a pre-filled "/jev-compact-context" input and
// returns the resulting model plus the tea.Cmd Update handed back.
func dispatchCompact(t *testing.T, m Model) (Model, tea.Cmd) {
	t.Helper()

	m.Input.SetValue("/jev-compact-context")
	updated, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	next, ok := updated.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want tui.Model", updated)
	}
	return next, cmd
}

// A compaction pass REWRITES the session's history, so it drops the frozen
// prompt-cache prefix and the next request is a full re-prefill. Dispatched
// while the orchestrator is parked inside a subagent, that miss is paid the
// moment the child returns. Every other history-rewriting entry point (/model,
// the rewind pickers) already refuses while an agent runs; this pins the same
// refusal for /jev-compact-context.
func TestJevCompactContextRefusedWhileAgentBusy(t *testing.T) {
	for _, state := range []ValidationState{
		StateThinking,
		StateStreaming,
		StateConfirmTool,
		StateConfirmSubagent,
		StateStopping,
	} {
		t.Run(stateLabel(state), func(t *testing.T) {
			m, runs := busyGateFixture(t, state)
			if !m.hasActiveAgent() {
				t.Fatalf("precondition: state %s must count as an active agent", stateLabel(state))
			}
			epochBefore := m.compactionEpoch

			next, cmd := dispatchCompact(t, m)

			// The refusal, verbatim, on the same mechanism as the /model picker's
			// busy refusal (ToastMessage + warning + a 3s auto-clear tick).
			if next.ToastMessage != compactBusyRefusal {
				t.Fatalf("ToastMessage = %q, want %q", next.ToastMessage, compactBusyRefusal)
			}
			if !next.ToastWarning {
				t.Error("the busy refusal must be shown as a warning toast")
			}
			if next.ToastExpireTime <= time.Now().UnixMilli()-1000 {
				t.Errorf("ToastExpireTime = %d, want a future expiry so the refusal is readable", next.ToastExpireTime)
			}
			// The toast refusal returns its auto-clear tick — that tick is the
			// result shape, and it is NOT the compaction pass. The epoch, the
			// guard and the run counter below are what prove no pass was handed off.
			if cmd == nil {
				t.Error("the refusal must still return the toast's auto-clear command")
			}

			// Nothing of a run was armed.
			if next.CompactionRunning {
				t.Error("the busy refusal must not arm the in-flight guard")
			}
			if next.compactionOwnerID != "" {
				t.Errorf("the busy refusal must not claim a run owner, got %q", next.compactionOwnerID)
			}
			if next.compactionEpoch != epochBefore {
				t.Errorf("compactionEpoch = %d, want it unchanged at %d — no pass was handed off", next.compactionEpoch, epochBefore)
			}
			if next.activeCompactionEpoch != 0 {
				t.Errorf("activeCompactionEpoch = %d, want 0 while no pass is in flight", next.activeCompactionEpoch)
			}
			if *runs != 0 {
				t.Errorf("Compactor invoked %d times, want 0", *runs)
			}
			// The status line must not claim a pass either.
			if got := next.GetAgentState(next.Focused.ID()).StatusText; got == "compacting context..." {
				t.Error("the refused dispatch must not set the focused agent's status to \"compacting context...\"")
			}
			// The command was consumed, not left in the input to be re-fired.
			if got := next.Input.Value(); got != "" {
				t.Errorf("Input.Value() = %q, want cleared", got)
			}
			if next.ShowAutocomplete || next.AutocompleteItems != nil {
				t.Error("the refusal must close autocomplete the way the command arm does")
			}
		})
	}
}

// The gate must refuse a busy agent and nothing else. StateContextWarning is the
// boundary case that matters: it is NOT an active agent (hasActiveAgent says so),
// it is precisely the state in which the user wants to compact, and gating on it
// would disable the command when it is most needed.
func TestJevCompactContextStillStartsWhenNoAgentIsBusy(t *testing.T) {
	for _, state := range []ValidationState{StateIdle, StateContextWarning} {
		t.Run(stateLabel(state), func(t *testing.T) {
			m, runs := busyGateFixture(t, state)
			if m.hasActiveAgent() {
				t.Fatalf("precondition: state %s must not count as an active agent", stateLabel(state))
			}

			next, cmd := dispatchCompact(t, m)

			if !next.CompactionRunning {
				t.Fatal("the idle dispatch must arm the in-flight guard")
			}
			if next.compactionOwnerID != m.Focused.ID() {
				t.Errorf("compactionOwnerID = %q, want %q", next.compactionOwnerID, m.Focused.ID())
			}
			if next.compactionEpoch == 0 || next.activeCompactionEpoch != next.compactionEpoch {
				t.Errorf("epoch/activeEpoch = %d/%d, want a stamped in-flight run", next.compactionEpoch, next.activeCompactionEpoch)
			}
			if next.ToastMessage == compactBusyRefusal {
				t.Fatal("an idle dispatch must not show the busy refusal")
			}
			if got := next.GetAgentState(next.Focused.ID()).StatusText; got != "compacting context..." {
				t.Errorf("StatusText = %q, want %q", got, "compacting context...")
			}
			if cmd == nil {
				t.Fatal("the idle dispatch must return the compaction command")
			}
			// Running what dispatch handed back must actually invoke the pass:
			// this is what stops a busy gate from silently disabling the command.
			// Update returns the arm's command batched with the widget tail
			// (update.go:1321), so the batch is flattened here rather than
			// assumed away.
			msgs := runCmdTree(t, cmd)
			var res compactionResultMsg
			found := false
			for _, msg := range msgs {
				if r, ok := msg.(compactionResultMsg); ok {
					res, found = r, true
				}
			}
			if !found {
				t.Fatalf("dispatch returned %T, which yields no tui.compactionResultMsg: %v", cmd, msgs)
			}
			if res.err != nil {
				t.Fatalf("compaction command failed: %v", res.err)
			}
			if *runs != 1 {
				t.Errorf("Compactor invoked %d times, want 1", *runs)
			}
		})
	}
}

// runCmdTree runs a command and, where it yields a tea.BatchMsg, each command
// inside it, returning every non-nil message. Nothing in this path sleeps: the
// only timed command the arm can produce is the refusal's auto-clear tick, and
// the busy case asserts on that command without running it.
func runCmdTree(t *testing.T, cmd tea.Cmd) []tea.Msg {
	t.Helper()

	if cmd == nil {
		return nil
	}
	msg := cmd()
	if msg == nil {
		return nil
	}
	if batch, ok := msg.(tea.BatchMsg); ok {
		var msgs []tea.Msg
		for _, inner := range batch {
			innerMsg := inner()
			if innerMsg == nil {
				continue
			}
			msgs = append(msgs, innerMsg)
		}
		return msgs
	}
	return []tea.Msg{msg}
}
