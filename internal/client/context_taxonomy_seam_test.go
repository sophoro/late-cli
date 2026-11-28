package client

// Seam pin for the merged 413 taxonomy: upstream #148's token-level context
// exhaustion (ErrContextExceeded → the executor's guard compacts and retries
// once) and the compaction PR's byte-level payload rejection
// (ErrPayloadTooLarge → the TUI's one-shot recovery). formatError must land
// every provider rejection in EXACTLY ONE taxonomy — if a response matched
// both sentinels, both recovery paths could fire on one failure; matching
// neither strands the user with the generic status line. The matrix below
// pins the positive classification AND the mutual exclusivity per case.

import (
	"errors"
	"net/http"
	"strconv"
	"testing"
)

func TestFormatErrorContextExhaustionPayloadSplit(t *testing.T) {
	c := NewClient(Config{BaseURL: "http://localhost"})

	tests := []struct {
		name   string
		status int
		body   string
		want   string // "exhaustion", "payload", or "plain"
	}{
		// --- bare 413: the BODY was too big, nothing names the token limit.
		{"bare 413 empty body", http.StatusRequestEntityTooLarge, "", "payload"},
		{
			"bare 413 byte-cap body",
			http.StatusRequestEntityTooLarge,
			`{"error":{"message":"request body of 33 MB exceeds the 25 MB limit","type":"invalid_request_error"}}`,
			"payload",
		},
		{
			"bare 413 plain-text proxy body",
			http.StatusRequestEntityTooLarge,
			"<html>413 Request Entity Too Large</html>",
			"payload",
		},

		// --- 413 whose body NAMES the token limit: token level wins, the
		// conversation can shrink (guard compaction is the recovery).
		{
			"413 naming maximum context length",
			http.StatusRequestEntityTooLarge,
			`{"error":{"message":"This model's maximum context length is 8192 tokens.","type":"invalid_request_error"}}`,
			"exhaustion",
		},
		{
			"413 with context_length_exceeded code in message",
			http.StatusRequestEntityTooLarge,
			`{"error":{"message":"context_length_exceeded: history exceeds window","code":"context_length_exceeded"}}`,
			"exhaustion",
		},
		{
			"413 Anthropic-style prompt too long",
			http.StatusRequestEntityTooLarge,
			`{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 300000 tokens > 200000 maximum"}}`,
			"exhaustion",
		},

		// --- 400: exhaustion only when the body names the limit.
		{
			"400 OpenAI context_length_exceeded",
			http.StatusBadRequest,
			`{"error":{"message":"This model's maximum context length is 8192 tokens. However, your messages resulted in 9000 tokens.","type":"invalid_request_error","code":"context_length_exceeded"}}`,
			"exhaustion",
		},
		{
			"400 malformed tool args is neither taxonomy",
			http.StatusBadRequest,
			`{"error":{"message":"1 validation error: invalid function arguments","type":"invalid_request_error"}}`,
			"plain",
		},

		// --- 429: throttle semantics by definition. A body naming generic
		// token phrases stays retryable (tokens-per-minute bucket); only
		// OpenAI's context_length_exceeded CODE means deterministic
		// exhaustion behind a 429.
		{
			"429 too many tokens stays retryable plain",
			http.StatusTooManyRequests,
			`{"error":{"message":"Too many tokens per minute, please wait 30 seconds before retrying.","type":"rate_limit_error","code":"rate_limit_exceeded"}}`,
			"plain",
		},
		{
			"429 with context_length_exceeded code",
			http.StatusTooManyRequests,
			`{"error":{"message":"You exceeded your current quota.","type":"rate_limit_error","code":"context_length_exceeded"}}`,
			"exhaustion",
		},

		// --- statuses outside the 400/413 gate: a 5xx naming the limit is a
		// broken server, not a deterministic verdict; keep it retryable.
		{
			"500 naming the limit is neither taxonomy",
			http.StatusInternalServerError,
			`{"error":{"message":"maximum context length check crashed","type":"server_error"}}`,
			"plain",
		},

		// --- the sanitized-text fallback path is scanned too: a text/plain
		// gateway error naming the window still classifies as exhaustion.
		{
			"413 plain-text body naming the context window",
			http.StatusRequestEntityTooLarge,
			"internal proxy error: context window exceeded for deployment",
			"exhaustion",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := c.formatError(errorResp(tt.status, nil, tt.body))

			isExhaustion := errors.Is(err, ErrContextExceeded)
			isPayload := errors.Is(err, ErrPayloadTooLarge)

			// Mutual exclusivity, unconditionally: no response may carry
			// both sentinels (that would arm both the guard's compact+retry
			// and the TUI's one-shot payload recovery).
			if isExhaustion && isPayload {
				t.Fatalf("both ErrContextExceeded and ErrPayloadTooLarge match %T: taxonomies must be disjoint", err)
			}
			switch tt.want {
			case "exhaustion":
				if !isExhaustion {
					t.Errorf("errors.Is(ErrContextExceeded) = false, want true (got %T: %v)", err, err)
				}
				var cee *ContextExceededError
				if !errors.As(err, &cee) {
					t.Fatalf("errors.As(*ContextExceededError) failed for %T", err)
				}
			case "payload":
				if !isPayload {
					t.Errorf("errors.Is(ErrPayloadTooLarge) = false, want true (got %T: %v)", err, err)
				}
				var ple *PayloadTooLargeError
				if !errors.As(err, &ple) {
					t.Fatalf("errors.As(*PayloadTooLargeError) failed for %T", err)
				}
			case "plain":
				if isExhaustion || isPayload {
					t.Errorf("generic status error unexpectedly carries a taxonomy sentinel (exhaustion=%v payload=%v): %T", isExhaustion, isPayload, err)
				}
			}

			// Whichever wrapper the taxonomy picks, the underlying
			// *StatusError must stay recoverable with its status intact.
			var se *StatusError
			if !errors.As(err, &se) {
				t.Fatalf("errors.As(*StatusError) failed for %T", err)
			}
			if se.StatusCode != tt.status {
				t.Errorf("StatusError.StatusCode = %d, want %d", se.StatusCode, tt.status)
			}
		})
	}
}

