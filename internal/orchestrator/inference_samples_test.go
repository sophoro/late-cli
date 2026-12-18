package orchestrator

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"late/internal/client"
	"late/internal/session"
)

// inferenceSampler mirrors the consumer-side interface the TUI declares (it
// type-asserts for it, following historyGenFor). Declaring it HERE, in a test,
// pins the exported signature without making the production package define or
// depend on the interface: if the method's name or return type drifts, this
// assertion stops compiling.
type inferenceSampler interface {
	InferenceSamples() []client.Sample
}

func TestInferenceSamples_SatisfiesTheConsumerInterface(t *testing.T) {
	var o any = NewBaseOrchestrator("orch", nil, nil, 0)
	if _, ok := o.(inferenceSampler); !ok {
		t.Fatal("*BaseOrchestrator no longer satisfies InferenceSamples() []client.Sample")
	}
}

// TestInferenceSamples_NilDegradesToNoData pins the degradation contract: a
// hand-built orchestrator with no session, and a session with no client, both
// return nil rather than panicking — mock orchestrators and partially wired
// sessions are the normal case in the TUI's tests.
func TestInferenceSamples_NilDegradesToNoData(t *testing.T) {
	noSession := NewBaseOrchestrator("no-session", nil, nil, 0)
	if got := noSession.InferenceSamples(); got != nil {
		t.Errorf("sessionless orchestrator returned %d samples, want nil", len(got))
	}

	noClient := NewBaseOrchestrator("no-client", session.New(nil, "", nil, "", false), nil, 0)
	if got := noClient.InferenceSamples(); got != nil {
		t.Errorf("clientless session returned %d samples, want nil", len(got))
	}
}

// TestInferenceSamples_DelegatesToTheSessionsClient pins the whole chain
// end-to-end: a stream started through the session lands in the samples the
// orchestrator exposes, carrying the session's request tag. A shared client is
// the point — the ring therefore reports every request made through it,
// orchestrator and children alike, which is the traffic mix /cache has to show.
func TestInferenceSamples_DelegatesToTheSessionsClient(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	c := client.NewClient(client.Config{BaseURL: srv.URL})
	sess := session.New(c, "", nil, "", false)
	o := NewBaseOrchestrator("orch", sess, nil, 0)

	if got := o.InferenceSamples(); got != nil {
		t.Fatalf("a client with no completed requests returned %d samples, want nil", len(got))
	}

	out, errCh := sess.StartStream(context.Background(), nil)
	for range out {
	}
	for range errCh {
	}

	samples := o.InferenceSamples()
	if len(samples) != 1 {
		t.Fatalf("got %d samples after one streamed turn, want 1: %+v", len(samples), samples)
	}
	if samples[0].Tag != session.RequestTagOrchestrator {
		t.Errorf("sample Tag = %q, want %q", samples[0].Tag, session.RequestTagOrchestrator)
	}
	if samples[0].Seq != 1 {
		t.Errorf("sample Seq = %d, want 1", samples[0].Seq)
	}
	// The accessor reads the client the session actually holds, so a later
	// SetClient cannot leave it pointing at a stale ring.
	if o.Session().Client() != c {
		t.Fatal("the session does not hold the client under test")
	}
}
