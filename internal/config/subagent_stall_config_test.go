package config

import (
	"encoding/json"
	"strings"
	"testing"
)

// stallCase is one row of the shared stall-knob resolution table. The three
// knobs must resolve identically apart from their own env var, config field and
// default, so they share one table:
//
//	env > config > default
//
// with three rules that differ from the count-style keys:
//
//   - an env value of 0 means OFF and is honoured (it is a decision, not a
//     missing value);
//   - a bad env value degrades to the CONFIG value rather than silently to 0 —
//     losing the operator's configured ceiling would quietly disable a guard
//     they set, and quietly enabling one they turned off is just as bad;
//   - the config entry is a *int, so an explicit 0 is NOT the unset case: 0 in
//     config.json means off, and only an ABSENT key (nil pointer) or a
//     negative value falls back to the default. A control that stops a running
//     agent has to be declineable from the file permanently.
type stallCase struct {
	name string
	cfg  *Config
	env  map[string]string
	// want* are functions of the constants so a default change updates the
	// expectations instead of leaving a wrong literal behind.
	wantNotice  func() int
	wantTimeout func() int
	wantTool    func() int
}

// stallSeconds builds a config entry the way a key present in config.json
// decodes: a pointer to the value the file stated, including a pointer to 0,
// which is what an absent key is NOT.
func stallSeconds(v int) *int { return &v }

