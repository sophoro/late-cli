// compaction_edit_view.go is the /compaction editor's half of the screen: the
// rows, the entry line, the pending-change list and the commit outcome, painted
// into the viewport. It lives beside compaction_edit.go rather than in view.go
// for the reason config_view.go exists: a full-screen surface is its own
// concern, and 120 lines of table formatting in view.go would bury the
// transcript renderer that already competes for attention there.
//
// IT READS, IT DOES NOT PROBE. Everything painted here comes out of the Model:
// the draft, the snapshot of record, the outcome the last commit returned, and
// the m.Input textarea that doubles as the value entry. No configenv.Detect (it
// creates and unlinks a probe file), no LoadConfig (it creates a default
// config.json), no call into internal/compaction — the rule CompactionFacts
// documents for the footer and config_view.go documents for /config, applied to
// a screen the user can sit on while an agent streams.
//
// EVERY STYLED RUN CARRIES .Background(appBgColor) (or the row's own highlight),
// and every row is bounded by truncateWithEllipsis. That is not paranoia here:
// sanitizeVTE (view.go:121-147) re-asserts appBgColor after every SGR reset, so
// one unstyled run in a row paints a colour stripe across the whole line — see
// compaction_status.go:109-111 for the same rule on the status bar.
package tui

import (
	"fmt"
	"image/color"
	"slices"
	"strings"

	"charm.land/lipgloss/v2"
)

// The editor's copy that the screen asserts on. They are constants because the
// renderer, a test, and the user's expectations should quote one source.
const (
	// compactionEditorHeader is the rule at the top. "live editing" is the first
	// thing on the screen because it is the difference between this and /config,
	// and it is the difference that can bite.
	compactionEditorHeader = "── Compaction · live editing ───────────────────────"

	// compactionEditorIntro answers "what is this screen" in one line and names
	// the only key that touches the disk. A user who never reads a manual should
	// still not press `y` by accident while exploring with `a`.
	compactionEditorIntro = "Changes here edit the RUNNING process. `a` applies without saving; `y` is the only key that writes a file."

	// compactionEditorFooter is the always-present hint line. It states what `a`
	// does to the disk ("nothing written") in the same breath as what `y` does,
	// because the pair is the screen's only destructive gesture.
	//
	// `enter` is spelled "enter/right" because both descend into a row's own
	// list (thresholds, roles) and both step or open a value where there is no
	// list — the model picker's vocabulary — so a hint naming only `enter` left
	// the sub-list undiscoverable. "edit" is the one word covering both, and it
	// buys the width: the line has to fit the widths the screen is tested at
	// without ellipsising "esc close", the hint that gets a user out.
	compactionEditorFooter = "enter/right edit · y save+apply · a apply this session only (nothing written) · n/d override · esc close"

	// compactionEditBusyLine is the in-flight notice printed while a commit runs
	// on its command goroutine, and compactionEditorBusyFooter is what the hint
	// row becomes for the same moment.
	//
	// Both exist because the commit is NOT synchronous: it cannot run on the
	// Update goroutine (see applyCommit), so there is a real window in which the
	// two keys this footer normally advertises — `y` and `a` — only produce a
	// warning toast. A hint row that kept offering them plainly would invite the
	// press that writes config.json twice. The rest of the vocabulary stays
	// listed, esc included: a screen that appears not to answer is a screen the
	// user believes has hung.
	compactionEditBusyLine     = "applying change…  ·  y/a disabled until it finishes"
	compactionEditorBusyFooter = "applying change… · y/a disabled until it lands · n/d override · esc close"
)

