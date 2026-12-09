package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// modelsServer records every request the client makes so a test can assert the
// EXACT candidate list that was hit — "some URL worked" is not enough for the
// D1 rule (the whole point is that "…/v1/v1/models" is never requested).
type modelsServer struct {
	server      *httptest.Server
	paths       []string
	headers     []http.Header
	authSeen    []string
	status      int
	body        string
	contentType string
}

func newModelsServer(t *testing.T, status int, body string) *modelsServer {
	t.Helper()
	ms := &modelsServer{status: status, body: body, contentType: "application/json"}
	ms.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ms.paths = append(ms.paths, r.URL.Path)
		ms.headers = append(ms.headers, r.Header.Clone())
		ms.authSeen = append(ms.authSeen, r.Header.Get("Authorization"))
		if ms.contentType != "" {
			w.Header().Set("Content-Type", ms.contentType)
		}
		if ms.status != 0 && ms.status != http.StatusOK {
			w.WriteHeader(ms.status)
		}
		fmt.Fprint(w, ms.body)
	}))
	t.Cleanup(ms.server.Close)
	return ms
}

// lastHeader returns the headers of the final request, which is the one the
// assertion cares about when a walk tried more than one candidate.
func (ms *modelsServer) lastHeader(t *testing.T) http.Header {
	t.Helper()
	if len(ms.headers) == 0 {
		t.Fatal("the client made no request at all")
	}
	return ms.headers[len(ms.headers)-1]
}

func TestModelsURLs(t *testing.T) {
	// The D1 rules are mutually exclusive, which is what makes the old dead
	// "…/v1/v1/models" request structurally impossible rather than merely
	// unlikely. Rules 1 and 2 emit exactly one candidate; rule 3 emits the two
	// the original probe tried, in that order — ModelsURLs must stay a SUPERSET
	// of the old behavior, so no base may lose a candidate it used to get.
	tests := []struct {
		name string
		base string
		want []string
	}{
		{
			name: "llama.cpp origin, no path",
			base: "http://localhost:9931",
			want: []string{"http://localhost:9931/v1/models"},
		},
		{
			name: "trailing slash is trimmed before the path test",
			base: "http://localhost:9931/",
			want: []string{"http://localhost:9931/v1/models"},
		},
		{
			name: "versioned base is a true base: /models, never /v1/models appended",
			base: "http://localhost:9931/v1",
			want: []string{"http://localhost:9931/v1/models"},
		},
		{
			name: "versioned base with trailing slash",
			base: "https://api.openai.com/v1/",
			want: []string{"https://api.openai.com/v1/models"},
		},
		{
			name: "multi-digit and versioned prefix bases",
			base: "https://api.z.ai/api/coding/paas/v4",
			want: []string{"https://api.z.ai/api/coding/paas/v4/models"},
		},
		{
			name: "proxy prefix ending in /v1 keeps the prefix",
			base: "https://host.example/gateway/v1",
			want: []string{"https://host.example/gateway/v1/models"},
		},
		{
			// Rule 3 is the OLD two-step chain, verbatim and in order: dropping
			// the prefix candidate would regress a server mounted under one.
			name: "unversioned path: the prefix candidate first, then the origin rescue",
			base: "https://host.example/prefix",
			want: []string{
				"https://host.example/prefix/v1/models",
				"https://host.example/v1/models",
			},
		},
		{
			name: "unversioned path with a port",
			base: "http://127.0.0.1:8080/llama/",
			want: []string{
				"http://127.0.0.1:8080/llama/v1/models",
				"http://127.0.0.1:8080/v1/models",
			},
		},
		{
			name: "empty base has no candidate",
			base: "",
			want: nil,
		},
		{
			name: "a lone slash trims to nothing, so there is no candidate",
			base: "/",
			want: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ModelsURLs(tc.base)
			if len(got) != len(tc.want) {
				t.Fatalf("ModelsURLs(%q) = %#v, want %#v", tc.base, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("ModelsURLs(%q)[%d] = %q, want %q", tc.base, i, got[i], tc.want[i])
				}
			}
			for _, candidate := range got {
				if strings.Contains(candidate, "/v1/v1/") {
					t.Errorf("ModelsURLs(%q) emitted the dead double-version candidate %q", tc.base, candidate)
				}
			}
		})
	}
}

