package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// timingsChunk is the llama.cpp timing fixture shared by these tests: the
// server says it reused 500 prompt tokens from its KV cache, evaluated 1500
// more, and spent 300 ms doing it. Bytes are taken from
// TestChatCompletionStream_LlamaReceivesChunkWithTimings.
const timingsChunk = `{"choices":[{"index":0,"delta":{"content":"hi"}}],"timings":{"cache_n":500,"prompt_n":1500,"prompt_ms":300,"prompt_per_second":5000,"predicted_n":1,"predicted_ms":20,"predicted_per_second":50}}`

// taggedRequest is a minimal request carrying a role tag.
func taggedRequest(tag string) ChatCompletionRequest {
	req := defaultRequest()
	req.Tag = tag
	return req
}

// testTag is what these tests tag requests with. The value is deliberately
// one that cannot occur by accident anywhere in a legitimate request body, so
// the leak assertion in TestInferenceSamples_LlamaWireFormatUnchanged cannot
// false-pass on a substring.
const testTag = "orchestrator-test-tag"

// TestMarshalFlattenedDropsTag pins the wire-invisibility contract of
// ChatCompletionRequest.Tag: a tagged request must marshal to exactly the
// bytes an untagged one produces, because the whole point of Step 1 is that
// the orchestrator's prefix bytes — and every provider's parsing of them —
// are untouched.
func TestMarshalFlattenedDropsTag(t *testing.T) {
	c := NewClient(Config{BaseURL: "http://localhost:9931"})

	untagged := defaultRequest()
	tagged := taggedRequest("orchestrator")

	plainBody, err := c.marshalFlattened(untagged)
	if err != nil {
		t.Fatalf("marshal untagged: %v", err)
	}
	taggedBody, err := c.marshalFlattened(tagged)
	if err != nil {
		t.Fatalf("marshal tagged: %v", err)
	}

	if string(plainBody) != string(taggedBody) {
		t.Errorf("a Tag changed the marshalled body:\n untagged: %s\n   tagged: %s", plainBody, taggedBody)
	}

	// Assert on the decoded key set too, not only on the raw substring: a
	// provider that rejects unknown fields would fail on the key, and the
	// substring scan alone would miss a differently-spelled one.
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(taggedBody, &keys); err != nil {
		t.Fatalf("decode tagged body %q: %v", taggedBody, err)
	}
	for _, forbidden := range []string{"tag", "Tag"} {
		if _, present := keys[forbidden]; present {
			t.Errorf("request body carries a %q key: %s", forbidden, taggedBody)
		}
	}
	if got := strings.Count(string(taggedBody), "tag"); got != 0 {
		t.Errorf("marshalled body contains %d occurrences of \"tag\", want 0: %s", got, taggedBody)
	}

	// The other wire-invisible field must still be invisible next to it, and
	// the flattening behaviour (extra_body hoisted to the root) must be intact.
	req := taggedRequest("subagent:coder")
	req.ExtraBody = map[string]any{"timings_per_token": true}
	req.OnConnect = func() {}
	out, err := c.marshalFlattened(req)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	keys = nil
	if err := json.Unmarshal(out, &keys); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, present := keys["extra_body"]; present {
		t.Errorf("extra_body was not flattened to the root: %s", out)
	}
	if _, present := keys["timings_per_token"]; !present {
		t.Errorf("extra_body contents missing from the root: %s", out)
	}
}

// TestInferenceSamples_LlamaWireFormatUnchanged is the end-to-end half of the
// wire guarantee: a tagged stream to a llama.cpp backend still asks for
// timings and progress, and still sends nothing that identifies the caller's
// role.
func TestInferenceSamples_LlamaWireFormatUnchanged(t *testing.T) {
	var body string
	srv := llamaStreamServer(t, true, &body, timingsChunk)
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL})
	if _, err := collectStream(t, context.Background(), c, taggedRequest(testTag)); err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{`"timings_per_token":true`, `"return_progress":true`} {
		if !strings.Contains(body, want) {
			t.Errorf("request body is missing %s: %s", want, body)
		}
	}
	if strings.Contains(body, "orchestrator-test-tag") {
		t.Errorf("the local request tag leaked onto the wire: %s", body)
	}
	// The body must be decodable and must not carry the tag under any spelling.
	var keys map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &keys); err != nil {
		t.Fatalf("decode request body %q: %v", body, err)
	}
	for _, forbidden := range []string{"tag", "Tag"} {
		if _, present := keys[forbidden]; present {
			t.Errorf("wire body carries a %q key: %s", forbidden, body)
		}
	}
}

