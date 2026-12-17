package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"late/internal/helptext"
	"late/internal/projectmem"
	"late/internal/recovery"
)

// recoverJSONSchemaVersion is the schema `late recover show --json` writes, and
// the only one it has ever written. It travels IN the document (see
// assessJSONSchemaVersion, same reasoning): `jq -e '.schema_version == 1'` is a
// check a cron job can make against an artefact it was handed, without reading
// this file. Additions to the document keep the number at 1; a renamed or
// re-typed key does not.
const recoverJSONSchemaVersion = 1

// recoverTSLayout is how a journal timestamp is rendered for a human. RFC3339
// on disk stays RFC3339 on disk: this is display only, and dropping the zone
// (every journal stamp is UTC) buys four columns back on the line that also
// carries a session ID.
const recoverTSLayout = "2006-01-02 15:04:05"

// handleRecoverCommand dispatches `late recover` over the crash-recovery
// journals and returns the process exit code (main() os.Exit's with it, exactly
// like handleExpandCommand and handleConfigCommand — os.Exit from inside a
// subcommand would skip the deferred cleanup the process relies on, and would
// make this handler untestable).
//
// THE READ-ONLY RULE: `late recover` NEVER edits a session history, never
// creates a journal, and never needs an API key. `clear` and `prune` delete
// JOURNAL files, which are this command's own scratch; the history file is out
// of bounds.
//
// WHY, because the tempting version repairs histories right here: a repair must
// happen where the history is ALREADY loaded and about to be sent — the
// `-recover` resume path in main.go — and not in a separate process that opens
// the same file from the outside. Three reasons follow from that:
//
//   - Corruption. An outside rewrite of a live history file races whatever owns
//     it. The diagnostic would be the one component able to destroy the session
//     it exists to save.
//   - Double repair. Repair is idempotent per call, but two repairs against two
//     different views of the file are not: the diagnostic repairs what the
//     journal proves, while recovery.Repair deliberately reads the HISTORY (the
//     complete thing, every turn) as the source of truth. Running both means the
//     second pass sees a file the first one edited and reports a different count
//     than the user was promised.
//   - Reach. `late recover` must answer on a machine with no key, no config and
//     no backend — the same reason `late expand` and `late config` dispatch
//     before LoadConfig in main.go. A write-capable repair needs all three.
//
// So `show --repair` prints the PLAN (what would be synthesised, and where the
// journal's view is narrower than the history's) and tells the user to run
// `late -recover`. Nothing here writes a history, and Report.RepairedCount stays
// 0 in the JSON because nothing was repaired: it is a property of a history
// handed to Repair, not of a journal.
//
// Exit codes, matching the other subcommands:
//
//	0  success, or no journals at all (nothing to recover is not a failure)
//	1  unreadable journal, unknown session id, or a failed delete/prune
//	2  unknown subcommand, missing or malformed id, or a bad flag (usage on stderr)
//
// Output is plain text on every path but `--json`, which emits exactly one JSON
// document on stdout and nothing else: this command runs over ssh and under a
// pipe, where an escape sequence or a stray header corrupts the bytes captured.
func handleRecoverCommand(args []string, stdout, stderr io.Writer) int {
	// Help is checked first: `-h` alongside anything else still means "explain
	// this", and help was asked for, so it is not an error and must not be
	// billed as one (stdout, exit 0).
	if len(args) == 0 {
		// A bare `late recover` is the listing: the question a user who typed
		// the barest possible thing is asking is "did anything die?". It is not
		// project-scoped: a bare command makes no assumption about which repo
		// the user means, and it must keep listing everything it always did.
		return recoverList(stdout, stderr, false)
	}
	verb, rest := args[0], args[1:]
	switch verb {
	case "-h", "-help", "--help", "help":
		recoverUsage(stdout)
		return 0
	case "list":
		project, ok := recoverParseList(rest, stderr)
		if !ok {
			return 2
		}
		return recoverList(stdout, stderr, project)
	case "show":
		return recoverShow(stdout, stderr, rest)
	case "clear":
		return recoverClear(stdout, stderr, rest)
	case "prune":
		if !recoverRejectArgs(verb, rest, stderr) {
			return 2
		}
		return recoverPrune(stdout, stderr)
	default:
		fmt.Fprintf(stderr, "Error: unknown late recover subcommand %q\n", verb)
		recoverUsage(stderr)
		return 2
	}
}

