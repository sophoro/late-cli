package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"late/internal/client"
	appconfig "late/internal/config"
)

// The endpoint verbs are tested against a real httptest server, because the
// contract these three verbs make is about a network call AND a file: what a
// 401 costs (exit 1, no write), what an unreachable host costs (a warning and a
// write), and what a success must NEVER cost (a config file created by a verb
// that only looked). internal/client's own tests cover the wire; these cover the
// CLI's decisions on top of it.
//
// They reuse config_cmd_test.go's configSandbox for the same reason the sync
// tests do: the writers resolve their destination from configenv.Detect(), so a
// workspace or config home leaked from the developer's shell would point every
// fixture at the wrong file — and half these assertions are "nothing was written
// THERE".

// modelsEndpoint serves a fixed /models body and counts the requests it took, so
// a test can assert both what the verb printed and whether the endpoint was
// consulted at all (the refusal paths must not spend a request).
type modelsEndpoint struct {
	server   *httptest.Server
	requests int
	authSeen []string
}

func modelsEndpointWith(t *testing.T, status int, body string) *modelsEndpoint {
	t.Helper()
	ep := &modelsEndpoint{}
	ep.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ep.requests++
		ep.authSeen = append(ep.authSeen, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		if status != 0 && status != http.StatusOK {
			w.WriteHeader(status)
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(ep.server.Close)
	return ep
}

// modelsEndpointServing is the happy path: an OpenAI-shaped list of the given
// ids, first-owned_by populated so the columns have something to show.
func modelsEndpointServing(t *testing.T, ids ...string) *modelsEndpoint {
	t.Helper()
	var parts []string
	for i, id := range ids {
		parts = append(parts, fmt.Sprintf(`{"id":%q,"object":"model","created":%d,"owned_by":"owner-%d"}`, id, 1700000000+i, i))
	}
	return modelsEndpointWith(t, http.StatusOK, `{"object":"list","data":[`+strings.Join(parts, `,`)+`]}`)
}

// setModelStdin points --key-stdin (and the picker's prompt) at a fixed string
// for one test and puts the real stream back afterwards. The seam exists because
// os.Stdin under `go test` is whatever the binary inherited, and "an empty read
// is a refusal, never an empty key" has to be asserted on an empty stream.
func setModelStdin(t *testing.T, value string) {
	t.Helper()
	original := configModelStdin
	configModelStdin = strings.NewReader(value)
	t.Cleanup(func() { configModelStdin = original })
}

// decodeListModelsJSON decodes into a map rather than a mirror struct on
// purpose: these tests assert the SHAPES a consumer reads (count next to the
// array it sizes, truncated distinct from a missing key), and a map makes
// "field absent" fail differently from "field false".
func decodeListModelsJSON(t *testing.T, out string) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("`list-models --json` is not valid JSON (%v):\n%s", err, out)
	}
	return payload
}

// listModelsArray returns payload["models"] as a list of id strings, failing the
// test if the shape is wrong rather than returning ok=false to every caller.
func listModelsArray(t *testing.T, payload map[string]any) []map[string]any {
	t.Helper()
	raw, ok := payload["models"].([]any)
	if !ok {
		t.Fatalf("payload has no models array: %#v", payload)
	}
	out := make([]map[string]any, 0, len(raw))
	for _, entry := range raw {
		object, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("models entry is not an object: %#v", entry)
		}
		out = append(out, object)
	}
	return out
}

// firstLines is a failure-message helper: the assertions about row numbering care
// about the head of the table, and dumping 200 rows into a t.Errorf buries the
// one line that was wrong.
func firstLines(out string, n int) string {
	lines := strings.Split(out, "\n")
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, "\n")
}

// writtenConfig reads a written fixture back through the real struct, because
// "the entry landed" is a claim about what late will load, not about bytes.
func writtenConfig(t *testing.T, path string) appconfig.Config {
	t.Helper()
	content := readFileForTest(t, path)
	var cfg appconfig.Config
	if err := json.Unmarshal([]byte(content), &cfg); err != nil {
		t.Fatalf("the written file does not parse (%v):\n%s", err, content)
	}
	return cfg
}

// entryFor finds a models[] entry by model name in test code, so an assertion
// about "the entry for beta" reads as that instead of as an index.
func entryFor(cfg appconfig.Config, model string) (appconfig.ModelSetting, bool) {
	for _, m := range cfg.Models {
		if m.Model == model {
			return m, true
		}
	}
	return appconfig.ModelSetting{}, false
}

// TestConfigListModelsJSONShape pins the machine form and, with it, the two
// properties that make the verb safe to run at all: no config file appears, and
// the credential never reaches either stream.
func TestConfigListModelsJSONShape(t *testing.T) {
	root, _ := configSandbox(t)
	// A key the endpoint REQUIRES: if the verb printed it anywhere, the
	// combined-output assertion below catches it.
	const secret = "sk-listendpointsecret1"
	ep := modelsEndpointWith(t, http.StatusOK, `{"object":"list","data":[`+
		`{"id":"gpt-4o","object":"model","created":1715300000,"owned_by":"openai"},`+
		`{"id":"llama-3.1:8b","object":"model","created":1,"owned_by":"local","meta":{"n_ctx":8192}}`+
		`]}`)

	result := runConfigOK(t, "list-models", "--url", ep.server.URL, "--key", secret, "--json")

	payload := decodeListModelsJSON(t, result.stdout)
	if payload["schema_version"] != float64(1) {
		t.Errorf("schema_version = %v, want 1", payload["schema_version"])
	}
	if payload["url"] != ep.server.URL {
		t.Errorf("url = %v, want %s", payload["url"], ep.server.URL)
	}
	if payload["truncated"] != false {
		t.Errorf("truncated = %v, want false for a two-row list", payload["truncated"])
	}
	models := listModelsArray(t, payload)
	if len(models) != 2 || payload["count"] != float64(2) {
		t.Fatalf("count/models disagree with the endpoint: count=%v models=%d", payload["count"], len(models))
	}
	if models[0]["id"] != "gpt-4o" || models[0]["owned_by"] != "openai" {
		t.Errorf("models[0] = %v, want id gpt-4o owned_by openai", models[0])
	}
	if models[0]["created"] != float64(1715300000) {
		t.Errorf("models[0].created = %v, want the endpoint's 1715300000", models[0]["created"])
	}
	// 0 is NOT ADVERTISED, which the JSON must report as 0 rather than omit the
	// field or invent a window: a consumer that treats it as "8192 by default"
	// would be guessing at a provider's limits.
	if models[0]["context_size_tokens"] != float64(0) {
		t.Errorf("models[0].context_size_tokens = %v, want 0 for an endpoint that advertises none", models[0]["context_size_tokens"])
	}
	if models[1]["context_size_tokens"] != float64(8192) {
		t.Errorf("models[1].context_size_tokens = %v, want llama.cpp's advertised 8192", models[1]["context_size_tokens"])
	}
	if ep.requests != 1 {
		t.Errorf("the endpoint was asked %d times, want exactly 1", ep.requests)
	}
	if len(ep.authSeen) == 1 && ep.authSeen[0] != "Bearer "+secret {
		t.Errorf("Authorization = %q, want the Bearer form", ep.authSeen[0])
	}
	if strings.Contains(result.combined(), secret) {
		t.Errorf("the credential reached the output:\n%s", result.combined())
	}
	assertNoConfigWritten(t, root)
}

