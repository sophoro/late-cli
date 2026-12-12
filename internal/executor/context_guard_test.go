package executor

// Phase B context-exhaustion safeguard: end-to-end RunLoop tests driven
// against an in-process httptest SSE server (same harness as
// stream_retry_integration_test.go):
//
//	RunLoop -> session.StartStream -> client.ChatCompletionStream -> httptest
//
// Reactive (B4): a 400 whose body names the token limit must fail the
// attempt, run the installed compactor, and retry through the same attempt
// machinery — exactly two POSTs when compaction frees something, one when
// it cannot, and zero bad-body-retry events either way.
// Predictive (B5): with a known context window and an oversized history,
// the compactor must run BEFORE the first stream request.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"late/internal/client"
	"late/internal/common"
	"late/internal/session"
	"late/internal/tool"
)

// context400Body is the OpenAI context-exhaustion error body.
const context400Body = `{"error":{"message":"This model's maximum context length is 8192 tokens. However, your messages resulted in 9000 tokens.","type":"invalid_request_error","code":"context_length_exceeded"}}`

// contextLengthChunk is a terminal chunk carrying finish_reason "length"
// plus a usage total at (or past) the window — the truncating-provider
// shape (usage.chunks are decoded by the client's SSE scan).
const contextLengthChunk = `{"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"length"}],"usage":{"prompt_tokens":90,"completion_tokens":10,"total_tokens":100}}`

// lengthSSEBody serves one chunk announcing context-exhausting truncation,
// then [DONE].
func lengthSSEBody() string {
	return "data: " + contextLengthChunk + "\n\ndata: [DONE]\n\n"
}

// countingCompactor records compaction invocations and requests, returning a
// fixed outcome. Runs off RunLoop's goroutine; access is synchronized.
type countingCompactor struct {
	runs   atomic.Int64
	free   bool
	shrink bool
	mu     sync.Mutex
	reqs   []ContextCompactionRequest
}

func (c *countingCompactor) compact(ctx context.Context, req ContextCompactionRequest) (CompactionReport, error) {
	c.runs.Add(1)
	c.mu.Lock()
	c.reqs = append(c.reqs, req)
	c.mu.Unlock()
	if !c.free {
		return CompactionReport{}, nil
	}
	if c.shrink && req.Session != nil && len(req.Session.History) > 0 {
		req.Session.History = []client.ChatMessage{{Role: "user", Content: client.TextContent("compacted")}}
	}
	return CompactionReport{TokensSaved: 500, MessagesCompacted: 2}, nil
}

func (c *countingCompactor) requests() []ContextCompactionRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]ContextCompactionRequest(nil), c.reqs...)
}

// mustContextClient builds a client whose context window is explicitly
// known (as llama.cpp discovery or an explicit context-size-tokens would
// provide) — RunLoop reads it through sess.Client().ContextSize().
func mustContextClient(t *testing.T, baseURL string, ctxSize int) *client.Client {
	t.Helper()
	c := client.NewClient(client.Config{BaseURL: baseURL})
	c.SetContextSize(ctxSize)
	return c
}

// installCompactor sets the process-wide context compactor and restores the
// previous installation at test end (the guard is process-wide; other tests
// in the package must not observe this one's hook).
func installCompactor(t *testing.T, c ContextCompactor) {
	t.Helper()
	prev := getContextCompactor()
	SetContextCompactor(c)
	t.Cleanup(func() { SetContextCompactor(prev) })
}

// noRetryCtx disables the classic retry tiers entirely: any RetryEvent the
// tests observe comes from the context guard, not a backoff tier.
func noRetryCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(
		context.WithValue(context.Background(), common.MaxStreamRetriesKey, -1),
		15*time.Second,
	)
	t.Cleanup(cancel)
	return ctx
}

