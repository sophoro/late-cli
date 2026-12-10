package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"late/internal/projectmem"
	"late/internal/recovery"
)

// chdirRecoverTest moves the whole process into dir for the duration of one test
// and back again on cleanup.
//
// A process-wide mutation in a test is normally a smell, and it is one here too:
// every other test in this package resolves a project from the cwd, so any test
// that ran concurrently while this one held the move would see a directory it
// never asked for. It is safe for exactly ONE reason — no test in cmd/late calls
// t.Parallel(), so there is no concurrent reader of the cwd — and that is the
// assumption this helper encodes rather than a property of the code. If parallel
// tests are ever added to this package, THIS HELPER IS THE THING THAT BREAKS,
// which is why the move lives here, once, with the caveat written down, instead
// of as a bare os.Chdir at four call sites where nobody would think to look.
func chdirRecoverTest(t *testing.T, dir string) {
	t.Helper()
	orig, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd before chdir: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir %s: %v", dir, err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(orig); err != nil {
			t.Fatalf("restoring cwd to %s: %v", orig, err)
		}
	})
}

// TestRecoverListProjectScopeSeparatesProjects is the core test of `list
// --project`, and the shape of its fixture IS the test.
//
// The trap is the sibling named `repo-2`. An implementation that scoped by
// asking whether a journal's recorded working dir STARTS WITH the current root
// looks correct, passes every fixture built from two unrelated directories, and
// is wrong: it would fold repo-2's journals into repo's listing and tell the
// user that a session which died in another repository is one they can resume
// here. So the excluded journal is deliberately a name-extension sibling, and
// the "must not appear" assertion below is the one that catches a prefix
// implementation — with two disjoint directory names that assertion would be
// vacuous and the bug would ship.
//
// The third journal carries NO working directory at all. It is listed anyway and
// marked (not attributable), counted apart from the scoped total, and NOT
// counted as this project's crashed: the journal file is the evidence of a dead
// session, so hiding the row would hide the very run the user is hunting, while
// an UNMARKED row in a scoped listing would be read as a claim about this
// project that nothing supports.
func TestRecoverListProjectScopeSeparatesProjects(t *testing.T) {
	recoverDir(t)
	base := t.TempDir()
	repoDir := filepath.Join(base, "repo")
	repo2Dir := filepath.Join(base, "repo-2")
	for _, dir := range []string{repoDir, repo2Dir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		initGitRepo(t, dir)
	}
	chdirRecoverTest(t, repoDir)

	const inScopeID = "sess-in-repo"
	const foreignID = "sess-in-repo2"
	const noWdID = "sess-no-working-dir"

	// All three crashed, so the scoped CRASHED count has to differ from the
	// global one: a listing that filtered rows while still reporting the global
	// count would otherwise pass every row assertion below.
	recoverSeed(t, inScopeID, recovery.Record{Kind: recovery.RunKindStarted,
		TS: "2026-01-01T10:00:00Z", WorkingDir: projectmem.Root(repoDir),
		Goal: "scope me in", HistoryLen: 4})
	recoverSeed(t, foreignID, recovery.Record{Kind: recovery.RunKindStarted,
		TS: "2026-01-01T11:00:00Z", WorkingDir: projectmem.Root(repo2Dir),
		Goal: "I died elsewhere", HistoryLen: 2})
	recoverSeed(t, noWdID, recovery.Record{Kind: recovery.RunKindStarted,
		TS: "2026-01-01T12:00:00Z", Goal: "cwd never journalled", HistoryLen: 1})

	code, stdout, stderr := runRecover(t, "list", "--project")
	if code != 0 {
		t.Fatalf("code = %d, want 0 (stderr %q)", code, stderr)
	}
	if !strings.Contains(stdout, inScopeID) {
		t.Errorf("scoped listing is missing this project's journal %q:\n%s", inScopeID, stdout)
	}
	// THE prefix-trap assertion: repo is a prefix of repo-2 on disk, and that is
	// precisely why repo-2's journal must be absent here. Resolved roots are the
	// only admissible comparison.
	if strings.Contains(stdout, foreignID) {
		t.Errorf("scoped listing pulled in the sibling repo's journal %q (a string-prefix scope would):\n%s", foreignID, stdout)
	}
	// Unattributable: shown, marked, and on its own row — the mark and the id
	// must be on the SAME line, or the mark would attach to some other row.
	if !lineContainsAll(stdout, noWdID, "(not attributable)") {
		t.Errorf("scoped listing is missing a %q row marked %q:\n%s", noWdID, "(not attributable)", stdout)
	}
	// The summary names its scope: "1 crashed" is the same ambiguous number the
	// user ran --project to escape.
	wantSummary := "1 of 3 journal(s), 1 crashed, in project " + projectmem.Root(repoDir)
	if !strings.Contains(stdout, wantSummary) {
		t.Errorf("scoped summary =\n%s\nwant it to contain %q", stdout, wantSummary)
	}
	if strings.Contains(stdout, "3 crashed") {
		t.Errorf("scoped listing counted the other projects' crashes:\n%s", stdout)
	}
	// The unattributable count is qualified on stderr, so a parser reading
	// stdout is not surprised by it while a human still hears about it.
	if !strings.Contains(stderr, "carry no usable working directory") {
		t.Errorf("stderr missing the unattributable note:\n%s", stderr)
	}

	// Scoping is opt-in. On the same fixtures, the bare listing must show all
	// three journals and its summary must be the original unscoped one with no
	// project named in it — `late recover` has always answered for the machine,
	// and it must keep doing so.
	code, stdout, stderr = runRecover(t, "list")
	if code != 0 {
		t.Fatalf("bare `late recover list`: code = %d, want 0 (stderr %q)", code, stderr)
	}
	for _, id := range []string{inScopeID, foreignID, noWdID} {
		if !strings.Contains(stdout, id) {
			t.Errorf("unscoped listing is missing %q (scoping must be opt-in):\n%s", id, stdout)
		}
	}
	if strings.Contains(stdout, "in project") {
		t.Errorf("unscoped listing names a project — it must stay machine-wide:\n%s", stdout)
	}
	if got := strings.TrimRight(stdout, "\n"); !strings.HasSuffix(got, "3 journal(s), 3 crashed") {
		t.Errorf("unscoped summary = %q, want the trailing %q", got, "3 journal(s), 3 crashed")
	}
	if strings.Contains(stdout, "(not attributable)") {
		t.Errorf("the unattributable mark belongs to a scoped listing only; unscoped rows carry no scope claim:\n%s", stdout)
	}
	if stderr != "" {
		t.Errorf("unscoped listing stderr = %q, want nothing", stderr)
	}
}

