package main

// The HTTP half of the shim: accept late's decisions POST, fan the batch's
// units out to the Answerer under one deadline, and answer with whatever
// finished — the plan's degraded-path table, section 4:
//
//   - chat backend down from the start → 503 (+Retry-After), late retries;
//   - internal deadline hit            → 200 with PARTIAL answers, the
//     unanswered keys are late's per-item keep-open path;
//   - item over --max-item-tokens      → its keys are omitted (logged);
//   - malformed request                → 400 (late: validation error, no
//     retry — the request was broken, retrying cannot help);
//   - bearer mismatch (--api-key set)  → 401, which late treats as an auth
//     failure and disables scoring for the session: deliberate lever, see
//     README. The shim NEVER answers 403: that is Jev's content-firewall
//     quarantine verdict, and the injection question does that job here.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"sync"
	"time"
)

// maxRequestBytes bounds the decoded request body. late sizes its batches
// against a 64k-token state ceiling; 16 MiB of JSON is far past that while
// still refusing clearly hostile bodies (late's own response bound is 8 MiB).
const maxRequestBytes = 16 << 20

// ServerConfig carries the handler's knobs (flags in main.go).
type ServerConfig struct {
	// APIKey, when non-empty, must match the request's bearer token.
	APIKey string
	// MaxItemTokens skips (omits) items estimated larger than this; 0
	// disables the check.
	MaxItemTokens int
	// Deadline bounds one decisions call end to end; must stay inside
	// late's 30 s per-attempt client timeout.
	Deadline time.Duration
	// MaxConcurrency caps simultaneous Answerer calls per request.
	MaxConcurrency int
	// MaxRequests caps simultaneous decisions requests; beyond it the
	// shim answers 429 + Retry-After (late honors Retry-After up to a
	// 5-minute ceiling and its retry ladder keeps the overall path
	// fail-open). This is queue-pressure shedding: a local GPU answers
	// slowly, and a queued request that expires inside late's 30 s
	// attempt is worse than an immediate "try again".
	MaxRequests int
	// LogPrompts enables per-unit prompt diagnostics (refs + instructions
	// only; item text is never logged).
	LogPrompts bool
}

// Gateway is the HTTP handler plus the answerer behind it.
type Gateway struct {
	cfg  ServerConfig
	answ Answerer
	// slots is the MaxRequests admission semaphore (nil = unlimited).
	slots chan struct{}
}

// NewGateway builds the handler. MaxConcurrency < 1 is clamped to 1; a
// non-positive Deadline falls back to 25 s (safely inside late's 30 s
// per-attempt client timeout — a zero here would otherwise expire every
// request context instantly).
func NewGateway(cfg ServerConfig, a Answerer) *Gateway {
	if cfg.MaxConcurrency < 1 {
		cfg.MaxConcurrency = 1
	}
	if cfg.Deadline <= 0 {
		cfg.Deadline = 25 * time.Second
	}
	if cfg.MaxRequests <= 0 {
		cfg.MaxRequests = 16
	}
	return &Gateway{cfg: cfg, answ: a, slots: make(chan struct{}, cfg.MaxRequests)}
}

