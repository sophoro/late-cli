package orchestrator

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"late/internal/client"
	"late/internal/liveness"
	"late/internal/session"
)

// TestLiveness_TrackerlessOrchestratorIsZeroNotPanic: an orchestrator built by
// hand (the way several tests in this package do it) has no tracker. Liveness()
// must answer with the zero Snapshot — "no information" — rather than panic or
// report a stall since 1970, and the stamp sites, which call
// (*liveness.Tracker).Touch on the nil field, must be silent no-ops. Without
// this, adding liveness would turn every pre-existing construction site into a
// crash.
func TestLiveness_TrackerlessOrchestratorIsZeroNotPanic(t *testing.T) {
	o := &BaseOrchestrator{id: "hand-built"}

	if got := o.LivenessTracker(); got != nil {
		t.Fatalf("LivenessTracker() = %p, want nil for a trackerless orchestrator", got)
	}

	snap := o.Liveness()
	if snap != (liveness.Snapshot{}) {
		t.Fatalf("Liveness() = %+v, want the zero Snapshot (unmonitored, not stalled)", snap)
	}
	if !snap.PhaseSince.IsZero() {
		t.Fatalf("PhaseSince = %v, want the zero Time", snap.PhaseSince)
	}

	// The touch path itself, as every stamp site calls it: on the nil field.
	o.liveness.Touch("thinking")
	if got := o.LivenessTracker().Silence(time.Now()); got != 0 {
		t.Fatalf("Silence() on a nil tracker = %v, want 0", got)
	}
}

// TestBaseOrchestrator_LivenessAdvancesAcrossARun: a trackerless read is one
// half of the contract; the other is that a real run actually moves the
// tracker. The tracker is seeded at "thinking" by the constructor, so a run
// that never stamped anything would be indistinguishable from an agent hung
// before its first token — exactly the case a later watchdog must be able to
// tell apart. This also pins the context injection on the Execute path, which
// is how the executor's tool loop and the approval middleware reach the
// tracker.
func TestBaseOrchestrator_LivenessAdvancesAcrossARun(t *testing.T) {
	isolateSessionDir(t)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer ts.Close()

	historyPath := filepath.Join(t.TempDir(), "session.json")
	c := client.NewClient(client.Config{BaseURL: ts.URL})
	sess := session.New(c, historyPath, []client.ChatMessage{
		{Role: "user", Content: client.TextContent("hi")},
	}, "", false)

	o := NewBaseOrchestrator("test-orch", sess, nil, 1)

	tracker := o.LivenessTracker()
	if tracker == nil {
		t.Fatal("LivenessTracker() = nil, want a tracker from NewBaseOrchestrator")
	}
	if before := o.Liveness(); before.Phase != "thinking" {
		t.Fatalf("fresh orchestrator phase = %q, want the seeded %q", before.Phase, "thinking")
	}

	// The retrieval hook runs inside the run with the run's own context, so it
	// is the cheapest observation point for both the injection and the
	// turn-start stamps.
	var ctxTracker *liveness.Tracker
	var phaseInRun string
	o.SetRetrievalHook(func(ctx context.Context) {
		ctxTracker = liveness.FromContext(ctx)
		phaseInRun = ctxTracker.Snapshot(time.Now()).Phase
	})

	if _, err := o.Execute(""); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	if ctxTracker != tracker {
		t.Fatalf("run context carries tracker %p, want the orchestrator's %p", ctxTracker, tracker)
	}
	if phaseInRun != "retrieving" {
		t.Fatalf("phase at the retrieval hook = %q, want %q", phaseInRun, "retrieving")
	}

	after := o.Liveness()
	if after.Phase == "" {
		t.Fatal("phase after a run is empty; the run stamped nothing")
	}
	if after.Phase == "thinking" {
		t.Fatalf("phase stuck at the initial %q after a full turn", after.Phase)
	}
	if after.PhaseSince.IsZero() {
		t.Fatal("PhaseSince is zero after a run, want the instant the last phase began")
	}
	if after.Quiet < 0 {
		t.Fatalf("Quiet = %v after a run, want a non-negative duration", after.Quiet)
	}
}

// TestBaseOrchestrator_LivenessIsStreamingWhileTheStreamIsOpen: the phase a
// stalled child is read in is what a policy classifies, so "streaming" has to
// actually land while deltas are arriving and the turn is still open — held
// open here by a server that stalls after one flushed chunk. This is the phase
// that distinguishes a live-but-slow provider from a tool call in flight.
func TestBaseOrchestrator_LivenessIsStreamingWhileTheStreamIsOpen(t *testing.T) {
	isolateSessionDir(t)

	release, gotReq, ts := newStallTestServer(t, 1)
	// Registered after newStallTestServer's own cleanup, so LIFO order releases
	// the held-open stream before the server is closed — including on the
	// failure paths below, where nobody else would unblock the handler.
	var releaseOnce sync.Once
	releaseStream := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseStream)

	historyPath := filepath.Join(t.TempDir(), "session.json")
	c := client.NewClient(client.Config{BaseURL: ts.URL})
	sess := session.New(c, historyPath, []client.ChatMessage{
		{Role: "user", Content: client.TextContent("goal")},
	}, "", false)

	o := NewBaseOrchestrator("test-orch", sess, nil, 1)

	stop := make(chan struct{})
	drainEvents(o, stop)
	defer close(stop)

	done := make(chan error, 1)
	go func() {
		_, err := o.Execute("")
		done <- err
	}()

	// The server has flushed one content delta and is now blocked, so the
	// phase can only have become "streaming" by the chunk callback running.
	<-gotReq
	deadline := time.Now().Add(5 * time.Second)
	for {
		if phase := o.Liveness().Phase; phase == "streaming" {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("phase while the stream was open = %q, want %q", phase, "streaming")
		}
		time.Sleep(5 * time.Millisecond)
	}

	releaseStream()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Execute() error = %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Execute did not return after the stream was released")
	}
}
