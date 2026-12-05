package executor

// Seam pins for the merged error taxonomies inside the executor:
//
//  1. classifyStreamError must fail-fast BOTH typed sentinels —
//     client.ErrContextExceeded (upstream #148, token level) and
//     client.ErrPayloadTooLarge (compaction PR, byte level) — and the
//     sentinel check must win over the StatusError tiers it wraps (a 429
//     context-exhaustion body would otherwise land in the infra budget and
//     spin ~25 minutes on a request that can never fit).
//  2. A report-only (shadow-mode) compaction report must NOT buy a retry
//     round: the numbers in it are "would save", the conversation did not
//     shrink, and the guard's maxContextCompactionRounds budget may only be
//     spent on requests that actually got smaller.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"late/internal/client"
)

func TestClassifyStreamErrorTaxonomyFailFast(t *testing.T) {
	cex400 := &client.ContextExceededError{
		Status: &client.StatusError{StatusCode: 400, Body: "maximum context length is 8192 tokens"},
		Reason: "http 400",
	}
	cex413 := &client.ContextExceededError{
		Status: &client.StatusError{StatusCode: 413, Body: "maximum context length is 8192 tokens"},
		Reason: "http 413",
	}
	// The 429 CODE-detection shape (statusReportsContextExhaustion).
	// Without the ErrContextExceeded check ahead of the StatusError tiers
	// this class would map to retryClassInfra — a guaranteed-doomed
	// ~25-minute retry budget spin.
	cex429 := &client.ContextExceededError{
		Status: &client.StatusError{StatusCode: 429, Body: "You exceeded your current quota."},
		Reason: "http 429",
	}
	ptl := &client.PayloadTooLargeError{
		Status: &client.StatusError{StatusCode: 413, Body: "request body exceeds the 25 MB limit"},
	}

	tests := []struct {
		name string
		err  error
		want streamRetryClass
	}{
		{"nil", nil, retryClassNone},
		{"context exceeded 400 fails fast", cex400, retryClassNone},
		{"context exceeded 400 through the stream wrap", fmt.Errorf("stream error: %w", cex400), retryClassNone},
		{"context exceeded 413 fails fast", cex413, retryClassNone},
		{"context exceeded 429 beats the infra tier", cex429, retryClassNone},
		{"payload too large fails fast", ptl, retryClassNone},
		{"payload too large through the stream wrap", fmt.Errorf("stream error: %w", ptl), retryClassNone},
		{"bare 413 status fails fast", &client.StatusError{StatusCode: 413}, retryClassNone},
		// The untaxed neighbors must keep their tiers — a refactor that
		// hoists the status check above the sentinels, or broadens the
		// sentinel branches, trips these.
		{"bare 400 stays bad-body tier", &client.StatusError{StatusCode: 400}, retryClassBadBody},
		{"bare 429 stays infra tier", &client.StatusError{StatusCode: 429}, retryClassInfra},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyStreamError(tt.err); got != tt.want {
				t.Errorf("classifyStreamError(%T) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}

	if isRetryableStreamError(cex400) {
		t.Error("isRetryableStreamError matched ErrContextExceeded: the infra budget would spin on a deterministic failure")
	}
	if isRetryableStreamError(ptl) {
		t.Error("isRetryableStreamError matched ErrPayloadTooLarge: resending the rejected body is guaranteed to fail")
	}
}

// shadowModeCompactor mirrors what the guard sees in report-only
// compaction mode: the closure cmd/late installs delegates to the history
// runner, whose shadow run reports honest would-save numbers with
// ShadowOnly set and rewrites nothing.
type shadowModeCompactor struct {
	runs atomic.Int64
}

func (c *shadowModeCompactor) compact(context.Context, ContextCompactionRequest) (CompactionReport, error) {
	c.runs.Add(1)
	return CompactionReport{TokensSaved: 5000, MessagesCompacted: 4, ShadowOnly: true}, nil
}

// TestRunLoopContextGuardShadowReportDoesNotRetry: with only a shadow-mode
// compactor installed, a context-exhaustion failure must surface terminally
// after exactly ONE request and ONE compaction — the would-save numbers
// free nothing, so retrying (once, let alone maxContextCompactionRounds
// times) re-sends the identical over-limit request.
func TestRunLoopContextGuardShadowReportDoesNotRetry(t *testing.T) {
	compactor := &shadowModeCompactor{}
	installCompactor(t, compactor.compact)
	rs := newRetryServer(t, func(w http.ResponseWriter, r *http.Request) {
		serveStatus(w, http.StatusBadRequest, "This model's maximum context length is 8192 tokens")
	})

	sess := newRetryTestSession(t, rs.server.URL)
	onRetry, retryEvents := retryCollector(t)
	onRecover, _ := recoveryCollector(t)

	res, err := RunLoop(noRetryCtx(t), sess, 1, nil, nil, nil, nil, onRetry, onRecover, nil)
	if err == nil {
		t.Fatalf("RunLoop succeeded (res=%q), want a terminal context-exceeded error", res)
	}
	if !errors.Is(err, client.ErrContextExceeded) {
		t.Errorf("error = %v, want it to wrap ErrContextExceeded", err)
	}
	if got := rs.postCount(); got != 1 {
		t.Errorf("server got %d POSTs, want 1 (a shadow report freed nothing: no retry)", got)
	}
	if got := compactor.runs.Load(); got != 1 {
		t.Errorf("compactor ran %d times, want exactly 1 (no retry-storm on report-only runs)", got)
	}
	if len(sess.History) != 1 {
		t.Errorf("history length = %d, want 1 (failed attempt commits nothing)", len(sess.History))
	}
	// At most one guard event surfaced (the give-up round); never a per-
	// retry storm of them.
	if events := retryEvents(); len(events) > 1 {
		t.Errorf("got %d RetryEvents, want at most 1 (give-up): %+v", len(events), events)
	}
}