// TestConfigListModelsHumanRowsAndFilter checks the numbered table, the ctx
// column's dash for "not advertised", and that --filter narrows without a sort
// being asked for.
func TestConfigListModelsHumanRowsAndFilter(t *testing.T) {
	root, _ := configSandbox(t)
	ep := modelsEndpointServing(t, "alpha-1", "beta-2", "llama-3.1:8b")

	all := runConfigOK(t, "list-models", "--url", ep.server.URL)
	for _, want := range []string{"1  alpha-1", "2  beta-2", "3  llama-3.1:8b"} {
		if !strings.Contains(all.stdout, want) {
			t.Errorf("the numbered rows must be in endpoint order, missing %q:\n%s", want, all.stdout)
		}
	}
	if !strings.Contains(all.stdout, "credential: none") {
		t.Errorf("a keyless call must say where the credential came from:\n%s", all.stdout)
	}

	filtered := runConfigOK(t, "list-models", "--url", ep.server.URL, "--filter", "llama")
	if !strings.Contains(filtered.stdout, "llama-3.1:8b") {
		t.Errorf("--filter must keep the matching id:\n%s", filtered.stdout)
	}
	if strings.Contains(filtered.stdout, "alpha-1") || strings.Contains(filtered.stdout, "beta-2") {
		t.Errorf("--filter must drop the rest:\n%s", filtered.stdout)
	}
	if !strings.Contains(filtered.stdout, "models: 1 of 1 shown") {
		t.Errorf("the footer must count against the filtered list:\n%s", filtered.stdout)
	}
	assertNoConfigWritten(t, root)
}

// TestConfigListModelsTruncated is the 200-row cap: the rows shown, the sentence
// that names the rest, and the same fact in --json — plus --all overriding both.
func TestConfigListModelsTruncated(t *testing.T) {
	configSandbox(t)
	ids := make([]string, 0, 250)
	for i := range 250 {
		ids = append(ids, fmt.Sprintf("model-%03d", i))
	}
	ep := modelsEndpointServing(t, ids...)

	capped := runConfigOK(t, "list-models", "--url", ep.server.URL)
	if !strings.Contains(capped.stdout, "…and 50 more (use --all)") {
		t.Errorf("a capped list must say how many were dropped and how to see them:\n%s", capped.stdout)
	}
	if rows := countPrefixLines(capped.stdout, "200  "); rows != 1 {
		t.Errorf("the 200th row must be printed (found %d lines starting with it):\n%s", rows, firstLines(capped.stdout, 5))
	}
	if strings.Contains(capped.stdout, "201  ") {
		t.Errorf("row 201 must not be printed")
	}

	payload := decodeListModelsJSON(t, runConfigOK(t, "list-models", "--url", ep.server.URL, "--json").stdout)
	if payload["count"] != float64(200) || payload["truncated"] != true {
		t.Errorf("capped --json = count %v truncated %v, want 200/true", payload["count"], payload["truncated"])
	}

	full := decodeListModelsJSON(t, runConfigOK(t, "list-models", "--url", ep.server.URL, "--json", "--all").stdout)
	if full["count"] != float64(250) || full["truncated"] != false {
		t.Errorf("--all --json = count %v truncated %v, want 250/false", full["count"], full["truncated"])
	}
}

// TestConfigListModelsUnauthorizedExitsOne is the typed-error contract: the
// verb's exit code is what a script branches on, and the text has to be the
// provider's own verdict, not a paraphrase.
func TestConfigListModelsUnauthorizedExitsOne(t *testing.T) {
	root, _ := configSandbox(t)
	const secret = "sk-refusedsecret1234"
	ep := modelsEndpointWith(t, http.StatusUnauthorized, `{"error":{"message":"Invalid API key","type":"invalid_request_error"}}`)

	result := runConfigCommand(t, "list-models", "--url", ep.server.URL, "--key", secret)
	if result.code != 1 {
		t.Fatalf("exit code = %d, want 1\nstdout:\n%s", result.code, result.stdout)
	}
	if !strings.Contains(result.stderr, "API error (401)") {
		t.Errorf("stderr must carry the typed error text:\n%s", result.stderr)
	}
	if !strings.Contains(result.stderr, "Invalid API key") {
		t.Errorf("the provider's own message must survive:\n%s", result.stderr)
	}
	if !strings.Contains(result.stderr, ep.server.URL) {
		t.Errorf("the message must name the endpoint that refused:\n%s", result.stderr)
	}
	if strings.Contains(result.combined(), secret) {
		t.Errorf("a refused key must not be echoed back:\n%s", result.combined())
	}
	if result.stdout != "" {
		t.Errorf("a failure must print no report on stdout:\n%s", result.stdout)
	}
	assertNoConfigWritten(t, root)
}

// TestConfigListModelsWorksWithoutAnyConfigFile is the read-only promise stated
// as a test: an endpoint call on a machine with no config.json prints models and
// still has no config.json afterwards.
func TestConfigListModelsWorksWithoutAnyConfigFile(t *testing.T) {
	root, loaded := configSandbox(t)
	ep := modelsEndpointServing(t, "only-model")

	if _, err := os.Stat(loaded); !os.IsNotExist(err) {
		t.Fatalf("fixture created a config file: %v", err)
	}
	result := runConfigOK(t, "list-models", "--url", ep.server.URL)
	if !strings.Contains(result.stdout, "only-model") {
		t.Errorf("with no config file the endpoint answer is still the answer:\n%s", result.stdout)
	}
	assertNoConfigWritten(t, root)
	assertAbsent(t, loaded+".bak")
}

// TestConfigListModelsRefusesWriteFlags keeps the read-only verb from silently
// dropping a flag that meant to write: the error names the flag.
func TestConfigListModelsRefusesWriteFlags(t *testing.T) {
	configSandbox(t)
	ep := modelsEndpointServing(t, "m")

	// Value flags carry their value so the parse reaches the write-flag check
	// instead of stopping at "unexpected argument"; the boolean ones do not.
	for _, tc := range []struct{ flag, value string }{
		{"--apply", ""},
		{"--model", "m"},
		{"--default", ""},
		{"--layer", "project"},
		{"--replace", ""},
		{"--discover", ""},
		{"--for", "coder"},
		{"--context-size-tokens", "4096"},
	} {
		args := []string{"list-models", "--url", ep.server.URL, tc.flag}
		if tc.value != "" {
			args = append(args, tc.value)
		}
		result := runConfigCommand(t, args...)
		if result.code != 1 {
			t.Errorf("%s on list-models: exit code = %d, want 1\n%s", tc.flag, result.code, result.combined())
			continue
		}
		if !strings.Contains(result.stderr, tc.flag) {
			t.Errorf("%s must be named in its own refusal:\n%s", tc.flag, result.stderr)
		}
		if !strings.Contains(result.stderr, "writes nothing") {
			t.Errorf("the refusal must say why the flag is not here:\n%s", result.stderr)
		}
	}
}

