package config

import (
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// UnknownTopLevelKeys probes the RAW config.json, so every case below plants a
// file first (or deliberately does not). Config-home isolation reuses the
// package's existing idiom — setUserConfigEnv points XDG_CONFIG_HOME, APPDATA
// and HOME at a t.TempDir() via t.Setenv — so nothing here reads or writes the
// real home directory, and the "no file created" case can assert on the temp
// path with confidence.

// plantConfig points the config home at a temp dir and writes content to the
// config.json the probe reads, returning that path.
func plantConfig(t *testing.T, content string) string {
	t.Helper()

	configRoot := t.TempDir()
	setUserConfigEnv(t, configRoot)
	configPath := lateConfigPath(t)

	if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return configPath
}

func TestUnknownTopLevelKeys_OnlyKnownKeys(t *testing.T) {
	plantConfig(t, `{
		"enabled_tools": {"bash": true},
		"agent_models": {"orchestrator": "m"},
		"models": [{"id": "m", "url": "https://example.test/v1", "key": "k", "model": "m"}],
		"jev-autocompact": true,
		"show-info-bar": false
	}`)

	keys, err := UnknownTopLevelKeys()
	if err != nil {
		t.Fatalf("UnknownTopLevelKeys() error = %v", err)
	}
	if len(keys) != 0 {
		t.Fatalf("UnknownTopLevelKeys() = %v, want no unknown keys", keys)
	}
}

func TestUnknownTopLevelKeys_ReportsUnknownSortedAlongsideKnown(t *testing.T) {
	plantConfig(t, `{
		"enabled_tools": {"bash": true},
		"zebra-mode": "shadow",
		"compaction-mode": "shadow",
		"auto_compact": true
	}`)

	keys, err := UnknownTopLevelKeys()
	if err != nil {
		t.Fatalf("UnknownTopLevelKeys() error = %v", err)
	}
	want := []string{"auto_compact", "zebra-mode"}
	if !reflect.DeepEqual(keys, want) {
		t.Fatalf("UnknownTopLevelKeys() = %v, want %v", keys, want)
	}
}

// The check is exact-match against the declared json tag, and that strictness is
// the whole point: a key that merely LOOKS like a real one is exactly what a
// hand edit gets wrong. Case differs? encoding/json matches case-insensitively,
// so "Enabled_Tools" would still decode — but SaveConfig rewrites it as
// "enabled_tools", and the reference doc, the resolver warnings and every other
// tool speak the declared spelling, so it is reported. Hyphen swapped for an
// underscore? encoding/json drops "compaction_mode" silently, so it is lost on
// the next save without a word — reported too. Both variants must show up as
// UNKNOWN, never as "fine, nothing to warn about".
func TestUnknownTopLevelKeys_CaseAndSeparatorVariantsAreUnknown(t *testing.T) {
	plantConfig(t, `{
		"enabled_tools": {"bash": true},
		"Enabled_Tools": {"bash": true},
		"compaction_mode": "shadow",
		"COMPACTION-MODE": "shadow"
	}`)

	keys, err := UnknownTopLevelKeys()
	if err != nil {
		t.Fatalf("UnknownTopLevelKeys() error = %v", err)
	}
	want := []string{"COMPACTION-MODE", "Enabled_Tools", "compaction_mode"}
	if !reflect.DeepEqual(keys, want) {
		t.Fatalf("UnknownTopLevelKeys() = %v, want %v", keys, want)
	}
}

// Fields declared with ",omitempty" are ordinary keys: the option belongs to the
// marshaller, not to the key name. Without stripping it, every optional setting
// (i.e. nearly all of them) would be reported as unknown.
func TestUnknownTopLevelKeys_OmitEmptyFieldsAreKnown(t *testing.T) {
	plantConfig(t, `{
		"compaction-mode": "shadow",
		"enabled_external_tools": {},
		"compaction-threshold-percent": 70,
		"jev-autocompact-percent": 90,
		"skills_dir": "~/skills",
		"theme": "dark"
	}`)

	keys, err := UnknownTopLevelKeys()
	if err != nil {
		t.Fatalf("UnknownTopLevelKeys() error = %v", err)
	}
	if len(keys) != 0 {
		t.Fatalf("UnknownTopLevelKeys() = %v, want no unknown keys (omitempty tags declare plain keys)", keys)
	}
}

func TestUnknownTopLevelKeys_MissingFileIsNotAnError(t *testing.T) {
	setUserConfigEnv(t, t.TempDir())
	configPath := lateConfigPath(t)

	keys, err := UnknownTopLevelKeys()
	if err != nil {
		t.Fatalf("UnknownTopLevelKeys() error = %v, want nil for a missing file", err)
	}
	if keys != nil {
		t.Fatalf("UnknownTopLevelKeys() = %v, want nil", keys)
	}

	// The probe must not create the file it inspects — unlike LoadConfig, which
	// would have written a default config.json here.
	if _, err := os.Stat(configPath); !os.IsNotExist(err) {
		t.Fatalf("config file %s must not be created by the probe, stat err = %v", configPath, err)
	}
}

func TestUnknownTopLevelKeys_MalformedJSONNamesThePath(t *testing.T) {
	configPath := plantConfig(t, "{oops")

	keys, err := UnknownTopLevelKeys()
	if err == nil {
		t.Fatalf("UnknownTopLevelKeys() = %v, nil; want a parse error", keys)
	}
	if keys != nil {
		t.Fatalf("UnknownTopLevelKeys() keys = %v, want nil alongside the error", keys)
	}
	if !strings.Contains(err.Error(), configPath) {
		t.Fatalf("error %q must name the config path %q", err, configPath)
	}
}

// A top level that is not an object will fail LoadConfig's typed decode too, so
// answering "no unknown keys" would be wrong: the file is unreadable, not clean.
// "null" matters in particular — it decodes into a nil map without complaint.
func TestUnknownTopLevelKeys_NonObjectTopLevelIsAnError(t *testing.T) {
	tests := map[string]string{
		"array":         "[]",
		"array of keys": `["enabled_tools"]`,
		"string":        `"enabled_tools"`,
		"number":        "42",
		"null":          "null",
	}

	for name, content := range tests {
		t.Run(name, func(t *testing.T) {
			configPath := plantConfig(t, content)

			keys, err := UnknownTopLevelKeys()
			if err == nil {
				t.Fatalf("UnknownTopLevelKeys() = %v, nil; want an error for top level %s", keys, content)
			}
			if keys != nil {
				t.Fatalf("UnknownTopLevelKeys() keys = %v, want nil alongside the error", keys)
			}
			if !strings.Contains(err.Error(), configPath) {
				t.Fatalf("error %q must name the config path %q", err, configPath)
			}
		})
	}
}

func TestUnknownTopLevelKeys_EmptyAndBlankFilesHaveNoKeys(t *testing.T) {
	for name, content := range map[string]string{
		"empty":           "",
		"whitespace only": "  \n\t\r\n ",
	} {
		t.Run(name, func(t *testing.T) {
			plantConfig(t, content)

			keys, err := UnknownTopLevelKeys()
			if err != nil {
				t.Fatalf("UnknownTopLevelKeys() error = %v, want nil", err)
			}
			if len(keys) != 0 {
				t.Fatalf("UnknownTopLevelKeys() = %v, want no keys", keys)
			}
		})
	}
}

func TestKnownConfigKeys(t *testing.T) {
	keys := KnownConfigKeys()

	byKey := make(map[string]bool, len(keys))
	for _, key := range keys {
		byKey[key] = true
	}

	for _, want := range []string{"compaction-mode", "enabled_tools"} {
		if !byKey[want] {
			t.Fatalf("KnownConfigKeys() missing %q", want)
		}
	}
	// Degraded is json:"-": runtime-only, never serialized, so not a key.
	if byKey["Degraded"] {
		t.Fatal(`KnownConfigKeys() must not contain the runtime-only "Degraded" field`)
	}
	for _, unwanted := range []string{"", "-", "omitempty"} {
		if byKey[unwanted] {
			t.Fatalf("KnownConfigKeys() contains %q", unwanted)
		}
	}

	if !sort.StringsAreSorted(keys) {
		t.Fatalf("KnownConfigKeys() is not sorted: %v", keys)
	}

	// The known set is derived from the struct, so it must agree with the
	// reflection helper docs_test.go guards the reference doc with — and every
	// declared key must appear exactly once.
	fromStruct := structJSONTags(t)
	if len(keys) != len(fromStruct) {
		t.Fatalf("KnownConfigKeys() has %d keys, struct tags have %d: %v", len(keys), len(fromStruct), keys)
	}
	for _, key := range keys {
		if !fromStruct[key] {
			t.Fatalf("KnownConfigKeys() reports %q, which is not a Config json tag", key)
		}
	}

	// And the derived set really does drive the probe: a config made of every
	// known key reports nothing unknown.
	var entries []string
	for _, key := range keys {
		entries = append(entries, `"`+key+`": null`)
	}
	plantConfig(t, "{"+strings.Join(entries, ",")+"}")

	unknown, err := UnknownTopLevelKeys()
	if err != nil {
		t.Fatalf("UnknownTopLevelKeys() error = %v", err)
	}
	if len(unknown) != 0 {
		t.Fatalf("UnknownTopLevelKeys() = %v, want no unknown keys for an all-known config", unknown)
	}
}
