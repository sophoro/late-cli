package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"late/internal/client"
	"late/internal/compaction"
	"late/internal/session"
)

type advOrchScorer struct {
	fn func(ctx context.Context, task string, items map[string]compaction.Item) (map[string]float64, error)
}

func (s advOrchScorer) ScoreBatch(ctx context.Context, task string, items map[string]compaction.Item) (map[string]float64, error) {
	return s.fn(ctx, task, items)
}

func advWithTempSessionDir(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	old := session.SessionDir
	session.SessionDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { session.SessionDir = old })
}

func advOrchHistory(n int) []client.ChatMessage {
	msgs := make([]client.ChatMessage, 0, n)
	for i := 0; i < n; i++ {
		if i%2 == 0 {
			msgs = append(msgs, client.ChatMessage{Role: "user", Content: client.TextContent(fmt.Sprintf("user prompt %d", i))})
		} else {
			msgs = append(msgs, client.ChatMessage{
				Role:      "assistant",
				Content:   client.TextContent(strings.Repeat(fmt.Sprintf("detail %d ", i), 200)),
				ToolCalls: []client.ToolCall{{Index: 0, ID: fmt.Sprintf("call_%d", i), Type: "function", Function: client.FunctionCall{Name: "dump", Arguments: `{}`}}},
			})
		}
	}
	return msgs
}

// TestAdversarial_PC01 verifies INV-TEA-01 / INV-GO-04: BaseOrchestrator.History()
// must not data-race against concurrent Session.CompactContext mutations.
func TestAdversarial_PC01(t *testing.T) {
	advWithTempSessionDir(t)
	sess := session.New(nil, "", advOrchHistory(8), "sys", false)
	o := NewBaseOrchestrator("test-pc01", sess, nil, 10)

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	scorer := advOrchScorer{fn: func(_ context.Context, _ string, items map[string]compaction.Item) (map[string]float64, error) {
		once.Do(func() { close(entered) })
		<-release
		out := make(map[string]float64, len(items))
		for id := range items {
			out[id] = 0.0
		}
		return out, nil
	}}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = sess.CompactContext(context.Background(), scorer, session.NewCompactStore(), session.CompactionOptions{})
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("timed out waiting for ScoreBatch entry in TestAdversarial_PC01")
	}
	go func() {
		defer wg.Done()
		for k := 0; k < 20; k++ {
			h := o.History()
			for _, m := range h {
				_ = len(m.Content.Text)
				_ = len(m.ToolCalls)
			}
			time.Sleep(time.Millisecond)
		}
	}()
	time.Sleep(10 * time.Millisecond)
	close(release)
	wg.Wait()
}

