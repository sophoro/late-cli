package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Tests for SaveConfigTo: the explicit-path writer behind SaveConfig.
//
// Two separate concerns are covered here:
//
//  1. the path parameter — SaveConfigTo writes an arbitrary file, atomically,
//     with the same no-leftover-temp-file guarantee SaveConfig has, and never
//     touches the default config.json;
//  2. the deliberately different permissions policy for a non-default path
//     (see the comment on SaveConfigTo): the parent is created 0700 only when
//     missing, an existing directory's mode is never rewritten, and the file
//     itself is still forced to 0600 because it can hold model API keys.
//
// Permission-mode assertions are skipped on Windows (the suite's existing
// convention: config_test.go skips mode comparisons there). Running as root
// does NOT need a skip: these tests only read mode bits back with os.Stat and
// never rely on a permission denial, and chmod/MkdirAll behave the same for
// root — the whole point of the existing-parent test is that SaveConfigTo
// performs no chmod at all, which is observable regardless of who runs it.

// assertFilePerm checks the mode of path (no-op on Windows).
func assertFilePerm(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat(%s) error = %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s permissions = %o, want %o", path, got, want)
	}
}

// assertNoTempFiles pins the atomicity guarantee for a directory: a completed
// or failed save leaves no *.tmp behind.
func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s) error = %v", dir, err)
	}
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) == ".tmp" {
			t.Fatalf("temporary config was not cleaned up: %s", filepath.Join(dir, entry.Name()))
		}
	}
}

// TestSaveConfigToWritesArbitraryPath is the core of the path parameter: the
// bytes land at the requested path, they are valid JSON that decodes back into
// a Config, and late's own config.json is not created or modified on the way.
func TestSaveConfigToWritesArbitraryPath(t *testing.T) {
	setUserConfigEnv(t, t.TempDir())
	defaultPath := lateConfigPath(t)

	target := filepath.Join(t.TempDir(), "podman-config.json")
	cfg := &Config{OpenAIModel: "podman-model", Theme: "gruvbox"}
	if err := SaveConfigTo(cfg, target); err != nil {
		t.Fatalf("SaveConfigTo() error = %v", err)
	}

	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", target, err)
	}
	var loaded Config
	if err := json.Unmarshal(data, &loaded); err != nil {
		t.Fatalf("saved file is not valid JSON: %v\n%s", err, data)
	}
	if loaded.OpenAIModel != "podman-model" || loaded.Theme != "gruvbox" {
		t.Fatalf("saved config = %+v, want the written model and theme", loaded)
	}

	// The default config must be untouched — and since nothing loaded or
	// saved it in this test's isolated config root, "untouched" means
	// "still nonexistent": SaveConfigTo must not materialise ~/.config/late.
	if _, err := os.Stat(defaultPath); !os.IsNotExist(err) {
		t.Fatalf("SaveConfigTo() created the default config %s (stat err = %v)", defaultPath, err)
	}
}

// TestSaveConfigToCreatesMissingParent pins the create-only half of the
// non-default permissions policy: a missing parent chain is created 0700 and
// the file lands 0600.
func TestSaveConfigToCreatesMissingParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission bits are not reliably comparable on Windows")
	}
	setUserConfigEnv(t, t.TempDir())

	workspace := t.TempDir()
	target := filepath.Join(workspace, ".late", "nested", "podman-config.json")

	if err := SaveConfigTo(&Config{OpenAIModel: "m"}, target); err != nil {
		t.Fatalf("SaveConfigTo() error = %v", err)
	}

	for _, dir := range []string{filepath.Join(workspace, ".late"), filepath.Join(workspace, ".late", "nested")} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("Stat(%s) error = %v", dir, err)
		}
		if !info.IsDir() {
			t.Fatalf("%s is not a directory", dir)
		}
		if got := info.Mode().Perm(); got != 0o700 {
			t.Fatalf("created directory %s permissions = %o, want %o", dir, got, 0o700)
		}
	}
	// Model API keys live in these files: 0600 is not optional.
	assertFilePerm(t, target, 0o600)
}

// TestSaveConfigToKeepsExistingParentMode is the half that protects a
// repository: the parent already exists with the user's own 0755, so the save
// must create nothing, chmod nothing, and leave that mode exactly as it was.
// (Observable as root too — the assertion reads the mode back; a chmod would
// change it whether or not root could bypass the bits afterwards.)
func TestSaveConfigToKeepsExistingParentMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission bits are not reliably comparable on Windows")
	}
	setUserConfigEnv(t, t.TempDir())

	dir := filepath.Join(t.TempDir(), ".late")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}

	// Pre-create the target too: an existing file's mode must not survive
	// either (the content can hold API keys), unlike the directory's.
	target := filepath.Join(dir, "podman-config.json")
	if err := os.WriteFile(target, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := SaveConfigTo(&Config{OpenAIModel: "m"}, target); err != nil {
		t.Fatalf("SaveConfigTo() error = %v", err)
	}

	after, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := after.Mode().Perm(), before.Mode().Perm(); got != want {
		t.Fatalf("existing parent directory mode changed from %o to %o; SaveConfigTo must never chmod a directory it did not create", want, got)
	}
	if got := after.Mode().Perm(); got != 0o755 {
		t.Fatalf("parent directory permissions = %o, want the user's 755", got)
	}
	assertFilePerm(t, target, 0o600)
}

