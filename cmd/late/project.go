package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"late/internal/helptext"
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

// projectSearchDefaultLimit / projectSearchMaxLimit are `project search`
// --limit's default and ceiling, and they are the CLI's mirror of the package's
// retrieveDefaultLimit / retrieveMaxLimit rather than independent numbers: a
// human at a shell and an agent calling the project_memory tool should get the
// same width of answer out of one query. Eight is what a terminal reader
// actually scans; 50 is what a `--json | jq` dump can usefully carry, and both
// bound the cost of computing Why.
const (
	projectSearchDefaultLimit = 8
	projectSearchMaxLimit     = 50
)

// projectKindHint is the kind vocabulary in one string, printed wherever a bad
// -kind is refused. It is written out rather than derived from projectmem
// because it is help text for a human: the order is "what a constraint is, then
// what went wrong, then what was settled, then how it was proven, then the rest",
// which is the order a person chooses among them.
const projectKindHint = "constraint | gotcha | decision | verification | other"

// projectUnreadableNotePrefix is the opening of the Note projectmem.Query
// returns when the log exists but cannot be read (EACCES, EIO). It is matched
// here — not re-derived — because the CLI must not render that as "nothing
// recorded": "I could not read it" and "there is nothing in there" are
// different facts, and only one of them is exit 0.
const projectUnreadableNotePrefix = "project memory could not be read"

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
// main() os.Exit's with it, exactly like `handleExpandCommand` in expand.go and
// `handleConfigCommand` in config_cmd.go. Writing only to the injected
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
// `search` is the human-facing half of the retrieval layer: it calls the same
// projectmem.Query that the project_memory tool's "search" action calls, so a
// fact an agent was shown at session start is findable from a shell with the
// same words, and a terminal where a human goes looking for one is the surface
// that must not upgrade a recency fallback into a relevance claim. It reads one
// bounded tail, writes nothing, and reports the package's Note verbatim.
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
	case "search":
		return projectSearch(stdout, stderr, rest)
	default:
		fmt.Fprintf(stderr, "Error: unknown late project subcommand %q\n", verb)
		projectUsage(stderr)
		return 2
	}
}

// projectRejectArgs gates the verbs that take nothing (`recoverRejectArgs` in
// recover.go is the precedent). Ignoring `late project notes extra` would render
// a file the user did not ask about; rejecting it is one line of noise that keeps
// the listing trustworthy. Returns false after printing the reason and the
// usage — the caller turns that into exit 2.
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
// the root line and every note go to stderr. That is the inline-mode contract of
// `expandOriginal` in expand.go, applied to the file this command curates.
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

// projectStringList collects a repeatable flag (`-path`, `-tag`), the
// config_diff.go configStringList precedent (config_diff.go:424-441): the flag
// package calls Set once per occurrence, so repeating the flag accumulates
// rather than overwrites, and a caller never has to hand-split a comma list.
type projectStringList []string

// String is nil-safe on purpose: flag.PrintDefaults calls it on the zero value
// before any Set has run, and the -h path must not be able to panic.
func (l *projectStringList) String() string {
	if l == nil {
		return ""
	}
	return strings.Join(*l, ",")
}

func (l *projectStringList) Set(value string) error {
	*l = append(*l, value)
	return nil
}

