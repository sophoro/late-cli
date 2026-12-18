package tui

import (
	"context"
	"errors"
	"fmt"
	"late/internal/client"
	"late/internal/common"
	"late/internal/config"
	"late/internal/configenv"
	"late/internal/git"
	"late/internal/session"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// StreamMsg is the TUI-wrapper for session stream events
type StreamMsg struct {
	Result common.StreamResult
	Err    error
	Done   bool
}

type clearToastMsg struct{}

const messageHookIndicatorDelay = 400 * time.Millisecond

type composeFinishedMsg struct {
	content string
	err     error
}

type rewindComposeFinishedMsg struct {
	index   int
	content string
	err     error
}

// pluginCommandResultMsg carries the outcome of an asynchronously executed
// plugin slash-command handler. Handlers run off the TUI update loop (a
// slow plugin script must not freeze input and rendering), so the result
// is delivered back as a message.
type pluginCommandResultMsg struct {
	cmd     string // the full input as typed (for plain-prompt fall-through)
	name    string // the slash command name
	output  string
	handled bool
	err     error
}

// compactionUnavailableStatus is the status shown when /jev-compact-context
// fires with no compaction pipeline wired (compaction-mode off, or the
// System One backend never resolved, so there is no scorer to run). The
// second sentence is the next action rather than a restatement:
// `-compaction-assess` reads the shadow log and the resolved backend, says
// which knob is missing, and prints the plan that would fix it — so a user
// whose scorer never resolved gets a command to run, not a dead end.
const compactionUnavailableStatus = "compaction unavailable — enable compaction-mode first. Run `late -compaction-assess` to see what is missing"

// compactionResultMsg carries the outcome of one full-history context
// compaction run (/jev-compact-context or the auto-trigger). The run
// executes off the TUI update loop — network scoring can take seconds — so
// the report is delivered back as a message.
type compactionResultMsg struct {
	report session.CompactionReport
	err    error
	epoch  uint64
}

type historyTokensUpdatedMsg struct {
	agentID string
	epoch   uint64
	tokens  int
}

type historyGenProvider interface {
	HistoryGen() uint64
}

func historyGenFor(orch common.Orchestrator) (uint64, bool) {
	if orch == nil {
		return 0, false
	}
	if p, ok := orch.(historyGenProvider); ok {
		return p.HistoryGen(), true
	}
	return 0, false
}

// compactionNoticeTarget resolves which AppState a notice belongs to WITHOUT
// creating one. A notice can arrive for an agent that has just finished and been
// removed from the tree (the hook fires on the executor's goroutine, the tree is
// torn down on the Update goroutine — the ordering is nobody's promise), and
// GetAgentState would hand that dead id a fresh state map entry that nothing
// ever cleans: the same reason FindOrchestrator (state.go) walks the tree with a
// non-creating lookup. Not found means the transcript it would have annotated no
// longer exists, so the notice has nowhere to go and is dropped.
//
// The RESOLVED id comes back too because the caller needs it for a second
// lookup: the /expand affordance has to be derived from the same agent's
// history as its notice, and "" arriving for the root means the caller does not
// hold that id itself.
func (m *Model) compactionNoticeTarget(agentID string) (string, *AppState, bool) {
	if agentID == "" {
		if m.Root == nil {
			return "", nil, false
		}
		agentID = m.Root.ID()
	}
	s, ok := m.AgentStates[agentID]
	if !ok || s == nil {
		return "", nil, false
	}
	return agentID, s, true
}

// compactionNoticeFromReport builds the transcript notice for a run the TUI
// itself dispatched — the manual /jev-compact-context command, the auto-trigger
// and the 413 payload-recovery pass, all of which rewrite the ROOT session.
//
// The Kind is read off the report, not inferred from the status text: the four
// outcomes differ in what they did to history, and a line that said "compacted"
// for a report-only shadow pass or a guard decline would claim the user's context
// just lost something it did not. window is the model's declared context window,
// the denominator the rule uses; 0 (unknown) drops the percentage clause.
func (m *Model) compactionNoticeFromReport(report session.CompactionReport, err error, window, minFreedPct int) common.CompactionNotice {
	notice := common.CompactionNotice{
		Kind:              common.CompactionNoticeElide,
		TokensSaved:       report.TokensSaved,
		TokensBefore:      report.TokensBefore,
		TokensAfter:       report.TokensAfter,
		ContextWindow:     window,
		SegmentsElided:    report.SegmentsElided,
		MessagesCompacted: report.MessagesCompacted,
		EvictedTurns:      report.EvictedTurns,
		ReasoningStripped: report.ReasoningStripped,
		ReasoningBytes:    report.ReasoningBytes,
		WriteArgsElided:   report.WriteArgsElided,
		WriteArgsBytes:    report.WriteArgsBytes,
		ArchiveID:         report.ArchiveID,
		MinFreedPercent:   minFreedPct,
		// HandedOff is written out rather than left to the zero value: every run
		// this producer describes is the ROOT session's (the /jev-compact-context
		// command, the auto-trigger and the 413 recovery pass all rewrite root), and
		// the root has no handoff target — it stops and asks the user to start a new
		// session or delegate. The escalated line's ending reads this field, so a
		// future producer that is NOT the root must not inherit "no handoff" from an
		// omitted field.
		HandedOff: false,
	}
	switch {
	case err != nil:
		notice.Kind = common.CompactionNoticeFailed
	case report.ShadowOnly:
		notice.Kind = common.CompactionNoticeShadow
	case report.DeclinedByCacheEconomics:
		notice.Kind = common.CompactionNoticeDeclined
	case report.EvictedTurns > 0:
		notice.Kind = common.CompactionNoticeEvict
	}
	return notice
}

func buildRewindEntries(history []client.ChatMessage) []RewindEntry {
	var entries []RewindEntry
	for idx, msg := range history {
		if msg.Role != "user" {
			continue
		}
		content := strings.TrimSpace(msg.Content.UIString())
		if content == "" {
			content = strings.TrimSpace(msg.Content.String())
		}
		if strings.HasPrefix(content, session.EvictionMarkerPrefix) {
			continue
		}
		if content == "" && len(msg.AttachedFiles) == 0 {
			continue
		}
		entries = append(entries, RewindEntry{
			Index:   idx,
			Content: content,
		})
	}
	return entries
}

func refreshHistoryTokensCmd(orch common.Orchestrator, epoch uint64) tea.Cmd {
	if orch == nil {
		return nil
	}
	agentID := orch.ID()
	return func() tea.Msg {
		tokens := common.CalculateHistoryTokens(
			orch.History(),
			orch.SystemPrompt(),
			orch.ToolDefinitions(),
		)
		return historyTokensUpdatedMsg{
			agentID: agentID,
			epoch:   epoch,
			tokens:  tokens,
		}
	}
}

func (m *Model) cancelCompaction() {
	if m.compactionCancel != nil {
		m.compactionCancel()
		m.compactionCancel = nil
	}
	m.endCompactionRun()
	m.activeCompactionEpoch = 0
	m.compactionEpoch++
}

// beginCompactionRun arms the shared in-flight guard and records WHICH agent
// the run belongs to for display, so the "jev compacting…" badge and the
// "compacting context…" status text always describe the same tab.
func (m *Model) beginCompactionRun(ownerID string) {
	m.CompactionRunning = true
	m.compactionOwnerID = ownerID
}

// endCompactionRun clears the guard and the display owner together, so a
// stale owner can never keep painting a badge on a tab that is idle again.
func (m *Model) endCompactionRun() {
	m.CompactionRunning = false
	m.compactionOwnerID = ""
}

// compactionEditResultMsg carries the outcome of one /compaction editor commit
// (`a` apply-this-session / `y` save+apply) back from the command goroutine
// that ran it. The commit MUST NOT run on the Update goroutine: the adapter
// re-applies the gate on the pipeline, whose status sink — and the holder's
// footer-facts push — deliver with p.Send, an unbuffered channel whose only
// reader is the Update goroutine. Called inline it is a permanent
// self-deadlock (SIGQUIT: tea.go <- main.go <- pipeline.go publishStatus <-
// gate.go <- compaction_live_tui.go commit <- update.go applyCommit), which is
// the same reason ApplyOrchestratorModel returns a tea.Cmd. The result arrives
// as a message so the Model — which tea.NewProgram took BY VALUE, so nothing
// outside the TUI can write it — is refreshed where the write is legal.
type compactionEditResultMsg struct {
	out CompactionEditOutcome
}

// messageHookResultMsg carries the outcome of asynchronously running a
// plugin's onMessageSend hooks (PluginManager.HookedMessage). Each hook
// script runs off the TUI update loop — a slow or misbehaving script must
// not freeze input and rendering for up to hookTimeout per hook — so the
// (possibly transformed) message is delivered back as a message and the
// actual submission happens once it arrives. See submitMessage.
type messageHookResultMsg struct {
	target        common.Orchestrator // the agent that was focused when Enter was pressed
	attachedFiles []string
	draft         string // original editor text, for restoration if Submit fails
	input         string // expandedInput, pre-hook (for input-history dedup)
	submitted     string // post-hook text to actually submit
}

// StartPromptMsg submits a prompt as soon as the TUI is ready.
type StartPromptMsg string

// Update handles one message and then lets the info bar's turn timer see
// whether any agent is busy, so it starts and freezes on the exact update in
// which the work begins or ends.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	next, cmd := m.update(msg)
	if nm, ok := next.(Model); ok {
		nm.turn.observe(nm.hasActiveAgent(), time.Now())
		return nm.autoOpenTodoPane(), cmd
	}
	return next, cmd
}

// autoOpenTodoPane opens the todos pane the first time the orchestrator has
// todos, when the pane is armed (show-todo-pane unset) and the terminal is
// wide enough. If the terminal is too narrow it stays armed, so widening the
// window later opens it. Opening reflows the transcript to the narrower
// width, exactly like /todos.
func (m Model) autoOpenTodoPane() Model {
	if !m.TodoPaneAuto || m.ShowTodoPane || m.Width < 85 || len(m.todoItems()) == 0 {
		return m
	}
	m.TodoPaneAuto = false
	m.ShowTodoPane = true
	m.TodoPaneFocused = false
	m.TodoScrollOffset = 0
	for _, s := range m.AgentStates {
		s.RenderedHistory = nil
	}
	m.updateLayout()
	m.updateViewport()
	m.screenDirty = true
	return m
}

func (m Model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch event := msg.(type) {
	case transcriptFrameMsg:
		return m.transcriptFrame()
	case transcriptRenderedMsg:
		m.applyTranscript(event)
		return m.present(nil)
	case tea.ModeReportMsg:
		// bubbletea switches its renderer to grapheme widths when the
		// terminal reports mode 2027 in any of these states (tea.go); follow
		// it so layout and renderer keep measuring alike.
		if event.Mode == ansi.ModeUnicodeCore {
			m.graphemeWidth = event.Value == ansi.ModeReset || event.Value == ansi.ModeSet || event.Value == ansi.ModePermanentlySet
			return m.present(nil)
		}
	case OrchestratorEventMsg:
		if _, ok := event.Event.(common.ContentEvent); ok {
			updated, cmd := m.updateChat(msg)
			return updated.present(cmd)
		}
	}
	if m.MessageMenu != nil {
		handled, redraw, cmd := m.handleMessageMenu(msg)
		if handled && !redraw {
			return m, cmd
		}
		if handled {
			return m.present(cmd)
		}
		m.screenDirty = true // the menu may have closed
	}
	if m.Mode == ViewChat && !m.EscConfirmPending && !m.ShowFilePicker {
		switch event := msg.(type) {
		case tea.KeyPressMsg:
			if m.ShowTodoPane && m.TodoPaneFocused {
				break // Let the todo pane handle its navigation keys below.
			}
			switch event.String() {
			case "pgup":
				m.scrollTranscript(-max(1, m.Viewport.Height()-2), 0)
				return m.present(nil)
			case "pgdown":
				m.scrollTranscript(max(1, m.Viewport.Height()-2), 0)
				return m.present(nil)
			case "shift+home":
				m.scrollTranscript(0, -1)
				return m.present(nil)
			case "shift+end":
				m.scrollTranscript(0, 1)
				return m.present(nil)
			case "home", "end":
				if m.Input.Value() == "" {
					edge := 1
					if event.String() == "home" {
						edge = -1
					}
					m.scrollTranscript(0, edge)
					return m.present(nil)
				}
			}
		case tea.MouseWheelMsg:
			mouse := event.Mouse()
			if m.ShowTodoPane && mouse.X >= m.Width-todoPaneWidth && mouse.Y >= 0 && mouse.Y < m.Viewport.Height() {
				break // Route wheel events over the pane to its scroll handler.
			}
			if event.Mouse().Y >= 0 && event.Mouse().Y < m.Viewport.Height() {
				switch event.Mouse().Button {
				case tea.MouseWheelUp:
					m.scrollTranscript(-2, 0)
				case tea.MouseWheelDown:
					m.scrollTranscript(2, 0)
				}
			}
			return m.present(nil)
		}
	}
	oldHeight := m.Input.Height()
	oldShowAuto := m.ShowAutocomplete
	oldAutoH := m.autocompleteHeight()
	oldMode := m.Mode

	newModel, cmd := m.updateInternal(msg)

	if newModel.Input.Height() != oldHeight || newModel.ShowAutocomplete != oldShowAuto || newModel.autocompleteHeight() != oldAutoH || newModel.Mode != oldMode {
		newModel.updateLayout()
	}
	return newModel.present(cmd)
}

