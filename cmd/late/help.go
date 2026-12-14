package main

import (
	"flag"
	"fmt"
	"io"
	"reflect"
	"strings"

	"late/internal/helptext"
)

// flagGroups defines the display order and scope grouping of the root flags
// in -h output, plus an optional note rendered right after a group's flag
// block.
//
// A group's flags slice IS the render order: writeGroupedFlags walks it as
// declared instead of sorting, so flags are listed in the order they read best
// and a deliberately non-alphabetical order (Model & streaming) survives.
//
// A note is authored as ONE unwrapped paragraph with no newlines in it —
// writeGroupNote wraps it and puts every resulting line at noteIndent, one
// level deeper than a flag row. That indent, not hand-wrapping, is what keeps a
// note from being mistaken for a flag: a note line can never take the
// two-space + `-flagname` shape that identifies a flag row in help output (see
// countRenderedFlagLines) and so can never appear to duplicate the flag it
// names. Keep the flag lists in sync with the registrations in main(): any flag
// registered but missing here is still rendered, under "Other:", by
// writeGroupedFlags, so new flags can never silently vanish from the help.
var flagGroups = []struct {
	heading string
	flags   []string
	note    string
}{
	{"General", []string{"help", "version"}, ""},
	{"Session & startup", []string{"continue", "continue-project", "recover", "prompt"},
		`Crash recovery: -recover resumes from the crash journal, not only the history file: it synthesises a tool result for every tool call the dead run committed but never answered (backends reject that history with HTTP 400; -continue is unusable after a crash), restores the todo list, tells the model what was lost. late recover is the read-only side, never edits.`},
	{"Display & theme", []string{"show-cwd", "theme", "vte-compat"}, ""},
	{"System prompt", []string{"system-prompt", "system-prompt-file", "append-system-prompt", "inject-cwd", "gemma-thinking"}, ""},
	// Not alphabetical: the two retry/stop budgets the operator tunes together
	// lead, the two bias knobs follow. A test pins max-stream-retries before
	// loop-threshold, so alphabetical output cannot pass for the wrong reason.
	{"Model & streaming", []string{"max-stream-retries", "loop-threshold", "logit-bias", "suppress-thinking-words"}, ""},
	{"Subagents", []string{"enable-subagents", "limit-orchestrator-as-planner", "inject-subagents", "max-async-subagents", "subagent-max-turns", "subagent-logit-bias", "save-subagent-histories", "auto-switch-view-on-spawn"}, ""},
	{"Tools", []string{"use-tools", "enable-bash", "enable-images", "enable-sqz", "project-memory"}, ""},
	// The compaction surface splits into the three jobs it actually serves —
	// running the pipeline, calibrating its scores, and setting it up — which
	// share one note each instead of one note for all fourteen flags.
	{"Context compaction", []string{"compaction-mode", "compaction-threshold", "check-compaction", "replay-shadow"},
		`Full-history compaction: /jev-compact-context in the TUI (requires compaction-mode other than off; shadow mode is report-only). config.json jev-autocompact + jev-autocompact-percent (default 99) run the same compaction automatically when context usage crosses the percent. The check-compaction flag runs a three-stage preflight (questions, gate, expand) against the resolved backend and exits; replay-shadow prints the shadow log's replay table and exits. config compaction-backend: "offline" swaps the scoring backend for a deterministic local scripted scorer — the whole flow, and check-compaction, run with no API key and no network (for demos and tests; never a production default).`},
	{"Compaction calibration", []string{"calibrate-compaction", "calibrate-samples", "calibrate-max-loss", "calibrate-min-used", "calibrate-curve"},
		`calibrate-compaction fits per-tool keep thresholds to what you actually expanded or recalled (paste-ready compaction-threshold / compaction-thresholds JSON).`},
	{"Compaction setup & assessment", []string{"compaction-assess", "compaction-assess-json", "compaction-setup", "compaction-setup-apply", "compaction-setup-project-config"},
		`The setup flags drive the same flow end to end: compaction-assess judges the shadow log and prints the recommendation (read-only), compaction-setup walks it interactively, and compaction-setup-apply writes the plan without prompting, optionally to the project layer via compaction-setup-project-config. Either write is REFUSED — nothing written, no directory, no backup — when the destination cannot keep the bytes: a read-only mount, or a copy the container discards. Run it on the host, or write the project layer from in here. The assess-json flag is a FORMAT, not a mode, and it accompanies either command that produces output: compaction-assess (the report as the schema_version 1 document) or compaction-setup-apply (which then prints exactly one JSON document on stdout and nothing else, for a CI job to pipe — its refusal sentence stays on stderr). It is never alone, and never with the interactive menu.`},
	// Two independent pairs live here, which is why the note names both: the
	// permission-mode pair (ask-for-user-approval vs the unsupervised flag, of
	// which yolo is only an alias) and the folder-trust pair
	// (trust-folder vs safe-mode). Authored as ONE unwrapped paragraph —
	// writeGroupNote does the line breaking.
	{"Supervision & safety", []string{"ask-for-user-approval", "i-promise-i-have-backups-and-will-not-file-issues", "yolo", "trust-folder", "safe-mode"},
		`These flags come in two mutually exclusive pairs: pass at most one from each. yolo is an alias of i-promise-i-have-backups-and-will-not-file-issues, not a third mode. trust-folder loads this folder's .late sources and remembers the choice; safe-mode ignores them and never prompts. The default (ask-for-user-approval) can be changed by adding a "permission-mode" entry to late's config.json, whose value is one of the two permission flag names above.`},
}

