package compaction

// assess.go — the JEV-compaction rollout ASSESSMENT engine: read the shadow
// log ONCE and judge it against the documented rollout criteria, so the
// shadow → pick-a-threshold → enabled → accumulate-outcomes → calibrate loop
// can be automated instead of a human reading a replay table and hand-copying
// calibrate's JSON.
//
// The specification is docs/jev-compaction.md Part 1 "Quick Start" Steps 3-6;
// every rule below cites the section that put it there. In particular the
// docs' own traps are requirements here, not footnotes:
//
//   - Step 3.4: while the rollout is still in shadow mode `still missed` and
//     the `false-negative rate` are ALWAYS 0 (nothing was relocated), so a
//     0.0% reading is not evidence that a high threshold is lossless;
//   - Step 3.3: flat 0.5 scores mean the gateway runs `--mode static` (a
//     constant — a wiring check, not a measurement); scores piled at the ENDS
//     of the range — the documented 0.05/0.95 pair, or 0.0/1.0 for a scorer
//     that saturates instead of clamping — mean the server returns no usable
//     top_logprobs (restart it with `--mode json`);
//   - Step 3.2: only tool results over 4000 bytes AND at least 400 tokens are
//     ever scored, so an empty log usually means "nothing big enough ran";
//   - Step 4.4/5: calibration fits against expand/hit outcomes, which only
//     exist in enabled mode, and needs >= 10 used samples overall and per
//     group;
//   - Step 5 rule 2: a fitted threshold of 0 must NEVER reach config (0 is
//     read as unset, and rejected outright inside compaction-thresholds);
//   - Step 3.4: hosted System One relocates ~25-45% at the 0.35 reference; a
//     local jev-gateway row should land in the 20-35% band;
//   - Step 1 Option C: compaction-backend "offline" scores content hashes,
//     not relevance, and must never stay in a production config.
//
// This file deliberately imports NOTHING from internal/config: the engine is
// data-only. The caller (cmd/late) resolves the backend name and the mode —
// including flag overrides — and hands both over as strings, because "what
// mode is this run in" is config knowledge and an assessment that re-derived
// it would disagree with the running session.

import (
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
)

// DefaultCandidateThresholds is the documented Step 3.4 candidate sweep
// (`late -replay-shadow=0.10,0.20,0.35,0.50,0.65`), used when the caller
// passes no candidates.
var DefaultCandidateThresholds = []float64{0.10, 0.20, 0.35, 0.50, 0.65}

// The documented bars. Each is quoted from the quickstart so a change to the
// doc is a change to the engine's numbers, visible in one place.
const (
	// AssessMinAdmitDecisions is the minimum number of admit decisions worth
	// judging a threshold on: Step 3.4 asks for "at least a few dozen
	// `admit` lines, ideally across multiple tools".
	AssessMinAdmitDecisions = 24
	// CalibrateMinUsed is Step 4.4's "-calibrate-min-used, default 10": at
	// least 10 used samples overall (and per group, for an override).
	CalibrateMinUsed = 10
	// CalibrateMaxLoss is Step 5's "-calibrate-max-loss (default 0.1, i.e.
	// 10%)" loss budget: the highest threshold whose observed loss stays
	// within it is the fit.
	CalibrateMaxLoss = 0.1
	// RelocatedShareHostedLow/High: Step 3.4 for the hosted backends —
	// "0.35 is the default reference threshold (typically relocating ~25-45%
	// of segments)".
	RelocatedShareHostedLow  = 0.25
	RelocatedShareHostedHigh = 0.45
	// RelocatedShareLocalLow/High: Step 3.4 for a local jev-gateway row —
	// "Pick the threshold row that relocates roughly 20-35% of segments
	// (relocated / (kept + relocated))".
	RelocatedShareLocalLow  = 0.20
	RelocatedShareLocalHigh = 0.35
)

// Verdict is how one axis of the rollout reads. VerdictBlocked overrides the
// evidence-based values: the numbers exist but cannot be trusted.
type Verdict string

const (
	// VerdictReady: enough trustworthy evidence on this axis.
	VerdictReady Verdict = "ready"
	// VerdictThin: evidence exists but is below the documented bar.
	VerdictThin Verdict = "thin"
	// VerdictEmpty: nothing to read at all.
	VerdictEmpty Verdict = "empty"
	// VerdictBlocked: the scorer or the backend makes any judgement here
	// meaningless — fix the scorer or wire a backend, do not pick a threshold.
	VerdictBlocked Verdict = "blocked"
)

// ScoreSpread summarises the sample scores — the Step 3.3 sanity check
// ("non-trivial score spread"), automatable and assertable.
type ScoreSpread struct {
	// Samples is the number of scored admit decisions the spread covers
	// (the same population as Assessment.Decisions).
	Samples int `json:"samples"`
	// Min, Max and Mean are over the sample scores. Zero when Samples is 0.
	Min float64 `json:"min"`
	// Max is the highest sample score.
	Max float64 `json:"max"`
	// Mean is the arithmetic mean sample score.
	Mean float64 `json:"mean"`
	// FlatHalf is true when >= 90% of samples equal 0.5 exactly: the gateway
	// is answering with a constant (Step 3.3 "Flat 0.5").
	FlatHalf bool `json:"flat_half"`
	// Clamped is true when >= 90% of samples sit at one END of the score range
	// with nothing graded between them: the no-logprobs clamp (Step 3.3
	// "Strictly 0.05 and 0.95"), in whichever way a given scorer fails to
	// emit graded probabilities — the gateway parks at 0.05/0.95, a saturating
	// logprob parks at 0.0/1.0. See spreadOf for the share rule.
	Clamped bool `json:"clamped"`
	// Degenerate is true from 10 samples up when Max-Min < 0.01: the scorer
	// returns one number, so no threshold can separate essential from noise.
	Degenerate bool `json:"degenerate"`
}

// Candidate is one replayed threshold (a -replay-shadow row) plus the share
// judgement Step 3.4 asks for.
type Candidate struct {
	// Threshold is the replayed keep threshold.
	Threshold float64 `json:"threshold"`
	// Kept and Relocated are decision-entry counts (kept: score >= threshold;
	// relocated: score < threshold).
	Kept      int `json:"kept"`
	Relocated int `json:"relocated"`
	// RelocatedShare is Relocated/(Kept+Relocated) — Step 3.4's denominator
	// — or 0 when nothing was replayed (never a divide-by-zero). A 0 here is
	// AMBIGUOUS by design, because a JSON number cannot say "not measured":
	// callers that render it must go through FormatShare, which prints
	// n/a (0 decisions replayed at this threshold) whenever Kept+Relocated is 0,
	// so the text surfaces never show a structural zero as 0.0%.
	RelocatedShare float64 `json:"relocated_share"`
	// TokensSaved and StillMissed come straight from the replay row.
	TokensSaved int `json:"tokens_saved"`
	StillMissed int `json:"still_missed"`
	// InBand is true when RelocatedShare sits inside the band documented for
	// the resolved backend (hosted vs local, see bandFor).
	InBand bool `json:"in_band"`
}

