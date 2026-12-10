package main

import (
	"flag"
	"fmt"
	"io"
)

// flagGroups defines the display order and scope grouping of the root flags
// in -h output, plus an optional note rendered right after a group's flag
// block (note lines are pre-indented to align with the flag names). A group
// note's first line must not begin with `-flagname`: that shape is what
// identifies a flag line in help output, so a dash-initial note is counted as
// a rendered flag (see countRenderedFlagLines) and appears to duplicate the
// flag it names. Keep it in sync with the registrations in main(): any flag
// registered but missing here is still rendered, under "Other:", by
// writeGroupedFlags, so new flags can never silently vanish from the help.
var flagGroups = []struct {
	heading string
	flags   []string
	note    string
}{
	{"General", []string{"help", "version"}, ""},
	{"Session & startup", []string{"continue", "continue-project", "recover", "prompt", "theme", "show-cwd"},
		"Crash recovery: -recover resumes from the crash journal, not only the\n  history file: it synthesises a tool result for every tool call the dead\n  run committed but never answered (backends reject that history with HTTP\n  400; -continue is unusable after a crash), restores the todo list, tells\n  the model what was lost. late recover is the read-only side, never edits."},
	{"System prompt", []string{"system-prompt", "system-prompt-file", "append-system-prompt", "inject-cwd", "gemma-thinking"}, ""},
	{"Model & streaming", []string{"logit-bias", "suppress-thinking-words", "max-stream-retries", "loop-threshold"}, ""},
	{"Subagents", []string{"enable-subagents", "subagent-max-turns", "subagent-logit-bias", "save-subagent-histories", "max-async-subagents"}, ""},
	{"Tools", []string{"use-tools", "enable-bash", "enable-images", "enable-sqz", "project-memory"}, ""},
	{"Context compaction", []string{"compaction-mode", "compaction-threshold", "check-compaction", "replay-shadow", "calibrate-compaction", "calibrate-samples", "calibrate-max-loss", "calibrate-min-used", "calibrate-curve",
		"compaction-setup", "compaction-assess", "compaction-assess-json", "compaction-setup-apply", "compaction-setup-project-config"},
		"Full-history compaction: /jev-compact-context in the TUI (requires\n  compaction-mode other than off; shadow mode is report-only). config.json\n  jev-autocompact + jev-autocompact-percent (default 99) run the same\n  compaction automatically when context usage crosses the percent. The\n  check-compaction flag runs a three-stage preflight (questions, gate,\n  expand) against the resolved backend and exits; replay-shadow prints the\n  shadow log's replay table and exits; calibrate-compaction fits\n  per-tool keep thresholds to what you actually expanded or recalled\n  (paste-ready compaction-threshold / compaction-thresholds JSON). config\n  compaction-backend: \"offline\" swaps the scoring backend for a\n  deterministic local scripted scorer — the whole flow, and\n  check-compaction, run with no API key and no network (for demos and\n  tests; never a production default). The setup flags drive the same flow end\n  to end: compaction-assess judges the shadow log and prints the\n  recommendation (read-only), compaction-setup walks it interactively, and\n  compaction-setup-apply writes the plan without prompting, optionally to the\n  project layer via compaction-setup-project-config. Either write is REFUSED\n  — nothing written, no directory, no backup — when the destination cannot\n  keep the bytes: a read-only mount, or a copy the container discards. Run it\n  on the host, or write the project layer from in here. The assess-json\n  flag is a FORMAT, not a mode, and it accompanies either command that\n  produces output: compaction-assess (the report as the schema_version 1\n  document) or compaction-setup-apply (which then prints exactly one\n  JSON document on stdout and nothing else, for a CI job to pipe — its\n  refusal sentence stays on stderr). It is never alone, and never with\n  the interactive menu."},
	{"Supervision & safety", []string{"ask-for-user-approval", "i-promise-i-have-backups-and-will-not-file-issues"},
		"These two flags are mutually exclusive: pass at most one. The default\n  (ask-for-user-approval) can be changed by adding a \"permission-mode\"\n  entry to late's config.json with one of the values above."},
}

