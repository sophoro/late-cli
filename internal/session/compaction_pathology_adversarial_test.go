package session

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"late/internal/client"
	"late/internal/compaction"
)

func advPathologyPayload(msgs []client.ChatMessage, sysPrompt string) []byte {
	out := make([]client.ChatMessage, 0, len(msgs)+1)
	if sysPrompt != "" {
		out = append(out, client.ChatMessage{Role: "system", Content: client.TextContent(sysPrompt)})
	}
	out = append(out, SanitizeForRequest(msgs)...)
	b, _ := json.Marshal(out)
	return b
}

func advAssertToolPairsIntact(t *testing.T, msgs []client.ChatMessage) {
	t.Helper()
	pending := make(map[string]bool)
	for i, m := range msgs {
		switch m.Role {
		case "assistant":
			for _, tc := range m.ToolCalls {
				pending[tc.ID] = true
			}
		case "tool":
			if !pending[m.ToolCallID] {
				t.Fatalf("orphaned tool result %q at index %d", m.ToolCallID, i)
			}
			delete(pending, m.ToolCallID)
		}
	}
	if len(pending) > 0 {
		t.Fatalf("unclosed tool_calls: %v", pending)
	}
}

func TestPathology_10MBToolOutput(t *testing.T) {
	advWithTempSessionDir(t)
	const budget = 32768

	variants := []struct {
		name string
		text string
	}{
		{
			name: "ascii_logs",
			text: strings.Repeat("2026-01-01T00:00:00Z INFO worker processed item 12345 successfully\n", 150000),
		},
		{
			name: "cjk_utf8",
			text: strings.Repeat("エラー発生：コンテキスト圧縮処理の境界チェック失敗テスト文字列\n", 110000),
		},
		{
			name: "dense_nested_json",
			text: `{"entries":[` + strings.Repeat(`{"id":1,"status":"ok","msg":"payload"},`, 260000) + `{"id":999,"end":true}]}`,
		},
	}

	for _, tc := range variants {
		t.Run(tc.name, func(t *testing.T) {
			history := []client.ChatMessage{
				cmpUser("inspect the 10MB output"),
				cmpAssistantWithCalls("running dump", []client.ToolCall{cmpToolCall("tc_10mb")}),
				cmpToolResult("tc_10mb", tc.text),
			}
			s := New(nil, "", history, "sys", false)
			store := NewCompactStore()

			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			start := time.Now()
			_, err := s.CompactContext(ctx, advElideAllScorer(), store, CompactionOptions{
				BypassTripwire: true,
				RewalkFrozen:   true,
			})
			elapsed := time.Since(start)
			t.Logf("variant=%s input_bytes=%d elapsed=%v tokens_after=%d err=%v",
				tc.name, len(tc.text), elapsed, s.EstimatedTokens(), err)

			payload := advPathologyPayload(s.History, s.systemPrompt)
			if !utf8.Valid(payload) {
				t.Fatalf("INV-LLM-04 violated: invalid UTF-8 in serialized payload")
			}
			var decoded []client.ChatMessage
			if jerr := json.Unmarshal(payload, &decoded); jerr != nil {
				t.Fatalf("INV-LLM-04 violated: invalid JSON in serialized payload: %v", jerr)
			}
			advAssertToolPairsIntact(t, decoded)

			if err == nil && s.EstimatedTokens() > budget {
				t.Errorf("INV-LLM-05 violated: post-compaction EstimatedTokens=%d exceeds 32k budget (%d) with nil error",
					s.EstimatedTokens(), budget)
			}
		})
	}
}

