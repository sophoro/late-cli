package compaction

// Temporary golden generator: writes the EXACT request bytes late's
// DecisionClient puts on the wire (score + profile shapes) into the gateway
// shim's testdata. Guarded so it never runs in CI; regenerate with
//   RUN_JEV_GOLDEN=/src/tools/jev-gateway/testdata go test -run TestGoldenGenerateForGateway ./internal/compaction/
// (see tools/jev-gateway/README.md).

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func TestGoldenGenerateForGateway(t *testing.T) {
	dir := os.Getenv("RUN_JEV_GOLDEN")
	if dir == "" {
		t.Skip("set RUN_JEV_GOLDEN=<outdir> to regenerate the gateway goldens")
	}

	// Score request: two items.
	scoreCh := make(chan []byte, 1)
	scoreSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		scoreCh <- body
		_, _ = io.WriteString(w, `{"answers":{"seg-1":{"type":"noul","noul":0.75},"seg-2":{"type":"noul","noul":0.25}}}`)
	}))
	defer scoreSrv.Close()
	c := NewDecisionClient(ResolvedBackend{Backend: Backend{Name: "gateway", URL: scoreSrv.URL, Model: "jev-latest"}}, "k")
	if _, err := c.ScoreBatch(context.Background(), "Ship the release", map[string]Item{
		"seg-1": {Text: "alpha text", Tokens: 5},
		"seg-2": {Text: "beta text", Tokens: 5},
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/request_score.json", <-scoreCh, 0o644); err != nil {
		t.Fatal(err)
	}

	// Profile request: one item, five questions.
	profCh := make(chan []byte, 1)
	profSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		profCh <- body
		_, _ = io.WriteString(w, `{"answers":{
			"o:cafe1234:keep":{"type":"noul","noul":0.91},
			"o:cafe1234:injection":{"type":"noul","noul":0.02},
			"o:cafe1234:type":{"type":"choice","choice":"test_output","probabilities":{"test_output":0.9}},
			"o:cafe1234:role":{"type":"choice","choice":"verification","probabilities":{"verification":0.88}},
			"o:cafe1234:lifetime":{"type":"choice","choice":"session"}}}`)
	}))
	defer profSrv.Close()
	pc := NewDecisionClient(ResolvedBackend{Backend: Backend{Name: "gateway", URL: profSrv.URL, Model: "jev-latest"}}, "k")
	if _, err := pc.ProfileBatch(context.Background(), "Ship the release", map[string]Item{
		"o:cafe1234": {Text: "a traceback with /src/app.py and ValueError", Tokens: 12},
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/request_profile.json", <-profCh, 0o644); err != nil {
		t.Fatal(err)
	}

	// The golden responses the shim must be able to emit (and late parse).
	if err := os.WriteFile(dir+"/response_score.json",
		[]byte(`{"answers":{"seg-1":{"type":"noul","noul":0.75},"seg-2":{"type":"noul","noul":0.25}},"usage":{"input_tokens":120,"output_tokens":2}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	resp := map[string]any{"answers": map[string]any{
		"o:cafe1234:keep":      map[string]any{"type": "noul", "noul": 0.91},
		"o:cafe1234:injection": map[string]any{"type": "noul", "noul": 0.02},
		"o:cafe1234:type":      map[string]any{"type": "choice", "choice": "test_output", "probabilities": map[string]float64{"test_output": 0.9, "source_code": 0.05}},
		"o:cafe1234:role":      map[string]any{"type": "choice", "choice": "verification", "probabilities": map[string]float64{"verification": 0.88}},
		"o:cafe1234:lifetime":  map[string]any{"type": "choice", "choice": "session"},
	}, "usage": map[string]int{"input_tokens": 400, "output_tokens": 5}}
	b, err := json.MarshalIndent(resp, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/response_profile.json", b, 0o644); err != nil {
		t.Fatal(err)
	}
}
