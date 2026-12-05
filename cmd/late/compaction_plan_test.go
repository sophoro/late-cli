package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"late/internal/compaction"
	appconfig "late/internal/config"
	"late/internal/configenv"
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

// --- the EVIDENCE refusals: rule (f) ---------------------------------------
//
// The tests above prove the planner refuses a VALUE config.json cannot hold.
// These prove it refuses a VALUE the assessment's own report disowns, which is
// defect #F1: an assessment saying `calibratability: thin, sufficiency: blocked`
// and `-compaction-setup-apply` still exiting 0 after writing
// `compaction-threshold: 0.2`. Each case is checked TWICE — on the plan (the
// refusal exists and says why) and on applySetupPlan (it reaches the disk as
// nothing written) — because a message that refuses while a rename applies is the
// failure none of this would catch.

// evidenceGateAssessment is the shape both findings need: enough log to be taken
// seriously (a ready verdict, a real spread, a calibrated-looking 0.42 against a
// resolved 0.35, so one evidence-derived row is definitely due), and then exactly
// ONE reason not to trust it added by the case. Starting from a plan that would
// otherwise write is what makes the refusal an observation rather than an
// accident of an empty plan.
func evidenceGateAssessment() compaction.Assessment {
	return compaction.Assessment{
		ShadowPath:       "/home/u/.config/late/compaction-shadow.jsonl",
		LogPresent:       true,
		Decisions:        140,
		DistinctSegments: 52,
		Backend:          "gateway",
		CurrentMode:      appconfig.CompactionModeShadow,
		Sufficiency:      compaction.VerdictReady,
		Recommendation: compaction.Recommendation{
			Threshold: 0.42,
			Source:    "relocated-share",
			Rationale: "0.42 is the highest candidate whose relocated share stays in band (Step 3.4)",
		},
	}
}

// evidenceGateKnobs is the matching resolved snapshot: shadow mode, the reference
// threshold, and a REAL backend — so a refusal in these cases can only have come
// from the evidence, never from a scripted scorer or an unset knob.
func evidenceGateKnobs() resolvedCompactionKnobs {
	return resolvedCompactionKnobs{mode: appconfig.CompactionModeShadow, threshold: 0.35, backend: "gateway"}
}

// TestBuildPlanRefusesEveryScorerSignature is rule (f) case 1: the three Step 3.3
// signatures each refuse, each BY NAME, each with the fix that belongs to it (a
// gateway mode, logprobs, or a scorer that measures at all), and each says the
// thing the assess report already said — that this is also why no mode change is
// proposed. The refusal then has to survive the trip to applySetupPlan: exit-with
// -a-message-but-a-written-file is the failure the whole feature exists to avoid.
func TestBuildPlanRefusesEveryScorerSignature(t *testing.T) {
	const sentinel = `{"theme":"gruvbox","compaction-mode":"shadow","compaction-threshold":0.35}`

	tests := []struct {
		name    string
		spread  compaction.ScoreSpread
		mustSay []string
	}{
		{
			name:    "flat-half",
			spread:  compaction.ScoreSpread{Samples: 140, Min: 0.5, Max: 0.5, Mean: 0.5, FlatHalf: true},
			mustSay: []string{"flat-half", "--mode static", planKeyThreshold},
		},
		{
			name:    "clamped",
			spread:  compaction.ScoreSpread{Samples: 140, Min: 0.05, Max: 0.95, Mean: 0.5, Clamped: true},
			mustSay: []string{"clamped", "top_logprobs", "--mode json", planKeyThreshold},
		},
		{
			name:    "degenerate",
			spread:  compaction.ScoreSpread{Samples: 140, Min: 0.44, Max: 0.445, Mean: 0.44, Degenerate: true},
			mustSay: []string{"degenerate", "max-min", planKeyThreshold},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlanWriteFixture(t, sentinel)
			a := evidenceGateAssessment()
			a.Spread = tc.spread
			plan := buildPlan(&appconfig.Config{ContextSizeTokens: 32768}, rawConfig(t, sentinel), a, evidenceGateKnobs())

			// THE PREVIEW SURVIVES: the rows are still there to be printed, so the
			// reader sees what WOULD have been written above the refusal. Gating by
			// deleting the rows would hide the thing the refusal is about.
			if !hasChangeKey(plan.Changes, planKeyThreshold) {
				t.Fatalf("the signature gate dropped the row it refused (%v); the plan must still preview it", changeActions(plan.Changes))
			}
			if len(plan.Refusals) == 0 {
				t.Fatalf("a %s spread produced no refusal; the plan would have written %v", tc.name, changeActions(plan.Changes))
			}
			joined := strings.Join(plan.Refusals, "\n")
			for _, want := range append(tc.mustSay, "cannot support a threshold choice", "no compaction-mode change") {
				if !strings.Contains(joined, want) {
					t.Errorf("refusals %q must say %q", joined, want)
				}
			}
			for i, line := range plan.Refusals {
				if strings.ContainsAny(line, "\n") {
					t.Errorf("refusal %d is not a single line: %q", i, line)
				}
			}

			// And the refusal is the write's last word, decided before the disk.
			written, backup, err := applySetupPlan(&appconfig.Config{Theme: "gruvbox", CompactionMode: "shadow", CompactionThreshold: 0.35}, plan, nil, f.durableHost(), false)
			message := assertPlanRefused(t, written, backup, err)
			if !strings.Contains(message, tc.mustSay[0]) {
				t.Errorf("apply's refusal must quote the planner's %s line, got:\n%s", tc.name, message)
			}
			f.assertNothingTouchedDisk(t)
		})
	}
}