// TestRunLoopContextGuardCompactsAndRetries: a 400 naming the token limit
// with a working compactor produces exactly 2 requests (1 fail + 1 retry
// after compaction), the compaction ran between them, and the successful
// retry commits normally. No bad-body retry fires (retries disabled
// globally AND the sentinel class fails fast regardless of budget).
func TestRunLoopContextGuardCompactsAndRetries(t *testing.T) {
	var failureServed atomic.Bool
	var compactedBeforeSecond atomic.Bool
	compactor := &countingCompactor{free: true, shrink: true}
	installCompactor(t, compactor.compact)
	rs := newRetryServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !failureServed.CompareAndSwap(false, true) {
			compactedBeforeSecond.Store(compactor.runs.Load() > 0)
			serveSSE(w)
			return
		}
		serveStatus(w, http.StatusBadRequest, "This model's maximum context length is 8192 tokens")
	})

	sess := newRetryTestSession(t, rs.server.URL)
	onRetry, retryEvents := retryCollector(t)
	onRecover, _ := recoveryCollector(t)

	res, err := RunLoop(noRetryCtx(t), sess, 1, nil, nil, nil, nil, onRetry, onRecover, nil)
	if err != nil {
		t.Fatalf("RunLoop returned error: %v", err)
	}
	if res != "Hello world" {
		t.Errorf("result = %q, want %q", res, "Hello world")
	}
	if got := rs.postCount(); got != 2 {
		t.Errorf("server got %d POSTs, want 2 (failed attempt + retry after compaction)", got)
	}
	if got := compactor.runs.Load(); got != 1 {
		t.Errorf("compactor ran %d times, want exactly 1", got)
	}
	if reqs := compactor.requests(); len(reqs) != 1 || reqs[0].Session != sess || !reqs[0].Emergency {
		t.Errorf("compactor requests = %+v, want single emergency request for sess", reqs)
	}
	if !compactedBeforeSecond.Load() {
		t.Error("the second request must be served only after the compaction ran")
	}
	// The failed attempt committed nothing; the retry committed the reply.
	if len(sess.History) != 2 {
		t.Fatalf("history length = %d, want 2 (seeded user msg + committed assistant msg)", len(sess.History))
	}
	if sess.History[len(sess.History)-1].Content.String() != "Hello world" {
		t.Errorf("last history content = %q, want %q", sess.History[len(sess.History)-1].Content.String(), "Hello world")
	}
	// Exactly one guard event surfaced, carrying the sentinel and the
	// compaction outcome; nothing from a bad-body tier.
	events := retryEvents()
	if len(events) != 1 {
		t.Fatalf("got %d RetryEvents, want exactly 1 (the guard round): %+v", len(events), events)
	}
	if !errors.Is(events[0].Err, client.ErrContextExceeded) {
		t.Errorf("RetryEvent.Err = %v, want it to wrap ErrContextExceeded", events[0].Err)
	}
	if !strings.Contains(events[0].Err.Error(), "saved ~500 tokens") {
		t.Errorf("RetryEvent.Err = %q, want the compaction outcome in the text", events[0].Err.Error())
	}
	if events[0].Delay != 0 {
		t.Errorf("RetryEvent.Delay = %v, want 0 (no backoff for a deterministic failure)", events[0].Delay)
	}
	// onRecover is deliberately NOT expected here: it is defined as
	// "recovery after a RETRY TIER backoff" and the guard's connect-hook
	// arming checks (infra+badBody+throttleAttempts > 0) are tier-scoped
	// by design — the guard's retry is a separate, compaction-scoped path.
}

// TestRunLoopContextGuardWithoutCompactorFailsFast: no compactor installed
// → the typed error with guidance surfaces after exactly ONE request, zero
// retries of any tier, nothing committed.
func TestRunLoopContextGuardWithoutCompactorFailsFast(t *testing.T) {
	rs := newRetryServer(t, func(w http.ResponseWriter, r *http.Request) {
		serveStatus(w, http.StatusBadRequest, "This model's maximum context length is 8192 tokens")
	})
	installCompactor(t, nil)

	sess := newRetryTestSession(t, rs.server.URL)
	onRetry, retryEvents := retryCollector(t)
	onRecover, recoveries := recoveryCollector(t)

	_, err := RunLoop(noRetryCtx(t), sess, 1, nil, nil, nil, nil, onRetry, onRecover, nil)
	if err == nil {
		t.Fatal("RunLoop returned nil error, want the typed context-exhaustion failure")
	}
	if !errors.Is(err, client.ErrContextExceeded) {
		t.Fatalf("error %v does not wrap ErrContextExceeded", err)
	}
	if !strings.Contains(err.Error(), client.ContextExceededGuidance) {
		t.Errorf("error = %q, want the guidance text", err.Error())
	}
	if !strings.Contains(err.Error(), "auto-compaction unavailable") {
		t.Errorf("error = %q, want it to name the unavailable compaction outcome", err.Error())
	}
	if got := rs.postCount(); got != 1 {
		t.Errorf("server got %d POSTs, want exactly 1 (deterministic failure, no retries)", got)
	}
	if events := retryEvents(); len(events) != 0 {
		t.Errorf("got %d RetryEvents, want 0", len(events))
	}
	if got := recoveries(); got != 0 {
		t.Errorf("onRecover fired %d times, want 0", got)
	}
	if len(sess.History) != 1 {
		t.Errorf("history length = %d, want 1 (nothing committed)", len(sess.History))
	}
}

