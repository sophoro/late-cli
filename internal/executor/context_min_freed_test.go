package executor

// Phase 2 escalation rule (compaction-min-freed-percent), tested through the
// same in-process httptest harness as context_guard_test.go. Every assertion is
// on a RECORDED call count or flag — compaction invocations, whether a second
// chat/completions POST happened, whether that POST carried the handoff prompt
// and no tools, how many times the handoff hook fired — never on timing.
//
// The cases:
//   - the provider clamps exactly like the handoff-percent provider does;
//   - minEffectiveFreedTokens is a percentage of the WINDOW (and inert at 0);
//   - reactive: a marginal pass buys a subagent its handoff and the root a
//     typed verdict naming the fraction, while an effective pass still buys
//     the retry;
//   - pre-flight: a marginal Stage 1 stops a subagent from paying for Stage 2,
//     while an effective pass, the root, and an ERRORED Stage 1 all keep it;
//   - the handoff is one-shot per session.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"late/internal/client"
	"late/internal/common"
	"late/internal/session"
	"late/internal/tool"
)

// installMinFreedProvider sets the process-wide min-freed provider and restores
// the previous installation at test end (same discipline as
// installHandoffProvider: the guard is process-wide, so no other test in the
// package may observe this one's hook).
func installMinFreedProvider(t *testing.T, fn func() int) {
	t.Helper()
	contextCompactorMu.RLock()
	prev := minFreedPercentProvider
	contextCompactorMu.RUnlock()
	SetMinFreedPercentProvider(fn)
	t.Cleanup(func() { SetMinFreedPercentProvider(prev) })
}

// scriptedCompactor is countingCompactor with a configurable report: the
// min-freed rule is about the SIZE of the savings relative to the declared
// window, so these tests need to choose TokensSaved deliberately. Assertions
// read the recorded requests, never a clock.
type scriptedCompactor struct {
	report CompactionReport
	// errNonEmergency, when set, is returned ONLY by standard passes
	// (Emergency == false): it models a pre-flight Stage-1 walk that died
	// mid-way while leaving the aggressive pass free to run.
	errNonEmergency error

	mu   sync.Mutex
	reqs []ContextCompactionRequest
}

func (c *scriptedCompactor) compact(_ context.Context, req ContextCompactionRequest) (CompactionReport, error) {
	c.mu.Lock()
	c.reqs = append(c.reqs, req)
	c.mu.Unlock()
	if !req.Emergency && c.errNonEmergency != nil {
		return CompactionReport{}, c.errNonEmergency
	}
	return c.report, nil
}

func (c *scriptedCompactor) requests() []ContextCompactionRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]ContextCompactionRequest(nil), c.reqs...)
}

func (c *scriptedCompactor) calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.reqs)
}

// stageTwoRan reports whether the aggressive pre-flight pass ran, identified by
// the TargetPercent only Stage 2 sets.
func (c *scriptedCompactor) stageTwoRan() bool {
	for _, r := range c.requests() {
		if r.TargetPercent != 0 {
			return true
		}
	}
	return false
}

// recordedRequest is one chat/completions POST as the server saw it: enough to
// tell a regular (tools-bearing) turn from the handoff's final no-tools turn by
// CONTENT rather than by ordering luck.
type recordedRequest struct {
	body     string
	hasTools bool
}

// captureServer wraps newRetryServer and records every chat/completions body.
func captureServer(t *testing.T, handle func(w http.ResponseWriter, rec recordedRequest)) (*retryServer, func() []recordedRequest) {
	t.Helper()
	var mu sync.Mutex
	var recs []recordedRequest
	rs := newRetryServer(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		rec := recordedRequest{body: string(raw)}
		var payload map[string]any
		if err := json.Unmarshal(raw, &payload); err == nil {
			if tools, ok := payload["tools"].([]any); ok && len(tools) > 0 {
				rec.hasTools = true
			}
		}
		mu.Lock()
		recs = append(recs, rec)
		mu.Unlock()
		handle(w, rec)
	})
	return rs, func() []recordedRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]recordedRequest(nil), recs...)
	}
}