// TestBuildPlanRefusesABlockedSufficiencyVerdict is rule (f) case 2: the engine
// said it will not judge this log at all, so the plan may not act as though it
// did. Same shape as the signature cases — that symmetry is the point: whatever
// the reason the evidence gives, the plan's answer is one refusal line and no
// write.
//
// The cases are the CAUSES, because `blocked` is set in exactly two places in
// internal/compaction/assess.go (`a.Spread.Degenerate`, then `backendName == ""`)
// and one sentence covering both named the wrong one: a run whose log held 11,832
// admit decisions was told its "spread is not a constant" and that the log
// "cannot support a threshold choice at all". Both are disprovable from the file
// in front of the user, and a refusal a reader can disprove is a refusal they stop
// reading. So each cause is pinned to its own sentence here — mustSay for the
// cause that fired, mustNotSay for the one that did not.
func TestBuildPlanRefusesABlockedSufficiencyVerdict(t *testing.T) {
	const sentinel = `{"theme":"gruvbox","compaction-mode":"shadow","compaction-threshold":0.35}`

	tests := []struct {
		name string
		// mutate adds the ONE blocker to an otherwise trustworthy assessment.
		mutate func(*compaction.Assessment)
		// knobs defaults to evidenceGateKnobs() (a real backend).
		knobs func() resolvedCompactionKnobs
		// mustSay[0] is the phrase apply must quote back; the rest are the cause's
		// own words.
		mustSay []string
		// mustNotSay is what makes this a truthful-message test rather than a
		// keyword test: another cause's diagnosis must not appear.
		mustNotSay []string
		// wantRefusals pins the count when the case is about NOT saying twice.
		// Zero means "at least one", which every case already requires.
		wantRefusals int
	}{
		{
			// Nothing was ever scored: there is no measurement here to disqualify,
			// so the line says that and names what would fill the log.
			name: "no admit decisions to judge",
			mutate: func(a *compaction.Assessment) {
				a.Decisions = 0
				a.Sufficiency = compaction.VerdictBlocked
			},
			mustSay: []string{"blocked", planKeyThreshold, "nothing scored to judge",
				"holds 0 admit decisions", "/home/u/.config/late/compaction-shadow.jsonl"},
			mustNotSay: []string{"cannot support a threshold choice at all", "spread is not a constant",
				"this run resolved no scoring backend"},
		},
		{
			// The other emptiness: no file at all. Same sentence, other half of the
			// parenthetical, path included because it is the file to go and look at.
			name: "no shadow log at all",
			mutate: func(a *compaction.Assessment) {
				a.LogPresent = false
				a.Decisions = 0
				a.Sufficiency = compaction.VerdictBlocked
			},
			mustSay:    []string{"nothing scored to judge", "there is no shadow log at /home/u/.config/late/compaction-shadow.jsonl"},
			mustNotSay: []string{"holds 0 admit decisions"},
		},
		{
			// THE REGRESSION. The log carries decisions — thousands — and the only
			// thing missing is a backend for THIS run, so the message has to say
			// that and nothing harsher about the log itself.
			name: "decisions recorded, no backend resolved for this run",
			mutate: func(a *compaction.Assessment) {
				a.Decisions = 11832
				// compaction.Assess echoes the caller's resolved backend verbatim
				// (internal/compaction/assess.go), so an empty Backend IS this run
				// having resolved nothing — it is not a claim that the log was
				// scored without a scorer.
				a.Backend = ""
				a.Spread = compaction.ScoreSpread{Samples: 11832, Min: 0.02, Max: 0.97, Mean: 0.44}
				a.Sufficiency = compaction.VerdictBlocked
			},
			knobs: func() resolvedCompactionKnobs {
				k := evidenceGateKnobs()
				k.backend = "" // nothing resolved: this run has no scorer
				return k
			},
			mustSay: []string{"blocked", planKeyThreshold, "this run resolved no scoring backend",
				"11832 admit decisions were recorded under whatever backend was configured then",
				"cannot re-verify", "-check-compaction"},
			mustNotSay: []string{"cannot support a threshold choice at all", "spread is not a constant",
				"nothing scored to judge", "no shadow log"},
		},
		{
			// The degenerate cause belongs to the scorer, and the signature refusal
			// above it already refused this exact spread with the remedy that fits
			// it. A second, vaguer sentence about the same evidence would be two
			// diagnoses of one fact — so the sufficiency rule stays quiet.
			name: "a degenerate spread is refused once, by the signature line",
			mutate: func(a *compaction.Assessment) {
				a.Spread = compaction.ScoreSpread{Samples: 140, Min: 0.44, Max: 0.445, Mean: 0.44, Degenerate: true}
				a.Sufficiency = compaction.VerdictBlocked
			},
			mustSay:      []string{"degenerate", planKeyThreshold},
			mustNotSay:   []string{"cannot support a threshold choice at all", "spread is not a constant"},
			wantRefusals: 1,
		},
		{
			// A blocked verdict whose cause the plan cannot read (a state the engine
			// does not produce today) keeps the generic line: it quotes the verdict
			// and invents no cause.
			name: "an unreadable cause keeps the generic refusal",
			mutate: func(a *compaction.Assessment) {
				a.Spread = compaction.ScoreSpread{Samples: 140, Min: 0.02, Max: 0.97, Mean: 0.44}
				a.Sufficiency = compaction.VerdictBlocked
			},
			mustSay:      []string{"blocked", planKeyThreshold, "cannot support a threshold choice"},
			mustNotSay:   []string{"this run resolved no scoring backend", "nothing scored to judge", "scorer signature"},
			wantRefusals: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlanWriteFixture(t, sentinel)
			a := evidenceGateAssessment()
			tc.mutate(&a)
			knobs := evidenceGateKnobs
			if tc.knobs != nil {
				knobs = tc.knobs
			}
			plan := buildPlan(&appconfig.Config{ContextSizeTokens: 32768}, rawConfig(t, sentinel), a, knobs())

			if len(plan.Refusals) == 0 {
				t.Fatalf("a blocked assessment produced no refusal; the plan would have written %v", changeActions(plan.Changes))
			}
			if tc.wantRefusals > 0 && len(plan.Refusals) != tc.wantRefusals {
				t.Errorf("refusals = %q, want exactly %d line(s)", plan.Refusals, tc.wantRefusals)
			}
			// THE PREVIEW SURVIVES every cause, as it does for the signature cases.
			if !hasChangeKey(plan.Changes, planKeyThreshold) {
				t.Fatalf("the sufficiency gate dropped the row it refused (%v)", changeActions(plan.Changes))
			}
			joined := strings.Join(plan.Refusals, "\n")
			for _, want := range tc.mustSay {
				if !strings.Contains(joined, want) {
					t.Errorf("refusals %q must say %q", joined, want)
				}
			}
			for _, banned := range tc.mustNotSay {
				if strings.Contains(joined, banned) {
					t.Errorf("refusals %q must NOT say %q — that is another cause's diagnosis", joined, banned)
				}
			}
			for i, line := range plan.Refusals {
				if strings.ContainsAny(line, "\n") {
					t.Errorf("refusal %d is not a single line: %q", i, line)
				}
			}

			// And every cause reaches the disk the same way: refused, before it.
			written, backup, err := applySetupPlan(&appconfig.Config{Theme: "gruvbox", CompactionMode: "shadow", CompactionThreshold: 0.35}, plan, nil, f.durableHost(), false)
			if msg := assertPlanRefused(t, written, backup, err); !strings.Contains(msg, tc.mustSay[0]) {
				t.Errorf("apply's refusal must carry the cause it refused on (%q), got:\n%s", tc.mustSay[0], msg)
			}
			f.assertNothingTouchedDisk(t)
		})
	}
}

// TestBuildPlanRefusesAPlanBuiltByTheOfflineScorer is rule (f) case 3, defect
// #F2: compaction-backend "offline" produced the scores, the plan contains
// evidence-derived keys, and the write is refused instead of flagged. The message
// must name BOTH the scorer it refused and the path it is sending the user to
// (Step 4.1), because "no" without a next step is a dead end — and the docs'
// manual route is the one route that is always available.
func TestBuildPlanRefusesAPlanBuiltByTheOfflineScorer(t *testing.T) {
	const sentinel = `{"compaction-mode":"shadow","compaction-threshold":0.35}`

	a := evidenceGateAssessment()
	a.SuggestedMode = appconfig.CompactionModeEnabled
	a.Recommendation.Overrides = map[string]float64{"tool:read": 0.2}
	// A healthy spread and a ready verdict ON PURPOSE: the offline gate stands on
	// its own. Scripted scores can be perfectly varied and still be scripted.
	plan := buildPlan(&appconfig.Config{ContextSizeTokens: 32768}, rawConfig(t, sentinel), a, resolvedCompactionKnobs{
		mode:      appconfig.CompactionModeShadow,
		threshold: 0.35,
		backend:   appconfig.CompactionBackendOffline,
	})

	if len(plan.Refusals) == 0 {
		t.Fatalf("the scripted scorer wrote %v with no refusal", changeActions(plan.Changes))
	}
	joined := strings.Join(plan.Refusals, "\n")
	for _, want := range []string{"offline", "scripted", "Step 4.1", planKeyMode, planKeyThreshold, planKeyThresholds} {
		if !strings.Contains(joined, want) {
			t.Errorf("refusals %q must say %q", joined, want)
		}
	}

	f := newPlanWriteFixture(t, sentinel)
	written, backup, err := applySetupPlan(&appconfig.Config{CompactionMode: "shadow", CompactionThreshold: 0.35}, plan, nil, f.durableHost(), false)
	if msg := assertPlanRefused(t, written, backup, err); !strings.Contains(msg, "offline") {
		t.Errorf("apply's refusal must name the scripted scorer, got:\n%s", msg)
	}
	f.assertNothingTouchedDisk(t)
}

// TestBuildPlanThinEvidenceStillAppliesItsFallback is the anti-over-gate
// regression, and it is as load-bearing as the refusals above: `thin` and `empty`
// are NOT reasons to refuse. A fresh install has no ledger, its recommendation is
// the documented reference default, and `-compaction-setup-apply` is the command
// meant to bootstrap its config — refusing that would lock the rollout's front
// door. The two cases are the healthy run that must still write and the thin run
// that must still write its fallback.
func TestBuildPlanThinEvidenceStillAppliesItsFallback(t *testing.T) {
	t.Run("a healthy assessment writes", func(t *testing.T) {
		f := newPlanWriteFixture(t, `{"theme":"gruvbox","compaction-mode":"shadow","compaction-threshold":0.35}`)
		a := evidenceGateAssessment()
		a.Spread = compaction.ScoreSpread{Samples: 140, Min: 0.02, Max: 0.97, Mean: 0.41}
		plan := buildPlan(&appconfig.Config{ContextSizeTokens: 32768}, rawConfig(t, `{"compaction-mode":"shadow","compaction-threshold":0.35}`), a, evidenceGateKnobs())

		if len(plan.Refusals) != 0 {
			t.Fatalf("a healthy assessment was refused: %v", plan.Refusals)
		}
		written, backup, err := applySetupPlan(&appconfig.Config{Theme: "gruvbox", CompactionMode: "shadow", CompactionThreshold: 0.35}, plan, nil, f.durableHost(), false)
		if err != nil {
			t.Fatalf("applySetupPlan: %v (stdout plan %v)", err, changeActions(plan.Changes))
		}
		if written != f.configPath || backup == "" {
			t.Errorf("written=%q backup=%q, want the config file and a backup", written, backup)
		}
		reloaded := readWrittenPlanConfig(t, f.configPath)
		if reloaded.CompactionThreshold != 0.42 {
			t.Errorf("compaction-threshold = %v, want the assessed 0.42", reloaded.CompactionThreshold)
		}
	})

	t.Run("a thin but signature-free assessment writes its fallback", func(t *testing.T) {
		f := newPlanWriteFixture(t, `{"compaction-mode":"off"}`)
		// The fresh install: no log to speak of, so the engine's answer is the
		// reference default and the only row is the mode the rollout starts at.
		// Sufficiency THIN, no signature, a real backend — the exact state an
		// over-wide gate would refuse, locking out the one command meant to
		// bootstrap the config.
		a := compaction.Assessment{
			ShadowPath:  "/home/u/.config/late/compaction-shadow.jsonl",
			LogPresent:  true,
			Decisions:   3,
			Backend:     "gateway",
			CurrentMode: appconfig.CompactionModeOff,
			Sufficiency: compaction.VerdictThin,
			Recommendation: compaction.Recommendation{
				Threshold: 0.35,
				Source:    "reference-default",
				Rationale: "nothing to judge yet, so the documented default stands",
			},
			SuggestedMode: appconfig.CompactionModeShadow,
		}
		plan := buildPlan(&appconfig.Config{ContextSizeTokens: 32768}, rawConfig(t, `{"compaction-mode":"off"}`), a,
			resolvedCompactionKnobs{mode: appconfig.CompactionModeOff, threshold: 0.35, backend: "gateway"})

		if len(plan.Refusals) != 0 {
			t.Fatalf("a thin assessment was refused: %v", plan.Refusals)
		}
		if !hasChangeKey(plan.Changes, planKeyMode) {
			t.Fatalf("the bootstrap plan wrote no mode row: %v", changeActions(plan.Changes))
		}
		written, _, err := applySetupPlan(&appconfig.Config{CompactionMode: appconfig.CompactionModeOff}, plan, nil, f.durableHost(), false)
		if err != nil {
			t.Fatalf("applySetupPlan refused the bootstrap command: %v", err)
		}
		if written != f.configPath {
			t.Errorf("written = %q, want %q", written, f.configPath)
		}
		if got := readWrittenPlanConfig(t, f.configPath).CompactionMode; got != appconfig.CompactionModeShadow {
			t.Errorf("compaction-mode = %q, want shadow", got)
		}
	})
}