// TestRunLoopContextGuardGivesUpAfterTwoRounds: the guard's two rounds are
// RECOVERY-SCOPED — a round is only spent (compactor run + retry) when the
// previous run actually freed something, so a compactor that never frees
// anything is consulted exactly once before the typed guidance surfaces.
// A freed-then-stuck sequence (freed on round 1, nothing on round 2) burns
// both rounds and then gives up.
func TestRunLoopContextGuardGivesUpAfterTwoRounds(t *testing.T) {
	t.Run("never frees: one compaction, no retry, typed guidance", func(t *testing.T) {
		rs := newRetryServer(t, func(w http.ResponseWriter, r *http.Request) {
			serveStatus(w, http.StatusBadRequest, "This model's maximum context length is 8192 tokens")
		})
		compactor := &countingCompactor{free: false}
		installCompactor(t, compactor.compact)

		sess := newRetryTestSession(t, rs.server.URL)
		onRetry, retryEvents := retryCollector(t)

		_, err := RunLoop(noRetryCtx(t), sess, 1, nil, nil, nil, nil, onRetry, nil, nil)
		if err == nil {
			t.Fatal("RunLoop returned nil error, want the typed failure")
		}
		if !errors.Is(err, client.ErrContextExceeded) {
			t.Fatalf("error %v does not wrap ErrContextExceeded", err)
		}
		if got := compactor.runs.Load(); got != 1 {
			t.Errorf("compactor ran %d times, want 1 (a round is only spent when something was freed)", got)
		}
		if got := rs.postCount(); got != 1 {
			t.Errorf("server got %d POSTs, want 1 (nothing freed → no retry)", got)
		}
		if !strings.Contains(err.Error(), "freed nothing") {
			t.Errorf("error = %q, want it to state the compaction freed nothing", err.Error())
		}
		if events := retryEvents(); len(events) != 0 {
			t.Errorf("got %d RetryEvents, want 0", len(events))
		}
	})

	t.Run("frees once then nothing: both rounds spent, then give up", func(t *testing.T) {
		rs := newRetryServer(t, func(w http.ResponseWriter, r *http.Request) {
			serveStatus(w, http.StatusBadRequest, "This model's maximum context length is 8192 tokens")
		})
		compactor := &countingCompactor{free: true}
		installCompactor(t, compactor.compact)

		sess := newRetryTestSession(t, rs.server.URL)
		_, err := RunLoop(noRetryCtx(t), sess, 1, nil, nil, nil, nil, nil, nil, nil)
		if err == nil {
			t.Fatal("RunLoop returned nil error, want the typed failure after both rounds")
		}
		if !errors.Is(err, client.ErrContextExceeded) {
			t.Fatalf("error %v does not wrap ErrContextExceeded", err)
		}
		if got := compactor.runs.Load(); got != int64(maxContextCompactionRounds) {
			t.Errorf("compactor ran %d times, want %d (both rounds, then give up)", got, maxContextCompactionRounds)
		}
		if got := rs.postCount(); got != maxContextCompactionRounds+1 {
			t.Errorf("server got %d POSTs, want %d (initial + one retry per freed round)", got, maxContextCompactionRounds+1)
		}
		if len(sess.History) != 1 {
			t.Errorf("history length = %d, want 1 (failed attempts commit nothing)", len(sess.History))
		}
	})
}

// TestRunLoopFinishReasonLengthIsContextExceeded: a truncating provider ends
// the stream with finish_reason=length and usage at the window → the error
// surfaces as the typed sentinel (same safeguard path), not the legacy
// "exceeds the available context size" prose.
func TestRunLoopFinishReasonLengthIsContextExceeded(t *testing.T) {
	rs := newRetryServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, lengthSSEBody())
	})
	installCompactor(t, nil)

	sess := newRetryTestSession(t, rs.server.URL)
	// Known window: 100 total tokens reported ≥ 95% of 100.
	sess.SetClient(mustContextClient(t, rs.server.URL, 100))

	_, err := RunLoop(noRetryCtx(t), sess, 1, nil, nil, nil, nil, nil, nil, nil)
	if err == nil {
		t.Fatal("RunLoop returned nil error, want the typed context-exhaustion failure")
	}
	if !errors.Is(err, client.ErrContextExceeded) {
		t.Fatalf("error %v does not wrap ErrContextExceeded (finish_reason=length must classify)", err)
	}
	var ce *client.ContextExceededError
	if !errors.As(err, &ce) || ce.Reason != "finish_reason=length" {
		t.Errorf("error = %v, want a *ContextExceededError with Reason finish_reason=length", err)
	}
	if got := rs.postCount(); got != 1 {
		t.Errorf("server got %d POSTs, want 1", got)
	}
	// Output truncation on a NON-full context keeps the legacy continuation:
	// pin that path stays reachable by checking the discriminant — same
	// stream, unknown window (0) → not exhaustion → continuation commits.
	sess2 := newRetryTestSession(t, rs.server.URL)
	res, err := RunLoop(noRetryCtx(t), sess2, 2, nil, nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("RunLoop with unknown window returned error: %v", err)
	}
	if res == "" {
		t.Error("RunLoop with unknown window should continue past output truncation, not fail")
	}
}

// TestRunLoopPredictiveCompactionBeforeFirstRequest: a known window plus an
// estimated history over 95% → the compactor runs BEFORE any stream request
// (the first POST already sees the compacted history), at most once.
func TestRunLoopPredictiveCompactionBeforeFirstRequest(t *testing.T) {
	var firstServed atomic.Bool
	rs := newRetryServer(t, func(w http.ResponseWriter, r *http.Request) {
		firstServed.Store(true)
		serveSSE(w)
	})
	compactor := &countingCompactor{free: true, shrink: true}
	installCompactor(t, compactor.compact)

	sess := newRetryTestSession(t, rs.server.URL)
	sess.SetClient(mustContextClient(t, rs.server.URL, 100)) // tiny window
	// Oversized history: a compactable assistant dump far over 95 tokens.
	sess.History = append(sess.History, client.ChatMessage{
		Role:      "assistant",
		Content:   client.TextContent(strings.Repeat("verbose work output ", 200)),
		ToolCalls: []client.ToolCall{{Index: 0, ID: "call_1", Type: "function", Function: client.FunctionCall{Name: "Bash", Arguments: `{}`}}},
	})

	res, err := RunLoop(noRetryCtx(t), sess, 1, nil, nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("RunLoop returned error: %v", err)
	}
	if res != "Hello world" {
		t.Errorf("result = %q, want %q", res, "Hello world")
	}
	if got := compactor.runs.Load(); got != 1 {
		t.Errorf("compactor ran %d times, want exactly 1 (predictive, capped)", got)
	}
	if reqs := compactor.requests(); len(reqs) != 1 || reqs[0].Session != sess || reqs[0].Emergency {
		t.Errorf("compactor requests = %+v, want single non-emergency predictive request for sess", reqs)
	}
	if got := rs.postCount(); got != 1 {
		t.Errorf("server got %d POSTs, want 1 (the predictive run avoids the doomed request)", got)
	}
}

