// Endpoint model discovery: the read side of "what does this endpoint serve?".
//
// This file owns the wire types, the URL candidates and the hardening for data
// that comes back from a REMOTE server. Both consumers render the ids (the CLI's
// `config list-models`, the TUI's /model picker) and one of them persists them
// into config.json, so untrusted input reaches a terminal and a config file
// without passing through any other layer. That is why sanitizing happens here,
// once, rather than at each display site.

package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

const (
	// maxModelsCount caps the list ListModels returns. An OpenRouter-class
	// catalog runs to hundreds of entries and every consumer caps far below it
	// (the CLI shows 200, the picker windows its row), so an unbounded list is
	// pure memory plus a rendering hazard. Truncation needs no second return
	// value: the cap is a package-level contract, so a caller detects it with
	// len(models) == maxModelsCount.
	maxModelsCount = 500

	// maxModelsBodyBytes bounds a 2xx /models body before decoding, the same
	// hazard maxCompletionBodyBytes covers (client.go:934-939): a broken or
	// hostile server streaming an unbounded success body must not be able to
	// exhaust memory through the decoder. 1 MiB is generous — it is above the
	// whole public OpenRouter catalog.
	maxModelsBodyBytes = 1 << 20

	// maxModelIDRunes caps one advertised id. The string is remote, and it is
	// both printed and written to config.json, so an arbitrary length is a
	// layout hazard even after sanitizeModelID has dropped what a name can
	// never mean. The cap is applied AFTER whitespace collapsing and counts the
	// collapsed space as a rune, and it can never leave a trailing space: a
	// pending separator is only written when at least one printable rune still
	// fits after it (see sanitizeModelID).
	maxModelIDRunes = 96
)

// ModelCard is one entry of the endpoint's model list. It is a wire type: it is
// never serialized into config.json (the config side reuses ModelSetting), and
// it deliberately carries no key material.
type ModelCard struct {
	// ID is the name to send in a completion request. It always comes out of
	// sanitizeModelID: non-empty, no control characters, single-spaced (runs of
	// whitespace collapsed to one space, never leading or trailing), and at
	// most maxModelIDRunes runes.
	ID string `json:"id"`
	// Object is the provider's resource label, normally "model".
	Object string `json:"object"`
	// Created is the provider's creation timestamp (Unix seconds), 0 when the
	// endpoint omits it.
	Created int64 `json:"created"`
	// OwnedBy is the publishing org, empty when the endpoint omits it.
	OwnedBy string `json:"owned_by"`
	// NCTX is the context window the endpoint advertises for this model, taken
	// from llama.cpp's optional `meta.n_ctx`. 0 means NOT ADVERTISED, which is
	// not the same as a known value: callers must fall back to their own
	// configured context size rather than treat 0 as a tiny window.
	NCTX int `json:"-"`
}

// ModelsResponse is the public shape of a `/v1/models` payload, kept for
// callers that want the envelope (Object + Data) instead of the bare list.
// ListModels returns []ModelCard because that is all either surface needs.
type ModelsResponse struct {
	Object string      `json:"object"`
	Data   []ModelCard `json:"data"`
}

// modelsEnvelope is the DECODE shape of the same payload. It is separate from
// ModelsResponse because the interesting fields are not on the public type:
// llama.cpp marks the resident model with `status.value` and reports its
// window in `meta.n_ctx`, and the n_ctx probe (client.go probeModelsEndpoint)
// selects on both. Mirrors the anonymous struct this replaced at
// client.go:550-560.
type modelsEnvelope struct {
	Object string               `json:"object"`
	Data   []modelsEnvelopeCard `json:"data"`
}

type modelsEnvelopeCard struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
	Status  struct {
		Value string `json:"value"`
	} `json:"status"`
	Meta *struct {
		NCtx int `json:"n_ctx"`
	} `json:"meta,omitempty"`
}

// nctx returns the advertised context window, 0 when the endpoint sent no
// `meta` object at all (every OpenAI-compatible server today).
func (c modelsEnvelopeCard) nctx() int {
	if c.Meta == nil {
		return 0
	}
	return c.Meta.NCtx
}

