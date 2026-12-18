// compaction_plan.go holds the "make my config match what this run actually
// did" side of compaction: the snapshot of compaction knobs a normal `late`
// startup resolves, the plan builder that turns that snapshot into config
// edits, and the one write path that applies a plan once every refusal has
// cleared.
//
// THE INVARIANT this file exists to protect: the planner must never know more
// — or less — about compaction than main.go does. Every knob is read from the
// SAME appconfig.Resolve* functions main.go calls, in the same precedence
// order (flag > config.json > default), so a plan generated in a given working
// tree is exactly the config that run would have honoured. Duplicating a
// default here instead of calling the resolver is the failure mode to avoid:
// the plan would drift the moment a default changes in internal/config.
//
// What lives here, in order: the plan type, buildPlan's pure rules, and
// applySetupPlan — the refusal matrix that decides whether a write is allowed
// at all, followed by the write itself, which runs only after every one of
// those checks has said yes. Nothing here reads flags or prints: the surfaces
// that drive it are compaction_cli.go (the -compaction-assess and
// -compaction-setup* flags) and the menu's Compaction step in config_menu.go,
// and both call applySetupPlan rather than owning a write of their own.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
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
// HOW TO CITE main.go FROM HERE: by NAME, never by line number. Each field
// below names the resolver it mirrors, the main.go local variable that
// resolver's answer is assigned to, and the main.go block it sits in. Line
// numbers in these comments have already gone stale twice because of an
// unrelated edit above them, and a citation that silently points at the wrong
// line is worse than no citation at all — the reader trusts it and walks to the
// wrong code. Names and block descriptions cannot drift that quietly, so please
// keep them instead of re-adding numbers.
//
// Field types mirror the resolver signatures in internal/config/config.go
// verbatim; none of the resolvers returns a named/derived type (they return
// plain string, int, float64, bool, *bool (the tri-state quarantine switch),
// []string and map[string]float64), so no conversion happens on the way in
// here.
//
// TWO fields exist only because the RUNTIME needs a carrier the planner never
// had: quarantineRejected (appconfig.ResolveCompactionQuarantineRejected) and
// protectedRoles (appconfig.ResolveCompactionProtectedRoles). main.go resolved
// both inline while it assembled its GateConfig, and compactionGateFrom — now
// the only place in package main that assembles a gate, so that startup and the
// live-apply path cannot drift — takes this struct as its whole input. Without
// carriers for these two, the shared builder would silently drop them, which is
// a worse drift than the one it closed.
//
// That changes the carrier, NOT the planner's vocabulary: buildPlan still never
// proposes an edit for compaction-quarantine-rejected or
// compaction-protected-roles, and must not start. Those two keys are read here
// so a running process can be configured, not so a shadow log can argue about
// them.
type resolvedCompactionKnobs struct {
	// mode is appconfig.ResolveCompactionMode, assigned to compactionMode in
	// main.go's compaction knob block, AFTER the -compaction-mode override in
	// main.go has been applied to it — i.e. the stage this run really
	// operates at.
	mode string
	// backend is appconfig.ResolveCompactionBackend, assigned to
	// compactionBackendName in main.go's compaction knob block: the explicit
	// scorer selection, or "" when config.json is silent and the env path
	// decides.
	backend string
	// model is appconfig.ResolveCompactionModel, the pinned decisions model id
	// (`config.json compaction-model`, falling back to `JEV_MODEL`), or "" when
	// config.json is silent and the resolved backend's compiled-in id is sent.
	// Carried so the setup probe and the preflight resolve exactly the id the
	// run will use — and, like quarantineRejected below, it is a carrier for the
	// runtime: buildPlan must never propose a compaction-model edit.
	model string
	// gateOn is appconfig.ResolveCompactionGateOn, assigned to compactionGateOn
	// in main.go's compaction knob block: the free-form gate switch value,
	// validated by the resolver.
	gateOn string
	// threshold is appconfig.ResolveCompactionScoreThreshold, assigned to
	// compactionThreshold in main.go's compaction knob block, called with the
	// explicitly-passed -compaction-threshold value (the flag.Visit over
	// -compaction-threshold in that same block) so flag precedence is already
	// baked in.
	threshold float64
	// thresholds is appconfig.ResolveCompactionThresholds, assigned to
	// compactionThresholds in main.go's compaction knob block: the per-group
	// score overrides, keyed by "tool:<name>" or
	// "tool:<name>/<kind>" (config.go:1016) — NOT by bare segment kind.
	thresholds map[string]float64
	// maxElide is appconfig.ResolveCompactionMaxElidePercent, assigned to
	// compactionMaxElidePercent in main.go's compaction knob block, in percent.
	maxElide int
	// protectedFloor is appconfig.ResolveCompactionProtectedFloor, assigned to
	// compactionProtectedFloorPercent in main.go's compaction knob block, in
	// percent.
	protectedFloor int
	// injectionPercent is
	// appconfig.ResolveCompactionInjectionThresholdPercent, assigned to
	// compactionInjectionPercent in main.go's compaction knob block, in
	// percent.
	injectionPercent int
	// retrieval is appconfig.ResolveCompactionRetrieval: the record-store read
	// side. main.go's compaction knob block no longer keeps this knob's VALUE
	// in a local — it calls the resolver for its warn-and-fall-back line only
	// (`_, compactionRetrievalWarning := appconfig.ResolveCompactionRetrieval(appConfig)`),
	// because the running process reads the value out of the liveCompaction
	// holder instead (newLiveCompaction → resolveCompactionKnobsFrom below, the
	// same resolver on the same config; there is no flag override for this
	// knob). This field is that holder-side value, not a copy of a main()
	// variable — there is no longer one to mirror.
	retrieval bool
	// profile is appconfig.ResolveCompactionProfile, assigned to
	// compactionProfile in main.go's compaction knob block:
	// profile-at-admission.
	profile bool
	// quarantineRejected is appconfig.ResolveCompactionQuarantineRejected,
	// which main.go does NOT resolve in its compaction knob block at all: it
	// resolves it inline at the gate-assembly site, straight into the
	// GateConfig field, because nothing else in startup reads it — and the
	// resolver returns no warning either, so there was no warn-and-fall-back
	// line to hang it on. The struct had no carrier for it, and compactionGateFrom
	// — the only place in package main that assembles a gate — needs one: a
	// shared builder that silently dropped the refused-content quarantine switch
	// would be a worse drift than the one it closes. Tri-state like the
	// resolver's answer — nil is UNSET, which the pipeline reads as the reference
	// default (quarantine), and that is NOT the same value as an explicit false.
	//
	// The planner still never proposes this key, and buildPlan still emits no
	// compaction-quarantine-rejected change: it is carried for the runtime, not
	// recommended from the shadow log.
	quarantineRejected *bool
	// protectedRoles is appconfig.ResolveCompactionProtectedRoles, assigned to
	// compactionProtectedRoles in main.go's compaction knob block, and read
	// inline at main.go's gate-assembly site. Same reason as
	// quarantineRejected directly above: compactionGateFrom takes this struct as
	// its whole input, and dropping the roles that pin change sites and failure
	// evidence out of reach of score-elision would quietly unprotect them the
	// moment startup built its gate through the shared function. buildPlan still
	// never writes the key.
	protectedRoles []string
	// flagOverrides names the compaction flags that were EXPLICITLY passed
	// for this run — main.go's flag.Visit signal, collected by its
	// compactionFlagOverrides helper, which is the same mechanism as the
	// flag.Visit over -compaction-threshold above plus the -compaction-mode
	// override in main.go. A knob that arrived from a flag must become an
	// advisory, not a write: the plan would be overwritten on the next
	// invocation anyway.
	flagOverrides []string
	// backendErr is the error from compaction.ResolveBackendEnv when the run
	// did not select offline scoring, nil otherwise. That call lives inside
	// main.go's pipeline-build block, which the setup path never reaches — the
	// setup flow exits before the pipeline is ever wired, so its snapshot asks
	// the same question through main.go's compactionSetupBackendErr instead of
	// borrowing a value that was never computed. The point of carrying it: it
	// explains why the pipeline-build block drops mode from "enabled" to
	// "shadow", and the plan must not propose persisting a mode the
	// environment cannot support.
	backendErr error
}