// addModelJSON mirrors `add-model --json` independently of configAddModelJSON.
type addModelJSON struct {
	SchemaVersion      int      `json:"schema_version"`
	Layer              string   `json:"layer"`
	Path               string   `json:"path"`
	Applied            bool     `json:"applied"`
	Action             string   `json:"action"`
	URL                string   `json:"url"`
	KeySource          string   `json:"key_source"`
	Key                string   `json:"key"`
	Model              string   `json:"model"`
	Reference          string   `json:"reference"`
	Default            bool     `json:"default"`
	Roles              []string `json:"roles"`
	Backup             *string  `json:"backup"`
	DroppedUnknownKeys []string `json:"dropped_unknown_keys"`
	Warnings           []string `json:"warnings"`
}

func decodeAddModelJSON(t *testing.T, out string) addModelJSON {
	t.Helper()
	var payload addModelJSON
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("`add-model --json` is not valid JSON (%v):\n%s", err, out)
	}
	return payload
}

// TestConfigAddModelDryRunWritesNothing is the default-behaviour guard for the
// writer: the preview reads as the promise, nothing lands, exit 0.
func TestConfigAddModelDryRunWritesNothing(t *testing.T) {
	root, loaded := configSandbox(t)
	ep := modelsEndpointServing(t, "gpt-4o")

	result := runConfigOK(t, "add-model", "--url", ep.server.URL, "--model", "gpt-4o")

	if !strings.Contains(result.stdout, "re-run with --apply to write") {
		t.Errorf("a dry run must end by naming the opt-in:\n%s", result.stdout)
	}
	if !strings.Contains(result.stdout, "action: add") {
		t.Errorf("the preview must say what it would do:\n%s", result.stdout)
	}
	if !strings.Contains(result.stdout, "destination: "+loaded) {
		t.Errorf("the preview must name the destination:\n%s", result.stdout)
	}
	assertNoConfigWritten(t, root)
	assertAbsent(t, loaded+".bak")
}

