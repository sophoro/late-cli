package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"late/internal/config"
	"late/internal/configenv"
	"late/internal/pathutil"
)

// The tests here drive the /model picker's endpoint discovery with a STUBBED
// Model.ListEndpointModels: internal/tui owns no HTTP client (state.go above the
// field), so the picker's contract — what the list holds, what a selection
// survives, what lands on disk — is fully testable without a socket. Each test
// therefore asserts the three properties discovery could break: the merged list
// is deduped against what config already answers to, a selection follows its
// REFERENCE rather than its index across a list change, and nothing is written
// until Enter says so.

// isolateConfigHome plus the config DIRECTORY: a test that saves needs the same
// directory LoadConfig would have created, or the write refuses for a reason
// unrelated to what is under test.
func isolateWritableConfigHome(t *testing.T) string {
	t.Helper()
	home := isolateConfigHome(t)
	dir, err := pathutil.LateConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return home
}

// stubEndpointModels is the injected fetcher. calls is what proves the cache is
// consulted (reopen) and bypassed (an explicit refetch bumps the epoch).
type stubEndpointModels struct {
	calls int
	ids   []string
	err   error
	last  config.ModelSetting
}

func (s *stubEndpointModels) fetch(ctx context.Context, setting config.ModelSetting) ([]string, error) {
	s.calls++
	s.last = setting
	if s.err != nil {
		return nil, s.err
	}
	return append([]string(nil), s.ids...), nil
}

// openModelPicker drives the real /model dispatch and returns the picker plus
// the tea.Cmd the dispatch produced (nil when the list was served from cache).
func openModelPicker(t *testing.T, m Model) (Model, tea.Cmd) {
	t.Helper()
	m.Input.SetValue("/model")
	return m.updateChat(mockKey{code: '\r', text: "enter"})
}

// runModelListCmd runs the discovery Cmd and delivers its message through
// Update — the same two steps bubbletea performs, so the epoch carried by the
// message is the one the picker issued.
func runModelListCmd(t *testing.T, m Model, cmd tea.Cmd) Model {
	t.Helper()
	if cmd == nil {
		t.Fatal("expected a discovery command, got nil")
	}
	res, _ := m.Update(cmd())
	next, ok := res.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want Model", res)
	}
	return next
}

// deliverMsg hands the picker a message it did not ask for in this step — used
// for the stale-epoch and after-esc cases.
func deliverMsg(t *testing.T, m Model, msg tea.Msg) Model {
	t.Helper()
	res, _ := m.Update(msg)
	next, ok := res.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want Model", res)
	}
	return next
}

func deliverModelList(t *testing.T, m Model, msg modelsListMsg) Model {
	t.Helper()
	return deliverMsg(t, m, msg)
}

func TestModelPickerMergesDiscoveredModelsDedupedByRefAndModel(t *testing.T) {
	isolateConfigHome(t)
	cfg := &config.Config{
		// The orchestrator is not routed, so the endpoint is the global
		// resolution — named explicitly because a test must not depend on
		// DefaultOpenAIBaseURL.
		OpenAIBaseURL: "https://a.test/v1",
		// provider-a answers as "provider-a"; its bare model name is
		// "shared-model", and GetModelForAgent resolves an agent_models value
		// through BOTH passes, so an advertised "shared-model" is the same model
		// and must not become a second, ambiguous candidate.
		Models: []config.ModelSetting{
			{ID: "provider-a", URL: "https://a.test/v1", Model: "shared-model"},
		},
	}
	stub := &stubEndpointModels{ids: []string{"zzz-live", "shared-model", "provider-a", "Alpha-live"}}
	model := NewModel(&mockOrchestrator{}, nil, cfg)
	model.ListEndpointModels = stub.fetch

	updated, cmd := openModelPicker(t, model)
	if !updated.ModelPickerLoading {
		t.Fatal("opening the picker must mark the endpoint list as loading")
	}
	if stub.calls != 0 {
		t.Fatalf("fetch calls before the command runs = %d, want 0: the lookup must stay off the Update goroutine", stub.calls)
	}

	updated = runModelListCmd(t, updated, cmd)
	if stub.calls != 1 {
		t.Fatalf("fetch calls = %d, want 1", stub.calls)
	}
	if stub.last.URL != "https://a.test/v1" {
		t.Fatalf("asked endpoint = %q, want the orchestrator's https://a.test/v1", stub.last.URL)
	}
	if updated.ModelPickerLoading {
		t.Fatal("loading must clear when the list lands")
	}
	want := []string{"default", "provider-a", "Alpha-live", "zzz-live"}
	if strings.Join(updated.ModelPickerModels, ",") != strings.Join(want, ",") {
		t.Fatalf("merged list = %v, want %v", updated.ModelPickerModels, want)
	}
	if strings.Join(updated.ModelPickerDiscovered, ",") != "Alpha-live,zzz-live" {
		t.Fatalf("discovered = %v, want the two endpoint-only ids", updated.ModelPickerDiscovered)
	}
}

