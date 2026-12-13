// Package helptext is the single source of CLI help alignment for the whole
// binary: one two-column row renderer plus one prose wrapper, used by the root
// -h block, by every subcommand's usage block, and by internal/plugin.
//
// It exists because the renderer it replaces, flag.PrintDefaults, writes a
// literal TAB before each description and never wraps: where a description
// began depended on the reader's tab stop, and a long usage string came out as
// one 484-character line. The tables that were hand-padded instead (the
// Commands: block, the config verb list, each subcommand's usage) used four
// different column widths and drifted, because nothing computed them. Here the
// column is one const and every gap is spaces, so all surfaces agree by
// construction instead of by a hand-counted literal.
package helptext

import (
	"fmt"
	"io"
	"strings"
)

// Geometry of the two-column layout. There is exactly one description column
// for every help surface in the binary: a row whose name cell fits NameWidth
// puts its text at that row's description column, and a row whose name cell
// does not fit puts the name on its own line and its text at the same column
// too — the column never moves, which is the whole point.
const (
	Indent     = 2                        // every row line
	NameWidth  = 34                       // widest name cell that still shares a line with its text
	Gap        = 2                        // minimum spaces between name cell and text
	DescColumn = Indent + NameWidth + Gap // 38 - the ONE description column
	TextWidth  = 100                      // total line budget for wrapped text
)

// NameWidth is 34 because that is the longest name cell in any table this
// renders: "config add-model --url U --model M" is 34 characters and
// "-compaction-setup-project-config" is 33. Exactly one root flag is longer
// ("-i-promise-i-have-backups-and-will-not-file-issues") and takes the
// documented next-line fallback rather than pushing every other row's text out
// by 16 columns.
//
// Widths are measured in bytes, not display cells: every name cell and usage
// string fed here is authored as ASCII, so byte length is what keeps the
// padding arithmetic and a caller's column assertion identical.

// Row is one entry of a help table.
type Row struct {
	Name   string // name cell, rendered verbatim
	Desc   string // one paragraph; "\n" is a hard break
	Def    string // optional trailing clause kept unbroken, e.g. "(default 500)"
	Indent int    // extra indent beyond Indent, for sub-lists (0 = normal)
}

// WriteRows renders rows at Indent (plus Row.Indent, which shifts the name
// cell and the hanging indent together so a sub-list stays a column), with each
// row's text starting at that row's description column and each continuation
// line hanging at the same column. Hard newlines in Row.Desc each start a new
// line at the description column. A row with neither Desc nor Def is the name
// line alone, unpadded. Every emitted line is right-trimmed and
// newline-terminated and no TAB is emitted, so help output can be diffed,
// grepped for trailing whitespace, and asserted column-wise.
func WriteRows(w io.Writer, rows []Row) {
	for _, r := range rows {
		indent := Indent + r.Indent
		col := indent + NameWidth + Gap

		lines := appendDef(Wrap(r.Desc, TextWidth-col), r.Def, col)
		name := spaces(indent) + r.Name
		if len(lines) == 0 {
			writeLine(w, name)
			continue
		}
		// A name cell wider than NameWidth takes the line for itself: it must
		// not push its own text to a column nobody else uses, and must not
		// shift the column for the rows beside it.
		if len(r.Name) > NameWidth {
			writeLine(w, name)
			for _, line := range lines {
				writeLine(w, spaces(col)+line)
			}
			continue
		}
		writeLine(w, name+spaces(col-indent-len(r.Name))+lines[0])
		for _, line := range lines[1:] {
			writeLine(w, spaces(col)+line)
		}
	}
}

// WriteParagraph renders prose — a group note, a closing rule — at Indent,
// wrapped to TextWidth. Prose goes through here instead of being pre-wrapped
// inside a string literal because a hand-wrapped note line that happened to
// begin with "-name" was byte-identical to a flag row: wrapping is the
// renderer's job, so a note cannot take that shape.
func WriteParagraph(w io.Writer, text string) {
	for _, line := range Wrap(text, TextWidth-Indent) {
		writeLine(w, spaces(Indent)+line)
	}
}

// Wrap breaks text into lines of at most width bytes. A "\n" is a hard break:
// each segment between newlines is wrapped on its own and starts a new output
// line. Within a segment the only break points are runs of whitespace, filled
// greedily. A token is never split — a token wider than width is emitted
// intact on its own line, which is what keeps a long URL and the
// "[[elided …]]" pointer example from being mangled. Input holding no tokens at
// all (including "") yields no lines, so a trailing newline in a Desc can never
// add a stray blank line to a table; width <= 0 degenerates to one token per
// line instead of looping.
func Wrap(text string, width int) []string {
	var lines []string
	for _, para := range strings.Split(text, "\n") {
		var cur string
		for _, tok := range strings.Fields(para) {
			switch {
			case cur == "":
				cur = tok
			case len(cur)+1+len(tok) <= width:
				cur += " " + tok
			default:
				lines = append(lines, cur)
				cur = tok
			}
		}
		if cur != "" {
			lines = append(lines, cur)
		}
	}
	return lines
}

// appendDef attaches a trailing default clause without breaking it: onto the
// last text line when the finished line still fits TextWidth, otherwise onto a
// line of its own at col. Splitting "(default 500)" across two lines would
// advertise a default that reads as prose. lines is the caller's fresh Wrap
// result, so replacing its last element in place is safe.
func appendDef(lines []string, def string, col int) []string {
	if def == "" {
		return lines
	}
	if len(lines) == 0 {
		return []string{def}
	}
	last := lines[len(lines)-1]
	if col+len(last)+1+len(def) <= TextWidth {
		lines[len(lines)-1] = last + " " + def
		return lines
	}
	return append(lines, def)
}

// writeLine right-trims so that no help surface can end a line with a space,
// and always terminates with "\n": these writers are raw streams, and an
// unterminated tail would merge into whatever the caller prints next.
func writeLine(w io.Writer, line string) {
	fmt.Fprintln(w, strings.TrimRight(line, " "))
}

// spaces clamps a negative count: padding here is derived from consts minus a
// name length, so a future change to NameWidth or Gap must not be able to panic
// the help renderer.
func spaces(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat(" ", n)
}