// TestContextExceededErrorReasonRecordsStatus pins the diagnostics fields:
// the Reason names the detection path ("http 400" / "http 413"), and a 429
// whose BODY names the limit through the message patterns (with or without
// the code) stays PLAIN throttle — the message-pattern gate returns before
// the CODE promotion is consulted, so the CODE path only fires for bodies
// that do not match the patterns. This precedence is deliberate upstream
// behavior (a generic-token body behind a 429 is a rate bucket); the case
// is pinned so a refactor cannot silently promote it.
func TestContextExceededErrorReasonRecordsStatus(t *testing.T) {
	c := NewClient(Config{BaseURL: "http://localhost"})

	for _, status := range []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge} {
		err := c.formatError(errorResp(status, nil, `{"error":{"message":"maximum context length is 8192 tokens","code":"context_length_exceeded"}}`))
		var cee *ContextExceededError
		if !errors.As(err, &cee) {
			t.Fatalf("status %d: errors.As(*ContextExceededError) failed for %T", status, err)
		}
		if want := "http " + strconv.Itoa(status); cee.Reason != want {
			t.Errorf("status %d: Reason = %q, want %q", status, cee.Reason, want)
		}
	}

	err := c.formatError(errorResp(http.StatusTooManyRequests, nil, `{"error":{"message":"maximum context length is 8192 tokens","code":"context_length_exceeded"}}`))
	if errors.Is(err, ErrContextExceeded) {
		t.Errorf("429 with pattern-matching message classified as deterministic exhaustion; the message-pattern gate must return before the 429 CODE promotion (throttle bodies are retryable)")
	}
}