// decodeModelsEnvelope decodes a /models body. The UTF-8 BOM is stripped for
// the same reason as the completion paths (client.go:155-157): gateways glue it
// on, and encoding/json rejects it, which would surface as a confusing parse
// error for an otherwise valid list.
func decodeModelsEnvelope(body []byte) (modelsEnvelope, error) {
	var env modelsEnvelope
	body = bytes.TrimPrefix(body, []byte(utf8BOM))
	if err := json.Unmarshal(body, &env); err != nil {
		return modelsEnvelope{}, err
	}
	return env, nil
}

// cards maps the envelope onto the public wire type. Every id passes through
// sanitizeModelID and an entry whose id is empty afterwards is DROPPED: a blank
// name cannot address a model, and letting it through would put an
// unselectable row in the picker and an unusable entry in a config write.
//
// The list is capped at maxModelsCount; hitting the cap exactly is the caller's
// truncation signal (see maxModelsCount).
func (e modelsEnvelope) cards() []ModelCard {
	if len(e.Data) == 0 {
		return nil
	}
	cards := make([]ModelCard, 0, len(e.Data))
	for _, raw := range e.Data {
		id := sanitizeModelID(raw.ID)
		if id == "" {
			continue
		}
		cards = append(cards, ModelCard{
			ID:      id,
			Object:  raw.Object,
			Created: raw.Created,
			OwnedBy: raw.OwnedBy,
			NCTX:    raw.nctx(),
		})
		if len(cards) == maxModelsCount {
			break
		}
	}
	return cards
}

// response returns the envelope as the public list type.
func (e modelsEnvelope) response() ModelsResponse {
	return ModelsResponse{Object: e.Object, Data: e.cards()}
}

// modelsVersionSuffix matches a base URL whose path already ends in an API
// version segment: /v1, /v4, /v12.
var modelsVersionSuffix = regexp.MustCompile(`/v[0-9]+$`)

// ModelsURLs returns the `/models` candidates for a configured base URL, in the
// order they should be tried.
//
// The rule matches the convention chatCompletionURL already states at
// client.go:90-102: a base URL with a path (e.g.
// "https://api.z.ai/api/coding/paas/v4") is a TRUE base the caller controls, so
// `/models` is its sibling — `…/paas/v4/models`. A base with no path
// (llama.cpp at "http://localhost:9931") gets "/v1/models".
//
// This also removes a live bug: the probe used to append "/v1/models" to
// whatever the base was, so "https://api.host/v1" produced the dead request
// "…/v1/v1/models" on every probe, and a versioned prefix base like
// "…/api/coding/paas/v4" never reached its real endpoint at all.
//
// The three rules below are mutually exclusive and evaluated in priority order,
// so a lower-priority rule can never re-add what a higher one matched — hence
// the dedupe, which is the invariant that "…/v1/v1/models" is unreachable
// structurally, not decoration. Only rule 3 emits more than one candidate, and
// it emits the ORIGINAL probe's two-step chain so this function stays a strict
// SUPERSET of the behavior it replaced: a base whose path is neither empty nor a
// version segment ("http://host/prefix") is tried at "…/prefix/v1/models" before
// the origin rescue, and dropping that first step would regress n_ctx discovery
// for a llama.cpp server mounted under a prefix.
func ModelsURLs(baseURL string) []string {
	base := strings.TrimSuffix(baseURL, "/")
	if base == "" {
		return nil
	}

	u, err := url.Parse(base)
	if err != nil {
		// Unparseable: there is no path to reason about, so issue the request
		// at the literal base and let the walk report the transport failure
		// instead of silently returning no candidates.
		return []string{base + "/v1/models"}
	}

	path := u.Path
	origin := u.Scheme + "://" + u.Host

	var out []string
	add := func(candidate string) {
		for _, existing := range out {
			if existing == candidate {
				return
			}
		}
		out = append(out, candidate)
	}

	switch {
	case modelsVersionSuffix.MatchString(path):
		// 1. versioned base: /models is its sibling.
		add(base + "/models")
	case path == "" || path == "/":
		// 2. no path: the OpenAI default prefix. Unchanged from the old probe,
		//    so llama.cpp at http://localhost:9931 keeps working verbatim.
		add(base + "/v1/models")
	default:
		// 3. base + "/v1/models" first, then the server root. A prefix that is
		//    NOT a version segment ("…/gateway") has no defensible /models
		//    sibling — guessing one is a coin flip — but it MIGHT still be a
		//    proxy that answers at "…/gateway/v1/models", and the probe this
		//    function replaced tried exactly that before falling back to the
		//    origin. Dropping the first step would quietly regress n_ctx
		//    discovery for a llama.cpp server mounted under a prefix, so both
		//    are emitted, in that order.
		add(base + "/v1/models")
		if origin == "://" {
			// Opaque value (no scheme/host): nothing to rebuild, and the base
			// candidate above is already the only one there is.
			break
		}
		add(origin + "/v1/models")
	}

	return out
}