// TestAdversarial_PC03 verifies INV-TEA-02 / INV-PERSIST-03: Rewind during an
// in-flight CompactContext must neither resurrect rewound messages on CacheEconomics
// decline nor advance CompactionHighWater past len(History) causing ErrFrozenPrefix.
func TestAdversarial_PC03(t *testing.T) {
	advWithTempSessionDir(t)

	t.Run("economics_decline_resurrection", func(t *testing.T) {
		sess := session.New(nil, "", advOrchHistory(6), "sys", false)
		o := NewBaseOrchestrator("test-pc03a", sess, nil, 10)

		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		scorer := advOrchScorer{fn: func(_ context.Context, _ string, items map[string]compaction.Item) (map[string]float64, error) {
			once.Do(func() { close(entered) })
			<-release
			out := make(map[string]float64, len(items))
			for id := range items {
				// Tiny elide on one segment won't pay back cache write cost.
				out[id] = 0.0
			}
			return out, nil
		}}

		done := make(chan error, 1)
		go func() {
			_, err := sess.CompactContext(context.Background(), scorer, session.NewCompactStore(), session.CompactionOptions{
				Economics: &compaction.CacheEconomics{
					PriceInput:        3.0,
					PriceCacheRead:    0.3,
					PriceCacheWrite:   300.0, // force decline
					ExpectedTurns:     2,
					MinRemainingTurns: 1,
					PressurePercent:   99,
				},
				CurrentTurn:         1,
				ContextUsagePercent: 10,
			})
			done <- err
		}()
		<-entered
		if err := o.Rewind(2); err != nil {
			t.Fatalf("Rewind(2): %v", err)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("CompactContext: %v", err)
		}
		if got := len(o.History()); got != 2 {
			t.Fatalf("INV-TEA-02 violated (PC-03): CacheEconomics rollback resurrected rewound messages: len(History)=%d, want 2", got)
		}
	})

	t.Run("highwater_poison_err_frozen_prefix", func(t *testing.T) {
		sess := session.New(nil, "", advOrchHistory(8), "sys", false)
		o := NewBaseOrchestrator("test-pc03b", sess, nil, 10)

		entered := make(chan struct{})
		release := make(chan struct{})
		var once sync.Once
		scorer := advOrchScorer{fn: func(_ context.Context, _ string, items map[string]compaction.Item) (map[string]float64, error) {
			once.Do(func() { close(entered) })
			<-release
			out := make(map[string]float64, len(items))
			for id := range items {
				out[id] = 0.0
			}
			return out, nil
		}}

		done := make(chan error, 1)
		go func() {
			_, err := sess.CompactContext(context.Background(), scorer, session.NewCompactStore(), session.CompactionOptions{})
			done <- err
		}()
		<-entered
		if err := o.Rewind(2); err != nil {
			t.Fatalf("Rewind(2): %v", err)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("CompactContext: %v", err)
		}
		_, err := sess.CompactContext(context.Background(), advOrchScorer{fn: func(_ context.Context, _ string, items map[string]compaction.Item) (map[string]float64, error) {
			return map[string]float64{}, nil
		}}, session.NewCompactStore(), session.CompactionOptions{})
		if errors.Is(err, session.ErrFrozenPrefix) {
			t.Fatalf("INV-TEA-02 violated (PC-03): Rewind during CompactContext left CompactionHighWater=%d > len(History)=%d: %v",
				sess.CompactionHighWater(), len(sess.History), err)
		}
	})
}

// TestAdversarial_PD04 verifies INV-PERSIST-03 / INV-GO-04: BaseOrchestrator.Rewind
// must synchronize with Session.historyMu / historyGen against concurrent mutators.
func TestAdversarial_PD04(t *testing.T) {
	advWithTempSessionDir(t)
	histPath := filepath.Join(t.TempDir(), "pd04.json")
	sess := session.New(nil, histPath, advOrchHistory(6), "sys", false)
	o := NewBaseOrchestrator("test-pd04", sess, nil, 10)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			_ = sess.AddUserMessage(fmt.Sprintf("concurrent msg %d", i))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			_ = o.Rewind(1)
			time.Sleep(time.Millisecond)
		}
	}()
	wg.Wait()
}

// TestAdversarial_PD05 verifies INV-GO-03: BaseOrchestrator.Rewind must release
// dropped multi-MB payloads from the History backing array for GC reclamation.
func TestAdversarial_PD05(t *testing.T) {
	advWithTempSessionDir(t)
	big := make([]byte, 50*1024*1024)
	for i := range big {
		big[i] = 'Z'
	}
	history := []client.ChatMessage{
		{Role: "user", Content: client.TextContent("keep")},
		{Role: "tool", ToolCallID: "tc_big", Content: client.TextContent(string(big))},
	}
	big = nil

	sess := session.New(nil, "", history, "", false)
	o := NewBaseOrchestrator("test-pd05", sess, nil, 10)

	runtime.GC()
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	if err := o.Rewind(1); err != nil {
		t.Fatalf("Rewind(1): %v", err)
	}
	full := sess.History[:cap(sess.History)]
	if len(full) > 1 && len(full[1].Content.Text) > 0 {
		t.Fatalf("INV-GO-03 violated (PD-05): BaseOrchestrator.Rewind left %d-byte dropped payload pinned in backing array", len(full[1].Content.Text))
	}

	runtime.GC()
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	if before.HeapAlloc > after.HeapAlloc && (before.HeapAlloc-after.HeapAlloc) < 40*1024*1024 {
		t.Fatalf("INV-GO-03 violated (PD-05): HeapAlloc dropped only %d MB after Rewind+GC",
			(before.HeapAlloc-after.HeapAlloc)/(1024*1024))
	}
}
