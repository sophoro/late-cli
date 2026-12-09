package config

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// mustMarshalConfig renders cfg for the before/after byte comparisons below.
// Marshaling is the only way to SEE a write through an aliased slice or map:
// UpsertModel promises the staged copy is independently mutable, and a shared
// models[] backing array is invisible to every other assertion here.
func mustMarshalConfig(t *testing.T, cfg *Config) string {
	t.Helper()
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	return string(data)
}

// TestUpsertModel_FreshEntryAppendsWithNoID pins the free-name path: an entry
// for an endpoint and model the config never carried is APPENDED with an empty
// id, so Reference() is the model name — the reference shape
// Config.GetModelForAgent accepts through its legacy model-name pass — and the
// caller gets back exactly the entry that was stored.
func TestUpsertModel_FreshEntryAppendsWithNoID(t *testing.T) {
	setting := ModelSetting{URL: "http://localhost:9931", Key: "key-1", Model: "qwen3:32b"}

	cases := []struct {
		name string
		cfg  *Config
	}{
		{name: "nil config", cfg: nil},
		{name: "zero config", cfg: &Config{}},
		{name: "config with unrelated entries", cfg: &Config{
			OpenAIBaseURL: "http://localhost:9931",
			Models: []ModelSetting{
				{ID: "primary", URL: "https://provider.example/v1", Key: "k", Model: "gpt-4o"},
			},
			AgentModels: map[string]string{"orchestrator": "primary"},
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := mustMarshalConfig(t, tc.cfg)

			staged, got := UpsertModel(tc.cfg, setting)

			if after := mustMarshalConfig(t, tc.cfg); after != before {
				t.Fatalf("input config mutated:\n before: %s\n after:  %s", before, after)
			}
			if staged == tc.cfg {
				t.Fatal("UpsertModel returned the input *Config instead of a copy")
			}
			wantLen := 1
			if tc.cfg != nil {
				wantLen = len(tc.cfg.Models) + 1
			}
			if len(staged.Models) != wantLen {
				t.Fatalf("len(Models) = %d, want %d: %#v", len(staged.Models), wantLen, staged.Models)
			}
			if got.ID != "" {
				t.Errorf("new entry ID = %q, want empty: a free name needs no id", got.ID)
			}
			if got.Reference() != setting.Model {
				t.Errorf("Reference() = %q, want the model name %q", got.Reference(), setting.Model)
			}
			if got.URL != setting.URL || got.Key != setting.Key || got.Model != setting.Model {
				t.Errorf("new entry = %#v, want the caller's url, key and model", got)
			}
			if last := staged.Models[len(staged.Models)-1]; last != got {
				t.Errorf("returned entry %#v is not the entry stored in the copy %#v", got, last)
			}

			// The name-based reference must route through the real resolver, not
			// just through ModelForRef.
			staged.AgentModels = map[string]string{"orchestrator": got.Reference()}
			if routed, ok := staged.GetModelForAgent("orchestrator"); !ok || routed != got {
				t.Fatalf("GetModelForAgent() = %#v, %v; want the new entry", routed, ok)
			}
			if resolved, ok := ModelForRef(staged, got.Reference()); !ok || resolved != got {
				t.Fatalf("ModelForRef(%q) = %#v, %v; want the new entry", got.Reference(), resolved, ok)
			}
		})
	}
}

