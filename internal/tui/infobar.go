package tui

import (
	"fmt"
	"image/color"
	"strings"
	"time"

	"charm.land/lipgloss/v2"

	"late/internal/common"
	appconfig "late/internal/config"
)

// The info bar is the calm second row under the status bar. The status bar is
// the live row (activity, focus, speed, context); this one carries what the
// session is made of and how it is going:
//
//	host · model   approval ask   todos 3/7   subagents 2 running          turn 1m42s
//
// Model and approval mode are always shown; the rest are there when they have
// something to say. When the window is too narrow, whole segments are dropped
// (the endpoint host first, then turn time, todos, subagents, approval)
// instead of being cut in half; the model name is the last thing truncated.

// infoBarGap is the minimum space kept between the left cluster and the turn
// time.
const infoBarGap = 2

// Caps that keep a long endpoint host or model name from taking the whole row
// on a wide terminal.
const (
	infoBarHostMax  = 24
	infoBarModelMax = 40
)

// clipInfo shortens s to at most n columns, marking the cut with an ellipsis.
//
// The cut is made with the renderer's own width method (cw, cellwidth.go): the
// caps exist so one long endpoint host cannot take the row, and a segment cut
// with lipgloss's grapheme count can still be painted wider than n by a
// terminal measuring in wcwidth mode.
func clipInfo(s string, n int, cw cellWidth) string {
	return clipToWidth(s, n, "…", cw)
}

// infoBarSegment is one rendered piece of the row.
//
// Its width is deliberately NOT cached at construction: the width depends on
// which ruler the renderer is using (cellwidth.go), and both bar rows rebuild
// segments while they drop candidates, so a width measured next to the text
// could outlive the text it described.
type infoBarSegment struct {
	text string
}

func newInfoBarSegment(text string) infoBarSegment {
	return infoBarSegment{text: text}
}

// width is the segment's on-screen width measured with cw, the renderer's own
// width method. An empty segment measures 0, which is how both drop loops read
// "this segment is gone".
func (s infoBarSegment) width(cw cellWidth) int {
	if s.text == "" {
		return 0
	}
	return cw.of(s.text)
}

// runningSubagents counts non-root agents that are working, those that are
// blocked waiting for the user to approve something, and those the liveness
// watchdog had to intervene on.
//
// stalled is read from AppState.Stalled rather than from State: a quiet child
// keeps whatever state it had (the watchdog does not change it), so the same
// agent is normally counted in running AND in stalled. That is the point — the
// row's job is to say which of the busy-looking children have actually gone
// silent, not to reclassify them.
func (m *Model) runningSubagents() (running, awaiting, stalled int) {
	rootID := ""
	if m.Root != nil {
		rootID = m.Root.ID()
	}
	for id, s := range m.AgentStates {
		if id == rootID || id == common.MainAgentID {
			continue
		}
		if s.Stalled {
			stalled++
		}
		switch s.State {
		case StateThinking, StateStreaming, StateStopping:
			running++
		case StateConfirmTool, StateConfirmSubagent:
			awaiting++
		}
	}
	return running, awaiting, stalled
}

// todoProgress returns how many todos are done out of how many exist.
func (m *Model) todoProgress() (done, total int) {
	for _, td := range m.todoItems() {
		total++
		if td.Done {
			done++
		}
	}
	return done, total
}

