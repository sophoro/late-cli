package tui

import (
	"context"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"late/internal/common"
	"late/internal/config"
	"late/internal/orchestrator"
	"late/internal/session"
)

// This file owns Ctrl+C — the exit key a user reaches for to STOP and the key
// they fat-finger while typing. update.go's global handler splits those two
// meanings: the FIRST press cancels an in-flight compaction (INV-GO-01) and
// arms, the SECOND press inside quitArmWindow leaves the session.
//
// ctrl_d_test.go pins the sibling gesture and supplies the fixtures and helpers
// reused here (newViewportBenchmarkModel, ctrlCKeyMsg, ctrlDKeyMsg, and
// hasQuitMsg — which unwraps tea.BatchMsg because update() hands every return
// command through present()). The compaction-staging case borrows PB-02's
// technique from tui_compaction_race_adversarial_test.go: a Compactor stub that
// closes a channel when it is entered and another when its ctx is done, so the
// cancel is observable rather than inferred.
//
// The scope boundary these tests guard: the gesture is Ctrl+C's ONLY. /quit
// stays one press, the esc-confirm `y` stays one press, `late config`'s menu
// stays one press (that program lives in cmd/late and has its own suite), and
// stopping a stream stays Esc/Ctrl+G's job.

// armWindowCheck is the timing tolerance ctrl_d_test.go uses for the 2s window;
// sharing the numbers keeps the two gestures' pins honest about sharing one
// constant in state.go.
const armWindowTolerance = 100

// requireCtrlCArmed asserts the model is in the armed-and-toast state press one
// must produce: an arm ~2s out, the exit hint as a WARNING toast (Ctrl+C arms
// with a draft in the box, so it wears the risk colour), and the toast's own
// expiry matching the arm.
func requireCtrlCArmed(t *testing.T, m Model, before int64) {
	t.Helper()
	if m.QuitArmedUntil < before+2000-armWindowTolerance || m.QuitArmedUntil > before+2500 {
		t.Fatalf("QuitArmedUntil = %d, want ~2000ms after %d", m.QuitArmedUntil, before)
	}
	if m.ToastMessage != "Press Ctrl+C again to exit" {
		t.Fatalf("ToastMessage = %q, want %q", m.ToastMessage, "Press Ctrl+C again to exit")
	}
	if !m.ToastWarning {
		t.Error("ToastWarning = false, want true: the Ctrl+C arm is the one that can cost a draft")
	}
	if m.ToastExpireTime < before+2000-armWindowTolerance || m.ToastExpireTime > before+2500 {
		t.Errorf("ToastExpireTime = %d, want ~2000ms after %d (the hint must outlive no part of the window)", m.ToastExpireTime, before)
	}
}

// cancelSpyOrchestrator exists because mockOrchestrator.Cancel is a no-op, which
// makes "press one did not stop the stream" unassertable. interruptFocusedAgent
// — the Esc/Ctrl+G path — is the only thing in the exit-key neighbourhood that
// calls m.Focused.Cancel(), so counting calls there is exactly the question.
type cancelSpyOrchestrator struct {
	mockOrchestrator
	cancels int
}

func (o *cancelSpyOrchestrator) Cancel() { o.cancels++ }

// newCtrlCCancelSpyModel is newViewportBenchmarkModel with the Cancel spy wired
// in as the focused orchestrator, so a test can tell "armed" from "interrupted".
func newCtrlCCancelSpyModel() (Model, *AppState, *cancelSpyOrchestrator) {
	orch := &cancelSpyOrchestrator{}
	m := NewModel(orch, nil, nil)
	m.Width = 100
	m.Height = 40
	m.updateLayout()
	renderTestTranscript(&m)
	return m, m.GetAgentState(orch.ID()), orch
}

// TestCtrlC_DraftPresent_ArmsWithoutTouchingInput is the point of the feature:
// a user mid-sentence fat-fingers Ctrl+C and must lose neither the session nor
// the sentence. The draft is asserted BYTE-IDENTICAL — Ctrl+C has no textarea
// meaning (unlike Ctrl+D's delete-forward), so it must neither quit nor edit.
func TestCtrlC_DraftPresent_ArmsWithoutTouchingInput(t *testing.T) {
	m, _ := newViewportBenchmarkModel(nil)
	const draft = "refactor the exit handler and keep the comments"
	m.Input.SetValue(draft)

	before := time.Now().UnixMilli()
	updated, cmd := m.Update(ctrlCKeyMsg())
	model := updated.(Model)

	if hasQuitMsg(cmd) {
		t.Fatal("expected a single Ctrl+C with a draft present not to quit")
	}
	requireCtrlCArmed(t, model, before)
	if model.Input.Value() != draft {
		t.Fatalf("Input.Value() = %q, want the draft byte-identical (%q)", model.Input.Value(), draft)
	}
}