// recoverUnattributableMark tags a row in a --project listing whose journal
// cannot be tied to any working directory. It is a mark rather than a filter
// because the journal file is the evidence of a dead session: hiding the row
// would hide the very run the user is hunting, while an unmarked row in a
// scoped listing would be read as "this project's".
const recoverUnattributableMark = "  (not attributable)"

// recoverList prints one row per journal, newest first (recovery.List's own
// order: modification time desc, session ID breaking ties, so the listing is
// total and stable for two journals written in the same tick).
//
// With projectOnly the listing narrows to the current project — the git
// repository root a journal last ran in — and its summary names that root so the
// count is attributable. Journals that carry no usable working directory are
// listed anyway, marked (recoverUnattributableMark), and counted apart.
//
// Every row costs one Read of that journal, because the columns a user acts on
// — how far the run got, whether it ended cleanly — are not in a directory
// entry. That is the intended trade: journals are bounded in number by the
// sessions that crashed, and this listing is a diagnostic a human runs once,
// not a per-frame render.
func recoverList(stdout, stderr io.Writer, projectOnly bool) int {
	entries, err := recovery.List()
	if err != nil {
		fmt.Fprintf(stderr, "Error: reading the recovery journal directory: %v\n", err)
		return 1
	}
	if len(entries) == 0 {
		// The normal state of a machine whose sessions all ended well. Exit 0:
		// "nothing to recover" is the good news, and a script gating on it must
		// not treat it as a failure.
		fmt.Fprintln(stdout, "No recovery journals found.")
		return 0
	}

	// The wanted root is resolved once, here, rather than per entry: it does not
	// change while we list, and computing it inside the loop would let one
	// unresolvable cwd turn into a hundred identical warnings.
	wantRoot := ""
	if projectOnly {
		cwd, cerr := os.Getwd()
		if cerr != nil {
			// Degrade to the global listing instead of failing: scoping is a
			// convenience on top of the listing the user came for, and a cwd we
			// cannot read says nothing about whether a session crashed. Warn and
			// answer the broader question; the summary line then truthfully stops
			// naming a project.
			fmt.Fprintf(stderr, "recover: --project: could not determine the working directory (%v); listing every journal\n", cerr)
			projectOnly = false
		} else {
			wantRoot = projectmem.Root(cwd)
		}
	}

	var crashed, shown, unattributed int
	for _, e := range entries {
		recs, err := recovery.Read(e.SessionID)
		if err != nil {
			// An unreadable journal still gets a row: its FILE is the evidence,
			// and hiding the row would conceal exactly the session the user is
			// looking for. The error text goes in the columns it replaces.
			// A --project listing keeps the row too, but marked: no records
			// means no working directory, so the row cannot be claimed as this
			// project's and must not be read as one.
			state := "unreadable: " + err.Error()
			if projectOnly {
				state += recoverUnattributableMark
				unattributed++
			}
			fmt.Fprintf(stdout, "%-40s %s  %s\n", e.SessionID, recoverDisplayTS(recoverModTS(e.ModTime)), state)
			continue
		}
		rep := recovery.Analyze(recs)
		// Attribution is decided from the records, after Read, because a
		// directory entry carries no working dir — and from the LAST run_started
		// record, so a run restarted elsewhere is judged by where it last ran.
		// The two RESOLVED roots are compared, never the raw paths:
		// projectmem.Root maps any subdirectory of a repository back to that
		// repository's root, which is what makes a run started in a subdir this
		// project's, and no prefix test could (a prefix would also let /repo-2
		// match /repo).
		start := recoverLastStart(recs)
		unattributable := projectOnly && start.workingDir == ""
		if projectOnly && !unattributable && projectmem.Root(start.workingDir) != wantRoot {
			continue
		}
		state := "clean"
		if !rep.EndedCleanly {
			// The marker is CRASHED, uppercase, at the end of the line where a
			// scanning eye lands. It means "no run_finished record", which
			// covers a kill -9 and a power loss alike — see the usage note.
			state = "CRASHED"
			if !unattributable {
				// An unattributable row is not counted as this project's crash:
				// the count is scoped to the project named by the summary, and
				// this row's project is unknown.
				crashed++
			}
		}
		if unattributable {
			// Shown and marked rather than filtered out, for the same reason the
			// unreadable row above is: the file is the evidence.
			state += recoverUnattributableMark
			unattributed++
		} else if projectOnly {
			shown++
		}
		// The two child-fate counts are appended ONLY when non-zero. A row for a
		// session whose children were all accounted for must stay byte-for-byte
		// what it was before they existed, and a row that does carry them names
		// them rather than making the reader guess which of "subagents" moved.
		extra := ""
		if rep.SubagentsUnfinished > 0 {
			extra += fmt.Sprintf(" unfinished=%-2d", rep.SubagentsUnfinished)
		}
		if rep.SubagentsStalled > 0 {
			extra += fmt.Sprintf(" stalled=%-2d", rep.SubagentsStalled)
		}
		fmt.Fprintf(stdout, "%-40s %s  turns=%-3d tool-results=%-3d subagents=%-2d%s %s\n",
			e.SessionID, recoverDisplayTS(rep.LastTS),
			rep.TurnsCommitted, rep.ToolResultsRecorded, rep.SubagentsFinished, extra, state)
	}
	if projectOnly {
		if shown == 0 && unattributed == 0 {
			// Nothing died HERE. Exit 0 for the same reason the empty listing
			// does: a clean project is the good news the user was checking for,
			// and a script gating a deploy on it must not trip on it.
			fmt.Fprintln(stdout, "No recovery journals found for this project.")
			return 0
		}
		// The scoped count names the root it is scoped to: "2 crashed" without a
		// scope is the same ambiguous number the user was trying to escape.
		fmt.Fprintf(stdout, "\n%d of %d journal(s), %d crashed, in project %s\n", shown, len(entries), crashed, wantRoot)
		if unattributed > 0 {
			// On stderr, because it qualifies the table on stdout without
			// breaking a parser reading it: the rows are already marked.
			fmt.Fprintf(stderr, "recover: --project: %d journal(s) carry no usable working directory and are listed as (not attributable)\n", unattributed)
		}
		return 0
	}
	// Trailing count: the listing's answer to "how many, and how many of them
	// matter". Unreadable rows are counted in the total and not as crashed —
	// their state is unknown, and unknown is not evidence of a crash.
	fmt.Fprintf(stdout, "\n%d journal(s), %d crashed\n", len(entries), crashed)
	return 0
}