// commandRows is the root `Commands:` block as data rather than as padded
// strings. These rows used to be one hand-typed literal each, and the padding
// had already drifted — most rows started their summary at column 37,
// `plugin install …` at 44, `plugin remove …` at 53 — because nothing computed
// the column and no reader can see a miscounted run of spaces. WriteRows supplies
// every gap from helptext.DescColumn, so the block is aligned by construction, and
// `late config help` (which renders configVerbs through the same renderer) shares
// that column instead of matching it by coincidence — TestConfigVerbListMatchesHelp
// pins the two lists against each other.
//
// A row whose name cell is wider than helptext.NameWidth takes the next-line
// fallback (the `plugin remove | rm | uninstall [--project] <name>` row today):
// its name owns a line and the summary still starts at the same column, which is
// what keeps one long verb from pushing all 31 summaries out to its width.
var commandRows = []helptext.Row{
	{Name: "session list [-v]", Desc: "List saved sessions (-v for details)"},
	{Name: "session load <id>", Desc: "Resume a session in the TUI (exact ID or unique prefix)"},
	{Name: "session delete <id>", Desc: "Delete a session by ID"},
	// The dynamic-subagent family upstream added in v2.2.0 goes right after the
	// session family, before plugin: these verbs read and write the definition
	// files that -inject-subagents (Subagents) turns into the orchestrator's
	// "## Available Subagents" list, so the block lists them in the order a
	// reader meets them — sessions, then who works on them, then what extends
	// the binary.
	{Name: "subagent list | ls", Desc: "List active subagents"},
	{Name: "subagent show <name>", Desc: "Inspect a subagent's config and prompt"},
	{Name: "subagent init [--project] <name>", Desc: "Create a starter subagent template"},
	{Name: "subagent validate", Desc: "Validate discovered subagent files"},
	{Name: "plugin list | ls", Desc: "List installed plugins"},
	{Name: "plugin install | i [--project] <source>", Desc: "Install from npm, git, a local path, or a marketplace name"},
	{Name: "plugin remove | rm | uninstall [--project] <name>", Desc: "Remove a plugin"},
	{Name: "plugin link [--project] <path>", Desc: "Symlink a local plugin directory for development"},
	{Name: "plugin update [<name>]", Desc: "Update one plugin, or all when the name is omitted"},
	{Name: "plugin enable <name>", Desc: "Enable a plugin"},
	{Name: "plugin disable <name>", Desc: "Disable a plugin"},
	{Name: "worktree list", Desc: "List git worktrees"},
	{Name: "worktree create <path> [branch]", Desc: "Create a worktree (branch defaults to the current one)"},
	{Name: "worktree remove <path>", Desc: "Remove a worktree"},
	{Name: "worktree active", Desc: "Show the active worktree"},
	{Name: "config where [--json]", Desc: "Which config file is in force, and where to edit it"},
	{Name: "config path", Desc: "Print the loaded config.json path only"},
	{Name: "config layers [--json]", Desc: "All config layers: which is in force, shadowed, writable"},
	{Name: "config show [key ...] [--json]", Desc: "Effective values with their source layer (secrets masked)"},
	{Name: "config diff [--from L] [--to L]", Desc: "Compare two config layers (the sync preview)"},
	{Name: "config sync [--from L] [--to L]", Desc: "Copy settings between config layers (dry run unless --apply)"},
	{Name: "config list-models [--url U]", Desc: "What an endpoint serves: GET /v1/models (writes nothing)"},
	{Name: "config add-model --url U --model M", Desc: "Add a models[] entry (dry run unless --apply)"},
	{Name: "config remove-model ID [--apply]", Desc: "Remove a models[] entry (dry run unless --apply)"},
	{Name: "config edit", Desc: "Open the config file you can actually persist"},
	{Name: "config help", Desc: "This help"},
	// The crash-recovery and project-memory subcommands sit at the end of the
	// block, after the families, because both READ state that the flags above
	// write: `-recover` (Session & startup) repairs a history, `late recover`
	// only reports on it, and `-project-memory` (Tools) toggles the .late/
	// layer these verbs inspect. Same rule as `late expand` in Usage:.
	{Name: "late recover", Desc: "Inspect the crash journals: list (--project: this repo only), show what a dead run proved, --json, clear, prune. Read-only."},
	{Name: "late project", Desc: "Inspect this project's shared .late/ memory: status, notes, note, learn, learnings."},
}