// projectLearn appends one learning with source "cli". Positional words are
// joined with single spaces so both `learn "a phrase"` and `learn a phrase`
// record the same sentence — quoting is a shell concern, and a memory tool
// that silently records only the first word of an unquoted sentence would lose
// the rest of the user's note.
//
// The facets (-key, -kind, -path, -tag) are what make that sentence findable
// later: -key names a logical slot so a later record supersedes this one at
// read time without rewriting the log, -kind says how the fact should be used,
// and -path/-tag are the addresses a search and the injected prompt block match
// against. Apart from the -path relativisation below they are passed RAW to
// AppendFact, which owns normalisation (NormalizeKey / ValidKind /
// NormalizePaths / NormalizeTags); the only value validated here first is -kind,
// because AppendFact DISCARDS an unknown kind silently and a human typing
// "--kind contrain" deserves the vocabulary rather than a facet that quietly
// vanished.
//
// THE -path VALUES ARE RELATIVISED BEFORE THE RECORD IS BUILT, which is the
// write-side mirror of what projectSearch already does to a -path filter, and of
// internal/tool's relativizePaths for project_memory action "append". Storage
// keys a fact by its repo-relative form — NormalizePaths refuses to store an
// absolute one, because a committed memory file must not leak a home layout —
// while the path a human actually has at a shell is the absolute one the
// terminal just printed. RelativizePath converts an absolute path inside the
// root, returns a relative path untouched, and returns "" for anything it cannot
// map. This is one step on the RAW values, not a second normalisation:
// NormalizePaths still owns the stored form.
//
// A -path that maps to nothing is OUTSIDE this project. When EVERY supplied
// -path is unmappable that is a typo and not a fact about the repository, so the
// whole learn is refused (exit 2, the same wording projectSearch uses) and
// NOTHING is written — not even the .late directory. When only some of them are,
// the learning IS recorded with the mappable addresses and every dropped value
// is named on stderr with the root, because a facet that silently disappeared is
// a fact that will never surface on the file it claimed to be about.
//
// Flags come BEFORE the text. Go's flag package stops parsing at the first
// non-flag argument, and the alternative — pre-scanning the arguments for
// "-path value" pairs by hand — would have to guess where the sentence starts,
// which is a worse failure than a flag that lands inside the fact. The usage
// says so.
//
// Nothing here rewrites the file: one record, one append, one fsync. Lines are
// flattened and capped by projectmem.AppendFact itself, so a multi-paragraph
// paste still lands as one parseable record.
func projectLearn(stdout, stderr io.Writer, args []string) int {
	fs := flag.NewFlagSet("learn", flag.ContinueOnError)
	// The flag package's own output and Usage are muted, exactly as
	// `handleExpandCommand` mutes them in expand.go: ContinueOnError would
	// otherwise append the whole per-flag dump to its own parse message, and a
	// one-word typo should cost a hint, not a screenful.
	var parseOut bytes.Buffer
	fs.SetOutput(&parseOut)
	fs.Usage = func() {}
	key := fs.String("key", "", "logical slot this fact updates: a newer record with the same key supersedes the older one (the log is never rewritten)")
	kind := fs.String("kind", "", "what the fact is for: "+projectKindHint)
	var paths, tags projectStringList
	fs.Var(&paths, "path", "repo-relative file this fact is about (repeatable)")
	fs.Var(&tags, "tag", "lowercase label for this fact (repeatable)")
	if err := fs.Parse(args); err != nil {
		reason := strings.TrimSpace(parseOut.String())
		if reason == "" {
			reason = "the flag is not defined"
		}
		fmt.Fprintf(stderr, "Error: unknown flag for %q: %s\n", "late project learn", reason)
		projectUsage(stderr)
		return 2
	}

	// A bad -kind is a command-line mistake and must cost exit 2 before the
	// filesystem is consulted or anything is written, exactly like a blank text:
	// ValidKind lowercases and returns "" for anything outside the vocabulary,
	// so `--kind GOTCHA` is accepted and stored as "gotcha".
	kindWanted := ""
	if raw := strings.TrimSpace(*kind); raw != "" {
		if kindWanted = projectmem.ValidKind(raw); kindWanted == "" {
			fmt.Fprintf(stderr, "Error: unknown kind %q for `late project learn`; allowed kinds: %s\n", raw, projectKindHint)
			projectUsage(stderr)
			return 2
		}
	}

	// The text is validated before the root is resolved — the same rule
	// `handleExpandCommand` states before it opens the archive store: an error
	// about the command line must not depend on the filesystem, and a refusal
	// must not have touched anything.
	text := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if text == "" {
		fmt.Fprintln(stderr, `Error: late project learn needs the text to remember: late project learn "<one line>" — nothing was written`)
		return 1
	}
	root, ok := projectRoot(stderr)
	if !ok {
		return 1
	}
	// The -path decision needs the root, so — exactly as in projectSearch — it is
	// made immediately after the root is resolved and still before anything is
	// written.
	pathsWanted, pathsDropped := relativizeProjectPaths(root, paths)
	if len(paths) > 0 && len(pathsWanted) == 0 {
		// Every address the caller named lies outside this project: nothing can
		// be recorded honestly about it, and a record whose only facet was
		// thrown away would teach the reader to trust a path facet the log does
		// not carry. Refused with no write and no directory.
		for _, raw := range pathsDropped {
			fmt.Fprintf(stderr, "Error: -path %q is outside the project root %s, so no learning in it can name that file — pass a path inside the project (repo-relative form works too)\n", raw, root)
		}
		fmt.Fprintln(stderr, "Error: every --path on this learning is outside the project root — nothing was written")
		projectUsage(stderr)
		return 2
	}
	if len(pathsDropped) > 0 {
		// Partial: the fact is written and the mappable addresses ride with it,
		// but each dropped value is named — the alternative is a learning whose
		// facet list quietly differs from the one the caller typed.
		for _, raw := range pathsDropped {
			fmt.Fprintf(stderr, "warning: -path %q is outside the project root %s, so it is NOT recorded on this learning — pass a path inside the project (repo-relative form works too)\n", raw, root)
		}
	}
	stored, written, err := projectmem.AppendFact(root, projectCLISource, projectmem.Fact{
		Text:  text,
		Key:   *key,
		Kind:  kindWanted,
		Paths: pathsWanted,
		Tags:  tags,
	})
	if err != nil {
		fmt.Fprintf(stderr, "Error: recording the learning: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "project: %s\n", root)
	if !written {
		// The dedup guard declined the write: the fact is already in the log, so
		// this is success (exit 0) with no append — but NOT the "recorded 1
		// learning" line, which would report a write this command did not
		// perform. The timestamp printed is the existing record's, which is the
		// only honest date for the fact.
		fmt.Fprintf(stdout, "already recorded (%s) — nothing written\n", dashEmpty(stored.TS))
		return 0
	}
	fmt.Fprintf(stdout, "recorded 1 learning (append-only) in %s%s\n",
		projectmem.LearningsPath(root), projectFacetSuffix(stored))
	return 0
}

// relativizeProjectPaths maps `learn`'s raw -path values into the repo-relative
// form a stored fact is keyed by, and reports the ones that could not be mapped.
// It is the CLI's copy of internal/tool's relativizePaths (project_memory action
// "append") for the same reason: an absolute path reaches NormalizePaths as a
// value it refuses, so relativising first is the only way the most common shape
// of a pasted path records a facet at all instead of losing it silently.
//
// Deliberately not a normalisation: it runs once over the RAW caller values, and
// NormalizePaths still owns the stored form (truncation, ".." rejection, the
// MaxPaths cap, de-dup). An empty input returns a nil `kept`, which keeps the
// nil-vs-empty distinction the read path cares about exactly as it was before
// this step existed.
func relativizeProjectPaths(root string, in []string) (kept, dropped []string) {
	for _, raw := range in {
		if rel := projectmem.RelativizePath(root, raw); rel != "" {
			kept = append(kept, rel)
		} else {
			dropped = append(dropped, raw)
		}
	}
	return kept, dropped
}

// projectFacetSuffix renders the facets a record survived with, for the line
// that reports the write: " (key=… kind=… paths=… tags=…)". It reads the
// RETURNED Learning rather than the flags, because AppendFact normalises every
// one of them (a key is slugified, an unknown kind is dropped, absolute paths
// are refused, lists are capped) — reporting what was asked for would claim
// facets the record does not have. Empty facets are omitted rather than printed
// as "key=", so a plain `learn "<text>"` reports exactly what it always did.
func projectFacetSuffix(l projectmem.Learning) string {
	parts := make([]string, 0, 4)
	if l.Key != "" {
		parts = append(parts, "key="+l.Key)
	}
	if l.Kind != "" {
		parts = append(parts, "kind="+l.Kind)
	}
	if len(l.Paths) > 0 {
		parts = append(parts, "paths="+strings.Join(l.Paths, ","))
	}
	if len(l.Tags) > 0 {
		parts = append(parts, "tags="+strings.Join(l.Tags, ","))
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, " ") + ")"
}

// projectLearnings prints the trailing learnings, newest first. Newest-first
// is the listing order a human scans ("what did we learn recently?"), while
// projectmem.TailLearnings returns oldest→newest on purpose (prompt order) —
// so the reversal happens here, at the display edge, and the package keeps one
// storage-shaped answer.
func projectLearnings(stdout, stderr io.Writer, args []string) int {
	fs := flag.NewFlagSet("learnings", flag.ContinueOnError)
	// The flag package's own output and Usage are muted, exactly as
	// `handleExpandCommand` mutes them in expand.go: ContinueOnError would
	// otherwise append the whole per-flag dump to its own parse message, and a
	// one-word typo should cost a hint, not a screenful.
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
		// across a batch of children, so it is printed, not assumed. A keyed
		// entry shows its key too, because a key is the only hint in a listing
		// that two lines describe the SAME slot and one of them is stale.
		// (Supersede collapsing is a read-time property of the retrieval layer,
		// so this listing — a plain tail, one read — shows both records and
		// cannot report how many are shadowed; `search` prints that count.)
		source := dashEmpty(e.Source)
		if e.Key != "" {
			source += " [" + e.Key + "]"
		}
		fmt.Fprintf(stdout, "[%s] %s: %s\n", dashEmpty(e.TS), source, e.Text)
	}
	return 0
}

// projectSearch is the pull tier for a human: one query over the whole log,
// rendered with the package's honesty fields intact.
//
// It goes through projectmem.Query rather than filtering TailLearnings here, so
// the terminal and the project_memory tool's "search" action cannot disagree —
// a retrieval surface where `late project search` finds a fact the agent was
// never shown (or the reverse) is worse than either alone.
//
// Three rules hold the rendering honest:
//
//   - Ranked decides the label, never the caller's hope. When Ranked is false
//     the order is recency and the line says so in plain words, mirroring the
//     tool's "NOT ranked by relevance — recency fallback". A list a person may
//     act on must not be able to imply a judgement the scorer did not make.
//   - Result.Note is ALWAYS printed. It is where "the scan was partial", "1
//     superseded", "no candidate cleared the score floor" and "I could not read
//     this" live; suppressing it would make a hedged answer look certain.
//   - An unreadable memory is not an empty one. Query never errors, so the only
//     channel for that fact is the Note's prefix; matching it is what keeps
//     "could not be read" from printing as "nothing recorded yet", and it is
//     the one answer that leaves a search exiting 1 (alongside a root the CLI
//     could not resolve).
//
// Otherwise exit codes match the other verbs: 2 for a command-line mistake,
// 0 for "nothing matched" and for an empty memory. A bad -kind is decided
// before any filesystem access; a -path that points outside the project is the
// one command-line mistake that cannot be judged without the root, so it is
// decided immediately after the root is resolved and still before the log is
// read.
func projectSearch(stdout, stderr io.Writer, args []string) int {
	// Flags and query words are separated BEFORE the flag package sees them, so
	// a flag may appear on either side of the query: `search podman --json` is
	// what a shell user types (the thing they are hunting for first, the output
	// format remembered afterwards), and FlagSet would otherwise swallow
	// "--json" into the query text. `learn` deliberately keeps native parsing —
	// there the words after the first ARE the fact, dashes and all.
	flagArgs, words, err := splitProjectSearchArgs(args)
	if err != nil {
		fmt.Fprintf(stderr, "Error: late project search: %v\n", err)
		projectUsage(stderr)
		return 2
	}

	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	var parseOut bytes.Buffer
	fs.SetOutput(&parseOut)
	fs.Usage = func() {}
	path := fs.String("path", "", "only learnings that name this repo-relative file")
	key := fs.String("key", "", "only learnings recorded under this logical key")
	kind := fs.String("kind", "", "only learnings of this kind: "+projectKindHint)
	limit := fs.Int("limit", projectSearchDefaultLimit, fmt.Sprintf("max hits to print (1..%d)", projectSearchMaxLimit))
	explain := fs.Bool("explain", false, "also print why each hit matched, plus its key/kind/paths")
	asJSON := fs.Bool("json", false, "encode the whole result as one JSON document on stdout (root and notes go to stderr)")
	if err := fs.Parse(flagArgs); err != nil {
		reason := strings.TrimSpace(parseOut.String())
		if reason == "" {
			reason = "the flag is not defined"
		}
		fmt.Fprintf(stderr, "Error: unknown flag for %q: %s\n", "late project search", reason)
		projectUsage(stderr)
		return 2
	}

	query := strings.TrimSpace(strings.Join(words, " "))
	// An empty query is legitimate ONLY with a filter: with one, the answer is a
	// listing of that key/path/kind newest-first, which Query labels as recency.
	// With neither there is nothing to rank and nothing to filter, and printing
	// the tail would look like a search result while being `learnings` by
	// another name — so it is refused rather than answered.
	filtered := strings.TrimSpace(*path) != "" || strings.TrimSpace(*key) != "" || strings.TrimSpace(*kind) != ""
	if query == "" && !filtered {
		fmt.Fprintln(stderr, `Error: late project search needs something to look for: late project search "<text>" [-path P] [-key K] [-kind KIND] — or drop the query and filter by -path/-key/-kind`)
		projectUsage(stderr)
		return 2
	}
	// Validated before the root is resolved, by `handleExpandCommand`'s rule that
	// a command-line error must not depend on the filesystem: a bad kind is
	// a command-line mistake, and an unknown kind would also match nothing —
	// reporting an empty search for a typo would blame the memory for the typo.
	kindWanted := ""
	if raw := strings.TrimSpace(*kind); raw != "" {
		if kindWanted = projectmem.ValidKind(raw); kindWanted == "" {
			fmt.Fprintf(stderr, "Error: unknown kind %q for `late project search`; allowed kinds: %s\n", raw, projectKindHint)
			projectUsage(stderr)
			return 2
		}
	}

	root, ok := projectRoot(stderr)
	if !ok {
		return 1
	}
	// The -path filter is matched against STORED paths, which are always
	// repo-relative (NormalizePaths refuses to store an absolute one), while the
	// path a human actually has is the one the terminal just printed:
	// `late project search podman -path "$(pwd)/internal/tui/state.go"`.
	// RelativizePath is the query-side half of that storage rule — the same
	// conversion FocusOptions.Root does for the ambient tier — so the CLI accepts
	// exactly the paths it prints. A path that maps to nothing is OUTSIDE this
	// project, and that is refused here rather than handed to Query, which could
	// only answer "rejected: not repo-relative": true of the string, wrong about
	// the cause, and a message that sends the user off to rewrite a path that was
	// already right. (It cannot be silently dropped either: a search whose filter
	// quietly disappeared answers a different question than the one asked.)
	pathWanted := strings.TrimSpace(*path)
	if pathWanted != "" {
		rel := projectmem.RelativizePath(root, pathWanted)
		if rel == "" {
			fmt.Fprintf(stderr, "Error: -path %q is outside the project root %s, so no learning in it can name that file — pass a path inside the project (repo-relative form works too)\n", *path, root)
			projectUsage(stderr)
			return 2
		}
		pathWanted = rel
	}
	want := clampProjectSearchLimit(*limit)
	res := projectmem.Query(root, projectmem.QuerySpec{
		Query: query,
		Path:  pathWanted,
		Key:   *key,
		Kind:  kindWanted,
		Limit: want,
	})
	unreadable := strings.HasPrefix(res.Note, projectUnreadableNotePrefix)

	if *asJSON {
		// stdout carries the document and NOTHING else (recoverWriteJSON's
		// contract); the root and the Note go to stderr so a `| jq` stays clean
		// while a person at a terminal still sees which project was searched.
		// The Note rides inside the document too — it is printed as well because
		// a human piping into jq reads stderr, and a caveat nobody sees is a
		// caveat that silently upgrades a fallback into an answer.
		fmt.Fprintf(stderr, "project: %s\n", root)
		if res.Note != "" {
			fmt.Fprintf(stderr, "note: %s\n", res.Note)
		}
		if code := projectWriteSearchJSON(stdout, stderr, res, want); code != 0 {
			return code
		}
	} else {
		fmt.Fprintf(stdout, "project: %s\n", root)
		// The path is echoed in the form Query matched on (repo-relative), as the
		// key already is: the line documents the search that ran, and an absolute
		// filter that was silently rewritten into something else would leave the
		// reader comparing the header against a filter that does not exist.
		fmt.Fprintf(stdout, "search: %s\n", describeProjectSearch(query, pathWanted, *key, kindWanted, want))
		// Ranked decides the label. This is the surface where a person decides
		// whether to act on the order, so a recency fallback says so with the
		// tool's own words rather than with a header the reader has to
		// cross-reference against the scores.
		if res.Ranked {
			fmt.Fprintln(stdout, "Ranked by relevance, best first.")
		} else {
			fmt.Fprintln(stdout, "NOT ranked by relevance — recency fallback. Do not read this order as relevance.")
		}
		if res.Note != "" {
			fmt.Fprintf(stdout, "note: %s\n", res.Note)
		}
		fmt.Fprintf(stdout, "%d hit%s from %d candidate%s (scanned %d record%s, %d superseded):\n",
			len(res.Hits), projectPlural(len(res.Hits)),
			res.Total, projectPlural(res.Total),
			res.Scanned, projectPlural(res.Scanned),
			res.Superseded)
		if len(res.Hits) == 0 {
			// Three different nothings, said three different ways: could not
			// read, nothing ever recorded, and nothing matched.
			switch {
			case unreadable:
				fmt.Fprintln(stdout, `(no hits because the memory could not be read — this is NOT "nothing recorded"; see the note above)`)
			case res.Scanned == 0:
				fmt.Fprintln(stdout, `no learnings recorded yet — record one with: late project learn "<one line>"`)
			default:
				fmt.Fprintln(stdout, "no learnings matched — widen the query, or drop a -path/-key/-kind filter (the note above says why nothing scored)")
			}
		}
		for _, h := range res.Hits {
			// "score | [ts] source: text" — the score is printed even when it is
			// the 0 of a recency fallback, because 0 is itself the cue that
			// nothing matched: a hit with no number would look identical either
			// way.
			fmt.Fprintf(stdout, "%.2f | [%s] %s: %s\n", h.Score, dashEmpty(h.Entry.TS), dashEmpty(h.Entry.Source), h.Entry.Text)
			if !*explain {
				continue
			}
			fmt.Fprintf(stdout, "      why: %s\n", dashEmpty(strings.TrimSpace(h.Why)))
			if facets := projectExplainFacets(h.Entry); facets != "" {
				fmt.Fprintf(stdout, "      %s\n", facets)
			}
		}
	}

	if unreadable {
		// Stated once for both output modes, and AFTER the document is written:
		// stdout's bytes stay parseable either way, and exit 1 is the only place
		// "I could not read it" becomes a status.
		fmt.Fprintln(stderr, "Error: project memory could not be read — the empty result is that failure, not an empty memory.")
		return 1
	}
	return 0
}

// projectSearchFlags names `search`'s flags so the argument splitter can tell a
// value flag from a boolean one — the only thing the flag package itself knows
// that the splitter has to know too. An unrecognised dash-token is NOT listed
// and therefore goes to FlagSet untouched, which is what makes a mistyped flag
// exit 2 instead of being searched for as a word.
var (
	projectSearchValueFlags = map[string]bool{"path": true, "key": true, "kind": true, "limit": true}
	projectSearchBoolFlags  = map[string]bool{"explain": true, "json": true}
)

// splitProjectSearchArgs separates `search`'s flags from its query words.
//
// It exists because Go's flag package stops parsing at the first non-flag
// argument: `search podman --json` would otherwise search for the two words
// "podman" and "--json" and print a text table the caller piped into jq. The
// query is a search string, not a payload, so a flag is recognised wherever it
// appears.
//
// Rules:
//
//   - "-flag", "--flag", "-flag=value" and "--flag=value" are all flags; a
//     value flag consumes the next argument when it did not carry "=value", and
//     a boolean flag never does;
//   - "--" ends flag scanning, so a query that must contain a literal
//     dash-word can have one: `search -- --foo bar`. The terminator itself is
//     dropped — the words are already collected separately from the flags, so
//     FlagSet has nothing left to stop at;
//   - a lone "-" is a word, not a flag;
//   - an unknown dash-token is passed through untouched so FlagSet reports it
//     (exit 2 + usage) rather than this function inventing a verdict;
//   - a value flag at the end of the line is an error here, because the caller
//     asked for something this command line cannot mean.
//
// Order within each half is preserved, so the query keeps the user's word order
// (and the index, which re-tokenises it, is order-independent anyway).
func splitProjectSearchArgs(args []string) (flagArgs, words []string, err error) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return flagArgs, append(words, args[i+1:]...), nil
		}
		name := ""
		if len(a) > 1 && a[0] == '-' {
			name = strings.TrimLeft(a, "-")
		}
		if name == "" || name[0] == '=' {
			words = append(words, a) // "-", "--=", or an ordinary word
			continue
		}
		base, _, hasValue := strings.Cut(name, "=")
		switch {
		case projectSearchValueFlags[base]:
			flagArgs = append(flagArgs, a)
			if hasValue {
				continue
			}
			if i+1 >= len(args) {
				return nil, nil, fmt.Errorf("flag %q needs a value", a)
			}
			i++
			flagArgs = append(flagArgs, args[i])
		case projectSearchBoolFlags[base], hasValue:
			// A boolean flag takes no separate value; "-flag=x" is
			// self-contained whatever the flag is.
			flagArgs = append(flagArgs, a)
		default:
			// Not one of ours: hand it to FlagSet, which will call it
			// undefined (exit 2) instead of letting a typo become a search term.
			flagArgs = append(flagArgs, a)
		}
	}
	return flagArgs, words, nil
}