// TestInferenceSamples_RecordedFromStreamTimings is the core of Step 2: one
// sample per completed stream, carrying the server's own cache numbers and the
// request's tag, with a monotonic Seq.
func TestInferenceSamples_RecordedFromStreamTimings(t *testing.T) {
	var body string
	srv := llamaStreamServer(t, true, &body, timingsChunk)
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL})
	if samples := c.InferenceSamples(); samples != nil {
		t.Fatalf("a fresh client returned %d samples, want nil", len(samples))
	}

	if _, err := collectStream(t, context.Background(), c, taggedRequest("orchestrator")); err != nil {
		t.Fatal(err)
	}

	samples := c.InferenceSamples()
	if len(samples) != 1 {
		t.Fatalf("got %d samples, want exactly 1: %+v", len(samples), samples)
	}
	s := samples[0]
	if s.Seq != 1 {
		t.Errorf("Seq = %d, want 1", s.Seq)
	}
	if s.Tag != "orchestrator" {
		t.Errorf("Tag = %q, want %q", s.Tag, "orchestrator")
	}
	if s.Eval != 1500 {
		t.Errorf("Eval = %d, want 1500 (timings.prompt_n)", s.Eval)
	}
	if s.Cached != 500 {
		t.Errorf("Cached = %d, want 500 (timings.cache_n)", s.Cached)
	}
	if s.PrefillMS != 300 {
		t.Errorf("PrefillMS = %v, want 300 (timings.prompt_ms)", s.PrefillMS)
	}
	if s.TS.IsZero() {
		t.Error("TS was not stamped")
	}

	// A second request on the same client continues the sequence — that is what
	// makes the ring a timeline rather than a bag.
	if _, err := collectStream(t, context.Background(), c, taggedRequest("subagent:coder")); err != nil {
		t.Fatal(err)
	}
	samples = c.InferenceSamples()
	if len(samples) != 2 {
		t.Fatalf("got %d samples after a second request, want 2", len(samples))
	}
	if samples[0].Seq != 1 || samples[1].Seq != 2 {
		t.Errorf("Seq = [%d %d], want ascending [1 2]", samples[0].Seq, samples[1].Seq)
	}
	if samples[1].Tag != "subagent:coder" {
		t.Errorf("second sample Tag = %q, want %q", samples[1].Tag, "subagent:coder")
	}
}

// TestInferenceSamples_ReturnsACopy pins that a consumer cannot corrupt the
// ring by sorting or writing into the slice it was handed.
func TestInferenceSamples_ReturnsACopy(t *testing.T) {
	var body string
	srv := llamaStreamServer(t, true, &body, timingsChunk)
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL})
	if _, err := collectStream(t, context.Background(), c, taggedRequest("orchestrator")); err != nil {
		t.Fatal(err)
	}

	first := c.InferenceSamples()
	if len(first) != 1 {
		t.Fatalf("got %d samples, want 1", len(first))
	}
	first[0].Eval = -1
	first[0].Tag = "mutated"

	second := c.InferenceSamples()
	if len(second) != 1 {
		t.Fatalf("got %d samples after mutating the previous one, want 1", len(second))
	}
	if second[0].Eval != 1500 || second[0].Tag != "orchestrator" {
		t.Errorf("the ring was mutated through the returned slice: %+v", second[0])
	}
}

// TestRecordSample_RingCapsAt64 pins the cap and the ordering rule: oldest
// dropped, ascending order preserved, and Seq continuing to climb past the
// cap (so a consumer can tell that traffic was dropped).
func TestRecordSample_RingCapsAt64(t *testing.T) {
	c := NewClient(Config{BaseURL: "http://localhost:9931"})
	for i := 0; i < 65; i++ {
		c.recordSample(Sample{Tag: "subagent", Eval: i})
	}

	samples := c.InferenceSamples()
	if len(samples) != maxInferenceSamples {
		t.Fatalf("got %d samples, want %d", len(samples), maxInferenceSamples)
	}
	if samples[0].Seq != 2 {
		t.Errorf("oldest Seq = %d, want 2 (sample 1 was dropped)", samples[0].Seq)
	}
	if samples[maxInferenceSamples-1].Seq != 65 {
		t.Errorf("newest Seq = %d, want 65", samples[maxInferenceSamples-1].Seq)
	}
	// Order stays ascending, and it is the last 64, not a shuffled subset.
	for i := 1; i < len(samples); i++ {
		if samples[i-1].Seq >= samples[i].Seq {
			t.Fatalf("samples not ascending at %d: %d then %d", i, samples[i-1].Seq, samples[i].Seq)
		}
	}
	if samples[0].Eval != 1 || samples[maxInferenceSamples-1].Eval != 64 {
		t.Errorf("payload order wrong: first Eval=%d last Eval=%d, want 1 and 64", samples[0].Eval, samples[maxInferenceSamples-1].Eval)
	}
}

