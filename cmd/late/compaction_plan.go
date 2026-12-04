// compaction_plan.go holds the "make my config match what this run actually
// did" side of compaction: the snapshot of compaction knobs a normal `late`
// startup resolves, the plan builder that turns that snapshot into config
// edits, and the CLI that previews/applies the plan.
//
// THE INVARIANT this file exists to protect: the planner must never know more
// — or less — about compaction than main.go does. Every knob is read from the
// SAME appconfig.Resolve* functions main.go calls, in the same precedence
// order (flag > config.json > default), so a plan generated in a given working
// tree is exactly the config that run would have honoured. Duplicating a
// default here instead of calling the resolver is the failure mode to avoid:
// the plan would drift the moment a default changes in internal/config.
//
// This step adds the plan type, buildPlan's rules and applySetupPlan's refusal
// matrix — the checks that decide whether a write is allowed at all. The write
// itself is the marked extension point at the foot of applySetupPlan, and the
// CLI arrives in the follow-up steps.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"late/internal/compaction"
	appconfig "late/internal/config"
	"late/internal/configenv"
)

// resolvedCompactionKnobs is the snapshot of everything a normal `late`
// startup resolved for the compaction stage, handed to buildPlan so the
// planner sees EXACTLY what this run would use — including the values that
// came from a CLI flag rather than from config.json, which is why the flag
// overrides are recorded alongside the resolved values.
//
// Field types mirror the resolver signatures in internal/config/config.go
// verbatim; none of the resolvers returns a named/derived type (they return
// plain string, int, float64, bool, []string and map[string]float64), so no
// conversion happens on the way in here.
//
// compactionProtectedRoles (main.go:762, appconfig.ResolveCompactionProtectedRoles,
// []string) is deliberately NOT a field: the setup plan never writes the
// protected-roles key, so carrying it would tempt the planner into proposing
// edits for a key it has no business touching.
type resolvedCompactionKnobs struct {
	// mode is appconfig.ResolveCompactionMode (main.go:720) after the
	// -compaction-mode flag override at main.go:721-730 has been applied,
	// i.e. the stage this run really operates at.
	mode string
	// backend is appconfig.ResolveCompactionBackend (main.go:779): the
	// explicit scorer selection, or "" when config.json is silent and the
	// env path decides.
	backend string
	// gateOn is appconfig.ResolveCompactionGateOn (main.go:758): the
	// free-form gate switch value, validated by the resolver.
	gateOn string
	// threshold is appconfig.ResolveCompactionScoreThreshold (main.go:814),
	// called with the explicitly-passed -compaction-threshold value
	// (main.go:808-813) so flag precedence is already baked in.
	threshold float64
	// thresholds is appconfig.ResolveCompactionThresholds (main.go:766): the
	// per-group score overrides, keyed by "tool:<name>" or
	// "tool:<name>/<kind>" (config.go:1016) — NOT by bare segment kind.
	thresholds map[string]float64
	// maxElide is appconfig.ResolveCompactionMaxElidePercent (main.go:823),
	// in percent.
	maxElide int
	// protectedFloor is appconfig.ResolveCompactionProtectedFloor
	// (main.go:827), in percent.
	protectedFloor int
	// injectionPercent is
	// appconfig.ResolveCompactionInjectionThresholdPercent (main.go:754),
	// in percent.
	injectionPercent int
	// retrieval is appconfig.ResolveCompactionRetrieval (main.go:742): the
	// record-store read side.
	retrieval bool
	// profile is appconfig.ResolveCompactionProfile (main.go:750):
	// profile-at-admission.
	profile bool
	// flagOverrides names the compaction flags that were EXPLICITLY passed
	// for this run — the signal main.go obtains from flag.Visit
	// (main.go:809-813) plus the -compaction-mode branch (main.go:721-730).
	// A knob that arrived from a flag must become an advisory, not a write:
	// the plan would be overwritten on the next invocation anyway.
	flagOverrides []string
	// backendErr is the error from compaction.ResolveBackendEnv
	// (main.go:865) when the run did not select offline scoring, nil
	// otherwise. It explains why mode was downgraded from "enabled" to
	// "shadow" (main.go:866-877), and the plan must not propose persisting a
	// mode the environment cannot support.
	backendErr error
}

// The config keys the core rules can propose an edit for. Named once here
// because a Refusal has to cite the key it refuses to write, and because
// `config show` resolves exactly these three (config_cmd.go's resolver table).
const (
	planKeyMode       = "compaction-mode"
	planKeyThreshold  = "compaction-threshold"
	planKeyThresholds = "compaction-thresholds"
)

// planKeyAutocompact is the starter key the advisory rules have to reason
// about: rule (e) can write it and appconfig.Config.JevAutocompact already
// carries it, so "will auto-compaction be on?" has two sources and the key
// name must be spelled in exactly one place.
const planKeyAutocompact = "jev-autocompact"

// planKeyContextSize is the key whose ABSENCE advisory 3 reports. The plan
// never writes it (a context window is a fact about the user's provider, not
// something a shadow log can argue for), so it appears here only as the thing
// a line tells the user to set.
const planKeyContextSize = "context-size-tokens"

// planNoChangesSummary is the Summary of an empty plan. It is a constant so the
// "nothing to do" answer is the same string everywhere: scripts grep it, and a
// Summary that paraphrased per call would make the grep a lottery.
const planNoChangesSummary = "no changes — config already matches the recommendation"

