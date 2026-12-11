package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The tests below drive a REAL `git` in a temp repository. That is the
// established pattern in this package (worktree_test.go:11 notes exec.Command
// cannot easily be mocked here, and repo_root_test.go shells out to a real
// `git init`), and for DirtyPaths it is the only honest option: the thing under
// test is the interaction between git's `status --porcelain -z` byte format and
// this parser, so a fake exec would only test the fake.
//
// Every commit passes -c user.email / -c user.name so the fixture does not
// depend on ambient git identity config: a machine with none must still run
// these tests, and a machine with one must not author fixture commits as
// whoever happens to run them.

// requireGit skips instead of failing when there is no git binary at all. The
// helper under test fails open without git, so on such a machine "dirty files
// are listed" has nothing to verify.
func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("no git binary on PATH (%v): DirtyPaths' answer there is nil by contract, so there is nothing to assert", err)
	}
}

// gitIn runs git inside repo with a fixture identity, failing the test on error.
func gitIn(t *testing.T, repo string, args ...string) {
	t.Helper()
	full := append([]string{"-C", repo,
		"-c", "user.email=fixture@example.invalid",
		"-c", "user.name=fixture",
	}, args...)
	if out, err := exec.Command("git", full...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

// writeIn writes content to a path under repo (creating parent dirs). rel uses
// forward slashes.
func writeIn(t *testing.T, repo, rel, content string) {
	t.Helper()
	path := filepath.Join(repo, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
}

// newFixtureRepo returns a temp repository with seed.txt committed and a
// TRACKED directory nested/, so "clean" means a real clean tree (an empty repo
// has no index to modify) and a test can distinguish "file inside a tracked
// directory" from "untracked directory of its own".
func newFixtureRepo(t *testing.T) string {
	t.Helper()
	requireGit(t)
	repo := t.TempDir()
	gitIn(t, repo, "-c", "init.defaultBranch=main", "init", "-q")
	writeIn(t, repo, "seed.txt", "seed\n")
	writeIn(t, repo, "nested/known.go", "package nested\n")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-qm", "fixture seed")
	return repo
}

// containsPath reports whether got holds want exactly.
func containsPath(got []string, want string) bool {
	for _, p := range got {
		if p == want {
			return true
		}
	}
	return false
}

// indexOfPath returns the first position of want in got, or -1.
func indexOfPath(got []string, want string) int {
	for i, p := range got {
		if p == want {
			return i
		}
	}
	return -1
}

func TestDirtyPaths_CleanRepo(t *testing.T) {
	repo := newFixtureRepo(t)

	// nil, not an empty slice: the caller cannot tell "nothing dirty" from
	// "could not ask", and both mean no focus signal.
	if got := DirtyPaths(repo, 16); got != nil {
		t.Errorf("DirtyPaths on a clean tree = %#v, want nil", got)
	}
}

func TestDirtyPaths_ModifiedTrackedFile(t *testing.T) {
	repo := newFixtureRepo(t)
	writeIn(t, repo, "seed.txt", "modified\n")

	if got := DirtyPaths(repo, 16); len(got) != 1 || got[0] != "seed.txt" {
		t.Fatalf("DirtyPaths = %#v, want exactly [seed.txt]", got)
	}
}

func TestDirtyPaths_TrackedGroupBeforeUntracked(t *testing.T) {
	repo := newFixtureRepo(t)
	// Tracked group: a staged NEW file (git's `A `) plus a modified one (` M`).
	writeIn(t, repo, "staged_new.go", "package x\n")
	gitIn(t, repo, "add", "staged_new.go")
	writeIn(t, repo, "seed.txt", "touched\n")
	// Untracked (`??`), named so it sorts FIRST: if the groups ever come back
	// path-sorted instead of tracked-then-untracked, this catches it.
	writeIn(t, repo, "aaa_scratch.go", "package y\n")

	got := DirtyPaths(repo, 16)
	stagedAt, modifiedAt, untrackedAt := indexOfPath(got, "staged_new.go"), indexOfPath(got, "seed.txt"), indexOfPath(got, "aaa_scratch.go")
	if stagedAt < 0 || modifiedAt < 0 || untrackedAt < 0 {
		t.Fatalf("DirtyPaths = %#v, want the staged new file, the modified file and the untracked file present", got)
	}
	if untrackedAt < stagedAt || untrackedAt < modifiedAt {
		t.Errorf("DirtyPaths = %#v, want the untracked file AFTER both tracked changes", got)
	}
}

func TestDirtyPaths_NestedFileFromSubdirectory(t *testing.T) {
	repo := newFixtureRepo(t)
	writeIn(t, repo, "nested/deep/n.go", "package deep\n")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-qm", "add a deeply nested file")
	writeIn(t, repo, "nested/deep/n.go", "package deep // changed\n")

	// cwd is a SUBDIRECTORY of the repo. `--porcelain` reports paths relative to
	// the repository root no matter where it was asked — unlike the human
	// format's status.relativePaths — which is what the memory log needs, since
	// it keys facts repo-relative.
	sub := filepath.Join(repo, "nested", "deep")
	if got := DirtyPaths(sub, 16); len(got) != 1 || got[0] != "nested/deep/n.go" {
		t.Fatalf("DirtyPaths from %q = %#v, want [nested/deep/n.go]: repo-root relative and slash-separated even from a subdirectory", sub, got)
	}
}

func TestDirtyPaths_SkipsCollapsedDirectories(t *testing.T) {
	repo := newFixtureRepo(t)
	// An embedded repository is the entry that stays a collapsed DIRECTORY even
	// with --untracked-files=all: git reports `emb/` because it will not list
	// another repo's files as its own. (An ordinary untracked directory DOES
	// expand under -uall, which is the next assertion.)
	emb := filepath.Join(repo, "emb")
	if err := os.MkdirAll(emb, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", emb, err)
	}
	gitIn(t, emb, "-c", "init.defaultBranch=main", "init", "-q")
	writeIn(t, emb, "inside.txt", "mine\n")

	// And a new file inside the ALREADY TRACKED nested/ directory: individually
	// listed, so a real focus path.
	writeIn(t, repo, "nested/brand_new.go", "package nested\n")

	got := DirtyPaths(repo, 16)
	if !containsPath(got, "nested/brand_new.go") {
		t.Errorf("DirtyPaths = %#v, want the new file inside a tracked directory present", got)
	}
	for _, p := range got {
		if strings.HasSuffix(p, "/") {
			t.Errorf("DirtyPaths = %#v, want collapsed directory entries skipped (found %q)", got, p)
		}
	}
}

func TestDirtyPaths_OddFilenameSurvives(t *testing.T) {
	repo := newFixtureRepo(t)
	// The name plain --porcelain output escapes and quotes; -z must not.
	weird := `weird "quoted" name.txt`
	writeIn(t, repo, weird, "surprise\n")

	if got := DirtyPaths(repo, 16); !containsPath(got, weird) {
		t.Fatalf("DirtyPaths = %#v, want %q verbatim (-z bypasses git's path quoting)", got, weird)
	}
}

func TestDirtyPaths_LimitRespected(t *testing.T) {
	repo := newFixtureRepo(t)
	dirty := []string{"a.txt", "b.txt", "c.txt", "d.txt"}
	for _, name := range dirty {
		writeIn(t, repo, name, "v1\n")
	}
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-qm", "four tracked files")
	for _, name := range dirty {
		writeIn(t, repo, name, "v2\n")
	}

	if got := DirtyPaths(repo, 2); len(got) != 2 {
		t.Fatalf("DirtyPaths(limit 2) = %#v, want exactly 2 paths of the 4 dirty ones", got)
	}
	// And the cap keeps the FRONT of the list — the strong end — so a capped
	// result of an all-tracked tree is still all-tracked.
	if got := DirtyPaths(repo, 1); len(got) != 1 || !containsPath(dirty, got[0]) {
		t.Errorf("DirtyPaths(limit 1) = %#v, want one of the dirty tracked files", got)
	}
}

func TestDirtyPaths_NonPositiveLimit(t *testing.T) {
	repo := newFixtureRepo(t)
	writeIn(t, repo, "seed.txt", "modified\n")

	if got := DirtyPaths(repo, 0); got != nil {
		t.Errorf("DirtyPaths(limit 0) = %#v, want nil: nothing was asked for, so do not even spawn", got)
	}
	if got := DirtyPaths(repo, -1); got != nil {
		t.Errorf("DirtyPaths(limit -1) = %#v, want nil", got)
	}
}

func TestDirtyPaths_OutsideRepo(t *testing.T) {
	requireGit(t)
	plain := t.TempDir()
	if root, ok := probeRepoRoot(t, plain); ok && !sameDirForTest(t, root, plain) {
		t.Skipf("temp dir %s resolves inside git repo %s; cannot test the not-a-repo case here", plain, root)
	}

	// No panic and no path: a workspace that is not a repository simply has no
	// dirty-file signal.
	if got := DirtyPaths(plain, 16); got != nil {
		t.Errorf("DirtyPaths outside a repo = %#v, want nil", got)
	}
}

func TestDirtyPaths_PathDoesNotExist(t *testing.T) {
	repo := newFixtureRepo(t) // proves git exists; the path below merely does not.
	missing := filepath.Join(repo, "does", "not", "exist")

	if got := DirtyPaths(missing, 16); got != nil {
		t.Errorf("DirtyPaths(%q) = %#v, want nil for a path that does not exist", missing, got)
	}
}

func TestDirtyPaths_EmptyCwdMeansProcessCwd(t *testing.T) {
	// An empty cwd asks the question where this process stands, which under
	// `go test` is this package directory — inside a repository, so the answer
	// here is whatever is really dirty. The contract is only that git is not
	// invoked with a nonsense directory: paths come back repo-relative.
	requireGit(t)
	for _, p := range DirtyPaths("", 16) {
		if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, `\`) {
			t.Errorf("DirtyPaths(\"\") = %#v, want repo-relative slash-separated paths (bad entry %q)", DirtyPaths("", 16), p)
		}
	}
}

func TestDirtyPaths_HangingGitFailsOpenWithinDeadline(t *testing.T) {
	requireGit(t)
	repo := newFixtureRepo(t) // built BEFORE the PATH swap, so the fixture is real git.

	dir := t.TempDir()
	// A stand-in git that writes one record, backgrounds a child holding the
	// output pipe open, and hangs. Killing git is not enough to unblock
	// cmd.Output — the grandchild still holds the pipe's write end, so the
	// copier would wait on it — which makes this the test for the WaitDelay
	// half of the bound, the half a mock could never reveal.
	script := "#!/bin/sh\nprintf ' M hung.txt\\0'\nsleep 5 &\nsleep 5\n"
	fake := filepath.Join(dir, "git")
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile(%s): %v", fake, err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	started := time.Now()
	got := DirtyPaths(repo, 16)
	elapsed := time.Since(started)

	if got != nil {
		t.Errorf("DirtyPaths with a hanging git = %#v, want nil (a timed-out status is no signal, not a partial one)", got)
	}
	// statusTimeout (750ms) + statusPipeGrace (250ms) is the designed worst
	// case; 3s is the "the bound is gone" line, loose enough that a loaded CI
	// machine cannot trip it merely by being slow.
	if elapsed > 3*time.Second {
		t.Errorf("DirtyPaths took %v with a hanging git, want well under the %v + %v bound (the deadline or the WaitDelay regressed)",
			elapsed, statusTimeout, statusPipeGrace)
	}
}