// TestUpsertModel_PreservesEveryOtherField pins "preserve every other field of
// cfg untouched": only models[] changes, and even the pointer/map/slice fields
// Clone copies are fresh rather than shared with the input.
func TestUpsertModel_PreservesEveryOtherField(t *testing.T) {
	open := true
	rejected := false
	cfg := &Config{
		EnabledTools:                 map[string]bool{"bash": true, "read_file": false},
		OpenAIBaseURL:                "http://localhost:9931",
		OpenAIAPIKey:                 "global-key",
		OpenAIModel:                  "global-model",
		LateSubagentBaseURL:          "http://localhost:9932",
		SaveSubagentHistories:        true,
		MaxAsyncSubagents:            3,
		PermissionMode:               PermissionModeUnsupervised,
		SubagentModel:                "legacy-subagent-model",
		ContextSizeTokens:            32768,
		SkillsDir:                    "/tmp/skills",
		ShowTodoPane:                 &open,
		Theme:                        "late",
		Models:                       []ModelSetting{{URL: "http://a:9931", Model: "a-model"}},
		AgentModels:                  map[string]string{"coder": "a-model"},
		CompactionThresholdPercent:   70,
		CompactionMode:               "enabled",
		JevAutocompact:               true,
		JevAutocompactPercent:        90,
		CompactionBackend:            "offline",
		CompactionProtectedRoles:     []string{"change_site"},
		CompactionThresholds:         map[string]float64{"tool:bash": 0.5},
		CompactionQuarantineRejected: &rejected,
		ShowInfoBar:                  &open,
		ShowTimestamps:               true,
	}
	before := mustMarshalConfig(t, cfg)

	staged, _ := UpsertModel(cfg, ModelSetting{URL: "http://b:9931", Model: "b-model"})

	if after := mustMarshalConfig(t, cfg); after != before {
		t.Fatalf("input config mutated:\n before: %s\n after:  %s", before, after)
	}
	want := cfg.Clone()
	got := staged.Clone()
	want.Models = nil
	got.Models = nil
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("UpsertModel changed something besides models[]:\n got:  %#v\nwant: %#v", got, want)
	}
	if staged.ShowTodoPane == cfg.ShowTodoPane || staged.ShowInfoBar == cfg.ShowInfoBar ||
		staged.CompactionQuarantineRejected == cfg.CompactionQuarantineRejected {
		t.Error("UpsertModel shared a pointer field with the input config")
	}

	staged.AgentModels["coder"] = "clobbered"
	if cfg.AgentModels["coder"] != "a-model" {
		t.Fatalf("the input AgentModels map was written through: %#v", cfg.AgentModels)
	}
	staged.CompactionProtectedRoles[0] = "clobbered"
	if cfg.CompactionProtectedRoles[0] != "change_site" {
		t.Fatalf("the input CompactionProtectedRoles slice was written through: %#v", cfg.CompactionProtectedRoles)
	}
}

// TestUpsertModel_SameEndpointUpdatesInPlace pins the idempotent branch: the
// entry that already describes the same url AND the same model is overwritten
// at its own index (order and length preserved), only the fields the caller
// supplies change — an omitted key or per-model knob is never blanked — and the
// references agent_models already stores keep resolving to the same endpoints.
func TestUpsertModel_SameEndpointUpdatesInPlace(t *testing.T) {
	start := []ModelSetting{
		{ID: "primary", URL: "http://a:9931", Key: "key-a", Model: "llama-3.1", JevAutocompactPercent: 70},
		{URL: "http://b:9931", Key: "key-b", Model: "qwen3"},
		{URL: "http://a:9931", Key: "key-a", Model: "other-model"},
	}

	cases := []struct {
		name      string
		setting   ModelSetting
		wantIndex int
		want      ModelSetting
	}{
		{
			name:      "supplied fields refresh and an id-bearing entry keeps its id",
			setting:   ModelSetting{URL: "http://a:9931", Key: "rotated", Model: "llama-3.1", ContextSizeTokens: 131072},
			wantIndex: 0,
			want: ModelSetting{ID: "primary", URL: "http://a:9931", Key: "rotated",
				Model: "llama-3.1", JevAutocompactPercent: 70, ContextSizeTokens: 131072},
		},
		{
			name:      "a re-add without a key keeps the stored key",
			setting:   ModelSetting{URL: "http://b:9931", Model: "qwen3"},
			wantIndex: 1,
			want:      ModelSetting{URL: "http://b:9931", Key: "key-b", Model: "qwen3"},
		},
		{
			name:      "a per-model override updates in place",
			setting:   ModelSetting{URL: "http://b:9931", Model: "qwen3", JevAutocompactPercent: 90},
			wantIndex: 1,
			want:      ModelSetting{URL: "http://b:9931", Key: "key-b", Model: "qwen3", JevAutocompactPercent: 90},
		},
		{
			name:      "a non-positive context size carries nothing to write",
			setting:   ModelSetting{URL: "http://a:9931", Model: "llama-3.1", ContextSizeTokens: -1},
			wantIndex: 0,
			want:      ModelSetting{ID: "primary", URL: "http://a:9931", Key: "key-a", Model: "llama-3.1", JevAutocompactPercent: 70},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{
				Models:      append([]ModelSetting(nil), start...),
				AgentModels: map[string]string{"orchestrator": "primary", "coder": "qwen3"},
			}
			before := mustMarshalConfig(t, cfg)

			staged, got := UpsertModel(cfg, tc.setting)

			if after := mustMarshalConfig(t, cfg); after != before {
				t.Fatalf("input config mutated:\n before: %s\n after:  %s", before, after)
			}
			if len(staged.Models) != len(start) {
				t.Fatalf("len(Models) = %d, want %d: an identical endpoint must not append: %#v",
					len(staged.Models), len(start), staged.Models)
			}
			if staged.Models[tc.wantIndex] != tc.want {
				t.Errorf("Models[%d] = %#v,\nwant %#v", tc.wantIndex, staged.Models[tc.wantIndex], tc.want)
			}
			if got != tc.want {
				t.Errorf("returned entry %#v, want the stored entry %#v", got, tc.want)
			}
			for i, wantEntry := range start {
				if i == tc.wantIndex {
					continue
				}
				if staged.Models[i] != wantEntry {
					t.Errorf("Models[%d] = %#v, want the untouched entry %#v (order and siblings preserved)",
						i, staged.Models[i], wantEntry)
				}
			}
			// agent_models-style references are unchanged and still unambiguous.
			if refs := []string{staged.Models[0].Reference(), staged.Models[1].Reference(), staged.Models[2].Reference()}; refs[0] != "primary" || refs[1] != "qwen3" || refs[2] != "other-model" {
				t.Errorf("references changed: %#v", refs)
			}
			if routed, ok := staged.GetModelForAgent("orchestrator"); !ok || routed.URL != "http://a:9931" {
				t.Fatalf(`agent_models "primary" resolved to %#v, %v`, routed, ok)
			}
			if routed, ok := staged.GetModelForAgent("coder"); !ok || routed.URL != "http://b:9931" {
				t.Fatalf(`agent_models "qwen3" resolved to %#v, %v`, routed, ok)
			}
		})
	}
}

