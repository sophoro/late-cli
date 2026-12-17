package liveness

// liveness_test.go — the invariants a stall policy will be built on top of, and
// nothing else: what a touch does to the two clocks, what "no data" looks like,
// and that a touch can be called from anywhere without a guard.
//
// The tests deliberately avoid sleeping to advance time. Touch reads the wall
// clock internally, so every assertion is made either against a Tracker seeded
// with an injected instant (New) or by comparing Silence/Snapshot at a
// constructed `now`, which keeps the tolerance windows about elapsed real time
// (microseconds) rather than about scheduling.

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

// TestNewSeedsTimestampAndPhase pins that a freshly built tracker is already
// alive: a child that hangs before its first token must be measured against its
// own start, and must not read as "no data".
func TestNewSeedsTimestampAndPhase(t *testing.T) {
	start := time.Now().Add(-90 * time.Second)
	tr := New(start, "thinking")

	snap := tr.Snapshot(start)
	if snap.Phase != "thinking" {
		t.Errorf("Phase after New = %q, want %q", snap.Phase, "thinking")
	}
	if !snap.PhaseSince.Equal(start) {
		t.Errorf("PhaseSince = %v, want the injected start %v", snap.PhaseSince, start)
	}
	if snap.Quiet != 0 {
		t.Errorf("Quiet at the seeded instant = %v, want 0", snap.Quiet)
	}
	if got := tr.Silence(start.Add(time.Minute)); got != time.Minute {
		t.Errorf("Silence one minute later = %v, want %v", got, time.Minute)
	}
}

// TestNewZeroStartIsNotAnInstantStall pins the New(start.IsZero()) fallback: a
// caller that forgets to inject a clock must get "just started", not a tracker
// stamped in 1970 that every threshold trips over immediately.
func TestNewZeroStartIsNotAnInstantStall(t *testing.T) {
	tr := New(time.Time{}, "idle")

	q := tr.Silence(time.Now())
	if q > time.Second {
		t.Errorf("Silence right after New(zero time) = %v, want ~0", q)
	}
	if since := tr.Snapshot(time.Now()).PhaseSince; since.IsZero() || since.Before(time.Now().Add(-time.Minute)) {
		t.Errorf("PhaseSince = %v, want roughly now (not zero, not 1970)", since)
	}
}

// TestTouchResetsSilenceAndSetsPhase pins the core reading a watchdog acts on:
// a touch makes the agent look alive immediately, and the phase travels with it.
func TestTouchResetsSilenceAndSetsPhase(t *testing.T) {
	tr := New(time.Now().Add(-10*time.Minute), "thinking")
	if got := tr.Silence(time.Now()); got < 10*time.Minute {
		t.Fatalf("precondition: Silence before touch = %v, want >= 10m", got)
	}

	tr.Touch("streaming")

	mark := time.Now()
	if got := tr.Silence(mark); got > time.Second {
		t.Errorf("Silence immediately after Touch = %v, want ~0", got)
	}
	if snap := tr.Snapshot(mark); snap.Phase != "streaming" {
		t.Errorf("Phase after Touch = %q, want %q", snap.Phase, "streaming")
	}
	// Silence grows from the touch, so a policy reading it later sees the
	// real gap rather than the age of the tracker.
	if got := tr.Silence(mark.Add(3 * time.Second)); got < 3*time.Second || got > 3*time.Second+250*time.Millisecond {
		t.Errorf("Silence 3s after Touch = %v, want ~3s", got)
	}
}

// TestPhaseSinceTracksPhaseChangesNotTouches is the distinction the policy needs
// between "quiet" and "in this phase": repeating the current phase resets the
// silence clock only, while a different phase resets both.
func TestPhaseSinceTracksPhaseChangesNotTouches(t *testing.T) {
	start := time.Now().Add(-time.Hour)
	tr := New(start, "thinking")

	for i := 0; i < 3; i++ {
		tr.Touch("thinking")
		snap := tr.Snapshot(time.Now())
		if !snap.PhaseSince.Equal(start) {
			t.Errorf("touch %d with the same phase moved PhaseSince to %v, want it pinned at %v", i, snap.PhaseSince, start)
		}
		if snap.Quiet > time.Second {
			t.Errorf("touch %d with the same phase left Quiet = %v, want ~0", i, snap.Quiet)
		}
	}

	before := time.Now()
	tr.Touch("tool bash")
	after := time.Now()
	snap := tr.Snapshot(after)
	if snap.Phase != "tool bash" {
		t.Errorf("Phase = %q, want %q", snap.Phase, "tool bash")
	}
	if snap.PhaseSince.Equal(start) {
		t.Errorf("a phase change left PhaseSince at the old phase's start %v", snap.PhaseSince)
	}
	if snap.PhaseSince.Before(before) || snap.PhaseSince.After(after) {
		t.Errorf("PhaseSince = %v, want the instant of the phase change (within %v..%v)", snap.PhaseSince, before, after)
	}
}

// TestNeverTouchedTrackerIsZero pins the shape of "no data". A zero Tracker has
// no timestamp, so it must report zero silence and the zero Snapshot — never a
// Quiet measured from 1970, which a threshold would read as the worst stall in
// the process.
func TestNeverTouchedTrackerIsZero(t *testing.T) {
	var tr Tracker

	if got := tr.Silence(time.Now()); got != 0 {
		t.Errorf("Silence on a never-touched Tracker = %v, want 0", got)
	}
	snap := tr.Snapshot(time.Now())
	if snap != (Snapshot{}) {
		t.Errorf("Snapshot on a never-touched Tracker = %+v, want the zero Snapshot", snap)
	}
	if !snap.PhaseSince.IsZero() {
		t.Errorf("PhaseSince on a never-touched Tracker = %v, want the zero time (not 1970)", snap.PhaseSince)
	}
}