// projectExplainFacets is -explain's facet line: the address a hit carries
// beyond its text, which is what lets a reader see WHY the scorer could pair a
// query word with this record. Omitted entirely when the entry has no facets
// (every pre-facet record), so the common line does not grow three empty columns.
func projectExplainFacets(l projectmem.Learning) string {
	parts := make([]string, 0, 3)
	if l.Key != "" {
		parts = append(parts, "key="+l.Key)
	}
	if l.Kind != "" {
		parts = append(parts, "kind="+l.Kind)
	}
	if len(l.Paths) > 0 {
		parts = append(parts, "paths="+strings.Join(l.Paths, ","))
	}
	if len(parts) == 0 {
		return ""
	}
	return "facets: " + strings.Join(parts, " ")
}

// describeProjectSearch echoes what was actually asked for, filters and the
// effective limit included, so a narrow search is distinguishable from an empty
// one after the fact and a dropped flag is visible next to Query's Note. The
// key and the path are shown in the form Query matched on (slugified key,
// repo-relative path — see projectSearch), because the caller's spelling is not
// the thing that filtered the log.
func describeProjectSearch(query, path, key, kind string, limit int) string {
	parts := make([]string, 0, 5)
	if q := strings.TrimSpace(query); q != "" {
		parts = append(parts, "text="+q)
	}
	if p := strings.TrimSpace(path); p != "" {
		parts = append(parts, "path="+p)
	}
	if k := projectmem.NormalizeKey(key); k != "" {
		parts = append(parts, "key="+k)
	}
	if kind != "" {
		parts = append(parts, "kind="+kind)
	}
	parts = append(parts, fmt.Sprintf("limit=%d", limit))
	return strings.Join(parts, " ")
}