// The two zero-value refusals. Both cite (0,1] because that is the rule a
// refusal exists to teach: config.json reads 0 as UNSET (silently 0.35) and
// ResolveCompactionThresholds rejects any value outside (0,1], so writing one
// would not "disable" anything — it would be dropped on the next load while
// looking applied. Step 5 rule 2.
const (
	planZeroThresholdRefusal = "refusing to write %s=%s: config reads 0 as UNSET and valid thresholds are (0,1] (Step 5 rule 2), so no global threshold change is proposed"
	planZeroOverrideRefusal  = "refusing to write %s[%q]=%s: config reads 0 as UNSET and valid thresholds are (0,1] (Step 5 rule 2), so that key is dropped from the change"
)

// planStarterKey is one key of the docs' Step 4.1 starter set: the config the
// rollout tells a human to merge in when compaction switches on.
type planStarterKey struct {
	key string
	// value is the literal TEXT config.json will hold, spelled exactly the way
	// renderChanges prints it, because the plan renders through the same
	// renderer `late config diff` uses and the same value must not look like
	// two different values in the two tables. The spelling is not invented
	// here: diff's cells come from configMaskedValue (config_cmd.go:904), which
	// decodes a raw value and hands it to configRenderMasked (config_cmd.go:957)
	// — a Go string prints BARE ("keep", no quotes) and anything structured
	// prints as compact JSON (`["change_site","evidence"]`, brackets and quotes
	// kept), while booleans and numbers print plainly. So the array form here is
	// compact JSON, not the joined-list shape `config show` prints for its own
	// resolved value (config_cmd.go:817 does strings.Join(v, ", ")), because the
	// table this value appears in is renderChanges'.
	value string
	// rationale is the one-line reason, drawn from the per-key bullets of
	// docs/jev-compaction.md:312-318. One line is a hard requirement, not
	// style: renderChanges prints it as the trailing comment of a table row.
	rationale string
}

// planStarterSet is docs/jev-compaction.md:296-307 as Go data, in the order the
// docs list the keys.
//
// It is a SLICE and the order is load-bearing, not incidental: map iteration
// order is randomised, and the plan's promise is that the same config produces
// the same table and the same Summary line every run (scripts grep the Summary,
// and planSummary lists keys in emission order).
//
// `compaction-mode` and `compaction-threshold` are deliberately ABSENT from this
// set even though the docs block carries them: rules (a) and (b) own those two,
// because their values come from the assessment rather than from the docs, and a
// key two rules can write is a key that can be proposed twice.
//
// `compaction-protected-roles` IS here although the plan file's Step-10 key list
// omitted it: the docs' Step 4.1 block carries it, the automated path must
// produce exactly the config the docs tell a human to write, and pinning change
// sites and failure evidence out of reach of score-elision is a safety default —
// the kind nobody remembers to add by hand after the first uncomfortable run.
var planStarterSet = []planStarterKey{
	{
		key: "compaction-profile", value: "true",
		rationale: "profile-at-admission scores keep/injection/type/role/lifetime, which is what quarantine and the role gate act on (Step 4.1)",
	},
	{
		key: "compaction-max-elide-percent", value: "70",
		rationale: "safety tripwire: vetoes score-based elision that would drop more than 70% of one tool output's tokens (Step 4.1)",
	},
	{
		key: "compaction-protected-floor", value: "5",
		rationale: "floor protecting stacktrace and diff segments unless they score below 0.05 (Step 4.1)",
	},
	{
		key: "compaction-injection-threshold-percent", value: "80",
		rationale: "quarantine prompt-injection payloads scoring 0.80 or higher whatever their keep score (Step 4.1)",
	},
	{
		key: "compaction-quarantine-rejected", value: "true",
		rationale: "quarantine segments the scorer firewall refuses to read (HTTP 403) rather than eliding them on an unread score (Step 4.1)",
	},
	{
		key: "compaction-gate-on", value: "keep",
		rationale: "compares the elide threshold against the keep score; role:<name> is the opt-in alternative once profiling is live (Step 4.1)",
	},
	{
		key: "compaction-protected-roles", value: `["change_site","evidence"]`,
		rationale: "pins change sites and failure evidence to floor 0 so they are never score-elided (Step 4.1)",
	},
	{
		key: "compaction-retrieval", value: "true",
		rationale: "recall path: pre-turn digest scoring of compaction-store.jsonl injects up to 5 relevant records without breaking the cache prefix (Step 4.1)",
	},
	{
		key: planKeyAutocompact, value: "true",
		rationale: "runs full-history compaction automatically once context usage crosses jev-autocompact-percent (Step 4.1)",
	},
	{
		key: "jev-autocompact-percent", value: "99",
		rationale: "the context-usage percentage (1-100) that fires auto-compaction; llama.cpp advertises its window, other providers need context-size-tokens (Step 4.1)",
	},
}

