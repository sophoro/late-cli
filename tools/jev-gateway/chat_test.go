package main

// Chat answerer tests against a scripted fake of an OpenAI-compatible
// server: the softmax math, every degradation rung (emitted-token-only,
// no-logprobs clamp, unparseable→fail-open), the constraint-rejection
// latch, choice probability assembly, and the availability classification.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeChat records every request and replays scripted responses.
type fakeChat struct {
	mu       sync.Mutex
	requests []map[string]any
	// respond picks the reply for the Nth (1-based) request.
	respond func(n int, body map[string]any) (int, string)
}

func (f *fakeChat) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var m map[string]any
	_ = json.Unmarshal(body, &m)
	f.mu.Lock()
	f.requests = append(f.requests, m)
	n := len(f.requests)
	f.mu.Unlock()
	status, resp := f.respond(n, m)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, resp)
}

func (f *fakeChat) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func newFakeServer(t *testing.T, f *fakeChat) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return srv
}

func chatFor(srv *httptest.Server, jsonMode bool) Answerer {
	a, err := newChatAnswerer(chatConfig{BaseURL: srv.URL + "/v1", Model: "qwen-test", JSON: jsonMode})
	if err != nil {
		panic(err)
	}
	return a
}

func noulInput() AnswerInput {
	return AnswerInput{
		Task: "Ship the release",
		Unit: Unit{
			Key:  "seg-1",
			Item: Item{Ref: "seg-1", Text: "alpha text"},
			Q: Question{Type: TypeNoul,
				Instructions: "Considering item seg-1 only: will this be needed?",
				Criteria:     json.RawMessage(`{"true":"concrete facts","false":"noise"}`)},
		},
	}
}

