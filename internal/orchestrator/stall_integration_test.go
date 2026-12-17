package orchestrator

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"late/internal/client"
	"late/internal/session"
	"late/internal/stall"
)

// *BaseOrchestrator is what the watchdog is actually handed in production: the
// real child, with its real provider request behind it. The fake Child in
// internal/stall/watchdog_test.go can prove Run's control flow; it cannot prove
// that Cancel() aborts a provider request, because there is no request in a
// fake. That gap is what these two tests close, and the compile-time assertion
// is the cheap half of the contract — if BaseOrchestrator ever loses one of the
// four methods, this package should stop building rather than lose the wiring.
var _ stall.Child = (*BaseOrchestrator)(nil)

// sseDelta renders one OpenAI-style content delta in the shape internal/client's
// streaming tests use, so the chunk parses and reaches the per-delta callback —
// which is what stamps the "streaming" phase the policy then classifies.
func sseDelta(text string) string {
	return fmt.Sprintf("data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"choices\":[{\"index\":0,\"delta\":{\"content\":%q},\"finish_reason\":\"\"}]}\n\n", text)
}

// sseDone is the OpenAI end-of-stream sentinel.
const sseDone = "data: [DONE]\n\n"

// TestStallRun_SilentProviderIsStoppedNotHung is the end-to-end proof of the
// fix: a provider that accepts the request, flushes one delta, and then sends
// nothing else — while holding the connection open — used to hang Execute
// forever, and with it the parent's turn. Driven through stall.Run with a 300ms
// model-silence ceiling, the call must RETURN.
//
// The last assertion carries the real weight, because Run returning on its own
// is only half a fix: the child must actually be stopped, not merely stopped
// being watched. The handler reports its own request-context cancellation, so
// the test distinguishes "the abort reached the provider request" from
// "abandoned the wait and leaked a live request plus a goroutine parked on the
// body read".
func TestStallRun_SilentProviderIsStoppedNotHung(t *testing.T) {
	isolateSessionDir(t)

	release := make(chan struct{})
	cancelSeen := make(chan struct{}, 1)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Backend discovery probes /props and /models before the chat request.
		// Answering those at once keeps the only slow thing in this test the
		// deliberately silent stream.
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		// The chat request carries a JSON body, and a handler that never reads
		// it leaves the server unable to conclude the exchange: net/http then
		// does not cancel r.Context() when the client hangs up, so the
		// assertion below would measure the server's request-body bookkeeping
		// instead of the abort. Draining is what any real provider does before
		// it starts streaming.
		_, _ = io.Copy(io.Discard, r.Body)

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(sseDelta("hello")))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		// Not one further byte, and the handler does not return while the test
		// is running: the connection stays open, the stream is unfinished, and
		// the client sits in scanner.Scan(). The only way this turn ends is
		// Cancel().
		select {
		case <-r.Context().Done():
			select {
			case cancelSeen <- struct{}{}:
			default:
			}
		case <-release:
		}
		<-release
	}))
	t.Cleanup(ts.Close)
	// Registered after ts.Close so that LIFO order releases the blocked handler
	// BEFORE Close waits for outstanding requests — including on the failure
	// paths below, where nobody else would unblock it and the test would die on
	// the package timeout instead of reporting a result.
	var releaseOnce sync.Once
	releaseStream := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseStream)

	historyPath := filepath.Join(t.TempDir(), "session.json")
	c := client.NewClient(client.Config{BaseURL: ts.URL})
	sess := session.New(c, historyPath, []client.ChatMessage{
		{Role: "user", Content: client.TextContent("hi")},
	}, "", false)
	o := NewBaseOrchestrator("test-orch", sess, nil, 1)

	done := make(chan stall.Result, 1)
	go func() {
		done <- stall.Run(context.Background(), o,
			stall.Policy{ModelStop: 300 * time.Millisecond, Now: time.Now},
			20*time.Millisecond, 2*time.Second, nil, nil)
	}()

	// 5s against a 300ms ceiling on a 20ms tick: the margin absorbs a loaded
	// -race machine, and there is no sleep — the test proceeds the instant Run
	// returns.
	var res stall.Result
	select {
	case res = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stall.Run did not return within 5s: a provider that stops sending bytes still hangs the caller")
	}

	// Cancel() worked, so the child came back inside the 2s grace window.
	// Abandoned is the lossy path — Run walking away from a child that would not
	// unwind — and a different bug than the one under test.
	if res.Abandoned {
		t.Fatalf("Run abandoned the wedged child instead of stopping it: %+v", res)
	}
	if !res.Stopped {
		t.Fatalf("Result.Stopped = false, want true: the watchdog must report that it cancelled; res = %+v", res)
	}
	if !res.Stalled {
		t.Fatalf("Result.Stalled = false, want true: a model-silence stop is a stall, not a user stop; res = %+v", res)
	}
	if res.Quiet < 300*time.Millisecond {
		t.Fatalf("Result.Quiet = %v, want at least the 300ms ModelStop threshold; res = %+v", res.Quiet, res)
	}
	if strings.HasPrefix(res.Phase, "tool") {
		t.Fatalf("Result.Phase = %q, want a model phase: a tool phase would mean the child was stopped on the model's clock while a tool was in flight", res.Phase)
	}
	if res.Phase != "thinking" && res.Phase != "streaming" {
		t.Fatalf("Result.Phase = %q, want %q or %q (the flushed delta must have moved the tracker off the seeded phase); res = %+v",
			res.Phase, "streaming", "thinking", res)
	}

	// The stop has to reach the provider request, not just the wait for it.
	select {
	case <-cancelSeen:
	case <-time.After(2 * time.Second):
		t.Fatalf("the provider request was never cancelled, so the child was dropped rather than stopped; res = %+v", res)
	}
}

// TestStallRun_CompleteStreamIsNeverReportedAsStalled is the other half of the
// claim. Without it, a watchdog that cancelled everything would leave the test
// above green and the suite meaningless: the only way to tell "silent providers
// get recovered" apart from "children get killed on a timer" is to run the same
// policy against a provider that answers normally and show it is untouched.
func TestStallRun_CompleteStreamIsNeverReportedAsStalled(t *testing.T) {
	isolateSessionDir(t)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		f, _ := w.(http.Flusher)
		for _, delta := range []string{"all", " right"} {
			_, _ = w.Write([]byte(sseDelta(delta)))
			if f != nil {
				f.Flush()
			}
		}
		_, _ = w.Write([]byte(sseDone))
		if f != nil {
			f.Flush()
		}
	}))
	t.Cleanup(ts.Close)

	historyPath := filepath.Join(t.TempDir(), "session.json")
	c := client.NewClient(client.Config{BaseURL: ts.URL})
	sess := session.New(c, historyPath, []client.ChatMessage{
		{Role: "user", Content: client.TextContent("hi")},
	}, "", false)
	o := NewBaseOrchestrator("test-orch", sess, nil, 1)

	res := stall.Run(context.Background(), o,
		stall.Policy{ModelStop: 300 * time.Millisecond, Now: time.Now},
		20*time.Millisecond, 2*time.Second, nil, nil)

	if res.Stopped || res.Stalled || res.Abandoned {
		t.Fatalf("a completed turn was reported as intervened: stopped=%t stalled=%t abandoned=%t; res = %+v",
			res.Stopped, res.Stalled, res.Abandoned, res)
	}
	if res.Err != nil {
		t.Fatalf("Run reported an error for a clean turn: %v (res = %+v)", res.Err, res)
	}
	if res.Output == "" {
		t.Fatalf("Result.Output is empty, want the streamed reply; res = %+v", res)
	}
}
