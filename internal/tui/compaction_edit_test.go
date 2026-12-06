package tui

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"late/internal/config"
)

// This file drives the /compaction EDITOR — the surface: the command that opens
// it, the keys it owns, the value entry, the sub-list cursor, the commit
// refusals and the outcome block. The row table, the steppers and the parsers
// are compaction_edit_rows_test.go's.
//
// No tea.Program is Run anywhere in this repo (a Program writes to a real tty),
// so every case builds a Model, SetSize()s it, and drives m.Update /
// m.updateChat with real tea.KeyPressMsg values, asserting on model state and
// on what m.updateViewport() painted into the viewport.
//
// THE LOAD-BEARING ASSERTION PAIR is the key-ownership one (item: KEY LEAKAGE).
// This is the only screen in the app whose keys overlap the ones that answer a
// pending tool approval ('y'/'n') and the ones that submit a prompt ('enter'),
// so each probe key is driven against a FRESH editor and the same key is also
// driven in chat mode to prove the probe measures something: a chat-mode 'y'
// lands in the prompt, an editor 'y' must not.

// compactionStubs counts the two callbacks cmd/late installs, so "exactly once"
// and "never" are both assertable. Both closures capture the pointer, which is
// what lets a Model copied by value still report into it.
type compactionStubs struct {
	snapshots int
	commits   int
	persisted []bool
	// sent is the draft the last commit received, for asserting the adapter is
	// handed the screen's CURRENT values (not the ones snapshotted on open).
	sent    CompactionDraft
	outcome CompactionEditOutcome
	// mutateReceived makes the commit stub scribble on the draft it was handed.
	// The commit gets a Clone, so scribbling must not reach the screen's draft.
	mutateReceived bool
}

// scribble edits everything mutable about a draft, the way a careless adapter
// would.
func (s *compactionStubs) scribble(d CompactionDraft) {
	if !s.mutateReceived {
		return
	}
	d.Mode = "scribbled"
	d.MaxElidePercent = 7
	if d.Thresholds != nil {
		d.Thresholds["tool:scribbled"] = 0.5
	}
	if len(d.ProtectedRoles) > 0 {
		d.ProtectedRoles[0] = "scribbled"
	}
	if d.QuarantineRejected != nil {
		*d.QuarantineRejected = !*d.QuarantineRejected
	}
}

// newCompactionDraft is what CompactionLiveSnapshot hands back: a live run's
// values, with the Applied pair agreeing so no (!live) marker is on screen
// before the user touches anything.
func newCompactionDraft() CompactionDraft {
	rejected := true
	return CompactionDraft{
		Mode:               config.CompactionModeShadow,
		AppliedMode:        config.CompactionModeShadow,
		GateOn:             "keep",
		Layer:              compactionLayerUser,
		Threshold:          0.35,
		AppliedThreshold:   0.35,
		MaxElidePercent:    25,
		ProtectedFloor:     30,
		InjectionPercent:   80,
		Profile:            true,
		QuarantineRejected: &rejected,
		ProtectedRoles:     []string{"change_site", "evidence"},
		Thresholds:         map[string]float64{"tool:bash/stacktrace": 0.2, "tool:read": 0.4},
		Autocompact:        true,
		AutocompactPercent: 99,
		HandoffPercent:     80,
		Backend:            "openai",
	}
}

// compactionFixture returns a Model with the editor OPENED the way the user
// opens it — "/compaction" in the prompt and enter — so the assertions run on
// the real dispatch path rather than on a hand-assembled state.
func compactionFixture(t *testing.T, draft CompactionDraft) (Model, *mockOrchestrator, *compactionStubs) {
	t.Helper()
	isolateConfigHome(t)
	orch := &mockOrchestrator{}
	stubs := &compactionStubs{
		outcome: CompactionEditOutcome{Applied: true, Mode: draft.AppliedMode},
	}
	m := NewModel(orch, nil, &config.Config{})
	m.SetSize(120, 40)
	m.CompactionLiveSnapshot = func() CompactionDraft {
		stubs.snapshots++
		return draft
	}
	m.CommitCompaction = func(d CompactionDraft, persist bool) CompactionEditOutcome {
		stubs.commits++
		stubs.persisted = append(stubs.persisted, persist)
		stubs.sent = d.Clone() // recorded before scribbling, so it says what arrived
		stubs.scribble(d)
		return stubs.outcome
	}

	m.Input.SetValue("/compaction")
	m = pressEnter(t, m)
	if m.Mode != ViewCompactionEdit {
		t.Fatalf("Mode after /compaction = %v, want ViewCompactionEdit", m.Mode)
	}
	return m, orch, stubs
}

// compactionPress sends one key through the FULL Update path. The forwarding
// decision that decides whether a keystroke reaches the prompt lives in
// updateInternal, not in updateChat, so bypassing it would test the wrong thing.
func compactionPress(t *testing.T, m Model, key tea.KeyPressMsg) Model {
	t.Helper()
	updated, _ := m.Update(key)
	next, ok := updated.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want tui.Model", updated)
	}
	return next
}

// compactionPressCommit presses `a`/`y` through the FULL Update path and then
// plays the OTHER half of the round trip: it invokes the tea.Cmd the key
// returned — that is what Bubble Tea runs on a command goroutine — and feeds the
// resulting compactionEditResultMsg back in, so the assertions after it describe
// a finished commit.
//
// It exists because the commit no longer happens inside Update: running the
// adapter there deadlocks the program (the adapter's p.Send has no reader while
// Update is blocked — see applyCommit). A test that pressed the key and asserted
// straight away would be asserting on a commit that has only just been
// scheduled, which is exactly the shape of the deadlock and why no stub-based
// test caught it.
func compactionPressCommit(t *testing.T, m Model, key tea.KeyPressMsg) Model {
	t.Helper()
	updated, cmd := m.Update(key)
	next, ok := updated.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want tui.Model", updated)
	}
	if cmd == nil {
		t.Fatalf("%s returned no tea.Cmd: a commit run inline on the Update goroutine self-deadlocks", key.String())
	}
	return compactionDeliver(t, next, cmd)
}

// compactionDeliver stands in for the command goroutine: it runs the Cmd Update
// handed back and feeds whatever message came out of it back through Update.
// tea.Batch collapses a single command to itself and otherwise returns a
// BatchMsg of them, so both shapes are handled; the 60fps frame tick that
// present() may ride along with is harmless (it just repaints).
func compactionDeliver(t *testing.T, m Model, cmd tea.Cmd) Model {
	t.Helper()
	for _, msg := range compactionCmdMsgs(t, cmd) {
		updated, _ := m.Update(msg)
		next, ok := updated.(Model)
		if !ok {
			t.Fatalf("Update(%T) returned %T, want tui.Model", msg, updated)
		}
		m = next
	}
	return m
}

// compactionCmdMsgs runs one command and returns the messages to deliver.
func compactionCmdMsgs(t *testing.T, cmd tea.Cmd) []tea.Msg {
	t.Helper()
	if cmd == nil {
		return nil
	}
	msg := cmd()
	batch, ok := msg.(tea.BatchMsg)
	if !ok {
		return []tea.Msg{msg}
	}
	msgs := make([]tea.Msg, 0, len(batch))
	for _, sub := range batch {
		if sub == nil {
			continue
		}
		msgs = append(msgs, sub())
	}
	return msgs
}

// compactionCursorTo parks the row cursor on one key's row. Navigation itself is
// TestCompactionEditorNavigation's job; every other test starts from a known row
// rather than from a run of down-presses.
func compactionCursorTo(t *testing.T, m *Model, key string) {
	t.Helper()
	m.CEditCursor = compactionRowIndex(t, m, key)
	m.CEditRowCursor = compactionEditRowList
}

// compactionRowIndex is compactionCursorTo's read-only twin: where a key's row
// sits in the table. A navigation assertion needs the row it expects the cursor
// to have arrived at, and naming it by key (rather than by a number that changes
// when a row is added) is what keeps a walking test honest about the row it is
// actually on.
func compactionRowIndex(t *testing.T, m *Model, key string) int {
	t.Helper()
	for i, row := range compactionEditRows(&m.CompactionDraft) {
		if row.key == key {
			return i
		}
	}
	t.Fatalf("no /compaction row for key %q", key)
	return -1
}

// TestCompactionCommandListedAndDocumented pins /compaction into the command
// table at its sorted position, DIRECTLY BEFORE /compose, and into the
// hand-written /help literal.
//
// The neighbour assertion is the load-bearing one: plugin_test.go pins the whole
// slice as sorted and config_view_test.go pins /config as sitting directly after
// /compose, so "/compaction" has exactly one legal home in the table. Asserting
// it here means a move fails with "compaction must sit before compose" rather
// than as someone else's ordering failure.
func TestCompactionCommandListedAndDocumented(t *testing.T) {
	idx := -1
	for i, cmd := range AvailableCommands {
		if cmd.Name == "/compaction" {
			if idx != -1 {
				t.Fatalf("/compaction listed twice in AvailableCommands")
			}
			idx = i
			if strings.TrimSpace(cmd.Description) == "" {
				t.Error("/compaction should carry a description for the help view")
			}
		}
	}
	if idx < 0 {
		t.Fatal("/compaction missing from AvailableCommands")
	}
	if idx+1 >= len(AvailableCommands) || AvailableCommands[idx+1].Name != "/compose" {
		next := "<none>"
		if idx+1 < len(AvailableCommands) {
			next = AvailableCommands[idx+1].Name
		}
		t.Errorf("/compaction must sit directly before /compose, found %q after it", next)
	}
	for i := 1; i < len(AvailableCommands); i++ {
		if AvailableCommands[i-1].Name > AvailableCommands[i].Name {
			t.Fatalf("AvailableCommands not sorted alphabetically: %q before %q",
				AvailableCommands[i-1].Name, AvailableCommands[i].Name)
		}
	}
	// Compatibility with the two existing pins, restated here so a change to
	// this command cannot quietly break them: /config still directly follows
	// /compose.
	for i, cmd := range AvailableCommands {
		if cmd.Name == "/compose" && (i+1 >= len(AvailableCommands) || AvailableCommands[i+1].Name != "/config") {
			t.Errorf("/config must stay directly after /compose (config_view_test.go pins it)")
		}
	}

	m := NewModel(&mockOrchestrator{}, nil, nil)
	m.SetSize(120, 40)
	m.Mode = ViewHelp
	m.updateViewport()
	help := ansi.Strip(m.Viewport.GetContent())
	if !strings.Contains(help, "/compaction") {
		t.Errorf("/help must list /compaction, got:\n%s", help)
	}
	if !strings.Contains(help, "/config") {
		t.Errorf("/help must still list /config, got:\n%s", help)
	}
}