// TestCtrlC_ExpiredWindowReArms mirrors
// TestCtrlD_EmptyInput_ExpiredWindowDoesNotQuit: an old arm is not a half-quit.
// The press that lands after the window re-arms and re-toasts; it never quits.
func TestCtrlC_ExpiredWindowReArms(t *testing.T) {
	m, _ := newViewportBenchmarkModel(nil)

	updated, cmd := m.Update(ctrlCKeyMsg())
	model := updated.(Model)
	if hasQuitMsg(cmd) {
		t.Fatal("expected first Ctrl+C not to quit")
	}

	// Simulate an expired window by placing the deadline in the past.
	model.QuitArmedUntil = time.Now().UnixMilli() - 100

	updated, cmd = model.Update(ctrlCKeyMsg())
	model = updated.(Model)

	if hasQuitMsg(cmd) {
		t.Fatal("expected Ctrl+C after the window expired not to quit")
	}
	if model.QuitArmedUntil <= time.Now().UnixMilli() {
		t.Fatalf("QuitArmedUntil = %d, want a fresh future timestamp", model.QuitArmedUntil)
	}
	if model.ToastMessage != "Press Ctrl+C again to exit" {
		t.Fatalf("ToastMessage = %q, want the arm to be re-toasted", model.ToastMessage)
	}
}

// TestCtrlC_DisarmedByDifferentKey mirrors TestCtrlD_DisarmedByDifferentKey and
// is what makes "two presses in quick succession" mean successive: any other
// keystroke clears the arm, so the next Ctrl+C starts a new gesture instead of
// ending the session.
func TestCtrlC_DisarmedByDifferentKey(t *testing.T) {
	m, _ := newViewportBenchmarkModel(nil)

	updated, cmd := m.Update(ctrlCKeyMsg())
	model := updated.(Model)
	if hasQuitMsg(cmd) {
		t.Fatal("expected first Ctrl+C not to quit")
	}
	if model.QuitArmedUntil == 0 {
		t.Fatal("expected QuitArmedUntil to be armed")
	}

	updated, _ = model.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	model = updated.(Model)

	if model.QuitArmedUntil != 0 {
		t.Fatalf("QuitArmedUntil = %d, want 0 after another key press", model.QuitArmedUntil)
	}

	updated, cmd = model.Update(ctrlCKeyMsg())
	model = updated.(Model)

	if hasQuitMsg(cmd) {
		t.Fatal("expected Ctrl+C after disarming not to quit")
	}
	if model.QuitArmedUntil == 0 {
		t.Fatal("expected the disarmed Ctrl+C to arm a fresh window instead of quitting")
	}
}

// TestCtrlC_Streaming_InterruptsNothing pins the half of the split this change
// must NOT take over: stopping a stream belongs to Esc/Ctrl+G
// (interruptFocusedAgent). Press one arms, press two quits, and neither press
// touches the focused orchestrator's Cancel() or the agent's busy state —
// otherwise Ctrl+C would become a second, undocumented stop key.
func TestCtrlC_Streaming_InterruptsNothing(t *testing.T) {
	m, state, orch := newCtrlCCancelSpyModel()
	state.State = StateStreaming
	state.StatusText = "streaming…"

	// Press one: arm, and leave the stream running.
	before := time.Now().UnixMilli()
	updated, cmd := m.Update(ctrlCKeyMsg())
	model := updated.(Model)

	if hasQuitMsg(cmd) {
		t.Fatal("expected first Ctrl+C during streaming not to quit")
	}
	requireCtrlCArmed(t, model, before)
	if orch.cancels != 0 {
		t.Fatalf("press one called Focused.Cancel() %d time(s); stopping a stream is Esc/Ctrl+G's job", orch.cancels)
	}
	focused := model.GetAgentState(model.Focused.ID())
	if focused.State != StateStreaming {
		t.Errorf("State = %v, want StateStreaming left untouched (interruptFocusedAgent would set StateStopping)", focused.State)
	}
	if focused.PendingStop {
		t.Error("PendingStop = true: press one queued a stop the user never asked for")
	}
	if focused.StatusText != "streaming…" {
		t.Errorf("StatusText = %q, want it untouched", focused.StatusText)
	}

	// Press two: quit — and still without interrupting anything on the way out.
	updated, cmd = model.Update(ctrlCKeyMsg())
	_ = updated.(Model)

	if !hasQuitMsg(cmd) {
		t.Fatal("expected second Ctrl+C within the window to return tea.Quit")
	}
	if orch.cancels != 0 {
		t.Fatalf("the quitting press called Focused.Cancel() %d time(s); Ctrl+C cancels compaction, never a stream", orch.cancels)
	}
}