func TestModelPickerKeepsSelectionByReferenceWhenListGrows(t *testing.T) {
	isolateConfigHome(t)
	cfg := &config.Config{
		Models:      []config.ModelSetting{{URL: "https://a.test/v1", Model: "cfg-a"}},
		AgentModels: map[string]string{"orchestrator": "cfg-a"},
	}
	model := NewModel(&mockOrchestrator{}, nil, cfg)
	model.ListEndpointModels = (&stubEndpointModels{ids: []string{"aaa-live", "bbb-live"}}).fetch

	updated, cmd := openModelPicker(t, model)
	updated = runModelListCmd(t, updated, cmd)

	// Walk the orchestrator onto a DISCOVERED model, then let a second (newer)
	// list arrive that no longer contains it. Index 2 was "aaa-live" before and
	// is "bbb-live" after: carrying the index would have silently moved the
	// selection, and Enter saves whatever the index says.
	updated.ModelPickerAgentSelections["orchestrator"] = 2
	if got := updated.ModelPickerModels[2]; got != "aaa-live" {
		t.Fatalf("setup: index 2 = %q, want aaa-live", got)
	}

	updated.modelListEpoch++
	refetched := &stubEndpointModels{ids: []string{"bbb-live"}}
	updated.ListEndpointModels = refetched.fetch
	updated = deliverModelList(t, updated, modelsListMsg{
		ids:         []string{"bbb-live"},
		endpointURL: "https://a.test/v1",
		epoch:       updated.modelListEpoch,
	})

	models := updated.ModelPickerModels
	idx := updated.ModelPickerAgentSelections["orchestrator"]
	if idx < 0 || idx >= len(models) {
		t.Fatalf("selection index %d is off the new list %v", idx, models)
	}
	if models[idx] != "default" {
		t.Fatalf("selection fell to %q; a vanished reference must fall back to \"default\", got %v at %d", models[idx], models, idx)
	}
	// The configured reference keeps its own selection by reference too.
	updated.ModelPickerAgentSelections["orchestrator"] = 1
	updated.modelListEpoch++
	updated = deliverModelList(t, updated, modelsListMsg{
		ids:         []string{"bbb-live"},
		endpointURL: "https://a.test/v1",
		epoch:       updated.modelListEpoch,
	})
	if got := updated.ModelPickerModels[updated.ModelPickerAgentSelections["orchestrator"]]; got != "cfg-a" {
		t.Fatalf("configured selection = %q, want cfg-a (preserved by reference, not index)", got)
	}
}

func TestModelPickerDiscoveryFailureKeepsConfiguredList(t *testing.T) {
	isolateWritableConfigHome(t)
	cfg := &config.Config{
		OpenAIBaseURL: "https://a.test/v1",
		Models:        []config.ModelSetting{{URL: "https://a.test/v1", Model: "cfg-a"}},
		AgentModels:   map[string]string{"orchestrator": "cfg-a"},
	}
	model := NewModel(&mockOrchestrator{}, nil, cfg)
	model.ListEndpointModels = (&stubEndpointModels{err: errors.New("API error (401): bad key")}).fetch

	updated, cmd := openModelPicker(t, model)
	updated = runModelListCmd(t, updated, cmd)

	if updated.Mode != ViewModelPicker {
		t.Fatalf("mode = %v; a failed lookup must keep the picker open", updated.Mode)
	}
	want := []string{"default", "cfg-a"}
	if strings.Join(updated.ModelPickerModels, ",") != strings.Join(want, ",") {
		t.Fatalf("configured list changed on failure: %v, want %v", updated.ModelPickerModels, want)
	}
	if len(updated.ModelPickerDiscovered) != 0 {
		t.Fatalf("discovered = %v, want none", updated.ModelPickerDiscovered)
	}
	if updated.ModelPickerStatus != "endpoint model list unavailable: API error (401): bad key" {
		t.Fatalf("status = %q", updated.ModelPickerStatus)
	}
	if updated.ModelPickerLoading {
		t.Fatal("loading must clear on failure too")
	}

	// Enter still saves the configured choice: the endpoint being dark cannot
	// cost the user what config.json already declares.
	applied := false
	updated.ApplyOrchestratorModel = func(config.ModelSetting) tea.Cmd {
		applied = true
		return nil
	}
	saved, _ := updated.updateChat(mockKey{code: '\r', text: "enter"})
	if saved.Mode != ViewChat {
		t.Fatalf("mode = %v, want ViewChat", saved.Mode)
	}
	if !applied {
		t.Fatal("the configured selection was not applied after a failed lookup")
	}
}

func TestModelPickerReopenUsesCacheAndEpochBumpRefetches(t *testing.T) {
	isolateConfigHome(t)
	cfg := &config.Config{
		Models: []config.ModelSetting{{URL: "https://a.test/v1", Model: "cfg-a"}},
	}
	stub := &stubEndpointModels{ids: []string{"live-one"}}
	model := NewModel(&mockOrchestrator{}, nil, cfg)
	model.ListEndpointModels = stub.fetch

	updated, cmd := openModelPicker(t, model)
	updated = runModelListCmd(t, updated, cmd)
	if stub.calls != 1 {
		t.Fatalf("fetch calls = %d, want 1", stub.calls)
	}

	// Esc, then reopen: the answer is already known for this endpoint, so the
	// picker must render it without asking the network again.
	closed, _ := updated.updateChat(mockKey{code: 0x1b, text: "esc"})
	updated, cmd = openModelPicker(t, closed)
	if cmd != nil {
		t.Fatal("reopening a cached endpoint must not produce a second fetch")
	}
	if stub.calls != 1 {
		t.Fatalf("fetch calls after reopen = %d, want 1", stub.calls)
	}
	if strings.Join(updated.ModelPickerModels, ",") != "default,cfg-a,live-one" {
		t.Fatalf("cached list not served on reopen: %v", updated.ModelPickerModels)
	}
	if updated.ModelPickerLoading {
		t.Fatal("a cache hit must not report loading")
	}

	// A deliberate refetch — what the epoch bump means — bypasses the cache.
	refetch := updated.startEndpointModelList(updated.resolveModelPickerEndpoint())
	if refetch == nil {
		t.Fatal("expected a refetch command")
	}
	updated = runModelListCmd(t, updated, refetch)
	if stub.calls != 2 {
		t.Fatalf("fetch calls after an epoch bump = %d, want 2", stub.calls)
	}
}