// TestUpsertModel_DifferentURLAllocatesSuffixedID pins the collision branch
// (D5): the same model name served by a DIFFERENT url must not become a second
// answer to the same reference — agent_models resolves ids before model names,
// so an ambiguous reference silently routes to whichever entry came first. The
// newcomer gets the smallest unused "name-N", both stay resolvable, and adding
// a url that is already present updates its suffixed entry instead of
// numbering another one.
func TestUpsertModel_DifferentURLAllocatesSuffixedID(t *testing.T) {
	const model = "gpt-4o"
	const providerA = "https://provider-a.example/v1"
	const providerB = "https://provider-b.example/v1"
	const providerC = "https://provider-c.example/v1"

	staged, second := UpsertModel(&Config{
		Models: []ModelSetting{{URL: providerA, Key: "ka", Model: model}},
	}, ModelSetting{URL: providerB, Key: "kb", Model: model})
	if second.ID != model+"-2" || second.Reference() != model+"-2" {
		t.Fatalf("first collision allocated %#v, want id %q", second, model+"-2")
	}

	staged, third := UpsertModel(staged, ModelSetting{URL: providerC, Key: "kc", Model: model})
	if third.ID != model+"-3" {
		t.Fatalf("second collision allocated %#v, want id %q", third, model+"-3")
	}

	if len(staged.Models) != 3 {
		t.Fatalf("len(Models) = %d, want 3: %#v", len(staged.Models), staged.Models)
	}
	seen := map[string]string{}
	for i, m := range staged.Models {
		if prior, dup := seen[m.Reference()]; dup {
			t.Fatalf("Models[%d] %q answers the same reference as %q", i, m.Reference(), prior)
		}
		seen[m.Reference()] = m.URL
	}
	for ref, wantURL := range map[string]string{model: providerA, model + "-2": providerB, model + "-3": providerC} {
		got, ok := ModelForRef(staged, ref)
		if !ok || got.URL != wantURL {
			t.Fatalf("ModelForRef(%q) = %#v, %v; want the entry on %s", ref, got, ok, wantURL)
		}
	}

	again, reused := UpsertModel(staged, ModelSetting{URL: providerB, Key: "kb-rotated", Model: model})
	if len(again.Models) != 3 {
		t.Fatalf("len(Models) = %d, want 3: re-adding a known url must not number a fourth: %#v",
			len(again.Models), again.Models)
	}
	if reused.ID != model+"-2" || reused.Key != "kb-rotated" {
		t.Fatalf("re-add landed on %#v, want the %q entry with the rotated key", reused, model+"-2")
	}
	if again.Models[1] != reused {
		t.Fatalf("re-add updated Models[1] = %#v instead of the entry it returned", again.Models[1])
	}
	if again.Models[0].URL != providerA || again.Models[2].URL != providerC {
		t.Fatalf("the other providers' entries moved: %#v", again.Models)
	}
}

