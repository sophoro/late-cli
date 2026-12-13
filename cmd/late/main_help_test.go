package main

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"late/internal/helptext"
)

// This file pins the `late session` and `late worktree` usage blocks and the help
// dispatch of the two handlers. Every case calls a handler function directly with
// an -h-style argument, never main(): handleWorktreeCommand and
// handleSessionCommand are the whole surface under test, and a case that let one
// of them fall through would start the interactive TUI inside the test binary
// instead of failing.
//
// Every helper here is prefixed sessionHelp/worktreeHelp because package main's
// test files already own pad (replay_shadow_test.go), summaryColumn
// (config_cmd_test.go), commandSummaryColumn/lineHasPrefix (help_test.go,
// recover_project_test.go) and friends: a colliding package-level name breaks the
// whole test binary rather than just this file.

// sessionHelpCapture runs fn with os.Stdout swapped for the write end of a pipe
// and returns everything fn printed. Both usage helpers print through fmt.Println
// and helptext.WriteRows against the os.Stdout variable, so the swap has to be of
// the variable itself. The restore is deferred as well as done inline: inline
// because the reader goroutine only finishes once the write end is closed, and
// deferred because a t.Fatal inside fn must not leave the test process printing
// into a pipe nobody drains.
func sessionHelpCapture(t *testing.T, fn func()) string {
	t.Helper()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	saved := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = saved }()

	done := make(chan string, 1)
	go func() {
		var b strings.Builder
		buf := make([]byte, 4096)
		for {
			n, readErr := r.Read(buf)
			b.Write(buf[:n])
			if readErr != nil {
				break
			}
		}
		done <- b.String()
	}()

	fn()
	os.Stdout = saved
	w.Close()
	out := <-done
	r.Close()
	return out
}

// sessionHelpCheckUsage pins the geometry of one two-column usage block as
// rendered by helptext.WriteRows: the header, the blank line and "Commands:",
// then exactly the rows given, each with its description starting at exactly
// helptext.DescColumn — computed from the exported consts, never a literal width —
// and each wrapped continuation line hanging at that same column. The words of a
// row must survive the wrap intact: Wrap breaks only between whitespace-separated
// tokens, so joining the pieces of a row back together with single spaces must
// reproduce its Desc.
//
// It also pins the three renderer-wide rules over the whole block: no TAB
// anywhere (a TAB would put every description at the reader's tab stop, which is
// the bug helptext exists to kill), no line longer than helptext.TextWidth, and no
// line ending with a space (writeLine right-trims).
//
// It returns, per row, the number of lines that row was rendered onto, so a caller
// can pin that a long description really did wrap: a row that silently stopped
// wrapping is invisible to every other check here.
func sessionHelpCheckUsage(t *testing.T, out, header string, rows []helptext.Row) []int {
	t.Helper()

	if strings.ContainsRune(out, '\t') {
		t.Errorf("usage block contains a TAB; every gap must be spaces:\n%s", out)
	}
	if out == "" || !strings.HasSuffix(out, "\n") {
		t.Errorf("usage block must end with a newline, got %q", out)
	}

	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	for i, line := range lines {
		if len(line) > helptext.TextWidth {
			t.Errorf("line %d is %d bytes, longer than helptext.TextWidth = %d:\n%q", i+1, len(line), helptext.TextWidth, line)
		}
		if strings.HasSuffix(line, " ") {
			t.Errorf("line %d ends with a space (the renderer right-trims every line): %q", i+1, line)
		}
	}

	if len(lines) < 3 || lines[0] != header || lines[1] != "" || lines[2] != "Commands:" {
		t.Fatalf("usage block does not open with %q, a blank line and \"Commands:\":\n%s", header, out)
	}

	indent := strings.Repeat(" ", helptext.Indent)
	hang := strings.Repeat(" ", helptext.DescColumn)
	body := lines[3:]
	counts := make([]int, len(rows))

	for i, row := range rows {
		if len(body) == 0 {
			t.Fatalf("row %q is missing from the usage block:\n%s", row.Name, out)
		}
		first := body[0]
		body = body[1:]
		nameCell := indent + row.Name
		if !strings.HasPrefix(first, nameCell) {
			t.Fatalf("row %d of the block is %q, want the row for %q:\n%s", i+1, first, row.Name, out)
		}

		var text []string
		if len(row.Name) > helptext.NameWidth {
			// A name cell wider than NameWidth owns its line and pushes its
			// description to the next line at the same column. That is the
			// renderer's documented fallback, not a misalignment, so it is
			// checked by the same rule as every short row rather than skipped.
			if first != nameCell {
				t.Errorf("row %q is %d bytes, over helptext.NameWidth = %d, so it must own its line, but text follows it there: %q",
					row.Name, len(row.Name), helptext.NameWidth, first)
			}
		} else {
			rest := first[len(nameCell):]
			if strings.TrimLeft(rest, " ") == "" {
				t.Fatalf("row %q has no description: %q", row.Name, first)
			}
			lead := len(rest) - len(strings.TrimLeft(rest, " "))
			if col := len(nameCell) + lead; col != helptext.DescColumn {
				t.Errorf("row %q: description starts at column %d, want helptext.DescColumn = %d (Indent %d + NameWidth %d + Gap %d): %q",
					row.Name, col, helptext.DescColumn, helptext.Indent, helptext.NameWidth, helptext.Gap, first)
			}
			text = append(text, rest[lead:])
		}

		for len(body) > 0 && strings.HasPrefix(body[0], hang) && len(body[0]) > helptext.DescColumn {
			text = append(text, body[0][helptext.DescColumn:])
			body = body[1:]
		}
		counts[i] = len(text)

		if got, want := strings.Join(text, " "), strings.Join(strings.Fields(row.Desc), " "); got != want {
			t.Errorf("row %q renders %q, want %q", row.Name, got, want)
		}
	}

	for _, line := range body {
		lead := len(line) - len(strings.TrimLeft(line, " "))
		t.Errorf("line %q belongs to no row: its text starts at column %d, want either column 0 (prose) or helptext.DescColumn = %d (a wrapped row)",
			line, lead, helptext.DescColumn)
	}
	return counts
}

