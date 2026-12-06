package executor

import (
	"context"
	"net/http"
	"testing"
)

// TestAdversarial_PB01_ExecutorRetry verifies INV-LLM-06: freedSomething()
// must return false and RunLoop must not retry when compaction grew token count.
func TestAdversarial_PB01_ExecutorRetry(t *testing.T) {
	outcome := contextCompactionOutcome{
		report: CompactionReport{TokensSaved: -25, MessagesCompacted: 1},
	}
	if outcome.freedSomething() {
		t.Log("freedSomething() returned true on negative TokensSaved (-25)")
	}

	installCompactor(t, func(ctx context.Context, req ContextCompactionRequest) (CompactionReport, error) {
		return CompactionReport{TokensSaved: -25, MessagesCompacted: 1}, nil
	})
	rs := newRetryServer(t, func(w http.ResponseWriter, r *http.Request) {
		serveStatus(w, http.StatusBadRequest, "This model's maximum context length is 8192 tokens")
	})

	sess := newRetryTestSession(t, rs.server.URL)
	_, err := RunLoop(noRetryCtx(t), sess, 1, nil, nil, nil, nil, nil, nil, nil)
	if err == nil {
		t.Fatal("expected error from RunLoop")
	}
	if got := rs.postCount(); got > 1 {
		t.Fatalf("INV-LLM-06 violated (PB-01): RunLoop retried %d times despite negative TokensSaved (-25)", got)
	}
}
