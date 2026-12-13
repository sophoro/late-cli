package helptext

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// Every column these tests compare against is computed from the exported
// geometry consts: no assertion hard-codes 38, 100 or 34. Changing Indent,
// NameWidth or Gap moves the assertions along with the renderer, and they still
// pin the one property that matters — there is a single, computed description
// column shared by every row, including a row whose name cell does not fit.
//
// dump() prints the rendered block for every failure with a column ruler and the
// byte length of each line, so a failure is debuggable straight out of the test log.

const (
	// defClause is the trailing default clause the Def assertions keep whole.
	defClause = "(default 500)"

	// room is the byte budget WriteRows hands Wrap for a row at Row.Indent 0.
	room = TextWidth - DescColumn
)

// longDesc is ordinary prose well past one wrapped line, so a row carrying it
// must produce several continuation lines.
var longDesc = strings.Repeat(
	"the renderer pads every name cell to one computed column so text lines up ", 5)

// pad is the test's own padding primitive on purpose: deriving an expected
// column from the implementation's helper would hide a broken helper (and
// `spaces` is already declared by helptext.go).
func pad(n int) string { return strings.Repeat(" ", n) }

// rowCol is the description column of a row at extra indent, spelled out from
// the consts the way WriteRows spells it out.
func rowCol(extra int) int { return Indent + extra + NameWidth + Gap }

// firstByteAfter returns the column of the first non-space byte at or after
// `from`, or -1. Passing the end of a row's name cell makes this "the index of
// the first description byte"; passing 0 makes it "the indent of a text-only line".
func firstByteAfter(line string, from int) int {
	for i := from; i < len(line); i++ {
		if line[i] != ' ' {
			return i
		}
	}
	return -1
}

func renderRows(rows ...Row) string {
	var b strings.Builder
	WriteRows(&b, rows)
	return b.String()
}

func renderParagraph(text string) string {
	var b strings.Builder
	WriteParagraph(&b, text)
	return b.String()
}

// blockLines splits rendered output into lines, dropping the empty tail that a
// correctly terminated final newline leaves behind.
func blockLines(block string) []string {
	lines := strings.Split(block, "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	return lines
}

// dump renders a block with a column ruler (tens digit at every tenth column)
// and the byte length of every line, appended to a failure message.
func dump(block string) string {
	var b strings.Builder
	b.WriteString("\nrendered block:\n     ")
	for i := 0; i < TextWidth+24; i++ {
		if i%10 == 0 {
			b.WriteByte(byte('0' + (i/10)%10))
		} else {
			b.WriteByte('.')
		}
	}
	if strings.TrimRight(block, "\n") == "" {
		return b.String() + "     (empty)\n"
	}
	for i, line := range blockLines(block) {
		b.WriteString(fmt.Sprintf("%4d|%s| len=%d\n", i, line, len(line)))
	}
	return b.String()
}

// filler returns exactly n bytes (n >= 1) arranged as short words separated by
// single spaces, so a fixture can land a wrapped description line on an exact
// byte boundary without hard-coding any width.
func filler(n int) string {
	var words []string
	switch n % 3 {
	case 1:
		words = append(words, "a")
		n--
	case 0:
		words = append(words, "a", "b")
		n -= 3
	}
	for ; n > 0; n -= 3 {
		words = append(words, "cd")
	}
	return strings.Join(words, " ")
}

// assertGreedy pins that wrapping consumed its whole budget: no line could have
// absorbed the next line's first token and still stayed within budget. This is
// what stops the renderer from silently hand-wrapping at some narrower width.
func assertGreedy(t *testing.T, lines []string, budget int, block string) {
	t.Helper()
	for i := 0; i+1 < len(lines); i++ {
		next := strings.Fields(lines[i+1])
		if len(next) == 0 {
			continue
		}
		if len(lines[i])+1+len(next[0]) <= budget {
			t.Errorf("line %d (%d bytes) could have taken %q and stayed within budget %d: wrapping is narrower than the geometry%s",
				i, len(lines[i]), next[0], budget, dump(block))
		}
	}
}

func TestWriteRowsPutsDescriptionAtDescColumn(t *testing.T) {
	tests := []struct {
		name string
		row  Row
	}{
		{"short name", Row{Name: "-theme", Desc: "Colour theme name."}},
		{"name exactly NameWidth still shares the line", Row{Name: strings.Repeat("n", NameWidth), Desc: "Fits."}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			block := renderRows(tt.row)
			lines := blockLines(block)
			if len(lines) != 1 {
				t.Fatalf("want 1 line, got %d%s", len(lines), dump(block))
			}
			line := lines[0]
			if !strings.HasPrefix(line, pad(Indent)+tt.row.Name) {
				t.Errorf("name cell not rendered verbatim at Indent %d: %q%s", Indent, line, dump(block))
			}
			got := firstByteAfter(line, Indent+len(tt.row.Name))
			if got != DescColumn {
				t.Errorf("first description byte at column %d, want DescColumn == Indent+NameWidth+Gap == %d%s",
					got, DescColumn, dump(block))
			}
			if text := line[DescColumn:]; text != tt.row.Desc {
				t.Errorf("description = %q, want %q%s", text, tt.row.Desc, dump(block))
			}
			if gap := line[Indent+len(tt.row.Name) : DescColumn]; len(gap) < Gap || strings.Trim(gap, " ") != "" {
				t.Errorf("gap between name cell and description is %q, want at least %d spaces%s", gap, Gap, dump(block))
			}
		})
	}
}