// TestCtrlC_EveryNonChatModeArmsAndSecondPressQuits is the mode table. The
// handler is global, so no screen may answer the exit keys differently — and
// escaping must never be HARDER than it was: within the window, two presses
// leave from a busy compaction-editor commit (CEditBusy) exactly as they leave
// from help. The draft is kept non-empty in every mode so a case cannot pass by
// leaning on Ctrl+D's draft guard.
func TestCtrlC_EveryNonChatModeArmsAndSecondPressQuits(t *testing.T) {
	tests := []struct {
		name string
		// setup puts the model into the mode the way the screen itself would
		// leave it, including the state that makes the mode busy or empty.
		setup func(m *Model)
	}{
		{"ViewHelp", func(m *Model) { m.Mode = ViewHelp }},
		{"ViewModelPicker", func(m *Model) { m.Mode = ViewModelPicker }},
		{"ViewRewind", func(m *Model) { m.Mode = ViewRewind }},
		{"ViewThemes", func(m *Model) { m.Mode = ViewThemes }},
		{"ViewConfig", func(m *Model) { m.Mode = ViewConfig }},
		{"ViewCompactionEdit", func(m *Model) {
			m.Mode = ViewCompactionEdit
			m.CompactionDraft = newCompactionDraft()
		}},
		{"ViewCompactionEditBusy", func(m *Model) {
			m.Mode = ViewCompactionEdit
			m.CompactionDraft = newCompactionDraft()
			m.CEditBusy = true
		}},
		{"ViewExpand", func(m *Model) { m.Mode = ViewExpand }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, _ := newViewportBenchmarkModel(nil)
			m.Renderer = m.GetRenderer(m.Width)
			m.Input.SetValue("draft still in the box")
			tt.setup(m)

			before := time.Now().UnixMilli()
			updated, cmd := m.Update(ctrlCKeyMsg())
			model := updated.(Model)

			if hasQuitMsg(cmd) {
				t.Fatal("expected first Ctrl+C not to quit")
			}
			requireCtrlCArmed(t, model, before)
			if model.Input.Value() != "draft still in the box" {
				t.Errorf("Input.Value() = %q, want the draft untouched", model.Input.Value())
			}

			updated, cmd = model.Update(ctrlCKeyMsg())
			model = updated.(Model)

			if !hasQuitMsg(cmd) {
				t.Fatal("expected the second Ctrl+C within the window to quit from this mode")
			}
			if model.CEditBusy && model.Mode != ViewCompactionEdit {
				t.Errorf("the busy editor was left in mode %v", model.Mode)
			}
		})
	}
}

// TestCtrlC_FirstPressCancelsRunningCompaction is the destructive half of press
// one, and it must stay on press one (D1 / INV-GO-01): a run started between
// the two presses is still cancelled by the press that quits, and a run the user
// did not mean to stop is cancelled by the press that only armed. Staged the way
// TestAdversarial_PB02 stages it — a Compactor stub whose ctx the test watches.
func TestCtrlC_FirstPressCancelsRunningCompaction(t *testing.T) {
	advWithTempSessionDirTUI(t)
	sess := advSampleSession(6)
	root := orchestrator.NewBaseOrchestrator(common.MainAgentID, sess, nil, 0)
	m := NewModel(root, nil, &config.Config{})
	m.SetSize(80, 24)
	m.Renderer = m.GetRenderer(80)

	entered := make(chan struct{})
	canceled := make(chan struct{})
	shutdown := make(chan struct{})
	defer close(shutdown)

	var once sync.Once
	m.Compactor = func(ctx context.Context) (session.CompactionReport, error) {
		once.Do(func() { close(entered) })
		select {
		case <-ctx.Done():
			close(canceled)
			return session.CompactionReport{}, ctx.Err()
		case <-shutdown:
			return session.CompactionReport{}, nil
		}
	}

	m.Input.SetValue("/jev-compact-context")
	updated, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(Model)
	if !m.CompactionRunning || cmd == nil {
		t.Fatal("expected the compaction to start")
	}

	msgCh := make(chan tea.Msg, 4)
	advDispatchCmd(cmd, msgCh)
	<-entered

	// Press one: cancel the run, say so, and DO NOT quit.
	before := time.Now().UnixMilli()
	updated, cmd = m.Update(ctrlCKeyMsg())
	m = updated.(Model)

	if hasQuitMsg(cmd) {
		t.Fatal("expected the press that cancels a compaction not to quit")
	}
	if m.CompactionRunning {
		t.Error("CompactionRunning = true after Ctrl+C; INV-GO-01 requires the first press to clear it")
	}
	requireCtrlCArmed(t, m, before)
	if got := m.GetAgentState(m.Focused.ID()).StatusText; got != "compaction cancelled" {
		t.Errorf("StatusText = %q, want %q — the same words Esc uses for the same event", got, "compaction cancelled")
	}

	select {
	case <-canceled:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("INV-GO-01 violated: the first Ctrl+C did not cancel the in-flight compaction context within 200ms")
	}

	// Press two still leaves, and the cancel already happened.
	updated, cmd = m.Update(ctrlCKeyMsg())
	_ = updated.(Model)
	if !hasQuitMsg(cmd) {
		t.Fatal("expected the second Ctrl+C to quit after the cancel")
	}
}

