package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"late/internal/client"
	"late/internal/compaction"
	"late/internal/tool"
)

type advFuncScorer struct {
	fn func(ctx context.Context, task string, items map[string]compaction.Item) (map[string]float64, error)
}

func (s advFuncScorer) ScoreBatch(ctx context.Context, task string, items map[string]compaction.Item) (map[string]float64, error) {
	return s.fn(ctx, task, items)
}

func advKeepAllScorer() HistoryScorer {
	return advFuncScorer{fn: func(_ context.Context, _ string, items map[string]compaction.Item) (map[string]float64, error) {
		out := make(map[string]float64, len(items))
		for id := range items {
			out[id] = 1.0
		}
		return out, nil
	}}
}

func advElideAllScorer() HistoryScorer {
	return advFuncScorer{fn: func(_ context.Context, _ string, items map[string]compaction.Item) (map[string]float64, error) {
		out := make(map[string]float64, len(items))
		for id := range items {
			out[id] = 0.0
		}
		return out, nil
	}}
}

func advWithTempSessionDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	old := SessionDir
	SessionDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { SessionDir = old })
	return dir
}

func advCaptureStreamRequest(t *testing.T, s *Session) []client.ChatMessage {
	t.Helper()
	reqCh := make(chan []byte, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read err", http.StatusBadRequest)
			return
		}
		select {
		case reqCh <- body:
		default:
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	c := client.NewClient(client.Config{BaseURL: srv.URL, Model: "test-model"})
	s.SetClient(c)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	outCh, errCh := s.StartStream(ctx, nil)
	for range outCh {
	}
	if err, ok := <-errCh; ok && err != nil {
		t.Fatalf("StartStream error: %v", err)
	}

	var body []byte
	select {
	case body = <-reqCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for captured stream request")
	}
	var payload struct {
		Messages []client.ChatMessage `json:"messages"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("unmarshal request: %v", err)
	}
	return payload.Messages
}

// TestAdversarial_PA01 verifies INV-LLM-05: an oversized tool_result in the
// trailing turn units must not leave history above budget without returning an error.
func TestAdversarial_PA01(t *testing.T) {
	advWithTempSessionDir(t)
	const budget = 32768

	oversized := strings.Repeat("fatal panic at frame 0xdeadbeef\n", 150000) // ~4.8MB
	history := []client.ChatMessage{
		cmpUser("inspect the crash"),
		cmpAssistantWithCalls("expanding output", []client.ToolCall{{
			Index: 0, ID: "call_expand", Type: "function",
			Function: client.FunctionCall{Name: tool.ExpandToolName, Arguments: `{"id":"r:1"}`},
		}}),
		cmpToolResult("call_expand", oversized),
	}
	s := New(nil, "", history, "system prompt", false)
	store := NewCompactStore()

	_, err1 := s.CompactContext(context.Background(), advElideAllScorer(), store, CompactionOptions{
		BypassTripwire:    true,
		RewalkFrozen:      true,
		StripOldReasoning: true,
		ElideOldWriteArgs: true,
	})
	rep, err2 := s.EvictOldestTurns(store, 500000)
	if err1 == nil && err2 == nil && rep.TokensAfter > budget {
		t.Fatalf("INV-LLM-05 violated (PA-01): oversized trailing tool_result left TokensAfter=%d (> budget %d) with nil error", rep.TokensAfter, budget)
	}
}

// TestAdversarial_PA02 verifies INV-LLM-05: EstimatedTokens must reflect
// multimodal image parts and staged retrievedBlock present in the wire payload.
func TestAdversarial_PA02(t *testing.T) {
	imgPayload := "data:image/png;base64," + strings.Repeat("A", 400*1024)
	history := []client.ChatMessage{
		{
			Role: "user",
			Content: client.MessageContent{
				Parts: []client.ContentPart{
					{Type: client.ContentPartText, Text: "describe"},
					{Type: client.ContentPartImageURL, ImageURL: &client.ImageURL{URL: imgPayload}},
				},
			},
		},
	}

	reqCh := make(chan []byte, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			http.NotFound(w, r)
			return
		}
		b, _ := io.ReadAll(r.Body)
		reqCh <- b
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	c := client.NewClient(client.Config{BaseURL: srv.URL, Model: "test-model"})
	s := New(c, "", history, "sys", false)
	s.setRetrievedBlock(strings.Repeat("retrieved context chunk ", 2000))

	est := s.EstimatedTokens()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	outCh, errCh := s.StartStream(ctx, nil)
	for range outCh {
	}
	if err := <-errCh; err != nil {
		t.Fatalf("StartStream: %v", err)
	}
	rawBody := <-reqCh
	wireApproxTokens := len(rawBody) / 4

	if est*10 < wireApproxTokens {
		t.Fatalf("INV-LLM-05 violated (PA-02): EstimatedTokens=%d severely underestimates wire payload (~%d tokens, %d bytes)", est, wireApproxTokens, len(rawBody))
	}
}

// TestAdversarial_PA03 verifies INV-LLM-01: EvictOldestTurns + StartStream
// must not produce consecutive role="user" messages.
func TestAdversarial_PA03(t *testing.T) {
	history := []client.ChatMessage{
		cmpUser(strings.Repeat("first user prompt ", 30)),
		cmpAssistant(strings.Repeat("first assistant reply ", 30)),
		cmpUser(strings.Repeat("second user prompt ", 30)),
		cmpAssistant(strings.Repeat("second assistant reply ", 30)),
		cmpUser("third user prompt"),
		cmpAssistant("third assistant reply"),
	}
	s := New(nil, "", history, "system prompt", false)
	rep, err := s.EvictOldestTurns(NewCompactStore(), 250)
	if err != nil {
		t.Fatalf("EvictOldestTurns: %v", err)
	}
	if rep.MessagesEvicted == 0 {
		t.Fatalf("expected eviction to occur, got %+v", rep)
	}

	msgs := advCaptureStreamRequest(t, s)
	for i := 0; i+1 < len(msgs); i++ {
		if msgs[i].Role == "user" && msgs[i+1].Role == "user" {
			t.Fatalf("INV-LLM-01 violated (PA-03): consecutive role='user' messages at outgoing indices %d and %d (%q, %q)",
				i, i+1, msgs[i].Content.String(), msgs[i+1].Content.String())
		}
	}
}

// TestAdversarial_PA04 verifies INV-LLM-01 & INV-LLM-03: StartStream must not
// append a trailing role="system" message after conversation turns.
func TestAdversarial_PA04(t *testing.T) {
	history := []client.ChatMessage{
		cmpUser("hello"),
		cmpAssistant("hi there"),
	}
	s := New(nil, "", history, "root system prompt", false)
	s.setRetrievedBlock("retrieved snippet from earlier turn")

	msgs := advCaptureStreamRequest(t, s)
	for i := 1; i < len(msgs); i++ {
		if msgs[i].Role == "system" {
			t.Fatalf("INV-LLM-01/INV-LLM-03 violated (PA-04): trailing role='system' message at outgoing index %d of %d", i, len(msgs))
		}
	}
}

// TestAdversarial_PB01 verifies INV-LLM-06: CompactContext must never mutate
// a message when eliding a short segment increases token count (negative savings).
func TestAdversarial_PB01(t *testing.T) {
	advWithTempSessionDir(t)
	keptPara := strings.Repeat("important architectural invariant detail ", 35) // > minCompactChars (1200)
	shortPara := strings.Repeat("a", 90)                                         // >= defaultMinSegChars (80), ~12 tokens (< pointer tokens)
	content := keptPara + "\n\n" + shortPara

	history := []client.ChatMessage{
		cmpUser("check output"),
		cmpAssistantWithCalls("running tool", []client.ToolCall{cmpToolCall("tc_pb01")}),
		cmpToolResult("tc_pb01", content),
	}
	s := New(nil, "", history, "sys", false)
	segs := compaction.SegmentSegments(content, minCompactChars)
	if len(segs) < 2 {
		t.Fatalf("expected >= 2 segments, got %d", len(segs))
	}
	lastSegText := segs[len(segs)-1].Text
	scorer := advFuncScorer{fn: func(_ context.Context, _ string, items map[string]compaction.Item) (map[string]float64, error) {
		out := make(map[string]float64, len(items))
		for id, it := range items {
			if it.Text == lastSegText {
				out[id] = 0.1
			} else {
				out[id] = 1.0
			}
		}
		return out, nil
	}}

	rep, err := s.CompactContext(context.Background(), scorer, NewCompactStore(), CompactionOptions{})
	if err != nil {
		t.Fatalf("CompactContext: %v", err)
	}
	if rep.MessagesCompacted > 0 && rep.TokensSaved <= 0 {
		t.Fatalf("INV-LLM-06 violated (PB-01): CompactContext produced net token growth: MessagesCompacted=%d TokensBefore=%d TokensAfter=%d TokensSaved=%d",
			rep.MessagesCompacted, rep.TokensBefore, rep.TokensAfter, rep.TokensSaved)
	}
}

// TestAdversarial_PD01 verifies INV-PERSIST-01: concurrent PersistHistory and
// CompactContext/EvictOldestTurns must not allow an older snapshot to overwrite compacted history.json.
func TestAdversarial_PD01(t *testing.T) {
	advWithTempSessionDir(t)
	dir := t.TempDir()
	historyPath := filepath.Join(dir, "history.json")

	history := []client.ChatMessage{
		cmpUser(strings.Repeat("stale pre-eviction payload ", 120)),
		cmpAssistant("old reply"),
		cmpUser("turn 2"),
		cmpAssistant("reply 2"),
		cmpUser("turn 3"),
		cmpAssistant("reply 3"),
	}
	s := New(nil, historyPath, history, "", false)
	if err := SaveHistory(historyPath, s.History); err != nil {
		t.Fatalf("seed SaveHistory: %v", err)
	}

	origSave := saveHistoryFn
	defer func() { saveHistoryFn = origSave }()

	firstSaveEntered := make(chan struct{})
	releaseFirstSave := make(chan struct{})
	var saveCalls sync.Mutex
	calls := 0
	saveHistoryFn = func(path string, h []client.ChatMessage) error {
		saveCalls.Lock()
		calls++
		callNum := calls
		saveCalls.Unlock()
		if callNum == 1 {
			close(firstSaveEntered)
			<-releaseFirstSave
		}
		return origSave(path, h)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = s.PersistHistory()
	}()
	<-firstSaveEntered
	go func() {
		defer wg.Done()
		_, _ = s.EvictOldestTurns(NewCompactStore(), 500)
	}()
	// Give EvictOldestTurns time to attempt acquiring persistMu/historyMu while save 1 is in flight.
	time.Sleep(25 * time.Millisecond)
	close(releaseFirstSave)
	wg.Wait()

	loaded, err := LoadHistory(historyPath)
	if err != nil {
		t.Fatalf("LoadHistory: %v", err)
	}
	if len(loaded) != len(s.History) {
		t.Fatalf("INV-PERSIST-01 violated (PD-01): stale PersistHistory overwrote evicted history.json (disk len=%d, mem len=%d)",
			len(loaded), len(s.History))
	}
}

// TestAdversarial_PD02 verifies INV-PERSIST-01: 0-byte history files (possible
// after an unsynced SaveHistory crash) must not be silently treated as valid empty history.
func TestAdversarial_PD02(t *testing.T) {
	dir := t.TempDir()
	zeroPath := filepath.Join(dir, "history.json")
	if err := os.WriteFile(zeroPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	hist, err := LoadHistoryRecovering(zeroPath)
	if err == nil {
		t.Fatalf("INV-PERSIST-01 violated (PD-02): LoadHistoryRecovering silently accepted a 0-byte file as empty history (%d msgs, nil err)", len(hist))
	}
}

// TestAdversarial_PD03 verifies INV-PERSIST-02: EvictOldestTurns must keep
// persisted CompactionHighWater <= len(History) when metadata persistence fails.
func TestAdversarial_PD03(t *testing.T) {
	sessionDir := advWithTempSessionDir(t)
	histDir := t.TempDir()
	historyPath := filepath.Join(histDir, "sess-pd03.json")

	history := make([]client.ChatMessage, 0, 10)
	for i := 0; i < 5; i++ {
		history = append(history, cmpUser(strings.Repeat("user prompt ", 25)))
		history = append(history, cmpAssistant(strings.Repeat("assistant reply ", 25)))
	}
	s := New(nil, historyPath, history, "sys", false)
	if err := SaveHistory(historyPath, s.History); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateCompactionHighWater(8); err != nil {
		t.Fatal(err)
	}

	// Simulate metadata write failure during EvictOldestTurns (e.g. ENOTDIR / crash between history and meta writes).
	blockedDir := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blockedDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	SessionDir = func() (string, error) { return blockedDir, nil }
	_, _ = s.EvictOldestTurns(NewCompactStore(), 500)

	// Restore original sessionDir (still holding old CompactionHighWater=8 on disk!) and reload.
	SessionDir = func() (string, error) { return sessionDir, nil }
	reloadedHist, err := LoadHistory(historyPath)
	if err != nil {
		t.Fatalf("LoadHistory: %v", err)
	}
	meta, err := LoadSessionMeta("sess-pd03")
	if err != nil || meta == nil {
		t.Fatalf("LoadSessionMeta: (%v, %v)", meta, err)
	}

	reloaded := New(nil, historyPath, reloadedHist, "sys", false)
	reloaded.SetCompactionHighWater(meta.CompactionHighWater)
	_, err = reloaded.CompactContext(context.Background(), advKeepAllScorer(), NewCompactStore(), CompactionOptions{})
	if errors.Is(err, ErrFrozenPrefix) {
		t.Fatalf("INV-PERSIST-02 violated (PD-03): reloaded session failed CompactContext with ErrFrozenPrefix (meta.CompactionHighWater=%d, len(History)=%d): %v",
			meta.CompactionHighWater, len(reloadedHist), err)
	}
}

// TestAdversarial_PD05_PopLastUserMessage verifies INV-GO-03: PopLastUserMessage
// must release dropped payload references for GC instead of retaining them in slice capacity.
func TestAdversarial_PD05_PopLastUserMessage(t *testing.T) {
	s := New(nil, "", []client.ChatMessage{
		cmpUser("first"),
		cmpAssistant("reply"),
		cmpUser(strings.Repeat("X", 50*1024*1024)),
	}, "", false)

	popped, err := s.PopLastUserMessage()
	if err != nil || !popped {
		t.Fatalf("PopLastUserMessage = (%v, %v), want (true, nil)", popped, err)
	}
	full := s.History[:cap(s.History)]
	if len(full) > len(s.History) && len(full[len(s.History)].Content.Text) > 0 {
		t.Fatalf("INV-GO-03 violated (PD-05): PopLastUserMessage left %d-byte dropped payload pinned in s.History backing array capacity",
			len(full[len(s.History)].Content.Text))
	}
}

// TestAdversarial_PD06 verifies INV-PERSIST-02 / INV-GO-04: StartNewConversation
// and UpdateSessionMetadata must be race-free against concurrent PersistHistory/AddUserMessage.
func TestAdversarial_PD06(t *testing.T) {
	advWithTempSessionDir(t)
	histDir := t.TempDir()
	s := New(nil, filepath.Join(histDir, "init.json"), []client.ChatMessage{
		cmpUser("initial message"),
		cmpAssistant("initial reply"),
	}, "sys", false)

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_ = s.PersistHistory()
			_ = s.UpdateSessionMetadata()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			_ = s.AddUserMessage(fmt.Sprintf("msg %d", i))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			_ = s.StartNewConversation()
		}
	}()
	wg.Wait()
}