// handoffSummaryChunk answers the subagent's final no-tools turn.
const handoffSummaryChunk = `{"id":"h1","choices":[{"delta":{"content":"## Completed Work\n- Inspected auth.go"},"finish_reason":"stop"}]}`

func serveHandoffSummary(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", handoffSummaryChunk)
}

// oversizedSubagentHistory is the dump used by the pre-flight cases. With the
// handoff percent pinned to its minimum (50) in those tests, the 1000-token
// window gives softLimit=500 and inputBudget=900, so this history sits inside
// the band where the ladder engages (>= softLimit) but neither the root's
// Stage 3B hard ceiling nor the handoff's truncation headroom fires. Each case
// asserts that precondition on the recorded number rather than trusting it.
func oversizedSubagentHistory() []client.ChatMessage {
	return []client.ChatMessage{
		{Role: "user", Content: client.TextContent("analyze codebase")},
		{Role: "assistant", Content: client.TextContent(strings.Repeat("finding detail alpha beta ", 130))},
	}
}

// requireLadderBand fails the test unless the session's calibrated estimate
// sits in [softLimit, inputBudget) for a 1000-token window at handoff percent
// 50 — the band every pre-flight case below needs to reach Stage 1 without
// tripping Stage 3B. It exists so a fixture can never silently degrade into
// "the ladder never ran" (which would pass a Stage-2-was-skipped assertion for
// the wrong reason).
func requireLadderBand(t *testing.T, sess *session.Session) {
	t.Helper()
	const softLimit, inputBudget = 500, 900
	if est := sess.CalibratedEstimatedTokens(); est < softLimit || est >= inputBudget {
		t.Fatalf("fixture precondition: calibrated tokens = %d, want [%d, %d) for a 1000-token window at handoff percent 50", est, softLimit, inputBudget)
	}
}

// --- Step 2.1: the provider and the floor ------------------------------------

func TestMinFreedPercentProviderClampsLikeHandoffPercent(t *testing.T) {
	installMinFreedProvider(t, nil)
	if got := getMinFreedPercent(); got != defaultMinFreedPercent {
		t.Errorf("getMinFreedPercent() with no provider = %d, want the mirrored default %d", got, defaultMinFreedPercent)
	}
	// Out-of-range and nonsense providers fall back, never clamp to a bound.
	for _, v := range []int{0, 51, -1, 1000} {
		v := v
		installMinFreedProvider(t, func() int { return v })
		if got := getMinFreedPercent(); got != defaultMinFreedPercent {
			t.Errorf("provider returning %d: getMinFreedPercent() = %d, want %d", v, got, defaultMinFreedPercent)
		}
	}
	// In-range values (bounds inclusive) are honored verbatim.
	for _, v := range []int{1, 12, 25, 50} {
		v := v
		installMinFreedProvider(t, func() int { return v })
		if got := getMinFreedPercent(); got != v {
			t.Errorf("provider returning %d: getMinFreedPercent() = %d, want %d", v, got, v)
		}
	}
}

func TestMinEffectiveFreedTokensIsAPercentageOfTheWindow(t *testing.T) {
	installMinFreedProvider(t, nil) // 12
	if got := minEffectiveFreedTokens(0); got != 0 {
		t.Errorf("minEffectiveFreedTokens(0) = %d, want 0 (unknown window ⇒ the rule stays inert)", got)
	}
	if got := minEffectiveFreedTokens(-7); got != 0 {
		t.Errorf("minEffectiveFreedTokens(-7) = %d, want 0", got)
	}
	if got := minEffectiveFreedTokens(10000); got != 1200 {
		t.Errorf("minEffectiveFreedTokens(10000) = %d, want 1200 (12%% of the window)", got)
	}
	installMinFreedProvider(t, func() int { return 25 })
	if got := minEffectiveFreedTokens(10000); got != 2500 {
		t.Errorf("at 25%%: minEffectiveFreedTokens(10000) = %d, want 2500", got)
	}
	// A tiny window still has a floor: integer math must not round it away.
	installMinFreedProvider(t, func() int { return 1 })
	if got := minEffectiveFreedTokens(50); got != 1 {
		t.Errorf("at 1%% of a 50-token window: minEffectiveFreedTokens(50) = %d, want the floor of 1", got)
	}
}

