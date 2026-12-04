package compaction

// ShadowSnapshot + the pure *FromEntries helpers: the log is read ONCE and
// every accessor is answered from the entries already in hand. These tests
// pin the two properties that make the refactor safe — Snapshot's read
// contract (missing file is empty, malformed lines counted and skipped,
// entries in file order) and the equivalence of each helper with the accessor
// it replaced, on the very same fixture file.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// jsonLine marshals one entry the way Append does, newline included, so a
// fixture written straight to disk is byte-compatible with a logged line.
func jsonLine(t *testing.T, e ShadowEntry) string {
	t.Helper()
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatalf("marshal fixture entry: %v", err)
	}
	return string(b) + "\n"
}

// TestShadowSnapshot_MissingFileIsEmpty: a fresh install has no log, and that
// is the normal state, not an error — Snapshot answers "nothing scored yet"
// with an empty snapshot.
func TestShadowSnapshot_MissingFileIsEmpty(t *testing.T) {
	l, err := NewShadowLogAt(filepath.Join(t.TempDir(), "never-written.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := l.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot() error = %v (a missing log is empty, not an error)", err)
	}
	if !reflect.DeepEqual(got, ShadowSnapshot{}) {
		t.Errorf("Snapshot() = %+v, want the zero snapshot", got)
	}
	if got.Entries != nil || got.Malformed != 0 {
		t.Errorf("Snapshot() = %d entries (nil? %v) / %d malformed, want 0/0",
			len(got.Entries), got.Entries == nil, got.Malformed)
	}
	// And the helpers on that snapshot stay zero too.
	if st := StatsFromEntries(got.Entries); st != (Stats{}) {
		t.Errorf("StatsFromEntries(empty) = %+v, want zero", st)
	}
}

// TestShadowSnapshot_CountsMalformedLinesAndKeepsFileOrder: a garbage line is
// counted in Malformed and skipped (it is not an entry, so no accessor can
// count it as a decision), blank lines are ignored entirely, and the entries
// that did parse come back in file order.
func TestShadowSnapshot_CountsMalformedLinesAndKeepsFileOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shadow.jsonl")
	body := jsonLine(t, ShadowEntry{TS: time.Unix(1700000000, 0).UTC(), SegmentID: "seg-1", Tokens: 10, Score: 0.1, Decision: DecisionKeep}) +
		"this is not json\n" +
		"\n" +
		jsonLine(t, ShadowEntry{TS: time.Unix(1700000001, 0).UTC(), SegmentID: "seg-2", Tokens: 20, Score: 0.9, Decision: DecisionKeep})
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := NewShadowLogAt(path)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := l.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot() error = %v", err)
	}
	if snap.Malformed != 1 {
		t.Errorf("Malformed = %d, want 1 (the garbage line; the blank line is not malformed)", snap.Malformed)
	}
	if len(snap.Entries) != 2 {
		t.Fatalf("Snapshot() read %d entries, want 2: %+v", len(snap.Entries), snap.Entries)
	}
	if snap.Entries[0].SegmentID != "seg-1" || snap.Entries[1].SegmentID != "seg-2" {
		t.Errorf("entries = [%q %q], want file order [seg-1 seg-2]",
			snap.Entries[0].SegmentID, snap.Entries[1].SegmentID)
	}
	if snap.Entries[1].Tokens != 20 || snap.Entries[1].Score != 0.9 {
		t.Errorf("entry 2 = %+v, want tokens 20 / score 0.9", snap.Entries[1])
	}
}

