package session

import (
	"sync"
	"testing"
)

// TestRequestTag_Defaults pins the constructor defaults: a root session is
// "orchestrator" and a child session is "subagent", which is what lets the
// client's inference-sample ring tell the two apart without any caller having
// to remember to label anything.
func TestRequestTag_Defaults(t *testing.T) {
	root := New(nil, "", nil, "sp", true)
	if got := root.RequestTag(); got != RequestTagOrchestrator {
		t.Errorf("root RequestTag() = %q, want %q", got, RequestTagOrchestrator)
	}
	if RequestTagOrchestrator != "orchestrator" {
		t.Errorf("RequestTagOrchestrator = %q, want %q", RequestTagOrchestrator, "orchestrator")
	}
	if RequestTagSubagent != "subagent" {
		t.Errorf("RequestTagSubagent = %q, want %q", RequestTagSubagent, "subagent")
	}

	child := NewSubagentSession(nil, "", nil, "sp")
	if got := child.RequestTag(); got != RequestTagSubagent {
		t.Errorf("subagent RequestTag() = %q, want %q", got, RequestTagSubagent)
	}
	// A child must not disturb the root's tag: both are constructed against
	// the same (nil) client in the real wiring too.
	if got := root.RequestTag(); got != RequestTagOrchestrator {
		t.Errorf("root RequestTag() after building a child = %q, want %q", got, RequestTagOrchestrator)
	}
}

// TestRequestTag_SetRequestTagRoundTrip pins the setter the agent package uses
// to refine a child's label to "subagent:<agentType>".
func TestRequestTag_SetRequestTagRoundTrip(t *testing.T) {
	child := NewSubagentSession(nil, "", nil, "sp")
	child.SetRequestTag(RequestTagSubagent + ":" + "coder")
	if got := child.RequestTag(); got != "subagent:coder" {
		t.Errorf("RequestTag() = %q, want %q", got, "subagent:coder")
	}

	// Passing "" clears it (an unlabelled request), and does not resurrect the
	// constructor default.
	child.SetRequestTag("")
	if got := child.RequestTag(); got != "" {
		t.Errorf("RequestTag() after clearing = %q, want %q", got, "")
	}

	// Re-setting works, so a session moved to another role stays relabelable.
	child.SetRequestTag(RequestTagOrchestrator)
	if got := child.RequestTag(); got != RequestTagOrchestrator {
		t.Errorf("RequestTag() = %q, want %q", got, RequestTagOrchestrator)
	}
}

// TestRequestTag_NilReceiverSafe pins that both accessors tolerate a nil
// session: consumers reach the tag through optional paths where a missing
// session must mean "unlabelled", never a panic.
func TestRequestTag_NilReceiverSafe(t *testing.T) {
	var s *Session
	if got := s.RequestTag(); got != "" {
		t.Errorf("nil RequestTag() = %q, want %q", got, "")
	}
	s.SetRequestTag("orchestrator") // must not panic
}

// TestRequestTag_ConcurrentAccess exercises the dedicated requestTagMu under
// -race: the getter runs on the stream-request path while a relabel happens
// elsewhere, and neither may race the other or the client's own lock.
func TestRequestTag_ConcurrentAccess(t *testing.T) {
	s := New(nil, "", nil, "sp", true)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_ = s.RequestTag()
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				s.SetRequestTag(RequestTagSubagent)
			}
		}()
	}
	wg.Wait()
}
