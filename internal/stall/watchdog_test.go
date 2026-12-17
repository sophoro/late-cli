package stall_test

// These tests drive the watchdog with a fake Child, an injected tick and an
// injected grace, so every timing property below is asserted in milliseconds
// instead of by waiting on a hung provider. What they exist to protect, in
// order of how much it would hurt to lose it:
//
//   - the panic containment (TestPanickingChildIsContained). The child runs on
//     a goroutine Run owns, and recover() cannot cross a goroutine boundary, so
//     if Run's recover were removed — or registered after the call it is
//     supposed to contain — the process running THIS binary dies. A failing
//     assertion could not report itself; a PASS is the only proof.
//   - the grace cap (TestGraceExpiryReturnsWhileChildIsWedged): Run must free
//     its caller even when the child ignores Cancel() entirely. Asserted with an
//     outer timeout, so a hang is a failure with a message rather than a stuck
//     suite.
//   - "a user stop is not a stall", which the parent's tool result wording
//     depends on, and which is asserted twice: once for a child that unwinds and
//     once for a child that does not.
//   - nothing outliving Run on a path that is not an intentional abandonment
//     (TestNoGoroutineOutlivesRun).
//
// Synchronisation is always "at least N ticks have definitely happened"
// (poll/watchFor on the fake's read counter), never "exactly M milliseconds
// elapsed", so no test here can pass or fail by being lucky about timing.

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"late/internal/common"
	"late/internal/liveness"
	"late/internal/stall"
)

// fake is the fake Child. Its default body blocks until Cancel and then returns
// partial output, which is what a real cancelled child does (the executor
// commits the partial turn and returns it with a nil error); each test overrides
// `execute` to get some other behaviour — ignores cancellation, panics, returns
// immediately.
type fake struct {
	id string

	// execute is the child's body. nil means "wait to be released, then return
	// partial output".
	execute func(f *fake) (string, error)

	// released is closed by Cancel (default body) or by the test, so an
	// intentional abandonment can be cleaned up afterwards.
	released  chan struct{}
	releaseOn sync.Once

	// returned is closed by Execute on its way out, panic included, so a test
	// can prove the child goroutine finished.
	returned chan struct{}

	cancels atomic.Int32
	reads   atomic.Int32
	quiet   atomic.Int64 // the silence the fake reports, in nanoseconds

	mu    sync.Mutex
	phase string
}

func newFake(id string) *fake {
	return &fake{
		id:       id,
		released: make(chan struct{}),
		returned: make(chan struct{}),
		phase:    "streaming",
	}
}

func (f *fake) ID() string { return f.id }

func (f *fake) Execute(string) (string, error) {
	defer close(f.returned)
	if f.execute != nil {
		return f.execute(f)
	}
	<-f.released
	return "partial work", nil
}

func (f *fake) Cancel() {
	f.cancels.Add(1)
	// A cancel releases the default body, like a ctx-respecting child.
	if f.execute == nil {
		f.release()
	}
}

func (f *fake) Liveness() liveness.Snapshot {
	f.reads.Add(1)
	f.mu.Lock()
	phase := f.phase
	f.mu.Unlock()
	return liveness.Snapshot{Quiet: time.Duration(f.quiet.Load()), Phase: phase}
}

func (f *fake) release() { f.releaseOn.Do(func() { close(f.released) }) }

// setQuiet is how a test makes the child look stalled or recovered: the fake
// reports exactly the silence it is told to, so "crossed the threshold" is a
// literal in the test rather than a race against a real clock.
func (f *fake) setQuiet(d time.Duration) { f.quiet.Store(int64(d)) }

// setPhase swaps the phase under the mutex the watchdog reads through.
func (f *fake) setPhase(p string) {
	f.mu.Lock()
	f.phase = p
	f.mu.Unlock()
}

func (f *fake) cancelCount() int { return int(f.cancels.Load()) }