// TestConfigAddModelApplyCreatesSecureFile is the create path: 0600 file inside a
// 0700 directory, whatever the umask said, because the entry carries a key.
func TestConfigAddModelApplyCreatesSecureFile(t *testing.T) {
	_, loaded := configSandbox(t)
	ep := modelsEndpointServing(t, "gpt-4o")
	const secret = "sk-createdsecret1"

	result := runConfigOK(t, "add-model", "--url", ep.server.URL, "--model", "gpt-4o", "--key", secret, "--apply")

	if !strings.Contains(result.stdout, "no existing file to back up") {
		t.Errorf("a destination that does not exist must say so:\n%s", result.stdout)
	}
	assertAbsent(t, loaded+".bak")
	if !strings.Contains(result.stdout, "added gpt-4o in "+loaded) {
		t.Errorf("the completion line must name the entry and the file:\n%s", result.stdout)
	}
	if strings.Contains(result.combined(), secret) {
		t.Errorf("add-model printed the key in the clear:\n%s", result.combined())
	}
	if !strings.Contains(result.stdout, "key:    sk-c…") {
		t.Errorf("the preview must show a masked key so the user can see one was used:\n%s", result.stdout)
	}
	if !strings.Contains(result.stdout, "what did NOT change:") {
		t.Errorf("the apply footer must state the untouched layer:\n%s", result.stdout)
	}

	info, err := os.Stat(loaded)
	if err != nil {
		t.Fatalf("Stat(%s): %v", loaded, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("written config mode = %o, want 600", perm)
	}
	dirInfo, err := os.Stat(filepath.Dir(loaded))
	if err != nil {
		t.Fatalf("Stat(%s): %v", filepath.Dir(loaded), err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Errorf("config directory mode = %o, want 700", perm)
	}

	cfg := writtenConfig(t, loaded)
	entry, ok := entryFor(cfg, "gpt-4o")
	if !ok {
		t.Fatalf("the entry is not in the file: %+v", cfg.Models)
	}
	if entry.Key != secret || entry.URL != ep.server.URL {
		t.Errorf("the stored entry is wrong: %+v", entry)
	}
	if entry.ID != "" {
		t.Errorf("a free name must not gain an id: %+v", entry)
	}
}

// TestConfigAddModelKeepsUnrelatedKeys is the ONE-WRITER inverse: re-marshalling
// the struct must carry everything else in the file across.
func TestConfigAddModelKeepsUnrelatedKeys(t *testing.T) {
	_, loaded := configSandbox(t)
	writeConfigFile(t, loaded, `{"theme":"gruvbox","compaction-mode":"enabled","models":[{"url":"http://other.test/v1","key":"k","model":"old-model"}]}`)
	ep := modelsEndpointServing(t, "new-model")

	runConfigOK(t, "add-model", "--url", ep.server.URL, "--model", "new-model", "--apply")

	cfg := writtenConfig(t, loaded)
	if cfg.Theme != "gruvbox" || cfg.CompactionMode != "enabled" {
		t.Errorf("unrelated keys did not survive: %+v", cfg)
	}
	if len(cfg.Models) != 2 {
		t.Fatalf("both entries must be present: %+v", cfg.Models)
	}
	if _, ok := entryFor(cfg, "old-model"); !ok {
		t.Errorf("the pre-existing entry was dropped: %+v", cfg.Models)
	}
}

// TestConfigAddModelIsIdempotent says the quiet part out loud: a second identical
// run writes nothing AND takes no backup, because a .bak of identical bytes
// would overwrite the copy that made the re-run safe.
func TestConfigAddModelIsIdempotent(t *testing.T) {
	_, loaded := configSandbox(t)
	const secret = "sk-idempotentsecret"
	ep := modelsEndpointServing(t, "gpt-4o")
	args := []string{"add-model", "--url", ep.server.URL, "--model", "gpt-4o", "--key", secret, "--apply"}

	first := runConfigOK(t, args...)
	if !strings.Contains(first.stdout, "added gpt-4o in "+loaded) {
		t.Fatalf("the first run should add:\n%s", first.stdout)
	}
	assertAbsent(t, loaded+".bak")

	second := runConfigOK(t, args...)
	if !strings.Contains(second.stdout, "no change") {
		t.Errorf("an identical re-run must say nothing changed:\n%s", second.stdout)
	}
	assertAbsent(t, loaded+".bak")

	payload := decodeAddModelJSON(t, runConfigOK(t, append(append([]string{}, args...), "--json")...).stdout)
	if payload.Action != "no change" || payload.Applied {
		t.Errorf("--json on an idempotent run = %+v, want action \"no change\" applied=false", payload)
	}

	cfg := writtenConfig(t, loaded)
	if len(cfg.Models) != 1 {
		t.Errorf("the entry must not be duplicated: %+v", cfg.Models)
	}
	if cfg.Models[0].Key != secret {
		t.Errorf("the stored key must survive: %+v", cfg.Models[0])
	}
}

// TestConfigAddModelRefusesDuplicateReference is the ambiguous-reference refusal
// and the one flag that accepts it.
func TestConfigAddModelRefusesDuplicateReference(t *testing.T) {
	_, loaded := configSandbox(t)
	writeConfigFile(t, loaded, `{"models":[{"url":"https://provider-a.test/v1","key":"ka","model":"qwen3"}]}`)
	ep := modelsEndpointServing(t, "qwen3")

	refused := runConfigCommand(t, "add-model", "--url", ep.server.URL, "--model", "qwen3")
	if refused.code != 1 {
		t.Fatalf("a different endpoint answering the same reference must be refused, exit code = %d\n%s", refused.code, refused.combined())
	}
	if !strings.Contains(refused.stderr, "--replace") {
		t.Errorf("the refusal must name the flag that accepts it:\n%s", refused.stderr)
	}
	if !strings.Contains(refused.stderr, "https://provider-a.test/v1") {
		t.Errorf("the refusal must name the entry already holding the reference:\n%s", refused.stderr)
	}
	cfg := writtenConfig(t, loaded)
	if len(cfg.Models) != 1 {
		t.Fatalf("a refused add must not touch the entries: %+v", cfg.Models)
	}

	applied := runConfigOK(t, "add-model", "--url", ep.server.URL, "--model", "qwen3", "--replace", "--apply")
	if !strings.Contains(applied.stdout, "qwen3-2") {
		t.Errorf("--replace must report the distinct id that was allocated:\n%s", applied.stdout)
	}
	cfg = writtenConfig(t, loaded)
	if len(cfg.Models) != 2 {
		t.Fatalf("both endpoints should be recorded: %+v", cfg.Models)
	}
	var added appconfig.ModelSetting
	for _, m := range cfg.Models {
		if m.URL == ep.server.URL {
			added = m
		}
	}
	if added.ID != "qwen3-2" {
		t.Errorf("the new entry should carry the suffixed id, got %+v", added)
	}
}

// TestConfigAddModelDiscoverPick takes the SECOND advertised id, which is the
// only assertion that distinguishes --pick from "took the first one".
func TestConfigAddModelDiscoverPick(t *testing.T) {
	_, loaded := configSandbox(t)
	ep := modelsEndpointServing(t, "first-model", "second-model", "third-model")

	runConfigOK(t, "add-model", "--url", ep.server.URL, "--discover", "--pick", "2", "--apply")

	cfg := writtenConfig(t, loaded)
	if len(cfg.Models) != 1 || cfg.Models[0].Model != "second-model" {
		t.Fatalf("--pick 2 must add the 2nd advertised id: %+v", cfg.Models)
	}

	outOfRange := runConfigCommand(t, "add-model", "--url", ep.server.URL, "--discover", "--pick", "9")
	if outOfRange.code != 1 || !strings.Contains(outOfRange.stderr, "--pick") {
		t.Errorf("an out-of-range --pick must be refused by name, code %d:\n%s", outOfRange.code, outOfRange.combined())
	}
}

// TestConfigAddModelUnreachableEndpointWarnsAndContinues is the best-effort rule:
// the network is not allowed to veto a statement about config.json.
func TestConfigAddModelUnreachableEndpointWarnsAndContinues(t *testing.T) {
	_, loaded := configSandbox(t)
	// Port 1 on loopback: nothing listens, so the dial fails immediately and the
	// test does not depend on --timeout to finish.
	unreachable := "http://127.0.0.1:1"

	result := runConfigOK(t, "add-model", "--url", unreachable, "--model", "mine", "--timeout", "2s", "--apply")

	if !strings.Contains(result.stdout, "could not be checked") {
		t.Errorf("an unreachable endpoint must be reported as unchecked:\n%s", result.stdout)
	}
	if !strings.Contains(result.stdout, "added mine in "+loaded) {
		t.Errorf("the explicit --model must still be written:\n%s", result.stdout)
	}
	cfg := writtenConfig(t, loaded)
	if _, ok := entryFor(cfg, "mine"); !ok {
		t.Fatalf("the entry is missing: %+v", cfg.Models)
	}
}

// TestConfigAddModelUnknownNameStillWarns checks the mirror case: a SUCCESSFUL
// list that does not contain the name warns by name and writes anyway.
func TestConfigAddModelUnknownNameStillWarns(t *testing.T) {
	_, loaded := configSandbox(t)
	ep := modelsEndpointServing(t, "alpha", "beta")

	result := runConfigOK(t, "add-model", "--url", ep.server.URL, "--model", "gamma", "--apply")
	if !strings.Contains(result.stdout, `"gamma" was not in the 2 model(s)`) {
		t.Errorf("a name the endpoint does not advertise must be named in a warning:\n%s", result.stdout)
	}
	if _, ok := entryFor(writtenConfig(t, loaded), "gamma"); !ok {
		t.Errorf("the warning must not block the write")
	}
}

// TestConfigAddModelRefusesTypoInNestedKey is the strict-loader guard: the file
// this verb is about to rewrite through the Config struct is one the program
// itself refuses to load, so the verb refuses first — with the loader's located
// message, unchanged, and without spending a request on the endpoint.
func TestConfigAddModelRefusesTypoInNestedKey(t *testing.T) {
	_, loaded := configSandbox(t)
	const before = `{"models":[{"url":"http://x.test/v1","model":"m","contxt-size-tokens":128}]}`
	writeConfigFile(t, loaded, before)
	ep := modelsEndpointServing(t, "m")

	result := runConfigCommand(t, "add-model", "--url", ep.server.URL, "--model", "m", "--apply")
	if result.code != 1 {
		t.Fatalf("a typo'd nested key must refuse the write, exit code = %d\n%s", result.code, result.combined())
	}
	if !strings.Contains(result.stderr, "is not a valid entry key") {
		t.Errorf("the located entry-key message must be printed:\n%s", result.stderr)
	}
	if !strings.Contains(result.stderr, "context-size-tokens") {
		t.Errorf("the did-you-mean must name the real key:\n%s", result.stderr)
	}
	if got := readFileForTest(t, loaded); got != before {
		t.Errorf("the refused write changed the file:\n got: %s\nwant: %s", got, before)
	}
	assertAbsent(t, loaded+".bak")
	if ep.requests != 0 {
		t.Errorf("the refusal must happen before the endpoint is consulted (%d requests)", ep.requests)
	}
}

// TestConfigAddModelWarnsAboutDroppedUnknownKeys is the ONE-WRITER consequence,
// stated in both output modes with the same list.
func TestConfigAddModelWarnsAboutDroppedUnknownKeys(t *testing.T) {
	_, loaded := configSandbox(t)
	writeConfigFile(t, loaded, `{"theme":"gruvbox","hand_edited_block":{"keep":true}}`)
	ep := modelsEndpointServing(t, "m")

	human := runConfigOK(t, "add-model", "--url", ep.server.URL, "--model", "m")
	if !strings.Contains(human.stdout, "saving drops keys late does not know: hand_edited_block") {
		t.Errorf("the preview must warn before the write:\n%s", human.stdout)
	}

	payload := decodeAddModelJSON(t, runConfigOK(t, "add-model", "--url", ep.server.URL, "--model", "m", "--json").stdout)
	if len(payload.DroppedUnknownKeys) != 1 || payload.DroppedUnknownKeys[0] != "hand_edited_block" {
		t.Errorf("dropped_unknown_keys = %v, want [hand_edited_block]", payload.DroppedUnknownKeys)
	}
	if payload.Warnings == nil {
		t.Errorf("warnings must be [] and never null")
	}

	after := runConfigOK(t, "add-model", "--url", ep.server.URL, "--model", "m", "--apply")
	if !strings.Contains(after.stdout, "hand_edited_block") {
		t.Errorf("--apply must warn too, the warning is not a dry-run extra:\n%s", after.stdout)
	}
	if strings.Contains(readFileForTest(t, loaded), "hand_edited_block") {
		t.Errorf("the warning promised the key would go; the file still has it")
	}
}

// TestConfigAddModelEmptyJSONListsAreArrays keeps the --json contract that
// distinguishes "nothing to report" from "no report was made": [] never null.
func TestConfigAddModelEmptyJSONListsAreArrays(t *testing.T) {
	_, loaded := configSandbox(t)
	ep := modelsEndpointServing(t, "m")

	out := runConfigOK(t, "add-model", "--url", ep.server.URL, "--model", "m", "--json").stdout
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		t.Fatalf("add-model --json is not valid JSON (%v):\n%s", err, out)
	}
	// Warnings is non-empty here (a keyless entry warns), so the assertion is on
	// the TYPE: an array either way, and `null` is not one.
	for _, field := range []string{"warnings", "dropped_unknown_keys", "roles"} {
		value, ok := raw[field]
		if !ok {
			t.Errorf("%s is missing from the payload:\n%s", field, out)
			continue
		}
		if string(value) == "null" {
			t.Errorf("%s must marshal as [] rather than null:\n%s", field, out)
		}
	}
	if string(raw["dropped_unknown_keys"]) != "[]" {
		t.Errorf("an unmodified destination should drop nothing, got %s", raw["dropped_unknown_keys"])
	}
	if string(raw["backup"]) != "null" {
		t.Errorf("backup must be null until a write happens, got %s", raw["backup"])
	}

	// A write to a fresh file reports the backup it took and keeps the empty
	// lists empty-but-present.
	writeConfigFile(t, loaded, `{"theme":"gruvbox"}`)
	applied := runConfigOK(t, "add-model", "--url", ep.server.URL, "--model", "m", "--json", "--apply").stdout
	if err := json.Unmarshal([]byte(applied), &raw); err != nil {
		t.Fatalf("the applied payload is not valid JSON (%v):\n%s", err, applied)
	}
	if string(raw["dropped_unknown_keys"]) != "[]" || string(raw["roles"]) != "[]" {
		t.Errorf("an applied payload must still spell its empty lists as []: %s", applied)
	}
	if string(raw["backup"]) == "null" {
		t.Errorf("a write over an existing file must report its backup:\n%s", applied)
	}
}

// TestConfigAddModelProjectLayerGuards runs the verb against the file that lives
// in a working tree: credential count and git verdict, and neither the key nor a
// surprise write anywhere else.
func TestConfigAddModelProjectLayerGuards(t *testing.T) {
	_, loaded := configSandbox(t)
	workspace := t.TempDir()
	configSandboxWorkspace(t, workspace)
	projectPath := filepath.Join(workspace, ".late", "podman-config.json")
	const secret = "sk-projectlayersecret"
	ep := modelsEndpointServing(t, "gpt-4o")

	result := runConfigOK(t, "add-model", "--url", ep.server.URL, "--model", "gpt-4o", "--key", secret, "--layer", "project", "--apply")

	if !strings.Contains(result.stdout, "this file will contain 1 model key(s)") {
		t.Errorf("the credential count must be reported for the project layer:\n%s", result.stdout)
	}
	if !strings.Contains(result.stdout, "git: NOT ignored") {
		t.Errorf("the git verdict must be reported:\n%s", result.stdout)
	}
	if !strings.Contains(result.stdout, "echo '.late/podman-config.json' >> .git/info/exclude") {
		t.Errorf("the guard must print the fix it will NOT run:\n%s", result.stdout)
	}
	if strings.Contains(result.combined(), secret) {
		t.Errorf("the project-layer key must never be printed:\n%s", result.combined())
	}
	assertAbsent(t, loaded)
	cfg := writtenConfig(t, projectPath)
	if _, ok := entryFor(cfg, "gpt-4o"); !ok {
		t.Fatalf("the project file should carry the entry: %+v", cfg.Models)
	}
	info, err := os.Stat(projectPath)
	if err != nil {
		t.Fatalf("Stat(%s): %v", projectPath, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("project config mode = %o, want 600", perm)
	}
}

// TestConfigAddModelRouting checks --default and --for, including the warning for
// a role late does not ship (warned, not refused: agent_models is an open map).
func TestConfigAddModelRouting(t *testing.T) {
	_, loaded := configSandbox(t)
	ep := modelsEndpointServing(t, "gpt-4o")

	result := runConfigOK(t, "add-model", "--url", ep.server.URL, "--model", "gpt-4o",
		"--default", "--for", "coder,ghost", "--apply")

	cfg := writtenConfig(t, loaded)
	if cfg.AgentModels["orchestrator"] != "gpt-4o" {
		t.Errorf("--default must route the orchestrator: %+v", cfg.AgentModels)
	}
	if cfg.AgentModels["coder"] != "gpt-4o" {
		t.Errorf("--for coder must route it: %+v", cfg.AgentModels)
	}
	if cfg.AgentModels["ghost"] != "gpt-4o" {
		t.Errorf("an unknown role is warned about, not dropped: %+v", cfg.AgentModels)
	}
	if !strings.Contains(result.stdout, `"ghost" is not a role late ships`) {
		t.Errorf("an unknown role must warn:\n%s", result.stdout)
	}
	if strings.Contains(result.stdout, "orchestrator") && !strings.Contains(result.stdout, "route:  orchestrator -> gpt-4o") {
		t.Errorf("the preview should show the route it wrote:\n%s", result.stdout)
	}
}

// TestConfigAddModelKeySources covers the three credential flags: a conflict is
// refused, an empty --key-stdin is refused rather than stored as "", and a piped
// key lands in the file without ever being printed.
func TestConfigAddModelKeySources(t *testing.T) {
	t.Run("two sources are refused", func(t *testing.T) {
		root, _ := configSandbox(t)
		ep := modelsEndpointServing(t, "m")
		setModelStdin(t, "sk-piped\n")

		result := runConfigCommand(t, "add-model", "--url", ep.server.URL, "--model", "m", "--key", "sk-explicit", "--key-stdin")
		if result.code != 1 {
			t.Fatalf("two credential sources must be refused, exit code = %d", result.code)
		}
		for _, flag := range []string{"--key", "--key-stdin"} {
			if !strings.Contains(result.stderr, flag) {
				t.Errorf("the conflict must name %s:\n%s", flag, result.stderr)
			}
		}
		assertNoConfigWritten(t, root)
	})

	t.Run("empty stdin is refused, not stored", func(t *testing.T) {
		root, _ := configSandbox(t)
		ep := modelsEndpointServing(t, "m")
		setModelStdin(t, "")

		result := runConfigCommand(t, "add-model", "--url", ep.server.URL, "--model", "m", "--key-stdin", "--apply")
		if result.code != 1 {
			t.Fatalf("an empty --key-stdin must be a refusal, exit code = %d\n%s", result.code, result.combined())
		}
		if !strings.Contains(result.stderr, "--key-stdin") {
			t.Errorf("the refusal must name --key-stdin:\n%s", result.stderr)
		}
		assertNoConfigWritten(t, root)
	})

	t.Run("a piped key is stored and never printed", func(t *testing.T) {
		_, loaded := configSandbox(t)
		ep := modelsEndpointServing(t, "m")
		const secret = "sk-pipedsecretvalue"
		setModelStdin(t, secret+"\n")

		result := runConfigOK(t, "add-model", "--url", ep.server.URL, "--model", "m", "--key-stdin", "--apply")
		if strings.Contains(result.combined(), secret) {
			t.Errorf("the piped key reached the output:\n%s", result.combined())
		}
		if !strings.Contains(result.stdout, "key-stdin") {
			t.Errorf("the report must say where the key came from:\n%s", result.stdout)
		}
		cfg := writtenConfig(t, loaded)
		if len(cfg.Models) != 1 || cfg.Models[0].Key != secret {
			t.Errorf("the piped key should be stored verbatim: %+v", cfg.Models)
		}
		if ep.authSeen[0] != "Bearer "+secret {
			t.Errorf("the trailing newline must be trimmed before use: %q", ep.authSeen[0])
		}
	})

	t.Run("--key-env names the variable it could not read", func(t *testing.T) {
		configSandbox(t)
		ep := modelsEndpointServing(t, "m")
		t.Setenv("LATE_TEST_ABSENT_KEY", "")

		result := runConfigCommand(t, "add-model", "--url", ep.server.URL, "--model", "m", "--key-env", "LATE_TEST_ABSENT_KEY")
		if result.code != 1 {
			t.Fatalf("a missing --key-env variable must refuse, exit code = %d", result.code)
		}
		if !strings.Contains(result.stderr, "LATE_TEST_ABSENT_KEY") {
			t.Errorf("the message must name the variable:\n%s", result.stderr)
		}
	})
}

// TestConfigAddModelWarnsAboutVisibleKey is the one warning --key always owes:
// it is the credential source that leaks through ps and shell history.
func TestConfigAddModelWarnsAboutVisibleKey(t *testing.T) {
	configSandbox(t)
	ep := modelsEndpointServing(t, "m")

	result := runConfigOK(t, "add-model", "--url", ep.server.URL, "--model", "m", "--key", "sk-visiblekey1")
	if !strings.Contains(result.stdout, "--key is visible in `ps`") {
		t.Errorf("--key must warn about ps/history:\n%s", result.stdout)
	}
}

// TestConfigAddModelModelIDDraftsTheEntry uses an existing entry's URL and key so
// `add-model --model-id` can add a sibling model on the same endpoint.
func TestConfigAddModelModelIDDraftsTheEntry(t *testing.T) {
	_, loaded := configSandbox(t)
	const secret = "sk-existingendpointkey"
	// The entry's URL has to be an endpoint that answers, because borrowing an
	// entry means borrowing its URL too — so the fixture is built around the
	// httptest server rather than around a hostname nothing serves.
	ep := modelsEndpointServing(t, "new")
	writeConfigFile(t, loaded, `{"models":[{"id":"primary","url":"`+ep.server.URL+`","key":"`+secret+`","model":"old"}]}`)

	result := runConfigOK(t, "add-model", "--model-id", "primary", "--model", "new", "--apply")
	if !strings.Contains(result.stdout, "the models[] entry \"primary\"") {
		t.Errorf("the report must say the endpoint was borrowed from an entry:\n%s", result.stdout)
	}
	stored := writtenConfig(t, loaded)
	if len(stored.Models) != 2 {
		t.Fatalf("both entries should exist: %+v", stored.Models)
	}
	added, ok := entryFor(stored, "new")
	if !ok {
		t.Fatalf("the new entry is missing: %+v", stored.Models)
	}
	if added.Key != secret || added.URL != ep.server.URL {
		t.Errorf("the borrowed endpoint should be reused verbatim: %+v", added)
	}
	if strings.Contains(result.combined(), secret) {
		t.Errorf("a borrowed key must not be printed:\n%s", result.combined())
	}
}

// removeModelJSON mirrors `remove-model --json`.
type removeModelJSON struct {
	SchemaVersion int      `json:"schema_version"`
	Layer         string   `json:"layer"`
	Path          string   `json:"path"`
	Applied       bool     `json:"applied"`
	Reference     string   `json:"reference"`
	Cascade       bool     `json:"cascade"`
	Roles         []string `json:"roles"`
	Backup        *string  `json:"backup"`
	Warnings      []string `json:"warnings"`
}

// TestConfigRemoveModelRefusesReferencingRoles is the dangling-route guard, and
// --cascade is the consent that removes the routes with the entry.
func TestConfigRemoveModelRefusesReferencingRoles(t *testing.T) {
	_, loaded := configSandbox(t)
	writeConfigFile(t, loaded, `{"models":[{"id":"m1","url":"http://x.test/v1","key":"k","model":"gpt-4o"}],"agent_models":{"orchestrator":"m1","coder":"other"}}`)

	refused := runConfigCommand(t, "remove-model", "m1")
	if refused.code != 1 {
		t.Fatalf("removing a routed entry must be refused, exit code = %d\n%s", refused.code, refused.combined())
	}
	if !strings.Contains(refused.stderr, "orchestrator") {
		t.Errorf("the refusal must name the referencing role:\n%s", refused.stderr)
	}
	if !strings.Contains(refused.stderr, "--cascade") {
		t.Errorf("the refusal must name the flag that resolves it:\n%s", refused.stderr)
	}
	assertAbsent(t, loaded+".bak")
	if strings.Contains(refused.combined(), `"k"`) {
		t.Errorf("the refusal must not print the entry's key:\n%s", refused.combined())
	}

	dryRun := runConfigOK(t, "remove-model", "m1", "--cascade")
	if !strings.Contains(dryRun.stdout, "re-run with --apply to write") {
		t.Errorf("the cascade dry run is still a dry run:\n%s", dryRun.stdout)
	}
	cfg := writtenConfig(t, loaded)
	if _, ok := entryFor(cfg, "gpt-4o"); !ok {
		t.Fatalf("a dry run removed the entry: %+v", cfg.Models)
	}

	// The machine form of the same dry run: the routes it names are the routes
	// the human refusal named, and `applied` is still false.
	var removed removeModelJSON
	if err := json.Unmarshal([]byte(runConfigOK(t, "remove-model", "m1", "--cascade", "--json").stdout), &removed); err != nil {
		t.Fatalf("remove-model --json is not valid JSON (%v):\n%s", err, runConfigOK(t, "remove-model", "m1", "--cascade", "--json").stdout)
	}
	if removed.Applied || removed.Reference != "m1" || !removed.Cascade {
		t.Errorf("unexpected dry-run payload: %+v", removed)
	}
	if len(removed.Roles) != 1 || removed.Roles[0] != "orchestrator" {
		t.Errorf("roles = %v, want the one referencing role", removed.Roles)
	}
	if removed.Backup != nil {
		t.Errorf("a dry run reports no backup: %+v", removed)
	}

	applied := runConfigOK(t, "remove-model", "m1", "--cascade", "--apply")
	if !strings.Contains(applied.stdout, "removed m1 from "+loaded) {
		t.Errorf("the completion line must name the entry:\n%s", applied.stdout)
	}
	cfg = writtenConfig(t, loaded)
	if _, ok := entryFor(cfg, "gpt-4o"); ok {
		t.Errorf("the entry should be gone: %+v", cfg.Models)
	}
	if _, stillRouted := cfg.AgentModels["orchestrator"]; stillRouted {
		t.Errorf("--cascade must drop the route with the entry: %+v", cfg.AgentModels)
	}
	if _, kept := cfg.AgentModels["coder"]; !kept {
		t.Errorf("an unrelated route must survive: %+v", cfg.AgentModels)
	}
}

// TestConfigRemoveModelRefusalAgreesWithItsRoleCount pins the GRAMMAR of the
// refusal sentence, which is a separate property from naming the roles: the verb
// comes from pluralRoutes alone, so one referencing role reads "the role still
// routes to it" and several read "the roles still route to it". A verb hardcoded
// next to the substitution used to render "the role still route routes to it" —
// a sentence no one would write, emitted on the path where the user is about to
// be told what to do.
func TestConfigRemoveModelRefusalAgreesWithItsRoleCount(t *testing.T) {
	cases := []struct {
		name        string
		agentModels string
		want        string
	}{
		{"one role", `{"orchestrator":"m1"}`, "the role still routes to it"},
		{"two roles", `{"orchestrator":"m1","coder":"m1"}`, "the roles still route to it"},
		{"three roles", `{"orchestrator":"m1","coder":"m1","reviewer":"m1"}`, "the roles still route to it"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, loaded := configSandbox(t)
			writeConfigFile(t, loaded, `{"models":[{"id":"m1","url":"http://x.test/v1","key":"k","model":"gpt-4o"}],"agent_models":`+tc.agentModels+`}`)

			refused := runConfigCommand(t, "remove-model", "m1")
			if refused.code != 1 {
				t.Fatalf("removing a routed entry must be refused, exit code = %d\n%s", refused.code, refused.combined())
			}
			if !strings.Contains(refused.stderr, tc.want) {
				t.Errorf("the refusal must read %q:\n%s", tc.want, refused.stderr)
			}
			// The doubled verb is the bug itself, in either direction: a hardcoded
			// "route" next to pluralRoutes' verb, or a hardcoded "routes" next to a
			// plural one.
			for _, garbled := range []string{"route routes", "routes route", "route route"} {
				if strings.Contains(refused.combined(), garbled) {
					t.Errorf("the refusal must not double the verb (%q):\n%s", garbled, refused.combined())
				}
			}
		})
	}

	// One role gets the whole sentence pinned, because the singular is the case
	// that broke and a substring check on "the role" alone would pass on
	// "the role still route routes to it".
	_, loaded := configSandbox(t)
	writeConfigFile(t, loaded, `{"models":[{"id":"m1","url":"http://x.test/v1","key":"k","model":"gpt-4o"}],"agent_models":{"orchestrator":"m1"}}`)
	if got := runConfigCommand(t, "remove-model", "m1").stderr; !strings.Contains(got, `refusing to remove "m1": the role still routes to it (orchestrator -> m1).`) {
		t.Errorf("the singular refusal is not the sentence:\n%s", got)
	}
}

// TestPluralRoleWordingCarriesTheVerb is the same contract at its source: the
// helpers own the verb and its leading space, so the format string that calls
// them must not supply either.
func TestPluralRoleWordingCarriesTheVerb(t *testing.T) {
	if got, want := pluralRoles(1)+pluralRoutes(1), "the role routes"; got != want {
		t.Errorf("singular = %q, want %q", got, want)
	}
	if got, want := pluralRoles(2)+pluralRoutes(2), "the roles route"; got != want {
		t.Errorf("plural = %q, want %q", got, want)
	}
}

// TestConfigRemoveModelUnknownReference says what exists instead of nothing.
func TestConfigRemoveModelUnknownReference(t *testing.T) {
	_, loaded := configSandbox(t)
	writeConfigFile(t, loaded, `{"models":[{"url":"http://x.test/v1","model":"here"}]}`)

	result := runConfigCommand(t, "remove-model", "not-here")
	if result.code != 1 {
		t.Fatalf("exit code = %d, want 1", result.code)
	}
	if !strings.Contains(result.stderr, "not-here") || !strings.Contains(result.stderr, "here") {
		t.Errorf("the refusal must name both the wanted and the configured references:\n%s", result.stderr)
	}
}

// TestConfigModelValidationNamesItsFlag is the rule the plan states for every
// refusal: the message names the flag that caused it.
func TestConfigModelValidationNamesItsFlag(t *testing.T) {
	configSandbox(t)
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"bad sort", []string{"list-models", "--url", "http://x.test", "--sort", "size"}, "--sort"},
		{"empty url", []string{"add-model", "--url", ""}, "--url"},
		{"empty layer", []string{"add-model", "--url", "http://x.test", "--layer", ""}, "--layer"},
		{"negative context", []string{"add-model", "--url", "http://x.test", "--model", "m", "--context-size-tokens", "-1"}, "--context-size-tokens"},
		{"bad percent", []string{"add-model", "--url", "http://x.test", "--model", "m", "--jev-autocompact-percent", "400"}, "--jev-autocompact-percent"},
		{"zero timeout", []string{"list-models", "--url", "http://x.test", "--timeout", "0s"}, "--timeout"},
		{"pick without discover", []string{"add-model", "--url", "http://x.test", "--pick", "2"}, "--pick"},
		{"no model named", []string{"add-model", "--url", "http://x.test"}, "--model"},
		{"leftover argument", []string{"list-models", "--url", "http://x.test", "extra"}, "unexpected argument"},
		{"effective layer", []string{"add-model", "--url", "http://x.test", "--layer", "effective"}, "effective"},
		{"unknown layer", []string{"add-model", "--url", "http://x.test", "--layer", "container"}, "container"},
		{"remove without a reference", []string{"remove-model"}, "reference is required"},
		{"remove with two", []string{"remove-model", "a", "b"}, "one reference"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result := runConfigCommand(t, tc.args...)
			if result.code != 1 {
				t.Fatalf("exit code = %d, want 1\n%s", result.code, result.combined())
			}
			if !strings.Contains(result.combined(), tc.want) {
				t.Errorf("the refusal must name %q:\n%s", tc.want, result.combined())
			}
		})
	}
}

