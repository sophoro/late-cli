// Package liveness records the last sign of life of an agent and what it was
// doing when it showed it: one atomic timestamp plus one atomic phase string,
// plumbed through context.Context the way common.OrchestratorIDKey is.
//
// It exists because nothing below the TUI currently knows when an agent last
// did anything. A subagent stuck in a provider stream that has stopped sending
// bytes is indistinguishable, from the parent's side, from a subagent
// mid-build — the spinner keeps turning because the only per-agent activity
// signal in the tree is a display-side token counter
// (internal/tui/perf.go). A watchdog needs a readable "how long has this been
// quiet, and about what", and this package is exactly that, with no other
// responsibility.
//
// The phase vocabulary is plain strings, not constants, because call sites
// write them where they know them and one of them carries a suffix:
// "thinking", "streaming", "tool <name>", "tool done <name>", "awaiting
// approval", "compacting", "retrieving", "idle". Keeping them strings is what
// lets a policy read them by prefix — anything starting with "tool " names a
// call in flight — and it means an unrecognised phase is still a phase with a
// timestamp on it. A consumer must therefore treat an unknown phase as
// monitored-but-unclassified, never as no signal at all.
//
// Everything here is lock-free and safe to call from any goroutine, including a
// nil *Tracker: the touch sites sit on the per-streamed-token path and inside
// tool middleware, where a lock would be a contention point and a missing nil
// check would be a panic waiting in whichever call site forgot it. Callers that
// have no tracker — the root agent, single-shot tool calls, and every test
// written before this package existed — must keep working untouched, which is
// why the package-level Touch is a silent no-op rather than an error.
//
// The dependency arrows point at the standard library only. Importing
// orchestrator, tui or config from here would close a cycle the moment those
// packages tick a tracker, which is exactly what it must never do.
package liveness

import (
	"context"
	"sync/atomic"
	"time"
)

// Tracker is an agent's "last activity + current phase" pair. The zero Tracker
// is usable and means "never touched": it reports zero silence and an empty
// phase rather than a stall since 1970, so a caller that never seeded one reads
// as unmonitored, not as hung.
type Tracker struct {
	// last is the instant of the most recent touch, in Unix nanoseconds. Zero
	// is reserved for "never touched" — the only way to tell an unseeded
	// tracker apart from a stalled one without carrying a second flag.
	last atomic.Int64

	// phase holds the phase string of the most recent touch. It is stored
	// apart from last so a touch that repeats the current phase can skip the
	// phaseStart write below.
	phase atomic.Value // string

	// phaseStart is the instant the CURRENT phase was first entered, in Unix
	// nanoseconds. It is the reason there are three fields where two would
	// naively do: "quiet for 4m" and "in this phase since" are different
	// questions, and the second is what tells a child that just entered a long
	// tool call apart from one that has been in it for an hour. Folding the
	// pair into one atomic.Value would box a record and allocate on every
	// touch, which on the per-token path is not worth it.
	phaseStart atomic.Int64
}

// Snapshot is one read of a Tracker at an instant. Its zero value means "no
// information", never "quiet since the epoch", so a policy can tell an
// unmonitored agent apart from a stalled one.
type Snapshot struct {
	// Quiet is how long the agent had been silent as of the instant given to
	// Snapshot. Never negative, and never a large value on a tracker that was
	// never touched.
	Quiet time.Duration

	// Phase is the phase of the most recent touch, "" when never touched.
	Phase string

	// PhaseSince is when the current phase began. It moves on a phase CHANGE
	// only, not on every touch — otherwise an agent that is steadily streaming
	// would look as though it had just entered its phase, forever, and a phase
	// that has been stuck for ten minutes would look fresh. Zero when never
	// touched.
	PhaseSince time.Time
}

// New returns a Tracker already touched at start with the given phase, so an
// agent has a sign of life from the moment it exists: a child that hangs before
// its first token is then measurable against its own start, rather than
// indistinguishable from a tracker nobody wired up.
//
// A zero start is replaced by the current time. Callers inject a clock so tests
// are deterministic; one that forgets must not manufacture an instant stall out
// of a zero value.
func New(start time.Time, phase string) *Tracker {
	t := &Tracker{}
	if start.IsZero() {
		start = time.Now()
	}
	t.set(start, phase)
	return t
}

// Touch records a sign of life in the given phase at the current time.
//
// A touch that keeps the current phase resets only the silence and leaves
// PhaseSince where it was; a touch with a different phase starts a new phase
// clock. Both reset Quiet, which is the point — the watchdog watches for the
// absence of touches, not for the absence of phase changes. Safe on a nil
// receiver.
func (t *Tracker) Touch(phase string) {
	if t == nil {
		return
	}
	t.set(time.Now(), phase)
}

