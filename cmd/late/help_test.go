package main

import (
	"bytes"
	"flag"
	"fmt"
	"strings"
	"testing"

	"late/internal/helptext"
)

// newHelpTestFlagSet mirrors main()'s root flag registrations (names and
// kinds only) on an isolated FlagSet so rendering can be tested without
// running main().
//
// It must register EXACTLY the flags flagGroups lists — one entry each, no more
// and no fewer — which is what the "lists every registered flag once" tests
// compare against: an extra flag here shows up as an unexpected "Other:"
// section, and a missing one makes writeGroupedFlags silently skip that
// flagGroups entry, so the group table would advertise a help block for a flag
// that does not exist. TestFlagGroupsMatchTheFixtureFlagSet checks both
// directions mechanically.
func newHelpTestFlagSet(t *testing.T) *flag.FlagSet {
	t.Helper()
	fs := flag.NewFlagSet("help-test", flag.ContinueOnError)
	bools := []string{
		"help", "version", "continue", "continue-project", "recover", "show-cwd", "inject-cwd", "gemma-thinking",
		"suppress-thinking-words", "save-subagent-histories", "enable-sqz", "project-memory",
		"inject-subagents", "limit-orchestrator-as-planner", "auto-switch-view-on-spawn",
		"ask-for-user-approval", "i-promise-i-have-backups-and-will-not-file-issues", "yolo",
		"safe-mode", "trust-folder",
		"enable-images",
		"use-tools", "enable-bash", "enable-subagents", "check-compaction",
		"compaction-setup", "compaction-assess", "compaction-assess-json",
		"compaction-setup-apply", "compaction-setup-project-config",
	}
	for _, name := range bools {
		def := name == "use-tools" || name == "enable-bash" || name == "enable-subagents"
		fs.Bool(name, def, "usage of "+name)
	}
	strs := []string{"system-prompt", "system-prompt-file", "append-system-prompt", "theme", "prompt", "logit-bias", "subagent-logit-bias", "vte-compat", "compaction-mode", "replay-shadow", "calibrate-samples"}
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

// renderedFlagRowName returns the flag a rendered output line advertises, and
// whether the line is a flag row at all: it must open with two spaces and a
// dash, and the flag name is the token up to the first space or tab.
// Token-boundary matching keeps "-system-prompt" from being miscounted against
// the "-system-prompt-file" line, which a plain substring count ("  -"+name)
// would wrongly attribute to both. This is the ONE shape rule the row helpers in
// this file share — a note line, which the renderer indents at noteIndent, can
// never satisfy it.
func renderedFlagRowName(line string) (string, bool) {
	rest, ok := strings.CutPrefix(line, "  -")
	if !ok {
		return "", false
	}
	if i := strings.IndexAny(rest, " \t"); i >= 0 {
		rest = rest[:i]
	}
	return rest, true
}

// countRenderedFlagLines counts output lines that render the flag `name`:
// a line starting with "  -" whose flag-name token (up to the first space
// or tab) equals name exactly. See renderedFlagRowName for the shape rule.
func countRenderedFlagLines(out, name string) int {
	n := 0
	for _, line := range strings.Split(out, "\n") {
		if flagName, ok := renderedFlagRowName(line); ok && flagName == name {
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
		if flagName, ok := renderedFlagRowName(line); ok && flagName == name {
			return offset
		}
		offset += len(line) + 1
	}
	return -1
}

// renderedRowContinuation returns the text of a line that continues a rendered
// row — one whose text begins at exactly helptext.DescColumn, the hanging indent
// every wrapped description line and every next-line name cell uses — and
// whether the line is such a continuation.
func renderedRowContinuation(line string) (string, bool) {
	rest, ok := strings.CutPrefix(line, strings.Repeat(" ", helptext.DescColumn))
	if !ok || rest == "" || strings.HasPrefix(rest, " ") {
		return "", false
	}
	return rest, true
}

// renderedFlagRow reads one rendered flag row back out of help output: the value
// name the row advertises ("" for a boolean, which renders none) and the row's
// description text, with the renderer's wrapping undone by joining the lines that
// hang at helptext.DescColumn with a single space.
//
// The split between name cell and description comes from helptext's geometry and
// never from a hand-counted run of spaces: exactly ONE space joins a flag name to
// its value name, while at least helptext.Gap spaces separate a finished name cell
// from its description. A name cell wider than helptext.NameWidth owns its line,
// so its description is picked up from the hanging lines below instead — which is
// why the boolean check cannot be a "line ends after the name" substring test the
// way it was while the renderer emitted a TAB.
func renderedFlagRow(t *testing.T, out, name string) (typeName, desc string, ok bool) {
	t.Helper()
	lines := strings.Split(out, "\n")
	for i, line := range lines {
		flagName, isRow := renderedFlagRowName(line)
		if !isRow || flagName != name {
			continue
		}
		rest := line[helptext.Indent+len(name)+1:]
		if lead := len(rest) - len(strings.TrimLeft(rest, " ")); lead == 1 {
			// The single space is the name/value separator, so the word after
			// it is the value name rather than description text.
			body := rest[1:]
			typeName = body
			if j := strings.IndexByte(body, ' '); j >= 0 {
				typeName = body[:j]
			}
			rest = body[len(typeName):]
		}
		var parts []string
		if text := strings.TrimLeft(rest, " "); text != "" {
			parts = append(parts, text)
		}
		for j := i + 1; j < len(lines); j++ {
			hanging, isHanging := renderedRowContinuation(lines[j])
			if !isHanging {
				break
			}
			parts = append(parts, hanging)
		}
		return typeName, strings.Join(parts, " "), true
	}
	return "", "", false
}

// renderedRowColumnProblem explains how the row starting at lines[i] — whose name
// cell is nameCell, the text that follows the row indent with no padding — fails
// to start its description at helptext.DescColumn, and returns "" when it is
// correct. A name cell wider than helptext.NameWidth legitimately owns its line
// and must put its description at the same column on the line below; that is the
// fallback, not a violation, so the long `plugin remove …` row is checked by the
// same rule as every short one instead of being excluded.
func renderedRowColumnProblem(lines []string, i int, nameCell string) string {
	line := lines[i]
	cellEnd := helptext.Indent + len(nameCell)
	if len(line) < cellEnd {
		return fmt.Sprintf("row rendered shorter than the name cell %q it was rendered from: %q", nameCell, line)
	}
	if len(nameCell) > helptext.NameWidth {
		if strings.TrimLeft(line[cellEnd:], " ") != "" {
			return fmt.Sprintf("name cell %q is wider than helptext.NameWidth so it must own its line, but text follows it: %q", nameCell, line)
		}
		if i+1 >= len(lines) {
			return fmt.Sprintf("row %q has no following line to hold its description", nameCell)
		}
		if _, hanging := renderedRowContinuation(lines[i+1]); !hanging {
			return fmt.Sprintf("row %q overflows the name cell, so its description must start at column %d on the next line, got: %q",
				nameCell, helptext.DescColumn, lines[i+1])
		}
		return ""
	}
	desc := strings.TrimLeft(line[cellEnd:], " ")
	if desc == "" {
		return fmt.Sprintf("row %q fits helptext.NameWidth but renders no description on its own line: %q", nameCell, line)
	}
	if start := len(line) - len(desc); start != helptext.DescColumn {
		return fmt.Sprintf("row %q starts its description at column %d, want helptext.DescColumn (%d): %q",
			nameCell, start, helptext.DescColumn, line)
	}
	return ""
}

// normaliseHelpProse collapses every run of whitespace to a single space, so
// rendered help prose can be compared to the paragraph it was rendered from with
// the renderer's line breaks made irrelevant.
func normaliseHelpProse(text string) string {
	return strings.Join(strings.Fields(text), " ")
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

// TestFlagGroupsMatchTheFixtureFlagSet pins the equality the grouped help
// depends on, in BOTH directions: every flagGroups entry must name a registered
// flag (writeGroupedFlags silently `continue`s past a name the FlagSet does not
// know, so a typo in the table would remove a flag from `-h` without any
// symptom), and every registered flag must be named by exactly one group (an
// unlisted one falls through to the "Other:" section).
//
// It also pins that no flag is listed twice: two groups claiming one name make
// its placement ambiguous, and the group count stops describing the surface.
func TestFlagGroupsMatchTheFixtureFlagSet(t *testing.T) {
	fs := newHelpTestFlagSet(t)
	registered := make(map[string]bool)
	fs.VisitAll(func(f *flag.Flag) { registered[f.Name] = true })

	listed := make(map[string]bool)
	for _, g := range flagGroups {
		for _, name := range g.flags {
			if listed[name] {
				t.Errorf("flag -%s is listed by more than one group entry, so its group placement is ambiguous", name)
			}
			listed[name] = true
			if !registered[name] {
				t.Errorf("flagGroups lists -%s but the mirror FlagSet does not register it: writeGroupedFlags skips unknown names, so it would silently vanish from -h", name)
			}
		}
	}
	for name := range registered {
		if !listed[name] {
			t.Errorf("the mirror FlagSet registers -%s but flagGroups does not list it, so it renders under \"Other:\" instead of its group", name)
		}
	}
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
	// The shape check goes through renderedFlagRow rather than looking for a line
	// that ends after the name: a boolean now shares its line with its
	// description, so it is the empty value-name cell that says "takes no
	// argument", not the absence of a description.
	if typeName, desc, ok := renderedFlagRow(t, out, "enable-bash"); !ok {
		t.Errorf("bool flag -enable-bash did not render:\n%s", out)
	} else if typeName != "" {
		t.Errorf("bool flag should render with no value name, got %q (row: %q):\n%s", typeName, desc, out)
	} else if !strings.Contains(desc, "usage of enable-bash") {
		t.Errorf("bool flag -enable-bash lost its description, got %q:\n%s", desc, out)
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
	// True non-zero defaults must survive the mutation. Read back through
	// renderedFlagRow: the description is padded out to the description column
	// and wrapped there, so a tab-delimited literal is no longer the shape to
	// look for (and no tab is emitted at all).
	if typeName, desc, ok := renderedFlagRow(t, out, "use-tools"); !ok {
		t.Fatalf("flag -use-tools did not render:\n%s", out)
	} else {
		if typeName != "" {
			t.Errorf("-use-tools is a boolean and must advertise no value name, got %q", typeName)
		}
		if !strings.Contains(desc, "usage of use-tools") {
			t.Errorf("mutated render lost -use-tools usage text, got %q:\n%s", desc, out)
		}
		if !strings.Contains(desc, "(default true)") {
			t.Errorf("mutated render must still advertise -use-tools' true default, got %q:\n%s", desc, out)
		}
	}
	if typeName, desc, ok := renderedFlagRow(t, out, "subagent-max-turns"); !ok {
		t.Fatalf("flag -subagent-max-turns did not render:\n%s", out)
	} else {
		if typeName != "int" {
			t.Errorf("-subagent-max-turns should advertise its int value name, got %q (row: %q)", typeName, desc)
		}
		if !strings.HasSuffix(desc, "(default 500)") {
			t.Errorf("mutated render must still advertise '(default 500)', got %q:\n%s", desc, out)
		}
	}
	// Flags whose true default is the zero value must still render none.
	for _, name := range []string{"show-cwd", "theme", "zzz-future-flag"} {
		_, desc, ok := renderedFlagRow(t, out, name)
		if !ok {
			t.Fatalf("flag -%s did not render:\n%s", name, out)
		}
		if desc == "" {
			t.Errorf("flag -%s rendered with no description:\n%s", name, out)
		}
		if strings.Contains(desc, "(default") {
			t.Errorf("flag -%s has a zero-value default and must render none, got %q:\n%s", name, desc, out)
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
		"subagent list | ls", "subagent show <name>", "subagent init [--project] <name>", "subagent validate",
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
// journal, not only the history file: it synthesises a tool result for every tool
// call the dead run committed but never answered (backends reject such a history
// with HTTP 400, which is what makes -continue unusable after a crash), restores
// the todo list, and tells the model what was lost — while `late recover` is the
// read-only side, never editing.
//
// The note is authored as ONE unwrapped paragraph and writeGroupNote breaks its
// lines, so the wording is asserted with whitespace normalised on BOTH sides: the
// words and their order are pinned, the wrap points are not, and no phrase list
// can be broken by a re-wrap (a whole-note containment already implies every
// phrase the old test listed by hand). Two layout invariants stay asserted: the
// note's first word must not be a dash, because "-flagname" is the shape that
// identifies a flag row in help output; and every rendered note line must sit one
// indent step deeper than a flag row (at least 4 columns), which is what makes
// that collision impossible for any line however the note is reworded or
// re-wrapped.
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
	// Invariant: the note's first line must not begin with a dash. A dash-initial
	// line takes the exact shape of a flag line and countRenderedFlagLines would
	// count it as the flag it names.
	if first, _, _ := strings.Cut(note, "\n"); strings.HasPrefix(first, "-") {
		t.Errorf(`the note's first line must not begin with "-": %q`, first)
	}

	var buf bytes.Buffer
	writeHelp(&buf, newHelpTestFlagSet(t))
	out := buf.String()
	session := groupBlock(t, out, "Session & startup")

	// The whole note must render inside its own group's block, wrapping ignored.
	if got, want := normaliseHelpProse(session), normaliseHelpProse(note); !strings.Contains(got, want) {
		t.Errorf("the Session & startup note must render in full after that group's flags\n--- note ---\n%s\n--- rendered block ---\n%s", want, got)
	}

	// Structural invariant, checked against the geometry and not against
	// noteIndent alone so that lowering noteIndent cannot quietly retire it:
	// a note sits one full indent step (2 columns) deeper than a flag row, i.e.
	// at least 4 columns, which is what makes the "  -flagname" shape of a
	// rendered flag unreachable for any line of a note.
	const minNoteIndent = helptext.Indent + 2
	if noteIndent < minNoteIndent {
		t.Fatalf("noteIndent is %d, want at least %d (one step deeper than the flag-row indent helptext.Indent): a note line at the flag-row indent can be read as a rendered flag",
			noteIndent, minNoteIndent)
	}
	// Pull the rendered note back out of the block: it opens with the note's
	// first words and runs to the blank line that closes the group.
	rendered := strings.Split(session, "\n")
	start := -1
	for i, line := range rendered {
		if strings.Contains(line, "Crash recovery:") {
			start = i
			break
		}
	}
	if start < 0 {
		t.Fatalf("the rendered Session & startup block carries no note:\n%s", session)
	}
	noteLines := 0
	for _, line := range rendered[start:] {
		if strings.TrimSpace(line) == "" {
			break
		}
		noteLines++
		if indent := len(line) - len(strings.TrimLeft(line, " ")); indent < minNoteIndent {
			t.Errorf("rendered note line %d is indented %d spaces, want at least %d (noteIndent is %d): a note line at the flag-row indent can be read as a rendered flag: %q",
				noteLines, indent, minNoteIndent, noteIndent, line)
		}
	}
	if noteLines == 0 {
		t.Fatalf("the rendered Session & startup note is empty:\n%s", session)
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

// TestWriteHelp_ListsSubagentCommands guards the four Commands rows the
// dynamic-subagent surface (upstream v2.2.0) added. Upstream rendered them as
// hand-padded `Fprintln` literals with the summaries at a column nobody had
// counted; here they are `commandRows` entries, so the assertions are the ones
// every other row of this block already gets: the row exists exactly once, sits
// between the session and plugin families, is spaced with spaces rather than
// tabs, and starts its summary at the SAME column as the block's anchor row.
// That column is read back with commandSummaryColumn rather than written down,
// so no literal gap survives in this file: a renderer that drifted the column
// would move the anchor and the row together and still be caught by
// TestWriteHelp_AllRowsShareOneColumn, which checks every commandRows entry
// against helptext's geometry.
func TestWriteHelp_ListsSubagentCommands(t *testing.T) {
	var buf bytes.Buffer
	writeHelp(&buf, newHelpTestFlagSet(t))
	out := buf.String()

	start := strings.Index(out, "Commands:")
	end := strings.Index(out, "Retrieving elided output:")
	if start < 0 || end <= start {
		t.Fatalf("could not locate the Commands block in:\n%s", out)
	}
	block := out[start:end]

	column, ok := commandSummaryColumn(block, "config where [--json]")
	if !ok {
		t.Fatalf("Commands block lost its `config where` anchor:\n%s", block)
	}
	sessionEnd := strings.Index(block, "  session delete <id>")
	pluginStart := strings.Index(block, "  plugin list | ls")
	if sessionEnd < 0 || pluginStart <= sessionEnd {
		t.Fatalf("Commands block lost the boundary between the session and plugin families:\n%s", block)
	}

	for _, row := range []struct{ name, summary string }{
		{"subagent list | ls", "List active subagents"},
		{"subagent show <name>", "Inspect a subagent's config and prompt"},
		{"subagent init [--project] <name>", "Create a starter subagent template"},
		{"subagent validate", "Validate discovered subagent files"},
	} {
		idx := strings.Index(block, "  "+row.name)
		if idx < 0 {
			t.Fatalf("Commands block missing row %q:\n%s", row.name, block)
		}
		if n := strings.Count(block, "  "+row.name); n != 1 {
			t.Errorf("row %q appears %d times in the Commands block, want exactly 1:\n%s", row.name, n, block)
		}
		if idx <= sessionEnd || idx >= pluginStart {
			t.Errorf("row %q must sit between `session delete` (%d) and `plugin list` (%d), found at %d:\n%s",
				row.name, sessionEnd, pluginStart, idx, block)
		}
		line := strings.Split(block[idx:], "\n")[0]
		if strings.Contains(line, "\t") {
			t.Errorf("row %q must be spaced with spaces, not tabs:\n%s", row.name, block)
		}
		got, ok := commandSummaryColumn(block, row.name)
		if !ok {
			t.Fatalf("row %q has no description column:\n%s", row.name, block)
		}
		if got != column {
			t.Errorf("row %q starts its description at column %d, want %d like every other row:\n%s", row.name, got, column, block)
		}
		// The summary must be the row's own text AT that column — reading it back
		// from the rendered line is what says the text came from commandRows and
		// not from a literal printed next to the table.
		if len(line) <= column {
			t.Errorf("row %q renders no summary at all: %q", row.name, line)
			continue
		}
		if summary := strings.TrimLeft(line[column:], " "); summary != row.summary {
			t.Errorf("row %q summary is %q, want %q", row.name, summary, row.summary)
		}
	}
}

// TestWriteHelp_RendersFlagsInDeclaredGroupOrder pins that the flag block follows
// flagGroups instead of the alphabetical order flag.PrintDefaults used to impose:
// inside every group, the byte offsets of the rendered rows must strictly ascend
// in the order g.flags lists them.
//
// "Model & streaming" is then asserted again by name, because it is the one group
// whose declared order is deliberately NOT alphabetical — max-stream-retries
// before loop-threshold. Every other group happens to read in near-alphabetical
// order, so without that pair an implementation that quietly sorted would pass.
func TestWriteHelp_RendersFlagsInDeclaredGroupOrder(t *testing.T) {
	var buf bytes.Buffer
	writeHelp(&buf, newHelpTestFlagSet(t))
	out := buf.String()

	for _, g := range flagGroups {
		block := groupBlock(t, out, g.heading)
		prevName, prev := "", -1
		for _, name := range g.flags {
			idx := renderedFlagIndex(block, name)
			if idx < 0 {
				t.Fatalf("flag -%s must render inside the %q block:\n%s", name, g.heading, block)
			}
			if prev >= 0 && idx <= prev {
				t.Errorf("flag -%s (offset %d) must render after -%s (offset %d) in the %q block: the group's flag list IS the render order\n%s",
					name, idx, prevName, prev, g.heading, block)
			}
			prevName, prev = name, idx
		}
	}

	model := groupBlock(t, out, "Model & streaming")
	retries := renderedFlagIndex(model, "max-stream-retries")
	loop := renderedFlagIndex(model, "loop-threshold")
	if retries < 0 || loop < 0 || retries >= loop {
		t.Errorf("-max-stream-retries must render before -loop-threshold; alphabetical output would invert them (got %d and %d):\n%s",
			retries, loop, model)
	}
}

// TestWriteHelp_AllRowsShareOneColumn pins the geometry of the whole `late -h`
// output: every row of the flag block and of the Commands block starts its
// description at exactly helptext.DescColumn, no TAB survives anywhere, no line
// runs past helptext.TextWidth, and no line ends with a space.
//
// The rows are checked against the data they are rendered from — each flag's name
// cell as flag.UnquoteUsage derives it, and commandRows — rather than against a
// guessed gap, so a row is pinned whether its name cell fits helptext.NameWidth
// or takes the documented next-line fallback (the two `plugin install …` /
// `plugin remove …` rows today). Those rows are checked, not excluded: their
// description must land at the same column on the line below.
//
// The one over-wide line allowed is the verbatim `[[elided …]]` pointer example,
// allow-listed by its content because it is printed exactly as the emitter
// produces it. The test also pins that exactly one such line exists, so the
// allow-list cannot stop matching anything and silently excuse every line.
func TestWriteHelp_AllRowsShareOneColumn(t *testing.T) {
	fs := newHelpTestFlagSet(t)
	var buf bytes.Buffer
	writeHelp(&buf, fs)
	out := buf.String()
	lines := strings.Split(out, "\n")

	if strings.Contains(out, "\t") {
		t.Errorf("help output must be padded with spaces, never a TAB:\n%s", out)
	}
	elidedLines := 0
	for _, line := range lines {
		if strings.HasSuffix(line, " ") {
			t.Errorf("line ends with a space (every help surface is right-trimmed): %q", line)
		}
		if len(line) <= helptext.TextWidth {
			continue
		}
		if !strings.HasPrefix(strings.TrimLeft(line, " "), "[[elided id=") {
			t.Errorf("line is %d bytes, over helptext.TextWidth (%d): %q", len(line), helptext.TextWidth, line)
		}
		elidedLines++
	}
	if elidedLines != 1 {
		t.Errorf("expected exactly 1 over-wide line, the [[elided …]] example, got %d:\n%s", elidedLines, out)
	}

	// Flag rows: the name cell is "-name", plus the value name the registration
	// advertises for anything that is not a boolean.
	nameCells := make(map[string]string)
	fs.VisitAll(func(f *flag.Flag) {
		cell := "-" + f.Name
		if valueName, _ := flag.UnquoteUsage(f); valueName != "" {
			cell += " " + valueName
		}
		nameCells[f.Name] = cell
	})
	checked := 0
	for i, line := range lines {
		name, isRow := renderedFlagRowName(line)
		if !isRow {
			continue
		}
		cell, registered := nameCells[name]
		if !registered {
			t.Errorf("output renders flag row -%s, which the test FlagSet does not register: %q", name, line)
			continue
		}
		checked++
		if problem := renderedRowColumnProblem(lines, i, cell); problem != "" {
			t.Error(problem)
		}
	}
	if checked != len(nameCells) {
		t.Errorf("checked %d flag rows, want one per registered flag (%d)", checked, len(nameCells))
	}

	// Commands rows, scoped to the block so the `late recover [<verb>]` synopsis
	// line in Usage: cannot be mistaken for the row of the same name.
	start := strings.Index(out, "Commands:")
	end := strings.Index(out, "Retrieving elided output:")
	if start < 0 || end <= start {
		t.Fatalf("could not locate the Commands block in:\n%s", out)
	}
	rowsStart := start + len("Commands:")
	if nl := strings.Index(out[rowsStart:], "\n"); nl >= 0 {
		rowsStart += nl + 1
	}
	cmdLines := strings.Split(out[rowsStart:end], "\n")
	for _, r := range commandRows {
		idx := -1
		for i, line := range cmdLines {
			if strings.HasPrefix(line, "  "+r.Name) {
				idx = i
				break
			}
		}
		if idx < 0 {
			t.Fatalf("Commands block lost row %q:\n%s", r.Name, strings.Join(cmdLines, "\n"))
		}
		if problem := renderedRowColumnProblem(cmdLines, idx, r.Name); problem != "" {
			t.Errorf("Commands block: %s", problem)
		}
	}
}

// TestWriteHelp_NotesNeverTakeTheShapeOfAFlagRow pins the structural rule that
// replaced the old hand-wrapping discipline: a group note is rendered at
// noteIndent, one level deeper than a flag row, so no wording and no wrap of a
// note can ever produce a line in the "  -flagname" shape that
// countRenderedFlagLines counts as a rendered flag. Every grouped flag must
// therefore be counted exactly once over the whole help, notes included.
//
// -continue and -recover are asserted again on their own because the "Session &
// startup" note spells both with a leading dash while explaining what they do:
// they are the two names for which a duplicate count is a real possibility rather
// than a hypothetical one.
func TestWriteHelp_NotesNeverTakeTheShapeOfAFlagRow(t *testing.T) {
	var buf bytes.Buffer
	writeHelp(&buf, newHelpTestFlagSet(t))
	out := buf.String()

	grouped := 0
	for _, g := range flagGroups {
		for _, name := range g.flags {
			grouped++
			if n := countRenderedFlagLines(out, name); n != 1 {
				t.Errorf("flag -%s rendered %d times over the whole help, want exactly 1", name, n)
			}
		}
	}
	if grouped != 50 {
		t.Errorf("flagGroups holds %d grouped flags, want the full 50-flag surface", grouped)
	}

	for _, name := range []string{"continue", "recover"} {
		if n := countRenderedFlagLines(out, name); n != 1 {
			t.Errorf("the Session & startup note mentions -%s, which must still appear as exactly 1 rendered flag row, got %d:\n%s",
				name, n, groupBlock(t, out, "Session & startup"))
		}
	}
}