// projectSearchHitJSON is one hit in the JSON document. Field order is the
// document's: the record first (ts, source, text), then the judgement about it
// (score, why), then the facets. A struct rather than a map because a struct has
// a field order and a map's key order is randomised — encoding/json sorts map
// keys, but the order that produces ("kind" before "text") is not the order a
// reader or a diff wants.
type projectSearchHitJSON struct {
	TS     string   `json:"ts"`
	Source string   `json:"source"`
	Text   string   `json:"text"`
	Score  float64  `json:"score"`
	Why    string   `json:"why,omitempty"`
	Key    string   `json:"key,omitempty"`
	Kind   string   `json:"kind,omitempty"`
	Paths  []string `json:"paths,omitempty"`
	Tags   []string `json:"tags,omitempty"`
}

// projectSearchJSON is the whole answer, honesty fields first: a consumer reads
// whether the list means relevance before it reads the list. The root is NOT a
// field — it goes to stderr, so stdout carries one parseable document.
type projectSearchJSON struct {
	Ranked     bool                   `json:"ranked"`
	Note       string                 `json:"note,omitempty"`
	Scanned    int                    `json:"scanned"`
	Total      int                    `json:"total"`
	Superseded int                    `json:"superseded"`
	Limit      int                    `json:"limit"`
	Hits       []projectSearchHitJSON `json:"hits"`
}

