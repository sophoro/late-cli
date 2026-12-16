package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"late/internal/client"
	"late/internal/compaction"
)

const (
	expandTestID    = "r:aaaabbbb"
	expandTestOther = "r:ccccdddd"
	expandTestText  = "line one\nline two\n"
)

// expandPointer renders a pointer through the production formatter so the tests
// never hand-write the pointer grammar.
func expandPointer(t *testing.T, id string) string {
	t.Helper()
	return compaction.FormatPointer(compaction.Pointer{
		ID:      id,
		Lines:   &[2]int{12, 40},
		Bytes:   3128,
		Kind:    compaction.KindLog,
		Purpose: "test_output",
		Tokens:  806,
		Summary: "npm test failure",
	})
}

func expandOpenStore(t *testing.T) *compaction.Store {
	t.Helper()
	// compaction.Store has no Close; the file lives under t.TempDir().
	store, err := compaction.OpenStore(filepath.Join(t.TempDir(), "store.jsonl"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	return store
}

func expandPutRecord(t *testing.T, store *compaction.Store, id string) {
	t.Helper()
	store.PutRecord(compaction.Record{
		ID:          id,
		Text:        expandTestText,
		Kind:        "tool_output",
		ContentKind: "log",
		Purpose:     "test_output",
		Bytes:       16,
		Tokens:      806,
		Origin:      compaction.Origin{Source: "tool:bash"},
		HitCount:    2,
		ExpandCount: 1,
	})
}

func expandPress(t *testing.T, m Model, msg tea.Msg) Model {
	t.Helper()
	updated, _ := m.Update(msg)
	next, ok := updated.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want tui.Model", updated)
	}
	return next
}

// expandTableEntries returns the four shapes the table has to survive: a legacy
// row with no metadata, a normal stored row, an over-long summary, and a
// non-ASCII summary.
func expandTableEntries() []ExpandEntry {
	return []ExpandEntry{
		{ID: "r:legacy0000", Summary: "pre-metadata archive", Seq: 4},
		{ID: "r:normal0001", Kind: compaction.KindLog, Origin: "tool:bash", Purpose: "test_output",
			Summary: "npm test failure", Bytes: 3128, Tokens: 806, Hits: 2, Expands: 1, Seq: 3, Available: true},
		{ID: "r:longsumm02", Kind: compaction.KindLog, Origin: "tool:bash", Purpose: "tool_output",
			Summary: strings.Repeat("an extremely long summary ", 12), Bytes: 1234567, Tokens: 40000, Seq: 2, Available: true},
		{ID: "r:unicode003", Kind: compaction.KindLog, Origin: "tool:bash", Purpose: "test_output",
			Summary: "panic: 测试 — assertion failed", Bytes: 2048, Tokens: 512, Seq: 1},
	}
}

func expandLines(t *testing.T, table string) []string {
	t.Helper()
	if strings.TrimSpace(table) == "" {
		t.Fatalf("renderExpandTable returned no output")
	}
	return strings.Split(strings.TrimRight(table, "\n"), "\n")
}

func expandLineWith(t *testing.T, lines []string, needle string) string {
	t.Helper()
	found := ""
	for _, ln := range lines {
		if strings.Contains(ln, needle) {
			if found != "" {
				t.Fatalf("needle %q matched more than one line", needle)
			}
			found = ln
		}
	}
	if found == "" {
		t.Fatalf("no line contains %q in:\n%s", needle, strings.Join(lines, "\n"))
	}
	return found
}

func expandMaxWidth(lines []string) int {
	max := 0
	for _, ln := range lines {
		if w := ansi.StringWidth(ln); w > max {
			max = w
		}
	}
	return max
}

func TestExpandPointerHint(t *testing.T) {
	if got := pointerExpandHint(""); got != "" {
		t.Fatalf("empty text: hint = %q, want empty", got)
	}

	one := expandPointer(t, expandTestID)
	hint := pointerExpandHint(one)
	if !strings.Contains(hint, expandTestID) {
		t.Errorf("single-pointer hint %q does not name the id", hint)
	}
	if !strings.Contains(hint, "/expand") {
		t.Errorf("single-pointer hint %q does not mention /expand", hint)
	}

	two := one + "\n" + expandPointer(t, expandTestOther)
	if got := pointerExpandHint(two); !strings.Contains(got, "2") {
		t.Errorf("two-pointer hint %q does not report the count 2", got)
	}

	if got := pointerExpandHint(one + "\n" + one); strings.Contains(got, "2") {
		t.Errorf("repeated id hint %q over-counts distinct runs", got)
	}

	// Row 3 has a hard one-line budget: the hint is a droppable candidate there,
	// so every column it spends is a column another entry loses. Its two clauses
	// are joined with a COMMA, never a pipe — on row 3 a pipe means "next entry",
	// so an internal pipe would read as an entry boundary — which makes the shared
	// chrome ("archived " + ", /expand") 18 cells: the single-pointer form is 28
	// for a real store id ("r:" plus 8 characters, per ContentID in
	// internal/compaction/relocate.go) and the count form is 19 for a single-digit
	// count. The bounds below are deliberately looser than the measured widths.
	if got := ansi.StringWidth(pointerExpandHint(two)); got > 20 {
		t.Errorf("two-pointer hint is %d wide, want at most 20: %q", got, pointerExpandHint(two))
	}
	if got := ansi.StringWidth(hint); got > 29 {
		t.Errorf("single-pointer hint is %d wide, want at most 29 (18 chrome + 10-char id): %q", got, hint)
	}
}

func TestExpandPointerLinesKeepsWholeLine(t *testing.T) {
	// A purged run's labels exist only inside the pointer line, so a ref must
	// carry the whole line rather than the bare id.
	text := "output tail\n" + expandPointer(t, expandTestID) + "\nnext line"

	refs := expandPointerLines(text)
	if len(refs) != 1 {
		t.Fatalf("expandPointerLines returned %d refs, want 1: %q", len(refs), refs)
	}
	for _, want := range []string{"kind=log", "for=test_output", "bytes=3128"} {
		if !strings.Contains(refs[0], want) {
			t.Errorf("ref %q lost %q", refs[0], want)
		}
	}
}

func TestSortExpandEntries(t *testing.T) {
	in := []ExpandEntry{
		{ID: "r:seqzero", Seq: 0, Bytes: 5},
		{ID: "r:seqone", Seq: 1, Bytes: 10},
		{ID: "r:seqtwo", Seq: 2, Bytes: 1},
		{ID: "r:bigone", Seq: 1, Bytes: 99},
		{ID: "r:aaabig", Seq: 1, Bytes: 99},
	}
	orig := append([]ExpandEntry(nil), in...)

	got := sortExpandEntries(in)
	want := []string{"r:seqtwo", "r:aaabig", "r:bigone", "r:seqone", "r:seqzero"}
	if len(got) != len(want) {
		t.Fatalf("got %d entries, want %d", len(got), len(want))
	}
	for i, id := range want {
		if got[i].ID != id {
			t.Fatalf("order = %v, want %v", idsOfExpand(got), want)
		}
	}

	if ids := idsOfExpand(sortExpandEntries(in)); strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("second call unstable: %v", ids)
	}

	for i := range in {
		if in[i].ID != orig[i].ID || in[i].Seq != orig[i].Seq || in[i].Bytes != orig[i].Bytes {
			t.Fatalf("sortExpandEntries mutated its input at %d", i)
		}
	}
}