// Silence reports how long the tracker has been quiet as of now. It returns 0
// for a nil receiver and for a tracker that was never touched: "no data" must
// never read as "silent forever", or the absence of wiring becomes an alarm. A
// now earlier than the last touch (a coarse clock, or a monotonic reading
// compared against a wall one) clamps to 0 rather than handing back a negative
// duration a policy would have to special-case.
func (t *Tracker) Silence(now time.Time) time.Duration {
	if t == nil {
		return 0
	}
	return quiet(now, t.last.Load())
}

// Snapshot reads the whole picture at now, for a policy that needs the phase as
// well as the duration. A nil receiver and a never-touched tracker both return
// the zero Snapshot.
func (t *Tracker) Snapshot(now time.Time) Snapshot {
	if t == nil {
		return Snapshot{}
	}
	last := t.last.Load()
	if last == 0 {
		return Snapshot{}
	}
	// Phase is read before phaseStart, pairing with the store order in set: a
	// reader that observes a new phase is then guaranteed to observe the start
	// written for it, and can never stamp a new phase with the old phase's
	// clock.
	phase := t.phaseString()
	return Snapshot{
		Quiet:      quiet(now, last),
		Phase:      phase,
		PhaseSince: at(t.phaseStart.Load()),
	}
}

// set is the single write path, split out of Touch so New can stamp an injected
// instant through exactly the same ordering rules.
func (t *Tracker) set(now time.Time, phase string) {
	nanos := now.UnixNano()
	if phase != t.phaseString() {
		// phaseStart strictly before phase, so that the read order in Snapshot
		// (phase, then phaseStart) cannot expose a new phase carrying the
		// previous phase's start.
		t.phaseStart.Store(nanos)
		t.phase.Store(phase)
	}
	t.last.Store(nanos)
}

// phaseString reads the phase without panicking on the zero Tracker, whose
// atomic.Value has never been stored and therefore holds a nil interface.
func (t *Tracker) phaseString() string {
	s, _ := t.phase.Load().(string)
	return s
}

// quiet turns a stored last-touch instant into a clamped duration, with 0 for
// both "never touched" and a clock that ran backwards.
func quiet(now time.Time, last int64) time.Duration {
	if last == 0 {
		return 0
	}
	d := now.Sub(time.Unix(0, last))
	if d < 0 {
		return 0
	}
	return d
}

// at converts stored Unix nanoseconds back to a time, mapping the "unset"
// sentinel 0 to the zero Time instead of to 1970-01-01.
func at(nanos int64) time.Time {
	if nanos == 0 {
		return time.Time{}
	}
	return time.Unix(0, nanos)
}

// ctxKey keys a Tracker into a context. It is unexported for the same reason
// common.contextKey is: a private type makes a collision with another package's
// key impossible at compile time, which is the only protection a context value
// has.
type ctxKey string

// trackerKey is the one and only key this package reads or writes.
const trackerKey ctxKey = "liveness_tracker"

// WithTracker returns ctx with t attached, so code several layers down — the
// executor's tool loop, an approval middleware — can tick an orchestrator's
// tracker without any of the layers in between taking a new parameter.
//
// A nil t returns ctx unchanged rather than attaching a nil: an unwired layer
// must not be able to erase the tracker an ancestor attached, which would turn
// one missing wire into a silently unmonitored subtree. A nil ctx is likewise
// returned unchanged — context.WithValue would build a value context with a nil
// parent, and the first lookup of any other key through it panics.
func WithTracker(ctx context.Context, t *Tracker) context.Context {
	if ctx == nil || t == nil {
		return ctx
	}
	return context.WithValue(ctx, trackerKey, t)
}

// FromContext returns the Tracker attached to ctx, or nil when there is none —
// the root agent, a direct tool call, or a context built before this package
// existed. A nil ctx returns nil rather than panicking.
func FromContext(ctx context.Context) *Tracker {
	if ctx == nil {
		return nil
	}
	t, _ := ctx.Value(trackerKey).(*Tracker)
	return t
}

// Touch ticks the tracker attached to ctx and does nothing at all when there is
// no tracker. Its call sites sit on paths shared with the root agent and with
// every existing test, so "no tracker attached" is the normal case and must not
// need a guard, an error path or a panic; that is what lets the tick sites be
// added without changing the callers above them.
//
// It must never panic for any input: a nil ctx, a ctx with no tracker, and a
// nil *Tracker attached by hand all end up on the nil-receiver path in
// (*Tracker).Touch.
func Touch(ctx context.Context, phase string) {
	if ctx == nil {
		return
	}
	FromContext(ctx).Touch(phase)
}