// TestUpsertModel_SuffixedIDSkipsNamesAlreadyInUse pins "smallest unused": a
// candidate is skipped when another entry answers it either as its id or as its
// bare model name, and a caller-supplied id collides like any other reference.
func TestUpsertModel_SuffixedIDSkipsNamesAlreadyInUse(t *testing.T) {
	cases := []struct {
		name    string
		models  []ModelSetting
		setting ModelSetting
		wantID  string
	}{
		{
			name: "an explicit id already claims the candidate",
			models: []ModelSetting{
				{URL: "http://a", Model: "gpt-4o"},
				{ID: "gpt-4o-2", URL: "http://c", Model: "other"},
			},
			setting: ModelSetting{URL: "http://b", Model: "gpt-4o"},
			wantID:  "gpt-4o-3",
		},
		{
			name: "a bare model name already claims the candidate",
			models: []ModelSetting{
				{URL: "http://a", Model: "gpt-4o"},
				{URL: "http://d", Model: "gpt-4o-2"},
			},
			setting: ModelSetting{URL: "http://b", Model: "gpt-4o"},
			wantID:  "gpt-4o-3",
		},
		{
			name: "two collisions number the fourth",
			models: []ModelSetting{
				{URL: "http://a", Model: "gpt-4o"},
				{ID: "gpt-4o-2", URL: "http://c", Model: "gpt-4o"},
				{ID: "gpt-4o-3", URL: "http://d", Model: "gpt-4o"},
			},
			setting: ModelSetting{URL: "http://b", Model: "gpt-4o"},
			wantID:  "gpt-4o-4",
		},
		{
			name:    "a caller-supplied id is suffixed when taken",
			models:  []ModelSetting{{ID: "mine", URL: "http://a", Model: "x"}},
			setting: ModelSetting{ID: "mine", URL: "http://b", Model: "y"},
			wantID:  "mine-2",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{Models: append([]ModelSetting(nil), tc.models...)}
			before := mustMarshalConfig(t, cfg)

			staged, got := UpsertModel(cfg, tc.setting)

			if after := mustMarshalConfig(t, cfg); after != before {
				t.Fatalf("input config mutated:\n before: %s\n after:  %s", before, after)
			}
			if got.ID != tc.wantID {
				t.Fatalf("allocated id = %q, want %q (entry %#v)", got.ID, tc.wantID, got)
			}
			if len(staged.Models) != len(tc.models)+1 {
				t.Fatalf("len(Models) = %d, want %d", len(staged.Models), len(tc.models)+1)
			}
			if resolved, ok := ModelForRef(staged, got.Reference()); !ok || resolved != got {
				t.Fatalf("ModelForRef(%q) = %#v, %v; want the entry just created", got.Reference(), resolved, ok)
			}
		})
	}
}