// TestCompactionCommandOpensEditor reads the live snapshot EXACTLY ONCE per
// open and never again for the whole session on the screen. That is what makes
// the (!live) markers and the PENDING CHANGES list describe one frozen instant;
// a second read would let the baseline drift under the user's keys.
func TestCompactionCommandOpensEditor(t *testing.T) {
	draft := newCompactionDraft()
	m, orch, stubs := compactionFixture(t, draft)

	if stubs.snapshots != 1 {
		t.Fatalf("CompactionLiveSnapshot called %d times on open, want exactly 1", stubs.snapshots)
	}
	if m.Input.Value() != "" {
		t.Errorf("input = %q after /compaction, want it cleared", m.Input.Value())
	}
	if m.CEditCursor != 0 || m.CEditRowCursor != compactionEditRowList {
		t.Errorf("cursor = row %d / sub %d, want row 0 and the row-list sentinel (%d)",
			m.CEditCursor, m.CEditRowCursor, compactionEditRowList)
	}
	if m.CEditTyping || m.CEditTypeHint != "" || m.CEditErr != "" || m.CEditOutcome != nil {
		t.Errorf("opening left entry state behind: typing=%v hint=%q err=%q outcome=%+v",
			m.CEditTyping, m.CEditTypeHint, m.CEditErr, m.CEditOutcome)
	}
	// The editor works on a COPY: mutating the draft must not touch the value
	// the snapshot callback returned.
	if compactionDraftDirty(m.CompactionDraft, m.CEditApplied) {
		t.Error("a freshly opened editor reports itself dirty against its own snapshot")
	}

	rendered := ansi.Strip(m.Viewport.GetContent())
	for _, want := range []string{
		"live editing",
		"y save+apply",
		"a apply this session only (nothing written)",
		"compaction-mode",
		"compaction-threshold-percent", // the read-only row is on screen too
		"PENDING CHANGES (0)",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("editor view missing %q, got:\n%s", want, rendered)
		}
	}

	// Keys, a full render, and a close-and-reopen: still one read per open.
	for _, key := range []tea.KeyPressMsg{
		{Code: tea.KeyDown}, {Code: tea.KeyRight}, {Code: tea.KeyUp},
	} {
		m = compactionPress(t, m, key)
	}
	if stubs.snapshots != 1 {
		t.Fatalf("CompactionLiveSnapshot called %d times while the editor was open, want 1 (the baseline may not move under the user)",
			stubs.snapshots)
	}

	m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyEsc})
	if m.Mode != ViewChat {
		t.Fatalf("Mode after esc = %v, want ViewChat", m.Mode)
	}
	m.Input.SetValue("/compaction")
	m = pressEnter(t, m)
	if stubs.snapshots != 2 {
		t.Errorf("reopening read the snapshot %d times total, want 2 (once per open)", stubs.snapshots)
	}
	if orch.submitCount != 0 {
		t.Errorf("opening and navigating the editor submitted %d prompts, want 0", orch.submitCount)
	}
}

// TestCompactionCommandWithoutSnapshotStillOpens covers the run that wired
// nothing: the screen opens with its refusal printed rather than being a dead
// keypress or a nil-func panic.
func TestCompactionCommandWithoutSnapshotStillOpens(t *testing.T) {
	isolateConfigHome(t)
	m := NewModel(&mockOrchestrator{}, nil, &config.Config{})
	m.SetSize(120, 40)
	m.Input.SetValue("/compaction")
	m = pressEnter(t, m)

	if m.Mode != ViewCompactionEdit {
		t.Fatalf("Mode = %v, want ViewCompactionEdit (the screen is the answer, not a dead key)", m.Mode)
	}
	if m.CEditOutcome == nil || m.CEditOutcome.Refused != compactionEditNotWired {
		t.Fatalf("CEditOutcome = %+v, want the not-wired refusal", m.CEditOutcome)
	}
	if got := ansi.Strip(m.Viewport.GetContent()); !strings.Contains(got, "refused: "+compactionEditNotWired) {
		t.Errorf("the refusal must be on the screen the user asked for, got:\n%s", got)
	}
	// And `y` on that screen refuses with the SAME sentence, off a nil func.
	m = compactionPress(t, m, tea.KeyPressMsg{Code: 'y', Text: "y"})
	if m.ToastMessage != compactionEditNotWired || !m.ToastWarning {
		t.Errorf("toast = %q (warning=%v), want the not-wired refusal", m.ToastMessage, m.ToastWarning)
	}
}

// TestCompactionEditorOwnsEveryKey is the key-leakage test: while the editor is
// open and not typing, NOTHING may reach the prompt textarea and nothing may be
// submitted — 'y' would otherwise answer a pending tool approval and 'enter'
// would send a message built out of a half-edited threshold.
//
// Each key gets a FRESH editor at two cursor rows (a closed-vocabulary row and
// a typable one), because a single run of keys moves the cursor and would make
// "did that key leak, or did the previous key move me onto a row where this key
// legitimately types?" unanswerable.
func TestCompactionEditorOwnsEveryKey(t *testing.T) {
	probe := []struct {
		name string
		key  tea.KeyPressMsg
	}{
		{"up", tea.KeyPressMsg{Code: tea.KeyUp}},
		{"down", tea.KeyPressMsg{Code: tea.KeyDown}},
		{"left", tea.KeyPressMsg{Code: tea.KeyLeft}},
		{"right", tea.KeyPressMsg{Code: tea.KeyRight}},
		{"k", tea.KeyPressMsg{Code: 'k', Text: "k"}},
		{"j", tea.KeyPressMsg{Code: 'j', Text: "j"}},
		{"h", tea.KeyPressMsg{Code: 'h', Text: "h"}},
		{"l", tea.KeyPressMsg{Code: 'l', Text: "l"}},
		{"space", tea.KeyPressMsg{Code: tea.KeySpace}},
		{"enter", tea.KeyPressMsg{Code: tea.KeyEnter}},
		{"n", tea.KeyPressMsg{Code: 'n', Text: "n"}},
		{"d", tea.KeyPressMsg{Code: 'd', Text: "d"}},
		{"a", tea.KeyPressMsg{Code: 'a', Text: "a"}},
		{"y", tea.KeyPressMsg{Code: 'y', Text: "y"}},
		{"g", tea.KeyPressMsg{Code: 'g', Text: "g"}},
		{"G", tea.KeyPressMsg{Code: 'G', Text: "G"}},
		{"s", tea.KeyPressMsg{Code: 's', Text: "s"}},
		{"p", tea.KeyPressMsg{Code: 'p', Text: "p"}},
		{"slash", tea.KeyPressMsg{Code: '/', Text: "/"}},
		{"at", tea.KeyPressMsg{Code: '@', Text: "@"}},
		{"digit", tea.KeyPressMsg{Code: '7', Text: "7"}},
		{"dot", tea.KeyPressMsg{Code: '.', Text: "."}},
		{"rune", tea.KeyPressMsg{Code: 'ü', Text: "ü"}},
	}

	// Two rows: one closed-vocabulary (compaction-mode, where enter steps) and
	// one typable (compaction-threshold, where enter opens the entry).
	rows := []string{"compaction-mode", "compaction-threshold"}

	for _, rowKey := range rows {
		for _, probeKey := range probe {
			t.Run(rowKey+"+"+probeKey.name, func(t *testing.T) {
				m, orch, stubs := compactionFixture(t, newCompactionDraft())
				compactionCursorTo(t, &m, rowKey)

				updated, cmd := m.Update(probeKey.key)
				next, ok := updated.(Model)
				if !ok {
					t.Fatalf("Update returned %T, want tui.Model", updated)
				}
				m = next
				if probeKey.name == "y" || probeKey.name == "a" {
					// The commit keys hand the adapter to a command goroutine
					// instead of running it here, so the probe drives that round
					// trip too — otherwise "exactly once" below would be counting
					// a commit that was merely scheduled.
					if cmd == nil {
						t.Fatalf("%s returned no tea.Cmd: the commit must not run on the Update goroutine", probeKey.name)
					}
					m = compactionDeliver(t, m, cmd)
				}

				if m.Mode != ViewCompactionEdit {
					t.Fatalf("%s changed the mode to %v: a bound key must stay on the screen", probeKey.name, m.Mode)
				}
				if m.Input.Value() != "" {
					t.Errorf("%s reached the prompt textarea: input = %q", probeKey.name, m.Input.Value())
				}
				if orch.submitCount != 0 {
					t.Errorf("%s submitted %d prompts to the orchestrator", probeKey.name, orch.submitCount)
				}
				if len(m.Focused.History()) != 0 {
					t.Errorf("%s mutated the conversation: %d messages", probeKey.name, len(m.Focused.History()))
				}
				// The commit keys are the editor's, but they may only commit
				// through the callback — exactly once, and never by inventing a
				// submission.
				if probeKey.name == "y" || probeKey.name == "a" {
					if stubs.commits != 1 {
						t.Errorf("%s pressed once called CommitCompaction %d times, want exactly 1 (on the Cmd the key returned)", probeKey.name, stubs.commits)
					}
					if m.CEditBusy {
						t.Errorf("%s left the editor marked busy after the commit reported", probeKey.name)
					}
					return
				}
				if stubs.commits != 0 {
					t.Errorf("%s called CommitCompaction %d times", probeKey.name, stubs.commits)
				}
				// "enter" on a typable row is the documented exception: it
				// opens the value entry, which IS the prompt textarea.
				if probeKey.name == "enter" && rowKey == "compaction-threshold" {
					if !m.CEditTyping {
						t.Error("enter on a typable row must open the value entry")
					}
					m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyEsc})
					if m.CEditTyping {
						t.Error("esc must cancel the entry")
					}
					if m.Mode != ViewCompactionEdit {
						t.Error("esc from the entry cancels the entry, it does not close the editor")
					}
					if m.Input.Value() != "" {
						t.Errorf("cancelling the entry left %q in the textarea", m.Input.Value())
					}
					return
				}
				if m.CEditTyping {
					t.Errorf("%s opened the value entry on a %s row, which is not its binding", probeKey.name, rowKey)
				}
			})
		}
	}

	// The control: the same printable probes DO type into the prompt when no
	// screen owns them, and enter DOES submit. Without this, the loop above
	// would pass on a model whose input is simply broken.
	t.Run("chat mode proves the probes measure something", func(t *testing.T) {
		isolateConfigHome(t)
		orch := &mockOrchestrator{}
		m := NewModel(orch, nil, &config.Config{})
		m.SetSize(120, 40)
		for _, r := range "yadng" {
			m = compactionPress(t, m, tea.KeyPressMsg{Code: r, Text: string(r)})
		}
		if m.Input.Value() != "yadng" {
			t.Fatalf("control failed: chat-mode probes did not reach the input, got %q", m.Input.Value())
		}
		m = pressEnter(t, m)
		if orch.submitCount != 1 || orch.submittedText != "yadng" {
			t.Fatalf("control failed: enter submitted %d prompt(s) (%q), want 1 (\"yadng\")",
				orch.submitCount, orch.submittedText)
		}
	})

	// And typing IS restored once esc closes the editor: the screen that owns
	// the whole key set must give it back.
	t.Run("esc restores normal typing", func(t *testing.T) {
		m, orch, _ := compactionFixture(t, newCompactionDraft())
		m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyEsc})
		if m.Mode != ViewChat {
			t.Fatalf("esc left the mode at %v, want ViewChat", m.Mode)
		}
		if m.Input.Value() != "" {
			t.Errorf("closing left %q in the textarea", m.Input.Value())
		}
		m = compactionPress(t, m, tea.KeyPressMsg{Code: 'a', Text: "a"})
		if m.Input.Value() != "a" {
			t.Errorf("input = %q after closing the editor, want normal typing back ('a')", m.Input.Value())
		}
		if orch.submitCount != 0 {
			t.Errorf("closing the editor submitted %d prompts", orch.submitCount)
		}
	})

	// 'q' closes it too — the esc/q pair every other view uses.
	t.Run("q closes the editor", func(t *testing.T) {
		m, _, _ := compactionFixture(t, newCompactionDraft())
		m = compactionPress(t, m, tea.KeyPressMsg{Code: 'q', Text: "q"})
		if m.Mode != ViewChat {
			t.Errorf("q left the mode at %v, want ViewChat", m.Mode)
		}
	})
}

