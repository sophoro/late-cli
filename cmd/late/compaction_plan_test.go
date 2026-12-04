package main

import (
	"encoding/json"
	"strings"
	"testing"

	"late/internal/compaction"
	appconfig "late/internal/config"
)

// buildPlan is the READ side of the compaction setup flow, and the only place
// the rollout rules become config keys. It touches no disk, so these tests hold
// plain structs — which is the point: a plan asserted without a temp directory
// cannot accidentally be a plan that only works against a file the test wrote.
//
// Three things are pinned here:
//
//   - the rules only fire on a real difference (idempotence), so running the
//     setup twice never rewrites a config that already matches;
//   - values are compared AND printed with the same 'g' render, so float noise
//     can neither invent a row nor print a number config.json will not hold;
//   - a value config cannot carry (<= 0) is refused at the write boundary
//     rather than written and silently dropped on the next load.
//
// A fourth came with the advisory block: an advisory is INFORMATION only. It never
// appears in Changes, and a plan with nothing to tell appends nothing — the same
// discipline TestHealthyConfigProducesNoWarningToast pins on the toast path,
// because a note that fires on a healthy config is a note the user learns to skip.
//
// Rows are asserted through config_diff_test.go's changeActions, i.e. as
// "key:action:old -> new" strings, because the plan's Changes are the same
// configChange records `late config diff` renders — the literals below are what
// a user would read.

// starterFilledJSON is a destination file that already carries EVERY Step 4.1
// starter key, holding the docs' own values. Tests whose subject is NOT the
// starter set pass it as `raw`, so rule (e) contributes zero rows (and only
// "kept ... (already set)" advisories) and the core-rule assertions stay about
// the core rules. TestBuildPlanStarterSetIsIdempotent uses it as what it is: a
// config that must produce no starter writes a second time.
const starterFilledJSON = `{
  "compaction-profile": true,
  "compaction-max-elide-percent": 70,
  "compaction-protected-floor": 5,
  "compaction-injection-threshold-percent": 80,
  "compaction-quarantine-rejected": true,
  "compaction-gate-on": "keep",
  "compaction-protected-roles": ["change_site", "evidence"],
  "compaction-retrieval": true,
  "jev-autocompact": true,
  "jev-autocompact-percent": 99
}`

// starterFilledRaw decodes starterFilledJSON the way configenv.RawLayerValues
// decodes a layer file, so the plan is handed exactly the shape the CLI holds.
func starterFilledRaw(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	return rawConfig(t, starterFilledJSON)
}

func TestBuildPlanCoreRules(t *testing.T) {
	tests := []struct {
		name string
		// assess is hand-built rather than produced by Assess(): the rules under
		// test consume the assessment's OUTPUT fields, and a fixture per rule
		// keeps a change in assess.go's data heuristics from rewriting this
		// table silently.
		assess   compaction.Assessment
		resolved resolvedCompactionKnobs
		// rawJSON is the destination file whose top-level keys become buildPlan's
		// `raw` — "" means nil, i.e. no config file yet. It matters only where
		// the resulting mode is enabled, because that is when rule (e) reads it.
		rawJSON string
		// want lists the rows in the order the rules emitted them.
		want    []string
		summary string
	}{
		{
			name: "off to shadow starts the rollout",
			assess: compaction.Assessment{
				CurrentMode:   "off",
				SuggestedMode: "shadow",
				Recommendation: compaction.Recommendation{
					Threshold: 0.35,
					Source:    "reference-default",
					Rationale: "no usable replay band yet, so the documented reference default 0.35 is recommended",
				},
			},
			// The threshold already matches, so the ONLY row is the mode: a plan
			// that restated 0.35 would train users to distrust the table.
			resolved: resolvedCompactionKnobs{mode: "off", threshold: 0.35},
			want:     []string{"compaction-mode:change:off -> shadow"},
			summary:  "1 change(s): compaction-mode",
		},
		{
			name: "shadow to enabled with a new threshold",
			assess: compaction.Assessment{
				CurrentMode:   "shadow",
				SuggestedMode: "enabled",
				Recommendation: compaction.Recommendation{
					// Deliberate float noise: 0.1+0.32 is 0.42000000000000004. The 'g'
					// render must print 0.42, both because that is the number the
					// user reads and because that is what config.json will hold.
					Threshold: 0.1 + 0.32,
					Source:    "relocated-share",
					Rationale: "relocated share 31% sits inside the 20-35% local band",
				},
			},
			resolved: resolvedCompactionKnobs{mode: "shadow", threshold: 0.35},
			// The resulting mode is enabled, so rule (e) reads raw: the fixture
			// carries the whole starter set, which keeps this row pair about (a)
			// and (b). The fresh-config side of rule (e) is the next test.
			rawJSON: starterFilledJSON,
			want: []string{
				"compaction-mode:change:shadow -> enabled",
				"compaction-threshold:change:0.35 -> 0.42",
			},
			summary: "2 change(s): compaction-mode, compaction-threshold",
		},
		{
			name: "already matching the recommendation is no plan",
			assess: compaction.Assessment{
				CurrentMode: "enabled",
				// "" is assess's "no mode change" answer, and must stay silent
				// rather than emitting an enabled -> enabled row.
				SuggestedMode: "",
				Recommendation: compaction.Recommendation{
					Threshold: 0.42,
					Source:    "calibrated",
					Rationale: "calibrated at 1% max loss",
					Overrides: map[string]float64{"tool:bash": 0.2, "tool:read/assistant": 0.3},
				},
			},
			// Equal in every dimension, written in a different map order: order is
			// not a difference.
			resolved: resolvedCompactionKnobs{
				mode:       "enabled",
				threshold:  0.42,
				thresholds: map[string]float64{"tool:read/assistant": 0.3, "tool:bash": 0.2},
			},
			// Mode is already enabled, so the starter set must be answered by the
			// file too: with every key present it adds no rows, which is what
			// keeps "no plan" the honest answer here.
			rawJSON: starterFilledJSON,
			want:    nil,
			summary: planNoChangesSummary,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var raw map[string]json.RawMessage
			if tc.rawJSON != "" {
				raw = rawConfig(t, tc.rawJSON)
			}
			plan := buildPlan(nil, raw, tc.assess, tc.resolved)

			assertChanges(t, plan.Changes, tc.want...)

			if plan.Summary != tc.summary {
				t.Errorf("Summary = %q, want %q", plan.Summary, tc.summary)
			}

			// An empty list stays nil, never an allocated empty slice: "nothing
			// to report" must have exactly one representation (a JSON renderer
			// omits a nil field and prints `"refusals":[]` for the other).
			for name, list := range map[string][]string{
				"Advisories": plan.Advisories,
				"Refusals":   plan.Refusals,
			} {
				if len(list) == 0 && list != nil {
					t.Errorf("%s is an empty non-nil slice; empty must be nil", name)
				}
			}
			if len(plan.Changes) == 0 && plan.Changes != nil {
				t.Error("Changes is an empty non-nil slice; empty must be nil")
			}

			// Every change the core rules emit carries its reason, on ONE line:
			// renderChanges prints the rationale as a trailing comment, so a
			// newline would break the table rather than explain the row.
			for _, change := range plan.Changes {
				if change.Rationale == "" {
					t.Errorf("%s: change has no rationale", change.Key)
				}
				if strings.ContainsAny(change.Rationale, "\n") {
					t.Errorf("%s: rationale is not a single line: %q", change.Key, change.Rationale)
				}
			}
		})
	}
}