func idsOfExpand(entries []ExpandEntry) []string {
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		ids = append(ids, e.ID)
	}
	return ids
}

func TestBuildExpandEntries(t *testing.T) {
	t.Run("nil store and no refs", func(t *testing.T) {
		if got := buildExpandEntries(nil, nil); len(got) != 0 {
			t.Fatalf("nil store: got %d rows, want 0", len(got))
		}
	})

	t.Run("archive rows are available", func(t *testing.T) {
		store := expandOpenStore(t)
		expandPutRecord(t, store, expandTestID)
		expandPutRecord(t, store, expandTestOther)

		rows := buildExpandEntries(store, nil)
		if len(rows) != 2 {
			t.Fatalf("got %d rows, want 2", len(rows))
		}
		seqs := map[string]int{}
		for _, e := range rows {
			if !e.Available {
				t.Errorf("%s: Available = false, want true", e.ID)
			}
			if e.Bytes != 16 {
				t.Errorf("%s: Bytes = %d, want 16", e.ID, e.Bytes)
			}
			seqs[e.ID] = e.Seq
		}
		if len(seqs) != 2 {
			t.Fatalf("expected two distinct ids, got %v", seqs)
		}
		if seqs[expandTestID] == seqs[expandTestOther] || seqs[expandTestID] > 1 || seqs[expandTestOther] > 1 {
			t.Errorf("seqs = %v, want 0 and 1", seqs)
		}
	})

	t.Run("purged pointer row keeps the labels from the line", func(t *testing.T) {
		store := expandOpenStore(t)
		rows := buildExpandEntries(store, []string{expandPointer(t, "r:purged01")})
		if len(rows) != 1 {
			t.Fatalf("got %d rows, want 1: %v", len(rows), idsOfExpand(rows))
		}
		e := rows[0]
		if e.Available {
			t.Errorf("Available = true for an id the store does not have")
		}
		if e.Kind != compaction.KindLog {
			t.Errorf("Kind = %q, want %q", e.Kind, compaction.KindLog)
		}
		if e.Purpose != "test_output" {
			t.Errorf("Purpose = %q, want test_output", e.Purpose)
		}
		if e.Bytes != 3128 {
			t.Errorf("Bytes = %d, want 3128", e.Bytes)
		}
	})

	t.Run("pointer dedupes against the archive", func(t *testing.T) {
		store := expandOpenStore(t)
		expandPutRecord(t, store, expandTestID)
		rows := buildExpandEntries(store, []string{expandPointer(t, expandTestID)})
		if len(rows) != 1 {
			t.Fatalf("got %d rows, want 1: %v", len(rows), idsOfExpand(rows))
		}
		if !rows[0].Available {
			t.Errorf("row for an archived id must be Available")
		}
	})
}

