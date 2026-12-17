package main

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"late/internal/liveness"
	"late/internal/stall"
)

// fakeWatchdogChild is a childHandle with no orchestrator, no provider and no
// session behind it, so the destructive branches of a guarded run - the cancel
// and the panic containment - can be exercised at all. Every field is set by
// the test before the run starts and read afterwards; the two counters are
// atomic because Execute runs on the goroutine stall.Run owns, not on the
// test's.
type fakeWatchdogChild struct {
	id  string
	out string
	err error

	// panicked makes Execute panic instead of returning, to prove the guarded
	// run contains a child panic rather than losing the process to it.
	panicked bool

	// block makes Execute wait for Cancel, which is what a silent child looks
	// like from the watchdog's side. When it is finally released - by Cancel,
	// as a wedged-but-cancellable child would be - Execute returns out, the
	// partial turn it had produced.
	block bool

	// quiet and phase are what Liveness reports, i.e. the evidence the policy
	// decides on. Fixed values are enough: the policy compares Quiet to its
	// thresholds and never cares how the child measured it.
	quiet time.Duration
	phase string

	// cancelled is closed by the first Cancel. It is the observation channel
	// for "did the watchdog actually stop this child", and, for a blocking
	// fake, the thing that releases Execute.
	cancelled chan struct{}

	// cancels counts every Cancel call, so a test can insist on exactly one.
	// livenessCalls counts Liveness reads, so a test can insist on none.
	cancels       atomic.Int32
	livenessCalls atomic.Int32
}

func (f *fakeWatchdogChild) ID() string { return f.id }

func (f *fakeWatchdogChild) Liveness() liveness.Snapshot {
	f.livenessCalls.Add(1)
	return liveness.Snapshot{Quiet: f.quiet, Phase: f.phase}
}

func (f *fakeWatchdogChild) Cancel() {
	if f.cancels.Add(1) == 1 {
		close(f.cancelled)
	}
}

func (f *fakeWatchdogChild) Execute(string) (string, error) {
	if f.panicked {
		panic("fake child blew up")
	}
	if f.block {
		<-f.cancelled
	}
	return f.out, f.err
}

// fastWatchdogIntervals shortens the guarded run's tick and grace so the stop
// path resolves in milliseconds instead of the production 5s/30s. The test sets
// thresholds in the same order of magnitude, so the only thing it is waiting on
// is the tick.
func fastWatchdogIntervals(t *testing.T, tick, grace time.Duration) {
	t.Helper()
	oldTick, oldGrace := watchdogTick, watchdogGrace
	watchdogTick, watchdogGrace = tick, grace
	t.Cleanup(func() { watchdogTick, watchdogGrace = oldTick, oldGrace })
}

// guardedRun calls runChildGuarded on a goroutine and fails rather than hanging
// the suite: every path through the watchdog is supposed to return on its own,
// and a test that blocks forever reports nothing about why.
func guardedRun(t *testing.T, child childHandle, p stall.Policy,
	onNotice func(liveness.Snapshot)) stall.Result {

	t.Helper()
	done := make(chan stall.Result, 1)
	go func() { done <- runChildGuarded(context.Background(), child, p, onNotice) }()
	select {
	case res := <-done:
		return res
	case <-time.After(2 * time.Second):
		t.Fatal("runChildGuarded did not return within 2s")
		return stall.Result{}
	}
}