// TestBuildPlanModeRationaleNamesTheRolloutRule pins the second half of rule
// (a): the row must say WHY the rollout moves, in the vocabulary of the step
// that decides it, or the plan is an order rather than an explanation.
func TestBuildPlanModeRationaleNamesTheRolloutRule(t *testing.T) {
	tests := []struct {
		from, to string
		wantSub  string
	}{
		{from: "off", to: "shadow", wantSub: "nothing is scored without it"},
		{from: "shadow", to: "enabled", wantSub: "no scorer signature"},
	}
	for _, tc := range tests {
		t.Run(tc.from+"->"+tc.to, func(t *testing.T) {
			// raw carries the whole starter set so that an `enabled` suggestion
			// cannot add ten rows to the ONE row this test reads; for from=off
			// rule (e) is not gated on at all and the fixture is simply unused.
			plan := buildPlan(nil, starterFilledRaw(t), compaction.Assessment{
				CurrentMode:    tc.from,
				SuggestedMode:  tc.to,
				Recommendation: compaction.Recommendation{Threshold: 0.35},
			}, resolvedCompactionKnobs{mode: tc.from, threshold: 0.35})

			if len(plan.Changes) != 1 || plan.Changes[0].Key != planKeyMode {
				t.Fatalf("changes = %v, want exactly one compaction-mode row", changeActions(plan.Changes))
			}
			if !strings.Contains(plan.Changes[0].Rationale, tc.wantSub) {
				t.Errorf("rationale = %q, want it to name the rule %q", plan.Changes[0].Rationale, tc.wantSub)
			}
		})
	}
}

