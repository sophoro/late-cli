package tui

// /expand is the read-only report over the compaction archive: the runs this
// session dropped, which of them can still be got back, and the one action
// that gets them back (writing the original next to the transcript, never
// mutating the store).
//
// The file is split from the store it reads by one rule that shapes everything
// below: nothing here runs during a render. Model.ExpandEntries is produced on
// a keypress and the viewport paints from that snapshot alone, so every
// function that touches the store lives in this file and every function the
// View path can reach takes plain data. Folding a store read into the render
// path would put a disk walk on every repaint, and — because the archive is
// written by the compaction goroutine concurrently with drawing — would make
// the report's row count change under the cursor between two frames.

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"late/internal/client"
	"late/internal/common"
	"late/internal/compaction"
	"late/internal/pathutil"
	"late/internal/session"
)

// expandGap is the padding between table columns. Fixed rather than
// proportional because the column widths are computed from content and the
// row width has to be arithmetic a reader can check.
const expandGap = 2

// ExpandEntry is one row of the /expand report: plain display data, with no
// store handle in it. That absence is the point — a row that carried the
// *compaction.Store would let the render path reach through it and read the
// archive, which is exactly what the "no IO in View" rule forbids.
//
// Kind and Origin are kept deliberately un-conflated. compaction.ArchivedRef
// distinguishes Kind (the PRODUCING PATH: elided_segment, tool_output, action,
// oversized_tool) from Content (what the run's CONTENT was, in the pointer
// kind= vocabulary), and conflating them would silently lose one axis of the
// answer /expand exists to give: a 40 KB blob is more actionable when you know
// whether it was a diff that got elided or a tool result that was too big.
// Kind here is the CONTENT kind; Origin names the producing path or tool.
//
// Seq is the listing rank — first appearance in store order, NOT a timestamp —
// and is what makes the sort stable across presses. Available means the
// original is still in the store and a restore will succeed; false is the
// purged case, where the labels survive but the bytes do not.
type ExpandEntry struct {
	ID        string
	Kind      compaction.SegmentKind
	Origin    string
	Purpose   string
	Summary   string
	Bytes     int
	Tokens    int
	Hits      int
	Expands   int
	Seq       int
	Available bool
}

// expandPointerLines returns one pointer line per distinct pointer visible in
// text, in the order they appear.
//
// The ref kept is the WHOLE line, not the id, because ParsePointer needs the
// line to recover kind=, for= and bytes=. Those are the only labels a purged
// run can still show: once the record ages out of the store the pointer text
// in the transcript is the sole surviving description of what was lost, and an
// id-only ref would throw it away and render the purged row blank.
func expandPointerLines(text string) []string {
	pointers := compaction.FindPointers(text)
	if len(pointers) == 0 {
		return nil
	}
	refs := make([]string, 0, len(pointers))
	seen := make(map[string]bool, len(pointers))
	for _, p := range pointers {
		if p.ID == "" || seen[p.ID] {
			continue
		}
		seen[p.ID] = true
		refs = append(refs, compaction.FormatPointer(p))
	}
	if len(refs) == 0 {
		return nil
	}
	return refs
}