// TestRunLoopPredictiveCompactionSkippedWithoutWindowOrHook pins the gate:
// no heuristic without a known ctxSize, and none without a compactor.
func TestRunLoopPredictiveCompactionSkippedWithoutWindowOrHook(t *testing.T) {
	t.Run("unknown window skips", func(t *testing.T) {
		rs := newRetryServer(t, func(w http.ResponseWriter, r *http.Request) {
			serveSSE(w)
		})
		compactor := &countingCompactor{free: true}
		installCompactor(t, compactor.compact)

		sess := newRetryTestSession(t, rs.server.URL) // ctxSize -1
		if _, err := RunLoop(noRetryCtx(t), sess, 1, nil, nil, nil, nil, nil, nil, nil); err != nil {
			t.Fatalf("RunLoop returned error: %v", err)
		}
		if got := compactor.runs.Load(); got != 0 {
			t.Errorf("compactor ran %d times, want 0 (window unknown)", got)
		}
	})

	t.Run("oversized root history with no compactor enforces hard ceiling", func(t *testing.T) {
		rs := newRetryServer(t, func(w http.ResponseWriter, r *http.Request) {
			serveSSE(w)
		})
		installCompactor(t, nil)

		sess := newRetryTestSession(t, rs.server.URL)
		sess.SetClient(mustContextClient(t, rs.server.URL, 100))
		sess.History = append(sess.History, client.ChatMessage{
			Role:      "assistant",
			Content:   client.TextContent(strings.Repeat("verbose work output ", 200)),
			ToolCalls: []client.ToolCall{{Index: 0, ID: "call_1", Type: "function", Function: client.FunctionCall{Name: "Bash", Arguments: `{}`}}},
		})
		_, err := RunLoop(noRetryCtx(t), sess, 1, nil, nil, nil, nil, nil, nil, nil)
		if !errors.Is(err, client.ErrContextExceeded) {
			t.Fatalf("expected ErrContextExceeded hard ceiling error, got %v", err)
		}
		if got := rs.postCount(); got != 0 {
			t.Errorf("server got %d POSTs, want 0 (hard ceiling blocks doomed request)", got)
		}
	})
}

// TestRunLoopContextGuardTargetsSubagentSession verifies that RunLoop hands
// its own session (not a fixed root session) and the right Emergency mode to
// the installed ContextCompactor on both reactive and predictive triggers.
func TestRunLoopContextGuardTargetsSubagentSession(t *testing.T) {
	t.Run("reactive passes subagent session with Emergency true", func(t *testing.T) {
		var failureServed atomic.Bool
		compactor := &countingCompactor{free: true}
		installCompactor(t, compactor.compact)
		rs := newRetryServer(t, func(w http.ResponseWriter, r *http.Request) {
			if !failureServed.CompareAndSwap(false, true) {
				serveSSE(w)
				return
			}
			serveStatus(w, http.StatusBadRequest, "This model's maximum context length is 8192 tokens")
		})

		rootSess := newRetryTestSession(t, rs.server.URL)
		subClient := client.NewClient(client.Config{BaseURL: rs.server.URL})
		subSess := session.NewSubagentSession(subClient, "", []client.ChatMessage{
			{Role: "user", Content: client.TextContent("subagent task")},
		}, "")

		res, err := RunLoop(noRetryCtx(t), subSess, 1, nil, nil, nil, nil, nil, nil, nil)
		if err != nil {
			t.Fatalf("RunLoop returned error: %v", err)
		}
		if res != "Hello world" {
			t.Errorf("result = %q, want %q", res, "Hello world")
		}
		reqs := compactor.requests()
		if len(reqs) != 1 {
			t.Fatalf("got %d compaction requests, want 1", len(reqs))
		}
		if reqs[0].Session != subSess || reqs[0].Session == rootSess {
			t.Errorf("compactor targeted session %p, want subSess %p (not rootSess %p)", reqs[0].Session, subSess, rootSess)
		}
		if !reqs[0].Emergency {
			t.Error("reactive context-exceeded recovery must set Emergency=true")
		}
	})

	t.Run("predictive passes subagent session with Emergency false", func(t *testing.T) {
		compactor := &countingCompactor{free: true, shrink: true}
		installCompactor(t, compactor.compact)
		rs := newRetryServer(t, func(w http.ResponseWriter, r *http.Request) {
			serveSSE(w)
		})

		rootSess := newRetryTestSession(t, rs.server.URL)
		subSess := session.NewSubagentSession(mustContextClient(t, rs.server.URL, 100), "", []client.ChatMessage{
			{Role: "user", Content: client.TextContent("subagent task")},
			{
				Role:      "assistant",
				Content:   client.TextContent(strings.Repeat("verbose subagent output ", 200)),
				ToolCalls: []client.ToolCall{{Index: 0, ID: "call_1", Type: "function", Function: client.FunctionCall{Name: "Bash", Arguments: `{}`}}},
			},
		}, "")

		if _, err := RunLoop(noRetryCtx(t), subSess, 1, nil, nil, nil, nil, nil, nil, nil); err != nil {
			t.Fatalf("RunLoop returned error: %v", err)
		}
		reqs := compactor.requests()
		if len(reqs) != 1 {
			t.Fatalf("got %d compaction requests, want 1", len(reqs))
		}
		if reqs[0].Session != subSess || reqs[0].Session == rootSess {
			t.Errorf("compactor targeted session %p, want subSess %p (not rootSess %p)", reqs[0].Session, subSess, rootSess)
		}
		if reqs[0].Emergency {
			t.Error("predictive pre-request compaction must set Emergency=false")
		}
	})
}

