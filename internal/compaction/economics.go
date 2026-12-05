package compaction

// Cache break-even economics for proactive history compaction (port of
// jevctx/workarea.py CacheEconomics / compaction_pays).
//
// Rewriting the transcript at the first compacted message invalidates the
// provider's prompt cache from there onward: the (T - S) tokens remaining in the
// tail are written into the cache once at the write price instead of read at
// the cache-read price, while dropping S tokens saves the cache-read price over
// the remaining turns R of the session.

const (
	// DefaultCacheWriteMult is Anthropic's 5-minute cache write multiplier
	// (and OpenAI GPT-5.6+). Set PriceCacheWrite == PriceInput for 1.0x
	// cache-write providers (DeepSeek, local llama.cpp) or 2.0*PriceInput for
	// Anthropic's 1-hour cache.
	DefaultCacheWriteMult = 1.25

	DefaultCachePriceInput   = 3.0
	DefaultCachePriceRead    = 0.3
	DefaultExpectedTurns     = 30
	DefaultMinRemainingTurns = 12
	DefaultPressurePercent   = 80
)

// CacheEconomics parameterizes the cache break-even check and window-pressure
// override. Zero fields take package defaults.
type CacheEconomics struct {
	PriceInput        float64
	PriceCacheRead    float64
	PriceCacheWrite   float64
	ExpectedTurns     int
	MinRemainingTurns int
	PressurePercent   int
}

func (c CacheEconomics) inputPrice() float64 {
	if c.PriceInput <= 0 {
		return DefaultCachePriceInput
	}
	return c.PriceInput
}

func (c CacheEconomics) readPrice() float64 {
	if c.PriceCacheRead <= 0 {
		return DefaultCachePriceRead
	}
	return c.PriceCacheRead
}

// WritePrice returns the configured cache-write price, or
// PriceInput * DefaultCacheWriteMult when unset.
func (c CacheEconomics) WritePrice() float64 {
	if c.PriceCacheWrite > 0 {
		return c.PriceCacheWrite
	}
	return c.inputPrice() * DefaultCacheWriteMult
}

// RemainingTurns estimates how many requests remain in the session at turn,
// floored at MinRemainingTurns.
func (c CacheEconomics) RemainingTurns(turn int) int {
	expected := c.ExpectedTurns
	if expected <= 0 {
		expected = DefaultExpectedTurns
	}
	minRem := c.MinRemainingTurns
	if minRem <= 0 {
		minRem = DefaultMinRemainingTurns
	}
	rem := expected - turn
	if rem < minRem {
		return minRem
	}
	return rem
}

// EffectivePressurePercent returns the context-usage percentage past which
// compaction proceeds regardless of cache break-even math.
func (c CacheEconomics) EffectivePressurePercent() int {
	if c.PressurePercent <= 0 || c.PressurePercent > 100 {
		return DefaultPressurePercent
	}
	return c.PressurePercent
}

// CompactionPays reports whether dropping savedTokens from a tail of
// tailAfterFirstMutated tokens pays back its cache-write invalidation cost
// over the remaining turns at currentTurn, returning (pays, benefitUSD, costUSD).
func CompactionPays(savedTokens, tailAfterFirstMutated, currentTurn int, cfg CacheEconomics) (bool, float64, float64) {
	if savedTokens <= 0 {
		return false, 0, 0
	}
	const perMillion = 1e-6
	pRead := cfg.readPrice()
	pWrite := cfg.WritePrice()
	rem := cfg.RemainingTurns(currentTurn)
	benefit := float64(savedTokens) * float64(rem) * pRead * perMillion
	reCached := tailAfterFirstMutated - savedTokens
	if reCached < 0 {
		reCached = 0
	}
	cost := float64(reCached) * (pWrite - pRead) * perMillion
	return benefit > cost, benefit, cost
}