// buildExpandEntries is the ONLY store-reading lister for /expand. It is
// called from a keypress handler, never from View — see the file header.
//
// Rows come from two sources because neither alone is complete. The store
// listing knows what is recoverable but only until an entry ages out; the
// transcript's pointers know what the reader can still SEE, including the runs
// already purged. Merging them is what stops the report from showing a pointer
// the reader is looking at as absent, and from offering a restore for a run
// whose bytes are gone. store == nil is a normal configuration (compaction
// off, store failed to open), and leaves the pointer rows — which is why the
// report still has something to say when there is no archive at all.
//
// A purged run still gets a row. A pointer the listing drops is the one case
// where the reader can see that something was lost and has nothing to act on,
// and a listing that silently omitted it reads as "nothing was archived" —
// which is the opposite of the truth and the least recoverable failure this
// view could have.
func buildExpandEntries(store *compaction.Store, pointerRefs []string) []ExpandEntry {
	archived := compaction.ListArchived(store, compaction.MaxListArchivedLimit)
	entries := make([]ExpandEntry, 0, len(archived)+len(pointerRefs))
	seen := make(map[string]bool, len(archived)+len(pointerRefs))

	for i, ref := range archived {
		if ref.ID == "" || seen[ref.ID] {
			continue
		}
		seen[ref.ID] = true
		// The producing path. A record written by a tool names the tool; one
		// written by the elision pipeline only knows its own path, and the
		// row is better showing that than a blank column.
		origin := ref.Tool
		if origin == "" {
			origin = ref.Kind
		}
		entries = append(entries, ExpandEntry{
			ID:        ref.ID,
			Kind:      ref.Content,
			Origin:    origin,
			Purpose:   ref.Purpose,
			Summary:   ref.Summary,
			Bytes:     ref.Bytes,
			Tokens:    ref.Tokens,
			Hits:      ref.Hits,
			Expands:   ref.Expands,
			Seq:       i,
			Available: true,
		})
	}

	if len(pointerRefs) == 0 {
		return entries
	}

	// One batch resolve, not one call per ref: ElidedRecordsFrom is the only
	// reader that understands the pointer-line form, and per-ref calls would
	// turn a wide transcript into a store round trip per pointer on a keypress.
	next := len(archived)
	for _, info := range session.ElidedRecordsFrom(store, pointerRefs) {
		// The listing row already won if there is one: it carries the
		// producing tool, which a pointer line never does.
		if info.ID == "" || seen[info.ID] {
			continue
		}
		seen[info.ID] = true
		entries = append(entries, ExpandEntry{
			ID:      info.ID,
			Kind:    info.Kind,
			Purpose: info.Purpose,
			// Description is the preview field; ElidedRecordInfo has no
			// Summary, and the pointer's own summary is what survives a purge.
			Summary: info.Description,
			Bytes:   info.Bytes,
			Tokens:  info.Tokens,
			// Past the end of the listing: the listing's first-appearance
			// order cannot rank a run it no longer contains.
			Seq:       next,
			Available: info.Found,
		})
		next++
	}
	return entries
}

// sortExpandEntries returns a sorted copy, newest listing rank first.
//
// A total order is what stops two presses of the same key from reshuffling
// rows under the cursor: Seq alone ties (purged rows and appended rows share
// the store's ordering only loosely), and an unstable sort on a partial order
// would move the row under › between renders — so the user would press enter
// on one id and restore a different one. Bytes then ID break the ties without
// consulting the store again.
func sortExpandEntries(entries []ExpandEntry) []ExpandEntry {
	sorted := make([]ExpandEntry, len(entries))
	copy(sorted, entries)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Seq != sorted[j].Seq {
			return sorted[i].Seq > sorted[j].Seq
		}
		if sorted[i].Bytes != sorted[j].Bytes {
			return sorted[i].Bytes > sorted[j].Bytes
		}
		return sorted[i].ID < sorted[j].ID
	})
	return sorted
}

// fitExpandCell fits s to exactly w visible columns, padding short cells and
// truncating long ones. Kept separate from truncateWithEllipsis because that
// one is a Model method for prose lines; the table needs a width that is exact
// to the column, and the alignment arithmetic below depends on it.
//
// cw is the renderer's width method (cellwidth.go), and it has to be the SAME
// one the caller measured the column budget with: the columns are padded from
// widths[], so measuring with lipgloss's grapheme count here while the budget
// was struck in wcwidth cells (or the other way round) leaves a row the terminal
// wraps — and a wrapped /expand row shifts the whole report, the footer and the
// compaction row down.
func fitExpandCell(s string, w int, cw cellWidth) string {
	if w <= 0 {
		return ""
	}
	n := cw.of(s)
	switch {
	case n == w:
		return s
	case n < w:
		return s + strings.Repeat(" ", w-n)
	case w < 2:
		return strings.Repeat(" ", w)
	default:
		return clipToWidth(s, w, "…", cw)
	}
}

