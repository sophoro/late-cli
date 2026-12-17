// The watchdog half of this package: Run, which owns one child goroutine and
// one buffered result channel, and blocks the caller until the child finishes,
// the policy stops it, or the caller's context is cancelled. The package doc
// lives in policy.go.
//
// Two properties here look incidental and are not, so they are argued in place
// as well as at the declarations they belong to:
//
//   - the child runs on a goroutine Run creates, not on the caller's. Without
//     that there is no way to stop waiting on a child that ignores
//     cancellation, and "return anyway after the grace window" is a promise you
//     cannot keep: you cannot return from a call that has not returned. The
//     result channel is only the wait mechanism — cancellation is still the
//     mitigation.
//   - panic containment is therefore mandatory, not a follow-up. recover()
//     only catches a panic on the panicking goroutine, so moving the child off
//     the caller's goroutine silently opts out of the containment
//     runToolCall gives a tool today (internal/executor/executor.go,
//     runToolCall). If Run did not reproduce it, one buggy child tool would end
//     the process — root agent, sibling subagents and TUI included.
//
// There is deliberately no watcher goroutine: Run's own select is the watcher,
// so the only thing that can outlive Run is a child wedged in a tool that
// ignores its context, and Run has already stopped waiting on that.

package stall

import (
	"context"
	"fmt"
	"sync"
	"time"

	"late/internal/common"
	"late/internal/liveness"
)

// Child is the slice of common.Orchestrator the watchdog needs, kept to four
// methods so it can be satisfied by a fake in a test with no orchestrator, no
// provider and no session. *orchestrator.BaseOrchestrator satisfies it today.
//
// It is not a new capability: ID and Execute and Cancel are already on
// common.Orchestrator, and Liveness was added for this. Keeping it a plain
// interface here rather than taking an orchestrator is what lets the whole
// destructive path be exercised without a network.
type Child interface {
	// ID names the child, for the error-log trace on the one path where Run
	// stops waiting for it.
	ID() string

	// Execute runs the child's turn. Run always calls it with "" — the text a
	// child was spawned with is already inside it — and Run calls it on Run's
	// own goroutine, never on the caller's.
	Execute(text string) (string, error)

	// Cancel asks the child to stop: it aborts the provider request, kills any
	// shell the child is sitting in, and propagates down to the child's own
	// grandchildren. It never touches the parent's context.
	Cancel()

	// Liveness reads the child's last sign of life. Called once per tick, on
	// the caller's goroutine, so a slow implementation delays a tick rather
	// than corrupting state.
	Liveness() liveness.Snapshot
}

// Result is what Run hands back: the child's own output and error, plus an
// honest account of whether the watchdog had to intervene.
//
// The two flags are kept apart because they mean different things to the
// parent, which has to write a tool result from them. Stalled means the child
// was quiet long enough to be judged stuck; Stopped means Run escalated to
// Cancel(). A user's Esc sets neither — a person stopping a run is not a fault
// in the child, and labelling it one would send the parent off deciding whether
// to re-spawn.
type Result struct {
	// Output is whatever the child returned. Preserved on every path except
	// Abandoned: a cancelled child reports the partial turn it did produce,
	// and that partial work is the reason the parent can continue instead of
	// starting over.
	Output string

	// Err is the child's error, or, when Panicked is set, the panic formatted
	// as an error. Run never invents an error of its own — a stall it
	// recovered from is reported by the flags, not by Err, so a caller that
	// only checks err != nil keeps the behaviour it has today.
	Err error

	// Stalled is set when the watchdog intervened, i.e. it reached
	// ActionStop and cancelled the child.
	Stalled bool

	// Stopped is set when Run called Cancel(). It is also set for a child it
	// cancelled because the caller's context went away... which is reported
	// with Stalled false, so the pair still distinguishes a stall from a user
	// stop. See Run's ctx case.
	Stopped bool

	// Quiet is the silence read at the deciding tick — the duration to name in
	// the parent's tool result ("no sign of life for 4m3s").
	Quiet time.Duration

	// Phase is the phase read at the deciding tick, e.g. "streaming" or
	// "tool bash". It says what the child was stuck ON, which is the part an
	// operator acts on.
	Phase string

	// Panicked means the child's Execute panicked and Run contained it. Err
	// carries "subagent panicked: %v". Nothing else in the process has seen
	// that panic, so this flag is the only evidence it happened.
	Panicked bool

	// Abandoned means Run stopped waiting for a child that would not unwind —
	// Cancel() had no effect inside the grace window, or the caller's context
	// was cancelled and the child ignored that too. Output is empty on this
	// path because there is none; the late arrival is recorded in the
	// critical-error log instead. This is the one case where work is lost, and
	// it requires a tool that ignores its context.
	Abandoned bool
}

