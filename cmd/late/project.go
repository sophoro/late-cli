package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"late/internal/projectmem"
)

// projectDefaultLimit is how many learnings `project learnings` prints when
// --limit is absent. It is projectmem.MaxLearnings rather than a CLI-local
// number so the terminal and the injected prompt block answer "what did the
// last runs learn?" with the same set.
const projectDefaultLimit = projectmem.MaxLearnings

// projectMaxLimit ceilings --limit. The ceiling protects the reader, not the
// writer: the file is append-only and never compacted, so a listing is the one
// place a human can accidentally ask for a thousand lines of JSONL rendered
// into a terminal.
const projectMaxLimit = 200

// projectStatusCountWindow bounds how many trailing learnings `project status`
// counts. The count is a fact about a file of unknown size, so it is a window
// and it says so: the label gets a "+" when the window is saturated rather
// than reporting a number that is quietly too small.
const projectStatusCountWindow = 1000

// projectTSLayout renders file mtimes and the state sidecar timestamp for a
// human. RFC3339 on disk stays RFC3339 on disk here too — dropping the zone
// (every stamp projectmem writes is UTC) buys columns back on a line that also
// carries a path.
const projectTSLayout = "2006-01-02 15:04:05"

// projectCLISource is the Source recorded for a learning written by this CLI.
// It is deliberately NOT "main": projectmem's Source field distinguishes the
// orchestrating session from its children, and a human typing at a shell is
// neither — "cli" keeps a hand-written learning attributable to a person
// rather than to a session that can be looked up.
const projectCLISource = "cli"

// projectCmdRoot resolves the project root the subcommand reports on. It is a
// package var for the same reason config_models.go's configModelStdin is
// (config_models.go:244) and config_menu.go's interactiveTerminalAvailable is
// (config_menu.go:1764): under `go test` the working directory is the package
// directory, and every test here needs its OWN project root — a temp dir —
// because these verbs write inside the resolved root. Without the indirection
// the tests would either mutate the repository they live in or be impossible
// to write at all.
var projectCmdRoot = resolveProjectCmdRoot

// projectCmdStdin is the stream `project note` reads ALL of. Same reasoning as
// projectCmdRoot: the whole contract of that verb ("an empty read is a
// refusal, never an empty NOTES.md") has to be testable against both an empty
// and a populated stream, and os.Stdin under `go test` is whatever the test
// binary inherited.
var projectCmdStdin io.Reader = os.Stdin

// resolveProjectCmdRoot is the production resolution: the git repository root
// when the current directory is inside one, the current directory otherwise.
// projectmem.Root already implements that fallback (internal/projectmem/
// projectmem.go:96), so this adds only the os.Getwd it needs and the one error
// that can come out of it — a deleted working directory. The root is never
// guessed at from a relative path and never left empty: `.late` is committed,
// so pointing it at the wrong directory puts memory in the wrong repository.
func resolveProjectCmdRoot() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("cannot determine the current working directory: %w", err)
	}
	return projectmem.Root(cwd), nil
}