func TestFreedEnoughForWindowAndRanButFreedTooLittle(t *testing.T) {
	installMinFreedProvider(t, nil) // floor of 1200 at a 10000 window

	marginal := contextCompactionOutcome{report: CompactionReport{TokensSaved: 100, MessagesCompacted: 1}}
	if marginal.freedSomething() != true {
		t.Error("sanity: a 100-token pass must still count as freeing something")
	}
	if marginal.freedEnoughForWindow(10000) {
		t.Error("freedEnoughForWindow: 100 of 10000 must be below the 12% floor")
	}
	if !marginal.ranButFreedTooLittle(10000) {
		t.Error("ranButFreedTooLittle: a COMPLETED marginal pass must be judged marginal")
	}

	effective := contextCompactionOutcome{report: CompactionReport{TokensSaved: 2000, MessagesCompacted: 4}}
	if !effective.freedEnoughForWindow(10000) {
		t.Error("freedEnoughForWindow: 2000 of 10000 clears the 12% floor")
	}
	if effective.ranButFreedTooLittle(10000) {
		t.Error("ranButFreedTooLittle: an effective pass must not be judged marginal")
	}

	// Unknown window ⇒ the rule is inert, so the pass keeps today's behaviour.
	if !marginal.freedEnoughForWindow(0) {
		t.Error("freedEnoughForWindow(0): no declared window must mean no floor, not an escalation")
	}

	// A pass that did not complete is never judged: it proved nothing.
	failed := contextCompactionOutcome{err: errors.New("scorer exploded")}
	if failed.freedEnoughForWindow(10000) {
		t.Error("an errored pass cannot free enough")
	}
	if failed.ranButFreedTooLittle(10000) {
		t.Error("ranButFreedTooLittle must be false for an errored pass (Stage 2 keeps its levers)")
	}
	unavailable := contextCompactionOutcome{err: ErrCompactionUnavailable}
	if unavailable.ranButFreedTooLittle(10000) {
		t.Error("ranButFreedTooLittle must be false when the pass never ran")
	}
	// Shadow-mode completed but rewrote nothing: judged marginal (it freed nothing).
	shadow := contextCompactionOutcome{report: CompactionReport{TokensSaved: 9000, ShadowOnly: true}}
	if shadow.freedEnoughForWindow(10000) {
		t.Error("a report-only pass frees nothing and cannot earn the retry")
	}
	if !shadow.ranButFreedTooLittle(10000) {
		t.Error("a completed shadow pass ran and freed too little: it is marginal")
	}
	// Negative savings (executor_adversarial_test.go's pin) stay not-enough.
	grew := contextCompactionOutcome{report: CompactionReport{TokensSaved: -25, MessagesCompacted: 1}}
	if grew.freedEnoughForWindow(10000) || grew.freedSomething() {
		t.Error("negative TokensSaved must never count as freeing enough")
	}
}

func TestContextExceededFreedTooLittleNamesTheFraction(t *testing.T) {
	installMinFreedProvider(t, nil)
	base := &client.ContextExceededError{Reason: "http 400"}
	outcome := contextCompactionOutcome{report: CompactionReport{TokensSaved: 100, MessagesCompacted: 1}}

	err := contextExceededFreedTooLittle(base, outcome, 10000)
	if !isContextExceeded(err) {
		t.Fatalf("error %v must stay classifiable as context-exhaustion", err)
	}
	msg := err.Error()
	if strings.Contains(msg, "\n") {
		t.Errorf("verdict must stay one line (the retry path pipes it through normalizeContextGuidance): %q", msg)
	}
	for _, want := range []string{"100", "10000", "12"} {
		if !strings.Contains(msg, want) {
			t.Errorf("verdict %q must name the freed tokens, the window and the percent floor; missing %q", msg, want)
		}
	}
	if strings.Contains(msg, "freed nothing") {
		t.Errorf("verdict %q must not claim the pass freed nothing — it freed 100 tokens", msg)
	}
}

// --- Step 2.3: the reactive loop ---------------------------------------------