func TestModelPickerIgnoresStaleModelListResult(t *testing.T) {
	isolateConfigHome(t)
	cfg := &config.Config{
		OpenAIBaseURL: "https://a.test/v1",
		Models:        []config.ModelSetting{{URL: "https://a.test/v1", Model: "cfg-a"}},
	}
	model := NewModel(&mockOrchestrator{}, nil, cfg)
	model.ListEndpointModels = (&stubEndpointModels{ids: []string{"live-one"}}).fetch

	updated, cmd := openModelPicker(t, model)
	updated = runModelListCmd(t, updated, cmd)

	before := strings.Join(updated.ModelPickerModels, ",")
	// A result from a superseded attempt (epoch 0 was never issued here).
	updated = deliverModelList(t, updated, modelsListMsg{
		ids:         []string{"from-a-dead-request"},
		endpointURL: "https://a.test/v1",
		epoch:       0,
	})
	if strings.Join(updated.ModelPickerModels, ",") != before {
		t.Fatalf("a stale-epoch result changed the list: %v", updated.ModelPickerModels)
	}
	if _, cached := updated.modelListCache["https://a.test/v1"]; !cached {
		t.Fatal("setup: the live result should still be cached")
	}
	if len(updated.modelListCache["https://a.test/v1"]) != 1 ||
		updated.modelListCache["https://a.test/v1"][0] != "live-one" {
		t.Fatalf("cache was overwritten by a stale result: %v", updated.modelListCache)
	}
}

func TestModelPickerResultAfterEscIsHarmless(t *testing.T) {
	isolateConfigHome(t)
	cfg := &config.Config{
		Models: []config.ModelSetting{{URL: "https://a.test/v1", Model: "cfg-a"}},
	}
	model := NewModel(&mockOrchestrator{}, nil, cfg)
	model.ListEndpointModels = (&stubEndpointModels{ids: []string{"live-one"}}).fetch

	updated, cmd := openModelPicker(t, model)
	before := strings.Join(updated.ModelPickerModels, ",")
	closed, _ := updated.updateChat(mockKey{code: 0x1b, text: "esc"})
	if closed.Mode != ViewChat {
		t.Fatalf("esc did not leave the picker: %v", closed.Mode)
	}

	// The request was already in flight when the user left. Its answer must not
	// re-open the picker, change the list, or write anything.
	after := deliverMsg(t, closed, cmd())
	if after.Mode != ViewChat {
		t.Fatalf("mode = %v after a late result, want ViewChat", after.Mode)
	}
	if strings.Join(after.ModelPickerModels, ",") != before {
		t.Fatalf("a result after esc changed the list: %v", after.ModelPickerModels)
	}
	if after.Err != nil {
		t.Fatalf("a result after esc raised an error: %v", after.Err)
	}
	if _, err := os.Stat(filepath.Join(mustLateConfigDir(t), "config.json")); err == nil {
		t.Fatal("discovery wrote a config file; only Enter may write")
	}
}

func TestModelPickerDiscoveredSelectionPersistsEntryAndRoutingInOneWrite(t *testing.T) {
	isolateWritableConfigHome(t)
	cfg := &config.Config{
		Models:      []config.ModelSetting{{URL: "https://a.test/v1", Key: "secret", Model: "cfg-a"}},
		AgentModels: map[string]string{"orchestrator": "cfg-a"},
	}
	stub := &stubEndpointModels{ids: []string{"live-one"}}
	model := NewModel(&mockOrchestrator{}, nil, cfg)
	model.ListEndpointModels = stub.fetch

	updated, cmd := openModelPicker(t, model)
	updated = runModelListCmd(t, updated, cmd)

	liveIdx := -1
	for idx, ref := range updated.ModelPickerModels {
		if ref == "live-one" {
			liveIdx = idx
		}
	}
	if liveIdx < 0 {
		t.Fatalf("live-one missing from %v", updated.ModelPickerModels)
	}
	updated.ModelPickerAgentSelections["orchestrator"] = liveIdx

	var applied config.ModelSetting
	updated.ApplyOrchestratorModel = func(setting config.ModelSetting) tea.Cmd {
		applied = setting
		return nil
	}
	saved, _ := updated.updateChat(mockKey{code: '\r', text: "enter"})

	// ONE document has to carry both halves: a routing whose entry is missing
	// resolves to ok == false and silently falls back to the global endpoint.
	body, err := os.ReadFile(filepath.Join(mustLateConfigDir(t), "config.json"))
	if err != nil {
		t.Fatalf("reading the saved config: %v", err)
	}
	var onDisk config.Config
	if err := json.Unmarshal(body, &onDisk); err != nil {
		t.Fatalf("decoding the saved config: %v", err)
	}
	if got := onDisk.AgentModels["orchestrator"]; got != "live-one" {
		t.Fatalf("agent_models[orchestrator] = %q, want live-one", got)
	}
	if len(onDisk.Models) != 2 {
		t.Fatalf("models[] = %+v, want the configured entry plus the created one", onDisk.Models)
	}
	created, ok := config.ModelForRef(&onDisk, "live-one")
	if !ok {
		t.Fatalf("no models[] entry answers live-one: %+v", onDisk.Models)
	}
	if created.URL != "https://a.test/v1" || created.Key != "secret" {
		t.Fatalf("created entry inherited the wrong endpoint: %+v", created)
	}
	if created.ID != "" {
		t.Fatalf("created entry should carry no id when the name is free, got %q", created.ID)
	}
	// The live config resolves the routing afterwards, which is what the info
	// bar and ApplyOrchestratorModel read.
	if setting, ok := saved.AppConfig.GetModelForAgent("orchestrator"); !ok || setting.Model != "live-one" {
		t.Fatalf("GetModelForAgent(orchestrator) = %+v, %v", setting, ok)
	}
	if saved.ModelName != "live-one" {
		t.Fatalf("ModelName = %q, want live-one", saved.ModelName)
	}
	if applied.Model != "live-one" || applied.URL != "https://a.test/v1" || applied.Key != "secret" {
		t.Fatalf("ApplyOrchestratorModel got %+v", applied)
	}
	if !strings.Contains(saved.ToastMessage, "agent models updated") ||
		!strings.Contains(saved.ToastMessage, "live-one") ||
		!strings.Contains(saved.ToastMessage, "saved to user config") {
		t.Fatalf("toast = %q", saved.ToastMessage)
	}
}