// TestConfigVerbListAdvertisesTheModelVerbs keeps the three new verbs reachable
// from the unknown-verb help, which is where a user who guessed wrong looks.
func TestConfigVerbListAdvertisesTheModelVerbs(t *testing.T) {
	configSandbox(t)
	result := runConfigCommand(t, "add-module")
	for _, want := range []string{"config list-models", "config add-model", "config remove-model"} {
		if !strings.Contains(result.stderr, want) {
			t.Errorf("the unknown-verb list must advertise %q:\n%s", want, result.stderr)
		}
	}
}

// TestConfigListModelsPrintsSpacedIDVerbatim pins the CLI half of the sanitizer
// fix: ids from /v1/models used to have ALL whitespace deleted, so
// "Qwen3.8 Flash Next" reached the terminal as "Qwen3.8FlashNext". The spaced
// name must be printed exactly as advertised, and it must not be conflated with
// the hyphenated sibling that differs from it only in separators.
func TestConfigListModelsPrintsSpacedIDVerbatim(t *testing.T) {
	root, _ := configSandbox(t)
	const spaced = "Qwen3.8 Flash Next"
	const hyphenated = "qwen3-8-flash-next"
	ep := modelsEndpointServing(t, spaced, hyphenated)

	all := runConfigOK(t, "list-models", "--url", ep.server.URL)
	// The row prefix is asserted the way TestConfigListModelsHumanRowsAndFilter
	// asserts its rows: the number column is one rune wide plus tabwriter's
	// padding of two, which is independent of the id column's width — so "1  " is
	// the one spacing this test states without guessing at alignment. Everything
	// to the right of the id is left to the substring and one-id-per-line checks.
	for _, want := range []string{"1  " + spaced, "2  " + hyphenated} {
		if !strings.Contains(all.stdout, want) {
			t.Errorf("the numbered rows must carry the ids verbatim, missing %q:\n%s", want, all.stdout)
		}
	}
	if strings.Contains(all.stdout, "Qwen3.8FlashNext") {
		t.Errorf("the whitespace-stripped spelling is back:\n%s", all.stdout)
	}
	// Two ids, two lines. If they were ever folded into one row, or one leaked
	// into the other's line, the endpoint's two models would read as one — and
	// `--pick 1` would name the wrong model.
	var spacedRows, hyphenatedRows int
	for _, line := range strings.Split(all.stdout, "\n") {
		if strings.Contains(line, spaced) {
			spacedRows++
			if strings.Contains(line, hyphenated) {
				t.Errorf("the two ids share a line, so they are not two rows:\n%s", all.stdout)
			}
		}
		if strings.Contains(line, hyphenated) {
			hyphenatedRows++
		}
	}
	if spacedRows != 1 || hyphenatedRows != 1 {
		t.Errorf("the spaced and hyphenated ids must occupy exactly one row each, got %d/%d:\n%s", spacedRows, hyphenatedRows, all.stdout)
	}
	if !strings.Contains(all.stdout, "models: 2 of 2 shown") {
		t.Errorf("both models must be counted:\n%s", all.stdout)
	}

	payload := decodeListModelsJSON(t, runConfigOK(t, "list-models", "--url", ep.server.URL, "--json").stdout)
	models := listModelsArray(t, payload)
	if len(models) != 2 {
		t.Fatalf("--json must carry both ids: %#v", models)
	}
	if models[0]["id"] != spaced {
		t.Errorf("models[0].id = %v, want %q exactly, spaces included", models[0]["id"], spaced)
	}
	if models[1]["id"] != hyphenated {
		t.Errorf("models[1].id = %v, want %q", models[1]["id"], hyphenated)
	}
	assertNoConfigWritten(t, root)
}