func installHandoffProvider(t *testing.T, fn func() int) {
	t.Helper()
	contextCompactorMu.RLock()
	prev := handoffPercentProvider
	contextCompactorMu.RUnlock()
	SetHandoffPercentProvider(fn)
	t.Cleanup(func() { SetHandoffPercentProvider(prev) })
}

func installHandoffHook(t *testing.T, fn func(string)) {
	t.Helper()
	contextCompactorMu.RLock()
	prev := subagentHandoffHook
	contextCompactorMu.RUnlock()
	SetSubagentHandoffHook(fn)
	t.Cleanup(func() { SetSubagentHandoffHook(prev) })
}

func TestPreFlightCompactionRepeatsAcrossTurns(t *testing.T) {
	var callNum atomic.Int64
	compactor := &countingCompactor{free: true, shrink: true}
	installCompactor(t, compactor.compact)

	rs := newRetryServer(t, func(w http.ResponseWriter, r *http.Request) {
		n := callNum.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			// Emit a tool call whose result will again push history over softLimit on turn 2.
			fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"tc_1\",\"type\":\"function\",\"function\":{\"name\":\"list_todos\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n")
			fmt.Fprint(w, "data: [DONE]\n")
			return
		}
		serveSSE(w)
	})

	sess := newRetryTestSession(t, rs.server.URL)
	sess.SetClient(mustContextClient(t, rs.server.URL, 1000))
	var todos []tool.Todo
	for i := 0; i < 80; i++ {
		todos = append(todos, tool.Todo{Text: fmt.Sprintf("t%d %s", i, strings.Repeat("task item detail ", 15)), Done: false})
	}
	sess.Registry.Register(tool.ListTodosTool{Todos: &todos})
	sess.History = append(sess.History, client.ChatMessage{
		Role:    "user",
		Content: client.TextContent(strings.Repeat("initial oversized prompt ", 400)),
	})

	res, err := RunLoop(noRetryCtx(t), sess, 3, nil, nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("RunLoop err = %v", err)
	}
	if res != "Hello world" {
		t.Fatalf("result = %q, want Hello world", res)
	}
	if got := compactor.runs.Load(); got < 2 {
		t.Fatalf("compactor ran %d times across 2 oversized turns, want >= 2 (not one-shot)", got)
	}
}

func TestTokenizerDriftCalibrationTriggersCeiling(t *testing.T) {
	var turn atomic.Int64
	rs := newRetryServer(t, func(w http.ResponseWriter, r *http.Request) {
		n := turn.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			// Turn 1 sends a prompt whose local estimate is ~150 tokens, but backend
			// reports 450 prompt tokens (2.5x drift clamped) and requests a tool call.
			fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"tc_1\",\"type\":\"function\",\"function\":{\"name\":\"list_todos\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":450,\"completion_tokens\":10,\"total_tokens\":460}}\n")
			fmt.Fprint(w, "data: [DONE]\n")
			return
		}
		serveSSE(w)
	})
	installCompactor(t, nil)

	sess := newRetryTestSession(t, rs.server.URL)
	// Window 600 -> inputBudget 540. Turn 1 raw est ~150 fits; after RecordPromptUsage
	// + big tool output, calibrated tokens exceed inputBudget on Turn 2!
	sess.SetClient(mustContextClient(t, rs.server.URL, 600))
	var todos []tool.Todo
	for i := 0; i < 15; i++ {
		todos = append(todos, tool.Todo{Text: fmt.Sprintf("t%d %s", i, strings.Repeat("dense data ", 5)), Done: false})
	}
	sess.Registry.Register(tool.ListTodosTool{Todos: &todos})
	sess.History = []client.ChatMessage{
		{Role: "user", Content: client.TextContent(strings.Repeat("word ", 120))},
	}

	_, err := RunLoop(noRetryCtx(t), sess, 3, nil, nil, nil, nil, nil, nil, nil)
	if !errors.Is(err, client.ErrContextExceeded) {
		t.Fatalf("expected calibrated ceiling ErrContextExceeded before turn 2, got %v", err)
	}
	if rs.postCount() != 1 {
		t.Fatalf("expected 1 POST before calibrated ceiling fired, got %d", rs.postCount())
	}
}

func TestRootTailTruncationValveSavesTurn(t *testing.T) {
	rs := newRetryServer(t, func(w http.ResponseWriter, r *http.Request) {
		serveSSE(w)
	})
	// Non-shrinking compactor for Stage 1/2 so Stage 3B tail truncation kicks in.
	compactor := &countingCompactor{free: false}
	installCompactor(t, compactor.compact)

	sess := newRetryTestSession(t, rs.server.URL)
	sess.SetClient(mustContextClient(t, rs.server.URL, 1000)) // inputBudget = 900
	sess.History = []client.ChatMessage{
		{Role: "user", Content: client.TextContent("inspect huge output")},
		{Role: "assistant", ToolCalls: []client.ToolCall{{ID: "call_1", Type: "function", Function: client.FunctionCall{Name: "read_file", Arguments: "{}"}}}},
		{Role: "tool", ToolCallID: "call_1", Content: client.TextContent(strings.Repeat("very long tool output line\n", 400))},
	}

	res, err := RunLoop(noRetryCtx(t), sess, 1, nil, nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("RunLoop err = %v (expected tail truncation valve to rescue)", err)
	}
	if res != "Hello world" {
		t.Fatalf("result = %q, want Hello world", res)
	}
	if rs.postCount() != 1 {
		t.Fatalf("expected 1 POST after tail truncation, got %d", rs.postCount())
	}
}

