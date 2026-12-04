package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"late/internal/configenv"
)

// These tests cover the provenance half of the startup status bar: the one line
// a user gets before backend discovery replaces it, which must say so ONLY when
// the config file in force cannot durably keep what the TUI would write to it —
// for a healthy config the function's answer is the empty string, and main()
// paints "Starting...".
//
// Environments are built with configenv.DetectAt against temp-dir fixtures
// rather than by hand-filling Environment fields, so the detection path —
// including its writability probe, the very thing the message is a verdict on —
// is exercised. Each fixture re-checks the durability/shadowing flag it exists
// to produce: a fixture that silently degraded to "durable" would turn the
// message assertions into assertions about nothing.

// bootstrapLauncherWorkspace is the variable the late-podman launcher forwards.
// configenv does not export the name; it must match internal/configenv's
// envWorkspace, and it is the only launcher evidence the fixtures need.
const bootstrapLauncherWorkspace = "LATE_PODMAN_WORKSPACE"

// bootstrapNoLauncher is an environment lookup with nothing set: a plain host
// run with no launcher involvement.
func bootstrapNoLauncher(string) (string, bool) { return "", false }

// bootstrapStagingMarker returns the launcher's staging marker path for a
// fixture that must NOT see one: a path under the fixture root that is never
// created. ("" cannot be used, because DetectAt reads "" as "use the default".)
func bootstrapStagingMarker(root string) string {
	return filepath.Join(root, "no-staging-marker", "config.json")
}

// bootstrapConfigDir makes a writable config directory holding a config.json,
// i.e. the ordinary host case `late` loads.
func bootstrapConfigDir(t *testing.T, root string) string {
	t.Helper()
	configDir := filepath.Join(root, "home", ".config", "late")
	writeConfigFile(t, filepath.Join(configDir, "config.json"), "{\"model\":\"gpt\"}\n")
	return configDir
}

// bootstrapWorkspace makes the workspace directory, optionally pinning a
// project config inside it.
func bootstrapWorkspace(t *testing.T, root string, withProject bool) string {
	t.Helper()
	workspace := filepath.Join(root, "workspace")
	if withProject {
		writeConfigFile(t, filepath.Join(workspace, ".late", "podman-config.json"), "{\"model\":\"project\"}\n")
		return workspace
	}
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatalf("MkdirAll(%s): %v", workspace, err)
	}
	return workspace
}

// durableBootstrapEnv is a plain host run: writable config dir, no launcher
// staging marker, no project file.
func durableBootstrapEnv(t *testing.T) configenv.Environment {
	t.Helper()
	root := t.TempDir()
	configDir := bootstrapConfigDir(t, root)
	workspace := bootstrapWorkspace(t, root, false)
	env := configenv.DetectAt(configDir, bootstrapStagingMarker(root), workspace, bootstrapNoLauncher, workspace)
	if env.Durability != configenv.DurableHome {
		t.Fatalf("fixture durability = %s, want %s", env.Durability, configenv.DurableHome)
	}
	if env.ProjectShadowing {
		t.Fatalf("fixture must not report project shadowing: %+v", env)
	}
	return env
}

// ephemeralCopyBootstrapEnv is a late-podman run in copy mode: the staging
// marker exists (authoritative for EphemeralCopy even though the config dir is
// writable) and the workspace pins the project file that a write should go to.
func ephemeralCopyBootstrapEnv(t *testing.T) configenv.Environment {
	t.Helper()
	root := t.TempDir()
	configDir := bootstrapConfigDir(t, root)
	workspace := bootstrapWorkspace(t, root, true)
	writeConfigFile(t, filepath.Join(root, "late-podman", "config.json"), "{\"model\":\"staged\"}\n")
	env := configenv.DetectAt(configDir, filepath.Join(root, "late-podman", "config.json"), workspace, bootstrapNoLauncher, workspace)
	if env.Durability != configenv.EphemeralCopy {
		t.Fatalf("fixture durability = %s, want %s", env.Durability, configenv.EphemeralCopy)
	}
	return env
}