// setupPlan is what buildPlan decides: the config edits the shadow-log
// assessment justifies, plus everything the user must be told instead of being
// written.
//
// The three lists are deliberately separate, because they are three different
// promises:
//
//   - Changes is what would be written, and it is renderable by the shared
//     renderChanges — the plan is the same shape `late config diff` prints, so
//     no third "here is what would change" wording exists in late.
//   - Advisories is information the plan acted around (a knob a flag owns, a
//     key that is already set and stays set, a window nobody declared, keys a
//     save would drop). Never a refusal, never a write — and never a line on a
//     healthy plan: every one of them has a condition that a good config simply
//     does not meet, because a note that fires for no reason teaches the reader
//     to skim the rest.
//   - Refusals is a rule that BLOCKED a write. A non-empty Refusals is a hard
//     stop for applySetupPlan: applying a plan that knowingly dropped part of
//     the recommendation would be an edit the user never saw proposed.
//
// An empty list stays nil rather than an empty slice: "there was nothing to
// report" and "there was something to report and it was empty" must not be two
// distinguishable states, and a JSON renderer can then omit the field entirely.
type setupPlan struct {
	// Changes holds one entry per config key the plan would write, in the
	// order the rules emitted them (mode, global threshold, per-group
	// overrides, then the starter set): the order is the reading order of the
	// rollout, not alphabetical.
	Changes []configChange
	// Advisories are single-line notes about state the plan left alone.
	Advisories []string
	// Refusals are single-line notes about writes a rule blocked.
	Refusals []string
	// Summary is the one-line answer: either planNoChangesSummary or
	// "N change(s): key1, key2" naming the keys in emission order.
	Summary string
}