// handleProjectCommand dispatches `late project` over the project memory
// directory (<project root>/.late: NOTES.md curated, learnings.jsonl
// append-only, state.json a sidecar) and returns the process exit code —
// main() os.Exit's with it, exactly like handleExpandCommand (expand.go:53)
// and handleConfigCommand (config_cmd.go:102). Writing only to the injected
// writers is what makes that possible: a verb that printed on os.Stdout or
// called os.Exit itself would be untestable and would skip the deferred
// cleanup the process relies on.
//
// THIS DIRECTORY IS COMMITTED BY DEFAULT. `.late` sits inside the repository,
// is not gitignored, and is not in the user's data dir — it is shared memory,
// reviewed in a diff like any other source file. That is why every verb prints
// the resolved root first: with a directory that travels with the checkout and
// a root that resolves to the git toplevel from any subdirectory, "whose memory
// am I reading?" must be answered on the screen rather than inferred.
//
// THE APPEND PATH NEVER REWRITES. `learn` performs one O_APPEND Write of one
// whole JSONL record plus an fsync (projectmem.AppendLearning) and opens no
// other writer's content, so two agents recording a learning at the same moment
// interleave whole lines instead of clobbering each other — which is why the
// append surface collides far less than any read-modify-write of a shared
// document would, and why the file grows without ever being compacted.
//
// `note` is the exception and the dangerous verb: it REPLACES the curated
// NOTES.md in full, which is the documented way to curate from a script, and is
// therefore one empty pipe away from deleting a project's curated memory. Hence
// the refusal below — an empty (or whitespace-only) stdin exits 1 and writes
// nothing, because the caller meant to send content and did not.
//
// Exit codes, matching the other subcommands:
//
//	0  success, including "no memory yet" (nothing written is not a failure)
//	1  unreadable file, failed write, blank learn text, or empty `note` stdin
//	2  unknown subcommand, unexpected argument, or a bad flag (usage on stderr)
//
// Output is plain text on every path: this runs over ssh, in CI and under a
// pipe, where a TTY may not exist and an escape sequence would corrupt the
// bytes being captured.
func handleProjectCommand(args []string, stdout, stderr io.Writer) int {
	// A bare `late project` is the status report: the question someone who
	// typed the shortest possible thing is asking is "what does this project
	// remember, if anything?" — and the answer must not depend on a TTY.
	if len(args) == 0 {
		return projectStatus(stdout, stderr)
	}
	verb, rest := args[0], args[1:]
	switch verb {
	case "-h", "-help", "--help", "help":
		// Help was asked for and help is given: stdout, exit 0. It is checked
		// before anything else, so `-h` alongside a mistake still explains the
		// command instead of billing the mistake first.
		projectUsage(stdout)
		return 0
	case "status":
		if !projectRejectArgs(verb, rest, stderr) {
			return 2
		}
		return projectStatus(stdout, stderr)
	case "notes":
		if !projectRejectArgs(verb, rest, stderr) {
			return 2
		}
		return projectNotes(stdout, stderr)
	case "note":
		if !projectRejectArgs(verb, rest, stderr) {
			return 2
		}
		return projectNote(projectCmdStdin, stdout, stderr)
	case "learn":
		return projectLearn(stdout, stderr, rest)
	case "learnings":
		return projectLearnings(stdout, stderr, rest)
	default:
		fmt.Fprintf(stderr, "Error: unknown late project subcommand %q\n", verb)
		projectUsage(stderr)
		return 2
	}
}

// projectRejectArgs gates the verbs that take nothing (recover.go:427 is the
// precedent). Ignoring `late project notes extra` would render a file the user
// did not ask about; rejecting it is one line of noise that keeps the listing
// trustworthy. Returns false after printing the reason and the usage — the
// caller turns that into exit 2.
func projectRejectArgs(verb string, args []string, stderr io.Writer) bool {
	if len(args) == 0 {
		return true
	}
	fmt.Fprintf(stderr, "Error: late project %s takes no arguments, got %q\n", verb, strings.Join(args, " "))
	projectUsage(stderr)
	return false
}

// projectRoot resolves the root for one verb and prints nothing: callers print
// it, because the line each verb writes about the root differs (status names
// the .late dir, notes sends it to stderr to keep stdout byte-pure).
func projectRoot(stderr io.Writer) (string, bool) {
	root, err := projectCmdRoot()
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return "", false
	}
	return root, true
}