// TestConfigAddModelSpacedNameIsNotWarnedAsUnknown is the false-unknown case: a
// name the endpoint DOES advertise used to be reported as absent, because the
// comparison ran on whitespace-stripped ids. The two halves below are one rule
// stated twice — the advertised spaced name is accepted, and a name that really
// is not advertised still warns — so nobody "fixes" the first half by folding
// spaces or case inside containsModelID.
func TestConfigAddModelSpacedNameIsNotWarnedAsUnknown(t *testing.T) {
	const spaced = "Qwen3.8 Flash Next"

	t.Run("the advertised spaced name is accepted", func(t *testing.T) {
		_, loaded := configSandbox(t)
		ep := modelsEndpointServing(t, spaced)

		result := runConfigOK(t, "add-model", "--url", ep.server.URL, "--model", spaced, "--apply")
		if strings.Contains(result.combined(), "was not in") {
			t.Errorf("a name the endpoint advertises must not be reported as unknown:\n%s", result.combined())
		}
		cfg := writtenConfig(t, loaded)
		if _, ok := entryFor(cfg, spaced); !ok {
			t.Fatalf("the spaced name must be stored verbatim: %+v", cfg.Models)
		}
	})

	// The negative control. "Qwen3.9 Flash Next" differs from the advertised id
	// by ONE character and shares its space, so an implementation that ignored
	// whitespace (or case) would call it known and print nothing. It must warn by
	// name, and still write — which is also what
	// TestConfigAddModelUnknownNameStillWarns pins for a separator-free name; that
	// test is the same rule, unchanged.
	t.Run("a name one character off still warns", func(t *testing.T) {
		_, loaded := configSandbox(t)
		ep := modelsEndpointServing(t, spaced)

		result := runConfigOK(t, "add-model", "--url", ep.server.URL, "--model", "Qwen3.9 Flash Next", "--apply")
		if !strings.Contains(result.combined(), `"Qwen3.9 Flash Next" was not in the 1 model(s)`) {
			t.Errorf("the near-miss must be named in a warning — folding spaces or case would silence it:\n%s", result.combined())
		}
		if _, ok := entryFor(writtenConfig(t, loaded), "Qwen3.9 Flash Next"); !ok {
			t.Errorf("the warning must not block the write")
		}
	})
}