func TestWriteRowsNameLongerThanNameWidthOwnsItsLine(t *testing.T) {
	tests := []struct {
		name string
		long string
	}{
		{"one byte over NameWidth", strings.Repeat("n", NameWidth+1)},
		{"the documented root flag", "-i-promise-i-have-backups-and-will-not-file-issues"},
	}
	for _, tt := range tests {
		if len(tt.long) <= NameWidth {
			t.Fatalf("fixture %q is not longer than NameWidth %d", tt.long, NameWidth)
		}
		t.Run(tt.name, func(t *testing.T) {
			// A short neighbour rides along to pin that the long row cannot move
			// the column for the rows beside it.
			block := renderRows(
				Row{Name: tt.long, Desc: "Description of the long row."},
				Row{Name: "-theme", Desc: "Colour theme name."},
			)
			lines := blockLines(block)
			if len(lines) != 3 {
				t.Fatalf("want 3 lines (long name, its description, neighbour), got %d%s", len(lines), dump(block))
			}
			if lines[0] != pad(Indent)+tt.long {
				t.Errorf("name line = %q, want the name cell alone at Indent %d with no padding%s",
					pad(Indent)+tt.long, Indent, dump(block))
			}
			if got := firstByteAfter(lines[1], 0); got != DescColumn {
				t.Errorf("description after an over-wide name starts at column %d, want DescColumn %d%s",
					got, DescColumn, dump(block))
			}
			if text := lines[1][DescColumn:]; text != "Description of the long row." {
				t.Errorf("description = %q%s", text, dump(block))
			}
			if got := firstByteAfter(lines[2], Indent+len("-theme")); got != DescColumn {
				t.Errorf("neighbour row's description at column %d, want DescColumn %d (column must not move)%s",
					got, DescColumn, dump(block))
			}
		})
	}
}

func TestWriteRowsWrapsLongDescWithHangingIndent(t *testing.T) {
	if len(longDesc) < 300 {
		t.Fatalf("fixture is %d bytes, want a ~300-byte description", len(longDesc))
	}
	block := renderRows(Row{Name: "-compaction-threshold", Desc: longDesc})
	lines := blockLines(block)
	if len(lines) < 3 {
		t.Fatalf("want at least 3 wrapped lines, got %d%s", len(lines), dump(block))
	}
	nameEnd := Indent + len("-compaction-threshold")
	texts := make([]string, 0, len(lines))
	for i, line := range lines {
		from := 0
		if i == 0 {
			from = nameEnd
		}
		got := firstByteAfter(line, from)
		if got != DescColumn {
			t.Errorf("line %d text starts at column %d, want DescColumn %d%s", i, got, DescColumn, dump(block))
		}
		if len(line) > TextWidth {
			t.Errorf("line %d is %d bytes, over TextWidth %d%s", i, len(line), TextWidth, dump(block))
		}
		// Everything from the description column on is text; on line 0 that skips
		// the name cell and its padding.
		texts = append(texts, line[DescColumn:])
	}
	if got, want := strings.Join(texts, " "), strings.Join(strings.Fields(longDesc), " "); got != want {
		t.Errorf("wrapping changed the description text:\n got %q\nwant %q%s", got, want, dump(block))
	}
	assertGreedy(t, texts, room, block)
}