// hasChangeKey reports whether one plan row is for `key` — the assertion the
// evidence-gate tests need ("the row is still proposed, the refusal stopped it")
// that changeActions alone makes awkward to read.
func hasChangeKey(changes []configChange, key string) bool {
	for _, change := range changes {
		if change.Key == key {
			return true
		}
	}
	return false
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
	// The names are what flag.Visit reports in the caller (flag.Visit over
	// -compaction-threshold plus the -compaction-mode override in main.go): bare
	// flag names, no leading dash.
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
		//
		// WHAT IT MAY NOT SAY is the other half of the assertion (finding #F2): the
		// line used to claim the log "was produced by the scripted offline scorer",
		// which is a story about the file's history that this run cannot observe —
		// the log outlives the backend that wrote it. It may only say what the
		// scorer in force NOW implies about any threshold derived from the log.
		assertAdvisories(t, plan.Advisories, 1, []string{
			"in force", "scripted", "offline", "plumbing", "cannot be treated as evidence about a real scorer",
		}, []string{"was produced by", "produced by the scripted"})

		// And this plan has NOTHING evidence-derived to write (the recommendation
		// equals the resolved threshold, the mode does not change), so the evidence
		// gate has no key to refuse: the advisory is the whole answer. Refusing a
		// plan that persists no log-derived value is the over-gate this file keeps
		// declining — see the comment on rule (f).
		if len(plan.Refusals) != 0 {
			t.Errorf("Refusals = %v, want none: nothing evidence-derived is being written", plan.Refusals)
		}
	})
}

// --- applying the plan: the refusal matrix -------------------------------------
//
// buildPlan is pure, so every test above holds plain structs and never touches a
// filesystem. applySetupPlan is the write path, so these tests hold the opposite
// contract: a REAL temp tree that must look identical afterwards. An error
// message with a side effect is not a refusal, which is why every case below
// asserts both halves — and why the tree is walked rather than the one file the
// test happened to think about.
//
// The environments are built as configenv.Environment VALUES instead of being
// detected, for the reason config_sync_test.go's readOnlyUserLayerFixture
// documents: the suite runs as root, so a chmod fixture does not fail writes and
// would quietly exercise the durable path instead of the refusal. Durability is a
// fact applySetupPlan is handed, and handing it the fact is the only way
// ReadOnlyMount and EphemeralCopy are testable at all. An unresolvable
// destination needs no fixture either — it is the empty path.

// planWriteFixture is a config home and a workspace inside one temp dir, with the
// sentinel bytes written to config.json ("" leaves the file absent, which is the
// first-install case the empty-plan refusal is about). The `.late` directory is
// deliberately NOT created: "no directory appeared" is only an assertion if it
// was not already there.
type planWriteFixture struct {
	root        string
	configDir   string
	configPath  string // env.LoadedPath
	workspace   string
	projectDir  string // workspace/.late — must stay absent
	projectPath string // env.ProjectPath
	sentinel    string
	baseline    []string // every path under root at construction time
}

func newPlanWriteFixture(t *testing.T, sentinel string) *planWriteFixture {
	t.Helper()
	root := t.TempDir()
	f := &planWriteFixture{
		root:      root,
		configDir: filepath.Join(root, "config", "late"),
		workspace: filepath.Join(root, "workspace"),
		sentinel:  sentinel,
	}
	f.configPath = filepath.Join(f.configDir, "config.json")
	f.projectDir = filepath.Join(f.workspace, ".late")
	f.projectPath = filepath.Join(f.projectDir, "podman-config.json")
	if err := os.MkdirAll(f.configDir, 0o700); err != nil {
		t.Fatalf("MkdirAll(%s): %v", f.configDir, err)
	}
	if err := os.MkdirAll(f.workspace, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", f.workspace, err)
	}
	if sentinel != "" {
		writeConfigFile(t, f.configPath, sentinel)
	}
	f.baseline = planTreePaths(t, f.root)
	return f
}

// environment builds the Environment VALUE for a run: `durability` is what a
// write to the user layer would do here, and projectWritable is the workspace's
// own answer (the pair syncDestinationFate reads, never re-derived by hand).
func (f *planWriteFixture) environment(durability configenv.Durability, projectWritable bool) configenv.Environment {
	return configenv.Environment{
		ConfigDir:   f.configDir,
		LoadedPath:  f.configPath,
		Durability:  durability,
		Writable:    durability == configenv.DurableHome,
		Workspace:   f.workspace,
		ProjectPath: f.projectPath,
		Layers: []configenv.LayerInfo{
			{
				Layer:    configenv.LayerUser,
				Path:     f.configPath,
				Exists:   f.sentinel != "",
				Writable: durability == configenv.DurableHome,
			},
			{
				Layer:    configenv.LayerProject,
				Path:     f.projectPath,
				Exists:   false,
				Writable: projectWritable,
			},
		},
	}
}

// durableHost is the ordinary host: both layers could persist a write, so a
// refusal in those tests can only have come from the matrix itself.
func (f *planWriteFixture) durableHost() configenv.Environment {
	return f.environment(configenv.DurableHome, true)
}

// assertNothingTouchedDisk is the half of every case that makes the other half
// mean anything: (a) the config file is absent or byte-identical to the sentinel,
// (b) no *.bak exists anywhere under the root, (c) no .late directory was
// created, and — the claim that subsumes the two of them and catches what nobody
// thought to name — not one path appeared or disappeared under the root.
func (f *planWriteFixture) assertNothingTouchedDisk(t *testing.T) {
	t.Helper()

	content, err := os.ReadFile(f.configPath)
	switch {
	case f.sentinel == "":
		if err == nil {
			t.Errorf("the refusal created %s (%q); a refusal must not create a config file", f.configPath, content)
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("ReadFile(%s): %v", f.configPath, err)
		}
	case err != nil:
		t.Fatalf("the refusal lost or broke %s: %v", f.configPath, err)
	case string(content) != f.sentinel:
		t.Errorf("the refusal rewrote %s to %q, want the untouched sentinel %q", f.configPath, content, f.sentinel)
	}

	now := planTreePaths(t, f.root)
	for _, path := range now {
		if strings.HasSuffix(path, ".bak") {
			t.Errorf("a refusal created a backup: %s", path)
		}
		if filepath.Base(path) == ".late" {
			t.Errorf("a refusal created the project config directory: %s", path)
		}
	}
	missing, added := pathDiff(f.baseline, now)
	for _, path := range missing {
		t.Errorf("the refusal deleted %s", path)
	}
	for _, path := range added {
		t.Errorf("the refusal created %s", path)
	}
}

// planTreePaths lists every path under root, sorted, so two walks of an unchanged
// tree compare equal.
func planTreePaths(t *testing.T, root string) []string {
	t.Helper()
	var paths []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		paths = append(paths, path)
		return nil
	})
	if err != nil {
		t.Fatalf("walking %s: %v", root, err)
	}
	sort.Strings(paths)
	return paths
}