// FitPopulation is the population the threshold fit ACTUALLY ran on, set
// against everything the log adjudicated. It exists because an adjudicated
// shadow log is mostly non-candidates: a `skipped` retrieval decision records a
// record that fell below the retrieval floor and was never a relocation
// prospect, yet it still carries score fields. A recommendation drawn from such
// a log reads like a recommendation about candidates unless the report says
// which fraction of the log the fit saw at all.
//
// The exclusion itself is NOT a policy of this type: SamplesFromEntries already
// hands FitThresholds only admit decisions (shadow.go's isAdmitSample requires an
// empty Action, and isElideDecision drops every retrieve decision from the
// replay table and the false-negative ledger). FitPopulation MEASURES what that
// exclusion left out so a reader can judge the sample — it changes no count.
type FitPopulation struct {
	// Adjudicated is every per-segment decision line read from the log: admit
	// decisions plus the store read side's `injected`/`skipped` retrieval
	// decisions. Outcome lines (expand/hit), tripwire overrides and history-run
	// summaries are not adjudications of a segment and are not counted.
	Adjudicated int `json:"adjudicated"`
	// Fitted is how many lines FitThresholds was actually handed — the admit
	// decisions, i.e. the same count as Assessment.Decisions, restated here
	// because it is the denominator of every claim the fit makes.
	Fitted int `json:"fitted"`
	// Skipped is how many adjudicated lines are `skipped` retrieval decisions:
	// below the retrieval floor, never injected, never a relocation candidate.
	Skipped int `json:"skipped"`
	// Injected is how many are `injected` retrieval decisions: the read side
	// putting a stored record into a request. That is the retrieval axis, not the
	// elide axis this log is replayed on.
	Injected int `json:"injected"`
	// Other is Adjudicated minus Fitted, Skipped and Injected: decision lines the
	// fitter could not use for any other reason (an admit line with no segment
	// id, a retrieval line with an unrecognised action). Computed by subtraction,
	// so the four counts always reconcile to Adjudicated.
	Other int `json:"other"`
	// Share is Fitted/Adjudicated, or 0 when Adjudicated is 0. JSON carries it as
	// a number because JSON has no n/a; PopulationLine renders a zero denominator
	// as n/a and never as a numeric zero.
	Share float64 `json:"share"`
}

// PopulationLine states in one line the population the fit ran on and what was
// left out of it, so a reader can see for themselves that a threshold fitted on
// a thin slice of the log is a thin-slice threshold. The share follows the same
// honesty rule as every other ratio here: with nothing fitted there is no
// percentage, only n/a and the reason.
func (p FitPopulation) PopulationLine() string {
	// FormatShare's n/a branch already carries its reason in parentheses, so
	// nesting it in a second pair would print "n/a (0 admit decisions to fit on))"
	// and make the missing measurement look like a typo. A real percentage keeps
	// the tidy parenthetical it always had.
	share := FormatShare(p.Share, p.Fitted, NARreasonNothingFitted)
	if strings.HasPrefix(share, RateNotApplicable) {
		share = " " + share
	} else {
		share = " (" + share + ")"
	}
	head := fmt.Sprintf("%d admit decisions of %d adjudicated records%s", p.Fitted, p.Adjudicated, share)
	if p.Adjudicated == 0 {
		return head + " — the log holds no adjudicated records, so no threshold was fitted at all"
	}
	return fmt.Sprintf("%s; excluded from the fit: %d below-floor `skipped` and %d `injected` retrieval decisions plus %d other non-candidate lines — none of them is a relocation prospect, so counting them would fit a threshold to the admission floor rather than to candidates",
		head, p.Skipped, p.Injected, p.Other)
}

// FalseNegativeReading is the false-negative rate together with the two counts
// that decide whether it measured anything at all.
//
// It exists because the rate alone cannot tell a measurement from the absence
// of one: FalseNegativeRateFromEntries returns 0 both when nothing was elided
// (zero denominator) and when segments were elided but NO expand/hit outcome
// line exists yet — the shadow-mode case, where the numerator is 0 by
// construction because relocating nothing means nothing could be fetched back.
// Printing that second 0 as "0.0%" tells a reader "we tested this and it never
// fires", which is precisely the number someone then tunes a threshold on
// (Step 3.4).
type FalseNegativeReading struct {
	// Rate is FalseNegativeRateFromEntries over the same entries — literally the
	// same call, so the printed number can never differ from the ledger's.
	Rate float64 `json:"rate"`
	// ElidedSegments is the denominator: distinct segment ids elided at their own
	// recorded threshold, counted with the very elidedAtOwnThreshold predicate
	// the rate runs on (no parallel tally that can drift from it).
	ElidedSegments int `json:"elided_segments"`
	// Outcomes is the ledger the numerator needs: the same Expands+Hits the
	// assessment prints as "used outcomes". Zero of them means the numerator
	// cannot be anything but 0, so the rate is not a measurement.
	Outcomes int `json:"outcomes"`
}

// FalseNegativeReadingFromEntries builds the reading over entries the caller
// already holds (the same Snapshot the replay rows come from). It reuses
// FalseNegativeRateFromEntries for the number itself and StatsFromEntries for
// the outcome count, so all three figures share one source of truth.
func FalseNegativeReadingFromEntries(entries []ShadowEntry) FalseNegativeReading {
	r := FalseNegativeReading{Rate: FalseNegativeRateFromEntries(entries)}
	elided := make(map[string]bool)
	for _, e := range entries {
		if e.isElideDecision() && e.SegmentID != "" && elidedAtOwnThreshold(e) {
			elided[e.SegmentID] = true
		}
	}
	r.ElidedSegments = len(elided)
	st := StatsFromEntries(entries)
	r.Outcomes = st.Expands + st.Hits
	return r
}

// RateLine renders the rate as a percentage, or as n/a plus the reason it is
// not a measurement. Nothing here waits on a flag: the reason is part of the
// number, because a reader who cannot see the denominator cannot use the ratio.
func (r FalseNegativeReading) RateLine() string {
	switch {
	case r.ElidedSegments <= 0:
		// No denominator at all: nothing was ever elided at its own recorded
		// threshold, so there was no population this threshold could be wrong
		// about — which is not the same as having been right.
		return rateLabel + FormatShare(0, r.ElidedSegments, NARreasonNothingElided)
	case r.Outcomes <= 0:
		// A denominator with an impossible numerator: with no expand/hit outcome
		// line in the log the rate cannot be non-zero, which is exactly what a
		// shadow-mode log looks like (Step 3.4: 0.0% is not evidence of a
		// lossless threshold), and the fix is named with it.
		return rateLabel + RateNotApplicable + " (" + NARreasonNoOutcomeLines + ")"
	default:
		return fmt.Sprintf("%s%.1f%%", rateLabel, r.Rate*100)
	}
}