// TestFilterModelCardsMatchesSpacedNeedle is the --filter half: the needle is a
// lowercased substring of the ID, so now that spaced ids survive the sanitizer a
// user typing the spaced phrase has to get the spaced card. Case-folding stays,
// separator-folding must not: "flash next" is not "flash-next".
func TestFilterModelCardsMatchesSpacedNeedle(t *testing.T) {
	cards := []client.ModelCard{
		{ID: "qwen3-8-flash-next", OwnedBy: "gufo"},
		{ID: "Qwen3.8 Flash Next", OwnedBy: "gufo"},
	}

	for _, tc := range []struct {
		needle string
		want   string
	}{
		{"flash next", "Qwen3.8 Flash Next"}, // the spaced phrase finds the spaced id
		{"FLASH NEXT", "Qwen3.8 Flash Next"}, // still case-insensitive on the id
		{"flash-next", "qwen3-8-flash-next"}, // and still exact about the separators
		{"QWEN3-8-FLASH-NEXT", "qwen3-8-flash-next"},
	} {
		kept := filterModelCards(cards, tc.needle)
		if len(kept) != 1 || kept[0].ID != tc.want {
			t.Errorf("filterModelCards(%q) = %+v, want exactly the one card %q", tc.needle, kept, tc.want)
		}
	}

	// A needle both ids share keeps BOTH: --filter is a substring match, and
	// nothing here may have become an exact-or-normalized comparison.
	if kept := filterModelCards(cards, "qwen3"); len(kept) != 2 {
		t.Errorf("a shared substring must keep both cards, got %+v", kept)
	}
	// owned_by is not searched, so a match cannot arrive from the publisher.
	if kept := filterModelCards(cards, "gufo"); len(kept) != 0 {
		t.Errorf("--filter must match the id only, got %+v", kept)
	}
}