// pathDiff returns what `before` has that `after` lost and what `after` gained —
// reported as two lists because "it deleted my config" and "it created a backup"
// are different failures, and one combined diff reads as neither.
func pathDiff(before, after []string) (missing, added []string) {
	have := make(map[string]bool, len(after))
	for _, path := range after {
		have[path] = true
	}
	was := make(map[string]bool, len(before))
	for _, path := range before {
		was[path] = true
	}
	for _, path := range before {
		if !have[path] {
			missing = append(missing, path)
		}
	}
	for _, path := range after {
		if !was[path] {
			added = append(added, path)
		}
	}
	return missing, added
}

// assertPlanRefused is the assertion every refusal in the matrix shares, and
// returns the message for the case-specific words to be checked on. A non-empty
// writtenPath or backupPath is the failure this function exists to catch: the
// message may say "nothing was written" while a rename says otherwise.
func assertPlanRefused(t *testing.T, writtenPath, backupPath string, err error) string {
	t.Helper()
	if err == nil {
		t.Fatalf("expected a refusal, got nil (writtenPath=%q backupPath=%q)", writtenPath, backupPath)
	}
	if writtenPath != "" {
		t.Errorf("writtenPath = %q, want \"\": a refusal writes no file", writtenPath)
	}
	if backupPath != "" {
		t.Errorf("backupPath = %q, want \"\": a refusal takes no backup", backupPath)
	}
	return err.Error()
}

// applyReadyPlan is a plan that has cleared every planner-side rule and has a
// real write to make. Cases that must refuse for their OWN reason start from it,
// so the refusal cannot be an empty plan by accident.
func applyReadyPlan(t *testing.T) setupPlan {
	t.Helper()
	plan := buildPlan(nil, rawConfig(t, `{"compaction-mode":"shadow","compaction-threshold":0.35}`),
		compaction.Assessment{
			CurrentMode: "shadow",
			Recommendation: compaction.Recommendation{
				Threshold: 0.42, // differs from the resolved 0.35, so one row is due
				Source:    "calibrated",
				Rationale: "calibrated at 1% max loss",
			},
		}, resolvedCompactionKnobs{mode: "shadow", threshold: 0.35})
	if len(plan.Changes) == 0 || len(plan.Refusals) != 0 {
		t.Fatalf("fixture plan = %v with refusals %v, want a write and no refusals",
			changeActions(plan.Changes), plan.Refusals)
	}
	return plan
}

// TestApplySetupPlanRefusesWhenTheConfigCouldNotBeRead is refusal 1: the file on
// disk might be perfectly good, but this run never parsed it, so a write would
// replace bytes it never understood. The load error is quoted because it is the
// thing to fix — and it outranks even a degraded config, whose flag is itself a
// symptom of the same failed read.
func TestApplySetupPlanRefusesWhenTheConfigCouldNotBeRead(t *testing.T) {
	f := newPlanWriteFixture(t, `{"theme":"gruvbox","compaction-threshold":`)
	loadErr := errors.New("failed to parse " + f.configPath + ": line 2: unexpected end of JSON input")
	plan := applyReadyPlan(t)

	written, backup, err := applySetupPlan(&appconfig.Config{}, plan, loadErr, f.durableHost(), false)
	msg := assertPlanRefused(t, written, backup, err)

	for _, want := range []string{"line 2: unexpected end of JSON input", f.configPath, "Nothing was written"} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal %q must contain %q", msg, want)
		}
	}
	f.assertNothingTouchedDisk(t)

	t.Run("a load error outranks a degraded config", func(t *testing.T) {
		cfg := &appconfig.Config{Degraded: true}
		written, backup, err := applySetupPlan(cfg, plan, loadErr, f.durableHost(), false)
		msg := assertPlanRefused(t, written, backup, err)
		if !strings.Contains(msg, "could not be read") {
			t.Errorf("refusal %q must be the load-error refusal, not the degraded one", msg)
		}
		f.assertNothingTouchedDisk(t)
	})
}

// TestApplySetupPlanRefusesAPlanThatAlreadyRefused is refusal 2: a plan whose
// Refusals list is non-empty is NOT the plan the user previewed, and writing the
// surviving rows would be a partial edit nobody proposed. The fixture carries both
// a ready row and a refusal, so the refusal is proven to outrank a write rather
// than to coincide with the absence of one.
func TestApplySetupPlanRefusesAPlanThatAlreadyRefused(t *testing.T) {
	f := newPlanWriteFixture(t, `{"compaction-mode":"off","compaction-threshold":0.35}`)
	plan := buildPlan(nil, rawConfig(t, `{"compaction-mode":"off","compaction-threshold":0.35}`),
		compaction.Assessment{
			CurrentMode:   "off",
			SuggestedMode: "shadow", // a row that WOULD be written
			Recommendation: compaction.Recommendation{
				Threshold: 0, // refused by rule (d): config reads 0 as UNSET
				Source:    "calibrated",
			},
		}, resolvedCompactionKnobs{mode: "off", threshold: 0.35})
	if len(plan.Changes) == 0 || len(plan.Refusals) == 0 {
		t.Fatalf("fixture plan = %v with refusals %v, want one row AND one refusal",
			changeActions(plan.Changes), plan.Refusals)
	}

	written, backup, err := applySetupPlan(&appconfig.Config{}, plan, nil, f.durableHost(), false)
	msg := assertPlanRefused(t, written, backup, err)

	// The refusal is QUOTED, not paraphrased: it names the key and the rule, and
	// a summary would drop the part that tells the user what to change.
	if !strings.Contains(msg, plan.Refusals[0]) {
		t.Errorf("refusal %q must quote the planner's own line %q", msg, plan.Refusals[0])
	}
	for _, want := range []string{"Nothing was written", f.configPath} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal %q must contain %q", msg, want)
		}
	}
	f.assertNothingTouchedDisk(t)
}

// TestApplySetupPlanRefusesAnEmptyPlan is refusal 3, and the one refusal whose
// subject is a first-time user: there is no config.json yet, so "nothing to do"
// must mean nothing at all — no file, no directory, no backup. An apply that
// materialises a config while reporting there was nothing to apply is the bug
// this case exists for.
func TestApplySetupPlanRefusesAnEmptyPlan(t *testing.T) {
	// The healthy rollout's answer: config already matches the recommendation.
	empty := buildPlan(nil, rawConfig(t, `{"compaction-mode":"shadow","compaction-threshold":0.35}`),
		compaction.Assessment{
			CurrentMode: "shadow",
			Recommendation: compaction.Recommendation{
				Threshold: 0.35, // matches the resolved knob, so no row is due
				Source:    "reference-default",
			},
		}, resolvedCompactionKnobs{mode: "shadow", threshold: 0.35})
	if len(empty.Changes) != 0 || empty.Summary != planNoChangesSummary {
		t.Fatalf("fixture plan = %v (%q), want an empty plan", changeActions(empty.Changes), empty.Summary)
	}

	t.Run("a first-time user gets no config.json", func(t *testing.T) {
		f := newPlanWriteFixture(t, "") // sentinel "": the file must STAY absent
		written, backup, err := applySetupPlan(&appconfig.Config{}, empty, nil, f.durableHost(), false)
		msg := assertPlanRefused(t, written, backup, err)
		for _, want := range []string{"nothing to apply", f.configPath} {
			if !strings.Contains(strings.ToLower(msg), strings.ToLower(want)) {
				t.Errorf("refusal %q must contain %q", msg, want)
			}
		}
		f.assertNothingTouchedDisk(t)
	})

	t.Run("a project destination gets no .late directory", func(t *testing.T) {
		f := newPlanWriteFixture(t, `{"theme":"gruvbox"}`)
		written, backup, err := applySetupPlan(&appconfig.Config{}, empty, nil, f.durableHost(), true)
		assertPlanRefused(t, written, backup, err)
		if _, statErr := os.Stat(f.projectDir); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("%s exists (os.Stat err = %v); an empty plan must not create the project layer", f.projectDir, statErr)
		}
		f.assertNothingTouchedDisk(t)
	})
}

// TestApplySetupPlanRefusesADegradedConfig is refusal 4, the exact bug class that
// let defaults clobber a hand-edited file: the file on disk was unusable,
// LoadConfig handed back late's own defaults with Degraded set, and saving that
// writes defaults over settings the planner never saw. It must fire with a full
// plan queued behind it — the whole point is that a legitimate-looking write is
// the dangerous one.
func TestApplySetupPlanRefusesADegradedConfig(t *testing.T) {
	f := newPlanWriteFixture(t, `{"theme":"gruvbox","models":[{"nope":true}]}`)
	cfg := &appconfig.Config{Degraded: true}
	plan := applyReadyPlan(t) // non-empty: the guard must outrank a ready write

	written, backup, err := applySetupPlan(cfg, plan, nil, f.durableHost(), false)
	msg := assertPlanRefused(t, written, backup, err)

	for _, want := range []string{"degraded", "defaults", "clobber", "Nothing was written", f.configPath} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal %q must say %q — it has to explain the clobbering it prevented", msg, want)
		}
	}
	f.assertNothingTouchedDisk(t)
}