// TestCompactionEditorTypedValue drives the value entry end to end: typed
// digits reach the textarea (they must, or there is no way to enter 0.37), a
// valid entry lands in the draft, and a rejected one keeps the editor and the
// entry open with the bad text — because a value the config layer would replace
// must never be accepted silently.
func TestCompactionEditorTypedValue(t *testing.T) {
	m, orch, _ := compactionFixture(t, newCompactionDraft())
	compactionCursorTo(t, &m, "compaction-threshold")

	m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if !m.CEditTyping {
		t.Fatal("enter on the threshold row must open the value entry")
	}
	if m.CEditTypeHint != "0.40" {
		t.Errorf("entry hint = %q, want the shape of the value expected", m.CEditTypeHint)
	}

	for _, r := range "0.4" {
		m = compactionPress(t, m, tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	if m.Input.Value() != "0.4" {
		t.Fatalf("typed digits = %q, want 0.4 in the textarea", m.Input.Value())
	}
	// The entry echoes: an entry the user cannot see is how you end up typing
	// into a field you did not mean to.
	if echoed := ansi.Strip(m.Viewport.GetContent()); !strings.Contains(echoed, "0.4") {
		t.Errorf("the entry line must echo what the textarea holds, got:\n%s", echoed)
	}

	m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.CompactionDraft.Threshold != 0.4 {
		t.Fatalf("draft.Threshold = %v after entering 0.4, want 0.4", m.CompactionDraft.Threshold)
	}
	if m.CEditTyping || m.CEditTypeHint != "" || m.CEditErr != "" {
		t.Errorf("a written entry left typing=%v hint=%q err=%q", m.CEditTyping, m.CEditTypeHint, m.CEditErr)
	}
	if m.Input.Value() != "" {
		t.Errorf("input = %q after a successful entry, want it cleared", m.Input.Value())
	}
	// The row now renders the new value, and the pending-change list says so.
	rendered := ansi.Strip(m.Viewport.GetContent())
	if !strings.Contains(rendered, "0.4") || !strings.Contains(rendered, "compaction-threshold: 0.35 -> 0.4") {
		t.Errorf("the table must show the edit and list it as pending, got:\n%s", rendered)
	}

	// A rejected value: error on screen, editor open, entry open, bad text
	// still there to fix, and the draft untouched.
	m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if !m.CEditTyping {
		t.Fatal("enter must open the entry again")
	}
	for _, r := range "9.5" {
		m = compactionPress(t, m, tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})

	if m.Mode != ViewCompactionEdit {
		t.Errorf("a rejected entry changed the mode to %v, want the editor to stay open", m.Mode)
	}
	if !m.CEditTyping {
		t.Error("a rejected entry must stay open so the text can be fixed, not restart the edit")
	}
	if m.Input.Value() != "9.5" {
		t.Errorf("input = %q after rejection, want the bad text kept for editing", m.Input.Value())
	}
	if !strings.Contains(m.CEditErr, "(0,1]") {
		t.Errorf("CEditErr = %q, want the parser's range sentence", m.CEditErr)
	}
	if m.CompactionDraft.Threshold != 0.4 {
		t.Errorf("the draft threshold moved to %v on a REJECTED entry, want 0.4", m.CompactionDraft.Threshold)
	}
	if got := ansi.Strip(m.Viewport.GetContent()); !strings.Contains(got, "not accepted:") {
		t.Errorf("the rejection must be printed, got:\n%s", got)
	}

	// esc cancels the entry without closing the screen or touching the draft.
	m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyEsc})
	if m.CEditTyping || m.Input.Value() != "" || m.CEditErr != "" {
		t.Errorf("esc left typing=%v input=%q err=%q", m.CEditTyping, m.Input.Value(), m.CEditErr)
	}
	if m.Mode != ViewCompactionEdit {
		t.Errorf("esc from the entry closed the editor (mode %v)", m.Mode)
	}
	if m.CompactionDraft.Threshold != 0.4 {
		t.Errorf("the draft threshold = %v, want 0.4 (the cancelled entry wrote nothing)", m.CompactionDraft.Threshold)
	}
	if orch.submitCount != 0 {
		t.Errorf("typing into the value entry submitted %d prompts, want 0", orch.submitCount)
	}
}