// TestConfigAddModelInteractivePickKeepsSpacedID is the picker's half of the fix:
// promptForModel hands back cards[N-1].ID verbatim, and the entry must store the
// spaced name it showed — not a stripped variant, and not the hyphenated sibling
// that shares its letters. The run stays in the user layer and passes no --key,
// so confirmProjectSecret never competes with the pick for the one stdin read.
func TestConfigAddModelInteractivePickKeepsSpacedID(t *testing.T) {
	_, loaded := configSandbox(t)
	forceInteractiveTerminal(t, true)
	setModelStdin(t, "2\n")
	ep := modelsEndpointServing(t, "qwen3-8-flash-next", "Qwen3.8 Flash Next")

	result := runConfigOK(t, "add-model", "--url", ep.server.URL, "--discover", "--apply")

	if !strings.Contains(result.stdout, "pick a model [1-2]") {
		t.Errorf("the picker must list the endpoint's two models and ask once:\n%s", result.stdout)
	}
	if strings.Contains(result.combined(), "was not in") {
		t.Errorf("a picked id is by definition advertised; it must not warn:\n%s", result.combined())
	}
	cfg := writtenConfig(t, loaded)
	if len(cfg.Models) != 1 || cfg.Models[0].Model != "Qwen3.8 Flash Next" {
		t.Fatalf("pick 2 must store the 2nd advertised id verbatim: %+v", cfg.Models)
	}
}