// TestApplySetupPlanRefusesADestinationThatCannotPersist is refusal 5, told from
// the three angles that matter: a read-only mount (the write fails), a container
// copy (the write SUCCEEDS and evaporates — the expensive one), and a workspace
// that cannot take a write when the project layer was asked for. Each must reuse
// the host guidance `late config sync` renders, which is checked against sync's
// own builders rather than re-typed here: a copy of the sentences would pass this
// test and then drift from it.
func TestApplySetupPlanRefusesADestinationThatCannotPersist(t *testing.T) {
	// The lines shared with sync, taken from the functions that render them.
	sharedGuidance := func(env configenv.Environment) []string {
		lines := []string{
			strings.TrimSuffix(syncCopyBackLine(env.LoadedPath), "\n"),
			strings.SplitN(strings.TrimSuffix(syncHostFixLine("some command"), "\n"), "\n", 2)[0],
		}
		if alt := syncWorkspaceAlternativeLine(env, "re-run with --to project"); alt != "" {
			// The sentence is shared; the opt-in spelling inside it is the
			// caller's own, so the tail from the workspace path on is what has
			// to match.
			if i := strings.Index(alt, "("+env.ProjectPath+")"); i >= 0 {
				lines = append(lines, strings.TrimSuffix(alt[i:], "\n"))
			}
		}
		return lines
	}

	for _, tc := range []struct {
		name       string
		durability configenv.Durability
		// want is the durability word the refusal must name, because "read-only"
		// and "container-copy" need different fixes and the user cannot pick one
		// from the word "unwritable".
		want string
	}{
		{name: "read-only mount", durability: configenv.ReadOnlyMount, want: string(configenv.ReadOnlyMount)},
		{name: "throwaway container copy", durability: configenv.EphemeralCopy, want: string(configenv.EphemeralCopy)},
	} {
		t.Run(tc.name+" refuses the user layer", func(t *testing.T) {
			f := newPlanWriteFixture(t, `{"compaction-mode":"shadow","compaction-threshold":0.35}`)
			env := f.environment(tc.durability, true) // the workspace CAN persist
			plan := applyReadyPlan(t)

			written, backup, err := applySetupPlan(&appconfig.Config{}, plan, nil, env, false)
			msg := assertPlanRefused(t, written, backup, err)

			// The fixture must actually put guidance on the table: an empty
			// `shared` list would make the loop below a pass with nothing in it.
			shared := sharedGuidance(env)
			if len(shared) != 3 {
				t.Fatalf("sync renders %q for this environment, want 3 guidance lines", shared)
			}
			for _, want := range append([]string{
				"is not writable here", tc.want, f.configPath, "Nothing was written",
				planSetupApplyHostCommand, planSetupWorkspaceOptIn,
			}, shared...) {
				if !strings.Contains(msg, want) {
					t.Errorf("refusal %q must contain %q", msg, want)
				}
			}
			// The guidance is shared, the command is not: sync's own invocation
			// must not be recommended by a plan that is not sync.
			if strings.Contains(msg, "late config sync") {
				t.Errorf("refusal %q must not tell the user to run `late config sync`", msg)
			}
			f.assertNothingTouchedDisk(t)
		})
	}

	t.Run("a read-only workspace refuses the project layer", func(t *testing.T) {
		// The user layer here is a perfectly durable host — the refusal is about
		// the DESTINATION that was asked for, which is why durability is asked of
		// syncDestinationFate per layer rather than read off env.Durability.
		f := newPlanWriteFixture(t, `{"compaction-mode":"shadow","compaction-threshold":0.35}`)
		env := f.environment(configenv.DurableHome, false)
		plan := applyReadyPlan(t)

		written, backup, err := applySetupPlan(&appconfig.Config{}, plan, nil, env, true)
		msg := assertPlanRefused(t, written, backup, err)

		for _, want := range []string{"is not writable here", f.projectPath, "Nothing was written", planSetupApplyHostCommand} {
			if !strings.Contains(msg, want) {
				t.Errorf("refusal %q must contain %q", msg, want)
			}
		}
		// The copy-back asymmetry and the workspace alternative are USER-layer
		// advice: the project file is exactly what the user asked to write, so
		// offering it back would be a loop.
		if strings.Contains(msg, "nothing ever copies a project file back") || strings.Contains(msg, planSetupWorkspaceOptIn) {
			t.Errorf("refusal %q must not offer user-layer advice to a project-layer refusal", msg)
		}
		f.assertNothingTouchedDisk(t)
	})

	t.Run("a durable home is the case this matrix does not refuse", func(t *testing.T) {
		// The negative control, and the reason the matrix cannot be a stub that
		// always errors: with everything in order the call writes. N7 replaced the
		// not-implemented sentinel here, so this case is now the smallest proof of
		// the happy path — file written, backup taken, no refusal.
		f := newPlanWriteFixture(t, `{"compaction-mode":"shadow","compaction-threshold":0.35}`)
		plan := applyReadyPlan(t)

		written, backup, err := applySetupPlan(&appconfig.Config{}, plan, nil, f.durableHost(), false)
		if err != nil {
			t.Fatalf("a durable destination with a ready plan must write, got %v", err)
		}
		if written != f.configPath {
			t.Errorf("writtenPath = %q, want %q", written, f.configPath)
		}
		if backup != f.configPath+".bak" {
			t.Errorf("backupPath = %q, want %q", backup, f.configPath+".bak")
		}
		content, err := os.ReadFile(f.configPath)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", f.configPath, err)
		}
		if !strings.Contains(string(content), `"compaction-threshold": 0.42`) {
			t.Errorf("the written file does not carry the planned threshold:\n%s", content)
		}
		back, err := os.ReadFile(backup)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", backup, err)
		}
		if string(back) != f.sentinel {
			t.Errorf("backup = %q, want the original bytes %q", back, f.sentinel)
		}
	})

	t.Run("an unresolvable destination refuses before anything else", func(t *testing.T) {
		// No config dir and no workspace: the empty path is how this is expressed,
		// and it is answered first — a refusal that cannot name a file cannot be
		// improved by a second opinion about the plan.
		f := newPlanWriteFixture(t, `{"compaction-mode":"shadow","compaction-threshold":0.35}`)
		env := f.durableHost()
		env.LoadedPath = ""
		env.ProjectPath = ""
		plan := applyReadyPlan(t)

		written, backup, err := applySetupPlan(&appconfig.Config{}, plan, nil, env, false)
		msg := assertPlanRefused(t, written, backup, err)
		if !strings.Contains(msg, "no config directory or workspace could be resolved") {
			t.Errorf("refusal %q must say no config directory or workspace could be resolved", msg)
		}
		f.assertNothingTouchedDisk(t)
	})
}

// --- the write path (N7) -----------------------------------------------------
//
// Everything above is the refusal matrix, and every case there is proven with
// "nothing on disk changed". These are the other half: a plan that clears the
// matrix DOES touch disk, and the promises that matter there are different — the
// bytes it replaces survive in a backup, the file that appears is one config will
// load WITHOUT a warning, a failure part-way through leaves the caller holding
// exactly what it handed over, and the caller's own Config can never be the
// reason a file says something it was not told to (nor the other way round).

// fullSetupPlan is a plan with one row of every value type a write has to spell:
// a quoted string (mode), a bare number (threshold), a JSON object (thresholds),
// booleans, integers and a JSON array (the whole Step 4.1 starter set). raw is
// nil — a destination that says nothing — so rule (e) proposes every starter key,
// and no override is dropped, so the plan carries no Refusal and reaches the
// write instead of stopping at the matrix.
func fullSetupPlan(t *testing.T) setupPlan {
	t.Helper()
	plan := buildPlan(nil, nil, compaction.Assessment{
		CurrentMode:   "shadow",
		SuggestedMode: appconfig.CompactionModeEnabled,
		Recommendation: compaction.Recommendation{
			Threshold: 0.42,
			Source:    "calibrated",
			Rationale: "calibrated at 1% max loss",
			Overrides: map[string]float64{"tool:read": 0.2, "tool:write": 0.35},
		},
	}, resolvedCompactionKnobs{mode: "shadow", threshold: 0.35})
	// mode + threshold + thresholds + the ten starter keys.
	if len(plan.Refusals) != 0 || len(plan.Changes) != 13 {
		t.Fatalf("fixture plan = %d rows %v with refusals %v, want 13 rows and no refusals",
			len(plan.Changes), changeActions(plan.Changes), plan.Refusals)
	}
	return plan
}

