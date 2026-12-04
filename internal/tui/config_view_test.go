package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"late/internal/configenv"
)

// containerCopyEnv builds the environment a late-podman run in separate-config
// mode has: /root/.config/late/config.json is a copy the launcher re-stages
// every run and --rm discards, while the workspace file is the one that can
// keep an edit. Every value is a literal — configenv.Detect probes the
// filesystem with a real file, which is exactly what the TUI must never do.
func containerCopyEnv(configDir, workspace string) configenv.Environment {
	loaded := filepath.Join(configDir, "config.json")
	project := filepath.Join(workspace, ".late", "podman-config.json")
	return configenv.Environment{
		ConfigDir:   configDir,
		LoadedPath:  loaded,
		Durability:  configenv.EphemeralCopy,
		Writable:    true,
		InContainer: true,
		Workspace:   workspace,
		ProjectPath: project,
		Layers: []configenv.LayerInfo{
			{
				Layer:      configenv.LayerUser,
				Path:       loaded,
				Exists:     true,
				Writable:   true,
				ShadowedBy: configenv.LayerProject,
				Explain:    "the config in this container is a copy that late-podman re-stages on every run and --rm discards; a write here is lost",
			},
			{
				Layer:    configenv.LayerProject,
				Path:     project,
				Exists:   true,
				Writable: true,
				InForce:  true,
			},
			{
				Layer:    configenv.LayerContainer,
				Path:     loaded,
				Exists:   true,
				Writable: true,
				InForce:  true,
				Explain:  "the config in this container is a copy that late-podman re-stages on every run and --rm discards; a write here is lost",
			},
		},
	}
}

// TestConfigCommandListedAndDocumented pins /config into the command table at
// its sorted position and into the hand-written /help literal, which is the
// only place a user reads the command list without typing a slash.
func TestConfigCommandListedAndDocumented(t *testing.T) {
	idx := -1
	for i, cmd := range AvailableCommands {
		if cmd.Name == "/config" {
			if idx != -1 {
				t.Fatalf("/config listed twice in AvailableCommands")
			}
			idx = i
			if strings.TrimSpace(cmd.Description) == "" {
				t.Error("/config should carry a description for the help view")
			}
		}
	}
	if idx < 0 {
		t.Fatal("/config missing from AvailableCommands")
	}
	// plugin_test.go:92 pins the whole slice as sorted; the neighbour check
	// pins WHERE it was inserted, so a future edit cannot move it and stay
	// sorted by renaming something else.
	if idx == 0 || AvailableCommands[idx-1].Name != "/compose" {
		prev := "<none>"
		if idx > 0 {
			prev = AvailableCommands[idx-1].Name
		}
		t.Errorf("/config must sit directly after /compose, found it after %q", prev)
	}
	for i := 1; i < len(AvailableCommands); i++ {
		if AvailableCommands[i-1].Name > AvailableCommands[i].Name {
			t.Fatalf("AvailableCommands not sorted alphabetically: %q before %q",
				AvailableCommands[i-1].Name, AvailableCommands[i].Name)
		}
	}

	m := NewModel(&mockOrchestrator{}, nil, nil)
	m.SetSize(120, 40)
	m.Mode = ViewHelp
	m.updateViewport()
	help := ansi.Strip(m.Viewport.GetContent())
	if !strings.Contains(help, "/config") {
		t.Errorf("/help must list /config, got:\n%s", help)
	}
}

// TestConfigReportHasEveryFactWithoutTouchDisk renders the report from a
// hand-built Environment whose paths point INTO a directory that does not
// exist, then proves nothing was created: the report may describe a config, it
// may never make one.
func TestConfigReportHasEveryFactWithoutTouchDisk(t *testing.T) {
	// t.TempDir() exists; the paths under it deliberately do NOT, so any stat,
	// probe or write the view attempted would leave a visible trace.
	root := t.TempDir()
	configDir := filepath.Join(root, "no-such-config-dir")
	workspace := filepath.Join(root, "no-such-workspace")
	env := containerCopyEnv(configDir, workspace)
	projectPath := env.ProjectPath
	loadedPath := env.LoadedPath

	text := configReportText(env)

	wants := []string{
		loadedPath,                      // which file is in force
		string(configenv.LayerProject),  // which layer won
		string(configenv.EphemeralCopy), // durability, in configenv's own word
		"LOST when the container exits", // the copy case says it plainly
		projectPath,                     // the project layer's path
		"present",                       // and whether it exists
		projectPath + " (" + string(configenv.DurableHome) + ")", // the edit-this answer
		configNotProbed,            // what the value does not carry
		configGoFurther,            // the non-interactive way on
		configAssess,               // ... and the second one
		"never writes config.json", // the one thing /config will not do
	}
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Errorf("report missing %q, got:\n%s", want, text)
		}
	}
	// The in-force layer's own sentence, quoted from configenv rather than
	// paraphrased: the TUI must not soften what the detector said.
	if !strings.Contains(text, "a write here is lost") {
		t.Errorf("report must quote the in-force layer's explanation, got:\n%s", text)
	}

	if _, err := os.Stat(filepath.Dir(projectPath)); !os.IsNotExist(err) {
		t.Errorf("rendering /config created %s (stat err = %v)", filepath.Dir(projectPath), err)
	}
	if _, err := os.Stat(configDir); !os.IsNotExist(err) {
		t.Errorf("rendering /config created %s (stat err = %v)", configDir, err)
	}
}

