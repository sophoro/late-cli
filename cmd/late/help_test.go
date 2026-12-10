package main

import (
	"bytes"
	"flag"
	"strings"
	"testing"
)

// newHelpTestFlagSet mirrors main()'s root flag registrations (names and
// kinds only) on an isolated FlagSet so rendering can be tested without
// running main().
func newHelpTestFlagSet(t *testing.T) *flag.FlagSet {
	t.Helper()
	fs := flag.NewFlagSet("help-test", flag.ContinueOnError)
	bools := []string{
		"help", "version", "continue", "continue-project", "recover", "show-cwd", "inject-cwd", "gemma-thinking",
		"suppress-thinking-words", "save-subagent-histories", "enable-sqz", "project-memory",
		"ask-for-user-approval", "i-promise-i-have-backups-and-will-not-file-issues",
		"enable-images",
		"use-tools", "enable-bash", "enable-subagents", "check-compaction",
		"compaction-setup", "compaction-assess", "compaction-assess-json",
		"compaction-setup-apply", "compaction-setup-project-config",
	}
	for _, name := range bools {
		def := name == "use-tools" || name == "enable-bash" || name == "enable-subagents"
		fs.Bool(name, def, "usage of "+name)
	}
	strs := []string{"system-prompt", "system-prompt-file", "append-system-prompt", "theme", "prompt", "logit-bias", "subagent-logit-bias", "compaction-mode", "replay-shadow", "calibrate-samples"}
	for _, name := range strs {
		fs.String(name, "", "usage of "+name)
	}
	fs.Bool("calibrate-compaction", false, "usage of calibrate-compaction")
	fs.Bool("calibrate-curve", false, "usage of calibrate-curve")
	fs.Float64("calibrate-max-loss", 0.1, "usage of calibrate-max-loss")
	fs.Int("calibrate-min-used", 10, "usage of calibrate-min-used")
	fs.Int("subagent-max-turns", 500, "usage of subagent-max-turns")
	fs.Int("max-stream-retries", 100, "usage of max-stream-retries")
	fs.Float64("compaction-threshold", 0.35, "usage of compaction-threshold")
	fs.Int("loop-threshold", 5, "usage of loop-threshold")
	fs.Int("max-async-subagents", 0, "usage of max-async-subagents")
	return fs
}

// countRenderedFlagLines counts output lines that render the flag `name`:
// a line starting with "  -" whose flag-name token (up to the first space
// or tab) equals name exactly. Token-boundary matching keeps "-system-prompt"
// from being miscounted against the "-system-prompt-file" line, which a
// plain substring count ("  -"+name) would wrongly attribute to both.
func countRenderedFlagLines(out, name string) int {
	n := 0
	for _, line := range strings.Split(out, "\n") {
		rest, ok := strings.CutPrefix(line, "  -")
		if !ok {
			continue
		}
		if i := strings.IndexAny(rest, " \t"); i >= 0 {
			rest = rest[:i]
		}
		if rest == name {
			n++
		}
	}
	return n
}

// renderedFlagIndex returns the byte offset of the line that renders flag
// `name` within out, or -1 when no line does. It matches the flag-name token
// the way countRenderedFlagLines does, so offsets taken from one block can be
// compared to each other to assert render ORDER inside that block.
func renderedFlagIndex(out, name string) int {
	offset := 0
	for _, line := range strings.Split(out, "\n") {
		if rest, ok := strings.CutPrefix(line, "  -"); ok {
			tok := rest
			if i := strings.IndexAny(tok, " \t"); i >= 0 {
				tok = tok[:i]
			}
			if tok == name {
				return offset
			}
		}
		offset += len(line) + 1
	}
	return -1
}

// groupBlock returns the slice of out that belongs to the flag group `heading`:
// everything after that heading line up to the next group heading (in
// flagGroups order) or the "Other:" fallback, whichever comes first. Assertions
// made against a block cannot be satisfied by a flag that rendered in a
// different group — which is exactly what a group-placement regression looks
// like.
func groupBlock(t *testing.T, out, heading string) string {
	t.Helper()
	start := strings.Index(out, heading+":")
	if start < 0 {
		t.Fatalf("missing heading %q in output:\n%s", heading, out)
	}
	start += len(heading) + 1
	end := len(out)
	markers := []string{"Other:"}
	for _, g := range flagGroups {
		markers = append(markers, g.heading+":")
	}
	for _, marker := range markers {
		if i := strings.Index(out[start:], marker); i >= 0 && start+i < end {
			end = start + i
		}
	}
	return out[start:end]
}