// writeHelp renders the full `late -h` output. src is the FlagSet whose
// flags are rendered (flag.CommandLine in production; isolated FlagSets in
// tests); its flag block goes through writeGroupedFlags, which lays every row
// out at helptext's single description column. Every usage string rendered here
// must contain no back-quoted word: flag.UnquoteUsage — which supplies both the
// value name and the text — turns the first back-quoted word into the flag's
// value name, so a boolean would be advertised as taking an argument.
func writeHelp(w io.Writer, src *flag.FlagSet) {
	fmt.Fprintln(w, "Late — the AI agent that always stays sharp.")
	fmt.Fprintln(w, "Isolates execution steps to keep the model's context clean during long workflows.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  late [flags]")
	fmt.Fprintln(w, "  late session <command> [args]")
	fmt.Fprintln(w, "  late subagent <command> [args]")
	fmt.Fprintln(w, "  late plugin <command> [args]")
	fmt.Fprintln(w, "  late worktree <command> [args]")
	fmt.Fprintln(w, "  late config <command> [args]")
	fmt.Fprintln(w, "  late expand [-list] [-search <q>] [-explain <id>] [-limit N] [-file] [-out <dir>] [<id>]")
	fmt.Fprintln(w, "  late recover [<verb>]")
	fmt.Fprintln(w, "  late project [<verb>]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Commands:")
	helptext.WriteRows(w, commandRows)
	// Pointer grammar, placed with the subcommands rather than in the
	// "Context compaction" flag group below: the flags configure the pipeline
	// that WRITES pointers, while this explains how to read one back — the
	// reader's question ("the transcript shows an id, how do I get the bytes?")
	// is answered by `late expand`, so the two belong side by side.
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Retrieving elided output:")
	helptext.WriteParagraph(w, "Compaction replaces a run of output with one pointer line, e.g.")
	// The pointer line is printed as one verbatim literal, NOT through
	// WriteParagraph: it is the byte-exact shape the emitter produces and the
	// shape a reader is shown so they can recognise one, so re-wrapping or
	// re-indenting it here would make the help document a pointer that no longer
	// parses like a real one. It is also the one line in this output allowed to
	// exceed TextWidth (helptext.Wrap would pass the whole run through unbroken
	// anyway, since it never splits a token — but leaving it out of the wrapper
	// is what keeps "byte-exact" a property of the source rather than of the
	// wrapper's token rule).
	fmt.Fprintln(w, `    [[elided id=r:1a2b3c4d lines=12-40 bytes=8192 kind=log for=test_output tokens=310 "first 120 chars of the run"]]`)
	helptext.WriteParagraph(w, "The archived original is retrievable by that id: late expand r:1a2b3c4d")
	helptext.WriteParagraph(w, "Its clauses say what was taken, in this order: lines= the span it occupied, bytes= its exact archived size, kind=/for= what the content was and what it was an output of, tokens= the cost it would have had in context, then the quoted preview. id=, tokens= and that preview always appear; lines=/bytes=/kind=/for= only when they were known.")
	helptext.WriteParagraph(w, "Those clauses are part of the pointer line, so the transcript keeps saying what was taken even after the archived record is gone: when the id no longer resolves (purged, or an archive from another machine) late expand reports that plainly and the pointer line above is what you still have.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Flags:")
	writeGroupedFlags(w, src)
	fmt.Fprintln(w, "🌟 Enjoying Late? Consider leaving a star on GitHub: https://github.com/mlhher/late-cli")
}

// noteIndent is where a group note starts. It is deeper than the flag rows'
// Indent on purpose: a note line at two spaces whose first word began with a
// dash would be byte-identical to a rendered flag row, which is the shape
// countRenderedFlagLines and the help tests parse. Four spaces makes that
// collision impossible however a note is reworded or re-wrapped.
const noteIndent = 4