// infoBarView renders the optional info row toggled by /infobar and persisted
// as show-info-bar. It is always exactly one row, padded to the window width
// so the background stays opaque.
func (m *Model) infoBarView() string {
	if !m.ShowInfoBar || m.ShowFilePicker {
		return ""
	}
	w := max(m.Width, 1)
	// cw is this row's ruler: the row is padded to w by hand and drops whole
	// segments to fit, so measuring with lipgloss while bubbletea is in wcwidth
	// mode drops the wrong segments and still wraps (cellwidth.go).
	cw := m.cellWidth()
	now := time.Now()

	bg := func(c color.Color) lipgloss.Style {
		return lipgloss.NewStyle().Foreground(c).Background(appBgColor)
	}
	label := bg(mutedTextColor)
	value := bg(subtextColor)
	strong := bg(textColor)
	accent := bg(primaryColor)
	good := bg(accentEmerald)
	warn := bg(warningColor).Bold(true)
	sep := label.Render("  ·  ")

	// Model: the one segment that is never dropped, truncated last. The
	// endpoint host in front of it is the first thing to go when space runs
	// out.
	host, name := m.focusedModelInfo()
	bareModel := strong.Render(clipInfo(name, infoBarModelMax, cw))
	fullModel := bareModel
	if host != "" {
		fullModel = value.Render(clipInfo(host, infoBarHostMax, cw)) + label.Render(" · ") + bareModel
	}

	// Approval mode: always shown, loud when nothing asks first.
	approval := label.Render("approval ") + value.Render("ask")
	if m.PermissionMode == appconfig.PermissionModeUnsupervised {
		approval = warn.Render("approval off")
	}

	// Todo progress: always shown; green once everything is done.
	todos := label.Render("todos ") + label.Render("–")
	if done, total := m.todoProgress(); total > 0 {
		style := value
		if done == total {
			style = good
		}
		todos = label.Render("todos ") + style.Render(fmt.Sprintf("%d/%d", done, total))
	}

	// Subagents: only while some are working, waiting on the user, or gone
	// quiet. The stalled tail never prints at zero, so a session with no stall
	// renders this segment byte for byte as it always has.
	var subagents string
	if running, awaiting, stalled := m.runningSubagents(); running > 0 || awaiting > 0 || stalled > 0 {
		var parts []string
		if running > 0 {
			parts = append(parts, value.Render(fmt.Sprintf("%d running", running)))
		}
		if awaiting > 0 {
			parts = append(parts, statusWarningStyle.Render(fmt.Sprintf("%d awaiting approval", awaiting)))
		}
		if stalled > 0 {
			parts = append(parts, statusWarningStyle.Render(fmt.Sprintf("%d stalled", stalled)))
		}
		subagents = label.Render("subagents ") + strings.Join(parts, label.Render(", "))
	}

	// Turn time: ticks while any agent works, then stays as the last turn's.
	var turn string
	if d, running, ok := m.turn.elapsed(now); ok {
		style := value
		if running {
			style = accent
		}
		turn = label.Render("turn ") + style.Render(turnDuration(d))
	}

	// Left cluster in display order, each with the tier it is dropped in when
	// the window is narrow (higher drops later; 0 is never dropped). Within a
	// tier the drop order is the slice order, which is not necessarily the
	// display order — see the tie-break noted on the drop loop.
	type candidate struct {
		seg  infoBarSegment
		keep int
	}
	candidates := []candidate{{newInfoBarSegment(fullModel), 0}}
	candidates = append(candidates, candidate{newInfoBarSegment(approval), 4})
	candidates = append(candidates, candidate{newInfoBarSegment(todos), 2})
	if subagents != "" {
		candidates = append(candidates, candidate{newInfoBarSegment(subagents), 3})
	}
	right := infoBarSegment{}
	if turn != "" {
		right = newInfoBarSegment(turn)
	}

	avail := max(1, w-2) // one column of padding on each side
	sepW := cw.of(sep)
	layoutWidth := func() int {
		total := 0
		for i, c := range candidates {
			if i > 0 {
				total += sepW
			}
			total += c.seg.width(cw)
		}
		if rw := right.width(cw); rw > 0 {
			total += infoBarGap + rw
		}
		return total
	}
	// Drop the host first, then the turn time, then the lowest-priority left
	// segments. Ties break to the EARLIEST candidate in the slice (strict
	// `<`): candidate insertion order IS the tie-break within a tier, so
	// reordering the candidate list above silently re-ranks who drops first.
	hostShown := host != ""
	for layoutWidth() > avail {
		if hostShown {
			hostShown = false
			candidates[0].seg = newInfoBarSegment(bareModel)
			continue
		}
		if right.width(cw) > 0 {
			right = infoBarSegment{}
			continue
		}
		drop := -1
		for i, c := range candidates {
			if c.keep > 0 && (drop < 0 || c.keep < candidates[drop].keep) {
				drop = i
			}
		}
		if drop < 0 {
			break
		}
		candidates = append(candidates[:drop], candidates[drop+1:]...)
	}

	parts := make([]string, len(candidates))
	for i, c := range candidates {
		parts[i] = c.seg.text
	}
	left := strings.Join(parts, sep)
	gap := max(0, avail-cw.of(left)-right.width(cw))
	row := " " + left + strings.Repeat(" ", gap) + right.text + " "

	row = clipToWidth(row, w, "…", cw)
	if rw := cw.of(row); rw < w {
		row += lipgloss.NewStyle().Background(appBgColor).Render(strings.Repeat(" ", w-rw))
	}
	return row
}
