package session

import (
	"testing"

	"late/internal/common"
)

// recordingRecoverySink implements the WHOLE RecoverySink, so this file stops
// compiling if a method is added to the interface without also reaching the two
// implementations the session package owns: the compile-time assertion below and
// noopRecoverySink, which is what every session without a journal holds. That
// coupling is the whole reason this test exists — the noop is invisible at the
// call sites (`sess.RecoverySink().SubagentStalled(...)` must work with no
// journal, no data dir and no recovery import), so the only thing that catches a
// missing no-op is a build.
type recordingRecoverySink struct {
	calls []string
}

func (r *recordingRecoverySink) TurnCommitted(ids []string, historyLen int) {
	r.calls = append(r.calls, "turn")
}
func (r *recordingRecoverySink) ToolResult(string, string, string, error) {
	r.calls = append(r.calls, "tool")
}
func (r *recordingRecoverySink) SubagentStarted(string, string, string) {
	r.calls = append(r.calls, "started")
}
func (r *recordingRecoverySink) SubagentFinished(string, string, string, error) {
	r.calls = append(r.calls, "finished")
}
func (r *recordingRecoverySink) SubagentStalled(childID, agentType, reason string) {
	r.calls = append(r.calls, "stalled:"+childID+"/"+agentType+"/"+reason)
}
func (r *recordingRecoverySink) Todos([]common.TodoItem) { r.calls = append(r.calls, "todos") }

var (
	_ RecoverySink = noopRecoverySink{}
	_ RecoverySink = (*recordingRecoverySink)(nil)
)

// TestRecoverySinkContractPinsEveryMethod walks the interface on a session that
// was never given a journal: the getter must hand out the noop, calling every
// method (the stall record included) must be a silent no-op, and installing or
// removing a sink must not put a nil interface behind the accessor.
func TestRecoverySinkContractPinsEveryMethod(t *testing.T) {
	s := New(nil, "", nil, "", false)

	sink := s.RecoverySink()
	if sink == nil {
		t.Fatal("RecoverySink() = nil on a fresh session; call sites never nil-check it")
	}
	// None of these may panic, and none may change what the session holds.
	sink.TurnCommitted([]string{"call_a"}, 3)
	sink.ToolResult("call_a", "bash", "ok", nil)
	sink.SubagentStarted("child-1", "researcher", "read the suite")
	sink.SubagentFinished("child-1", "researcher", "3 failures", nil)
	sink.SubagentStalled("child-2", "coder", "no sign of life for 15m0s while tool bash")
	sink.SubagentStalled("child-3", "coder", "") // an empty reason is not a panic either
	sink.Todos([]common.TodoItem{{Text: "ship it"}})

	rec := &recordingRecoverySink{}
	s.SetRecoverySink(rec)
	s.RecoverySink().SubagentStalled("child-9", "coder", "quiet 900s while streaming")
	if len(rec.calls) != 1 || rec.calls[0] != "stalled:child-9/coder/quiet 900s while streaming" {
		t.Errorf("the installed sink saw %+v, want exactly the one stall call with its arguments", rec.calls)
	}

	// Removing the sink restores the noop rather than storing nil, so the next
	// child that stalls on a journal-less session still cannot crash.
	s.SetRecoverySink(nil)
	after := s.RecoverySink()
	if after == nil {
		t.Fatal("RecoverySink() = nil after SetRecoverySink(nil)")
	}
	if _, isNoop := after.(noopRecoverySink); !isNoop {
		t.Errorf("RecoverySink() = %T after SetRecoverySink(nil), want noopRecoverySink", after)
	}
	after.SubagentStalled("child-9", "coder", "still nothing to write")
}