func TestWrapNeverSplitsAOversizedToken(t *testing.T) {
	token := strings.Repeat("u", 200)
	if got := Wrap(token, room); len(got) != 1 || got[0] != token {
		t.Fatalf("Wrap(200-byte token, room %d) = %q, want the token intact on one line", room, got)
	}
	if got, want := Wrap("a "+token+" b", room), []string{"a", token, "b"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Wrap with an oversized token between words = %q, want %q", got, want)
	}
	// Through the renderer: the token rides the name line intact, unbroken and
	// unpadded, so a long URL stays copy-pasteable.
	block := renderRows(Row{Name: "-url", Desc: token})
	lines := blockLines(block)
	if len(lines) != 1 {
		t.Fatalf("want 1 line, got %d%s", len(lines), dump(block))
	}
	idx := firstByteAfter(lines[0], Indent+len("-url"))
	if idx != DescColumn {
		t.Errorf("token starts at column %d, want DescColumn %d%s", idx, DescColumn, dump(block))
	}
	if got := lines[0][DescColumn:]; got != token {
		t.Errorf("token was altered or split: %q%s", got, dump(block))
	}
}

func TestWrapTable(t *testing.T) {
	token := strings.Repeat("x", 200)
	tests := []struct {
		name  string
		text  string
		width int
		want  []string
	}{
		{"empty input yields no lines", "", 40, nil},
		{"whitespace only yields no lines", "   \n  ", 40, nil},
		{"newlines only yield no lines", "\n\n", 40, nil},
		{"trailing newline adds no blank line", "one two\n", 40, []string{"one two"}},
		{"hard break starts a new line", "one two\nthree", 40, []string{"one two", "three"}},
		{"tokenless segment adds no line", "one\n\ntwo", 40, []string{"one", "two"}},
		{"greedy fill to width", "aa bb cc dd", 7, []string{"aa bb", "cc dd"}},
		{"runs of whitespace collapse to one space", "aa   bb\tcc", 40, []string{"aa bb cc"}},
		{"token exactly at width stays alone", "aa bb", 5, []string{"aa bb"}},
		{"oversized token passes through intact", token, 60, []string{token}},
		{"width 0 degenerates to one token per line", "one two", 0, []string{"one", "two"}},
		{"negative width does not loop", "one two", -5, []string{"one", "two"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Wrap(tt.text, tt.width)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Wrap(%q, %d) =\n %q\nwant\n %q", tt.text, tt.width, got, tt.want)
			}
		})
	}
}

func TestWriteRowsKeepsDefaultClauseWhole(t *testing.T) {
	if len(filler(room)) != room || len(filler(TextWidth-DescColumn-1-len(defClause))) != TextWidth-DescColumn-1-len(defClause) {
		t.Fatalf("filler fixtures are not byte-exact: room=%d filler(room)=%d", room, len(filler(room)))
	}
	// boundary is the longest last description line that still shares its line with
	// the default clause; one byte more and the clause takes a line of its own.
	boundary := TextWidth - DescColumn - 1 - len(defClause)
	if DescColumn+boundary+1+len(defClause) != TextWidth {
		t.Fatalf("fixture arithmetic is off: DescColumn+%d+1+%d != TextWidth", boundary, len(defClause))
	}
	tests := []struct {
		name      string
		desc      string
		def       string
		wantLines int
		joined    bool
	}{
		{
			name:      "short description joins",
			desc:      "Max rows a list prints",
			def:       defClause,
			wantLines: 1,
			joined:    true,
		},
		{
			name:      "last line exactly at the boundary still joins",
			desc:      filler(room) + "\n" + filler(boundary),
			def:       defClause,
			wantLines: 2,
			joined:    true,
		},
		{
			name:      "one byte over the boundary takes its own line",
			desc:      filler(room) + "\n" + filler(boundary+1),
			def:       defClause,
			wantLines: 3,
			joined:    false,
		},
		{
			name:      "no description at all",
			desc:      "",
			def:       defClause,
			wantLines: 1,
			joined:    true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			block := renderRows(Row{Name: "-limit", Desc: tt.desc, Def: tt.def})
			lines := blockLines(block)
			if len(lines) != tt.wantLines {
				t.Fatalf("want %d lines, got %d%s", tt.wantLines, len(lines), dump(block))
			}
			last := lines[len(lines)-1]
			if tt.joined {
				if !strings.HasSuffix(last, " "+tt.def) {
					t.Errorf("default clause is not joined onto the last description line: %q%s", last, dump(block))
				}
				if n := strings.Count(block, tt.def); n != 1 {
					t.Errorf("default clause appears %d times, want exactly once%s", n, dump(block))
				}
			} else {
				if last != pad(DescColumn)+tt.def {
					t.Errorf("default clause line = %q, want it alone at DescColumn %d%s", last, DescColumn, dump(block))
				}
				if strings.Contains(strings.Join(lines[:len(lines)-1], "\n"), tt.def) {
					t.Errorf("default clause leaked onto a description line%s", dump(block))
				}
			}
			if len(last) > TextWidth {
				t.Errorf("last line is %d bytes, over TextWidth %d%s", len(last), TextWidth, dump(block))
			}
			for i, line := range lines {
				if strings.Contains(line, "(default") && !strings.HasSuffix(line, tt.def) {
					t.Errorf("line %d splits the default clause: %q%s", i, line, dump(block))
				}
			}
		})
	}
	// The exact-boundary line consumes the whole budget, not a byte over.
	block := renderRows(Row{Name: "-limit", Desc: filler(room) + "\n" + filler(boundary), Def: defClause})
	lines := blockLines(block)
	if len(lines) != 2 {
		t.Fatalf("want 2 lines, got %d%s", len(lines), dump(block))
	}
	if len(lines[1]) != TextWidth {
		t.Errorf("boundary line is %d bytes, want exactly TextWidth %d%s", len(lines[1]), TextWidth, dump(block))
	}
	if lines[1] != pad(DescColumn)+filler(boundary)+" "+defClause {
		t.Errorf("boundary line = %q%s", lines[1], dump(block))
	}
	// A row with only a Def and an over-wide name still puts the clause at the column.
	block = renderRows(Row{Name: strings.Repeat("z", NameWidth+1), Def: defClause})
	lines = blockLines(block)
	if len(lines) != 2 || lines[1] != pad(DescColumn)+defClause {
		t.Errorf("over-wide name with only a Def = %q, want the name then the clause at DescColumn%s", lines, dump(block))
	}
}

