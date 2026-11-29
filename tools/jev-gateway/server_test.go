package main

// Server tests: the degraded-path contract (plan §4) — 200/partial/503/400/
// 401/405, the size gate, the deadline, and the usage envelope — driven
// through the real HTTP stack with the static answerer and scripted fakes.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func postJSON(t *testing.T, url string, body []byte, bearer string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func profileRequest(t *testing.T) []byte { return readGolden(t, "request_profile.json") }

type decodedResponse struct {
	Answers map[string]json.RawMessage `json:"answers"`
	Usage   Usage                      `json:"usage"`
}

func decode(t *testing.T, resp *http.Response) decodedResponse {
	t.Helper()
	body, _ := io.ReadAll(resp.Body)
	var d decodedResponse
	if err := json.Unmarshal(body, &d); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return d
}

func TestServer_StaticProfileRoundTrip(t *testing.T) {
	srv := httptest.NewServer(NewGateway(ServerConfig{}, StaticAnswerer{}))
	defer srv.Close()
	resp := postJSON(t, srv.URL, profileRequest(t), "")
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	d := decode(t, resp)
	if len(d.Answers) != 5 {
		t.Fatalf("answers = %d, want 5: %v", len(d.Answers), d.Answers)
	}
	var keep NoulAnswer
	if err := json.Unmarshal(d.Answers["o:cafe1234:keep"], &keep); err != nil || keep.Noul != 0.5 {
		t.Errorf("keep = %s (%v), want noul 0.5", d.Answers["o:cafe1234:keep"], err)
	}
	var life ChoiceAnswer
	if err := json.Unmarshal(d.Answers["o:cafe1234:lifetime"], &life); err != nil || life.Choice != "permanent" {
		t.Errorf("lifetime = %s (%v), want the alphabetically-first option", d.Answers["o:cafe1234:lifetime"], err)
	}
	if d.Usage.TotalTokens != 0 {
		t.Errorf("static mode should bill nothing, got %+v", d.Usage)
	}
}

func TestServer_MethodAndAuth(t *testing.T) {
	gw := NewGateway(ServerConfig{APIKey: "s3cret"}, StaticAnswerer{})
	srv := httptest.NewServer(gw)
	defer srv.Close()

	if resp, err := http.Get(srv.URL + "/v1/systemone"); err != nil {
		t.Fatal(err)
	} else if resp.StatusCode != 405 {
		t.Errorf("GET status = %d, want 405", resp.StatusCode)
	}
	if resp := postJSON(t, srv.URL, profileRequest(t), ""); resp.StatusCode != 401 {
		t.Errorf("missing bearer = %d, want 401", resp.StatusCode)
	}
	if resp := postJSON(t, srv.URL, profileRequest(t), "wrong"); resp.StatusCode != 401 {
		t.Errorf("wrong bearer = %d, want 401", resp.StatusCode)
	}
	// A header without the "Bearer " scheme must not sneak through.
	hreq, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/systemone", bytes.NewReader(profileRequest(t)))
	hreq.Header.Set("Authorization", "s3cret")
	if hresp, err := http.DefaultClient.Do(hreq); err != nil {
		t.Fatal(err)
	} else {
		hresp.Body.Close()
		if hresp.StatusCode != 401 {
			t.Errorf("scheme-less bearer = %d, want 401", hresp.StatusCode)
		}
	}
	if resp := postJSON(t, srv.URL, profileRequest(t), "s3cret"); resp.StatusCode != 200 {
		t.Errorf("good bearer = %d, want 200", resp.StatusCode)
	}
}