// TestCtrlC_CrossKeyArmIsIntentNotKey pins D2: ONE arm serves both exit keys,
// because the arm records that the user expressed an intent to exit. Two
// different exit keys inside the window are no accident. The second half pins
// the boundary — once the window expires, each key is back to what its own
// suite says it does.
func TestCtrlC_CrossKeyArmIsIntentNotKey(t *testing.T) {
	t.Run("ctrl+c then ctrl+d quits", func(t *testing.T) {
		m, _ := newViewportBenchmarkModel(nil)
		m.Input.SetValue("")

		updated, cmd := m.Update(ctrlCKeyMsg())
		model := updated.(Model)
		if hasQuitMsg(cmd) {
			t.Fatal("expected first Ctrl+C not to quit")
		}

		updated, cmd = model.Update(ctrlDKeyMsg())
		_ = updated.(Model)
		if !hasQuitMsg(cmd) {
			t.Fatal("expected Ctrl+D inside a window armed by Ctrl+C to quit")
		}
	})

	t.Run("ctrl+d then ctrl+c quits", func(t *testing.T) {
		m, _ := newViewportBenchmarkModel(nil)
		m.Input.SetValue("")

		updated, cmd := m.Update(ctrlDKeyMsg())
		model := updated.(Model)
		if hasQuitMsg(cmd) {
			t.Fatal("expected first Ctrl+D not to quit")
		}

		updated, cmd = model.Update(ctrlCKeyMsg())
		_ = updated.(Model)
		if !hasQuitMsg(cmd) {
			t.Fatal("expected Ctrl+C inside a window armed by Ctrl+D to quit")
		}
	})

	t.Run("after expiry each key is its own gesture again", func(t *testing.T) {
		// Ctrl+C: re-arms with ITS toast, in the warning colour.
		m, _ := newViewportBenchmarkModel(nil)
		m.Input.SetValue("")
		updated, cmd := m.Update(ctrlDKeyMsg())
		model := updated.(Model)
		if hasQuitMsg(cmd) {
			t.Fatal("expected first Ctrl+D not to quit")
		}
		model.QuitArmedUntil = time.Now().UnixMilli() - 100

		updated, cmd = model.Update(ctrlCKeyMsg())
		model = updated.(Model)
		if hasQuitMsg(cmd) {
			t.Fatal("expected Ctrl+C after the shared window expired not to quit")
		}
		if model.ToastMessage != "Press Ctrl+C again to exit" {
			t.Errorf("ToastMessage = %q, want Ctrl+C's own arm text", model.ToastMessage)
		}

		// Ctrl+D: re-arms with ITS toast, in the non-warning colour — which is
		// what ctrl_d_test.go pins.
		m2, _ := newViewportBenchmarkModel(nil)
		m2.Input.SetValue("")
		updated, cmd = m2.Update(ctrlCKeyMsg())
		model2 := updated.(Model)
		if hasQuitMsg(cmd) {
			t.Fatal("expected first Ctrl+C not to quit")
		}
		model2.QuitArmedUntil = time.Now().UnixMilli() - 100

		updated, cmd = model2.Update(ctrlDKeyMsg())
		model2 = updated.(Model)
		if hasQuitMsg(cmd) {
			t.Fatal("expected Ctrl+D after the shared window expired not to quit")
		}
		if model2.ToastMessage != "Press Ctrl+D again to exit" {
			t.Errorf("ToastMessage = %q, want Ctrl+D's own arm text", model2.ToastMessage)
		}
		if model2.ToastWarning {
			t.Error("Ctrl+D's arm must stay the non-warning toast ctrl_d_test.go pins")
		}

		// And with a draft, Ctrl+D is still the textarea's delete-forward —
		// Ctrl+C's arm does not make it a second exit key.
		m3, _ := newViewportBenchmarkModel(nil)
		m3.Input.SetValue("hello")
		m3.Input.CursorStart()
		updated, cmd = m3.Update(ctrlCKeyMsg())
		model3 := updated.(Model)
		if hasQuitMsg(cmd) {
			t.Fatal("expected first Ctrl+C not to quit")
		}
		model3.QuitArmedUntil = time.Now().UnixMilli() - 100

		updated, cmd = model3.Update(ctrlDKeyMsg())
		model3 = updated.(Model)
		if hasQuitMsg(cmd) {
			t.Fatal("expected Ctrl+D with a draft not to quit")
		}
		if model3.Input.Value() != "ello" {
			t.Errorf("Input.Value() = %q, want Ctrl+D to still delete forward (%q)", model3.Input.Value(), "ello")
		}
	})
}