// TestUpsertModel_InputNeverAliased is the aliasing guard the /model picker
// depends on: it stages its save with a shallow Config copy that deep-copies
// only AgentModels (internal/tui/update.go:1122-1126), so a refused save must
// still leave m.AppConfig pristine. The input models[] slice is built with
// spare capacity on purpose — appending onto a shared backing array is exactly
// what a naive upsert would write through.
func TestUpsertModel_InputNeverAliased(t *testing.T) {
	underlying := make([]ModelSetting, 2, 8)
	underlying[0] = ModelSetting{ID: "primary", URL: "http://a:9931", Key: "key-a", Model: "llama-3.1"}
	underlying[1] = ModelSetting{URL: "http://b:9931", Key: "key-b", Model: "qwen3"}
	cfg := &Config{
		Models:       underlying,
		AgentModels:  map[string]string{"orchestrator": "primary"},
		EnabledTools: map[string]bool{"bash": true},
	}
	before := mustMarshalConfig(t, cfg)

	staged, got := UpsertModel(cfg, ModelSetting{URL: "http://c:9931", Key: "key-c", Model: "qwen3"})

	if got.Reference() != "qwen3-2" {
		t.Fatalf("collision on a shared name allocated %#v, want reference %q", got, "qwen3-2")
	}
	if reflect.ValueOf(staged.Models).Pointer() == reflect.ValueOf(cfg.Models).Pointer() {
		t.Fatal("the returned Models slice aliases the input Models slice")
	}
	if reflect.ValueOf(staged.AgentModels).Pointer() == reflect.ValueOf(cfg.AgentModels).Pointer() {
		t.Fatal("the returned AgentModels map aliases the input AgentModels map")
	}

	// Clobber the copy hard: every existing element, then well past the input
	// slice's length, then the maps Clone copied.
	for i := range staged.Models {
		staged.Models[i] = ModelSetting{ID: "clobbered", Model: "clobbered"}
	}
	for i := 0; i < 8; i++ {
		staged.Models = append(staged.Models, ModelSetting{Model: "overflow"})
	}
	staged.AgentModels["orchestrator"] = "clobbered"
	staged.EnabledTools["bash"] = false

	if after := mustMarshalConfig(t, cfg); after != before {
		t.Fatalf("mutating the returned copy reached the input config:\n before: %s\n after:  %s", before, after)
	}
	if len(cfg.Models) != 2 || cfg.Models[0] != underlying[0] || cfg.Models[1] != underlying[1] {
		t.Fatalf("input Models changed: %#v", cfg.Models)
	}
}

// TestUpsertModel_CloneRoundTrips pins that a config produced by UpsertModel is
// an ordinary deep-copyable Config: Config.Clone keeps it byte-identical,
// mutating the clone cannot reach the staged copy (the picker commits Models
// and AgentModels only after a successful save), and a config that went
// through config.json upserts onto the same entry instead of appending a dupe.
func TestUpsertModel_CloneRoundTrips(t *testing.T) {
	cfg := &Config{
		Models:      []ModelSetting{{URL: "https://provider-a.example/v1", Key: "ka", Model: "gpt-4o"}},
		AgentModels: map[string]string{"orchestrator": "gpt-4o"},
	}
	setting := ModelSetting{URL: "https://provider-b.example/v1", Key: "kb", Model: "gpt-4o"}

	staged, created := UpsertModel(cfg, setting)
	if created.Reference() != "gpt-4o-2" {
		t.Fatalf("created %#v, want reference %q", created, "gpt-4o-2")
	}
	snapshot := mustMarshalConfig(t, staged)

	cloned := staged.Clone()
	if got := mustMarshalConfig(t, cloned); got != snapshot {
		t.Fatalf("Clone() changed the staged config:\n clone: %s\n want:  %s", got, snapshot)
	}
	if reflect.ValueOf(cloned.Models).Pointer() == reflect.ValueOf(staged.Models).Pointer() {
		t.Fatal("Clone() aliased the staged Models slice")
	}
	cloned.Models[0].Key = "clobbered"
	cloned.Models = append(cloned.Models, ModelSetting{Model: "extra"})
	cloned.AgentModels["orchestrator"] = "clobbered"
	if got := mustMarshalConfig(t, staged); got != snapshot {
		t.Fatalf("mutating the clone reached the staged config:\n before: %s\n after:  %s", snapshot, got)
	}

	reloaded := &Config{}
	if err := json.Unmarshal([]byte(snapshot), reloaded); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	if !reflect.DeepEqual(reloaded, staged) {
		t.Fatalf("the staged config did not survive a JSON round trip:\n got:  %#v\nwant: %#v", reloaded, staged)
	}

	again, got := UpsertModel(reloaded, ModelSetting{URL: setting.URL, Key: "rotated", Model: setting.Model})
	if len(again.Models) != 2 {
		t.Fatalf("len(Models) = %d, want 2: %#v", len(again.Models), again.Models)
	}
	if got.Reference() != "gpt-4o-2" || got.Key != "rotated" {
		t.Fatalf("re-add landed on %#v, want the suffixed entry carrying the rotated key", got)
	}
}