func TestServer_BadRequestsAreFourHundred(t *testing.T) {
	srv := httptest.NewServer(NewGateway(ServerConfig{}, StaticAnswerer{}))
	defer srv.Close()
	for name, body := range map[string]string{
		"not json":       "this is not json",
		"no questions":   `{"state":{"items":[{"ref":"a","text":"t"}]},"questions":{}}`,
		"no items":       `{"state":{"items":[]},"questions":{"a":{"type":"noul"}}}`,
		"ghost question": `{"state":{"items":[{"ref":"s:1","text":"t"}]},"questions":{"other":{"type":"noul"}}}`,
		"bad type":       `{"state":{"items":[{"ref":"s:1","text":"t"}]},"questions":{"s:1":{"type":"vibe"}}}`,
	} {
		if resp := postJSON(t, srv.URL, []byte(body), ""); resp.StatusCode != 400 {
			t.Errorf("%s: status = %d, want 400", name, resp.StatusCode)
		}
	}
}

// failAnswerer answers everything noul 0.6 except keys matching wantFail
// ("*" = every key; transport=true makes failures transport-class).
type failAnswerer struct {
	wantFail  string
	transport bool
}

func (f failAnswerer) Answer(_ context.Context, in AnswerInput) (AnswerResult, error) {
	if f.wantFail == "*" || (f.wantFail != "" && strings.Contains(in.Unit.Key, f.wantFail)) {
		if f.transport {
			return AnswerResult{}, ErrUnavailable
		}
		return AnswerResult{}, errors.New("model rambled")
	}
	b, err := json.Marshal(NoulAnswer{Type: TypeNoul, Noul: 0.6})
	return AnswerResult{Payload: b, PromptTokens: 10, CompletionTokens: 1}, err
}

// blockedAnswerer blocks forever (until ctx) on keys containing blockKey
// and answers 0.6 elsewhere — the slow-key stand-in.
type blockedAnswerer struct{ blockKey string }

func (b blockedAnswerer) Answer(ctx context.Context, in AnswerInput) (AnswerResult, error) {
	if strings.Contains(in.Unit.Key, b.blockKey) {
		<-ctx.Done()
		return AnswerResult{}, ctx.Err()
	}
	p, err := json.Marshal(NoulAnswer{Type: TypeNoul, Noul: 0.6})
	return AnswerResult{Payload: p}, err
}

func TestServer_TransportOutageIsServiceUnavailable(t *testing.T) {
	srv := httptest.NewServer(NewGateway(ServerConfig{}, failAnswerer{wantFail: "*", transport: true}))
	defer srv.Close()
	resp := postJSON(t, srv.URL, profileRequest(t), "")
	if resp.StatusCode != 503 {
		t.Fatalf("status = %d, want 503", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Error("503 without Retry-After")
	}
}

func TestServer_PartialAnswersStayTwoHundred(t *testing.T) {
	// Per-key model failures: the rest still answers, usage tallies.
	srv := httptest.NewServer(NewGateway(ServerConfig{}, failAnswerer{wantFail: "role"}))
	defer srv.Close()
	resp := postJSON(t, srv.URL, profileRequest(t), "")
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200 (partial)", resp.StatusCode)
	}
	d := decode(t, resp)
	if _, ok := d.Answers["o:cafe1234:role"]; ok {
		t.Error("failed key present")
	}
	if len(d.Answers) != 4 {
		t.Errorf("answers = %d, want 4", len(d.Answers))
	}
	if d.Usage.InputTokens != 40 || d.Usage.OutputTokens != 4 {
		t.Errorf("usage = %+v, want 40/4", d.Usage)
	}
	// Transport failure on SOME keys but answers on others: still 200.
	srv2 := httptest.NewServer(NewGateway(ServerConfig{}, mixedAnswerer{}))
	defer srv2.Close()
	resp2 := postJSON(t, srv2.URL, profileRequest(t), "")
	if resp2.StatusCode != 200 {
		t.Errorf("mixed outage status = %d, want 200 with partial answers", resp2.StatusCode)
	}
}

type mixedAnswerer struct{}

func (mixedAnswerer) Answer(_ context.Context, in AnswerInput) (AnswerResult, error) {
	if in.Unit.Dim == "type" || in.Unit.Dim == "role" {
		return AnswerResult{}, ErrUnavailable
	}
	b, _ := json.Marshal(NoulAnswer{Type: TypeNoul, Noul: 0.4})
	return AnswerResult{Payload: b}, nil
}