// writeHelp renders the full `late -h` output. src is the FlagSet whose
// flags are rendered (flag.CommandLine in production; isolated FlagSets in
// tests). Every usage string rendered here must contain no back-quoted
// word: PrintDefaults would render it as the flag's value name.
func writeHelp(w io.Writer, src *flag.FlagSet) {
	fmt.Fprintln(w, "Late — the AI agent that always stays sharp.")
	fmt.Fprintln(w, "Isolates execution steps to keep the model's context clean during long workflows.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  late [flags]")
	fmt.Fprintln(w, "  late session <command> [args]")
	fmt.Fprintln(w, "  late plugin <command> [args]")
	fmt.Fprintln(w, "  late worktree <command> [args]")
	fmt.Fprintln(w, "  late config <command> [args]")
	fmt.Fprintln(w, "  late expand [-list] [-search <q>] [-explain <id>] [-limit N] [-file] [-out <dir>] [<id>]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Commands:")
	fmt.Fprintln(w, "  session list [-v]                  List saved sessions (-v for details)")
	fmt.Fprintln(w, "  session load <id>                  Resume a session in the TUI (exact ID or unique prefix)")
	fmt.Fprintln(w, "  session delete <id>                Delete a session by ID")
	fmt.Fprintln(w, "  plugin list | ls                   List installed plugins")
	fmt.Fprintln(w, "  plugin install | i [--project] <source>    Install from npm, git, a local path, or a marketplace name")
	fmt.Fprintln(w, "  plugin remove | rm | uninstall [--project] <name>   Remove a plugin")
	fmt.Fprintln(w, "  plugin link [--project] <path>     Symlink a local plugin directory for development")
	fmt.Fprintln(w, "  plugin update [<name>]             Update one plugin, or all when the name is omitted")
	fmt.Fprintln(w, "  plugin enable <name>               Enable a plugin")
	fmt.Fprintln(w, "  plugin disable <name>              Disable a plugin")
	fmt.Fprintln(w, "  worktree list                      List git worktrees")
	fmt.Fprintln(w, "  worktree create <path> [branch]    Create a worktree (branch defaults to the current one)")
	fmt.Fprintln(w, "  worktree remove <path>             Remove a worktree")
	fmt.Fprintln(w, "  worktree active                    Show the active worktree")
	fmt.Fprintln(w, "  config where [--json]              Which config file is in force, and where to edit it")
	fmt.Fprintln(w, "  config path                        Print the loaded config.json path only")
	fmt.Fprintln(w, "  config layers [--json]             All config layers: which is in force, shadowed, writable")
	fmt.Fprintln(w, "  config show [key ...] [--json]     Effective values with their source layer (secrets masked)")
	fmt.Fprintln(w, "  config diff [--from L] [--to L]    Compare two config layers (the sync preview)")
	fmt.Fprintln(w, "  config sync [--from L] [--to L]    Copy settings between config layers (dry run unless --apply)")
	fmt.Fprintln(w, "  config list-models [--url U]       What an endpoint serves: GET /v1/models (writes nothing)")
	fmt.Fprintln(w, "  config add-model --url U --model M Add a models[] entry (dry run unless --apply)")
	fmt.Fprintln(w, "  config remove-model ID [--apply]   Remove a models[] entry (dry run unless --apply)")
	fmt.Fprintln(w, "  config edit                        Open the config file you can actually persist")
	fmt.Fprintln(w, "  config help                        This help")
	// The crash-recovery and project-memory subcommands sit at the end of the
	// block, after the families, because both READ state that the flags above
	// write: `-recover` (Session & startup) repairs a history, `late recover`
	// only reports on it, and `-project-memory` (Tools) toggles the .late/
	// layer these verbs inspect. Same rule as `late expand` in Usage:.
	fmt.Fprintln(w, "  late recover                       Inspect the crash journals: list (--project: this repo only), show what a dead run proved, --json, clear, prune. Read-only.")
	fmt.Fprintln(w, "  late project                       Inspect this project's shared .late/ memory: status, notes, note, learn, learnings.")
	// Pointer grammar, placed with the subcommands rather than in the
	// "Context compaction" flag group below: the flags configure the pipeline
	// that WRITES pointers, while this explains how to read one back — the
	// reader's question ("the transcript shows an id, how do I get the bytes?")
	// is answered by `late expand`, so the two belong side by side.
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Retrieving elided output:")
	fmt.Fprintln(w, "  Compaction replaces a run of output with one pointer line, e.g.")
	fmt.Fprintln(w, `    [[elided id=r:1a2b3c4d lines=12-40 bytes=8192 kind=log for=test_output tokens=310 "first 120 chars of the run"]]`)
	fmt.Fprintln(w, "  The archived original is retrievable by that id: late expand r:1a2b3c4d")
	fmt.Fprintln(w, "  Its clauses say what was taken, in this order: lines= the span it")
	fmt.Fprintln(w, "  occupied, bytes= its exact archived size, kind=/for= what the content")
	fmt.Fprintln(w, "  was and what it was an output of, tokens= the cost it would have had")
	fmt.Fprintln(w, "  in context, then the quoted preview. id=, tokens= and that preview")
	fmt.Fprintln(w, "  always appear; lines=/bytes=/kind=/for= only when they were known.")
	fmt.Fprintln(w, "  Those clauses are part of the pointer line, so the transcript keeps")
	fmt.Fprintln(w, "  saying what was taken even after the archived record is gone: when the id")
	fmt.Fprintln(w, "  no longer resolves (purged, or an archive from another machine) late expand")
	fmt.Fprintln(w, "  reports that plainly and the pointer line above is what you still have.")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Flags:")
	writeGroupedFlags(w, src)
	fmt.Fprintln(w, "🌟 Enjoying Late? Consider leaving a star on GitHub: https://github.com/mlhher/late-cli")
}