// TestSaveConfigToRefusesDegradedConfig covers the non-default path of the
// Degraded guard: the same refusal that protects ~/.config/late/config.json
// must protect a project config written into a working tree.
func TestSaveConfigToRefusesDegradedConfig(t *testing.T) {
	setUserConfigEnv(t, t.TempDir())

	target := filepath.Join(t.TempDir(), "podman-config.json")
	content := `{"enabled_tools":{"bash":true},"openai_model":"hand-edited"}`
	if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &Config{Degraded: true}
	err := SaveConfigTo(cfg, target)
	if err == nil {
		t.Fatal("SaveConfigTo() expected a refusal for a degraded config, got nil")
	}
	if !strings.Contains(err.Error(), "refusing to save config") {
		t.Fatalf("SaveConfigTo() error = %q, want it to mention refusing to save", err.Error())
	}

	after, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != content {
		t.Fatalf("SaveConfigTo() modified a degraded config's target:\nafter: %s", after)
	}
	assertNoTempFiles(t, filepath.Dir(target))
}

// TestSaveConfigToRefusesNilConfig pins the nil guard: json.MarshalIndent(nil)
// writes the literal "null", which would replace a real config file with one
// LoadConfig rejects. A nil config is a caller bug and must error instead.
func TestSaveConfigToRefusesNilConfig(t *testing.T) {
	setUserConfigEnv(t, t.TempDir())

	t.Run("existing target keeps its bytes", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "podman-config.json")
		content := `{"openai_model":"must-survive"}`
		if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := SaveConfigTo(nil, target); err == nil {
			t.Fatal("SaveConfigTo(nil) error = nil, want a refusal")
		}
		after, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != content {
			t.Fatalf("SaveConfigTo(nil) overwrote the target with %q", after)
		}
	})

	t.Run("missing target is not created", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), ".late", "podman-config.json")
		if err := SaveConfigTo(nil, target); err == nil {
			t.Fatal("SaveConfigTo(nil) error = nil, want a refusal")
		}
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Fatalf("SaveConfigTo(nil) created %s (stat err = %v)", target, err)
		}
	})
}

// TestSaveConfigNilIsRefused pins the same guard on the default-path wrapper:
// a nil config must never reach the writer.
func TestSaveConfigNilIsRefused(t *testing.T) {
	setUserConfigEnv(t, t.TempDir())
	defaultPath := lateConfigPath(t)

	if err := SaveConfig(nil); err == nil {
		t.Fatal("SaveConfig(nil) error = nil, want a refusal")
	}
	if _, err := os.Stat(defaultPath); !os.IsNotExist(err) {
		t.Fatalf("SaveConfig(nil) created %s (stat err = %v)", defaultPath, err)
	}
}

// TestSaveConfigToLeavesNoTempFile pins the atomicity guarantee for the new
// path: exactly one file in the directory afterwards, the target, and no
// .config-*.json.tmp debris.
func TestSaveConfigToLeavesNoTempFile(t *testing.T) {
	setUserConfigEnv(t, t.TempDir())

	dir := filepath.Join(t.TempDir(), ".late")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "podman-config.json")

	for _, model := range []string{"first", "second"} {
		if err := SaveConfigTo(&Config{OpenAIModel: model}, target); err != nil {
			t.Fatalf("SaveConfigTo(%s) error = %v", model, err)
		}
		assertNoTempFiles(t, dir)

		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != filepath.Base(target) {
			t.Fatalf("directory contents after saving %q = %v, want only %s", model, entryNames(entries), filepath.Base(target))
		}

		data, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		var loaded Config
		if err := json.Unmarshal(data, &loaded); err != nil {
			t.Fatalf("saved file is not valid JSON: %v\n%s", err, data)
		}
		if loaded.OpenAIModel != model {
			t.Fatalf("saved OpenAIModel = %q, want %q", loaded.OpenAIModel, model)
		}
	}
}