// projectStatus reports what project memory exists. It is READ-ONLY by
// construction — os.Stat, one bounded tail read, and one state read — and
// creates nothing, including the .late directory itself: a status command that
// initialised the directory would make "has anything been written here?"
// unanswerable the second time you asked, and would dirty a checkout whose
// only sin was running a diagnostic.
func projectStatus(stdout, stderr io.Writer) int {
	root, ok := projectRoot(stderr)
	if !ok {
		return 1
	}
	fmt.Fprintf(stdout, "project: %s\n", root)

	dir := projectmem.Dir(root)
	if _, err := os.Stat(dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(stdout, "memory:  %s\n", dir)
			fmt.Fprintln(stdout, "  (not initialised — nothing has been written yet)")
			fmt.Fprintln(stdout, `  record a learning:  late project learn "<text>"`)
			fmt.Fprintln(stdout, "  curate the notes:   late project note < notes.md")
			return 0
		}
		// Any other failure (unreadable parent, permission) is a real error:
		// reporting "not initialised" would claim a fact the filesystem did not
		// confirm, and could send the user off to write into a directory they
		// cannot read.
		fmt.Fprintf(stderr, "Error: cannot inspect %s: %v\n", dir, err)
		return 1
	}

	fmt.Fprintf(stdout, "memory:  %s\n", dir)
	for _, path := range []string{projectmem.NotesPath(root), projectmem.LearningsPath(root), projectmem.StatePath(root)} {
		projectStatLine(stdout, path)
	}

	// The count is the tail window's length, not a full-file scan: the file is
	// append-only and unbounded, so the only bounded read of it is from the end
	// (see projectmem.TailLearnings). Saturation is printed as "N+".
	entries, err := projectmem.TailLearnings(root, projectStatusCountWindow, 0)
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	count := fmt.Sprintf("%d", len(entries))
	if len(entries) >= projectStatusCountWindow {
		count += "+"
	}
	fmt.Fprintf(stdout, "learnings: %s\n", count)

	// A missing or corrupt state.json is the zero State with a nil error by
	// design (projectmem.LoadState): the sidecar is an optimisation, so its
	// absence is reported as "none", never as a failure of this command.
	state, err := projectmem.LoadState(root)
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	updated := "never"
	if !state.UpdatedAt.IsZero() {
		updated = state.UpdatedAt.UTC().Format(projectTSLayout)
	}
	fmt.Fprintf(stdout, "state:     last session %s, updated %s\n", dashEmpty(state.LastSessionID), updated)
	return 0
}

// projectStatLine prints one path's exists/size/mtime. An absent file gets the
// word "absent" rather than being skipped: the three files are the whole memory
// surface, and a listing that quietly omits one cannot be diffed against what
// the verbs promise to write.
func projectStatLine(stdout io.Writer, path string) {
	info, err := os.Stat(path)
	switch {
	case err != nil && errors.Is(err, os.ErrNotExist):
		fmt.Fprintf(stdout, "  %-16s absent\n", filepath.Base(path))
	case err != nil:
		// Unreadable is not absent; the error text stands in for the columns it
		// replaces, exactly as recover.go's listing handles a broken journal.
		fmt.Fprintf(stdout, "  %-16s unreadable: %v\n", filepath.Base(path), err)
	default:
		fmt.Fprintf(stdout, "  %-16s %d bytes, modified %s\n",
			filepath.Base(path), info.Size(), info.ModTime().Format(projectTSLayout))
	}
}

// projectNotes prints NOTES.md verbatim.
//
// stdout carries the file's bytes and NOTHING else, so `late project notes >
// NOTES.md` round-trips exactly and `late project notes | grep` sees no header:
// the root line and every note go to stderr. That is expand.go's inline-mode
// contract (expand.go:380-391) applied to the file this command curates.
//
// It reads the file itself rather than projectmem.LoadNotes, because LoadNotes
// caps the read at NotesBudget (8192 bytes) — correct for prompt injection,
// where an unbounded NOTES.md must not eat the context window, and wrong here,
// where silently dropping the tail of the document the user asked to read would
// misrepresent their own file.
func projectNotes(stdout, stderr io.Writer) int {
	root, ok := projectRoot(stderr)
	if !ok {
		return 1
	}
	path := projectmem.NotesPath(root)
	fmt.Fprintf(stderr, "project: %s\n", root)

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// Missing notes is the normal state of a young project, not a
			// failure: exit 0 and say where the file would be.
			fmt.Fprintf(stderr, "(no notes yet: %s does not exist — curate it with: late project note < notes.md)\n", path)
			return 0
		}
		fmt.Fprintf(stderr, "Error: cannot read %s: %v\n", path, err)
		return 1
	}
	if len(bytes.TrimSpace(data)) == 0 {
		fmt.Fprintf(stderr, "(%s exists but holds no content: 0 bytes of curated memory)\n", path)
	}
	if _, err := stdout.Write(data); err != nil {
		fmt.Fprintf(stderr, "Error: writing notes: %v\n", err)
		return 1
	}
	return 0
}