// TestBuildPlanNeverWritesAnUnusableThreshold is rule (d): assess promises
// values > 0, but the plan re-checks at the boundary where a number becomes a
// file, because config reads 0 as UNSET and rejects 0 inside
// compaction-thresholds — writing one would look applied and do nothing.
func TestBuildPlanNeverWritesAnUnusableThreshold(t *testing.T) {
	t.Run("a zero global threshold is refused, not written", func(t *testing.T) {
		// nil raw = no config file, and mode stays shadow, so rule (e) is silent
		// and the refusal below is the whole answer.
		plan := buildPlan(nil, nil, compaction.Assessment{
			CurrentMode: "shadow",
			Recommendation: compaction.Recommendation{
				Threshold: 0,
				Source:    "calibrated",
				Rationale: "the calibrated global fit came back 0",
			},
		}, resolvedCompactionKnobs{mode: "shadow", threshold: 0.35})

		for _, change := range plan.Changes {
			if change.Key == planKeyThreshold {
				t.Errorf("a threshold of 0 became a change: %v", changeActions(plan.Changes))
			}
		}
		if len(plan.Changes) != 0 {
			t.Errorf("changes = %v, want none", changeActions(plan.Changes))
		}
		if len(plan.Refusals) < 1 {
			t.Fatalf("refusals = %v, want at least one naming the (0,1] rule", plan.Refusals)
		}
		joined := strings.Join(plan.Refusals, "\n")
		for _, want := range []string{planKeyThreshold, "(0,1]"} {
			if !strings.Contains(joined, want) {
				t.Errorf("refusals %q must name %q", joined, want)
			}
		}
		if plan.Summary != planNoChangesSummary {
			t.Errorf("Summary = %q, want %q", plan.Summary, planNoChangesSummary)
		}
	})

	t.Run("a zero override is dropped and the valid one still lands", func(t *testing.T) {
		// raw holds every starter key because mode is already enabled: this
		// assertion is about which OVERRIDE keys survive rule (d), and rule (e)
		// must not add ten rows it has nothing to do with.
		plan := buildPlan(nil, starterFilledRaw(t), compaction.Assessment{
			CurrentMode: "enabled",
			Recommendation: compaction.Recommendation{
				Threshold: 0.42, // matches resolved, so the only row is the map
				Source:    "calibrated",
				Overrides: map[string]float64{"tool:bash": 0, "tool:grep": 0, "tool:read": 0.2},
			},
		}, resolvedCompactionKnobs{
			mode:       "enabled",
			threshold:  0.42,
			thresholds: map[string]float64{"tool:bash": 0.5},
		})

		// The change survives — one bad key must not cost the user the good
		// one — and carries ONLY the valid key.
		assertChanges(t, plan.Changes,
			"compaction-thresholds:change:tool:bash=0.5 -> tool:read=0.2")
		for _, change := range plan.Changes {
			if change.Key != planKeyThresholds {
				continue
			}
			if strings.Contains(change.New, "tool:bash") || strings.Contains(change.New, "tool:grep") {
				t.Errorf("a refused key leaked into the rendered value: %q", change.New)
			}
		}

		// Both offenders are named, in sorted order: the refusal set is the
		// user's notice that part of the recommendation was thrown away, so it
		// must not shuffle between runs of the same command.
		if len(plan.Refusals) != 2 {
			t.Fatalf("refusals = %v, want one per dropped key", plan.Refusals)
		}
		if !strings.Contains(plan.Refusals[0], `"tool:bash"`) || !strings.Contains(plan.Refusals[1], `"tool:grep"`) {
			t.Errorf("refusals = %v, want tool:bash then tool:grep", plan.Refusals)
		}
		for i, refusal := range plan.Refusals {
			if !strings.Contains(refusal, planKeyThresholds) || !strings.Contains(refusal, "(0,1]") {
				t.Errorf("refusal %d = %q, want it to name %s and the (0,1] rule", i, refusal, planKeyThresholds)
			}
		}
	})
}

// starterKeysInOrder is the Step 4.1 key list spelled out by the test rather than
// read back from planStarterSet: a test that derived its expectation from the
// data it was checking would pass whatever order — or set — the plan emitted.
// This is the order docs/jev-compaction.md:296-307 writes.
var starterKeysInOrder = []string{
	"compaction-profile",
	"compaction-max-elide-percent",
	"compaction-protected-floor",
	"compaction-injection-threshold-percent",
	"compaction-quarantine-rejected",
	"compaction-gate-on",
	"compaction-protected-roles",
	"compaction-retrieval",
	"jev-autocompact",
	"jev-autocompact-percent",
}

// isStarterKey reports membership of the docs' Step 4.1 list.
func isStarterKey(key string) bool {
	for _, name := range starterKeysInOrder {
		if name == key {
			return true
		}
	}
	return false
}

// TestBuildPlanStarterSetFillsAFreshConfig is rule (e) on the config a rollout
// actually has when it reaches Step 4.1: none of the keys. All ten must appear,
// in the docs' order, as `set` rows whose Old is the unset marker and whose
// one-line rationale names what the key protects — the plan is an explanation,
// not just an order.
func TestBuildPlanStarterSetFillsAFreshConfig(t *testing.T) {
	plan := buildPlan(nil, nil, compaction.Assessment{
		CurrentMode:   "shadow",
		SuggestedMode: "enabled",
		Recommendation: compaction.Recommendation{
			Threshold: 0.42, // resolved is 0.35, so the global threshold row is real
			Source:    "relocated-share",
			Rationale: "relocated share 31% sits inside the 20-35% local band",
		},
	}, resolvedCompactionKnobs{mode: "shadow", threshold: 0.35})

	// Emission order is mode, global threshold, then the starter keys in the
	// declared order: the reading order of the rollout (setupPlan.Changes).
	assertChanges(t, plan.Changes,
		"compaction-mode:change:shadow -> enabled",
		"compaction-threshold:change:0.35 -> 0.42",
		"compaction-profile:set:"+configValueUnset+" -> true",
		"compaction-max-elide-percent:set:"+configValueUnset+" -> 70",
		"compaction-protected-floor:set:"+configValueUnset+" -> 5",
		"compaction-injection-threshold-percent:set:"+configValueUnset+" -> 80",
		"compaction-quarantine-rejected:set:"+configValueUnset+" -> true",
		"compaction-gate-on:set:"+configValueUnset+" -> keep",
		// The array is COMPACT JSON — the cell `late config diff` prints for the
		// same value — and the string cell is bare, with no quotes.
		"compaction-protected-roles:set:"+configValueUnset+` -> ["change_site","evidence"]`,
		"compaction-retrieval:set:"+configValueUnset+" -> true",
		"jev-autocompact:set:"+configValueUnset+" -> true",
		"jev-autocompact-percent:set:"+configValueUnset+" -> 99",
	)

	wantSummary := "12 change(s): " + strings.Join(
		append([]string{planKeyMode, planKeyThreshold}, starterKeysInOrder...), ", ")
	if plan.Summary != wantSummary {
		t.Errorf("Summary = %q, want %q", plan.Summary, wantSummary)
	}

	// Every starter key the plan writes must explain itself on ONE line, because
	// renderChanges prints the rationale as the row's trailing comment.
	for _, change := range plan.Changes {
		if !isStarterKey(change.Key) {
			continue
		}
		if change.Action != configActionSet {
			t.Errorf("%s: action = %q, want %q", change.Key, change.Action, configActionSet)
		}
		if change.Old != configValueUnset {
			t.Errorf("%s: Old = %q, want the unset marker %q", change.Key, change.Old, configValueUnset)
		}
		if change.Rationale == "" {
			t.Errorf("%s: starter change carries no rationale", change.Key)
		}
		if strings.ContainsAny(change.Rationale, "\n") {
			t.Errorf("%s: rationale is not a single line: %q", change.Key, change.Rationale)
		}
	}

	// A key that was written is not also a key that was "kept": nothing gets
	// reported twice, so NOT ONE of these advisories is a kept note. They are the
	// advisory block's own report — this plan targets a file nobody read (raw is
	// nil) and has writes to make, and it turns jev-autocompact on with no config
	// that declares a context window. Both statements are about the destination,
	// not restatements of the table above them.
	for _, advisory := range plan.Advisories {
		if strings.HasPrefix(advisory, "kept ") {
			t.Errorf("a written key was also reported as kept: %q", advisory)
		}
	}
	if len(plan.Advisories) != 2 {
		t.Fatalf("Advisories = %v, want exactly two (undeclared context window, unavailable unknown-key check)", plan.Advisories)
	}
	if !strings.Contains(plan.Advisories[0], "context-size-tokens") {
		t.Errorf("advisory 0 = %q, want the context-window note first", plan.Advisories[0])
	}
	if !strings.Contains(plan.Advisories[1], "unknown-key check was unavailable") {
		t.Errorf("advisory 1 = %q, want the unavailable-check note after it", plan.Advisories[1])
	}

	// The cell a user reads must be the cell `diff` would read for the same
	// value. renderChanges is the shared renderer, so pin the two spellings that
	// were judgement calls through it: an array keeps its brackets and quotes
	// (compact JSON), and a string prints BARE — quotes here would make the plan
	// table disagree with `late config diff` about the same config.json bytes.
	var rendered strings.Builder
	renderChanges(&rendered, plan.Changes, "plan", "user", "/home/u/.config/late/config.json")
	rolesRow := lineStartingWith(rendered.String(), "compaction-protected-roles")
	if !strings.Contains(rolesRow, `["change_site","evidence"]`) {
		t.Errorf("the protected-roles row must print the array as compact JSON, got %q", rolesRow)
	}
	gateRow := lineStartingWith(rendered.String(), "compaction-gate-on")
	if !strings.Contains(gateRow, "keep") || strings.Contains(gateRow, `"keep"`) {
		t.Errorf("the gate row must print the string bare, got %q", gateRow)
	}
}