func TestRenderExpandTableAlignment(t *testing.T) {
	if renderExpandTable(nil, 120, 0, cellWidth{}) != "" {
		t.Errorf("empty input must render an empty table")
	}

	entries := expandTableEntries()
	lines := expandLines(t, renderExpandTable(entries, 120, 1, cellWidth{}))

	aligned := ansi.StringWidth(lines[0])
	for i, ln := range lines {
		if got := ansi.StringWidth(ln); got != aligned {
			t.Fatalf("line %d width = %d, want %d:\n%s", i, got, aligned, strings.Join(lines, "\n"))
		}
	}

	legacy := expandLineWith(t, lines, "r:legacy0000")
	if !strings.Contains(legacy, "—") {
		t.Errorf("legacy row has no em-dash placeholder: %q", legacy)
	}
	if strings.Contains(legacy, "0 B") {
		t.Errorf("legacy row renders a bogus size: %q", legacy)
	}

	purged := expandLineWith(t, lines, "r:unicode003")
	if !strings.Contains(purged, "purged") {
		t.Errorf("unavailable row must read purged: %q", purged)
	}
	if !strings.Contains(purged, "测试") {
		t.Errorf("non-ASCII summary was mangled: %q", purged)
	}
	stored := expandLineWith(t, lines, "r:normal0001")
	if !strings.Contains(stored, "stored") {
		t.Errorf("available row must read stored: %q", stored)
	}

	countMarkers := func(table string) int {
		n := 0
		for _, ln := range expandLines(t, table) {
			if strings.Contains(ln, "›") {
				n++
			}
		}
		return n
	}
	selectedTable := renderExpandTable(entries, 120, 1, cellWidth{})
	if got := countMarkers(selectedTable); got != 1 {
		t.Errorf("marker count = %d, want exactly 1", got)
	}
	if line := expandLineWith(t, expandLines(t, selectedTable), "›"); !strings.Contains(line, "r:normal0001") {
		t.Errorf("marker is not on the selected row: %q", line)
	}
	if got := countMarkers(renderExpandTable(entries, 120, -1, cellWidth{})); got != 0 {
		t.Errorf("selected = -1 must render no marker, got %d", got)
	}

	// The renderer hands the whole shortfall to the preview column and never
	// squeezes a fact column, so below the fixed-column budget the table cannot
	// shrink further — it must stay readable instead of chopping an id.
	narrow := expandLines(t, renderExpandTable(entries, 40, 0, cellWidth{}))
	if got, wide := expandMaxWidth(narrow), expandMaxWidth(lines); got >= wide {
		t.Errorf("width 40 produced lines %d wide, want narrower than the 120 render (%d)", got, wide)
	}
	for _, id := range []string{"r:legacy0000", "r:normal0001", "r:longsumm02", "r:unicode003"} {
		if line := expandLineWith(t, narrow, id); !strings.Contains(line, "purged") && !strings.Contains(line, "stored") {
			t.Errorf("narrow row lost its state for %s: %q", id, line)
		}
	}
}