// The two intervals Run falls back on when the caller passes something useless.
// They are exported because cmd/late wires the watchdog with exactly these and
// should name them rather than repeat a magic number that would then disagree
// with this one if either changed.
const (
	// DefaultTick is how often Run reads a snapshot. It is a reporting
	// resolution, not a threshold: the thresholds live in the Policy, so a tick
	// this coarse cannot stop a child early, and the worst-case overshoot is
	// one tick. Making it shorter would put c.Liveness() — and therefore an
	// atomic read plus, later, whatever a caller hangs off it — on a timer with
	// no benefit.
	DefaultTick = 5 * time.Second

	// DefaultGrace is how long a cancelled child is given to unwind before Run
	// frees the parent without it. It has to exceed the time a well-behaved
	// child needs to abort an HTTP body read and return partial output, and it
	// has to be short enough that a tool ignoring its context costs the user
	// seconds, not minutes.
	DefaultGrace = 30 * time.Second

	// maxUserCancelWait caps how long Run waits for a child to unwind after the
	// USER pressed Esc. It is deliberately much shorter than DefaultGrace: on
	// the stall path the alternative is a hung session nobody can explain, so
	// waiting 30s for partial output is worth it; on the user path a person is
	// standing at the keyboard, and holding their turn for half a minute to
	// collect output they did not ask for is worse than losing it.
	maxUserCancelWait = 5 * time.Second
)