func TestResolveSubagentStallSettings(t *testing.T) {
	cfgAll := func(notice, timeout, tool *int) *Config {
		return &Config{
			SubagentStallNoticeSeconds:      notice,
			SubagentStallTimeoutSeconds:     timeout,
			SubagentToolStallTimeoutSeconds: tool,
		}
	}
	envAll := func(notice, timeout, tool string) map[string]string {
		return map[string]string{
			"LATE_SUBAGENT_STALL_NOTICE_SECONDS":       notice,
			"LATE_SUBAGENT_STALL_TIMEOUT_SECONDS":      timeout,
			"LATE_SUBAGENT_TOOL_STALL_TIMEOUT_SECONDS": tool,
		}
	}

	tests := []stallCase{
		{
			name:        "nothing set uses the defaults",
			cfg:         nil,
			env:         map[string]string{},
			wantNotice:  func() int { return DefaultSubagentStallNoticeSeconds },
			wantTimeout: func() int { return DefaultSubagentStallTimeoutSeconds },
			wantTool:    func() int { return DefaultSubagentToolStallTimeoutSeconds },
		},
		{
			// All three keys absent is a nil pointer, not a 0: this is the
			// row that keeps a fresh install on 120/900/off rather than on
			// three accidental offs.
			name:        "keys absent from the file use the defaults",
			cfg:         &Config{},
			env:         map[string]string{},
			wantNotice:  func() int { return DefaultSubagentStallNoticeSeconds },
			wantTimeout: func() int { return DefaultSubagentStallTimeoutSeconds },
			wantTool:    func() int { return DefaultSubagentToolStallTimeoutSeconds },
		},
		{
			name:        "config beats the default",
			cfg:         cfgAll(stallSeconds(30), stallSeconds(600), stallSeconds(45)),
			env:         map[string]string{},
			wantNotice:  func() int { return 30 },
			wantTimeout: func() int { return 600 },
			wantTool:    func() int { return 45 },
		},
		{
			name:        "env beats config",
			cfg:         cfgAll(stallSeconds(30), stallSeconds(600), stallSeconds(45)),
			env:         envAll("5", "15", "20"),
			wantNotice:  func() int { return 5 },
			wantTimeout: func() int { return 15 },
			wantTool:    func() int { return 20 },
		},
		{
			// 0 is the "off" setting, so it must survive over a configured
			// ceiling and over the default rather than reading as unset.
			name:        "env 0 means off and beats config",
			cfg:         cfgAll(stallSeconds(30), stallSeconds(600), stallSeconds(45)),
			env:         envAll("0", "0", "0"),
			wantNotice:  func() int { return 0 },
			wantTimeout: func() int { return 0 },
			wantTool:    func() int { return 0 },
		},
		{
			name:        "env 0 means off and beats the default",
			cfg:         nil,
			env:         envAll("0", "0", "0"),
			wantNotice:  func() int { return 0 },
			wantTimeout: func() int { return 0 },
			wantTool:    func() int { return 0 },
		},
		{
			// THE FIX. A 0 written into config.json is an explicit
			// decision to switch the control off for good; before these
			// fields were pointers it read as "the file never said
			// anything" and the default fired anyway, so the only way to
			// disable an automatic stop was to export an env var on every
			// launch.
			name:        "config 0 means off",
			cfg:         cfgAll(stallSeconds(0), stallSeconds(0), stallSeconds(0)),
			env:         map[string]string{},
			wantNotice:  func() int { return 0 },
			wantTimeout: func() int { return 0 },
			wantTool:    func() int { return 0 },
		},
		{
			// "off" is the config's answer, not a floor: a positive env
			// value re-arms the guard for one run.
			name:        "a positive env value re-arms a config that is off",
			cfg:         cfgAll(stallSeconds(0), stallSeconds(0), stallSeconds(0)),
			env:         envAll("5", "15", "20"),
			wantNotice:  func() int { return 5 },
			wantTimeout: func() int { return 15 },
			wantTool:    func() int { return 20 },
		},
		{
			// A typo must not silently disable a guard: fall back to the
			// CONFIG value, never to 0.
			name:        "unparseable env falls back to config",
			cfg:         cfgAll(stallSeconds(30), stallSeconds(600), stallSeconds(45)),
			env:         envAll("not-a-number", "not-a-number", "not-a-number"),
			wantNotice:  func() int { return 30 },
			wantTimeout: func() int { return 600 },
			wantTool:    func() int { return 45 },
		},
		{
			// Symmetric to the row above, and the one that would be easiest
			// to get wrong: reading "-1" as 0 would switch a guard off.
			name:        "negative env falls back to config, not to 0",
			cfg:         cfgAll(stallSeconds(30), stallSeconds(600), stallSeconds(45)),
			env:         envAll("-1", "-900", "-45"),
			wantNotice:  func() int { return 30 },
			wantTimeout: func() int { return 600 },
			wantTool:    func() int { return 45 },
		},
		{
			name:        "unparseable env with no config falls back to the default",
			cfg:         nil,
			env:         envAll("soon", "soon", "soon"),
			wantNotice:  func() int { return DefaultSubagentStallNoticeSeconds },
			wantTimeout: func() int { return DefaultSubagentStallTimeoutSeconds },
			wantTool:    func() int { return DefaultSubagentToolStallTimeoutSeconds },
		},
		{
			// Falling through to a config entry that is itself an explicit
			// off still lands on off: the env value is discarded, not
			// replaced by a default.
			name:        "unparseable env falls back to a config that is off",
			cfg:         cfgAll(stallSeconds(0), stallSeconds(0), stallSeconds(0)),
			env:         envAll("soon", "soon", "soon"),
			wantNotice:  func() int { return 0 },
			wantTimeout: func() int { return 0 },
			wantTool:    func() int { return 0 },
		},
		{
			// A negative duration has no meaning here; fall back to the
			// default instead of turning a guard off by accident (off is
			// spelled 0, and a hand edit that overshot zero is not that).
			name:        "negative config falls back to the default",
			cfg:         cfgAll(stallSeconds(-7), stallSeconds(-7), stallSeconds(-7)),
			env:         map[string]string{},
			wantNotice:  func() int { return DefaultSubagentStallNoticeSeconds },
			wantTimeout: func() int { return DefaultSubagentStallTimeoutSeconds },
			wantTool:    func() int { return DefaultSubagentToolStallTimeoutSeconds },
		},
		{
			name:        "empty env value is treated as unset",
			cfg:         cfgAll(stallSeconds(30), stallSeconds(600), stallSeconds(45)),
			env:         envAll("", "", ""),
			wantNotice:  func() int { return 30 },
			wantTimeout: func() int { return 600 },
			wantTool:    func() int { return 45 },
		},
		{
			name: "each knob reads only its own env var",
			cfg:  nil,
			env: map[string]string{
				"LATE_SUBAGENT_STALL_NOTICE_SECONDS": "5",
			},
			wantNotice:  func() int { return 5 },
			wantTimeout: func() int { return DefaultSubagentStallTimeoutSeconds },
			wantTool:    func() int { return DefaultSubagentToolStallTimeoutSeconds },
		},
	}

	lookup := func(env map[string]string) EnvLookup {
		return func(key string) (string, bool) {
			val, ok := env[key]
			return val, ok
		}
	}

	resolvers := []struct {
		name string
		run  func(cfg *Config, lookup EnvLookup) int
		want func(stallCase) int
	}{
		{"ResolveSubagentStallNoticeWithEnv", ResolveSubagentStallNoticeWithEnv, func(tt stallCase) int { return tt.wantNotice() }},
		{"ResolveSubagentStallTimeoutWithEnv", ResolveSubagentStallTimeoutWithEnv, func(tt stallCase) int { return tt.wantTimeout() }},
		{"ResolveSubagentToolStallTimeoutWithEnv", ResolveSubagentToolStallTimeoutWithEnv, func(tt stallCase) int { return tt.wantTool() }},
	}

	for _, tt := range tests {
		for _, r := range resolvers {
			t.Run(r.name+"/"+tt.name, func(t *testing.T) {
				if got := r.run(tt.cfg, lookup(tt.env)); got != r.want(tt) {
					t.Fatalf("%s = %d, want %d", r.name, got, r.want(tt))
				}
			})
		}
	}
}