func TestSubagentGracefulHandoffNoToolsAndHook(t *testing.T) {
	var seenBodies [][]byte
	var mu sync.Mutex
	rs := newRetryServer(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		seenBodies = append(seenBodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"h1\",\"choices\":[{\"delta\":{\"content\":\"## Completed Work\\n- Inspected auth.go\"},\"finish_reason\":\"stop\"}]}\n")
		fmt.Fprint(w, "data: [DONE]\n")
	})

	// Step 7.2 fixture repair: the fake must report savings ABOVE the
	// min-freed floor (12% of the 1000-token window = 120 tokens; the fake
	// reports 500) so this test still drives the FULL ladder. With a
	// nothing-freed fake, a subagent's Stage 1 now correctly escalates
	// straight to the handoff and Stage 2 never runs — which is the new rule,
	// tested in context_min_freed_test.go, not what this test pins.
	compactor := &countingCompactor{free: true}
	installCompactor(t, compactor.compact)
	installHandoffProvider(t, func() int { return 60 }) // custom TUI-configured threshold
	var hookCalls atomic.Int64
	installHandoffHook(t, func(string) { hookCalls.Add(1) })

	// Window 1000 -> softLimit 600 (60%). History ~700 tokens (> softLimit, < 900 inputBudget).
	subSess := session.NewSubagentSession(mustContextClient(t, rs.server.URL, 1000), "", []client.ChatMessage{
		{Role: "user", Content: client.TextContent("analyze codebase")},
		{Role: "assistant", Content: client.TextContent(strings.Repeat("finding detail alpha beta ", 130))},
	}, "sys")
	var todos []tool.Todo
	subSess.Registry.Register(tool.ListTodosTool{Todos: &todos})

	ctx := context.WithValue(noRetryCtx(t), common.OrchestratorIDKey, "sub-1")
	res, err := RunLoop(ctx, subSess, 3, nil, nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("subagent RunLoop err = %v, want clean handoff", err)
	}
	if !strings.Contains(res, "## Completed Work") {
		t.Fatalf("expected handoff summary, got %q", res)
	}
	if !subSess.ContextHandedOff() {
		t.Fatal("expected subSess.ContextHandedOff() == true")
	}
	if got := hookCalls.Load(); got != 1 {
		t.Fatalf("handoff hook calls = %d, want 1", got)
	}
	// Stage 1 (Emergency=false) + Stage 2 (Emergency=true, TargetPercent=45) ran first.
	reqs := compactor.requests()
	if len(reqs) < 2 || reqs[0].Emergency || !reqs[1].Emergency || reqs[1].TargetPercent != 45 {
		t.Fatalf("unexpected compaction escalation sequence: %+v", reqs)
	}
	// Exactly one no-tools summarization POST happened.
	mu.Lock()
	defer mu.Unlock()
	if len(seenBodies) != 1 {
		t.Fatalf("expected 1 no-tools POST, got %d", len(seenBodies))
	}
	var payload map[string]any
	if err := json.Unmarshal(seenBodies[0], &payload); err != nil {
		t.Fatalf("unmarshal handoff body: %v", err)
	}
	if rawTools, ok := payload["tools"]; ok && rawTools != nil {
		t.Fatalf("handoff request must omit tools, got %v", rawTools)
	}
}

func TestSubagentLocalDigestFallbackWhenStreamFails(t *testing.T) {
	rs := newRetryServer(t, func(w http.ResponseWriter, r *http.Request) {
		serveStatus(w, http.StatusInternalServerError, "upstream error")
	})
	installCompactor(t, (&countingCompactor{free: false}).compact)

	subSess := session.NewSubagentSession(mustContextClient(t, rs.server.URL, 1000), "", []client.ChatMessage{
		{Role: "user", Content: client.TextContent("task")},
		{Role: "assistant", Content: client.TextContent(strings.Repeat("already analyzed module X ", 260))},
	}, "sys")

	res, err := RunLoop(noRetryCtx(t), subSess, 2, nil, nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("expected local fallback digest without error, got err=%v", err)
	}
	if !subSess.ContextHandedOff() {
		t.Fatal("expected ContextHandedOff()==true on fallback digest")
	}
	if !strings.Contains(res, "## Completed Work") || !strings.Contains(res, "already analyzed module X") {
		t.Fatalf("unexpected fallback digest:\n%s", res)
	}
}

// --- local handoff digest: honest ids, honest provenance --------------------
//
// Two things are load-bearing on the mechanical digest, and both were broken
// live in one session: every id it printed had to be a pointer the parent can
// actually expand (it listed `id=…)"` and a literal `id=%s`, scraped out of
// SOURCE CODE the subagent had merely read, and the parent paid expand calls for
// pointers that never existed), and the parent must never mistake a
// string-concatenation dump for a model's account of the run (one such handoff
// asserted a file was fine; that file had never been compiled).

