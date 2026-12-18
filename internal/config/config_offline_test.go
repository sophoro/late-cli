package config

import (
	"strings"
	"testing"
)

// TestResolveCompactionBackend pins the Step 18 resolver: unset (or nil)
// config means "resolve from the environment as before", the "offline" value
// selects the scripted scorer, and an invalid value warns (naming the config
// key) while falling back to the env-based resolution. Precedence: a set
// config value WINS over the environment — JEV_API / auto-detection are only
// consulted when the entry is absent.
func TestResolveCompactionBackend(t *testing.T) {
	cases := []struct {
		name        string
		cfg         *Config
		wantBackend string
		wantWarning bool
	}{
		{"nil config", nil, "", false},
		{"zero config", &Config{}, "", false},
		{"explicit empty", &Config{CompactionBackend: ""}, "", false},
		{"offline", &Config{CompactionBackend: CompactionBackendOffline}, CompactionBackendOffline, false},
		{"stale", &Config{CompactionBackend: CompactionBackendStale}, CompactionBackendStale, false},
		{"invalid value", &Config{CompactionBackend: "typesafe"}, "", true},
		{"wrong case", &Config{CompactionBackend: "Offline"}, "", true},
		{"garbage", &Config{CompactionBackend: "bogus"}, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend, warning := ResolveCompactionBackend(tc.cfg)
			if backend != tc.wantBackend {
				t.Errorf("ResolveCompactionBackend() backend = %q, want %q", backend, tc.wantBackend)
			}
			if (warning != "") != tc.wantWarning {
				t.Errorf("ResolveCompactionBackend() warning = %q, wantWarning = %v", warning, tc.wantWarning)
			}
			if tc.wantWarning {
				if !strings.Contains(warning, "compaction-backend") {
					t.Errorf("warning %q does not name the config key", warning)
				}
				if !strings.Contains(warning, CompactionBackendOffline) {
					t.Errorf("warning %q does not name the only valid value", warning)
				}
			}
		})
	}
}

// TestIsValidCompactionBackend pins the accepted set: exactly "offline"
// (strict equality — compaction-mode validates the same way).
func TestIsValidCompactionBackend(t *testing.T) {
	if !IsValidCompactionBackend(CompactionBackendOffline) {
		t.Errorf("IsValidCompactionBackend(%q) = false, want true", CompactionBackendOffline)
	}
	if !IsValidCompactionBackend(CompactionBackendStale) {
		t.Errorf("IsValidCompactionBackend(%q) = false, want true", CompactionBackendStale)
	}
	for _, invalid := range []string{"", "gateway", "OFFLINE", " offline", "scripted", "STALE"} {
		if IsValidCompactionBackend(invalid) {
			t.Errorf("IsValidCompactionBackend(%q) = true, want false", invalid)
		}
	}
}