// commandSummaryColumn returns the column at which the description starts on
// the Commands-block line that begins with cmd, and whether such a line
// exists. Local to this file so the help assertions do not depend on another
// subcommand's test helper.
func commandSummaryColumn(output, cmd string) (int, bool) {
	for _, line := range strings.Split(output, "\n") {
		if !strings.HasPrefix(line, "  "+cmd) {
			continue
		}
		rest := line[len(cmd)+2:]
		return len(line) - len(strings.TrimLeft(rest, " ")), true
	}
	return 0, false
}

func TestWriteGroupedFlagsCoversAllGroupedFlagsOnce(t *testing.T) {
	var buf bytes.Buffer
	writeGroupedFlags(&buf, newHelpTestFlagSet(t))
	out := buf.String()
	for _, g := range flagGroups {
		for _, name := range g.flags {
			if n := countRenderedFlagLines(out, name); n != 1 {
				t.Errorf("flag -%s rendered %d times, want exactly 1", name, n)
			}
		}
	}
	// Headings appear, in the declared order.
	last := -1
	for _, g := range flagGroups {
		idx := strings.Index(out, g.heading+":")
		if idx < 0 {
			t.Fatalf("missing heading %q in output:\n%s", g.heading, out)
		}
		if idx < last {
			t.Errorf("heading %q appears out of order", g.heading)
		}
		last = idx
	}
	if strings.Contains(out, "Other:") {
		t.Errorf("all grouped flags were listed, unexpected Other section:\n%s", out)
	}
	// Boolean flags must not render a value name; string flags render "string".
	if !strings.Contains(out, "  -enable-bash\n") {
		t.Errorf("bool flag should render with no value name:\n%s", out)
	}
	if !strings.Contains(out, "  -system-prompt string") {
		t.Errorf("string flag should render with 'string' value name:\n%s", out)
	}
	if !strings.Contains(out, "(default 500)") {
		t.Errorf("expected '(default 500)' for subagent-max-turns:\n%s", out)
	}
}

// TestWriteGroupedFlagsShowsTrueDefaultsWhenMutated guards the grouped-help
// default rendering: flag values mutated before -h (e.g. `late
// -show-cwd=false -h`) must not change what the help advertises. Defaults are
// rendered from the DefValue captured at registration in the source FlagSet —
// which parsing never touches — so a render after mutation must be
// byte-identical to an unmutated render of the same flags.
func TestWriteGroupedFlagsShowsTrueDefaultsWhenMutated(t *testing.T) {
	newTestFlagSet := func() *flag.FlagSet {
		fs := newHelpTestFlagSet(t)
		// Extra ungrouped flag so the Other: section is exercised too.
		fs.String("zzz-future-flag", "", "usage of zzz-future-flag")
		return fs
	}

	var baseline bytes.Buffer
	writeGroupedFlags(&baseline, newTestFlagSet())

	// Mirror production order: values are parsed (mutated) before -h renders.
	fs := newTestFlagSet()
	for _, m := range []struct{ name, value string }{
		{"use-tools", "false"},       // test default true
		{"show-cwd", "true"},         // test default false
		{"subagent-max-turns", "1"},  // test default 500
		{"theme", "gruvbox"},         // test default ""
		{"zzz-future-flag", "later"}, // renders under Other:
	} {
		if err := fs.Set(m.name, m.value); err != nil {
			t.Fatalf("Set(%s, %s): %v", m.name, m.value, err)
		}
	}

	var mutated bytes.Buffer
	writeGroupedFlags(&mutated, fs)

	if got, want := mutated.String(), baseline.String(); got != want {
		t.Fatalf("help rendered after mutating flag values must equal the unmutated render\n--- mutated ---\n%s\n--- unmutated ---\n%s", got, want)
	}

	out := mutated.String()
	// True non-zero defaults must survive the mutation; usage strings are
	// "usage of <name>", so each pattern matches exactly one flag's line.
	for _, want := range []string{
		"\tusage of use-tools (default true)\n",
		"\tusage of subagent-max-turns (default 500)\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("mutated render missing %q:\n%s", want, out)
		}
	}
	// Flags whose true default is the zero value must still render none.
	for _, want := range []string{
		"\tusage of show-cwd\n",
		"\tusage of theme\n",
		"\tusage of zzz-future-flag\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("mutated render missing %q:\n%s", want, out)
		}
	}
	// Parsed values must not leak in as advertised defaults ("(default 1)"
	// cannot false-match "(default 100)" because of the closing paren).
	for _, banned := range []string{"(default \"gruvbox\")", "(default \"later\")", "(default 1)"} {
		if strings.Contains(out, banned) {
			t.Errorf("mutated render advertises a parsed value as a default (%s):\n%s", banned, out)
		}
	}
}