// TestSubagentStallJSONDecodesAbsentAndZeroApart is the same distinction one
// layer down: it must survive reading real config.json bytes, because that is
// the surface the operator edits. A Go literal can prove the resolver reads a
// pointer; only a decode proves a key typed as 0 arrives as a pointer to 0
// while an absent key arrives as nil.
func TestSubagentStallJSONDecodesAbsentAndZeroApart(t *testing.T) {
	off := func(string) (string, bool) { return "", false }

	tests := []struct {
		name          string
		json          string
		wantNotice    int
		wantTimeout   int
		wantToolStall int
	}{
		{
			name:          "absent keys use the defaults",
			json:          `{}`,
			wantNotice:    DefaultSubagentStallNoticeSeconds,
			wantTimeout:   DefaultSubagentStallTimeoutSeconds,
			wantToolStall: DefaultSubagentToolStallTimeoutSeconds,
		},
		{
			name:          "explicit 0 disables",
			json:          `{"subagent_stall_notice_seconds": 0, "subagent_stall_timeout_seconds": 0, "subagent_tool_stall_timeout_seconds": 0}`,
			wantNotice:    0,
			wantTimeout:   0,
			wantToolStall: 0,
		},
		{
			// A JSON null is what a hand edit leaves behind when someone
			// deletes a value and forgets the key: it decodes to a nil
			// pointer, i.e. the same as absent, so it means the default —
			// and NOT off, which must be typed deliberately.
			name:          "null reads as absent, so the default",
			json:          `{"subagent_stall_notice_seconds": null, "subagent_stall_timeout_seconds": null, "subagent_tool_stall_timeout_seconds": null}`,
			wantNotice:    DefaultSubagentStallNoticeSeconds,
			wantTimeout:   DefaultSubagentStallTimeoutSeconds,
			wantToolStall: DefaultSubagentToolStallTimeoutSeconds,
		},
		{
			name:          "a negative value falls back to the default",
			json:          `{"subagent_stall_notice_seconds": -5, "subagent_stall_timeout_seconds": -5, "subagent_tool_stall_timeout_seconds": -5}`,
			wantNotice:    DefaultSubagentStallNoticeSeconds,
			wantTimeout:   DefaultSubagentStallTimeoutSeconds,
			wantToolStall: DefaultSubagentToolStallTimeoutSeconds,
		},
		{
			name:          "a positive value is honored",
			json:          `{"subagent_stall_notice_seconds": 30, "subagent_stall_timeout_seconds": 600, "subagent_tool_stall_timeout_seconds": 45}`,
			wantNotice:    30,
			wantTimeout:   600,
			wantToolStall: 45,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var cfg Config
			if err := json.Unmarshal([]byte(tt.json), &cfg); err != nil {
				t.Fatalf("json.Unmarshal(%s) error = %v", tt.json, err)
			}
			if got := ResolveSubagentStallNoticeWithEnv(&cfg, off); got != tt.wantNotice {
				t.Errorf("ResolveSubagentStallNotice = %d, want %d", got, tt.wantNotice)
			}
			if got := ResolveSubagentStallTimeoutWithEnv(&cfg, off); got != tt.wantTimeout {
				t.Errorf("ResolveSubagentStallTimeout = %d, want %d", got, tt.wantTimeout)
			}
			if got := ResolveSubagentToolStallTimeoutWithEnv(&cfg, off); got != tt.wantToolStall {
				t.Errorf("ResolveSubagentToolStallTimeout = %d, want %d", got, tt.wantToolStall)
			}
		})
	}
}