// TestNilReceiverIsSafe exists because the tick sites are added to code paths
// that have no tracker: every one of them would otherwise need its own guard,
// and the ones that omit it would panic in production rather than in review.
func TestNilReceiverIsSafe(t *testing.T) {
	var tr *Tracker

	tr.Touch("thinking") // must not panic
	if got := tr.Silence(time.Now()); got != 0 {
		t.Errorf("Silence on a nil *Tracker = %v, want 0", got)
	}
	if snap := tr.Snapshot(time.Now()); snap != (Snapshot{}) {
		t.Errorf("Snapshot on a nil *Tracker = %+v, want the zero Snapshot", snap)
	}
}

// TestSilenceClampsClockSkew pins that Quiet is never negative. Callers pass
// their own `now`, and a value taken before the touch (or a monotonic/wall mix)
// must not produce a duration that a >= threshold comparison silently fails on.
func TestSilenceClampsClockSkew(t *testing.T) {
	tr := New(time.Now(), "thinking")

	if got := tr.Silence(time.Now().Add(-time.Hour)); got != 0 {
		t.Errorf("Silence with a now before the last touch = %v, want clamped 0", got)
	}
	if snap := tr.Snapshot(time.Now().Add(-time.Hour)); snap.Quiet != 0 {
		t.Errorf("Snapshot.Quiet with a now before the last touch = %v, want clamped 0", snap.Quiet)
	}
}

// TestContextPlumbing covers the round trip plus the no-tracker case that the
// root agent, direct tool calls and every pre-existing test live in.
func TestContextPlumbing(t *testing.T) {
	tr := New(time.Now().Add(-time.Hour), "thinking")
	ctx := WithTracker(context.Background(), tr)

	if got := FromContext(ctx); got != tr {
		t.Errorf("FromContext returned %p, want the attached tracker %p", got, tr)
	}

	Touch(ctx, "streaming")
	if snap := tr.Snapshot(time.Now()); snap.Phase != "streaming" || snap.Quiet > time.Second {
		t.Errorf("package-level Touch did not land: %+v", snap)
	}

	// No tracker attached: the no-op that keeps unwired callers compiling and
	// quiet, rather than an error they would have to handle.
	Touch(context.Background(), "thinking")
	if got := FromContext(context.Background()); got != nil {
		t.Errorf("FromContext(context.Background()) = %p, want nil", got)
	}

	// A nil tracker must not shadow the one already attached, and a nil ctx
	// must not be wrapped into a context that panics on the next lookup.
	if got := FromContext(WithTracker(ctx, nil)); got != tr {
		t.Errorf("WithTracker(ctx, nil) dropped the attached tracker: got %p, want %p", got, tr)
	}
	if WithTracker(context.Background(), nil) == nil {
		t.Error("WithTracker(context.Background(), nil) returned nil, want the ctx unchanged")
	}
}

// TestNilContextIsSafe is the "never panic for any input" rule for the context
// half of the API, written out separately because a nil context.Context is an
// interface holding nothing and every method call on it panics.
func TestNilContextIsSafe(t *testing.T) {
	Touch(nil, "thinking")
	if got := FromContext(nil); got != nil {
		t.Errorf("FromContext(nil) = %p, want nil", got)
	}
	if got := WithTracker(nil, New(time.Now(), "thinking")); got != nil {
		t.Errorf("WithTracker(nil, tr) = %v, want the nil ctx returned unchanged", got)
	}
}

// TestTouchIsRaceCleanFromGoroutines is the -race case: eight goroutines tick
// through the context path with different phases while readers take snapshots,
// which is exactly the shape of a parent ticking a child's tracker from a tool
// loop while the watchdog polls it.
//
// The readers assert the invariants that have to survive concurrency — Quiet
// never negative, PhaseSince never before the test's own epoch (so no torn or
// stale 1970 stamp) and PhaseSince zero only alongside an empty phase — rather
// than any particular winner, since with concurrent touches the final phase is
// whichever goroutine stored last.
func TestTouchIsRaceCleanFromGoroutines(t *testing.T) {
	tr := New(time.Now(), "thinking")
	ctx := WithTracker(context.Background(), tr)
	epoch := tr.Snapshot(time.Now()).PhaseSince

	const (
		writers = 8
		reads   = 300
	)
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			phase := fmt.Sprintf("tool build-%d", i)
			for n := 0; n < reads; n++ {
				Touch(ctx, phase)
			}
		}(i)
	}
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < reads; n++ {
				snap := tr.Snapshot(time.Now())
				if snap.Quiet < 0 {
					t.Errorf("Quiet went negative under concurrency: %v", snap.Quiet)
					return
				}
				if snap.PhaseSince.Before(epoch) {
					t.Errorf("PhaseSince %v predates the seeded start %v", snap.PhaseSince, epoch)
					return
				}
				if snap.Phase == "" && !snap.PhaseSince.IsZero() {
					t.Errorf("empty Phase paired with PhaseSince %v", snap.PhaseSince)
					return
				}
			}
		}()
	}
	wg.Wait()

	want := map[string]bool{}
	for i := 0; i < writers; i++ {
		want[fmt.Sprintf("tool build-%d", i)] = true
	}
	if got := tr.Snapshot(time.Now()).Phase; !want[got] {
		t.Errorf("Phase after concurrent touches = %q, want one of the touched phases", got)
	}
}