// projectWriteSearchJSON encodes the result as one document, imitating
// `recoverWriteJSON` in recover.go: two-space indent for whoever cats it into a
// pager, plus the trailing newline MarshalIndent does not write. Hits is built
// as an empty slice, never a nil one, so an empty answer encodes as [] and not
// as null — "no hits" and "no such field" are different statements.
func projectWriteSearchJSON(stdout, stderr io.Writer, res projectmem.Result, limit int) int {
	doc := projectSearchJSON{
		Ranked:     res.Ranked,
		Note:       res.Note,
		Scanned:    res.Scanned,
		Total:      res.Total,
		Superseded: res.Superseded,
		Limit:      limit,
		Hits:       make([]projectSearchHitJSON, 0, len(res.Hits)),
	}
	for _, h := range res.Hits {
		doc.Hits = append(doc.Hits, projectSearchHitJSON{
			TS:     h.Entry.TS,
			Source: h.Entry.Source,
			Text:   h.Entry.Text,
			Score:  h.Score,
			Why:    strings.TrimSpace(h.Why),
			Key:    h.Entry.Key,
			Kind:   h.Entry.Kind,
			Paths:  h.Entry.Paths,
			Tags:   h.Entry.Tags,
		})
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		fmt.Fprintf(stderr, "Error: encoding search results: %v\n", err)
		return 1
	}
	if _, err := stdout.Write(append(data, '\n')); err != nil {
		fmt.Fprintf(stderr, "Error: writing search results: %v\n", err)
		return 1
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

// clampProjectSearchLimit applies `search` --limit with the SEARCH pair of
// bounds, not the listing's: a search wants a handful of answers (default 8)
// and a listing wants the recent tail (default MaxLearnings = 30), so one clamp
// would either shorten a listing for no reason or hand back a 30-hit "search".
// The effective number is what gets printed in the `search:` line and in the
// JSON `limit` field, so a clamped request reports the request that was
// actually honoured — Query clamps identically, so the two agree by
// construction and the CLI is the place the reader learns the number.
func clampProjectSearchLimit(limit int) int {
	if limit <= 0 {
		return projectSearchDefaultLimit
	}
	if limit > projectSearchMaxLimit {
		return projectSearchMaxLimit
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
//
// The verb rows go through helptext rather than a hand-padded literal: this
// block used to pad its descriptions to column 25 while every other help surface
// in the binary moved to helptext.DescColumn. The synopsis stays a column-0
// headline, and says `Usage:` with a capital U because that is what the rest of
// the binary says.
func projectUsage(w io.Writer) {
	fmt.Fprintln(w, projectSynopsis)
	fmt.Fprintln(w)
	helptext.WriteRows(w, projectVerbRows)
	for _, note := range projectUsageNotes {
		fmt.Fprintln(w)
		helptext.WriteParagraph(w, note)
	}
}

// projectSynopsis is project's headline line. It is long (125 bytes, past
// helptext.TextWidth) because every verb and both flag-carrying shapes have to
// be visible at once, and because a synopsis is one unbroken line printed at
// column 0 — wrapping it would put a continuation line at the margin and read as
// a second synopsis.
const projectSynopsis = `Usage: late project [status | notes | note | learn [flags] "<text>" | learnings [--limit N] | search [flags] "<text>" | help]`

// projectSubIndent is how far a second-level row sits below the verb it belongs
// to. It is helptext.Row.Indent rather than a run of hand-typed spaces: the
// renderer shifts the name cell and the hanging indent together, so a
// continuation stays a column when the geometry changes — and it is what keeps
// `learn`'s flag list from being read as a verb of its own.
const projectSubIndent = 2

// projectVerbRows is the verb table, in dispatch order. `learn` and `search`
// each carry a second-level row (or three) because their flags cannot fit inside
// one description without turning the row into a paragraph; an empty Name makes
// those rows pure continuations, so the description column stays at
// helptext.DescColumn+projectSubIndent for the whole sub-list.
var projectVerbRows = []helptext.Row{
	{Name: "status", Desc: "what this project remembers (the default; read-only, creates nothing)"},
	{Name: "notes", Desc: "print .late/NOTES.md verbatim (bytes on stdout, notes on stderr)"},
	{Name: "note", Desc: "read ALL of stdin and REPLACE NOTES.md (empty stdin is refused)"},
	{Name: `learn "<text>"`, Desc: `append one learning, source "cli" (append-only, never rewrites)`},
	{
		Indent: projectSubIndent,
		Desc:   "flags BEFORE the text: --key K --kind KIND --path P --tag T (P and T repeatable)",
	},
	{Name: "learnings [--limit N]", Desc: "print learnings newest first (default 30, clamped to 1..200)"},
	{Name: `search ["<text>"]`, Desc: "search the log: full text, ranked best first, plus filters"},
	{
		Indent: projectSubIndent,
		Desc:   "--path P --key K --kind KIND --limit N (default 8, max 50)",
	},
	{
		Indent: projectSubIndent,
		Desc:   "--explain (why each hit matched) --json (document on stdout only)",
	},
	{
		Indent: projectSubIndent,
		Desc:   "no text needs a filter; a filtered listing is newest-first, NOT ranked",
	},
	{Name: "help", Desc: "this text"},
}

// projectUsageNotes is the prose tail: where the memory lives, and what that means
// for a shared checkout. Each is one unwrapped paragraph handed to
// helptext.WriteParagraph, so the line breaks are the renderer's and the
// sentences cannot be silently re-flowed out of existence.
var projectUsageNotes = []string{
	"Project memory lives in <project root>/.late — NOTES.md (curated, rewritten whole by `note`), learnings.jsonl (append-only), state.json (which session wrote last). The root is the git repository root when the current directory is inside one, and the current directory otherwise.",
	"That directory is COMMITTED BY DEFAULT: it is shared memory, diffed and reviewed like source. Every verb prints the root it acted on. Exit codes: 0 success, 1 unreadable or refused, 2 bad subcommand or flag.",
}