// TestModelForRef pins the reference resolver shared by callers that hold a
// reference rather than an agent role: an entry's id wins over another entry's
// model name, exactly as GetModelForAgent resolves one, and the degenerate
// inputs (nil config, no entries, empty ref) never match.
func TestModelForRef(t *testing.T) {
	cfg := &Config{
		Models: []ModelSetting{
			{ID: "provider-a", URL: "https://a.example/v1", Key: "ka", Model: "shared-model"},
			{URL: "https://b.example/v1", Key: "kb", Model: "solo-model"},
			{ID: "provider-c", URL: "https://c.example/v1", Key: "kc", Model: "shared-model"},
			{ID: "shared-model", URL: "https://d.example/v1", Key: "kd", Model: "unrelated"},
		},
		AgentModels: map[string]string{
			"orchestrator": "provider-c",
			"coder":        "solo-model",   // legacy name-based routing
			"reviewer":     "shared-model", // an id answers it, so the id pass wins
			"unknown":      "nope",
		},
	}

	cases := []struct {
		name    string
		cfg     *Config
		ref     string
		wantURL string
		wantOK  bool
	}{
		{name: "id match", cfg: cfg, ref: "provider-a", wantURL: "https://a.example/v1", wantOK: true},
		{name: "later id match", cfg: cfg, ref: "provider-c", wantURL: "https://c.example/v1", wantOK: true},
		{name: "bare model name match", cfg: cfg, ref: "solo-model", wantURL: "https://b.example/v1", wantOK: true},
		{name: "ids win over a model name", cfg: cfg, ref: "shared-model", wantURL: "https://d.example/v1", wantOK: true},
		{name: "no match", cfg: cfg, ref: "gpt-4o", wantOK: false},
		{name: "empty ref never matches", cfg: cfg, ref: "", wantOK: false},
		{name: "nil config", cfg: nil, ref: "provider-a", wantOK: false},
		{name: "config with no entries", cfg: &Config{}, ref: "provider-a", wantOK: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ModelForRef(tc.cfg, tc.ref)
			if ok != tc.wantOK {
				t.Fatalf("ModelForRef(%q) ok = %v, want %v", tc.ref, ok, tc.wantOK)
			}
			if !tc.wantOK {
				if got != (ModelSetting{}) {
					t.Fatalf("a miss must return the zero entry, got %#v", got)
				}
				return
			}
			if got.URL != tc.wantURL {
				t.Fatalf("ModelForRef(%q) resolved %#v, want the entry on %s", tc.ref, got, tc.wantURL)
			}
			if got.Reference() != tc.ref {
				t.Fatalf("ModelForRef(%q) returned an entry answering %q", tc.ref, got.Reference())
			}
		})
	}

	// Every agent_models value resolves to the same entry through both doors.
	for role, ref := range cfg.AgentModels {
		got, ok := ModelForRef(cfg, ref)
		routed, routedOK := cfg.GetModelForAgent(role)
		if ok != routedOK || got != routed {
			t.Errorf("ModelForRef(%q) = %#v, %v but GetModelForAgent(%q) = %#v, %v",
				ref, got, ok, role, routed, routedOK)
		}
	}
}