func TestRenderExpandSummaryDistinguishesStates(t *testing.T) {
	empty := renderExpandSummary(nil)
	if !strings.Contains(empty, "nothing") {
		t.Errorf("empty summary %q must say nothing is archived", empty)
	}

	purgedOnly := renderExpandSummary([]ExpandEntry{
		{ID: "r:gone0001", Bytes: 3128},
		{ID: "r:gone0002", Bytes: 2048},
	})
	if !strings.Contains(purgedOnly, "purged") && !strings.Contains(purgedOnly, "gone") {
		t.Errorf("all-purged summary %q must say the bytes are gone", purgedOnly)
	}
	if want := humanBytes(3128 + 2048); !strings.Contains(purgedOnly, want) {
		t.Errorf("all-purged summary %q missing byte total %q", purgedOnly, want)
	}

	mixed := renderExpandSummary([]ExpandEntry{
		{ID: "r:here0001", Bytes: 16, Available: true},
		{ID: "r:gone0002", Bytes: 2048},
	})
	if mixed == empty {
		t.Fatalf("the mixed summary must differ from the empty summary")
	}
	if !strings.Contains(mixed, "1") {
		t.Errorf("mixed summary %q must carry an archived count", mixed)
	}
	if want := humanBytes(16); !strings.Contains(mixed, want) {
		t.Errorf("mixed summary %q missing recoverable figure %q", mixed, want)
	}
}

func expandModelWithArchive(t *testing.T) Model {
	t.Helper()
	store := expandOpenStore(t)
	expandPutRecord(t, store, expandTestID)

	text := "here is the output\n" + expandPointer(t, expandTestID) + "\nafter it"
	orch := &mockOrchestrator{history: []client.ChatMessage{
		{Role: "assistant", Content: client.MessageContent{Text: text}},
	}}
	m := NewModel(orch, nil, nil)
	m.SetSize(120, 40)
	m.ExpandStore = store
	return m
}