// Recommendation is the threshold to write, with the reason — the thing a
// human used to derive by eye from a replay table and calibrate's JSON.
type Recommendation struct {
	// Threshold is always > 0: a 0 means "never elide" and config cannot
	// carry it (Step 5 rule 2), so it is never recommended.
	Threshold float64 `json:"threshold"`
	// Source names the tier of the precedence chain that produced Threshold:
	// "calibrated" (FitThresholds won), "relocated-share" (the replay table's
	// band choice), or "reference-default" (0.35, nothing to judge).
	Source string `json:"source"`
	// Rationale is a single-line, human-readable justification naming the
	// doc rule it followed.
	Rationale string `json:"rationale"`
	// Overrides are the calibrated per-group thresholds, ready for
	// compaction-thresholds (the caller does calibrate's key RENAME:
	// "keep_threshold"/"thresholds" → compaction-threshold/compaction-thresholds,
	// Step 5 rule 1). Empty unless the calibrated tier won.
	Overrides map[string]float64 `json:"overrides,omitempty"`
	// OverridesDropped names, single-line and with the reason, every fitted
	// value that was thrown out rather than recommended — the global one
	// under the calibrator's own group name "*", per-group ones as
	// "tool:bash=0 (…)" (Step 5 rule 2).
	OverridesDropped []string `json:"overrides_dropped,omitempty"`
}

// AgentCounts is ONE AGENT's slice of the shadow log — the same counters the
// blended Assessment reports above, restricted to the entries that agent
// wrote. It exists because the resolved compaction mode is per agent: the root
// can be report-only while child agents apply real relocations through the
// same process-wide pipeline, so decisions from the two modes are different
// measurements and blending them answers a question nobody asked.
type AgentCounts struct {
	// Agent is the writer as recorded on the entry (common.MainAgentID,
	// "sub-N"). Empty together with Unattributed set is the bucket of entries
	// written before per-agent attribution existed.
	Agent string `json:"agent"`
	// Unattributed marks the bucket of lines with no agent id — a BLEND of
	// whatever modes were in force when they were written, never one agent.
	Unattributed bool `json:"unattributed,omitempty"`
	// Decisions is the admit-decision count of this group (the same
	// population Assessment.Decisions counts, per agent).
	Decisions int `json:"decisions"`
	// DistinctSegments is how many distinct segments those decisions cover.
	DistinctSegments int `json:"distinct_segments"`
	// ElidedDecisions counts decisions below their own recorded floor —
	// "would have been" for a report-only agent, applied for an armed one.
	ElidedDecisions int `json:"elided_decisions"`
	// Expands and Hits are the distinct item ids carrying each outcome in
	// this group. Outcomes are attributed to the agent that WROTE them, so a
	// group's ledger is its own, not the whole log's.
	Expands int `json:"expands"`
	Hits    int `json:"hits"`
}

// Assessment is one shadow log judged against the documented rollout
// criteria. Produced by a single log read; safe to marshal for a status
// endpoint or a diagnostic dump.
type Assessment struct {
	// ShadowPath is the log that was read (resolved from "" to
	// DefaultShadowPath).
	ShadowPath string `json:"shadow_path"`
	// LogPresent is false when the file does not exist — the normal state of
	// a fresh install, and never an error.
	LogPresent bool `json:"log_present"`
	// Decisions is the number of admit decisions (the sample population,
	// len(SamplesFromEntries)); a segment scored twice counts twice.
	Decisions int `json:"decisions"`
	// DistinctSegments is how many DISTINCT segments those decisions cover
	// (DistinctDecisionSegments): N decisions is not N segments.
	DistinctSegments int `json:"distinct_segments"`
	// Agents is the per-agent split of the same populations, one row per agent
	// id found in the log plus the unattributed bucket, ordered with the
	// unattributed bucket last. It is EMPTY when no entry carries an agent id —
	// every shadow log written before per-agent attribution existed — which is
	// precisely when the blended fields above are the whole story and this
	// assessment reads exactly as it always did.
	//
	// The candidate table, the spread and the recommendation stay BLENDED across
	// agents: they are computed over the whole log, and with more than one agent
	// in the sample they describe no single agent's mode. AttributionLines says
	// both of those out loud; never quote a blended figure as one agent's.
	Agents []AgentCounts `json:"agents,omitempty"`
	// Unattributed is how many entries carry no agent id at all — lines written
	// before per-agent attribution existed, and therefore a blend of whatever
	// modes were in force when they were written.
	Unattributed int `json:"unattributed,omitempty"`
	// Expands and Hits are the distinct item ids carrying each outcome type.
	Expands int `json:"expands"`
	Hits    int `json:"hits"`
	// UsedOutcomes is Expands+Hits: a DELIBERATELY coarse count. An expand
	// and a hit naming the same segment are two different events (the agent
	// fetched content back, and content was used after retrieval), so this
	// sums them rather than de-duplicating: it answers "did ANY outcome
	// ledger start to fill?", which is the only question the rollout asks of
	// it. The precise populations stay available as Expands and Hits.
	UsedOutcomes int `json:"used_outcomes"`
	// Malformed is the snapshot's count of lines that failed to decode (the
	// torn residue of a crash mid-append).
	Malformed int `json:"malformed"`
	// Backend and CurrentMode echo what the CALLER resolved; the engine never
	// reads config.json.
	Backend     string `json:"backend,omitempty"`
	CurrentMode string `json:"current_mode,omitempty"`
	// Spread is the Step 3.3 sanity check.
	Spread ScoreSpread `json:"spread"`
	// Candidates are the replayed thresholds, ascending.
	Candidates []Candidate `json:"candidates,omitempty"`
	// Sufficiency judges whether the log is fit to pick a threshold from at
	// all; Calibratability judges whether the outcome ledger can fit one.
	Sufficiency     Verdict `json:"sufficiency"`
	Calibratability Verdict `json:"calibratability"`
	// FitPossible is true when FitThresholds accepted the samples; FitReason
	// is its error text (single line) when it did not.
	FitPossible bool   `json:"fit_possible"`
	FitReason   string `json:"fit_reason,omitempty"`
	// Population is the sample the fit above actually ran on, beside everything
	// the log adjudicated, so a recommendation fitted on a few percent of the log
	// cannot be read as a judgement of the whole of it.
	Population FitPopulation `json:"population"`
	// Recommendation is the threshold to write, and why.
	Recommendation Recommendation `json:"recommendation"`
	// SuggestedMode is the next mode for the rollout ("shadow"/"enabled"), or
	// "" meaning NO mode change. It is a suggestion, never applied here.
	SuggestedMode string `json:"suggested_mode,omitempty"`
	// Warnings is everything the user must see, deduplicated in first-seen
	// order and normalised to single lines (they render in a table cell and a
	// status bar).
	Warnings []string `json:"warnings,omitempty"`
}

// Recommendation.Source values. Kept unexported — the exported surface is the
// type and its fields; the string values are the contract cmd/late renders.
const (
	recSourceCalibrated     = "calibrated"
	recSourceRelocatedShare = "relocated-share"
	recSourceReference      = "reference-default"
)

