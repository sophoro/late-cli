package compaction

// Per-source threshold overrides (P2): GateConfig.Thresholds keys
// "tool:<name>" and "tool:<name>/<kind>", most specific first, protected
// kinds still checked FIRST (reference pipeline.threshold_for is consulted
// only after the protected-kind branch), and the history walk untouched.

import (
	"context"
	"strings"
	"testing"
)

func TestResolvedGateFloorPerSource(t *testing.T) {
	g := resolvedGate{
		cfg: GateConfig{
			KeepThreshold:      0.35,
			InjectionThreshold: DefaultInjectionThreshold,
			ProtectedKinds:     map[SegmentKind]float64{KindStacktrace: 0.05},
			Thresholds: map[string]float64{
				"tool:Bash":           0.6,
				"tool:Bash/json":      0.1,
				"tool:activate_skill": 0.99,
			},
		},
		keep: 0.35,
	}
	if got := g.floor("tool:Bash", KindText); got != 0.6 {
		t.Errorf("floor(Bash,text) = %v, want the tool override 0.6", got)
	}
	if got := g.floor("tool:Bash", KindJSON); got != 0.1 {
		t.Errorf("floor(Bash,json) = %v, want the tool:kind override 0.1", got)
	}
	if got := g.floor("tool:Read", KindText); got != 0.35 {
		t.Errorf("floor(Read,text) = %v, want the global keep 0.35", got)
	}
	// Protected kinds win over per-source overrides (reference pipeline.py
	// admit: protected_floor first, threshold_for only otherwise).
	if got := g.floor("tool:Bash", KindStacktrace); got != 0.05 {
		t.Errorf("floor(Bash,stacktrace) = %v, want the protected floor 0.05", got)
	}
	// No thresholds at all: keep everywhere.
	bare := resolvedGate{cfg: GateConfig{}, keep: 0.4}
	if got := bare.floor("tool:Bash", KindText); got != 0.4 {
		t.Errorf("floor without thresholds = %v, want keep 0.4", got)
	}

	// clamped copies and clamps the map values into [0,1].
	out := GateConfig{Thresholds: map[string]float64{"tool:Bash": -2, "tool:Read": 4}}.clamped()
	if out.Thresholds["tool:Bash"] != 0 || out.Thresholds["tool:Read"] != 1 {
		t.Errorf("clamped thresholds = %v, want values pinned to [0,1]", out.Thresholds)
	}
	src := map[string]float64{"tool:Bash": 0.5}
	out = GateConfig{Thresholds: src}.clamped()
	out.Thresholds["tool:Bash"] = 0.9
	if src["tool:Bash"] != 0.5 {
		t.Error("clamped() must copy the caller's map")
	}
}

func TestPipeline_ThresholdOverridesOnAdmission(t *testing.T) {
	const threshold = 0.35
	scores := map[string]float64{"seg-1": 0.5, "seg-2": 0.5, "seg-3": 0.5}
	d := newDecisionsServer(t, fixedScoresHandler(scores))
	store := NewStore()
	p := NewPipeline(ResolvedBackend{Backend: Backend{Name: "test", URL: d.srv.URL, Model: "jev-latest"}, APIKey: "k"}, "k", nil, PipelineOptions{})
	p.EnableRelocation(store, threshold)
	p.ApplyGateConfig(GateConfig{
		KeepThreshold:    threshold,
		MinGateTokens:    0,
		MaxElideFraction: 1,
		Thresholds:       map[string]float64{"tool:Bash": 0.6},
	})

	output, _, _, _ := relocationOutput()
	got, err := p.CompactToolOutput(context.Background(), "Bash", output)
	if err != nil {
		t.Fatalf("CompactToolOutput: %v", err)
	}
	if len(got.Elided) != 1 {
		t.Fatalf("Elided = %d runs, want the whole output under the 0.6 tool override", len(got.Elided))
	}

	// The same gate keyed on ANOTHER tool keeps everything.
	store2 := NewStore()
	p2 := NewPipeline(ResolvedBackend{Backend: Backend{Name: "test", URL: d.srv.URL, Model: "jev-latest"}, APIKey: "k"}, "k", nil, PipelineOptions{})
	p2.EnableRelocation(store2, threshold)
	p2.ApplyGateConfig(GateConfig{
		KeepThreshold:    threshold,
		MinGateTokens:    0,
		MaxElideFraction: 1,
		Thresholds:       map[string]float64{"tool:Read": 0.6},
	})
	got2, err := p2.CompactToolOutput(context.Background(), "Bash", output)
	if err != nil {
		t.Fatalf("CompactToolOutput: %v", err)
	}
	if len(got2.Elided) != 0 || got2.CompactText != output {
		t.Errorf("unrelated tool override changed the decisions: Elided=%d text changed=%v",
			len(got2.Elided), got2.CompactText != output)
	}
}

func TestPipeline_ThresholdKindSpecificity(t *testing.T) {
	// An output mixing a JSON paragraph with prose: only the JSON kind
	// carries the aggressive override, so ONLY the json segment elides.
	const threshold = 0.35
	body := `filler prose paragraph for the kind test ` + strings.Repeat("w", 120) + `

{"alpha": "` + strings.Repeat("v", 140) + `", "beta": 2, "gamma": "` + strings.Repeat("u", 120) + `"}

trailing prose paragraph for the kind test ` + strings.Repeat("x", 120)
	seg := SegmentSegments(body, 0)
	var jsonKind int
	for _, s := range seg {
		if s.Kind == KindJSON {
			jsonKind++
		}
	}
	if jsonKind != 1 {
		t.Fatalf("fixture must produce exactly one JSON segment, got %d (kinds %v)", jsonKind, kindsOfSegments(seg))
	}
	scores := map[string]float64{"seg-1": 0.5, "seg-2": 0.5, "seg-3": 0.5}
	d := newDecisionsServer(t, fixedScoresHandler(scores))
	store := NewStore()
	p := NewPipeline(ResolvedBackend{Backend: Backend{Name: "test", URL: d.srv.URL, Model: "jev-latest"}, APIKey: "k"}, "k", nil, PipelineOptions{})
	p.EnableRelocation(store, threshold)
	p.ApplyGateConfig(GateConfig{
		KeepThreshold:    threshold,
		MinGateTokens:    0,
		MaxElideFraction: 1,
		Thresholds:       map[string]float64{"tool:Bash": 0.1, "tool:Bash/json": 0.6},
	})
	got, err := p.CompactToolOutput(context.Background(), "Bash", body)
	if err != nil {
		t.Fatalf("CompactToolOutput: %v", err)
	}
	if len(got.Elided) != 1 {
		t.Fatalf("Elided = %d runs, want exactly the json segment", len(got.Elided))
	}
	for _, s := range seg {
		if s.Kind == KindJSON {
			if got.Elided[0].Lines[0] != s.LineStart {
				t.Errorf("elided lines %v, want the json segment starting at %d", got.Elided[0].Lines, s.LineStart)
			}
		}
	}
	if !strings.Contains(got.CompactText, "filler prose paragraph") || !strings.Contains(got.CompactText, "trailing prose paragraph") {
		t.Error("prose under the tool-wide 0.1 floor must stay (json-specific override wins for json)")
	}
	if strings.Contains(got.CompactText, "\"alpha\"") {
		t.Error("the json segment should have been elided")
	}
}

func kindsOfSegments(segs []Segment) []SegmentKind {
	out := make([]SegmentKind, len(segs))
	for i, s := range segs {
		out[i] = s.Kind
	}
	return out
}