func TestRowIndentShiftsNameCellAndHangingIndentTogether(t *testing.T) {
	const extra = 4
	row := Row{Name: "-sub-flag", Desc: longDesc, Indent: extra}
	block := renderRows(row)
	lines := blockLines(block)
	if len(lines) < 3 {
		t.Fatalf("want a wrapped block of at least 3 lines, got %d%s", len(lines), dump(block))
	}
	wantNameCol, wantTextCol := Indent+extra, rowCol(extra)
	if !strings.HasPrefix(lines[0], pad(wantNameCol)+"-sub-flag") {
		t.Errorf("name cell not at Indent+Row.Indent == %d: %q%s", wantNameCol, lines[0], dump(block))
	}
	for i, line := range lines {
		from := 0
		if i == 0 {
			from = wantNameCol + len(row.Name)
		}
		if got := firstByteAfter(line, from); got != wantTextCol {
			t.Errorf("line %d text at column %d, want DescColumn+Row.Indent == %d%s", i, got, wantTextCol, dump(block))
		}
		if len(line) > TextWidth {
			t.Errorf("line %d is %d bytes, over TextWidth %d%s", i, len(line), TextWidth, dump(block))
		}
	}
	if got := wantTextCol - wantNameCol; got != DescColumn-Indent {
		t.Errorf("gap from name cell to text is %d columns, want the unindented gap %d: the two must shift by the same amount%s",
			got, DescColumn-Indent, dump(block))
	}
	// A row that does not wrap must come out byte-identical apart from `extra`
	// leading spaces on EVERY line, name line and continuation alike. A wrapping
	// row is not comparable line for line: Row.Indent also narrows its wrap budget
	// to TextWidth-descCol, which is what keeps an indented row inside TextWidth.
	const plain = "alpha segment\nbeta segment"
	base := blockLines(renderRows(Row{Name: "-sub-flag", Desc: plain}))
	shifted := blockLines(renderRows(Row{Name: "-sub-flag", Desc: plain, Indent: extra}))
	if len(base) != 2 || len(shifted) != 2 {
		t.Fatalf("want 2 lines for the unindented and indented form, got %d and %d%s",
			len(base), len(shifted), dump(block))
	}
	for i := range base {
		if shifted[i] != pad(extra)+base[i] {
			t.Errorf("line %d is not the unindented line shifted by exactly %d columns:\n got %q\nwant %q%s",
				i, extra, shifted[i], pad(extra)+base[i], dump(block))
		}
	}
}

func TestWriteRowsNameOnlyHasNoPadding(t *testing.T) {
	block := renderRows(Row{Name: "late recover [<verb>]"})
	lines := blockLines(block)
	if len(lines) != 1 {
		t.Fatalf("want the name line alone, got %d lines%s", len(lines), dump(block))
	}
	if lines[0] != pad(Indent)+"late recover [<verb>]" {
		t.Errorf("name-only row = %q, want %q with no trailing padding%s",
			lines[0], pad(Indent)+"late recover [<verb>]", dump(block))
	}
	if strings.TrimRight(lines[0], " ") != lines[0] {
		t.Errorf("name-only row is padded: %q%s", lines[0], dump(block))
	}
}