// TestBuildPlanEveryChangeCarriesWritableRaw pins the invariant applySetupPlan
// writes against: every row buildPlan emits carries the exact JSON text
// config.json will hold. Display cells are lossy in both directions —
// compaction-gate-on prints bare `keep` while the file needs `"keep"`, and a
// thresholds cell prints `tool:read=0.2` which is not JSON at all — so a writer
// that reconstructed values from New would have to re-guess every type.
func TestBuildPlanEveryChangeCarriesWritableRaw(t *testing.T) {
	plan := fullSetupPlan(t)

	// The spelled-out expectations are the point, not a restatement of the code:
	// they are what the file will literally contain, quoting and all.
	wantRaw := map[string]string{
		planKeyMode:                              `"enabled"`, // a string is quoted in the file, not on the table
		planKeyThreshold:                         `0.42`,      // the same 'g' text the row prints
		planKeyThresholds:                        `{"tool:read":0.2,"tool:write":0.35}`,
		"compaction-profile":                     `true`,
		"compaction-max-elide-percent":           `70`,
		"compaction-protected-floor":             `5`,
		"compaction-injection-threshold-percent": `80`,
		"compaction-quarantine-rejected":         `true`,
		"compaction-gate-on":                     `"keep"`,
		"compaction-protected-roles":             `["change_site","evidence"]`,
		"compaction-retrieval":                   `true`,
		planKeyAutocompact:                       `true`,
		"jev-autocompact-percent":                `99`,
	}

	staged := &appconfig.Config{}
	for _, change := range plan.Changes {
		if len(change.NewRaw) == 0 {
			t.Errorf("%s: empty NewRaw; every Change must carry the JSON it writes", change.Key)
			continue
		}
		if !json.Valid(change.NewRaw) {
			t.Errorf("%s: NewRaw %s is not valid JSON", change.Key, change.NewRaw)
			continue
		}
		var value any
		if err := json.Unmarshal(change.NewRaw, &value); err != nil {
			t.Errorf("%s: NewRaw %s does not unmarshal: %v", change.Key, change.NewRaw, err)
		}
		if want, ok := wantRaw[change.Key]; ok {
			if got := string(change.NewRaw); got != want {
				t.Errorf("%s: NewRaw = %s, want %s", change.Key, got, want)
			}
		} else {
			t.Errorf("%s: not in the expected-key table; add it (a row nobody pinned is a row nobody checked)", change.Key)
		}
		// The value must fit the field the key names — a plan that spells a bool
		// as a string is caught here, not by a file the user cannot load.
		if err := setConfigFieldFromRaw(staged, change.Key, change.NewRaw); err != nil {
			t.Errorf("%s: NewRaw %s cannot be applied to the Config field: %v", change.Key, change.NewRaw, err)
		}
	}

	// Round trip: marshalling what staging produced must reproduce each row's
	// NewRaw, which is the claim "NewRaw is what the file holds" reduced to
	// something a test can see without a filesystem.
	writtenValues := configDocumentValues(staged)
	for _, change := range plan.Changes {
		got, ok := writtenValues[change.Key]
		if !ok {
			t.Errorf("%s: missing from the marshalled config, so SaveConfigTo would drop it", change.Key)
			continue
		}
		if configCanonicalValue(got) != configCanonicalValue(change.NewRaw) {
			t.Errorf("%s: config.json would hold %s, the plan promised %s", change.Key, configCompact(got), configCompact(change.NewRaw))
		}
	}
}

// readWrittenPlanConfig loads a file applySetupPlan wrote. It is deliberately NOT
// appconfig.LoadConfig, which CREATES a config.json when the file is missing (and
// would turn a "no file was written" assertion into a passing one), and it is
// deliberately strict: a file the writer left behind that does not parse is a
// test failure at the spot, not a zero value to compare against.
func readWrittenPlanConfig(t *testing.T, path string) *appconfig.Config {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	var cfg appconfig.Config
	if err := json.Unmarshal(content, &cfg); err != nil {
		t.Fatalf("the written file does not parse: %v\n%s", err, content)
	}
	return &cfg
}

// assertWrittenPlanConfigReadsBack is the data-loss check, mirrored from
// calibrate_cli_test.go:85-91: every written key must resolve to the value the
// plan proposed AND every resolver must return an EMPTY warning. A value config
// quietly rejects is the worst outcome this command could produce — apply reports
// success, the file carries the key, and the next run behaves as if it had never
// been written.
func assertWrittenPlanConfigReadsBack(t *testing.T, cfg *appconfig.Config) {
	t.Helper()
	if mode, warning := appconfig.ResolveCompactionMode(cfg); mode != appconfig.CompactionModeEnabled || warning != "" {
		t.Errorf("ResolveCompactionMode() = (%q, %q), want (\"enabled\", \"\")", mode, warning)
	}
	if got, warning := appconfig.ResolveCompactionScoreThreshold(cfg, 0); got != 0.42 || warning != "" {
		t.Errorf("ResolveCompactionScoreThreshold() = (%v, %q), want (0.42, \"\")", got, warning)
	}
	thresholds, warning := appconfig.ResolveCompactionThresholds(cfg)
	if warning != "" {
		t.Errorf("ResolveCompactionThresholds() warned: %q", warning)
	}
	if len(thresholds) != 2 || thresholds["tool:read"] != 0.2 || thresholds["tool:write"] != 0.35 {
		t.Errorf("ResolveCompactionThresholds() = %v, want tool:read=0.2 and tool:write=0.35", thresholds)
	}
	if got, warning := appconfig.ResolveCompactionProfile(cfg); !got || warning != "" {
		t.Errorf("ResolveCompactionProfile() = (%v, %q), want (true, \"\")", got, warning)
	}
	if got, warning := appconfig.ResolveCompactionMaxElidePercent(cfg); got != 70 || warning != "" {
		t.Errorf("ResolveCompactionMaxElidePercent() = (%v, %q), want (70, \"\")", got, warning)
	}
	if got, warning := appconfig.ResolveCompactionProtectedFloor(cfg); got != 5 || warning != "" {
		t.Errorf("ResolveCompactionProtectedFloor() = (%v, %q), want (5, \"\")", got, warning)
	}
	if got, warning := appconfig.ResolveCompactionInjectionThresholdPercent(cfg); got != 80 || warning != "" {
		t.Errorf("ResolveCompactionInjectionThresholdPercent() = (%v, %q), want (80, \"\")", got, warning)
	}
	if got, warning := appconfig.ResolveCompactionGateOn(cfg); got != "keep" || warning != "" {
		t.Errorf("ResolveCompactionGateOn() = (%q, %q), want (\"keep\", \"\")", got, warning)
	}
	roles, warning := appconfig.ResolveCompactionProtectedRoles(cfg)
	if warning != "" {
		t.Errorf("ResolveCompactionProtectedRoles() warned: %q", warning)
	}
	if !reflect.DeepEqual(roles, []string{"change_site", "evidence"}) {
		t.Errorf("ResolveCompactionProtectedRoles() = %v, want [change_site evidence]", roles)
	}
	if got, warning := appconfig.ResolveCompactionRetrieval(cfg); !got || warning != "" {
		t.Errorf("ResolveCompactionRetrieval() = (%v, %q), want (true, \"\")", got, warning)
	}
	if enabled, percent, warning := appconfig.ResolveAutocompact(cfg); !enabled || percent != 99 || warning != "" {
		t.Errorf("ResolveAutocompact() = (%v, %v, %q), want (true, 99, \"\")", enabled, percent, warning)
	}
	// The one *bool in the starter set: absent reads as the reference default, so
	// a write that dropped it would be invisible to every other check here.
	if got := appconfig.ResolveCompactionQuarantineRejected(cfg); got == nil || !*got {
		t.Errorf("ResolveCompactionQuarantineRejected() = %v, want a non-nil true", got)
	}
}