// TestBuildPlanStarterSetNeverOverwritesAnAlreadySetKey is the regression this
// step exists to prevent. `"compaction-profile": false` in the file is a
// DECISION, but the struct field's zero value and the user's explicit false are
// the same bool and omitempty writes both out as nothing — so only the file can
// answer "already set?". A plan that inferred presence from the decoded config
// would print "kept" and then overwrite the very value it promised to keep.
func TestBuildPlanStarterSetNeverOverwritesAnAlreadySetKey(t *testing.T) {
	raw := rawConfig(t, `{
	  "compaction-profile": false,
	  "compaction-gate-on": "role:change_site",
	  "jev-autocompact-percent": 90
	}`)

	plan := buildPlan(nil, raw, compaction.Assessment{
		CurrentMode:   "shadow",
		SuggestedMode: "enabled",
		Recommendation: compaction.Recommendation{
			Threshold: 0.35, // matches resolved, so no threshold row is due
			Source:    "reference-default",
		},
	}, resolvedCompactionKnobs{mode: "shadow", threshold: 0.35})

	// The three hand-set keys produce NO row — the explicitly-false bool
	// included, because that is precisely the value a struct-derived presence
	// test loses.
	for _, key := range []string{"compaction-profile", "compaction-gate-on", "jev-autocompact-percent"} {
		for _, change := range plan.Changes {
			if change.Key == key {
				t.Errorf("%s is already set in the file but became a change: %v", key, changeActions(plan.Changes))
			}
		}
	}

	// The other seven still land, in the declared order, after the mode row.
	assertChanges(t, plan.Changes,
		"compaction-mode:change:shadow -> enabled",
		"compaction-max-elide-percent:set:"+configValueUnset+" -> 70",
		"compaction-protected-floor:set:"+configValueUnset+" -> 5",
		"compaction-injection-threshold-percent:set:"+configValueUnset+" -> 80",
		"compaction-quarantine-rejected:set:"+configValueUnset+" -> true",
		"compaction-protected-roles:set:"+configValueUnset+` -> ["change_site","evidence"]`,
		"compaction-retrieval:set:"+configValueUnset+" -> true",
		"jev-autocompact:set:"+configValueUnset+" -> true",
	)

	// Exactly three "kept" advisories, in slice order, each quoting the FILE's own
	// value rather than the value the plan wanted: an explicitly-false bool reads
	// `false`, a string prints bare, and a number stays a number.
	wantAdvisories := []string{
		"kept compaction-profile = false (already set)",
		"kept compaction-gate-on = role:change_site (already set)",
		"kept jev-autocompact-percent = 90 (already set)",
	}
	// Rule (e) reports the keys it left alone before the advisory block runs, and
	// that block adds exactly one line here: this plan writes `jev-autocompact`
	// (it is not in the file) while cfg is nil, i.e. no context window is declared
	// anywhere — the note TestBuildPlanMissingContextWindow pins.
	if len(plan.Advisories) != len(wantAdvisories)+1 {
		t.Fatalf("Advisories = %v, want the three kept notes followed by the context-window note", plan.Advisories)
	}
	for i := range wantAdvisories {
		if plan.Advisories[i] != wantAdvisories[i] {
			t.Errorf("advisory %d = %q, want %q", i, plan.Advisories[i], wantAdvisories[i])
		}
	}
	if !strings.Contains(plan.Advisories[len(wantAdvisories)], "context-size-tokens") {
		t.Errorf("advisory %d = %q, want the undeclared-context-window note", len(wantAdvisories), plan.Advisories[len(wantAdvisories)])
	}

	wantSummary := "8 change(s): " + planKeyMode + ", " + strings.Join([]string{
		"compaction-max-elide-percent", "compaction-protected-floor",
		"compaction-injection-threshold-percent", "compaction-quarantine-rejected",
		"compaction-protected-roles", "compaction-retrieval", "jev-autocompact",
	}, ", ")
	if plan.Summary != wantSummary {
		t.Errorf("Summary = %q, want %q", plan.Summary, wantSummary)
	}
}