func TestWriteGroupedFlagsUncategorizedFallToOther(t *testing.T) {
	fs := newHelpTestFlagSet(t)
	fs.String("zzz-future-flag", "", "a flag added later and not yet grouped")
	var buf bytes.Buffer
	writeGroupedFlags(&buf, fs)
	out := buf.String()
	if !strings.Contains(out, "Other:") || !strings.Contains(out, "  -zzz-future-flag") {
		t.Fatalf("ungrouped flag must still be rendered under Other:\n%s", out)
	}
}

func TestWriteHelpSections(t *testing.T) {
	var buf bytes.Buffer
	writeHelp(&buf, newHelpTestFlagSet(t))
	out := buf.String()
	for _, want := range []string{
		"Usage:", "Commands:", "Flags:",
		"session list [-v]", "session load <id>", "session delete <id>",
		"plugin list | ls", "plugin install | i", "plugin remove | rm | uninstall",
		"plugin update [<name>]", "worktree create <path> [branch]", "worktree active",
		"  late recover", "  late project",
		"ask-for-user-approval",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("writeHelp output missing %q", want)
		}
	}
}

// TestWriteHelp_ShowsPermissionModeNote guards the Supervision & safety note:
// the three mutually exclusive permission flags are grouped together with a
// note explaining that the default (ask-for-user-approval) can be overridden
// via the permission-mode entry in late's config.json.
func TestWriteHelp_ShowsPermissionModeNote(t *testing.T) {
	var buf bytes.Buffer
	writeHelp(&buf, newHelpTestFlagSet(t))
	out := buf.String()
	for _, want := range []string{
		"-ask-for-user-approval",
		"mutually exclusive",
		"permission-mode",
		"config.json",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("writeHelp output missing %q", want)
		}
	}
}

// TestWriteHelp_PlacesRecoveryFlagsInTheirGroups guards the group placement of
// the two flags added with the crash-recovery surface: -recover is a resume
// mode, so it renders in "Session & startup" immediately after
// -continue-project; -project-memory is a capability switch, so it renders in
// "Tools" after -enable-sqz. A flag registered but absent from the group table
// still renders, under "Other:", so the whole render must carry no "Other:"
// section — that section is the symptom this test catches.
func TestWriteHelp_PlacesRecoveryFlagsInTheirGroups(t *testing.T) {
	var buf bytes.Buffer
	writeHelp(&buf, newHelpTestFlagSet(t))
	out := buf.String()

	if strings.Contains(out, "Other:") {
		t.Errorf("every flag in the mirror must render inside its group; unexpected Other section:\n%s", out)
	}

	session := groupBlock(t, out, "Session & startup")
	tools := groupBlock(t, out, "Tools")

	for _, tc := range []struct {
		heading string
		block   string
		name    string
		after   string
	}{
		{"Session & startup", session, "recover", "continue-project"},
		{"Tools", tools, "project-memory", "enable-sqz"},
	} {
		if n := countRenderedFlagLines(out, tc.name); n != 1 {
			t.Errorf("flag -%s rendered %d times, want exactly 1", tc.name, n)
		}
		idx := renderedFlagIndex(tc.block, tc.name)
		if idx < 0 {
			t.Fatalf("flag -%s must render inside the %q block, got:\n%s", tc.name, tc.heading, tc.block)
		}
		prev := renderedFlagIndex(tc.block, tc.after)
		if prev < 0 || prev > idx {
			t.Errorf("flag -%s must render after -%s in the %q block (got %d, -%s at %d):\n%s",
				tc.name, tc.after, tc.heading, idx, tc.after, prev, tc.block)
		}
	}
}