// resolveCompactionKnobsFrom resolves every knob that is a PURE function of a
// config, through the same appconfig.Resolve* calls main.go makes, in main.go's
// order, and nothing else.
//
// It exists because buildPlan's two surfaces — the CLI and the interactive
// `late config` menu (config_menu.go) — must resolve one identical snapshot, and
// the menu plans from a code path where no compaction flag was ever parsed, so
// it cannot borrow main()'s local variables. Re-writing the resolver list there
// is how a planner drifts from the runtime — a default typed twice is a default
// that changes in one file only — so both surfaces resolve through this function
// (main.go calls it for the CLI path and hands the snapshot down) and main.go
// layers on top of it ONLY what a config cannot know:
//
//   - the -compaction-mode flag override,
//   - the explicitly-passed -compaction-threshold value,
//   - flagOverrides (which knobs flag.Visit says this command line took out of
//     config.json's hands),
//   - backendErr (whether THIS environment can score at all).
//
// The warnings the resolvers return are dropped on purpose: this function
// returns a snapshot, not a report, and it has no writer. The surfaces that may
// warn are the ones that own a terminal — main()'s startup path prints each one
// as it resolves, and the menu's Keys step prints the same warning in the row it
// qualifies (configShowEntries). Silence here is what keeps a menu redraw from
// printing the same warning six times.
//
// cfg may be nil, meaning "no config file was read": every resolver is nil-safe
// and answers with its documented default, which is exactly what a fresh install
// resolves to — and what the menu plans for when its destination does not exist
// yet.
func resolveCompactionKnobsFrom(cfg *appconfig.Config) resolvedCompactionKnobs {
	// The order below is main.go's order (mode, retrieval, profile, injection,
	// gate, protected-roles, thresholds, backend, model, threshold, max-elide,
	// protected-floor), kept so that reading the two side by side is the check
	// that neither drifted — model sits exactly where main.go resolves it,
	// immediately after the backend selection it qualifies. quarantineRejected
	// is the exception and sits last: main.go resolves it at its gate-assembly
	// site rather than in its knob block, so there is no earlier line to mirror
	// (see the field's doc).
	mode, _ := appconfig.ResolveCompactionMode(cfg)
	retrieval, _ := appconfig.ResolveCompactionRetrieval(cfg)
	profile, _ := appconfig.ResolveCompactionProfile(cfg)
	injectionPercent, _ := appconfig.ResolveCompactionInjectionThresholdPercent(cfg)
	gateOn, _ := appconfig.ResolveCompactionGateOn(cfg)
	roles, _ := appconfig.ResolveCompactionProtectedRoles(cfg)
	thresholds, _ := appconfig.ResolveCompactionThresholds(cfg)
	backend, _ := appconfig.ResolveCompactionBackend(cfg)
	model, _ := appconfig.ResolveCompactionModel(cfg)
	// 0 is "no flag value was passed", the spelling ResolveCompactionScore-
	// Threshold documents for letting config.json win over the flag's built-in
	// default. main.go replaces this field with the flag-aware value.
	threshold, _ := appconfig.ResolveCompactionScoreThreshold(cfg, 0)
	maxElide, _ := appconfig.ResolveCompactionMaxElidePercent(cfg)
	protectedFloor, _ := appconfig.ResolveCompactionProtectedFloor(cfg)
	// No warning to drop: the resolver hands back the tri-state pointer, nil
	// meaning unset (the pipeline's reference default of quarantine-on).
	quarantineRejected := appconfig.ResolveCompactionQuarantineRejected(cfg)

	return resolvedCompactionKnobs{
		mode:               mode,
		backend:            backend,
		model:              model,
		gateOn:             gateOn,
		threshold:          threshold,
		thresholds:         thresholds,
		maxElide:           maxElide,
		protectedFloor:     protectedFloor,
		injectionPercent:   injectionPercent,
		retrieval:          retrieval,
		profile:            profile,
		quarantineRejected: quarantineRejected,
		protectedRoles:     roles,
		// flagOverrides and backendErr are NOT this function's to know: one is
		// the command line's, the other the environment's. A caller that leaves
		// them nil is saying "this run passed no compaction flags and asks no
		// backend question", which is exactly the menu's state.
	}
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

// THE EVIDENCE REFUSALS — the second refusal class, and the one that exists
// because the first class only ever asked questions about the DESTINATION
// (which file, is it readable, can it persist the bytes) and never about the
// EVIDENCE the plan is built from. That asymmetry was defect #F1: with the
// outcome ledger removed, an assessment reported calibratability `thin` and
// sufficiency `blocked`, and `-compaction-setup-apply` still exited 0 after
// writing `compaction-threshold: 0.2` — a CI job saw success and a number the
// run's own report had just disowned.
//
// These are PLANNER refusals, not apply-time checks, on purpose: applySetupPlan
// already stops on a non-empty setupPlan.Refusals before any filesystem access
// (rule 2 of its matrix), so the menu, `-compaction-setup-apply` and the JSON
// envelope all inherit this gate from one place and cannot disagree about
// whether a write was blocked. Adding it to applySetupPlan instead would have
// meant three write paths re-deciding it, and `refusals` in the document —
// which is defined as "the planner's own lines" — would have stopped being the
// planner's own lines.
//
// Same single-line discipline as the threshold-rule refusals above: a refusal is
// printed as `refusal: <line>` beside the change table and is joined into
// applySetupPlan's multi-line sentence, so it must never wrap.
const (
	// planSignatureRefusal is the Step 3.3 gate: a scorer signature means the
	// scores were never a measurement, so no threshold derived from them is one
	// either. %s = the evidence-derived keys this plan would have written,
	// %s = the signature(s), each named with its own remedy (planScorerSignature).
	// The tail is the part the assess report already says (NEXT MODE proposes no
	// change for exactly this reason) and is repeated here because a reader who
	// came straight to the plan would otherwise wonder why no mode row is there.
	planSignatureRefusal = "refusing to write %s: the score data cannot support a threshold choice — the spread carries a scorer signature: %s — and that same scorer health is why no compaction-mode change is proposed either"

	// planSufficiencyRefusal is the Step 3.2/3.4 gate for the case where the
	// blocked verdict's CAUSE is not readable off the assessment — which the
	// engine cannot produce today (see planBlockedSufficiencyRefusal for the two
	// causes it does produce), so this line is what a hand-built or future
	// Assessment gets: it quotes the verdict, names no cause it has not measured,
	// and gives the remedy that covers every cause at once. %s = the keys,
	// %s = the verdict word, so the refusal quotes the report rather than
	// paraphrasing it, and the reader can match the two.
	planSufficiencyRefusal = "refusing to write %s: the assessment's sufficiency verdict is %s, so this shadow log cannot support a threshold choice at all; what would change that is a scorer that resolved (Step 1/Step 2) producing admit decisions whose spread is not a constant (Step 3.3/3.4), then -compaction-assess again"

	// planNothingScoredRefusal is the same gate when the blocked verdict rests on
	// an EMPTY log (no file, or a file with no admit decisions in it): there is no
	// measurement here at all, which is a different answer from "the measurement
	// is unusable", and the user's next step is different too. %s = the keys,
	// %s = the verdict word, %s = which emptiness it is, with its path
	// (planNothingScoredDetail).
	planNothingScoredRefusal = "refusing to write %s: the assessment's sufficiency verdict is %s and there is nothing scored to judge (%s), so there is no measurement here for a threshold to summarise; what would change that is compaction-mode shadow with a backend that resolved (Step 1/Step 2) scoring tool results until admit decisions accumulate, then -compaction-assess again"

	// planNoBackendThisRunRefusal is the same gate when the log DOES carry
	// decisions and THIS run resolved no backend to re-score them with. The two
	// facts are separable and conflating them was the defect: the shadow log is
	// append-only across runs and backends, so a log full of admit decisions
	// proves a backend resolved WHEN THEY WERE RECORDED, and calling that log one
	// that "cannot support a threshold choice at all" — or claiming its "spread is
	// not a constant" — is a claim about evidence this run never touched. What is
	// missing is this run's scorer, so this is the only line that may say so, and
	// it may not call the log unusable, only unverifiable here. %s = the keys,
	// %s = the verdict word, %d = the decisions the log carries. The remedy is the
	// preflight that vets a backend end to end (-check-compaction,
	// docs/jev-compaction.md), because "no" without a next step is a dead end.
	planNoBackendThisRunRefusal = "refusing to write %s: the assessment's sufficiency verdict is %s because this run resolved no scoring backend — the log's %d admit decisions were recorded under whatever backend was configured then, and this assessment will not endorse a threshold it cannot re-verify; configure a backend and vet it with -check-compaction (Step 1/Step 2), then -compaction-assess again"

	// planOfflineBackendRefusal is defect #F2: a scripted log is a wiring check,
	// and an advisory beside a successful write was not a strong enough answer —
	// apply wrote 12 keys including compaction-mode while the plan's own note
	// called the data a plumbing check. %s = the keys. The manual path is named
	// because refusing without a next step would be a dead end: Step 4.1 is how
	// compaction gets configured when the scorer in force cannot be trusted to
	// have configured it.
	planOfflineBackendRefusal = "refusing to write %s: the scorer in force for this run is the scripted offline scorer (compaction-backend \"offline\"), whose scores are a wiring check rather than evidence about a real scorer, so nothing derived from this log may be persisted — configure compaction by hand as Step 4.1 documents, or point late at a real scorer and re-run"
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
	//
	// One text, not two: the write side derives the row's NewRaw from THIS field
	// (planRawDisplay), so the preview cell and the bytes in config.json cannot
	// be edited apart. That is only sound while every value below is either
	// already valid JSON (true, 70, ["change_site","evidence"]) or a bare word
	// that has to be quoted ("keep") — see planRawDisplay, and
	// TestBuildPlanEveryChangeCarriesWritableRaw, which writes every starter row
	// into a real Config and reads it back.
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
//     the recommendation would be an edit the user never saw proposed. Two
//     classes live here and both are single lines: a VALUE config.json cannot
//     hold (rule (d), e.g. a threshold of 0) and EVIDENCE that cannot support the
//     write at all (rule (f), e.g. a scorer signature or the scripted offline
//     scorer) — the first is about the file, the second about the log, and a
//     refusal that mixed them would send the reader to fix the wrong one.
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
// and the EVIDENCE gate, rule (f), which runs after (a)–(e) because it reads
// their output: a scorer signature, a blocked sufficiency verdict, or the scripted
// offline scorer behind any log-derived key turns the plan into a REFUSAL rather
// than a write — without deleting the rows, so the preview still shows what would
// have landed. See planEvidenceRefusals for why that belongs to the planner and
// not to the writer, and for the `thin`/`empty` case it deliberately does not
// cover.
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
			NewRaw:    planRawString(a.SuggestedMode),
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
			NewRaw:    planRawFloat(a.Recommendation.Threshold),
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
			NewRaw:    planRawFloatMap(valid),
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
				NewRaw:    planRawDisplay(starter.value),
				Action:    configActionSet,
				Rationale: starter.rationale,
			})
		}
	}

	// --- (f) THE EVIDENCE GATE: is what this plan rests on able to carry it? ---
	//
	// Every rule above asks "does the recommendation differ from what is already
	// resolved?"; none of them asks whether the recommendation is an
	// observation at all. This gate does, and it is the second half of the
	// write-boundary discipline: rule (d) refuses a VALUE config.json cannot hold,
	// rule (f) refuses a VALUE whose own evidence report disowns it. Without it
	// the plan could — and did — write `compaction-threshold: 0.2` above an
	// assessment whose VERDICTS block said `blocked`, exit 0, and leave a CI job
	// reading success.
	//
	// It sits here, AFTER the write rules and BEFORE the advisories, for two
	// reasons that are both load-bearing:
	//
	//   - it needs plan.Changes to exist, because its third case is defined on
	//     the plan ("does this plan persist anything derived from the log?"), not
	//     on the assessment; and
	//   - it must NOT suppress the preview. The rows stay in plan.Changes and are
	//     printed first by every surface, so the user still sees exactly what
	//     WOULD have been written, then the refusal that stopped it. applySetupPlan
	//     rule 2 is what keeps those rows off the disk, before a directory is
	//     made or a backup is taken.
	//
	// DELIBERATELY NOT GATED ON: sufficiency `thin` or `empty`, or
	// calibratability `thin`/`empty`. A fresh install legitimately falls back to
	// the documented reference default (0.35) with nothing in the ledger, and it
	// is precisely `-compaction-setup-apply` that bootstraps its config; refusing
	// that would lock the one command meant to start the rollout out of the
	// rollout. `blocked` is different in kind — the engine sets it only for a
	// scorer that measured nothing (no backend) or one number (a degenerate
	// spread), never for a small sample — and that is the line this gate walks.
	// WHICH of those two fired is the refusal's business, not the gate's: see
	// planBlockedSufficiencyRefusal.
	// The next reader will be tempted to widen it to `thin`; the answer is above,
	// and TestBuildPlanThinEvidenceStillAppliesItsFallback is the regression that
	// keeps the gate from creeping.
	plan.Refusals = append(plan.Refusals, planEvidenceRefusals(a, resolved, plan.Changes)...)

	// --- advisories: the five things this plan knows but will NOT write ---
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

	// (1) FLAG OVERRIDES. resolved.flagOverrides is main.go's flag.Visit answer:
	// its compactionFlagOverrides helper walks the explicitly-passed
	// compaction-* flags — the same mechanism as the flag.Visit over
	// -compaction-threshold that feeds the threshold resolver, together with
	// the -compaction-mode override in main.go — so these are exactly the knobs
	// this run took out of config.json's hands. Writing one is still allowed
	// — the value stored is the value for the next run WITHOUT the flag — but a
	// user who reads "compaction-threshold -> 0.42" and re-runs with
	// -compaction-threshold still on the command line gets the flag's number, not
	// the stored one, and only this note explains that.
	for _, name := range resolved.flagOverrides {
		planAddAdvisory(&plan, "flag -%s was passed on the command line, so it overrides config.json for this run; the plan's written value only takes effect once that flag is dropped", name)
	}

	// (2) BACKEND ERROR. resolved.backendErr is the compaction.ResolveBackendEnv
	// error whose arrival is what makes main.go's pipeline-build block
	// downgrade "enabled" to "shadow". Its own text already names the env var
	// and the absolute key-file path (internal/compaction/providers.go:141,
	// :173), so the advisory quotes it rather than paraphrasing a fix that
	// would then disagree with the resolver about where a key lives. The
	// pointed-to remedy is the preflight that vets exactly this:
	// -check-compaction (docs/jev-compaction.md:321).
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
	//
	// WHAT THIS LINE MAY CLAIM, and the reword that finding #F2 forced on it. The
	// first version said "the shadow log WAS PRODUCED BY the scripted offline
	// scorer" — a claim about the LOG's history, inferred from the config THIS run
	// read. The inference is not sound: the log is append-only across runs and
	// backends, so a file written while a real scorer was wired is still sitting
	// there after somebody adds `compaction-backend: "offline"`, and the sentence
	// then asserted something nobody had measured. So it claims only what is
	// known: the scorer IN FORCE for this run is the scripted one, and therefore a
	// threshold derived from the log cannot be treated as evidence about a real
	// scorer. (The gate in planEvidenceRefusals is the half that stops the write;
	// this line is the half that explains the gate to a reader who is not
	// refusing anything, e.g. an assess run whose plan is empty.)
	if resolved.backend == appconfig.CompactionBackendOffline {
		planAddAdvisory(&plan, "the scorer in force for THIS run is the scripted offline scorer, so any threshold derived from the shadow log is a plumbing check and cannot be treated as evidence about a real scorer")
	}

	plan.Summary = planSummary(plan.Changes)
	return plan
}