// TestReactiveMarginalPassHandsSubagentOff: a subagent whose emergency pass
// freed 100 of a declared 10000-token window (floor 1200) must NOT get the
// retry — that retried request is the re-prefill the rule refuses — and must go
// straight to its graceful handoff, once.
func TestReactiveMarginalPassHandsSubagentOff(t *testing.T) {
	installMinFreedProvider(t, nil)
	compactor := &scriptedCompactor{report: CompactionReport{TokensSaved: 100, MessagesCompacted: 1}}
	installCompactor(t, compactor.compact)
	var hookCalls atomic.Int64
	installHandoffHook(t, func(string) { hookCalls.Add(1) })

	rs, requests := captureServer(t, func(w http.ResponseWriter, rec recordedRequest) {
		if !rec.hasTools {
			serveHandoffSummary(w) // the handoff's final no-tools turn
			return
		}
		serveStatus(w, http.StatusBadRequest, "This model's maximum context length is 8192 tokens")
	})

	subSess := session.NewSubagentSession(mustContextClient(t, rs.server.URL, 10000), "",
		[]client.ChatMessage{{Role: "user", Content: client.TextContent("subagent task")}}, "sys")
	var todos []tool.Todo
	subSess.Registry.Register(tool.ListTodosTool{Todos: &todos})

	ctx := context.WithValue(noRetryCtx(t), common.OrchestratorIDKey, "sub-1")
	res, err := RunLoop(ctx, subSess, 1, nil, nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("RunLoop err = %v, want the clean handoff", err)
	}
	if !strings.Contains(res, "Inspected auth.go") {
		t.Errorf("result = %q, want the streamed handoff summary", res)
	}
	if !subSess.ContextHandedOff() {
		t.Error("ContextHandedOff() = false, want true")
	}
	if got := compactor.calls(); got != 1 {
		t.Errorf("compactor ran %d times, want exactly 1 (a marginal pass buys no second round)", got)
	}
	if reqs := compactor.requests(); len(reqs) != 1 || !reqs[0].Emergency {
		t.Errorf("compaction requests = %+v, want one emergency pass", compactor.requests())
	}
	if got := hookCalls.Load(); got != 1 {
		t.Errorf("handoff hook fired %d times, want exactly 1", got)
	}
	sent := requests()
	if len(sent) != 2 {
		t.Fatalf("server saw %d POSTs, want exactly 2: the doomed request + the handoff (%+v)", len(sent), summarize(sent))
	}
	if !sent[0].hasTools {
		t.Error("the first POST should be the regular tool-bearing turn")
	}
	if sent[1].hasTools {
		t.Error("the escalation turn must be the no-tools handoff request")
	}
	if !strings.Contains(sent[1].body, "CONTEXT LIMIT HANDOFF REQUIRED") {
		t.Error("the second POST must carry the handoff prompt, not a plain retry of the old turn")
	}
}

// TestReactiveEffectivePassStillRetries is the control: 2000 of 10000 clears
// the 1200-token floor, so the retry is still bought and no handoff happens.
func TestReactiveEffectivePassStillRetries(t *testing.T) {
	installMinFreedProvider(t, nil)
	compactor := &scriptedCompactor{report: CompactionReport{TokensSaved: 2000, MessagesCompacted: 4}}
	installCompactor(t, compactor.compact)
	var hookCalls atomic.Int64
	installHandoffHook(t, func(string) { hookCalls.Add(1) })

	var served atomic.Int64
	rs, requests := captureServer(t, func(w http.ResponseWriter, rec recordedRequest) {
		if !rec.hasTools {
			serveHandoffSummary(w)
			return
		}
		if served.Add(1) == 1 {
			serveStatus(w, http.StatusBadRequest, "This model's maximum context length is 8192 tokens")
			return
		}
		serveSSE(w)
	})

	subSess := session.NewSubagentSession(mustContextClient(t, rs.server.URL, 10000), "",
		[]client.ChatMessage{{Role: "user", Content: client.TextContent("subagent task")}}, "sys")
	var todos []tool.Todo
	subSess.Registry.Register(tool.ListTodosTool{Todos: &todos})

	ctx := context.WithValue(noRetryCtx(t), common.OrchestratorIDKey, "sub-1")
	res, err := RunLoop(ctx, subSess, 1, nil, nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("RunLoop err = %v", err)
	}
	if res != "Hello world" {
		t.Errorf("result = %q, want %q (the retry must still happen for an effective pass)", res, "Hello world")
	}
	sent := requests()
	if len(sent) != 2 || !sent[1].hasTools {
		t.Fatalf("server saw %d POSTs (%+v), want 2 tool-bearing ones (doomed + retry)", len(sent), summarize(sent))
	}
	if got := compactor.calls(); got != 1 {
		t.Errorf("compactor ran %d times, want 1", got)
	}
	if got := hookCalls.Load(); got != 0 {
		t.Errorf("handoff hook fired %d times, want 0 (nothing escalated)", got)
	}
	if subSess.ContextHandedOff() {
		t.Error("an effective pass must not mark the session handed off")
	}
}