// TestWriteHelp_ShowsRecoveryNote guards the "Session & startup" note, the one
// place -h explains why -recover is not just another -continue. The note opens
// with the word "Crash recovery:" and then says -recover resumes from the crash
// journal, not only the history file: it synthesises a tool result for every
// tool call the dead run committed but never answered (backends reject such a
// history with HTTP 400, which is what makes -continue unusable after a crash),
// restores the todo list, and tells the model what was lost — while
// `late recover` is the read-only side, never editing. The wanted phrases are
// single-line so a re-wrap of the note cannot break them. Two layout
// invariants are asserted too: writeGroupedFlags prefixes only the first line,
// so continuation lines must stay pre-indented; and the first line must not
// begin with "-", because that shape identifies a flag line in help output and
// a dash-initial note is counted as a rendered flag duplicating the name it
// starts with.
func TestWriteHelp_ShowsRecoveryNote(t *testing.T) {
	note := ""
	for _, g := range flagGroups {
		if g.heading == "Session & startup" {
			note = g.note
		}
	}
	if note == "" {
		t.Fatal(`"Session & startup" has no note in flagGroups`)
	}
	// Invariant: the note's first line must not begin with a dash.
	// writeGroupedFlags renders the note with a two-space prefix, so a
	// dash-initial first line takes the exact shape of a flag line and
	// countRenderedFlagLines would count it as the flag it names.
	if first, _, _ := strings.Cut(note, "\n"); strings.HasPrefix(first, "-") {
		t.Errorf(`the note's first line must not begin with "-": %q`, first)
	}
	for i, line := range strings.Split(note, "\n") {
		if i == 0 {
			continue
		}
		if !strings.HasPrefix(line, "  ") {
			t.Errorf("note continuation line %d is not pre-indented and would render at the left margin: %q", i, line)
		}
	}

	var buf bytes.Buffer
	writeHelp(&buf, newHelpTestFlagSet(t))
	out := buf.String()
	if !strings.Contains(out, "  "+note) {
		t.Errorf("the Session & startup note must render verbatim after that group's flags:\n%s", out)
	}
	session := groupBlock(t, out, "Session & startup")
	for _, want := range []string{
		"Crash recovery:", "crash journal", "history file",
		"synthesises a tool result", "HTTP", "-continue is unusable",
		"todo list", "what was lost", "late recover", "read-only",
		"never edits",
	} {
		if !strings.Contains(session, want) {
			t.Errorf("Session & startup note must mention %q, got:\n%s", want, session)
		}
	}
}

// TestWriteHelp_ListsRecoverAndProjectCommands guards the two Commands rows
// added for the crash-recovery and project-memory subcommands. The block is
// hardcoded text, so substring assertions are the right tool: each row must
// exist exactly once, must follow the existing families in the block's order,
// must not use tabs, and must start its description in the same column as every
// other row so the list does not skew.
func TestWriteHelp_ListsRecoverAndProjectCommands(t *testing.T) {
	var buf bytes.Buffer
	writeHelp(&buf, newHelpTestFlagSet(t))
	out := buf.String()

	start := strings.Index(out, "Commands:")
	end := strings.Index(out, "Retrieving elided output:")
	if start < 0 || end <= start {
		t.Fatalf("could not locate the Commands block in:\n%s", out)
	}
	block := out[start:end]

	for _, want := range []string{
		"Inspect the crash journals",
		"Inspect this project's shared .late/ memory",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("Commands block missing %q:\n%s", want, block)
		}
	}

	column, ok := commandSummaryColumn(block, "config where [--json]")
	if !ok {
		t.Fatalf("Commands block lost its `config where` anchor:\n%s", block)
	}
	lastFamily := strings.Index(block, "  config help ")
	for _, row := range []string{"late recover", "late project"} {
		idx := strings.Index(block, "  "+row)
		if idx < 0 {
			t.Fatalf("Commands block missing row %q:\n%s", row, block)
		}
		if n := strings.Count(block, "  "+row); n != 1 {
			t.Errorf("row %q appears %d times in the Commands block, want exactly 1:\n%s", row, n, block)
		}
		if lastFamily < 0 || idx <= lastFamily {
			t.Errorf("row %q must come after the existing families (`config help` at %d, row at %d):\n%s",
				row, lastFamily, idx, block)
		}
		if strings.Contains(strings.Split(block[idx:], "\n")[0], "\t") {
			t.Errorf("row %q must be spaced with spaces, not tabs:\n%s", row, block)
		}
		got, ok := commandSummaryColumn(block, row)
		if !ok {
			t.Fatalf("row %q has no description column:\n%s", row, block)
		}
		if got != column {
			t.Errorf("row %q starts its description at column %d, want %d like every other row:\n%s", row, got, column, block)
		}
	}
	if recoverIdx, projectIdx := strings.Index(block, "  late recover"), strings.Index(block, "  late project"); recoverIdx > projectIdx {
		t.Errorf("`late recover` must be listed before `late project`:\n%s", block)
	}
}