// TestBuildPlanStarterSetIsSilentUnlessTheResultingModeIsEnabled pins rule (e)'s
// gate from both sides: a resulting mode that keeps these keys inert writes
// nothing and says nothing, and an enabled config that is already complete
// writes nothing at all — running the setup twice must be a no-op.
func TestBuildPlanStarterSetIsSilentUnlessTheResultingModeIsEnabled(t *testing.T) {
	t.Run("resulting shadow adds no changes and no advisories", func(t *testing.T) {
		// raw is nil: were the gate the file rather than the mode, every key here
		// would be a row. SuggestedMode "" keeps the resulting mode at shadow.
		plan := buildPlan(nil, nil, compaction.Assessment{
			CurrentMode:   "shadow",
			SuggestedMode: "",
			Recommendation: compaction.Recommendation{
				Threshold: 0.35, // matches resolved, so the plan really is empty
				Source:    "reference-default",
			},
		}, resolvedCompactionKnobs{mode: "shadow", threshold: 0.35})

		if len(plan.Changes) != 0 {
			t.Errorf("changes = %v, want none outside enabled mode", changeActions(plan.Changes))
		}
		if len(plan.Advisories) != 0 {
			t.Errorf("Advisories = %v, want none: nothing was considered, so nothing was kept", plan.Advisories)
		}
		for _, advisory := range plan.Advisories {
			if strings.HasPrefix(advisory, "kept ") {
				t.Errorf("unexpected kept advisory: %q", advisory)
			}
		}
		if plan.Summary != planNoChangesSummary {
			t.Errorf("Summary = %q, want %q", plan.Summary, planNoChangesSummary)
		}
	})

	t.Run("a config that already holds all ten keys is idempotent", func(t *testing.T) {
		// Mode is already enabled and assess suggests no change, so rule (e) is
		// the only rule that could act — and it must find every key spoken for.
		plan := buildPlan(nil, starterFilledRaw(t), compaction.Assessment{
			CurrentMode: "enabled",
			Recommendation: compaction.Recommendation{
				Threshold: 0.35,
				Source:    "reference-default",
			},
		}, resolvedCompactionKnobs{mode: "enabled", threshold: 0.35})

		if len(plan.Changes) != 0 {
			t.Errorf("changes = %v, want none", changeActions(plan.Changes))
		}
		for _, change := range plan.Changes {
			if isStarterKey(change.Key) {
				t.Errorf("a starter key present in the file became a change: %v", changeActions(plan.Changes))
			}
		}
		if len(plan.Advisories) != len(starterKeysInOrder) {
			t.Fatalf("Advisories = %d %v, want one per starter key (%d)", len(plan.Advisories), plan.Advisories, len(starterKeysInOrder))
		}
		for i, advisory := range plan.Advisories {
			if !strings.HasPrefix(advisory, "kept "+starterKeysInOrder[i]+" = ") || !strings.HasSuffix(advisory, " (already set)") {
				t.Errorf("advisory %d = %q, want \"kept %s = <the file's value> (already set)\"", i, advisory, starterKeysInOrder[i])
			}
		}
		if plan.Summary != planNoChangesSummary {
			t.Errorf("Summary = %q, want %q (kept keys are advisories, not changes)", plan.Summary, planNoChangesSummary)
		}
	})
}

// --- advisories: what the plan tells you instead of what it writes -------------

// healthyPlanFixture is the input a rollout that needs nothing looks like: no CLI
// flags, no backend failure, a declared context window, a destination file whose
// every key is one late declares, and a real (not scripted) backend. Every
// advisory test starts from it and switches on exactly ONE reason to speak, so a
// second line is a bug rather than background noise — and the subtest that hands it
// over untouched pins the zero-advisory answer a healthy run owes the user.
func healthyPlanFixture(t *testing.T) (*appconfig.Config, map[string]json.RawMessage, compaction.Assessment) {
	t.Helper()
	cfg := &appconfig.Config{ContextSizeTokens: 32768}
	// Mode shadow so rule (e) stays out of the way and the advisory list says only
	// what the advisory rules have to say; both keys are ones the struct declares.
	raw := rawConfig(t, `{"compaction-mode":"shadow","compaction-threshold":0.35}`)
	assess := compaction.Assessment{
		CurrentMode: "shadow",
		Recommendation: compaction.Recommendation{
			Threshold: 0.35, // matches the resolved knob below: no write is due
			Source:    "reference-default",
		},
	}
	return cfg, raw, assess
}