// renderCompactionEditor paints the /compaction editor into the viewport, in the
// header / rows / footer shape renderConfigView uses.
//
// The order of the blocks is the reading order of the questions the screen has to
// answer: what am I looking at (header + intro), what are the values (the table),
// what is under the cursor (the sub-list), what have I changed (PENDING CHANGES),
// what went wrong (CEditErr), and what did the last commit actually do
// (CEditOutcome) — with the key hints last so they are on screen while the user
// decides.
func (m *Model) renderCompactionEditor() {
	s := m.GetAgentState(m.Focused.ID())
	s.LastTotalContent = ""

	width := m.Viewport.Width()
	if width < 1 {
		width = 80
	}
	rows := compactionEditRows(&m.CompactionDraft)

	// The key column is as wide as the longest key rather than a fixed guess, so
	// "compaction-injection-threshold-percent" and its value do not wrap into the
	// scope tag — and so a shorter table on a narrow terminal does not leave a
	// canyon in the middle of every row.
	nameWidth := 0
	for _, row := range rows {
		if n := len(rowDisplayName(row)); n > nameWidth {
			nameWidth = n
		}
	}
	nameWidth = min(max(nameWidth, 12), max(width-24, 12))
	valueWidth := min(26, max(width-nameWidth-16, 8))

	lines := []string{
		m.truncateWithEllipsis(
			m.compactionEditCell(compactionEditorHeader, primaryColor, appBgColor, true), width),
		m.truncateWithEllipsis(
			m.compactionEditCell(compactionEditorIntro, subtextColor, appBgColor, false), width),
		"",
	}

	for i, row := range rows {
		lines = append(lines, m.truncateWithEllipsis(
			m.compactionEditRowLine(row, i == m.CEditCursor, nameWidth, valueWidth), width))
	}

	if sub := m.compactionEditSubLines(rows, width); len(sub) > 0 {
		lines = append(lines, "")
		lines = append(lines, sub...)
	}

	// The count and the lines come from ONE call: a header that says three and a
	// list of two would be exactly the disagreement this screen exists to avoid.
	// The count is taken BEFORE the empty case is substituted, or the header would
	// claim a pending change for the line that says there are none.
	changes := compactionDraftChanges(m.CompactionDraft, m.CEditApplied)
	lines = append(lines, "", m.compactionEditCell(
		fmt.Sprintf("PENDING CHANGES (%d)", len(changes)), secondaryColor, appBgColor, true))
	if len(changes) == 0 {
		changes = []string{"none — the draft matches the snapshot this screen opened with"}
	}
	for _, change := range changes {
		lines = append(lines, m.truncateWithEllipsis(
			m.compactionEditCell("  "+change, textColor, appBgColor, false), width))
	}

	if m.CEditTyping {
		// The entry is the shared m.Input textarea, so the line shows what it
		// holds RIGHT NOW: an entry with no echo is how a user ends up typing
		// into a field they cannot see.
		lines = append(lines, "", m.truncateWithEllipsis(m.compactionEditCell(
			"value ▸ "+m.CEditTypeHint+"   │  "+m.Input.Value(), accentCoral, appBgColor, true), width))
	}

	if m.CEditErr != "" {
		lines = append(lines, "", m.truncateWithEllipsis(m.compactionEditCell(
			"not accepted: "+m.CEditErr, warnBorderColor, appBgColor, true), width))
	}

	if m.CEditOutcome != nil {
		lines = append(lines, "")
		for _, outLine := range compactionOutcomeLines(*m.CEditOutcome) {
			color := subtextColor
			if strings.HasPrefix(outLine, "refused:") {
				color = warnBorderColor
			}
			// WRAPPED, never ellipsised. A refusal is the only answer a refused
			// user gets, and it ends in the next step ("Run late
			// -check-compaction to vet the backend, or restart late"): truncating
			// it to one row hid exactly that half — the bar showed "…or no sc…" on
			// a 140-column terminal and left the user with a diagnosis and no
			// action. The viewport scrolls, so the cost of the extra rows is a
			// scroll, and the cost of not having them is a dead end.
			lines = append(lines, m.compactionEditWrapped(outLine, color, width)...)
		}
	}

	if m.CEditBusy {
		// The commit is running on its command goroutine (it cannot run here —
		// see applyCommit), so until compactionEditResultMsg lands, `a` and `y`
		// refuse. Saying so is what keeps that refusal from reading as a dead key.
		lines = append(lines, "", m.truncateWithEllipsis(m.compactionEditCell(
			compactionEditBusyLine, accentCoral, appBgColor, true), width))
	}

	footer := compactionEditorFooter
	if m.CEditBusy {
		footer = compactionEditorBusyFooter
	}
	lines = append(lines, "", m.truncateWithEllipsis(
		m.compactionEditCell(footer, mutedTextColor, appBgColor, false), width))
	m.Viewport.SetContent(strings.Join(lines, "\n"))
}

// compactionEditWrapped paints one prose line — a commit outcome, a scope note,
// an advisory — across as many rows as it needs.
//
// These are the screen's sentences, as opposed to its table: a row is a fixed
// column layout that must not wrap (the scope column would misalign), while a
// refusal is a paragraph whose LAST clause is the actionable one. Row lines keep
// truncateWithEllipsis; prose gets this. Wrapping happens on the plain text
// before styling, and every resulting row is styled separately, so no row is
// missing the app background (see the file header).
func (m *Model) compactionEditWrapped(text string, fg color.Color, width int) []string {
	if width < 12 {
		width = 12 // the "  " indent plus ten columns is the floor worth wrapping at
	}
	rows := wrapTodoText(text, width-2)
	styled := make([]string, 0, len(rows))
	for _, row := range rows {
		styled = append(styled, m.compactionEditCell("  "+row, fg, appBgColor, false))
	}
	return styled
}