func (m Model) updateInternal(msg tea.Msg) (Model, tea.Cmd) {
	if prompt, ok := msg.(StartPromptMsg); ok {
		m.Input.SetValue(string(prompt))
		m.Input.CursorEnd()
		return m, func() tea.Msg {
			return tea.KeyPressMsg(tea.Key{Code: tea.KeyEnter})
		}
	}

	// Key releases carry no action anywhere in this UI: every key handler
	// below dispatches on tea.KeyMsg — implemented by BOTH KeyPressMsg and
	// KeyReleaseMsg — via String(), and a release carries the same String()
	// as its press. On terminals that report release events (kitty keyboard
	// protocol), unfiltered releases re-trigger whichever handler runs next:
	// double-scrolling the todo pane, rewind, and commit-log views, and —
	// worst — the esc release lands while EscConfirmPending is set (the
	// chat-mode swallow further below is gated on !EscConfirmPending) and
	// instantly cancels the "esc again to confirm" prompt before it can be
	// answered. Nothing consumes KeyReleaseMsg, so drop it before any
	// KeyMsg dispatch.
	if _, ok := msg.(tea.KeyReleaseMsg); ok {
		return m, nil
	}

	if _, ok := msg.(clearToastMsg); ok {
		// Stale expiry tick: toasts overlap often (hook diagnostics fire in
		// bursts, and some guidance toasts — like the 413 one — stay up for
		// 8s), and a tea.Tick scheduled by the PREVIOUS toast can land while
		// a NEWER toast is still alive. Clearing unconditionally let that old
		// tick kill the new toast early. Every toast-set rewrites
		// ToastExpireTime, so while "now" is still before that expiry, the
		// arriving tick cannot be the one the current toast scheduled —
		// ignore it; the current toast owns its own clear tick.
		if m.ToastMessage != "" && time.Now().UnixMilli() < m.ToastExpireTime {
			return m, nil
		}
		m.ToastMessage = ""
		m.ToastWarning = false
		m.updateViewport()
		return m, nil
	}

	var (
		tiCmd tea.Cmd
		vpCmd tea.Cmd
	)

	// Global Key Handling (Ctrl+C, Ctrl+D)
	if msg, ok := msg.(tea.KeyMsg); ok {
		if msg.String() == "ctrl+c" {
			// Ctrl+C is the key a user reaches for to STOP, and the key they
			// fat-finger while typing. The stop stays immediate; the leave is
			// what gets a second press. The in-flight compaction is cancelled
			// on the FIRST press (INV-GO-01 — TestAdversarial_PB02 delivers a
			// lone Ctrl+C and asserts the cancel, never a quit), and only the
			// second press inside quitArmWindow ends the session. A cancelled
			// compaction leaves the conversation atomically unchanged, so what
			// an accidental press costs is seconds of scoring, not the session.
			// The cancel runs BEFORE the arm test so a run that started between
			// the two presses is still cancelled by the press that quits.
			// Unlike Ctrl+D there is no draft guard: Ctrl+C has no meaning for
			// the textarea, so typing-then-fat-fingering is precisely the case
			// to catch. KeyRelease is dropped above (kitty-protocol releases
			// carry the same String()), so one physical press cannot arm twice.
			// `late config`'s menu deliberately keeps its one-press Ctrl+C:
			// there it is the only escape from an in-flight write. This handler
			// is the TUI session, which holds a conversation instead.
			now := time.Now().UnixMilli()
			cancelled := m.CompactionRunning
			m.cancelCompaction()
			if now < m.QuitArmedUntil {
				return m, tea.Quit
			}
			m.QuitArmedUntil = now + quitArmWindowMS
			m.ToastMessage = "Press Ctrl+C again to exit"
			// Warning colour, where Ctrl+D's arm is emerald: Ctrl+D only arms
			// when there is nothing to lose (empty input, non-chat), Ctrl+C
			// arms with a draft in the box, so it says the same sentence in the
			// colour that means this one can cost you something.
			m.ToastWarning = true
			m.ToastExpireTime = now + quitArmWindowMS
			if cancelled {
				// Same words Esc uses for the same event (interruptFocusedAgent);
				// the exit hint stays the toast rather than a second sentence,
				// which the bar would ellipsis away.
				m.GetAgentState(m.Focused.ID()).StatusText = "compaction cancelled"
			}
			m.updateViewport()
			return m, tea.Tick(quitArmWindow, func(t time.Time) tea.Msg {
				return clearToastMsg{}
			})
		}
		if msg.String() == "ctrl+d" {
			if m.Mode == ViewChat && m.Input.Value() != "" {
				m.QuitArmedUntil = 0
			} else {
				now := time.Now().UnixMilli()
				if now < m.QuitArmedUntil {
					m.cancelCompaction()
					return m, tea.Quit
				}
				m.QuitArmedUntil = now + quitArmWindowMS
				m.ToastMessage = "Press Ctrl+D again to exit"
				m.ToastWarning = false
				m.ToastExpireTime = now + quitArmWindowMS
				m.updateViewport()
				return m, tea.Tick(quitArmWindow, func(t time.Time) tea.Msg {
					return clearToastMsg{}
				})
			}
		} else {
			m.QuitArmedUntil = 0
		}
		if msg.String() == "ctrl+o" {
			if m.RunningPluginAction != "" {
				return m, nil
			}
			m.ShowFilePicker = !m.ShowFilePicker
			if m.ShowFilePicker {
				m.Mode = ViewFilePicker
			} else {
				m.Mode = ViewChat
			}
			return m, m.FilePicker.Init()
		}
		if msg.String() == "ctrl+x" {
			if m.RunningPluginAction != "" {
				return m, nil
			}
			m.AttachedFiles = nil
			return m, nil
		}
		if msg.String() == "ctrl+h" {
			if m.Mode == ViewHelp {
				m.Mode = ViewChat
			} else {
				m.Mode = ViewHelp
			}
			focusedState := m.GetAgentState(m.Focused.ID())
			focusedState.RenderedHistory = nil // Force re-render of history on toggle back
			m.updateLayout()
			return m, nil
		}
		if msg.String() == "ctrl+t" && m.ShowTodoPane && m.Mode == ViewChat {
			m.TodoPaneFocused = !m.TodoPaneFocused
			return m, nil
		}
		if msg.String() == "ctrl+r" && m.Mode == ViewChat && !m.EscConfirmPending && !m.ShowFilePicker {
			m.ShowToolOutput = !m.ShowToolOutput
			for _, s := range m.AgentStates {
				s.ToggledTools = nil
			}
			m.ToastMessage = "tool output collapsed"
			if m.ShowToolOutput {
				m.ToastMessage = "tool output expanded"
			}
			m.ToastWarning = false
			m.ToastExpireTime = time.Now().UnixMilli() + 2000
			m.updateViewport()
			return m, tea.Tick(2*time.Second, func(t time.Time) tea.Msg {
				return clearToastMsg{}
			})
		}
	}
	if _, ok := msg.(tea.PasteMsg); ok && m.RunningPluginAction != "" {
		return m, nil
	}

	// Window Sizing
	if msg, ok := msg.(tea.WindowSizeMsg); ok {
		if msg.Width == m.Width && msg.Height == m.Height {
			return m, nil
		}
		widthChanged := m.Width != msg.Width
		m.Width = msg.Width
		m.Height = msg.Height
		if widthChanged {
			for _, s := range m.AgentStates {
				s.RenderedHistory = nil
				s.CachedWidth = -1
			}
		}
		m.updateLayout()
	}

	// The todo pane has its own focus so its navigation keys never interfere
	// with typing in the chat input.
	if m.ShowTodoPane && m.Mode == ViewChat {
		if keyMsg, ok := msg.(tea.KeyMsg); ok && m.TodoPaneFocused {
			pageSize := max(1, m.Viewport.Height()-3)
			maxOffset := m.todoMaxScrollOffset(m.Viewport.Height())
			switch keyMsg.String() {
			case "esc", "ctrl+t":
				m.TodoPaneFocused = false
				return m, nil
			case "up", "k":
				m.TodoScrollOffset = max(0, m.TodoScrollOffset-1)
				return m, nil
			case "down", "j":
				m.TodoScrollOffset = min(maxOffset, m.TodoScrollOffset+1)
				return m, nil
			case "pgup":
				m.TodoScrollOffset = max(0, m.TodoScrollOffset-pageSize)
				return m, nil
			case "pgdown":
				m.TodoScrollOffset = min(maxOffset, m.TodoScrollOffset+pageSize)
				return m, nil
			case "home", "g":
				m.TodoScrollOffset = 0
				return m, nil
			case "end", "G":
				m.TodoScrollOffset = maxOffset
				return m, nil
			}
			// Typing must never be silently trapped while the pane holds
			// focus: the first printable, non-nav key releases focus and —
			// with no early return — falls through below so the same key
			// reaches the chat input. j/k/g/G stay nav keys while focused
			// (the switch above consumed them); every other printable
			// character both unfocuses and types. bubbletea v2 populates
			// Key.Text only for printable characters (the exact bytes the
			// textarea inserts), so esc/ctrl/alt/pgup-style keystrokes never
			// match here and keep the pane focused. Combining/dead-key
			// sequences deliver multi-rune Text ("e"+U+0301 in one event) —
			// any printable rune in it is typing, so release on the first.
			if press, ok := keyMsg.(tea.KeyPressMsg); ok &&
				press.Mod&(tea.ModCtrl|tea.ModAlt|tea.ModMeta|tea.ModHyper|tea.ModSuper) == 0 {
				for _, r := range press.Text {
					if !unicode.IsControl(r) {
						m.TodoPaneFocused = false
						break
					}
				}
			}
		}

		if wheelMsg, ok := msg.(tea.MouseWheelMsg); ok {
			mouse := wheelMsg.Mouse()
			if mouse.X >= m.Width-todoPaneWidth && mouse.Y >= 0 && mouse.Y < m.Viewport.Height() {
				maxOffset := m.todoMaxScrollOffset(m.Viewport.Height())
				if mouse.Button == tea.MouseWheelUp {
					m.TodoScrollOffset = max(0, m.TodoScrollOffset-3)
				} else if mouse.Button == tea.MouseWheelDown {
					m.TodoScrollOffset = min(maxOffset, m.TodoScrollOffset+3)
				}
				return m, nil
			}
		}

		if clickMsg, ok := msg.(tea.MouseClickMsg); ok {
			mouse := clickMsg.Mouse()
			// A left click outside the pane releases its focus but must not
			// eat the click: no early return, so the click keeps its normal
			// downstream work (transcript selection/copy, input placement).
			if mouse.Button == tea.MouseLeft &&
				m.TodoPaneFocused &&
				mouse.X < m.Width-todoPaneWidth {
				m.TodoPaneFocused = false
			}
			if mouse.Button == tea.MouseLeft &&
				mouse.X >= m.Width-todoPaneWidth &&
				mouse.Y >= 0 && mouse.Y < m.Viewport.Height() {
				m.TodoPaneFocused = true
				return m, nil
			}
		}
	}

	// Internal Messages
	if msg, ok := msg.(SetMessengerMsg); ok {
		m.Messenger = msg.Messenger
		return m, nil
	}
	if msg, ok := msg.(composeFinishedMsg); ok {
		if msg.err != nil {
			m.Err = msg.err
			return m, nil
		}
		m.Input.SetValue(msg.content)
		m.Input.CursorEnd()
		return m, nil
	}
	if msg, ok := msg.(rewindComposeFinishedMsg); ok {
		if msg.err != nil {
			m.Err = msg.err
			return m, nil
		}
		// The index was picked before $EDITOR opened and an editor can stay open
		// for minutes, so re-validate here — this is the last point where a
		// shifted history can still be caught. A compaction that ran meanwhile, or
		// any other change to the history, would truncate the wrong turn (see
		// INV-PERSIST-03 at the /rewind and /rewind-compose open paths).
		curGen, hasGen := historyGenFor(m.Focused)
		if m.CompactionRunning || (m.RewindHasHistoryGen && hasGen && curGen != m.RewindHistoryGen) {
			// Refuse rather than guess: the composed text goes back into the input
			// and the picker stays open, so the user re-picks a target (the Enter
			// handler refreshes stale entries on its own).
			m.Input.Reset()
			m.Input.SetValue(msg.content)
			m.Input.CursorEnd()
			m.Mode = ViewRewind
			m.ToastMessage = "history changed while the editor was open — nothing was rewound; pick a target again"
			m.ToastWarning = true
			m.ToastExpireTime = time.Now().UnixMilli() + 3000
			m.updateViewport()
			return m, tea.Tick(3*time.Second, func(time.Time) tea.Msg { return clearToastMsg{} })
		}
		cmd := m.rewindTo(msg.index, msg.content)
		if cmd == nil {
			// rewindTo recorded m.Err and left the picker open.
			return m, nil
		}

		// The fork's resets on top of rewindTo, neither of which rewindTo knows
		// about: the picker's pinned history generation, and — exactly like /new —
		// re-arming the one-shot 413 payload-recovery compaction, so a conversation
		// that already burned its recovery pass does not keep a 413 permanent even
		// after the user rolled back to a smaller history.
		m.RewindHistoryGen = 0
		m.RewindHasHistoryGen = false
		m.compactionEpoch++

		m.GetAgentState(m.Focused.ID()).PayloadRecoveryUsed = false

		return m, tea.Batch(cmd, refreshHistoryTokensCmd(m.Focused, m.compactionEpoch))
	}
	if msg, ok := msg.(PluginChangeMsg); ok {
		m.SetPluginCommands(msg.Commands)
		m.SetThemes(msg.Themes)
		// Re-register plugin-provided tools (MCP adapters + inline tools):
		// removed or disabled plugins stop advertising their tools, new or
		// re-enabled plugins' tools become callable. Done here in the
		// update loop so the registry map is only touched from one place.
		for _, reg := range m.PluginToolRegistries {
			for _, name := range msg.RemovedTools {
				reg.Unregister(name)
			}
			for _, t := range msg.AddedTools {
				reg.Register(t)
			}
		}
		m.ShowAutocomplete = false
		// If the theme picker was open against a stale list, re-clamp the
		// cursor so the user doesn't see an out-of-range index.
		if m.ThemeIndex >= len(m.ThemeEntries) {
			m.ThemeIndex = len(m.ThemeEntries) - 1
		}
		if m.ThemeIndex < 0 {
			m.ThemeIndex = 0
		}
		if m.SelectedTheme != "" && m.SelectedTheme != "default" && m.FindTheme(m.SelectedTheme) == nil {
			_ = m.ApplyTheme(&DefaultThemeEntry)
		}
		// Force viewport refresh so help text and status bar update
		m.updateViewport()
		return m, nil
	}
	if msg, ok := msg.(pluginCommandResultMsg); ok {
		m.RunningPluginAction = ""
		m.RunningPluginActionVisibleAfter = time.Time{}
		if !msg.handled {
			// The plugin registered the name but has no handler (legacy
			// plain-prompt dispatch) — submit the input as a normal prompt.
			return m.submitMessage(msg.cmd)
		}
		// Capture in input history (avoid consecutive duplicates).
		if len(m.InputHistory) == 0 || m.InputHistory[len(m.InputHistory)-1] != msg.cmd {
			m.InputHistory = append(m.InputHistory, msg.cmd)
		}
		m.HistoryIndex = -1
		m.HistoryWorking = ""

		// Reset input box.
		m.Input.Reset()
		m.Input.SetValue("")

		// Toast UX for handler output.
		if msg.err != nil {
			m.ToastMessage = fmt.Sprintf("error executing %s: %v", msg.name, msg.err)
		} else if msg.output != "" {
			firstLine := strings.SplitN(strings.TrimSpace(msg.output), "\n", 2)[0]
			m.ToastMessage = fmt.Sprintf("executed %s: %s", msg.name, firstLine)
			if len(m.ToastMessage) > 80 {
				m.ToastMessage = m.ToastMessage[:77] + "..."
			}
		} else {
			m.ToastMessage = fmt.Sprintf("%s executed", msg.name)
		}
		m.ToastExpireTime = time.Now().UnixMilli() + 3000
		clearCmd := tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
			return clearToastMsg{}
		})
		m.updateViewport()
		return m, clearCmd
	}
	if msg, ok := msg.(messageHookResultMsg); ok {
		m.RunningPluginAction = ""
		m.RunningPluginActionVisibleAfter = time.Time{}
		if err := msg.target.Submit(msg.submitted, msg.attachedFiles); err != nil {
			// Submission did not take ownership of the snapshotted draft, so
			// restore it exactly as the user entered it and return its files.
			m.Input.SetValue(msg.draft)
			m.Input.CursorEnd()
			m.AttachedFiles = append([]string(nil), msg.attachedFiles...)
			m.Err = err
			m.updateViewport()
			return m, nil
		}
		m = m.finishSubmit(msg.target, msg.input)
		return m, nil
	}
	if msg, ok := msg.(CompactionNoticeMsg); ok {
		// A compaction finished somewhere the executor runs it, and the agent it
		// happened TO gets the line. The routing key is the orchestrator id
		// cmd/late's hook put in from common.GetOrchestratorID(ctx) — the same
		// route common.RetryEvent takes further down — so a subagent's pass lands
		// on the subagent's transcript by construction, with no tree walk, and an
		// empty id means the pass was nobody's subagent's: it is the root's.
		//
		// The notice is appended to STATE, never to session history: writing the
		// line into history would rewrite the frozen prompt-cache prefix — the
		// very cost the pass was judged against — and charge every later request
		// for its tokens (D9). This is the transcript's copy of a fact the run
		// already reported, not a new record.
		if id, s, ok := m.compactionNoticeTarget(msg.Notice.AgentID); ok {
			at := msg.At
			if at == "" {
				at = time.Now().Format(time.RFC3339)
			}
			appendCompactionNotice(s, msg.Notice, at)
			m.updateViewport()
			// A pass that elided something just changed what the transcript
			// points at, so this is the moment to re-derive the /expand
			// affordance. It is derived from the NOTICE'S OWN agent, not the
			// focused one: the pointers live in the history of the session that
			// was compacted, so a hint read off m.Focused would advertise
			// /expand on a tab that has nothing elided in view. Done here rather
			// than in compactionBarView because the scan is over the whole
			// history and the render path must not do that work per frame.
			if o := m.FindOrchestrator(id); o != nil {
				s.ExpandHint = pointerExpandHint(expandTranscriptTextFor(o))
			}
		}
		return m, nil
	}
	if msg, ok := msg.(historyTokensUpdatedMsg); ok {
		if msg.epoch == 0 || msg.epoch == m.compactionEpoch {
			if s, exists := m.AgentStates[msg.agentID]; exists {
				s.CumulativeTokenCount = msg.tokens
			}
			m.updateViewport()
		}
		return m, nil
	}
	if msg, ok := msg.(compactionResultMsg); ok {
		// Ignore results belonging to an already cancelled or superseded run.
		if msg.epoch != 0 && msg.epoch != m.activeCompactionEpoch {
			return m, nil
		}
		// Exactly one compaction run may be in flight (Model.CompactionRunning
		// guards both the manual command and the auto-trigger); it just ended,
		// and with it the run's display owner (the tab that showed
		// "jev compacting…").
		m.endCompactionRun()
		m.compactionCancel = nil
		m.activeCompactionEpoch = 0
		stale := msg.epoch != 0 && msg.epoch != m.compactionEpoch

		var tokenCmd tea.Cmd
		if !msg.report.ShadowOnly && !msg.report.DeclinedByCacheEconomics && m.Root != nil {
			// The walk rewrote (possibly partially, on a mid-walk scorer
			// failure) the root session's history: invalidate the root
			// state's render and token caches so the transcript re-renders
			// from the compacted messages and the context bar reflects the
			// new size off the Update goroutine when not superseded.
			if rootState, ok := m.AgentStates[m.Root.ID()]; ok {
				rootState.Transcript.generation++
				rootState.Transcript.dirty = true
				rootState.RenderedHistory = nil
				rootState.LastTotalContent = ""
				rootState.CachedHistoryLen = 0
				rootState.CachedHistoryTokens = 0
			}
			if !stale {
				tokenCmd = refreshHistoryTokensCmd(m.Root, msg.epoch)
			}
		}
		// The status lands on whichever agent the user is looking at; the
		// compaction itself always targets the root session.
		s := m.GetAgentState(m.Focused.ID())
		// Was this completed, actually-mutating pass too small to be worth
		// its own cache break? A pass that rewrites history invalidates the
		// frozen prefix, so the NEXT request is a full re-prefill; if the pass
		// did not reclaim a meaningful share of the window, another pass (or a
		// retried request) charges that re-prefill again for the same marginal
		// gain. The floor is compaction-min-freed-percent, and it is a share of
		// the model's WINDOW, not of the shrinking usage: "what share of the
		// window did this pass reclaim" is the question. The percentage is read
		// through the resolver on every result rather than plumbed into a Model
		// field, so a config change takes effect without a second wiring path.
		// Shadow reports and guard declines rewrote nothing, so they broke no
		// cache and are not judged; neither is a failed run. With no known
		// window there is no fraction to compute, so the rule stays inert
		// exactly like the auto-compact trigger's own dark-trigger discipline.
		minFreedPct := config.DefaultCompactionMinFreedPercent
		if m.AppConfig != nil {
			minFreedPct, _ = config.ResolveCompactionMinFreedPercent(m.AppConfig)
		}
		window := 0
		if m.Root != nil {
			window = m.Root.MaxTokens()
		}
		freedTooLittle := window > 0 && msg.err == nil && !msg.report.ShadowOnly &&
			!msg.report.DeclinedByCacheEconomics && msg.report.TokensSaved*100 < window*minFreedPct
		// The same run also gets its line in the transcript, on the ROOT's state —
		// where the context actually changed — whatever tab the user is looking at
		// (the status text above deliberately goes to the FOCUSED state; this does
		// not, because "your context just got smaller" belongs to the session that
		// shrank, and the auto-trigger watches root too, D8).
		if rootID, root, ok := m.compactionNoticeTarget(""); ok {
			appendCompactionNotice(root, m.compactionNoticeFromReport(msg.report, msg.err, window, minFreedPct), time.Now().Format(time.RFC3339))
			// A pass the TUI itself ran now also refreshes the /expand
			// affordance — previously only the executor-notice path did, so a
			// manual /jev-compact-context could leave the bar silent about the
			// pointers its own walk had just created. Root's history is what
			// this pass rewrote, so root's hint is what changes. Same shape and
			// same cost as the notice path: on the Update goroutine, once per
			// completed pass, never on the render path, which must not do this
			// whole-history walk per frame.
			if o := m.FindOrchestrator(rootID); o != nil {
				root.ExpandHint = pointerExpandHint(expandTranscriptTextFor(o))
			}
		}
		switch {
		case errors.Is(msg.err, context.Canceled):
			s.StatusText = "compaction cancelled"
		case msg.err != nil:
			s.StatusText = fmt.Sprintf("compaction failed after scoring %d/%d messages: %v",
				msg.report.MessagesScored, msg.report.MessagesScanned, msg.err)
		case msg.report.DeclinedByCacheEconomics:
			s.StatusText = "compaction skipped (cache break-even guard)"
		case msg.report.ShadowOnly:
			s.StatusText = fmt.Sprintf("shadow report: would save ~%d tokens, %d segments elided (scored %d/%d messages; enable compaction-mode to apply)",
				msg.report.TokensSaved, msg.report.SegmentsElided,
				msg.report.MessagesScored, msg.report.MessagesScanned)
		case freedTooLittle:
			// The history rewrite above already broke the prompt cache, and
			// this little room does not pay that re-prefill back — so the line
			// says the numbers, says WHY nothing further ran, and gives the way
			// out. Saying only "compacted" here would advertise a win the next
			// request has to pay for.
			s.StatusText = fmt.Sprintf("compacted: saved ~%d of %d tokens (below the %d%% floor) — another pass would break the prompt cache again for too little room, so auto-compaction stays off until usage drops; /new or delegate the remainder",
				msg.report.TokensSaved, window, minFreedPct)
			// Keep the trigger disarmed. The status above lands on the focused
			// agent, but maybeJevAutoCompact watches the ROOT state, so the
			// disarm has to land there or the next usage update re-fires this
			// same unprofitable pass. (m.Root is non-nil here: freedTooLittle
			// requires a known window.)
			if rs, ok := m.AgentStates[m.Root.ID()]; ok {
				rs.AutocompactDisarmed = true
			}
			// The transcript says the same thing, and says what the bar cannot:
			// the decision. Two lines for this run is right — the pass, then the
			// refusal to pay for another one — and the ⇢ glyph keeps the second
			// from being read as just another compaction.
			if _, root, ok := m.compactionNoticeTarget(""); ok {
				escalated := m.compactionNoticeFromReport(msg.report, msg.err, window, minFreedPct)
				escalated.Kind = common.CompactionNoticeEscalated
				appendCompactionNotice(root, escalated, time.Now().Format(time.RFC3339))
			}
		default:
			// The suffix is honesty, not decoration: the count above is
			// recomputed locally while steady state tracks provider usage.
			s.StatusText = fmt.Sprintf("compacted: saved ~%d tokens, %d segments elided (scored %d/%d messages)… (estimate — the next request's usage refreshes the bar)",
				msg.report.TokensSaved, msg.report.SegmentsElided,
				msg.report.MessagesScored, msg.report.MessagesScanned)
		}
		m.updateViewport()
		return m, tokenCmd
	}

	if msg, ok := msg.(compactionEditResultMsg); ok {
		// A /compaction commit's outcome, arriving from the command goroutine
		// that ran it. Handled here, in the internal-message block, rather
		// than in the editor's key handler: that block lives under
		// `case tea.KeyMsg:` and owns EVERY key, so a message that is not a
		// key could never reach it — and the result must land whether or not
		// the user has since esc'd out of the screen (the apply really
		// happened, and CompactionApplies is the 413 trigger's gate, not a
		// display detail).
		return m.finishCompactionCommit(msg.out)
	}

	if msg, ok := msg.(modelsListMsg); ok {
		// One /model endpoint-discovery attempt's outcome. Handled here for the
		// reason the block above states: the picker's key handler lives under
		// `case tea.KeyMsg:` and owns EVERY key, so a message that is not a key
		// could never reach it. Landing here rather than there is also what makes
		// "the user has already esc'd out" a safe case instead of a crash — the
		// epoch check below discards the answer when the screen that asked for it
		// is gone, and no config write happens on this path at all.
		return m.finishEndpointModelList(msg)
	}

	if msg, ok := msg.(fileIndexLoadedMsg); ok {
		m.fileIdxLoading = false
		if msg.root == m.projectRoot() {
			m.fileIdx = newFileIndex(msg.root, msg.files)
			m.updateAutocomplete()
		}
		return m, nil
	}

	// Tab and Enter complete the highlighted @file instead of moving the
	// selection or submitting. Enter on an already-complete path still sends.
	if key, ok := msg.(tea.KeyMsg); ok && m.ShowAutocomplete && m.AutocompleteKind == autocompleteFile && m.RunningPluginAction == "" {
		switch key.String() {
		case "tab":
			return m.acceptFileCompletion(), nil
		case "enter":
			if query, _, ok := m.fileToken(); ok && m.AutocompleteIndex < len(m.AutocompleteItems) &&
				m.AutocompleteItems[m.AutocompleteIndex].Name != "@"+quoteIfSpaced(query) {
				return m.acceptFileCompletion(), nil
			}
		}
	}

	// Snapshot state before updateChat processes the key and potentially changes it
	var stateBefore ValidationState
	escBefore := false
	wasAtExactStart := false
	wasAtExactEnd := false
	wasAtTopRow := false
	wasAtBottomRow := false
	// wasTyping is the /compaction editor's value-entry state as it was BEFORE
	// this update ran, and it is the only thing the forwarding decision below
	// may read. m.CEditTyping by then describes the screen AFTER the key — and
	// for the key that OPENS the entry (`enter` on a ratio row, `n` for a new
	// override) the mode handler has already set it, so testing it there
	// replays that very key into the textarea the same key just opened, and the
	// entry starts holding "n". Captured for every message type, not only keys:
	// a paste into an open entry must still reach the textarea, and a
	// non-key message cannot change CEditTyping, so "before" and "after" agree.
	wasTyping := m.CEditTyping
	if _, ok := msg.(tea.KeyMsg); ok {
		stateBefore = m.GetAgentState(m.Focused.ID()).State
		escBefore = m.EscConfirmPending
		wasAtExactStart = m.isAtExactInputStart()
		wasAtExactEnd = m.isAtExactInputEnd()
		wasAtTopRow = m.isAtTopRow()
		wasAtBottomRow = m.isAtBottomRow()
	}

	// Main Chat Update Logic
	newM, cmd := m.updateChat(msg)
	m = newM

	// Filter key events that were consumed by updateChat during confirmation
	forwardToInput := true
	if m.RunningPluginAction != "" {
		forwardToInput = false
	}

	if pasteMsg, ok := msg.(tea.PasteMsg); ok {
		if isBinary([]byte(pasteMsg.Content)) {
			forwardToInput = false
		} else {
			text := pasteMsg.Content
			lineCount := strings.Count(text, "\n") + 1
			if lineCount > 3 {
				placeholder := m.newPasteToken(lineCount, text)
				m.Input.InsertString(placeholder)

				m.ToastMessage = fmt.Sprintf("pasted %d lines (%d chars)", lineCount, len(text))
				m.ToastWarning = false
				m.ToastExpireTime = time.Now().UnixMilli() + 2500

				forwardToInput = false
			}
		}
	}

	if keyMsg, ok := msg.(tea.KeyMsg); ok {
		switch keyMsg.String() {
		case "y", "Y", "n", "N", "s", "S", "p", "P", "g", "G":
			if escBefore || (stateBefore == StateConfirmTool && m.Input.Value() == "") {
				forwardToInput = false
			}
		case "up":
			if m.Mode == ViewChat {
				if m.ShowAutocomplete || wasAtExactStart {
					forwardToInput = false
				} else if wasAtTopRow {
					m.Input.SetCursorColumn(0)
					forwardToInput = false
				}
			} else {
				forwardToInput = false
			}
		case "down":
			if m.Mode == ViewChat {
				if m.ShowAutocomplete || wasAtExactEnd {
					forwardToInput = false
				} else if wasAtBottomRow {
					m.Input.CursorEnd()
					forwardToInput = false
				}
			} else {
				forwardToInput = false
			}
		}
	}

	// Every mode listed here is a full-screen surface that owns its whole key
	// set, so a keystroke on it must never reach the shared m.Input textarea:
	// a character typed while reading the /cache table or the /status glossary
	// would otherwise sit in the prompt and go out with the next enter.
	if m.Mode == ViewModelPicker || m.Mode == ViewRewind || m.Mode == ViewCommitLog || m.Mode == ViewHelp || m.Mode == ViewConfig || m.Mode == ViewExpand || m.Mode == ViewStatus || m.Mode == ViewSubagents || m.Mode == ViewCache {
		forwardToInput = false
	}

	// The /compaction editor, EXCEPT while it is typing: there the shared
	// m.Input textarea IS the value entry (this repo has no second textinput —
	// the precedent for a value typed inside a modal is the tool-approval
	// prompt's typed deny, which is also just m.Input), so its keys must reach
	// it. Every other keystroke in that mode is the editor's own.
	//
	// "While it is typing" is wasTyping AND CEditTyping, not CEditTyping alone
	// (see the capture above): the entry has to have been open before the key as
	// well as after it, so neither the key that opens the entry nor the key that
	// closes it (esc cancels, enter commits) can be replayed into the textarea —
	// both clear or rewrite it inside the mode handler, which has already run by
	// here.
	if m.Mode == ViewCompactionEdit && !(wasTyping && m.CEditTyping) {
		forwardToInput = false
	}

	// Update Sub-models
	if forwardToInput {
		m.Input, tiCmd = m.Input.Update(msg)
	}

	// The editor's entry line echoes m.Input.Value(), so it is repainted AFTER
	// the textarea took the keystroke: the mode handler runs earlier in this
	// update, and a render from there would show the value as it was BEFORE the
	// key just pressed — an echo that lags one character behind the user is
	// worse than no echo, because it reads as a dropped keystroke.
	if m.Mode == ViewCompactionEdit && m.CEditTyping {
		m.updateViewport()
	}

	// Update autocomplete state whenever the input changes
	m.updateAutocomplete()
	var fileIdxCmd tea.Cmd
	// The @file index scan is gated on the same rule as the dropdown itself: in
	// the compaction editor there is no dropdown to fill, so an "@" inside a
	// value entry must not start a directory walk for a list that cannot show.
	if m.Mode != ViewCompactionEdit && m.fileIndexNeeded() {
		m.fileIdxLoading = true
		fileIdxCmd = loadFileIndexCmd(m.projectRoot())
	}

	// Detect large pastes (input grew by > 50 chars in one update cycle)
	currentLen := len(m.Input.Value())
	if currentLen-m.lastInputLen > 50 && m.lastInputLen > 0 {
		pastedText := m.Input.Value()[m.lastInputLen:]
		if isBinary([]byte(pastedText)) {
			m.Input.SetValue(m.Input.Value()[:m.lastInputLen])
			m.Input.CursorEnd()
			currentLen = len(m.Input.Value())
		} else {
			lineCount := strings.Count(pastedText, "\n") + 1
			charCount := currentLen - m.lastInputLen
			if lineCount > 3 {
				placeholder := m.newPasteToken(lineCount, pastedText)

				beforePaste := m.Input.Value()[:m.lastInputLen]
				m.Input.SetValue(beforePaste + placeholder)
				m.Input.CursorEnd()

				m.ToastMessage = fmt.Sprintf("pasted %d lines (%d chars)", lineCount, charCount)
				m.ToastWarning = false
				m.ToastExpireTime = time.Now().UnixMilli() + 2500
				clearCmd := tea.Tick(2500*time.Millisecond, func(t time.Time) tea.Msg {
					return clearToastMsg{}
				})
				m.lastInputLen = len(m.Input.Value())
				return m, clearCmd
			}
		}
	}
	m.lastInputLen = currentLen

	var spCmd tea.Cmd
	m.Spinner, spCmd = m.Spinner.Update(msg)

	// Only forward key/mouse events to viewport when the user is NOT typing.
	// The viewport has default keybindings (g, G, space, j, k, d, u, pgup, pgdn)
	// that conflict with textarea input and cause chat messages to shift.
	// Forward key events to viewport selectively to prevent conflict with typing
	var forwardToViewport bool
	switch msg := msg.(type) {
	case tea.KeyMsg:
		switch msg.String() {
		case "pgup", "pgdown", "home", "end":
			forwardToViewport = true
		default:
			// Never forward character keys to the viewport to prevent conflicts with textarea input.
			// The viewport binds keys like space, j, k, d, u which cause shifting if typed.
			forwardToViewport = false
		}
	case tea.MouseWheelMsg:
		// Wheel events forwarded to viewport for scroll handling.
		// Bubbletea v2 dispatches these as a distinct type from MouseMsg.
		forwardToViewport = true
	case tea.MouseMsg:
		forwardToViewport = true
		if clickMsg, ok := msg.(tea.MouseClickMsg); ok {
			mouseMsg := clickMsg.Mouse()
			if mouseMsg.Button == tea.MouseLeft {
				if mouseMsg.Y >= 0 && mouseMsg.Y < m.Viewport.Height() {
					// A click on a finished tool call's row expands or collapses it.
					if m.Mode == ViewChat && !m.EscConfirmPending && !m.ShowFilePicker && !m.overTodoPane(mouseMsg.X) {
						s := m.GetAgentState(m.Focused.ID())
						if id, ok := s.Transcript.toolRows[s.Transcript.offset+mouseMsg.Y]; ok {
							m.toggleToolDetail(s, id)
							return m, nil
						}
					}
					// A double click on a message opens its action popup; a
					// single click does nothing, so stray clicks never pop it.
					now := time.Now().UnixMilli()
					double := now-m.lastClickAt < doubleClickMillis && m.lastClickX == mouseMsg.X && m.lastClickY == mouseMsg.Y
					if double {
						m.lastClickAt = 0 // a third click starts over
					} else {
						m.lastClickX, m.lastClickY, m.lastClickAt = mouseMsg.X, mouseMsg.Y, now
					}
					if double && m.transcriptInteractive() && !m.overTodoPane(mouseMsg.X) && m.openMessageMenu(mouseMsg.X, mouseMsg.Y) {
						return m, nil
					}
					// D4: the popup owns a transcript double click, but the fork's
					// copy-on-double-click stays as the fallback for the clicks the
					// popup refused — a non-interactive transcript (an overlay mode,
					// the esc-confirm prompt), the todo-pane column, or a row that is
					// rendered output rather than a message the menu can name.
					if double {
						clickedLine := m.Viewport.YOffset() + mouseMsg.Y
						s := m.GetAgentState(m.Focused.ID())
						if m.Mode == ViewChat {
							clickedLine = s.Transcript.offset + mouseMsg.Y
						}
						var foundBlock *RenderBlock
						for _, block := range s.RenderBlocks {
							if clickedLine >= block.StartLine && clickedLine <= block.EndLine {
								foundBlock = &block
								break
							}
						}
						if foundBlock != nil && foundBlock.Content != "" {
							label := "copied response to clipboard"
							if foundBlock.MessageIndex >= 0 {
								history := m.Focused.History()
								if foundBlock.MessageIndex < len(history) && history[foundBlock.MessageIndex].Role == "user" {
									label = "copied prompt to clipboard"
								}
							}
							return m, m.copyToClipboard(foundBlock.Content, label)
						}
					}
				}
			}
		}
	case spinner.TickMsg:
		// Only the status animation changes; transcript rows remain cached.
		forwardToViewport = false
	default:
		forwardToViewport = true
	}

	if forwardToViewport {
		m.Viewport, vpCmd = m.Viewport.Update(msg)
	}

	var fpCmd tea.Cmd
	if m.ShowFilePicker {
		m.FilePicker, fpCmd = m.FilePicker.Update(msg)
		if didSelect, file := m.FilePicker.DidSelectFile(msg); didSelect {
			info, err := os.Stat(file)
			if err == nil && info.IsDir() {
				// Should not happen with DirAllowed=false, but good for safety.
				// If we got here, it means we don't want to close the picker yet.
				return m, fpCmd
			}

			// Content-based validation for image support
			data, err := os.ReadFile(file)
			if err != nil {
				m.Err = fmt.Errorf("failed to read file: %w", err)
			} else {
				mimeType := http.DetectContentType(data)
				isImage := strings.HasPrefix(mimeType, "image/")
				if isImage && !m.Focused.SupportsVision() {
					focusedState := m.GetAgentState(m.Focused.ID())
					focusedState.StatusText = "Images not supported by current model"
				} else {
					m.AttachedFiles = append(m.AttachedFiles, file)
					m.ShowFilePicker = false
					m.Mode = ViewChat
					// Show toast with just the filename
					fname := filepath.Base(file)
					m.ToastMessage = "attached " + fname
					m.ToastWarning = false
					m.ToastExpireTime = time.Now().UnixMilli() + 2500
					clearCmd := tea.Tick(2500*time.Millisecond, func(t time.Time) tea.Msg {
						return clearToastMsg{}
					})
					return m, tea.Batch(fpCmd, clearCmd)
				}
			}
			m.ShowFilePicker = false
			m.Mode = ViewChat
		}
	}

	return m, tea.Batch(cmd, tiCmd, vpCmd, spCmd, fpCmd, fileIdxCmd)
}