// calibrateGlobalGroup is FitThresholds' own name for the global group, used
// in OverridesDropped when the GLOBAL threshold is what got dropped.
const calibrateGlobalGroup = "*"

// The mode spellings this engine compares against. They mirror config's
// compaction-mode values WITHOUT importing internal/config (the engine stays
// data-only); the caller resolves the mode, flag overrides included.
const (
	modeOff     = "off"
	modeShadow  = "shadow"
	modeEnabled = "enabled"
)

// The scorer signatures of Step 3.3. Exact float equality is intended for the
// values a server PRINTS: the gateway emits the literal 0.5 in `--mode static`
// and the literal 0.05/0.95 pair for its no-logprobs clamp, and encoding/json
// parses a decimal to the nearest float64 — the same value as these literals.
// The ends of the range are matched through an epsilon instead, because a
// scorer gets to 0.0 and 1.0 by ARITHMETIC (a logprob difference that
// saturates sigmoid, a probability rounded to the nearest representable
// float), not by emitting a constant.
const (
	scoreFlatHalf  = 0.5
	scoreClampLow  = 0.05
	scoreClampHigh = 0.95
	// scoreRangeLow / scoreRangeHigh are the ends of the score range, and
	// scoreEndpointEpsilon says how near one counts as AT one: tight enough
	// that a genuine graded score never counts (the docs' own example of a
	// calibrated scorer is 0.02 for filler — three orders of magnitude clear
	// of the wall), loose enough to catch 0.0, 1.0 and the ~1e-9 a saturating
	// logprob leaves behind them.
	scoreRangeLow        = 0.0
	scoreRangeHigh       = 1.0
	scoreEndpointEpsilon = 1e-9
	// spreadSignatureShare is "always 0.05/0.95" / "flat 0.5" in numbers: a
	// signature is what the log is doing when at least this share of samples
	// carries it. Below it the spread is a real spread with odd values.
	spreadSignatureShare = 0.9
	// spreadDegenerateSamples / spreadDegenerateRange: from 10 samples, a
	// max-min under 0.01 is one number, not a distribution.
	spreadDegenerateSamples = 10
	spreadDegenerateRange   = 0.01
)

// The warning wording. Package-level consts so cmd/late, the TUI and the
// tests all share ONE copy of each sentence. Every one renders on a single
// line.
const (
	// warnMissingLog reuses the CLI's existing wording verbatim
	// (cmd/late/main.go, runReplayShadow/runCalibrate) apart from the leading
	// capital, which a table cell drops.
	warnMissingLog = "no shadow log at %s — nothing scored yet (compaction modes shadow and enabled write it)"
	// warnNoDecisions is Step 3.2's admission trigger: an empty log is
	// normally "nothing big enough ran", not a broken scorer.
	warnNoDecisions = "no admit decisions in the shadow log — only tool results over 4000 bytes AND at least 400 tokens are ever scored (Step 3.2), so this usually means nothing big enough has run yet, or a startup/auth warning disabled scoring"
	// warnThinLog is Step 3.4's bar ("at least a few dozen admit lines"):
	// %d = decisions seen, %d = the bar.
	warnThinLog = "shadow log has only %d admit decisions — below the %d needed to pick a threshold (Step 3.4 asks for at least a few dozen admit lines, ideally across multiple tools): keep working in shadow mode and re-assess"
	// warnFlatHalfScores is Step 3.3's "Flat 0.5" reading.
	warnFlatHalfScores = "score spread is flat at 0.5 — the gateway is running --mode static, which answers with a constant: this is a wiring check only and says nothing about relevance (Step 3.3)"
	// warnClampedScores is Step 3.3's "Strictly 0.05 and 0.95" reading, worded
	// for what the signature actually is — mass pinned at the ENDS of the
	// range — so it stays true for the gateway's 0.05/0.95 pair AND for a
	// scorer that saturates at 0.0/1.0 instead.
	warnClampedScores = "scores are clamped to the ends of the score range (0.05/0.95, or 0.0/1.0) — the server returns no usable top_logprobs, so every score is the no-logprobs fallback: enable logprobs on the chat server or restart jev-gateway with --mode json (Step 3.3)"
	// warnDegenerateSpread is the third way a scorer fails to measure: %v =
	// max-min, %d = samples.
	warnDegenerateSpread = "score spread is degenerate: max-min = %v over %d samples (under 0.01) — the scorer does not separate essential from noise, so no threshold chosen from these scores can be trusted (Step 3.3)"
	// warnNoBackend: with nothing resolving, compaction degrades to shadow and
	// scores nothing, so the log cannot support a threshold choice.
	warnNoBackend = "no scoring backend resolved — with no backend nothing is ever scored (compaction never blocks a turn), so this log cannot support a threshold choice until Step 1/Step 2 resolve one"
	// warnOfflineBackend is Step 1 Option C's warning.
	warnOfflineBackend = "compaction-backend \"offline\" scores deterministic SHA-256 content hashes, not relevance, and it overrides JEV_API and auto-detection: never leave it in a production config (Step 1 Option C)"
	// warnNoOutcomes is Step 4.4/Step 5: the calibration input does not exist
	// in shadow mode.
	warnNoOutcomes = "calibration needs expand/hit outcomes, which only exist in enabled mode (or in a -calibrate-samples file): a shadow-only log can never calibrate (Step 4.4)"
	// warnShadowZero is Step 3.4's honesty note about a 0.0% false-negative
	// rate while in shadow.
	warnShadowZero = "in shadow mode `still missed` and `false-negative rate` are always 0 because NOTHING was relocated — 0.0% is not evidence that a high threshold like 0.65 is lossless (Step 3.4)"
	// warnThresholdsDropped is Step 5 rule 2; %s lists the dropped values.
	warnThresholdsDropped = "fitted thresholds of 0 were dropped from the recommendation — a fitted 0 means \"never elide\", but config reads 0 as UNSET and rejects 0 in compaction-thresholds, whose valid range is (0, 1] (Step 5 rule 2): %s"
	// warnGlobalFitZero is the same rule applied to the GLOBAL fit, which
	// rejects the whole calibrated layer; %v = the fallback threshold,
	// %s = the fallback tier.
	warnGlobalFitZero = "the calibrated global threshold is 0 (\"never elide\"), which config cannot carry, so the calibrated tier was rejected in favour of %v from %s — inspect -calibrate-curve, check whether the scorer is uncalibrated, or try a slightly higher -calibrate-max-loss (Step 5 rule 2)"
	// warnEnableRefused is the WHY behind staying in shadow when a scorer
	// signature — not thin data — is what blocks enabling.
	warnEnableRefused = "not suggesting \"enabled\": the score spread still carries a scorer signature (Step 3.3), so enabling now would relocate real content on scores that measure nothing — fix the scorer first"
	// warnPartialAttribution is the honesty line for a partially attributed
	// sample: %d = entries with no agent id. It fires only when a per-agent
	// split is actually being shown, because a log with NO attribution at all has
	// no split to call incomplete and keeps the single-mode report unchanged.
	warnPartialAttribution = "part of this sample predates per-agent attribution: %d entries carry no agent id, so the per-agent split is INCOMPLETE and the blended decisions, spread, candidates and recommendation above are not any single agent's — with the mode resolved per agent (report-only root, applying subagents) they mix decisions from different modes and must not be quoted as one"
)