// Run drives c.Execute("") on a goroutine it owns and blocks the caller until
// the child finishes, the policy has the child stopped, or ctx is cancelled.
//
// It is the automatic mitigation for a child that has stopped producing signs
// of life, and it is the reason a silent provider connection stops being a
// hung session: the parent's turn continues with the child's partial work
// instead of waiting for bytes that are never going to arrive.
//
// The shape, and why it cannot be any simpler:
//
//   - The child runs on a goroutine Run creates, depositing into
//     resCh := make(chan Result, 1). The capacity is EXACTLY 1 and must never
//     become 0: after Run abandons a wedged child it stops reading, and the
//     goroutine still has to be able to deposit its result and exit rather than
//     block forever on a send nobody will receive. With a capacity of 1 the
//     send always succeeds, so a child that comes back late leaves a trace
//     instead of a permanently parked goroutine.
//   - The FIRST deferred statement inside that goroutine is a recover().
//     recover() only catches panics on its own goroutine, so moving the child
//     off the caller's goroutine opts out of the containment the parent's tool
//     layer provides today; the recover has to be registered before Execute is
//     called, and the send inside it has to be non-blocking so a full channel
//     cannot turn a contained panic into a deadlock. Without this, one buggy
//     tool in one child kills the whole process.
//   - Run then blocks in ONE select over four cases: resCh, one ticker, ctx,
//     and a grace channel that stays nil until a stop is issued. A nil channel
//     is never ready, which is precisely "the grace window is not armed yet" —
//     it costs one variable where the obvious alternative is a second goroutine
//     with its own timer, its own channels and its own lifetime to reason
//     about. There is no watcher goroutine, by design.
//
// onNotice and onStopped are ALWAYS called on Run's caller goroutine, from
// inside the select body, and therefore never after Run has returned. That is a
// property of where they are called, not of a guard: Run has no goroutine of
// its own that could still be holding a callback when the caller has moved on.
// They are documented as "must not block" and cmd/late does not block (it
// pushes to the TUI with go, because that channel is unbuffered), but a
// callback that blocks can only ever delay the next tick — it cannot corrupt
// the watchdog, and it cannot outlive it.
//
// A Policy with no threshold armed is a pure pass-through: the child is still
// run on its own goroutine, because that is what keeps this one code path
// honest, but no ticker is created at all and c.Liveness() is never called, so
// an operator who turns all three ceilings off pays for the channel and nothing
// else. Parent cancellation is still honoured — disabling the watchdog must not
// disable the caller's ability to stop a child; it only means nothing Run
// observes will ever be called a stall.
func Run(ctx context.Context, c Child, p Policy, tick, grace time.Duration,
	onNotice func(liveness.Snapshot), onStopped func(liveness.Snapshot)) Result {

	if tick <= 0 {
		tick = DefaultTick
	}
	if grace <= 0 {
		grace = DefaultGrace
	}
	// A nil ctx has no Done channel to select on, and context.Background is
	// the one value that means "nobody is going to cancel me".
	if ctx == nil {
		ctx = context.Background()
	}
	// A nil child would otherwise surface as a nil-pointer panic recovered
	// below and reported as a child that panicked, which is a wiring bug
	// dressed up as a child bug. Say what it is.
	if c == nil {
		return Result{Err: fmt.Errorf("stall.Run: nil child")}
	}

	// now is the clock Run needs and Decide deliberately does not: nothing here
	// reads a snapshot's Quiet (the child computes it), but the abandonment
	// trace wants to know how late the late arrival actually was. Falling back
	// to time.Now keeps a hand-built Policy with a nil Now working, which is the
	// contract stated on Policy.Now.
	now := p.Now
	if now == nil {
		now = time.Now
	}

	// resCh is the child's return value turned into something selectable.
	// Capacity exactly 1 — see the package comment and the goroutine below.
	resCh := make(chan Result, 1)

	go func() {
		// Registered FIRST, before Execute, because recover() cannot catch
		// anything that panicked before the defer ran, and because a panic that
		// escapes this goroutine has no containment at all: it takes the
		// process down. The send is non-blocking so that a Run which has
		// already abandoned this child cannot make the panic path hang; at
		// capacity 1 it always succeeds, and the default arm is the guard
		// against a future edit that changes that capacity.
		defer func() {
			if r := recover(); r != nil {
				select {
				case resCh <- Result{
					Panicked: true,
					Err:      fmt.Errorf("subagent panicked: %v", r),
				}:
				default:
				}
			}
		}()

		out, err := c.Execute("")
		select {
		case resCh <- Result{Output: out, Err: err}:
		default:
		}
	}()

	// tickC stays nil when the policy is off, so the tick case below is never
	// ready and there is no ticker to stop and no snapshot to read. Same nil
	// channel trick as graceC, used for the opposite reason: here it expresses
	// "not monitoring" without a second select.
	var tickC <-chan time.Time
	if p.Enabled() {
		ticker := time.NewTicker(tick)
		// Stopping the ticker is Run's job on every path, including the two
		// that return from inside a nested select below.
		defer ticker.Stop()
		tickC = ticker.C
	}

	// graceC is the abandonment timer: nil (never ready) until Cancel has been
	// issued, then time.After(grace). Held in a variable rather than a
	// goroutine, so the whole watchdog is this one loop.
	var graceC <-chan time.Time

	// cancelOnce is not paranoia. Cancel is called from the tick case and from
	// the ctx case, and both can be reached in the same run — the user pressing
	// Esc a half-second after an automatic stop must not make a second call into
	// an orchestrator that is already tearing itself down.
	var cancelOnce sync.Once
	cancelChild := func() { cancelOnce.Do(c.Cancel) }

	// The watchdog's own state, all of it confined to this goroutine: nothing
	// below is touched by the child goroutine, so there is nothing to lock.
	var (
		stopped  bool              // Cancel() has been issued by the policy
		decision liveness.Snapshot // the snapshot that justified it
		reason   string            // Decide's wording, for the abandonment trace
		noticed  bool              // notice already sent for this episode
	)

	// finish decorates the child's own result with what the watchdog did. The
	// child's Output and Err are never overwritten: an automatic stop is a fact
	// about the wait, not a rewrite of what came back.
	finish := func(res Result) Result {
		if stopped {
			res.Stalled = true
			res.Stopped = true
			res.Quiet = decision.Quiet
			res.Phase = decision.Phase
		}
		return res
	}

	// giveUp frees the caller from a child that will not unwind. It is the only
	// path where output is lost, so it leaves a trace first: a goroutine waits
	// on resCh for however long the child takes and records the arrival through
	// the critical-error log, because "we could not wait" is not a good enough
	// record of work that went to the wall.
	giveUp := func(stalled bool) Result {
		go lateArrival(c.ID(), resCh, now(), now, reason)
		res := Result{Abandoned: true, Quiet: decision.Quiet, Phase: decision.Phase}
		if stalled {
			res.Stalled = true
			res.Stopped = true
		}
		return res
	}

	for {
		select {
		case res := <-resCh:
			// The normal path, and also the happy ending of the stall path: a
			// cancelled child still returns the partial turn it had produced.
			return finish(res)

		case <-tickC:
			snap := c.Liveness()
			act, why := p.Decide(snap)
			switch act {
			case ActionStop:
				// Arm once. Re-arming on every subsequent tick would push the
				// grace window out forever, and a tick always fires while the
				// child is still unwinding, so without this guard a
				// consistently-stalled child would never be abandoned. The
				// timer is armed BEFORE the callback for the same reason the
				// grace window should measure the cancel, not the cancel plus
				// however long the caller's reporting takes.
				if graceC == nil {
					stopped = true
					decision = snap
					reason = why
					// A stop supersedes the notice: without this, a child that
					// was noticed and then escalated would report twice for one
					// episode.
					noticed = true
					cancelChild()
					graceC = time.After(grace)
					if onStopped != nil {
						onStopped(snap)
					}
				}

			case ActionNotice:
				// Coalescing: one notice per escalating episode. The flag is
				// cleared below on any tick that no longer qualifies, so a
				// child that recovers and stalls again is noticed again — which
				// is the behaviour you want from a report, and the reason this
				// is a flag rather than "once per Run".
				if !noticed {
					noticed = true
					if onNotice != nil {
						onNotice(snap)
					}
				}

			case ActionNone:
				// A sign of life (or a policy that no longer sees a problem):
				// the episode is over, so the next one gets its own notice.
				noticed = false
			}

		case <-graceC:
			// Cancel() did not unstick it inside the grace window. Prefer a
			// result that landed on the line: select picks randomly among ready
			// cases, so check the channel first and keep the child's work if it
			// is already there, rather than declaring it abandoned by luck.
			select {
			case res := <-resCh:
				return finish(res)
			default:
			}
			return giveUp(true)

		case <-ctx.Done():
			// The caller's context went away — the user pressed Esc. This is not
			// a stall and must never be reported as one: the child is being shut
			// down because a person asked, so the parent must not be told to
			// decide whether to re-spawn it.
			//
			// Cancel, then still wait a little for the partial turn, because a
			// child that unwinds promptly costs nothing and its output is the
			// difference between a parent that can continue and one that has to
			// re-read the transcript.
			cancelChild()
			select {
			case res := <-resCh:
				return finish(res)
			case <-time.After(userCancelWait(grace)):
				// If the policy had ALREADY stopped this child before the user
				// gave up, the stall is the true story and stays reported as
				// one; a user stop only suppresses the label when the watchdog
				// had not intervened yet.
				return giveUp(stopped)
			}
		}
	}
}