const (
	// handoffJunkPointerText is that live garbage as it appears inside a tool
	// result: a Go format string from the pointer renderer, plus prose naming
	// expand-id syntax with no [[elided …]] wrapper anywhere near it.
	handoffJunkPointerText = "internal/compaction/pointer_render.go:44:  fmt.Fprintf(&b, \"- id=%s (%s)\\n\", a.id, role)\n" +
		`reading a file is not archiving a record: id=…)", expand id= and id=%s appear in source` + "\n"

	// handoffRealPointer is a pointer the expand tool can actually resolve.
	handoffRealPointer = `see [[elided id=r:1a2b3c4d lines=12-40 tokens=310 "x"]] for the run`
)

// handoffDigestSession builds a subagent session for the digest's pure-content
// tests and installs the process-wide elide store the harvest consults (nil =
// "no store wired", the grammar-only case).
func handoffDigestSession(t *testing.T, store session.ElideStore, msgs ...client.ChatMessage) *session.Session {
	t.Helper()
	installElideStore(t, store)
	return session.NewSubagentSession(mustContextClient(t, "http://127.0.0.1:1", 1000), "", msgs, "sys")
}

// readableElideStore is fakeElideStore plus the read side the harvest asks for —
// the store the expand tool could really answer from.
type readableElideStore struct {
	fakeElideStore
}

func (s *readableElideStore) Get(id string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	text, ok := s.texts[id]
	return text, ok
}

//  1. The exact live garbage is rejected: none of it is a pointer, so none of it
//     may be listed for the parent to expand.
func TestLocalHandoffDigestRejectsLiveJunkPointerIDs(t *testing.T) {
	sess := handoffDigestSession(t, nil,
		client.ChatMessage{Role: "user", Content: client.TextContent("task")},
		client.ChatMessage{Role: "tool", ToolCallID: "c1", Content: client.TextContent(handoffJunkPointerText)},
	)
	d := buildLocalHandoffDigest(sess)
	if strings.Contains(d, "- id=") {
		t.Errorf("junk was listed as an archived record:\n%s", d)
	}
	// Zero archived ids, but the section still appears to carry the drop count:
	// a silent drop would hide a bug in the harvest.
	if !strings.Contains(d, "## Archived Records (recoverable via expand)") {
		t.Errorf("the drop report lost its section:\n%s", d)
	}
	// The two DISTINCT junk tokens are `%s` and `…)"`. `expand id=` with nothing
	// after it names no id at all, so it is not even a candidate.
	if !strings.Contains(d, "Dropped 2 malformed pointer(s) during harvest.") {
		t.Errorf("missing or wrong drop count:\n%s", d)
	}
}

// 2. A well-formed pointer is listed, exactly once, as its id and nothing else.
func TestLocalHandoffDigestListsRealPointerID(t *testing.T) {
	sess := handoffDigestSession(t, nil,
		client.ChatMessage{Role: "user", Content: client.TextContent("task")},
		client.ChatMessage{Role: "assistant", Content: client.TextContent(handoffRealPointer)},
	)
	d := buildLocalHandoffDigest(sess)
	if !strings.Contains(d, "- id=r:1a2b3c4d\n") {
		t.Errorf("a well-formed pointer was not listed:\n%s", d)
	}
	if n := strings.Count(d, "- id="); n != 1 {
		t.Errorf("archived id lines = %d, want 1:\n%s", n, d)
	}
	if strings.Contains(d, "Dropped") {
		t.Errorf("a clean harvest reported a drop count:\n%s", d)
	}
}

// 3. Mixed input: the good id survives verbatim, the junk is dropped AND said.
func TestLocalHandoffDigestKeepsGoodIDAndReportsDroppedJunk(t *testing.T) {
	sess := handoffDigestSession(t, nil,
		client.ChatMessage{Role: "user", Content: client.TextContent("task")},
		client.ChatMessage{Role: "tool", ToolCallID: "c1", Content: client.TextContent(handoffJunkPointerText)},
		client.ChatMessage{Role: "assistant", Content: client.TextContent(handoffRealPointer)},
	)
	d := buildLocalHandoffDigest(sess)
	if !strings.Contains(d, "- id=r:1a2b3c4d\n") {
		t.Errorf("validation removed a well-formed id (it must be removal-only for junk):\n%s", d)
	}
	if strings.Contains(d, "- id=%s") || strings.Contains(d, "- id=…)") {
		t.Errorf("junk survived next to the real id:\n%s", d)
	}
	if !strings.Contains(d, "Dropped 2 malformed pointer(s) during harvest.") {
		t.Errorf("missing drop count:\n%s", d)
	}
}

//  4. A well-formed id the store cannot read back is still a dead pointer: it is
//     dropped, and counted separately from the malformed ones.
func TestLocalHandoffDigestDropsIDsTheStoreCannotReadBack(t *testing.T) {
	store := &readableElideStore{fakeElideStore: fakeElideStore{texts: map[string]string{}}}
	store.Put("r:1a2b3c4d", "the archived original")
	sess := handoffDigestSession(t, store,
		client.ChatMessage{Role: "user", Content: client.TextContent("task")},
		client.ChatMessage{Role: "assistant", Content: client.TextContent(handoffRealPointer + " and " +
			`[[elided id=r:deadbeef lines=1-2 tokens=9 "y"]]`)},
	)
	d := buildLocalHandoffDigest(sess)
	if !strings.Contains(d, "- id=r:1a2b3c4d\n") {
		t.Errorf("an id the store can serve was dropped:\n%s", d)
	}
	if strings.Contains(d, "r:deadbeef") {
		t.Errorf("an id with no stored record was offered to the parent:\n%s", d)
	}
	if !strings.Contains(d, "Dropped 1 pointer(s) absent from the archive store during harvest.") {
		t.Errorf("missing the store-miss drop count:\n%s", d)
	}
}