// recoverShow renders one session's digest from Read + Analyze: what the
// journal can PROVE, not the records it is built from. The raw records are the
// journal's format; the report is the finding.
func recoverShow(stdout, stderr io.Writer, args []string) int {
	rest, asJSON, asRepair, err := recoverShowArgs(args)
	if err != nil {
		fmt.Fprintf(stderr, "Error: late recover show: %v\n", err)
		recoverUsage(stderr)
		return 2
	}
	if len(rest) == 0 {
		fmt.Fprintln(stderr, "Error: late recover show needs a session id (see `late recover list`)")
		recoverUsage(stderr)
		return 2
	}
	if len(rest) > 1 {
		fmt.Fprintf(stderr, "Error: unexpected argument %q (one session id at most)\n", rest[1])
		recoverUsage(stderr)
		return 2
	}
	id := rest[0]
	// Validate the id BEFORE reading, so a malformed one (a path, a traversal,
	// an empty element) is reported as the command-line mistake it is rather
	// than as a missing journal. recovery.JournalPath owns the rules; this only
	// picks the exit code.
	path, err := recovery.JournalPath(id)
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		recoverUsage(stderr)
		return 2
	}
	recs, err := recovery.Read(id)
	if err != nil {
		fmt.Fprintf(stderr, "Error: reading the recovery journal for %q: %v\n", id, err)
		return 1
	}
	if len(recs) == 0 {
		// Read treats "no journal" as (nil, nil) — most sessions never crash.
		// For `show <id>` that is a mistake worth hearing about, and exit 1
		// matches `late expand`'s unknown id rather than implying the journal
		// was lost.
		fmt.Fprintf(stderr, "Error: no recovery journal for session %q (%s)\n", id, path)
		return 1
	}

	rep := recovery.Analyze(recs)
	start := recoverLastStart(recs)

	if asJSON {
		// One document, nothing else on stdout. --repair adds no key here: the
		// plan is a rendering of dangling_tool_calls, which the document already
		// carries verbatim, and putting the same gap in twice under two names is
		// how a consumer ends up choosing between them.
		return recoverWriteJSON(stdout, stderr, recoverReportJSON{
			SchemaVersion: recoverJSONSchemaVersion,
			Report:        rep,
			WorkingDir:    start.workingDir,
			StartedTS:     start.startedTS,
			JournalPath:   path,
		})
	}

	fmt.Fprintf(stdout, "recovery report: session %s\n", recoverDash(rep.SessionID, id))
	fmt.Fprintf(stdout, "\nrun\n")
	fmt.Fprintf(stdout, "  goal         %s\n", recoverDash(rep.LastGoal, "not recorded"))
	fmt.Fprintf(stdout, "  working dir  %s\n", recoverDash(start.workingDir, "not recorded"))
	started := recoverDisplayTS(start.startedTS)
	if start.historyLen > 0 {
		started = fmt.Sprintf("%s (resumed from %d message(s))", started, start.historyLen)
	}
	fmt.Fprintf(stdout, "  started      %s\n", started)
	fmt.Fprintf(stdout, "  last         %s (seq %d)\n", recoverDisplayTS(rep.LastTS), rep.LastSeq)
	if rep.EndedCleanly {
		fmt.Fprintln(stdout, "  ended        cleanly (run_finished recorded)")
	} else {
		// Say what is missing rather than asserting a cause: the absence of a
		// run_finished record is the finding, and its causes (kill -9, a power
		// loss, a terminal closed) are not distinguishable from a journal.
		fmt.Fprintln(stdout, "  ended        WITHOUT a clean end — no run_finished record (killed, or died before writing one)")
	}

	fmt.Fprintln(stdout, "\nprogress")
	fmt.Fprintf(stdout, "  turns committed    %d\n", rep.TurnsCommitted)
	fmt.Fprintf(stdout, "  tool results       %d\n", rep.ToolResultsRecorded)
	fmt.Fprintf(stdout, "  subagents finished %d\n", rep.SubagentsFinished)
	// Both child-fate lines are printed only when non-zero: zero unfinished
	// children is the normal case and needs no announcement, and the existing
	// "subagents finished" line stays byte-identical for every journal.
	// Wording is printable ASCII only — this is terminal output.
	if rep.SubagentsUnfinished > 0 {
		fmt.Fprintf(stdout, "  subagents unfinished %d -- started but never finished; their work may be partially applied\n", rep.SubagentsUnfinished)
	}
	if rep.SubagentsStalled > 0 {
		fmt.Fprintf(stdout, "  subagents stalled    %d -- stopped automatically after going quiet; their work may be partially applied\n", rep.SubagentsStalled)
	}

	if rep.LastToolName != "" || rep.LastToolErr != "" {
		fmt.Fprintln(stdout, "\nlast tool")
		fmt.Fprintf(stdout, "  name  %s\n", recoverDash(rep.LastToolName, "not recorded"))
		if rep.LastToolErr != "" {
			fmt.Fprintf(stdout, "  error %s\n", rep.LastToolErr)
		}
	}

	if rep.InterruptReason != "" {
		fmt.Fprintln(stdout, "\ninterruption")
		fmt.Fprintf(stdout, "  %s\n", rep.InterruptReason)
	}

	if len(rep.DanglingToolCalls) > 0 {
		// The headline of the whole report, stated plainly: these calls ARE in
		// the history and have NO tool result, so the next request against this
		// history is a 400. Nothing euphemistic — "pending" would read as
		// "still running".
		fmt.Fprintf(stdout, "\ndangling tool calls (%d) — committed to the history, never answered:\n", len(rep.DanglingToolCalls))
		for _, id := range rep.DanglingToolCalls {
			fmt.Fprintf(stdout, "  - %s\n", id)
		}
	}

	if len(rep.Todos) > 0 {
		fmt.Fprintf(stdout, "\ntodos (last snapshot)\n")
		for _, todo := range rep.Todos {
			box := "[ ]"
			if todo.Done {
				box = "[x]"
			}
			fmt.Fprintf(stdout, "  %s %s\n", box, todo.Text)
		}
	}

	if asRepair {
		recoverRepairPlan(stdout, rep, start.workingDir)
	}

	fmt.Fprintln(stdout, "\nRECOVERY ADVICE")
	switch {
	case len(rep.DanglingToolCalls) > 0 || !rep.EndedCleanly:
		// The one action, spelled as the command to type, with the working dir
		// the journal recorded (the session's own project root — running it
		// anywhere else resumes the wrong session or none).
		fmt.Fprintf(stdout, "  Run \"late -recover\" in %s to resume this session with %d synthesised tool result(s).\n",
			recoverDash(start.workingDir, "<the session's working directory>"), len(rep.DanglingToolCalls))
		fmt.Fprintln(stdout, "  This command wrote nothing: the repair happens when that resume loads the history.")
	default:
		fmt.Fprintf(stdout, "  This journal ended cleanly — nothing to recover. Clear it with \"late recover clear %s\".\n", id)
	}
	return 0
}