// TestConfigCommandOpensViewAndDismisses covers the enter-chain dispatch, the
// two keys that close the view, and — the part a full-screen view gets wrong
// most often — that normal typing works again afterwards.
func TestConfigCommandOpensViewAndDismisses(t *testing.T) {
	env := containerCopyEnv("/container/config", "/container/workspace")

	m := NewModel(&mockOrchestrator{}, nil, nil)
	m.SetSize(120, 40)
	m.ConfigEnvironment = env

	m.Input.SetValue("/config")
	m = pressEnter(t, m)
	if m.Mode != ViewConfig {
		t.Fatalf("Mode after /config = %v, want ViewConfig", m.Mode)
	}
	if m.Input.Value() != "" {
		t.Errorf("input = %q after /config, want it cleared", m.Input.Value())
	}
	rendered := ansi.Strip(m.Viewport.GetContent())
	for _, want := range []string{env.LoadedPath, string(configenv.EphemeralCopy), "never writes config.json"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("config view missing %q, got:\n%s", want, rendered)
		}
	}

	// A key that is not a dismissal changes nothing: the conversation, the
	// input box, and the mode all stay put.
	before := len(m.Focused.History())
	updated, cmd := m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	m2, ok := updated.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want tui.Model", updated)
	}
	if m2.Mode != ViewConfig {
		t.Errorf("typing y closed the view: Mode = %v", m2.Mode)
	}
	if cmd != nil {
		t.Error("typing into the config view returned a command; it must consume the key")
	}
	if m2.Input.Value() != "" {
		t.Errorf("input = %q while the view was open, want it untouched", m2.Input.Value())
	}
	if len(m2.Focused.History()) != before {
		t.Errorf("the config view mutated the conversation: %d messages, was %d",
			len(m2.Focused.History()), before)
	}

	// esc closes it...
	updated, cmd = m2.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	m3, ok := updated.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want tui.Model", updated)
	}
	if m3.Mode != ViewChat {
		t.Fatalf("Mode after esc = %v, want ViewChat", m3.Mode)
	}
	if cmd != nil {
		t.Error("esc from the config view returned a command; it must not quit")
	}

	// ...and typing works again from the next keystroke.
	updated, _ = m3.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	m4, ok := updated.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want tui.Model", updated)
	}
	if m4.Input.Value() != "a" {
		t.Errorf("input = %q after dismissing the view, want normal typing back ('a')", m4.Input.Value())
	}

	// q dismisses it too — the esc/q pair ViewThemes uses. Only the mode is
	// asserted here: like every view this app closes with a character key, the
	// keystroke itself is then forwarded to the prompt by Update's own
	// post-update mode check (update.go:669), which is the behaviour /config
	// mirrors rather than re-invents.
	m5 := m3
	m5.Mode = ViewConfig
	updated, _ = m5.Update(tea.KeyPressMsg{Code: 'q', Text: "q"})
	m6, ok := updated.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want tui.Model", updated)
	}
	if m6.Mode != ViewChat {
		t.Errorf("q did not close the config view: Mode = %v, want ViewChat", m6.Mode)
	}
}

// TestConfigDurabilityWordsAreConfigenvs pins the durability sentence to the
// strings internal/configenv exports, so the TUI's plain words and
// `late config where`'s `durability` field cannot drift apart.
func TestConfigDurabilityWordsAreConfigenvs(t *testing.T) {
	for _, d := range []configenv.Durability{
		configenv.DurableHome,
		configenv.ReadOnlyMount,
		configenv.EphemeralCopy,
	} {
		words := configDurabilityWords(d)
		if !strings.HasPrefix(words, string(d)) {
			t.Errorf("configDurabilityWords(%q) = %q, must lead with configenv's own token", d, words)
		}

		env := containerCopyEnv("/container/config", "/container/workspace")
		env.Durability = d
		text := configReportText(env)
		if !strings.Contains(text, string(d)) {
			t.Errorf("report for durability %q must contain %q, got:\n%s", d, string(d), text)
		}
		if !strings.Contains(text, words) {
			t.Errorf("report must carry the durability sentence %q verbatim, got:\n%s", words, text)
		}
	}

	// The throwaway case is the expensive one: it has to say the write is lost,
	// not merely name a mode.
	ephemeral := configDurabilityWords(configenv.EphemeralCopy)
	for _, want := range []string{"LOST", "container exits"} {
		if !strings.Contains(ephemeral, want) {
			t.Errorf("container-copy wording %q must say %q", ephemeral, want)
		}
	}

	// Layer and edit-durability words are configenv tokens as well.
	env := containerCopyEnv("/container/config", "/container/workspace")
	text := configReportText(env)
	for _, token := range []string{string(configenv.LayerProject), string(configenv.DurableHome)} {
		if !strings.Contains(text, token) {
			t.Errorf("report must use configenv's token %q, got:\n%s", token, text)
		}
	}
	if summary := env.Summary(); !strings.Contains(text, summary) {
		t.Errorf("report must carry configenv.Summary() verbatim so the CLI and the TUI "+
			"print one provenance line, got:\n%s\nwant substring:\n%s", text, summary)
	}
}