// buildPlan turns "what this run resolved" plus "what the shadow log said" into
// the config edits to propose.
//
// It is a PURE function: no filesystem, no configenv, no config loading, no
// printing. That is what makes the plan testable without a home directory, and
// it is what keeps the read side (this function) from drifting from the write
// side (applySetupPlan, which is the only thing allowed to touch disk). cfg is
// part of the signature because the starter set and the advisories read it (the
// declared-vs-resolved distinction lives there); the core rules below read only
// the resolved snapshot and the assessment.
//
// raw is the DESTINATION FILE's top-level keys — the caller passes what
// configenv.RawLayerValues returned for the file the plan would write — and it
// exists because "is this key already set?" is a question about the file that no
// decoded struct can answer. A bool field's zero value is the same value for
// "absent" and for "explicitly false", `omitempty` then collapses the two into
// identical bytes on the way back out, and Resolve* helpers deliberately report
// both as their default. So a plan that inferred presence from cfg would "keep"
// a user's deliberate `false` in one breath and overwrite it in the next.
// Presence is therefore answered ONLY by raw: a key in that map is set, whatever
// its value says, and a key absent from it is unset however plausible its
// default looks.
//
// The core rules, in emission order:
//
//	(a) mode            — only when assess suggested one AND it differs
//	(b) global threshold — only when the recommendation differs
//	(c) per-group overrides — only when the key set or a value differs
//	(e) Step 4.1 starter set — only when the RESULTING mode is enabled, and
//	    only for keys the file does not already carry
//
// plus the write-boundary guard that ties the numeric rules together: (d) a
// value <= 0 is NEVER emitted. assess promises Threshold > 0 and drops 0-valued
// overrides itself, but a promise checked once at the producer is a promise
// broken by the next producer, so the plan re-checks at the boundary where the
// value would become a file.
//
// (e) runs last of the WRITE rules because setupPlan documents Changes as (mode,
// global threshold, per-group overrides, then the starter set): the rollout
// decides the two knobs the assessment argues for before it fills in the static
// safety net. The advisories are appended after all of them, because one of them
// (the keys a save would drop) is only worth saying when a write is due.
func buildPlan(cfg *appconfig.Config, raw map[string]json.RawMessage, a compaction.Assessment, resolved resolvedCompactionKnobs) setupPlan {
	var plan setupPlan
	// cfg is read only by the advisory block at the end of this function; the
	// write rules below read the resolved snapshot and the assessment alone.
	// raw answers "is this key already set?" for rule (e) and "which keys would a
	// save drop?" for advisory (4); a nil map is a file that says nothing, i.e.
	// every starter key is unset, which is what a fresh config looks like — and,
	// for advisory (4), a file nobody read.

	// --- (a) mode ---
	// SuggestedMode == "" means "no mode change" and is the common answer
	// (enabled mode always says it), so it must not become a row. Suggesting
	// the mode already in force is likewise not a change: the plan is a diff
	// against resolved state, not a restatement of the assessment.
	if a.SuggestedMode != "" && a.SuggestedMode != resolved.mode {
		action, old := planOldString(resolved.mode)
		plan.Changes = append(plan.Changes, configChange{
			Key:       planKeyMode,
			Old:       old,
			New:       a.SuggestedMode,
			Action:    action,
			Rationale: planModeRationale(resolved.mode, a.SuggestedMode),
		})
	}

	// --- (d)/(b) global threshold: the guard outranks the comparison ---
	// Comparing the 'g' renders rather than the float64s is what stops a
	// recommendation of 0.35000000000000003 against a resolved 0.35 from
	// becoming a row: both sides render "0.35", so config.json would hold the
	// same bytes either way. The same render is the New value, so what the
	// preview prints is literally what the write stores.
	switch {
	case a.Recommendation.Threshold <= 0:
		plan.Refusals = append(plan.Refusals, fmt.Sprintf(planZeroThresholdRefusal,
			planKeyThreshold, planFormatFloat(a.Recommendation.Threshold)))
	case planFormatFloat(a.Recommendation.Threshold) != planFormatFloat(resolved.threshold):
		action, old := planOldFloat(resolved.threshold)
		plan.Changes = append(plan.Changes, configChange{
			Key:       planKeyThreshold,
			Old:       old,
			New:       planFormatFloat(a.Recommendation.Threshold),
			Action:    action,
			Rationale: planThresholdRationale(a.Recommendation),
		})
	}

	// --- (c)/(d) per-group overrides ---
	// Split first so the guard decides the change set, not the other way
	// round: dropping the offending keys happens BEFORE the comparison, so a
	// recommendation that only differed by an un-writable value reports no
	// change at all instead of a change that would be rejected on load.
	valid, dropped := planValidOverrides(a.Recommendation.Overrides)
	for _, key := range dropped {
		plan.Refusals = append(plan.Refusals, fmt.Sprintf(planZeroOverrideRefusal,
			planKeyThresholds, key, planFormatFloat(a.Recommendation.Overrides[key])))
	}
	// No valid override means the recommendation says NOTHING about per-group
	// thresholds — which is not a licence to delete the ones in config.json
	// (they came from an earlier calibration the log has not contradicted). So
	// an empty valid set emits no change, and only the refusals above say why.
	if len(valid) > 0 && !planOverridesEqual(valid, resolved.thresholds) {
		action, old := planOldOverrides(resolved.thresholds)
		plan.Changes = append(plan.Changes, configChange{
			Key:       planKeyThresholds,
			Old:       old,
			New:       configFormatFloatMap(valid),
			Action:    action,
			Rationale: planOverridesRationale(a.Recommendation.Source),
		})
	}

	// --- (e) Step 4.1 starter set: fill ONLY what the destination file is silent
	// about (it runs after the core rules because setupPlan documents the
	// starter keys as the tail of the table) ---
	//
	// The gate is the RESULTING mode, not "this plan is the one that flips
	// shadow -> enabled". That widens the plan file's wording on purpose: the
	// user with unset safety keys is usually the one who already enabled
	// compaction by hand, and the whole point of rule (e) is that one command can
	// finish Step 4.1 for them. Every other resulting mode adds NOTHING — no
	// Change and no advisory — because a key the mode keeps inert is not a knob
	// worth editing, and an advisory about it would be noise about a file the
	// user has correctly left alone.
	nextMode := resolved.mode
	if a.SuggestedMode != "" {
		nextMode = a.SuggestedMode
	}
	if nextMode == appconfig.CompactionModeEnabled {
		for _, starter := range planStarterSet {
			if rawValue, present := raw[starter.key]; present {
				// The file already answers this key, so it is NOT touched — a
				// value the user chose (a lower percent, "role:change_site",
				// an explicit false) is a decision this plan has no mandate to
				// undo. The advisory quotes the FILE's own value, never the one
				// we wanted to write, and runs it through the same masking
				// helper renderChanges prints diff cells with, so an advisory
				// can never reveal a credential the inspector would hide.
				planAddAdvisory(&plan, "kept %s = %s (already set)",
					starter.key, configMaskedValue(starter.key, rawValue))
				continue
			}
			// Rule (d) still governs anything reaching config.json from here. No
			// value in planStarterSet can be <= 0 — they are the docs' numbers
			// (70, 5, 80, 99) and two booleans — but they are numbers copied out
			// of a doc rather than derived from a resolver, so a future edit can
			// change them, and the guard that stops 0 looking applied stays the
			// single place that decides.
			plan.Changes = append(plan.Changes, configChange{
				Key:       starter.key,
				Old:       configValueUnset,
				New:       starter.value,
				Action:    configActionSet,
				Rationale: starter.rationale,
			})
		}
	}

	// --- advisories (N5): the five things this plan knows but will NOT write ---
	//
	// Every one of these is INFORMATION, never a configChange and never a
	// refusal: a flag owns the key, the environment cannot support the mode, the
	// key is a fact about the user's provider rather than a recommendation from
	// the shadow log, the write would delete something, the scorer was scripted.
	// None of them is a reason to edit config.json, so none of them may appear in
	// the table — and a healthy run appends nothing at all here (the same
	// discipline TestHealthyConfigProducesNoWarningToast pins on the toast path:
	// a note that fires on a good config is a note the user learns to ignore).
	//
	// All five run through planAddAdvisory, which owns the single-line rule and
	// the de-duplication, and they run AFTER the write rules because advisory (4)
	// may only speak when a write is actually due. Their order among themselves is
	// fixed, not incidental: what the user typed leads, because it explains why the
	// table above may not be what this run honoured. (The "kept … (already set)"
	// notes rule (e) emitted sit in front of them, which keeps each note adjacent
	// to the table rows it is about.)

	// (1) FLAG OVERRIDES. resolved.flagOverrides is main.go's flag.Visit answer
	// (main.go:809-813 plus the -compaction-mode branch), so these are exactly the
	// knobs this run took out of config.json's hands. Writing one is still allowed
	// — the value stored is the value for the next run WITHOUT the flag — but a
	// user who reads "compaction-threshold -> 0.42" and re-runs with
	// -compaction-threshold still on the command line gets the flag's number, not
	// the stored one, and only this note explains that.
	for _, name := range resolved.flagOverrides {
		planAddAdvisory(&plan, "flag -%s was passed on the command line, so it overrides config.json for this run; the plan's written value only takes effect once that flag is dropped", name)
	}

	// (2) BACKEND ERROR. resolved.backendErr is what made main.go downgrade
	// "enabled" to "shadow" (main.go:865-877). Its own text already names the env
	// var and the absolute key-file path (internal/compaction/providers.go:141,
	// :173), so the advisory quotes it rather than paraphrasing a fix that would
	// then disagree with the resolver about where a key lives. The pointed-to
	// remedy is the preflight that vets exactly this: -check-compaction
	// (docs/jev-compaction.md:321).
	if resolved.backendErr != nil {
		planAddAdvisory(&plan, "the compaction backend is unusable (%v); run -check-compaction to vet it, and a mode this environment cannot support is not persisted", resolved.backendErr)
	}

	// (3) MISSING CONTEXT WINDOW. The gate is the RESULTING config — the plan
	// writes jev-autocompact, or the destination already enables it — because the
	// user already running autocompact is the one with the dark trigger today.
	// "Declared" means a positive context-size-tokens at the top level or in any
	// models[] entry (internal/config/config.go:232, :67); a nil cfg declares
	// nothing, exactly as an empty one does, so a plan that turns autocompact on
	// says so even when the caller had no decoded config to hand.
	if planTurnsAutocompactOn(cfg, plan.Changes) && !planDeclaresContextWindow(cfg) {
		planAddAdvisory(&plan, "jev-autocompact would be on while no context window is declared: auto-compaction stays DARK until %s is declared (top level, or per models[] entry), because llama.cpp advertises its window but generic OpenAI-compatible providers often do not", planKeyContextSize)
	}

	// (4) UNKNOWN DESTINATION KEYS. Computed from raw — the destination file's own
	// top-level keys — and deliberately NOT from appconfig.UnknownTopLevelKeys(),
	// which reads only ~/.config/late/config.json and would warn about the wrong
	// file the moment a plan targets the project layer. The consequence is stated
	// because it is real: a save marshals the Config struct, so a key the struct
	// does not declare does not survive the write.
	//
	// syncDroppedKeys (config_sync.go:591) says the same thing for `sync`, but its
	// signature is (configenv.Environment, ...configLayerDocument) and it resolves
	// the user layer through the UnknownTopLevelKeys probe — so it cannot take the
	// plain key list buildPlan holds without dragging an Environment and a path
	// into a function whose whole value is being pure. Same voice, local wording.
	//
	// A file that WAS read answers the question directly, so the doomed keys are
	// listed whatever the plan does with them: they vanish on the next save from any
	// path, not only this one.
	//
	// raw == nil is the opposite case — the caller never read a file, so "no unknown
	// keys" would be a claim about bytes nobody looked at. It says the check was
	// unavailable instead, and ONLY when a write is actually due: that is why this
	// rule sits below the rules that produce plan.Changes. A read-only no-op plan
	// must not warn about a save that will never run.
	switch unknown := planUnknownDestinationKeys(raw); {
	case raw == nil:
		if len(plan.Changes) > 0 {
			planAddAdvisory(&plan, "the unknown-key check was unavailable (no destination file was read); saving drops any key late does not declare")
		}
	case len(unknown) > 0:
		planAddAdvisory(&plan, "saving drops keys late does not know: %s (config is rewritten from the Config struct, so these keys do not survive the write)", strings.Join(unknown, ", "))
	}

	// (5) OFFLINE BACKEND. compaction-backend "offline" scores with a content-hash
	// script (internal/config/config.go:163-170), and -check-compaction passes its
	// stages against it by construction. A shadow log full of scripted scores is
	// proof the plumbing works and nothing else, so a threshold fitted from it must
	// not be read as a calibration — the one sentence here that exists to talk a
	// user OUT of trusting the plan's own evidence.
	if resolved.backend == appconfig.CompactionBackendOffline {
		planAddAdvisory(&plan, "the shadow log was produced by the scripted offline scorer, so any threshold fitted from it is a plumbing check, not evidence about a real scorer")
	}

	plan.Summary = planSummary(plan.Changes)
	return plan
}