// TestCompactionEditorNavigation walks the two-level cursor the way the model
// picker does: up/down move the ROW cursor (and, once inside a sub-list, move
// within it), right/enter ENTER a row's own list, left backs out of it. Then the
// list itself: step the entry the cursor is actually on (not the map's first
// entry), delete with clamping, add with n.
func TestCompactionEditorNavigation(t *testing.T) {
	m, _, _ := compactionFixture(t, newCompactionDraft())

	// `down` moves the row cursor and NEVER descends — descending is a side
	// effect of a direction key, and a sticky one: it used to make every row
	// below the first list row unreachable. `right` is what enters the list, and
	// `left` is the only way back out.
	compactionCursorTo(t, &m, "compaction-protected-roles")
	m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	if m.CEditRowCursor != compactionEditRowList {
		t.Fatalf("down descended into the role list (sub cursor = %d): only right/enter may descend", m.CEditRowCursor)
	}
	if want := compactionRowIndex(t, &m, "compaction-thresholds"); m.CEditCursor != want {
		t.Fatalf("down on the roles row left the row cursor at %d, want %d (the row below it)", m.CEditCursor, want)
	}
	m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyUp})
	if want := compactionRowIndex(t, &m, "compaction-protected-roles"); m.CEditCursor != want {
		t.Fatalf("up left the row cursor at %d, want %d (back to the roles row)", m.CEditCursor, want)
	}
	m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyRight})
	if m.CEditRowCursor != 0 {
		t.Fatalf("right on the roles row did not descend: sub cursor = %d", m.CEditRowCursor)
	}
	m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyLeft})
	if m.CEditRowCursor != compactionEditRowList {
		t.Fatalf("left did not back out of the sub-list: %d", m.CEditRowCursor)
	}

	// Every row in the table is reachable from the keyboard, and every steppable
	// one is editable from the row it lands on. Before the fix this was
	// un-assertable: moveCompactionCursor descended whenever the cursor sat on
	// the row list of a row owning a list, so `down` could never ADVANCE past
	// compaction-protected-roles — compaction-thresholds itself, retrieval,
	// jev-autocompact, jev-autocompact-percent, "write to" and BOTH read-only
	// rows were unreachable by up/down.
	t.Run("down from the top reaches every row, and each steppable one edits", func(t *testing.T) {
		walk, _, _ := compactionFixture(t, newCompactionDraft())
		rows := compactionEditRows(&walk.CompactionDraft)
		if len(rows) < 12 {
			t.Fatalf("the table has %d rows; this walk only means something about the whole table", len(rows))
		}
		if walk.CEditCursor != 0 || walk.CEditRowCursor != compactionEditRowList {
			t.Fatalf("the editor opened at row %d / sub %d, want the top of the row list",
				walk.CEditCursor, walk.CEditRowCursor)
		}
		for i, row := range rows {
			if i > 0 {
				walk = compactionPress(t, walk, tea.KeyPressMsg{Code: tea.KeyDown})
			}
			name := rowDisplayName(row)
			if walk.CEditCursor != i {
				t.Fatalf("%d down press(es) from the top: row cursor = %d, want %d (%s)", i, walk.CEditCursor, i, name)
			}
			if walk.CEditRowCursor != compactionEditRowList {
				t.Fatalf("reaching %s by `down` also descended into its sub-list (sub cursor %d)", name, walk.CEditRowCursor)
			}
			// And the row that was reached is a row the user can actually use.
			// `left` is the gesture every row has — right descends on the two
			// list rows, and left is the back-out key only INSIDE a list — so it
			// is the one step testable wherever the cursor landed. DeepEqual (not
			// compactionDraftDirty) because the write destination is part of the
			// draft and not part of what a commit considers a change.
			before := walk.CompactionDraft.Clone()
			walk = compactionPress(t, walk, tea.KeyPressMsg{Code: tea.KeyLeft})
			changed := !reflect.DeepEqual(walk.CompactionDraft, before)
			if row.steppable() && !changed {
				t.Errorf("%s was reached but `left` changed nothing in the draft (value %q): a row you can only look at is not reachable in the sense that matters",
					name, row.value)
			}
			if !row.steppable() && changed {
				t.Errorf("the read-only row %s changed the draft: %v -> %v", name, before, walk.CompactionDraft)
			}
		}
		// Clamped, not wrapped: one press past the bottom stays at the bottom
		// (the model picker's rule), so the last row is where the user left it.
		walk = compactionPress(t, walk, tea.KeyPressMsg{Code: tea.KeyDown})
		if walk.CEditCursor != len(rows)-1 {
			t.Errorf("one `down` past the bottom moved the row cursor to %d, want it to stay on %d",
				walk.CEditCursor, len(rows)-1)
		}
	})

	compactionCursorTo(t, &m, "compaction-thresholds")

	// Descend into the overrides — with `right`, as above.
	m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyRight})
	if m.CEditRowCursor != 0 {
		t.Fatalf("right on the overrides row did not descend: %d", m.CEditRowCursor)
	}
	rendered := ansi.Strip(m.Viewport.GetContent())
	for _, want := range []string{"compaction-thresholds (2)", "tool:bash/stacktrace", "tool:read", "d removes"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("the sub-list is missing %q, got:\n%s", want, rendered)
		}
	}

	// Step the entry UNDER THE CURSOR: move to the second entry and step it;
	// the first entry must not move (that is the difference between a cursor
	// and the row-level fallback).
	m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	if m.CEditRowCursor != 1 {
		t.Fatalf("down inside the list = %d, want 1", m.CEditRowCursor)
	}
	if sub := compactionEditSubSelected(&m.CompactionDraft, compactionEditRows(&m.CompactionDraft)[9], m.CEditRowCursor); sub != "tool:read" {
		t.Fatalf("entry under the cursor = %q, want tool:read", sub)
	}
	m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyRight})
	if got := m.CompactionDraft.Thresholds["tool:read"]; got != 0.41 {
		t.Errorf("tool:read stepped to %v, want 0.41", got)
	}
	if got := m.CompactionDraft.Thresholds["tool:bash/stacktrace"]; got != 0.2 {
		t.Errorf("the unselected entry moved to %v; right must step the entry under the cursor only", got)
	}

	// Over-pressing down at the end of the list stays put: leaving the sub-list
	// is left's job, so an over-press cannot change what the next left/right acts
	// on.
	m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	if m.CEditRowCursor != 1 {
		t.Errorf("down at the end of the sub-list moved the cursor to %d, want it to stay on 1", m.CEditRowCursor)
	}

	// Delete, with the cursor clamped onto what is left.
	m = compactionPress(t, m, tea.KeyPressMsg{Code: 'd', Text: "d"})
	if _, still := m.CompactionDraft.Thresholds["tool:read"]; still {
		t.Error("d did not delete the entry under the cursor")
	}
	if m.CEditRowCursor != 0 {
		t.Errorf("after deleting the last entry the sub cursor = %d, want the clamp to 0", m.CEditRowCursor)
	}
	if len(m.CompactionDraft.Thresholds) != 1 {
		t.Fatalf("overrides = %v, want the one remaining entry", m.CompactionDraft.Thresholds)
	}
	// Deleting the final entry empties the map and falls back to the row — and
	// the map stays EMPTY rather than reverting to nil, which is a real change
	// to the writer.
	m = compactionPress(t, m, tea.KeyPressMsg{Code: 'd', Text: "d"})
	if len(m.CompactionDraft.Thresholds) != 0 || m.CompactionDraft.Thresholds == nil {
		t.Errorf("overrides = %v, want an empty (not nil) map after deleting the last entry", m.CompactionDraft.Thresholds)
	}
	if m.CEditRowCursor != compactionEditRowList {
		t.Errorf("with an empty list the sub cursor = %d, want the row-list sentinel", m.CEditRowCursor)
	}
	if !compactionDraftDirty(m.CompactionDraft, m.CEditApplied) {
		t.Error("clearing every override is a change; the dirty check must say so (nil vs empty)")
	}

	// n starts a new entry, with the key spelled out because nothing on screen
	// has named it yet — and it starts from an EMPTY buffer. This is the
	// opening-keypress leak: the forwarding decision used to read m.CEditTyping
	// AFTER the mode handler had already set it, so the `n` that opened the entry
	// was replayed into the textarea that very key had just cleared, and the
	// user's own text followed it. The same rule covers `enter` on a ratio row.
	m = compactionPress(t, m, tea.KeyPressMsg{Code: 'n', Text: "n"})
	if !m.CEditTyping {
		t.Fatal("n on the overrides row must start a new entry")
	}
	if m.CEditTypeHint != "tool:<name>[/<kind>]=<0..1>" {
		t.Errorf("new-entry hint = %q, want the key shape", m.CEditTypeHint)
	}
	if m.Input.Value() != "" {
		t.Fatalf("n opened the value entry holding %q, want an empty buffer: the key that opens an entry must not also reach the textarea",
			m.Input.Value())
	}
	if echoed := ansi.Strip(m.Viewport.GetContent()); !strings.Contains(echoed, "value ▸ tool:<name>[/<kind>]=<0..1>   │  ") {
		t.Errorf("the entry line must echo an empty field, got:\n%s", echoed)
	}
	m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyEsc})
	if m.CEditTyping || m.Input.Value() != "" {
		t.Errorf("esc left typing=%v input=%q, want the entry cancelled and cleared", m.CEditTyping, m.Input.Value())
	}
	if len(m.CompactionDraft.Thresholds) != 0 {
		t.Fatalf("cancelling a new entry wrote %v", m.CompactionDraft.Thresholds)
	}

	// The whole gesture end to end: `n`, then a typed "key=value", then enter adds
	// EXACTLY that override. That is only possible when the opening `n` never
	// reaches the textarea — an entry holding "ntool:bash=0.3" is not a key the
	// parser accepts, so the user's own entry would be refused with a range
	// sentence they could not act on.
	t.Run("n plus a typed key=value adds exactly that override", func(t *testing.T) {
		added, orch, _ := compactionFixture(t, newCompactionDraft())
		compactionCursorTo(t, &added, "compaction-thresholds")
		before := len(added.CompactionDraft.Thresholds)

		added = compactionPress(t, added, tea.KeyPressMsg{Code: 'n', Text: "n"})
		if !added.CEditTyping {
			t.Fatal("n on the overrides row must start a new entry")
		}
		if added.Input.Value() != "" {
			t.Fatalf("the entry opened holding %q, want an empty field", added.Input.Value())
		}
		typed := ""
		for _, r := range "tool:bash=0.3" {
			typed += string(r)
			added = compactionPress(t, added, tea.KeyPressMsg{Code: r, Text: string(r)})
			if added.Input.Value() != typed {
				t.Fatalf("after typing %q the entry holds %q, want exactly the characters typed", typed, added.Input.Value())
			}
		}
		if added.Input.Value() != "tool:bash=0.3" {
			t.Fatalf("the entry holds %q, want exactly what was typed", added.Input.Value())
		}
		added = compactionPress(t, added, tea.KeyPressMsg{Code: tea.KeyEnter})
		if added.CEditTyping || added.CEditErr != "" {
			t.Fatalf("the typed entry left typing=%v err=%q, want it accepted", added.CEditTyping, added.CEditErr)
		}
		if got := added.CompactionDraft.Thresholds["tool:bash"]; got != 0.3 {
			t.Errorf("tool:bash = %v, want 0.3", got)
		}
		if len(added.CompactionDraft.Thresholds) != before+1 {
			t.Errorf("overrides = %v, want the %d entries it had plus exactly the one typed",
				added.CompactionDraft.Thresholds, before)
		}
		if got := added.CompactionDraft.Thresholds["tool:bash/stacktrace"]; got != 0.2 {
			t.Errorf("typing a new entry moved an existing one to %v, want 0.2", got)
		}
		if added.Input.Value() != "" {
			t.Errorf("a written entry left %q in the textarea", added.Input.Value())
		}
		if sub := compactionEditSubSelected(&added.CompactionDraft,
			compactionEditRows(&added.CompactionDraft)[added.CEditCursor], added.CEditRowCursor); sub != "tool:bash" {
			t.Errorf("after adding an entry the cursor names %q, want the entry just written", sub)
		}
		if orch.submitCount != 0 {
			t.Errorf("typing an override submitted %d prompts, want 0", orch.submitCount)
		}
	})

	// With the map EMPTY there is no entry to point at, so `enter` does not
	// descend (there is nothing to descend into) and opens the new "key=value"
	// entry instead — sub == "" is exactly that case.
	m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if !m.CEditTyping {
		t.Fatal("enter on the typable overrides row must open the entry")
	}
	if m.Input.Value() != "" {
		t.Fatalf("the new entry opened holding %q, want an empty field", m.Input.Value())
	}
	for _, r := range "tool:bash=0.3" {
		m = compactionPress(t, m, tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if got := m.CompactionDraft.Thresholds["tool:bash"]; got != 0.3 {
		t.Fatalf("new entry = %v (all: %v), want 0.3", got, m.CompactionDraft.Thresholds)
	}
	if m.CEditTyping || m.CEditErr != "" {
		t.Errorf("a written entry left typing=%v err=%q", m.CEditTyping, m.CEditErr)
	}
	// The cursor is parked on what was just written, so the new entry is visible.
	if sub := compactionEditSubSelected(&m.CompactionDraft, compactionEditRows(&m.CompactionDraft)[m.CEditCursor], m.CEditRowCursor); sub != "tool:bash" {
		t.Errorf("after adding an entry the cursor names %q, want the entry just written", sub)
	}

	// Descended, the entry opens SEEDED with the selected key — the user types
	// the score rather than retyping a key they can already see on screen.
	m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if !m.CEditTyping {
		t.Fatal("enter inside the override list must open the entry")
	}
	if m.Input.Value() != "tool:bash=" {
		t.Errorf("the entry opened as %q, want the selected key plus =", m.Input.Value())
	}
	for _, r := range "0.25" {
		m = compactionPress(t, m, tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if got := m.CompactionDraft.Thresholds["tool:bash"]; got != 0.25 {
		t.Errorf("a bare score inside the list gave %v, want 0.25 on the selected entry", got)
	}

	// n is the MAP row's key: anywhere else it is swallowed rather than opening
	// an entry that could write nothing.
	compactionCursorTo(t, &m, "compaction-profile")
	m = compactionPress(t, m, tea.KeyPressMsg{Code: 'n', Text: "n"})
	if m.CEditTyping {
		t.Error("n on a non-override row opened a value entry it cannot write")
	}
	if m.Input.Value() != "" {
		t.Errorf("n on a non-override row leaked %q into the textarea", m.Input.Value())
	}
	// And d outside the sub-list deletes nothing.
	compactionCursorTo(t, &m, "compaction-thresholds")
	before := len(m.CompactionDraft.Thresholds)
	m = compactionPress(t, m, tea.KeyPressMsg{Code: 'd', Text: "d"})
	if len(m.CompactionDraft.Thresholds) != before {
		t.Errorf("d while the cursor is on the row list deleted an override: %v", m.CompactionDraft.Thresholds)
	}
}

// TestCompactionEditorApplyRefusals pins the three refusals that run BEFORE the
// callback is reached. Each is asserted with a commit-stub call count, because
// "refused" means the adapter never ran at all — nothing was mutated, nothing
// was written.
func TestCompactionEditorApplyRefusals(t *testing.T) {
	t.Run("a mode change waits for every agent to be idle", func(t *testing.T) {
		m, orch, stubs := compactionFixture(t, newCompactionDraft())
		// The way model_picker_test.go makes an agent busy: a running state on
		// any agent, focused or not.
		m.GetAgentState("active-child").State = StateThinking

		// Move the mode, so the guard's condition (draft != applied) is true.
		compactionCursorTo(t, &m, "compaction-mode")
		m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyRight})
		if m.CompactionDraft.Mode == m.CompactionDraft.AppliedMode {
			t.Fatal("fixture bug: the mode did not change")
		}

		m = compactionPress(t, m, tea.KeyPressMsg{Code: 'y', Text: "y"})
		if stubs.commits != 0 {
			t.Fatalf("CommitCompaction ran %d times with an agent in flight, want 0", stubs.commits)
		}
		if m.CEditBusy {
			t.Error("a refused commit marked the screen busy: the refusal never reaches the callback, so there is nothing in flight")
		}
		if !m.ToastWarning {
			t.Error("the refusal must be a warning toast, like /model's")
		}
		if m.ToastMessage != "Compaction mode changes apply when all agents are idle" {
			t.Errorf("toast = %q, want the idle-required refusal", m.ToastMessage)
		}
		if m.Mode != ViewCompactionEdit {
			t.Errorf("the refusal left the editor (mode %v)", m.Mode)
		}
		if orch.submitCount != 0 {
			t.Errorf("the refusal submitted %d prompts", orch.submitCount)
		}

		// Non-vacuity: the guard is about the MODE row, not a blanket "busy
		// means nothing works". Cycling the mode back to what the run applies
		// (with the same busy agent) must let the commit through.
		for i := 0; i < 3 && m.CompactionDraft.Mode != m.CompactionDraft.AppliedMode; i++ {
			m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyRight})
		}
		if m.CompactionDraft.Mode != m.CompactionDraft.AppliedMode {
			t.Fatal("fixture bug: could not restore the applied mode")
		}
		if !m.hasActiveAgent() {
			t.Fatal("fixture bug: the busy agent is gone")
		}
		m = compactionPressCommit(t, m, tea.KeyPressMsg{Code: 'y', Text: "y"})
		if stubs.commits != 1 {
			t.Fatalf("with the mode unchanged and an agent busy, CommitCompaction ran %d times, want 1", stubs.commits)
		}
	})

	t.Run("a compaction run in flight refuses both keys", func(t *testing.T) {
		for _, key := range []string{"a", "y"} {
			m, _, stubs := compactionFixture(t, newCompactionDraft())
			m.CompactionRunning = true
			m = compactionPress(t, m, tea.KeyPressMsg{Code: rune(key[0]), Text: key})
			if stubs.commits != 0 {
				t.Fatalf("%s with a run in flight called CommitCompaction %d times", key, stubs.commits)
			}
			if m.ToastMessage != "A compaction run is in flight — apply after it finishes" || !m.ToastWarning {
				t.Errorf("%s toast = %q (warning=%v), want the in-flight refusal", key, m.ToastMessage, m.ToastWarning)
			}
			if m.CEditBusy {
				t.Errorf("%s refused, and still marked the screen busy", key)
			}
		}
	})

	t.Run("no commit callback refuses with the not-wired sentence", func(t *testing.T) {
		m, _, stubs := compactionFixture(t, newCompactionDraft())
		m.CommitCompaction = nil
		m = compactionPress(t, m, tea.KeyPressMsg{Code: 'y', Text: "y"})
		if stubs.commits != 0 {
			t.Fatalf("CommitCompaction was counted %d times with a nil callback", stubs.commits)
		}
		if m.ToastMessage != compactionEditNotWired || !m.ToastWarning {
			t.Errorf("toast = %q (warning=%v), want %q", m.ToastMessage, m.ToastWarning, compactionEditNotWired)
		}
		if m.CEditBusy {
			t.Error("the not-wired refusal marked the screen busy, so the next key would be refused for the wrong reason")
		}
		if m.Mode != ViewCompactionEdit {
			t.Errorf("the refusal closed the editor (mode %v)", m.Mode)
		}
	})
}

