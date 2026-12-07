package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"late/internal/configenv"
	"late/internal/pathutil"
)

// Tests for ResolveSaveTarget and SaveRuntimeSettings: the environment-aware
// save-target resolver that decides WHERE a save lands (and whether it is
// allowed to land at all) before a single byte is written.
//
// The fixtures mirror cmd/late/bootstrap_provenance_test.go: environments are
// built with configenv.DetectAt against temp-dir fixtures rather than by
// hand-filling Environment fields, so the detection path — including the
// writability probe the resolver's verdict rests on — is exercised.
//
// The suite runs as ROOT, where chmod cannot make anything unwritable
// (configenv's pathWritable deliberately ignores the write bit for euid 0,
// and the kernel ignores the mode bits for root). The "not writable" fixtures
// therefore put a regular FILE in the way of the path that must fail, the
// same workaround compaction_plan_test.go and bootstrap_provenance_test.go
// use.

// saveTargetNoLauncher is an environment lookup with nothing set: a plain run
// with no launcher involvement.
func saveTargetNoLauncher(string) (string, bool) { return "", false }

// saveTargetStagingMarker returns a launcher staging-marker path for a fixture
// that must NOT see one: a path under the fixture root that is never created.
// ("" cannot be used, because DetectAt reads "" as "use the default".)
func saveTargetStagingMarker(root string) string {
	return filepath.Join(root, "no-staging-marker", "config.json")
}

// saveTargetWriteFile writes content to path, creating parent directories.
func saveTargetWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// saveTargetConfigDir makes a writable config directory holding a config.json:
// the ordinary host case `late` loads.
func saveTargetConfigDir(t *testing.T, root string) string {
	t.Helper()
	configDir := filepath.Join(root, "home", ".config", "late")
	saveTargetWriteFile(t, filepath.Join(configDir, "config.json"), "{\"model\":\"host\"}\n")
	return configDir
}

// saveTargetWorkspace makes the workspace directory, optionally pinning a
// project config inside it (the file a throwaway-environment save should go
// to).
func saveTargetWorkspace(t *testing.T, root string, withProject bool) string {
	t.Helper()
	workspace := filepath.Join(root, "workspace")
	if withProject {
		saveTargetWriteFile(t, filepath.Join(workspace, ".late", "podman-config.json"), "{\"model\":\"project\"}\n")
	}
	return workspace
}

// ephemeralCopyEnv is a late-podman run in copy mode: the staging marker
// exists (authoritative for EphemeralCopy even though the config dir is
// writable) and the workspace pins the project file a write should go to.
func ephemeralCopyEnv(t *testing.T, workspaceRoot string) configenv.Environment {
	t.Helper()
	root := t.TempDir()
	configDir := saveTargetConfigDir(t, root)
	staged := filepath.Join(root, "late-podman", "config.json")
	saveTargetWriteFile(t, staged, "{\"model\":\"staged\"}\n")
	env := configenv.DetectAt(configDir, staged, workspaceRoot, saveTargetNoLauncher, workspaceRoot)
	if env.Durability != configenv.EphemeralCopy {
		t.Fatalf("fixture durability = %q, want %q", env.Durability, configenv.EphemeralCopy)
	}
	return env
}

// assertNothingAt verifies path does not exist: the "nothing was written"
// half of a refusal case. Any stat failure counts as "not there" — including
// ENOTDIR, which is exactly what the root-friendly "a file blocks the parent"
// fixture produces (a path under a regular file cannot exist for any uid).
func assertNothingAt(t *testing.T, path string) {
	t.Helper()
	if info, err := os.Stat(path); err == nil {
		t.Fatalf("the refusal created %s (%d bytes, mode %v)", path, info.Size(), info.Mode())
	}
}