// planAddAdvisory appends ONE advisory to the plan, and is the only place
// Advisories grows. Three rules are enforced here rather than at the five call
// sites, because each one is a property of the LIST, not of a line:
//
//   - single line: advisories print in the same report as the change table, and a
//     wrapped line reads as two findings — one of which is a lie. Every input is
//     flattened (leading/trailing whitespace trimmed, internal runs of spaces and
//     newlines collapsed to one space), which is what lets advisory (2) quote an
//     error verbatim even when that error wrapped.
//   - never empty: an advisory with nothing in it would print a blank row.
//   - never twice: two rules can converge on the same sentence (and the flag loop
//     can be handed a name twice by a caller that built it carelessly), and a
//     repeated note reads as a second, independent finding.
//
// First occurrence wins the position; later duplicates are dropped, so the order
// the rules emit is the order the user reads.
func planAddAdvisory(plan *setupPlan, format string, args ...any) {
	line := strings.Join(strings.Fields(fmt.Sprintf(format, args...)), " ")
	if line == "" {
		return
	}
	for _, have := range plan.Advisories {
		if have == line {
			return
		}
	}
	plan.Advisories = append(plan.Advisories, line)
}

// planTurnsAutocompactOn reports whether the config the plan leaves behind would
// run automatic full-history compaction: either the plan is about to write
// jev-autocompact, or the destination config already enables it. Both halves
// matter — the second one is the user who switched autocompact on by hand and has
// a dark trigger right now, which a plan that only looked at its own rows would
// never mention.
func planTurnsAutocompactOn(cfg *appconfig.Config, changes []configChange) bool {
	if cfg != nil && cfg.JevAutocompact {
		return true
	}
	for _, change := range changes {
		if change.Key == planKeyAutocompact {
			return true
		}
	}
	return false
}

// planDeclaresContextWindow reports whether the config declares a context window
// anywhere: the top-level single-model fallback (config.go:232) or a positive
// per-model override in models[] (config.go:67, asked through the config
// package's own ContextSizeOverride so "> 0 is the usable test" is stated once).
// A nil config declares nothing — the same answer an empty one gives, and the
// reason an undeclared window is reported rather than assumed.
func planDeclaresContextWindow(cfg *appconfig.Config) bool {
	if cfg == nil {
		return false
	}
	if cfg.ContextSizeTokens > 0 {
		return true
	}
	for _, model := range cfg.Models {
		if _, ok := model.ContextSizeOverride(); ok {
			return true
		}
	}
	return false
}

