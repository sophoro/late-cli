//go:build unix

package plugin

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRunHook_ProcessGroupKillsChildrenOnCancel(t *testing.T) {
	pluginDir := t.TempDir()
	pidFile := filepath.Join(pluginDir, "child.pid")
	script := filepath.Join(pluginDir, "group_child.sh")

	// Script starts a child in background, writes its pid, and waits
	body := "sleep 30 &\necho $! > " + pidFile + "\nwait"
	writeExecutableShell(t, script, body)

	// The hook must stay alive until the script has spawned its child and
	// written the pid file, so it is cancelled only once the pid file
	// appears — asserting the process-group kill requires the child to
	// exist first. The previous fixed 250ms budget for the spawn failed
	// deterministically on hosts whose fork/exec latency exceeded it: the
	// process group was SIGKILLed before the shell ever executed
	// `echo $! > pidFile`, so the pid file never appeared and the test
	// failed before the process-group assertion could run. runHook caps
	// hook execution at hookTimeout, so extend it for this test (same
	// pattern as the hookWaitDelay override below) and poll for the pid
	// file instead of budgeting the spawn; on loaded hosts shell startup
	// has been observed to take seconds.
	oldHookTimeout := hookTimeout
	hookTimeout = 60 * time.Second
	t.Cleanup(func() { hookTimeout = oldHookTimeout })

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	hookDone := make(chan error, 1)
	go func() {
		_, err := runHook(ctx, pluginDir, "group_child.sh", nil)
		hookDone <- err
	}()

	// Deadline-based poll for the pid file instead of a fixed spawn budget.
	// The limit is half the hook window so the poll can never race the
	// hook's own timeout.
	const pidFileWaitLimit = 30 * time.Second
	pidWaitStart := time.Now()
	for {
		// echo's `>` opens pidFile before writing it, so break only on non-empty content — an empty read in the open->write gap would break pid parsing.
		if b, err := os.ReadFile(pidFile); err == nil && strings.TrimSpace(string(b)) != "" {
			break
		}
		if elapsed := time.Since(pidWaitStart); elapsed > pidFileWaitLimit {
			cancel() // don't leak the hook if the pid file never appears
			// Wait for the hook goroutine to return before failing: the
			// deferred cleanup above restores the package-level hookTimeout
			// that runHook reads, so failing while it is still in flight is
			// a data race under -race.
			<-hookDone
			t.Fatalf("child pid file %s never appeared within %v", pidFile, elapsed)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// The child now exists; cancelling the hook must kill the whole
	// process group (asserted below).
	cancel()

	err := <-hookDone
	if err == nil {
		t.Fatal("expected hook to fail on context deadline")
	}

	// Read child pid
	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("reading child pid: %v", err)
	}
	pidStr := strings.TrimSpace(string(pidBytes))
	pid, err := strconv.Atoi(pidStr)
	if err != nil {
		t.Fatalf("parsing child pid %q: %v", pidStr, err)
	}

	// Poll until the process can no longer run. processIsGone treats a zombie
	// as gone — on a host whose PID 1 does not reap adopted grandchildren
	// (including `go test` as PID 1 under ./build.sh --test), kill(pid, 0)
	// would otherwise report this successfully SIGKILLed process as alive
	// forever.
	dead := false
	for i := 0; i < 50; i++ {
		if processIsGone(pid) {
			dead = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	if !dead {
		// Clean up runaway process if test failed
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("child process %d in process group was not killed upon hook cancellation", pid)
	}
}

func TestRunHook_WaitDelayBoundsInheritedPipeWait(t *testing.T) {
	pluginDir := t.TempDir()
	pidFile := filepath.Join(pluginDir, "child.pid")
	script := filepath.Join(pluginDir, "spawn_pipe_child.sh")

	// Child sleeps holding inherited stdout; parent records its PID and exits
	// immediately. WaitDelay must both bound the pipe wait and trigger cleanup
	// of the now-leaderless process group.
	body := "sleep 30 &\necho $! > " + pidFile + "\nexit 0"
	writeExecutableShell(t, script, body)

	oldWaitDelay := hookWaitDelay
	hookWaitDelay = 200 * time.Millisecond
	t.Cleanup(func() { hookWaitDelay = oldWaitDelay })

	start := time.Now()
	_, err := runHook(context.Background(), pluginDir, "spawn_pipe_child.sh", nil)
	elapsed := time.Since(start)

	if elapsed > 5*time.Second {
		t.Fatalf("hook execution took %v; WaitDelay did not bound execution time", elapsed)
	}
	if err == nil {
		t.Fatal("expected error due to wait delay timeout, got nil")
	}
	if !strings.Contains(err.Error(), "process I/O completion") {
		t.Fatalf("expected process I/O completion error, got: %v", err)
	}

	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("reading child pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil {
		t.Fatalf("parsing child pid %q: %v", strings.TrimSpace(string(pidBytes)), err)
	}

	dead := false
	for i := 0; i < 50; i++ {
		if processIsGone(pid) {
			dead = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !dead {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("child process %d was not killed after WaitDelay", pid)
	}
}

// processIsGone reports whether the OS process pid can no longer execute.
//
// A kill(pid, 0) probe alone is NOT a valid definition of "dead": a process
// that has already been SIGKILLed but not yet wait(2)ed by its parent is a
// zombie, and a zombie still answers signal 0 with success.
//
// The hook tests observe a *grandchild* — backgrounded by the hook script, so
// the Go test process is never its parent. When the process-group SIGKILL
// takes the script down along with its descendants, the grandchild is orphaned
// and reparented to PID 1. Hosts with a reaping init (systemd, launchd,
// `docker run --init`) collect it within milliseconds, so kill(pid, 0) starts
// failing with ESRCH almost immediately and the naive probe works. A container
// whose PID 1 is an ordinary program never calls wait(2) for adopted children,
// so the zombie persists indefinitely and a naive probe reports a
// successfully-killed process as alive forever. That is the normal case for
// this repo's test harnesses: `./build.sh --test` runs `go test` as PID 1
// (build.sh passes no --init, and the golang image's entrypoint is `go`), and
// the late-podman/devcontainer harness runs with the app itself as PID 1.
//
// A zombie is therefore treated as gone: it is the strongest available
// evidence that the SIGKILL reached the process group.
func processIsGone(pid int) bool {
	// Other unixes have a reaping init, so the zombie window there is tiny.
	// Only ESRCH means gone: EPERM means the process exists and must be
	// reported as alive.
	notThere := func() bool {
		return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
	}

	if runtime.GOOS != "linux" {
		return notThere()
	}

	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		// ENOENT with a working /proc means the pid is fully gone (killed
		// and reaped). Any other failure — including /proc not being
		// mounted at all — must NOT report "gone" for every pid, which
		// would silently turn the caller's assertion into a no-op.
		if errors.Is(err, os.ErrNotExist) && procFSUsable() {
			return true
		}
		return notThere()
	}

	// /proc/<pid>/stat is "pid (comm) state ppid ...". comm is free-form and
	// may contain spaces and parentheses, so the state field must be located
	// relative to the LAST ')' (the same rule procps uses), never the first.
	s := string(data)
	i := strings.LastIndex(s, ")")
	if i < 0 {
		return notThere()
	}
	fields := strings.Fields(s[i+1:])
	if len(fields) == 0 {
		return notThere()
	}
	// 'Z' = zombie: killed, waiting to be reaped. Anything else ('R', 'S',
	// 'D', 'T', ...) means the process is still live, so the caller keeps
	// polling.
	return fields[0][0] == 'Z'
}

// procFSUsable reports whether /proc is present, which lets processIsGone
// distinguish "this pid is gone" (ENOENT on /proc/<pid>/stat with a working
// /proc) from "/proc is simply not mounted here".
func procFSUsable() bool {
	_, err := os.Stat(filepath.Join("/proc", "1", "stat"))
	return err == nil
}