// assertAdvisories checks the advisory list as a unit: how many lines there are
// (one firing on a healthy config is exactly as much a bug as one that stays
// silent), the phrases they must contain, the names they must never mention, and
// the single-line rule they all obey because advisories print beside the change
// table, where a wrapped line reads as two findings and the second is a fragment.
func assertAdvisories(t *testing.T, advisories []string, wantLen int, mustContain, mustNotContain []string) {
	t.Helper()
	if len(advisories) != wantLen {
		t.Fatalf("Advisories = %d %v, want %d", len(advisories), advisories, wantLen)
	}
	joined := strings.Join(advisories, "\n")
	for _, want := range mustContain {
		if !strings.Contains(joined, want) {
			t.Errorf("advisories %q must contain %q", joined, want)
		}
	}
	for _, notWant := range mustNotContain {
		if strings.Contains(joined, notWant) {
			t.Errorf("advisories %q must not mention %q", joined, notWant)
		}
	}
	for i, line := range advisories {
		if strings.ContainsAny(line, "\n") {
			t.Errorf("advisory %d is not a single line: %q", i, line)
		}
	}
}

// TestBuildPlanFlagOverridesAreAdvisories covers advisory (1): a knob the command
// line owns must be SAID, not re-decided. The plan may still store the value this
// run resolved — but a user who reads the row and re-runs with the flag still set
// gets the flag's value again, so only the advisory explains that the written value
// is waiting for the flag to go away.
func TestBuildPlanFlagOverridesAreAdvisories(t *testing.T) {
	// The names are what flag.Visit reports in the caller (main.go:809-813 plus
	// the -compaction-mode branch): bare flag names, no leading dash.
	t.Run("one advisory per overridden flag", func(t *testing.T) {
		cfg, raw, assess := healthyPlanFixture(t)
		plan := buildPlan(cfg, raw, assess, resolvedCompactionKnobs{
			mode:          "shadow",
			threshold:     0.35,
			flagOverrides: []string{"compaction-mode", "compaction-threshold"},
		})

		if len(plan.Advisories) != 2 {
			t.Fatalf("Advisories = %v, want exactly two — one per flag passed", plan.Advisories)
		}
		for i, wantFlag := range []string{"-compaction-mode", "-compaction-threshold"} {
			if !strings.Contains(plan.Advisories[i], wantFlag) {
				t.Errorf("advisory %d = %q, want it to name the flag %s", i, plan.Advisories[i], wantFlag)
			}
		}
		assertAdvisories(t, plan.Advisories, 2, []string{
			"command line", "overrides config.json", "this run", "takes effect once", "dropped",
		}, nil)

		// An advisory is not a write: a flag the user typed never becomes a row.
		if len(plan.Changes) != 0 {
			t.Errorf("changes = %v, want none: a flag override is information, not a configChange", changeActions(plan.Changes))
		}
	})

	// The healthy input, untouched: nothing to write and nothing to say. This is
	// the discipline TestHealthyConfigProducesNoWarningToast pins on the toast path,
	// applied to the plan — every rule in the block must answer a good config with
	// silence, because a note that fires when nothing is wrong is a note the user
	// learns to skip, and then the note that matters is skipped too.
	t.Run("a healthy run produces zero advisories", func(t *testing.T) {
		cfg, raw, assess := healthyPlanFixture(t)
		plan := buildPlan(cfg, raw, assess, resolvedCompactionKnobs{
			mode:          "shadow",
			threshold:     0.35,
			backend:       "typesafe", // a real backend, not the scripted one
			flagOverrides: nil,
			backendErr:    nil,
		})

		if len(plan.Changes) != 0 {
			t.Fatalf("changes = %v, want none for a config that already matches", changeActions(plan.Changes))
		}
		assertAdvisories(t, plan.Advisories, 0, nil, []string{
			"-compaction-mode", "-compaction-threshold", "-check-compaction",
			planKeyContextSize, "unknown-key", "offline",
		})
		if plan.Summary != planNoChangesSummary {
			t.Errorf("Summary = %q, want %q", plan.Summary, planNoChangesSummary)
		}
	})

	t.Run("the same flag named twice is said once", func(t *testing.T) {
		cfg, raw, assess := healthyPlanFixture(t)
		plan := buildPlan(cfg, raw, assess, resolvedCompactionKnobs{
			mode:          "shadow",
			threshold:     0.35,
			flagOverrides: []string{"compaction-threshold", "compaction-threshold"},
		})
		// The list is de-duplicated, so a caller that built flagOverrides from two
		// passes over the flag set cannot print the same note twice.
		assertAdvisories(t, plan.Advisories, 1, []string{"-compaction-threshold"}, nil)
	})
}

// multilineBackendErr stands for the shape a provider error takes once it has been
// wrapped on the way up: the typed error's own text, plus a second line. The plan
// quotes errors verbatim, so the single-line rule has to hold for a newline it did
// not author.
type multilineBackendErr struct{ inner error }

func (e multilineBackendErr) Error() string {
	return e.inner.Error() + "\n  (and the fallback endpoint is missing too)"
}

func (e multilineBackendErr) Unwrap() error { return e.inner }