// TestReactiveMarginalRootStopsAndNamesTheFraction: the root has no handoff
// target, so a marginal pass ends the run with a verdict that says which
// fraction it refused to chase — and still types as context exhaustion.
func TestReactiveMarginalRootStopsAndNamesTheFraction(t *testing.T) {
	installMinFreedProvider(t, nil)
	compactor := &scriptedCompactor{report: CompactionReport{TokensSaved: 100, MessagesCompacted: 1}}
	installCompactor(t, compactor.compact)

	rs := newRetryServer(t, func(w http.ResponseWriter, r *http.Request) {
		serveStatus(w, http.StatusBadRequest, "This model's maximum context length is 8192 tokens")
	})

	sess := newRetryTestSession(t, rs.server.URL)
	sess.SetClient(mustContextClient(t, rs.server.URL, 10000))

	_, err := RunLoop(noRetryCtx(t), sess, 1, nil, nil, nil, nil, nil, nil, nil)
	if err == nil {
		t.Fatal("RunLoop returned nil, want the typed context-exhaustion failure")
	}
	if !isContextExceeded(err) {
		t.Fatalf("error %v must still satisfy isContextExceeded", err)
	}
	msg := err.Error()
	for _, want := range []string{"100", "10000", "12"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q must name the freed tokens, the window and the floor; missing %q", msg, want)
		}
	}
	if strings.Contains(msg, "freed nothing") {
		t.Errorf("error %q must not claim the pass freed nothing", msg)
	}
	if got := rs.postCount(); got != 1 {
		t.Errorf("server got %d POSTs, want 1 — the retry IS the re-prefill being refused", got)
	}
	if got := compactor.calls(); got != 1 {
		t.Errorf("compactor ran %d times, want exactly 1", got)
	}
}

// TestUnknownWindowKeepsTodayReactiveBehavior: ContextSize()==0 means no
// fraction exists, so even a 1-token pass still earns the retry it always did.
func TestUnknownWindowKeepsTodayReactiveBehavior(t *testing.T) {
	installMinFreedProvider(t, nil)
	compactor := &scriptedCompactor{report: CompactionReport{TokensSaved: 1}}
	installCompactor(t, compactor.compact)

	var served atomic.Int64
	rs := newRetryServer(t, func(w http.ResponseWriter, r *http.Request) {
		if served.Add(1) == 1 {
			serveStatus(w, http.StatusBadRequest, "This model's maximum context length is 8192 tokens")
			return
		}
		serveSSE(w)
	})

	sess := newRetryTestSession(t, rs.server.URL) // window unknown (0)
	res, err := RunLoop(noRetryCtx(t), sess, 1, nil, nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("RunLoop err = %v", err)
	}
	if res != "Hello world" {
		t.Errorf("result = %q, want %q (dark trigger: no window, no escalation)", res, "Hello world")
	}
	if got := rs.postCount(); got != 2 {
		t.Errorf("server got %d POSTs, want 2 (doomed request + the retry a 1-token pass still earns)", got)
	}
	if got := compactor.calls(); got != 1 {
		t.Errorf("compactor ran %d times, want 1", got)
	}
}

// --- Step 2.4: the pre-flight ladder ----------------------------------------