func TestPathology_500RapidMicroTurns(t *testing.T) {
	advWithTempSessionDir(t)
	history := make([]client.ChatMessage, 0, 1150)
	for i := 0; i < 500; i++ {
		history = append(history, cmpUser("hi"))
		if i%10 == 0 {
			callID := fmt.Sprintf("call_%d", i)
			history = append(history, cmpAssistantWithCalls("ok", []client.ToolCall{cmpToolCall(callID)}))
			history = append(history, cmpToolResult(callID, "done"))
		} else {
			history = append(history, cmpAssistant("ok"))
		}
	}
	s := New(nil, "", history, "sys", false)
	store := NewCompactStore()

	start := time.Now()
	_, err := s.CompactContext(context.Background(), advElideAllScorer(), store, CompactionOptions{})
	if err != nil {
		t.Fatalf("CompactContext: %v", err)
	}
	rep, err := s.EvictOldestTurns(store, 2000)
	if err != nil {
		t.Fatalf("EvictOldestTurns: %v", err)
	}
	elapsed := time.Since(start)
	t.Logf("500 micro-turns + 50 tool pairs: elapsed=%v evicted=%d tokens_after=%d", elapsed, rep.MessagesEvicted, rep.TokensAfter)
	if elapsed > 10*time.Second {
		t.Fatalf("excessive compaction latency on 500 micro-turns: %v", elapsed)
	}
}

func TestPathology_ZeroAndImpossibleBudget(t *testing.T) {
	advWithTempSessionDir(t)

	for _, budget := range []int{0, -100, 1} {
		history := []client.ChatMessage{
			cmpUser("hello"),
			cmpAssistantWithCalls("running", []client.ToolCall{cmpToolCall("tc_1")}),
			cmpToolResult("tc_1", strings.Repeat("x", 2000)),
		}
		s := New(nil, "", history, strings.Repeat("pinned system prompt ", 200), false)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)

		_, err1 := s.CompactContext(ctx, advElideAllScorer(), NewCompactStore(), CompactionOptions{
			FrozenPercent: 100,
		})
		rep, err2 := s.EvictOldestTurns(NewCompactStore(), budget)
		ctxErr := ctx.Err()
		cancel()
		if ctxErr != nil {
			t.Fatalf("budget=%d timed out / looped: %v", budget, ctxErr)
		}
		_ = err1
		_ = err2
		_ = rep
	}
}