// projectNote reads ALL of in and replaces NOTES.md with it. This is the
// destructive verb: it is a full rewrite of curated content (projectmem.
// SaveNotes → temp file → fsync → rename), intended for scripts and editors —
// `late project note < notes.md`, `git show HEAD:.late/NOTES.md | late project
// note` — and not for an interactive editor, which should open the file.
//
// An empty or whitespace-only in is REFUSED with exit 1 and no write. The
// caller of a redirect always meant to send content; `late project note <
// /dev/null`, an aborted heredoc, or an upstream command that printed nothing
// all reach this function as zero bytes, and the only possible reading of zero
// bytes is "the send failed" — never "delete everything I have curated". A
// deliberate wipe is a different action with a different shape: delete the
// file.
func projectNote(in io.Reader, stdout, stderr io.Writer) int {
	root, ok := projectRoot(stderr)
	if !ok {
		return 1
	}
	path := projectmem.NotesPath(root)
	fmt.Fprintf(stdout, "project: %s\n", root)

	data, err := io.ReadAll(in)
	if err != nil {
		// A partial read is refused too: half a document written as NOTES.md
		// would replace the whole of the old one.
		fmt.Fprintf(stderr, "Error: reading stdin: %v — nothing was written\n", err)
		return 1
	}
	if len(bytes.TrimSpace(data)) == 0 {
		fmt.Fprintln(stderr, "Error: stdin held no content, and `late project note` REPLACES NOTES.md — refusing to overwrite curated memory with nothing; nothing was written.")
		fmt.Fprintf(stderr, "       pipe the new notes in (late project note < notes.md); to delete them on purpose, remove %s.\n", path)
		return 1
	}
	if err := projectmem.SaveNotes(root, string(data)); err != nil {
		fmt.Fprintf(stderr, "Error: writing %s: %v\n", path, err)
		return 1
	}
	fmt.Fprintf(stdout, "wrote %d bytes to %s\n", len(data), path)
	return 0
}