// TestUpsertModel_SpacedNameRoundTrip pins the config layer's half of the
// endpoint-name fix. The client sanitizer used to DELETE WHITESPACE from every
// discovered id, so gufo's "Qwen3.8 Flash Next" landed here as
// "Qwen3.8FlashNext" and named a model no provider serves. The sanitizer is
// fixed; this test exists because the config layer could have broken the same
// promise on its own — ModelSetting.Model is an ordinary string with no
// normalization anywhere (config.go:47), Reference() hands it back verbatim
// (config.go:87-92), and the model-name pass of GetModelForAgent matches it
// with plain == — so a spaced name is legal end to end and must never be
// trimmed, folded, or stripped on the way through an upsert.
func TestUpsertModel_SpacedNameRoundTrip(t *testing.T) {
	const model = "Qwen3.8 Flash Next"
	setting := ModelSetting{URL: "http://127.0.0.1:8080/v1", Key: "gufo-key", Model: model}

	cfg := &Config{}
	before := mustMarshalConfig(t, cfg)

	staged, got := UpsertModel(cfg, setting)

	if after := mustMarshalConfig(t, cfg); after != before {
		t.Fatalf("input config mutated:\n before: %s\n after:  %s", before, after)
	}
	if len(staged.Models) != 1 {
		t.Fatalf("len(Models) = %d, want exactly 1: %#v", len(staged.Models), staged.Models)
	}
	if got.ID != "" {
		t.Errorf("new entry ID = %q, want empty: a free name needs no id, spaces and all", got.ID)
	}
	// Byte-for-byte: a single collapsed or dropped space is a different model
	// to the provider, and every assertion below would still pass on a
	// name that merely LOOKS the same once printed.
	if got.Reference() != model {
		t.Errorf("Reference() = %q (%d bytes), want %q (%d bytes)",
			got.Reference(), len(got.Reference()), model, len(model))
	}
	if got.Model != model || got.URL != setting.URL || got.Key != setting.Key {
		t.Errorf("new entry = %#v, want the caller's spaced model, url and key", got)
	}
	if resolved, ok := ModelForRef(staged, model); !ok || resolved != got {
		t.Fatalf("ModelForRef(%q) = %#v, %v; want the entry just staged", model, resolved, ok)
	}

	// A re-add of the same endpoint updates in place (rule 1). This is the
	// branch a whitespace-mangling bug would break loudest: with the stored
	// model rewritten, sameEndpointEntry would miss it and every /model
	// re-pick would append another entry for the same provider.
	reloaded := staged.Clone()
	guard := mustMarshalConfig(t, reloaded)

	staged, again := UpsertModel(reloaded, setting)

	if after := mustMarshalConfig(t, reloaded); after != guard {
		t.Fatalf("input config mutated:\n before: %s\n after:  %s", guard, after)
	}
	if len(staged.Models) != 1 {
		t.Fatalf("len(Models) = %d, want 1: a spaced name must match its own entry, not append a second: %#v",
			len(staged.Models), staged.Models)
	}
	if staged.Models[0] != again || again.Reference() != model {
		t.Fatalf("re-add landed on %#v at Models[0] = %#v; want the same spaced entry in place", again, staged.Models[0])
	}

	// Routing is the payoff, and it needs a real config rather than a
	// resolver call: GetModelForAgent returns nil unless cfg, AgentModels AND
	// Models are all non-nil (config.go:1270-1272), so the spaced reference is
	// only useful once it survives into agent_models too.
	staged.AgentModels = map[string]string{"orchestrator": model}
	if routed, ok := staged.GetModelForAgent("orchestrator"); !ok || routed != again {
		t.Fatalf(`GetModelForAgent("orchestrator") = %#v, %v; want the spaced entry`, routed, ok)
	}
}

// TestUpsertModel_SpacedNameCollisionAllocatesSuffixedID runs the same
// collision policy as TestUpsertModel_DifferentURLAllocatesSuffixedID onto a
// spaced name, because that policy builds an ID out of the name itself:
// freeModelID appends "-2" to the raw Reference(), so the id it allocates
// CONTAINS A SPACE. That is unusual — ids elsewhere in config.json look like
// slugs — but it is entirely legal JSON (a JSON string is any Unicode
// sequence, spaces carry no structure) and fully resolvable, since
// ModelForRef/GetModelForAgent compare ids with == like any other value. The
// point of pinning the literal is that the allocator must NOT quietly
// whitespace-mangle the id to make it look conventional: a "Qwen3.8FlashNext-2"
// would be a reference the user cannot read off their provider's model list.
func TestUpsertModel_SpacedNameCollisionAllocatesSuffixedID(t *testing.T) {
	const model = "Qwen3.8 Flash Next"
	const suffixed = "Qwen3.8 Flash Next-2"
	const providerA = "http://127.0.0.1:8080/v1"
	const providerB = "http://127.0.0.1:8081/v1"

	cfg := &Config{Models: []ModelSetting{{URL: providerA, Key: "ka", Model: model}}}
	before := mustMarshalConfig(t, cfg)

	staged, got := UpsertModel(cfg, ModelSetting{URL: providerB, Key: "kb", Model: model})

	if after := mustMarshalConfig(t, cfg); after != before {
		t.Fatalf("input config mutated:\n before: %s\n after:  %s", before, after)
	}
	if got.ID != suffixed {
		t.Fatalf("allocated id = %q, want %q (entry %#v)", got.ID, suffixed, got)
	}
	if got.Reference() != suffixed {
		t.Fatalf("Reference() = %q, want the spaced id %q", got.Reference(), suffixed)
	}
	if len(staged.Models) != 2 {
		t.Fatalf("len(Models) = %d, want 2: %#v", len(staged.Models), staged.Models)
	}

	// BOTH entries stay resolvable, by different doors: the newcomer by its
	// suffixed id, the incumbent by its bare spaced name. This is the whole
	// reason rule 2 exists — were the newcomer left with ID == "" both would
	// answer "Qwen3.8 Flash Next" and agent_models would silently pick
	// whichever entry came first.
	for ref, wantURL := range map[string]string{model: providerA, suffixed: providerB} {
		resolved, ok := ModelForRef(staged, ref)
		if !ok || resolved.URL != wantURL {
			t.Fatalf("ModelForRef(%q) = %#v, %v; want the entry on %s", ref, resolved, ok, wantURL)
		}
		if resolved.Reference() != ref {
			t.Fatalf("ModelForRef(%q) returned the entry answering %q", ref, resolved.Reference())
		}
	}

	// And through the agent door, where the two spellings route two roles to
	// two different providers.
	staged.AgentModels = map[string]string{"orchestrator": model, "coder": suffixed}
	for role, wantURL := range map[string]string{"orchestrator": providerA, "coder": providerB} {
		if routed, ok := staged.GetModelForAgent(role); !ok || routed.URL != wantURL {
			t.Fatalf("GetModelForAgent(%q) = %#v, %v; want the entry on %s", role, routed, ok, wantURL)
		}
	}
}

