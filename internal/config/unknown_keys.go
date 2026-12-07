package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"late/internal/pathutil"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
)

// The unknown-TOP-LEVEL-key probe. models_entry_keys.go enforces key names
// inside models[] entries (fatal, located, did-you-mean); this covers the
// remaining hole: keys at the top level of config.json, which encoding/json
// drops without a word. Dropping matters because SaveConfig marshals the
// struct rather than editing the file, so an unrecognised key is deleted from
// the user's config the next time anything saves — hence a probe a tool can
// call BEFORE the write to warn, not a post-mortem after it.

// UnknownTopLevelKeysAt reports the top-level keys present in the file at path
// that the Config struct does not declare. SaveConfigTo marshals the struct
// rather than editing the file, so every key listed here is silently dropped
// from path the next time anything saves — the probe exists so a tool can warn
// BEFORE writing instead of after. It reads the raw file (never LoadConfig,
// which CREATES a default config.json when missing) and returns the keys
// sorted. A missing file is not an error: it yields (nil, nil). A file that
// exists but cannot be parsed returns the error — callers must treat this as
// "unknown-key check unavailable", never as "no unknown keys".
func UnknownTopLevelKeysAt(path string) ([]string, error) {
	configPath := path

	content, err := os.ReadFile(configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// Nothing hand-edited yet, so nothing to warn about. LoadConfig is
			// deliberately NOT used anywhere in this probe: on a missing file it
			// would write a default config.json, turning a read-only check into
			// a mutation.
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read %s: %w", configPath, err)
	}

	trimmed := bytes.TrimSpace(content)
	if len(trimmed) == 0 {
		// Empty or whitespace-only: no keys to report. LoadConfig calls that a
		// parse error, but "no unknown keys" is the honest answer here — there
		// is no key at all to lose.
		return nil, nil
	}

	if trimmed[0] != '{' {
		// A top-level array, string, number or null. json.Unmarshal would let
		// null through (it decodes into a nil map), so the type is checked
		// before decoding: such a file fails LoadConfig's typed decode too, so
		// report it rather than claiming the config is clean.
		return nil, fmt.Errorf("failed to parse %s: top-level JSON value is not an object", configPath)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(content, &raw); err != nil {
		return nil, fmt.Errorf("failed to parse %s: %w", configPath, err)
	}

	known := knownConfigKeys()
	var unknown []string
	for key := range raw {
		// Exact match against the declared json tag on purpose. encoding/json
		// itself matches keys case-insensitively and would therefore still honor
		// "Enabled_Tools" or "CompactionMode", but those are not what the struct
		// documents, not what the reference doc lists, and not what SaveConfig
		// writes back — so they count as unknown, i.e. as doomed on the next save.
		if !known[key] {
			unknown = append(unknown, key)
		}
	}
	sort.Strings(unknown)
	return unknown, nil
}

// UnknownTopLevelKeys is UnknownTopLevelKeysAt pointed at the default
// destination, LateConfigDir()/config.json — the file SaveConfig marshals on
// every save. It delegates entirely, keeping the same contract; an error from
// LateConfigDir (no resolvable config directory) is returned as-is, matching
// the behavior before the probe gained its path argument.
func UnknownTopLevelKeys() ([]string, error) {
	lateConfigDir, err := pathutil.LateConfigDir()
	if err != nil {
		return nil, err
	}
	return UnknownTopLevelKeysAt(filepath.Join(lateConfigDir, "config.json"))
}

// The known-key set is derived from Config's own json tags rather than
// hand-maintained: a second list would drift the moment a field is added,
// renamed or dropped, and the drift would be silent in exactly the way this
// probe exists to catch. Cached behind a sync.Once so the reflection walk runs
// on first use instead of at package init.
var (
	knownConfigKeysOnce sync.Once
	knownConfigKeySet   map[string]bool
)

func knownConfigKeys() map[string]bool {
	knownConfigKeysOnce.Do(func() {
		typ := reflect.TypeOf(Config{})
		keys := make(map[string]bool, typ.NumField())
		for i := 0; i < typ.NumField(); i++ {
			field := typ.Field(i)
			// Only the name in front of any option declares the key:
			// `json:"compaction-mode,omitempty"` is the key compaction-mode.
			// A tag of "-" is a runtime-only field (Degraded) that never
			// appears in config.json. An empty tag would mean "match the Go
			// field name", which is not a config.json key — docs_test.go
			// already fails the suite if a Config field ships without a tag.
			tag, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if tag == "" || tag == "-" {
				continue
			}
			keys[tag] = true
		}
		knownConfigKeySet = keys
	})
	return knownConfigKeySet
}

// KnownConfigKeys returns every top-level config.json key the Config struct
// accepts, sorted. Like UnknownTopLevelKeys it is derived from the struct's own
// json tags, so it cannot drift from it; runtime-only fields (json:"-") are not
// keys and are omitted.
func KnownConfigKeys() []string {
	known := knownConfigKeys()
	keys := make([]string, 0, len(known))
	for key := range known {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