// planUnknownDestinationKeys returns the destination file's top-level keys that
// the Config struct does not declare, sorted so the same file produces the same
// line every run (map iteration order would make the advisory re-shuffle between
// two invocations of the same command). The comparison uses
// appconfig.KnownConfigKeys() — derived from the struct's own json tags, so it
// cannot drift from it — applied to the caller's `raw`, rather than through
// appconfig.UnknownTopLevelKeys(), which reads only the user config file and would
// therefore judge the wrong document for a project-layer plan.
//
// A nil raw has no keys, so it returns nil: "unknown" is not the same claim as
// "unread", and the caller distinguishes the two.
func planUnknownDestinationKeys(raw map[string]json.RawMessage) []string {
	known := appconfig.KnownConfigKeys()
	knownSet := make(map[string]bool, len(known))
	for _, key := range known {
		knownSet[key] = true
	}
	var unknown []string
	for key := range raw {
		if !knownSet[key] {
			unknown = append(unknown, key)
		}
	}
	sort.Strings(unknown)
	return unknown
}

// planModeRationale is the single-line reason for a mode row, naming the
// rollout rule that produced the suggestion (internal/compaction/assess.go
// rule 9). It must stay one line: renderChanges prints it as a trailing comment.
func planModeRationale(from, to string) string {
	switch to {
	case appconfig.CompactionModeShadow:
		// Step 3: shadow is where the rollout starts — nothing is scored
		// without it, so while mode is off there is no evidence to gather.
		return "shadow is where the rollout starts and nothing is scored without it (Step 3)"
	case appconfig.CompactionModeEnabled:
		// Step 3.3/3.4: the log is sufficient AND the spread carries no
		// scorer signature, so relocation can start on real scores.
		return "sufficiency is ready and the score spread carries no scorer signature, so relocation can start (Step 3.3/3.4)"
	default:
		// An unrecognised suggestion still gets a row — the assessment said
		// it and the user can judge it — but no rule is invented for it here.
		return "assess suggests the rollout step " + from + " -> " + to
	}
}

// planThresholdRationale carries assess's own one-line justification through to
// the preview, attributed to the precedence tier that produced it. The plan
// invents no reason of its own: a rationale the engine did not say would be a
// second opinion nobody calibrated.
func planThresholdRationale(rec compaction.Recommendation) string {
	switch {
	case rec.Rationale != "" && rec.Source != "":
		return rec.Rationale + " [source: " + rec.Source + "]"
	case rec.Rationale != "":
		return rec.Rationale
	case rec.Source != "":
		return "source: " + rec.Source
	default:
		return ""
	}
}

// planOverridesRationale attributes the per-group row to the tier that produced
// it. assess's Rationale line justifies the GLOBAL threshold number, so
// reprinting it above a row about per-group keys would credit the wrong value;
// the tier name is the whole honest statement here ("Overrides" only exists
// when the calibrated tier won).
func planOverridesRationale(source string) string {
	if source == "" {
		return ""
	}
	return "per-group thresholds [source: " + source + "]"
}

// planFormatFloat is the ONE float rendering in a plan. 'g' with -1 precision
// is the shortest representation that round-trips, which is what keeps 0.42
// printing as "0.42" instead of "0.4200000000000001" — and because the same
// call feeds both the comparison and the New value, a row cannot be printed for
// a difference the file would not show.
func planFormatFloat(v float64) string {
	return strconv.FormatFloat(v, 'g', -1, 64)
}

// planOldString maps a resolved string onto the (action, old) pair of the
// shared change vocabulary: an empty resolved value is a key the file does not
// carry, which is a "set"; anything else is a "change".
func planOldString(value string) (action, old string) {
	if value == "" {
		return configActionSet, configValueUnset
	}
	return configActionChange, value
}

// planOldFloat is planOldString for a threshold, where "absent" is the 0 the
// resolver documents as its unset sentinel.
func planOldFloat(value float64) (action, old string) {
	if value <= 0 {
		return configActionSet, configValueUnset
	}
	return configActionChange, planFormatFloat(value)
}

// planOldOverrides is planOldString for the per-group map; the render is the
// same deterministic one `config show` prints, so a thresholds row reads
// identically in `diff`, `show` and the setup plan.
func planOldOverrides(values map[string]float64) (action, old string) {
	if len(values) == 0 {
		return configActionSet, configValueUnset
	}
	return configActionChange, configFormatFloatMap(values)
}

// planValidOverrides splits a recommendation's overrides into the values a
// config.json write can carry and the keys it cannot, naming the unusable ones
// in sorted order so a refusal list is byte-identical across runs (map
// iteration order is not, and a plan whose refusals reshuffled would read as a
// different plan).
func planValidOverrides(overrides map[string]float64) (valid map[string]float64, dropped []string) {
	for key, value := range overrides {
		if value <= 0 {
			dropped = append(dropped, key)
			continue
		}
		if valid == nil {
			valid = make(map[string]float64, len(overrides))
		}
		valid[key] = value
	}
	sort.Strings(dropped)
	return valid, dropped
}