func TestExpandCommandOpensViewAndEscCloses(t *testing.T) {
	m := expandModelWithArchive(t)

	m.openExpandView("")
	if m.Mode != ViewExpand {
		t.Fatalf("Mode = %v, want ViewExpand", m.Mode)
	}
	if len(m.ExpandEntries) < 1 {
		t.Fatalf("ExpandEntries = %d, want >= 1", len(m.ExpandEntries))
	}

	m = expandPress(t, m, tea.KeyPressMsg{Code: tea.KeyEscape})
	if m.Mode != ViewChat {
		t.Fatalf("after esc Mode = %v, want ViewChat", m.Mode)
	}

	m.openExpandView("")
	if m.Mode != ViewExpand {
		t.Fatalf("reopen: Mode = %v, want ViewExpand", m.Mode)
	}
	m = expandPress(t, m, tea.KeyPressMsg{Code: 'q', Text: "q"})
	if m.Mode != ViewChat {
		t.Fatalf("after q Mode = %v, want ViewChat", m.Mode)
	}
}

func TestExpandRestoreRoundTrip(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	m := expandModelWithArchive(t)
	before := m.Mode

	got := m.expandRestore(expandTestID)
	if !strings.Contains(got, "restored") {
		t.Fatalf("expandRestore = %q, want a restored message", got)
	}
	fields := strings.Fields(got)
	path := fields[len(fields)-1]
	if !filepath.IsAbs(path) {
		t.Fatalf("restore message %q does not carry a path", got)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("restored file unreadable (%q): %v", path, err)
	}
	if string(data) != expandTestText {
		t.Fatalf("restored content = %q, want %q", data, expandTestText)
	}
	if m.Mode != before {
		t.Errorf("restore changed Mode from %v to %v", before, m.Mode)
	}

	bare := NewModel(&mockOrchestrator{}, nil, nil)
	bare.SetSize(120, 40)
	if got := bare.expandRestore(expandTestID); got == "" || !strings.Contains(strings.ToLower(got), "archive") {
		t.Errorf("nil-store restore = %q, want a no-archive message", got)
	}

	unknown := m.expandRestore("r:neverseen")
	if unknown == "" {
		t.Errorf("unknown id must report a failure")
	}
	expanded := filepath.Join(home, ".local", "share", "late", "expanded")
	files, err := os.ReadDir(expanded)
	if err != nil {
		t.Fatalf("read %s: %v", expanded, err)
	}
	if len(files) != 1 {
		t.Errorf("unknown id wrote extra files: %d entries in %s", len(files), expanded)
	}
}

func TestExpandViewRendersHonestEmptyState(t *testing.T) {
	m := NewModel(&mockOrchestrator{}, nil, nil)
	m.SetSize(120, 40)
	m.Mode = ViewExpand
	m.ExpandEntries = nil
	m.updateViewport()

	content := ansi.Strip(m.Viewport.GetContent())
	if strings.TrimSpace(content) == "" {
		t.Fatalf("the expand view rendered nothing at all")
	}
	if !strings.Contains(content, "/expand") && !strings.Contains(strings.ToLower(content), "esc") {
		t.Errorf("empty expand view %q mentions neither /expand nor the esc hint", content)
	}
}

func TestExpandTableWidthBudgetUnderResize(t *testing.T) {
	entries := expandTableEntries()

	// Width 1 clamps the preview column to its floor, which is the renderer's
	// fixed budget: marker + the six fact columns + the minimum preview.
	floor := expandMaxWidth(expandLines(t, renderExpandTable(entries, 1, 0, cellWidth{})))

	for _, width := range []int{40, 80, 120, 200} {
		lines := expandLines(t, renderExpandTable(entries, width, 0, cellWidth{}))
		limit := width
		if floor > limit {
			limit = floor
		}
		for i, ln := range lines {
			if got := ansi.StringWidth(ln); got > limit {
				t.Fatalf("width %d: line %d is %d wide (budget %d):\n%s", width, i, got, limit, ln)
			}
		}
	}

	if table := renderExpandTable(entries, 120, 0, cellWidth{}); !strings.Contains(table, "r:") {
		t.Errorf("at width 120 the id column vanished:\n%s", table)
	}
}