// recoverRepairPlan prints what a repair WOULD do, and never does it (see the
// read-only rule on handleRecoverCommand). The count is the journal's — the
// last committed turn only — and the note below says so, because
// recovery.Repair's actual input is the history file, which may hold gaps this
// journal never saw. Printing a confident number without that caveat would have
// the user compare two different measurements and call one of them wrong.
func recoverRepairPlan(stdout io.Writer, rep recovery.Report, workingDir string) {
	fmt.Fprintln(stdout, "\nrepair plan (NOTHING WRITTEN — this command never edits a history)")
	if len(rep.DanglingToolCalls) == 0 {
		fmt.Fprintln(stdout, "  nothing to synthesise from this journal: every committed tool call has a result")
		return
	}
	fmt.Fprintf(stdout, "  would synthesise %d tool result(s), one per call below, each carrying:\n", len(rep.DanglingToolCalls))
	fmt.Fprintf(stdout, "    %s\n", recovery.CrashedToolCallNote)
	for _, id := range rep.DanglingToolCalls {
		fmt.Fprintf(stdout, "  - %s\n", id)
	}
	fmt.Fprintln(stdout, "  The journal only proves the LAST committed turn; `late -recover` recomputes the gaps")
	fmt.Fprint(stdout, "  from the history file itself, which may find more. Run \"late -recover\" in "+
		recoverDash(workingDir, "<the session's working directory>")+" to apply it.\n")
}

