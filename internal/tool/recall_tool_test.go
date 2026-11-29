package tool

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

type fakeRecallBackend struct {
	gotQuery, gotName, gotType, gotRole, gotTask string
	out                                          string
	err                                          error
}

func (f *fakeRecallBackend) RecallForAgent(_ context.Context, query, name, typ, role, task string) (string, error) {
	f.gotQuery, f.gotName, f.gotType, f.gotRole, f.gotTask = query, name, typ, role, task
	return f.out, f.err
}

func TestRecallToolExecute(t *testing.T) {
	be := &fakeRecallBackend{out: "[[record id=r:1 …]]\nverbatim text"}
	tl := &RecallTool{Backend: be, Task: func() string { return "fix the date bugs" }}
	res, err := tl.Execute(context.Background(), json.RawMessage(`{"query":"traceback","name":"dates.py","type":"error","role":"evidence"}`))
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res != be.out {
		t.Errorf("result = %q, want the rendered hits verbatim", res)
	}
	if be.gotQuery != "traceback" || be.gotName != "dates.py" || be.gotType != "error" || be.gotRole != "evidence" {
		t.Errorf("params = %+v", be)
	}
	if be.gotTask != "fix the date bugs" {
		t.Errorf("task = %q, want the Task closure value", be.gotTask)
	}

	if _, err := (&RecallTool{}).Execute(context.Background(), json.RawMessage(`{"query":"x"}`)); err == nil {
		t.Error("no backend must error")
	}
	if _, err := tl.Execute(context.Background(), json.RawMessage(`{"query":"  "}`)); err == nil {
		t.Error("blank query must error")
	}
	if _, err := tl.Execute(context.Background(), json.RawMessage(`{"query":"x","type":"novel"}`)); err == nil {
		t.Error("unknown type must error")
	}
	if _, err := tl.Execute(context.Background(), json.RawMessage(`{"query":"x","role":"protagonist"}`)); err == nil {
		t.Error("unknown role must error")
	}
	// "all" is an accepted type alias meaning no type filter.
	if _, err := tl.Execute(context.Background(), json.RawMessage(`{"query":"x","type":"all"}`)); err != nil {
		t.Errorf(`type "all": %v`, err)
	}
	if be.gotType != "" {
		t.Errorf(`type "all" must reach the backend as "" (no filter), got %q`, be.gotType)
	}
	if !strings.Contains(tl.CallString(json.RawMessage(`{"query":"the failing build"}`)), "the failing build") {
		t.Error("CallString must name the query")
	}
}