// TestResolveSaveTarget covers the agreed rule table, one subtest per row.
func TestResolveSaveTarget(t *testing.T) {
	t.Run("a zero-valued environment falls back to the default destination", func(t *testing.T) {
		// Detection never ran: the honest answer is the default SaveConfig
		// destination, not a refusal and not the empty string.
		setUserConfigEnv(t, t.TempDir())
		lateDir, err := pathutil.LateConfigDir()
		if err != nil {
			t.Fatal(err)
		}

		target, err := ResolveSaveTarget(configenv.Environment{})
		if err != nil {
			t.Fatalf("ResolveSaveTarget(zero) error = %v", err)
		}
		if want := filepath.Join(lateDir, "config.json"); target.Path != want {
			t.Errorf("Path = %q, want %q", target.Path, want)
		}
		if target.Layer != configenv.LayerUser {
			t.Errorf("Layer = %q, want %q", target.Layer, configenv.LayerUser)
		}
		if target.Durability != configenv.DurableHome {
			t.Errorf("Durability = %q, want %q", target.Durability, configenv.DurableHome)
		}
		if target.Warning != "" {
			t.Errorf("Warning = %q, want empty for the unknown-provenance fallback", target.Warning)
		}
	})

	t.Run("a durable environment writes the loaded file", func(t *testing.T) {
		env := configenv.Environment{
			LoadedPath: filepath.Join(t.TempDir(), "config.json"),
			Durability: configenv.DurableHome,
		}

		target, err := ResolveSaveTarget(env)
		if err != nil {
			t.Fatalf("ResolveSaveTarget() error = %v", err)
		}
		if target.Path != env.LoadedPath {
			t.Errorf("Path = %q, want the loaded path %q", target.Path, env.LoadedPath)
		}
		if target.Layer != configenv.LayerUser {
			t.Errorf("Layer = %q, want %q", target.Layer, configenv.LayerUser)
		}
		if target.Durability != configenv.DurableHome {
			t.Errorf("Durability = %q, want %q", target.Durability, configenv.DurableHome)
		}
	})

	t.Run("a container copy saves to the writable project file", func(t *testing.T) {
		root := t.TempDir()
		env := ephemeralCopyEnv(t, saveTargetWorkspace(t, root, true))

		target, err := ResolveSaveTarget(env)
		if err != nil {
			t.Fatalf("ResolveSaveTarget() error = %v, want the durable project destination", err)
		}
		if target.Path != env.ProjectPath {
			t.Errorf("Path = %q, want the project path %q", target.Path, env.ProjectPath)
		}
		if target.Layer != configenv.LayerProject {
			t.Errorf("Layer = %q, want %q", target.Layer, configenv.LayerProject)
		}
		if target.Warning != "" {
			t.Errorf("Warning = %q, want empty without an explicit override", target.Warning)
		}
	})

	t.Run("a container copy with an unwritable project layer is refused", func(t *testing.T) {
		// chmod cannot arrange this under root: a regular FILE sits at the
		// workspace root, so <workspace>/.late/podman-config.json can neither
		// exist nor be created for any uid.
		root := t.TempDir()
		blocked := filepath.Join(root, "blocker")
		saveTargetWriteFile(t, blocked, "not a directory\n")
		env := ephemeralCopyEnv(t, blocked)

		_, err := ResolveSaveTarget(env)
		if err == nil {
			t.Fatal("ResolveSaveTarget() error = nil, want the not-persistent refusal")
		}
		if !errors.Is(err, ErrConfigNotPersistable) {
			t.Errorf("errors.Is(err, ErrConfigNotPersistable) = false, err = %v", err)
		}
		var notPersistable *NotPersistableError
		if !errors.As(err, &notPersistable) {
			t.Fatalf("error %T (%v) is not a *NotPersistableError", err, err)
		}
		if notPersistable.Durability != configenv.EphemeralCopy {
			t.Errorf("NotPersistableError.Durability = %q, want %q", notPersistable.Durability, configenv.EphemeralCopy)
		}

		// The refusal must have left the filesystem exactly as it found it.
		assertNothingAt(t, env.ProjectPath)
		loaded := filepath.Join(env.ConfigDir, "config.json")
		data, err := os.ReadFile(loaded)
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != "{\"model\":\"host\"}\n" {
			t.Errorf("the refusal modified the loaded config: %q", data)
		}
		assertNoTempFiles(t, env.ConfigDir)
	})

	t.Run("a read-only mount with an unwritable project layer is refused", func(t *testing.T) {
		// Same root workaround twice over: a regular FILE blocks the config
		// directory (making it read-only for every uid) AND a second regular
		// FILE blocks the project layer, so there is nowhere durable to go.
		root := t.TempDir()
		cfgBlocker := filepath.Join(root, "cfg-blocker")
		saveTargetWriteFile(t, cfgBlocker, "not a directory\n")
		wsBlocker := filepath.Join(root, "ws-blocker")
		saveTargetWriteFile(t, wsBlocker, "not a directory\n")

		configDir := filepath.Join(cfgBlocker, ".config", "late")
		env := configenv.DetectAt(configDir, saveTargetStagingMarker(root), wsBlocker, saveTargetNoLauncher, wsBlocker)
		if env.Durability != configenv.ReadOnlyMount {
			t.Fatalf("fixture durability = %q, want %q", env.Durability, configenv.ReadOnlyMount)
		}

		_, err := ResolveSaveTarget(env)
		if err == nil {
			t.Fatal("ResolveSaveTarget() error = nil, want the not-persistent refusal")
		}
		if !errors.Is(err, ErrConfigNotPersistable) {
			t.Errorf("errors.Is(err, ErrConfigNotPersistable) = false, err = %v", err)
		}
		var notPersistable *NotPersistableError
		if !errors.As(err, &notPersistable) {
			t.Fatalf("error %T (%v) is not a *NotPersistableError", err, err)
		}
		if notPersistable.Durability != configenv.ReadOnlyMount {
			t.Errorf("NotPersistableError.Durability = %q, want %q", notPersistable.Durability, configenv.ReadOnlyMount)
		}

		// Nothing may have been created on the way to the refusal.
		assertNothingAt(t, env.ProjectPath)
	})

	t.Run("an explicit override still writes, but warns", func(t *testing.T) {
		setUserConfigEnv(t, t.TempDir())
		root := t.TempDir()
		env := ephemeralCopyEnv(t, saveTargetWorkspace(t, root, true))
		// Re-detect with the launcher declaring an explicit override; the
		// origin constant is unexported in configenv, so the lookup supplies
		// its literal spelling.
		lookup := func(key string) (string, bool) {
			if key == "LATE_PODMAN_CONFIG_ORIGIN" {
				return "override", true
			}
			return "", false
		}
		staged := filepath.Join(root, "late-podman", "config.json")
		saveTargetWriteFile(t, staged, "{\"model\":\"staged\"}\n")
		env = configenv.DetectAt(env.ConfigDir, staged, env.Workspace, lookup, env.Workspace)
		if env.LauncherOrigin != "override" {
			t.Fatalf("fixture LauncherOrigin = %q, want %q", env.LauncherOrigin, "override")
		}

		target, err := ResolveSaveTarget(env)
		if err != nil {
			t.Fatalf("ResolveSaveTarget() error = %v, want the write to be allowed", err)
		}
		if target.Path != env.ProjectPath {
			t.Errorf("Path = %q, want the project path %q", target.Path, env.ProjectPath)
		}
		if target.Layer != configenv.LayerProject {
			t.Errorf("Layer = %q, want %q", target.Layer, configenv.LayerProject)
		}
		if target.Warning == "" {
			t.Error("Warning is empty; the override case must qualify the write")
		}
		if !strings.Contains(target.Warning, "override") {
			t.Errorf("Warning = %q, want it to mention the override", target.Warning)
		}

		// And the write itself succeeds: the settings persist for the runs
		// that do NOT use the override.
		cfg := &Config{OpenAIModel: "override-run"}
		saved, err := SaveRuntimeSettings(cfg, env)
		if err != nil {
			t.Fatalf("SaveRuntimeSettings() error = %v, want the write to succeed", err)
		}
		if saved.Path != target.Path {
			t.Errorf("saved to %q, want the resolved target %q", saved.Path, target.Path)
		}
		data, err := os.ReadFile(target.Path)
		if err != nil {
			t.Fatal(err)
		}
		var loaded Config
		if err := json.Unmarshal(data, &loaded); err != nil {
			t.Fatalf("saved file is not valid JSON: %v\n%s", err, data)
		}
		if loaded.OpenAIModel != "override-run" {
			t.Errorf("saved OpenAIModel = %q, want %q", loaded.OpenAIModel, "override-run")
		}
	})
}