// ansiEscapeSeq matches an ANSI escape sequence: CSI (ESC [ params … final) or
// a bare two-character escape. It exists so sanitizeModelID can delete the
// WHOLE sequence: filtering the alphabet alone would keep the printable
// parameters of "\033[31m" and leave a visible "31m" glued to the id.
var ansiEscapeSeq = regexp.MustCompile("\x1b\\[[0-9;?]*[ -/]*[@-~]|\x1b[@-Z\\\\_]")

// sanitizeModelID reduces a remote-supplied model id to something safe to
// render in a terminal and to persist in config.json:
//
//   - ANSI escape sequences are dropped whole (ansiEscapeSeq);
//   - control characters and format characters — bidi overrides, zero-width
//     joiners, everything unicode.IsPrint excludes — are dropped;
//   - the four escape-sensitive characters — double quote, single quote,
//     backtick and backslash — are dropped, as the old alphabet did;
//   - any RUN of whitespace (unicode.IsSpace) collapses to exactly ONE U+0020,
//     and the ends are trimmed, so the result never starts, ends or doubles up
//     on a space;
//   - everything else — spaces included, plus parentheses, commas, '=', '@',
//     CJK, accents — is preserved verbatim.
//
// "" means "no usable id"; the caller drops such an entry (see cards).
//
// Invariants, all true BY CONSTRUCTION rather than by a trailing TrimSpace: at
// most maxModelIDRunes runes; never empty-but-whitespace; never a leading,
// trailing or doubled space; never a control character; and idempotent —
// sanitizeModelID(sanitizeModelID(x)) == sanitizeModelID(x).
//
// Exactness is the point: a real name like "Qwen3.8 Flash Next" survives
// byte-for-byte, because that exact string is what has to go back on the wire
// as the "model" field of every request to the endpoint that serves it. The
// filter must never invent a name the endpoint does not advertise.
func sanitizeModelID(id string) string {
	id = ansiEscapeSeq.ReplaceAllString(id, "")

	var b strings.Builder
	b.Grow(len(id))
	kept := 0
	// pendingSpace marks a whitespace run seen so far. It is emitted lazily,
	// only when a printable rune follows, which is what trims the ends: a
	// leading run has nothing kept before it, and a trailing run is never
	// flushed.
	pendingSpace := false
	for _, r := range id {
		if kept == maxModelIDRunes {
			break
		}
		if unicode.IsSpace(r) {
			// Space-like runes are handled here and never written as
			// themselves, so isModelIDRune refuses them too.
			if kept > 0 {
				pendingSpace = true
			}
			continue
		}
		if !isModelIDRune(r) {
			continue
		}
		// r is printable and kept < maxModelIDRunes, so r itself still fits:
		// writing the separator now can never produce a trailing space, not
		// even when the cap lands mid-name.
		if pendingSpace && kept+1 < maxModelIDRunes {
			b.WriteRune(' ')
			kept++
		}
		pendingSpace = false
		b.WriteRune(r)
		kept++
	}
	return b.String()
}

// isModelIDRune reports whether r survives the sanitizeModelID filter on its
// own. Whitespace is NOT handled here: the caller collapses runs of it into
// one space, so a rune that is space-like must not also be written as itself.
// Everything printable survives — model names are the endpoint's to choose,
// and gufo-style servers name models with spaces ("Qwen3.8 Flash Next"):
// deleting them produced a name no provider recognizes, which the picker then
// wrote straight into config.json. What is refused is what a name can never
// MEAN: control characters, bidi/zero-width format characters (excluded by
// unicode.IsPrint), and the quote/backslash set the old alphabet already
// dropped.
func isModelIDRune(r rune) bool {
	switch r {
	case '"', '\'', '`', '\\':
		return false
	}
	return unicode.IsPrint(r) && !unicode.IsSpace(r)
}

