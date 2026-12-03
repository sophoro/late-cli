package compaction

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

// The session tally (ShadowLog.SessionTally) is the O(1) surface the status
// chip renders: counters folded in by every successful Append, never a re-read
// of the log. These tests pin the three properties that make that safe to
// display: it agrees with Stats() on the shared counters, it is SESSION-scoped
// (what this handle appended, not what the file holds), and it only ever moves
// with a write that actually reached the file.

// appendAll appends every entry, failing the test on the first error.
func appendAll(t *testing.T, l *ShadowLog, entries []ShadowEntry) {
	t.Helper()
	for i, e := range entries {
		if err := l.Append(e); err != nil {
			t.Fatalf("Append(%d, segment %q) error = %v", i, e.SegmentID, err)
		}
	}
}

// TestShadowTally_MatchesStatsForOneHandle: a log written ONLY through one
// handle reports, from memory, exactly what Stats() reports after re-reading
// the file — same decision population, same elide guard, same distinct outcome
// items. The tally classifies with the very predicates Stats uses, so any
// drift between the two means one of them stopped reusing them.
func TestShadowTally_MatchesStatsForOneHandle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shadow.jsonl")
	l, err := NewShadowLogAt(path)
	if err != nil {
		t.Fatalf("NewShadowLogAt() error = %v", err)
	}

	// A fresh handle over a fresh file starts at zero.
	if got := l.SessionTally(); got != (ShadowTally{}) {
		t.Fatalf("SessionTally() on a fresh handle = %+v, want the zero struct", got)
	}

	// The whole entry vocabulary a session writes: decisions at every side of
	// their recorded floor, entries with no floor at all, the legacy (empty
	// Type) spelling, a kind=retrieve decision (a decision, but not an ELIDE
	// decision), plus outcomes, a run summary and a tripwire override.
	appendAll(t, l, []ShadowEntry{
		{SegmentID: "seg-below", Tokens: 10, Score: 0.10, Threshold: 0.35}, // elided: strictly below
		{SegmentID: "seg-just-below", Tokens: 20, Score: 0.34, Threshold: 0.35},
		{SegmentID: "seg-exact", Tokens: 30, Score: 0.35, Threshold: 0.35},                            // at the floor: kept
		{SegmentID: "seg-above", Tokens: 40, Score: 0.90, Threshold: 0.35},                            // kept
		{SegmentID: "seg-no-floor", Tokens: 50, Score: 0.00, Threshold: 0},                            // no floor: never elided
		{SegmentID: "seg-legacy", Tokens: 5, Score: 0.01},                                             // legacy line: decision, no floor
		{Type: EntryTypeDecision, SegmentID: "seg-explicit", Tokens: 6, Score: 0.20, Threshold: 0.50}, // elided
		{Type: EntryTypeDecision, SegmentID: "seg-retrieve", Tokens: 7, Score: 0.02, Threshold: 0.35,
			Kind: DecisionKindRetrieve, Action: "skipped"}, // not counted as an elide decision
	})

	// Outcomes: r:cafe1234 twice (ONE distinct expand), seg-below once
	// (expand), and two hits of which one id repeats.
	for _, oc := range []struct{ kind, id string }{
		{EntryTypeExpand, "r:cafe1234"},
		{EntryTypeExpand, "r:cafe1234"},
		{EntryTypeExpand, "seg-below"},
		{EntryTypeHit, "seg-below"},
		{EntryTypeHit, "seg-below"},
		{EntryTypeHit, "seg-above"},
	} {
		if err := l.AppendOutcome(oc.kind, oc.id, 3); err != nil {
			t.Fatalf("AppendOutcome(%s, %s) error = %v", oc.kind, oc.id, err)
		}
	}
	if err := l.AppendRun("task-hash", RunSummary{Scanned: 4, Scored: 4, Elided: 3}); err != nil {
		t.Fatalf("AppendRun() error = %v", err)
	}
	if err := l.Append(ShadowEntry{Type: EntryTypeTripwire, Action: TripwireAction, Tokens: 99}); err != nil {
		t.Fatalf("Append(tripwire) error = %v", err)
	}

	want := ShadowTally{
		Decisions:       7, // every entry above except the kind=retrieve one
		ElidedDecisions: 3, // seg-below, seg-just-below, seg-explicit
		Runs:            1,
		Tripwires:       1,
		Expands:         2, // r:cafe1234 (twice → one) + seg-below
		Hits:            2, // seg-below (twice → one) + seg-above
	}
	got := l.SessionTally()
	if got != want {
		t.Errorf("SessionTally() = %+v, want %+v", got, want)
	}

	st, err := l.Stats()
	if err != nil {
		t.Fatalf("Stats() error = %v", err)
	}
	// The four shared counters must be IDENTICAL, not merely plausible: the
	// chip shows the tally and -replay-shadow shows Stats, and a viewer
	// comparing them would read a disagreement as a broken counter.
	if got.Decisions != st.Decisions {
		t.Errorf("SessionTally().Decisions = %d, Stats().Decisions = %d — must agree", got.Decisions, st.Decisions)
	}
	if got.ElidedDecisions != st.ElidedDecisions {
		t.Errorf("SessionTally().ElidedDecisions = %d, Stats().ElidedDecisions = %d — must agree",
			got.ElidedDecisions, st.ElidedDecisions)
	}
	if got.Expands != st.Expands {
		t.Errorf("SessionTally().Expands = %d, Stats().Expands = %d — must agree", got.Expands, st.Expands)
	}
	if got.Hits != st.Hits {
		t.Errorf("SessionTally().Hits = %d, Stats().Hits = %d — must agree", got.Hits, st.Hits)
	}
	// Runs/Tripwires exist only on the tally (Stats has no such counters), so
	// they are pinned against the entries appended above.
	if lines := readLines(t, path); len(lines) != 16 {
		t.Errorf("log holds %d lines, want 16 (8 entries + 6 outcomes + run summary + tripwire)", len(lines))
	}
}