// TestRecoverListProjectScopeFromSubdirectory pins the subdir rule: the journal
// records the repo ROOT, the user runs the CLI from <root>/deep/er, and the run
// is still this project's because the recorded dir and the cwd resolve to the
// same repository root.
//
// This matters because nobody cd's to the repo root to ask "did anything die
// here". They are three directories deep in the code that crashed. A scope that
// compared cwd to the recorded dir verbatim would answer "no journals found for
// this project" — the worst possible wrong answer, since it reads as reassurance
// — and it would be wrong for every invocation but the one nobody makes.
func TestRecoverListProjectScopeFromSubdirectory(t *testing.T) {
	recoverDir(t)
	repoDir := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", repoDir, err)
	}
	initGitRepo(t, repoDir)

	const id = "sess-root-recorded"
	recoverSeed(t, id, recovery.Record{Kind: recovery.RunKindStarted,
		TS: "2026-01-03T08:00:00Z", WorkingDir: projectmem.Root(repoDir),
		Goal: "died in a subdirectory", HistoryLen: 7})

	deep := filepath.Join(repoDir, "deep", "er")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", deep, err)
	}
	chdirRecoverTest(t, deep)

	code, stdout, stderr := runRecover(t, "list", "--project")
	if code != 0 {
		t.Fatalf("code = %d, want 0 (stderr %q)", code, stderr)
	}
	if !strings.Contains(stdout, id) {
		t.Errorf("a journal recorded at the repo root is not listed from %s:\n%s", deep, stdout)
	}
	// The root named by the summary is the REPOSITORY root, not the subdirectory
	// the command happened to run in — that is the scope the user was told about.
	if !strings.Contains(stdout, "in project "+projectmem.Root(repoDir)) {
		t.Errorf("summary must name the repository root %q:\n%s", projectmem.Root(repoDir), stdout)
	}
	if strings.Contains(stdout, "(not attributable)") {
		t.Errorf("a journal with a recorded working dir is attributable:\n%s", stdout)
	}
	if stderr != "" {
		t.Errorf("stderr = %q, want nothing", stderr)
	}
}