func TestPathology_AdversarialSummarizerMatrix(t *testing.T) {
	advWithTempSessionDir(t)

	t.Run("net_growth_2x_summary", func(t *testing.T) {
		keptPara := strings.Repeat("important context line for task ", 45)
		shortPara := strings.Repeat("z", 90)
		s := New(nil, "", []client.ChatMessage{
			cmpUser("task"),
			cmpAssistantWithCalls("run", []client.ToolCall{cmpToolCall("tc_grow")}),
			cmpToolResult("tc_grow", keptPara+"\n\n"+shortPara),
		}, "sys", false)
		segs := compaction.SegmentSegments(s.History[2].Content.Text, minCompactChars)
		lastText := segs[len(segs)-1].Text
		scorer := advFuncScorer{fn: func(_ context.Context, _ string, items map[string]compaction.Item) (map[string]float64, error) {
			out := make(map[string]float64, len(items))
			for id, it := range items {
				if it.Text == lastText {
					out[id] = 0.0
				} else {
					out[id] = 1.0
				}
			}
			return out, nil
		}}
		rep, err := s.CompactContext(context.Background(), scorer, NewCompactStore(), CompactionOptions{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if rep.MessagesCompacted > 0 && rep.TokensSaved <= 0 {
			t.Errorf("INV-LLM-06: CompactContext compacted %d messages with negative/zero savings (%d)", rep.MessagesCompacted, rep.TokensSaved)
		}
	})

	t.Run("empty_missing_scores", func(t *testing.T) {
		s := New(nil, "", cloneHistory(defaultFixture()), "sys", false)
		before := len(s.History)
		scorer := advFuncScorer{fn: func(_ context.Context, _ string, _ map[string]compaction.Item) (map[string]float64, error) {
			return map[string]float64{}, nil
		}}
		_, err := s.CompactContext(context.Background(), scorer, NewCompactStore(), CompactionOptions{})
		if err != nil {
			t.Fatalf("empty map scorer should fail-open cleanly, got %v", err)
		}
		if len(s.History) != before {
			t.Fatalf("history length changed on empty scores: %d -> %d", before, len(s.History))
		}
	})

	t.Run("http_429_500_bounded", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"rate limited"}`))
		}))
		defer srv.Close()

		dc := compaction.NewDecisionClient(compaction.ResolvedBackend{
			Backend: compaction.Backend{Name: "test", URL: srv.URL, Model: "m"},
		}, "k")
		s := New(nil, "", cloneHistory(defaultFixture()), "sys", false)
		ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
		defer cancel()
		_, err := s.CompactContext(ctx, dc, NewCompactStore(), CompactionOptions{})
		if err == nil {
			t.Log("DecisionClient fail-opened with nil error or ctx timeout")
		}
		if len(s.History) != len(defaultFixture()) {
			t.Fatalf("history wiped on 429")
		}
	})

	t.Run("http_400_context_length_exceeded", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"context_length_exceeded","code":"context_length_exceeded"}}`))
		}))
		defer srv.Close()

		dc := compaction.NewDecisionClient(compaction.ResolvedBackend{
			Backend: compaction.Backend{Name: "test", URL: srv.URL, Model: "m"},
		}, "k")
		s := New(nil, "", cloneHistory(defaultFixture()), "sys", false)
		_, _ = s.CompactContext(context.Background(), dc, NewCompactStore(), CompactionOptions{})
		if hits.Load() > 4 {
			t.Fatalf("expected bounded non-retryable 400 attempts, got %d", hits.Load())
		}
		if len(s.History) != len(defaultFixture()) {
			t.Fatalf("history wiped on 400")
		}
	})

	t.Run("hang_until_ctx_done", func(t *testing.T) {
		observedCancel := make(chan struct{}, 1)
		shutdown := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
				select {
				case observedCancel <- struct{}{}:
				default:
				}
			case <-shutdown:
			}
		}))
		defer srv.Close()
		defer srv.CloseClientConnections()
		defer close(shutdown)

		dc := compaction.NewDecisionClient(compaction.ResolvedBackend{
			Backend: compaction.Backend{Name: "test", URL: srv.URL, Model: "m"},
		}, "k")
		s := New(nil, "", cloneHistory(defaultFixture()), "sys", false)
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		_, _ = s.CompactContext(ctx, dc, NewCompactStore(), CompactionOptions{})
		select {
		case <-observedCancel:
		case <-time.After(1 * time.Second):
			t.Fatal("hanging scorer HTTP request did not observe ctx.Done()")
		}
	})
}

func TestPathology_GCReclamationOfDroppedPayload(t *testing.T) {
	advWithTempSessionDir(t)

	// Build a 50MB multimodal ContentPartImageURL payload in an older turn
	// followed by 2 trailing turns, then evict it (store=nil so store does not
	// retain archive, and ContentPartImageURL skips slow tiktoken-go BPE).
	buildPayload := func() string {
		b := make([]byte, 50*1024*1024)
		for i := range b {
			b[i] = 'A' + byte(i%26)
		}
		return "data:image/png;base64," + string(b)
	}

	s := New(nil, "", []client.ChatMessage{
		cmpUser("start"),
		{
			Role: "user",
			Content: client.MessageContent{
				Parts: []client.ContentPart{
					{Type: client.ContentPartText, Text: "payload"},
					{Type: client.ContentPartImageURL, ImageURL: &client.ImageURL{URL: buildPayload()}},
				},
			},
		},
		cmpUser("turn 2"),
		cmpAssistant("reply 2"),
		cmpUser("turn 3"),
		cmpAssistant("reply 3"),
	}, "sys", false)

	runtime.GC()
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	rep, err := s.EvictOldestTurns(nil, 1000000)
	if err != nil {
		t.Fatalf("EvictOldestTurns: %v", err)
	}
	if rep.MessagesEvicted == 0 {
		t.Fatalf("expected 50MB turn to be evicted")
	}

	runtime.GC()
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)

	t.Logf("HeapAlloc before=%dMB after=%dMB", before.HeapAlloc/(1024*1024), after.HeapAlloc/(1024*1024))
	if before.HeapAlloc > after.HeapAlloc && (before.HeapAlloc-after.HeapAlloc) < 40*1024*1024 {
		t.Fatalf("INV-GO-03: expected >= 40MB HeapAlloc drop after GC, dropped only %d MB",
			(before.HeapAlloc-after.HeapAlloc)/(1024*1024))
	}
	if after.HeapAlloc >= before.HeapAlloc {
		t.Fatalf("INV-GO-03: HeapAlloc did not drop after GC (before=%d, after=%d)", before.HeapAlloc, after.HeapAlloc)
	}
}