// recoverClear deletes one session's journal. A journal is a record of a run
// that is over: removing it loses the digest, not the session. The history file
// is never touched (read-only rule, above).
func recoverClear(stdout, stderr io.Writer, args []string) int {
	// The id is the argument, so there is nothing to reject wholesale here —
	// unlike `list`/`prune`, `clear` takes exactly one positional and no flags.
	// A flag is still a usage error rather than an id: `late recover clear
	// --json` must not delete the journal whose id happens to be "--json"-shaped
	// nor silently ignore a flag the user thought they were passing.
	for _, a := range args {
		if strings.HasPrefix(a, "-") && a != "-" {
			fmt.Fprintf(stderr, "Error: late recover clear takes no flags, got %q\n", a)
			recoverUsage(stderr)
			return 2
		}
	}
	if len(args) == 0 {
		fmt.Fprintln(stderr, "Error: late recover clear needs a session id (see `late recover list`)")
		recoverUsage(stderr)
		return 2
	}
	if len(args) > 1 {
		fmt.Fprintf(stderr, "Error: unexpected argument %q (one session id at most)\n", args[1])
		recoverUsage(stderr)
		return 2
	}
	id := args[0]
	path, err := recovery.JournalPath(id)
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		recoverUsage(stderr)
		return 2
	}
	// Existence is checked here rather than left to Delete, which treats a
	// missing file as success (correct for the shutdown path, useless for a
	// human): a user who mistyped an id must not be told it was cleared.
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			fmt.Fprintf(stderr, "Error: no recovery journal for session %q (%s)\n", id, path)
			return 1
		}
		fmt.Fprintf(stderr, "Error: cannot stat %s: %v\n", path, err)
		return 1
	}
	if err := recovery.Delete(id); err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	// The path is printed with the confirmation: "cleared" without the file it
	// removed is an assertion the reader cannot check.
	fmt.Fprintf(stdout, "Removed recovery journal for session %q (%s)\n", id, path)
	return 0
}