// composeInEditor stages text in a temp file and opens it in the user's
// editor ($EDITOR, falling back to "vi"). done builds the completion
// message: it receives (err, "") when the editor process fails or the file
// cannot be read back, and (nil, content) with the file's contents trailing
// CR/LF stripped on success. The temp file is removed when the editor exits.
// Returns (nil, err) when the temp file cannot be created or written, so no
// editor is launched against a missing file.
func composeInEditor(text string, done func(error, string) tea.Msg) (tea.Cmd, error) {
	tempFile, err := os.CreateTemp("", "late-compose-*.md")
	if err != nil {
		return nil, err
	}

	if text != "" {
		if _, err := tempFile.Write([]byte(text)); err != nil {
			tempFile.Close()
			os.Remove(tempFile.Name())
			return nil, err
		}
	}
	tempFile.Close()

	editor := os.Getenv("EDITOR")
	if editor == "" {
		editor = "vi"
	}

	c := exec.Command(editor, tempFile.Name())

	return tea.ExecProcess(c, func(err error) tea.Msg {
		defer os.Remove(tempFile.Name())
		if err != nil {
			return done(err, "")
		}
		data, err := os.ReadFile(tempFile.Name())
		if err != nil {
			return done(err, "")
		}
		return done(nil, strings.TrimRight(string(data), "\r\n"))
	}), nil
}