// planOverridesEqual compares the two maps the way the plan means "the same":
// the same key set, and every value identical under planFormatFloat. Comparing
// formatted values is what makes 0.2 and 0.20000000000000001 the same override,
// for the same reason the scalar comparison does.
func planOverridesEqual(want, have map[string]float64) bool {
	if len(want) != len(have) {
		return false
	}
	for key, value := range want {
		got, ok := have[key]
		if !ok || planFormatFloat(got) != planFormatFloat(value) {
			return false
		}
	}
	return true
}

// planSummary is the one-line answer, naming the keys in the order the rules
// emitted them so the Summary and the table read the same way.
func planSummary(changes []configChange) string {
	if len(changes) == 0 {
		return planNoChangesSummary
	}
	keys := make([]string, 0, len(changes))
	for _, change := range changes {
		keys = append(keys, change.Key)
	}
	return fmt.Sprintf("%d change(s): %s", len(changes), strings.Join(keys, ", "))
}

// --- applying a plan ----------------------------------------------------------
//
// applySetupPlan is the ONE write path for a compaction setup plan: the future
// menu (N16) and `-compaction-setup-apply` (N11) both call it, so "the menu is
// safer than the flag" cannot be true, and neither can "the flag is riskier
// than the menu". This step is the refusal matrix: everything that must be true
// BEFORE a byte is written. The write itself is the marked extension point at
// the foot of the function.
//
// THE RULE THAT MAKES THE ORDER MATTER: every refusal below returns before the
// function touches the filesystem — no stat, no open, no mkdir, no temp file,
// no backup. A user who is refused must be able to find their home directory
// exactly as they left it, including the directories that did not exist yet,
// because the promise this command makes is "either the plan is applied or
// nothing happened", and "nothing happened except an empty .late directory and
// a stray backup" is the failure mode that destroys trust in the whole flow.

// planSetupApplyHostCommand is the command the shared host-guidance line echoes
// when a setup apply is refused: the invocation the user would have typed, from
// outside the container. It is written here rather than reconstructed from
// os.Args because applySetupPlan is also the menu's write path, where there is
// no command line to echo.
const planSetupApplyHostCommand = "late -compaction-setup-apply"

// planSetupWorkspaceOptIn is the setup plan's spelling of the one in-run
// destination that DOES persist, plugged into the shared sentence
// (config_sync.go's syncWorkspaceAlternativeLine). The flag name is the one the
// rollout adds in N8; the sentence it lands in is sync's, unchanged, so a
// container gets one story about its workspace, not two.
const planSetupWorkspaceOptIn = "re-run with -compaction-setup-project-config"

// errSetupPlanWriteNotImplemented marks the extension point where the write
// lands (see the block at the foot of applySetupPlan). It exists as a value so
// a caller — and a test — can tell "the write has not been built yet" apart
// from a real refusal with errors.Is, and so the placeholder cannot be
// mistaken for success by anything that only checks err == nil.
var errSetupPlanWriteNotImplemented = errors.New("applying a compaction setup plan is not implemented yet")