// ephemeralCopyNowhereBootstrapEnv is the same throwaway copy in a workspace
// where the project path can neither exist nor be created — a regular FILE sits
// at the workspace root — so the line must fall back to sending the user to the
// host instead of naming a path that cannot be written.
func ephemeralCopyNowhereBootstrapEnv(t *testing.T) configenv.Environment {
	t.Helper()
	root := t.TempDir()
	configDir := bootstrapConfigDir(t, root)
	writeConfigFile(t, filepath.Join(root, "late-podman", "config.json"), "{\"model\":\"staged\"}\n")
	blocked := filepath.Join(root, "blocker")
	writeConfigFile(t, blocked, "not a directory\n")
	env := configenv.DetectAt(configDir, filepath.Join(root, "late-podman", "config.json"), blocked, bootstrapNoLauncher, blocked)
	if env.Durability != configenv.EphemeralCopy {
		t.Fatalf("fixture durability = %s, want %s", env.Durability, configenv.EphemeralCopy)
	}
	if env.ProjectExists {
		t.Fatalf("fixture must not report a project config: %+v", env)
	}
	if project, ok := env.Layer(configenv.LayerProject); !ok || project.Writable {
		t.Fatalf("fixture project layer must be unwritable: %+v", env.Layers)
	}
	return env
}

// readOnlyBootstrapEnv is a config directory that refuses writes. A 0o500 chmod
// cannot express that here because root bypasses the mode bits — the same reason
// internal/configenv skips its chmod fixture — so the probe is made to fail for
// every uid instead: a regular FILE occupies the config directory's parent,
// which configenv records as not writable and therefore as ReadOnlyMount.
func readOnlyBootstrapEnv(t *testing.T) configenv.Environment {
	t.Helper()
	root := t.TempDir()
	blocked := filepath.Join(root, "blocker")
	writeConfigFile(t, blocked, "not a directory\n")
	configDir := filepath.Join(blocked, ".config", "late")
	workspace := bootstrapWorkspace(t, root, false)
	env := configenv.DetectAt(configDir, bootstrapStagingMarker(root), workspace, bootstrapNoLauncher, workspace)
	if env.Durability != configenv.ReadOnlyMount {
		t.Fatalf("fixture durability = %s, want %s", env.Durability, configenv.ReadOnlyMount)
	}
	return env
}

// shadowingBootstrapEnv is a launcher run whose workspace pins its own config:
// durable, writable, and with the user file shadowed, so the only thing worth
// saying is which file this run actually reads. Launcher evidence comes from the
// injected lookup closure (the workspace variable), not from the process env.
func shadowingBootstrapEnv(t *testing.T) configenv.Environment {
	t.Helper()
	root := t.TempDir()
	configDir := bootstrapConfigDir(t, root)
	workspace := bootstrapWorkspace(t, root, true)
	lookup := func(key string) (string, bool) {
		if key == bootstrapLauncherWorkspace {
			return workspace, true
		}
		return "", false
	}
	env := configenv.DetectAt(configDir, bootstrapStagingMarker(root), workspace, lookup, workspace)
	if env.Durability != configenv.DurableHome {
		t.Fatalf("fixture durability = %s, want %s", env.Durability, configenv.DurableHome)
	}
	if !env.ProjectShadowing {
		t.Fatalf("fixture must report project shadowing: %+v", env)
	}
	return env
}

// assertBootstrapLine guards the render contract: the status bar paints ONE
// line, so no branch may emit a newline. The empty string is a LEGAL answer
// here — it means "this configuration has nothing to warn about" — because the
// value doubles as finalBootstrapStatus's warning text and main() paints
// "Starting..." when it is empty. Cases that must produce a warning use
// assertBootstrapWarning.
func assertBootstrapLine(t *testing.T, got string) {
	t.Helper()
	if strings.Contains(got, "\n") {
		t.Fatalf("status must be a single line, got %q", got)
	}
}

