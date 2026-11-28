package main

// Seam pin for the last mile of the merge: the closure main.go installs via
// executor.SetContextCompactor maps the session's CompactionReport onto the
// executor guard's CompactionReport (internal/executor/context_guard.go).
// The guard branches on exactly three fields — TokensSaved and
// MessagesCompacted decide whether the conversation shrank, ShadowOnly says
// a report-only run freed nothing however big the would-save numbers are —
// so a dropped or mis-paired field either retry-storms (shadow numbers
// trusted as real) or strands a recoverable run (real savings reported as
// zero). historyCompactionRunner itself is covered by
// compaction_runner_test.go; this pins only the mapping.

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
			want: executor.CompactionReport{TokensSaved: 2500, MessagesCompacted: 3, ShadowOnly: false},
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
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := toExecutorCompactionReport(tt.in); got != tt.want {
				t.Errorf("toExecutorCompactionReport(%+v) = %+v, want %+v", tt.in, got, tt.want)
			}
		})
	}
}