// TestBuildPlanBackendErrorIsQuotedNotInvented covers advisory (2). The provider
// error is the authority on which env var and which absolute key file to name
// (internal/compaction/providers.go:141), so the plan quotes it instead of
// paraphrasing a second remedy that could drift from the resolver — and points at
// the preflight that vets the answer, -check-compaction.
func TestBuildPlanBackendErrorIsQuotedNotInvented(t *testing.T) {
	t.Run("the resolver's own words plus the flag that vets them", func(t *testing.T) {
		cfg, raw, assess := healthyPlanFixture(t)
		backendErr := &compaction.MissingKeyError{
			Backend: "typesafe",
			KeyEnv:  "TYPESAFE_API_KEY",
			KeyFile: "/home/u/.config/late/compaction-typesafe.key",
		}
		plan := buildPlan(cfg, raw, assess, resolvedCompactionKnobs{
			mode:       "shadow",
			threshold:  0.35,
			backendErr: backendErr,
		})

		if len(plan.Advisories) != 1 {
			t.Fatalf("Advisories = %v, want the one line about the backend", plan.Advisories)
		}
		line := plan.Advisories[0]
		if !strings.Contains(line, backendErr.Error()) {
			t.Errorf("the advisory must quote the error verbatim (it names the env var and the key file):\n got  %q\nwanted %q inside it", line, backendErr)
		}
		for _, want := range []string{"-check-compaction", "not persisted"} {
			if !strings.Contains(line, want) {
				t.Errorf("advisory %q must contain %q", line, want)
			}
		}
		if strings.ContainsAny(line, "\n") {
			t.Errorf("advisory is not a single line: %q", line)
		}
		if len(plan.Changes) != 0 {
			t.Errorf("changes = %v, want none: a mode this environment cannot support is not written", changeActions(plan.Changes))
		}
	})

	t.Run("a wrapped error carrying a newline is flattened onto one line", func(t *testing.T) {
		cfg, raw, assess := healthyPlanFixture(t)
		inner := &compaction.MissingKeyError{
			Backend: "gateway",
			KeyEnv:  "JEV_GATEWAY_KEY",
			KeyFile: "/tmp/late-home/compaction-gateway.key",
		}
		plan := buildPlan(cfg, raw, assess, resolvedCompactionKnobs{
			mode:       "shadow",
			threshold:  0.35,
			backendErr: multilineBackendErr{inner: inner},
		})

		if len(plan.Advisories) != 1 {
			t.Fatalf("Advisories = %v, want exactly one advisory even for a two-line error", plan.Advisories)
		}
		line := plan.Advisories[0]
		if strings.ContainsAny(line, "\n") {
			t.Errorf("a multi-line error must not split an advisory into two lines: %q", line)
		}
		// Flattened, not truncated: both halves survive, including the env var and
		// key path only the provider's own text knows.
		for _, want := range []string{"JEV_GATEWAY_KEY", "/tmp/late-home/compaction-gateway.key", "fallback endpoint is missing too", "-check-compaction"} {
			if !strings.Contains(line, want) {
				t.Errorf("advisory %q lost %q while being flattened", line, want)
			}
		}
	})
}

// TestBuildPlanMissingContextWindowIsTold covers advisory (3), the line that exists
// because a feature can be switched on and still never fire: generic
// OpenAI-compatible providers do not advertise their context window, so
// jev-autocompact has nothing to measure against until context-size-tokens states
// it, at the top level or per models[] entry (docs/jev-compaction.md:319).
func TestBuildPlanMissingContextWindowIsTold(t *testing.T) {
	t.Run("autocompact on with nothing declared anywhere", func(t *testing.T) {
		cfg, raw, assess := healthyPlanFixture(t)
		cfg.ContextSizeTokens = 0
		cfg.JevAutocompact = true
		plan := buildPlan(cfg, raw, assess, resolvedCompactionKnobs{mode: "shadow", threshold: 0.35})

		assertAdvisories(t, plan.Advisories, 1, []string{
			planKeyAutocompact, planKeyContextSize, "DARK", "top level", "models[]", "llama.cpp",
		}, nil)
	})

	t.Run("a plan that turns autocompact on counts too", func(t *testing.T) {
		// cfg does not enable autocompact — the PLAN does, by writing the starter
		// key. Whoever runs the setup is the one about to have a dark trigger, so
		// the warning cannot wait for a later invocation.
		cfg, _, assess := healthyPlanFixture(t)
		cfg.ContextSizeTokens = 0
		assess.SuggestedMode = appconfig.CompactionModeEnabled // rule (e) writes the starter set
		plan := buildPlan(cfg, rawConfig(t, `{"compaction-mode":"shadow"}`), assess, resolvedCompactionKnobs{
			mode:      "shadow",
			threshold: 0.35,
		})

		var hits []string
		for _, advisory := range plan.Advisories {
			if strings.Contains(advisory, planKeyContextSize) {
				hits = append(hits, advisory)
			}
		}
		if len(hits) != 1 {
			t.Fatalf("context-window advisories = %v, want exactly one among %v", hits, plan.Advisories)
		}
	})

	t.Run("a top-level declaration silences it", func(t *testing.T) {
		cfg, raw, assess := healthyPlanFixture(t)
		cfg.JevAutocompact = true
		cfg.ContextSizeTokens = 131072
		plan := buildPlan(cfg, raw, assess, resolvedCompactionKnobs{mode: "shadow", threshold: 0.35})

		assertAdvisories(t, plan.Advisories, 0, nil, []string{planKeyContextSize})
	})

	t.Run("a per-model declaration silences it", func(t *testing.T) {
		cfg, raw, assess := healthyPlanFixture(t)
		cfg.JevAutocompact = true
		cfg.ContextSizeTokens = 0
		// One entry without a window beside one with it: the declaration anywhere in
		// models[] is the answer, which is why the rule scans the list.
		cfg.Models = []appconfig.ModelSetting{
			{ID: "no-window-here"},
			{ID: "the-one-that-matters", ContextSizeTokens: 32768},
		}
		plan := buildPlan(cfg, raw, assess, resolvedCompactionKnobs{mode: "shadow", threshold: 0.35})

		assertAdvisories(t, plan.Advisories, 0, nil, []string{planKeyContextSize})
	})

	t.Run("autocompact off with no window says nothing", func(t *testing.T) {
		// The gate is autocompact, not curiosity about the provider: a run that
		// never turns the trigger on has nothing to fix.
		cfg, raw, assess := healthyPlanFixture(t)
		cfg.ContextSizeTokens = 0
		plan := buildPlan(cfg, raw, assess, resolvedCompactionKnobs{mode: "shadow", threshold: 0.35})

		assertAdvisories(t, plan.Advisories, 0, nil, []string{planKeyContextSize})
	})
}