// tickCount is how many times the watchdog has read the child — the only honest
// way to synchronise on "a tick happened", because a tick is an event inside Run.
func (f *fake) tickCount() int { return int(f.reads.Load()) }

// poll waits for cond, bounded. Safe to call from a helper goroutine, where
// t.Fatalf would be wrong.
func poll(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
}

// watchFor fails the test if cond never holds.
func watchFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	if !poll(2*time.Second, cond) {
		t.Fatalf("timed out waiting for %s", what)
	}
}

// startRun calls Run on a helper goroutine and returns the Result channel, for
// tests that must assert something while the watchdog is still in flight.
func startRun(ctx context.Context, c stall.Child, p stall.Policy, tick, grace time.Duration,
	onNotice, onStopped func(liveness.Snapshot)) <-chan stall.Result {

	out := make(chan stall.Result, 1)
	go func() { out <- stall.Run(ctx, c, p, tick, grace, onNotice, onStopped) }()
	return out
}

// mustReturn takes a Result or fails the test rather than hanging the suite.
func mustReturn(t *testing.T, resCh <-chan stall.Result, what string) stall.Result {
	t.Helper()
	select {
	case res := <-resCh:
		return res
	case <-time.After(5 * time.Second):
		t.Fatalf("Run did not return (%s)", what)
		return stall.Result{}
	}
}

// fastTick and smallGrace are the injected intervals: short enough that "several
// ticks elapsed" is instantaneous, long enough that the ticker is genuinely a
// ticker and not a spin.
const (
	fastTick   = 2 * time.Millisecond
	smallGrace = 40 * time.Millisecond
)

// 1. Notice: exactly once per episode, only at or past the threshold, and again
// after a recovery. ModelStop stays 0 so this cannot accidentally be a stop test.
func TestNoticeFiresOncePerEpisodeOnlyPastThreshold(t *testing.T) {
	f := newFake("notice-1")
	f.setQuiet(0)

	var notices atomic.Int32
	var mu sync.Mutex
	var seen []liveness.Snapshot
	onNotice := func(s liveness.Snapshot) {
		mu.Lock()
		seen = append(seen, s)
		mu.Unlock()
		notices.Add(1)
	}

	const notice = 50 * time.Millisecond
	resCh := startRun(context.Background(), f, stall.Policy{Notice: notice}, fastTick, smallGrace, onNotice, nil)

	// Nothing is stalled yet: several ticks must pass without a word.
	watchFor(t, "two ticks with the child live", func() bool { return f.tickCount() >= 2 })
	if got := notices.Load(); got != 0 {
		t.Fatalf("a live child was noticed %d time(s); silence under the threshold must be silent", got)
	}

	// Cross the threshold, then give the watchdog plenty of ticks to chatter.
	f.setQuiet(notice + 10*time.Millisecond)
	watchFor(t, "the first notice", func() bool { return notices.Load() >= 1 })
	before := f.tickCount()
	watchFor(t, "several more ticks after the first notice", func() bool { return f.tickCount() >= before+3 })
	if got := notices.Load(); got != 1 {
		t.Fatalf("notice count = %d, want 1: one stall episode earns one notice", got)
	}

	// Recover — and make sure the recovery is actually observed before stalling
	// again, or this would only re-test coalescing.
	f.setQuiet(0)
	baseline := f.tickCount()
	watchFor(t, "a tick that saw the recovery", func() bool { return f.tickCount() >= baseline+2 })
	if got := notices.Load(); got != 1 {
		t.Fatalf("notice count changed to %d during the recovery", got)
	}

	// Stall again: a fresh episode earns a fresh notice.
	f.setQuiet(notice + 10*time.Millisecond)
	watchFor(t, "a second notice for the second stall", func() bool { return notices.Load() >= 2 })

	// Wind down: release the child so Run returns through the result channel.
	f.release()
	res := mustReturn(t, resCh, "clean shutdown")
	if res.Stalled || res.Output != "partial work" {
		t.Errorf("Result = %+v, want the child's output with no stall flags", res)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seen) < 2 {
		t.Fatalf("recorded %d notices, want >= 2", len(seen))
	}
	for i, s := range seen {
		if s.Quiet < notice {
			t.Errorf("notice %d reported Quiet %v, under the %v threshold: a notice must only fire at or past it", i, s.Quiet, notice)
		}
		if s.Phase != "streaming" {
			t.Errorf("notice %d reported phase %q, want the phase the child was in", i, s.Phase)
		}
	}
	if n := f.cancelCount(); n != 0 {
		t.Errorf("Cancel called %d time(s) on a notice-only stall; noticing must never cancel", n)
	}
}

