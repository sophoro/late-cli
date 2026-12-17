package main

// This file is the cmd/late half of the subagent stall watchdog: the small
// adapter the spawn path calls instead of child.Execute("") directly.
//
// The reason it exists at all is a reporting problem, not a concurrency one.
// internal/stall already owns the goroutine, the ticker and the cancel, and
// internal/liveness already says how long a child has been quiet. What was
// missing was the place where those two meet the parent's tool result, and that
// place matters because the executor's wording is wrong in exactly one of the
// cases we introduce here: the executor marks a stopped turn with
// "(Stopped by user)" (internal/executor/executor.go), which is true when a
// person pressed Esc and is a falsehood when the watchdog stopped a silent
// child on its own. Handed straight to the parent model, that falsehood becomes
// a fact in the conversation - the parent then believes a human intervened, and
// will not re-spawn the work, because overriding a user is not a decision it
// should make. So the suffix is stripped here, on the automatic path only, and
// the caller writes the true reason instead.

import (
	"context"
	"strings"
	"time"

	"late/internal/liveness"
	"late/internal/orchestrator"
	"late/internal/stall"
)

// childHandle is the slice of a spawned subagent that a guarded run needs.
//
// It is deliberately a local interface with the same four methods as
// stall.Child rather than an alias for it. Aliasing would mean every test of
// this file's behaviour has to name stall.Child, and the point of keeping the
// two declarations apart is that a fake can satisfy this one with no
// orchestrator, no provider, no session and no network - which is the only way
// the destructive path (cancel a child, keep its partial output, contain its
// panic) ever gets exercised. The set is identical on purpose: if the two ever
// drift, the single call into stall.Run stops compiling, and that is a cheaper
// failure than a test fake that no longer describes a real child.
type childHandle interface {
	// ID names the child, for the trace the watchdog writes when it has to
	// stop waiting for a child that would not unwind.
	ID() string

	// Execute runs the child's turn. A guarded run always calls it with "",
	// because the text the child was spawned with is already inside it.
	Execute(text string) (string, error)

	// Cancel asks the child to stop: it aborts the provider request, kills any
	// shell the child is sitting in, and propagates to the child's own
	// grandchildren. It does not touch the parent's context.
	Cancel()

	// Liveness reads the child's last sign of life, once per tick.
	Liveness() liveness.Snapshot
}

// Compile-time proof that a real spawned child satisfies childHandle. Without
// this line the interface could silently describe nothing that exists, and the
// only signal would be a test that passes against a fake.
var _ childHandle = (*orchestrator.BaseOrchestrator)(nil)

// The two intervals a guarded run waits on, held in variables rather than
// passed through so they can be named exactly once and shortened by a test.
//
// They are the stall package's values, not new ones: the watchdog's tick and
// grace are tuning of the watchdog, and repeating the numbers here is how two
// copies drift apart when one is revised. Assigning them at package level is
// the seam that lets the stop path be tested in milliseconds; production reads
// them unchanged.
var (
	watchdogTick  time.Duration = stall.DefaultTick
	watchdogGrace time.Duration = stall.DefaultGrace
)

// runChildGuarded runs child's turn under the stall watchdog and reports what
// happened, so the caller never waits on a silent child indefinitely.
//
// It is one call and nothing more, because there is exactly one right way to
// drive the watchdog and this is the only place in cmd/late that does it. The
// value it adds is being the single spot where tick, grace and the absence of
// an onStopped callback are fixed: onStopped is nil because the automatic stop
// is reported to the parent in the tool result, which is the one channel the
// parent model actually reads, and a second notification of the same event over
// the TUI event stream would be the same message twice.
//
// The caller is responsible for reading Result, not just its error: a stall the
// watchdog recovered from sets Stalled/Stopped and leaves Err nil, so a caller
// that only checks err would report a stopped child as a clean success.
func runChildGuarded(ctx context.Context, child childHandle, p stall.Policy,
	onNotice func(liveness.Snapshot)) stall.Result {

	return stall.Run(ctx, child, p, watchdogTick, watchdogGrace, onNotice, nil)
}

// stoppedByUserSuffix is the marker the executor appends to the partial output
// of a turn it stopped, verbatim, including the two newlines that separate it
// from the child's own last content (internal/executor/executor.go).
const stoppedByUserSuffix = "\n\n(Stopped by user)"

// stripStoppedByUser removes the executor's "(Stopped by user)" marker from a
// stopped child's output, and only when it is the marker.
//
// Why this is needed: the executor cannot tell a user stop from a watchdog stop
// - by its lights every stop is a stop - so a child the watchdog cancelled
// because it went silent comes back ending in "(Stopped by user)". The caller
// that strips it is the caller that knows the truth, and it replaces the marker
// with the real reason. Left in place, the parent model would be told a human
// intervened and would correctly decline to override a human, and the child's
// unfinished work would never be re-run.
//
// The rules are narrow because the string is not ours to invent and the cost of
// over-matching is silent data loss inside a subagent's answer:
//
//   - the marker is a suffix, so a match anywhere else is content the child
//     itself produced - a transcript of a run, a quote of this very string, a
//     diff of the executor - and it must survive untouched;
//   - trailing whitespace is tolerated before matching, because a stop can
//     land after a flush that added a newline, and a marker followed by blank
//     space is still the marker;
//   - the remainder is right-trimmed so the caller's replacement sentence is
//     joined to the child's last line rather than to a run of blank space.
func stripStoppedByUser(out string) string {
	trimmed := strings.TrimRight(out, " \t\n\r\v\f")
	if !strings.HasSuffix(trimmed, stoppedByUserSuffix) {
		// Not the marker, or not at the end: this is the child's own text, and
		// the input is returned unchanged, whitespace and all.
		return out
	}
	return strings.TrimRight(trimmed[:len(trimmed)-len(stoppedByUserSuffix)], " \t\n\r\v\f")
}