// userCancelWait is the bounded wait on the parent-cancellation path: the
// configured grace, capped, so a caller that raised the grace for a genuinely
// stubborn child does not also make every Esc hold the parent's turn for that
// long. The cap is what keeps the promise a user stop is answered in seconds.
func userCancelWait(grace time.Duration) time.Duration {
	if grace < maxUserCancelWait {
		return grace
	}
	return maxUserCancelWait
}

// lateArrival waits for a child Run has already stopped waiting on and records
// the result it turned out to have. It exists so that the one path where the
// parent could not use the work still leaves evidence of it — with the child's
// ID, how long the child took to come back, and whether it panicked or
// errored — instead of vanishing.
//
// It is the only goroutine Run starts that can outlive Run, and it is bounded
// by the child: it exits as soon as the wedged call returns, because the
// buffered channel guarantees that send never blocked. If the child never
// returns at all, this goroutine is parked with it; that leak is the
// consequence of an un-cancellable tool, not of the watchdog, and the
// alternative — polling with a timeout — would lose the trace it is here for.
func lateArrival(id string, resCh <-chan Result, givenUpAt time.Time, now func() time.Time, reason string) {
	res, ok := <-resCh
	if !ok {
		return
	}
	late := now().Sub(givenUpAt)
	if late < 0 {
		late = 0
	}
	common.LogErrorf("stall",
		"subagent %s returned %s after the watchdog stopped waiting for it (grace expired: %s); output discarded, %d bytes, panicked=%t err=%v",
		id, late, reason, len(res.Output), res.Panicked, res.Err)
}