// zeroThresholdReason is the per-value justification carried inside every
// OverridesDropped entry (Step 5 rule 2).
const zeroThresholdReason = "a fitted 0 means \"never elide\" and config cannot carry it: 0 is read as unset (silently 0.35) and rejected inside compaction-thresholds, whose valid range is (0, 1]"

// readSnapshotOnce is the ONE place this file reads log content, and it reads
// it exactly once (Snapshot). It exists as a package-level seam so the
// single-read contract is testable without a production hook: assess_test.go
// swaps it for a counting wrapper. Like Snapshot it is not nil-safe and must
// never run on a render path.
var readSnapshotOnce = func(path string) (ShadowSnapshot, error) {
	l, err := NewShadowLogAt(path)
	if err != nil {
		return ShadowSnapshot{}, err
	}
	return l.Snapshot()
}

// Assess reads the shadow log ONCE and judges it against the documented
// rollout criteria. backendName is the resolved backend ("typesafe",
// "openrouter", "gateway"), the literal "offline", or "" when nothing
// resolved; currentMode is off|shadow|enabled as THIS run resolved them
// (flag overrides included). The caller resolves both — the engine never
// reads config.json.
//
// candidates defaults to DefaultCandidateThresholds; maxLoss outside [0, 1]
// and minUsed below 1 fall back to the documented Step 5 defaults
// (CalibrateMaxLoss / CalibrateMinUsed). A missing log is NOT an error: it is
// the normal state of a fresh install (LogPresent=false, VerdictEmpty).
//
// It performs exactly one read of the log file — one os.Stat plus one
// Snapshot — and answers every question (decisions, samples, the candidate
// table, the outcome counts, the malformed tally) from the entries that read
// returned, via the *FromEntries helpers. No accessor that re-reads the whole
// file is called here.
func Assess(shadowPath, backendName, currentMode string, candidates []float64, maxLoss float64, minUsed int) (Assessment, error) {
	// maxLoss 0 is a real budget ("no used segment may be elided"), so only
	// values OUTSIDE [0,1] are treated as unset. minUsed < 1 would fit groups
	// on zero evidence, so anything below 1 is unset.
	if math.IsNaN(maxLoss) || maxLoss < 0 || maxLoss > 1 {
		maxLoss = CalibrateMaxLoss
	}
	if minUsed < 1 {
		minUsed = CalibrateMinUsed
	}

	path := shadowPath
	if path == "" {
		p, err := DefaultShadowPath()
		if err != nil {
			return Assessment{}, err
		}
		path = p
	}

	a := Assessment{ShadowPath: path, Backend: backendName, CurrentMode: currentMode}
	var warns warningList

	present, err := logExists(path)
	if err != nil {
		return Assessment{}, err
	}
	a.LogPresent = present
	var snap ShadowSnapshot
	if present {
		// THE one read (rule 2). Everything below is pure computation over
		// snap.Entries — Stats/Samples/Replay/FalseNegative all have
		// *FromEntries twins precisely so an assessment does not decode the
		// file once per question.
		snap, err = readSnapshotOnce(path)
		if err != nil {
			return Assessment{}, err
		}
	} else {
		warns.addf(warnMissingLog, path)
	}
	entries := snap.Entries
	a.Malformed = snap.Malformed

	// --- counts (rule 3) ---
	samples := SamplesFromEntries(entries)
	a.Decisions = len(samples)
	a.DistinctSegments = DistinctDecisionSegments(entries)
	// The fit's own population, measured beside the totals it is drawn from:
	// Fitted is the very sample slice FitThresholds is handed below, so the
	// disclosure can never disagree with the fit (rule 3 again — one read, one
	// set of counts, no second tally).
	a.Population = fitPopulation(entries, len(samples))
	st := StatsFromEntries(entries)
	a.Expands, a.Hits = st.Expands, st.Hits
	a.UsedOutcomes = a.Expands + a.Hits

	// --- per-agent attribution ---
	// The mode is resolved PER AGENT, so the blended counts above are only one
	// agent's story when the log holds one agent's decisions. Split them; and
	// when part of the sample carries no agent id at all, say the split is
	// incomplete rather than let a blended total read as a per-agent one.
	a.Agents, a.Unattributed = agentSplit(entries)
	if len(a.Agents) > 0 && a.Unattributed > 0 {
		warns.addf(warnPartialAttribution, a.Unattributed)
	}

	// --- Step 3.3 score spread (rule 4) ---
	a.Spread = spreadOf(samples)

	// --- Step 3.4 candidate table (rule 7) ---
	ths := candidates
	if len(ths) == 0 {
		ths = DefaultCandidateThresholds
	}
	a.Candidates = candidatesFromRows(ReplayRowsFromEntries(entries, ths), backendName)

	// --- sufficiency bar (rule 5) ---
	switch {
	case a.Decisions == 0:
		a.Sufficiency = VerdictEmpty
		warns.add(warnNoDecisions)
	case a.Decisions < AssessMinAdmitDecisions:
		a.Sufficiency = VerdictThin
		warns.addf(warnThinLog, a.Decisions, AssessMinAdmitDecisions)
	default:
		a.Sufficiency = VerdictReady
	}
	// The scorer signatures, then what they override. A signature is not a
	// small-sample problem: 1000 flat 0.5 scores are still 1000 constants.
	if a.Spread.FlatHalf {
		warns.add(warnFlatHalfScores)
	}
	if a.Spread.Clamped {
		warns.add(warnClampedScores)
	}
	if a.Spread.Degenerate {
		warns.addf(warnDegenerateSpread, a.Spread.Max-a.Spread.Min, a.Spread.Samples)
		a.Sufficiency = VerdictBlocked
	}
	if backendName == "" {
		warns.add(warnNoBackend)
		a.Sufficiency = VerdictBlocked
	}

	// --- offline honesty (rule 11) and shadow-mode honesty (rule 10) ---
	if backendName == OfflineBackendName {
		warns.add(warnOfflineBackend)
	}
	if currentMode == modeShadow && a.UsedOutcomes == 0 {
		warns.add(warnShadowZero)
	}

	// --- calibratability (rule 6) ---
	usedSamples := 0
	for _, s := range samples {
		if s.Used {
			usedSamples++
		}
	}
	def, overrides, fitErr := FitThresholds(samples, maxLoss, minUsed, DefaultGrid)
	switch {
	case fitErr == nil:
		a.Calibratability = VerdictReady
		a.FitPossible = true
	default:
		a.FitReason = oneLine(fitErr.Error())
		a.Calibratability = VerdictThin
		if len(samples) == 0 {
			// Nothing to fit on at all — not merely a thin ledger.
			a.Calibratability = VerdictEmpty
		}
	}
	if a.UsedOutcomes == 0 {
		warns.add(warnNoOutcomes)
	}

	// --- recommendation (rule 8): calibrated > relocated-share > reference
	// default, and never a value <= 0 (Step 5 rule 2) ---
	var (
		dropped  []string
		accepted *Recommendation
	)
	if a.FitPossible {
		keep := map[string]float64{}
		for _, g := range sortedGroups(overrides) {
			if v := overrides[g]; v > 0 {
				keep[g] = v
				continue
			}
			dropped = append(dropped, droppedEntry(g, overrides[g]))
		}
		if def > 0 {
			accepted = &Recommendation{
				Threshold:        def,
				Source:           recSourceCalibrated,
				Rationale:        calibratedRationale(def, usedSamples, maxLoss),
				OverridesDropped: orNil(dropped),
			}
			if len(keep) > 0 {
				accepted.Overrides = keep
			}
		} else {
			// The GLOBAL fitted 0: the whole calibrated layer is rejected,
			// because every per-group override inherits from it. Report the
			// global first, then any group that also fitted 0.
			dropped = append([]string{droppedEntry(calibrateGlobalGroup, def)}, dropped...)
		}
	}
	if accepted != nil {
		a.Recommendation = *accepted
	} else if pick, ok := pickByRelocatedShare(a.Candidates, backendName); ok {
		a.Recommendation = Recommendation{
			Threshold:        pick.Threshold,
			Source:           recSourceRelocatedShare,
			Rationale:        shareRationale(pick, backendName),
			OverridesDropped: orNil(dropped),
		}
	} else {
		a.Recommendation = Recommendation{
			Threshold:        DefaultRelocationThreshold,
			Source:           recSourceReference,
			Rationale:        referenceRationale(),
			OverridesDropped: orNil(dropped),
		}
	}
	if len(dropped) > 0 {
		warns.addf(warnThresholdsDropped, strings.Join(dropped, "; "))
	}
	if a.FitPossible && def <= 0 {
		warns.addf(warnGlobalFitZero, a.Recommendation.Threshold, a.Recommendation.Source)
	}

	// --- mode suggestion (rule 9) ---
	switch currentMode {
	case modeOff:
		// Step 3: shadow is where the rollout starts; there is nothing to
		// lose by scoring, and nothing gets scored without it.
		a.SuggestedMode = modeShadow
	case modeShadow:
		// Enabling is refused unless the log is sufficient AND the spread
		// carries no scorer signature AND a backend actually resolved.
		if a.Sufficiency == VerdictReady && !a.Spread.Degenerate && !a.Spread.FlatHalf && !a.Spread.Clamped && backendName != "" {
			a.SuggestedMode = modeEnabled
		}
	default:
		// enabled (and anything unrecognised): thresholds only, no mode
		// change to suggest.
	}
	if currentMode == modeShadow && a.SuggestedMode == "" && (a.Spread.FlatHalf || a.Spread.Clamped || a.Spread.Degenerate) {
		// Tell the user WHY enabling was refused: the blocker is the scorer,
		// not the amount of data (Step 3.3).
		warns.add(warnEnableRefused)
	}

	a.Warnings = warns.items
	return a, nil
}