// TestApplySetupPlanWritesThePlanAndBacksUpTheOriginal is the happy path against
// a real config root: the file is replaced at 0600, the bytes it replaces are
// byte-identical in the backup, the new file reloads clean, and a key the plan
// never mentioned survives — because the write is the caller's config plus the
// plan, not the plan alone.
func TestApplySetupPlanWritesThePlanAndBacksUpTheOriginal(t *testing.T) {
	f := newPlanWriteFixture(t, `{"theme":"gruvbox","compaction-mode":"shadow","compaction-threshold":0.35}`)
	env := f.durableHost()
	plan := fullSetupPlan(t)
	cfg := &appconfig.Config{Theme: "gruvbox", CompactionMode: "shadow", CompactionThreshold: 0.35}

	written, backup, err := applySetupPlan(cfg, plan, nil, env, false)
	if err != nil {
		t.Fatalf("applySetupPlan: %v", err)
	}
	if written != f.configPath {
		t.Errorf("writtenPath = %q, want %q", written, f.configPath)
	}
	if backup != f.configPath+".bak" {
		t.Errorf("backupPath = %q, want %q", backup, f.configPath+".bak")
	}

	info, err := os.Stat(f.configPath)
	if err != nil {
		t.Fatalf("Stat(%s): %v", f.configPath, err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("the written file is mode %O, want 0600 (a config carries model keys)", info.Mode().Perm())
	}
	backed, err := os.ReadFile(backup)
	if err != nil {
		t.Fatalf("the backup is missing: %v", err)
	}
	if string(backed) != f.sentinel {
		t.Errorf("backup = %q, want the original bytes %q", backed, f.sentinel)
	}
	if backupInfo, err := os.Stat(backup); err != nil {
		t.Fatalf("Stat(%s): %v", backup, err)
	} else if backupInfo.Mode().Perm() != 0o600 {
		t.Errorf("the backup is mode %O, want 0600 (it holds the same model keys)", backupInfo.Mode().Perm())
	}

	// The reload IS the assertion that matters: 13 keys written is worth nothing
	// if config rejects every one of them with a warning and runs on defaults.
	reloaded := readWrittenPlanConfig(t, f.configPath)
	assertWrittenPlanConfigReadsBack(t, reloaded)
	if reloaded.Theme != "gruvbox" {
		t.Errorf("theme = %q, want gruvbox: the plan writes its rows, not a blank config", reloaded.Theme)
	}

	// The tail is sync's scope sentence, reused rather than paraphrased, so one
	// container is not told two stories about what a write reaches.
	for _, layer := range []string{string(configenv.LayerUser), string(configenv.LayerProject)} {
		footer := applyScopeFooter(env, written, layer)
		if !strings.Contains(footer, written) {
			t.Errorf("footer %q must name the file that was written", footer)
		}
		if want := syncWhatDidNotChange(env, layer); !strings.Contains(footer, want) {
			t.Errorf("footer %q must reuse sync's scope line %q verbatim", footer, want)
		}
	}
}

// TestApplySetupPlanWriteFailureLeavesEverythingAlone covers the ways a write can
// fail AFTER the matrix said yes, and every one of them must cost the user
// nothing: a plan row that cannot be written at all (refused before any
// filesystem access), a destination whose bytes cannot be read into a backup (so
// the write aborts with nothing replaced), and a SaveConfigTo failure (cfg
// exactly as it arrived, not one byte of the destination changed, no stray file
// left behind). The sub-cases run in the order the write does.
func TestApplySetupPlanWriteFailureLeavesEverythingAlone(t *testing.T) {
	t.Run("a row with no raw value at all is refused before the backup", func(t *testing.T) {
		// A row missing its raw value is a BUG, not a no-op: skipping it would
		// report "13 change(s)" while writing 12, and the user would have no way to
		// learn which one never landed. So the whole write is refused, and it is
		// refused while refusing is still free — no backup, no temp file, no
		// directory, and every refusal from the matrix still ahead of it.
		f := newPlanWriteFixture(t, `{"compaction-mode":"shadow","compaction-threshold":0.35}`)
		plan := fullSetupPlan(t)
		broken := plan.Changes[0]
		broken.NewRaw = nil
		plan.Changes[0] = broken

		written, backup, err := applySetupPlan(&appconfig.Config{}, plan, nil, f.durableHost(), false)
		msg := assertPlanRefused(t, written, backup, err)
		for _, want := range []string{broken.Key, "carries no JSON value", "Nothing was written"} {
			if !strings.Contains(msg, want) {
				t.Errorf("refusal %q must contain %q", msg, want)
			}
		}
		f.assertNothingTouchedDisk(t)
	})

	t.Run("a row whose raw value is not JSON is refused before the backup", func(t *testing.T) {
		f := newPlanWriteFixture(t, `{"compaction-mode":"shadow","compaction-threshold":0.35}`)
		plan := fullSetupPlan(t)
		broken := plan.Changes[0]
		broken.NewRaw = json.RawMessage(`{"unterminated":`)
		plan.Changes[0] = broken

		written, backup, err := applySetupPlan(&appconfig.Config{}, plan, nil, f.durableHost(), false)
		msg := assertPlanRefused(t, written, backup, err)
		for _, want := range []string{broken.Key, "is not valid JSON", "Nothing was written"} {
			if !strings.Contains(msg, want) {
				t.Errorf("refusal %q must contain %q", msg, want)
			}
		}
		f.assertNothingTouchedDisk(t)
	})

	t.Run("a destination that cannot be backed up is not written to", func(t *testing.T) {
		// The backup comes first, so a file whose bytes cannot be read stops the
		// whole write. chmod cannot arrange this (the suite runs as root), but a
		// DIRECTORY where config.json should be is unreadable in a way nobody can
		// fix by accident — and whatever lives inside it must still be there after
		// the refusal.
		f := newPlanWriteFixture(t, "")
		if err := os.Mkdir(f.configPath, 0o700); err != nil {
			t.Fatalf("Mkdir(%s): %v", f.configPath, err)
		}
		precious := filepath.Join(f.configPath, "precious.json")
		if err := os.WriteFile(precious, []byte("the only copy"), 0o600); err != nil {
			t.Fatalf("WriteFile(%s): %v", precious, err)
		}
		baseline := planTreePaths(t, f.root)

		written, backup, err := applySetupPlan(&appconfig.Config{}, fullSetupPlan(t), nil, f.durableHost(), false)
		msg := assertPlanRefused(t, written, backup, err)
		if !strings.Contains(msg, "cannot be read to be backed up") {
			t.Errorf("refusal %q must say the backup could not be made", msg)
		}
		missing, added := pathDiff(baseline, planTreePaths(t, f.root))
		for _, path := range missing {
			t.Errorf("the refused write deleted %s", path)
		}
		for _, path := range added {
			t.Errorf("the refused write created %s (a backup taken before a write that never happened?)", path)
		}
	})

	t.Run("a failed write changes neither the file nor the caller's config", func(t *testing.T) {
		// How to make SaveConfigTo fail in a suite that runs as ROOT, where a
		// chmod 0500 would simply be ignored: put a regular FILE where the
		// destination's parent directory must be. The temp file late writes next
		// to the destination cannot be created under a non-directory, so the
		// failure is real, portable, and needs no privileges to arrange.
		f := newPlanWriteFixture(t, "")
		blocker := filepath.Join(f.root, "not-a-directory")
		blockerBytes := []byte("a regular file, sitting where a config directory must be")
		if err := os.WriteFile(blocker, blockerBytes, 0o600); err != nil {
			t.Fatalf("WriteFile(%s): %v", blocker, err)
		}
		dest := filepath.Join(blocker, "config.json")
		baseline := planTreePaths(t, f.root) // the tree as the call starts

		env := f.durableHost()
		env.LoadedPath = dest
		for i := range env.Layers {
			if env.Layers[i].Layer == configenv.LayerUser {
				env.Layers[i].Path = dest
			}
		}

		cfg := &appconfig.Config{
			Theme:                        "gruvbox",
			CompactionMode:               "shadow",
			CompactionThreshold:          0.35,
			CompactionThresholds:         map[string]float64{"tool:read": 0.9},
			CompactionProtectedRoles:     []string{"evidence"},
			CompactionQuarantineRejected: boolAddr(true),
		}
		pristine := configDeepCopyConfig(cfg)

		written, backup, err := applySetupPlan(cfg, fullSetupPlan(t), nil, env, false)
		msg := assertPlanRefused(t, written, backup, err)
		if !strings.Contains(msg, "failed to write") || !strings.Contains(msg, dest) {
			t.Errorf("refusal %q must name the write that failed and where", msg)
		}
		// The failure has to be the WRITE's own (SaveConfigTo cannot create its
		// temp file under a non-directory). Without this the case could quietly
		// turn into a backup-step refusal and still pass every assertion below.
		if !strings.Contains(msg, "not a directory") {
			t.Errorf("refusal %q must quote the write failure, not an earlier check", msg)
		}
		// The caller's config is not "rolled back", it was never written to: that
		// is why a failure can promise this without keeping a shadow copy.
		if !reflect.DeepEqual(cfg, pristine) {
			t.Errorf("the failed write changed the caller's config:\n got %+v\nwant %+v", cfg, pristine)
		}
		// Nothing at all appeared: no destination, no backup, no abandoned temp
		// file, and the file that blocked the write is untouched.
		missing, added := pathDiff(baseline, planTreePaths(t, f.root))
		for _, path := range missing {
			t.Errorf("the failed write deleted %s", path)
		}
		for _, path := range added {
			t.Errorf("the failed write created %s", path)
		}
		if content, err := os.ReadFile(blocker); err != nil || !bytes.Equal(content, blockerBytes) {
			t.Errorf("%s changed (err %v): %q", blocker, err, content)
		}
	})
}

// boolAddr is the address of a bool, for the one *bool field a test hands to the
// writer (compaction-quarantine-rejected) whose absence and falseness are
// different states.
func boolAddr(v bool) *bool { return &v }

// TestApplySetupPlanCommitsWrittenValuesBackToTheCaller pins the freshness
// discipline in both directions. After a successful apply the caller's own Config
// reads what the file says — an in-process read must not disagree with the bytes
// the user just approved. And nothing is aliased: the maps and slices the caller
// handed over were never written into during staging, and mutating the committed
// config afterwards cannot reach a file that is already written.
func TestApplySetupPlanCommitsWrittenValuesBackToTheCaller(t *testing.T) {
	f := newPlanWriteFixture(t, `{"theme":"gruvbox","compaction-mode":"shadow","compaction-threshold":0.35}`)

	// Values the caller owns, kept under a handle so "staging wrote through into
	// the caller's own map" is an observable failure rather than a theory.
	ownThresholds := map[string]float64{"tool:read": 0.9}
	ownRoles := []string{"evidence"}
	cfg := &appconfig.Config{
		Theme:                    "gruvbox",
		CompactionMode:           "shadow",
		CompactionThreshold:      0.35,
		CompactionThresholds:     ownThresholds,
		CompactionProtectedRoles: ownRoles,
	}

	written, _, err := applySetupPlan(cfg, fullSetupPlan(t), nil, f.durableHost(), false)
	if err != nil {
		t.Fatalf("applySetupPlan: %v", err)
	}

	// Committed: the caller's config now agrees with the file, key by key.
	if cfg.CompactionMode != appconfig.CompactionModeEnabled {
		t.Errorf("cfg.CompactionMode = %q, want enabled: an in-process read must match the file", cfg.CompactionMode)
	}
	if cfg.CompactionThreshold != 0.42 {
		t.Errorf("cfg.CompactionThreshold = %v, want 0.42", cfg.CompactionThreshold)
	}
	if len(cfg.CompactionThresholds) != 2 || cfg.CompactionThresholds["tool:read"] != 0.2 || cfg.CompactionThresholds["tool:write"] != 0.35 {
		t.Errorf("cfg.CompactionThresholds = %v, want the planned pair", cfg.CompactionThresholds)
	}
	if !reflect.DeepEqual(cfg.CompactionProtectedRoles, []string{"change_site", "evidence"}) {
		t.Errorf("cfg.CompactionProtectedRoles = %v, want [change_site evidence]", cfg.CompactionProtectedRoles)
	}
	if cfg.CompactionQuarantineRejected == nil || !*cfg.CompactionQuarantineRejected {
		t.Errorf("cfg.CompactionQuarantineRejected = %v, want a non-nil true", cfg.CompactionQuarantineRejected)
	}
	// Direction 1: staging never reached through into the caller's own map or
	// slice — it applied the plan to a deep copy.
	if len(ownThresholds) != 1 || ownThresholds["tool:read"] != 0.9 {
		t.Errorf("staging wrote through into the caller's own map: %v", ownThresholds)
	}
	if !reflect.DeepEqual(ownRoles, []string{"evidence"}) {
		t.Errorf("staging wrote through into the caller's own slice: %v", ownRoles)
	}

	// Direction 2: what the caller does with its config afterwards cannot reach
	// the file. Every mutable type the commit handed back is poked, and the bytes
	// must not move.
	before, err := os.ReadFile(written)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", written, err)
	}
	cfg.CompactionMode = "off"
	cfg.CompactionThresholds["tool:read"] = 0.05
	delete(cfg.CompactionThresholds, "tool:write")
	cfg.CompactionProtectedRoles[0] = "noise"
	if cfg.CompactionQuarantineRejected != nil {
		*cfg.CompactionQuarantineRejected = false
	}
	ownRoles[0] = "reference"
	ownThresholds["tool:write"] = 0.99

	after, err := os.ReadFile(written)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", written, err)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("mutating the caller's config changed the written file:\n%s\n---\n%s", before, after)
	}
	// And the committed values are the plan's, not a window onto the caller's
	// originals: poking those must not have rewritten what cfg now holds.
	if len(cfg.CompactionThresholds) != 1 || cfg.CompactionThresholds["tool:read"] != 0.05 {
		t.Errorf("cfg.CompactionThresholds aliases the caller's original map: %v", cfg.CompactionThresholds)
	}
	if cfg.CompactionProtectedRoles[0] != "noise" {
		t.Errorf("cfg.CompactionProtectedRoles aliases the caller's original slice: %v", cfg.CompactionProtectedRoles)
	}
	// The file still reads back as the plan wrote it, warnings and all.
	assertWrittenPlanConfigReadsBack(t, readWrittenPlanConfig(t, written))
}