// TestPreFlightMarginalStageOneSkipsStageTwoForSubagent: a subagent whose
// standard pass freed 100 of 1000 (floor 120) must not pay for the aggressive
// eviction pass; Stage 3A's summary is the escalation target.
func TestPreFlightMarginalStageOneSkipsStageTwoForSubagent(t *testing.T) {
	installMinFreedProvider(t, nil)
	compactor := &scriptedCompactor{report: CompactionReport{TokensSaved: 100, MessagesCompacted: 1}}
	installCompactor(t, compactor.compact)
	installHandoffProvider(t, func() int { return 50 }) // softLimit 500, inputBudget 900 of 1000

	rs, requests := captureServer(t, func(w http.ResponseWriter, rec recordedRequest) {
		if !rec.hasTools {
			serveHandoffSummary(w)
			return
		}
		serveSSE(w)
	})

	subSess := session.NewSubagentSession(mustContextClient(t, rs.server.URL, 1000), "", oversizedSubagentHistory(), "sys")
	var todos []tool.Todo
	subSess.Registry.Register(tool.ListTodosTool{Todos: &todos})
	requireLadderBand(t, subSess)

	res, err := RunLoop(noRetryCtx(t), subSess, 3, nil, nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("RunLoop err = %v, want the clean handoff", err)
	}
	if !strings.Contains(res, "Inspected auth.go") {
		t.Errorf("result = %q, want the handoff summary (Stage 3A is the escalation target)", res)
	}
	for _, r := range compactor.requests() {
		if r.TargetPercent != 0 {
			t.Fatalf("Stage 2 ran (%+v) after a marginal Stage 1 — the subagent paid for eviction it should skip", compactor.requests())
		}
	}
	var stageOne int
	for _, r := range compactor.requests() {
		if !r.Emergency && r.TargetPercent == 0 && r.TruncateTailToTokens == 0 {
			stageOne++
		}
	}
	if stageOne != 1 {
		t.Errorf("standard pre-flight passes = %d, want exactly 1 (%+v)", stageOne, compactor.requests())
	}
	if got := len(requests()); got != 1 {
		t.Errorf("server saw %d POSTs, want exactly 1 (the no-tools handoff turn)", got)
	}
}

// TestPreFlightKeepsStageTwo covers the three shapes that must still reach the
// aggressive pass, so the skip cannot widen into a lost recovery lever.
func TestPreFlightKeepsStageTwo(t *testing.T) {
	installMinFreedProvider(t, nil) // floor 120 of a 1000-token window

	t.Run("subagent with an effective Stage 1", func(t *testing.T) {
		compactor := &scriptedCompactor{report: CompactionReport{TokensSaved: 500, MessagesCompacted: 3}}
		installCompactor(t, compactor.compact)
		installHandoffProvider(t, func() int { return 50 })
		rs, _ := captureServer(t, func(w http.ResponseWriter, rec recordedRequest) {
			if !rec.hasTools {
				serveHandoffSummary(w)
				return
			}
			serveSSE(w)
		})
		subSess := session.NewSubagentSession(mustContextClient(t, rs.server.URL, 1000), "", oversizedSubagentHistory(), "sys")
		var todos []tool.Todo
		subSess.Registry.Register(tool.ListTodosTool{Todos: &todos})
		requireLadderBand(t, subSess)
		if _, err := RunLoop(noRetryCtx(t), subSess, 3, nil, nil, nil, nil, nil, nil, nil); err != nil {
			t.Fatalf("RunLoop err = %v", err)
		}
		if !compactor.stageTwoRan() {
			t.Errorf("Stage 2 was skipped after an EFFECTIVE Stage 1: %+v", compactor.requests())
		}
	})

	t.Run("root keeps its last lever", func(t *testing.T) {
		compactor := &scriptedCompactor{report: CompactionReport{TokensSaved: 100, MessagesCompacted: 1}}
		installCompactor(t, compactor.compact)
		installHandoffProvider(t, func() int { return 50 })
		rs := newRetryServer(t, func(w http.ResponseWriter, r *http.Request) { serveSSE(w) })
		sess := newRetryTestSession(t, rs.server.URL)
		sess.SetClient(mustContextClient(t, rs.server.URL, 1000))
		sess.History = append(sess.History, oversizedSubagentHistory()...)
		requireLadderBand(t, sess)
		if _, err := RunLoop(noRetryCtx(t), sess, 1, nil, nil, nil, nil, nil, nil, nil); err != nil {
			t.Fatalf("root turn must stay recoverable, got err = %v", err)
		}
		if !compactor.stageTwoRan() {
			t.Errorf("Stage 2 was skipped for the ROOT (%+v): it has no handoff target, so this would be a ContextExceededError instead of a turn", compactor.requests())
		}
	})

	t.Run("errored Stage 1 proves nothing", func(t *testing.T) {
		compactor := &scriptedCompactor{
			report:          CompactionReport{TokensSaved: 500},
			errNonEmergency: errors.New("stage 1 walk exploded"),
		}
		installCompactor(t, compactor.compact)
		installHandoffProvider(t, func() int { return 50 })
		rs, _ := captureServer(t, func(w http.ResponseWriter, rec recordedRequest) {
			if !rec.hasTools {
				serveHandoffSummary(w)
				return
			}
			serveSSE(w)
		})
		subSess := session.NewSubagentSession(mustContextClient(t, rs.server.URL, 1000), "", oversizedSubagentHistory(), "sys")
		var todos []tool.Todo
		subSess.Registry.Register(tool.ListTodosTool{Todos: &todos})
		requireLadderBand(t, subSess)
		if _, err := RunLoop(noRetryCtx(t), subSess, 3, nil, nil, nil, nil, nil, nil, nil); err != nil {
			t.Fatalf("RunLoop err = %v", err)
		}
		if !compactor.stageTwoRan() {
			t.Errorf("Stage 2 was skipped after a FAILED Stage 1 (%+v): the aggressive pass holds levers Stage 1 never reached", compactor.requests())
		}
		var sawFailedStageOne bool
		for _, r := range compactor.requests() {
			if !r.Emergency && r.TargetPercent == 0 {
				sawFailedStageOne = true
			}
		}
		if !sawFailedStageOne {
			t.Error("the fixture must actually run a standard Stage-1 pass for this case to mean anything")
		}
	})
}