// compactionEditRowLine renders one table row: cursor, key (or the label, for the
// one row that edits no config key), the value, the scope tag, and the honesty
// markers.
//
// The scope tag is printed per row rather than once as a legend because the
// screen is a decision surface: "live" vs "restart" is what the keypress is
// worth, and a legend three rows up is not an answer when the cursor is on
// compaction-backend.
func (m *Model) compactionEditRowLine(row compactionEditRow, cursor bool, nameWidth, valueWidth int) string {
	bg := appBgColor
	if cursor {
		bg = userMsgBg
	}

	marker := "   "
	if cursor {
		marker = "▸  "
	}
	name := rowDisplayName(row)

	segments := []string{
		m.compactionEditCell(marker, primaryColor, bg, true),
		m.compactionEditCell(fmt.Sprintf("%-*s", nameWidth, name), primaryColor, bg, cursor),
		" ",
		m.compactionEditCell(fmt.Sprintf("%-*s", valueWidth, row.value), textColor, bg, false),
		" ",
		m.compactionEditCell(fmt.Sprintf("%-7s", row.scope), compactionScopeColor(row.scope), bg, false),
	}
	// The markers are the row's honesty pair, printed in warning colour:
	// "(!live)" = the run disagrees with this cell now, "[flag]" = a startup flag
	// will keep disagreeing, "read-only" = no key here can change it.
	var markers []string
	if strings.Contains(row.note, compactionNoteNotLive) {
		markers = append(markers, compactionNoteNotLive)
	}
	if compactionRowFlagged(m.CompactionDraft, row.key) {
		markers = append(markers, compactionNoteFlagged)
	}
	if !row.steppable() {
		markers = append(markers, "read-only")
	}
	if len(markers) > 0 {
		segments = append(segments, " ",
			m.compactionEditCell(strings.Join(markers, " "), warnBorderColor, bg, true))
	}
	if note := strings.ReplaceAll(row.note, compactionNoteNotLive, ""); strings.TrimSpace(note) != "" {
		segments = append(segments, "  ",
			m.compactionEditCell(strings.TrimSpace(note), mutedTextColor, bg, false))
	}
	return strings.Join(segments, "")
}

// compactionEditSubLines renders the row's own list, but ONLY while the cursor is
// inside it. An always-visible list for every list-shaped row would push the
// pending changes and the outcome block off the screen for rows the user is not
// looking at, and the count in the value column already says one exists.
func (m *Model) compactionEditSubLines(rows []compactionEditRow, width int) []string {
	if m.CEditRowCursor == compactionEditRowList || m.CEditCursor < 0 || m.CEditCursor >= len(rows) {
		return nil
	}
	row := rows[m.CEditCursor]
	list := compactionEditSubList(&m.CompactionDraft, row)
	if len(list) == 0 {
		return nil
	}

	lines := []string{m.compactionEditCell(
		fmt.Sprintf("  %s (%d) — up/down within, left back out", rowDisplayName(row), len(list)),
		secondaryColor, appBgColor, true)}
	for i, entry := range list {
		cursor := i == m.CEditRowCursor
		bg := appBgColor
		if cursor {
			bg = userMsgBg
		}
		marker := "    "
		if cursor {
			marker = "  ▸ "
		}
		var text string
		switch row.kind {
		case editRoles:
			state := "[ ]"
			if slices.Contains(m.CompactionDraft.ProtectedRoles, entry) {
				state = "[x]"
			}
			text = fmt.Sprintf("%s%s   space toggles", marker, state)
		case editOverrides:
			hint := "d removes"
			if !cursor {
				hint = ""
			}
			text = fmt.Sprintf("%s%s = %s   %s", marker, entry,
				formatCompactionRatio(m.CompactionDraft.Thresholds[entry]), hint)
		default:
			text = marker + entry
		}
		lines = append(lines, m.truncateWithEllipsis(
			m.compactionEditCell(text, textColor, bg, cursor), width))
	}
	return lines
}

// compactionEditCell is the ONE styling primitive this screen has: foreground,
// background, weight. Routing every cell through it is what guarantees no run on
// this screen is missing a background (see the file header), which hand-building
// a dozen lipgloss styles would not.
func (m *Model) compactionEditCell(text string, fg, bg color.Color, bold bool) string {
	style := lipgloss.NewStyle().Foreground(fg).Background(bg)
	if bold {
		style = style.Bold(true)
	}
	return style.Render(text)
}

// compactionScopeColor keeps the three scope tags visually distinct: a "restart"
// row should not read like a "live" row from across the room.
func compactionScopeColor(scope string) color.Color {
	switch scope {
	case compactionScopeLive:
		return accentEmerald
	case compactionScopeSave:
		return subtextColor
	default:
		return mutedTextColor
	}
}
