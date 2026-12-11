package git

import (
	"context"
	"os/exec"
	"strings"
	"time"
)

// statusTimeout is the deadline on the package's ONE `git status` call.
//
// It is the FIRST deadline in this package, and deliberately so: every other
// helper here (RepoRoot, CurrentBranch, ListWorktrees, the worktree mutators)
// runs at a moment where blocking on git is acceptable — startup paths that are
// already waiting on disk or on a user command, with nothing behind them.
// DirtyPaths sits in front of the first API call instead, on the path that
// builds the system prompt, and `git status` is exactly the git command that
// can take seconds: it stats every file in the working tree, so a huge repo, a
// cold inode cache or a network mount makes "fast" a hope rather than a fact.
// A ranking hint is never worth seconds of dead air before the first token.
//
// 750 ms is the compromise: an ordinary repo answers in single-digit
// milliseconds (measured ~3 ms in this one), so a slow answer at this threshold
// is already a working tree too big to rank honestly, and the deadline bounds
// the tail instead of trying to make the tail impossible.
const statusTimeout = 750 * time.Millisecond

// statusPipeGrace is how long DirtyPaths waits for the output pipe to drain
// AFTER the deadline has fired and git has been killed.
//
// CommandContext alone is not a bound: cmd.Wait also waits for its stdout
// copier, and the copier only finishes when every writer has closed the pipe —
// including a backgrounded grandchild that inherited it (a git fsmonitor or
// fsck helper spawned by a status hook, which outlives the killed status
// process). Without this, a cancelled status could still hang the prompt build
// that set the deadline, which is precisely the failure the deadline exists to
// prevent. With it, the worst case is a hard statusTimeout + statusPipeGrace
// and then a nil answer. It is deliberately much shorter than the deadline:
// real status output that git has already written drains in microseconds, so
// anything still open after this grace is a process nobody is waiting for.
const statusPipeGrace = 250 * time.Millisecond

// DirtyPaths returns repo-relative, slash-separated paths of files with
// uncommitted changes at cwd, at most limit of them, newest signal first.
//
// It returns nil for ANY failure — not a repo, git missing, git erroring, output
// it cannot parse — because its only caller ranks project memory, and memory
// that cannot be enriched must simply look unranked. A caller must not have to
// handle an error it cannot act on: there is no retry that makes a huge working
// tree answer faster, and there is nothing to report to a user whose prompt is
// about to be built. The zero answer is therefore the whole failure surface.
//
// limit <= 0 means "I asked for nothing" and returns nil without spawning.
//
// The call is not cached, and nothing is written to stdout: the caller runs it
// once per session for a prompt that is itself built once, so a cache could
// only go stale, and this process owns the terminal (the TUI is on the alternate
// screen), so any stray write would paint over it.
func DirtyPaths(cwd string, limit int) []string {
	if limit <= 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), statusTimeout)
	defer cancel()

	// -C <cwd> rather than cmd.Dir so the directory is part of the command line
	// a failing exec surfaces; -C "" is a git error, which this function already
	// treats as "no signal", and an empty cwd otherwise means "wherever we are".
	//
	//   --porcelain  the stable machine format: no hints, no branch header.
	//   -z           NUL-terminates records AND suppresses the quoting git
	//                applies to odd filenames, so a file named `a "b".go` comes
	//                back as the path itself instead of a quoted, escaped blob
	//                that would match nothing in the memory log.
	//   --no-renames a detected rename is one record carrying TWO paths
	//                ("XY new -> old"); forbidding detection keeps every record
	//                exactly `XY <path>` so the parser cannot drift onto the
	//                origin path and report a file nobody is editing.
	//   -uall        untracked files listed individually rather than collapsed
	//                to a directory entry — a brand-new untracked file is very
	//                often the thing being worked on right now. The cost is a
	//                longer listing, and the deadline is what bounds that cost.
	//
	// No --ignored: a gitignored file is by definition not about to be
	// committed, so it is not evidence of what is in play.
	args := []string{"status", "--porcelain", "-z", "--no-renames", "--untracked-files=all"}
	if cwd != "" {
		args = append([]string{"-C", cwd}, args...)
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	// The default (nil) stderr is /dev/null, which is what we want: a git that
	// complains about a dubious ownership or a corrupt index must not have its
	// complaint painted into the user's terminal. It fails to exit 0 and the
	// answer is nil.
	cmd.WaitDelay = statusPipeGrace

	output, err := cmd.Output()
	if err != nil {
		// Fail open on every error — and note that the deadline firing is the
		// EXPECTED error, the designed answer for a working tree too big to ask
		// about: exec reports a ctx-driven kill as context.DeadlineExceeded (or
		// wraps it in the wait error). It gets the same nil as a missing binary,
		// because both mean "no focus from git this run", and a slow status is
		// not worth one branch, one message, or one millisecond more.
		return nil
	}

	// NUL-split. The listing is terminated record-by-record, so the final NUL
	// leaves one empty trailing field, and any stray empty field is as
	// uninformative as that one; both are dropped rather than parsed.
	var tracked, untracked []string
	for _, record := range strings.Split(string(output), "\x00") {
		if record == "" {
			continue
		}
		// Every record is two status chars, one space, then the path. Anything
		// else is a format this parser does not know, and guessing would turn
		// "no signal" into a wrong signal — which is worse, because a wrong
		// path ranks memory confidently and wrongly.
		if len(record) < 4 || record[2] != ' ' {
			return nil
		}
		status := record[:2]
		// The path is taken verbatim after the space: no trimming (a filename
		// may legitimately end in a space) and no unquoting (-z already
		// removed the quoting layer).
		path := record[3:]
		if path == "" {
			return nil
		}
		// A path ending in "/" is a collapsed DIRECTORY entry — an embedded
		// repository, or a directory git would not descend into. It is not a
		// file-level focus path: the memory log keys files, so a directory
		// could never match a learning and would only spend budget.
		if strings.HasSuffix(path, "/") {
			continue
		}
		if status == "??" {
			untracked = append(untracked, path)
		} else {
			tracked = append(tracked, path)
		}
	}

	// Tracked changes first, untracked second. A tracked file with uncommitted
	// work is the stronger signal: it is already part of the project, so a
	// learning keyed by it is a learning about code that is changing right now,
	// while an untracked file may be scratch. Inside each group git's own order
	// is preserved — it is git's index order, which is at worst arbitrary and at
	// best groups what a single editing session touched, and nothing here is
	// cleverer than it. The caller's cap then keeps the strongest entries.
	paths := make([]string, 0, len(tracked)+len(untracked))
	paths = append(paths, tracked...)
	paths = append(paths, untracked...)
	if len(paths) > limit {
		paths = paths[:limit]
	}
	if len(paths) == 0 {
		// A clean tree answers nil, not an empty slice: callers (and
		// FocusSet.Empty) treat "nothing dirty" and "could not ask" the same
		// way, as they must.
		return nil
	}
	return paths
}