func (m Model) updateChat(msg tea.Msg) (Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyMsg:
		focusedState := m.GetAgentState(m.Focused.ID())

		// Theme selector view key handling
		if m.Mode == ViewThemes {
			switch msg.String() {
			case "up", "k":
				if len(m.ThemeEntries) > 0 {
					m.ThemeIndex = max(0, m.ThemeIndex-1)
					m.updateViewport()
				}
				return m, nil
			case "down", "j":
				if len(m.ThemeEntries) > 0 {
					m.ThemeIndex = min(len(m.ThemeEntries)-1, m.ThemeIndex+1)
					m.updateViewport()
				}
				return m, nil
			case "enter":
				if info := m.FindThemeByIndex(m.ThemeIndex); info != nil {
					if err := m.ApplyTheme(info); err != nil {
						m.ToastMessage = "theme apply failed: " + err.Error()
						m.ToastExpireTime = time.Now().UnixMilli() + 4000
					} else {
						m.ToastMessage = "theme applied: " + info.ThemeName
						m.ToastExpireTime = time.Now().UnixMilli() + 3000
						if m.AppConfig != nil {
							m.AppConfig.Theme = info.ID
							if scopeMsg, err := m.persistSettings(m.AppConfig); err != nil {
								// The theme IS applied for this session, but a
								// degraded config or a non-durable location makes
								// the save refuse: say so instead of silently
								// dropping the user's choice on the next start.
								focusedState.StatusText = "settings changed but won't persist: " + err.Error()
							} else {
								m.ToastMessage += ". " + scopeMsg
							}
						}
					}
					clearCmd := tea.Tick(4*time.Second, func(t time.Time) tea.Msg {
						return clearToastMsg{}
					})
					m.Mode = ViewChat
					m.updateViewport()
					return m, clearCmd
				}
				return m, nil
			case "esc", "q":
				m.Mode = ViewChat
				m.updateViewport()
				return m, nil
			}
			return m, nil
		}

		// Subagents inspector view key handling
		if m.Mode == ViewSubagents {
			if m.SubagentDetail {
				switch msg.String() {
				case "esc", "enter", "backspace", "left", "q":
					m.SubagentDetail = false
					m.Viewport.GotoTop()
					m.updateViewport()
					m.ensureSubagentRowVisible()
					return m, nil
				case "up", "k":
					m.Viewport.SetYOffset(max(0, m.Viewport.YOffset()-1))
					return m, nil
				case "down", "j":
					m.Viewport.SetYOffset(m.Viewport.YOffset() + 1)
					return m, nil
				case "pgup", "b":
					m.Viewport.PageUp()
					return m, nil
				case "pgdown", " ", "f":
					m.Viewport.PageDown()
					return m, nil
				}
				return m, nil
			}
			switch msg.String() {
			case "up", "k":
				if len(m.SubagentEntries) > 0 {
					m.SubagentIndex = max(0, m.SubagentIndex-1)
					m.updateViewport()
					m.ensureSubagentRowVisible()
				}
				return m, nil
			case "down", "j":
				if len(m.SubagentEntries) > 0 {
					m.SubagentIndex = min(len(m.SubagentEntries)-1, m.SubagentIndex+1)
					m.updateViewport()
					m.ensureSubagentRowVisible()
				}
				return m, nil
			case "enter", "right":
				if len(m.SubagentEntries) > 0 {
					m.SubagentDetail = true
					m.Viewport.GotoTop()
					m.updateViewport()
				}
				return m, nil
			case "esc", "q":
				m.Mode = ViewChat
				focusedState.RenderedHistory = nil
				m.updateViewport()
				return m, nil
			}
			return m, nil
		}

		// Model picker view key handling
		if m.Mode == ViewModelPicker {
			// A pending D7 confirm owns the next key: `y` performs exactly the
			// write that was described, and ANY other key drops it with nothing
			// written. The staged commit already holds the finished Config copy
			// (routing plus any models[] entry it creates), so answering is never
			// re-deciding anything — and dropping it touches nothing, because
			// the staged copy is not m.AppConfig.
			if m.pendingModelPickerCommit != nil {
				pending := m.pendingModelPickerCommit
				m.pendingModelPickerCommit = nil
				if msg.String() != "y" {
					m.ModelPickerStatus = "cancelled: no model key was written to " + pending.projectSecretPath
					m.updateViewport()
					return m, nil
				}
				return m.commitModelPickerSelection(pending, focusedState)
			}
			switch msg.String() {
			case "up":
				m.ModelPickerAgentIndex = max(0, m.ModelPickerAgentIndex-1)
				m.updateViewport()
				m.ensureModelPickerRowVisible()
				return m, nil
			case "down":
				m.ModelPickerAgentIndex = min(len(m.ModelPickerAgents)-1, m.ModelPickerAgentIndex+1)
				m.updateViewport()
				m.ensureModelPickerRowVisible()
				return m, nil
			case "left":
				if len(m.ModelPickerAgents) > 0 && len(m.ModelPickerModels) > 0 {
					activeAgent := m.ModelPickerAgents[m.ModelPickerAgentIndex]
					currentSel := m.ModelPickerAgentSelections[activeAgent]
					newSel := max(0, currentSel-1)
					m.ModelPickerAgentSelections[activeAgent] = newSel
					m.followModelPickerWindow(newSel)
					m.updateViewport()
				}
				return m, nil
			case "right":
				if len(m.ModelPickerAgents) > 0 && len(m.ModelPickerModels) > 0 {
					activeAgent := m.ModelPickerAgents[m.ModelPickerAgentIndex]
					currentSel := m.ModelPickerAgentSelections[activeAgent]
					newSel := min(len(m.ModelPickerModels)-1, currentSel+1)
					m.ModelPickerAgentSelections[activeAgent] = newSel
					m.followModelPickerWindow(newSel)
					m.updateViewport()
				}
				return m, nil
			case "[", "]":
				// Page the focused row's window. The step is exactly the width the
				// row renders (modelPickerWindowSize), which is why the view and this
				// key share it: page by a different number and the keys land on a
				// range the row never paints.
				//
				// The selection rides along at the same offset inside the page. It
				// has to: the row always scrolls to keep the selection visible
				// (modelPickerScrollToSelected), so a page that left the selection
				// behind would snap straight back and the key would look dead — and
				// paging that also moved what Enter saves is what "the rest of the
				// list" means here.
				if len(m.ModelPickerAgents) > 0 && len(m.ModelPickerModels) > 0 {
					activeAgent := m.ModelPickerAgents[m.ModelPickerAgentIndex]
					window := modelPickerWindowSize(m.Width)
					step := window
					if msg.String() == "[" {
						step = -step
					}
					start := modelPickerClampWindowStart(len(m.ModelPickerModels), m.ModelPickerWindow+step, window)
					offset := m.ModelPickerAgentSelections[activeAgent] - m.ModelPickerWindow
					if offset < 0 || offset >= window {
						// The selection was not on the page to begin with (a refetch
						// re-anchored it): start the new page from its first
						// candidate rather than guessing.
						offset = 0
					}
					newSel := min(start+offset, len(m.ModelPickerModels)-1)
					if start == m.ModelPickerWindow {
						// The page cannot advance — this is the end of the list. Keep
						// walking the selection anyway, so the last page's candidates
						// are reachable by paging alone instead of by a run of →;
						// the window follows it and the clamp holds it at the edge.
						newSel = min(max(m.ModelPickerAgentSelections[activeAgent]+step, 0), len(m.ModelPickerModels)-1)
					}
					m.ModelPickerWindow = modelPickerScrollToSelected(len(m.ModelPickerModels), start, newSel, window)
					m.ModelPickerAgentSelections[activeAgent] = newSel
					m.updateViewport()
				}
				return m, nil
			case "r":
				// Refetch the endpoint's list. This is a READ, so it deliberately
				// does NOT carry hasActiveAgent(): that guard exists because a WRITE
				// would swap the model under a running request (Enter, below), and
				// refusing to look at the endpoint while an agent streams buys
				// nothing but a stale list.
				//
				// cancelEndpointModelList moves the epoch first, so the answer of the
				// attempt this replaces is discarded where it lands
				// (finishEndpointModelList, update.go:2669) instead of being grafted
				// onto the new one. startEndpointModelList then re-arms loading and
				// clears the previous sentence, and the cache is bypassed by
				// construction — it is written BY an answer, never consulted here.
				if m.ListEndpointModels == nil {
					return m, nil
				}
				m.cancelEndpointModelList()
				m.ModelPickerStatus = ""
				return m, m.startEndpointModelList(m.resolveModelPickerEndpoint())
			case "enter":
				if m.hasActiveAgent() {
					m.ToastMessage = "Models can be changed when all agents are idle"
					m.ToastWarning = true
					m.ToastExpireTime = time.Now().UnixMilli() + 3000
					clearCmd := tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
						return clearToastMsg{}
					})
					return m, clearCmd
				}

				// One staging pass, one save, one commit — see stageModelPickerCommit.
				// (Upstream's inline `config.SaveConfig(&stagedConfig)` here is
				// deliberately NOT taken: it wrote from the Update goroutine, which
				// self-deadlocks against p.Send in the commit path.)
				commit, refusal := m.stageModelPickerCommit()
				if refusal != "" {
					// The picker stays open: the user's other choices are still
					// worth keeping, and the sentence names what to change.
					m.ModelPickerStatus = refusal
					m.updateViewport()
					return m, nil
				}
				if commit != nil && commit.projectSecretPath != "" {
					// D7: the write would put a model key inside a working tree.
					// Describe it and wait; nothing has been written yet.
					m.pendingModelPickerCommit = commit
					m.ModelPickerStatus = fmt.Sprintf(
						"writing a model key into %s, which lives in your workspace — this file will contain %d model key(s); git: not probed here, so treat it as NOT ignored. Press y to write it anyway, any other key to cancel.",
						commit.projectSecretPath, commit.stagedModelKeyCount())
					// The same sentence in the status bar, because the picker's own
					// status line is a later step (the view does not render
					// ModelPickerStatus yet) and a question nobody can read is not a
					// gate. It deliberately gets NO clear-toast tick: the house 3s
					// timer would erase a prompt that is still waiting to be
					// answered, and the next key replaces it either way.
					m.ToastMessage = "press y to write a model key into the project config — any other key cancels"
					m.ToastWarning = true
					m.ToastExpireTime = time.Now().UnixMilli() + 60_000
					m.updateViewport()
					return m, nil
				}
				return m.commitModelPickerSelection(commit, focusedState)

			case "esc":
				// Leaving the picker drops the whole request: the epoch moves so
				// an answer already in flight is discarded when it lands (it may
				// have been a 2 MiB read on a slow endpoint, and the screen that
				// asked for it is gone), and cancel tells the fetcher so.
				m.cancelEndpointModelList()
				m.pendingModelPickerCommit = nil
				m.Mode = ViewChat
				focusedState.RenderedHistory = nil
				m.updateLayout()
				m.updateViewport()
				return m, nil
			}
			return m, nil
		}

		// Rewind view key handling
		if m.Mode == ViewRewind {
			switch msg.String() {
			case "up":
				m.RewindIndex = max(0, m.RewindIndex-1)
				m.updateViewport()
				m.Viewport.SetYOffset(max(0, 2+m.RewindIndex*2-m.Viewport.Height()/2))
				return m, nil
			case "down":
				m.RewindIndex = min(len(m.RewindEntries)-1, m.RewindIndex+1)
				m.updateViewport()
				m.Viewport.SetYOffset(max(0, 2+m.RewindIndex*2-m.Viewport.Height()/2))
				return m, nil
			case "enter":
				if m.CompactionRunning {
					m.ToastMessage = "cannot rewind while compaction is running"
					m.ToastWarning = true
					m.ToastExpireTime = time.Now().UnixMilli() + 3000
					m.updateViewport()
					return m, nil
				}
				if curGen, hasGen := historyGenFor(m.Focused); m.RewindHasHistoryGen && hasGen && curGen != m.RewindHistoryGen {
					entries := buildRewindEntries(m.Focused.History())
					m.RewindHistoryGen = curGen
					m.RewindHasHistoryGen = true
					m.RewindEntries = entries
					if len(entries) == 0 {
						m.Mode = ViewChat
					} else {
						m.RewindIndex = min(m.RewindIndex, len(entries)-1)
					}
					m.ToastMessage = "history changed while rewind menu was open — targets refreshed"
					m.ToastWarning = true
					m.ToastExpireTime = time.Now().UnixMilli() + 3000
					m.updateViewport()
					return m, nil
				}
				if m.RewindIndex >= 0 && m.RewindIndex < len(m.RewindEntries) {
					entry := m.RewindEntries[m.RewindIndex]
					if m.RewindCompose {
						cmd, err := composeInEditor(entry.Content, func(err error, content string) tea.Msg {
							return rewindComposeFinishedMsg{index: entry.Index, content: content, err: err}
						})
						if err != nil {
							m.Err = err
							return m, nil
						}
						return m, cmd
					}
					// The rewind itself is upstream's: it puts the prompt back into
					// the input box, truncates the history, drops the render cache
					// and raises the "conversation rewound" toast. A failed
					// m.Focused.Rewind there records m.Err and returns no command,
					// so the picker stays open instead of looking like it worked.
					rewindCmd := m.rewindTo(entry.Index, entry.Content)
					if rewindCmd == nil {
						return m, nil
					}

					// The fork's resets on top of it, neither of which rewindTo
					// knows about: the picker's pinned history generation, and —
					// exactly like /new — re-arming the one-shot 413
					// payload-recovery compaction, so a conversation that already
					// burned its recovery pass does not keep a 413 permanent even
					// after the user rolled back to a smaller history.
					m.RewindHistoryGen = 0
					m.RewindHasHistoryGen = false
					m.compactionEpoch++

					focusedState.PayloadRecoveryUsed = false

					tokenCmd := refreshHistoryTokensCmd(m.Focused, m.compactionEpoch)
					return m, tea.Batch(rewindCmd, tokenCmd)
				}
				return m, nil
			case "esc":
				m.Mode = ViewChat
				m.RewindEntries = nil
				m.RewindHistoryGen = 0
				m.RewindHasHistoryGen = false
				focusedState.RenderedHistory = nil
				m.updateViewport()
				return m, nil
			}
			return m, nil
		}

		// Commit log view key handling
		if m.Mode == ViewCommitLog {
			if m.CommitDetail != "" {
				switch msg.String() {
				case "esc", "enter":
					m.CommitDetail = ""
					m.updateViewport()
					return m, nil
				case "up":
					m.Viewport.SetYOffset(m.Viewport.YOffset() - 1)
					return m, nil
				case "down":
					m.Viewport.SetYOffset(m.Viewport.YOffset() + 1)
					return m, nil
				}
				return m, nil
			}
			switch msg.String() {
			case "up":
				m.CommitIndex = max(0, m.CommitIndex-1)
				m.updateViewport()
				m.Viewport.SetYOffset(max(0, 2+m.CommitIndex*3-m.Viewport.Height()/2))
				return m, nil
			case "down":
				m.CommitIndex = min(len(m.CommitEntries)-1, m.CommitIndex+1)
				m.updateViewport()
				m.Viewport.SetYOffset(max(0, 2+m.CommitIndex*3-m.Viewport.Height()/2))
				return m, nil
			case "enter":
				if m.CommitIndex >= 0 && m.CommitIndex < len(m.CommitEntries) {
					detail, err := git.ShowCommit(m.CWD, m.CommitEntries[m.CommitIndex].Hash)
					if err != nil {
						m.Err = err
					} else {
						m.CommitDetail = detail
					}
					m.updateViewport()
				}
				return m, nil
			case "esc":
				// Let esc fall through to the esc handler below
				m.Mode = ViewChat
				m.CommitEntries = nil
				focusedState.RenderedHistory = nil
				m.updateViewport()
				return m, nil
			}
			return m, nil
		}

		// Config provenance view key handling (/config). The view is a report,
		// so it owns exactly two keys — the esc/q pair the /themes picker uses
		// — and swallows every other one instead of letting it type into the
		// prompt or reach the conversation (forwardToInput is already off for
		// this mode). Dismissing restores ViewChat and drops the transcript
		// cache, like every other full-screen view, so normal input works
		// again from the next keystroke.
		if m.Mode == ViewConfig {
			switch msg.String() {
			case "esc", "q":
				m.Mode = ViewChat
				focusedState.RenderedHistory = nil
				m.updateViewport()
				return m, nil
			}
			return m, nil
		}

		// Status glossary view key handling (/status). The page is a report, so
		// it owns exactly the esc/q pair the /config report uses and swallows
		// every other key instead of letting it type into the prompt or reach a
		// pending tool approval (forwardToInput is already off for this mode).
		// Dismissing restores ViewChat and drops the transcript cache, like every
		// other full-screen view, so input works again from the next keystroke.
		//
		// The /cache report shares the block because it is the same kind of
		// surface and needs the same key set: esc / q back, everything else
		// swallowed. Nothing else is shared — /status repaints from a static
		// []string through updateViewport, while /cache holds measured rows that
		// were painted once when the command ran, so dismissing must NOT
		// re-render it and the mode's own render branch does not exist.
		if m.Mode == ViewStatus || m.Mode == ViewCache {
			switch msg.String() {
			case "esc", "q":
				m.Mode = ViewChat
				focusedState.RenderedHistory = nil
				m.updateViewport()
				return m, nil
			}
			return m, nil
		}

		// /expand: the archive listing is read-only, but its `enter` writes a
		// restore file, so the mode keeps its own key set for the same reason
		// /config does — and because a stray keystroke here would be a prompt
		// submission wearing a navigation key.
		if m.Mode == ViewExpand {
			return m.updateExpandKeys(msg, focusedState)
		}

		// The /compaction editor (/compaction). Unlike every other view here it
		// mutates live state, so it owns the WHOLE key set and returns for every
		// keystroke: a key that escaped to the code below could submit a prompt
		// (the "y" of a half-changed threshold becoming a message to the agent)
		// or answer a pending tool approval that is not the editor's to answer.
		if m.Mode == ViewCompactionEdit {
			return m.updateCompactionEditor(msg, focusedState)
		}

		// Esc confirmation handling
		if m.EscConfirmPending {
			switch msg.String() {
			case "y", "Y":
				m.EscConfirmPending = false
				focusedState := m.GetAgentState(m.Focused.ID())
				if focusedState.State == StateThinking || focusedState.State == StateStreaming || focusedState.State == StateStopping || m.CompactionRunning {
					m, _ = m.interruptFocusedAgent()
					if s := m.GetAgentState(m.Focused.ID()); s != nil {
						s.LastTotalContent = ""
					}
					m.updateViewport()
				} else {
					m.cancelCompaction()
					return m, tea.Quit
				}
				return m, nil
			case "n", "N", "esc":
				m.EscConfirmPending = false
				if s := m.GetAgentState(m.Focused.ID()); s != nil {
					s.LastTotalContent = ""
				}
				m.updateViewport()
				return m, nil
			}
		}

		// Autocomplete takes priority when active
		if m.ShowAutocomplete {
			switch msg.String() {
			case "up":
				m.AutocompleteIndex = max(0, m.AutocompleteIndex-1)
				return m, nil
			case "down":
				m.AutocompleteIndex = min(len(m.AutocompleteItems)-1, m.AutocompleteIndex+1)
				return m, nil
			case "tab":
				return m.acceptAutocomplete(), nil // fill in, don't submit
			case "enter":
				m = m.acceptAutocomplete()
				// Fall through to normal "enter" handling for submission
			case "esc":
				m.autocompleteDismissed = m.currentAutocompleteTrigger()
				m.closeAutocomplete()
				return m, nil
			}
		}

		switch msg.String() {
		case "esc", "ctrl+g":
			if msg.String() == "esc" {
				if m.ShowFilePicker {
					m.ShowFilePicker = false
					m.Mode = ViewChat
					return m, nil
				}
				if m.EscConfirmPending {
					m.EscConfirmPending = false
					m.updateViewport()
					return m, nil
				}
				if m.Mode == ViewCommitLog {
					if m.CommitDetail != "" {
						m.CommitDetail = ""
						m.updateViewport()
						return m, nil
					}
					m.Mode = ViewChat
					m.CommitEntries = nil
					focusedState.RenderedHistory = nil
					m.updateViewport()
					return m, nil
				}
				if m.Mode != ViewChat {
					m.Mode = ViewChat
					focusedState.RenderedHistory = nil
					m.updateViewport()
					return m, nil
				}
				if m.CompactionRunning {
					return m.interruptFocusedAgent()
				}
				// Main view Esc — always show confirmation
				m.escBgContent = m.Viewport.View()
				m.EscConfirmPending = true
				if s := m.GetAgentState(m.Focused.ID()); s != nil {
					s.LastTotalContent = ""
				}
				m.updateViewport()
				return m, nil
			}
			return m.interruptFocusedAgent()

		case "enter":
			if m.ShowFilePicker || m.RunningPluginAction != "" {
				return m, nil
			}
			m.ShowAutocomplete = false
			m.AutocompleteItems = nil
			m.AutocompleteIndex = 0

			input := m.Input.Value()
			if strings.TrimSpace(input) == "" {
				return m, nil
			}

			// Slash commands (trim spaces so autocomplete-added trailing space still works)
			cmd := strings.TrimSpace(input)
			if strings.HasPrefix(input, "/compose") {
				if input == "/compose" || strings.HasPrefix(input, "/compose ") {
					text := strings.TrimPrefix(input, "/compose")
					text = strings.TrimSpace(text)

					execCmd, err := composeInEditor(text, func(err error, content string) tea.Msg {
						return composeFinishedMsg{content: content, err: err}
					})
					if err != nil {
						m.Err = err
						return m, nil
					}

					m.Input.Reset()
					m.Input.SetValue("")
					m.ShowAutocomplete = false
					m.AutocompleteItems = nil
					m.AutocompleteIndex = 0

					return m, execCmd
				}
			}
			if cmd == "/quit" {
				return m, tea.Quit
			}
			if cmd == "/help" {
				m.Input.Reset()
				m.Input.SetValue("")
				m.Mode = ViewHelp
				focusedState.RenderedHistory = nil
				m.updateLayout()
				return m, nil
			}
			// /config — the read-only provenance report. It opens a view and
			// reads NOTHING: every fact comes from m.ConfigEnvironment, the
			// value main.go detected once at startup (configenv.Detect probes
			// a directory with a real file, so calling it here would make a
			// keypress write to the user's config directory).
			if cmd == "/config" {
				m.Input.Reset()
				m.Input.SetValue("")
				m.ShowAutocomplete = false
				m.AutocompleteItems = nil
				m.AutocompleteIndex = 0
				m.Mode = ViewConfig
				focusedState.RenderedHistory = nil
				m.updateViewport()
				return m, nil
			}
			// /cache — the read-only prompt-cache report. Like /status it opens a
			// view and writes NOTHING: the rows come from the endpoint's own
			// numbers, read through the optional inferenceSampler seam in
			// cache_report.go, so a keypress here cannot touch the record store,
			// the config file or the compaction pipeline. The arm is load-bearing
			// for the same reason /status's is: an unrecognised slash command does
			// not error here, it falls through to submitMessage and becomes a
			// prompt to the model, so /cache without this arm would be sent to the
			// agent as a message.
			//
			// Unlike /status the page is MEASURED rather than static, so it is
			// painted here: renderCacheView returns its content instead of setting
			// it (the renderer deliberately never touches the viewport) and
			// ViewCache has no render branch in updateViewport, so SetContent must
			// come first — the updateViewport below only marks the transcript
			// dirty, which cannot paint over a page already on screen.
			if cmd == "/cache" {
				m.Input.Reset()
				m.Input.SetValue("")
				m.ShowAutocomplete = false
				m.AutocompleteItems = nil
				m.AutocompleteIndex = 0
				m.Mode = ViewCache
				focusedState.RenderedHistory = nil
				m.Viewport.SetContent(renderCacheView(m))
				m.updateViewport()
				return m, nil
			}
			// /status — the read-only footer glossary. Like /config it opens a
			// view and reads NOTHING: the text is a static []string in
			// status_view.go, so a keypress here cannot touch the record store,
			// the config file or the compaction pipeline. The arm is load-
			// bearing for a second reason: an unrecognised slash command does
			// not error here, it falls through to submitMessage and becomes a
			// prompt to the model, so /status without this arm would be sent to
			// the agent as a message.
			if cmd == "/status" {
				m.Input.Reset()
				m.Input.SetValue("")
				m.ShowAutocomplete = false
				m.AutocompleteItems = nil
				m.AutocompleteIndex = 0
				m.Mode = ViewStatus
				focusedState.RenderedHistory = nil
				m.updateViewport()
				return m, nil
			}
			// /expand [id] — no argument opens the archive listing; an id restores
			// straight away, because the id is what the transcript pointer already
			// told the user and re-opening a browser to click it would be a second
			// step for information they are holding.
			if cmd == "/expand" || strings.HasPrefix(input, "/expand ") {
				m.openExpandView(strings.TrimSpace(strings.TrimPrefix(input, "/expand")))
				return m, nil
			}
			// /compaction — the live editor. THE SNAPSHOT IS TAKEN HERE AND ONLY
			// HERE: one read of the live holder when the screen opens, so the
			// values on screen, the (!live) markers and the PENDING CHANGES list
			// all describe the same instant. Reading it per keystroke (or per
			// frame) would let the baseline move under the user, which is how a
			// settings screen starts reporting "no changes" next to an edit that
			// is plainly on screen — and the holder accessor is exactly the kind
			// of locked read the CompactionFacts rule keeps off the render path.
			//
			// No snapshot callback means this run wired nothing: the editor still
			// opens (the table itself is the honest answer about what this session
			// can and cannot change) with the refusal already on screen, so the
			// user learns it from the screen they asked for rather than from a
			// dead keypress.
			if cmd == "/compaction" {
				m.Input.Reset()
				m.Input.SetValue("")
				m.ShowAutocomplete = false
				m.AutocompleteItems = nil
				m.AutocompleteIndex = 0
				if m.CompactionLiveSnapshot != nil {
					m.CompactionDraft = m.CompactionLiveSnapshot().Clone()
					m.CEditOutcome = nil
				} else {
					m.CompactionDraft = CompactionDraft{}
					m.CEditOutcome = &CompactionEditOutcome{Refused: compactionEditNotWired}
				}
				// The pristine copy dirty-ness is measured against, and the
				// cursor/entry state, reset every time the screen opens: a stale
				// sub-cursor would point at an override list that no longer
				// exists, and a stale error would accuse the next session of the
				// last one's typo.
				m.CEditApplied = m.CompactionDraft.Clone()
				m.CEditCursor = 0
				m.CEditRowCursor = compactionEditRowList
				m.CEditTyping = false
				m.CEditTypeHint = ""
				m.CEditErr = ""
				m.Mode = ViewCompactionEdit
				focusedState.RenderedHistory = nil
				m.updateViewport()
				return m, nil
			}
			if cmd == "/todos" {
				m.Input.Reset()
				m.Input.SetValue("")
				if m.Width < 85 {
					m.ToastMessage = "Terminal too narrow for side pane (need >= 85 cols)"
					m.ToastWarning = true
					m.ToastExpireTime = time.Now().UnixMilli() + 3000
					clearCmd := tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
						return clearToastMsg{}
					})
					m.updateViewport()
					return m, clearCmd
				}
				m.ShowTodoPane = !m.ShowTodoPane
				m.TodoPaneAuto = false // the user has taken control
				m.TodoPaneFocused = false
				m.TodoScrollOffset = 0
				for _, s := range m.AgentStates {
					s.RenderedHistory = nil
				}
				m.updateLayout()
				return m, nil
			}
			if cmd == "/jev-compact-context" {
				m.Input.Reset()
				m.Input.SetValue("")
				m.ShowAutocomplete = false
				m.AutocompleteItems = nil
				m.AutocompleteIndex = 0
				// A compaction REWRITES history, so it invalidates the frozen
				// prompt-cache prefix: the next request is a full re-prefill.
				// While an agent runs — including the orchestrator parked inline
				// inside a subagent, whose own request is already in flight — the
				// walk races that turn and guarantees the miss the moment the
				// child returns. Same refusal shape as the /model picker's busy
				// gate (see the "enter" case above) and the rewind pickers.
				if m.hasActiveAgent() {
					return m, m.toast("cannot compact the conversation while an agent is running — wait for it to finish, or stop it first", true)
				}
				// Compaction needs the pipeline's scorer and store; without
				// them (compaction-mode off / no backend) there is nothing
				// to run.
				if m.Compactor == nil {
					focusedState.StatusText = compactionUnavailableStatus
					m.updateViewport()
					return m, nil
				}
				if m.CompactionRunning {
					focusedState.StatusText = "compaction already running"
					m.updateViewport()
					return m, nil
				}
				m.beginCompactionRun(m.Focused.ID())
				focusedState.StatusText = "compacting context..."
				m.updateViewport()
				return m, m.startCompaction()
			}
			if cmd == "/infobar" {
				m.Input.Reset()
				m.Input.SetValue("")
				m.ShowInfoBar = !m.ShowInfoBar
				m.updateLayout()
				feedback := "info bar off"
				if m.ShowInfoBar {
					feedback = "info bar on"
				}
				// Persist best-effort through the durability-aware resolver;
				// a save failure keeps the view toggle but is surfaced as
				// status text, carrying the refusal reason. On success the
				// returned scope sentence is appended to the toast so the
				// save location is explicit.
				scopeMsg := ""
				if m.AppConfig != nil {
					show := m.ShowInfoBar
					m.AppConfig.ShowInfoBar = &show
					if saved, err := m.persistSettings(m.AppConfig); err != nil {
						focusedState.StatusText = "failed to save info bar setting: " + err.Error()
					} else {
						scopeMsg = saved
					}
				}
				m.ToastMessage = feedback
				if scopeMsg != "" {
					m.ToastMessage += ". " + scopeMsg
				}
				m.ToastWarning = false
				m.ToastExpireTime = time.Now().UnixMilli() + 3000
				clearCmd := tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
					return clearToastMsg{}
				})
				m.updateViewport()
				return m, clearCmd
			}
			if cmd == "/timestamps" {
				m.Input.Reset()
				m.Input.SetValue("")
				m.ShowTimestamps = !m.ShowTimestamps
				feedback := "timestamps off"
				if m.ShowTimestamps {
					feedback = "timestamps on"
				}
				// Persist best-effort through the durability-aware resolver;
				// a save failure keeps the view toggle but is surfaced as
				// status text, carrying the refusal reason. On success the
				// returned scope sentence is appended to the toast so the
				// save location is explicit.
				scopeMsg := ""
				if m.AppConfig != nil {
					m.AppConfig.ShowTimestamps = m.ShowTimestamps
					if saved, err := m.persistSettings(m.AppConfig); err != nil {
						focusedState.StatusText = "failed to save timestamps setting: " + err.Error()
					} else {
						scopeMsg = saved
					}
				}
				// The toggle changes how every cached block renders; mark
				// the transcript dirty. The render pass also discards the
				// block cache whenever the timestamps flag differs from
				// the state it was rendered with.
				m.refreshTranscript()
				m.ToastMessage = feedback
				if scopeMsg != "" {
					m.ToastMessage += ". " + scopeMsg
				}
				m.ToastWarning = false
				m.ToastExpireTime = time.Now().UnixMilli() + 3000
				clearCmd := tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
					return clearToastMsg{}
				})
				m.updateViewport()
				return m, clearCmd
			}
			if cmd == "/model" {
				m.Input.Reset()
				m.Input.SetValue("")
				if m.hasActiveAgent() {
					m.ToastMessage = "Models can be changed when all agents are idle"
					m.ToastWarning = true
					m.ToastExpireTime = time.Now().UnixMilli() + 3000
					clearCmd := tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
						return clearToastMsg{}
					})
					m.updateViewport()
					return m, clearCmd
				}
				m.Mode = ViewModelPicker

				// Populate agent types
				m.ModelPickerAgents = append([]string{"orchestrator"}, m.subagentNames()...)

				// Populate stable model references.
				m.ModelPickerModels = []string{"default"}
				if m.AppConfig != nil {
					for _, model := range m.AppConfig.Models {
						m.ModelPickerModels = append(m.ModelPickerModels, model.Reference())
					}
				}

				m.ModelPickerAgentIndex = 0
				m.ModelPickerAgentSelections = make(map[string]int)

				// Load current selections
				for _, agentName := range m.ModelPickerAgents {
					selectedModelRef := ""
					if m.AppConfig != nil && m.AppConfig.AgentModels != nil {
						selectedModelRef = m.AppConfig.AgentModels[agentName]
					}
					foundIdx := 0 // default to 0 ("default")
					for idx, modelRef := range m.ModelPickerModels {
						if modelRef == selectedModelRef {
							foundIdx = idx
							break
						}
					}
					m.ModelPickerAgentSelections[agentName] = foundIdx
				}

				// What config.json declares is only half the answer: the endpoint
				// may serve models that have no entry yet, and choosing one of
				// those is how it GETS an entry (D5). The lookup is a network call,
				// so it goes out as a tea.Cmd and comes back as a modelsListMsg —
				// never inline here, which is the mistake that deadlocked this
				// picker once (see the comment above Model.ListEndpointModels).
				//
				// Everything discovery carries is reset FIRST: a sentence from the
				// previous open ("endpoint model list unavailable: …") must not be
				// on screen while this one is still asking, and a declined D7
				// confirm from an earlier visit must not be answerable now.
				m.ModelPickerDiscovered = nil
				m.ModelPickerStatus = ""
				m.ModelPickerWindow = 0
				m.pendingModelPickerCommit = nil

				// A cache hit serves the previous answer WITHOUT a second request:
				// /model reopened to change one agent must not re-walk the network,
				// and only a deliberate refetch (a later step) asks again.
				var endpointModelsCmd tea.Cmd
				if m.ListEndpointModels != nil {
					if endpoint := m.resolveModelPickerEndpoint(); endpoint.setting.URL != "" {
						if cached, ok := m.modelListCache[endpoint.setting.URL]; ok {
							m.applyDiscoveredModels(cached)
						} else {
							endpointModelsCmd = m.startEndpointModelList(endpoint)
						}
					}
				}

				focusedState.RenderedHistory = nil
				m.Viewport.GotoTop()
				m.updateLayout()
				return m, endpointModelsCmd
			}
			if cmd == "/new" {
				m.Input.Reset()
				m.Input.SetValue("")
				m.ShowAutocomplete = false
				m.AutocompleteItems = nil
				m.AutocompleteIndex = 0
				// A compaction run holds the session's historyMu for its
				// whole walk (scorer round trips included) and rewrites the
				// history it walked. StartNewConversation blocks on that
				// same lock — running /new mid-walk would freeze the whole
				// TUI with no feedback for the walk's duration, and the
				// finished run's report would then land on the fresh
				// conversation as if it had compacted it. Refuse instead;
				// the run ends and the user retries. The status line (not
				// Model.Err) carries the refusal: Err has no renderer.
				if m.CompactionRunning {
					m.GetAgentState(m.Focused.ID()).StatusText = "cannot start a new conversation while a context compaction is running — try again when it finishes"
					m.updateViewport()
					return m, nil
				}
				if err := m.Root.Reset(); err != nil {
					m.Err = fmt.Errorf("failed to start new conversation: %w", err)
					return m, nil
				}
				m.compactionEpoch++
				m.Focused = m.Root
				m.Pastes = make(map[string]string)
				for _, state := range m.AgentStates {
					state.Transcript = transcriptState{generation: state.Transcript.generation + 1}
					state.StreamingState = common.ContentEvent{}
					state.State = StateIdle
					state.RenderedHistory = nil
					state.CumulativeTokenCount = 0
					state.CachedHistoryLen = 0
					state.CachedHistoryTokens = 0
					state.LastTotalContent = ""
					// A fresh conversation re-arms the JEV auto-compaction
					// trigger for every agent.
					state.AutocompactDisarmed = false
					// ...and the one-shot 413 payload-recovery compaction.
					state.PayloadRecoveryUsed = false
					// ...and with them the per-agent /expand affordance: the
					// archived pointers it advertises left with the history, so
					// the hint has to go or a fresh session would keep offering
					// /expand for output it no longer references.
					state.ExpandHint = ""
				}
				m.LastFocusedID = ""
				m.Viewport.GotoTop()
				m.updateLayout()
				m.ToastMessage = "new conversation started"
				m.ToastWarning = false
				m.ToastExpireTime = time.Now().UnixMilli() + 3000
				clearCmd := tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
					return clearToastMsg{}
				})
				return m, clearCmd
			}
			if cmd == "/log" {
				m.Input.Reset()
				m.Input.SetValue("")
				entries, err := git.LogCommits(m.CWD, 30)
				if err != nil {
					m.Err = err
					return m, nil
				}
				m.CommitEntries = entries
				m.CommitIndex = 0
				m.CommitDetail = ""
				m.Mode = ViewCommitLog
				m.updateViewport()
				return m, nil
			}
			if cmd == "/rewind" {
				m.Input.Reset()
				m.Input.SetValue("")
				// INV-PERSIST-03: a rewind truncates history by INDEX, so the
				// picker is refused while a compaction can evict turns under it,
				// and the generation of the history the entries were built from is
				// pinned (see the Enter handler above).
				if m.CompactionRunning {
					m.GetAgentState(m.Focused.ID()).StatusText = "cannot rewind while a context compaction is running — try again when it finishes"
					m.updateViewport()
					return m, nil
				}
				gen, hasGen := historyGenFor(m.Focused)
				entries := buildRewindEntries(m.Focused.History())
				if len(entries) == 0 {
					m.ToastMessage = "no messages to rewind to"
					m.ToastWarning = false
					m.ToastExpireTime = time.Now().UnixMilli() + 3000
					clearCmd := tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
						return clearToastMsg{}
					})
					m.updateViewport()
					return m, clearCmd
				}
				m.RewindEntries = entries
				m.RewindHistoryGen = gen
				m.RewindHasHistoryGen = hasGen
				m.RewindIndex = len(entries) - 1 // Default to last user message
				m.RewindCompose = false
				m.Mode = ViewRewind
				m.updateViewport()
				return m, nil
			}
			if cmd == "/rewind-compose" {
				m.Input.Reset()
				m.Input.SetValue("")
				if s := m.GetAgentState(m.Focused.ID()); s.State != StateIdle && s.State != StateContextWarning {
					return m, m.toast("wait until the agent is idle to rewind", true)
				}
				// INV-PERSIST-03, same as /rewind above: a rewind truncates history
				// by INDEX, so the picker is refused while a compaction can evict
				// turns under it, and the generation of the history the entries were
				// built from is pinned. The compose path needs this even more than
				// /rewind, because the index is then carried across an open $EDITOR.
				if m.CompactionRunning {
					m.GetAgentState(m.Focused.ID()).StatusText = "cannot rewind while a context compaction is running — try again when it finishes"
					m.updateViewport()
					return m, nil
				}
				gen, hasGen := historyGenFor(m.Focused)
				entries := buildRewindEntries(m.Focused.History())
				if len(entries) == 0 {
					m.ToastMessage = "no messages to rewind to"
					m.ToastWarning = false
					m.ToastExpireTime = time.Now().UnixMilli() + 3000
					clearCmd := tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
						return clearToastMsg{}
					})
					m.updateViewport()
					return m, clearCmd
				}
				m.RewindEntries = entries
				m.RewindHistoryGen = gen
				m.RewindHasHistoryGen = hasGen
				m.RewindIndex = len(entries) - 1 // Default to last user message
				m.RewindCompose = true
				m.Mode = ViewRewind
				m.updateViewport()
				return m, nil
			}
			if cmd == "/subagents" {
				m.Input.Reset()
				m.Input.SetValue("")
				m.ShowAutocomplete = false
				m.AutocompleteItems = nil
				m.SubagentIndex = 0
				m.SubagentDetail = false
				m.Mode = ViewSubagents
				m.Viewport.GotoTop()
				m.updateViewport()
				return m, nil
			}
			// /themes [name] - list available plugin themes, or apply one.
			// "/themes" alone opens the picker; "/themes <name>" applies by
			// bare name or by namespaced ID. The "name" branch lives below.
			if cmd == "/themes" {
				m.Input.Reset()
				m.Input.SetValue("")
				if len(m.ThemeEntries) == 0 {
					m.ToastMessage = "no plugin themes installed"
					m.ToastExpireTime = time.Now().UnixMilli() + 3000
					clearCmd := tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
						return clearToastMsg{}
					})
					m.updateViewport()
					return m, clearCmd
				}
				// Default the cursor to the currently active theme (or 0).
				m.ThemeIndex = 0
				for i, t := range m.ThemeEntries {
					if t.ID == m.SelectedTheme || (t.ID == "default" && (m.SelectedTheme == "" || m.SelectedTheme == "default")) {
						m.ThemeIndex = i
						break
					}
				}
				m.Mode = ViewThemes
				m.updateViewport()
				return m, nil
			}
			if strings.HasPrefix(cmd, "/themes ") {
				// User supplied a name; resolve and apply inline.
				name := strings.TrimSpace(strings.TrimPrefix(cmd, "/themes "))
				m.Input.Reset()
				m.Input.SetValue("")
				if name == "" {
					m.Mode = ViewThemes
					m.updateViewport()
					return m, nil
				}
				info := m.FindTheme(name)
				if info == nil {
					m.ToastMessage = "theme not found: " + name
					m.ToastExpireTime = time.Now().UnixMilli() + 3000
					clearCmd := tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
						return clearToastMsg{}
					})
					m.updateViewport()
					return m, clearCmd
				}
				if err := m.ApplyTheme(info); err != nil {
					m.ToastMessage = "theme apply failed: " + err.Error()
					m.ToastExpireTime = time.Now().UnixMilli() + 4000
				} else {
					m.ToastMessage = "theme applied: " + info.ThemeName
					m.ToastExpireTime = time.Now().UnixMilli() + 3000
					if m.AppConfig != nil {
						m.AppConfig.Theme = info.ID
						if scopeMsg, err := m.persistSettings(m.AppConfig); err != nil {
							// The theme IS applied for this session, but a
							// degraded config or a non-durable location makes
							// the save refuse: say so instead of silently
							// dropping the user's choice on the next start.
							focusedState.StatusText = "settings changed but won't persist: " + err.Error()
						} else {
							m.ToastMessage += ". " + scopeMsg
						}
					}
				}
				clearCmd := tea.Tick(4*time.Second, func(t time.Time) tea.Msg {
					return clearToastMsg{}
				})
				m.updateViewport()
				return m, clearCmd
			}

			// Plugin command handler dispatch.
			//
			// If the input matches a registered plugin command AND a
			// CommandHandler is wired (see cmd/late/main.go), run the
			// handler ASYNCHRONOUSLY against the trailing args — a slow
			// plugin script must not freeze input and rendering. The
			// handler may:
			//   - return handled=true with non-empty output → toast
			//     "executed <name>: <first line>"; run ends here.
			//   - return handled=true with empty output  → silent toast.
			//   - return handled=true with err != nil    → error toast.
			//   - return handled=false                   → fall through to
			//     the legacy "dispatch as a plain prompt" path below
			//     (handled in pluginCommandResultMsg).
			if isPluginCmd(cmd, m.PluginCommands) && m.CommandHandler != nil {
				parts := strings.Fields(cmd)
				if len(parts) > 0 {
					name := parts[0]
					args := parts[1:]

					// Record in input history immediately
					if len(m.InputHistory) == 0 || m.InputHistory[len(m.InputHistory)-1] != cmd {
						m.InputHistory = append(m.InputHistory, cmd)
					}
					m.HistoryIndex = -1
					m.HistoryWorking = ""

					// Clear input box and dismiss autocomplete
					m.Input.Reset()
					m.Input.SetValue("")
					m.ShowAutocomplete = false
					m.AutocompleteItems = nil

					// Mark plugin command as running (displays animated ghost text & blocks input)
					m.RunningPluginAction = name
					m.RunningPluginActionVisibleAfter = time.Time{}

					return m, func() tea.Msg {
						output, handled, hErr := m.CommandHandler(context.Background(), name, args)
						return pluginCommandResultMsg{
							cmd:     cmd,
							name:    name,
							output:  output,
							handled: handled,
							err:     hErr,
						}
					}
				}
			}

			// Plugin-provided slash commands — check if the input is a registered plugin command
			if isPluginCmd(cmd, m.PluginCommands) {
				// Plugin commands without a handler are dispatched as regular
				// user prompts to the agent. The plugin's registered skills,
				// tools, and MCP servers handle the semantics.
				// Fall through to normal submission below.
			}

			// Run the full submit pipeline (preflight context warning,
			// attachment re-validation, paste expansion, plugin message
			// hooks, history, and orchestrator submission).
			return m.submitMessage(input)

		case "alt+enter":
			m.Input.InsertString("\n")
			return m, nil

		case "shift+home":
			m.Viewport.GotoTop()
			m.updateViewport()
			return m, nil

		case "shift+end":
			m.Viewport.GotoBottom()
			m.updateViewport()
			return m, nil

		case "home":
			if m.Input.Value() == "" {
				m.Viewport.GotoTop()
				m.updateViewport()
				return m, nil
			}
			return m, nil

		case "end":
			if m.Input.Value() == "" {
				m.Viewport.GotoBottom()
				m.updateViewport()
				return m, nil
			}
			return m, nil

		case "up":
			if m.Mode == ViewChat && m.isAtExactInputStart() {
				return m.navigateHistory(-1), nil
			}

		case "down":
			if m.Mode == ViewChat && m.isAtExactInputEnd() {
				return m.navigateHistory(1), nil
			}

		case "tab":
			// Allow focus switching regardless of agent state
			all := []common.Orchestrator{m.Root}
			for _, child := range m.Root.Children() {
				if !m.GetAgentState(child.ID()).Closed {
					all = append(all, child)
				}
			}

			idx := -1
			for i, a := range all {
				if a.ID() == m.Focused.ID() {
					idx = i
					break
				}
			}

			next := (idx + 1) % len(all)
			m.Focused = all[next]
			// Initialize state if missing
			m.GetAgentState(m.Focused.ID())
			m.updateViewport()
			return m, nil

		case "y", "Y":
			if focusedState.State == StateConfirmTool && focusedState.PendingConfirm != nil && m.Input.Value() == "" {
				focusedState.PendingConfirm.ResultCh <- "y"
				focusedState.PendingConfirm = nil
				focusedState.State = StateThinking
				m.updateViewport()
				return m, nil
			}

		case "n", "N":
			if focusedState.State == StateConfirmTool && focusedState.PendingConfirm != nil && m.Input.Value() == "" {
				focusedState.PendingConfirm.ResultCh <- "n"
				focusedState.PendingConfirm = nil
				focusedState.State = StateThinking
				m.updateViewport()
				return m, nil
			}

		case "s", "S", "p", "P", "g", "G":
			if focusedState.State == StateConfirmTool && focusedState.PendingConfirm != nil && m.Input.Value() == "" {
				focusedState.PendingConfirm.ResultCh <- msg.String()
				focusedState.PendingConfirm = nil
				focusedState.State = StateThinking
				m.updateViewport()
				return m, nil
			}

		}

	case McpStatusMsg:
		s := m.GetAgentState(m.Root.ID())
		if msg.Text == "" {
			s.StatusText = ""
			return m, nil
		}
		s.StatusText = msg.Text
		m.ToastMessage = msg.Text
		m.ToastWarning = msg.Warning
		m.ToastExpireTime = time.Now().UnixMilli() + 3000
		// The toast carries its own expiry above: schedule the clear tick
		// instead of clearing on the next loop iteration. The old
		// immediate-clear command erased the toast the moment Bubble Tea ran
		// the command — one rendered frame — making the toast invisible even
		// though the expiry was set for 3s.
		return m, tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
			return clearToastMsg{}
		})

	case ToastMsg:
		m.ToastMessage = msg.Text
		m.ToastWarning = msg.Warning
		duration := msg.Duration
		if duration <= 0 {
			duration = 3 * time.Second
		}
		m.ToastExpireTime = time.Now().UnixMilli() + duration.Milliseconds()
		return m, tea.Tick(duration, func(t time.Time) tea.Msg {
			return clearToastMsg{}
		})

	case BootstrapStatusMsg:
		m.BootstrapStatus = msg.Text
		if msg.RefreshView {
			m.updateViewport()
		}
		if !msg.Active {
			m.ToastMessage = msg.Text
			m.ToastWarning = msg.Warning
			m.ToastExpireTime = time.Now().UnixMilli() + 3000
			m.BootstrapStatus = ""
			return m, tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
				if msg.NextToast != nil {
					return *msg.NextToast
				}
				return clearToastMsg{}
			})
		}
		return m, nil

	case DiagnosticMsg:
		// Mid-session diagnostics (hook timeouts/errors, dropped-progress-
		// event notices) surface as a WARNING toast instead of raw stderr
		// writes, which would paint text over the alt-screen. A toast —
		// unlike a stderr line — cannot duplicate or displace the footer
		// status row. Empty text is ignored (nothing to report).
		if msg.Text == "" {
			return m, nil
		}
		text := msg.Text
		// The toast lives in the status bar; a long hook error must not
		// wrap or overflow it. Truncate to the terminal width with the
		// same ellipsis helper the bar itself uses at render time.
		if m.Width > 0 {
			text = m.truncateWithEllipsis(text, m.Width)
		}
		m.ToastMessage = text
		m.ToastWarning = true
		m.ToastExpireTime = time.Now().UnixMilli() + 6000
		m.updateViewport()
		return m, tea.Tick(6*time.Second, func(t time.Time) tea.Msg {
			return clearToastMsg{}
		})

	case CompactionStatusMsg:
		// A pushed snapshot replaces the footer's compaction state wholesale.
		// Nothing is merged or accumulated here — main.go owns the counters,
		// and adding them up a second time in the TUI is how they would start
		// to disagree with the runs that produced them. The viewport holds no
		// part of this (the chip and the info-bar segment are built from
		// m.Compaction at screen-build time), so there is no updateViewport()
		// call: the exit path through present() marks the screen dirty and
		// the next frame repaints the footer.
		m.Compaction = msg.Facts
		return m, nil

	case OrchestratorEventMsg:
		s := m.GetAgentState(msg.Event.OrchestratorID())
		// restoredToast delivers the recovery toast through the existing
		// ToastMsg handler when the RecoveryEvent branch below reports that
		// the retried attempt actually produced a response; it is returned
		// after the event switch below.
		var restoredToast tea.Cmd
		// autoCompactCmd fires when the focused agent's usage update crosses
		// the JEV auto-compaction threshold (see maybeJevAutoCompact); it is
		// returned after the event switch below.
		var autoCompactCmd tea.Cmd
		// payloadToastCmd surfaces the 413 payload-too-large guidance as a
		// warning toast (the error box already carries the full text).
		var payloadToastCmd tea.Cmd
		// payloadRecoveryCmd runs the one-shot 413 recovery compaction (see
		// maybePayloadRecoveryCompaction).
		var payloadRecoveryCmd tea.Cmd
		// spawnedToast briefly announces a new subagent. It is a toast rather
		// than status text because the parent stays blocked on the subagent,
		// so status text would sit in the bar for the subagent's whole run.
		var spawnedToast tea.Cmd
		// contextExceededToastCmd surfaces the context-exhaustion guidance —
		// including the executor guard's compaction outcome ("auto-compacted
		// (saved ~N tokens), retrying" or the unavailable/failed wording) —
		// as a warning toast. No TUI-side compaction runs here: the
		// executor's guard already did (or could not do) the work.
		var contextExceededToastCmd tea.Cmd

		switch event := msg.Event.(type) {
		case common.ContentEvent:
			s.Perf.observe(event, time.Now())
			// Any content event ends a stall episode: the watchdog's notice
			// described a silence that has now broken — even prompt-evaluation
			// progress is the provider visibly working — so the marker and its
			// "quiet 4m (streaming)" line go, and a later stall is noticed on
			// its own terms.
			s.clearStall()
			if isPrefillOnly(event) {
				// Only prompt-evaluation progress: nothing is streaming yet, so the
				// agent stays in its "thinking" state.
				return m, nil
			}
			if s.RetryVerb != "" {
				s.StatusText = ""
				if s.RetryVerb == retryVerbRejectedByAPI {
					restoredToast = func() tea.Msg {
						return ToastMsg{Text: "request accepted after retry", Duration: 2 * time.Second}
					}
				} else {
					restoredToast = func() tea.Msg {
						return ToastMsg{Text: "connection regained", Duration: 2 * time.Second}
					}
				}
				s.RetryVerb = ""
				s.StreamingStyledCache = ""
				s.StreamingChunkCount = 0
			}
			if strings.Contains(s.StatusText, "retry ") {
				s.StatusText = ""
			}
			s.StreamingState = event
			if s.State != StateConfirmTool {
				s.State = StateStreaming
			}
			s.Usage = event.Usage
			// Keep the previous count during deltas without provider usage.
			// Local tokenization runs only after the message is saved to history.
			if event.Usage.TotalTokens > 0 {
				s.CumulativeTokenCount = event.Usage.TotalTokens
				s.LastRealTokenCount = event.Usage.TotalTokens
				s.CachedHistoryLen = len(m.Focused.History())
			} else if event.Completed {
				orch := m.FindOrchestrator(event.ID)
				if orch == nil {
					orch = m.Focused
				}
				history := orch.History()
				s.CachedHistoryTokens = common.CalculateHistoryTokens(history, orch.SystemPrompt(), orch.ToolDefinitions())
				s.CachedHistoryLen = len(history)
				s.CumulativeTokenCount = s.CachedHistoryTokens
			}

			if event.Completed {
				s.Transcript.generation++
				s.Transcript.busy = false
			}
			s.Transcript.dirty = true
			// Presentation is coalesced by the frame clock.
			if event.ID == m.Focused.ID() {
				m.updateViewport()
			}
			// JEV auto-compaction trigger — the same flow as
			// /jev-compact-context, fired when the ROOT agent's just-updated
			// usage crosses the configured share of the context window,
			// regardless of which agent is focused: the compaction pass
			// always rewrites the root session's history, so only root
			// usage can drive the trigger (a focused subagent's usage
			// crossing is its own context, never compacted here).
			if event.ID == m.Root.ID() {
				if event.Completed {
					m.compactionEpoch++
				}
				autoCompactCmd = m.maybeJevAutoCompact(m.GetAgentState(m.Root.ID()))
			}
		case common.StatusEvent:
			switch event.Status {
			case "thinking":
				s.Perf.begin(time.Now())
				s.Transcript.generation++
				s.Transcript.busy = false
				if s.State != StateConfirmTool {
					s.State = StateThinking
				}
				// The agent is productive again: clear any error box pinned
				// by a previous failure. Recovery is announced by the
				// dedicated RecoveryEvent branch below (the orchestrator
				// emits it when the retried attempt actually succeeds), so
				// clearing the retry verb here is only a silent safety net
				// for a dropped RecoveryEvent — no toast.
				if s.Error != nil {
					s.Error = nil
				}
				s.RetryVerb = ""
				s.StatusText = "Working..."
				s.StreamingState = common.ContentEvent{ID: event.ID}
				// Clear streaming render cache for new turn
				s.StreamingStyledCache = ""
				s.StreamingChunkCount = 0
			case "closed":
				s.Perf.abort()
				s.clearStall()
				s.State = StateIdle
				s.StatusText = "Closed"
				s.Closed = true
				// A turn that ended closed must not produce a recovery
				// toast on the next turn.
				s.RetryVerb = ""
				// If the focused agent closed, switch back to parent (if any) or root
				if event.ID == m.Focused.ID() && s.State == StateIdle {
					if m.Focused.Parent() != nil {
						m.Focused = m.Focused.Parent()
					} else {
						m.Focused = m.Root
					}
					m.updateViewport()
				}
			case "error":
				s.Perf.abort()
				s.clearStall()
				s.State = StateIdle
				if event.Error != nil && event.Error.Error() == "image_unsupported" {
					s.StatusText = "Model does not support images"
					s.RenderedHistory = nil // Re-render to remove rolled-back message
				} else {
					s.StatusText = fmt.Sprintf("Error: %v", event.Error)
					s.Error = event.Error
					// A bare 413 (payload too large, byte level) is
					// actionable, not just fatal: the provider rejected the
					// request body outright, so the error text itself carries
					// the recovery guidance. The error box renders it above;
					// the warning toast repeats it where it stays readable
					// for a few seconds.
					if errors.Is(event.Error, client.ErrPayloadTooLarge) {
						payloadToastCmd = payloadTooLargeToastCmd()
						// One-shot recovery: compact once so the next
						// request can fit. Only the ROOT agent triggers it —
						// the recovery always compacts the root session, and
						// a subagent's 413 is not fixed by rewriting root
						// history.
						if event.ID == m.Root.ID() {
							payloadRecoveryCmd = m.maybePayloadRecoveryCompaction(s)
						}
					}
					// Context exhaustion (Phase B): the executor's guard
					// already ran its compaction rounds before this event
					// surfaced, so nothing is recovered here — but the
					// error text carries the compaction outcome ("context
					// limit hit — auto-compacted (saved ~N tokens), …" or
					// the unavailable/failed wording) and the transcript
					// error branch renders the dedicated context-limit
					// card from it. Keep the warning toast for visibility.
					if errors.Is(event.Error, client.ErrContextExceeded) {
						eventError := event.Error
						contextExceededToastCmd = func() tea.Msg {
							return ToastMsg{
								Text:     eventError.Error(),
								Warning:  true,
								Duration: 8 * time.Second,
							}
						}
					}
				}
				// A turn that ended in error must not produce a recovery
				// toast on the next turn.
				s.RetryVerb = ""
				// We don't clear rendered history so user can see what happened
			default:
				s.clearStall()
				s.State = StateIdle
				s.StatusText = "Ready"
				s.StreamingStyledCache = ""
				s.StreamingChunkCount = 0
			}
			if event.ID == m.Focused.ID() {
				m.updateViewport()
			}
		case common.StallEvent:
			// The liveness watchdog noticed this agent going quiet — and when
			// event.Stopped is set, it cancelled the child so the parent's turn
			// could continue. The State is deliberately left alone: a quiet
			// agent still occupies a slot, still owns its tab, and still has a
			// turn in flight, so the spinner and the running count must not
			// change here. What changes is that it is now visibly quiet:
			// AppState.Stalled drives the "N stalled" segment on the info bar
			// and the "⚠ <agent> quiet for …" warning on row 1, and this status
			// text names the silence for the focused agent.
			//
			// The duration is rendered compactly and never ticks: it is the
			// silence measured at the deciding moment, accurate only to the
			// watchdog's tick, so a live countdown here would be a fiction.
			// Anything the agent says next clears the marker (see
			// AppState.clearStall).
			s.Stalled = true
			s.StalledQuiet = event.Quiet
			s.StalledPhase = event.Phase
			if phase := strings.TrimSpace(event.Phase); phase != "" {
				s.StatusText = fmt.Sprintf("quiet %s (%s)", stallDuration(event.Quiet), phase)
			} else {
				s.StatusText = fmt.Sprintf("quiet %s", stallDuration(event.Quiet))
			}
			if event.ID == m.Focused.ID() {
				m.updateViewport()
			}
		case common.RetryEvent:
			// A stream attempt failed and the executor is retrying after
			// event.Delay. The agent stays busy (the spinner keeps running)
			// while retaining the partial output so it does not abruptly vanish.
			s.Transcript.generation++
			s.Transcript.busy = false
			s.State = StateThinking
			// The failure class decides the verb: an HTTP 400 is the API
			// rejecting the request body, not a lost connection. Context
			// exhaustion is its own verb — the executor guard compacted
			// history and the retry is immediate (event.Delay 0); the
			// wrapped outcome ("… auto-compacted (saved ~N tokens) …")
			// replaces the generic backoff tail.
			retryVerb := retryVerbConnectionLost
			var retryStatusErr *client.StatusError
			if errors.Is(event.Err, client.ErrContextExceeded) {
				retryVerb = strings.TrimSpace(strings.TrimPrefix(event.Err.Error(), client.ContextExceededGuidance))
				s.StatusText = fmt.Sprintf("%s — retrying", retryVerb)
				s.StreamingStyledCache = ""
				s.StreamingChunkCount = 0
				s.RetryVerb = retryVerbContextCompacted
				if event.ID == m.Focused.ID() {
					m.updateViewport()
				}
				break
			}
			if errors.As(event.Err, &retryStatusErr) && retryStatusErr.StatusCode == http.StatusBadRequest {
				retryVerb = retryVerbRejectedByAPI
			}
			// The status line is rendered once and never refreshed, so the
			// wording deliberately uses the past tense: "after Xs backoff"
			// is accurate once the wait completes, whereas "retrying in Xs"
			// would imply a live countdown that never ticks and could linger
			// on screen while the next attempt already streams.
			s.StatusText = fmt.Sprintf("%s — retry %d/%d after %s backoff", retryVerb, event.Attempt, event.MaxAttempts, event.Delay.Truncate(100*time.Millisecond))
			// Clear streaming render cache for the failed attempt
			s.StreamingStyledCache = ""
			s.StreamingChunkCount = 0
			s.RetryVerb = retryVerb
			if event.ID == m.Focused.ID() {
				m.updateViewport()
			}
		case common.RecoveryEvent:
			s.Perf.recovered(time.Now())
			// The retried attempt actually produced a response — announce it
			// immediately instead of guessing on the next turn's thinking
			// event (which may never come before content streams).
			s.Transcript.generation++
			s.State = StateThinking
			if s.RetryVerb != "" {
				s.StatusText = ""
				switch s.RetryVerb {
				case retryVerbRejectedByAPI:
					restoredToast = func() tea.Msg {
						return ToastMsg{Text: "request accepted after retry", Duration: 2 * time.Second}
					}
				case retryVerbContextCompacted:
					restoredToast = func() tea.Msg {
						return ToastMsg{Text: "request accepted after context compaction", Duration: 2 * time.Second}
					}
				default:
					restoredToast = func() tea.Msg {
						return ToastMsg{Text: "connection regained", Duration: 2 * time.Second}
					}
				}
				s.RetryVerb = ""
			} else {
				// Recovery for an agent whose retry verb was already cleared
				// (e.g. a stop raced the recovery): keep the status clean.
				s.StatusText = ""
			}
			if event.ID == m.Focused.ID() {
				m.updateViewport()
			}
		case common.ChildAddedEvent:
			label := "subagent"
			switchedView := false
			if event.Child != nil {
				label = formatAgentBreadcrumb(event.Child.ID())
				if m.AutoSwitchViewOnSpawn {
					m.Focused = event.Child
					// Initialize state if missing, the same way the tab
					// handler does when it reaches this agent.
					m.GetAgentState(event.Child.ID())
					switchedView = true
				}
			}
			spawnedToast = func() tea.Msg {
				text := label + " spawned"
				if !switchedView {
					text += " · tab to view"
				}
				return ToastMsg{Text: text, Duration: 2 * time.Second}
			}
			m.updateViewport()
		case common.StopRequestedEvent:
			s.Perf.abort()
			s.Transcript.generation++
			s.Transcript.busy = false
			s.PendingStop = false
			s.State = StateIdle
			s.StatusText = "Stopped"
			// A turn that ended in a user stop must not produce a recovery
			// toast on the next turn.
			s.RetryVerb = ""
			s.RenderedHistory = nil
			s.StreamingStyledCache = ""
			s.StreamingChunkCount = 0
			if event.ID == m.Focused.ID() {
				m.updateViewport()
			}
		case common.MessageQueuedEvent:
			if event.ID == m.Focused.ID() {
				m.updateViewport()
			}
		}

		// Compose every command the event produced. tea.Batch drops nils and
		// returns nil when the list is empty, so the fall-through to the
		// generic tail below is preserved when nothing fired.
		var eventCmds []tea.Cmd
		if restoredToast != nil {
			eventCmds = append(eventCmds, restoredToast)
		}
		if autoCompactCmd != nil {
			eventCmds = append(eventCmds, autoCompactCmd)
		}
		if payloadRecoveryCmd != nil {
			eventCmds = append(eventCmds, payloadRecoveryCmd)
		}
		if payloadToastCmd != nil {
			eventCmds = append(eventCmds, payloadToastCmd)
		}
		if spawnedToast != nil {
			eventCmds = append(eventCmds, spawnedToast)
		}
		if contextExceededToastCmd != nil {
			eventCmds = append(eventCmds, contextExceededToastCmd)
		}
		if len(eventCmds) > 0 {
			return m, tea.Batch(eventCmds...)
		}

	case ConfirmRequestMsg:
		s := m.GetAgentState(msg.OrchestratorID)
		s.State = StateConfirmTool
		msg.preview = buildApprovalPreview(msg.ToolCall)
		s.PendingConfirm = &msg
		m.updateViewport()
		return m, nil

	}

	return m, nil
}