func TestWriteRowsHardBreaksInDesc(t *testing.T) {
	tests := []struct {
		name string
		desc string
		want []string
	}{
		{"two segments", "alpha segment\nbeta segment", []string{"alpha segment", "beta segment"}},
		{"empty segment adds no blank line", "alpha\n\nbeta", []string{"alpha", "beta"}},
		{"trailing newline adds no blank line", "alpha\n", []string{"alpha"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			block := renderRows(Row{Name: "-note", Desc: tt.desc})
			lines := blockLines(block)
			if len(lines) != len(tt.want) {
				t.Fatalf("want %d lines, got %d%s", len(tt.want), len(lines), dump(block))
			}
			for i, line := range lines {
				from := 0
				if i == 0 {
					from = Indent + len("-note")
				}
				if got := firstByteAfter(line, from); got != DescColumn {
					t.Errorf("line %d text at column %d, want DescColumn %d%s", i, got, DescColumn, dump(block))
				}
				if text := line[DescColumn:]; text != tt.want[i] {
					t.Errorf("line %d = %q, want %q%s", i, text, tt.want[i], dump(block))
				}
			}
		})
	}
}

func TestWriteParagraphWrapsAtTextWidthAtIndent(t *testing.T) {
	prose := "A group note is one unwrapped paragraph that the renderer breaks to the " +
		"shared text budget, so a continuation line can never take the shape of a " +
		"flag row no matter how the source string happens to be written by hand."
	tests := []struct {
		name string
		text string
	}{
		{"prose", prose},
		{"filler that must consume the whole budget", filler(3 * (TextWidth - Indent))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			block := renderParagraph(tt.text)
			lines := blockLines(block)
			if len(lines) < 2 {
				t.Fatalf("want the paragraph wrapped onto several lines, got %d%s", len(lines), dump(block))
			}
			longest := 0
			for i, line := range lines {
				if got := firstByteAfter(line, 0); got != Indent {
					t.Errorf("line %d starts at column %d, want Indent %d%s", i, got, Indent, dump(block))
				}
				if len(line) > TextWidth {
					t.Errorf("line %d is %d bytes, over TextWidth %d%s", i, len(line), TextWidth, dump(block))
				}
				if len(line) > longest {
					longest = len(line)
				}
			}
			if longest < TextWidth-4 {
				t.Errorf("longest line is %d bytes, so the paragraph is not being wrapped at TextWidth %d%s",
					longest, TextWidth, dump(block))
			}
			texts := make([]string, 0, len(lines))
			for _, line := range lines {
				texts = append(texts, line[Indent:])
			}
			if got, want := strings.Join(texts, " "), strings.Join(strings.Fields(tt.text), " "); got != want {
				t.Errorf("wrapping changed the prose:\n got %q\nwant %q%s", got, want, dump(block))
			}
			assertGreedy(t, texts, TextWidth-Indent, block)
		})
	}
	if got := renderParagraph(""); got != "" {
		t.Errorf("WriteParagraph(\"\") = %q, want no output%s", got, dump(got))
	}
}

func TestNoLineHasATabOrTrailingSpace(t *testing.T) {
	block := renderRows(
		Row{Name: "-theme string", Desc: "Colour theme name."},
		Row{Name: "-i-promise-i-have-backups-and-will-not-file-issues", Desc: longDesc},
		Row{Name: "-max-async-subagents", Def: defClause},
		Row{Name: "-sub", Desc: longDesc, Indent: 4},
		Row{Name: "-bare"},
		Row{Name: "-bare-with-trailing-space "},
		Row{Name: "-hard", Desc: "alpha\n\nbeta\n"},
		Row{Name: strings.Repeat("q", NameWidth+1), Desc: longDesc, Def: defClause},
	)
	if strings.Contains(block, "\t") {
		t.Errorf("rendered block contains a TAB%s", dump(block))
	}
	lines := blockLines(block)
	if len(lines) == 0 {
		t.Fatalf("rendered nothing")
	}
	for i, line := range lines {
		if strings.HasSuffix(line, " ") {
			t.Errorf("line %d ends with a space: %q%s", i, line, dump(block))
		}
		if line == "" {
			t.Errorf("line %d is blank%s", i, dump(block))
		}
	}
	if strings.Join(lines, "\n")+"\n" != block {
		t.Errorf("every line must be newline-terminated%s", dump(block))
	}
	if got := renderParagraph(""); got != "" {
		t.Errorf("empty paragraph emitted %q%s", got, dump(got))
	}
}