// worktreeHelpRowLines returns the table lines of a usage block: the lines whose
// name cell sits at helptext.Indent. The header, the blank line, "Commands:" and
// the "Unknown worktree command:" line all start at column 0, and a wrapped
// continuation line starts at helptext.DescColumn, so line[helptext.Indent] != ' '
// selects name lines and nothing else.
func worktreeHelpRowLines(out string) []string {
	indent := strings.Repeat(" ", helptext.Indent)
	var rowLines []string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, indent) && len(line) > helptext.Indent && line[helptext.Indent] != ' ' {
			rowLines = append(rowLines, line)
		}
	}
	return rowLines
}

// worktreeHelpRenderedRows renders rows straight through helptext.WriteRows — the
// one renderer the handler is supposed to call — and returns the same shape
// worktreeHelpRowLines extracts, so a captured block's name lines can be compared
// against the shared table byte for byte. This is what catches a hand-padded copy
// of the table: its name lines differ in padding even when the words match.
func worktreeHelpRenderedRows(rows []helptext.Row) []string {
	var b bytes.Buffer
	helptext.WriteRows(&b, rows)
	return worktreeHelpRowLines(b.String())
}

// TestSessionHelpUsageLayout pins the `late session` usage block as the user gets
// it from `late session -h`: the header pair, all three verbs, each description at
// helptext.DescColumn, and no TAB / over-long / trailing-space line anywhere.
func TestSessionHelpUsageLayout(t *testing.T) {
	out := sessionHelpCapture(t, func() { handleSessionCommand([]string{"-h"}) })

	counts := sessionHelpCheckUsage(t, out,
		"Usage: late session <list|load|delete> [args...]", sessionHelpRows)

	for i, row := range sessionHelpRows {
		if counts[i] < 1 {
			t.Errorf("row %q rendered no text", row.Name)
		}
	}
}

// TestWorktreeHelpUsageLayout pins the `late worktree` usage block, and pins the
// one row that cannot fit: `create <path> [branch]`'s description is wider than
// TextWidth - DescColumn, so it must WRAP onto a continuation line that hangs at
// the same helptext.DescColumn. Excluding that row would leave the one interesting
// alignment case in the table untested.
func TestWorktreeHelpUsageLayout(t *testing.T) {
	out := sessionHelpCapture(t, func() { handleWorktreeCommand([]string{"-h"}) })

	counts := sessionHelpCheckUsage(t, out,
		"Usage: late worktree <command> [args...]", worktreeHelpRows)

	if len(counts) != len(worktreeHelpRows) {
		t.Fatalf("got %d row counts for %d rows", len(counts), len(worktreeHelpRows))
	}
	createIdx := -1
	for i, row := range worktreeHelpRows {
		if row.Name == "create <path> [branch]" {
			createIdx = i
		}
	}
	if createIdx < 0 {
		t.Fatalf("worktreeHelpRows has no `create <path> [branch]` row to pin the wrap on")
	}
	if counts[createIdx] < 2 {
		t.Errorf("`create <path> [branch]` rendered onto %d line(s); its description is %d bytes and only fits %d, so it must wrap onto a continuation line hanging at helptext.DescColumn = %d:\n%s",
			counts[createIdx], len(worktreeHelpRows[createIdx].Desc), helptext.TextWidth-helptext.DescColumn, helptext.DescColumn, out)
	}
}