// --- Step 2.5: one handoff per session --------------------------------------

func TestPerformSubagentHandoffIsOneShot(t *testing.T) {
	rs, requests := captureServer(t, func(w http.ResponseWriter, rec recordedRequest) {
		serveHandoffSummary(w)
	})
	installCompactor(t, nil)
	var hookCalls atomic.Int64
	installHandoffHook(t, func(string) { hookCalls.Add(1) })

	subSess := session.NewSubagentSession(mustContextClient(t, rs.server.URL, 1000), "",
		[]client.ChatMessage{{Role: "user", Content: client.TextContent("analyze codebase")}}, "sys")
	ctx := context.WithValue(noRetryCtx(t), common.OrchestratorIDKey, "sub-1")

	first := performSubagentHandoff(ctx, subSess, nil, 1000, inputBudgetFor(1000))
	if !strings.Contains(first, "Inspected auth.go") {
		t.Fatalf("first handoff = %q, want the streamed summary", first)
	}
	// Every reachable escalation can land here a second time; the guard is what
	// stops it paying for another full re-prefill.
	second := performSubagentHandoff(ctx, subSess, nil, 1000, inputBudgetFor(1000))
	if !strings.Contains(second, "Subagent stopped at context threshold") {
		t.Errorf("second handoff = %q, want the LOCAL digest (no second stream)", second)
	}
	if strings.Contains(first, "Subagent stopped at context threshold") {
		t.Error("the first handoff must be the streamed summary, not the local digest")
	}
	if got := len(requests()); got != 1 {
		t.Errorf("server saw %d POSTs, want exactly 1 — the guard must prevent a second no-tools stream", got)
	}
	if got := hookCalls.Load(); got != 1 {
		t.Errorf("handoff hook fired %d times, want 1 (the TUI counter must not double-count)", got)
	}
}

// summarize renders recorded requests compactly for failure messages.
func summarize(recs []recordedRequest) string {
	var b strings.Builder
	for i, r := range recs {
		fmt.Fprintf(&b, "[%d tools=%v len=%d] ", i, r.hasTools, len(r.body))
	}
	return b.String()
}
