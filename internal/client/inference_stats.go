package client

import (
	"time"
)

// Sample is one completed inference request on this client, as reported by
// the server itself.
//
// It exists because the answer to "did something else evict my prompt cache?"
// is already on the wire (llama.cpp's timings block, see Timings) and used to
// be discarded. Eval/Cached are 0 when the server sends no timings at all —
// which is every non-llama.cpp backend, and every non-streaming request,
// because telemetry is only asked for on llama.cpp streams (see
// withLlamaTelemetry). Callers must therefore read Eval==0 && Cached==0 as
// "this server never told us", never as "0% reuse".
//
// It is in-memory bookkeeping on the Client only: it is deliberately not
// journalled (internal/recovery declares its record-kind vocabulary closed
// and stable) and never sent anywhere.
type Sample struct {
	// Seq is a per-client monotonic counter stamped at record time, so two
	// samples with the same TS are still totally ordered.
	Seq int64 `json:"seq"`
	// TS is when the request finished (recording time), stamped when zero.
	TS time.Time `json:"ts"`
	// Tag is ChatCompletionRequest.Tag: which role of late's own stack made
	// the request ("orchestrator", "subagent", "subagent:coder"). Empty when
	// the caller did not label it.
	Tag string `json:"tag"`
	// Eval is timings.prompt_n: prompt tokens the server had to evaluate now.
	Eval int `json:"eval"`
	// Cached is timings.cache_n: prompt tokens the server reused from its own
	// KV cache, i.e. prompt tokens it did NOT have to evaluate.
	Cached int `json:"cached"`
	// PrefillMS is timings.prompt_ms: time already spent evaluating the prompt.
	PrefillMS float64 `json:"prefill_ms"`
	// PromptUsage is usage.prompt_tokens as reported by the server, 0 when the
	// response carried no usage block.
	PromptUsage int `json:"prompt_usage"`
}

// maxInferenceSamples caps the per-client ring. 64 requests is several turns
// of orchestrator traffic plus the children interleaved with them, and the
// ring exists to answer questions about the recent past, so the oldest
// samples are dropped rather than growing without bound.
const maxInferenceSamples = 64

// recordSample appends one sample to the client's ring, stamping Seq and,
// when unset, TS. Called from the request paths (see ChatCompletionStream and
// ChatCompletion) after the endpoint has answered with 200.
//
// Ring semantics: the oldest sample is dropped once the cap is reached, and
// order stays ascending by Seq because samples are appended in completion
// order and trimmed from the front.
//
// samplesMu is its own lock, deliberately not c.mu: it must never be held
// while c.mu is (c.mu guards backend/ctx-size state read on the per-token
// path), and Client is only ever used through a pointer, so a second mutex
// costs nothing.
func (c *Client) recordSample(s Sample) {
	if c == nil {
		return
	}
	c.samplesMu.Lock()
	defer c.samplesMu.Unlock()

	c.sampleSeq++
	s.Seq = c.sampleSeq
	if s.TS.IsZero() {
		s.TS = time.Now()
	}

	c.samples = append(c.samples, s)
	if n := len(c.samples); n > maxInferenceSamples {
		// Slide the last maxInferenceSamples down to index 0 and truncate:
		// keeps one backing array instead of allocating a fresh slice per
		// request once the ring is full.
		copy(c.samples, c.samples[n-maxInferenceSamples:])
		c.samples = c.samples[:maxInferenceSamples]
	}
}

// InferenceSamples returns a copy of the recorded samples in ascending Seq
// order (insertion order). It returns nil when nothing has been recorded yet,
// so a consumer can distinguish "no data" from "one sample with zero fields".
//
// The returned slice is a copy: a caller may sort or mutate it without
// disturbing the ring.
func (c *Client) InferenceSamples() []Sample {
	if c == nil {
		return nil
	}
	c.samplesMu.Lock()
	defer c.samplesMu.Unlock()
	if len(c.samples) == 0 {
		return nil
	}
	out := make([]Sample, len(c.samples))
	copy(out, c.samples)
	return out
}