// TestRecoverListProjectScopeNothingMatches pins the empty-for-THIS-project case,
// which is the one a script consumes.
//
// "Nothing died here" is good news, so it exits 0 — the same reasoning as the
// empty global listing — and a deploy gate built on `late recover list
// --project` must not trip on a clean repository. Exit 1 would make every clean
// repo look like a failure and teach whoever wrote the gate to ignore its exit
// code, which is worse than no exit code at all. The message is also distinct
// from the global one: a project-scoped "no journals" said with the machine-wide
// sentence would leave the reader unable to tell which question was answered.
func TestRecoverListProjectScopeNothingMatches(t *testing.T) {
	recoverDir(t)
	homeDir := filepath.Join(t.TempDir(), "home-repo")
	foreignDir := filepath.Join(t.TempDir(), "other-repo")
	for _, dir := range []string{homeDir, foreignDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		initGitRepo(t, dir)
	}

	const foreignID = "sess-belongs-to-someone-else"
	recoverSeed(t, foreignID, recovery.Record{Kind: recovery.RunKindStarted,
		TS: "2026-01-04T09:00:00Z", WorkingDir: projectmem.Root(foreignDir),
		Goal: "crashed elsewhere", HistoryLen: 3})

	chdirRecoverTest(t, homeDir)

	code, stdout, stderr := runRecover(t, "list", "--project")
	if code != 0 {
		t.Fatalf("code = %d, want 0 — a project with nothing to recover is not a failure (stderr %q)", code, stderr)
	}
	if strings.TrimSpace(stdout) != "No recovery journals found for this project." {
		t.Errorf("stdout = %q, want exactly the project-scoped empty sentence", stdout)
	}
	if stderr != "" {
		t.Errorf("stderr = %q, want nothing (an empty scope is not a warning)", stderr)
	}

	// The foreign journal still exists and still answers the machine-wide
	// question — scoping hid a row, it did not delete a journal.
	code, stdout, stderr = runRecover(t, "list")
	if code != 0 {
		t.Fatalf("bare list: code = %d, want 0 (stderr %q)", code, stderr)
	}
	if !strings.Contains(stdout, foreignID) || !strings.Contains(stdout, "1 journal(s), 1 crashed") {
		t.Errorf("the foreign journal vanished from the global listing:\n%s", stdout)
	}
}

// TestRecoverListProjectFlagParsing pins the flag surface, and the reason it is
// pinned at all is that a swallowed flag is a silently WIDER scope: a typo'd
// --project that printed the global listing would tell a user the whole
// machine's crashes were their repository's, which is the exact confusion
// --project exists to remove. So every non-conforming argument must be usage on
// stderr with exit 2, and `prune` — which has no flags — must still reject
// --project rather than having inherited list's parser.
func TestRecoverListProjectFlagParsing(t *testing.T) {
	recoverDir(t)

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"list with a stray argument", []string{"list", "extra"}},
		{"--project given twice", []string{"list", "--project", "--project"}},
		{"--project plus a stray argument", []string{"list", "--project", "extra"}},
	} {
		code, stdout, stderr := runRecover(t, tc.args...)
		if code != 2 {
			t.Errorf("%s: code = %d, want 2 (stderr %q)", tc.name, code, stderr)
		}
		if stdout != "" {
			t.Errorf("%s: wrote to stdout: %q", tc.name, stdout)
		}
		if !strings.Contains(stderr, "--project") && !strings.Contains(stderr, "at most one flag") {
			t.Errorf("%s: stderr does not name the flag: %q", tc.name, stderr)
		}
		if !lineHasPrefix(stderr, "usage: late recover") {
			t.Errorf("%s: stderr must carry the usage line starting `usage: late recover`, got %q", tc.name, stderr)
		}
	}

	// `prune` takes NOTHING. Its guard must not have been widened to accept
	// --project just because list now does: silently ignoring a flag here would
	// read as "pruned only this project's journals", which prune cannot do.
	code, stdout, stderr := runRecover(t, "prune", "--project")
	if code != 2 {
		t.Errorf("`prune --project`: code = %d, want 2 (stdout %q stderr %q)", code, stdout, stderr)
	}
	if stdout != "" || !strings.Contains(stderr, "usage: late recover") {
		t.Errorf("`prune --project`: stdout = %q, stderr must carry usage, got %q", stdout, stderr)
	}

	// The single-dash form is accepted, matching every other flag in this CLI
	// (-json, -recover): refusing -project while accepting --project would make
	// the same command fail for the length of one hyphen.
	if code, stdout, stderr = runRecover(t, "list", "-project"); code != 0 {
		t.Errorf("`list -project`: code = %d, want 0 (stdout %q stderr %q)", code, stdout, stderr)
	} else if stderr != "" {
		t.Errorf("`list -project`: stderr = %q, want nothing", stderr)
	}
}

// lineHasPrefix reports whether any line of text starts with prefix — used for
// the usage line, which must be a LINE and not a substring a wrapped error
// message could happen to contain.
func lineHasPrefix(text, prefix string) bool {
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

// lineContainsAll reports whether one line of text holds every needle, which is
// how a row-level assertion is written here: two substrings on two DIFFERENT
// lines of a listing must not satisfy a check that means "this row".
func lineContainsAll(text string, needles ...string) bool {
	for _, line := range strings.Split(text, "\n") {
		ok := true
		for _, needle := range needles {
			if !strings.Contains(line, needle) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}
