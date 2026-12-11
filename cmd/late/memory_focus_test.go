package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"late/internal/projectmem"
)

// Wiring tests for the git tier of runMemoryFocus: the point is not that
// internal/git parses `status --porcelain -z` (its own package tests pin that)
// but that cmd/late actually ASKS for it, with the project ROOT, and that the
// answer reaches the FocusSet which ranks the injected memory block. A helper
// nobody calls is a passing test suite and no feature, so these two tests are
// the only thing standing between a refactor and silently losing the tier.
//
// The helpers here are prefixed focusRepo… on purpose: continue_project_test.go
// already owns initGitRepo / sameDir / gitRepoRootForTest in this package, and
// this fixture needs things those do not offer (a committed seed file, a fixture
// identity on every invocation).

// focusRepoGit skips the test when there is no git binary at all, with the
// reason: the wiring under test degrades to "no dirty paths" without git, so
// asserting that a dirty file shows up would assert nothing.
func focusRepoGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("no git binary on PATH (%v): the dirty-path tier of runMemoryFocus fails open to nil there, so there is nothing to assert", err)
	}
}

// focusRepoRun runs git inside repo with a fixture identity, failing loudly.
//
// Every invocation carries -c user.email / -c user.name, so the fixture never
// depends on ambient git config: a machine with no configured identity must
// still be able to run these tests, and one with an identity must not author
// fixture commits as whoever happens to run them.
func focusRepoRun(t *testing.T, repo string, args ...string) {
	t.Helper()
	full := append([]string{"-C", repo,
		"-c", "user.email=focus@example.invalid",
		"-c", "user.name=focus-fixture",
	}, args...)
	if out, err := exec.Command("git", full...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

// focusRepoWrite writes content to repo/rel (rel uses forward slashes),
// creating parent directories.
func focusRepoWrite(t *testing.T, repo, rel, content string) {
	t.Helper()
	path := filepath.Join(repo, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
}

// focusRepo returns a temp repository with one COMMITTED file under a
// subdirectory, so a dirty path is nested: a nested repo-relative path is the
// only form that can tell "repo-relative, slash-separated" from "relative to
// the cwd I happened to pass", and the memory log keys the former.
func focusRepo(t *testing.T) string {
	t.Helper()
	focusRepoGit(t)
	repo := t.TempDir()
	focusRepoRun(t, repo, "-c", "init.defaultBranch=main", "init", "-q")
	focusRepoWrite(t, repo, "nested/focus_target.go", "package nested\n")
	focusRepoRun(t, repo, "add", "-A")
	focusRepoRun(t, repo, "commit", "-qm", "focus fixture seed")
	return repo
}

// focusHasPath reports whether paths holds want exactly.
func focusHasPath(paths []string, want string) bool {
	for _, p := range paths {
		if p == want {
			return true
		}
	}
	return false
}

// TestRunMemoryFocusAddsDirtyPaths asserts the tier is WIRED: a file with
// uncommitted changes in the project reaches FocusSet.Paths as its REPO-RELATIVE
// path, even though runMemoryFocus is handed a cwd deep inside the repo and a
// prompt naming nothing.
//
// The project memory log is seeded first (projectmem.AppendLearning), because
// that is the gate: with a non-empty learnings.jsonl the subprocess is allowed,
// and its answer must show up.
//
// The log file itself is untracked, so it appears among the dirty paths too.
// That is correct behaviour (a file being edited right now IS in play, and
// `late project learn` writes it), which is why the assertions below are about
// the fixture's own file rather than about the exact list.
func TestRunMemoryFocusAddsDirtyPaths(t *testing.T) {
	repo := focusRepo(t)

	// Make the log non-empty: this is what the os.Stat gate asks about.
	if err := projectmem.AppendLearning(repo, "focus-fixture", "a learning about the focus fixture"); err != nil {
		t.Fatalf("AppendLearning(%s): %v", repo, err)
	}

	// One tracked modification, under the subdirectory.
	focusRepoWrite(t, repo, "nested/focus_target.go", "package nested // being edited now\n")

	// cwd is a SUBDIRECTORY, and the prompt says nothing that could produce a
	// path: the only way "nested/focus_target.go" can reach the focus set is via
	// the git call made with the project root.
	subdir := filepath.Join(repo, "nested")
	got := runMemoryFocus(repo, subdir, "")

	if !focusHasPath(got.Paths, "nested/focus_target.go") {
		t.Fatalf("runMemoryFocus(...).Paths = %#v, want it to include the repo-relative dirty path %q: the git tier is not wired, or was asked with the cwd instead of the project root", got.Paths, "nested/focus_target.go")
	}
	for _, p := range got.Paths {
		if filepath.IsAbs(p) || strings.HasPrefix(p, "/") {
			t.Errorf("FocusSet.Paths holds %q: an absolute path is dropped by projectmem.NormalizePaths and would match no learning (dirty paths must arrive repo-relative)", p)
		}
		if strings.Contains(p, `\`) {
			t.Errorf("FocusSet.Paths holds %q, want slash-separated (git reports forward slashes on every platform)", p)
		}
	}
}

// TestRunMemoryFocusSkipsGitWhenLogIsEmpty asserts the gate, which is the other
// half of the wiring: with no learnings.jsonl there is nothing a dirty path
// could match, so the subprocess must not run at all — and the proof available
// from outside is that no dirty path reaches the focus set.
//
// Two shapes are checked because the gate tests size as well as existence: a
// log file that exists but holds zero bytes is a project that has recorded
// nothing, exactly like one with no file.
func TestRunMemoryFocusSkipsGitWhenLogIsEmpty(t *testing.T) {
	t.Run("no log file", func(t *testing.T) {
		repo := focusRepo(t)
		focusRepoWrite(t, repo, "nested/focus_target.go", "package nested // being edited now\n")

		if _, err := os.Stat(projectmem.LearningsPath(repo)); !os.IsNotExist(err) {
			t.Fatalf("LearningsPath(%s) stat err = %v, want the fixture to have no memory log", repo, err)
		}
		got := runMemoryFocus(repo, repo, "")
		if focusHasPath(got.Paths, "nested/focus_target.go") {
			t.Errorf("FocusSet.Paths = %#v with NO memory log: the git subprocess must be skipped entirely when there is nothing to rank", got.Paths)
		}
		if !got.Empty() {
			t.Errorf("FocusSet = %#v with no log, no plan file and no prompt, want the zero focus set (which renders byte-identically to the pre-tier block)", got)
		}
	})

	t.Run("zero-length log file", func(t *testing.T) {
		repo := focusRepo(t)
		focusRepoWrite(t, repo, "nested/focus_target.go", "package nested // being edited now\n")
		// An empty log by hand: AppendLearning cannot produce one (it writes a
		// whole record), and this is precisely the state the size check exists
		// for — a `.late/learnings.jsonl` created but never appended to.
		if err := os.MkdirAll(filepath.Dir(projectmem.LearningsPath(repo)), 0o700); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(projectmem.LearningsPath(repo), nil, 0o600); err != nil {
			t.Fatalf("WriteFile(%s): %v", projectmem.LearningsPath(repo), err)
		}

		got := runMemoryFocus(repo, repo, "")
		if focusHasPath(got.Paths, "nested/focus_target.go") {
			t.Errorf("FocusSet.Paths = %#v with a ZERO-LENGTH memory log: a log with no records cannot match a dirty path, so the spawn must be skipped", got.Paths)
		}
	})
}