// planEvidenceRefusals is the evidence half of the refusal list (rule (f)): the
// single place that decides whether THIS assessment can carry THESE writes.
// buildPlan appends its answer to plan.Refusals, which is the only mechanism any
// surface has for saying "this write does not happen" — applySetupPlan stops on a
// non-empty list before touching the disk, renderSetupPlanBlock prints each line
// beside the change table, and buildAssessJSON reports the same lines under
// `apply.refusals` with `refused` true. So the three surfaces cannot disagree
// about a blocked write, which is the property the destination refusals already
// had and the evidence never did.
//
// THREE CASES, all of them about the evidence rather than the destination, and
// each one fires only when the plan would persist something derived from the log
// (see planEvidenceKeys): refusing a plan that writes no evidence-derived value
// would report a failure nobody is being asked to act on.
//
//   - a scorer signature — the scores were never a measurement (Step 3.3);
//   - sufficiency blocked — the engine refused to judge the log at all, FOR THE
//     REASON IT ACTUALLY REFUSED (planBlockedSufficiencyRefusal);
//   - the offline scripted scorer in force — the scores are a wiring check.
//
// It is a PURE function of (assessment, resolved knobs, changes) so a test can
// hand it a fixture rather than a home directory, exactly like buildPlan itself.
func planEvidenceRefusals(a compaction.Assessment, resolved resolvedCompactionKnobs, changes []configChange) []string {
	// The keys a refusal can name, which is also the whole test for "is there
	// anything here worth refusing?". Empty means the plan proposes only the
	// Step 4.1 starter set — docs-derived safety defaults, unchanged by anything
	// the log said — and no verdict about the log can make writing those wrong.
	// Computed once and reused: three rules naming the keys three different ways
	// would be three sentences about one plan.
	keys := strings.Join(planEvidenceKeys(changes), ", ")
	if keys == "" {
		return nil
	}

	var refusals []string
	// The signature case FIRST: it is the one whose remedy is in the gateway. Its
	// text is computed here and handed DOWN to the sufficiency rule, because that
	// rule has to know whether the scorer sentence above already refused the very
	// evidence it is about to describe (see planBlockedSufficiencyRefusal).
	signature := planScorerSignature(a.Spread)
	if signature != "" {
		refusals = append(refusals, fmt.Sprintf(planSignatureRefusal, keys, signature))
	}
	if a.Sufficiency == compaction.VerdictBlocked {
		if line := planBlockedSufficiencyRefusal(a, resolved, keys, signature); line != "" {
			refusals = append(refusals, line)
		}
	}
	if resolved.backend == appconfig.CompactionBackendOffline {
		refusals = append(refusals, fmt.Sprintf(planOfflineBackendRefusal, keys))
	}
	return refusals
}