func TestListModels_DecodesStandardOpenAIEnvelope(t *testing.T) {
	// A vanilla OpenAI-compatible server: no status, no meta.
	ms := newModelsServer(t, http.StatusOK, `{"object":"list","data":[`+
		`{"id":"gpt-4o","object":"model","created":1715300000,"owned_by":"openai"},`+
		`{"id":"openai/gpt-4o:latest","object":"model","created":1,"owned_by":"someone"}`+
		`]}`)

	c := NewClient(Config{BaseURL: ms.server.URL})
	cards, err := c.ListModels(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// No path in the base -> the only candidate is /v1/models.
	wantPaths := []string{"/v1/models"}
	if len(ms.paths) != len(wantPaths) {
		t.Fatalf("requested paths = %#v, want %#v", ms.paths, wantPaths)
	}
	for i, p := range ms.paths {
		if p != wantPaths[i] {
			t.Errorf("requested path[%d] = %q, want %q", i, p, wantPaths[i])
		}
	}

	want := []ModelCard{
		{ID: "gpt-4o", Object: "model", Created: 1715300000, OwnedBy: "openai", NCTX: 0},
		{ID: "openai/gpt-4o:latest", Object: "model", Created: 1, OwnedBy: "someone", NCTX: 0},
	}
	if len(cards) != len(want) {
		t.Fatalf("got %d cards, want %d: %+v", len(cards), len(want), cards)
	}
	for i, w := range want {
		if cards[i] != w {
			t.Errorf("cards[%d] = %+v, want %+v", i, cards[i], w)
		}
	}
}

func TestListModels_RequestsPerBase(t *testing.T) {
	// The same server answers every path; the assertions are on the paths.
	listBody := `{"object":"list","data":[{"id":"m1","object":"model"}]}`

	t.Run("base ending in /v1 never requests /v1/v1/models", func(t *testing.T) {
		ms := newModelsServer(t, http.StatusOK, listBody)
		c := NewClient(Config{BaseURL: ms.server.URL + "/v1"})

		if _, err := c.ListModels(context.Background()); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if want := []string{"/v1/models"}; len(ms.paths) != 1 || ms.paths[0] != want[0] {
			t.Fatalf("requested paths = %#v, want %#v", ms.paths, want)
		}
	})

	t.Run("versioned prefix base requests its own /models", func(t *testing.T) {
		ms := newModelsServer(t, http.StatusOK, listBody)
		c := NewClient(Config{BaseURL: ms.server.URL + "/api/coding/paas/v4"})

		if _, err := c.ListModels(context.Background()); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if want := []string{"/api/coding/paas/v4/models"}; len(ms.paths) != 1 || ms.paths[0] != want[0] {
			t.Fatalf("requested paths = %#v, want %#v", ms.paths, want)
		}
	})

	t.Run("unversioned prefix base tries its own prefix, then the origin", func(t *testing.T) {
		// The old probe's two-step chain, asserted as an ORDERED pair: the
		// prefix candidate is tried first and the origin only answers because
		// the prefix 404s. A regression to a single origin-only candidate fails
		// here on the first path, which is the case that used to break.
		var got []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = append(got, r.URL.Path)
			if r.URL.Path == "/v1/models" {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, listBody)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		t.Cleanup(server.Close)
		c := NewClient(Config{BaseURL: server.URL + "/gateway"})

		if _, err := c.ListModels(context.Background()); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		want := []string{"/gateway/v1/models", "/v1/models"}
		if len(got) != len(want) {
			t.Fatalf("requested paths = %#v, want %#v", got, want)
		}
		for i, p := range got {
			if p != want[i] {
				t.Errorf("requested path[%d] = %q, want %q", i, p, want[i])
			}
		}
	})
}

func TestListModels_LlamaCppMetaNCtx(t *testing.T) {
	// llama.cpp marks the resident model with status.value == "loaded" and
	// reports the window in meta.n_ctx. ModelCard.NCTX carries it out; a model
	// with no meta is 0 == NOT ADVERTISED (callers must not read that as a
	// one-token window).
	ms := newModelsServer(t, http.StatusOK, `{"object":"list","data":[`+
		`{"id":"idle-model","object":"model"},`+
		`{"id":"resident","object":"model","status":{"value":"loaded"},"meta":{"n_ctx":4096,"mode":"chat","model_path":"/models/x.gguf"}}`+
		`]}`)

	c := NewClient(Config{BaseURL: ms.server.URL})
	cards, err := c.ListModels(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cards) != 2 {
		t.Fatalf("got %d cards, want 2: %+v", len(cards), cards)
	}
	if cards[0].NCTX != 0 {
		t.Errorf("cards[0].NCTX = %d, want 0 for an entry with no meta", cards[0].NCTX)
	}
	if cards[1].NCTX != 4096 {
		t.Errorf("cards[1].NCTX = %d, want 4096", cards[1].NCTX)
	}
}

func TestListModels_KeepsSpacedIDsVerbatim(t *testing.T) {
	// Wire-level gufo regression: a real endpoint advertises "Qwen3.8 Flash
	// Next" (docs/plans/jev-gateway-local-scorer.md) and that EXACT string is
	// what has to go back on the wire as the request "model" field. The old
	// alphabet filter handed the picker "Qwen3.8FlashNext", which gufo
	// rejects — and which the picker then persisted into config.json.
	ms := newModelsServer(t, http.StatusOK, `{"object":"list","data":[`+
		`{"id":"Qwen3.8 Flash Next","object":"model","owned_by":"gufo"},`+
		`{"id":"qwen3-8-flash-next"}`+
		`]}`)

	c := NewClient(Config{BaseURL: ms.server.URL})
	cards, err := c.ListModels(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cards) != 2 {
		t.Fatalf("got %d cards, want 2: %+v", len(cards), cards)
	}
	if cards[0].ID != "Qwen3.8 Flash Next" {
		t.Errorf("cards[0].ID = %q, want %q verbatim (spaces included)", cards[0].ID, "Qwen3.8 Flash Next")
	}
	if cards[0].OwnedBy != "gufo" {
		t.Errorf("cards[0].OwnedBy = %q, want %q", cards[0].OwnedBy, "gufo")
	}
	// The two ids must stay DISTINCT: they are different models on different
	// servers, and a sanitizer that stripped spaces would render both as the
	// same-looking name and break the picker's exact-equality dedupe.
	if cards[1].ID != "qwen3-8-flash-next" {
		t.Errorf("cards[1].ID = %q, want %q", cards[1].ID, "qwen3-8-flash-next")
	}
	if cards[0].ID == cards[1].ID {
		t.Errorf("both entries collapsed to the same id %q", cards[0].ID)
	}
}

// rewriteTransport sends a request built for another host to the httptest
// server, so a test can keep cfg.BaseURL on openrouter.ai (which is what
// applyHeaders keys on) without touching the network.
type rewriteTransport struct{ target *url.URL }

func (rt rewriteTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	clone := r.Clone(r.Context())
	clone.URL.Scheme = rt.target.Scheme
	clone.URL.Host = rt.target.Host
	return http.DefaultTransport.RoundTrip(clone)
}

func TestListModels_SendsBearerAndAttributionHeaders(t *testing.T) {
	listBody := `{"object":"list","data":[{"id":"m1","object":"model"}]}`

	t.Run("bearer header with a key, none without", func(t *testing.T) {
		ms := newModelsServer(t, http.StatusOK, listBody)
		c := NewClient(Config{BaseURL: ms.server.URL, APIKey: "secret-token"})
		if _, err := c.ListModels(context.Background()); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := ms.lastHeader(t).Get("Authorization"); got != "Bearer secret-token" {
			t.Errorf("Authorization = %q, want %q", got, "Bearer secret-token")
		}

		anon := newModelsServer(t, http.StatusOK, listBody)
		c2 := NewClient(Config{BaseURL: anon.server.URL})
		if _, err := c2.ListModels(context.Background()); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := anon.lastHeader(t).Get("Authorization"); got != "" {
			t.Errorf("Authorization = %q, want it unset when APIKey is empty", got)
		}
	})

	t.Run("applyHeaders runs on the models request", func(t *testing.T) {
		// A generic endpoint gets the User-Agent and NOT the OpenRouter
		// attribution headers (client.go:79-88).
		ms := newModelsServer(t, http.StatusOK, listBody)
		c := NewClient(Config{BaseURL: ms.server.URL, AppVersion: "1.2.3"})
		if _, err := c.ListModels(context.Background()); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		h := ms.lastHeader(t)
		if got, want := h.Get("User-Agent"), "late-cli/1.2.3 (+https://github.com/mlhher/late-cli)"; got != want {
			t.Errorf("User-Agent = %q, want %q", got, want)
		}
		if got := h.Get("HTTP-Referer"); got != "" {
			t.Errorf("HTTP-Referer = %q, want it unset for a generic endpoint", got)
		}
	})

	t.Run("openrouter endpoint keeps its attribution headers", func(t *testing.T) {
		ms := newModelsServer(t, http.StatusOK, listBody)
		c := NewClient(Config{
			BaseURL:    "https://openrouter.ai/api/v1",
			AppVersion: "1.2.3",
			APIKey:     "sk-or-test",
		})
		// cfg.BaseURL must stay on openrouter.ai for applyHeaders to fire, so
		// the transport is what redirects to the local server.
		target, err := url.Parse(ms.server.URL)
		if err != nil {
			t.Fatalf("parse test server URL: %v", err)
		}
		c.httpClient = &http.Client{Transport: rewriteTransport{target: target}}

		if _, err := c.ListModels(context.Background()); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if want := []string{"/api/v1/models"}; len(ms.paths) != 1 || ms.paths[0] != want[0] {
			t.Fatalf("requested paths = %#v, want %#v", ms.paths, want)
		}
		h := ms.lastHeader(t)
		if got, want := h.Get("HTTP-Referer"), "https://github.com/mlhher/late-cli"; got != want {
			t.Errorf("HTTP-Referer = %q, want %q", got, want)
		}
		if got, want := h.Get("X-OpenRouter-Title"), "Late-CLI"; got != want {
			t.Errorf("X-OpenRouter-Title = %q, want %q", got, want)
		}
		if got, want := h.Get("X-OpenRouter-Categories"), "cli-agent"; got != want {
			t.Errorf("X-OpenRouter-Categories = %q, want %q", got, want)
		}
		if got, want := h.Get("Authorization"), "Bearer sk-or-test"; got != want {
			t.Errorf("Authorization = %q, want %q", got, want)
		}
	})
}

func TestListModels_UnauthorizedReadsAsAPIError(t *testing.T) {
	ms := newModelsServer(t, http.StatusUnauthorized, `{"error":{"message":"invalid api key","type":"authentication_error"}}`)

	c := NewClient(Config{BaseURL: ms.server.URL, APIKey: "nope"})
	cards, err := c.ListModels(context.Background())
	if err == nil {
		t.Fatalf("expected an error, got cards %+v and nil", cards)
	}
	if cards != nil {
		t.Errorf("cards = %+v, want nil alongside the error", cards)
	}
	// Exact text: formatError keeps the provider message (client.go:955).
	if want := "API error (401): invalid api key"; err.Error() != want {
		t.Errorf("error = %q, want %q", err.Error(), want)
	}
	var se *StatusError
	if !errors.As(err, &se) {
		t.Fatalf("error = %v (%T), want errors.As to match *StatusError", err, err)
	}
	if se.StatusCode != http.StatusUnauthorized {
		t.Errorf("StatusCode = %d, want 401", se.StatusCode)
	}
}

func TestListModels_HTMLErrorBodyIsSanitized(t *testing.T) {
	// An HTML failure page must reach the user as one bounded line, not as
	// markup that a terminal interprets: sanitizeErrorText collapses the
	// whitespace and drops control characters.
	ms := newModelsServer(t, http.StatusBadGateway, "<html>\n  <head><title>title</title></head>\n"+
		"  <body>\n    <h1>502 Bad Gateway</h1>\n  </body>\n</html>\n")
	ms.contentType = "text/html"

	c := NewClient(Config{BaseURL: ms.server.URL})
	_, err := c.ListModels(context.Background())
	if err == nil {
		t.Fatal("expected an error for a 502 HTML body")
	}
	want := "API error (502): <html> <head><title>title</title></head> <body> <h1>502 Bad Gateway</h1> </body> </html>"
	if err.Error() != want {
		t.Errorf("error =\n%q\nwant\n%q", err.Error(), want)
	}
	if strings.ContainsAny(err.Error(), "\n\r") {
		t.Errorf("error text must stay single-line, got %q", err.Error())
	}
}

func TestListModels_OversizeBodyIsTypedNotDecodeFailure(t *testing.T) {
	// One byte past maxModelsBodyBytes: the bounded read must diagnose SIZE,
	// never hand a truncated buffer to the decoder.
	over := maxModelsBodyBytes + 1
	body := `{"object":"list","data":[{"id":"` + strings.Repeat("m", over) + `"}]}`
	ms := newModelsServer(t, http.StatusOK, body)

	c := NewClient(Config{BaseURL: ms.server.URL})
	cards, err := c.ListModels(context.Background())
	if err == nil {
		t.Fatalf("expected an error, got %d cards", len(cards))
	}
	var tooLarge *BodyTooLargeError
	if !errors.As(err, &tooLarge) {
		t.Fatalf("error = %v (%T), want errors.As to match *BodyTooLargeError", err, err)
	}
	if tooLarge.Limit != maxModelsBodyBytes {
		t.Errorf("Limit = %d, want %d", tooLarge.Limit, maxModelsBodyBytes)
	}
}

func TestListModels_CapsAtMaxModelsCount(t *testing.T) {
	var sb strings.Builder
	sb.WriteString(`{"object":"list","data":[`)
	total := maxModelsCount + 7
	for i := 0; i < total; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		fmt.Fprintf(&sb, `{"id":"model-%03d","object":"model"}`, i)
	}
	sb.WriteString(`]}`)

	ms := newModelsServer(t, http.StatusOK, sb.String())
	c := NewClient(Config{BaseURL: ms.server.URL})
	cards, err := c.ListModels(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The cap is the truncation signal: callers compare against maxModelsCount
	// instead of a second return value.
	if len(cards) != maxModelsCount {
		t.Fatalf("got %d cards, want the cap %d", len(cards), maxModelsCount)
	}
	if cards[0].ID != "model-000" || cards[maxModelsCount-1].ID != fmt.Sprintf("model-%03d", maxModelsCount-1) {
		t.Errorf("the cap must keep the first entries in order, got %q..%q", cards[0].ID, cards[maxModelsCount-1].ID)
	}
}

func TestListModels_NeverReturnsEmptyWithNilError(t *testing.T) {
	// 200 with an empty data array: a fact, but not a list the caller can use.
	// The contract is "non-empty slice OR non-nil error", so surfaces can tell
	// "nothing advertised" apart from "no endpoint configured".
	ms := newModelsServer(t, http.StatusOK, `{"object":"list","data":[]}`)
	c := NewClient(Config{BaseURL: ms.server.URL})
	cards, err := c.ListModels(context.Background())
	if err == nil {
		t.Fatalf("expected an error, got %d cards and nil", len(cards))
	}
	if len(cards) != 0 {
		t.Errorf("cards = %+v, want empty alongside the error", cards)
	}
	if err != errNoModelsAdvertised {
		t.Errorf("error = %v, want errNoModelsAdvertised", err)
	}

	t.Run("entries whose ids sanitize to nothing do not count", func(t *testing.T) {
		// JSON escapes: a newline and an ANSI CSI sequence — no usable id.
		ms := newModelsServer(t, http.StatusOK, "{\"object\":\"list\",\"data\":[{\"id\":\"\\n\\u001b[2J\",\"object\":\"model\"}]}")
		c := NewClient(Config{BaseURL: ms.server.URL})
		if _, err := c.ListModels(context.Background()); err != errNoModelsAdvertised {
			t.Errorf("error = %v, want errNoModelsAdvertised for an all-blank list", err)
		}
	})

	t.Run("a 200 that is not JSON is a decode failure", func(t *testing.T) {
		ms := newModelsServer(t, http.StatusOK, `<html><body>Directory listing</body></html>`)
		ms.contentType = "text/html"
		c := NewClient(Config{BaseURL: ms.server.URL})
		cards, err := c.ListModels(context.Background())
		if err == nil {
			t.Fatalf("expected a decode error, got %+v", cards)
		}
		if !strings.HasPrefix(err.Error(), "failed to decode model list: ") {
			t.Errorf("error = %q, want it to name the decode failure", err.Error())
		}
	})

	t.Run("an unconfigured endpoint is refused before any request", func(t *testing.T) {
		c := NewClient(Config{})
		if _, err := c.ListModels(context.Background()); err == nil {
			t.Fatal("expected an error for an empty BaseURL")
		} else if want := "cannot list models: no endpoint URL configured"; err.Error() != want {
			t.Errorf("error = %q, want %q", err.Error(), want)
		}
	})
}

func TestListFailures_PrefersCredentialError(t *testing.T) {
	// The precedence rule behind ListModels' "most informative error": a 401
	// seen first must survive a later DNS-style transport error (the same key
	// goes to every candidate), and with no auth failure the LAST error wins.
	auth := &StatusError{StatusCode: http.StatusUnauthorized, Body: "invalid api key"}
	forbidden := &StatusError{StatusCode: http.StatusForbidden, Body: "nope"}
	dns := errors.New("Get \"http://nowhere.invalid/v1/models\": dial tcp: lookup nowhere.invalid: no such host")

	var f listFailures
	f.add(auth)
	f.add(dns)
	if f.err() != auth {
		t.Errorf("err() = %v, want the 401 to outrank the connection error", f.err())
	}

	var g listFailures
	g.add(forbidden)
	g.add(errors.New("connection reset by peer"))
	if g.err() != forbidden {
		t.Errorf("err() = %v, want the 403 to outrank the later error", g.err())
	}

	var h listFailures
	h.add(errors.New("first failure"))
	h.add(errors.New("last failure"))
	if h.err() == nil || h.err().Error() != "last failure" {
		t.Errorf("err() = %v, want the last recorded error", h.err())
	}

	// A walk that recorded nothing still reports, never (empty, nil).
	var empty listFailures
	if empty.err() != errNoModelsAdvertised {
		t.Errorf("err() = %v, want errNoModelsAdvertised for an empty walk", empty.err())
	}

	if !isCredentialError(auth) || !isCredentialError(forbidden) || isCredentialError(dns) {
		t.Error("isCredentialError must match 401/403 StatusError and nothing else")
	}
}

func TestSanitizeModelID(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			// The whole escape goes, not just the ESC byte: the "31m"
			// parameters are dropped WITH the escape by ansiEscapeSeq.
			// Filtering a character alphabet alone would keep them and glue
			// a visible "31m" onto the id.
			name: "newline becomes one space, the ANSI sequence vanishes whole",
			in:   "gpt-4\n\033[31mX",
			want: "gpt-4 X",
		},
		{
			name: "openrouter ids keep slash and colon",
			in:   "openai/gpt-4o:latest",
			want: "openai/gpt-4o:latest",
		},
		{name: "empty stays empty", in: "", want: ""},
		{
			name: "nothing valid remains",
			in:   "\000\033[2J\"'\\  \n\t",
			want: "",
		},
		{
			// Only the escape-sensitive characters go. The comma and the
			// space are kept: the filter refuses what a name can never
			// MEAN, it does not restyle one, and "gpt-4, model" is exactly
			// the string the endpoint would have to accept back.
			name: "quotes and backslash dropped, the comma and the space kept",
			in:   `gpt-"4"\, model`,
			want: "gpt-4, model",
		},
		{
			name: "the full id alphabet survives",
			in:   "Ai0._:/+~-z",
			want: "Ai0._:/+~-z",
		},
		{
			// Deliberate policy: only what a name cannot mean is dropped.
			// ';', '$', '{', '}' and ':' stay because the value is DATA,
			// never a shell word — this was checked: the id goes into a
			// JSON request body and into config.json, and nothing in the
			// repo passes a model name through a shell (exec.Command is
			// called with argv slices, see cmd/late/config_edit.go:136).
			// The backticks DO go, along with the quotes and the backslash.
			name: "only what a name cannot mean is dropped; metacharacters stay because the name is data, never a shell word",
			in:   "model;rm -rf $HOME`x`{\"k\":1}",
			want: "model;rm -rf $HOMEx{k:1}",
		},
		{
			// The old filter produced "rf--4" — a name no endpoint serves,
			// which the picker then wrote into config.json. Non-ASCII model
			// names are real (Qwen/GLM/DeepSeek variants ship CJK ids).
			name: "non-ASCII names survive — endpoints advertise them",
			in:   "réf-模型-4",
			want: "réf-模型-4",
		},
		{
			// THE GUFO REGRESSION. This exact string is advertised by the
			// endpoint and is echoed back as the "model" field of every
			// request to it, so it must survive byte-for-byte: deleting the
			// spaces invented a name no provider recognizes.
			name: "a spaced advertised id survives byte-for-byte",
			in:   "Qwen3.8 Flash Next",
			want: "Qwen3.8 Flash Next",
		},
		{
			name: "the ends are trimmed",
			in:   "  padded model  ",
			want: "padded model",
		},
		{
			// Any run of whitespace becomes exactly one U+0020, whatever it
			// was made of.
			name: "a whitespace run collapses to one space",
			in:   "tab\there\nnext",
			want: "tab here next",
		},
		{
			// NBSP is space-like (unicode.IsSpace), so it normalizes to a
			// plain space instead of reaching the terminal as a mystery gap.
			name: "NBSP normalizes to one ASCII space",
			in:   "a\u00a0b",
			want: "a b",
		},
		{
			// A zero-width joiner is a FORMAT character, not a space: it is
			// dropped, and it must not leave a space behind.
			name: "zero-width joiner dropped, not spaced",
			in:   "a\u200bb",
			want: "ab",
		},
		{
			// Bidi override (U+202E): dropped, or a right-to-left terminal
			// would render the rest of the line reversed.
			name: "bidi override dropped",
			in:   "a\u202eb",
			want: "ab",
		},
		{
			// Whitespace-only means no usable id, and cards() drops the
			// entry rather than rendering an unselectable picker row.
			name: "whitespace-only is no id at all",
			in:   "   ",
			want: "",
		},
		{
			name: "whitespace-only, mixed kinds",
			in:   "\t\n ",
			want: "",
		},
		{
			name: "parentheses are part of the name",
			in:   "Meta Llama 3.1 8B Instruct (abliterated)",
			want: "Meta Llama 3.1 8B Instruct (abliterated)",
		},
		{name: "a CJK name with a space survives", in: "通义千问 Plus", want: "通义千问 Plus"},
		{
			// Nothing regressed for the old alphabet: everything it used to
			// let through still passes.
			name: "the old alphabet's survivors stay survivors",
			in:   "gpt-4o:latest",
			want: "gpt-4o:latest",
		},
		{
			name: "openrouter namespaced ids keep slash and colon",
			in:   "openai/gpt-4o",
			want: "openai/gpt-4o",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeModelID(tc.in); got != tc.want {
				t.Errorf("sanitizeModelID(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	t.Run("over-long ids are capped at maxModelIDRunes", func(t *testing.T) {
		in := strings.Repeat("a", maxModelIDRunes+40)
		got := sanitizeModelID(in)
		if len(got) != maxModelIDRunes {
			t.Fatalf("len = %d, want %d", len(got), maxModelIDRunes)
		}
		if got != strings.Repeat("a", maxModelIDRunes) {
			t.Errorf("capped id = %q, want the first %d runes of the input", got, maxModelIDRunes)
		}
	})

	t.Run("the cap counts runes, not bytes", func(t *testing.T) {
		// 96 é is 192 bytes. The filter used to DELETE multi-byte runes, so
		// this case only ever proved the alphabet; now that they survive it
		// proves the cap is measured in runes — a byte cap would emit half a
		// name (and could split a rune).
		in := strings.Repeat("é", 200) + "abc"
		want := strings.Repeat("é", maxModelIDRunes)
		got := sanitizeModelID(in)
		if got != want {
			t.Errorf("sanitizeModelID(%q) = %q, want %q", in, got, want)
		}
		if len([]rune(got)) != maxModelIDRunes {
			t.Errorf("capped id is %d runes, want %d", len([]rune(got)), maxModelIDRunes)
		}
	})

	t.Run("the cap cannot leave a trailing space", func(t *testing.T) {
		// Truncation now lands mid-name because names have spaces. A pending
		// separator is only written when a printable rune still fits after it
		// (kept+1 < maxModelIDRunes), so the id never ends on a space — not
		// even when the cap falls right on one.
		got := sanitizeModelID("a " + strings.Repeat("b", 120))
		if len([]rune(got)) != maxModelIDRunes {
			t.Errorf("len(runes) = %d, want %d for %q", len([]rune(got)), maxModelIDRunes, got)
		}
		if strings.HasSuffix(got, " ") {
			t.Errorf("capped id %q ends with a space", got)
		}
	})

	t.Run("the cap on the exact boundary cannot leave a trailing space", func(t *testing.T) {
		// The boundary the kept+1 guard exists for: 95 kept runes + a space
		// would be rune 96, i.e. a name whose last character is whitespace.
		// The separator is skipped and "x" takes slot 96 instead.
		got := sanitizeModelID(strings.Repeat("a", 95) + "  x")
		if len([]rune(got)) != maxModelIDRunes {
			t.Errorf("len(runes) = %d, want %d for %q", len([]rune(got)), maxModelIDRunes, got)
		}
		if strings.HasSuffix(got, " ") {
			t.Errorf("capped id %q ends with a space", got)
		}
	})

	t.Run("sanitizing twice changes nothing", func(t *testing.T) {
		// The picker dedupes and agent_models / models[].model match on EXACT
		// equality, so a non-idempotent filter would let one model show up as
		// two candidates that no config lookup can tell apart.
		for _, tc := range tests {
			once := sanitizeModelID(tc.in)
			if twice := sanitizeModelID(once); twice != once {
				t.Errorf("sanitizeModelID(%q) = %q, but sanitizing again gives %q", tc.in, once, twice)
			}
		}
	})
}

// --- Step A2 regression gate: the n_ctx probe --------------------------------
//
// probeModelsEndpoint keeps its (ctx, baseURL) int contract and its
// swallow-everything semantics. These pin the candidate it now asks for and the
// two-pass selection, so the shared fetch cannot change discovery observably.

func TestProbeModelsEndpoint_SelectsLoadedThenAnyNCtx(t *testing.T) {
	t.Run("prefers the model marked loaded", func(t *testing.T) {
		ms := newModelsServer(t, http.StatusOK, `{"object":"list","data":[`+
			`{"id":"a","meta":{"n_ctx":2048},"status":{"value":"other"}},`+
			`{"id":"b","meta":{"n_ctx":8192},"status":{"value":"loaded"}}`+
			`]}`)
		c := NewClient(Config{BaseURL: ms.server.URL})
		if got := c.probeModelsEndpoint(context.Background(), ms.server.URL); got != 8192 {
			t.Errorf("probe = %d, want the loaded model's 8192", got)
		}
		if want := []string{"/v1/models"}; len(ms.paths) != 1 || ms.paths[0] != want[0] {
			t.Fatalf("requested paths = %#v, want %#v", ms.paths, want)
		}
	})

	t.Run("falls back to any entry advertising n_ctx", func(t *testing.T) {
		ms := newModelsServer(t, http.StatusOK, `{"object":"list","data":[`+
			`{"id":"a"},{"id":"b","meta":{"n_ctx":4096}}`+
			`]}`)
		c := NewClient(Config{BaseURL: ms.server.URL})
		if got := c.probeModelsEndpoint(context.Background(), ms.server.URL); got != 4096 {
			t.Errorf("probe = %d, want 4096", got)
		}
	})

	t.Run("no n_ctx anywhere means 0, not an error", func(t *testing.T) {
		ms := newModelsServer(t, http.StatusOK, `{"object":"list","data":[{"id":"a"}]}`)
		c := NewClient(Config{BaseURL: ms.server.URL})
		if got := c.probeModelsEndpoint(context.Background(), ms.server.URL); got != 0 {
			t.Errorf("probe = %d, want 0", got)
		}
	})

	t.Run("a non-2xx is swallowed", func(t *testing.T) {
		ms := newModelsServer(t, http.StatusUnauthorized, `{"error":{"message":"nope"}}`)
		c := NewClient(Config{BaseURL: ms.server.URL})
		if got := c.probeModelsEndpoint(context.Background(), ms.server.URL); got != 0 {
			t.Errorf("probe = %d, want 0 for a 401", got)
		}
	})

	t.Run("an unreachable endpoint is swallowed, never panics", func(t *testing.T) {
		c := NewClient(Config{BaseURL: "http://127.0.0.1:1"})
		if got := c.probeModelsEndpoint(context.Background(), "http://127.0.0.1:1"); got != 0 {
			t.Errorf("probe = %d, want 0 for a refused connection", got)
		}
	})

	t.Run("a body past the cap is swallowed, not decoded", func(t *testing.T) {
		ms := newModelsServer(t, http.StatusOK, `{"object":"list","data":[{"id":"`+
			strings.Repeat("m", maxModelsBodyBytes+1)+`"}]}`)
		c := NewClient(Config{BaseURL: ms.server.URL})
		if got := c.probeModelsEndpoint(context.Background(), ms.server.URL); got != 0 {
			t.Errorf("probe = %d, want 0 for an oversized body", got)
		}
	})
}

func TestProbeModelsEndpoint_ProbesTheVersionedBaseOnce(t *testing.T) {
	// The live bug: for a base ending in /v1 the probe used to ask
	// "…/v1/v1/models" first. It must now ask "…/v1/models" and nothing else.
	ms := newModelsServer(t, http.StatusOK, `{"object":"list","data":[`+
		`{"id":"b","meta":{"n_ctx":32768},"status":{"value":"loaded"}}]}`)
	c := NewClient(Config{BaseURL: ms.server.URL + "/v1"})

	if got := c.probeModelsEndpoint(context.Background(), ms.server.URL+"/v1"); got != 32768 {
		t.Errorf("probe = %d, want 32768", got)
	}
	if want := []string{"/v1/models"}; len(ms.paths) != 1 || ms.paths[0] != want[0] {
		t.Fatalf("requested paths = %#v, want exactly %#v (never /v1/v1/models)", ms.paths, want)
	}
	for _, p := range ms.paths {
		if strings.Contains(p, "/v1/v1/") {
			t.Errorf("the probe requested the dead double-version path %q", p)
		}
	}
}

func TestDiscoverBackend_UsesModelsNCtxWhenPropsMissing(t *testing.T) {
	// End-to-end proof that the refactor kept discovery working: /props is
	// absent, so backend identification falls through to /v1/models'
	// meta.n_ctx.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"object":"list","data":[`+
				`{"id":"x","status":{"value":"loaded"},"meta":{"n_ctx":16384}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	c := NewClient(Config{BaseURL: server.URL})
	if got := c.DiscoverBackend(context.Background()); got != BackendLlamaCPP {
		t.Errorf("backend = %q, want llama.cpp", got)
	}
	if got := c.ContextSize(); got != 16384 {
		t.Errorf("ContextSize() = %d, want the advertised 16384", got)
	}
}