// recoverPrune drops journals older than recovery.OldestKeptDuration(). The age
// is printed with the count: "removed 3" without a boundary is a number the
// reader cannot reproduce or reason about.
func recoverPrune(stdout, stderr io.Writer) int {
	removed, err := recovery.Prune()
	if err != nil {
		// Prune reports the count it reached before failing, and that number is
		// already spent — journals are gone. Saying so on stderr keeps stdout
		// parseable while not letting the partial work be invisible.
		fmt.Fprintf(stderr, "Error: pruning recovery journals (%d already removed): %v\n", removed, err)
		return 1
	}
	fmt.Fprintf(stdout, "Removed %d recovery journal(s) older than %s.\n",
		removed, recoverAge(recovery.OldestKeptDuration()))
	return 0
}

// recoverShowArgs consumes `show`'s two verb-local flags. Matched by hand
// rather than with flag.NewFlagSet for the reason configJSONFlag documents:
// `show <id> --json` puts a positional first, where flag.Parse stops, so a
// trailing flag would be read as the id. Any other flag is reported, never
// swallowed — a typo'd --json must not print the human table and claim to be
// the JSON one.
func recoverShowArgs(args []string) (rest []string, asJSON, asRepair bool, err error) {
	for _, a := range args {
		switch a {
		case "--json", "-json":
			if asJSON {
				return nil, false, false, fmt.Errorf("%s given twice", a)
			}
			asJSON = true
		case "--repair", "-repair":
			if asRepair {
				return nil, false, false, fmt.Errorf("%s given twice", a)
			}
			asRepair = true
		default:
			if strings.HasPrefix(a, "-") && a != "-" {
				return nil, false, false, fmt.Errorf("unknown flag %q (the forms are --json and --repair)", a)
			}
			rest = append(rest, a)
		}
	}
	return rest, asJSON, asRepair, nil
}

// recoverRejectArgs gates the verbs that take nothing. Rejecting extra
// arguments rather than ignoring them is what makes `late recover list extra`
// a mistake the user hears about instead of a listing they half-trust.
// Returning a bool rather than a code keeps the call site one line; the caller
// returns 2, the usage having been printed here.
func recoverRejectArgs(verb string, args []string, stderr io.Writer) bool {
	if len(args) == 0 {
		return true
	}
	fmt.Fprintf(stderr, "Error: late recover %s takes no arguments, got %q\n", verb, strings.Join(args, " "))
	recoverUsage(stderr)
	return false
}