func TestServer_DeadlineDropsSlowKeys(t *testing.T) {
	// The slow dimension gives up when the request deadline passes; the
	// fast keys still ship.
	srv := httptest.NewServer(NewGateway(ServerConfig{
		Deadline:       150 * time.Millisecond,
		MaxConcurrency: 8,
	}, blockedAnswerer{blockKey: "injection"}))
	defer srv.Close()
	start := time.Now()
	resp := postJSON(t, srv.URL, profileRequest(t), "")
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("request outlived the deadline: %s", elapsed)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200 with the slow key dropped", resp.StatusCode)
	}
	d := decode(t, resp)
	if _, ok := d.Answers["o:cafe1234:injection"]; ok {
		t.Error("blocked key answered despite the deadline")
	}
	if len(d.Answers) != 4 {
		t.Errorf("answers = %d, want the 4 fast keys", len(d.Answers))
	}
}

// gateAnswerer signals on entered when the keep key starts, then blocks
// until the request deadline — deterministic slot occupancy.
type gateAnswerer struct{ entered chan struct{} }

func (g gateAnswerer) Answer(ctx context.Context, in AnswerInput) (AnswerResult, error) {
	if strings.Contains(in.Unit.Key, "keep") {
		select {
		case g.entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return AnswerResult{}, ctx.Err()
	}
	p, err := json.Marshal(NoulAnswer{Type: TypeNoul, Noul: 0.6})
	return AnswerResult{Payload: p}, err
}

// The queue shed: one in-flight request at MaxRequests capacity gets a
// fast 429 + Retry-After (late honors both), and the slot frees after the
// first request's deadline-partial answer.
func TestServer_QueuePressureShedsWithTooManyRequests(t *testing.T) {
	entered := make(chan struct{}, 1)
	srv := httptest.NewServer(NewGateway(ServerConfig{
		MaxRequests: 1,
		Deadline:    400 * time.Millisecond,
	}, gateAnswerer{entered: entered}))
	defer srv.Close()

	first := make(chan int, 1)
	go func() {
		resp := postJSON(t, srv.URL, profileRequest(t), "")
		defer resp.Body.Close()
		first <- resp.StatusCode
	}()
	<-entered // the single slot is now occupied
	shed := postJSON(t, srv.URL, profileRequest(t), "")
	if shed.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("overflow status = %d, want 429", shed.StatusCode)
	}
	if shed.Header.Get("Retry-After") == "" {
		t.Error("429 without Retry-After")
	}
	if status := <-first; status != 200 {
		t.Errorf("held request status = %d, want deadline-partial 200", status)
	}
	// Slot released: the next request is admitted again.
	if after := postJSON(t, srv.URL, profileRequest(t), ""); after.StatusCode != 200 {
		t.Errorf("post-drain status = %d, want 200", after.StatusCode)
	}
}

func TestServer_SizeGateSkipsOversizedItems(t *testing.T) {
	// One fat item, one thin: only the thin one's keys are answered.
	req := Request{
		Model: "jev-latest",
		State: State{Task: "t", Items: []Item{
			{Ref: "s:fat", Text: strings.Repeat("wide ", 5000)},
			{Ref: "s:thin", Text: "short"},
		}},
		Questions: map[string]Question{
			"s:fat":  {Type: TypeNoul, Instructions: "x", Criteria: json.RawMessage(`{"true":"t","false":"f"}`)},
			"s:thin": {Type: TypeNoul, Instructions: "x", Criteria: json.RawMessage(`{"true":"t","false":"f"}`)},
		},
	}
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(NewGateway(ServerConfig{MaxItemTokens: 100}, StaticAnswerer{}))
	defer srv.Close()
	resp := postJSON(t, srv.URL, body, "")
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d (a pure skip is policy, not an outage), want 200", resp.StatusCode)
	}
	d := decode(t, resp)
	if _, ok := d.Answers["s:fat"]; ok {
		t.Error("oversized item answered")
	}
	if _, ok := d.Answers["s:thin"]; !ok {
		t.Error("normal item missing")
	}
}