// ServeHTTP implements the decisions endpoint. The path is not inspected:
// late POSTs to exactly the JEV_GATEWAY_URL it was given, so the operator's
// URL (any path) is wired by pointing the process behind it here.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "decisions endpoint accepts POST only", http.StatusMethodNotAllowed)
		return
	}
	if g.cfg.APIKey != "" {
		want := "Bearer " + g.cfg.APIKey
		if got := r.Header.Get("Authorization"); got != want {
			http.Error(w, `unauthorized — bearer mismatch (401 disables late's scoring for the session by design)`, http.StatusUnauthorized)
			return
		}
	}
	// Queue-pressure shedding before any body work (see MaxRequests).
	select {
	case g.slots <- struct{}{}:
		defer func() { <-g.slots }()
	default:
		w.Header().Set("Retry-After", "2")
		http.Error(w, "jev-gateway at capacity", http.StatusTooManyRequests)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBytes))
	if err != nil {
		http.Error(w, "reading request body", http.StatusBadRequest)
		return
	}
	var req Request
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "malformed decisions request: "+err.Error(), http.StatusBadRequest)
		return
	}
	units, err := ResolveUnits(&req)
	if err != nil {
		http.Error(w, "invalid decisions request: "+err.Error(), http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), g.cfg.Deadline)
	defer cancel()

	start := time.Now()
	var results []unitResult
	if ba, ok := g.answ.(BatchAnswerer); ok && ba.SupportsBatch() {
		results = g.runBatch(ctx, ba, units, req.State.Task)
	} else {
		results = g.fanOut(ctx, units, req.State.Task)
	}

	resp := Response{Answers: map[string]json.RawMessage{}}
	var answered, omitted, unavailable, skipped int
	for i, res := range results {
		switch {
		case res.err == nil && len(res.out.Payload) > 0:
			resp.Answers[units[i].Key] = res.out.Payload
			resp.Usage.InputTokens += res.out.PromptTokens
			resp.Usage.OutputTokens += res.out.CompletionTokens
			answered++
		case res.err != nil && errors.Is(res.err, ErrUnavailable):
			unavailable++
		case res.err != nil && errors.Is(res.err, errItemTooLarge):
			skipped++
		default:
			if res.err != nil {
				omitted++
				if g.cfg.LogPrompts {
					log.Printf("jev-gateway: key %q omitted: %v", units[i].Key, res.err)
				}
			} else {
				omitted++
			}
		}
	}
	resp.Usage.TotalTokens = resp.Usage.InputTokens + resp.Usage.OutputTokens

	// Nothing answered and the backend was unreachable: make late retry
	// (its own retry ladder, then fail-open) instead of silently keeping
	// everything with a green 200.
	if answered == 0 && unavailable > 0 && skipped == 0 {
		w.Header().Set("Retry-After", "2")
		http.Error(w, "chat backend unavailable", http.StatusServiceUnavailable)
		return
	}

	out, err := json.Marshal(resp)
	if err != nil { // answers are pre-marshaled JSON; defensive only
		http.Error(w, "encoding response", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(out)

	log.Printf("jev-gateway: model=%q questions=%d answered=%d omitted=%d unavailable=%d oversized=%d tokens_in=%d tokens_out=%d elapsed=%s",
		req.Model, len(units), answered, omitted, unavailable, skipped,
		resp.Usage.InputTokens, resp.Usage.OutputTokens, time.Since(start).Round(time.Millisecond))
}

// unitResult is one fan-out slot; results land by index, so the answers map
// assembly is deterministic.
type unitResult struct {
	out AnswerResult
	err error
}

// errItemTooLarge marks an item skipped by the --max-item-tokens gate
// (counted apart from failures: a skip is policy, not an outage signal).
var errItemTooLarge = errors.New("item exceeds the size gate")

// fanOut answers every unit with bounded concurrency under one context. A
// unit whose item tripped the size gate fails fast with errItemTooLarge
// without touching the Answerer.
func (g *Gateway) fanOut(ctx context.Context, units []Unit, task string) []unitResult {
	results := make([]unitResult, len(units))
	sem := make(chan struct{}, g.cfg.MaxConcurrency)
	var wg sync.WaitGroup
	for i, u := range units {
		if g.cfg.MaxItemTokens > 0 && estimateTokens(u.Item.Text) > g.cfg.MaxItemTokens {
			results[i] = unitResult{err: errItemTooLarge}
			continue
		}
		wg.Add(1)
		go func(i int, u Unit) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if g.cfg.LogPrompts {
				log.Printf("jev-gateway: answering key=%q dim=%q type=%q instructions=%q",
					u.Key, u.Dim, u.Q.Type, truncateForLog(u.Q.Instructions, 160))
			}
			out, err := g.answ.Answer(ctx, AnswerInput{Task: task, Unit: u})
			results[i] = unitResult{out: out, err: err}
		}(i, u)
	}
	wg.Wait()
	return results
}

func (g *Gateway) runBatch(ctx context.Context, ba BatchAnswerer, units []Unit, task string) []unitResult {
	results := make([]unitResult, len(units))
	var eligibleIdx []int
	var eligibleUnits []Unit
	for i, u := range units {
		if g.cfg.MaxItemTokens > 0 && estimateTokens(u.Item.Text) > g.cfg.MaxItemTokens {
			results[i] = unitResult{err: errItemTooLarge}
			continue
		}
		eligibleIdx = append(eligibleIdx, i)
		eligibleUnits = append(eligibleUnits, u)
	}
	if len(eligibleUnits) == 0 {
		return results
	}
	if len(eligibleUnits) == 1 {
		u := eligibleUnits[0]
		out, err := g.answ.Answer(ctx, AnswerInput{Task: task, Unit: u})
		results[eligibleIdx[0]] = unitResult{out: out, err: err}
		return results
	}
	if g.cfg.LogPrompts {
		log.Printf("jev-gateway: batch-json answering %d units", len(eligibleUnits))
	}
	outs, errs := ba.AnswerBatch(ctx, task, eligibleUnits)
	for pos, origIdx := range eligibleIdx {
		var res unitResult
		if pos < len(outs) {
			res.out = outs[pos]
		}
		if pos < len(errs) {
			res.err = errs[pos]
		}
		results[origIdx] = res
	}
	return results
}

// estimateTokens is the shim's deliberately crude token estimate: 4 chars
// per token. It gates only the --max-item-tokens skip (a conservative
// screen against overwhelming the local context), never a scoring decision,
// so it needs no provider fidelity.
func estimateTokens(s string) int { return (len(s) + 3) / 4 }

func truncateForLog(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