// TestRecordSample_StampsAndKeepsExplicitTS pins the stamping rule: Seq always
// comes from the counter, TS only when the caller left it zero.
func TestRecordSample_StampsAndKeepsExplicitTS(t *testing.T) {
	c := NewClient(Config{BaseURL: "http://localhost:9931"})
	fixed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	c.recordSample(Sample{Tag: "a"})
	c.recordSample(Sample{Tag: "b", TS: fixed})

	samples := c.InferenceSamples()
	if len(samples) != 2 {
		t.Fatalf("got %d samples, want 2", len(samples))
	}
	if samples[0].TS.IsZero() {
		t.Error("the unstamped sample got no TS")
	}
	if !samples[1].TS.Equal(fixed) {
		t.Errorf("an explicit TS was overwritten: got %v, want %v", samples[1].TS, fixed)
	}
}

// TestInferenceSamples_CancelledStreamStillRecords is the case the whole
// feature depends on for honest counts: a stream cancelled mid-flight (the
// stall watchdog's path) touched the endpoint and evicted whatever its slot
// held, so it must be counted. The sample is visible with no polling because
// the recording defer runs before the client closes its channels.
func TestInferenceSamples_CancelledStreamStillRecords(t *testing.T) {
	st := newStreamTest(t)
	defer st.Close()

	st.Handle(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		// Drain the body first: Go's HTTP/1 server does not fire the request
		// context on a handler that has not consumed its body.
		_, _ = io.Copy(io.Discard, r.Body)

		flusher := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, sseChunks(timingsChunk))
		flusher.Flush()

		// Hold the connection open so the only way out is the client's cancel.
		<-r.Context().Done()
	}))

	ctx, cancel := context.WithCancel(context.Background())
	out, errCh := st.client.ChatCompletionStream(ctx, taggedRequest("subagent:coder"))

	select {
	case <-out:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("timed out waiting for the first chunk")
	}
	cancel()

	// Drain until the client closes out: that close happens strictly AFTER the
	// sample is recorded, so no sleep or retry loop is needed here.
	for range out {
	}
	// Drain the error channel too (a cancelled read surfaces one).
	for range errCh {
	}

	samples := st.client.InferenceSamples()
	if len(samples) != 1 {
		t.Fatalf("got %d samples after a cancelled stream, want 1: %+v", len(samples), samples)
	}
	if samples[0].Tag != "subagent:coder" {
		t.Errorf("Tag = %q, want %q", samples[0].Tag, "subagent:coder")
	}
	if samples[0].Eval != 1500 || samples[0].Cached != 500 {
		t.Errorf("the timings seen before the cancel were lost: %+v", samples[0])
	}
}

// TestInferenceSamples_ErroredAfter200StillRecords covers a stream that dies
// mid-body (declared Content-Length never delivered). The server ran the
// inference; the sample must exist.
func TestInferenceSamples_ErroredAfter200StillRecords(t *testing.T) {
	st := newStreamTest(t)
	defer st.Close()

	st.Handle(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Error("server ResponseWriter does not support Hijack")
			return
		}
		conn, _, err := hijacker.Hijack()
		if err != nil {
			t.Errorf("hijack failed: %v", err)
			return
		}
		defer conn.Close()

		head := "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nContent-Length: 1000\r\n\r\n"
		if _, err := conn.Write([]byte(head)); err != nil {
			return
		}
		if _, err := conn.Write([]byte("data: " + timingsChunk + "\n")); err != nil {
			return
		}
		// Unterminated tail, then FIN: EOF before the declared length.
		if tcp, ok := conn.(*net.TCPConn); ok {
			tcp.CloseWrite()
		}
	}))

	out, errCh := st.client.ChatCompletionStream(context.Background(), taggedRequest("orchestrator"))

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range out {
		}
	}()

	select {
	case <-errCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the stream error")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("chunk channel did not close after the stream error")
	}

	samples := st.client.InferenceSamples()
	if len(samples) != 1 {
		t.Fatalf("got %d samples after an interrupted stream, want 1: %+v", len(samples), samples)
	}
	if samples[0].Cached != 500 || samples[0].Eval != 1500 {
		t.Errorf("the timings delivered before the disconnect were lost: %+v", samples[0])
	}
}

