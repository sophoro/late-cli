package compaction

// calibrate tests — the port of the reference tests/test_calibrate.py, plus
// the shadow-log sample rebuild that feeds it.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func mkSamples(source, kind string, usedScores, unusedScores []float64) []UsageSample {
	var out []UsageSample
	for _, s := range usedScores {
		out = append(out, UsageSample{Source: source, Kind: kind, Score: s, Tokens: 100, Used: true})
	}
	for _, s := range unusedScores {
		out = append(out, UsageSample{Source: source, Kind: kind, Score: s, Tokens: 100, Used: false})
	}
	return out
}

func TestCalibrateCurveCountsElidedTokensAndLostUsedSegments(t *testing.T) {
	points := map[float64]CurvePoint{}
	for _, p := range Curve(mkSamples("tool:read", "code", []float64{0.9, 0.2}, []float64{0.1, 0.3}), nil) {
		points[p.Threshold] = p
	}
	if p := points[0.0]; p.ElidedShare() != 0 || p.Loss() != 0 {
		t.Errorf("threshold 0: share %v loss %v, want 0/0", p.ElidedShare(), p.Loss())
	}
	if p := points[0.25]; p.ElidedShare() != 0.5 || p.Loss() != 0.5 {
		t.Errorf("threshold 0.25: share %v loss %v, want .5/.5", p.ElidedShare(), p.Loss())
	}
	if p := points[0.35]; p.ElidedShare() != 0.75 {
		t.Errorf("threshold 0.35: share %v, want .75", p.ElidedShare())
	}
}

func TestCalibrateFitsPerSourceWithinTheLossBudget(t *testing.T) {
	data := append(mkSamples("tool:read", "code",
		repeatFloat(0.6, 20),
		repeatFloat(0.1, 50)),
		mkSamples("tool:bash", "log",
			append(repeatFloat(0.1, 10), repeatFloat(0.6, 10)...),
			repeatFloat(0.1, 20))...)
	def, overrides, err := FitThresholds(data, 0.1, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if overrides["tool:read"] <= def {
		t.Errorf("overrides[tool:read]=%v, want above the default %v (separable source)", overrides["tool:read"], def)
	}
	if got, ok := overrides["tool:bash"]; ok && got > 0.1 {
		t.Errorf("tool:bash override %v, want <= 0.1 (mixed source stays low)", got)
	}
}

func TestCalibrateThinGroupsInheritInsteadOfFittingNoise(t *testing.T) {
	data := append(mkSamples("tool:read", "code", repeatFloat(0.6, 20), repeatFloat(0.1, 20)),
		mkSamples("tool:read", "json", []float64{0.1}, nil)...)
	_, overrides, err := FitThresholds(data, 0.1, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := overrides["tool:read/json"]; ok {
		t.Error("a one-sample group must inherit, not get a threshold fitted to noise")
	}
}

func TestCalibrateRejectsTooFewUsedSamples(t *testing.T) {
	if _, _, err := FitThresholds(mkSamples("tool:read", "code", []float64{0.5}, []float64{0.1}), 0.1, 10, nil); err == nil {
		t.Error("want an error below min_used overall")
	}
	if _, _, err := FitThresholds(mkSamples("tool:read", "code", []float64{0.5}, nil), 1.5, 10, nil); err == nil {
		t.Error("want an error for max_loss outside [0,1]")
	}
	if _, _, err := FitThresholds(nil, 0.1, 10, nil); err == nil {
		t.Error("want an error with no samples")
	}
}

func TestLoadUsageSamples(t *testing.T) {
	path := filepath.Join(t.TempDir(), "samples.jsonl")
	rows := []UsageSample{
		{Source: "tool:read", Kind: "code", Score: 0.6, Tokens: 100, Used: true},
		{Source: "tool:bash", Kind: "", Score: 0.02, Tokens: 40, Used: false},
	}
	body := ""
	for _, r := range rows {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		body += string(b) + "\n"
	}
	if err := os.WriteFile(path, []byte(body+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := LoadUsageSamples(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != rows[0] || got[1] != rows[1] {
		t.Errorf("loaded = %+v, want %+v", got, rows)
	}
	// A line missing a required field errors with the line number.
	if err := os.WriteFile(path, []byte(`{"source":"tool:read"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadUsageSamples(path); err == nil {
		t.Error("want the missing-fields error")
	}
}

func TestShadowLogUsageSamples(t *testing.T) {
	shadow, err := NewShadowLogAt(filepath.Join(t.TempDir(), "shadow.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	// Two admit decisions from tool:bash (one low, one high), one retrieve
	// decision (must not become a sample), and an expand outcome naming the
	// low segment's record and segments.
	_ = shadow.Append(ShadowEntry{TS: now, SegmentID: "s:low", Tokens: 100, Score: 0.05, Decision: DecisionElide, Kind: DecisionKindAdmit, Source: "tool:bash", SegKind: "log"})
	_ = shadow.Append(ShadowEntry{TS: now, SegmentID: "s:high", Tokens: 100, Score: 0.9, Decision: DecisionKeep, Kind: DecisionKindAdmit, Source: "tool:bash", SegKind: "log"})
	_ = shadow.Append(ShadowEntry{TS: now, SegmentID: "r:1", Tokens: 50, Score: 0.8, Decision: RetrieveActionInjected, Action: RetrieveActionInjected, Type: EntryTypeDecision, Kind: DecisionKindRetrieve})
	_ = shadow.AppendOutcome(EntryTypeExpand, "r:1", 0)
	_ = shadow.AppendOutcome(EntryTypeExpand, "s:low", 0)

	samples, err := shadow.UsageSamples()
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) != 2 {
		t.Fatalf("samples = %+v, want the two admit decisions only", samples)
	}
	byID := map[string]UsageSample{}
	for _, s := range samples {
		byID[s.Source+"/"+s.Kind] = s
		if s.Score == 0.05 && !s.Used {
			t.Error("s:low was expanded — it must be Used")
		}
		if s.Score == 0.9 && s.Used {
			t.Error("the high segment was never touched")
		}
	}
	if len(byID) != 1 {
		t.Errorf("groups = %v, want both samples under tool:bash/log", byID)
	}
}

func TestCalibrateFromShadowRebuiltSamples(t *testing.T) {
	// 12 used noise segments that WERE expanded (low scores, used → keeps
	// the default low) plus 30 unused ones: the fit stays permissive.
	var samples []UsageSample
	for i := 0; i < 12; i++ {
		samples = append(samples, UsageSample{Source: "tool:bash", Kind: "log", Score: 0.2, Tokens: 100, Used: true})
	}
	samples = append(samples, mkSamples("tool:bash", "log", nil, repeatFloat(0.05, 30))...)
	def, overrides, err := FitThresholds(samples, 0.1, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if def > 0.2 {
		t.Errorf("default %v would elide used segments beyond the loss budget", def)
	}
	if len(overrides) != 0 {
		t.Errorf("overrides = %v, want none (single source)", overrides)
	}
}

func repeatFloat(v float64, n int) []float64 {
	out := make([]float64, n)
	for i := range out {
		out[i] = v
	}
	return out
}