// TestShadowTally_IsSessionScopedNotFileLifetime pins the session contract
// DELIBERATELY: a handle opened over a PRE-POPULATED file reports a ZERO
// tally, and only its own appends move it. This is what makes the chip's
// "decisions scored" honest as a since-launch number (implementation_plan.md
// Step 1); the on-disk lifetime view stays Stats()'s job, and Stats() must
// still see everything.
func TestShadowTally_IsSessionScopedNotFileLifetime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shadow.jsonl")

	first, err := NewShadowLogAt(path)
	if err != nil {
		t.Fatalf("NewShadowLogAt() error = %v", err)
	}
	appendAll(t, first, []ShadowEntry{
		{SegmentID: "old-a", Tokens: 10, Score: 0.1, Threshold: 0.35},
		{SegmentID: "old-b", Tokens: 20, Score: 0.2, Threshold: 0.35},
		{SegmentID: "old-c", Tokens: 30, Score: 0.9, Threshold: 0.35},
	})
	if err := first.AppendOutcome(EntryTypeExpand, "r:old00001", 0); err != nil {
		t.Fatalf("AppendOutcome() error = %v", err)
	}
	if err := first.AppendRun("task", RunSummary{Scanned: 3}); err != nil {
		t.Fatalf("AppendRun() error = %v", err)
	}
	wantFirst := ShadowTally{Decisions: 3, ElidedDecisions: 2, Runs: 1, Expands: 1}
	if got := first.SessionTally(); got != wantFirst {
		t.Fatalf("first handle tally = %+v, want %+v", got, wantFirst)
	}

	// Re-open the SAME populated path: a fresh handle has appended nothing,
	// so it tallies nothing.
	second, err := NewShadowLogAt(path)
	if err != nil {
		t.Fatalf("NewShadowLogAt() (second handle) error = %v", err)
	}
	if got := second.SessionTally(); got != (ShadowTally{}) {
		t.Errorf("tally over a pre-populated file = %+v, want the zero struct "+
			"(session-scoped: nothing appended through THIS handle yet)", got)
	}
	// And the on-disk view really does see the pre-existing content, so the
	// zero above is the session contract, not a log the handle cannot read.
	st, err := second.Stats()
	if err != nil {
		t.Fatalf("Stats() error = %v", err)
	}
	if st.Decisions != 3 || st.ElidedDecisions != 2 || st.Expands != 1 {
		t.Fatalf("Stats() over the pre-populated file = %+v, want the 3 decisions / 2 elided / 1 expand on disk", st)
	}

	// New appends move ONLY the handle that made them: the second handle
	// counts just its own entry, and the first handle never hears about it.
	if err := second.Append(ShadowEntry{SegmentID: "new-a", Tokens: 40, Score: 0.05, Threshold: 0.35}); err != nil {
		t.Fatalf("second handle Append() error = %v", err)
	}
	if err := second.AppendOutcome(EntryTypeHit, "seg-new", 1); err != nil {
		t.Fatalf("second handle AppendOutcome() error = %v", err)
	}
	if got, want := second.SessionTally(), (ShadowTally{Decisions: 1, ElidedDecisions: 1, Hits: 1}); got != want {
		t.Errorf("second handle tally = %+v, want %+v", got, want)
	}
	if got := first.SessionTally(); got != wantFirst {
		t.Errorf("first handle tally = %+v after the second handle appended, want it unchanged at %+v", got, wantFirst)
	}
	// The file, meanwhile, is the union of both sessions.
	st, err = second.Stats()
	if err != nil {
		t.Fatalf("Stats() error = %v", err)
	}
	if st.Decisions != 4 || st.ElidedDecisions != 3 || st.Hits != 1 {
		t.Errorf("Stats() = %+v, want the union of both handles (4 decisions, 3 elided, 1 hit)", st)
	}
}