// 4b. A write-only store (session.ElideStore has no Get) must NEVER veto an id:
//
//	"cannot check" is not "nothing stored".
func TestLocalHandoffDigestKeepsIDsForWriteOnlyStore(t *testing.T) {
	sess := handoffDigestSession(t, &fakeElideStore{texts: map[string]string{}},
		client.ChatMessage{Role: "user", Content: client.TextContent("task")},
		client.ChatMessage{Role: "assistant", Content: client.TextContent(handoffRealPointer)},
	)
	d := buildLocalHandoffDigest(sess)
	if !strings.Contains(d, "- id=r:1a2b3c4d\n") {
		t.Errorf("a store that cannot answer dropped a well-formed id:\n%s", d)
	}
	if strings.Contains(d, "Dropped") {
		t.Errorf("write-only store produced a drop count:\n%s", d)
	}
}

//  5. Provenance: the mechanical digest says so before the parent reads a claim,
//     and the two labels use summarise.go's Authored vocabulary, not a third.
func TestHandoffDigestProvenanceLabel(t *testing.T) {
	sess := handoffDigestSession(t, nil,
		client.ChatMessage{Role: "user", Content: client.TextContent("task")},
	)
	d := buildLocalHandoffDigest(sess)
	if !strings.HasPrefix(d, "Digest authored: local digest") {
		t.Errorf("mechanical digest must OPEN with its provenance, got:\n%s", d)
	}
	if !strings.Contains(handoffProvenanceLine(AuthoredLocal), "local digest") {
		t.Errorf("local label does not use AuthoredLocal: %q", handoffProvenanceLine(AuthoredLocal))
	}
	line := handoffProvenanceLine(AuthoredModel)
	if !strings.Contains(line, "Digest authored: model") {
		t.Errorf("model label does not use AuthoredModel: %q", line)
	}
	if strings.Contains(line, "local") {
		t.Errorf("the two authorships must not share a spelling: %q", line)
	}
}

// 5b. And the model path labels itself too — content only; the one-call-per-run
//
//	guard and the stored transcript are untouched.
func TestStreamedHandoffLabelsModelProvenance(t *testing.T) {
	rs, requests := captureServer(t, func(w http.ResponseWriter, rec recordedRequest) {
		serveHandoffSummary(w)
	})
	installCompactor(t, nil)
	subSess := session.NewSubagentSession(mustContextClient(t, rs.server.URL, 1000), "",
		[]client.ChatMessage{{Role: "user", Content: client.TextContent("analyze codebase")}}, "sys")
	ctx := context.WithValue(noRetryCtx(t), common.OrchestratorIDKey, "sub-1")

	got := performSubagentHandoff(ctx, subSess, nil, 1000, inputBudgetFor(1000))
	if !strings.HasPrefix(got, "Digest authored: model") {
		t.Errorf("streamed handoff lost its provenance label:\n%s", got)
	}
	if !strings.Contains(got, "Inspected auth.go") {
		t.Errorf("the model's own text must still be there:\n%s", got)
	}
	if n := len(requests()); n != 1 {
		t.Errorf("server saw %d POSTs, want 1", n)
	}
}

//  6. Section contract. The four headings handoffPromptText demands of a model are
//     what the orchestrator parses, so both authors must produce the same four:
//     pinned at the prompt's source AND on the mechanical digest, so no future
//     edit can rename the contract on one side only.
func TestHandoffDigestSectionContract(t *testing.T) {
	four := []string{"## Completed Work", "## Files Modified", "## Key Findings", "## Remaining Work & Next Steps"}
	for _, h := range four {
		if !strings.Contains(handoffPromptText, h) {
			t.Errorf("handoffPromptText lost the required section %q", h)
		}
	}
	sess := handoffDigestSession(t, nil,
		client.ChatMessage{Role: "user", Content: client.TextContent("task")},
		client.ChatMessage{Role: "assistant", Content: client.TextContent("wrote the fix"),
			ToolCalls: []client.ToolCall{{ID: "c1", Function: client.FunctionCall{
				Name: "write_file", Arguments: `{"path":"/workspace/internal/executor/executor.go"}`}}}},
		client.ChatMessage{Role: "tool", ToolCallID: "c1", Content: client.TextContent(handoffRealPointer)},
	)
	d := buildLocalHandoffDigest(sess)
	for _, h := range four {
		if !strings.Contains(d, h) {
			t.Errorf("mechanical digest lost the required section %q:\n%s", h, d)
		}
	}
	// The two sections only the mechanical path carries must keep their names too.
	for _, h := range []string{"## Recent Tool Activity", "## Archived Records (recoverable via expand)"} {
		if !strings.Contains(d, h) {
			t.Errorf("mechanical digest lost %q:\n%s", h, d)
		}
	}
	if !strings.Contains(d, "executor.go") {
		t.Errorf("Files Modified does not list the path the harness read off the write call:\n%s", d)
	}
}