// planBlockedSufficiencyRefusal says WHY the engine set Sufficiency =
// VerdictBlocked, in the one line that refuses the write, and returns "" when
// another refusal already said it.
//
// WHY THE CAUSE HAS TO BE NAMED AT ALL. `blocked` is set in exactly two places in
// internal/compaction/assess.go — `if a.Spread.Degenerate` and
// `if backendName == ""` (both AFTER the sufficiency bar, so a small sample is
// `thin`/`empty` and never `blocked`) — and one sentence covering both told the
// reader of a log holding twelve thousand admit decisions that its spread "is not
// a constant" and that the log "cannot support a threshold choice at all". Neither
// was measured: the spread over those rows is a spread, and the blocker was that
// THIS run resolved no backend to re-verify them with. A refusal the reader can
// disprove from their own log is a refusal they stop believing, so each cause now
// gets its own sentence and each names its own remedy.
//
// THE THREE ANSWERS, in the order the causes nest:
//
//   - nothing scored (no log, or a log with zero admit decisions) — there is no
//     measurement to disqualify, so say the log is empty and what fills it;
//   - decisions exist and this run resolved no backend — the log is usable
//     evidence recorded by some other run's scorer; what is missing is this run's,
//     and the fix is to configure and vet one;
//   - the spread carries a scorer signature — planScorerSignature already refused
//     exactly this evidence with the signature's own remedy, and its sentence ends
//     by explaining why no mode change is proposed either. Emitting a second,
//     vaguer line about the same spread would put two diagnoses of one fact on
//     screen, so it returns "" and the signature line stands alone.
//
// Anything else keeps the generic planSufficiencyRefusal: the verdict is quoted,
// and no cause is invented for a state the engine does not produce.
func planBlockedSufficiencyRefusal(a compaction.Assessment, resolved resolvedCompactionKnobs, keys, signature string) string {
	switch {
	case a.Decisions == 0:
		return fmt.Sprintf(planNothingScoredRefusal, keys, string(a.Sufficiency), planNothingScoredDetail(a))
	case !planBackendResolved(a, resolved):
		return fmt.Sprintf(planNoBackendThisRunRefusal, keys, string(a.Sufficiency), a.Decisions)
	case signature != "":
		return ""
	default:
		return fmt.Sprintf(planSufficiencyRefusal, keys, string(a.Sufficiency))
	}
}

