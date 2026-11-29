package config

// Profile-at-admission resolver tests (P1): the injection-threshold
// percentage pattern, the gate_on validation, protected-role filtering,
// the quarantine-rejected pass-through, and the profile-vs-mode inert
// combination warning. CompactionRoleNames is pinned verbatim so a drift
// from compaction.RoleOptions fails here (same no-import convention as
// the offline-backend name).

import (
	"reflect"
	"strings"
	"testing"
)

func TestCompactionRoleNames(t *testing.T) {
	want := []string{"change_site", "evidence", "reference", "verification",
		"navigation", "background", "noise"}
	if !reflect.DeepEqual(CompactionRoleNames, want) {
		t.Errorf("CompactionRoleNames = %v, want %v (keep in sync with compaction.RoleOptions)", CompactionRoleNames, want)
	}
	if IsCompactionRole("Change_Site") || IsCompactionRole("") {
		t.Error("IsCompactionRole accepted a non-member")
	}
	if !IsCompactionRole("noise") {
		t.Error("IsCompactionRole rejected a member")
	}
}

func TestResolveCompactionProfile(t *testing.T) {
	cases := []struct {
		name    string
		cfg     *Config
		wantOn  bool
		wantWar bool
	}{
		{"nil config", nil, false, false},
		{"zero config", &Config{}, false, false},
		{"off mode warns", &Config{CompactionProfile: true, CompactionMode: CompactionModeOff}, true, true},
		{"shadow mode is meaningful", &Config{CompactionProfile: true, CompactionMode: CompactionModeShadow}, true, false},
		{"enabled mode", &Config{CompactionProfile: true, CompactionMode: CompactionModeEnabled}, true, false},
		{"unset mode (shadow default) is meaningful", &Config{CompactionProfile: true}, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			on, warning := ResolveCompactionProfile(tc.cfg)
			if on != tc.wantOn {
				t.Errorf("enabled = %v, want %v", on, tc.wantOn)
			}
			if (warning != "") != tc.wantWar {
				t.Errorf("warning = %q, wantWarning = %v", warning, tc.wantWar)
			}
			if tc.wantWar && !strings.Contains(warning, "compaction-profile") {
				t.Errorf("warning %q does not name the config key", warning)
			}
		})
	}
}

func TestResolveCompactionInjectionThresholdPercent(t *testing.T) {
	cases := []struct {
		percent  int
		want     int
		wantWarn bool
	}{
		{0, DefaultCompactionInjectionThresholdPercent, false},
		{95, 95, false},
		{100, 100, false},
		{1, 1, false},
		{-5, DefaultCompactionInjectionThresholdPercent, true},
		{101, DefaultCompactionInjectionThresholdPercent, true},
	}
	for _, tc := range cases {
		cfg := &Config{CompactionInjectionThresholdPercent: tc.percent}
		got, warning := ResolveCompactionInjectionThresholdPercent(cfg)
		if got != tc.want {
			t.Errorf("percent %d resolved to %d, want %d", tc.percent, got, tc.want)
		}
		if (warning != "") != tc.wantWarn {
			t.Errorf("percent %d warning = %q, wantWarning = %v", tc.percent, warning, tc.wantWarn)
		}
	}
	if _, warning := ResolveCompactionInjectionThresholdPercent(nil); warning != "" {
		t.Errorf("nil config warning = %q, want none", warning)
	}
}

func TestResolveCompactionGateOn(t *testing.T) {
	cases := []struct {
		in       string
		want     string
		wantWarn bool
	}{
		{"", "keep", false},
		{"keep", "keep", false},
		{"role:change_site", "role:change_site", false},
		{"role:noise", "role:noise", false},
		{"role:", "keep", true},
		{"role:bogus", "keep", true},
		{"role", "keep", true},
		{"noise", "keep", true},
		{"keep:extra", "keep", true},
	}
	for _, tc := range cases {
		got, warning := ResolveCompactionGateOn(&Config{CompactionGateOn: tc.in})
		if got != tc.want {
			t.Errorf("gate_on %q resolved to %q, want %q", tc.in, got, tc.want)
		}
		if (warning != "") != tc.wantWarn {
			t.Errorf("gate_on %q warning = %q, wantWarning = %v", tc.in, warning, tc.wantWarn)
		}
	}
	if got, _ := ResolveCompactionGateOn(nil); got != "keep" {
		t.Errorf("nil config gate_on = %q, want keep", got)
	}
}

func TestResolveCompactionProtectedRoles(t *testing.T) {
	roles, warning := ResolveCompactionProtectedRoles(&Config{
		CompactionProtectedRoles: []string{"change_site", "bogus", "evidence", "change_site", ""},
	})
	if !reflect.DeepEqual(roles, []string{"change_site", "evidence"}) {
		t.Errorf("roles = %v, want change_site+evidence (deduped, unknowns dropped)", roles)
	}
	if !strings.Contains(warning, "bogus") || !strings.Contains(warning, "compaction-protected-roles") {
		t.Errorf("warning %q must name the dropped entry and the key", warning)
	}
	if roles, warning := ResolveCompactionProtectedRoles(&Config{}); roles != nil || warning != "" {
		t.Errorf("empty config: roles = %v warning = %q, want none", roles, warning)
	}
	if roles, warning := ResolveCompactionProtectedRoles(nil); roles != nil || warning != "" {
		t.Errorf("nil config: roles = %v warning = %q, want none", roles, warning)
	}
}

func TestResolveCompactionQuarantineRejected(t *testing.T) {
	yes, no := true, false
	if ResolveCompactionQuarantineRejected(nil) != nil {
		t.Error("nil config must resolve to the reference default (nil)")
	}
	if ResolveCompactionQuarantineRejected(&Config{}) != nil {
		t.Error("unset must stay nil (the pipeline applies the default)")
	}
	if got := ResolveCompactionQuarantineRejected(&Config{CompactionQuarantineRejected: &yes}); got == nil || !*got {
		t.Error("explicit true must pass through")
	}
	if got := ResolveCompactionQuarantineRejected(&Config{CompactionQuarantineRejected: &no}); got == nil || *got {
		t.Error("explicit false must pass through")
	}
}