// TestShadowTally_NilReceiverIsZero: the tick in cmd/late/main.go reads the
// tally unconditionally, so a nil log must answer with the zero struct rather
// than panicking (shadow logging disabled is the normal case, not an error).
func TestShadowTally_NilReceiverIsZero(t *testing.T) {
	var l *ShadowLog
	if got := l.SessionTally(); got != (ShadowTally{}) {
		t.Errorf("(*ShadowLog)(nil).SessionTally() = %+v, want the zero struct", got)
	}
	// Path() is nil-safe too, so the whole cheap read-side accessor family
	// answers a nil handle: it is reachable from the UI snapshot path
	// (Pipeline.Status), where a guard must not depend on the caller
	// remembering one. Pipeline.Status keeps its own `if p.shadow != nil` as
	// belt and braces.
	if got := l.Path(); got != "" {
		t.Errorf("(*ShadowLog)(nil).Path() = %q, want \"\"", got)
	}
}

// TestShadowTally_CountsOutcomeItemsDistinctly pins the outcome counters as
// DISTINCT item ids — one record expanded five times is one expand, two
// records are two — because the chip's ↩N and FalseNegativeRate's numerator
// both mean "how many things did the agent need back", not "how many times".
func TestShadowTally_CountsOutcomeItemsDistinctly(t *testing.T) {
	t.Run("same item expanded twice is one expand", func(t *testing.T) {
		l, err := NewShadowLogAt(filepath.Join(t.TempDir(), "shadow.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 5; i++ {
			if err := l.AppendOutcome(EntryTypeExpand, "r:same1234", i); err != nil {
				t.Fatalf("AppendOutcome() error = %v", err)
			}
		}
		if got, want := l.SessionTally().Expands, 1; got != want {
			t.Errorf("Expands = %d, want %d (distinct item ids)", got, want)
		}
	})

	t.Run("distinct items count separately", func(t *testing.T) {
		l, err := NewShadowLogAt(filepath.Join(t.TempDir(), "shadow.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		for _, oc := range []struct{ kind, id string }{
			{EntryTypeExpand, "r:aaaa1111"},
			{EntryTypeExpand, "r:bbbb2222"},
			{EntryTypeExpand, "seg-x"}, // a per-segment expand is a THIRD distinct id
			{EntryTypeHit, "r:aaaa1111"},
			{EntryTypeHit, "r:aaaa1111"},
		} {
			if err := l.AppendOutcome(oc.kind, oc.id, 0); err != nil {
				t.Fatalf("AppendOutcome(%s, %s) error = %v", oc.kind, oc.id, err)
			}
		}
		got := l.SessionTally()
		if got.Expands != 3 {
			t.Errorf("Expands = %d, want 3 distinct expand targets", got.Expands)
		}
		if got.Hits != 1 {
			t.Errorf("Hits = %d, want 1 distinct hit target", got.Hits)
		}
		// Expand and hit ledgers are independent: the same id in both counts
		// once in each, never cancelling or merging.
		st, err := l.Stats()
		if err != nil {
			t.Fatal(err)
		}
		if st.Expands != got.Expands || st.Hits != got.Hits {
			t.Errorf("Stats() = %+v, tally = %+v — outcome counters must agree", st, got)
		}
	})

	t.Run("outcome with empty item id counts nothing", func(t *testing.T) {
		// AppendOutcome rejects an empty id up front, but Append does not
		// validate: such a line can only come from a hand-written or older
		// log. Neither counter may move for it — and Stats guards it the same
		// way, which is why the two surfaces agree.
		l, err := NewShadowLogAt(filepath.Join(t.TempDir(), "shadow.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		if err := l.Append(ShadowEntry{Type: EntryTypeExpand}); err != nil {
			t.Fatalf("Append() error = %v", err)
		}
		if err := l.Append(ShadowEntry{Type: EntryTypeHit}); err != nil {
			t.Fatalf("Append() error = %v", err)
		}
		if got, want := l.SessionTally(), (ShadowTally{}); got != want {
			t.Errorf("SessionTally() = %+v, want %+v (id-less outcomes count nowhere)", got, want)
		}
		st, err := l.Stats()
		if err != nil {
			t.Fatal(err)
		}
		if st != (Stats{}) {
			t.Errorf("Stats() = %+v, want the zero Stats for the same lines", st)
		}
	})
}

// TestShadowTally_ElidedGuardMatchesStats pins the elide counter's guards to
// Stats' — an unknown floor (0, or any non-positive value) vouches for
// nothing however low the score, and the comparison is STRICTLY below, so a
// decision recorded exactly at its floor stays kept.
func TestShadowTally_ElidedGuardMatchesStats(t *testing.T) {
	cases := []struct {
		name       string
		score      float64
		threshold  float64
		wantElided bool
	}{
		{"below the floor", 0.10, 0.35, true},
		{"epsilon below the floor", 0.349999, 0.35, true},
		{"exactly at the floor", 0.35, 0.35, false},
		{"above the floor", 0.36, 0.35, false},
		{"score 0 with no floor in force", 0.0, 0, false},
		{"lowest score still unelided without a floor", 0.000001, 0, false},
		{"negative floor never counts", 0.5, -0.2, false},
		{"floor at the 1.0 ceiling", 0.99, 1.0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l, err := NewShadowLogAt(filepath.Join(t.TempDir(), "shadow.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			if err := l.Append(ShadowEntry{SegmentID: "seg-1", Tokens: 10, Score: tc.score, Threshold: tc.threshold}); err != nil {
				t.Fatalf("Append() error = %v", err)
			}
			got := l.SessionTally()
			if got.Decisions != 1 {
				t.Fatalf("SessionTally().Decisions = %d, want 1", got.Decisions)
			}
			wantElided := 0
			if tc.wantElided {
				wantElided = 1
			}
			if got.ElidedDecisions != wantElided {
				t.Errorf("ElidedDecisions = %d, want %d (score %v, threshold %v)",
					got.ElidedDecisions, wantElided, tc.score, tc.threshold)
			}
			st, err := l.Stats()
			if err != nil {
				t.Fatalf("Stats() error = %v", err)
			}
			if st.ElidedDecisions != got.ElidedDecisions {
				t.Errorf("Stats().ElidedDecisions = %d vs SessionTally().ElidedDecisions = %d — must agree",
					st.ElidedDecisions, got.ElidedDecisions)
			}
		})
	}
}

// TestShadowTally_FailedAppendDoesNotMoveCounters: the counters mean "lines
// this handle put on disk", so a failed append must leave them exactly where
// they were. Both failure modes are reachable through the public API: the
// write side (Append's OpenFile fails — the log path is a directory, or the
// directory holding the log is gone) and the encode side (a NaN score, which
// encoding/json refuses before Append opens anything). No entry is
// "unmarshal-impossible" in the other direction: every ShadowEntry field
// marshals, so a marshal refusal needs a non-finite float.
func TestShadowTally_FailedAppendDoesNotMoveCounters(t *testing.T) {
	t.Run("open failure counts nothing", func(t *testing.T) {
		// A log path that IS a directory: every open for append fails, so the
		// handle must stay exactly as empty as it started (the same shape as
		// TestPipeline_ShadowAppendFailureIsRecordedNotFatal's broken log).
		blocked := filepath.Join(t.TempDir(), "logdir")
		if err := os.MkdirAll(blocked, 0o700); err != nil {
			t.Fatal(err)
		}
		l, err := NewShadowLogAt(blocked)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 3; i++ {
			if err := l.Append(ShadowEntry{SegmentID: fmt.Sprintf("lost-%d", i), Score: 0.1, Threshold: 0.35}); err == nil {
				t.Fatalf("Append(%d) onto a directory error = nil, want a failure", i)
			}
		}
		if err := l.AppendOutcome(EntryTypeHit, "seg-1", 0); err == nil {
			t.Fatal("AppendOutcome onto a directory error = nil, want a failure")
		}
		if err := l.AppendRun("task", RunSummary{Scanned: 1}); err == nil {
			t.Fatal("AppendRun onto a directory error = nil, want a failure")
		}
		if got := l.SessionTally(); got != (ShadowTally{}) {
			t.Errorf("tally after only-failed appends = %+v, want the zero struct", got)
		}
	})

	t.Run("a failure after successes moves nothing", func(t *testing.T) {
		dir := t.TempDir()
		sub := filepath.Join(dir, "logs")
		if err := os.MkdirAll(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		l, err := NewShadowLogAt(filepath.Join(sub, "shadow.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		appendAll(t, l, []ShadowEntry{
			{SegmentID: "seg-1", Tokens: 10, Score: 0.1, Threshold: 0.35},
		})
		if err := l.AppendOutcome(EntryTypeExpand, "r:aaaa1111", 0); err != nil {
			t.Fatalf("AppendOutcome() error = %v", err)
		}
		before := l.SessionTally()
		if want := (ShadowTally{Decisions: 1, ElidedDecisions: 1, Expands: 1}); before != want {
			t.Fatalf("tally before the failure = %+v, want %+v", before, want)
		}
		st, err := l.Stats()
		if err != nil {
			t.Fatalf("Stats() error = %v", err)
		}
		if st.Decisions != before.Decisions || st.ElidedDecisions != before.ElidedDecisions || st.Expands != before.Expands {
			t.Fatalf("Stats() = %+v, tally = %+v — must agree while the log is healthy", st, before)
		}

		// Pull the directory out from under the log: every later open fails.
		// (The log file goes with the directory, which is why the assertions
		// here are about the COUNTERS only — the on-disk view is gone by
		// construction, not left behind short by one line.)
		if err := os.RemoveAll(sub); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 3; i++ {
			if err := l.Append(ShadowEntry{SegmentID: fmt.Sprintf("lost-%d", i), Score: 0.1, Threshold: 0.35}); err == nil {
				t.Fatalf("Append(%d) into a removed directory error = nil, want a failure", i)
			}
		}
		if got := l.SessionTally(); got != before {
			t.Errorf("tally after failed appends = %+v, want it unchanged at %+v", got, before)
		}

		// The handle is not wedged: restore the directory and the counters
		// move again (session-scoped, so it continues from `before`).
		if err := os.MkdirAll(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := l.Append(ShadowEntry{SegmentID: "seg-2", Score: 0.1, Threshold: 0.35}); err != nil {
			t.Fatalf("Append() after restoring the directory error = %v", err)
		}
		if got, want := l.SessionTally(), (ShadowTally{Decisions: 2, ElidedDecisions: 2, Expands: 1}); got != want {
			t.Errorf("tally after the recovery append = %+v, want %+v", got, want)
		}
	})

	t.Run("encode failure leaves the tally alone", func(t *testing.T) {
		l, err := NewShadowLogAt(filepath.Join(t.TempDir(), "shadow.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		// encoding/json refuses NaN, and Append serializes before it opens the
		// file — so this is the other half of "counters only move with a line
		// that exists": nothing is opened, written, or counted.
		if err := l.Append(ShadowEntry{SegmentID: "seg-nan", Score: math.NaN(), Threshold: 0.35}); err == nil {
			t.Fatal("Append(NaN score) error = nil, want the marshal failure")
		}
		if got := l.SessionTally(); got != (ShadowTally{}) {
			t.Errorf("tally after an encode failure = %+v, want the zero struct", got)
		}
		if _, err := os.Stat(l.Path()); !os.IsNotExist(err) {
			t.Errorf("log file exists after the encode failure (stat err = %v), want nothing created", err)
		}
		// A clean entry after it still counts — the failed call left no state
		// behind to corrupt the next one.
		if err := l.Append(ShadowEntry{SegmentID: "seg-ok", Score: 0.1, Threshold: 0.35}); err != nil {
			t.Fatalf("Append() error = %v", err)
		}
		if got, want := l.SessionTally(), (ShadowTally{Decisions: 1, ElidedDecisions: 1}); got != want {
			t.Errorf("tally = %+v, want %+v (exactly the one entry that encoded)", got, want)
		}
	})
}

// TestShadowTally_ConcurrentAppendsAndReaders is the -race smoke test for the
// claim that SessionTally can be called from a render path while scoring
// appends: N goroutines append, M readers poll the tally, and the final
// number is exact — no lost update (the counters ride the mutex Append
// already holds) and no reader ever sees a count go backwards.
func TestShadowTally_ConcurrentAppendsAndReaders(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shadow.jsonl")
	l, err := NewShadowLogAt(path)
	if err != nil {
		t.Fatal(err)
	}

	const (
		writers   = 16
		perWriter = 25
		readers   = 4
	)

	var writersWG sync.WaitGroup
	done := make(chan struct{})
	// The writers tally their own below-floor choices, so the expectation
	// below mirrors what was appended instead of re-deriving it from the loop
	// shape.
	var wantElided atomic.Int64

	for w := 0; w < writers; w++ {
		writersWG.Add(1)
		go func(w int) {
			defer writersWG.Done()
			for i := 0; i < perWriter; i++ {
				score := 0.9 // kept
				if i%2 == 0 {
					score = 0.1 // elided at its own recorded floor
					wantElided.Add(1)
				}
				e := ShadowEntry{
					SegmentID: fmt.Sprintf("seg-%d-%d", w, i),
					Tokens:    1,
					Score:     score,
					Threshold: 0.35,
				}
				if err := l.Append(e); err != nil {
					t.Errorf("Append() error = %v", err)
					return
				}
			}
		}(w)
	}

	// Readers poll concurrently until the writers finish. Each reader checks
	// its OWN view is monotonic (a per-goroutine local, so the check itself
	// adds no synchronisation), plus the invariant that elided never exceeds
	// decisions.
	var polls atomic.Int64
	var readersWG sync.WaitGroup
	for r := 0; r < readers; r++ {
		readersWG.Add(1)
		go func() {
			defer readersWG.Done()
			prev := ShadowTally{}
			for {
				select {
				case <-done:
					return
				default:
				}
				got := l.SessionTally()
				polls.Add(1)
				if got.Decisions < prev.Decisions || got.ElidedDecisions < prev.ElidedDecisions {
					t.Errorf("SessionTally() went backwards: %+v after %+v", got, prev)
					return
				}
				if got.ElidedDecisions > got.Decisions {
					t.Errorf("SessionTally() = %+v, want ElidedDecisions ≤ Decisions", got)
					return
				}
				prev = got
			}
		}()
	}

	writersWG.Wait()
	close(done)
	readersWG.Wait()

	if polls.Load() == 0 {
		t.Fatal("no reader polled the tally — the test asserted nothing concurrently")
	}

	wantDecisions := writers * perWriter
	// wantElided is safe to read here: the writers filled it before
	// writersWG.Wait() returned.
	got := l.SessionTally()
	if got.Decisions != wantDecisions {
		t.Errorf("SessionTally().Decisions = %d, want exactly %d", got.Decisions, wantDecisions)
	}
	if got, want := got.ElidedDecisions, int(wantElided.Load()); got != want {
		t.Errorf("SessionTally().ElidedDecisions = %d, want exactly %d", got, want)
	}

	// And the file agrees with the in-memory counters line for line.
	if lines := readLines(t, path); len(lines) != wantDecisions {
		t.Errorf("log holds %d lines, want %d", len(lines), wantDecisions)
	}
	st, err := l.Stats()
	if err != nil {
		t.Fatalf("Stats() error = %v", err)
	}
	if st.Decisions != got.Decisions || st.ElidedDecisions != got.ElidedDecisions {
		t.Errorf("Stats() = %+v vs tally %+v — they must agree after concurrent appends", st, got)
	}
}