// snapshotFixture writes one mixed log — admit decisions (including a
// re-scored segment, a legacy line with no threshold and a kept one), a
// retrieve decision, a tripwire, a run summary, expand/hit outcomes (one
// expand BEFORE its segment's decision) and a malformed line — and returns
// the handle over it.
func snapshotFixture(t *testing.T) *ShadowLog {
	t.Helper()
	l, err := NewShadowLogAt(filepath.Join(t.TempDir(), "shadow.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0).UTC()
	write := func(e ShadowEntry) {
		t.Helper()
		if err := l.Append(e); err != nil {
			t.Fatalf("Append(%s) error = %v", e.SegmentID, err)
		}
	}
	// seg-b is scored twice (0.2 then 0.3): entries vs distinct segments is
	// the whole point of the fixture.
	write(ShadowEntry{TS: now, SegmentID: "seg-a", Tokens: 40, Score: 0.9, Threshold: 0.35, Decision: DecisionKeep, Kind: DecisionKindAdmit, Source: "tool:read", SegKind: "code"})
	write(ShadowEntry{TS: now, SegmentID: "seg-b", Tokens: 20, Score: 0.2, Threshold: 0.35, Decision: DecisionElide, Kind: DecisionKindAdmit, Source: "tool:bash", SegKind: "log"})
	write(ShadowEntry{TS: now, SegmentID: "seg-b", Tokens: 20, Score: 0.3, Threshold: 0.35, Decision: DecisionElide, Kind: DecisionKindAdmit, Source: "tool:bash", SegKind: "log"})
	// Legacy line: no Type/Kind/Threshold — a decision, never elided, and a
	// sample under the empty group.
	write(ShadowEntry{TS: now, SegmentID: "seg-legacy", Tokens: 5, Score: 0.1})
	// seg-c was expanded BEFORE its decision — not a false negative, but it
	// still marks the sample Used.
	write(ShadowEntry{TS: now, Type: EntryTypeExpand, ItemID: "seg-c"})
	write(ShadowEntry{TS: now, SegmentID: "seg-c", Tokens: 60, Score: 0.05, Threshold: 0.35, Decision: DecisionElide, Kind: DecisionKindAdmit, Source: "tool:bash", SegKind: "json"})
	// A hit outcome, a record-level expand outcome (never links to a segment).
	write(ShadowEntry{TS: now, Type: EntryTypeHit, ItemID: "seg-a"})
	write(ShadowEntry{TS: now, Type: EntryTypeExpand, ItemID: "r:abcd1234"})
	// seg-a is expanded after its kept decision: still not elided at its own
	// threshold, so not in the false-negative denominator.
	write(ShadowEntry{TS: now, Type: EntryTypeExpand, ItemID: "seg-a"})
	// seg-b is expanded AFTER its elision: the one recorded false negative.
	write(ShadowEntry{TS: now, Type: EntryTypeExpand, ItemID: "seg-b"})
	// Not admit decisions: none of these may reach the elide counters, the
	// replay rows, the samples or the distinct-segment count.
	write(ShadowEntry{TS: now, SegmentID: "r:1", Tokens: 50, Score: 0.2, Threshold: 0.5, Decision: RetrieveActionInjected, Action: RetrieveActionInjected, Type: EntryTypeDecision, Kind: DecisionKindRetrieve})
	write(ShadowEntry{TS: now, Type: EntryTypeTripwire, Action: TripwireAction, Tokens: 99})
	if err := l.AppendRun("task-hash", RunSummary{Shadow: true, Scanned: 6, Scored: 5, Elided: 3, TokensBefore: 500, TokensAfter: 300, TokensSaved: 200}); err != nil {
		t.Fatalf("AppendRun() error = %v", err)
	}
	// A torn residue between two real lines.
	f, err := os.OpenFile(l.Path(), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("}{ not json\n\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	write(ShadowEntry{TS: now, SegmentID: "seg-d", Tokens: 15, Score: 0.5, Threshold: 0.5, Decision: DecisionKeep, Kind: DecisionKindAdmit, Source: "tool:read", SegKind: "code"})
	return l
}

// TestShadowSnapshot_MatchesEveryAccessor: for the SAME fixture file, one
// read plus the helpers must reproduce every accessor exactly — including the
// threshold-order behaviour of the replay table (the list is deliberately
// unsorted) and the malformed count.
func TestShadowSnapshot_MatchesEveryAccessor(t *testing.T) {
	l := snapshotFixture(t)
	snap, err := l.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot() error = %v", err)
	}
	if snap.Malformed != 1 {
		t.Errorf("Malformed = %d, want 1", snap.Malformed)
	}

	st, err := l.Stats()
	if err != nil {
		t.Fatalf("Stats() error = %v", err)
	}
	if got := StatsFromEntries(snap.Entries); got != st {
		t.Errorf("StatsFromEntries = %+v, want Stats() %+v", got, st)
	}
	if !reflect.DeepEqual(StatsFromEntries(snap.Entries), st) {
		t.Error("StatsFromEntries is not DeepEqual to Stats()")
	}
	// The fixture itself: 6 admit decisions (the retrieve decision, the
	// tripwire, the run summary and the malformed line count for nothing),
	// 3 of them below their own recorded threshold, 4 distinct expanded ids
	// and 1 hit.
	if want := (Stats{Decisions: 6, ElidedDecisions: 3, Expands: 4, Hits: 1}); st != want {
		t.Fatalf("fixture Stats() = %+v, want %+v", st, want)
	}

	samples, err := l.UsageSamples()
	if err != nil {
		t.Fatalf("UsageSamples() error = %v", err)
	}
	if got := SamplesFromEntries(snap.Entries); !reflect.DeepEqual(got, samples) {
		t.Errorf("SamplesFromEntries = %+v, want UsageSamples() %+v", got, samples)
	}
	// One sample per admit decision — including the legacy line under the
	// empty group — and the retrieve decision contributes none.
	if len(samples) != 6 {
		t.Fatalf("UsageSamples() = %+v, want 6 samples", samples)
	}
	used := 0
	for _, s := range samples {
		if s.Used {
			used++
		}
	}
	if used != 4 {
		t.Errorf("UsageSamples() marks %d of %d samples Used, want 4 (the expand BEFORE a decision still marks its sample)", used, len(samples))
	}

	thresholds := []float64{0.35, 0.1, 0.25, 0.5}
	rows, err := l.ReplayTable(thresholds)
	if err != nil {
		t.Fatalf("ReplayTable() error = %v", err)
	}
	if got := ReplayRowsFromEntries(snap.Entries, thresholds); !reflect.DeepEqual(got, rows) {
		t.Errorf("ReplayRowsFromEntries = %+v, want ReplayTable() %+v", got, rows)
	}
	wantRows := []ReplayRow{
		{Threshold: 0.1, Kept: 5, Relocated: 1, TokensSaved: 60, StillMissed: 0},
		{Threshold: 0.25, Kept: 3, Relocated: 3, TokensSaved: 85, StillMissed: 1},
		{Threshold: 0.35, Kept: 2, Relocated: 4, TokensSaved: 105, StillMissed: 1},
		{Threshold: 0.5, Kept: 2, Relocated: 4, TokensSaved: 105, StillMissed: 1},
	}
	if !reflect.DeepEqual(rows, wantRows) {
		t.Fatalf("fixture ReplayTable() = %+v, want %+v", rows, wantRows)
	}
	for i := 1; i < len(rows); i++ {
		if rows[i-1].Threshold > rows[i].Threshold {
			t.Fatalf("rows are not ascending by threshold: %+v", rows)
		}
	}

	fnr, err := l.FalseNegativeRate()
	if err != nil {
		t.Fatalf("FalseNegativeRate() error = %v", err)
	}
	if got := FalseNegativeRateFromEntries(snap.Entries); got != fnr {
		t.Errorf("FalseNegativeRateFromEntries = %v, want FalseNegativeRate() %v", got, fnr)
	}
	// seg-b (expanded after its elision) of {seg-b, seg-c} elided at their
	// own threshold; seg-c's expand predates its decision and seg-a was kept.
	if fnr != 0.5 {
		t.Fatalf("fixture FalseNegativeRate() = %v, want 0.5", fnr)
	}
	// 6 decisions over 5 distinct segments (seg-b is scored twice).
	if got := DistinctDecisionSegments(snap.Entries); got != 5 {
		t.Errorf("DistinctDecisionSegments = %d, want 5", got)
	}
}

// TestShadowFromEntriesHelpersOnNilSlice: a nil slice is the empty log, not a
// crash — the helpers answer zero values / empty results.
func TestShadowFromEntriesHelpersOnNilSlice(t *testing.T) {
	if got := StatsFromEntries(nil); got != (Stats{}) {
		t.Errorf("StatsFromEntries(nil) = %+v, want zero", got)
	}
	if got := SamplesFromEntries(nil); len(got) != 0 {
		t.Errorf("SamplesFromEntries(nil) = %+v, want no samples", got)
	}
	if got := FalseNegativeRateFromEntries(nil); got != 0 {
		t.Errorf("FalseNegativeRateFromEntries(nil) = %v, want 0", got)
	}
	if got := DistinctDecisionSegments(nil); got != 0 {
		t.Errorf("DistinctDecisionSegments(nil) = %v, want 0", got)
	}
	if got := ReplayRowsFromEntries(nil, nil); len(got) != 0 {
		t.Errorf("ReplayRowsFromEntries(nil, nil) = %+v, want no rows", got)
	}
	rows := ReplayRowsFromEntries(nil, []float64{0.35, 0.1})
	want := []ReplayRow{{Threshold: 0.1}, {Threshold: 0.35}}
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("ReplayRowsFromEntries(nil, …) = %+v, want %+v", rows, want)
	}
}

// TestDistinctDecisionSegments: distinct segment ids among admit decisions —
// retrieve decisions, tripwire entries, run summaries, outcome lines and
// lines with an empty segment id are not segments here, and a segment scored
// twice is still one segment.
func TestDistinctDecisionSegments(t *testing.T) {
	entries := []ShadowEntry{
		{SegmentID: "seg-a", Score: 0.9, Type: EntryTypeDecision, Kind: DecisionKindAdmit},
		{SegmentID: "seg-a", Score: 0.4, Type: EntryTypeDecision, Kind: DecisionKindAdmit}, // same segment again
		{SegmentID: "seg-b", Score: 0.2},                          // legacy spelling of admit
		{SegmentID: "seg-c", Score: 0.3, Type: EntryTypeDecision}, // empty Kind = admit
		// Excluded: a retrieve decision, a tripwire, a run summary, an
		// outcome, and an admit decision naming no segment.
		{SegmentID: "r:1", Score: 0.1, Kind: DecisionKindRetrieve, Action: RetrieveActionInjected, Type: EntryTypeDecision},
		{SegmentID: "seg-trip", Type: EntryTypeTripwire, Action: TripwireAction},
		{Type: EntryTypeHistoryRun, Run: &RunSummary{Scanned: 3}},
		{Type: EntryTypeExpand, ItemID: "seg-b"},
		{Score: 0.5, Type: EntryTypeDecision, Kind: DecisionKindAdmit},
	}
	if got := DistinctDecisionSegments(entries); got != 3 {
		t.Errorf("DistinctDecisionSegments() = %d, want 3 (seg-a, seg-b, seg-c)", got)
	}
}

// TestReplayRowsCountEntriesDistinctSegmentsCountOnce: seg-dup is scored
// twice at different scores. The replay table counts the two ENTRIES it
// would relocate (and one still-missed DISTINCT segment), while
// DistinctDecisionSegments reports the segment once.
func TestReplayRowsCountEntriesDistinctSegmentsCountOnce(t *testing.T) {
	l, err := NewShadowLogAt(filepath.Join(t.TempDir(), "shadow.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0).UTC()
	for _, e := range []ShadowEntry{
		{TS: now, SegmentID: "seg-dup", Tokens: 30, Score: 0.1, Threshold: 0.35, Decision: DecisionElide, Kind: DecisionKindAdmit, Source: "tool:bash", SegKind: "log"},
		{TS: now, SegmentID: "seg-dup", Tokens: 30, Score: 0.2, Threshold: 0.35, Decision: DecisionElide, Kind: DecisionKindAdmit, Source: "tool:bash", SegKind: "log"},
		{TS: now, SegmentID: "seg-other", Tokens: 50, Score: 0.9, Threshold: 0.35, Decision: DecisionKeep, Kind: DecisionKindAdmit, Source: "tool:read", SegKind: "code"},
	} {
		if err := l.Append(e); err != nil {
			t.Fatalf("Append(%s) error = %v", e.SegmentID, err)
		}
	}
	if err := l.AppendOutcome(EntryTypeExpand, "seg-dup", 0); err != nil {
		t.Fatal(err)
	}

	snap, err := l.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot() error = %v", err)
	}
	rows := ReplayRowsFromEntries(snap.Entries, []float64{0.35})
	want := []ReplayRow{{Threshold: 0.35, Kept: 1, Relocated: 2, TokensSaved: 60, StillMissed: 1}}
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("ReplayRowsFromEntries = %+v, want %+v (entries counted, missed segments distinct)", rows, want)
	}
	if got := DistinctDecisionSegments(snap.Entries); got != 2 {
		t.Errorf("DistinctDecisionSegments = %d, want 2 (seg-dup counts once, seg-other once)", got)
	}
	if got := StatsFromEntries(snap.Entries).Decisions; got != 3 {
		t.Errorf("StatsFromEntries().Decisions = %d, want 3 decisions over 2 distinct segments", got)
	}
	if got := len(SamplesFromEntries(snap.Entries)); got != 3 {
		t.Errorf("len(SamplesFromEntries) = %d, want 3 samples over 2 distinct segments", got)
	}
}
