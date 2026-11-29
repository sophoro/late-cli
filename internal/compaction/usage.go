package compaction

// Measured model usage for the decisions backend (port of jevctx/usage.py).
// Prices are explicit USD per MILLION tokens (the reference's per-token
// constant is the same number divided by 1e6). Missing usage makes the
// total cost unknown, not zero: a run whose responses carried no usage must
// never print as free.

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
)

// ErrInvalidUsage is the reference's ValueError for negative/non-integer
// token counts (Go's int makes the non-integer half unrepresentable; the
// wire decode rejects fractional JSON before it reaches Record).
var ErrInvalidUsage = errors.New("compaction: token counts must be non-negative integers")

// ErrInvalidPrice is the reference's ValueError for non-finite or negative
// prices.
var ErrInvalidPrice = errors.New("compaction: prices must be finite and non-negative")

// PricePerInputToken is the reference's pricing constant for the decisions
// model (USD per token): the check-report cost line uses it, mirroring
// check.py.
const PricePerInputToken = 0.042 / 1_000_000

// Prices are USD per million tokens per disjoint category. Validate before
// use (NewPrices); Cost also refuses negative or non-finite values.
type Prices struct {
	Input      float64
	Output     float64
	CacheRead  float64
	CacheWrite float64
}

// NewPrices validates like the reference's __post_init__: every category
// finite and non-negative.
func NewPrices(input, output, cacheRead, cacheWrite float64) (Prices, error) {
	p := Prices{Input: input, Output: output, CacheRead: cacheRead, CacheWrite: cacheWrite}
	for _, v := range []float64{p.Input, p.Output, p.CacheRead, p.CacheWrite} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return Prices{}, ErrInvalidPrice
		}
	}
	return p, nil
}

// ModelUsage accumulates disjoint token categories from provider responses.
// Input EXCLUDES cache reads and writes (adapters normalise providers that
// report them inside the input total — see RecordChat). This counts the
// decisions backend, separate from the chat model's own accounting.
type ModelUsage struct {
	InputTokens      int
	OutputTokens     int
	CacheReadTokens  int
	CacheWriteTokens int
	Requests         int
	MissingUsage     int
}

// Record adds one response's counts; a negative count is rejected WITHOUT a
// partial update (the reference raises before mutating).
func (u *ModelUsage) Record(inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens int) error {
	for _, v := range []int{inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens} {
		if v < 0 {
			return ErrInvalidUsage
		}
	}
	u.InputTokens += inputTokens
	u.OutputTokens += outputTokens
	u.CacheReadTokens += cacheReadTokens
	u.CacheWriteTokens += cacheWriteTokens
	u.Requests++
	return nil
}

// RecordChat folds one Chat-Completions usage report in: cached tokens are
// inside prompt_tokens there, so they are billed once, as cache reads, not
// twice. Malformed counts bump Requests and MissingUsage instead (the
// reference's _record_usage fallback) — the total cost becomes unknown,
// never a quiet underestimate.
func (u *ModelUsage) RecordChat(promptTokens, completionTokens, cachedTokens int, ok bool) {
	if !ok || promptTokens < 0 || completionTokens < 0 || cachedTokens < 0 || cachedTokens > promptTokens {
		u.Requests++
		u.MissingUsage++
		return
	}
	_ = u.Record(promptTokens-cachedTokens, completionTokens, cachedTokens, 0)
}

// Cost is the USD cost, or ok=false when prices are missing or ANY response
// lacked usage: unknown must not look free.
func (u ModelUsage) Cost(p *Prices) (float64, bool) {
	if p == nil || u.MissingUsage > 0 {
		return 0, false
	}
	for _, v := range []float64{p.Input, p.Output, p.CacheRead, p.CacheWrite} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return 0, false
		}
	}
	return (float64(u.InputTokens)*p.Input + float64(u.OutputTokens)*p.Output +
		float64(u.CacheReadTokens)*p.CacheRead + float64(u.CacheWriteTokens)*p.CacheWrite) / 1_000_000, true
}

// usageAccumulator is the decisions client's thread-safe usage tally plus
// the reference's record semantics: input/output straight from the payload
// (absent usage records as zeros, still counting the request).
type usageAccumulator struct {
	mu    sync.Mutex
	usage ModelUsage
}

func (a *usageAccumulator) record(inputTokens, outputTokens int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if inputTokens < 0 || outputTokens < 0 {
		// A provider reporting negative usage is broken; count the request
		// and mark usage missing rather than corrupt the tally.
		a.usage.Requests++
		a.usage.MissingUsage++
		return
	}
	_ = a.usage.Record(inputTokens, outputTokens, 0, 0)
}

func (a *usageAccumulator) snapshot() ModelUsage {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.usage
}

// FormatUsageLine is the preflight report's closing usage line (check.py):
// printed only when the run actually billed input tokens — the offline
// scripted scorer answers without a backend, so it prints nothing, and a
// backend that reports no usage prints nothing rather than "$0.000000"
// (unknown must not look free).
func FormatUsageLine(u ModelUsage) string {
	if u.InputTokens <= 0 {
		return ""
	}
	cost := float64(u.InputTokens) * PricePerInputToken
	return fmt.Sprintf("\n  usage     %d requests · %s input tokens · $%.6f\n",
		u.Requests, withThousands(int64(u.InputTokens)), cost)
}

// withThousands renders n with comma groupings (the reference's {:,}).
func withThousands(n int64) string {
	s := strconv.FormatInt(n, 10)
	sign := ""
	if strings.HasPrefix(s, "-") {
		sign, s = "-", s[1:]
	}
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return sign + b.String()
}