// writeGroupedFlags renders src's flags grouped by scope, in flagGroups order,
// and appends each group's note (when non-empty) right after its flag block.
// Rows come out in the order the group lists them — not sorted — through the
// shared helptext renderer, so every description starts at the same column and
// long usage strings wrap instead of running to one huge line. Names in
// flagGroups that src does not register are skipped (a group whose flags are
// all absent prints nothing), and registered names missing from flagGroups are
// collected under "Other:" so a new flag can never vanish from the help.
func writeGroupedFlags(w io.Writer, src *flag.FlagSet) {
	listed := make(map[string]bool)
	for _, g := range flagGroups {
		var rows []helptext.Row
		for _, name := range g.flags {
			f := src.Lookup(name)
			if f == nil {
				continue
			}
			rows = append(rows, flagRow(f))
			listed[name] = true
		}
		if len(rows) == 0 {
			continue
		}
		fmt.Fprintln(w, g.heading+":")
		helptext.WriteRows(w, rows)
		if g.note != "" {
			fmt.Fprintln(w)
			writeGroupNote(w, g.note)
		}
		fmt.Fprintln(w)
	}
	var others []helptext.Row
	src.VisitAll(func(f *flag.Flag) {
		if !listed[f.Name] {
			others = append(others, flagRow(f))
		}
	})
	if len(others) > 0 {
		fmt.Fprintln(w, "Other:")
		helptext.WriteRows(w, others)
		fmt.Fprintln(w)
	}
}

// writeGroupNote renders one group's note as wrapped prose at noteIndent. It
// does not use helptext.WriteParagraph because that indents at helptext.Indent
// (2), which is the flag-row indent: the note must sit one level deeper, so the
// wrapping is done here with the same primitive and the same width arithmetic.
// Lines are right-trimmed like every other help surface, so no line can end in
// a space.
func writeGroupNote(w io.Writer, note string) {
	for _, line := range helptext.Wrap(note, helptext.TextWidth-noteIndent) {
		fmt.Fprintln(w, strings.TrimRight(strings.Repeat(" ", noteIndent)+line, " "))
	}
}

// flagRow converts a registered flag into one help row: the name cell is
// "-name" plus the value name UnquoteUsage derives — empty for booleans, which
// is why -ask-for-user-approval renders as taking no argument — and Desc is the
// usage text with the back-quoted value name removed, exactly as the flag
// package would print it.
//
// The "(default …)" clause is derived from f.DefValue alone and never from
// f.Value.String(): DefValue is captured once at registration and parsing never
// touches it, so `late -show-cwd=false -h` still advertises the real default
// instead of the value the caller just mutated.
func flagRow(f *flag.Flag) helptext.Row {
	name := "-" + f.Name
	valueName, usage := flag.UnquoteUsage(f)
	if valueName != "" {
		name += " " + valueName
	}
	return helptext.Row{Name: name, Desc: usage, Def: flagDefaultClause(f)}
}

// flagDefaultClause returns the "(default X)" clause for f, or "" when the
// default is the type's zero value and therefore says nothing worth printing —
// the same rule the flag package applies, but reading DefValue only.
func flagDefaultClause(f *flag.Flag) string {
	if flagValueIsZero(f) {
		return ""
	}
	// A string default needs quotes: `(default )` for the empty string would
	// read as a bug, and an unquoted path would blur into the prose. The check
	// is on the reflect kind rather than the concrete type, so a custom
	// string-valued flag gets the same treatment as flag.String().
	if flagValueKind(f) == reflect.String {
		return fmt.Sprintf("(default %q)", f.DefValue)
	}
	return fmt.Sprintf("(default %v)", f.DefValue)
}

// flagValueIsZero reports whether f's default is the zero value of the Value's
// own type: it builds a fresh zero value of that type and compares its String()
// output to DefValue. A panic from a broken custom Value.String() is treated as
// zero — the help omits the clause rather than crashing `-h`, which prints the
// whole flag set and must survive one bad flag.
func flagValueIsZero(f *flag.Flag) (zero bool) {
	t := reflect.TypeOf(f.Value)
	if t == nil {
		return true
	}
	var z reflect.Value
	if t.Kind() == reflect.Pointer {
		z = reflect.New(t.Elem())
	} else {
		z = reflect.Zero(t)
	}
	defer func() {
		if recover() != nil {
			zero = true
		}
	}()
	return f.DefValue == z.Interface().(flag.Value).String()
}

// flagValueKind reports the reflect kind of the value a flag holds, looking
// through the pointer most Value types use (*stringValue, *intValue).
func flagValueKind(f *flag.Flag) reflect.Kind {
	t := reflect.TypeOf(f.Value)
	if t == nil {
		return reflect.Invalid
	}
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.Kind()
}