// assertBootstrapWarning additionally requires that a surprising environment
// actually said something: "" would leave the status bar on "Starting..." and
// the user with no clue that their edits are doomed.
func assertBootstrapWarning(t *testing.T, got string) {
	t.Helper()
	if got == "" {
		t.Fatalf("a surprising environment must produce a warning, got the empty string")
	}
	assertBootstrapLine(t, got)
}

func TestInitialBootstrapStatusProvenance(t *testing.T) {
	t.Run("a load error outranks provenance even in a throwaway copy", func(t *testing.T) {
		got := initialBootstrapStatus(errors.New("open /root/.config/late/config.json: permission denied"), ephemeralCopyBootstrapEnv(t))
		if !strings.HasPrefix(got, "config error: ") {
			t.Fatalf("load error must win, got %q", got)
		}
		if strings.Contains(got, "container copy") {
			t.Fatalf("provenance must not compete with a load error: %q", got)
		}
		assertBootstrapWarning(t, got)
	})

	t.Run("a healthy setup says nothing at all", func(t *testing.T) {
		got := initialBootstrapStatus(nil, durableBootstrapEnv(t))
		// Exactly "", not merely "not a warning": this value doubles as
		// finalBootstrapStatus's warning text, so any placeholder — including
		// the "Starting..." this function used to return — would surface as a
		// spurious warning toast when discovery finishes.
		if got != "" {
			t.Fatalf("durable home = %q, want %q", got, "")
		}
	})

	t.Run("a container copy names where the edit belongs", func(t *testing.T) {
		env := ephemeralCopyBootstrapEnv(t)
		got := initialBootstrapStatus(nil, env)
		if !strings.Contains(got, "container copy") {
			t.Fatalf("must name the mechanism, got %q", got)
		}
		if !strings.Contains(got, env.ProjectPath) {
			t.Fatalf("must name the writable project path %q, got %q", env.ProjectPath, got)
		}
		if strings.Contains(got, "read-only") {
			t.Fatalf("copy mode is writable, so it must not claim read-only: %q", got)
		}
		assertBootstrapWarning(t, got)
	})

	t.Run("a container copy with nowhere to write sends the user to the host", func(t *testing.T) {
		env := ephemeralCopyNowhereBootstrapEnv(t)
		got := initialBootstrapStatus(nil, env)
		if !strings.Contains(got, "container copy") {
			t.Fatalf("must name the mechanism, got %q", got)
		}
		if !strings.Contains(got, "edit it on the host") {
			t.Fatalf("must fall back to the host, got %q", got)
		}
		if strings.Contains(got, env.ProjectPath) {
			t.Fatalf("must not name an unwriteable project path: %q", got)
		}
		assertBootstrapWarning(t, got)
	})

	t.Run("a read-only config says edits will not persist", func(t *testing.T) {
		got := initialBootstrapStatus(nil, readOnlyBootstrapEnv(t))
		if !strings.Contains(got, "read-only") {
			t.Fatalf("must name the mechanism, got %q", got)
		}
		if !strings.Contains(got, "will not persist") {
			t.Fatalf("must state the consequence, got %q", got)
		}
		if strings.Contains(got, "copy") {
			t.Fatalf("a read-only mount must not be described as a copy: %q", got)
		}
		assertBootstrapWarning(t, got)
	})

	t.Run("a project config shadowing the user file names both", func(t *testing.T) {
		env := shadowingBootstrapEnv(t)
		got := initialBootstrapStatus(nil, env)
		if !strings.Contains(got, env.ProjectPath) {
			t.Fatalf("must name the project config %q, got %q", env.ProjectPath, got)
		}
		if !strings.Contains(got, env.LoadedPath) || !strings.Contains(got, "not used in this run") {
			t.Fatalf("must say the user config %q is unused, got %q", env.LoadedPath, got)
		}
		assertBootstrapWarning(t, got)
	})
}