// planBackendResolved answers "did THIS run resolve a scoring backend?", which is
// the question the engine's second blocker asked (internal/compaction/assess.go
// blocks on `backendName == ""`).
//
// resolved.backend is the authority — it is appconfig.ResolveCompactionBackend as
// main.go resolved it for this process, the same string onceCompactionAssess
// hands to compaction.Assess, which echoes it into Assessment.Backend. That echo
// is consulted too, and only so: in a real run the two are the same string by
// construction, so requiring both to be empty can never soften a true blocker,
// while it stops a caller that filled one field and not the other from being
// told its backend is missing.
func planBackendResolved(a compaction.Assessment, resolved resolvedCompactionKnobs) bool {
	return resolved.backend != "" || a.Backend != ""
}

// planNothingScoredDetail spells WHICH emptiness the run met, path included, so
// the refusal points at the file the user has to make non-empty rather than at
// "the log" in the abstract. Assessment.ShadowPath is what compaction.Assess
// resolved (DefaultShadowPath when the caller passed ""), which is the path that
// was actually stat'ed; the empty case is a hand-built Assessment that resolved
// nothing, and the sentence drops the path rather than printing "at ".
func planNothingScoredDetail(a compaction.Assessment) string {
	if !a.LogPresent {
		if a.ShadowPath == "" {
			return "there is no shadow log to read"
		}
		return "there is no shadow log at " + a.ShadowPath
	}
	if a.ShadowPath == "" {
		return "the shadow log holds 0 admit decisions"
	}
	return fmt.Sprintf("the shadow log at %s holds 0 admit decisions", a.ShadowPath)
}

// planEvidenceKeys returns the keys of `changes` whose VALUE came from the
// shadow-log assessment rather than from the docs: the mode rule (a) and the two
// threshold rules (b)/(c). The Step 4.1 starter set is deliberately NOT one of
// them — its values are the ten constants in planStarterSet, they are the same
// whether the log scored 1000 segments or none, and rule (e) is exactly the
// bootstrap an assessment with nothing to say still owes a fresh install.
//
// Emission order is kept (mode, threshold, thresholds) because a refusal naming
// "compaction-mode, compaction-threshold" must read in the order the table above
// it printed, and because a map iteration here would make the same run print two
// different sentences.
func planEvidenceKeys(changes []configChange) []string {
	var keys []string
	for _, change := range changes {
		switch change.Key {
		case planKeyMode, planKeyThreshold, planKeyThresholds:
			keys = append(keys, change.Key)
		}
	}
	return keys
}