// TestSubagentStallOffRoundTripsThroughMarshal is the other half of the fix: an
// operator who wrote the 0 has to keep it. encoding/json's omitempty drops a nil
// pointer and KEEPS a pointer to 0, which is exactly the polarity this needs —
// the runtime toggles rewrite config.json (/infobar, /model, a theme apply), and
// had omitempty treated 0 as empty the file would silently re-arm the guard on
// the next save.
func TestSubagentStallOffRoundTripsThroughMarshal(t *testing.T) {
	cfg := &Config{
		SubagentStallNoticeSeconds:      stallSeconds(0),
		SubagentStallTimeoutSeconds:     stallSeconds(0),
		SubagentToolStallTimeoutSeconds: stallSeconds(0),
	}

	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	for _, key := range []string{
		`"subagent_stall_notice_seconds":0`,
		`"subagent_stall_timeout_seconds":0`,
		`"subagent_tool_stall_timeout_seconds":0`,
	} {
		if !strings.Contains(string(data), key) {
			t.Errorf("the saved form dropped the explicit off, missing %s in %s", key, data)
		}
	}

	var reloaded Config
	if err := json.Unmarshal(data, &reloaded); err != nil {
		t.Fatalf("json.Unmarshal(%s) error = %v", data, err)
	}
	off := func(string) (string, bool) { return "", false }
	if got := ResolveSubagentStallNoticeWithEnv(&reloaded, off); got != 0 {
		t.Errorf("ResolveSubagentStallNotice after a round trip = %d, want 0 (off)", got)
	}
	if got := ResolveSubagentStallTimeoutWithEnv(&reloaded, off); got != 0 {
		t.Errorf("ResolveSubagentStallTimeout after a round trip = %d, want 0 (off)", got)
	}
	if got := ResolveSubagentToolStallTimeoutWithEnv(&reloaded, off); got != 0 {
		t.Errorf("ResolveSubagentToolStallTimeout after a round trip = %d, want 0 (off)", got)
	}

	// The counter-assertion: a config that never mentioned the keys writes no
	// nulls and resolves to the defaults, so "off" is only ever spelled 0.
	// (Something else is set so the document is not simply empty and the loop
	// above has rows to look at.)
	untouched := &Config{Theme: "gruvbox"}
	fresh, err := json.Marshal(untouched.Clone())
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	if !strings.Contains(string(fresh), `"theme"`) {
		t.Fatalf("the counter-assertion document holds nothing at all: %s", fresh)
	}
	for _, key := range []string{
		`"subagent_stall_notice_seconds"`,
		`"subagent_stall_timeout_seconds"`,
		`"subagent_tool_stall_timeout_seconds"`,
	} {
		if strings.Contains(string(fresh), key) {
			t.Errorf("a config that never set %s wrote it anyway: %s", key, fresh)
		}
	}
	if got := ResolveSubagentStallTimeoutWithEnv(untouched, off); got != DefaultSubagentStallTimeoutSeconds {
		t.Errorf("ResolveSubagentStallTimeout(never set) = %d, want the default %d", got, DefaultSubagentStallTimeoutSeconds)
	}
}

// TestCloneDoesNotShareTheStallPointers keeps Clone's documented promise (no
// shared pointer fields) true for the three new pointers: a staged copy that
// switched a guard off must not flip it off in the config it was cloned from,
// and a later edit to the original must not rewrite the copy's answer.
func TestCloneDoesNotShareTheStallPointers(t *testing.T) {
	off := func(string) (string, bool) { return "", false }
	original := &Config{
		SubagentStallNoticeSeconds:      stallSeconds(0),
		SubagentStallTimeoutSeconds:     stallSeconds(600),
		SubagentToolStallTimeoutSeconds: stallSeconds(45),
	}
	clone := original.Clone()

	if clone.SubagentStallNoticeSeconds == original.SubagentStallNoticeSeconds ||
		clone.SubagentStallTimeoutSeconds == original.SubagentStallTimeoutSeconds ||
		clone.SubagentToolStallTimeoutSeconds == original.SubagentToolStallTimeoutSeconds {
		t.Fatal("Clone shares a stall-knob pointer with its original; editing one would edit both")
	}

	*original.SubagentStallNoticeSeconds = 999
	*original.SubagentStallTimeoutSeconds = 1
	*original.SubagentToolStallTimeoutSeconds = 1
	if got := ResolveSubagentStallNoticeWithEnv(clone, off); got != 0 {
		t.Errorf("the clone's notice turned %d after the original was edited; want 0 (off)", got)
	}
	if got := ResolveSubagentStallTimeoutWithEnv(clone, off); got != 600 {
		t.Errorf("the clone's timeout turned %d after the original was edited; want 600", got)
	}
	if got := ResolveSubagentToolStallTimeoutWithEnv(clone, off); got != 45 {
		t.Errorf("the clone's tool timeout turned %d after the original was edited; want 45", got)
	}
}