// registerDisplayFlag registers src's flag f on the display-only FlagSet dfs
// used for help rendering. It keeps the display flag sharing f's real
// registered Value — PrintDefaults derives value names ("string", "int", …)
// and zero-value checks from the Value's concrete type — but restores
// DefValue from src: Var snapshots Value.String() at registration time, which
// would advertise a value the caller mutated before -h (e.g.
// `late -show-cwd=false -h`) instead of the flag's true default. DefValue is
// captured once at registration and is never changed by parsing, so src is
// the single source of truth for what -h must advertise.
func registerDisplayFlag(dfs *flag.FlagSet, f *flag.Flag) {
	dfs.Var(f.Value, f.Name, f.Usage)
	dfs.Lookup(f.Name).DefValue = f.DefValue
}

// writeGroupedFlags renders src's flags grouped by scope, in flagGroups
// order, reusing the flag package's PrintDefaults formatting per group, and
// appends each group's note (when non-empty) right after its flag block.
// Each group is rendered through a display-only FlagSet sharing the real
// registered flag Values, so value names stay correct and single-sourced with
// the registrations in main(); defaults are restored from src's DefValue by
// registerDisplayFlag, so they stay true even when flags were parsed before
// -h.
func writeGroupedFlags(w io.Writer, src *flag.FlagSet) {
	listed := make(map[string]bool)
	for _, g := range flagGroups {
		gfs := flag.NewFlagSet(g.heading, flag.ContinueOnError)
		gfs.SetOutput(w)
		count := 0
		for _, name := range g.flags {
			f := src.Lookup(name)
			if f == nil {
				continue
			}
			registerDisplayFlag(gfs, f)
			listed[name] = true
			count++
		}
		if count == 0 {
			continue
		}
		fmt.Fprintln(w, g.heading+":")
		gfs.PrintDefaults()
		if g.note != "" {
			fmt.Fprintln(w, "  "+g.note)
		}
		fmt.Fprintln(w)
	}
	var others []string
	src.VisitAll(func(f *flag.Flag) {
		if !listed[f.Name] {
			others = append(others, f.Name)
		}
	})
	if len(others) > 0 {
		ofs := flag.NewFlagSet("Other", flag.ContinueOnError)
		ofs.SetOutput(w)
		for _, name := range others {
			f := src.Lookup(name)
			registerDisplayFlag(ofs, f)
		}
		fmt.Fprintln(w, "Other:")
		ofs.PrintDefaults()
		fmt.Fprintln(w)
	}
}