// TestApplySetupPlanFreshInstallCreatesTheFileWithoutABackup is the first-run
// case: no config.json, no `.late` directory, and no loaded config in memory at
// all. Nothing may be invented except the file that was asked for — a backup of a
// file that never existed is a lie in the user's config directory — and the
// directory late creates for a project config is 0700, the policy SaveConfigTo
// documents for a path late owns but a repository does not.
func TestApplySetupPlanFreshInstallCreatesTheFileWithoutABackup(t *testing.T) {
	f := newPlanWriteFixture(t, "") // no config.json anywhere; `.late` deliberately absent
	if _, err := os.Stat(f.projectDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s exists (err %v); the fixture must start with no project config directory", f.projectDir, err)
	}
	plan := fullSetupPlan(t)

	written, backup, err := applySetupPlan(nil, plan, nil, f.durableHost(), true)
	if err != nil {
		t.Fatalf("applySetupPlan: %v", err)
	}
	if written != f.projectPath {
		t.Errorf("writtenPath = %q, want %q", written, f.projectPath)
	}
	if backup != "" {
		t.Errorf("backupPath = %q, want \"\": a destination that does not exist has nothing to back up", backup)
	}
	info, err := os.Stat(f.projectPath)
	if err != nil {
		t.Fatalf("Stat(%s): %v", f.projectPath, err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("the new file is mode %O, want 0600", info.Mode().Perm())
	}
	dirInfo, err := os.Stat(f.projectDir)
	if err != nil {
		t.Fatalf("Stat(%s): %v", f.projectDir, err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Errorf("the created %s is mode %O, want 0700", f.projectDir, dirInfo.Mode().Perm())
	}
	for _, path := range planTreePaths(t, f.root) {
		if strings.HasSuffix(path, ".bak") {
			t.Errorf("a fresh install created a backup of nothing: %s", path)
		}
	}
	// Every planned key survives a reload — the whole reason a nil cfg stages as
	// a fresh Config rather than writing "null" or an empty document.
	assertWrittenPlanConfigReadsBack(t, readWrittenPlanConfig(t, f.projectPath))

	t.Run("a key late does not declare does not survive the write", func(t *testing.T) {
		// The consequence the N5 advisory warns about, shown on the file rather
		// than in prose: a save marshals the Config struct, so a key from a newer
		// late (or a typo, or another tool) is dropped. It is stated here so the
		// warning and the behaviour cannot drift apart.
		f := newPlanWriteFixture(t, `{"theme":"gruvbox","quantum-tuning":{"warm":true},"compaction-mode":"shadow","compaction-threshold":0.35}`)
		raw := rawConfig(t, f.sentinel)
		plan := buildPlan(nil, raw, compaction.Assessment{
			CurrentMode: "shadow",
			Recommendation: compaction.Recommendation{
				Threshold: 0.42, // differs from the resolved 0.35, so one row is due
				Source:    "calibrated",
			},
		}, resolvedCompactionKnobs{mode: "shadow", threshold: 0.35})
		if len(plan.Changes) != 1 {
			t.Fatalf("plan = %v, want the one threshold row", changeActions(plan.Changes))
		}
		if !strings.Contains(strings.Join(plan.Advisories, "\n"), "saving drops keys late does not know") {
			t.Errorf("the plan must warn before deleting anything; advisories: %v", plan.Advisories)
		}

		cfg := &appconfig.Config{Theme: "gruvbox", CompactionMode: "shadow", CompactionThreshold: 0.35}
		if _, _, err := applySetupPlan(cfg, plan, nil, f.durableHost(), false); err != nil {
			t.Fatalf("applySetupPlan: %v", err)
		}
		keys, err := configenv.RawLayerValues(f.configPath)
		if err != nil {
			t.Fatalf("RawLayerValues(%s): %v", f.configPath, err)
		}
		if _, ok := keys["quantum-tuning"]; ok {
			t.Error("the unknown key survived the write; a save marshals the Config struct, so it cannot")
		}
		if _, ok := keys["theme"]; !ok {
			t.Error("a declared key the plan never mentioned was dropped — the write is cfg plus the plan, not the plan alone")
		}
		if got, warning := appconfig.ResolveCompactionScoreThreshold(readWrittenPlanConfig(t, f.configPath), 0); got != 0.42 || warning != "" {
			t.Errorf("the planned threshold did not survive: (%v, %q), want (0.42, \"\")", got, warning)
		}
	})
}