// TestInferenceSamples_Non200RecordsNothing is the deliberate boundary: no
// inference ran, so there is nothing to report. This covers both the streaming
// and the non-streaming path, plus an unreachable endpoint (conn refused).
func TestInferenceSamples_Non200RecordsNothing(t *testing.T) {
	t.Run("stream 500", func(t *testing.T) {
		st := newStreamTest(t)
		defer st.Close()

		st.Handle(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/chat/completions" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"error":{"message":"internal error"}}`)
		}))

		if _, err := collectStream(t, context.Background(), st.client, taggedRequest("orchestrator")); err == nil {
			t.Error("expected an error for a 500 response, got nil")
		}
		if samples := st.client.InferenceSamples(); samples != nil {
			t.Errorf("a non-2xx stream recorded %d samples, want none: %+v", len(samples), samples)
		}
	})

	t.Run("non-streaming 500", func(t *testing.T) {
		st := newStreamTest(t)
		defer st.Close()

		st.Handle(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"error":{"message":"unavailable"}}`)
		}))

		if _, err := st.client.ChatCompletion(context.Background(), taggedRequest("orchestrator")); err == nil {
			t.Error("expected an error for a 503 response, got nil")
		}
		if samples := st.client.InferenceSamples(); samples != nil {
			t.Errorf("a non-2xx request recorded %d samples, want none: %+v", len(samples), samples)
		}
	})

	t.Run("connection refused", func(t *testing.T) {
		// Bind a port and close it, so the address is reliably refused.
		srv := llamaStreamServer(t, false, new(string))
		url := srv.URL
		srv.Close()

		c := NewClient(Config{BaseURL: url})
		if _, err := c.ChatCompletion(context.Background(), taggedRequest("orchestrator")); err == nil {
			t.Error("expected a connection error, got nil")
		}
		if samples := c.InferenceSamples(); samples != nil {
			t.Errorf("a refused connection recorded %d samples, want none: %+v", len(samples), samples)
		}
	})
}

// TestInferenceSamples_NonStreamingRecordsRequest pins that a non-streaming
// completion still counts as traffic on the endpoint — with Eval/Cached 0
// because llama telemetry is streaming-only, i.e. "not reported", not "cold".
func TestInferenceSamples_NonStreamingRecordsRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":123,"completion_tokens":7,"total_tokens":130}}`)
	}))
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL})
	if _, err := c.ChatCompletion(context.Background(), taggedRequest("subagent")); err != nil {
		t.Fatal(err)
	}

	samples := c.InferenceSamples()
	if len(samples) != 1 {
		t.Fatalf("got %d samples, want 1", len(samples))
	}
	s := samples[0]
	if s.Tag != "subagent" {
		t.Errorf("Tag = %q, want %q", s.Tag, "subagent")
	}
	if s.PromptUsage != 123 {
		t.Errorf("PromptUsage = %d, want 123", s.PromptUsage)
	}
	if s.Eval != 0 || s.Cached != 0 {
		t.Errorf("Eval/Cached = %d/%d, want 0/0 (telemetry is streaming-only)", s.Eval, s.Cached)
	}
}

// TestInferenceSamples_SilentServerYieldsZeroNotCold is the honesty property
// for a non-llama backend: samples exist, but the cache numbers stay 0 — which
// a consumer must render as "not reported", never as 0% reuse.
func TestInferenceSamples_SilentServerYieldsZeroNotCold(t *testing.T) {
	var body string
	srv := llamaStreamServer(t, false, &body, `{"choices":[{"index":0,"delta":{"content":"hi"}}]}`)
	defer srv.Close()

	c := NewClient(Config{BaseURL: srv.URL})
	if _, err := collectStream(t, context.Background(), c, taggedRequest("orchestrator")); err != nil {
		t.Fatal(err)
	}

	samples := c.InferenceSamples()
	if len(samples) != 1 {
		t.Fatalf("got %d samples, want 1", len(samples))
	}
	if samples[0].Eval != 0 || samples[0].Cached != 0 {
		t.Errorf("a silent server produced cache numbers: %+v", samples[0])
	}
}

// TestSampleJSONTags pins the serialised field names, which are the contract
// for anything that later dumps these samples.
func TestSampleJSONTags(t *testing.T) {
	out, err := json.Marshal(Sample{
		Seq:         3,
		TS:          time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Tag:         "orchestrator",
		Eval:        1500,
		Cached:      500,
		PrefillMS:   300,
		PromptUsage: 2000,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"seq":3,"ts":"2026-01-02T03:04:05Z","tag":"orchestrator","eval":1500,"cached":500,"prefill_ms":300,"prompt_usage":2000}`
	if string(out) != want {
		t.Errorf("marshalled sample =\n%s\nwant\n%s", out, want)
	}
}