// modelsListMsg is one /model endpoint-discovery attempt's outcome, delivered by
// the tea.Cmd startEndpointModelList returns.
//
// It is deliberately a message rather than a callback into the picker: the
// fetch runs on its own goroutine (Model.ListEndpointModels), and the only
// legal way to change a Model from there is to hand a value back to Update.
// endpointURL carries the base URL the answer belongs to, which is both the
// modelListCache key and the reason ids are never stored next to a credential —
// this struct holds no key at all, and startEndpointModelList is what fixes
// that shape.
//
// epoch is the guard every async picker path needs: a result for an attempt the
// user has already replaced (or left) must be discarded rather than grafted
// onto whatever list is on screen by then.
type modelsListMsg struct {
	ids         []string
	endpointURL string
	err         error
	epoch       uint64
}

// modelPickerEndpoint is the endpoint the picker asks, plus WHERE its credential
// came from. keySource is never the key: D7's whole point is that a key which
// arrived from the environment is about to be written onto disk for the first
// time, and the fact worth printing is the variable's name.
type modelPickerEndpoint struct {
	setting   config.ModelSetting
	keySource string // "config.json", "$OPENAI_API_KEY", …; "" when there is no key
}

// resolveModelPickerEndpoint answers "which endpoint should /model ask?", using
// the same precedence the running session uses: the orchestrator's routed
// models[] entry when one exists, the global OpenAI resolution otherwise. That
// is the only endpoint whose answer is actionable, because it is the endpoint
// whose key a newly created entry inherits — asking a different provider would
// offer models this session cannot call.
func (m *Model) resolveModelPickerEndpoint() modelPickerEndpoint {
	if m.AppConfig == nil {
		return modelPickerEndpoint{}
	}
	if setting, ok := m.AppConfig.GetModelForAgent("orchestrator"); ok {
		source := ""
		if setting.Key != "" {
			source = "config.json"
		}
		return modelPickerEndpoint{setting: setting, keySource: source}
	}
	resolved := config.ResolveOpenAISettings(m.AppConfig)
	return modelPickerEndpoint{
		setting: config.ModelSetting{
			URL:   resolved.BaseURL,
			Key:   resolved.APIKey,
			Model: resolved.Model,
		},
		keySource: endpointKeySource(resolved.APIKey),
	}
}