// TestWorktreeHelpCommandReportsHandled is the regression guard for the real bug.
// handleWorktreeCommand's bool means "handled", and main() returns on it; an
// explicit help request used to fall to the default case and return false, so
// `late worktree -h` printed the usage block and then started the interactive TUI.
func TestWorktreeHelpCommandReportsHandled(t *testing.T) {
	for _, arg := range []string{"-h", "--help", "help"} {
		handled := false
		out := sessionHelpCapture(t, func() { handled = handleWorktreeCommand([]string{arg}) })
		if !handled {
			t.Errorf("handleWorktreeCommand(%q) = false; the dispatcher would fall through and start the TUI", arg)
		}
		if !strings.Contains(out, "Usage: late worktree <command> [args...]") {
			t.Errorf("handleWorktreeCommand(%q) printed no usage block:\n%s", arg, out)
		}
	}
}

// TestSessionHelpCommandExits is the session-side sibling: an explicit help
// request is an answer, not an unknown verb, so it must report ShouldExit and let
// main() return before the TUI is built.
func TestSessionHelpCommandExits(t *testing.T) {
	for _, arg := range []string{"-h", "--help", "help"} {
		var got sessionCommandResult
		out := sessionHelpCapture(t, func() { got = handleSessionCommand([]string{arg}) })
		if !got.ShouldExit {
			t.Errorf("handleSessionCommand(%q).ShouldExit = false; main() would carry on into the TUI", arg)
		}
		if got.HistoryPath != "" || got.Meta != nil {
			t.Errorf("handleSessionCommand(%q) resumed a session: %+v", arg, got)
		}
		if !strings.Contains(out, "Usage: late session <list|load|delete> [args...]") {
			t.Errorf("handleSessionCommand(%q) printed no usage block:\n%s", arg, out)
		}
	}
}

// TestWorktreeHelpUsageHasOneSource pins that every `late worktree` usage surface
// renders the SAME verb rows: the no-args block, the unknown-command block and
// `late worktree -h` each contain exactly the name lines helptext.WriteRows
// produces from worktreeHelpRows. They were three duplicated literals once, one of
// them misaligned, and a padded copy differs in whitespace even when its words
// match.
func TestWorktreeHelpUsageHasOneSource(t *testing.T) {
	want := worktreeHelpRenderedRows(worktreeHelpRows)
	if len(want) != len(worktreeHelpRows) {
		t.Fatalf("the shared table renders %d name lines, want %d", len(want), len(worktreeHelpRows))
	}

	noArgs := sessionHelpCapture(t, func() { handleWorktreeCommand(nil) })
	unknown := sessionHelpCapture(t, func() { handleWorktreeCommand([]string{"frobnicate"}) })
	help := sessionHelpCapture(t, func() { handleWorktreeCommand([]string{"-h"}) })

	for name, out := range map[string]string{"no-args": noArgs, "unknown-command": unknown, "-h": help} {
		got := worktreeHelpRowLines(out)
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("`late worktree` %s verb rows are:\n%s\nwant:\n%s", name, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}

	// The unknown-command line is the only difference between the second block and
	// the first, so a duplicated table cannot hide behind matching row counts.
	if !strings.Contains(unknown, "Unknown worktree command: frobnicate") {
		t.Errorf("unknown verb printed no complaint:\n%s", unknown)
	}

	// Bare `late worktree` deliberately still returns false: it prints the usage
	// block and falls through to the TUI. That is existing intended behaviour, and
	// it is pinned here so nobody changes it while "fixing" the -h case above.
	if handled := sessionHelpCaptureBool(t, func() bool { return handleWorktreeCommand(nil) }); handled {
		t.Error("bare `late worktree` reported handled; the no-args fall-through is existing behaviour and must stay")
	}
}

// sessionHelpCaptureBool runs a handler that returns a bool, capturing the stdout
// it prints so a failing assertion can quote it.
func sessionHelpCaptureBool(t *testing.T, fn func() bool) bool {
	t.Helper()
	handled := false
	out := sessionHelpCapture(t, func() { handled = fn() })
	if out == "" {
		t.Errorf("the handler printed nothing to stdout")
	}
	return handled
}