func chatReply(content string, logprobs string, in, out int) string {
	lp := ""
	if logprobs != "" {
		lp = `"logprobs":{"content":` + logprobs + `},`
	}
	c, _ := json.Marshal(content) // content may itself be JSON ({"p":…})
	return `{"choices":[{"index":0,"message":{"role":"assistant","content":` + string(c) + `},` + lp +
		`"finish_reason":"stop"}],"usage":{"prompt_tokens":` + itoa(in) + `,"completion_tokens":` + itoa(out) + `}}`
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestChat_NoulLogprobSoftmax(t *testing.T) {
	f := &fakeChat{respond: func(int, map[string]any) (int, string) {
		return 200, chatReply("yes",
			`[{"token":"yes","logprob":-0.5,"top_logprobs":[{"token":"yes","logprob":-0.5},{"token":"no","logprob":-2.0}]}]`, 7, 1)
	}}
	srv := newFakeServer(t, f)
	res, err := chatFor(srv, false).Answer(context.Background(), noulInput())
	if err != nil {
		t.Fatal(err)
	}
	var na NoulAnswer
	if err := json.Unmarshal(res.Payload, &na); err != nil {
		t.Fatal(err)
	}
	if math.Abs(na.Noul-sigmoid(1.5)) > 1e-6 {
		t.Errorf("noul = %v, want softmax sigmoid(1.5) = %v", na.Noul, sigmoid(1.5))
	}
	if res.PromptTokens != 7 || res.CompletionTokens != 1 {
		t.Errorf("usage = %d/%d, want 7/1", res.PromptTokens, res.CompletionTokens)
	}
	// Request shaping: temperature 0, logprobs asked, grammar constrained,
	// and the question wording passed VERBATIM into the prompt.
	req := f.requests[0]
	if req["temperature"].(float64) != 0 {
		t.Error("temperature must be 0")
	}
	if req["logprobs"] != true {
		t.Error("logprobs must be requested")
	}
	if g, _ := req["grammar"].(string); !strings.Contains(g, `[yY][eE][sS]`) {
		t.Errorf("grammar = %v", req["grammar"])
	}
	prompt, _ := json.Marshal(req["messages"])
	for _, want := range []string{
		"Ship the release",
		"alpha text",
		"Considering item seg-1 only: will this be needed?",
		`\"yes\" means: concrete facts`,
		`\"no\" means: noise`,
	} {
		if !strings.Contains(string(prompt), want) {
			t.Errorf("prompt missing %q: %s…", want, prompt[:min(len(prompt), 400)])
		}
	}
}

func TestChat_NoulEmittedTokenOnly(t *testing.T) {
	// Logprobs report only the emitted token ("no"): the missing side gets
	// the soft floor, so the verdict lands near zero, never exactly 0/1.
	f := &fakeChat{respond: func(int, map[string]any) (int, string) {
		return 200, chatReply("no", `[{"token":"no","logprob":-0.1}]`, 5, 1)
	}}
	srv := newFakeServer(t, f)
	res, err := chatFor(srv, false).Answer(context.Background(), noulInput())
	if err != nil {
		t.Fatal(err)
	}
	var na NoulAnswer
	_ = json.Unmarshal(res.Payload, &na)
	if na.Noul > 0.01 {
		t.Errorf("noul = %v, want near 0", na.Noul)
	}
}

func TestChat_NoulNoLogprobsClamp(t *testing.T) {
	f := &fakeChat{respond: func(int, map[string]any) (int, string) { return 200, chatReply("Yes", "", 5, 1) }}
	srv := newFakeServer(t, f)
	res, err := chatFor(srv, false).Answer(context.Background(), noulInput())
	if err != nil {
		t.Fatal(err)
	}
	var na NoulAnswer
	_ = json.Unmarshal(res.Payload, &na)
	if na.Noul != degradedYes {
		t.Errorf("noul = %v, want the %v clamp", na.Noul, degradedYes)
	}
}

func TestChat_NoulUnparseableFailsOpen(t *testing.T) {
	f := &fakeChat{respond: func(int, map[string]any) (int, string) { return 200, chatReply("perhaps!?", "", 5, 2) }}
	srv := newFakeServer(t, f)
	if _, err := chatFor(srv, false).Answer(context.Background(), noulInput()); err == nil {
		t.Fatal("want an unparseable-answer error (the key gets omitted, late keeps)")
	}
}

func TestChat_ConstraintRejectionLatches(t *testing.T) {
	f := &fakeChat{respond: func(n int, body map[string]any) (int, string) {
		if _, has := body["grammar"]; has && n == 1 {
			return 422, `{"error":"unknown field grammar"}`
		}
		return 200, chatReply("yes", `[{"token":"yes","logprob":-0.5,"top_logprobs":[{"token":"yes","logprob":-0.5},{"token":"no","logprob":-2.0}]}]`, 5, 1)
	}}
	srv := newFakeServer(t, f)
	a := chatFor(srv, false)
	if _, err := a.Answer(context.Background(), noulInput()); err != nil {
		t.Fatal(err)
	}
	if f.count() != 2 {
		t.Fatalf("requests = %d, want the grammar retry", f.count())
	}
	if _, has := f.requests[1]["grammar"]; has {
		t.Error("retry must drop the constraint fields")
	}
	// Latched: the NEXT call never sends grammar again.
	if _, err := a.Answer(context.Background(), noulInput()); err != nil {
		t.Fatal(err)
	}
	if f.count() != 3 {
		t.Fatalf("requests = %d, want one more (no retry needed post-latch)", f.count())
	}
	if _, has := f.requests[2]["grammar"]; has {
		t.Error("grammar came back after the latch")
	}
}

func TestChat_JsonMode(t *testing.T) {
	f := &fakeChat{respond: func(int, map[string]any) (int, string) { return 200, chatReply(`{"p": 73}`, "", 9, 3) }}
	srv := newFakeServer(t, f)
	res, err := chatFor(srv, true).Answer(context.Background(), noulInput())
	if err != nil {
		t.Fatal(err)
	}
	var na NoulAnswer
	_ = json.Unmarshal(res.Payload, &na)
	if na.Noul != 0.73 {
		t.Errorf("noul = %v, want 0.73", na.Noul)
	}
	if _, has := f.requests[0]["response_format"]; !has {
		t.Error("json mode must offer response_format")
	}
}

func TestChat_JsonModeProseFallback(t *testing.T) {
	f := &fakeChat{respond: func(int, map[string]any) (int, string) { return 200, chatReply(`Sure — p = 42.`, "", 9, 6) }}
	srv := newFakeServer(t, f)
	res, err := chatFor(srv, true).Answer(context.Background(), noulInput())
	if err != nil {
		t.Fatal(err)
	}
	var na NoulAnswer
	_ = json.Unmarshal(res.Payload, &na)
	if na.Noul != 0.42 {
		t.Errorf("noul = %v, want 0.42 from prose", na.Noul)
	}
}

func choiceInput() AnswerInput {
	return AnswerInput{
		Task: "t",
		Unit: Unit{
			Key: "r:type", Dim: "type",
			Item: Item{Ref: "r", Text: "some output"},
			Q: Question{Type: TypeChoice, Instructions: "what kind?",
				Criteria: json.RawMessage(`{"alpha":"a thing","beta":"b thing","gamma":"g thing"}`)},
		},
	}
}

func TestChat_ChoiceProbabilities(t *testing.T) {
	f := &fakeChat{respond: func(int, map[string]any) (int, string) {
		return 200, chatReply("alpha",
			`[{"token":"alpha","logprob":-0.2,"top_logprobs":[`+
				`{"token":"alpha","logprob":-0.2},{"token":"beta","logprob":-1.5},{"token":"gamma","logprob":-3.0}]}]`, 4, 1)
	}}
	srv := newFakeServer(t, f)
	res, err := chatFor(srv, false).Answer(context.Background(), choiceInput())
	if err != nil {
		t.Fatal(err)
	}
	var ca ChoiceAnswer
	_ = json.Unmarshal(res.Payload, &ca)
	if ca.Choice != "alpha" {
		t.Errorf("choice = %q", ca.Choice)
	}
	total := math.Exp(-0.2) + math.Exp(-1.5) + math.Exp(-3.0)
	wantA := math.Exp(-0.2) / total
	if math.Abs(ca.Probabilities["alpha"]-wantA) > 1e-5 {
		t.Errorf("probs = %v, want alpha≈%v", ca.Probabilities, wantA)
	}
	if len(ca.Probabilities) != 3 {
		t.Errorf("probs = %v, want all three options", ca.Probabilities)
	}
}

func TestChat_ChoiceMultiTokenNilProbs(t *testing.T) {
	// The forced option spans tokens: top_logprobs carry fragments that
	// match no option name — probabilities must be OMITTED (late supports
	// nil), and the emitted text decides the pick.
	f := &fakeChat{respond: func(int, map[string]any) (int, string) {
		return 200, chatReply("test_output",
			`[{"token":"test","logprob":-0.1,"top_logprobs":[{"token":"test","logprob":-0.1},{"token":"def","logprob":-4}]}]`, 4, 2)
	}}
	srv := newFakeServer(t, f)
	in := choiceInput()
	in.Unit.Q.Criteria = json.RawMessage(`{"test_output":"tests running","source_code":"code"}`)
	res, err := chatFor(srv, false).Answer(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	var ca ChoiceAnswer
	_ = json.Unmarshal(res.Payload, &ca)
	if ca.Choice != "test_output" {
		t.Errorf("choice = %q", ca.Choice)
	}
	if ca.Probabilities != nil {
		t.Errorf("probabilities = %v, want omitted", ca.Probabilities)
	}
	if strings.Contains(string(res.Payload), "probabilities") {
		t.Errorf("marshaled payload should omit probabilities: %s", res.Payload)
	}
}

func TestChat_ChoiceGarbageFails(t *testing.T) {
	f := &fakeChat{respond: func(int, map[string]any) (int, string) {
		return 200, chatReply("purple", `[{"token":"purple","logprob":-0.2}]`, 4, 1)
	}}
	srv := newFakeServer(t, f)
	if _, err := chatFor(srv, false).Answer(context.Background(), choiceInput()); err == nil {
		t.Error("want an error when the answer names no option")
	}
}

func TestChat_AvailabilityClassification(t *testing.T) {
	f := &fakeChat{respond: func(int, map[string]any) (int, string) { return 503, `overloaded` }}
	srv := newFakeServer(t, f)
	if _, err := chatFor(srv, false).Answer(context.Background(), noulInput()); !errors.Is(err, ErrUnavailable) {
		t.Errorf("503 error = %v, want ErrUnavailable", err)
	}
	f2 := &fakeChat{respond: func(int, map[string]any) (int, string) { return 400, `bad request forever` }}
	srv2 := newFakeServer(t, f2)
	// Unconstrained 400 (after the latch burns on the first attempt): still
	// a per-key failure, NOT availability.
	if _, err := chatFor(srv2, false).Answer(context.Background(), noulInput()); errors.Is(err, ErrUnavailable) {
		t.Errorf("persistent 400 = %v, want a per-key failure", err)
	}
	// Closed connection: availability-class.
	dead := httptest.NewServer(&fakeChat{})
	url := dead.URL
	dead.Close()
	if _, err := chatForURL(url, false).Answer(context.Background(), noulInput()); !errors.Is(err, ErrUnavailable) {
		t.Errorf("dial failure = %v, want ErrUnavailable", err)
	}
}

func chatForURL(url string, jsonMode bool) Answerer {
	a, _ := newChatAnswerer(chatConfig{BaseURL: url + "/v1", Model: "qwen-test", JSON: jsonMode})
	return a
}

func TestChat_ConfigValidation(t *testing.T) {
	if _, err := newChatAnswerer(chatConfig{BaseURL: "http://x/v1", Model: ""}); err == nil {
		t.Error("missing --chat-model must be rejected")
	}
	if _, err := newChatAnswerer(chatConfig{BaseURL: "", Model: "m"}); err == nil {
		t.Error("missing --chat-url must be rejected")
	}
}

// TestGateway_ChatModeEndToEnd drives the full handler in logprob mode:
// the golden profile request in, five decoded answers out through the
// scripted fake chat.
func TestGateway_ChatModeEndToEnd(t *testing.T) {
	f := &fakeChat{respond: func(_ int, body map[string]any) (int, string) {
		msgs, _ := body["messages"].([]any)
		prompt, _ := msgs[0].(map[string]any)["content"].(string)
		if i := strings.Index(prompt, "Options:\n"); i >= 0 {
			// Answer with the prompt's first listed option (before any ':').
			opt := strings.TrimPrefix(strings.SplitN(prompt[i+9:], "\n", 2)[0], "- ")
			if j := strings.Index(opt, ":"); j > 0 {
				opt = opt[:j]
			}
			return 200, chatReply(opt, `[{"token":"`+opt+`","logprob":-0.2,"top_logprobs":[{"token":"`+opt+`","logprob":-0.2},{"token":"other_opt","logprob":-1.5}]}]`, 4, 1)
		}
		return 200, chatReply("yes", `[{"token":"yes","logprob":-0.2,"top_logprobs":[{"token":"yes","logprob":-0.2},{"token":"no","logprob":-3.0}]}]`, 6, 1)
	}}
	chatSrv := newFakeServer(t, f)
	gw := httptest.NewServer(NewGateway(ServerConfig{MaxConcurrency: 4}, chatFor(chatSrv, false)))
	defer gw.Close()

	resp := postJSON(t, gw.URL, readGolden(t, "request_profile.json"), "")
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	d := decode(t, resp)
	if len(d.Answers) != 5 {
		t.Fatalf("answers = %d, want 5: %v", len(d.Answers), d.Answers)
	}
	if d.Usage.InputTokens == 0 || d.Usage.OutputTokens == 0 {
		t.Errorf("usage envelope empty: %+v", d.Usage)
	}
}

func TestGateway_BatchJSONEndToEndAndRetryFallback(t *testing.T) {
	var authHeaders []string
	var bodies []map[string]any
	f := &fakeChat{respond: func(attempt int, body map[string]any) (int, string) {
		bodies = append(bodies, body)
		// First call: simulate server rejecting response_format or mangling JSON -> retry without response_format.
		if _, hasRF := body["response_format"]; hasRF {
			return 200, chatReply(`not valid json at all`, "", 10, 2)
		}
		return 200, chatReply("```json\n{\"o:cafe1234:keep\":{\"p\":80},\"o:cafe1234:injection\":{\"p\":5},\"o:cafe1234:type\":{\"answer\":\"source_code\"},\"o:cafe1234:role\":{\"answer\":\"change_site\"}}\n```", "", 120, 30)
	}}

	chatSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeaders = append(authHeaders, r.Header.Get("Authorization"))
		f.ServeHTTP(w, r)
	}))
	defer chatSrv.Close()

	ans, err := newChatAnswerer(chatConfig{
		BaseURL:   chatSrv.URL + "/v1",
		Model:     "cloud-judge",
		APIKey:    "super-secret-token",
		JSON:      true,
		BatchJSON: true,
	})
	if err != nil {
		t.Fatalf("newChatAnswerer error = %v", err)
	}
	gw := httptest.NewServer(NewGateway(ServerConfig{MaxConcurrency: 4}, ans))
	defer gw.Close()

	// Golden profile request has 5 keys; our fake omits o:cafe1234:lifetime (partial fail-open!).
	resp := postJSON(t, gw.URL, readGolden(t, "request_profile.json"), "")
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	d := decode(t, resp)
	if len(d.Answers) != 4 {
		t.Fatalf("answers = %d, want 4 (omitting unreturned key): %v", len(d.Answers), d.Answers)
	}
	// Token usage must NOT be double-counted across the 4 answered keys.
	if d.Usage.InputTokens != 120 || d.Usage.OutputTokens != 30 {
		t.Errorf("usage = %+v, want exact single-call 120 in / 30 out", d.Usage)
	}
	// Verify system template catalog + Bearer header + secret scrubbing.
	if len(bodies) != 2 {
		t.Fatalf("chat attempts = %d, want 2 (json_object failure + unconstrained retry)", len(bodies))
	}
	msgs, _ := bodies[0]["messages"].([]any)
	sysMsg := msgs[0].(map[string]any)["content"].(string)
	if !strings.Contains(sysMsg, "TEMPLATES:") || !strings.Contains(sysMsg, "T1 ") {
		t.Errorf("expected TEMPLATES catalog in system message, got:\n%s", sysMsg)
	}
	for _, ah := range authHeaders {
		if ah != "Bearer super-secret-token" {
			t.Errorf("Authorization header = %q, want Bearer token", ah)
		}
	}
	if clean := ans.scrubSecret("error with super-secret-token inside"); strings.Contains(clean, "super-secret-token") {
		t.Errorf("scrubSecret leaked API key: %q", clean)
	}

	// Verify multi-item deduplication collapses per-item prefixes onto one T1 template.
	sysDedup, userDedup, errsDedup := buildBatchPrompts("task", []Unit{
		{
			Key:  "seg-1",
			Item: Item{Ref: "seg-1", Text: "first"},
			Q: Question{
				Type:         TypeNoul,
				Instructions: "Considering item seg-1 only: Keep?",
				Criteria:     json.RawMessage(`{"true":"yes","false":"no"}`),
			},
		},
		{
			Key:  "seg-2",
			Item: Item{Ref: "seg-2", Text: "second"},
			Q: Question{
				Type:         TypeNoul,
				Instructions: "Considering item seg-2 only: Keep?",
				Criteria:     json.RawMessage(`{"true":"yes","false":"no"}`),
			},
		},
	})
	for i, e := range errsDedup {
		if e != nil {
			t.Fatalf("dedup unit %d err = %v", i, e)
		}
	}
	if strings.Contains(sysDedup, "T2 ") || !strings.Contains(sysDedup, "T1 [noul]: Keep?") {
		t.Errorf("expected both items to collapse into single T1 template, got:\n%s", sysDedup)
	}
	if !strings.Contains(userDedup, `"seg-1": T1 on item seg-1`) || !strings.Contains(userDedup, `"seg-2": T1 on item seg-2`) {
		t.Errorf("expected both questions to reference T1, got:\n%s", userDedup)
	}
}