// 2. Stop: Cancel exactly once, partial output preserved, flags and the deciding
// snapshot reported, one onStopped.
func TestStopCancelsOnceAndReturnsPartialOutput(t *testing.T) {
	f := newFake("stop-1")
	f.setQuiet(time.Minute)
	f.setPhase("tool bash")

	var mu sync.Mutex
	var stopped []liveness.Snapshot
	onStopped := func(s liveness.Snapshot) {
		mu.Lock()
		stopped = append(stopped, s)
		mu.Unlock()
	}

	p := stall.Policy{Notice: time.Millisecond, ModelStop: 10 * time.Millisecond, ToolStop: 10 * time.Millisecond}
	resCh := startRun(context.Background(), f, p, fastTick, time.Second, nil, onStopped)
	res := mustReturn(t, resCh, "the stop path")

	if !res.Stalled || !res.Stopped {
		t.Fatalf("Result = %+v, want both Stalled and Stopped", res)
	}
	if res.Abandoned {
		t.Errorf("Abandoned = true, want false: the child unwound inside the grace window")
	}
	if res.Output != "partial work" {
		t.Errorf("Output = %q, want the child's partial work: nothing a stopped child produced may be dropped", res.Output)
	}
	if res.Err != nil {
		t.Errorf("Err = %v, want nil", res.Err)
	}
	if res.Quiet != time.Minute {
		t.Errorf("Quiet = %v, want the deciding snapshot's %v", res.Quiet, time.Minute)
	}
	if res.Phase != "tool bash" {
		t.Errorf("Phase = %q, want the deciding snapshot's phase", res.Phase)
	}
	// Ticks keep firing while the child unwinds; the sync.Once is what holds the
	// destructive call to one.
	if n := f.cancelCount(); n != 1 {
		t.Fatalf("Cancel called %d time(s), want exactly 1", n)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(stopped) != 1 {
		t.Fatalf("onStopped called %d time(s), want exactly 1", len(stopped))
	}
	if stopped[0].Quiet != time.Minute || stopped[0].Phase != "tool bash" {
		t.Errorf("onStopped got %+v, want the deciding snapshot", stopped[0])
	}
}

// 3. The grace cap: the child ignores Cancel() outright — the case Rev 1 could
// only promise. Run must come back with Abandoned, must not hang, and must leave
// a trace of the work it could not use.
func TestGraceExpiryReturnsWhileChildIsWedged(t *testing.T) {
	logPath := installErrorLog(t)

	f := newFake("wedged-1")
	f.setQuiet(10 * time.Minute)
	f.execute = func(f *fake) (string, error) {
		<-f.released // ignores Cancel entirely
		return "late work", nil
	}

	resCh := startRun(context.Background(), f, stall.Policy{ModelStop: time.Millisecond}, fastTick, smallGrace, nil, nil)

	var res stall.Result
	select {
	case res = <-resCh:
	case <-time.After(3 * time.Second):
		f.release()
		t.Fatal("Run hung on a child that ignores Cancel(): the grace cap is the whole point of the owned goroutine")
	}

	if !res.Abandoned {
		t.Fatalf("Result = %+v, want Abandoned: Cancel() never unstuck the child", res)
	}
	if !res.Stalled || !res.Stopped {
		t.Errorf("Result = %+v, want Stalled and Stopped: this WAS a stall the watchdog acted on", res)
	}
	if res.Output != "" {
		t.Errorf("Output = %q, want empty: the parent could not wait for it", res.Output)
	}
	if res.Quiet != 10*time.Minute {
		t.Errorf("Quiet = %v, want the deciding silence, so the parent can name it", res.Quiet)
	}
	if res.Phase != "streaming" {
		t.Errorf("Phase = %q, want the deciding phase", res.Phase)
	}
	if n := f.cancelCount(); n < 1 {
		t.Errorf("Cancel called %d time(s); the watchdog must try before abandoning", n)
	}

	// Let the wedged call finish, and require the late arrival to be recorded:
	// the parent lost the work, so the log line is the only evidence it existed.
	f.release()
	<-f.returned
	watchFor(t, "the late arrival to be recorded in the error log", func() bool {
		return errorLogHas(t, logPath, "wedged-1", "discarded")
	})
}

// 4. Parent cancellation is a user gesture, not a stall — and a child that
// unwinds promptly still has its partial output collected.
func TestParentCancellationIsNotAStall(t *testing.T) {
	f := newFake("user-1")
	f.setQuiet(0)
	// Cancel() unblocks Execute: a child that honours its context, i.e. the
	// normal case.
	f.execute = func(f *fake) (string, error) {
		<-f.released
		return "half a report", nil
	}
	go func() {
		if poll(2*time.Second, func() bool { return f.cancelCount() >= 1 }) {
			f.release()
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	// The policy is fully armed and irrelevant: Quiet is 0, so nothing is a
	// stall, and the Result must say so.
	resCh := startRun(ctx, f, stall.Policy{Notice: time.Millisecond, ModelStop: time.Millisecond}, fastTick, 500*time.Millisecond, nil, nil)
	watchFor(t, "the watchdog to start watching", func() bool { return f.tickCount() >= 1 })
	cancel()
	res := mustReturn(t, resCh, "user cancellation")

	if res.Stalled {
		t.Errorf("Stalled = true, want false: a person pressing Esc is not a fault in the child")
	}
	if res.Stopped {
		t.Errorf("Stopped = true, want false: Run was stopped by its caller, the watchdog was not")
	}
	if res.Abandoned {
		t.Errorf("Abandoned = true, want false: the child unwound promptly")
	}
	if res.Output != "half a report" {
		t.Errorf("Output = %q, want the partial output collected after a user stop", res.Output)
	}
	if res.Panicked {
		t.Error("Panicked = true, want false")
	}
	if n := f.cancelCount(); n != 1 {
		t.Errorf("Cancel called %d time(s), want exactly 1", n)
	}
}

// 4b. A user stop of a child that ignores cancellation is Abandoned and is still
// not a stall. The wait on this path is capped at maxUserCancelWait, which is
// what lets a short injected grace keep the test fast.
func TestUserStopOfAWedgedChildIsAbandonedButNotStalled(t *testing.T) {
	installErrorLog(t)

	f := newFake("wedged-user")
	f.execute = func(f *fake) (string, error) {
		<-f.released
		return "", nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	resCh := startRun(ctx, f, stall.Policy{}, fastTick, 60*time.Millisecond, nil, nil)
	cancel()
	res := mustReturn(t, resCh, "user cancellation of a wedged child")

	if !res.Abandoned {
		t.Fatalf("Result = %+v, want Abandoned", res)
	}
	if res.Stalled || res.Stopped {
		t.Errorf("Result = %+v, want neither Stalled nor Stopped: the user stopped this, not the watchdog", res)
	}
	f.release()
}

// 5. The regression guard for moving the child onto its own goroutine. Without
// Run's recover, these panics cross a goroutine boundary and kill the test
// binary, so this test cannot report its own failure — passing is the proof.
func TestPanickingChildIsContained(t *testing.T) {
	for _, tc := range []struct {
		name  string
		panic any
		want  string
	}{
		{"string panic", "boom", "subagent panicked: boom"},
		{"error panic", errors.New("bad tool"), "subagent panicked: bad tool"},
		{"struct panic", struct{ Code int }{7}, "subagent panicked: {7}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake("panic-1")
			f.execute = func(f *fake) (string, error) { panic(tc.panic) }
			// Armed policy and a huge apparent silence: a panic must not be
			// dressed up as a stall.
			f.setQuiet(10 * time.Minute)

			resCh := startRun(context.Background(), f, stall.Policy{ModelStop: time.Millisecond}, fastTick, smallGrace, nil, nil)
			res := mustReturn(t, resCh, "a contained panic")

			if !res.Panicked {
				t.Fatalf("Result = %+v, want Panicked: the process survived, so the recover ran", res)
			}
			if res.Err == nil || res.Err.Error() != tc.want {
				t.Errorf("Err = %v, want exactly %q", res.Err, tc.want)
			}
			if res.Stalled {
				t.Error("Stalled = true, want false: a panic is not a stall")
			}
			if res.Output != "" {
				t.Errorf("Output = %q, want empty", res.Output)
			}
			if n := f.cancelCount(); n != 0 {
				t.Errorf("Cancel called %d time(s); a panic needs no cancellation", n)
			}
		})
	}
}

// 5b. Panic containment is an ORDER property as much as a presence property, and
// order is invisible to a runtime test: recover() cannot catch what panicked
// before the defer was registered, and a blocking send inside it would turn a
// contained panic into a deadlock the moment the channel's capacity changes. Both
// are asserted against the source of the goroutine Run starts.
func TestChildGoroutineRecoversBeforeItSends(t *testing.T) {
	path := "watchdog.go"
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}

	var run *ast.FuncDecl
	for _, d := range file.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == "Run" {
			run = fn
			break
		}
	}
	if run == nil {
		t.Fatal("no func Run in watchdog.go")
	}

	var body *ast.BlockStmt
	ast.Inspect(run, func(n ast.Node) bool {
		if body != nil {
			return false
		}
		if gs, ok := n.(*ast.GoStmt); ok {
			if lit, ok := gs.Call.Fun.(*ast.FuncLit); ok {
				body = lit.Body
				return false
			}
		}
		return true
	})
	if body == nil {
		t.Fatal("Run does not start a goroutine literal: the child must run on a goroutine Run owns")
	}
	if len(body.List) == 0 {
		t.Fatal("the child goroutine has an empty body")
	}

	deferred, ok := body.List[0].(*ast.DeferStmt)
	if !ok {
		t.Fatalf("the first statement of the child goroutine is %T, want a defer: a recover registered after the call cannot contain it", body.List[0])
	}
	lit, ok := deferred.Call.Fun.(*ast.FuncLit)
	if !ok {
		t.Fatalf("the first defer does not call a function literal (%T)", deferred.Call.Fun)
	}
	if !callsRecover(lit.Body) {
		t.Fatal("the first defer does not call recover()")
	}
	requireNonBlockingSends(t, fset, lit.Body, "the recover's send")

	// The recover must be registered before Execute is called, and the ordinary
	// (non-panic) send must be non-blocking too.
	var execPos token.Pos = token.NoPos
	ast.Inspect(body, func(n ast.Node) bool {
		if se, ok := n.(*ast.SelectorExpr); ok && se.Sel.Name == "Execute" {
			execPos = se.Pos()
			return false
		}
		return true
	})
	if !execPos.IsValid() {
		t.Fatal("the child goroutine never calls Execute")
	}
	if deferred.Pos() >= execPos {
		t.Error("the recover defer is registered after the call to Execute")
	}
	requireNonBlockingSends(t, fset, body, "the child result send")
}

func callsRecover(b *ast.BlockStmt) bool {
	found := false
	ast.Inspect(b, func(n ast.Node) bool {
		if ce, ok := n.(*ast.CallExpr); ok {
			if id, ok := ce.Fun.(*ast.Ident); ok && id.Name == "recover" {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

// requireNonBlockingSends fails if any send inside body sits outside the case
// arm of a select that has a default arm. The capacity of resCh is an
// implementation detail of Run; the panic path must not depend on it, because a
// blocking send on the way out of a recover would convert a contained panic into
// a deadlock instead of a Result.
func requireNonBlockingSends(t *testing.T, fset *token.FileSet, body *ast.BlockStmt, what string) {
	t.Helper()

	// Positions of every send that is guarded, and of every send at all. A
	// select has a default arm when one of its CommClauses has no Comm.
	guarded := map[token.Pos]bool{}
	var sends []token.Pos
	ast.Inspect(body, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectStmt)
		if !ok || sel.Body == nil {
			return true
		}
		hasDefault := false
		for _, stmt := range sel.Body.List {
			if cs, ok := stmt.(*ast.CommClause); ok && cs.Comm == nil {
				hasDefault = true
			}
		}
		if !hasDefault {
			return true
		}
		for _, stmt := range sel.Body.List {
			cs, ok := stmt.(*ast.CommClause)
			if !ok || cs.Comm == nil {
				continue
			}
			// In `case resCh <- x:` the send IS the communication, so it hangs
			// off Comm rather than off the clause body.
			if send, ok := cs.Comm.(*ast.SendStmt); ok {
				guarded[send.Pos()] = true
			}
			for _, s := range cs.Body {
				if send, ok := s.(*ast.SendStmt); ok {
					guarded[send.Pos()] = true
				}
			}
		}
		return true
	})
	ast.Inspect(body, func(n ast.Node) bool {
		if send, ok := n.(*ast.SendStmt); ok {
			sends = append(sends, send.Pos())
		}
		return true
	})

	if len(sends) == 0 {
		t.Fatalf("%s: no send found in the child goroutine", what)
	}
	for _, p := range sends {
		if !guarded[p] {
			t.Errorf("%s at %s is not inside a select with a default case: a full channel would block it",
				what, fset.Position(p))
		}
	}
}

// 6. The buffer of exactly 1 is load-bearing. After Run abandons it stops
// reading, so the child goroutine must still be able to deposit and EXIT; with
// capacity 0 and no reader the send would park that goroutine forever.
func TestAbandonedChildStillTerminates(t *testing.T) {
	installErrorLog(t)

	f := newFake("abandoned-1")
	f.setQuiet(time.Hour)
	f.execute = func(f *fake) (string, error) {
		<-f.released // ignores Cancel, then comes back long after Run has gone
		return "arrived too late", nil
	}

	resCh := startRun(context.Background(), f, stall.Policy{ModelStop: time.Millisecond}, fastTick, smallGrace, nil, nil)
	res := mustReturn(t, resCh, "abandonment")
	if !res.Abandoned {
		t.Fatalf("Result = %+v, want Abandoned before the child is released", res)
	}

	// Now let it return. Nothing is reading resCh any more, so this completes
	// only because the send could land in a buffer.
	f.release()
	select {
	case <-f.returned:
	case <-time.After(2 * time.Second):
		t.Fatal("the child goroutine blocked on returning after Run stopped reading: resCh must have capacity 1")
	}
}

// 7. A disabled policy is a pure pass-through: the child's result comes back
// unchanged, it is never cancelled, and there is no tick work at all — no ticker
// and no Liveness reads, so switching the watchdog off costs nothing on the
// spawn path.
func TestDisabledPolicyIsPassThrough(t *testing.T) {
	// The child returns on its own: a disabled policy will never cancel it, so
	// this is exactly the pass-through it claims to be.
	f := newFake("off-1")
	f.execute = func(f *fake) (string, error) { return "all of it", nil }
	guard := func(liveness.Snapshot) {
		t.Error("a callback fired under a disabled policy")
	}
	res := stall.Run(context.Background(), f, stall.Policy{}, fastTick, smallGrace, guard, guard)

	if res.Output != "all of it" {
		t.Errorf("Output = %q, want the child's output unchanged", res.Output)
	}
	if res.Err != nil {
		t.Errorf("Err = %v, want nil", res.Err)
	}
	if res.Stalled || res.Stopped || res.Abandoned || res.Panicked {
		t.Errorf("Result = %+v, want a pass-through with no flags", res)
	}
	if n := f.cancelCount(); n != 0 {
		t.Errorf("Cancel called %d time(s), want none", n)
	}
	// A child that looks catastrophically stalled is still left alone, and no
	// snapshot is even taken.
	f2 := newFake("off-2")
	f2.setQuiet(12 * time.Hour)
	f2.execute = func(f *fake) (string, error) { return "still fine", nil }
	res2 := stall.Run(context.Background(), f2, stall.Policy{}, fastTick, smallGrace, guard, guard)
	if res2.Output != "still fine" {
		t.Errorf("Output = %q, want the child's output untouched", res2.Output)
	}
	if res2.Stalled || res2.Stopped {
		t.Errorf("Result = %+v, want a disabled policy to never intervene", res2)
	}
	if n := f2.cancelCount(); n != 0 {
		t.Errorf("Cancel called %d time(s) under a disabled policy", n)
	}
	if n := f2.tickCount(); n != 0 {
		t.Errorf("Liveness was read %d time(s) under a disabled policy, want 0: no ticker should exist at all", n)
	}
}

// 8. Nothing outlives Run on a path that is not an intentional abandonment. The
// baseline is taken inside this test and compared after settling, so a goroutine
// belonging to the runtime or to an earlier test cannot make it flap.
func TestNoGoroutineOutlivesRun(t *testing.T) {
	settle()
	baseline := runtime.NumGoroutine()

	// (a) plain completion.
	plain := newFake("plain")
	plain.execute = func(f *fake) (string, error) { return "ok", nil }
	if r := stall.Run(context.Background(), plain, stall.Policy{Notice: time.Millisecond, ModelStop: time.Millisecond}, fastTick, smallGrace, nil, nil); r.Output != "ok" {
		t.Fatalf("plain run returned %+v", r)
	}

	// (b) a stop that unwinds.
	stopped := newFake("stopped")
	stopped.setQuiet(time.Minute)
	if r := stall.Run(context.Background(), stopped, stall.Policy{ModelStop: time.Millisecond}, fastTick, time.Second, nil, nil); !r.Stalled {
		t.Fatalf("stop run returned %+v", r)
	}

	// (c) notices, then a clean finish.
	notified := newFake("notified")
	notified.setQuiet(time.Minute)
	notified.execute = func(f *fake) (string, error) {
		time.Sleep(4 * time.Millisecond)
		return "late but fine", nil
	}
	if r := stall.Run(context.Background(), notified, stall.Policy{Notice: time.Millisecond}, fastTick, smallGrace, nil, nil); r.Stalled {
		t.Fatalf("notice-only run reported Stalled: %+v", r)
	}

	// (d) a contained panic.
	panicky := newFake("panicky")
	panicky.execute = func(f *fake) (string, error) { panic("nope") }
	if r := stall.Run(context.Background(), panicky, stall.Policy{}, fastTick, smallGrace, nil, nil); !r.Panicked {
		t.Fatalf("panic run returned %+v", r)
	}

	// (e) a user cancellation of a child that unwinds.
	userCtx, cancelUser := context.WithCancel(context.Background())
	user := newFake("user-cancel")
	user.execute = func(f *fake) (string, error) {
		<-f.released
		return "user partial", nil
	}
	userRes := startRun(userCtx, user, stall.Policy{}, fastTick, time.Second, nil, nil)
	go func() {
		if poll(2*time.Second, func() bool { return user.cancelCount() >= 1 }) {
			user.release()
		}
	}()
	cancelUser()
	if r := mustReturn(t, userRes, "user cancel"); r.Stalled {
		t.Fatalf("user cancel reported Stalled: %+v", r)
	}

	if !poll(2*time.Second, func() bool { return runtime.NumGoroutine() <= baseline }) {
		buf := make([]byte, 1<<16)
		buf = buf[:runtime.Stack(buf, true)]
		t.Errorf("goroutines after Run: %d, baseline %d — something outlived Run on a non-abandoned path\n%s",
			runtime.NumGoroutine(), baseline, buf)
	}
}

// TestDefaults pins the two exported fallbacks and that Run applies them: 0 for
// tick or grace must mean "use the default", never "spin" and never "wait
// forever".
func TestDefaults(t *testing.T) {
	if stall.DefaultTick != 5*time.Second {
		t.Errorf("DefaultTick = %v, want 5s", stall.DefaultTick)
	}
	if stall.DefaultGrace != 30*time.Second {
		t.Errorf("DefaultGrace = %v, want 30s", stall.DefaultGrace)
	}

	f := newFake("defaults")
	f.execute = func(f *fake) (string, error) { return "fine", nil }
	done := make(chan stall.Result, 1)
	go func() { done <- stall.Run(context.Background(), f, stall.Policy{Notice: time.Minute}, 0, 0, nil, nil) }()
	select {
	case res := <-done:
		if res.Output != "fine" || res.Stalled || res.Abandoned {
			t.Errorf("Result = %+v with tick=0 and grace=0", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run with tick=0 never returned: the tick default is not being applied")
	}
}

// TestCallbacksAreOptional: nil onNotice/onStopped is the common wiring, and Run
// must not dereference them.
func TestCallbacksAreOptional(t *testing.T) {
	f := newFake("nilcb")
	f.setQuiet(time.Minute)
	res := stall.Run(context.Background(), f, stall.Policy{Notice: time.Millisecond, ModelStop: time.Millisecond}, fastTick, time.Second, nil, nil)
	if !res.Stalled || res.Output != "partial work" {
		t.Fatalf("Result = %+v", res)
	}
}

// TestNilChildIsReportedAsAWiringBug: a missing child must not be laundered into
// "the child panicked", because the two need completely different fixes.
func TestNilChildIsReportedAsAWiringBug(t *testing.T) {
	res := stall.Run(context.Background(), nil, stall.Policy{}, fastTick, smallGrace, nil, nil)
	if res.Panicked {
		t.Error("Panicked = true for a nil child; that is a wiring bug, not a child panic")
	}
	if res.Err == nil || !strings.Contains(res.Err.Error(), "nil child") {
		t.Errorf("Err = %v, want a message naming the nil child", res.Err)
	}
}

// settle lets goroutines that are mid-exit actually go, so a NumGoroutine
// comparison measures leaks rather than scheduling.
func settle() {
	for i := 0; i < 25; i++ {
		runtime.Gosched()
		time.Sleep(2 * time.Millisecond)
	}
}

// installErrorLog points the process-wide critical-error log at a temp file so
// the abandonment traces can be asserted instead of assumed, and disables it
// again afterwards. There is no exported getter for the previous value, and
// nothing else in this package logs, so "disabled" is the correct restore.
func installErrorLog(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "late-errors.log")
	l, err := common.OpenErrorLogAt(path)
	if err != nil {
		t.Fatalf("open error log: %v", err)
	}
	common.SetErrorLog(l)
	t.Cleanup(func() { common.SetErrorLog(nil) })
	return path
}

// errorLogHas reports whether any stall line logged to path names all needles.
func errorLogHas(t *testing.T, path string, needles ...string) bool {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.Contains(line, `"component":"stall"`) {
			continue
		}
		ok := true
		for _, n := range needles {
			if !strings.Contains(line, n) {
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
