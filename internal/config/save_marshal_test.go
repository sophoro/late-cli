package config

// Tests for what the WRITER puts in config.json, as opposed to where it writes
// it (save_to_path_test.go). One promise covers the whole struct: a field this
// config never had is left OUT, and no field is ever written as JSON null.
//
// `enabled_tools` is the field that made the promise worth testing. A nil map
// means "the file never said anything about tools", which LoadConfig resolves
// to the documented defaults — so `"enabled_tools": null` was harmless to late
// and a lie to the reader: a key nobody typed, and one indistinguishable from
// "no tool is on" without reading the loader. Every other map, slice and
// pointer in Config already had omitempty; this is the discipline pinned for
// the one that did not.
//
// THE nil-vs-EMPTY CALL, which TestSaveOmitsAnExplicitlyEmptyEnabledTools
// pins rather than leaves implied: encoding/json's omitempty drops an empty
// map as well as a nil one, and that is the choice here, because the loader
// already refuses to make the distinction — a nil EnabledTools becomes the
// defaults and an empty one gets the same defaults merged into it, so both
// mean "every built-in tool on" (asserted below by loading the file each one
// produced and comparing the two). Preserving `{}` would have kept a
// distinction nothing can observe, including late, in the one field whose
// absence is the meaningful answer. Turning a tool OFF means naming it false,
// which is a non-empty map and lands in the file.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// savedRawConfig saves cfg to the default config.json and returns its top-level
// keys with their raw values: an assertion about whether a key is PRESENT has
// to be made against the bytes, because decoding into a Config cannot tell an
// absent key from a null one.
func savedRawConfig(t *testing.T, cfg *Config) (map[string]json.RawMessage, []byte) {
	t.Helper()

	path := lateConfigPath(t)
	// SaveConfig hardens the directory it owns, so the directory has to be
	// there — exactly the MkdirAll the save tests elsewhere do before saving.
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("MkdirAll(%s): %v", filepath.Dir(path), err)
	}
	if err := SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig() error = %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", path, err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("saved config is not a JSON object (%v):\n%s", err, data)
	}
	return raw, data
}

// TestSaveOmitsEnabledToolsThatWasNeverSet is the finding: a config that never
// had the field must not grow one, and the file it leaves behind must still
// load as the documented defaults.
func TestSaveOmitsEnabledToolsThatWasNeverSet(t *testing.T) {
	setUserConfigEnv(t, t.TempDir())

	raw, data := savedRawConfig(t, &Config{Theme: "gruvbox"})
	if value, present := raw["enabled_tools"]; present {
		t.Errorf("the file states %s, but this config never set enabled_tools:\n%s", value, data)
	}

	// Absent is not "nothing is on": it is how "every built-in tool" is spelled.
	loaded, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if want := defaultConfig().EnabledTools; !reflect.DeepEqual(loaded.EnabledTools, want) {
		t.Errorf("a saved config with no enabled_tools loads as %#v, want the documented defaults %#v", loaded.EnabledTools, want)
	}
}

// TestSaveOmitsAnExplicitlyEmptyEnabledTools pins the decision documented at
// the top of the file: empty is written the same way as unset, because the
// loader already treats them alike. The assertion is not "we believe the docs"
// but the two files loading to the same tools.
func TestSaveOmitsAnExplicitlyEmptyEnabledTools(t *testing.T) {
	setUserConfigEnv(t, t.TempDir())

	raw, data := savedRawConfig(t, &Config{EnabledTools: map[string]bool{}})
	if value, present := raw["enabled_tools"]; present {
		t.Errorf("an explicitly empty enabled_tools is written as %s; the choice is to omit it:\n%s", value, data)
	}

	loaded, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if want := defaultConfig().EnabledTools; !reflect.DeepEqual(loaded.EnabledTools, want) {
		t.Errorf("an omitted empty enabled_tools loads as %#v, want the same defaults an unset one gets %#v", loaded.EnabledTools, want)
	}
}

// TestSaveRoundTripsAPopulatedEnabledTools is the half the fix must not touch:
// a map with entries in it is written, byte-equivalently, and what the user
// turned off stays off.
func TestSaveRoundTripsAPopulatedEnabledTools(t *testing.T) {
	setUserConfigEnv(t, t.TempDir())

	tools := map[string]bool{"bash": false, "read_file": true}
	raw, data := savedRawConfig(t, &Config{EnabledTools: tools})

	value, present := raw["enabled_tools"]
	if !present {
		t.Fatalf("a config that DID set enabled_tools wrote no such key:\n%s", data)
	}
	var onDisk map[string]bool
	if err := json.Unmarshal(value, &onDisk); err != nil {
		t.Fatalf("enabled_tools is not an object (%v):\n%s", err, value)
	}
	if !reflect.DeepEqual(onDisk, tools) {
		t.Errorf("the file holds %#v, want exactly what the config held %#v", onDisk, tools)
	}

	// On the way back in, the documented merge adds the tools the entry did
	// not mention; it must not undo the ones it did.
	loaded, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if loaded.EnabledTools["bash"] {
		t.Error(`bash came back enabled; an explicit false is the whole point of the field`)
	}
	for name := range defaultConfig().EnabledTools {
		if name == "bash" {
			continue
		}
		if !loaded.EnabledTools[name] {
			t.Errorf("%s = false after a round trip, want the merged default true", name)
		}
	}
}

// TestSaveNeverWritesNullForAnyUnsetField is the discipline rather than the one
// field: a partially set Config — some scalars, every map/slice/pointer still
// nil — must not put a single JSON null in the file. A new map or slice field
// added without omitempty fails here, which is the point; the per-field tests
// above say WHY for the field that shipped without it.
func TestSaveNeverWritesNullForAnyUnsetField(t *testing.T) {
	setUserConfigEnv(t, t.TempDir())

	raw, data := savedRawConfig(t, &Config{Theme: "gruvbox", OpenAIModel: "gpt-test"})
	for key, value := range raw {
		if string(value) == "null" {
			t.Errorf("the writer emitted %s: %q; an unset field is omitted, not nulled:\n%s", key, value, data)
		}
	}
	// The document has to hold SOMETHING for the loop above to have looked at
	// anything, and the two scalars are also the counter-assertion: omitting
	// what is unset does not omit what is set.
	if len(raw) < 2 {
		t.Fatalf("a config with a theme and a model saved as %s; nothing was asserted about null", data)
	}
	if _, ok := raw["enabled_tools"]; ok {
		t.Errorf("a config with only scalars set grew an enabled_tools key:\n%s", data)
	}
}