func TestStripStoppedByUser(t *testing.T) {
	const marker = "\n\n(Stopped by user)"

	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "absent",
			in:   "the build passed, all tests green",
			want: "the build passed, all tests green",
		},
		{
			name: "empty",
			in:   "",
			want: "",
		},
		{
			name: "exact suffix",
			in:   "reading the config now" + marker,
			want: "reading the config now",
		},
		{
			name: "suffix with trailing whitespace",
			in:   "reading the config now" + marker + "  \n\t ",
			want: "reading the config now",
		},
		{
			name: "trailing blank line after child content, no marker",
			in:   "reading the config now\n\n",
			want: "reading the config now\n\n",
		},
		{
			// A child quoting or transcribing the marker must keep it: the
			// marker is a terminator, not a substring to scrub.
			name: "marker mid-output is content",
			in:   "the diff adds:\n" + marker + "\nand the parent then reads it",
			want: "the diff adds:\n" + marker + "\nand the parent then reads it",
		},
		{
			name: "marker mid-output followed by clean text",
			in:   "first part" + marker + " second part",
			want: "first part" + marker + " second part",
		},
		{
			name: "marker alone",
			in:   marker,
			want: "",
		},
		{
			name: "near miss is content",
			in:   "stopped by user",
			want: "stopped by user",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripStoppedByUser(tc.in); got != tc.want {
				t.Errorf("stripStoppedByUser(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestRunChildGuardedStopsSilentChild covers the reason the watchdog exists: a
// child that stopped producing signs of life is cancelled, and the parent's turn
// continues with the partial output instead of with nothing.
func TestRunChildGuardedStopsSilentChild(t *testing.T) {
	fastWatchdogIntervals(t, 2*time.Millisecond, 250*time.Millisecond)

	child := &fakeWatchdogChild{
		id:        "sub-silent",
		out:       "half an answer, then silence",
		block:     true,
		quiet:     500 * time.Millisecond, // past both thresholds below
		phase:     "streaming",
		cancelled: make(chan struct{}),
	}

	var notices atomic.Int32
	p := stall.Policy{
		Notice:    10 * time.Millisecond,
		ModelStop: 30 * time.Millisecond,
	}

	res := guardedRun(t, child, p, func(liveness.Snapshot) { notices.Add(1) })

	if !res.Stopped {
		t.Errorf("Stopped = false, want true: Result %+v", res)
	}
	if !res.Stalled {
		t.Errorf("Stalled = false, want true: the watchdog, not a user, ended this child: %+v", res)
	}
	if res.Abandoned {
		t.Errorf("Abandoned = true, want false: the fake unwinds on Cancel, Result %+v", res)
	}
	if res.Err != nil {
		t.Errorf("Err = %v, want nil: a recovered stall is reported by the flags", res.Err)
	}
	// The partial turn is the whole point: without it the parent has to start
	// the child's work over.
	if res.Output != child.out {
		t.Errorf("Output = %q, want the partial output %q", res.Output, child.out)
	}
	// What the watchdog intervened ON has to survive into the result, because
	// that is what the parent's tool message names.
	if res.Phase != "streaming" {
		t.Errorf("Phase = %q, want %q", res.Phase, "streaming")
	}
	if res.Quiet != 500*time.Millisecond {
		t.Errorf("Quiet = %v, want %v", res.Quiet, 500*time.Millisecond)
	}
	if n := child.cancels.Load(); n != 1 {
		t.Errorf("Cancel called %d times, want exactly 1", n)
	}
	// The snapshot was already past the stop ceiling, so the stop supersedes the
	// notice: one episode must not report twice.
	if n := notices.Load(); n != 0 {
		t.Errorf("onNotice fired %d times, want 0 (a stop supersedes the notice)", n)
	}
}

// TestRunChildGuardedContainsPanic pins the property that moving a child onto
// its own goroutine does not remove the panic containment the parent's tool
// layer gives a tool today: the panic must surface as a flag and an error, not
// as a dead process.
func TestRunChildGuardedContainsPanic(t *testing.T) {
	fastWatchdogIntervals(t, 2*time.Millisecond, 50*time.Millisecond)

	child := &fakeWatchdogChild{
		id:        "sub-panics",
		panicked:  true,
		cancelled: make(chan struct{}),
	}

	res := guardedRun(t, child, stall.Policy{
		Notice:    10 * time.Millisecond,
		ModelStop: 30 * time.Millisecond,
	}, nil)

	if !res.Panicked {
		t.Fatalf("Panicked = false, want true: Result %+v", res)
	}
	if res.Err == nil {
		t.Fatal("Err = nil, want the panic formatted as an error")
	}
	if !strings.Contains(res.Err.Error(), "panic") {
		t.Errorf("Err = %v, want it to mention panic", res.Err)
	}
	if res.Stopped || res.Stalled {
		t.Errorf("Stopped = %t, Stalled = %t, want both false: a panic is not a stall",
			res.Stopped, res.Stalled)
	}
}

// TestRunChildGuardedDisabledIsPassThrough pins the promise that an operator who
// turns all three ceilings off gets the old behaviour and nothing more: the
// child's output comes back, nothing is cancelled, and the child is not even
// watched.
func TestRunChildGuardedDisabledIsPassThrough(t *testing.T) {
	fastWatchdogIntervals(t, 2*time.Millisecond, 50*time.Millisecond)

	child := &fakeWatchdogChild{
		id:        "sub-fine",
		out:       "the whole answer",
		quiet:     time.Hour, // would stop instantly if anything were armed
		phase:     "streaming",
		cancelled: make(chan struct{}),
	}

	res := guardedRun(t, child, stall.Policy{}, nil)

	if res.Output != "the whole answer" {
		t.Errorf("Output = %q, want %q", res.Output, "the whole answer")
	}
	if res.Err != nil {
		t.Errorf("Err = %v, want nil", res.Err)
	}
	if res.Stalled || res.Stopped || res.Panicked || res.Abandoned {
		t.Errorf("flags = stalled:%t stopped:%t panicked:%t abandoned:%t, want all false",
			res.Stalled, res.Stopped, res.Panicked, res.Abandoned)
	}
	if n := child.cancels.Load(); n != 0 {
		t.Errorf("Cancel called %d times, want 0: a disabled watchdog must not touch the child", n)
	}
	if n := child.livenessCalls.Load(); n != 0 {
		t.Errorf("Liveness called %d times, want 0: a disabled watchdog must not poll", n)
	}
}