// recoverParseList accepts the argument list of `late recover list`: nothing,
// or exactly one --project. It deliberately does not reuse recoverRejectArgs,
// because list is the one verb with a flag, and it deliberately rejects
// anything else rather than ignoring it: a typo'd flag must not quietly widen
// the scope back to every project on the machine.
func recoverParseList(args []string, stderr io.Writer) (project bool, ok bool) {
	for _, a := range args {
		if a == "--project" || a == "-project" {
			if project {
				fmt.Fprintf(stderr, "Error: --project given more than once\n")
				recoverUsage(stderr)
				return false, false
			}
			project = true
			continue
		}
		fmt.Fprintf(stderr, "Error: late recover list takes at most one flag (--project), got %q\n", a)
		recoverUsage(stderr)
		return false, false
	}
	return project, true
}

// recoverRunStart holds what the highest-Seq run_started record attests to.
// recovery.Report deliberately carries the goal but neither the working dir nor
// the start timestamp (a Report is about the run's END), and the advice block
// cannot be written without them — so they are read here, off the same records,
// by the same "highest Seq wins" rule Analyze uses. That keeps a restarted run
// reporting the directory it last ran in, not the one it first ran in.
type recoverRunStart struct {
	workingDir string
	startedTS  string
	historyLen int
}

func recoverLastStart(recs []recovery.Record) recoverRunStart {
	var out recoverRunStart
	var best int64 = -1
	for _, r := range recs {
		if r.Kind != recovery.RunKindStarted || r.Seq < best {
			continue
		}
		best = r.Seq
		out = recoverRunStart{workingDir: r.WorkingDir, startedTS: r.TS, historyLen: r.HistoryLen}
	}
	return out
}

// recoverReportJSON is `show --json`'s document: the Report verbatim (embedded,
// so its fields and their tags are the schema and there is exactly one struct
// holding these numbers — the text report and the JSON report cannot disagree)
// plus the three facts the digest needs that a Report does not carry.
//
// Every addition is a NEW key, which is why the version stays 1. repaired_count
// is 0 in every document this command emits: nothing was repaired, here, ever.
type recoverReportJSON struct {
	// SchemaVersion is first in declaration order, so it is the first line of
	// the rendered document.
	SchemaVersion int `json:"schema_version"`
	recovery.Report
	// WorkingDir is the project root of the last run_started record — the
	// directory `late -recover` must run in.
	WorkingDir string `json:"working_dir,omitempty"`
	StartedTS  string `json:"started_ts,omitempty"`
	// JournalPath is the file this report was derived from.
	JournalPath string `json:"journal_path,omitempty"`
}

// recoverWriteJSON encodes one document: two-space indent for the human who
// cats it into a pager, plus the trailing newline MarshalIndent does not write.
// stdout carries the document and nothing else — a stray header would make the
// output unparseable, which is the only thing --json promises.
func recoverWriteJSON(stdout, stderr io.Writer, payload recoverReportJSON) int {
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		fmt.Fprintf(stderr, "Error: encoding recovery report: %v\n", err)
		return 1
	}
	if _, err := stdout.Write(append(data, '\n')); err != nil {
		fmt.Fprintf(stderr, "Error: writing recovery report: %v\n", err)
		return 1
	}
	return 0
}