// TestCompactionEditorCommitRunsOffTheUpdateGoroutine pins the SHAPE of the
// commit, which is the whole of the deadlock fix.
//
// THE BUG WAS NOT A WRONG VALUE, it was a wrong goroutine: applyCommit called
// CommitCompaction inline, and the adapter re-applies the gate on the pipeline,
// whose status sink — like the holder's footer-facts push — delivers into the
// program with p.Send. p.Send is an UNBUFFERED channel send whose only reader is
// the Update goroutine, and that goroutine was sitting inside commit(). Permanent
// self-deadlock (SIGQUIT: tea.go <- main.go <- pipeline.go publishStatus <-
// gate.go <- compaction_live_tui.go commit <- update.go). No test in this repo
// could see it: no test runs a tea.Program, and the stub's "push" is a function
// call that returns instead of a channel into a loop.
//
// So the assertions are structural:
//
//  1. pressing `y` returns a NON-NIL tea.Cmd and has committed NOTHING by the
//     time Update returns (the work is scheduled, not done);
//  2. Update also set CEditBusy and both surfaces say the change is in flight;
//  3. a second `a`/`y` while busy never reaches the adapter — a double `y` would
//     write config.json twice, from a draft that commit had already taken;
//  4. invoking the Cmd produces the compactionEditResultMsg that clears the busy
//     flag and lands the field refresh, so the flag is a latch and not a lock.
func TestCompactionEditorCommitRunsOffTheUpdateGoroutine(t *testing.T) {
	m, orch, stubs := compactionFixture(t, newCompactionDraft())
	stubs.outcome = CompactionEditOutcome{
		Applied: true, Saved: true, Applies: true,
		Mode:               config.CompactionModeEnabled,
		WrittenPath:        "/tmp/x/config.json",
		Autocompact:        true,
		AutocompactPercent: 77,
	}
	compactionCursorTo(t, &m, "compaction-mode")
	m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyRight})

	// 1. The key hands the work over; it does not do it.
	updated, cmd := m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	inFlight, ok := updated.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want tui.Model", updated)
	}
	if cmd == nil {
		t.Fatal("`y` returned a nil tea.Cmd: the commit ran on the Update goroutine, and the adapter's p.Send has no reader there — that is the self-deadlock")
	}
	if stubs.commits != 0 {
		t.Fatalf("CommitCompaction had already run %d time(s) when Update returned; it must run on the returned command goroutine", stubs.commits)
	}

	// 2. In flight, and visibly so.
	if !inFlight.CEditBusy {
		t.Fatal("Update set no CEditBusy: the next keystroke cannot tell a running commit from an idle screen")
	}
	if got := inFlight.GetAgentState(inFlight.Focused.ID()).StatusText; got != compactionEditBusyStatus {
		t.Errorf("footer status = %q, want the in-flight notice %q", got, compactionEditBusyStatus)
	}
	rendered := ansi.Strip(inFlight.Viewport.GetContent())
	if !strings.Contains(rendered, "applying change") || !strings.Contains(rendered, "y/a disabled") {
		t.Errorf("the editor must show the commit is in flight and that y/a are refused, got:\n%s", rendered)
	}

	// 3. A second commit key is a no-op with a warning, not a second commit.
	blocked := compactionPress(t, inFlight, tea.KeyPressMsg{Code: 'a', Text: "a"})
	if stubs.commits != 0 {
		t.Fatalf("a second commit key while one was in flight called CommitCompaction %d time(s): the same draft would be applied twice and config.json written twice", stubs.commits)
	}
	if blocked.ToastMessage != compactionEditBusyToast || !blocked.ToastWarning {
		t.Errorf("busy toast = %q (warning=%v), want %q as a warning", blocked.ToastMessage, blocked.ToastWarning, compactionEditBusyToast)
	}
	if !blocked.CEditBusy {
		t.Error("the refused second key cleared the in-flight flag")
	}
	if blocked.Mode != ViewCompactionEdit {
		t.Errorf("the busy refusal left the editor (mode %v)", blocked.Mode)
	}

	// 4. The command goroutine's half: run the Cmd, feed its msg back.
	done := compactionDeliver(t, blocked, cmd)
	if stubs.commits != 1 || len(stubs.persisted) != 1 || !stubs.persisted[0] {
		t.Fatalf("the command goroutine ran the adapter %d time(s) with persist=%v, want once with [true]", stubs.commits, stubs.persisted)
	}
	if done.CEditBusy {
		t.Error("compactionEditResultMsg landed without clearing CEditBusy: every later commit would be refused")
	}
	if done.CEditOutcome == nil || !done.CEditOutcome.Applied {
		t.Errorf("CEditOutcome = %+v, want the applied outcome", done.CEditOutcome)
	}
	if !done.CompactionApplies || done.JevAutocompactPercent != 77 {
		t.Errorf("the result did not refresh the model: Applies=%v percent=%d", done.CompactionApplies, done.JevAutocompactPercent)
	}
	if got := done.GetAgentState(done.Focused.ID()).StatusText; got == compactionEditBusyStatus {
		t.Error("the in-flight footer row outlived the commit")
	}
	if after := ansi.Strip(done.Viewport.GetContent()); strings.Contains(after, "y/a disabled") {
		t.Errorf("the screen still claims the keys are disabled after the commit reported:\n%s", after)
	}

	// And a fresh key after the result commits again — the guard bounded one
	// commit, it is not a one-shot lock on the screen.
	again := compactionPressCommit(t, done, tea.KeyPressMsg{Code: 'a', Text: "a"})
	if stubs.commits != 2 {
		t.Errorf("after one commit reported, a fresh `a` ran the adapter %d time(s) in total, want 2", stubs.commits)
	}
	if again.CEditBusy {
		t.Error("the second commit left the screen busy")
	}
	if orch.submitCount != 0 {
		t.Errorf("committing compaction settings submitted %d prompts, want 0", orch.submitCount)
	}
}