// planScorerSignature names the Step 3.3 scorer signatures this spread carries,
// each with the remedy the docs give for THAT failure, and "" when the spread is
// a spread. One sentence rather than three: a refusal line is printed as one row
// beside the change table, and a reader who has to assemble a diagnosis out of
// three rows reads none of them.
//
// The wording is the assess report's, condensed: what the signature is, what it
// says about the scorer, and the fix. Flat-half and clamped are gateway
// configuration — a mode and logprobs — which is why both name the gateway
// explicitly; degenerate has no config fix, only a scorer that measures, and the
// sentence says so instead of inventing a flag.
func planScorerSignature(spread compaction.ScoreSpread) string {
	var parts []string
	if spread.FlatHalf {
		parts = append(parts, "flat-half (the gateway answers with a constant 0.5 — restart jev-gateway without --mode static, on a real model: Step 3.3)")
	}
	if spread.Clamped {
		parts = append(parts, "clamped to 0.05/0.95 (the server returns no usable top_logprobs — enable logprobs on the chat server or restart jev-gateway with --mode json: Step 3.3)")
	}
	if spread.Degenerate {
		parts = append(parts, fmt.Sprintf("degenerate (max-min %s over %d samples separates nothing — the scorer itself has to change, not the threshold: Step 3.3)",
			planFormatFloat(spread.Max-spread.Min), spread.Samples))
	}
	return strings.Join(parts, "; ")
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

// --- the raw text a plan writes ---------------------------------------------
//
// planFormatFloat owns how a plan SAYS a value; the helpers here own how it
// WRITES one, and the split is the point. configChange.New is a display cell
// (configMaskedValue's vocabulary: a Go string prints bare, a map prints as
// `k=v, k=v`), while config.json is JSON: quoting the wrong way is not a
// cosmetic error but a file config silently refuses to use — `keep` unquoted is
// a parse error, `"keep"` in a number field is a type error, and both reload as
// the default with a warning nobody reads. So every row buildPlan emits carries
// the bytes alongside the text, produced by exactly one helper per type.
//
// Every one of them returns nil rather than a half-written value on failure,
// and applySetupPlan treats an empty NewRaw as the planner bug it is (refuse,
// name the key, write nothing) instead of skipping the row. A value no renderer
// can spell is therefore never a silent no-op.

// planRawString quotes a string for config.json: compaction-mode "enabled" and
// compaction-gate-on "keep" are the two plan keys whose display cell drops the
// quotes the file needs.
func planRawString(value string) json.RawMessage {
	return planRawJSON(value)
}

// planRawFloat is the global threshold as the file will hold it: the SAME
// 'g' text the row compares against and prints, which is what keeps a row that
// reads "0.42" from being written as "0.4200000000000001". A value
// planFormatFloat spells outside JSON (NaN, +Inf — neither can reach here
// because rule (d) refuses anything <= 0) yields nil, and the write is refused.
func planRawFloat(value float64) json.RawMessage {
	raw := json.RawMessage(planFormatFloat(value))
	if !json.Valid(raw) {
		return nil
	}
	return raw
}

// planRawFloatMap is compaction-thresholds as compact JSON.
// configFormatFloatMap's `tool:read=0.2, tool:write=0.35` is a display shape
// with no JSON equivalent, so the map is rendered here rather than derived from
// it — but through the same planRawFloat per value, so the numbers in the object
// are the numbers the rows would print, and json.Marshal's sorted keys keep the
// whole render deterministic (map iteration order would write a different file
// on each run).
func planRawFloatMap(values map[string]float64) json.RawMessage {
	raw := make(map[string]json.RawMessage, len(values))
	for key, value := range values {
		valueRaw := planRawFloat(value)
		if valueRaw == nil {
			return nil
		}
		raw[key] = valueRaw
	}
	return planRawJSON(raw)
}

// planRawDisplay turns one already-rendered plan value into the JSON text
// config.json will hold, and it is what lets planStarterSet carry a single
// string per key instead of a display text plus a JSON text an editor can edit
// apart from it. The rule is the one the two spellings differ by: a value that
// is ALREADY valid JSON (true, 70, ["change_site","evidence"]) is the file's
// text; anything else is a bare word the preview prints unquoted and the file
// needs quoted ("keep" -> "keep").
//
// Which is to say the TYPE is inferred from the text, so this helper is only
// correct for values that are either JSON or a plain word — the shape every
// starter key has, and the shape TestBuildPlanEveryChangeCarriesWritableRaw
// checks by writing each row into a real appconfig.Config field and reading it
// back through the resolver. A future starter key that must be a quoted string
// holding JSON, or a number spelled in an exotic way, belongs in a typed field
// on planStarterKey instead of here.
func planRawDisplay(value string) json.RawMessage {
	if raw := json.RawMessage(value); json.Valid(raw) {
		return raw
	}
	return planRawString(value)
}

// planRawJSON is the one marshalling call behind all of the above: compact, no
// trailing newline, Go's sorted map keys, and nil on any failure so an
// un-spellable value becomes a refusal rather than a partial row.
func planRawJSON(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return raw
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
// applySetupPlan is the ONE write path for a compaction setup plan. Both
// surfaces that can write one go through it — the Compaction step of the
// interactive menu (config_menu.go) and `-compaction-setup-apply`
// (compaction_cli.go) — so "the menu is safer than the flag" cannot be true,
// and neither can "the flag is riskier than the menu".
//
// The function has two halves, and the order between them is the safety
// argument: THE REFUSAL MATRIX FIRST, THEN THE WRITE.
//
// THE RULE THAT MAKES THE ORDER MATTER: every refusal in the first half returns
// before the function touches the filesystem — no stat, no open, no mkdir, no
// temp file, no backup. A user who is refused must be able to find their home
// directory exactly as they left it, including the directories that did not
// exist yet, because the promise this command makes is "either the plan is
// applied or nothing happened", and "nothing happened except an empty .late
// directory and a stray backup" is the failure mode that destroys trust in the
// whole flow.
//
// The second half is the write, and it is the only code in late that writes a
// setup plan: stage the plan onto a deep copy of the caller's config, back up
// the destination, put the staged file in place with appconfig.SaveConfigTo,
// and commit the written values back onto the caller's cfg only once that
// rename has succeeded. Both halves are numbered 0-9 on applySetupPlan itself,
// in the order they run.

// planSetupApplyHostCommand is the command the shared host-guidance line echoes
// when a setup apply is refused: the invocation the user would have typed, from
// outside the container. It is written here rather than reconstructed from
// os.Args because applySetupPlan is also the menu's write path, where there is
// no command line to echo.
const planSetupApplyHostCommand = "late -compaction-setup-apply"

// planSetupWorkspaceOptIn is the setup plan's spelling of the one in-run
// destination that DOES persist, plugged into the shared sentence
// (config_sync.go's syncWorkspaceAlternativeLine). It names
// `-compaction-setup-project-config`, the flag this surface already accepts and
// validates (compaction_cli.go), because a plan refused for durability has to
// point at a command that exists. The sentence it lands in is sync's, unchanged,
// so a container gets one story about its workspace, not two.
const planSetupWorkspaceOptIn = "re-run with -compaction-setup-project-config"

// applySetupPlan is the single write path shared by the menu and
// `-compaction-setup-apply`: it decides whether a plan may be written to the
// destination this run resolved, and writes it when nothing refused.
//
// Returns the path actually written and the backup taken before it, both "" for
// every refusal — so a caller reports "written" from the path, never from a nil
// error alone. The destination is chosen by useProject — the project layer
// for `-compaction-setup-project-config`, the user layer otherwise — because
// "which file does the setup change?" is the one question a caller cannot
// recover from the plan: buildPlan is pure and never chose a file. It is
// resolved through compactionDestination, the helper every other surface uses,
// so the file the preview named is by construction the file this writes.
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
//  2. p.Refusals — the planner already blocked part of the recommendation, or
//     all of it: this is the class that catches an evidence refusal (a scorer
//     signature, blocked sufficiency, the scripted offline backend) as well as a
//     single un-writable value. Applying the rest would be an edit the user never
//     saw proposed, and applying any of it would persist numbers the assessment's
//     own report disowned.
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
//
// THE WRITE, in this order and no other, is everything past the matrix:
//
//  6. stage the plan onto a DEEP COPY of cfg (stageSetupPlan) — the plan's
//     caller keeps reading its own config until the write is a fact, and a row
//     whose raw JSON is missing or unparseable is refused HERE, so a plan that
//     cannot be written in memory never reaches the disk at all, let alone
//     takes a backup.
//  7. back up the destination (backupConfigFile) — a backup that cannot be made
//     aborts before any write, exactly as `late config sync --apply` does; a
//     destination that does not exist yields "" rather than a backup of nothing.
//  8. appconfig.SaveConfigTo(staged, dest) — the one writer, so the file gets
//     late's temp-file-then-rename and 0600 handling. On failure: ("", "", err)
//     and cfg exactly as it arrived, with the backup named in the message when
//     one was taken, because a .bak beside a file this call did not write is
//     otherwise a mystery the user has to investigate.
//  9. commitSetupPlan — only once the rename has succeeded: the staged values
//     are copied back onto cfg so an in-process read agrees with the bytes
//     (that is what lets the menu keep running on what it just wrote), then
//     return (dest, backupPath, nil).
func applySetupPlan(cfg *appconfig.Config, p setupPlan, loadErr error, env configenv.Environment, useProject bool) (writtenPath, backupPath string, err error) {
	// --- destination: layer first, then its path, and nothing else -----------
	// Resolved by compactionDestination, the same helper the assess report, the
	// apply runner and the menu use: the plan this function writes was built
	// and printed against the pair that helper returned, so a planner and its
	// writer cannot disagree about which file they mean.
	// No probe here. The refusal messages this function can produce must be
	// producible about a path that cannot be stat'ed, which is why syncRefusal
	// takes its path out of env too.
	layer, dest := compactionDestination(env, useProject)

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

	// --- 6. stage the plan in memory ------------------------------------------
	// Nothing above touched the filesystem, and nothing here does either: the
	// whole plan is applied to a deep copy first, precisely so that the two
	// failures a write can have are decided while they are still free. A row with
	// no raw value, or with one that is not JSON, is a planner bug and is refused
	// by name (stageSetupPlan) — writing the surviving rows would be the silent
	// partial edit refusal 2 exists to prevent, and skipping the bad row would be
	// a no-op wearing the plan's "N change(s)" summary.
	staged, err := stageSetupPlan(cfg, p)
	if err != nil {
		return "", "", fmt.Errorf("refusing to write the compaction setup plan to %s: %v. Nothing was written.", dest, err)
	}

	// --- 7. back up, then write -----------------------------------------------
	// The order is sync's: a backup that cannot be made aborts BEFORE any byte is
	// written, because a write that destroys the only copy of a working config is
	// the one failure this command cannot undo.
	backupPath, err = backupConfigFile(dest)
	if err != nil {
		return "", "", err
	}

	// --- 8. the write ----------------------------------------------------------
	// SaveConfigTo is the only writer: temp file in the destination's directory,
	// 0600 before the first byte, fsync, rename. A missing parent is created 0700
	// and an existing one is never chmod'ed, which is the policy the project layer
	// needs (the `.late` directory belongs to the user's repository).
	if err := appconfig.SaveConfigTo(staged, dest); err != nil {
		// cfg has not been read or written by any of the above, so "your config is
		// unchanged" is a fact rather than a rollback claim. The backup is named
		// when one was taken: a .bak sitting next to a file this call failed to
		// write is otherwise a mystery the user has to investigate.
		backupNote := ""
		if backupPath != "" {
			backupNote = fmt.Sprintf(" A backup of the previous file is at %s.", backupPath)
		}
		return "", "", fmt.Errorf("failed to write the compaction setup plan to %s: %v. The config in this run's memory is unchanged.%s", dest, err, backupNote)
	}

	// --- 9. commit the write into the caller's config --------------------------
	// Only now does cfg change: an in-process read after a successful apply agrees
	// with the file, which is what lets the menu keep running with what it wrote.
	commitSetupPlan(cfg, p, staged)
	return dest, backupPath, nil
}

// stageSetupPlan applies every planned change to a DEEP COPY of cfg and returns
// that copy, ready for SaveConfigTo. It never touches cfg — the staged-copy-then-
// swap idiom internal/tui/update.go:952-971 hand-writes for the one map the model
// picker edits, generalised here because a plan edits an arbitrary set of keys.
//
// The copy is the whole reason the write can be refused late and cheaply: the
// comparison a user read, the values written, and the values committed back are
// three different things, and only a value that exists twice can be swapped in on
// success and dropped on failure. Aliasing instead would put one map in two
// Configs, so a caller mutating its own config afterwards could reach a file that
// was already written — or, worse, a failed write could leave the caller holding
// half of a plan.
//
// Every failure names the key it refused, and none of them touches the
// filesystem: the caller must be able to refuse this and still claim it created
// nothing, so staging precedes the backup by design.
func stageSetupPlan(cfg *appconfig.Config, p setupPlan) (*appconfig.Config, error) {
	staged := configDeepCopyConfig(cfg)
	for _, change := range p.Changes {
		// An empty NewRaw is not "no value for this key" — a plan row always has a
		// value, because the row is the value. buildPlan fills NewRaw for every row
		// it emits; anything else is a hand-built plan or a planner that forgot,
		// and the answer is to refuse the write, not to skip a row and report
		// success. A `remove` row would land here too: the setup plan's vocabulary
		// is set/change only, so deleting is not something it can be asked for.
		if len(bytes.TrimSpace(change.NewRaw)) == 0 {
			return nil, fmt.Errorf("the row for %s carries no JSON value to write, which is a planner bug rather than a no-op", change.Key)
		}
		if !json.Valid(change.NewRaw) {
			return nil, fmt.Errorf("the row for %s carries %s, which is not valid JSON, so writing it would leave %s unreadable",
				change.Key, truncateRenderedValue(configCompact(change.NewRaw), configValueRenderLimit), change.Key)
		}
		if err := setConfigFieldFromRaw(staged, change.Key, change.NewRaw); err != nil {
			return nil, fmt.Errorf("the row for %s cannot be applied: %v", change.Key, err)
		}
	}
	return staged, nil
}

// setConfigFieldFromRaw writes the raw JSON text of one config key into dst.
//
// It decodes through a throwaway Config and copies the result with
// config_sync.go's setConfigField rather than locating the field here, and that is
// deliberate: setConfigField owns the json-tag lookup (and the deep copy), so
// re-deriving tag names in a second place would let the two disagree about which
// keys exist — the exact drift `late config` avoids everywhere else.
// encoding/json matches a top-level document key against the very same tags, so
// `{"compaction-mode":"enabled"}` sets exactly one field, and an unknown key is
// reported by setConfigField's own "not a setting late declares" rather than being
// dropped by json's usual tolerance of unknown fields.
//
// Going through a decode is also what guarantees freshness: the map, slice or
// *bool that lands in dst was allocated by this call and aliases nothing the
// caller holds, so a later caller mutation cannot reach the written file and a
// later write cannot reach the caller's values.
func setConfigFieldFromRaw(dst *appconfig.Config, key string, raw json.RawMessage) error {
	doc, err := json.Marshal(map[string]json.RawMessage{key: raw})
	if err != nil {
		// Reachable: json.Marshal validates a json.RawMessage it is handed, so an
		// invalid value fails here even though stageSetupPlan already checked it.
		return fmt.Errorf("its value cannot be encoded (%v)", err)
	}
	var scratch appconfig.Config
	if err := json.Unmarshal(doc, &scratch); err != nil {
		// A type mismatch — `"true"` for an int field, `70` for a string one —
		// which is a plan that disagrees with the Config struct, and a value the
		// file would reject on the next load.
		return fmt.Errorf("its value does not fit the setting late declares (%v)", err)
	}
	return setConfigField(dst, &scratch, key)
}

// configDeepCopyConfig returns a Config that shares no storage with cfg, using
// the same deep copy `sync` copies fields with. A nil cfg is not an error and is
// not aliased either: it means "nothing was loaded", which stages as an empty
// Config — the file a fresh install writes.
func configDeepCopyConfig(cfg *appconfig.Config) *appconfig.Config {
	if cfg == nil {
		return &appconfig.Config{}
	}
	return configDeepCopyValue(reflect.ValueOf(cfg)).Interface().(*appconfig.Config)
}

// commitSetupPlan copies every written key from the staged config back onto the
// caller's cfg, and is the last thing a successful apply does.
//
// It runs per key rather than replacing *cfg wholesale, so a field this plan knew
// nothing about stays whatever the caller had — the write changed the keys in
// p.Changes and nothing else. Each copy goes through setConfigField, which deep
// copies: cfg never ends up holding the same map the writer marshalled, in either
// direction.
//
// A nil cfg has no in-process state to bring in line with the file, so there is
// nothing to commit — the write stands on its own.
func commitSetupPlan(cfg *appconfig.Config, p setupPlan, staged *appconfig.Config) {
	if cfg == nil {
		return
	}
	for _, change := range p.Changes {
		// Unreachable by construction: stageSetupPlan resolved this same key
		// against these same tags before the first byte was written, and a write
		// that already happened is not unwritten by a commit error. Skipping one
		// field would leave an in-process read behind the file; failing the call
		// would report a write that succeeded as a failure — and the second is the
		// worse answer.
		_ = setConfigField(cfg, staged, change.Key)
	}
}

// backupConfigFile copies the current bytes of path to path+".bak" at 0600 and
// returns that backup path, or "" when there is no file at path to back up. It
// runs BEFORE any byte is written, and every failure it returns aborts the write:
// an apply that could not protect the previous file has no business replacing it.
//
// The mode is set explicitly rather than trusted to os.WriteFile, which applies it
// only when it CREATES the file: a replaced .bak must not fall back to the umask,
// because a backup of a config holds the same model API keys as the config.
//
// Why config_sync.go's backupSyncDestination was not reused, even though it does
// the same copy:
//
//   - It answers "is there a file to back up?" by READING the file and forgiving
//     only os.ErrNotExist. A destination that cannot exist as a path at all —
//     ENOTDIR, a regular file sitting where the config directory must be — is
//     then refused as "it exists but cannot be read to be backed up", which names
//     a file that does not exist and blames the backup for what is the write's own
//     failure. fileExists (config_sync.go:903) is the package's existing answer,
//     "a path that cannot be stat'ed is not a file to back up", and using it lets
//     SaveConfigTo report the real cause instead.
//   - It returns sync's human note strings alongside the path ("backup: …",
//     "replacing the existing backup: …"). applySetupPlan returns paths, not
//     prose: the plan's tail is applyScopeFooter, shared with the menu, and
//     forwarding sync's notes would hand one backup two wordings — precisely what
//     notDurableRefusal exists to prevent.
func backupConfigFile(path string) (string, error) {
	if !fileExists(path) {
		// A fresh install: creating config.json must not fabricate a backup of the
		// file that is not there yet, the same rule refusal 3 enforces for a plan
		// with nothing to do.
		return "", nil
	}
	content, err := os.ReadFile(path)
	if err != nil {
		// It was there a moment ago and cannot be read. Refusing is the only safe
		// answer: the bytes we cannot read are the bytes a rename would destroy.
		return "", fmt.Errorf("refusing to write %s: it exists but cannot be read to be backed up: %w", path, err)
	}
	backupPath := path + ".bak"
	if err := os.WriteFile(backupPath, content, 0o600); err != nil {
		return "", fmt.Errorf("refusing to write %s: could not create the backup %s: %w", path, backupPath, err)
	}
	if err := os.Chmod(backupPath, 0o600); err != nil {
		return "", fmt.Errorf("refusing to write %s: could not secure the backup %s: %w", path, backupPath, err)
	}
	return backupPath, nil
}

// applyScopeFooter is the tail a successful setup apply prints, shared by the
// menu's Compaction step and `-compaction-setup-apply` so neither can describe
// the scope of its own write better than the other.
//
// It says two things and nothing else: which file was written (the fact a script
// greps for), and what the write did NOT reach — which is the sentence
// `late config sync --apply` already prints, reused verbatim rather than
// paraphrased. It is worth printing here for the same reason it is worth printing
// there: writing one layer changes nothing about the other. A project file never
// becomes anyone's ~/.config/late (nothing ever copies it back — late-podman syncs
// the workspace out and never the config directory), and a user file stays
// shadowed by the project file inside a container, so the host is where a plain
// run picks the change up.
func applyScopeFooter(env configenv.Environment, writtenPath, layer string) string {
	return fmt.Sprintf("applied the compaction setup plan to %s (%s layer)\n%s",
		writtenPath, layer, syncWhatDidNotChange(env, layer))
}