// recoverUsage prints the synopsis and one line per verb. It goes to stderr on
// every error path (usage there explains a mistake and must stay cheap to
// read — there is no flag-package dump to mute because the verbs are matched by
// hand) and to stdout for `recover help`.
//
// The verb rows go through helptext rather than a hand-padded literal: this
// block used to pad its descriptions to column 21 while every other help surface
// in the binary moved to helptext.DescColumn, so `late recover` was a misaligned
// table. The synopsis stays a column-0 headline (recover_project_test.go's
// lineHasPrefix helper asserts it as a LINE starting at the left margin, so an
// indent here would break the pin) and says `Usage:` with a capital U because
// that is what the rest of the binary says.
func recoverUsage(w io.Writer) {
	fmt.Fprintln(w, recoverSynopsis)
	fmt.Fprintln(w)
	helptext.WriteRows(w, recoverVerbRows)
	for _, note := range recoverNotes {
		fmt.Fprintln(w)
		helptext.WriteParagraph(w, note)
	}
}

// recoverSynopsis is recover's headline line. It is long (102 bytes, past
// helptext.TextWidth) because dropping any alternative from it would remove a
// form the reader can actually type; a synopsis is one line by convention, and
// the column-0 pin above can only be satisfied by a single unbroken line.
const recoverSynopsis = "Usage: late recover [list | show <session id> [--json] [--repair] | clear <session id> | prune | help]"

// recoverVerbRows is the verb table: every verb `handleRecoverCommand`
// dispatches, in dispatch order, with the three `show` flag forms listed apart
// because they are three different answers (a digest, a document, a plan). The
// name cells are what the user types, so they are kept verbatim rather than
// normalised to one shape.
var recoverVerbRows = []helptext.Row{
	{Name: "list [--project]", Desc: "one row per journal, newest first (the default; --project limits it to this repo)"},
	{Name: "show <id>", Desc: "what the journal can prove about one run"},
	{Name: "show <id> --json", Desc: "the same report as one JSON document (schema_version 1), stdout only"},
	{Name: "show <id> --repair", Desc: "print the repair plan without running it"},
	{Name: "clear <id>", Desc: "delete that journal (journals only — never a session history)"},
	{Name: "prune", Desc: "delete journals older than the retention window"},
}

// recoverNotes is the prose tail: three rules a first-time caller needs, each
// one unwrapped paragraph handed to helptext.WriteParagraph so the wrapping is
// the renderer's and never a hand-counted literal. Order is what a reader hits
// first: the marker in the listing, then the flag that scopes it, then the
// read-only promise that decides where a repair actually happens.
var recoverNotes = []string{
	`CRASHED in a listing means "no run_finished record": killed, or dead before it could write one. A journal survives the session it describes.`,
	"--project matches the git repository root a journal last ran in, so a run started in a subdirectory counts as this project's.",
	`late recover never edits a history file and never needs an API key. Repairing a session happens where its history is already loaded: run "late -recover".`,
}

// recoverDisplayTS renders a journal timestamp for reading, falling back to the
// raw string when it is empty ("not recorded" — absence is the finding, and a
// zero time would be a lie) or when it is not RFC3339 (a foreign or hand-edited
// file: show the bytes rather than dropping them).
func recoverDisplayTS(ts string) string {
	if ts == "" {
		return "not recorded"
	}
	if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
		return t.UTC().Format(recoverTSLayout)
	}
	return ts
}

// recoverModTS renders an Entry's modification time as a journal stamp, for the
// rows whose records carry no timestamp at all.
func recoverModTS(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// recoverAge renders the retention window. Whole days print as "30d" rather
// than "720h0m0s", because the window is expressed in days and a reader must be
// able to compare it with the age of their own journals.
func recoverAge(d time.Duration) string {
	if d > 0 && d%(24*time.Hour) == 0 {
		return fmt.Sprintf("%dd", int64(d/(24*time.Hour)))
	}
	return d.String()
}

// recoverDash fills an absent field, with the reason for the absence spelled out
// rather than a bare dash: in this report "not recorded" means the dead process
// never journalled the fact, which is itself information, whereas "-" reads as
// "not applicable".
func recoverDash(value, whenEmpty string) string {
	if strings.TrimSpace(value) == "" {
		return whenEmpty
	}
	return value
}