// errNoModelsAdvertised is reported when an endpoint answered successfully but
// named no usable model, and seeds the failure list so ListModels can never
// return an empty list with a nil error. The URL is deliberately not repeated
// in the message: callers know the endpoint they asked (and print it themselves
// when that helps), so this keeps the key-free error short.
var errNoModelsAdvertised = errors.New("endpoint advertised no models")

// listFailures keeps the most informative failure across the candidate walk.
//
// A rejected credential outranks everything else: the same key goes to every
// candidate, so "API error (401): …" explains the failures after it too, while
// surfacing a later DNS or connection error instead would send the user off to
// debug their network rather than their key. Otherwise the LAST error wins — it
// describes the endpoint the caller never reached.
type listFailures struct {
	credential error
	last       error
}

// add records one candidate's failure. A nil err is ignored, so callers may
// record unconditionally.
func (f *listFailures) add(err error) {
	if err == nil {
		return
	}
	if isCredentialError(err) && f.credential == nil {
		f.credential = err
	}
	f.last = err
}

// err returns the failure to report. It is never nil, which is what lets
// ListModels honor "never (empty, nil)".
func (f *listFailures) err() error {
	if f.credential != nil {
		return f.credential
	}
	if f.last != nil {
		return f.last
	}
	return errNoModelsAdvertised
}

// isCredentialError reports a 401/403 StatusError: the request was well-formed
// and the endpoint answered, it just refused this key.
func isCredentialError(err error) bool {
	var se *StatusError
	if !errors.As(err, &se) {
		return false
	}
	return se.StatusCode == http.StatusUnauthorized || se.StatusCode == http.StatusForbidden
}

// ListModels fetches the models this client's endpoint advertises.
//
// Contract:
//   - It returns either a non-empty slice or a non-nil error — never
//     (empty, nil). A reachable endpoint that advertises nothing is an error
//     (errNoModelsAdvertised), because "no models" and "could not look" must
//     stay distinguishable: the first is a fact to report, the second is a
//     condition the caller may want to retry or ignore.
//   - It does NOT impose a deadline. Config.Timeout is dead and the shared
//     http.Client is deliberately Timeout: 0 because streaming must not be cut
//     off (client.go:70-75), so the caller owns the bound: pass a
//     context.WithTimeout (the CLI uses 10s, the picker 8s).
//   - It never constructs an http.Client: the request goes out on c.httpClient,
//     the one instance tests inject and the rest of the package shares.
func (c *Client) ListModels(ctx context.Context) ([]ModelCard, error) {
	// Snapshot under the read lock, the convention at client.go:436-437: the
	// network calls must not hold c.mu (TUI rendering reads ContextSize
	// concurrently) and must not read cfg unguarded either.
	c.mu.RLock()
	baseURL := strings.TrimSuffix(c.cfg.BaseURL, "/")
	apiKey := c.cfg.APIKey
	c.mu.RUnlock()

	candidates := ModelsURLs(baseURL)
	if len(candidates) == 0 {
		return nil, errors.New("cannot list models: no endpoint URL configured")
	}

	var failures listFailures
	for _, modelsURL := range candidates {
		body, err := c.fetchModelsBody(ctx, apiKey, modelsURL)
		if err != nil {
			failures.add(err)
			continue
		}

		env, err := decodeModelsEnvelope(body)
		if err != nil {
			// A 200 that is not a model list (an HTML page from a proxy, a
			// gateway's JSON wrapper) is worth naming as a decode failure
			// rather than reporting "advertised no models".
			failures.add(fmt.Errorf("failed to decode model list: %w", err))
			continue
		}

		// Mapping through ModelsResponse keeps the public envelope type honest:
		// the list handed back here is exactly its "data".
		cards := env.response().Data
		if len(cards) == 0 {
			failures.add(errNoModelsAdvertised)
			continue
		}
		return cards, nil
	}

	return nil, failures.err()
}