// renderExpandTable lays the report out as id · size · kind · for · state ·
// h/x · what.
//
// Only the LAST column truncates. Every other column is a fact the user acts
// on — restoring the wrong id, or misreading stored for purged, is worse than
// losing the tail of a preview — so the slack is absorbed by the free-text
// column instead of by shortening an id into ambiguity. Widths come from
// content rather than being fixed so the table does not hard-wrap at narrow
// terminals, and every row is padded to the same visible width because a ragged
// right edge makes the › marker look like it is on a different row than it is.
func renderExpandTable(entries []ExpandEntry, width, selected int, cw cellWidth) string {
	if len(entries) == 0 {
		return ""
	}

	rows := make([][7]string, 0, len(entries)+1)
	rows = append(rows, [7]string{"id", "size", "kind", "for", "state", "h/x", "what"})
	for _, e := range entries {
		size := "—"
		if e.Bytes > 0 {
			size = humanBytes(e.Bytes)
		}
		kind := string(e.Kind)
		if kind == "" {
			kind = "—"
		}
		purpose := e.Purpose
		if purpose == "" {
			purpose = "—"
		}
		state := "purged"
		if e.Available {
			state = "stored"
		}
		rows = append(rows, [7]string{
			e.ID, size, kind, purpose, state,
			fmt.Sprintf("%d/%d", e.Hits, e.Expands), e.Summary,
		})
	}

	widths := make([]int, 7)
	for _, row := range rows {
		for i, cell := range row {
			if n := cw.of(cell); n > widths[i] {
				widths[i] = n
			}
		}
	}

	// Hand the whole budget shortfall to the preview column. The marker column
	// is fixed so the rows cannot shift horizontally when the cursor moves.
	total := 2 // marker + its space
	for i := 0; i < 6; i++ {
		total += widths[i] + expandGap
	}
	if last := total + widths[6]; width > 0 && last > width {
		avail := width - total - expandGap
		if avail < 8 {
			avail = 8
		}
		if avail < widths[6] {
			widths[6] = avail
		}
	}

	lines := make([]string, 0, len(rows))
	for i, row := range rows {
		marker := "  "
		if selected >= 0 && i-1 == selected {
			marker = "› "
		}
		var b strings.Builder
		b.WriteString(marker)
		for j := 0; j < 6; j++ {
			b.WriteString(fitExpandCell(row[j], widths[j], cw))
			b.WriteString(strings.Repeat(" ", expandGap))
		}
		b.WriteString(fitExpandCell(row[6], widths[6], cw))
		lines = append(lines, b.String())
	}
	return strings.Join(lines, "\n")
}

// renderExpandSummary states the same total three ways, one per situation,
// because a single template cannot say all three truths honestly.
//
// The empty case and the purged case look identical to a template that counts
// only recoverable rows — both have zero — and a user who is told "nothing
// archived" when 3 MB was archived and then dropped will conclude the archive
// never ran and go looking for the bug in the wrong place. So the middle
// sentence names the bytes that are GONE, and the partial one says which
// fraction is still reachable while keeping the restored count visible.
func renderExpandSummary(entries []ExpandEntry) string {
	if len(entries) == 0 {
		return "nothing archived in this session"
	}

	available, bytes, restored, lostBytes := 0, 0, 0, 0
	for _, e := range entries {
		restored += e.Expands
		if e.Available {
			available++
			bytes += e.Bytes
		} else {
			lostBytes += e.Bytes
		}
	}

	switch {
	case available == 0:
		return fmt.Sprintf(
			"%d archived · none recoverable — %s is already gone from the store, only the labels survive",
			len(entries), humanBytes(lostBytes))
	case available == len(entries):
		return fmt.Sprintf(
			"%d archived · %d recoverable (%s) · %d restored",
			len(entries), available, humanBytes(bytes), restored)
	default:
		return fmt.Sprintf(
			"%d archived · %d recoverable (%s) · %d purged (%s lost) · %d restored",
			len(entries), available, humanBytes(bytes),
			len(entries)-available, humanBytes(lostBytes), restored)
	}
}