// TestCompactionEditorRunsTheDeferredConfigMutationOnUpdate pins the other half
// of the commit's goroutine split — the half
// TestCompactionEditorCommitRunsOffTheUpdateGoroutine cannot see. The shared
// *config.Config has no lock, so it has ONE writer by convention: Update, where
// the theme pick, `/infobar` and `/timestamps` hand the WHOLE struct to
// config.SaveConfig and the model picker copies it. commit() runs on a command
// goroutine, so it hands its in-memory mutation back as outcome.CommitLive and
// finishCompactionCommit runs it here.
//
// The ORDER is the assertion: "called eventually" would also pass a commit that
// did the write itself, which is exactly the race.
//
//  1. pressing `y` runs nothing;
//  2. RUNNING the returned Cmd — the command goroutine's half, where commit()
//     lives — still runs nothing, and the message it produced carries the
//     callback non-nil;
//  3. delivering that message runs it exactly once, and the document it stands
//     for is the one that moved.
//
// A nil CommitLive (every refusal, every `a`, every no-change commit) must
// survive delivery too, which is the case every other test in this file has
// always exercised and which the last block restates here.
func TestCompactionEditorRunsTheDeferredConfigMutationOnUpdate(t *testing.T) {
	m, _, stubs := compactionFixture(t, newCompactionDraft())

	// Stands for main.go's shared document: the pointer the rest of the process
	// reads, which only Update may write.
	live := &config.Config{CompactionMode: config.CompactionModeShadow, CompactionThreshold: 0.42}
	calls := 0
	stubs.outcome = CompactionEditOutcome{
		Applied: true, Saved: true, Applies: true,
		Mode: config.CompactionModeEnabled,
		CommitLive: func() {
			calls++
			live.CompactionMode = config.CompactionModeEnabled
			live.CompactionThreshold = 0.33
		},
	}

	updated, cmd := m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	inFlight, ok := updated.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want tui.Model", updated)
	}
	if cmd == nil {
		t.Fatal("`y` returned no tea.Cmd: with no command goroutine there is nothing to hand the mutation back from")
	}
	if calls != 0 {
		t.Fatalf("Update ran the deferred Config mutation %d time(s) before any command ran", calls)
	}

	// 2. The command goroutine's half, stopped at the message.
	msgs := compactionCmdMsgs(t, cmd)
	if calls != 0 {
		t.Fatalf("running the commit's command ran the live-Config mutation itself (%d call(s)): commit() is off Update, and that is the second writer CommitLive exists to remove", calls)
	}
	if live.CompactionThreshold != 0.42 {
		t.Errorf("the shared Config moved before its message was delivered: %v, want the previous 0.42", live.CompactionThreshold)
	}
	var carried CompactionEditOutcome
	found := false
	for _, msg := range msgs {
		if result, ok := msg.(compactionEditResultMsg); ok {
			carried, found = result.out, true
		}
	}
	if !found {
		t.Fatal("the commit's command produced no compactionEditResultMsg")
	}
	if carried.CommitLive == nil {
		t.Fatal("the outcome the message carried has no CommitLive, so the live Config will never agree with the file the commit wrote")
	}

	// 3. Delivery is what runs it — once, and no earlier.
	done := inFlight
	for _, msg := range msgs {
		nextModel, _ := done.Update(msg)
		next, ok := nextModel.(Model)
		if !ok {
			t.Fatalf("Update(%T) returned %T, want tui.Model", msg, nextModel)
		}
		done = next
	}
	if calls != 1 {
		t.Fatalf("delivering the commit's message ran CommitLive %d time(s), want exactly 1", calls)
	}
	if live.CompactionMode != config.CompactionModeEnabled || live.CompactionThreshold != 0.33 {
		t.Errorf("after delivery the shared Config says %q/%v, want enabled/0.33", live.CompactionMode, live.CompactionThreshold)
	}
	if done.CEditBusy {
		t.Error("the delivered commit left the screen busy")
	}

	// A nil callback is the ordinary outcome, not a crash: refusals, `a` and
	// no-change commits all leave it unset.
	stubs.outcome = CompactionEditOutcome{Applied: true, Mode: config.CompactionModeShadow}
	after := compactionPressCommit(t, done, tea.KeyPressMsg{Code: 'a', Text: "a"})
	if calls != 1 {
		t.Errorf("a nil-CommitLive commit invoked the previous one again (%d call(s))", calls)
	}
	if after.CEditBusy {
		t.Error("the second commit left the screen busy")
	}
	if after.CEditOutcome == nil || !after.CEditOutcome.Applied {
		t.Errorf("the nil-CommitLive outcome did not land: %+v", after.CEditOutcome)
	}
}

// TestCompactionEditorLongRefusalWraps is the other half of "the refusal is the
// answer": it has to be READABLE.
//
// The unwired refusal is a long sentence that ENDS in the actionable next step
// (`late -check-compaction`). Rendered with truncateWithEllipsis it lost exactly
// that: on a 140-column terminal the user saw "…or no sc…" and nothing else, so
// the screen answered "why was I refused" and not "what do I do now". Outcome,
// scope and advisory lines now WRAP into the scrolling viewport; table rows keep
// truncating, because a wrapped row would misalign its columns.
func TestCompactionEditorLongRefusalWraps(t *testing.T) {
	const refusal = "refusing to apply compaction-mode, compaction-threshold: this run built no compaction pipeline — " +
		"compaction-mode was \"shadow\" at startup, or no scoring backend resolved — so there is nothing here " +
		"to apply to, and nothing was changed. Run late -check-compaction to vet the backend, or restart late " +
		"so the saved value takes effect."

	m, _, stubs := compactionFixture(t, newCompactionDraft())
	stubs.outcome = CompactionEditOutcome{Refused: refusal}
	m = compactionPressCommit(t, m, tea.KeyPressMsg{Code: 'y', Text: "y"})

	content := ansi.Strip(m.Viewport.GetContent())
	if !strings.Contains(content, "late -check-compaction") {
		t.Errorf("the refusal's actionable tail must be on screen, got:\n%s", content)
	}
	// The whole sentence survives, in order: joining the wrapped rows back
	// together reproduces it, which no amount of truncating would do.
	joined := strings.Join(strings.Fields(strings.ReplaceAll(content, "\n", " ")), " ")
	if !strings.Contains(joined, strings.Join(strings.Fields("refused: "+refusal), " ")) {
		t.Errorf("the wrapped refusal lost words.\njoined: %s\nwant:   %s", joined, refusal)
	}

	lines := strings.Split(content, "\n")
	refusedRows := 0
	for _, line := range lines {
		if strings.Contains(line, "refused:") || strings.Contains(line, "check-compaction") ||
			strings.Contains(line, "compaction pipeline") {
			refusedRows++
		}
	}
	if refusedRows < 2 {
		t.Errorf("a %d-character refusal rendered on %d row(s); it must wrap instead of truncating:\n%s",
			len(refusal), refusedRows, content)
	}
	for i, line := range lines {
		if n := lipgloss.Width(line); n > 120 {
			t.Errorf("line %d is %d cells wide on a 120-column terminal: %q", i+1, n, line)
		}
	}
}