// endpointKeySource names where ResolveOpenAISettings' credential came from
// rather than what it is. The resolver puts the environment above the file
// (config.go:614-622), so a non-empty $OPENAI_API_KEY IS the key in force and
// persisting it is a secret moving from the environment onto disk — a transition
// the user is told about (D7), not one that is quietly made.
func endpointKeySource(key string) string {
	if key == "" {
		return ""
	}
	if value, ok := os.LookupEnv("OPENAI_API_KEY"); ok && value != "" {
		return "$OPENAI_API_KEY"
	}
	if value, ok := os.LookupEnv("LATE_SUBAGENT_API_KEY"); ok && value != "" && value == key {
		return "$LATE_SUBAGENT_API_KEY"
	}
	return "config.json"
}

// startEndpointModelList returns the tea.Cmd that asks one endpoint what it
// serves, following startCompactionWithContext's cancel/epoch shape for the same
// two reasons: the work must not run on the Update goroutine, and its result
// must be attributable. The Cmd calls nothing but the injected fetcher and
// returns one modelsListMsg, so no network code can reach a Model.
func (m *Model) startEndpointModelList(endpoint modelPickerEndpoint) tea.Cmd {
	fetch := m.ListEndpointModels
	if fetch == nil || endpoint.setting.URL == "" {
		return nil
	}
	if m.modelListCancel != nil {
		m.modelListCancel()
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.modelListEpoch++
	epoch := m.modelListEpoch
	m.modelListCancel = cancel
	m.ModelPickerLoading = true
	m.ModelPickerStatus = ""
	return func() tea.Msg {
		defer cancel()
		// The fetcher belongs to cmd/late and is the only part of this that can
		// see the network; its own recover keeps a panic there from taking the
		// program down, converting it into the same kind of failure a refused
		// endpoint produces.
		ids, err := func() (ids []string, err error) {
			defer func() {
				if r := recover(); r != nil {
					ids, err = nil, fmt.Errorf("endpoint model lookup panicked: %v", r)
				}
			}()
			return fetch(ctx, endpoint.setting)
		}()
		return modelsListMsg{ids: ids, endpointURL: endpoint.setting.URL, err: err, epoch: epoch}
	}
}

// cancelEndpointModelList drops an in-flight lookup without waiting for it. The
// epoch moves FIRST so the result is discarded where it lands, and the cancel
// tells the fetcher to stop spending the request — esc is a refusal, not a
// background refresh.
func (m *Model) cancelEndpointModelList() {
	if m.modelListCancel != nil {
		m.modelListCancel()
		m.modelListCancel = nil
	}
	m.modelListEpoch++
	m.ModelPickerLoading = false
}

// finishEndpointModelList lands one lookup's outcome. Nothing here writes a
// config file: discovery only decides what the list offers, and the user's Enter
// is what consents to a write.
func (m *Model) finishEndpointModelList(msg modelsListMsg) (Model, tea.Cmd) {
	if msg.epoch != m.modelListEpoch {
		// A superseded or abandoned attempt: the picker it was asked for is gone,
		// so its ids are not truth any more. Dropping it silently is the point —
		// the newer attempt owns the screen and will report for itself.
		return *m, nil
	}
	m.modelListCancel = nil
	m.ModelPickerLoading = false

	if msg.err != nil {
		// The configured list is kept EXACTLY as it was: an unreachable endpoint
		// must not cost the user access to what config.json already declares, so
		// the failure is a sentence rather than a change of state. The picker
		// stays open and Enter still saves the configured choices.
		m.ModelPickerStatus = fmt.Sprintf("endpoint model list unavailable: %v", msg.err)
		if m.Mode == ViewModelPicker {
			m.updateViewport()
		}
		return *m, nil
	}

	if m.modelListCache == nil {
		m.modelListCache = make(map[string][]string)
	}
	ids := append([]string(nil), msg.ids...)
	m.modelListCache[msg.endpointURL] = ids
	m.applyDiscoveredModels(ids)
	m.ModelPickerStatus = ""
	if m.Mode == ViewModelPicker {
		m.updateViewport()
	}
	return *m, nil
}

// modelPickerBaseCandidates is the configured half of the picker's list: the
// "default" routing first (it is a routing choice, not a model, and picking it
// DELETES the agent_models entry), then one entry per models[] element in config
// order. The second return is the set of names a discovered id must not
// duplicate — every entry's Model as well as its Reference(), because
// GetModelForAgent resolves an agent_models value through BOTH passes
// (config.go:1233-1243): letting an advertised id that equals an existing
// entry's bare model name through would create a second entry answering the same
// reference, which is the ambiguity UpsertModel exists to prevent.
func (m *Model) modelPickerBaseCandidates() ([]string, []string) {
	refs := []string{"default"}
	var reserved []string
	if m.AppConfig != nil {
		for _, entry := range m.AppConfig.Models {
			refs = append(refs, entry.Reference())
			if entry.Model != "" {
				reserved = append(reserved, entry.Model)
			}
		}
	}
	return refs, reserved
}

// mergeModelPickerCandidates builds the picker's candidate list: `default`, then
// the configured references in config order, then the endpoint's ids.
//
// Order is not cosmetic. The configured prefix keeps the two rows a user has
// always seen where their muscle memory expects them, and the discovered tail is
// sorted case-insensitively because a provider's list order is meaningless
// across providers (llama.cpp reports load order, OpenRouter something else) and
// `created` is not carried here.
//
// reserved names the additional ids a discovered entry must NOT duplicate even
// though they are not selectable references themselves — a configured entry's
// bare Model when it differs from its Reference(). It is variadic rather than a
// third mandatory argument so the two-argument reading of this helper stays
// legal: dedupe against the entries you can pick is the base rule, dedupe
// against their aliases is what the picker needs.
//
// Nothing is truncated. ←/→ walk the WHOLE list, and clipping it here would make
// a model unreachable rather than merely off-screen; how much of the list the row
// shows is the view's window (ModelPickerWindow).
func mergeModelPickerCandidates(base, discovered []string, reserved ...string) []string {
	merged := make([]string, 0, len(base)+len(discovered))
	seen := make(map[string]bool, len(base)+len(discovered)+len(reserved))
	for _, ref := range base {
		if ref == "" || seen[ref] {
			continue
		}
		seen[ref] = true
		merged = append(merged, ref)
	}
	for _, ref := range reserved {
		seen[ref] = true
	}

	tail := make([]string, 0, len(discovered))
	for _, id := range discovered {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		tail = append(tail, id)
	}
	sort.SliceStable(tail, func(i, j int) bool {
		return strings.ToLower(tail[i]) < strings.ToLower(tail[j])
	})
	return append(merged, tail...)
}

// applyDiscoveredModels rebuilds the candidate list from config plus the
// endpoint's ids and RE-ANCHORS every agent's selection on its reference string.
//
// This is the function that makes an async list change safe. Selections are
// indexes, and a list that grew between two key presses has different indexes —
// so the index each agent holds is first translated back to the reference it was
// taken against, then translated forward again against the NEW list, falling
// back to 0 ("default") when that reference is gone. An index carried over would
// not merely look wrong: Enter saves whatever the index says, so the user would
// write a model they never selected.
func (m *Model) applyDiscoveredModels(ids []string) {
	if m.ModelPickerAgentSelections == nil {
		m.ModelPickerAgentSelections = make(map[string]int)
	}
	refs := make(map[string]string, len(m.ModelPickerAgentSelections))
	for agent, idx := range m.ModelPickerAgentSelections {
		if idx >= 0 && idx < len(m.ModelPickerModels) {
			refs[agent] = m.ModelPickerModels[idx]
		}
	}

	base, reserved := m.modelPickerBaseCandidates()
	merged := mergeModelPickerCandidates(base, ids, reserved...)
	// ModelPickerDiscovered holds the ids that ACTUALLY joined the list, not the
	// endpoint's raw response: what a user needs to distinguish afterwards is
	// "candidates config already declared" from "candidates only the endpoint
	// named", and an id dropped as a duplicate of a configured entry belongs to
	// the first group.
	inBase := make(map[string]bool, len(base))
	for _, ref := range base {
		inBase[ref] = true
	}
	tail := make([]string, 0, len(merged))
	for _, ref := range merged {
		if !inBase[ref] {
			tail = append(tail, ref)
		}
	}
	m.ModelPickerDiscovered = tail
	m.ModelPickerModels = merged

	anchor := func(agent string) {
		m.ModelPickerAgentSelections[agent] = modelPickerRefIndex(m.ModelPickerModels, refs[agent])
	}
	for agent := range m.ModelPickerAgentSelections {
		anchor(agent)
	}
	for _, agent := range m.ModelPickerAgents {
		anchor(agent)
	}

	if m.ModelPickerWindow >= len(m.ModelPickerModels) {
		m.ModelPickerWindow = 0
	}
}

// followModelPickerWindow scrolls the focused row's window so a selection ←/→
// just moved stays on screen. The row renders through the same helper
// (modelPickerScrollToSelected, view.go), so keeping the field in step is what
// makes the next `[`/`]` page from where the user is actually looking rather than
// from a stale offset.
func (m *Model) followModelPickerWindow(selected int) {
	m.ModelPickerWindow = modelPickerScrollToSelected(len(m.ModelPickerModels), m.ModelPickerWindow,
		selected, modelPickerWindowSize(m.Width))
}

// modelPickerRefIndex is the forward half of applyDiscoveredModels' re-anchor:
// where does this reference live now? Anything not found — including the empty
// reference of an agent with no routing — is 0, which is "default".
func modelPickerRefIndex(models []string, ref string) int {
	if ref == "" {
		return 0
	}
	for idx, candidate := range models {
		if candidate == ref {
			return idx
		}
	}
	return 0
}

// stagedModelPickerCommit is a /model commit that has been worked out in full
// but NOT written. It exists because D7 puts a `y` between those two moments:
// the confirm has to describe the exact write it is asking about, and answering
// `y` must not re-decide anything. staged is a copy — never m.AppConfig — so a
// declined or failed commit leaves the live config provably untouched.
type stagedModelPickerCommit struct {
	staged *config.Config

	// created lists the references of models[] entries this commit ADDS, i.e.
	// the selections that came from the endpoint rather than from config. Empty
	// for the pre-existing case of re-routing configured models only.
	created []string

	// keySource names where the endpoint credential came from, "" when there is
	// none. It decides the D7 sentence in the success toast.
	keySource string

	// projectSecretPath is non-empty when this commit would write a NON-EMPTY
	// model key into the PROJECT layer (<workspace>/.late/podman-config.json),
	// i.e. inside a working tree: the commit must be confirmed key-by-key first.
	projectSecretPath string
}

// stagedModelKeyCount counts the models[] entries that carry a credential, which
// is the number the project-layer warning states. It mirrors the CLI's
// configCredentialCount (config_sync.go:667-699): a key is counted per entry
// that actually has one, because that is what a `git add` would commit.
func (c *stagedModelPickerCommit) stagedModelKeyCount() int {
	if c == nil || c.staged == nil {
		return 0
	}
	count := 0
	for _, entry := range c.staged.Models {
		if entry.Key != "" {
			count++
		}
	}
	return count
}

// stageModelPickerCommit turns the picker's selections into the Config the save
// would write — and into a refusal string when they cannot be turned into one.
//
// The rule it implements is the one GetModelForAgent imposes (config.go:1223-1245):
// an agent_models value is only meaningful if some models[] entry answers it, by
// ID or by Model. So a selection that came from the endpoint's list rather than
// from config cannot just be written into agent_models — that would resolve to
// ok == false and silently fall back to the global endpoint, routing the agent to
// a model it never asked for. Such a selection therefore creates its entry, in
// the SAME staged copy, through config.UpsertModel: one collision policy
// (D5), one write, and a reference that resolves the moment it is saved.
//
// The staged copy is `*m.AppConfig` with AgentModels deep-copied, as before, and
// UpsertModel supplies the other half: it returns a fresh Clone (never an alias
// of cfg.Models), which is exactly what removes the hazard that the shallow copy
// left — an append onto the shared slice would have written a new entry into the
// live config even when the save is then refused.
func (m *Model) stageModelPickerCommit() (*stagedModelPickerCommit, string) {
	if m.AppConfig == nil {
		return nil, ""
	}
	endpoint := m.resolveModelPickerEndpoint()

	staged := *m.AppConfig
	staged.AgentModels = make(map[string]string, len(m.AppConfig.AgentModels))
	for agent, modelRef := range m.AppConfig.AgentModels {
		staged.AgentModels[agent] = modelRef
	}

	commit := &stagedModelPickerCommit{}
	for _, agent := range m.ModelPickerAgents {
		selIdx := m.ModelPickerAgentSelections[agent]
		if selIdx < 0 || selIdx >= len(m.ModelPickerModels) {
			// A selection this list no longer has. Leave the agent's existing
			// routing alone rather than guessing: applyDiscoveredModels anchors
			// every index, so this is the shape of a race that was already lost,
			// and "not changed" is the only honest outcome.
			continue
		}
		modelRef := m.ModelPickerModels[selIdx]
		if modelRef == "default" {
			delete(staged.AgentModels, agent)
			continue
		}
		if _, configured := config.ModelForRef(&staged, modelRef); configured {
			staged.AgentModels[agent] = modelRef
			continue
		}

		// Not an entry: this reference came from the endpoint.
		if endpoint.setting.URL == "" {
			return nil, fmt.Sprintf("%q is an endpoint model but no endpoint URL is configured — choose a configured model or \"default\"", modelRef)
		}
		var entry config.ModelSetting
		next, entry := config.UpsertModel(&staged, config.ModelSetting{
			URL:   endpoint.setting.URL,
			Key:   endpoint.setting.Key,
			Model: modelRef,
		})
		// Replace the staged value with the COPY UpsertModel returned: it owns a
		// fresh Models slice, so nothing from here on can reach m.AppConfig's.
		staged = *next
		// The RETURNED reference, not the name the endpoint advertised: on a
		// collision with a different provider's entry UpsertModel allocates
		// `name-2`, and writing the bare name would point both entries at once.
		staged.AgentModels[agent] = entry.Reference()
		commit.created = append(commit.created, entry.Reference())
	}
	commit.staged = &staged
	commit.keySource = endpoint.keySource

	// D7: a non-empty key landing in the layer that lives inside a working tree
	// is confirmed by hand. The TUI states the credential count the way the CLI
	// does and says plainly that it did NOT ask git — running `git check-ignore`
	// here would put a subprocess on the Update goroutine, which is the exact
	// mistake this screen has already made once with the network.
	if len(commit.created) > 0 && endpoint.setting.Key != "" {
		if target, err := config.ResolveSaveTarget(m.ConfigEnvironment); err == nil &&
			target.Layer == configenv.LayerProject {
			commit.projectSecretPath = target.Path
		}
	}
	return commit, ""
}

// commitModelPickerSelection performs the ONE save and publishes only what it
// wrote.
//
// The order is the contract the existing picker already kept and this widens:
// stage everything → persistSettings once → commit Models AND AgentModels to the
// live config. A refusal at persistSettings returns with neither committed, so
// the live config is byte-for-byte what it was; the staged copy that held the new
// entry is garbage along with the failed attempt. That is why a test can prove
// `m.AppConfig` unchanged after a failed save rather than merely "the file looks
// right".
func (m *Model) commitModelPickerSelection(commit *stagedModelPickerCommit, focusedState *AppState) (Model, tea.Cmd) {
	var applyModelCmd tea.Cmd

	// scopeMsg carries the user-facing scope sentence returned by
	// persistSettings so the success toast can state whether the
	// save landed in project or user config. Declared outside the
	// AppConfig block so it survives to the toast assignment.
	var scopeMsg string

	if m.AppConfig != nil {
		if commit != nil && commit.staged != nil {
			if saved, err := m.persistSettings(commit.staged); err != nil {
				m.Err = fmt.Errorf("failed to save config: %w", err)
				return *m, nil
			} else {
				scopeMsg = saved
			}
			if len(commit.created) > 0 {
				// The entries the picker created are part of what was saved, and
				// GetModelForAgent below cannot resolve a routing without them.
				m.AppConfig.Models = commit.staged.Models
			}
			m.AppConfig.AgentModels = commit.staged.AgentModels
		}

		// Update ModelName and SubagentInfo dynamically
		if setting, ok := m.AppConfig.GetModelForAgent("orchestrator"); ok {
			m.ModelName = setting.Model
			if m.ApplyOrchestratorModel != nil {
				applyModelCmd = m.ApplyOrchestratorModel(setting)
			}
		} else {
			resolvedOpenAIConfig := config.ResolveOpenAISettings(m.AppConfig)
			m.ModelName = resolvedOpenAIConfig.Model
			if m.ApplyOrchestratorModel != nil {
				applyModelCmd = m.ApplyOrchestratorModel(config.ModelSetting{
					URL:   resolvedOpenAIConfig.BaseURL,
					Key:   resolvedOpenAIConfig.APIKey,
					Model: resolvedOpenAIConfig.Model,
				})
			}
		}

		// The subagent routing line comes from the entries the orchestrator
		// handed the TUI (SetSubagents), not from the compiled-in asset list:
		// a project-level .late/subagents/*.md must show up here too.
		// FormatSubagentInfo already renders the "%s:%s" routing with the
		// "(+N more)" cap this view needs.
		m.SubagentInfo = m.FormatSubagentInfo()
	}

	m.ToastMessage = "agent models updated"
	if commit != nil && len(commit.created) > 0 {
		// Naming what was created is the difference between "the picker worked" and
		// a config.json the user understands afterwards: the entry is new, and it
		// is now a real part of their file.
		m.ToastMessage = fmt.Sprintf("agent models updated — added %s to models[]", strings.Join(commit.created, ", "))
	}
	if scopeMsg != "" {
		m.ToastMessage += ". " + scopeMsg
	}
	if commit != nil && len(commit.created) > 0 && strings.HasPrefix(commit.keySource, "$") {
		// D7's stated secret transition: the key was only ever in the environment,
		// and this write is what put it on disk.
		m.ToastMessage += fmt.Sprintf(". the endpoint key came from %s, so this write stores it in config", commit.keySource)
	}
	m.ToastWarning = false
	m.ToastExpireTime = time.Now().UnixMilli() + 3000
	clearCmd := tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
		return clearToastMsg{}
	})

	m.Mode = ViewChat
	focusedState.RenderedHistory = nil
	m.updateLayout()
	m.updateViewport()
	return *m, tea.Batch(clearCmd, applyModelCmd)
}

// startCompaction returns the tea.Cmd that runs one full-history compaction
// pass off the TUI update loop (network scoring can take seconds) and
// delivers the outcome as a compactionResultMsg. The caller must have armed the
// run with beginCompactionRun(ownerID) beforehand — which sets the shared
// in-flight guard AND records the tab that shows "jev compacting…" — and must
// clear it with endCompactionRun() in the result handler; setting
// Model.CompactionRunning directly is no longer correct, because it would leave
// the run with no owner and the badge with no tab to paint. A nil Compactor
// (compaction unavailable) yields a nil command.
//
// startCompactionWithContext stamps the run's epoch (compactionEpoch /
// activeCompactionEpoch), which is what lets the compactionResultMsg handler
// ignore a result belonging to an already cancelled or superseded run — the
// conversation that run walked is not the one on screen any more, so its report
// must not be applied, counted, or announced.
func (m *Model) startCompaction() tea.Cmd {
	return m.startCompactionWithContext(context.Background())
}