// projectLearn appends one learning with source "cli". Positional words are
// joined with single spaces so both `learn "a phrase"` and `learn a phrase`
// record the same sentence — quoting is a shell concern, and a memory tool
// that silently records only the first word of an unquoted sentence would lose
// the rest of the user's note.
//
// Nothing here rewrites the file: one record, one append, one fsync. Lines are
// flattened and capped by projectmem.AppendLearning itself, so a multi-paragraph
// paste still lands as one parseable record.
func projectLearn(stdout, stderr io.Writer, args []string) int {
	// The text is validated before the root is resolved: an error about the
	// command line must not depend on the filesystem (expand.go:126 is the same
	// rule), and a refusal must not have touched anything.
	text := strings.TrimSpace(strings.Join(args, " "))
	if text == "" {
		fmt.Fprintln(stderr, `Error: late project learn needs the text to remember: late project learn "<one line>" — nothing was written`)
		return 1
	}
	root, ok := projectRoot(stderr)
	if !ok {
		return 1
	}
	if err := projectmem.AppendLearning(root, projectCLISource, text); err != nil {
		fmt.Fprintf(stderr, "Error: recording the learning: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "project: %s\n", root)
	fmt.Fprintf(stdout, "recorded 1 learning (append-only) in %s\n", projectmem.LearningsPath(root))
	return 0
}

// projectLearnings prints the trailing learnings, newest first. Newest-first
// is the listing order a human scans ("what did we learn recently?"), while
// projectmem.TailLearnings returns oldest→newest on purpose (prompt order) —
// so the reversal happens here, at the display edge, and the package keeps one
// storage-shaped answer.
func projectLearnings(stdout, stderr io.Writer, args []string) int {
	fs := flag.NewFlagSet("learnings", flag.ContinueOnError)
	// The flag package's own output and Usage are muted, as in expand.go:56-61:
	// ContinueOnError would otherwise append the whole per-flag dump to its own
	// parse message, and a one-word typo should cost a hint, not a screenful.
	var parseOut bytes.Buffer
	fs.SetOutput(&parseOut)
	fs.Usage = func() {}
	limit := fs.Int("limit", projectDefaultLimit, "max learnings to print (1..200)")
	if err := fs.Parse(args); err != nil {
		reason := strings.TrimSpace(parseOut.String())
		if reason == "" {
			reason = "the flag is not defined"
		}
		fmt.Fprintf(stderr, "Error: unknown flag for %q: %s\n", "late project learnings", reason)
		projectUsage(stderr)
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "Error: unexpected argument %q for `late project learnings`\n", fs.Arg(0))
		projectUsage(stderr)
		return 2
	}

	root, ok := projectRoot(stderr)
	if !ok {
		return 1
	}
	want := clampProjectLimit(*limit)
	entries, err := projectmem.TailLearnings(root, want, 0)
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "project: %s\n", root)
	if len(entries) == 0 {
		// No learnings file is the empty case, not an error (TailLearnings
		// returns nil, nil for it): exit 0 so `... && next` keeps going.
		fmt.Fprintln(stdout, "no learnings yet")
		return 0
	}
	fmt.Fprintf(stdout, "%d learning%s, newest first:\n", len(entries), projectPlural(len(entries)))
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		// "[ts] source: text" — the source is what makes an entry attributable
		// across a batch of children, so it is printed, not assumed.
		fmt.Fprintf(stdout, "[%s] %s: %s\n", dashEmpty(e.TS), dashEmpty(e.Source), e.Text)
	}
	return 0
}

// clampProjectLimit applies --limit. A non-positive limit is the default rather
// than "print nothing" (printing nothing for a typo reads as an empty memory),
// and the ceiling holds whoever asks for 1e9 — the limit protects the reader.
func clampProjectLimit(limit int) int {
	if limit <= 0 {
		return projectDefaultLimit
	}
	if limit > projectMaxLimit {
		return projectMaxLimit
	}
	return limit
}

// projectPlural keeps a count line honest without a dependency.
func projectPlural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// projectUsage is the whole help text: the synopsis, one line per verb, and the
// two facts a first-time caller needs (where the directory is, and that it is
// committed). It goes to stdout for `help` and to stderr on every error path,
// where it explains a mistake and must stay cheap to read — there is no
// flag-package dump here because the verbs are matched by hand.
func projectUsage(w io.Writer) {
	fmt.Fprint(w, `usage: late project [status | notes | note | learn "<text>" | learnings [--limit N] | help]

  status                 what this project remembers (the default; read-only, creates nothing)
  notes                  print .late/NOTES.md verbatim (bytes on stdout, notes on stderr)
  note                   read ALL of stdin and REPLACE NOTES.md (empty stdin is refused)
  learn "<text>"         append one learning, source "cli" (append-only, never rewrites)
  learnings [--limit N]  print learnings newest first (default 30, clamped to 1..200)
  help                   this text

Project memory lives in <project root>/.late — NOTES.md (curated, rewritten whole
by `+"`note`"+`), learnings.jsonl (append-only), state.json (which session wrote
last). The root is the git repository root when the current directory is inside
one, and the current directory otherwise.

That directory is COMMITTED BY DEFAULT: it is shared memory, diffed and reviewed
like source. Every verb prints the root it acted on. Exit codes: 0 success,
1 unreadable or refused, 2 bad subcommand or flag.
`)
}
