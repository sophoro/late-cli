package compaction

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"late/internal/common"
)

type advStubScorer struct {
	fn func(ctx context.Context, task string, items map[string]Item) (map[string]float64, error)
}

func (s advStubScorer) ScoreBatch(ctx context.Context, task string, items map[string]Item) (map[string]float64, error) {
	return s.fn(ctx, task, items)
}

// TestAdversarial_PD08 verifies INV-PERSIST-01: when Store.persistLocked fails
// to append a record to disk, CompactToolOutput must not replace content with a
// dangling [[elided ...]] pointer that fails resolution on reopen.
func TestAdversarial_PD08(t *testing.T) {
	dir := t.TempDir()
	blockedParent := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(blockedParent, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := NewStore()
	store.path = filepath.Join(blockedParent, "store.jsonl")

	scorer := advStubScorer{fn: func(_ context.Context, _ string, items map[string]Item) (map[string]float64, error) {
		out := make(map[string]float64, len(items))
		for id := range items {
			out[id] = 0.0
		}
		return out, nil
	}}
	p := newPipelineWithScorer(scorer, nil, 0)
	p.EnableRelocation(store, 0.5)
	p.ApplyGateConfig(GateConfig{KeepThreshold: 0.5, MaxElideFraction: 1.0, MinGateTokens: 1})

	input := strings.Repeat("verbose output line to elide\n\n", 10)
	res, err := p.CompactToolOutput(context.Background(), "bash", input)
	if err != nil {
		t.Fatalf("CompactToolOutput: %v", err)
	}
	if len(res.Elided) > 0 {
		// Reopen store from disk (would fail or be empty since persist failed).
		if _, statErr := os.Stat(store.path); os.IsNotExist(statErr) || statErr != nil {
			t.Fatalf("INV-PERSIST-01 violated (PD-08): Store failed to persist (%v) yet CompactToolOutput emitted %d dangling elided pointers (%s)",
				statErr, len(res.Elided), res.Elided[0].ID)
		}
	}
}

// TestAdversarial_PB01_ToolOutput verifies INV-LLM-06: CompactToolResult must
// not return a compacted payload with more tokens than the original output.
func TestAdversarial_PB01_ToolOutput(t *testing.T) {
	kept := strings.Repeat("essential kept context paragraph ", 30)
	short := strings.Repeat("a", 90) // ~12 tokens < pointer + trailer tokens
	input := kept + "\n\n" + short

	segs := SegmentSegments(input, 0)
	if len(segs) < 2 {
		t.Fatalf("expected >= 2 segments, got %d", len(segs))
	}
	lastID := segs[len(segs)-1].ID

	scorer := advStubScorer{fn: func(_ context.Context, _ string, items map[string]Item) (map[string]float64, error) {
		out := make(map[string]float64, len(items))
		for id := range items {
			if id == lastID {
				out[id] = 0.0
			} else {
				out[id] = 1.0
			}
		}
		return out, nil
	}}
	p := newPipelineWithScorer(scorer, nil, 0)
	p.EnableRelocation(NewStore(), 0.5)
	p.ApplyGateConfig(GateConfig{KeepThreshold: 0.5, MaxElideFraction: 1.0, MinGateTokens: 1})

	out := p.CompactToolResult(context.Background(), "bash", input)
	beforeTok := common.EstimateTokenCount(input)
	afterTok := common.EstimateTokenCount(out)
	if out != input && afterTok >= beforeTok {
		t.Fatalf("INV-LLM-06 violated (PB-01 tool output): CompactToolResult grew tokens from %d to %d", beforeTok, afterTok)
	}
}