// TestCompactionEditorApplySuccess pins the half of the commit that only the TUI
// can do: the outcome's post-commit values land on the Model (main.go no longer
// holds a pointer into it), and every fact the outcome carries is printed.
func TestCompactionEditorApplySuccess(t *testing.T) {
	outcome := CompactionEditOutcome{
		Applied:            true,
		Saved:              true,
		Applies:            true,
		Mode:               config.CompactionModeEnabled,
		WrittenPath:        "/tmp/x/config.json",
		BackupPath:         "/tmp/x/config.json.bak",
		Scope:              []string{"scope: wrote the USER layer", "scope: durable home, survives the run"},
		Advisories:         []string{"compaction-threshold is also set by -compaction-threshold", "context-size-tokens is unset"},
		Autocompact:        true,
		AutocompactPercent: 88,
		HandoffPercent:     75,
	}

	t.Run("y saves and applies, and every line is rendered", func(t *testing.T) {
		m, orch, stubs := compactionFixture(t, newCompactionDraft())
		stubs.outcome = outcome
		stubs.mutateReceived = true // the adapter must get a copy it can scribble on
		compactionCursorTo(t, &m, "compaction-mode")
		m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyRight}) // mode now differs from applied
		beforeDraft := m.CompactionDraft.Clone()
		beforeRoles := slices.Clone(m.CompactionDraft.ProtectedRoles)
		m = compactionPressCommit(t, m, tea.KeyPressMsg{Code: 'y', Text: "y"})

		if stubs.commits != 1 {
			t.Fatalf("CommitCompaction called %d times for one y, want 1", stubs.commits)
		}
		if len(stubs.persisted) != 1 || !stubs.persisted[0] {
			t.Errorf("y passed persist=%v, want [true]", stubs.persisted)
		}
		// The adapter is handed the screen's CURRENT values, not the ones the
		// editor opened with.
		if stubs.sent.Mode != m.CompactionDraft.Mode ||
			stubs.sent.MaxElidePercent != m.CompactionDraft.MaxElidePercent ||
			stubs.sent.Thresholds["tool:read"] != 0.4 {
			t.Errorf("CommitCompaction received mode=%q elide=%d overrides=%v, want the draft on screen (%q/%d)",
				stubs.sent.Mode, stubs.sent.MaxElidePercent, stubs.sent.Thresholds,
				m.CompactionDraft.Mode, m.CompactionDraft.MaxElidePercent)
		}
		// The draft handed over is a COPY: the adapter scribbled on it (mode, a
		// percentage, a map entry, a role, the tri-state pointee) and none of
		// that may show up back on the screen.
		if m.CompactionDraft.Mode != beforeDraft.Mode ||
			m.CompactionDraft.MaxElidePercent != beforeDraft.MaxElidePercent ||
			!slices.Equal(m.CompactionDraft.ProtectedRoles, beforeRoles) ||
			len(m.CompactionDraft.Thresholds) != len(beforeDraft.Thresholds) {
			t.Errorf("CommitCompaction received the screen's own draft: it now reads mode=%q elide=%d roles=%v overrides=%v",
				m.CompactionDraft.Mode, m.CompactionDraft.MaxElidePercent,
				m.CompactionDraft.ProtectedRoles, m.CompactionDraft.Thresholds)
		}
		// The three model fields only this call can set.
		if !m.CompactionApplies {
			t.Error("CompactionApplies was not set from the outcome")
		}
		if !m.JevAutocompact {
			t.Error("JevAutocompact was not set from the outcome")
		}
		if m.JevAutocompactPercent != 88 {
			t.Errorf("JevAutocompactPercent = %d, want 88", m.JevAutocompactPercent)
		}
		if m.CompactionHandoffPercent != 75 {
			t.Errorf("CompactionHandoffPercent = %d, want 75", m.CompactionHandoffPercent)
		}
		// The (!live) baseline moves with the apply, or a row would keep
		// accusing an edit that just took effect.
		if m.CompactionDraft.AppliedMode != config.CompactionModeEnabled {
			t.Errorf("AppliedMode = %q, want the outcome's mode", m.CompactionDraft.AppliedMode)
		}
		rendered := ansi.Strip(m.Viewport.GetContent())
		for _, want := range []string{
			"applied to this session; wrote to " + outcome.WrittenPath,
			"backup of the previous file: " + outcome.BackupPath,
			outcome.Scope[0],
			outcome.Scope[1],
			"advisory: " + outcome.Advisories[0],
			"advisory: " + outcome.Advisories[1],
		} {
			if !strings.Contains(rendered, want) {
				t.Errorf("the outcome block is missing %q, got:\n%s", want, rendered)
			}
		}
		// The (!live) marker on the mode row is gone after the apply.
		if strings.Contains(rendered, "(!live)") {
			t.Errorf("after a successful apply the table still claims the run disagrees:\n%s", rendered)
		}
		if strings.Contains(rendered, "refused:") {
			t.Errorf("a successful commit printed a refusal:\n%s", rendered)
		}
		if orch.submitCount != 0 {
			t.Errorf("saving compaction settings submitted %d prompts", orch.submitCount)
		}
	})

	t.Run("a applies without saving", func(t *testing.T) {
		m, _, stubs := compactionFixture(t, newCompactionDraft())
		stubs.outcome = CompactionEditOutcome{Applied: true, Saved: false, Mode: config.CompactionModeShadow}
		m = compactionPressCommit(t, m, tea.KeyPressMsg{Code: 'a', Text: "a"})
		if stubs.commits != 1 || len(stubs.persisted) != 1 || stubs.persisted[0] {
			t.Fatalf("a called CommitCompaction %d time(s) with persist=%v, want once with false", stubs.commits, stubs.persisted)
		}
		rendered := ansi.Strip(m.Viewport.GetContent())
		// The literal sentence is the difference between `a` and `y`, and a
		// word like "applied" alone does not say whether a file changed.
		if !strings.Contains(rendered, "nothing was written") {
			t.Errorf("a non-persisted apply must print %q, got:\n%s", "nothing was written", rendered)
		}
		if strings.Contains(rendered, "wrote to") {
			t.Errorf("`a` printed a write:\n%s", rendered)
		}
	})

	t.Run("a refusal is printed and moves no model field", func(t *testing.T) {
		m, _, stubs := compactionFixture(t, newCompactionDraft())
		m.CompactionApplies = false
		m.JevAutocompact = false
		m.JevAutocompactPercent = 55
		// The refusal outcome claims Applies/ Autocompact anyway: applying them
		// would make the screen say the run does something it just refused to do.
		stubs.outcome = CompactionEditOutcome{
			Refused:            "refusing to switch compaction-mode to \"enabled\": no scorer resolved",
			Applies:            true,
			Autocompact:        true,
			AutocompactPercent: 99,
		}
		compactionCursorTo(t, &m, "compaction-mode")
		m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyRight})
		m = compactionPressCommit(t, m, tea.KeyPressMsg{Code: 'y', Text: "y"})

		if stubs.commits != 1 {
			t.Fatalf("the adapter ran %d times, want 1 (the refusal came from it)", stubs.commits)
		}
		if m.CompactionApplies {
			t.Error("CompactionApplies was set from a REFUSED outcome")
		}
		if m.JevAutocompact || m.JevAutocompactPercent != 55 {
			t.Errorf("a refused outcome moved the autocompact fields to %v/%d", m.JevAutocompact, m.JevAutocompactPercent)
		}
		if m.CompactionDraft.AppliedMode != config.CompactionModeShadow {
			t.Errorf("a refused commit re-baselined AppliedMode to %q", m.CompactionDraft.AppliedMode)
		}
		rendered := ansi.Strip(m.Viewport.GetContent())
		if !strings.Contains(rendered, "refused: refusing to switch compaction-mode to \"enabled\": no scorer resolved") {
			t.Errorf("the refusal text must be printed verbatim, got:\n%s", rendered)
		}
		if strings.Contains(rendered, "wrote to") {
			t.Errorf("a refusal printed a write:\n%s", rendered)
		}
		// The edit the user made is still there, still pending — a refusal does
		// not silently revert the screen.
		if !strings.Contains(rendered, "(!live)") {
			t.Errorf("after a refusal the pending edit must still be marked, got:\n%s", rendered)
		}
	})

	// Applied and Refused are INDEPENDENT: the live apply SUCCEEDED and only the
	// SAVE was refused, so the process really took the values while no file
	// changed. The refresh used to be gated on `Refused == ""`, which left
	// CompactionApplies stale — and that is not a display bug: it is the
	// authoritative gate for the 413 payload-recovery trigger
	// (maybePayloadRecoveryCompaction), so the TUI would refuse to recover a
	// request it can now shrink, the rows would keep accusing an edit that took
	// effect, and esc would claim the changes were discarded.
	t.Run("an applied commit whose save was refused still refreshes the model", func(t *testing.T) {
		const refusal = "refusing to write /tmp/x/config.json: permission denied"
		m, orch, stubs := compactionFixture(t, newCompactionDraft())
		// Values the refresh must visibly move, so a stale field cannot pass by
		// coincidence (the fixture's draft already autocompacts at 99).
		m.CompactionApplies = false
		m.JevAutocompact = false
		m.JevAutocompactPercent = 55
		stubs.outcome = CompactionEditOutcome{
			Applied:            true,
			Saved:              false,
			Applies:            true,
			Mode:               config.CompactionModeEnabled,
			Autocompact:        true,
			AutocompactPercent: 77,
			Refused:            refusal,
		}

		compactionCursorTo(t, &m, "compaction-mode")
		m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyRight})
		if m.CompactionDraft.Mode != config.CompactionModeEnabled {
			t.Fatalf("fixture bug: the mode stepped to %q, want it to differ from the applied one",
				m.CompactionDraft.Mode)
		}
		m = compactionPressCommit(t, m, tea.KeyPressMsg{Code: 'a', Text: "a"})
		if stubs.commits != 1 || len(stubs.persisted) != 1 || stubs.persisted[0] {
			t.Fatalf("CommitCompaction ran %d time(s) with persist=%v, want once with false",
				stubs.commits, stubs.persisted)
		}

		// (i) the 413 gate opens — the field the bug left stale.
		if !m.CompactionApplies {
			t.Error("CompactionApplies stayed false although the live apply succeeded: the 413 payload-recovery trigger would stay inert")
		}
		// (ii) both autocompact fields.
		if !m.JevAutocompact {
			t.Error("JevAutocompact stayed false although the live apply succeeded")
		}
		if m.JevAutocompactPercent != 77 {
			t.Errorf("JevAutocompactPercent = %d, want the outcome's 77", m.JevAutocompactPercent)
		}
		// (iii) the (!live) baseline moves to what the run now applies.
		if m.CompactionDraft.AppliedMode != config.CompactionModeEnabled {
			t.Errorf("AppliedMode = %q, want the outcome's mode %q",
				m.CompactionDraft.AppliedMode, config.CompactionModeEnabled)
		}
		// (iv) the state of record re-baselines: PENDING CHANGES then lists only
		// what changes AFTER the commit, and esc cannot claim a discard.
		if compactionDraftDirty(m.CompactionDraft, m.CEditApplied) {
			t.Error("CEditApplied was not re-baselined by an apply that took effect")
		}
		rendered := ansi.Strip(m.Viewport.GetContent())
		if !strings.Contains(rendered, "PENDING CHANGES (0)") {
			t.Errorf("after an applied commit the pending list must be empty, got:\n%s", rendered)
		}
		if strings.Contains(rendered, "(!live)") {
			t.Errorf("an edit the process took is still marked (!live):\n%s", rendered)
		}
		// (v) and the refusal is still on screen: the file did NOT change, which
		// is the one fact the user must not be left to guess.
		if !strings.Contains(rendered, "refused: "+refusal) {
			t.Errorf("the save refusal must be printed verbatim, got:\n%s", rendered)
		}
		if strings.Contains(rendered, "wrote to") {
			t.Errorf("a refused save printed a write:\n%s", rendered)
		}
		if orch.submitCount != 0 {
			t.Errorf("applying compaction settings submitted %d prompts, want 0", orch.submitCount)
		}
	})

	// The other half of the same rule: Applied is the only gate, so an outcome
	// that applied nothing moves NOTHING however it is otherwise filled in.
	t.Run("an outcome with Applied=false moves nothing", func(t *testing.T) {
		m, _, stubs := compactionFixture(t, newCompactionDraft())
		m.CompactionApplies = false
		m.JevAutocompact = false
		m.JevAutocompactPercent = 55
		stubs.outcome = CompactionEditOutcome{
			Applied:            false,
			Saved:              true,
			Applies:            true,
			Mode:               config.CompactionModeEnabled,
			Autocompact:        true,
			AutocompactPercent: 77,
			Refused:            "x",
		}
		compactionCursorTo(t, &m, "compaction-threshold")
		m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyRight})
		beforeDraft := m.CompactionDraft.Clone()
		beforeApplied := m.CEditApplied.Clone()

		m = compactionPressCommit(t, m, tea.KeyPressMsg{Code: 'a', Text: "a"})
		if stubs.commits != 1 {
			t.Fatalf("CommitCompaction ran %d times, want 1 (the refusal came from it)", stubs.commits)
		}
		if m.CompactionApplies {
			t.Error("CompactionApplies was set from an outcome that applied nothing")
		}
		if m.JevAutocompact || m.JevAutocompactPercent != 55 {
			t.Errorf("the autocompact fields moved to %v/%d on an outcome that applied nothing",
				m.JevAutocompact, m.JevAutocompactPercent)
		}
		// AppliedMode and AppliedThreshold included: the (!live) markers compare
		// against them, and moving them would clear a marker for an edit that
		// never reached the process.
		if !reflect.DeepEqual(m.CompactionDraft, beforeDraft) {
			t.Errorf("an unapplied outcome rewrote the draft's baselines: %+v -> %+v", beforeDraft, m.CompactionDraft)
		}
		if !reflect.DeepEqual(m.CEditApplied, beforeApplied) {
			t.Errorf("an unapplied outcome re-baselined the state of record: %+v -> %+v", beforeApplied, m.CEditApplied)
		}
		if !compactionDraftDirty(m.CompactionDraft, m.CEditApplied) {
			t.Error("the edit is still unapplied, so the draft must still read as dirty")
		}
		rendered := ansi.Strip(m.Viewport.GetContent())
		if !strings.Contains(rendered, "refused: x") {
			t.Errorf("the refusal must still be printed, got:\n%s", rendered)
		}
		if !strings.Contains(rendered, "(!live)") {
			t.Errorf("the unapplied edit must still be marked, got:\n%s", rendered)
		}
	})
}