// pointerExpandHint is the footer's third-row affordance for the pointers
// visible in ONE agent's transcript — the text of that agent's last assistant
// or tool message, or of its whole history.
//
// It is bounded on purpose: 28 columns for the single-pointer form and 19 for
// the count form with a single-digit count (one column more per extra digit).
// The shared chrome is 18 cells ("archived " plus ", /expand"), so the
// single-pointer form is that chrome plus the id — 10 columns, since a store id
// is "r:" plus 8 characters, not 8 (see ContentID in
// internal/compaction/relocate.go) — and the count form is the chrome plus its
// digit. Row 3 has a hard one-line budget and answers a narrow window by
// DROPPING entries rather than reflowing, and this hint is the cheapest
// candidate the drop loop gives up (the threshold segment on the right goes
// just before it) — every column it spends is a column another entry loses.
// It prints only ASCII cells for the same reason: the marks row 3 used to
// carry are East-Asian-Ambiguous, and a font that draws one of them two cells
// wide makes the measured budget smaller than the columns the terminal
// actually consumes, which wraps the row.
//
// Its two clauses are joined with a COMMA, never a pipe, because on row 3 a
// pipe means "next entry" and a comma means "more about this entry": this hint
// is ONE entry, so an internal pipe is indistinguishable from an entry
// boundary — "runs 7 | 3 archived | /expand | frozen 24" reads as three entries
// where there is only one.
//
// It is a separate hint rather than an inline suffix on the tool text because
// pointer text inside tool output is VERBATIM: it is the archived run's own
// bytes, and its visible width is test-enforced. Appending anything there would
// either corrupt the transcript the report is built from or break those width
// assertions, so the hint travels beside the text instead of inside it.
func pointerExpandHint(text string) string {
	seen := make(map[string]bool)
	count := 0
	last := ""
	for _, p := range compaction.FindPointers(text) {
		if p.ID == "" || seen[p.ID] {
			continue
		}
		seen[p.ID] = true
		count++
		last = p.ID
	}
	switch count {
	case 0:
		return ""
	case 1:
		return fmt.Sprintf("archived %s, /expand", last)
	default:
		return fmt.Sprintf("%d archived, /expand", count)
	}
}

// expandMessageText flattens one history message to the text a reader can
// actually see: the prose, plus the tool calls the model made.
//
// Tool arguments are included because that is where the largest archived runs
// live — a Write or a shell command carries the payload that got elided — and
// leaving them out would hide exactly the pointers the user most wants back.
func expandMessageText(msg client.ChatMessage) string {
	var b strings.Builder
	if msg.Content.Text != "" {
		b.WriteString(msg.Content.Text)
	}
	for _, call := range msg.ToolCalls {
		if call.Function.Name == "" && call.Function.Arguments == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(call.Function.Name)
		b.WriteByte(' ')
		b.WriteString(call.Function.Arguments)
	}
	return b.String()
}