func TestPathology_PersistenceCrashAndReload(t *testing.T) {
	advWithTempSessionDir(t)
	dir := t.TempDir()
	historyPath := filepath.Join(dir, "session-crash.json")
	storePath := filepath.Join(dir, "compaction-store.jsonl")

	store, err := compaction.OpenStore(storePath)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	s := New(nil, historyPath, cloneHistory(defaultFixture()), "sys", false)
	if _, err := s.CompactContext(context.Background(), elideFirstScorer(fixtureSegments(t, defaultFixture())), store, CompactionOptions{}); err != nil {
		t.Fatalf("CompactContext: %v", err)
	}

	// Append a torn trailing JSONL line to the store file simulating mid-append crash.
	f, err := os.OpenFile(storePath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"id":"r:torn","text":"half`)
	_ = f.Close()

	// Reopen store and reload history.
	reopenedStore, err := compaction.OpenStore(storePath)
	if err != nil {
		t.Fatalf("reopen store after torn tail: %v", err)
	}
	loadedHist, err := LoadHistoryRecovering(historyPath)
	if err != nil {
		t.Fatalf("LoadHistoryRecovering: %v", err)
	}
	if len(loadedHist) != len(s.History) {
		t.Fatalf("reloaded len=%d, want %d", len(loadedHist), len(s.History))
	}

	// Verify every pointer in reloaded history resolves in reopenedStore.
	for i, msg := range loadedHist {
		for _, line := range strings.Split(msg.Content.Text, "\n") {
			if ptr, ok := compaction.ParsePointer(line); ok {
				if _, exists := reopenedStore.Get(ptr.ID); !exists {
					t.Fatalf("INV-PERSIST-02: pointer %q in reloaded msg %d missing from reopened store", ptr.ID, i)
				}
			}
		}
	}

	// Corrupt history.json should produce .corrupt-* backup and return error.
	corruptPath := filepath.Join(dir, "corrupt.json")
	if err := os.WriteFile(corruptPath, []byte(`[{"role":"user","content":"truncated`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadHistoryRecovering(corruptPath); err == nil {
		t.Fatal("expected error for truncated JSON")
	}
	matches, _ := filepath.Glob(corruptPath + ".corrupt-*")
	if len(matches) != 1 {
		t.Fatalf("expected 1 .corrupt-* backup, got %v", matches)
	}
}

func BenchmarkCompactionPathology(b *testing.B) {
	dir := b.TempDir()
	old := SessionDir
	SessionDir = func() (string, error) { return dir, nil }
	b.Cleanup(func() { SessionDir = old })

	base := make([]client.ChatMessage, 0, 200)
	for i := 0; i < 50; i++ {
		base = append(base, cmpUser("task step"))
		id := fmt.Sprintf("call_%d", i)
		base = append(base, cmpAssistantWithCalls(cmpLongText("a", 3), []client.ToolCall{cmpToolCall(id)}))
		base = append(base, cmpToolResult(id, cmpLongText("b", 3)))
		base = append(base, cmpAssistant("summary"))
	}
	scorer := advElideAllScorer()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s := New(nil, "", cloneHistory(base), "sys", false)
		_, err := s.CompactContext(context.Background(), scorer, NewCompactStore(), CompactionOptions{})
		if err != nil {
			b.Fatal(err)
		}
	}
}