// applySetupPlan is the single write path shared by the menu and
// `-compaction-setup-apply`: it decides whether a plan may be written to the
// destination this run resolved, and (once the write lands) writes it.
//
// Returns the path actually written and the backup taken before it, both "" for
// every refusal. The destination is chosen by useProject — the project layer
// for `-compaction-setup-project-config`, the user layer otherwise — because
// "which file does the setup change?" is the one question a caller cannot
// recover from the plan: buildPlan is pure and never chose a file.
//
// THE REFUSAL MATRIX, in this order, all of it before any filesystem access.
// The first one to fire is the returned error; ordering is the safety argument,
// so the order is written down rather than discovered by a re-shuffle:
//
//  0. no destination path — there is nothing to write to, and saying which
//     file was refused is impossible, so this is answered before anything
//     about the plan or the file is even consulted.
//  1. loadErr — the config could not be read. Writing it back would overwrite
//     a file we never understood; this outranks everything the plan can say,
//     because a plan built on a half-read config is not a plan.
//  2. p.Refusals — the planner already blocked part of the recommendation.
//     Applying the rest would be an edit the user never saw proposed.
//  3. an empty plan — nothing to do. This is the refusal that must be proven
//     with the strongest claim: no file, no directory, no backup, not even for
//     a first-time user whose config.json does not exist yet.
//  4. cfg.Degraded — the config in hand is late's own fallback defaults, not
//     the user's file. Persisting it is the exact bug class that let a runtime
//     toggle clobber a hand-edited config.json (appconfig.saveGuard exists for
//     the same reason; refusing here is what keeps the plan from discovering
//     that error only after it has taken a backup and staged a temp file).
//  5. a destination that cannot keep the bytes — ReadOnlyMount and
//     EphemeralCopy are refused with config_sync.go's existing host guidance,
//     shared through notDurableRefusal rather than paraphrased, because two
//     commands describing one container differently is how a user ends up
//     writing the file that does not persist.
//
// Durability is asked of syncDestinationFate rather than re-derived here: it is
// the function that already answers "would a write to THIS layer still be there
// next run", including the case the plain env.Durability gets wrong (a
// throwaway run whose loaded path evaporates while its workspace file is
// perfectly durable). env.Durability IS the user layer's answer inside it, so
// the plan and sync cannot disagree about the same environment.
func applySetupPlan(cfg *appconfig.Config, p setupPlan, loadErr error, env configenv.Environment, useProject bool) (writtenPath, backupPath string, err error) {
	// --- destination: layer first, then its path, and nothing else -----------
	// No probe here. The refusal messages this function can produce must be
	// producible about a path that cannot be stat'ed, which is why syncRefusal
	// takes its path out of env too.
	layer := string(configenv.LayerUser)
	dest := env.LoadedPath
	if useProject {
		layer = string(configenv.LayerProject)
		dest = env.ProjectPath
	}

	// --- 0. no destination at all --------------------------------------------
	// env.LoadedPath is "" when the process has neither XDG_CONFIG_HOME nor
	// HOME, and env.ProjectPath is "" without a workspace. Both mean the same
	// thing to the user, and both mean the write cannot be aimed at a file.
	if dest == "" {
		return "", "", errors.New("refusing to apply the compaction setup plan: no config directory or workspace could be resolved, so there is no file to write to. Nothing was written.")
	}

	// --- 1. the config could not be read -------------------------------------
	// The file at `dest` may well be fine — this run just could not read it.
	// Writing a plan assembled from whatever did load would replace bytes this
	// process never parsed, so the load error is named verbatim: it is the
	// thing the user has to fix, and a refusal that hid it would send them
	// looking at the plan instead.
	if loadErr != nil {
		return "", "", fmt.Errorf("refusing to write the compaction setup plan to %s: the config could not be read (%v), so writing it back would replace a file this run never understood. Nothing was written.", dest, loadErr)
	}

	// --- 2. the planner already refused part of it ---------------------------
	// setupPlan.Refusals is a hard stop by definition (see the type): the plan
	// the user previewed is not the plan that would be written, and applying
	// the surviving rows anyway is a silent partial edit. The lines are quoted
	// rather than summarised — they name the key and the rule, and they are
	// single lines by construction, so they survive being listed here.
	if len(p.Refusals) > 0 {
		return "", "", fmt.Errorf("refusing to write the compaction setup plan to %s: the planner refused %d write(s):\n  %s\nNothing was written.", dest, len(p.Refusals), strings.Join(p.Refusals, "\n  "))
	}

	// --- 3. nothing to do ----------------------------------------------------
	// Reported as a refusal rather than a success because a caller that treats
	// "no error" as "a file changed" would print a lie, and because the state
	// being refused is the one a first-time user has: creating config.json,
	// creating ~/.config/late, or taking a .bak of a file that is about to be
	// left alone are all writes this path must not perform.
	if len(p.Changes) == 0 {
		return "", "", fmt.Errorf("nothing to apply: the compaction setup plan has no changes for %s, so no file, directory or backup was created", dest)
	}

	// --- 4. a degraded config must never reach disk -------------------------
	// This is the bug class the guard exists for: config.json was present but
	// unusable, LoadConfig handed back late's defaults with Degraded set, and a
	// save of THAT value writes defaults over the user's hand-edited file —
	// deleting settings the planner never even saw. appconfig.saveGuard will
	// refuse the same thing at the writer; refusing here is what keeps the plan
	// from having already backed up, staged and chmod'ed before it finds out.
	if cfg != nil && cfg.Degraded {
		return "", "", fmt.Errorf("refusing to write the compaction setup plan to %s: the config in hand is degraded — late could not use the file on disk and is holding its own defaults — so saving it would clobber a hand-edited config.json with defaults. Fix or remove the offending file first. Nothing was written.", dest)
	}

	// --- 5. a destination that cannot keep the write -------------------------
	// Asked of the destination, not of this run: inside a throwaway container
	// the loaded path evaporates on exit while the workspace file in the same
	// run is durable, so `useProject` genuinely changes the answer.
	durability, persistent := syncDestinationFate(env, layer)
	if !persistent {
		// The whole host guidance — the copy-back asymmetry, the "run it on the
		// host" fix, the workspace alternative — is the text `late config sync`
		// already renders, from the same builder, with this command's own
		// spelling plugged in. The trailing newline is sync's (it Fprint()s the
		// refusal); an error carries its own terminator, so this one comes off.
		refusal := notDurableRefusal(env, layer, durability, notDurableWording{
			header:         fmt.Sprintf("refusing to write the compaction setup plan to the %s layer", layer),
			hostCommand:    planSetupApplyHostCommand,
			workspaceOptIn: planSetupWorkspaceOptIn,
		})
		return "", "", errors.New(strings.TrimSuffix(refusal, "\n"))
	}

	// --- EXTENSION POINT (N7): the write -------------------------------------
	// Everything above said "no". Reaching here means a plan with changes is
	// headed for a durable destination, and N7 lands in THIS order and no
	// other:
	//
	//	(a) backupSyncDestination(dest) — a backup that cannot be made aborts
	//	    before any write, exactly as `late config sync --apply` does;
	//	(b) stage the plan onto a DEEP COPY of cfg (fresh map/slice/*bool per
	//	    internal/tui/update.go:952-971), never onto cfg itself — the plan's
	//	    caller keeps reading its own config until the write is a fact;
	//	(c) appconfig.SaveConfigTo(staged, dest) — the one writer, so the file
	//	    gets late's temp-file-then-rename and 0600 handling;
	//	(d) commit the staged fields back onto cfg ONLY on success, and leave
	//	    cfg untouched on any failure;
	//	(e) return (dest, backupPath, nil) plus the scope footer, reusing
	//	    config_sync.go's syncWhatDidNotChange through the same kind of
	//	    factoring notDurableRefusal is (factor the text out, never copy it).
	//
	// Until then this is the honest answer, and it is an error rather than a
	// nil so no caller can report a write that did not happen.
	return "", "", fmt.Errorf("%w: %d change(s) were due for %s (%s layer). Nothing was written.",
		errSetupPlanWriteNotImplemented, len(p.Changes), dest, layer)
}