// TestSubagentStallDefaults pins the three default constants, including the one
// default that is a decision rather than a number: the tool-in-flight ceiling
// ships OFF, so a silent long build inside a subagent is left alone unless the
// operator opts in.
func TestSubagentStallDefaults(t *testing.T) {
	if DefaultSubagentStallNoticeSeconds != 120 {
		t.Fatalf("DefaultSubagentStallNoticeSeconds = %d, want 120", DefaultSubagentStallNoticeSeconds)
	}
	if DefaultSubagentStallTimeoutSeconds != 900 {
		t.Fatalf("DefaultSubagentStallTimeoutSeconds = %d, want 900", DefaultSubagentStallTimeoutSeconds)
	}
	if DefaultSubagentToolStallTimeoutSeconds != 0 {
		t.Fatalf("DefaultSubagentToolStallTimeoutSeconds = %d, want 0 (tool stalls off by default)", DefaultSubagentToolStallTimeoutSeconds)
	}
	if got := ResolveSubagentToolStallTimeoutWithEnv(&Config{}, func(string) (string, bool) { return "", false }); got != 0 {
		t.Fatalf("ResolveSubagentToolStallTimeoutWithEnv(empty config) = %d, want 0", got)
	}
}

// TestResolveSubagentStallSettingsReadTheProcessEnvironment covers the plain
// wrappers the runtime calls: they must read the real environment, so an
// exported env var takes effect with no injected lookup.
func TestResolveSubagentStallSettingsReadTheProcessEnvironment(t *testing.T) {
	t.Setenv("LATE_SUBAGENT_STALL_NOTICE_SECONDS", "7")
	t.Setenv("LATE_SUBAGENT_STALL_TIMEOUT_SECONDS", "11")
	t.Setenv("LATE_SUBAGENT_TOOL_STALL_TIMEOUT_SECONDS", "13")

	cfg := &Config{
		SubagentStallNoticeSeconds:      stallSeconds(30),
		SubagentStallTimeoutSeconds:     stallSeconds(600),
		SubagentToolStallTimeoutSeconds: stallSeconds(45),
	}

	if got := ResolveSubagentStallNotice(cfg); got != 7 {
		t.Fatalf("ResolveSubagentStallNotice() = %d, want 7 from the environment", got)
	}
	if got := ResolveSubagentStallTimeout(cfg); got != 11 {
		t.Fatalf("ResolveSubagentStallTimeout() = %d, want 11 from the environment", got)
	}
	if got := ResolveSubagentToolStallTimeout(cfg); got != 13 {
		t.Fatalf("ResolveSubagentToolStallTimeout() = %d, want 13 from the environment", got)
	}
}

// TestResolveSubagentStallOffFromTheProcessEnvironment is the same wrappers on
// the case that matters operationally: env 0 must reach the caller as 0,
// because for a while that was the ONLY way to switch an automatic stop off.
func TestResolveSubagentStallOffFromTheProcessEnvironment(t *testing.T) {
	t.Setenv("LATE_SUBAGENT_STALL_NOTICE_SECONDS", "0")
	t.Setenv("LATE_SUBAGENT_STALL_TIMEOUT_SECONDS", "0")
	t.Setenv("LATE_SUBAGENT_TOOL_STALL_TIMEOUT_SECONDS", "0")

	cfg := &Config{
		SubagentStallNoticeSeconds:      stallSeconds(30),
		SubagentStallTimeoutSeconds:     stallSeconds(600),
		SubagentToolStallTimeoutSeconds: stallSeconds(45),
	}

	if got := ResolveSubagentStallNotice(cfg); got != 0 {
		t.Fatalf("ResolveSubagentStallNotice() = %d, want 0 (off) from the environment", got)
	}
	if got := ResolveSubagentStallTimeout(cfg); got != 0 {
		t.Fatalf("ResolveSubagentStallTimeout() = %d, want 0 (off) from the environment", got)
	}
	if got := ResolveSubagentToolStallTimeout(cfg); got != 0 {
		t.Fatalf("ResolveSubagentToolStallTimeout() = %d, want 0 (off) from the environment", got)
	}
}