// TestSaveRuntimeSettings covers the guards that run before any path is
// resolved: a nil or degraded config is refused and nothing is written,
// whatever the environment says.
func TestSaveRuntimeSettings(t *testing.T) {
	durableEnv := func(t *testing.T) configenv.Environment {
		t.Helper()
		return configenv.Environment{
			LoadedPath: filepath.Join(t.TempDir(), "config.json"),
			Durability: configenv.DurableHome,
		}
	}

	t.Run("a durable environment writes and reports the target", func(t *testing.T) {
		setUserConfigEnv(t, t.TempDir())
		env := durableEnv(t)

		target, err := SaveRuntimeSettings(&Config{OpenAIModel: "host-run"}, env)
		if err != nil {
			t.Fatalf("SaveRuntimeSettings() error = %v", err)
		}
		if target.Path != env.LoadedPath {
			t.Errorf("target.Path = %q, want the loaded path %q", target.Path, env.LoadedPath)
		}
		data, err := os.ReadFile(env.LoadedPath)
		if err != nil {
			t.Fatal(err)
		}
		var loaded Config
		if err := json.Unmarshal(data, &loaded); err != nil {
			t.Fatalf("saved config is not valid JSON: %v\n%s", err, data)
		}
		if loaded.OpenAIModel != "host-run" {
			t.Errorf("saved OpenAIModel = %q, want %q", loaded.OpenAIModel, "host-run")
		}
	})

	t.Run("a nil config is refused before anything is written", func(t *testing.T) {
		setUserConfigEnv(t, t.TempDir())
		env := durableEnv(t)

		target, err := SaveRuntimeSettings(nil, env)
		if err == nil {
			t.Fatal("SaveRuntimeSettings(nil) error = nil, want the saveGuard refusal")
		}
		if !strings.Contains(err.Error(), "refusing to save config") {
			t.Errorf("error = %q, want it to carry the saveGuard refusal", err.Error())
		}
		if target != (SaveTarget{}) {
			t.Errorf("target = %+v, want the zero SaveTarget on refusal", target)
		}
		assertNothingAt(t, env.LoadedPath)
	})

	t.Run("a degraded config is refused and nothing is written", func(t *testing.T) {
		setUserConfigEnv(t, t.TempDir())
		env := durableEnv(t)

		_, err := SaveRuntimeSettings(&Config{Degraded: true}, env)
		if err == nil {
			t.Fatal("SaveRuntimeSettings(degraded) error = nil, want the saveGuard refusal")
		}
		if !strings.Contains(err.Error(), "refusing to save config") {
			t.Errorf("error = %q, want it to mention refusing to save config", err.Error())
		}
		assertNothingAt(t, env.LoadedPath)
	})
}