// TestCtrlC_ArmsWhileEscConfirmPending pins the layering: the global exit handler
// sits ABOVE the esc-confirm dialog handler, so an open "Exit Late?" box neither
// swallows Ctrl+C nor turns it into an answer to the dialog. Press one arms,
// press two quits; the dialog is left standing for `n`/`esc`, which
// interrupt_test.go covers.
func TestCtrlC_ArmsWhileEscConfirmPending(t *testing.T) {
	m, _ := newViewportBenchmarkModel(nil)
	// The confirm dialog renders through Model.Renderer (production always
	// builds one); a nil Renderer here would test the dialog's absence.
	m.Renderer = m.GetRenderer(m.Width)
	m.EscConfirmPending = true

	before := time.Now().UnixMilli()
	updated, cmd := m.Update(ctrlCKeyMsg())
	model := updated.(Model)

	if hasQuitMsg(cmd) {
		t.Fatal("expected first Ctrl+C with the esc confirm open not to quit")
	}
	requireCtrlCArmed(t, model, before)
	if !model.EscConfirmPending {
		t.Error("Ctrl+C answered the esc confirmation dialog; the global handler must not consume it")
	}

	updated, cmd = model.Update(ctrlCKeyMsg())
	_ = updated.(Model)
	if !hasQuitMsg(cmd) {
		t.Fatal("expected the second Ctrl+C with the esc confirm open to quit")
	}
}

// TestCtrlC_ScopeGuardsQuitSlashStillOnePress is the first half of "this change
// is scoped to Ctrl+C": the command that SAYS quit still quits at once.
func TestCtrlC_ScopeGuardsQuitSlashStillOnePress(t *testing.T) {
	m, _ := newViewportBenchmarkModel(nil)
	m.Input.SetValue("/quit")

	updated, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	_ = updated.(Model)

	if !hasQuitMsg(cmd) {
		t.Fatal("expected /quit to quit on one press")
	}
}

// TestCtrlC_ScopeGuardsEscConfirmYesStillOnePress is the second half: the
// dialog's own `y` still quits at once when nothing is running, and still
// STOPS (rather than quits) when something is. Neither path gained a press.
func TestCtrlC_ScopeGuardsEscConfirmYesStillOnePress(t *testing.T) {
	t.Run("idle: y quits at once", func(t *testing.T) {
		m, state := newViewportBenchmarkModel(nil)
		m.Renderer = m.GetRenderer(m.Width)
		m.EscConfirmPending = true
		state.State = StateIdle

		updated, cmd := m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
		model := updated.(Model)

		if !hasQuitMsg(cmd) {
			t.Fatal("expected esc-confirm y to quit on one press with nothing running")
		}
		if model.EscConfirmPending {
			t.Error("EscConfirmPending = true after y quit the session")
		}
	})

	t.Run("busy: y stops instead of quitting", func(t *testing.T) {
		m, state := newViewportBenchmarkModel(nil)
		m.Renderer = m.GetRenderer(m.Width)
		m.EscConfirmPending = true
		state.State = StateStreaming

		updated, cmd := m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
		model := updated.(Model)

		if hasQuitMsg(cmd) {
			t.Fatal("expected esc-confirm y during a stream to stop the agent, not quit")
		}
		if got := model.GetAgentState(model.Focused.ID()).State; got != StateStopping {
			t.Errorf("State = %v, want StateStopping", got)
		}
	})
}