// TestBuildPlanWarnsAboutKeysASaveWouldDrop covers advisory (4) from all three
// sides, plus advisory (5): keys late does not declare are named because the write
// rebuilds the file from the Config struct; a destination nobody read reports the
// CHECK as unavailable instead of claiming there is nothing to report; a plan with
// no writes says nothing at all, because warning about a write that will never run
// is noise; and a shadow log scored by the scripted backend proves only plumbing.
func TestBuildPlanWarnsAboutKeysASaveWouldDrop(t *testing.T) {
	t.Run("unknown keys are named, declared ones are not", func(t *testing.T) {
		cfg, _, assess := healthyPlanFixture(t)
		// A write IS due (threshold 0.35 -> 0.42), which is what makes "saving drops
		// these" a statement about the next file rather than a hypothesis.
		assess.Recommendation.Threshold = 0.42
		// "compressions" is a key late never had; "compaction-threhsold" is the
		// transposition this warning exists to catch — and the correctly spelled key
		// sitting in the same file must not be accused of anything.
		raw := rawConfig(t, `{"compaction-mode":"shadow","compressions":true,"compaction-threhsold":0.4}`)
		plan := buildPlan(cfg, raw, assess, resolvedCompactionKnobs{mode: "shadow", threshold: 0.35})

		if len(plan.Changes) == 0 {
			t.Fatalf("changes = %v, want a write for the drop warning to be about", changeActions(plan.Changes))
		}
		if len(plan.Advisories) != 1 {
			t.Fatalf("Advisories = %v, want the one line about what a save would drop", plan.Advisories)
		}
		line := plan.Advisories[0]
		for _, want := range []string{"compressions", "compaction-threhsold", "drops"} {
			if !strings.Contains(line, want) {
				t.Errorf("advisory %q must name %q", line, want)
			}
		}
		if strings.Index(line, "compaction-threhsold") > strings.Index(line, "compressions") {
			t.Errorf("advisory %q must list the keys in sorted order, so the same file prints the same line twice", line)
		}
		for _, notWant := range []string{planKeyMode, planKeyThreshold} {
			if strings.Contains(line, notWant) {
				t.Errorf("advisory %q must not name %q, which the struct declares and a save keeps", line, notWant)
			}
		}
	})

	t.Run("a destination nobody read reports the check as unavailable", func(t *testing.T) {
		cfg, _, _ := healthyPlanFixture(t)
		// raw == nil (the caller read no file) WITH a write due: the honest answer is
		// that the check could not run — never "there are no unknown keys", which is
		// the one claim that is wrong about bytes nobody looked at.
		plan := buildPlan(cfg, nil, compaction.Assessment{
			CurrentMode:   "off",
			SuggestedMode: "shadow",
			Recommendation: compaction.Recommendation{
				Threshold: 0.35,
				Source:    "reference-default",
			},
		}, resolvedCompactionKnobs{mode: "off", threshold: 0.35})

		if len(plan.Changes) == 0 {
			t.Fatalf("changes = %v, want at least one so the check is worth reporting on", changeActions(plan.Changes))
		}
		assertAdvisories(t, plan.Advisories, 1, []string{
			"unknown-key check was unavailable", "drops any key late does not declare",
		}, nil)
	})

	t.Run("a read-only no-op plan stays silent", func(t *testing.T) {
		cfg, _, assess := healthyPlanFixture(t)
		// raw == nil and nothing to write: no save can drop anything, so there is
		// nothing to warn about and the plan says nothing.
		plan := buildPlan(cfg, nil, assess, resolvedCompactionKnobs{mode: "shadow", threshold: 0.35})

		if len(plan.Changes) != 0 {
			t.Fatalf("changes = %v, want none", changeActions(plan.Changes))
		}
		assertAdvisories(t, plan.Advisories, 0, nil, []string{"unknown-key", "drops"})
	})

	t.Run("an offline shadow log is a plumbing check", func(t *testing.T) {
		cfg, raw, assess := healthyPlanFixture(t)
		plan := buildPlan(cfg, raw, assess, resolvedCompactionKnobs{
			mode:      "shadow",
			threshold: 0.35,
			backend:   appconfig.CompactionBackendOffline,
		})

		// Scripted scores prove the pipeline runs; they say nothing about whether a
		// real scorer would agree. A threshold "fitted" from them is not a
		// calibration, and this is the one advisory that exists to talk the user out
		// of trusting the plan's own evidence.
		assertAdvisories(t, plan.Advisories, 1, []string{
			"offline", "scripted", "plumbing", "not evidence about a real scorer",
		}, nil)
	})
}