// TestCompactionEditorCloseDiscardNotice: esc throws the draft away, and the
// notice says so only when something really would be thrown away — including
// not saying it right after a commit that already applied the changes.
func TestCompactionEditorCloseDiscardNotice(t *testing.T) {
	const discardNotice = "compaction editor closed — unapplied changes discarded"

	t.Run("a clean editor closes silently", func(t *testing.T) {
		m, _, _ := compactionFixture(t, newCompactionDraft())
		s := m.GetAgentState(m.Focused.ID())
		s.StatusText = ""
		m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyEsc})
		if m.Mode != ViewChat {
			t.Fatalf("Mode = %v, want ViewChat", m.Mode)
		}
		if got := m.GetAgentState(m.Focused.ID()).StatusText; got != "" {
			t.Errorf("StatusText = %q after closing a clean editor, want nothing claimed", got)
		}
	})

	t.Run("a dirty editor says the changes were discarded", func(t *testing.T) {
		m, _, stubs := compactionFixture(t, newCompactionDraft())
		s := m.GetAgentState(m.Focused.ID())
		s.StatusText = ""
		compactionCursorTo(t, &m, "compaction-max-elide-percent")
		m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyRight})
		if !compactionDraftDirty(m.CompactionDraft, m.CEditApplied) {
			t.Fatal("fixture bug: the edit did not make the draft dirty")
		}
		if stubs.commits != 0 {
			t.Fatalf("stepping a row committed %d times", stubs.commits)
		}
		m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyEsc})
		if got := m.GetAgentState(m.Focused.ID()).StatusText; got != discardNotice {
			t.Errorf("StatusText = %q, want the discard notice %q", got, discardNotice)
		}
	})

	t.Run("closing after a successful commit does not claim a discard", func(t *testing.T) {
		m, _, stubs := compactionFixture(t, newCompactionDraft())
		stubs.outcome = CompactionEditOutcome{
			Applied: true, Saved: true, Mode: config.CompactionModeShadow,
			WrittenPath: "/tmp/x/config.json", AutocompactPercent: 99,
		}
		compactionCursorTo(t, &m, "compaction-max-elide-percent")
		m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyRight})
		before := m.CompactionDraft.MaxElidePercent
		m = compactionPressCommit(t, m, tea.KeyPressMsg{Code: 'y', Text: "y"})
		if stubs.commits != 1 {
			t.Fatalf("CommitCompaction ran %d times, want 1", stubs.commits)
		}
		// The edit is real and still on screen — it is simply no longer
		// unapplied, which is exactly what the re-baseline is for.
		if m.CompactionDraft.MaxElidePercent != before {
			t.Errorf("the commit moved the draft value to %d", m.CompactionDraft.MaxElidePercent)
		}
		if compactionDraftDirty(m.CompactionDraft, m.CEditApplied) {
			t.Error("the state of record was not re-baselined by the commit")
		}
		if got := ansi.Strip(m.Viewport.GetContent()); !strings.Contains(got, "PENDING CHANGES (0)") {
			t.Errorf("after a commit the pending list must be empty, got:\n%s", got)
		}

		s := m.GetAgentState(m.Focused.ID())
		s.StatusText = ""
		m = compactionPress(t, m, tea.KeyPressMsg{Code: tea.KeyEsc})
		if got := m.GetAgentState(m.Focused.ID()).StatusText; got != "" {
			t.Errorf("StatusText = %q after closing right after a commit; the re-baseline must make the discard notice impossible", got)
		}
	})
}

// compactionTestAppBgSgr is appBgColor #0B0C0E as a truecolor SGR parameter
// string (the same hardcoded-fragment pattern todo_pane_test.go and
// compaction_status_test.go use).
const compactionTestAppBgSgr = "48;2;11;12;14"

// TestCompactionEditorRenderSafety renders the editor with a draft no config
// could produce — a 200-character override key, an empty backend, 40 roles —
// and asserts two things: the renderer survives it, and every painted run keeps
// the app background. sanitizeVTE re-asserts appBgColor after every SGR reset,
// so one unstyled or foreign-background run stripes a colour across the whole
// line.
func TestCompactionEditorRenderSafety(t *testing.T) {
	longKey := "tool:" + strings.Repeat("a-very-long-tool-name/", 12) + "stacktrace"
	roles := make([]string, 0, 40)
	for i := 0; i < 40; i++ {
		roles = append(roles, "role_"+strings.Repeat("x", 1+i%20))
	}
	draft := CompactionDraft{
		Mode:               "",         // a run that carries no answer at all
		AppliedMode:        "sideways", // and an applied value outside the vocabulary
		Backend:            "",         // "none resolved"
		Layer:              "",         // no destination resolved
		Threshold:          0.0001,     // below the row's precision
		AppliedThreshold:   0.9999,     // (!live) on a value that renders "<0.01"
		MaxElidePercent:    1000,       // out of range from a corrupt config
		ProtectedRoles:     roles,      // 40 entries, none of them real
		QuarantineRejected: nil,        // the tri-state's unset rendering
		FlagOverrides:      []string{"compaction-threshold", "compaction-mode"},
		Thresholds: map[string]float64{
			longKey:                0.5,
			"tool:read":            0.0001,
			"tool:bash/stacktrace": 1,
		},
	}

	// Three states of the screen: row list, descended into the 40-role list,
	// and descended with a value entry open.
	states := []struct {
		name    string
		cursor  int
		sub     int
		typing  bool
		errText string
		outcome *CompactionEditOutcome
	}{
		{"row list", 0, compactionEditRowList, false, "", nil},
		{"role sub-list", 8, 0, false, "", nil},
		{"override sub-list with an error and an outcome", 9, 1, true, "a rejected entry",
			&CompactionEditOutcome{Refused: "refused: no scorer resolved"}},
	}
	for _, st := range states {
		t.Run(st.name, func(t *testing.T) {
			isolateConfigHome(t)
			m := NewModel(&mockOrchestrator{}, nil, &config.Config{})
			m.SetSize(120, 40)
			m.CompactionDraft = draft
			m.CEditApplied = draft.Clone()
			m.Mode = ViewCompactionEdit
			m.CEditCursor = st.cursor
			m.CEditRowCursor = st.sub
			m.CEditTyping = st.typing
			m.CEditErr = st.errText
			m.CEditOutcome = st.outcome
			if st.typing {
				m.Input.SetValue("tool:=oops")
			}

			m.updateViewport() // must not panic
			content := m.Viewport.GetContent()
			if content == "" {
				t.Fatal("the editor painted nothing")
			}
			for i, line := range strings.Split(content, "\n") {
				plain := ansi.Strip(line)
				if plain == "" {
					continue
				}
				if !strings.Contains(line, compactionTestAppBgSgr) {
					t.Errorf("line %d (%q) has no app-background run; sanitizeVTE would stripe it", i+1, plain)
				}
				if other := strings.Count(line, "48;") - strings.Count(line, compactionTestAppBgSgr); other != 0 {
					t.Errorf("line %d (%q) paints %d background(s) that are not appBgColor", i+1, plain, other)
				}
			}
			// Every row is on screen, bounded by the viewport: a row whose
			// rendered width exceeded the viewport would wrap and misalign the
			// scope column, which is the one column that says what a keypress
			// is worth.
			lines := strings.Split(ansi.Strip(content), "\n")
			for i, line := range lines {
				if n := lipgloss.Width(line); n > 120 {
					t.Errorf("line %d is %d cells wide on a 120-column terminal: %q", i+1, n, line)
				}
			}
			if plain := ansi.Strip(content); !strings.Contains(plain, "compaction-backend") ||
				!strings.Contains(plain, "none resolved") {
				t.Errorf("an empty backend must still render the read-only row with its answer, got:\n%s", plain)
			}
		})
	}
}