func (m *Model) startCompactionWithContext(ctx context.Context) tea.Cmd {
	runner := m.Compactor
	if runner == nil {
		return nil
	}
	if m.compactionCancel != nil {
		m.compactionCancel()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithCancel(ctx)
	m.compactionEpoch++
	epoch := m.compactionEpoch
	m.compactionCancel = cancel
	m.activeCompactionEpoch = epoch
	return func() tea.Msg {
		defer cancel()
		report, err := runner(runCtx)
		return compactionResultMsg{report: report, err: err, epoch: epoch}
	}
}

// autocompactRearmPoints is how far below the trigger percentage usage must
// fall before the JEV auto-compaction trigger re-arms: after one crossing
// fires, the agent stays disarmed until its usage drops under
// (percent-9)% — typically because a compaction just shrank the history —
// or /new starts a fresh conversation.
const autocompactRearmPoints = 9

// maybeJevAutoCompact returns the tea.Cmd that runs one full-history
// compaction pass when the ROOT agent's usage has crossed the configured
// percentage (config jev-autocompact + jev-autocompact-percent, default 99)
// of the context window — the same m.Root.MaxTokens() source the info bar's
// context bar uses. The trigger always watches the root session, whichever
// agent is focused: the compaction pass rewrites the root session's history
// (the Compactor runs session.CompactContext on it), so a focused
// subagent's usage crossing must not fire it. The percent keys off the
// watched root agent's model: that is whose context window fills, so a
// per-model jev-autocompact-percent override inside the root's models[]
// entry (resolved by Config.AutocompactPercentForAgent through
// agent_models) wins over the global threshold. The run is guarded by
// Model.CompactionRunning and fires once per crossing: the root agent is
// disarmed until usage falls below the re-arm level or a new session
// starts. Without a known context size (MaxTokens() <= 0) there is no
// threshold to cross, so the trigger skips silently. s must be the root
// agent's state (the trigger's usage source, disarm flag, and status text
// all live there).
func (m *Model) maybeJevAutoCompact(s *AppState) tea.Cmd {
	if !m.JevAutocompact || m.Compactor == nil || m.CompactionRunning {
		return nil
	}
	maxTokens := m.Root.MaxTokens()
	if maxTokens <= 0 {
		// Unknown context size (client.ContextSize -1, or unlimited): the
		// threshold is undefined — skip silently.
		return nil
	}
	// The global percent (validated at startup by ResolveAutocompact) is the
	// fallback; the root agent's model entry can override it. A nil
	// AppConfig has no model registry, so only the global applies there.
	percent := m.JevAutocompactPercent
	if m.AppConfig != nil {
		percent = m.AppConfig.AutocompactPercentForAgent(agentTypeForID(m.Root.ID()), m.JevAutocompactPercent)
	}
	if percent <= 0 || percent > 100 {
		percent = config.DefaultJevAutocompactPercent
	}
	if s.AutocompactDisarmed {
		// Re-arm once usage falls below (percent-9)% again. A percent
		// below the re-arm margin resolves to a negative level, which
		// usage (always >= 0) can never cross: the trigger stays disarmed.
		if s.CumulativeTokenCount < maxTokens*(percent-autocompactRearmPoints)/100 {
			s.AutocompactDisarmed = false
		}
		return nil
	}
	if s.CumulativeTokenCount < maxTokens*percent/100 {
		return nil
	}
	m.beginCompactionRun(m.Root.ID())
	s.AutocompactDisarmed = true
	s.StatusText = "compacting context..."
	usagePercent := s.CumulativeTokenCount * 100 / maxTokens
	return m.startCompactionWithContext(session.WithAutoCompactionMeta(context.Background(), usagePercent))
}

// payloadRecoveryStatus is the status shown while the one-shot 413 recovery
// compaction runs.
const payloadRecoveryStatus = "request too large — compacting context (recovery)…"

// payloadTooLargeToastCmd builds the warning-toast command for a 413
// failure: the recovery guidance travels on the error text (rendered by the
// error box), but the status bar truncates, so the toast repeats it where it
// stays readable. The ToastMsg handler owns the expiry tick.
func payloadTooLargeToastCmd() tea.Cmd {
	return func() tea.Msg {
		return ToastMsg{
			Text:     client.PayloadTooLargeGuidance,
			Warning:  true,
			Duration: 8 * time.Second,
		}
	}
}

// maybePayloadRecoveryCompaction returns the tea.Cmd that runs ONE
// full-history compaction pass after the root agent's request failed with
// the payload-too-large (413) sentinel: the provider rejected the request
// body outright, so the context must shrink before the same request can
// succeed. It reuses the shared CompactionRunning in-flight guard and fires
// at most once per conversation — PayloadRecoveryUsed (reset by /new) keeps
// a provider that still rejects after a compaction from spinning a
// compact→retry→413 loop. The trigger is inert unless compaction can
// actually shrink history (CompactionApplies: mode "enabled") or is already
// running. s must be the failing (root) agent's state.
func (m *Model) maybePayloadRecoveryCompaction(s *AppState) tea.Cmd {
	if m.Compactor == nil || !m.CompactionApplies || m.CompactionRunning {
		return nil
	}
	if s.PayloadRecoveryUsed {
		return nil
	}
	s.PayloadRecoveryUsed = true
	m.beginCompactionRun(m.Root.ID())
	s.StatusText = payloadRecoveryStatus
	return m.startCompaction()
}

// compactionEditNotWired is the /compaction editor's "this session cannot
// change anything" answer, used both as the refusal outcome shown the moment the
// screen opens with no CommitCompaction installed and as the toast for an `a`/`y`
// press in a run that cannot commit. ONE string for one fact, so the screen the
// user opened and the key they pressed cannot describe the situation differently
// — and it is a refusal shown in the surface, never a panic on a nil callback.
const compactionEditNotWired = "Compaction settings cannot be changed in this session"

// updateCompactionEditor owns the /compaction editor's whole key set and returns
// for EVERY key. That is deliberate and it is the difference between a settings
// screen and a hazard:
//
//   - `y` and `a` mean "save+apply" and "apply only" HERE, and in chat mode they
//     answer a pending tool approval — a key that escaped could approve a tool
//     call while the user was pointing at a percentage row (approval.go routes
//     them before anything else sees them);
//   - `enter` means "type a value" (or step), and escaping it would submit the
//     prompt, sending whatever the value entry had seeded into it to the agent;
//   - `d` deletes an override entry, and the viewport binds d/u/space/g/G to
//     scrolling, so the event must not reach either of those.
//
// While CEditBusy a commit is already running on its command goroutine, so `a`
// and `y` refuse with a warning toast instead of starting a second one (and the
// footer says so); every other key still works, because navigating while a save
// finishes is not a second save.
//
// The two keys it does NOT answer are ctrl+d and ctrl+c: both exit keys are
// owned by the global handler in updateInternal, which arms-then-quits (see
// ctrl_d_test.go and ctrl_c_test.go) and runs before this. The handler is above
// every other key path precisely so an exit key means the same thing on every
// screen, so this view answers neither — and it must not restate them, since a
// local quit case here would bypass the global handler's cancel-compaction step
// the moment anyone reordered the two.
//
// While CEditTyping, only esc and enter are the editor's: the shared m.Input
// textarea IS the value entry (this app has no second textinput — the precedent
// is the tool-approval prompt's typed deny), and forwardToInput is left on for
// exactly that case, so every other keystroke must fall through untouched.
// Forwarding is gated on the typing state as it was BEFORE this handler ran
// (see wasTyping in updateInternal), so neither the key that opens an entry nor
// the esc/enter that closes one can be replayed into the textarea it just
// cleared or seeded.
//
// The two-level cursor follows the model picker's vocabulary: up/down move the
// row cursor (inside a sub-list, they move within it), right/enter descend into
// a row's own list, and left backs out. Nothing about a direction key changes
// which list the cursor points at.
func (m Model) updateCompactionEditor(msg tea.Msg, focusedState *AppState) (Model, tea.Cmd) {
	rows := compactionEditRows(&m.CompactionDraft)
	if len(rows) == 0 {
		// No rows means no draft to edit, which is not a state the row table
		// produces (it is built from a value). Closing is the honest answer
		// rather than dereferencing rows[0].
		return m.closeCompactionEditor(focusedState)
	}
	key, ok := msg.(tea.KeyMsg)
	if !ok {
		return m, nil
	}

	if m.CEditTyping {
		switch key.String() {
		case "esc":
			// Cancel the entry, stay on the screen: the draft was never touched,
			// so there is nothing to undo and closing would discard the edits the
			// user made BEFORE this entry.
			m.CEditTyping = false
			m.CEditTypeHint = ""
			m.CEditErr = ""
			m.Input.Reset()
			m.Input.SetValue("")
			m.updateViewport()
			return m, nil
		case "enter":
			return m.commitTypedCompactionValue()
		default:
			return m, nil
		}
	}

	m.CEditCursor = min(max(0, m.CEditCursor), len(rows)-1)
	row := rows[m.CEditCursor]
	sub := compactionEditSubSelected(&m.CompactionDraft, row, m.CEditRowCursor)
	if m.CEditRowCursor != compactionEditRowList && sub == "" {
		// The sub-cursor names an entry that is gone (a delete, or a row whose
		// list emptied). Falling back to the row list is the only answer that
		// cannot act on the WRONG entry: an out-of-range cursor that kept its
		// meaning would step whatever happened to sit at that index next.
		m.CEditRowCursor = compactionEditRowList
	}
	descended := m.CEditRowCursor != compactionEditRowList

	switch key.String() {
	case "esc", "q":
		return m.closeCompactionEditor(focusedState)

	case "up", "k":
		m.moveCompactionCursor(-1)
		m.updateViewport()
		return m, nil

	case "down", "j":
		m.moveCompactionCursor(1)
		m.updateViewport()
		return m, nil

	case "left", "h":
		// Inside a sub-list, left is the ONLY way back out — up/down stay inside
		// it once `right`/`enter` have descended, so without this the cursor could
		// be trapped in the override list with no route to the rows below it.
		// Outside a sub-list it is the row's decrement.
		if descended {
			m.CEditRowCursor = compactionEditRowList
			m.updateViewport()
			return m, nil
		}
		compactionEditStep(&m.CompactionDraft, row, "", -1)
		m.updateViewport()
		return m, nil

	case "right", "l":
		// Entering a sub-list is `right`'s (or `enter`'s) explicit job, mirroring
		// the model picker, where up/down walk the agents and left/right walk the
		// selected agent's models. `right` already steps a row, so a row with a
		// list of its own steps once the cursor is INSIDE it — the entry the user
		// is pointing at, which is the whole point of descending.
		if m.descendCompactionSubList(row) {
			m.updateViewport()
			return m, nil
		}
		compactionEditStep(&m.CompactionDraft, row, sub, 1)
		m.updateViewport()
		return m, nil

	case " ", "space":
		// bubbletea reports the spacebar as "space"; " " is kept because a test
		// (or a binding) may deliver the bare rune, and a switch that matched
		// only one of the two would make the switch inert on half the terminals.
		switch row.kind {
		case editBool, editTri:
			// A switch has one interesting gesture; space is it, and it means the
			// same thing whether or not the row also steps with left/right.
			compactionEditStep(&m.CompactionDraft, row, "", 1)
		case editRoles:
			// Space is the role list's real toggle. left/right are direction-aware
			// (right protects, left releases) and left doubles as the back-out
			// key, so space is how "flip THIS named role, whatever the cursor's
			// direction" is asked for.
			if descended {
				toggleCompactionRole(&m.CompactionDraft, sub)
			}
		}
		m.updateViewport()
		return m, nil

	case "enter":
		// The second explicit descend key (with `right`), kept because a list row
		// invites enter the way a directory does. A list row that currently has
		// NO entries — an empty override map — does not descend into nothing:
		// enter falls through to the value entry below, which is how the first
		// "key=value" pair is typed when there is no entry to point at yet.
		if m.descendCompactionSubList(row) {
			m.updateViewport()
			return m, nil
		}
		if compactionRowTypable(row) {
			m.startCompactionTyping(row, sub)
			return m, nil
		}
		// Not a free-form row: enter is a press of right. A closed vocabulary has
		// no value to type that a step cannot produce, and making enter do
		// nothing would leave the row looking inert.
		if row.steppable() {
			compactionEditStep(&m.CompactionDraft, row, sub, 1)
		}
		m.updateViewport()
		return m, nil

	case "n":
		// Add an override entry. Only the map row can gain an entry, so on any
		// other row this is swallowed rather than opening an entry that could
		// write nothing.
		if row.kind == editOverrides {
			m.startCompactionTyping(row, "")
			return m, nil
		}
		return m, nil

	case "d":
		if row.kind == editOverrides && descended && sub != "" {
			deleteCompactionOverride(&m.CompactionDraft, sub)
			// Re-clamp onto what is left: the deleted entry's index now names its
			// successor, and an empty list has to fall back to the row rather than
			// sit on nothing.
			keys := compactionOverrideKeys(&m.CompactionDraft)
			if m.CEditRowCursor >= len(keys) {
				m.CEditRowCursor = len(keys) - 1
			}
			if m.CEditRowCursor < 0 {
				m.CEditRowCursor = compactionEditRowList
			}
			m.updateViewport()
		}
		return m, nil

	case "a", "y":
		// Either refused on the spot (a commit already in flight, an agent
		// mid-flight, a history compaction running, no adapter wired) or handed
		// to a COMMAND goroutine with the screen marked busy — the commit
		// reaching the pipeline would otherwise p.Send back into this very
		// goroutine and deadlock the program. See applyCommit.
		return m.applyCommit(key.String() == "y")
	}

	// Every other key is swallowed. Nothing in this mode types into the prompt,
	// interrupts an agent, or scrolls the viewport.
	return m, nil
}

// moveCompactionCursor moves the editor's cursor by dir, honouring the two-level
// cursor with the model picker's vocabulary: up/down ALWAYS move the row cursor,
// and inside a row's own sub-list they move WITHIN it. Descending is never a
// side effect of a direction key — it is `right`/`enter`, via
// descendCompactionSubList — and backing out is `left`.
//
// That split is what makes the table walkable. When `down` descended whenever the
// row owned a list, it was sticky: the cursor entered the list and every further
// down-press walked (and clamped inside) it, so no number of presses could ever
// reach a row below the first list row — retrieval, jev-autocompact,
// jev-autocompact-percent, "write to" and both read-only rows became keyboard-
// unreachable. A direction key must never change WHICH list the user is pointing
// at; only an action key may.
//
// Clamping (not wrapping) matches the model picker: at the top of a 16-row table
// the user can see the whole table, and a cursor that wrapped would teleport
// without a visible reason.
func (m *Model) moveCompactionCursor(dir int) {
	rows := compactionEditRows(&m.CompactionDraft)
	if len(rows) == 0 {
		return
	}
	m.CEditCursor = min(max(0, m.CEditCursor), len(rows)-1)

	if m.CEditRowCursor != compactionEditRowList {
		list := compactionEditSubList(&m.CompactionDraft, rows[m.CEditCursor])
		if len(list) > 0 {
			// Inside a sub-list: up/down walk its entries and clamp at both ends.
			// Leaving it is `left`'s job, so an over-press cannot silently change
			// what the next left/right/enter acts on.
			m.CEditRowCursor = min(max(0, m.CEditRowCursor+dir), len(list)-1)
			return
		}
		// The list emptied under the cursor (a delete): fall back to the row
		// rather than steer an entry that is gone, and let this press move rows.
		m.CEditRowCursor = compactionEditRowList
	}

	m.CEditCursor = min(max(0, m.CEditCursor+dir), len(rows)-1)
}

// descendCompactionSubList enters the cursor's own row list, which is now an
// explicit gesture rather than a side effect of `down` (see
// moveCompactionCursor). It reports whether it did descend, so the caller can
// fall through to the key's ordinary meaning when there is nothing to enter:
// already inside the list, or a row whose list is currently empty (an override
// map with no entries has no entry to point at, and `enter` there is how the
// first one is typed).
func (m *Model) descendCompactionSubList(row compactionEditRow) bool {
	if m.CEditRowCursor != compactionEditRowList {
		return false // already inside — right/enter act on the entry under the cursor
	}
	if len(compactionEditSubList(&m.CompactionDraft, row)) == 0 {
		return false
	}
	// Landing on the FIRST entry (rather than on both ends, as up/down used to
	// pick) is the answer for both keys and cannot put the cursor somewhere the
	// user did not aim at.
	m.CEditRowCursor = 0
	return true
}

// startCompactionTyping opens the value entry for one row. It seeds the shared
// textarea instead of leaving it blank wherever the answer is already known:
// inside the override list the key is selected on screen, so the entry opens as
// "tool:bash=" and the user types only the score. An entry that made the user
// retype a key they can see would just be friction, and an entry seeded with a
// VALUE (rather than `key=`) would let enter accept an edit the user never made.
//
// The buffer is ALWAYS emptied first, unconditionally: the textarea is the one
// shared m.Input the prompt uses, so anything the prompt held — or anything the
// key that opened this entry left behind — would otherwise be part of the value
// enter commits. The seed is added ON TOP of the empty field, never appended to
// whatever was in it.
func (m *Model) startCompactionTyping(row compactionEditRow, sub string) {
	m.CEditTyping = true
	m.CEditErr = ""
	m.CEditTypeHint = compactionTypeHint(&m.CompactionDraft, row, sub)
	m.Input.Reset()
	m.Input.SetValue("")
	if row.kind == editOverrides && sub != "" {
		m.Input.SetValue(sub + "=")
	}
	m.Input.CursorEnd()
	m.updateViewport()
}

// commitTypedCompactionValue validates what the entry holds and writes it.
//
// REJECT, do not clamp: CEditErr keeps the entry OPEN with the bad text so the
// user can fix it, because a value the config layer would warn about and replace
// must not be accepted silently here (the table would show a number the next
// start quietly changes). Stepping clamps; typing answers with the parser's own
// range sentence.
func (m Model) commitTypedCompactionValue() (Model, tea.Cmd) {
	rows := compactionEditRows(&m.CompactionDraft)
	if len(rows) == 0 {
		return m, nil
	}
	m.CEditCursor = min(max(0, m.CEditCursor), len(rows)-1)
	row := rows[m.CEditCursor]
	sub := compactionEditSubSelected(&m.CompactionDraft, row, m.CEditRowCursor)

	if err := compactionEditEntryTarget(&m.CompactionDraft, row, sub, m.Input.Value()); err != nil {
		m.CEditErr = err.Error()
		m.updateViewport()
		return m, nil
	}

	// Park the sub-cursor on the entry that was just written, so a new override
	// is visible under the cursor instead of off at the end of the list.
	if row.kind == editOverrides {
		if keys := compactionOverrideKeys(&m.CompactionDraft); len(keys) > 0 {
			m.CEditRowCursor = 0
			if _, _, hadEqual := strings.Cut(strings.TrimSpace(m.Input.Value()), "="); hadEqual {
				// A "key=value" entry can name a key the list did not have; a bare
				// score edited the entry already under the cursor.
				if idx := slices.Index(keys, strings.TrimSpace(strings.SplitN(strings.TrimSpace(m.Input.Value()), "=", 2)[0])); idx >= 0 {
					m.CEditRowCursor = idx
				}
			} else if m.CEditRowCursor != compactionEditRowList {
				m.CEditRowCursor = min(m.CEditRowCursor, len(keys)-1)
			}
		}
	}

	m.CEditTyping = false
	m.CEditTypeHint = ""
	m.CEditErr = ""
	m.Input.Reset()
	m.Input.SetValue("")
	m.updateViewport()
	return m, nil
}

// closeCompactionEditor leaves the editor and throws the draft away. Nothing is
// undone on the way out because nothing was mutated in place — which is also why
// the discard notice can be honest: it only appears when the draft really
// differs from the snapshot the screen opened with (or last committed), so "no
// changes" closes silently instead of implying the user lost something.
func (m Model) closeCompactionEditor(focusedState *AppState) (Model, tea.Cmd) {
	dirty := compactionDraftDirty(m.CompactionDraft, m.CEditApplied)
	m.Mode = ViewChat
	m.CEditTyping = false
	m.CEditTypeHint = ""
	m.CEditErr = ""
	m.Input.Reset()
	m.Input.SetValue("")
	if dirty {
		// Status text, not a toast: the notice is about the screen that just
		// closed and there is nothing for it to expire out of.
		focusedState.StatusText = "compaction editor closed — unapplied changes discarded"
	}
	focusedState.RenderedHistory = nil
	m.updateViewport()
	return m, nil
}

// The two faces of "one commit at a time": the toast that answers the key which
// tried to start a second one, and the footer row that keeps saying it after the
// toast expires. Both are needed because a commit can outlive the 3s toast (a
// config write, a record-store open), and a key that visibly does nothing reads
// as a hang rather than as "the machine is still doing the last thing you asked
// for".
const (
	compactionEditBusyToast  = "A change is still being applied"
	compactionEditBusyStatus = "applying compaction settings…"
)

// applyCommit is `a` (apply this session only) and `y` (save and apply).
//
// IT DOES NOT COMMIT — it returns the tea.Cmd that does. That is load-bearing,
// not style: the adapter (cmd/late's liveCompaction.commit) re-applies the gate
// on the pipeline, and BOTH the pipeline's status sink and the holder's footer
// push deliver into the TUI with p.Send, an unbuffered channel send whose only
// reader is the Update goroutine. Called inline from here it self-deadlocked the
// program permanently (SIGQUIT stack: tea.go <- main.go <- pipeline.go
// publishStatus <- gate.go <- compaction_live_tui.go commit <- applyCommit). The
// model picker already owns the answer to this exact problem —
// ApplyOrchestratorModel returns a tea.Cmd, which is precisely why its
// p.Send-adjacent work is safe — so this is the same shape: the body runs on a
// COMMAND goroutine and the outcome comes back as compactionEditResultMsg.
//
// NOTHING THE CLOSURE TOUCHES IS THE MODEL. The draft is Cloned and the callback
// is copied into locals first: a command goroutine reading m.CompactionDraft (or
// worse, writing Model fields) while the next keystroke mutates the same Model is
// a data race behind the deadlock this shape exists to remove.
//
// THE REFUSALS RUN SYNCHRONOUSLY, before the Cmd exists, because every one of
// them is a fact only the Model can answer at the moment of the keypress: whether
// a commit is already in flight (the guard that stops a second `y` writing the
// same file twice), whether an agent is mid-flight (a mode change rewires the
// advertised tool set, so it waits for idle — the same rule and wording /model
// enforces), whether a history compaction is running (it reads the holder this
// commit would mutate), and whether an adapter is installed at all (a nil func
// reached on a command goroutine is a panic off the main line, not a sentence on
// the screen).
func (m *Model) applyCommit(persist bool) (Model, tea.Cmd) {
	if m.CEditBusy {
		return *m, m.compactionEditorToast(compactionEditBusyToast)
	}
	if m.hasActiveAgent() && m.CompactionDraft.Mode != m.CompactionDraft.AppliedMode {
		return *m, m.compactionEditorToast("Compaction mode changes apply when all agents are idle")
	}
	if m.CompactionRunning {
		return *m, m.compactionEditorToast("A compaction run is in flight — apply after it finishes")
	}
	if m.CommitCompaction == nil {
		return *m, m.compactionEditorToast(compactionEditNotWired)
	}

	commit := m.CommitCompaction
	draft := m.CompactionDraft.Clone()
	draft.BaseConfig = m.AppConfig.Clone()

	// Mark the screen busy BEFORE returning, because the next keystroke is
	// handled as soon as this Update does: `a`/`y` then refuse (above), the
	// editor prints the in-flight line, and the status bar says what the screen
	// is waiting for.
	m.CEditBusy = true
	if m.Focused != nil {
		m.GetAgentState(m.Focused.ID()).StatusText = compactionEditBusyStatus
	}
	m.updateViewport()

	return *m, func() tea.Msg {
		return compactionEditResultMsg{out: commit(draft, persist)}
	}
}

// finishCompactionCommit lands a commit's outcome back onto the Model, which is
// the whole reason the outcome is a message: tea.NewProgram took the Model BY
// VALUE, so cmd/late cannot reach CompactionApplies, JevAutocompact or
// JevAutocompactPercent after startup, and the command goroutine that produced
// them must not touch the Model either. It runs on the Update goroutine, from
// the compactionEditResultMsg case, and it is also where CEditBusy is cleared —
// and where the outcome's deferred live-Config mutation runs, for the same
// one-writer reason (see below).
func (m *Model) finishCompactionCommit(out CompactionEditOutcome) (Model, tea.Cmd) {
	// THE SINGLE-WRITER PROPERTY, preserved deliberately: the shared
	// *config.Config has no lock, and every other writer of it in this TUI runs
	// here — the theme pick, `/infobar` and `/timestamps` each assign a field and
	// hand the WHOLE struct to config.SaveConfig (which marshals every field, the
	// compaction rows included), and the model picker above copies the whole
	// struct. commit() cannot do this mutation itself: it runs on applyCommit's
	// command goroutine, where it would be a second writer racing exactly those
	// whole-struct reads and writes. So commit computes and writes the FILE off
	// Update and hands the in-memory half back, and it lands here, ordered
	// against every other access to the struct.
	//
	// It is called before the refresh below so the Model's copies
	// (CompactionApplies, JevAutocompact*) describe the same document the Config
	// now holds. nil on every refusal, no-change and `a` path, so this cannot
	// record a write that did not happen. The accepted gap: if the program exits
	// before this msg is delivered, the file is written and the in-memory Config
	// is not — the process is going away, and the next start reads the file.
	if out.CommitLive != nil {
		out.CommitLive()
	}
	m.CEditBusy = false
	if m.Focused != nil {
		// Clear ONLY the in-flight notice: a commit that lands after the user
		// esc'd out (or after the agent said something of its own) must not
		// overwrite someone else's status line.
		if s := m.GetAgentState(m.Focused.ID()); s.StatusText == compactionEditBusyStatus {
			s.StatusText = ""
		}
	}
	m.CEditOutcome = &out
	// Applied and Refused are INDEPENDENT by design, so Applied alone gates this
	// refresh and Refused controls only what the outcome block renders
	// (compactionOutcomeLines). The path where the live apply succeeded and only
	// the SAVE was refused carries both: the knob change reached this process,
	// the file write did not. Keying the refresh off Refused would leave that
	// real apply unrecorded, and a stale CompactionApplies is a BEHAVIOUR bug,
	// not a display one — it is the authoritative gate for the 413
	// payload-recovery trigger (maybePayloadRecoveryCompaction), so the TUI
	// would refuse to recover a request it can now shrink, while the rows kept
	// showing "(!live)" on an edit that took effect and esc claimed the changes
	// were discarded. When Applied is false nothing here may move.
	if out.Applied {
		m.CompactionApplies = out.Applies
		m.JevAutocompact = out.Autocompact
		m.JevAutocompactPercent = out.AutocompactPercent
		if out.HandoffPercent > 0 {
			m.CompactionHandoffPercent = out.HandoffPercent
		}
		// The (!live) markers compare the draft against what THIS process is
		// applying, so a successful apply has to move the baseline or the row
		// would keep accusing an edit that just took effect. The outcome names
		// the mode (post any enabled→shadow fallback); the threshold it applied
		// is the draft's own — the holder took it verbatim, which is what
		// "applied" means here.
		m.CompactionDraft.AppliedMode = out.Mode
		m.CompactionDraft.AppliedThreshold = m.CompactionDraft.Threshold
		// The state of record moves with the commit: PENDING CHANGES then lists
		// only what changed AFTER it, and closing no longer claims changes are
		// discarded when they were just applied.
		m.CEditApplied = m.CompactionDraft.Clone()
	}
	m.updateViewport()
	return *m, nil
}

// compactionEditorToast shows a refusal in the status bar with the model
// picker's idiom (message, warning colour, 3s, and the tick that clears it —
// without the tick the toast would sit there for the rest of the session).
func (m *Model) compactionEditorToast(text string) tea.Cmd {
	m.ToastMessage = text
	m.ToastWarning = true
	m.ToastExpireTime = time.Now().UnixMilli() + 3000
	m.updateViewport()
	return tea.Tick(3*time.Second, func(t time.Time) tea.Msg {
		return clearToastMsg{}
	})
}

// submitMessage runs the full "user pressed Enter" pipeline for a message:
// preflight context warning, attachment re-validation, paste expansion,
// plugin message hooks (onMessageSend), input history, and orchestrator
// submission. Returns the model without submitting when the context is
// exhausted or the input was otherwise rejected.
func (m Model) submitMessage(input string) (Model, tea.Cmd) {
	focusedState := m.GetAgentState(m.Focused.ID())

	// Preflight context check
	maxTokens := m.Focused.MaxTokens()
	if focusedState.State == StateIdle && maxTokens > 0 && !focusedState.ContextWarningShown {
		// Use 10% safety margin (90% threshold)
		threshold := 0.9
		if float64(focusedState.CumulativeTokenCount) >= float64(maxTokens)*threshold {
			focusedState.State = StateContextWarning
			focusedState.ContextWarningShown = true
			m.updateViewport()
			return m, nil
		}
	}

	// Re-validate attachments in case the model changed since file selection
	if len(m.AttachedFiles) > 0 && !m.Focused.SupportsVision() {
		var filtered []string
		for _, f := range m.AttachedFiles {
			data, err := os.ReadFile(f)
			if err != nil {
				continue
			}
			mimeType := http.DetectContentType(data)
			if !strings.HasPrefix(mimeType, "image/") {
				filtered = append(filtered, f)
			}
		}
		if len(filtered) != len(m.AttachedFiles) {
			m.AttachedFiles = filtered
			focusedState.StatusText = "Images dropped: model no longer supports vision"
			return m, nil
		}
	}

	// Replace pasted placeholders with original content. Use a
	// single left-to-right pass so a paste whose content contains
	// another paste's placeholder token is never corrupted.
	expandedInput := expandPastes(input, m.Pastes)

	// While a tool approval is pending the agent is blocked on it, so a typed
	// reply cannot be queued for later: it is the user's answer. Deny the call
	// and hand the agent the reason instead of leaving the prompt unanswered.
	if focusedState.State == StateConfirmTool && focusedState.PendingConfirm != nil {
		return m.denyPendingWithReason(focusedState, expandedInput), nil
	}

	if m.MessageHook == nil {
		// No plugin onMessageSend hooks registered — submit synchronously,
		// unchanged from before hooks existed.
		if err := m.Focused.Submit(expandedInput, m.AttachedFiles); err != nil {
			m.Err = err
			return m, nil
		}
		return m.finishSubmit(m.Focused, expandedInput), nil
	}

	// A plugin registered onMessageSend hooks: each one runs an external
	// script, bounded by a 15s timeout apiece (internal/plugin/hooks.go).
	// Run them off the Bubble Tea update loop (Update() must return before
	// the program can process the next message or repaint) so a slow or
	// misbehaving hook can't freeze the Bubble Tea update loop. Snapshot and
	// clear the editor immediately, then lock it. The running indicator is
	// delayed so fast hooks do not flash it. If the eventual Submit fails, the
	// result handler restores this exact draft and its files.
	target := m.Focused
	attachedFiles := append([]string(nil), m.AttachedFiles...)
	hook := m.MessageHook
	m.Input.Reset()
	m.Input.SetValue("")
	m.AttachedFiles = nil
	m.ShowAutocomplete = false
	m.AutocompleteItems = nil
	m.RunningPluginAction = "message hooks"
	m.RunningPluginActionVisibleAfter = time.Now().Add(messageHookIndicatorDelay)
	m.updateViewport()
	return m, func() tea.Msg {
		return messageHookResultMsg{
			target:        target,
			attachedFiles: attachedFiles,
			draft:         input,
			input:         expandedInput,
			submitted:     applyMessageHook(hook, expandedInput),
		}
	}
}

// denyPendingWithReason answers the focused agent's pending tool approval with
// a denial that carries the user's own words, and clears the editor.
func (m Model) denyPendingWithReason(state *AppState, reason string) Model {
	state.PendingConfirm.ResultCh <- denyReasonPrefix + reason
	state.PendingConfirm = nil
	state.State = StateThinking

	if len(m.InputHistory) == 0 || m.InputHistory[len(m.InputHistory)-1] != reason {
		m.InputHistory = append(m.InputHistory, reason)
	}
	m.Pastes = make(map[string]string)
	m.HistoryIndex = -1
	m.HistoryWorking = ""
	m.Input.Reset()
	m.Input.SetValue("")
	m.updateViewport()
	return m
}

// finishSubmit performs the bookkeeping that follows a successful
// target.Submit call: input-history append (deduped), paste/history-nav
// reset, input box clear, and the idle/context-warning -> thinking state
// transition. Shared by submitMessage's synchronous (no onMessageSend
// hooks) and async (messageHookResultMsg) paths so both leave the model
// in the same state. target is passed explicitly (rather than read from
// m.Focused) because the async path must target whichever agent was
// focused when Enter was pressed, even if focus has since changed.
func (m Model) finishSubmit(target common.Orchestrator, expandedInput string) Model {
	focusedState := m.GetAgentState(target.ID())

	// Save to input history (avoid consecutive duplicates)
	if len(m.InputHistory) == 0 || m.InputHistory[len(m.InputHistory)-1] != expandedInput {
		m.InputHistory = append(m.InputHistory, expandedInput)
	}
	m.Pastes = make(map[string]string)
	m.HistoryIndex = -1
	m.HistoryWorking = ""

	m.Input.Reset()
	m.Input.SetValue("")
	m.AttachedFiles = nil // Clear attachments after submit
	m.compactionEpoch++

	// Only update state to thinking if it was idle, else let it stay in its current busy state
	if focusedState.State == StateIdle || focusedState.State == StateContextWarning {
		focusedState.State = StateThinking
		focusedState.ContextWarningShown = false // Reset after successful submission
	}
	// Token count will be calculated in ContentEvent handler
	m.updateViewport()
	return m
}

func (m *Model) updateLayout() {
	if m.Width == 0 || m.Height == 0 {
		return
	}

	availableWidth := m.Width
	if m.ShowTodoPane && m.Width >= 85 {
		availableWidth = m.Width - todoPaneWidth
	} else if m.ShowTodoPane && m.Width < 85 {
		m.ShowTodoPane = false
		m.TodoPaneFocused = false
	}
	m.Input.SetWidth(m.Width - 2)

	oldWidth := m.Viewport.Width()
	m.Viewport.SetWidth(availableWidth)
	if oldWidth != availableWidth {
		for _, s := range m.AgentStates {
			s.RenderedHistory = nil
		}
	}
	// Reserve extra footer rows while the info bar + compaction bar are shown
	// (mirrors the StatusBarHeight reservation above).
	footerExtraH := m.infoBarHeight() + m.compactionBarHeight()

	vHeight := m.Height - (m.Input.Height() + 1) - StatusBarHeight - AppPadding - footerExtraH
	if m.Mode == ViewModelPicker {
		vHeight = m.Height - 3 - StatusBarHeight - AppPadding - footerExtraH
	}

	// Reserve space for autocomplete dropdown
	autoH := m.autocompleteHeight()
	if autoH > 0 {
		vHeight -= autoH
	}

	if vHeight < 1 {
		vHeight = 1
	}
	m.Viewport.SetHeight(vHeight)
	m.TodoScrollOffset = min(m.TodoScrollOffset, m.todoMaxScrollOffset(vHeight))

	// Ensure file picker also respects the layout height to prevent pushing the status bar off-screen
	// We subtract StatusBarHeight. If we have a 2-line picker status bar, we subtract 3.
	// The info and compaction bars never render while the picker is open.
	fpHeight := m.Height - 3 - m.infoBarHeight() - m.compactionBarHeight()
	if fpHeight < 1 {
		fpHeight = 1
	}
	m.FilePicker.SetHeight(fpHeight)

	m.updateViewport()
}

// updateAutocomplete checks if the input looks like a slash command and updates
// the autocomplete dropdown items.
func (m *Model) updateAutocomplete() {
	// The /compaction editor owns its screen absolutely, and the dropdown is the
	// one element that could paint over it: the value entry is the shared m.Input
	// textarea, so text typed into an entry can look exactly like a command the
	// picker would offer ("/c" while typing a score would list /compose, /config,
	// /compaction), and a dropdown between the table and the prompt would both
	// steal a viewport row and make it ambiguous which field the text belongs to.
	// Closing here (rather than only at render) also keeps autocompleteHeight() at
	// 0, so updateLayout never reserves rows for a list that cannot show.
	if m.Mode == ViewCompactionEdit {
		m.closeAutocomplete()
		return
	}

	// An @-mention at the cursor takes precedence: it can appear anywhere in
	// the prompt, while slash commands only exist at its very start.
	if m.updateFileAutocomplete() {
		return
	}

	input := m.Input.Value()

	// Only show autocomplete when input starts with "/" and has no space yet
	if strings.HasPrefix(input, "/") && !strings.Contains(input, " ") {
		if m.autocompleteDismissed == input {
			m.closeAutocomplete()
			return
		}
		m.autocompleteDismissed = ""
		prefix := strings.ToLower(input)
		var matches []CommandDef
		for _, cmd := range AvailableCommands {
			if strings.HasPrefix(strings.ToLower(cmd.Name), prefix) {
				matches = append(matches, cmd)
			}
		}
		// Plugin-provided commands (deduplicated against built-in commands)
		builtinSet := make(map[string]bool, len(AvailableCommands))
		for _, c := range AvailableCommands {
			builtinSet[strings.ToLower(c.Name)] = true
		}
		for _, cmd := range m.PluginCommands {
			if builtinSet[strings.ToLower(cmd)] {
				continue // skip plugin commands that shadow built-in commands
			}
			if strings.HasPrefix(strings.ToLower(cmd), prefix) {
				matches = append(matches, CommandDef{Name: cmd})
			}
		}
		if len(matches) > 0 {
			sort.Slice(matches, func(i, j int) bool {
				return strings.ToLower(matches[i].Name) < strings.ToLower(matches[j].Name)
			})
			if m.AutocompleteKind != autocompleteCommand {
				m.AutocompleteIndex = 0
				m.AutocompleteOffset = 0
			}
			m.ShowAutocomplete = true
			m.AutocompleteKind = autocompleteCommand
			m.AutocompleteItems = matches
			if m.AutocompleteIndex >= len(matches) {
				m.AutocompleteIndex = 0
				m.AutocompleteOffset = 0
			}
			return
		}
	}

	m.autocompleteDismissed = ""
	m.closeAutocomplete()
}

// currentAutocompleteTrigger identifies what the open dropdown is completing,
// so an esc can keep it closed until the user types something different.
func (m Model) currentAutocompleteTrigger() string {
	if query, _, ok := m.fileToken(); ok {
		return "@" + query
	}
	return m.Input.Value()
}

// acceptAutocomplete replaces the current input with the selected command.
func (m Model) acceptAutocomplete() Model {
	if m.AutocompleteKind == autocompleteFile {
		// Reached only when the mention is already complete (Enter on a
		// finished path): close the list and let the message be submitted.
		m.closeAutocomplete()
		return m
	}
	if m.AutocompleteIndex >= 0 && m.AutocompleteIndex < len(m.AutocompleteItems) {
		selected := m.AutocompleteItems[m.AutocompleteIndex].Name
		m.Input.SetValue(selected + " ")
		m.Input.CursorEnd()
	}
	m.ShowAutocomplete = false
	m.AutocompleteItems = nil
	m.AutocompleteIndex = 0
	m.AutocompleteOffset = 0
	return m
}

func (m Model) isAtExactInputStart() bool {
	if m.Input.Line() != 0 {
		return false
	}
	info := m.Input.LineInfo()
	if info.RowOffset != 0 {
		return false
	}
	return m.Input.Column() == 0
}

func (m Model) isAtExactInputEnd() bool {
	if m.Input.Line() != m.Input.LineCount()-1 {
		return false
	}
	info := m.Input.LineInfo()
	if info.RowOffset != info.Height-1 {
		return false
	}
	lines := strings.Split(m.Input.Value(), "\n")
	lastLine := lines[len(lines)-1]
	return m.Input.Column() == utf8.RuneCountInString(lastLine)
}

func (m Model) isAtTopRow() bool {
	if m.Input.Line() != 0 {
		return false
	}
	return m.Input.LineInfo().RowOffset == 0
}

func (m Model) isAtBottomRow() bool {
	if m.Input.Line() != m.Input.LineCount()-1 {
		return false
	}
	info := m.Input.LineInfo()
	return info.RowOffset == info.Height-1
}

// navigateHistory navigates the input history by `dir` steps (+1 forward, -1 backward).
// When first entering history browsing, the current input is saved as the "working"
// buffer so it can be restored when the user navigates past the newest entry.
func (m Model) navigateHistory(dir int) Model {
	currentInput := m.Input.Value()
	historyLen := len(m.InputHistory)

	if historyLen == 0 {
		return m
	}

	if m.HistoryIndex == -1 {
		m.HistoryWorking = currentInput
		if dir < 0 {
			// First press of ↑: go to the newest (last) entry
			m.HistoryIndex = historyLen - 1
			m.Input.SetValue(m.InputHistory[m.HistoryIndex])
			m.Input.CursorEnd()
			return m
		}
		return m
	}

	newIndex := m.HistoryIndex + dir

	if newIndex < 0 {
		// Already at the oldest entry
		return m
	}

	if newIndex >= historyLen {
		// Past the newest entry: restore working buffer
		m.HistoryIndex = -1
		m.Input.SetValue(m.HistoryWorking)
		m.Input.CursorEnd()
		return m
	}

	m.HistoryIndex = newIndex
	m.Input.SetValue(m.InputHistory[newIndex])
	m.Input.CursorEnd()
	return m
}

func (m Model) interruptFocusedAgent() (Model, tea.Cmd) {
	drained := m.Focused.DrainQueuedMessages()
	if len(drained) > 0 {
		restored := strings.Join(drained, "\n")
		curr := m.Input.Value()
		if curr != "" {
			m.Input.SetValue(restored + "\n" + curr)
		} else {
			m.Input.SetValue(restored)
		}
		m.Input.CursorEnd()

		for i := len(drained) - 1; i >= 0; i-- {
			if len(m.InputHistory) > 0 && m.InputHistory[len(m.InputHistory)-1] == drained[i] {
				m.InputHistory = m.InputHistory[:len(m.InputHistory)-1]
			}
		}
	}

	focusedState := m.GetAgentState(m.Focused.ID())
	if focusedState.State == StateConfirmTool && focusedState.PendingConfirm != nil {
		focusedState.PendingConfirm.ResultCh <- "n"
		focusedState.PendingConfirm = nil
		focusedState.PendingStop = true
		focusedState.State = StateStopping
		focusedState.StatusText = "Stopping..."
		focusedState.TokenCount = 0
		m.Focused.Cancel()
		m.updateViewport()
		return m, nil
	}
	compactionCanceled := false
	if m.CompactionRunning {
		m.cancelCompaction()
		focusedState.StatusText = "compaction cancelled"
		compactionCanceled = true
	}
	if focusedState.State == StateThinking || focusedState.State == StateStreaming || focusedState.State == StateStopping {
		focusedState.PendingStop = true
		focusedState.State = StateStopping
		focusedState.StatusText = "Stopping..."
		focusedState.TokenCount = 0
		m.Focused.Cancel()
		m.updateViewport()
		return m, nil
	}
	if compactionCanceled || len(drained) > 0 {
		m.updateViewport()
	}
	return m, nil
}

// newPasteToken returns a human-readable placeholder for a multi-line paste
// (e.g. "[Pasted #5 lines 9f3a2c]") with a unique, collision-resistant suffix,
// records the mapping in m.Pastes, and returns the token. The random suffix
// makes it practically impossible for pasted content to contain a placeholder
// string, which previously caused the submit-time expansion to clobber one
// paste with another ("paste-placeholder collision on submit").
func (m *Model) newPasteToken(lineCount int, text string) string {
	if m.Pastes == nil {
		m.Pastes = make(map[string]string)
	}
	base := fmt.Sprintf("[Pasted #%d lines", lineCount)
	token := fmt.Sprintf("%s %08x]", base, rand.Uint32())
	for counter := 2; ; counter++ {
		if _, exists := m.Pastes[token]; !exists {
			break
		}
		token = fmt.Sprintf("%s %08x-%d]", base, rand.Uint32(), counter)
	}
	m.Pastes[token] = text
	return token
}

// expandPastes replaces each paste placeholder token in input with its
// original content. It scans left-to-right and only expands tokens that
// appear literally in input, never re-scanning already-expanded content, so a
// paste whose content itself contains a placeholder token (or any text that
// looks like one) is left untouched.
func expandPastes(input string, pastes map[string]string) string {
	if len(pastes) == 0 {
		return input
	}
	var b strings.Builder
	b.Grow(len(input))
	i := 0
	for i < len(input) {
		expanded := false
		for ph, orig := range pastes {
			if strings.HasPrefix(input[i:], ph) {
				b.WriteString(orig)
				i += len(ph)
				expanded = true
				break
			}
		}
		if !expanded {
			b.WriteByte(input[i])
			i++
		}
	}
	return b.String()
}

// isBinary reports whether the given bytes look like binary rather than
// text that should be injected into the chat input.
//
// A paste is treated as binary when any of the following hold:
//   - it contains a NUL byte (definitive binary signal),
//   - it is not valid UTF-8 (images, gzip blobs, encodings, etc.),
//   - more than ~10% of its (non-multibyte) bytes are raw control
//     characters other than benign whitespace.
//
// The whole slice is validated for UTF-8 (cheap, allocation-free) so a
// truncated multibyte sequence at the 8 KiB sampling boundary cannot
// produce a false positive. Control-char scanning is bounded to the
// first 8 KiB for performance on very large pastes.
func isBinary(data []byte) bool {
	if len(data) == 0 {
		return false
	}

	// Valid UTF-8 text is never binary, regardless of length.
	if !utf8.Valid(data) {
		return true
	}

	limit := len(data)
	if limit > 8192 {
		limit = 8192
	}

	// NUL byte is a definitive binary signal.
	for i := 0; i < limit; i++ {
		if data[i] == 0 {
			return true
		}
	}

	// Count raw control bytes (excluding benign whitespace) to catch binary
	// blobs that happen to be valid UTF-8. Only ASCII-range bytes can be raw
	// control characters; multibyte UTF-8 bytes (>= 0x80) are left alone.
	control := 0
	for i := 0; i < limit; i++ {
		b := data[i]
		if b >= 0x80 {
			continue
		}
		switch b {
		case '\t', '\n', '\r', '\v', '\f', ' ':
			// Benign whitespace — not a binary signal.
		default:
			if b < 0x20 || b == 0x7f {
				control++
			}
		}
	}
	return float64(control)/float64(limit) > 0.10
}

// isPluginCmd checks whether the given input is a registered plugin command.
// The command name is matched on the first whitespace-separated field, so
// positional arguments are supported ("/lint file.go" matches "/lint").
func isPluginCmd(input string, pluginCmds []string) bool {
	input = strings.TrimSpace(input)
	fields := strings.Fields(input)
	if len(fields) == 0 {
		return false
	}
	cmd := fields[0]
	for _, pc := range pluginCmds {
		if cmd == pc {
			return true
		}
	}
	return false
}

// SetPluginCommands replaces the model's PluginCommands slice with the provided list.
// This is called from main.go after plugin discovery to register dynamic slash commands.
func (m *Model) SetPluginCommands(commands []string) {
	m.PluginCommands = make([]string, len(commands))
	copy(m.PluginCommands, commands)
}

// ListedPluginCommands returns the list of plugin-provided slash commands
// currently registered. Renamed from `PluginCommands()` to avoid shadowing
// the same-named field on the Model struct (Go would resolve the bare
// identifier inside the method body to the method itself, breaking
// `len(m.PluginCommands)` callers in update.go/view.go).
func (m *Model) ListedPluginCommands() []string {
	if len(m.PluginCommands) == 0 {
		return nil
	}
	result := make([]string, len(m.PluginCommands))
	copy(result, m.PluginCommands)
	return result
}
