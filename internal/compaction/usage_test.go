package compaction

// usage.go tests — the port of the reference tests/test_usage.py (actual
// usage accounting must not confuse cache reads with ordinary input), plus
// the decisions-client accumulation and the preflight usage line.

import (
	"fmt"
	"math"
	"strings"
	"testing"
)

func TestUsageMixedCacheIsBilledOncePerCategory(t *testing.T) {
	var u ModelUsage
	if err := u.Record(100, 20, 800, 200); err != nil {
		t.Fatal(err)
	}
	if err := u.Record(50, 10, 1000, 0); err != nil {
		t.Fatal(err)
	}
	if u.Requests != 2 {
		t.Fatalf("requests = %d, want 2", u.Requests)
	}
	prices, err := NewPrices(3, 15, 0.3, 3.75)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := u.Cost(&prices)
	if !ok {
		t.Fatal("cost unknown")
	}
	want := float64(150*3+30*15+1800*0.3+200*3.75) / 1_000_000
	if math.Abs(got-want) > 1e-12 {
		t.Errorf("cost = %v, want %v", got, want)
	}
}

func TestUsageMissingPricesOrUsageNeverLooksFree(t *testing.T) {
	var u ModelUsage
	if _, ok := u.Cost(nil); ok {
		t.Error("no prices must mean unknown cost")
	}
	u.MissingUsage = 1
	zero := Prices{}
	if _, ok := u.Cost(&zero); ok {
		t.Error("missing usage must mean unknown cost, not $0")
	}
}

func TestUsageRejectsInvalidPrices(t *testing.T) {
	for _, v := range []float64{-1, math.NaN(), math.Inf(1)} {
		if _, err := NewPrices(v, 0, 0, 0); err == nil {
			t.Errorf("price %v accepted, want rejection", v)
		}
	}
}

func TestUsageRejectsInvalidCountsWithoutPartialUpdate(t *testing.T) {
	for _, v := range []int{-1, -100} {
		var u ModelUsage
		if err := u.Record(10, v, 0, 0); err == nil {
			t.Errorf("count %v accepted, want rejection", v)
		}
		if u != (ModelUsage{}) {
			t.Errorf("rejected record mutated usage: %+v", u)
		}
	}
}

func TestUsageRecordChatBillsCachedTokensAsCacheReads(t *testing.T) {
	var u ModelUsage
	// Chat Completions reports cached tokens INSIDE prompt_tokens.
	u.RecordChat(500, 40, 300, true)
	if u.InputTokens != 200 || u.CacheReadTokens != 300 || u.OutputTokens != 40 || u.Requests != 1 {
		t.Errorf("after chat record: %+v, want 200 in / 300 cache / 40 out", u)
	}
	// A response without usable counts is MISSING, never silent zeros.
	var v ModelUsage
	v.RecordChat(0, 0, 0, false)
	if v.Requests != 1 || v.MissingUsage != 1 {
		t.Errorf("malformed chat usage: %+v, want requests=1 missing=1", v)
	}
	if _, ok := v.Cost(&Prices{}); ok {
		t.Error("a missing-usage total must not look free")
	}
}

func TestDecisionClientAccumulatesUsage(t *testing.T) {
	d := newDecisionsServer(t, func(int, capturedRequest) (int, string) {
		return 200, `{"answers":{"a":{"type":"noul","noul":0.5},"b":{"type":"noul","noul":0.5}},` +
			`"usage":{"input_tokens":12345,"output_tokens":7,"total_tokens":12352}}`
	})
	c := decisionForTest(d.srv.URL)
	if _, err := c.ScoreBatch(t.Context(), "task", map[string]Item{"a": {Text: "x", Tokens: 1}, "b": {Text: "y", Tokens: 1}}); err != nil {
		t.Fatal(err)
	}
	u := c.Usage()
	if u.Requests != 1 || u.InputTokens != 12345 || u.OutputTokens != 7 {
		t.Errorf("usage = %+v, want 1 request, 12345 in, 7 out", u)
	}
	// Absent usage still counts the request (reference jev.py record).
	d2 := newDecisionsServer(t, func(int, capturedRequest) (int, string) {
		return 200, `{"answers":{"a":{"type":"noul","noul":0.5},"b":{"type":"noul","noul":0.5}}}`
	})
	c2 := decisionForTest(d2.srv.URL)
	if _, err := c2.ScoreBatch(t.Context(), "task", map[string]Item{"a": {Text: "x", Tokens: 1}, "b": {Text: "y", Tokens: 1}}); err != nil {
		t.Fatal(err)
	}
	if u := c2.Usage(); u.Requests != 1 || u.InputTokens != 0 {
		t.Errorf("usage without a payload = %+v, want one request and zeros", u)
	}
}

func decisionForTest(url string) *DecisionClient {
	return NewDecisionClient(ResolvedBackend{Backend: Backend{Name: "test", URL: url, Model: "jev-latest"}, APIKey: "k"}, "k")
}

func TestFormatUsageLine(t *testing.T) {
	if FormatUsageLine(ModelUsage{}) != "" {
		t.Error("no billed input must print nothing (offline scorer)")
	}
	line := FormatUsageLine(ModelUsage{Requests: 3, InputTokens: 1234567, OutputTokens: 42})
	if !strings.HasPrefix(line, "\n  usage     3 requests · 1,234,567 input tokens · $") {
		t.Errorf("usage line = %q", line)
	}
	want := fmt.Sprintf("$%.6f", float64(1234567)*PricePerInputToken)
	if !strings.Contains(line, want) {
		t.Errorf("usage line %q must carry the priced cost %s", line, want)
	}
	if withThousands(-1234567) != "-1,234,567" || withThousands(999) != "999" || withThousands(1000) != "1,000" {
		t.Errorf("withThousands = %q %q %q", withThousands(-1234567), withThousands(999), withThousands(1000))
	}
}