// TestResolveCompactionModel pins the compaction-model resolver: unset (or a
// nil config) means "send the resolved backend's compiled-in id", a valid id
// is returned TRIMMED of surrounding whitespace and otherwise VERBATIM, and a
// value that is not one whitespace-free token of at most 128 characters warns
// (naming the config key) and falls back to the EMPTY return — never to an
// invented default model. Note the resolver validates the TRIMMED value:
// "  jev-2.5  " is a hand-edit with stray padding, not a typo, so it answers
// "jev-2.5" with no warning, while the interior space of "a b" is invalid
// even after trimming.
func TestResolveCompactionModel(t *testing.T) {
	cases := []struct {
		name        string
		cfg         *Config
		wantModel   string
		wantWarning bool
	}{
		{"nil config", nil, "", false},
		{"zero config", &Config{}, "", false},
		{"explicit empty", &Config{CompactionModel: ""}, "", false},
		{"provider-scoped id, verbatim", &Config{CompactionModel: "~typesafe/jev-lts"}, "~typesafe/jev-lts", false},
		{"padded id is trimmed, not warned", &Config{CompactionModel: "  jev-2.5  "}, "jev-2.5", false},
		{"interior space", &Config{CompactionModel: "a b"}, "", true},
		{"embedded newline", &Config{CompactionModel: "has\nnewline"}, "", true},
		{"no alphanumeric rune", &Config{CompactionModel: "/"}, "", true},
		{"129 characters", &Config{CompactionModel: strings.Repeat("x", 129)}, "", true},
		{"128 characters is the limit, valid", &Config{CompactionModel: strings.Repeat("x", 128)}, strings.Repeat("x", 128), false},
		// Whitespace-only trims to empty, which is the UNSET answer: the entry
		// says nothing, so nothing is ignored and nothing is warned about.
		{"whitespace only is unset", &Config{CompactionModel: "   "}, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			model, warning := ResolveCompactionModel(tc.cfg)
			if model != tc.wantModel {
				t.Errorf("ResolveCompactionModel() model = %q, want %q", model, tc.wantModel)
			}
			if (warning != "") != tc.wantWarning {
				t.Errorf("ResolveCompactionModel() warning = %q, wantWarning = %v", warning, tc.wantWarning)
			}
			if tc.wantWarning {
				if !strings.Contains(warning, "compaction-model") {
					t.Errorf("warning %q does not name the config key", warning)
				}
			}
		})
	}
}

// TestIsValidCompactionModel pins the shallow shape check behind the resolver:
// a model id is one whitespace-free token of at most 128 characters carrying at
// least one letter or digit. "/" and "~" and "." and "-" are LEGAL (real ids
// are "~typesafe/jev-latest", "jev-2.5", "MyModel-1"), and case is PRESERVED —
// "MyModel" must not be rejected and nothing is ever lowercased, because the
// id goes on the wire untouched and rewriting it would ask a model nobody
// named for a judgment.
func TestIsValidCompactionModel(t *testing.T) {
	for _, valid := range []string{"~typesafe/jev-latest", "~typesafe/jev-lts", "jev-2.5", "MyModel-1", "x"} {
		if !IsValidCompactionModel(valid) {
			t.Errorf("IsValidCompactionModel(%q) = false, want true", valid)
		}
	}
	for _, invalid := range []string{"", "   ", "a b", "a\tb", "\x00", "/", strings.Repeat("x", 129)} {
		if IsValidCompactionModel(invalid) {
			t.Errorf("IsValidCompactionModel(%q) = true, want false", invalid)
		}
	}
}

func TestResolveCompactionCacheEconomics(t *testing.T) {
	// Default: off.
	if econ, warn := ResolveCompactionCacheEconomics(nil); econ != nil || warn != "" {
		t.Fatalf("nil config = (%+v, %q), want (nil, \"\")", econ, warn)
	}
	if econ, warn := ResolveCompactionCacheEconomics(&Config{}); econ != nil || warn != "" {
		t.Fatalf("zero config = (%+v, %q), want (nil, \"\")", econ, warn)
	}
	// Enabled with defaults.
	econ, warn := ResolveCompactionCacheEconomics(&Config{CompactionCacheGuard: true})
	if econ == nil || warn != "" {
		t.Fatalf("enabled defaults = (%+v, %q), want non-nil with no warning", econ, warn)
	}
	if econ.EffectivePressurePercent() != 80 || econ.WritePrice() != 3.75 {
		t.Errorf("unexpected defaults: %+v", econ)
	}
	// Invalid values warn cleanly and fall back.
	econBad, warnBad := ResolveCompactionCacheEconomics(&Config{
		CompactionCacheGuard:      true,
		CompactionCachePriceInput: -1,
		CompactionPressurePercent: 150,
	})
	if econBad == nil || warnBad == "" {
		t.Fatalf("invalid fields = (%+v, %q), want fallback + warning", econBad, warnBad)
	}
	if econBad.EffectivePressurePercent() != 80 {
		t.Errorf("invalid pressure fallback = %d, want 80", econBad.EffectivePressurePercent())
	}
}