// TestSaveConfigToDefaultPathMatchesSaveConfig pins that an explicit
// LateConfigDir()/config.json goes through SaveConfig's hardening policy
// rather than the relaxed project policy: the world-readable config directory
// is tightened to 0700 exactly as SaveConfig always did.
func TestSaveConfigToDefaultPathMatchesSaveConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission bits are not reliably comparable on Windows")
	}
	setUserConfigEnv(t, t.TempDir())
	defaultPath := lateConfigPath(t)

	if err := os.MkdirAll(filepath.Dir(defaultPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(defaultPath, []byte(`{"openai_model":"seed"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := SaveConfigTo(&Config{OpenAIModel: "hardened"}, defaultPath); err != nil {
		t.Fatalf("SaveConfigTo(default) error = %v", err)
	}
	assertFilePerm(t, filepath.Dir(defaultPath), 0o700)
	assertFilePerm(t, defaultPath, 0o600)

	var loaded Config
	data, err := os.ReadFile(defaultPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &loaded); err != nil {
		t.Fatalf("saved default config is not valid JSON: %v\n%s", err, data)
	}
	if loaded.OpenAIModel != "hardened" {
		t.Fatalf("saved OpenAIModel = %q, want hardened", loaded.OpenAIModel)
	}
}

// TestLoadConfigModelsEntryKeyDegrades closes the Degraded hole on the
// models[] key walk. It belongs to the same guard as
// TestLoadConfig_DegradationGuard: an unknown key inside a models[] entry
// means the user's model settings were NOT loaded, so the returned config is
// a fallback default and must be flagged as such — otherwise main.go only
// warns, and the next runtime toggle (/infobar, /model, a theme apply) calls
// SaveConfig, which would happily overwrite their hand-edited file with
// defaults.
func TestLoadConfigModelsEntryKeyDegrades(t *testing.T) {
	configRoot := t.TempDir()
	setUserConfigEnv(t, configRoot)
	configPath := lateConfigPath(t)

	if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
		t.Fatal(err)
	}
	content := `{"models": [{"id": "a", "url": "http://a:8080", "key": "sk-secret", "model": "ma", "jev-autocompact_percent": 55}]}`
	if err := os.WriteFile(configPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	before, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig()
	if err == nil {
		t.Fatalf("LoadConfig() = %+v, nil, want the unknown models-entry-key error", cfg)
	}
	if cfg == nil {
		t.Fatal("LoadConfig() returned no fallback config alongside the error")
	}
	if !cfg.Degraded {
		t.Fatal("cfg.Degraded = false, want true: the models[] entry was rejected, so this is a fallback default")
	}
	// The located did-you-mean error must survive verbatim, naming the file
	// the user has open in their editor.
	if !strings.Contains(err.Error(), configPath) {
		t.Fatalf("LoadConfig() error = %q, want it to name %q", err.Error(), configPath)
	}
	if !strings.Contains(err.Error(), `entry "jev-autocompact_percent" is not a valid entry key`) ||
		!strings.Contains(err.Error(), `Did you mean "jev-autocompact-percent"?`) {
		t.Fatalf("LoadConfig() error = %q, want the located did-you-mean message", err.Error())
	}

	saveErr := SaveConfig(cfg)
	if saveErr == nil {
		t.Fatal("SaveConfig() expected a refusal for the degraded fallback, got nil")
	}
	if !strings.Contains(saveErr.Error(), "refusing to save config") {
		t.Fatalf("SaveConfig() error = %q, want it to mention refusing to save", saveErr.Error())
	}

	after, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("SaveConfig() overwrote a rejected config.json:\nbefore: %s\nafter:  %s", before, after)
	}
	assertNoTempFiles(t, filepath.Dir(configPath))
}

// TestLoadConfigValidModelsEntryIsNotDegraded is the other side of that
// change: the happy path must stay happy. A config whose models[] entries use
// only known keys loads un-degraded, has no error, and still saves (including
// the per-model override, which a SaveConfig/LoadConfig round trip must keep).
func TestLoadConfigValidModelsEntryIsNotDegraded(t *testing.T) {
	configRoot := t.TempDir()
	setUserConfigEnv(t, configRoot)
	configPath := lateConfigPath(t)

	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		t.Fatal(err)
	}
	content := `{"models": [{"id": "a", "url": "http://a:8080", "key": "sk-secret", "model": "ma", "jev-autocompact-percent": 55}]}`
	if err := os.WriteFile(configPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v, want nil for a valid config", err)
	}
	if cfg.Degraded {
		t.Fatalf("cfg.Degraded = true, want false for a valid config; LoadConfig() error = %v", err)
	}
	if err := SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig() error = %v, want nil for a non-degraded config", err)
	}

	reloaded, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() after save error = %v", err)
	}
	if len(reloaded.Models) != 1 || reloaded.Models[0].ID != "a" {
		t.Fatalf("reloaded models = %+v, want the single entry to survive", reloaded.Models)
	}
	if got, ok := reloaded.Models[0].AutocompactPercentOverride(); !ok || got != 55 {
		t.Fatalf("per-model override after round trip = (%d, %v), want (55, true)", got, ok)
	}
	if reloaded.Degraded {
		t.Fatal("a saved-then-reloaded valid config must not be degraded")
	}
}

func entryNames(entries []os.DirEntry) []string {
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}