// expandTranscriptTextFor returns everything the given orchestrator's history
// currently shows. It takes the orchestrator as a parameter rather than reading
// m.Focused because the /expand affordance is PER AGENT: a compaction notice
// belongs to the agent whose transcript got elided, and that agent need not be
// the tab the reader happens to be on. o == nil yields "" instead of panicking,
// since the caller resolves the orchestrator by id and that lookup legitimately
// misses (a finished subagent, a hint refreshed before focus exists).
//
// Transcript text, not a store listing, is what proves a pointer is still
// VISIBLE: the store knows what it holds, but only the rendered history knows
// what the user is looking at. A pointer whose record has been purged is
// invisible to every store query and plainly visible on screen, and it is the
// one case /expand must not answer with an empty table.
func expandTranscriptTextFor(o common.Orchestrator) string {
	if o == nil {
		return ""
	}
	history := o.History()
	if len(history) == 0 {
		return ""
	}
	parts := make([]string, 0, len(history))
	for _, msg := range history {
		if text := expandMessageText(msg); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n")
}

// expandTranscriptText is the "everything the reader can currently see"
// convenience form of the walk above: it reads the FOCUSED agent's history,
// which is what the /expand report opens on — the pointers on screen are the
// ones the user can act on. For any other agent (the one a notice belongs to)
// call expandTranscriptTextFor directly.
func (m *Model) expandTranscriptText() string {
	return expandTranscriptTextFor(m.Focused)
}

// expandRestore writes one archived original out as a file and returns the
// single status line the view shows. Keypress-only, like every store read
// here: it touches the disk twice.
//
// The os.TempDir fallback exists because a restore that dies on an unreadable
// data dir should still hand the user their bytes. The data dir is the wrong
// place to fail — the user is already in the worst state this feature handles
// (they lost output), and refusing to write because ~/.local/state is a
// read-only mount would destroy the only value the archive had. The returned
// line says "(temp dir)" so the escape hatch is visible rather than silent.
func (m *Model) expandRestore(id string) string {
	if m.ExpandStore == nil {
		return "no compaction archive for this session"
	}
	if id == "" {
		return "nothing to restore"
	}

	dir := ""
	fellBack := false
	if lateDir, err := pathutil.LateDataDir(); err != nil {
		dir = filepath.Join(os.TempDir(), "late-expanded")
		fellBack = true
	} else {
		dir = filepath.Join(lateDir, "expanded")
	}

	path, err := compaction.WriteArchiveOriginal(m.ExpandStore, id, dir)
	if err != nil {
		return fmt.Sprintf("restore %s failed: %v", id, err)
	}
	if fellBack {
		return fmt.Sprintf("restored %s · %s (temp dir)", id, path)
	}
	return fmt.Sprintf("restored %s · %s", id, path)
}

// openExpandView enters /expand, or restores straight away when given an id.
//
// The input is cleared exactly as the /config branch does, by hand, because
// leaving a slash line in the textarea would resubmit on the next enter — the
// user would restore the same run again while trying to dismiss the report.
//
// The with-arg path deliberately does NOT change mode: `/expand r:abc` is an
// action, and a user who typed it expects a status line and their prompt back,
// not a full-screen view they now have to escape out of before they can read
// what they just restored.
func (m *Model) openExpandView(arg string) {
	m.Input.Reset()
	m.Input.SetValue("")
	m.ShowAutocomplete = false
	m.AutocompleteItems = nil
	m.AutocompleteIndex = 0

	m.ExpandPointerRefs = expandPointerLines(m.expandTranscriptText())
	m.ExpandEntries = sortExpandEntries(buildExpandEntries(m.ExpandStore, m.ExpandPointerRefs))
	m.ExpandSelected = 0

	if arg != "" {
		m.ExpandStatus = m.expandRestore(arg)
		return
	}

	m.Mode = ViewExpand
	focusedState := m.GetAgentState(m.Focused.ID())
	focusedState.RenderedHistory = nil
	m.updateViewport()
}

// updateExpandKeys owns the whole /expand key set.
//
// The reasoning is the same as /compaction's: a key that escaped this handler
// could submit a prompt or answer a pending tool approval while the user was
// moving a cursor. Unlike /compaction, though, nothing here mutates live
// state — restore WRITES a file and leaves the store alone — so the key set
// stays small and every fallthrough returns the model untouched.
func (m Model) updateExpandKeys(msg tea.Msg, focusedState *AppState) (Model, tea.Cmd) {
	keyMsg, ok := msg.(tea.KeyMsg)
	if !ok {
		return m, nil
	}

	switch keyMsg.String() {
	case "esc", "q":
		m.Mode = ViewChat
		focusedState.RenderedHistory = nil
		m.updateViewport()
		return m, nil
	case "up", "k":
		if m.ExpandSelected > 0 {
			m.ExpandSelected--
			m.updateViewport()
		}
		return m, nil
	case "down", "j":
		if m.ExpandSelected < len(m.ExpandEntries)-1 {
			m.ExpandSelected++
			m.updateViewport()
		}
		return m, nil
	case "enter", "e":
		if m.ExpandSelected >= 0 && m.ExpandSelected < len(m.ExpandEntries) {
			m.ExpandStatus = m.expandRestore(m.ExpandEntries[m.ExpandSelected].ID)
			m.updateViewport()
		}
		return m, nil
	}
	return m, nil
}

// renderExpandView paints the report from Model.Expand* alone.
//
// It reads no store and no filesystem: the rows were resolved when the view
// was opened, so an archive that changes under the user cannot move the row
// under the cursor mid-press. The empty case renders a sentence rather than a
// bare header, because a header-only screen is indistinguishable from a render
// that failed partway.
func (m *Model) renderExpandView() {
	s := m.GetAgentState(m.Focused.ID())
	s.LastTotalContent = ""

	rowStyle := lipgloss.NewStyle().Foreground(textColor).Background(appBgColor).PaddingLeft(2)
	hintStyle := lipgloss.NewStyle().Foreground(subtextColor).Background(appBgColor).PaddingLeft(2)

	lines := []string{
		viewHeaderStyle.Render("── Expand · archived compaction output ─────"),
		rowStyle.Render(renderExpandSummary(m.ExpandEntries)),
		"",
	}

	if table := renderExpandTable(m.ExpandEntries, m.Width, m.ExpandSelected, m.cellWidth()); table != "" {
		for _, row := range strings.Split(table, "\n") {
			lines = append(lines, rowStyle.Render(row))
		}
	} else {
		lines = append(lines, viewEmptyStyle.Render(
			"nothing archived in this session — no pointer in the transcript and no run in the store"))
	}

	if m.ExpandStatus != "" {
		lines = append(lines, "", hintStyle.Render(m.ExpandStatus))
	}

	lines = append(lines, "", viewFooterStyle.Render("↑↓ select · enter restore · esc close — originals are written, never deleted"))
	m.Viewport.SetContent(strings.Join(lines, "\n"))
}