func TestModelPickerFailedSaveLeavesLiveConfigUntouched(t *testing.T) {
	configHome := t.TempDir()
	// A FILE where the config directory belongs: every write to
	// <this>/late/config.json fails, which is the shape of a refused save.
	blockingPath := configHome + "/not-a-directory"
	if err := os.WriteFile(blockingPath, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", blockingPath)
	t.Setenv("HOME", configHome)
	t.Setenv("APPDATA", configHome)

	cfg := &config.Config{
		Models:      []config.ModelSetting{{URL: "https://a.test/v1", Key: "secret", Model: "cfg-a"}},
		AgentModels: map[string]string{"orchestrator": "cfg-a"},
	}
	originalModels := cfg.Models
	model := NewModel(&mockOrchestrator{}, nil, cfg)
	model.ListEndpointModels = (&stubEndpointModels{ids: []string{"live-one"}}).fetch

	updated, cmd := openModelPicker(t, model)
	updated = runModelListCmd(t, updated, cmd)
	liveIdx := -1
	for idx, ref := range updated.ModelPickerModels {
		if ref == "live-one" {
			liveIdx = idx
		}
	}
	updated.ModelPickerAgentSelections["orchestrator"] = liveIdx

	applied := false
	updated.ApplyOrchestratorModel = func(config.ModelSetting) tea.Cmd {
		applied = true
		return nil
	}
	failed, _ := updated.updateChat(mockKey{code: '\r', text: "enter"})

	if failed.Err == nil {
		t.Fatal("expected the config save to fail")
	}
	// The aliasing guard: UpsertModel hands back a fresh slice, so the entry it
	// created never reached the live config even though the save was refused.
	if len(cfg.Models) != 1 || cfg.Models[0].Model != "cfg-a" {
		t.Fatalf("live models[] was written by a refused save: %+v", cfg.Models)
	}
	if got := cfg.AgentModels["orchestrator"]; got != "cfg-a" {
		t.Fatalf("live agent_models was written by a refused save: %q", got)
	}
	if &cfg.Models[0] == &updated.AppConfig.Models[0] && len(updated.AppConfig.Models) != len(originalModels) {
		t.Fatalf("live Models slice was replaced: %+v", updated.AppConfig.Models)
	}
	if applied {
		t.Fatal("the model was applied after the save was refused")
	}
	if failed.Mode != ViewModelPicker {
		t.Fatalf("mode = %v; a refused save keeps the picker open", failed.Mode)
	}
}

func TestModelPickerProjectLayerSecretWriteRequiresYConfirm(t *testing.T) {
	isolateConfigHome(t)
	workspace := t.TempDir()
	projectPath := filepath.Join(workspace, ".late", "podman-config.json")

	cfg := &config.Config{
		OpenAIBaseURL: "https://a.test/v1",
		OpenAIAPIKey:  "secret-from-env",
	}
	t.Setenv("OPENAI_API_KEY", "secret-from-env")
	model := NewModel(&mockOrchestrator{}, nil, cfg)
	// The container-shaped environment ResolveSaveTarget needs to answer
	// "project": the loaded file cannot keep a write, so the destination moves
	// to <workspace>/.late/podman-config.json.
	model.ConfigEnvironment = configenv.Environment{
		LoadedPath:  filepath.Join(t.TempDir(), "config.json"),
		Durability:  configenv.EphemeralCopy,
		ProjectPath: projectPath,
		Layers: []configenv.LayerInfo{
			{Layer: configenv.LayerProject, Path: projectPath, Writable: true},
		},
	}
	model.ListEndpointModels = (&stubEndpointModels{ids: []string{"live-one"}}).fetch

	updated, cmd := openModelPicker(t, model)
	updated = runModelListCmd(t, updated, cmd)
	liveIdx := -1
	for idx, ref := range updated.ModelPickerModels {
		if ref == "live-one" {
			liveIdx = idx
		}
	}
	updated.ModelPickerAgentSelections["orchestrator"] = liveIdx

	// Enter asks instead of writing: a model key is about to land inside a
	// working tree.
	asked, _ := updated.updateChat(mockKey{code: '\r', text: "enter"})
	if asked.Mode != ViewModelPicker {
		t.Fatalf("mode = %v, want ViewModelPicker (the write needs an answer)", asked.Mode)
	}
	if !strings.Contains(asked.ModelPickerStatus, projectPath) ||
		!strings.Contains(asked.ModelPickerStatus, "1 model key") ||
		!strings.Contains(asked.ModelPickerStatus, "y") {
		t.Fatalf("confirm text = %q, want the path, the credential count and the y hint", asked.ModelPickerStatus)
	}
	if _, err := os.Stat(projectPath); err == nil {
		t.Fatal("the project config was written before it was confirmed")
	}

	// Any other key declines, still writing nothing.
	declined, _ := asked.updateChat(mockKey{code: 'n', text: "n"})
	if declined.Mode != ViewModelPicker {
		t.Fatalf("mode = %v after declining, want ViewModelPicker", declined.Mode)
	}
	if !strings.Contains(declined.ModelPickerStatus, "cancelled") {
		t.Fatalf("status after declining = %q", declined.ModelPickerStatus)
	}
	if _, err := os.Stat(projectPath); err == nil {
		t.Fatal("a declined confirm still wrote the project config")
	}

	// Re-arm, then answer y: the write happens, and the toast says the key came
	// from the environment.
	armed, _ := declined.updateChat(mockKey{code: '\r', text: "enter"})
	if armed.pendingModelPickerCommit == nil {
		t.Fatal("Enter did not re-stage the confirm")
	}
	confirmed, _ := armed.updateChat(mockKey{code: 'y', text: "y"})
	if confirmed.Mode != ViewChat {
		t.Fatalf("mode = %v after y, want ViewChat", confirmed.Mode)
	}
	body, err := os.ReadFile(projectPath)
	if err != nil {
		t.Fatalf("y did not write the project config: %v", err)
	}
	if !strings.Contains(string(body), "live-one") {
		t.Fatalf("the written config has no created entry: %s", body)
	}
	if !strings.Contains(confirmed.ToastMessage, "$OPENAI_API_KEY") {
		t.Fatalf("toast must say where the key came from, got %q", confirmed.ToastMessage)
	}
}

func mustLateConfigDir(t *testing.T) string {
	t.Helper()
	dir, err := pathutil.LateConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// ── The picker's window and keys (D6/D8) ─────────────────────────────────────
//
// A live OpenRouter-class catalog is the case these tests exist for: the merged
// list can hold hundreds of candidates, the viewport does NOT wrap a row, and the
// row must therefore show a window — while Enter still saves exactly whatever the
// row says is selected. So the assertions are about the window's MATH (shared by
// the view and the [ / ] keys), about the markers that admit there is more, and
// about the rendered string staying the same size no matter how many models the
// endpoint serves.

// catalogPicker builds the picker over an endpoint-only catalog of `candidates`
// ids: two configured entries plus three agents, so the focused row and the
// rows-behind-it are both on screen. Nothing here touches a socket — the merged
// list is exactly what applyDiscoveredModels would have produced.
func catalogPicker(t *testing.T, candidates int) Model {
	t.Helper()
	discovered := make([]string, 0, candidates)
	for i := 0; i < candidates; i++ {
		discovered = append(discovered, fmt.Sprintf("live-%03d", i))
	}
	m := NewModel(&mockOrchestrator{}, nil, &config.Config{
		OpenAIBaseURL: "https://a.test/v1",
		Models: []config.ModelSetting{
			{URL: "https://a.test/v1", Model: "cfg-a"},
			{URL: "https://a.test/v1", Model: "cfg-b"},
		},
		AgentModels: map[string]string{"orchestrator": "cfg-a", "worker-a": "cfg-a", "worker-b": "cfg-b"},
	})
	m.Mode = ViewModelPicker
	m.ModelPickerAgents = []string{"orchestrator", "worker-a", "worker-b"}
	m.ModelPickerModels = mergeModelPickerCandidates([]string{"default", "cfg-a", "cfg-b"}, discovered)
	m.ModelPickerDiscovered = append([]string(nil), discovered...)
	m.ModelPickerAgentSelections = map[string]int{"orchestrator": 0, "worker-a": 1, "worker-b": 2}
	return m
}

// renderModelPicker returns the picker's own viewport, ANSI stripped. SetSize
// drives updateLayout, so the viewport and m.Width agree exactly as they do in a
// live terminal — the window size is derived from m.Width, so a test that poked
// only one of the two would be testing arithmetic the view never performs.
func renderModelPicker(t *testing.T, m Model) string {
	t.Helper()
	m.renderModelPickerView()
	return ansi.Strip(m.Viewport.View())
}

// pressModelPicker drives one key through the real picker key handler.
func pressModelPicker(t *testing.T, m Model, key rune) (Model, tea.Cmd) {
	t.Helper()
	next, cmd := m.updateChat(mockKey{code: key, text: string(key)})
	return next, cmd
}

func TestModelPickerWindowMath(t *testing.T) {
	// The floor is what keeps ←/→ usable on a narrow terminal, and width 0 (the
	// value before the first WindowSizeMsg) must not divide-by-zero or vanish.
	for _, width := range []int{0, 1, 20, modelPickerAgentColumns + modelPickerRowPaddingColumns + modelPickerMarkerColumns} {
		if got := modelPickerWindowSize(width); got != modelPickerWindowFloor {
			t.Fatalf("window at width %d = %d, want the floor %d", width, got, modelPickerWindowFloor)
		}
	}
	if modelPickerWindowSize(240) <= modelPickerWindowSize(120) {
		t.Fatalf("a wider terminal must show more chips: %d vs %d", modelPickerWindowSize(120), modelPickerWindowSize(240))
	}

	// A list that fits on a page has exactly one page, so paging cannot invent a
	// second window the row would render empty.
	if got := modelPickerClampWindowStart(3, 99, 8); got != 0 {
		t.Fatalf("a short list paged past its end = %d, want 0", got)
	}
	if got := modelPickerClampWindowStart(3, -4, 8); got != 0 {
		t.Fatalf("a short list paged before its start = %d, want 0", got)
	}
	// The last page begins at count-size: past that the window would run off the
	// end and the row would show fewer chips than it promised.
	if got := modelPickerClampWindowStart(20, 1000, 4); got != 16 {
		t.Fatalf("the last page of 20 candidates at window 4 = %d, want 16", got)
	}

	// The selection is dragged into view from either side, and a selection that
	// is already inside leaves the page alone — ←/→ must not re-page.
	if got := modelPickerScrollToSelected(20, 0, 19, 4); got != 16 {
		t.Fatalf("scrolling to the last candidate = %d, want 16", got)
	}
	if got := modelPickerScrollToSelected(20, 16, 0, 4); got != 0 {
		t.Fatalf("scrolling back to the first candidate = %d, want 0", got)
	}
	if got := modelPickerScrollToSelected(20, 8, 10, 4); got != 8 {
		t.Fatalf("a selection already on the page moved it to %d, want 8", got)
	}
	// Whatever the caller claims, the answer is a start the list can render.
	for _, start := range []int{-10, -1, 0, 5, 19, 20, 500} {
		for _, selected := range []int{-1, 0, 1, 9, 18, 19} {
			got := modelPickerScrollToSelected(20, start, selected, 4)
			if got < 0 || got > 16 {
				t.Fatalf("scrollToSelected(20, %d, %d, 4) = %d, off the renderable range [0,16]", start, selected, got)
			}
			if selected >= 0 && (selected < got || selected >= got+4) {
				t.Fatalf("scrollToSelected(20, %d, %d, 4) = %d does not contain the selection", start, selected, got)
			}
		}
	}
}

func TestModelPickerRowMarkersAndSelectionVisibility(t *testing.T) {
	isolateConfigHome(t)

	// A list the window swallows whole shows no markers: a ‹ with nothing behind
	// it would send the user paging into an empty direction.
	short := catalogPicker(t, 0)
	short.SetSize(200, 40)
	if text := renderModelPicker(t, short); strings.Contains(text, "‹") || strings.Contains(text, "›") {
		t.Fatalf("a list that fits the window rendered markers:\n%s", text)
	}

	long := catalogPicker(t, 300)
	long.SetSize(200, 40)
	count := len(long.ModelPickerModels)

	// First page: more to come, nothing behind.
	long.ModelPickerWindow = 0
	text := renderModelPicker(t, long)
	if !strings.Contains(text, "›") || strings.Contains(text, "‹") {
		t.Fatalf("the first page must mark only the right edge:\n%s", text)
	}

	// Last page: the mirror image. The selection has to be ON that page, because
	// the row scrolls to the selection first — which is the point of the next
	// assertion, not an accident of this one.
	lastStart := modelPickerClampWindowStart(count, count, modelPickerWindowSize(long.Width))
	long.ModelPickerWindow = lastStart
	long.ModelPickerAgentSelections["orchestrator"] = lastStart
	text = renderModelPicker(t, long)
	if !strings.Contains(text, "‹") || strings.Contains(text, "›") {
		t.Fatalf("the last page must mark only the left edge:\n%s", text)
	}

	// A selection outside the stored window is scrolled into view rather than
	// hidden: Enter saves the index, so an off-screen selection is a write the
	// user cannot check.
	long.ModelPickerWindow = 0
	long.ModelPickerAgentSelections["orchestrator"] = count - 1
	text = renderModelPicker(t, long)
	if !strings.Contains(text, "live-299") {
		t.Fatalf("the selected candidate was not scrolled into view:\n%s", text)
	}
	long.ModelPickerAgentSelections["orchestrator"] = 0
	long.ModelPickerWindow = modelPickerClampWindowStart(count, count, modelPickerWindowSize(long.Width))
	if text = renderModelPicker(t, long); !strings.Contains(text, "✦ default") {
		t.Fatalf("the selection did not follow back to the head of the list:\n%s", text)
	}
}

func TestModelPickerPagingClampsAtBothEnds(t *testing.T) {
	isolateConfigHome(t)
	m := catalogPicker(t, 300)
	m.SetSize(200, 40)
	window := modelPickerWindowSize(m.Width)
	count := len(m.ModelPickerModels)
	lastStart := count - window

	// Paging right cannot pass the last page, and cannot strand the selection.
	for i := 0; i < 100; i++ {
		m, _ = pressModelPicker(t, m, ']')
		if m.ModelPickerWindow < 0 || m.ModelPickerWindow > lastStart {
			t.Fatalf("window ran off the end after %d pages: %d not in [0,%d]", i+1, m.ModelPickerWindow, lastStart)
		}
		sel := m.ModelPickerAgentSelections["orchestrator"]
		if sel < m.ModelPickerWindow || sel >= min(m.ModelPickerWindow+window, count) {
			t.Fatalf("the selection %d left the page [%d,%d) after %d pages", sel, m.ModelPickerWindow, m.ModelPickerWindow+window, i+1)
		}
	}
	if m.ModelPickerWindow != lastStart {
		t.Fatalf("paging right stopped at %d, want the last page %d", m.ModelPickerWindow, lastStart)
	}
	if sel := m.ModelPickerAgentSelections["orchestrator"]; sel != count-1 {
		t.Fatalf("paging to the end left the selection at %d, want the last candidate %d", sel, count-1)
	}

	for i := 0; i < 100; i++ {
		m, _ = pressModelPicker(t, m, '[')
		if m.ModelPickerWindow < 0 || m.ModelPickerWindow > lastStart {
			t.Fatalf("window ran off the start after %d pages: %d", i+1, m.ModelPickerWindow)
		}
	}
	if m.ModelPickerWindow != 0 {
		t.Fatalf("paging left stopped at %d, want 0", m.ModelPickerWindow)
	}
	if sel := m.ModelPickerAgentSelections["orchestrator"]; sel != 0 {
		t.Fatalf("paging to the start left the selection at %d, want 0", sel)
	}
}

// pressModelPickerNamed drives one NAMED key (the ones whose String() is not a
// single rune) through the real picker key handler.
func pressModelPickerNamed(t *testing.T, m Model, code rune, text string) (Model, tea.Cmd) {
	t.Helper()
	next, cmd := m.updateChat(mockKey{code: code, text: text})
	return next, cmd
}

func TestModelPickerArrowKeysFollowSelection(t *testing.T) {
	isolateConfigHome(t)
	m := catalogPicker(t, 300)
	m.SetSize(200, 40)
	window := modelPickerWindowSize(m.Width)
	count := len(m.ModelPickerModels)

	// ←/→ still walk the WHOLE merged list — the window is a display detail, not
	// a filter — and the window follows the selection, because the row cannot
	// show what Enter is about to save.
	for i := 0; i < 2*window+3; i++ {
		m, _ = pressModelPickerNamed(t, m, tea.KeyRight, "right")
		sel := m.ModelPickerAgentSelections["orchestrator"]
		if want := min(i+1, count-1); sel != want {
			t.Fatalf("after %d → the selection is %d, want %d (the window must not clip the walk)", i+1, sel, want)
		}
		if sel < m.ModelPickerWindow || sel >= m.ModelPickerWindow+window {
			t.Fatalf("after %d → the window [%d,%d) no longer shows the selection %d", i+1, m.ModelPickerWindow, m.ModelPickerWindow+window, sel)
		}
	}
	for i := 0; i < 2*window+3; i++ {
		m, _ = pressModelPickerNamed(t, m, tea.KeyLeft, "left")
		sel := m.ModelPickerAgentSelections["orchestrator"]
		if sel < m.ModelPickerWindow || sel >= m.ModelPickerWindow+window {
			t.Fatalf("after %d ← the window [%d,%d) no longer shows the selection %d", i+1, m.ModelPickerWindow, m.ModelPickerWindow+window, sel)
		}
	}
	if sel := m.ModelPickerAgentSelections["orchestrator"]; sel != 0 {
		t.Fatalf("walking left stopped at %d, want 0", sel)
	}
	if m.ModelPickerWindow != 0 {
		t.Fatalf("walking left left the window at %d, want 0", m.ModelPickerWindow)
	}
}

func TestModelPickerLargeCatalogRowStaysBounded(t *testing.T) {
	isolateConfigHome(t)

	// The screen's SHAPE may not depend on the endpoint's inventory: 300
	// candidates must render the same number of rows and about the same number of
	// columns as three, or the picker has traded one bug for another.
	small := catalogPicker(t, 3)
	small.SetSize(200, 40)
	smallText := renderModelPicker(t, small)

	large := catalogPicker(t, 300)
	large.SetSize(200, 40)
	large.ModelPickerAgentSelections["orchestrator"] = 150
	largeText := renderModelPicker(t, large)

	if got, want := len(strings.Split(largeText, "\n")), len(strings.Split(smallText, "\n")); got != want {
		t.Fatalf("300 candidates rendered %d lines, the same picker with 3 rendered %d:\n%s", got, want, largeText)
	}
	if diff := len(largeText) - len(smallText); diff > 4 || diff < -4 {
		t.Fatalf("the rendered screen grew by %d bytes with 297 more candidates; the row is not windowed", diff)
	}
	if chips := strings.Count(largeText, "live-"); chips > modelPickerWindowSize(large.Width) {
		t.Fatalf("the focused row printed %d chips, want at most the window %d", chips, modelPickerWindowSize(large.Width))
	}
	// A non-focused row renders its own choice and nothing else.
	for _, line := range strings.Split(largeText, "\n") {
		if !strings.Contains(line, "worker-a") && !strings.Contains(line, "worker-b") {
			continue
		}
		if strings.Contains(line, "live-") {
			t.Fatalf("a non-focused row rendered the catalog instead of its selection:\n%s", line)
		}
	}

	// Narrow terminal: the window floor is what makes the row overflow rather
	// than vanish, and the render must still neither panic nor grow with the list.
	narrow := catalogPicker(t, 300)
	narrow.SetSize(20, 24)
	narrowText := renderModelPicker(t, narrow)
	if chips := strings.Count(narrowText, "live-"); chips > modelPickerWindowSize(narrow.Width) {
		t.Fatalf("at width 20 the row printed %d chips, want at most %d", chips, modelPickerWindowSize(narrow.Width))
	}
}

func TestModelPickerLoadingAndStatusRender(t *testing.T) {
	isolateConfigHome(t)
	m := catalogPicker(t, 4)
	m.SetSize(200, 40)

	m.ModelPickerLoading = true
	text := renderModelPicker(t, m)
	if !strings.Contains(text, "fetching endpoint models…") {
		t.Fatalf("a loading picker rendered no spinner line:\n%s", text)
	}
	if strings.Contains(text, "Please add a 'models' array") {
		t.Fatalf("a loading picker must not claim the config is empty:\n%s", text)
	}

	m.ModelPickerLoading = false
	m.ModelPickerStatus = "endpoint model list unavailable: API error (401): bad key"
	if text = renderModelPicker(t, m); !strings.Contains(text, "endpoint model list unavailable: API error (401): bad key") {
		t.Fatalf("a failed lookup's status was not rendered:\n%s", text)
	}

	// The footer now names the keys that reach what the row cannot show.
	if !strings.Contains(text, "[ ] Page") || !strings.Contains(text, "r Refetch") {
		t.Fatalf("the footer does not describe the window keys:\n%s", text)
	}
}

func TestModelPickerEmptyStateAfterAnEmptyEndpointAnswer(t *testing.T) {
	home := isolateConfigHome(t)
	wantPath, err := pathutil.LateConfigDir()
	if err != nil {
		t.Skipf("LateConfigDir unavailable in test env: %v", err)
	}

	m := NewModel(&mockOrchestrator{}, nil, &config.Config{OpenAIBaseURL: "https://a.test/v1"})
	m.SetSize(200, 40)
	m.Mode = ViewModelPicker
	m.ModelPickerAgents = []string{"orchestrator"}
	m.ModelPickerModels = []string{"default"}

	// Never asked: the hint is about config.json.
	text := renderModelPicker(t, m)
	if !strings.Contains(text, "No models configured in "+filepath.Join(wantPath, "config.json")) ||
		!strings.Contains(text, "Please add a 'models' array") {
		t.Fatalf("the un-asked empty state lost its config hint (home %s):\n%s", home, text)
	}

	// Asked, and the endpoint serves nothing: editing config.json is not the fix.
	m.ModelPickerDiscovered = []string{}
	if text = renderModelPicker(t, m); strings.Contains(text, "Please add a 'models' array") {
		t.Fatalf("a reachable-but-empty endpoint was reported as a missing config:\n%s", text)
	}
	if !strings.Contains(text, "press r") {
		t.Fatalf("the empty endpoint gave no next action:\n%s", text)
	}

	// Something is on the way, so neither sentence belongs on screen.
	m.ModelPickerLoading = true
	if text = renderModelPicker(t, m); !strings.Contains(text, "fetching endpoint models…") {
		t.Fatalf("a loading empty picker showed no spinner:\n%s", text)
	}
	// And a live list means there is something to offer, loaded or not.
	m.ModelPickerLoading = false
	m.ModelPickerDiscovered = []string{"live-one"}
	m.ModelPickerModels = []string{"default", "live-one"}
	m.ModelPickerAgentSelections = map[string]int{"orchestrator": 0}
	if text = renderModelPicker(t, m); strings.Contains(text, "No models configured") {
		t.Fatalf("a live candidate was reported as an empty picker:\n%s", text)
	}
	if !strings.Contains(text, "live-one") {
		t.Fatalf("the discovered candidate was not rendered:\n%s", text)
	}
}

func TestModelPickerRefetchKeyAsksAgainAndClearsStatus(t *testing.T) {
	isolateConfigHome(t)
	cfg := &config.Config{
		OpenAIBaseURL: "https://a.test/v1",
		Models:        []config.ModelSetting{{URL: "https://a.test/v1", Model: "cfg-a"}},
	}
	stub := &stubEndpointModels{ids: []string{"live-one"}}
	model := NewModel(&mockOrchestrator{}, nil, cfg)
	model.ListEndpointModels = stub.fetch

	updated, cmd := openModelPicker(t, model)
	updated = runModelListCmd(t, updated, cmd)
	if stub.calls != 1 {
		t.Fatalf("fetch calls = %d, want 1", stub.calls)
	}

	// A sentence from an earlier attempt must not survive a deliberate refetch,
	// and the epoch must move so the answer it replaces is discarded on landing.
	updated.ModelPickerStatus = "endpoint model list unavailable: stale"
	epochBefore := updated.modelListEpoch
	refetched, refetch := pressModelPicker(t, updated, 'r')
	if refetch == nil {
		t.Fatal("r must return a fetch command")
	}
	if stub.calls != 1 {
		t.Fatalf("r fetched on the Update goroutine (%d calls); it must return a tea.Cmd", stub.calls)
	}
	if refetched.ModelPickerStatus != "" {
		t.Fatalf("r left the old status on screen: %q", refetched.ModelPickerStatus)
	}
	if !refetched.ModelPickerLoading {
		t.Fatal("r must mark the list as loading")
	}
	if refetched.modelListEpoch <= epochBefore {
		t.Fatalf("r did not move the epoch: %d -> %d", epochBefore, refetched.modelListEpoch)
	}

	// Exactly one more call — and it is the cache being bypassed, since the
	// answer for this endpoint was already known.
	after := runModelListCmd(t, refetched, refetch)
	if stub.calls != 2 {
		t.Fatalf("fetch calls after r = %d, want 2", stub.calls)
	}
	if after.ModelPickerLoading {
		t.Fatal("loading must clear when the refetch lands")
	}
	if strings.Join(after.ModelPickerModels, ",") != "default,cfg-a,live-one" {
		t.Fatalf("refetch rebuilt the list wrong: %v", after.ModelPickerModels)
	}
}

func TestModelPickerRefetchAllowedWhileAgentActive(t *testing.T) {
	isolateConfigHome(t)
	cfg := &config.Config{
		OpenAIBaseURL: "https://a.test/v1",
		Models:        []config.ModelSetting{{URL: "https://a.test/v1", Model: "cfg-a"}},
	}
	stub := &stubEndpointModels{ids: []string{"live-one"}}
	model := NewModel(&mockOrchestrator{}, nil, cfg)
	model.ListEndpointModels = stub.fetch

	updated, cmd := openModelPicker(t, model)
	updated = runModelListCmd(t, updated, cmd)

	// The hasActiveAgent() gate is about not swapping the model under a running
	// request, i.e. about the WRITE. Looking at the endpoint costs nothing.
	updated.GetAgentState("active-child").State = StateThinking
	refetched, refetch := pressModelPicker(t, updated, 'r')
	if refetch == nil {
		t.Fatal("reading the endpoint was refused while an agent was active")
	}
	after := runModelListCmd(t, refetched, refetch)
	if stub.calls != 2 {
		t.Fatalf("fetch calls = %d, want 2", stub.calls)
	}
	if after.Mode != ViewModelPicker {
		t.Fatalf("mode = %v, want the picker to stay open", after.Mode)
	}

	// The write still refuses while that agent runs.
	applied := false
	after.ApplyOrchestratorModel = func(config.ModelSetting) tea.Cmd {
		applied = true
		return nil
	}
	busy, _ := after.updateChat(mockKey{code: '\r', text: "enter"})
	if applied {
		t.Fatal("Enter applied a model while an agent was active")
	}
	if busy.Mode != ViewModelPicker {
		t.Fatalf("mode = %v, want the picker to stay open after a refused write", busy.Mode)
	}
}