// agentSplit groups the log by ShadowEntry.Agent and counts, per group, the
// same populations the blended Assessment counts. It returns the rows (the
// unattributed bucket last, so the readable agent ids come first) and the
// number of entries that carry no agent id at all.
//
// Two cases are deliberately NOT rows: an empty log (no rows, 0 unattributed),
// and a log in which NO entry carries an agent id — every shadow log on disk
// today. Returning no rows for the second case is what keeps today's single-mode
// assessment byte-for-byte available: there is no split to show, so the blended
// counts stay the whole story and no half-truth about "the main agent" is
// printed over a corpus that is not one agent's.
//
// An outcome line is attributed to the agent that WROTE it, exactly like a
// decision, so a group's expand/hit ledger is its own. That also means a log
// whose decisions are attributed while its outcomes are not shows those outcomes
// under the unattributed row and nothing under the agents' — the honest shape of
// a partially attributed sample, not a bug to smooth over.
func agentSplit(entries []ShadowEntry) (agents []AgentCounts, unattributed int) {
	if len(entries) == 0 {
		return nil, 0
	}
	grouped := make(map[string][]ShadowEntry, 4)
	for _, e := range entries {
		if e.Agent == "" {
			unattributed++
		}
		grouped[e.Agent] = append(grouped[e.Agent], e)
	}
	if len(grouped) == 1 && unattributed == len(entries) {
		return nil, unattributed
	}
	keys := make([]string, 0, len(grouped))
	for k := range grouped {
		if k == "" {
			continue // emitted last, after the real ids
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	build := func(key string) AgentCounts {
		st := StatsFromEntries(grouped[key])
		return AgentCounts{
			Agent:            key,
			Unattributed:     key == "",
			Decisions:        st.Decisions,
			DistinctSegments: DistinctDecisionSegments(grouped[key]),
			ElidedDecisions:  st.ElidedDecisions,
			Expands:          st.Expands,
			Hits:             st.Hits,
		}
	}
	for _, k := range keys {
		agents = append(agents, build(k))
	}
	if _, ok := grouped[""]; ok {
		agents = append(agents, build(""))
	}
	return agents, unattributed
}

// AttributionLine renders the per-agent split side by side for a caller that
// prints an assessment (cmd/late, a status endpoint), and "" when there is
// nothing to split — the all-unattributed and empty-log cases, where today's
// single-mode output is the whole output.
//
// When part of the sample predates attribution the line says so itself, so a
// reader cannot take the split as complete even if only the line is printed.
func (a Assessment) AttributionLine() string {
	if len(a.Agents) == 0 {
		return ""
	}
	parts := make([]string, 0, len(a.Agents))
	for _, g := range a.Agents {
		parts = append(parts, fmt.Sprintf("%s dec %d seg %d el %d exp %d hit %d",
			g.Label(), g.Decisions, g.DistinctSegments, g.ElidedDecisions, g.Expands, g.Hits))
	}
	line := "per-agent: " + strings.Join(parts, " | ")
	if a.Unattributed > 0 {
		line += fmt.Sprintf(" — split INCOMPLETE: %d entries predate per-agent attribution", a.Unattributed)
	}
	return line
}

// Label names the group for a report: the agent id, or a phrase that refuses to
// pretend the pre-attribution bucket is an agent.
func (c AgentCounts) Label() string {
	if c.Agent == "" {
		return "unattributed"
	}
	return c.Agent
}

// logExists reports whether the shadow log file is there. A missing file is
// (false, nil) — "nothing scored yet" is the normal state of a fresh install.
// Assess stats before reading so a missing log never even reaches
// NewShadowLogAt, let alone its parent mkdir: a read-only diagnostic must not
// create directories.
func logExists(path string) (bool, error) {
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("compaction: stat shadow log %s: %w", path, err)
	}
	return true, nil
}

// atScoreEndpoint reports whether one sample score sits at one END of the
// [0,1] range — the evidence that the scorer did not measure a probability for
// this segment. Both walls count, plus the documented pair: the gateway's
// no-logprobs clamp parks its verdicts on 0.05/0.95 (printed literals, so exact
// equality is right — see the const block above), while a scorer that computes
// sigmoid(lpYes-lpNo) with no logprobs behind it parks on the walls themselves,
// at 0.0 / 1.0 or on whatever a float64 underflow leaves a hair inside them.
func atScoreEndpoint(v float64) bool {
	switch {
	case v <= scoreRangeLow+scoreEndpointEpsilon:
		return true
	case v >= scoreRangeHigh-scoreEndpointEpsilon:
		return true
	case v == scoreClampLow || v == scoreClampHigh:
		return true
	default:
		return false
	}
}

// spreadOf summarises the sample scores and raises the three Step 3.3
// signatures. Safe on a nil slice (a zero spread: no samples, no signature).
func spreadOf(samples []UsageSample) ScoreSpread {
	sp := ScoreSpread{Samples: len(samples)}
	if len(samples) == 0 {
		return sp
	}
	var (
		sum      float64
		lo       = math.Inf(1)
		hi       = math.Inf(-1)
		flat     int
		endpoint int
	)
	for _, s := range samples {
		if s.Score < lo {
			lo = s.Score
		}
		if s.Score > hi {
			hi = s.Score
		}
		sum += s.Score
		if s.Score == scoreFlatHalf {
			flat++
		}
		if atScoreEndpoint(s.Score) {
			endpoint++
		}
	}
	sp.Min, sp.Max = lo, hi
	sp.Mean = sum / float64(len(samples))
	share := func(n int) float64 { return float64(n) / float64(len(samples)) }
	sp.FlatHalf = share(flat) >= spreadSignatureShare
	// Endpoint saturation, and why the MASS rule is the whole test rather than
	// a list of magic values: a scorer that really does emit probabilities can
	// legitimately be bimodal — a spike near 0 for pure filler, a spike near 1
	// for pure signal — but confidence varies from segment to segment, so such
	// a log always keeps a TAIL of graded scores between the spikes. Mass pinned
	// AT the walls with no tail is the failure: the scores are pinned, not
	// measured. Requiring at least spreadSignatureShare of the samples to sit
	// at an end says exactly that (a tail of 10% or more is graded evidence and
	// stays clear), and it recognises the gateway's documented 0.05/0.95 pair
	// as one way to be pinned rather than as the definition of it.
	//
	// FlatHalf and Clamped are therefore mutually exclusive by construction —
	// 0.5 is no score's endpoint, so >= 90% flat leaves <= 10% for the walls —
	// and a log can never report both. A log that is endpoint-saturated AND
	// degenerate (all scores on one wall) does carry both warnings, which is
	// consistent: one pinned number, reported once as "pinned" and once as
	// "one number".
	sp.Clamped = share(endpoint) >= spreadSignatureShare
	sp.Degenerate = sp.Samples >= spreadDegenerateSamples && sp.Max-sp.Min < spreadDegenerateRange
	return sp
}

// candidatesFromRows decorates replay rows (already ascending by threshold)
// with the relocated share and its band verdict.
func candidatesFromRows(rows []ReplayRow, backendName string) []Candidate {
	low, high, _ := bandFor(backendName)
	out := make([]Candidate, 0, len(rows))
	for _, r := range rows {
		c := Candidate{
			Threshold:   r.Threshold,
			Kept:        r.Kept,
			Relocated:   r.Relocated,
			TokensSaved: r.TokensSaved,
			StillMissed: r.StillMissed,
		}
		// Step 3.4's share: relocated / (kept + relocated). An empty log
		// replays to nothing relocated over nothing at all — reported as 0,
		// never as a divide-by-zero or a NaN that would poison a table.
		if total := r.Kept + r.Relocated; total > 0 {
			c.RelocatedShare = float64(r.Relocated) / float64(total)
		}
		c.InBand = c.RelocatedShare >= low && c.RelocatedShare <= high
		out = append(out, c)
	}
	return out
}

// bandFor returns the relocated-share band documented for a backend in
// Step 3.4, plus its label. Hosted System One relocates ~25-45% at the 0.35
// reference; a local jev-gateway row should land in 20-35%. The local band is
// the conservative default, and it is also what an unresolvable backend or the
// demo scorer gets: neither has ever produced a hosted-scale score, so the
// narrower band is the safe one to judge against.
func bandFor(backendName string) (low, high float64, label string) {
	switch backendName {
	case BackendTypesafe, BackendOpenRouter:
		return RelocatedShareHostedLow, RelocatedShareHostedHigh, "hosted System One"
	default:
		return RelocatedShareLocalLow, RelocatedShareLocalHigh, "local jev-gateway"
	}
}

// --- honest ratios ----------------------------------------------------------
//
// Every percentage this package's output can print goes through FormatShare.
// A ratio whose denominator is zero has not measured anything, and a numeric
// zero printed in its place claims the opposite: "we looked, and it never
// happens". The docs' own trap (Step 3.4: in shadow mode `still missed` and the
// false-negative rate are ALWAYS 0 because nothing was relocated) is the case
// this exists for, so a zero denominator renders as n/a plus the reason, and the
// reason names what would produce a number.
const (
	// RateNotApplicable is the single spelling of "no measurement here".
	RateNotApplicable = "n/a"
	// rateLabel is the rate line's prefix, kept here so the replay table and
	// any other surface that prints a rate use one wording.
	rateLabel = "false-negative rate: "
	// NARreasonNothingElided: the false-negative denominator is empty.
	NARreasonNothingElided = "0 elided segments at their recorded threshold"
	// NARreasonNoOutcomeLines: the rate's numerator can only be 0 because the
	// log holds no expand/hit outcome line — shadow mode. The reason says what
	// to do about it, because "n/a" alone invites a second look at the wrong
	// knob.
	NARreasonNoOutcomeLines = "0 outcome lines; switch to enabled to collect them"
	// NARreasonNothingReplayed: a candidate row with no decision population, so
	// its relocated share is 0/0, not 0%.
	NARreasonNothingReplayed = "0 decisions replayed at this threshold"
	// NARreasonNothingFitted: no admit decision exists, so the fitted-population
	// share has nothing in its numerator.
	NARreasonNothingFitted = "0 admit decisions to fit on"
)

// FormatShare renders a share as a one-decimal percentage, or as
// "n/a (reason)" when the denominator says no division ever happened. value is
// taken as given (the caller already computed it from the same counts); the
// denominator is what decides whether it is a measurement.
//
// Note what this does NOT do: it never recomputes a share, so it cannot drift
// from the counts a row already carries, and it never rounds a genuine 0% of a
// real population into n/a — 0 of 400 replayed decisions is a measurement.
func FormatShare(value float64, denominator int, reason string) string {
	if denominator <= 0 {
		return RateNotApplicable + " (" + reason + ")"
	}
	return fmt.Sprintf("%.1f%%", value*100)
}

// fitPopulation counts the population the fit ran on beside everything the log
// adjudicated. fitted MUST be the length of the very sample slice handed to
// FitThresholds — it is passed in rather than recounted here for exactly that
// reason: the two can never disagree.
//
// Only decision lines are adjudications (shadow.go's isDecision: Type
// "decision", or the legacy empty Type). Outcomes, tripwire overrides and
// history-run summaries are events, not judgements of a segment, so they do not
// dilute the share either way.
func fitPopulation(entries []ShadowEntry, fitted int) FitPopulation {
	p := FitPopulation{Fitted: fitted}
	for _, e := range entries {
		if !e.isDecision() {
			continue
		}
		p.Adjudicated++
		switch {
		case e.Kind == DecisionKindRetrieve && e.Action == RetrieveActionSkipped:
			p.Skipped++
		case e.Kind == DecisionKindRetrieve && e.Action == RetrieveActionInjected:
			p.Injected++
		}
	}
	p.Other = p.Adjudicated - p.Fitted - p.Skipped - p.Injected
	if p.Adjudicated > 0 {
		p.Share = float64(p.Fitted) / float64(p.Adjudicated)
	}
	return p
}

// pickByRelocatedShare implements Step 3.4's threshold choice: prefer the
// candidates inside the backend's band, and among them the one whose share is
// closest to the band midpoint. A tie prefers the LOWER share (Step 3.4:
// "choose a lower row like 0.20 if you prefer extra caution initially"), and
// when NO candidate is in band the same conservatism applies — the lowest
// share wins, so a scorer that relocates everything still gets the least
// damaging threshold rather than the nearest one.
//
// Rows with no decision population at all (kept+relocated == 0) are not
// evidence and never compete; found is false when nothing competed, which is
// the caller's "no candidates at all" case.
func pickByRelocatedShare(cands []Candidate, backendName string) (pick Candidate, found bool) {
	low, high, _ := bandFor(backendName)
	var inBand []Candidate
	var anyRow []Candidate
	for _, c := range cands {
		if c.Kept+c.Relocated == 0 {
			continue
		}
		anyRow = append(anyRow, c)
		if c.RelocatedShare >= low && c.RelocatedShare <= high {
			inBand = append(inBand, c)
		}
	}
	pool := inBand
	if len(pool) == 0 {
		pool = anyRow
	}
	if len(pool) == 0 {
		return Candidate{}, false
	}
	mid := (low + high) / 2
	best := pool[0]
	for _, c := range pool[1:] {
		dc := math.Abs(c.RelocatedShare - mid)
		bd := math.Abs(best.RelocatedShare - mid)
		if dc < bd || (dc == bd && c.RelocatedShare < best.RelocatedShare) {
			best = c
		}
	}
	return best, true
}

// calibratedRationale states what the fitter did and reminds the reader of the
// one thing a human used to have to remember by hand: the key RENAME
// (Step 5 rule 1) between calibrate's JSON and the config keys.
func calibratedRationale(threshold float64, usedSamples int, maxLoss float64) string {
	return fmt.Sprintf("calibrated: %.2f is the highest grid threshold whose observed loss over %d used samples stays within %.0f%% (Step 5); write it as compaction-threshold and the per-group overrides as compaction-thresholds — the fitter's keep_threshold/thresholds keys must be RENAMED, not pasted",
		threshold, usedSamples, maxLoss*100)
}

// shareRationale names the chosen share as a percentage and the band it was
// judged against (Step 3.4). An out-of-band pick says so: it is the
// conservative floor, not a match.
func shareRationale(c Candidate, backendName string) string {
	low, high, label := bandFor(backendName)
	if c.InBand {
		return fmt.Sprintf("replay: %.2f relocates %.1f%% of segments (kept %d, relocated %d) — inside the %.0f-%.0f%% %s band (Step 3.4), closest to its %.1f%% midpoint",
			c.Threshold, c.RelocatedShare*100, c.Kept, c.Relocated, low*100, high*100, label, (low+high)/2*100)
	}
	return fmt.Sprintf("replay: no candidate relocated inside the %.0f-%.0f%% %s band, so the conservative lowest share wins (Step 3.4: choose a lower row if you prefer extra caution) — %.2f relocates %.1f%% (kept %d, relocated %d)",
		low*100, high*100, label, c.Threshold, c.RelocatedShare*100, c.Kept, c.Relocated)
}

// referenceRationale is the "nothing to judge" tier: the documented reference
// threshold, unchanged, because no candidate row had any scored decision to
// replay.
func referenceRationale() string {
	return fmt.Sprintf("no replay candidate had a single scored decision to judge, so the documented reference threshold %.2f is recommended unchanged (Step 3.4: 0.35 is the default reference threshold for the hosted backend)",
		DefaultRelocationThreshold)
}

// droppedEntry renders one rejected fitted value with its reason: "tool:bash=0
// (…)", or "*=0 (…)" for the global group.
func droppedEntry(group string, value float64) string {
	if group == "" {
		group = calibrateGlobalGroup
	}
	return oneLine(fmt.Sprintf("%s=%v (%s)", group, value, zeroThresholdReason))
}

// sortedGroups returns a map's keys in order, so OverridesDropped reads the
// same way every run.
func sortedGroups(m map[string]float64) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// orNil turns an empty slice into nil, so a JSON round trip says "nothing was
// dropped" by omitting the field instead of printing an empty list.
func orNil(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	return s
}

// warningList accumulates Warnings in first-seen order, deduplicated, each one
// normalised to a single line (rule 12). Several rules can raise the same
// sentence (the degenerate spread both flags and blocks), and the list renders
// in a table cell and a status bar, where an embedded '\n' would break the
// layout — so dedupe and normalisation happen at the only entry point.
type warningList struct {
	items []string
	seen  map[string]struct{}
}

// addf appends one formatted warning, single-line and deduplicated.
func (w *warningList) addf(format string, args ...any) {
	w.add(fmt.Sprintf(format, args...))
}

// add appends literal warning text. Callers that already hold a formatted
// string go through here rather than addf, so a warning that happens to
// contain a '%' is never reinterpreted as a format verb.
func (w *warningList) add(msgs ...string) {
	for _, m := range msgs {
		line := oneLine(m)
		if line == "" {
			continue
		}
		if w.seen == nil {
			w.seen = make(map[string]struct{})
		}
		if _, dup := w.seen[line]; dup {
			continue
		}
		w.seen[line] = struct{}{}
		w.items = append(w.items, line)
	}
}

// oneLine normalises a message to ONE line, collapsing every run of whitespace
// (including newlines and tabs) into a single space and trimming. Strings that
// reach an Assessment are produced by joins and by error texts that CAN span
// lines — FitThresholds builds messages by joining clauses, and a samples-file
// error quotes file content — while Warnings, Rationale, FitReason and the
// OverridesDropped entries render in a table cell and a status bar.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
