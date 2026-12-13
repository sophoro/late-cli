package main

// Seam pin for the last mile of the merge: the closure main.go installs via
// executor.SetContextCompactor maps the session's CompactionReport onto the
// executor guard's CompactionReport (internal/executor/context_guard.go).
// THREE fields decide recovery — TokensSaved and MessagesCompacted say whether
// the conversation actually shrank, ShadowOnly says a report-only run freed
// nothing however big its would-save numbers are — so a dropped or mis-paired
// one of those either retry-storms (shadow numbers trusted as real) or strands
// a recoverable run (real savings reported as zero). The REST of the fields are
// reported straight through for a different reason: the transcript's compaction
// line is drawn from this port, and the executor's context guard is the only
// producer of that line for the passes it mediates. A reporting field dropped
// here is therefore not an error and not a crash — it is a figure the line can
// only ever print as 0, which is why the table below asserts every mapped field
// rather than only the three the guard reads. FrozenPrefix is intentionally NOT
// mapped: it is footer display state with no place in a recovery contract, and
// it reaches the footer via recordCompactionRun, which reads the session report
// directly. historyCompactionRunner itself is covered by
// compaction_runner_test.go; this pins only the mapping — both
// toExecutorCompactionReport and its sibling for the oversized-tool-result
// pass, toExecutorTruncationReport.

import (
	"testing"

	"late/internal/executor"
	"late/internal/session"
)

func TestToExecutorCompactionReportMapsGuardFields(t *testing.T) {
	tests := []struct {
		name string
		in   session.CompactionReport
		want executor.CompactionReport
	}{
		{
			name: "enabled run maps savings",
			in: session.CompactionReport{
				MessagesScanned: 12, MessagesScored: 9, MessagesCompacted: 3,
				SegmentsElided: 7, TokensBefore: 40000, TokensAfter: 37500,
				TokensSaved: 2500, StoreSize: 9000, ShadowOnly: false,
			},
			want: executor.CompactionReport{
				TokensSaved: 2500, MessagesCompacted: 3, ShadowOnly: false,
				SegmentsElided: 7, TokensBefore: 40000, TokensAfter: 37500,
			},
		},
		{
			name: "shadow run keeps ShadowOnly set",
			in: session.CompactionReport{
				MessagesCompacted: 4, TokensSaved: 5000, ShadowOnly: true,
			},
			want: executor.CompactionReport{TokensSaved: 5000, MessagesCompacted: 4, ShadowOnly: true},
		},
		{
			name: "zero report stays zero",
			in:   session.CompactionReport{},
			want: executor.CompactionReport{},
		},
		{
			name: "restructure with zero token delta still reports messages",
			in: session.CompactionReport{
				MessagesCompacted: 2, TokensSaved: 0, ShadowOnly: false,
			},
			want: executor.CompactionReport{TokensSaved: 0, MessagesCompacted: 2, ShadowOnly: false},
		},
		{
			// Shaped like a real emergency pass: it archived whole turns and
			// elided write args and prior-turn reasoning instead of eliding
			// segments. Every one of those figures has its own clause on the
			// transcript line, so this is the case that turns a dropped field
			// into a test failure instead of a silently wrong "0 segments →
			// store (expand to restore)" or "(0 → 0)".
			name: "every reporting field survives the trip",
			in: session.CompactionReport{
				TokensSaved: 27000, TokensBefore: 118000, TokensAfter: 91000,
				MessagesCompacted: 5, SegmentsElided: 0, EvictedTurns: 3,
				ArchiveID: "a1", ReasoningStripped: 9, ReasoningBytes: 1200,
				WriteArgsElided: 4, WriteArgsBytes: 900,
			},
			want: executor.CompactionReport{
				TokensSaved: 27000, MessagesCompacted: 5, ShadowOnly: false,
				SegmentsElided: 0, TokensBefore: 118000, TokensAfter: 91000,
				EvictedTurns: 3, ArchiveID: "a1",
				ReasoningStripped: 9, ReasoningBytes: 1200,
				WriteArgsElided: 4, WriteArgsBytes: 900,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := toExecutorCompactionReport(tt.in); got != tt.want {
				t.Errorf("toExecutorCompactionReport(%+v) = %+v, want %+v", tt.in, got, tt.want)
			}
		})
	}
}

// TestFrozenPrefixStaysOutOfThePort pins the ONE session.CompactionReport field
// that must NOT cross the seam. FrozenPrefix is footer display state — the
// frozen high-water mark the info bar shows — and it gets there via
// recordCompactionRun, which reads the session report directly and never goes
// through this port. Adding it to executor.CompactionReport would put a display
// number inside a recovery contract, so the assertion is equality against a
// 1-field literal: if the field ever appears on the port, this stops compiling
// and the mapping has to be re-justified rather than quietly extended.
func TestFrozenPrefixStaysOutOfThePort(t *testing.T) {
	got := toExecutorCompactionReport(session.CompactionReport{TokensSaved: 10, FrozenPrefix: 24})
	if want := (executor.CompactionReport{TokensSaved: 10}); got != want {
		t.Errorf("toExecutorCompactionReport(FrozenPrefix-only) = %+v, want %+v", got, want)
	}
}

// TestToExecutorTruncationReportKeepsArchiveID pins the oversized-tool-result
// pass's own mapping. ArchiveID is the whole point of its transcript line:
// "oversized tool results archived" without `expand id=` names a loss and hides
// the way back — which is precisely what happened while this mapping dropped
// the id. EvictedTurns and SegmentsElided must stay zero because that pass
// archives tool OUTPUTS rather than whole turns, and runs no segment walk; a
// non-zero there would make the line promise segments the pass never touched.
func TestToExecutorTruncationReportKeepsArchiveID(t *testing.T) {
	in := session.EvictionReport{
		MessagesEvicted: 2, TokensBefore: 40000, TokensAfter: 34000,
		TokensSaved: 6000, ArchiveID: "t7",
	}
	got := toExecutorTruncationReport(in)
	want := executor.CompactionReport{
		TokensSaved: 6000, TokensBefore: 40000, TokensAfter: 34000,
		MessagesCompacted: 2, ArchiveID: "t7",
	}
	if got != want {
		t.Errorf("toExecutorTruncationReport(%+v) = %+v, want %+v", in, got, want)
	}
	if got.EvictedTurns != 0 || got.SegmentsElided != 0 {
		t.Errorf("toExecutorTruncationReport reported EvictedTurns=%d SegmentsElided=%d; that pass archives tool outputs, not turns, and runs no segment walk",
			got.EvictedTurns, got.SegmentsElided)
	}
}