// TestSaveConfig_KeepsSpacedModelValueByteIdentical is the half staging cannot
// show: an upsert can preserve a spaced name in memory and the WRITER can
// still lose it, and a spaced value is exactly what a sanitizer-with-a-bug or
// a hand-rolled writer is tempted to trim. So this goes through the real path
// — SaveConfig's MarshalIndent onto disk — and asserts against the FILE BYTES,
// not against a decoded Config: decoding cannot tell "Qwen3.8 Flash Next" from
// a value that was stripped and re-added, and only the raw text proves the
// user's provider-reported name is what a second reader of config.json sees.
// The strict models[] walk is asserted alongside it because that walk gates
// LoadConfig (config.go:591): if it rejected a spaced VALUE, every config
// carrying one would become Degraded and refuse to save at all.
func TestSaveConfig_KeepsSpacedModelValueByteIdentical(t *testing.T) {
	const model = "Qwen3.8 Flash Next"
	setUserConfigEnv(t, t.TempDir())

	staged, created := UpsertModel(&Config{}, ModelSetting{URL: "http://127.0.0.1:8080/v1", Key: "gufo-key", Model: model})
	if created.Reference() != model {
		t.Fatalf("staged %#v, want reference %q before the writer is even reached", created, model)
	}

	path := lateConfigPath(t)
	rawFirst, first := savedRawConfig(t, staged)

	// MarshalIndent renders "key": value, so the needle below is the exact
	// byte sequence the file holds — an assertion on the value, not on a
	// substring that would also match "Qwen3.8 Flash Next-2".
	if want := `"model": "Qwen3.8 Flash Next"`; !strings.Contains(string(first), want) {
		t.Fatalf("the saved file does not hold %s:\n%s", want, first)
	}
	if stripped := `"Qwen3.8FlashNext"`; strings.Contains(string(first), stripped) {
		t.Fatalf("the writer produced the whitespace-stripped name %s:\n%s", stripped, first)
	}

	// The walk is key-only (models_entry_keys.go:186-197 validates key names
	// and skips every value), so a spaced value is none of its business.
	if err := ValidateModelsEntryKeysAt(path); err != nil {
		t.Fatalf("ValidateModelsEntryKeysAt(%s) = %v; the strict models[] walk must not reject a spaced VALUE:\n%s",
			path, err, first)
	}
	if _, err := parseForModelsWalk(t, path, string(first)); err != nil {
		t.Fatalf("the typed decode plus walk rejected the saved spaced entry (%v):\n%s", err, first)
	}

	// Load -> save must be a fixed point for the spaced value: LoadConfig
	// materialises defaults (enabled_tools and friends), so the surrounding
	// document legitimately differs; models[] must not move by one byte.
	loaded, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if len(loaded.Models) != 1 || loaded.Models[0] != created {
		t.Fatalf("loaded models[] = %#v, want exactly %#v", loaded.Models, created)
	}
	rawAfter, second := savedRawConfig(t, loaded)
	if string(rawFirst["models"]) != string(rawAfter["models"]) {
		t.Fatalf("a load->save cycle rewrote models[]:\n before: %s\n after:  %s", rawFirst["models"], rawAfter["models"])
	}
	if want := `"model": "Qwen3.8 Flash Next"`; !strings.Contains(string(second), want) {
		t.Fatalf("the re-saved file lost %s:\n%s", want, second)
	}
}
