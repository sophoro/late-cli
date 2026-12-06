package session

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"late/internal/client"
	"late/internal/compaction"
	"late/internal/tool"
)

func TestSessionSubagentIdentityAndHandoffFlag(t *testing.T) {
	root := New(nil, "", nil, "sys", true)
	if root.IsSubagent() {
		t.Fatal("root session reported IsSubagent()=true, want false")
	}
	sub := NewSubagentSession(nil, "", nil, "sys")
	if !sub.IsSubagent() {
		t.Fatal("subagent session reported IsSubagent()=false, want true")
	}
	if sub.ContextHandedOff() {
		t.Fatal("fresh subagent reported ContextHandedOff()=true")
	}
	sub.MarkContextHandedOff()
	if !sub.ContextHandedOff() {
		t.Fatal("MarkContextHandedOff() did not set ContextHandedOff()=true")
	}
}

func TestTokenCalibrationRatioAndEstimate(t *testing.T) {
	s := New(nil, "", []client.ChatMessage{
		{Role: "user", Content: client.TextContent(strings.Repeat("hello world ", 80))},
	}, "sys", false)

	if got := s.TokenCalibrationRatio(); got != defaultTokenCalRatio {
		t.Fatalf("initial TokenCalibrationRatio = %v, want %v", got, defaultTokenCalRatio)
	}

	// Ignore tiny estimates (<100) or non-positive actuals.
	s.RecordPromptUsage(500, 50)
	if got := s.TokenCalibrationRatio(); got != defaultTokenCalRatio {
		t.Fatalf("small-estimate RecordPromptUsage changed ratio to %v, want %v", got, defaultTokenCalRatio)
	}

	// Backend reports 1.5x our local estimate: rises rapidly via 0.6 weight.
	s.RecordPromptUsage(1500, 1000)
	wantAfterOne := 0.6*1.5 + 0.4*defaultTokenCalRatio
	if got := s.TokenCalibrationRatio(); got < wantAfterOne-0.01 || got > wantAfterOne+0.01 {
		t.Fatalf("after 1.5x sample ratio = %v, want ~%v", got, wantAfterOne)
	}

	// Approaches maxTokenCalRatio and never exceeds it.
	for i := 0; i < 20; i++ {
		s.RecordPromptUsage(10000, 1000)
	}
	if got := s.TokenCalibrationRatio(); got < maxTokenCalRatio-1e-6 || got > maxTokenCalRatio {
		t.Fatalf("clamped max ratio = %v, want ~%v", got, maxTokenCalRatio)
	}

	est := s.EstimatedTokens()
	cal := s.CalibratedEstimatedTokens()
	if est <= 0 || cal < est*2 {
		t.Fatalf("CalibratedEstimatedTokens=%d, EstimatedTokens=%d, expected ~%.2fx", cal, est, maxTokenCalRatio)
	}
}

func TestStartStreamNoToolsOmitsTools(t *testing.T) {
	bodies := make(chan []byte, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			http.NotFound(w, r)
			return
		}
		b, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		bodies <- b
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n")
		fmt.Fprint(w, "data: [DONE]\n")
	}))
	defer srv.Close()

	c := client.NewClient(client.Config{BaseURL: srv.URL, Model: "test-model"})
	s := NewSubagentSession(c, "", []client.ChatMessage{{Role: "user", Content: client.TextContent("summarize")}}, "sys")
	var todos []tool.Todo
	s.Registry.Register(tool.ListTodosTool{Todos: &todos})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Normal StartStream includes registered tools.
	outCh, errCh := s.StartStream(ctx, nil)
	for range outCh {
	}
	if err := <-errCh; err != nil {
		t.Fatalf("StartStream err: %v", err)
	}
	var withTools map[string]any
	if err := json.Unmarshal(<-bodies, &withTools); err != nil {
		t.Fatalf("unmarshal StartStream body: %v", err)
	}
	if _, ok := withTools["tools"]; !ok {
		t.Fatal("StartStream unexpectedly omitted tools")
	}

	// StartStreamNoTools omits tools even though useTools=true and Registry is non-empty.
	outCh, errCh = s.StartStreamNoTools(ctx, nil)
	for range outCh {
	}
	if err := <-errCh; err != nil {
		t.Fatalf("StartStreamNoTools err: %v", err)
	}
	var noTools map[string]any
	if err := json.Unmarshal(<-bodies, &noTools); err != nil {
		t.Fatalf("unmarshal StartStreamNoTools body: %v", err)
	}
	if rawTools, exists := noTools["tools"]; exists && rawTools != nil {
		t.Fatalf("StartStreamNoTools included tools=%v, want omitted", rawTools)
	}
}

func TestTruncateOversizedToolResultsArchivesAndPreservesUTF8(t *testing.T) {
	store := compaction.NewStore()
	bigUTF8 := strings.Repeat("αβγδε ", 3000)
	s := NewSubagentSession(nil, "", []client.ChatMessage{
		{Role: "user", Content: client.TextContent("check file")},
		{Role: "assistant", ToolCalls: []client.ToolCall{{ID: "call_big", Type: "function", Function: client.FunctionCall{Name: "read_file", Arguments: "{}"}}}},
		{Role: "tool", ToolCallID: "call_big", Content: client.TextContent(bigUTF8)},
	}, "sys")

	before := s.EstimatedTokens()
	rep, err := s.TruncateOversizedToolResults(store, 1500)
	if err != nil {
		t.Fatalf("TruncateOversizedToolResults err = %v", err)
	}
	if rep.TokensSaved <= 0 || rep.ArchiveID == "" {
		t.Fatalf("unexpected report: %+v", rep)
	}
	if after := s.EstimatedTokens(); after >= before || after > 1500 {
		t.Fatalf("post-truncation tokens=%d (before=%d), want <= 1500", after, before)
	}
	msg := s.History[2].Content.Text
	if !utf8.ValidString(msg) {
		t.Fatal("truncated tool result produced invalid UTF-8")
	}
	text, ok := store.Get(rep.ArchiveID)
	if !ok || text != bigUTF8 {
		t.Fatalf("store did not preserve original content for archive id %q", rep.ArchiveID)
	}
}
