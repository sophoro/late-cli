package compaction

// assess_test.go — the rollout assessment engine, one test per documented
// rule (docs/jev-compaction.md Part 1 Steps 3-6). File-backed cases use real
// temp logs: the engine's whole job is reading that file exactly once and
// answering the doc's questions from it, so a fake reader would test nothing
// that matters.
//
// The tests pin the warning WORDING by comparing against the package consts,
// which is how cmd/late and the tests are guaranteed to stay in step: change
// the const and every assertion still holds, change the engine's text and this
// file says so.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------- fixtures --

// assessRec is one admit-decision line of an assessment fixture. used/hit ask
// the writer to append an expand/hit outcome naming that line's segment id.
type assessRec struct {
	segment string  // explicit segment id ("" = generated, so ids stay distinct)
	score   float64 // the recorded keep score
	tokens  int     // 0 → 100
	source  string  // "tool:<name>"; "" = a legacy line, calibrating under ""
	kind    string  // the segment kind
	agent   string  // writing agent ("main", "sub-1"); "" = unattributed line
	used    bool    // an expand outcome names this segment
	hit     bool    // a hit outcome names this segment
}

// assessGroup builds n lines at score sc under source/kind, the first `used` of
// them carrying an expand outcome.
func assessGroup(source, kind string, sc float64, n, used int) []assessRec {
	out := make([]assessRec, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, assessRec{score: sc, source: source, kind: kind, used: i < used})
	}
	return out
}

// assessSpreadRecs builds n healthy, distinct scores across [0.02, 0.98): no
// Step 3.3 signature fires, so a test that asserts a signature saw one knows it
// caused it.
func assessSpreadRecs(n int) []assessRec {
	out := make([]assessRec, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, assessRec{score: 0.02 + 0.96*float64(i)/float64(n)})
	}
	return out
}

// assessWriteLog writes recs as admit decisions in order (distinct segment ids,
// recorded against the 0.35 reference threshold), then their outcome lines,
// then raw lines verbatim (garbage, blanks, run summaries).
func assessWriteLog(t *testing.T, recs []assessRec, raw ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "compaction-shadow.jsonl")
	base := time.Unix(1700000000, 0).UTC()
	var b strings.Builder
	write := func(e ShadowEntry) {
		t.Helper()
		buf, err := json.Marshal(e)
		if err != nil {
			t.Fatalf("marshal fixture entry: %v", err)
		}
		b.Write(buf)
		b.WriteByte('\n')
	}
	var outcomes []ShadowEntry
	for i, r := range recs {
		id := r.segment
		if id == "" {
			id = fmt.Sprintf("seg-%04d", i)
		}
		tokens := r.tokens
		if tokens == 0 {
			tokens = 100
		}
		write(ShadowEntry{
			TS:        base.Add(time.Duration(i) * time.Second),
			SegmentID: id,
			Tokens:    tokens,
			Score:     r.score,
			Decision:  DecisionKeep,
			Kind:      DecisionKindAdmit,
			Threshold: DefaultRelocationThreshold,
			Source:    r.source,
			SegKind:   r.kind,
			Agent:     r.agent,
		})
		if r.used {
			outcomes = append(outcomes, ShadowEntry{TS: base, Type: EntryTypeExpand, ItemID: id, Agent: r.agent})
		}
		if r.hit {
			outcomes = append(outcomes, ShadowEntry{TS: base, Type: EntryTypeHit, ItemID: id, Agent: r.agent})
		}
	}
	for _, o := range outcomes {
		write(o)
	}
	for _, l := range raw {
		b.WriteString(l)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// assessBandLog is the Step 3.4 table both bands are judged on: 100 admit
// decisions relocating 12% / 30% / 38% / 55% / 72% at the 0.10 / 0.20 / 0.35 /
// 0.50 / 0.65 sweep. The hosted band (25-45%) wants 0.35, the local band
// (20-35%) wants 0.20 — the SAME log, a different pick.
func assessBandLog(t *testing.T) string {
	t.Helper()
	var recs []assessRec
	recs = append(recs, assessGroup("tool:bash", "log", 0.05, 12, 0)...)
	recs = append(recs, assessGroup("tool:bash", "log", 0.15, 18, 0)...)
	recs = append(recs, assessGroup("tool:bash", "json", 0.25, 8, 0)...)
	recs = append(recs, assessGroup("tool:read", "code", 0.40, 17, 0)...)
	recs = append(recs, assessGroup("tool:read", "code", 0.60, 17, 0)...)
	recs = append(recs, assessGroup("tool:read", "diff", 0.90, 28, 0)...)
	return assessWriteLog(t, recs)
}

// assessCalibLog has a real outcome ledger under two tools — the Step 4.4
// state calibration needs: 40 used samples overall and >= 10 inside each tool.
func assessCalibLog(t *testing.T) string {
	t.Helper()
	var recs []assessRec
	recs = append(recs, assessGroup("tool:read", "code", 0.6, 20, 20)...)
	recs = append(recs, assessGroup("tool:read", "code", 0.1, 50, 0)...)
	recs = append(recs, assessGroup("tool:bash", "log", 0.1, 10, 10)...)
	recs = append(recs, assessGroup("tool:bash", "log", 0.6, 10, 10)...)
	recs = append(recs, assessGroup("tool:bash", "log", 0.1, 20, 0)...)
	return assessWriteLog(t, recs)
}

// assessZeroGlobalLog fits 0 globally: every used sample sits under the grid's
// lowest positive threshold (0.01), so "the highest threshold within the loss
// budget" is 0 = never elide (Step 5 rule 2's trigger).
func assessZeroGlobalLog(t *testing.T) string {
	t.Helper()
	var recs []assessRec
	recs = append(recs, assessGroup("tool:bash", "log", 0.005, 12, 12)...)
	for _, sc := range []float64{0.05, 0.15, 0.40, 0.60, 0.90} {
		recs = append(recs, assessGroup("tool:read", "code", sc, 8, 0)...)
	}
	return assessWriteLog(t, recs)
}

// assessZeroGroupLog fits a positive global (0.6) while tool:bash alone fits 0:
// its used samples all sit under 0.01, so it earns a 0 override that must be
// dropped without discarding the global (Step 5 rules 2/3).
func assessZeroGroupLog(t *testing.T) string {
	t.Helper()
	var recs []assessRec
	recs = append(recs, assessGroup("tool:read", "code", 0.6, 100, 100)...)
	recs = append(recs, assessGroup("tool:read", "code", 0.04, 100, 0)...)
	recs = append(recs, assessGroup("tool:bash", "log", 0.005, 10, 10)...)
	recs = append(recs, assessGroup("tool:bash", "log", 0.005, 20, 0)...)
	return assessWriteLog(t, recs)
}

// ------------------------------------------------------------- assertions --

// assessHasWarning pins an EXACT warning string (wording is shared with cmd/late
// through the package consts, so exactness is the point).
func assessHasWarning(t *testing.T, a Assessment, want string) {
	t.Helper()
	for _, w := range a.Warnings {
		if w == want {
			return
		}
	}
	t.Errorf("Warnings = %#v, want an entry exactly:\n%s", a.Warnings, want)
}

// assessWarningWith asserts some warning contains substr.
func assessWarningWith(t *testing.T, a Assessment, substr string) {
	t.Helper()
	for _, w := range a.Warnings {
		if strings.Contains(w, substr) {
			return
		}
	}
	t.Errorf("Warnings = %#v, want one containing %q", a.Warnings, substr)
}

// assessNoWarning asserts NO warning contains substr.
func assessNoWarning(t *testing.T, a Assessment, substr string) {
	t.Helper()
	for _, w := range a.Warnings {
		if strings.Contains(w, substr) {
			t.Errorf("Warnings contains %q (%q), want none", substr, w)
		}
	}
}

// assessWellFormedWarnings enforces rule 12 on a whole assessment: every
// warning is a non-empty single line (they render in a table cell and a status
// bar) with no doubled whitespace, and no duplicates.
func assessWellFormedWarnings(t *testing.T, a Assessment) {
	t.Helper()
	seen := map[string]bool{}
	for i, w := range a.Warnings {
		if w == "" {
			t.Fatalf("warning %d is empty: %#v", i, a.Warnings)
		}
		if strings.ContainsAny(w, "\n\r\t") {
			t.Errorf("warning %d is not a single line: %q", i, w)
		}
		if got := oneLine(w); got != w {
			t.Errorf("warning %d is not normalised: %q, want %q", i, w, got)
		}
		if seen[w] {
			t.Errorf("warning %d duplicates an earlier one: %q", i, w)
		}
		seen[w] = true
	}
	if a.Recommendation.Rationale == "" || strings.ContainsAny(a.Recommendation.Rationale, "\n\r") {
		t.Errorf("Recommendation.Rationale = %q, want one non-empty line", a.Recommendation.Rationale)
	}
	if strings.ContainsAny(a.FitReason, "\n\r") {
		t.Errorf("FitReason = %q, want a single line", a.FitReason)
	}
	for _, d := range a.Recommendation.OverridesDropped {
		if strings.ContainsAny(d, "\n\r") {
			t.Errorf("OverridesDropped entry %q is not a single line", d)
		}
	}
}

// mustAssess runs Assess with the documented calibration knobs and fails the
// test on error.
func mustAssess(t *testing.T, path, backend, mode string) Assessment {
	t.Helper()
	a, err := Assess(path, backend, mode, nil, CalibrateMaxLoss, CalibrateMinUsed)
	if err != nil {
		t.Fatalf("Assess(%q, %q, %q) error = %v", path, backend, mode, err)
	}
	return a
}

// assessCandidate returns the candidate row reported for a threshold.
func assessCandidate(t *testing.T, a Assessment, threshold float64) Candidate {
	t.Helper()
	for _, c := range a.Candidates {
		if c.Threshold == threshold {
			return c
		}
	}
	t.Fatalf("no candidate row for %v in %+v", threshold, a.Candidates)
	return Candidate{}
}

// assessCountJSONLines counts the file's NON-EMPTY lines: the ones a single
// read pass must account for as either an entry or a malformed line.
func assessCountJSONLines(t *testing.T, path string) int {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	lines := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) != "" {
			lines++
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return lines
}

// ------------------------------------------------------------------- tests --

// TestAssessMissingLogIsNothingScoredYet is rule 1 / Step 3.3's "Missing or
// empty file" case: a fresh install has no shadow log, and that is the normal
// state — no error, no created file, one warning reusing the CLI's wording.
func TestAssessMissingLogIsNothingScoredYet(t *testing.T) {
	path := filepath.Join(t.TempDir(), "absent-dir", "compaction-shadow.jsonl")
	a, err := Assess(path, BackendTypesafe, "shadow", nil, CalibrateMaxLoss, CalibrateMinUsed)
	if err != nil {
		t.Fatalf("Assess() error = %v; a missing shadow log is NOT an error", err)
	}
	if a.ShadowPath != path {
		t.Errorf("ShadowPath = %q, want %q", a.ShadowPath, path)
	}
	if a.LogPresent {
		t.Error("LogPresent = true for a file that does not exist")
	}
	if a.Decisions != 0 || a.DistinctSegments != 0 || a.Expands != 0 || a.Hits != 0 || a.UsedOutcomes != 0 || a.Malformed != 0 {
		t.Errorf("counts = %+v, want all zero", a)
	}
	if a.Sufficiency != VerdictEmpty {
		t.Errorf("Sufficiency = %q, want %q", a.Sufficiency, VerdictEmpty)
	}
	if a.Calibratability != VerdictEmpty {
		t.Errorf("Calibratability = %q, want %q (no samples at all)", a.Calibratability, VerdictEmpty)
	}
	if a.FitPossible || !strings.Contains(a.FitReason, "no samples") {
		t.Errorf("FitPossible/FitReason = %v/%q, want false and the no-samples reason", a.FitPossible, a.FitReason)
	}
	assessHasWarning(t, a, fmt.Sprintf(warnMissingLog, path))
	assessHasWarning(t, a, warnShadowZero)
	assessHasWarning(t, a, warnNoOutcomes)
	if a.SuggestedMode != "" {
		t.Errorf("SuggestedMode = %q, want \"\" (nothing read means nothing to enable on)", a.SuggestedMode)
	}
	// A read-only diagnostic must not create the log, let alone its directory.
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Errorf("Assess created the shadow log's parent directory (%v)", err)
	}
	assessWellFormedWarnings(t, a)
}

// TestAssessEmptyButValidLog is the other half of Step 3.3's "Missing or empty
// file": the log exists but holds no admit decisions (a run summary and blank
// lines only), so the warning must name the Step 3.2 admission rule — an empty
// log usually means nothing big enough ran, not a broken scorer.
func TestAssessEmptyButValidLog(t *testing.T) {
	path := assessWriteLog(t, nil,
		`{"ts":"2023-11-14T22:13:20Z","task_hash":"deadbeef","type":"history-run","run":{"shadow":true,"scanned":3,"scored":0}}`,
		``,
	)
	a, err := Assess(path, BackendGateway, "shadow", nil, CalibrateMaxLoss, CalibrateMinUsed)
	if err != nil {
		t.Fatalf("Assess() error = %v", err)
	}
	if !a.LogPresent {
		t.Error("LogPresent = false for a file that exists")
	}
	if a.Decisions != 0 || a.DistinctSegments != 0 {
		t.Errorf("Decisions/DistinctSegments = %d/%d, want 0/0 (a run summary is not a decision)", a.Decisions, a.DistinctSegments)
	}
	if a.Sufficiency != VerdictEmpty {
		t.Errorf("Sufficiency = %q, want %q", a.Sufficiency, VerdictEmpty)
	}
	assessHasWarning(t, a, warnNoDecisions)
	assessWarningWith(t, a, "4000 bytes")
	assessWarningWith(t, a, "400 tokens")
	// A run summary carries no score: the spread is empty, and every candidate
	// replays to nothing without a divide-by-zero.
	if a.Spread.Samples != 0 || a.Spread.Min != 0 || a.Spread.Max != 0 || a.Spread.Mean != 0 {
		t.Errorf("Spread = %+v, want the zero spread", a.Spread)
	}
	for _, c := range a.Candidates {
		if c.Kept+c.Relocated != 0 || c.RelocatedShare != 0 || c.InBand {
			t.Errorf("candidate %+v over an empty log, want zero counts and a 0 share", c)
		}
	}
	assessWellFormedWarnings(t, a)
}

// TestAssessSufficiencyBar is rule 5 against Step 3.4's bar: "at least a few
// dozen admit lines" — the engine fixes that at AssessMinAdmitDecisions, and the
// boundary is inclusive.
func TestAssessSufficiencyBar(t *testing.T) {
	tests := []struct {
		name string
		recs []assessRec
		want Verdict
	}{
		{"empty", nil, VerdictEmpty},
		{"thin", assessSpreadRecs(6), VerdictThin},
		{"one short of the bar", assessSpreadRecs(AssessMinAdmitDecisions - 1), VerdictThin},
		{"exactly the bar", assessSpreadRecs(AssessMinAdmitDecisions), VerdictReady},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a, err := Assess(assessWriteLog(t, tc.recs), BackendTypesafe, "shadow", nil, CalibrateMaxLoss, CalibrateMinUsed)
			if err != nil {
				t.Fatalf("Assess() error = %v", err)
			}
			if a.Sufficiency != tc.want {
				t.Errorf("Sufficiency = %q, want %q (decisions %d, bar %d)", a.Sufficiency, tc.want, a.Decisions, AssessMinAdmitDecisions)
			}
			switch tc.want {
			case VerdictEmpty:
				assessHasWarning(t, a, warnNoDecisions)
			case VerdictThin:
				// The warning names BOTH what was seen and the bar.
				assessHasWarning(t, a, fmt.Sprintf(warnThinLog, a.Decisions, AssessMinAdmitDecisions))
				assessWarningWith(t, a, fmt.Sprintf("only %d admit", a.Decisions))
				assessWarningWith(t, a, fmt.Sprintf("the %d needed", AssessMinAdmitDecisions))
			}
			assessWellFormedWarnings(t, a)
		})
	}
}

// TestAssessReadyLogWithoutOutcomesCannotCalibrate is the CRITICAL mid-rollout
// state: plenty of shadow decisions, a healthy spread, and NO expand/hit
// outcomes — so calibrate cannot run and the assessment has to say why instead
// of pretending the 0.0% false-negative rate is evidence (Step 4.4).
func TestAssessReadyLogWithoutOutcomesCannotCalibrate(t *testing.T) {
	a, err := Assess(assessBandLog(t), BackendTypesafe, "shadow", nil, CalibrateMaxLoss, CalibrateMinUsed)
	if err != nil {
		t.Fatalf("Assess() error = %v", err)
	}
	if a.Decisions != 100 || a.DistinctSegments != 100 {
		t.Errorf("Decisions/DistinctSegments = %d/%d, want 100/100", a.Decisions, a.DistinctSegments)
	}
	if a.Expands != 0 || a.Hits != 0 || a.UsedOutcomes != 0 {
		t.Errorf("Expands/Hits/UsedOutcomes = %d/%d/%d, want 0/0/0", a.Expands, a.Hits, a.UsedOutcomes)
	}
	if a.Sufficiency != VerdictReady {
		t.Errorf("Sufficiency = %q, want %q", a.Sufficiency, VerdictReady)
	}
	if a.Calibratability != VerdictThin || a.FitPossible {
		t.Errorf("Calibratability/FitPossible = %q/%v, want %q/false", a.Calibratability, a.FitPossible, VerdictThin)
	}
	// The refusal reason is FitThresholds' own, carried in FitReason.
	if !strings.Contains(a.FitReason, "fewer than 10 used samples") {
		t.Errorf("FitReason = %q, want FitThresholds' own reason", a.FitReason)
	}
	assessHasWarning(t, a, warnNoOutcomes)
	assessWarningWith(t, a, "only exist in enabled mode")
	assessWarningWith(t, a, "shadow-only log can never calibrate")
	// The spread itself is healthy: none of the Step 3.3 signatures fire.
	if a.Spread.Samples != 100 || a.Spread.FlatHalf || a.Spread.Clamped || a.Spread.Degenerate {
		t.Errorf("Spread = %+v, want 100 samples and no signature", a.Spread)
	}
	if a.Spread.Min != 0.05 || a.Spread.Max != 0.9 {
		t.Errorf("Spread.Min/Max = %v/%v, want 0.05/0.9", a.Spread.Min, a.Spread.Max)
	}
	if math.Abs(a.Spread.Mean-0.475) > 1e-9 {
		t.Errorf("Spread.Mean = %v, want 0.475", a.Spread.Mean)
	}
	assessWellFormedWarnings(t, a)
}

// TestAssessCalibratedRecommendationMatchesFitThresholds is Step 5: with a real
// outcome ledger the calibrated tier wins, and the numbers must be EXACTLY what
// FitThresholds returns (this is the seam that used to be a human copying JSON
// between two commands, renaming the keys on the way).
func TestAssessCalibratedRecommendationMatchesFitThresholds(t *testing.T) {
	path := assessCalibLog(t)
	a, err := Assess(path, BackendTypesafe, "enabled", nil, CalibrateMaxLoss, CalibrateMinUsed)
	if err != nil {
		t.Fatalf("Assess() error = %v", err)
	}
	if a.UsedOutcomes != 40 {
		t.Errorf("UsedOutcomes = %d, want 40 (the fixture's 40 used segments)", a.UsedOutcomes)
	}
	if a.Calibratability != VerdictReady || !a.FitPossible || a.FitReason != "" {
		t.Errorf("Calibratability/FitPossible/FitReason = %q/%v/%q, want ready/true/\"\"", a.Calibratability, a.FitPossible, a.FitReason)
	}
	// The independent yardstick: the public accessor path, not the engine's own
	// snapshot.
	l, err := NewShadowLogAt(path)
	if err != nil {
		t.Fatal(err)
	}
	samples, err := l.UsageSamples()
	if err != nil {
		t.Fatal(err)
	}
	wantDef, wantOverrides, err := FitThresholds(samples, CalibrateMaxLoss, CalibrateMinUsed, DefaultGrid)
	if err != nil {
		t.Fatalf("the fixture must be fittable, FitThresholds error = %v", err)
	}
	if wantDef <= 0 {
		t.Fatalf("fixture fit returned %v; this fixture must yield a positive global", wantDef)
	}
	if a.Recommendation.Source != "calibrated" {
		t.Errorf("Recommendation.Source = %q, want \"calibrated\"", a.Recommendation.Source)
	}
	if a.Recommendation.Threshold != wantDef {
		t.Errorf("Recommendation.Threshold = %v, want FitThresholds' %v", a.Recommendation.Threshold, wantDef)
	}
	if !reflect.DeepEqual(a.Recommendation.Overrides, wantOverrides) {
		t.Errorf("Recommendation.Overrides = %v, want FitThresholds' %v", a.Recommendation.Overrides, wantOverrides)
	}
	if len(wantOverrides) == 0 {
		t.Error("fixture is not exercising the override path (expected a tool:read override)")
	}
	if len(a.Recommendation.OverridesDropped) != 0 {
		t.Errorf("OverridesDropped = %v, want none (nothing was 0)", a.Recommendation.OverridesDropped)
	}
	if !strings.Contains(a.Recommendation.Rationale, "calibrated") || !strings.Contains(a.Recommendation.Rationale, "RENAMED") {
		t.Errorf("Rationale = %q, want it to name the calibrated tier and the key RENAME (Step 5 rule 1)", a.Recommendation.Rationale)
	}
	assessNoWarning(t, a, "expand/hit outcomes")
	assessWellFormedWarnings(t, a)
}

// TestAssessGlobalZeroFitIsRejectedAndNeverRecommended is Step 5 rule 2 — the
// trap that bites hardest when this is automated: "compaction-threshold": 0 is
// read as UNSET (silently 0.35) and a 0 inside compaction-thresholds is
// rejected. A fit that returns 0 must be reported AND never recommended.
func TestAssessGlobalZeroFitIsRejectedAndNeverRecommended(t *testing.T) {
	a, err := Assess(assessZeroGlobalLog(t), BackendTypesafe, "enabled", nil, CalibrateMaxLoss, CalibrateMinUsed)
	if err != nil {
		t.Fatalf("Assess() error = %v", err)
	}
	if !a.FitPossible || a.Calibratability != VerdictReady {
		t.Fatalf("FitPossible/Calibratability = %v/%q, want true/%q (the fit ran; its ANSWER is the problem)", a.FitPossible, a.Calibratability, VerdictReady)
	}
	if a.Recommendation.Source == "calibrated" {
		t.Errorf("Recommendation.Source = %q, want the fit rejected", a.Recommendation.Source)
	}
	if a.Recommendation.Source != "relocated-share" {
		t.Errorf("Recommendation.Source = %q, want %q (fall through to the replay table)", a.Recommendation.Source, "relocated-share")
	}
	if a.Recommendation.Threshold <= 0 {
		t.Errorf("Recommendation.Threshold = %v, want > 0 — a 0 must NEVER escape", a.Recommendation.Threshold)
	}
	if len(a.Recommendation.Overrides) != 0 {
		t.Errorf("Recommendation.Overrides = %v, want none (the whole calibrated layer hangs off a rejected global)", a.Recommendation.Overrides)
	}
	if len(a.Recommendation.OverridesDropped) != 1 || !strings.HasPrefix(a.Recommendation.OverridesDropped[0], "*=0") {
		t.Errorf("OverridesDropped = %#v, want one \"*=0 …\" entry for the global group", a.Recommendation.OverridesDropped)
	}
	assessWarningWith(t, a, "never elide")
	assessWarningWith(t, a, "the calibrated global threshold is 0")
	assessWarningWith(t, a, "Step 5 rule 2")
	// Nothing non-positive escapes anywhere.
	assessPositiveOnlyThresholds(t, a)
	assessWellFormedWarnings(t, a)
}

// TestAssessZeroPerGroupOverrideIsDropped is the other half of Step 5 rule 2:
// a positive global survives while the single group whose fit came out 0 is
// dropped (and would otherwise inherit the global — Step 5 rule 3).
func TestAssessZeroPerGroupOverrideIsDropped(t *testing.T) {
	a, err := Assess(assessZeroGroupLog(t), BackendTypesafe, "enabled", nil, CalibrateMaxLoss, CalibrateMinUsed)
	if err != nil {
		t.Fatalf("Assess() error = %v", err)
	}
	if !a.FitPossible {
		t.Fatalf("FitPossible = false (FitReason %q), want the positive global to stand", a.FitReason)
	}
	if a.Recommendation.Source != "calibrated" {
		t.Errorf("Recommendation.Source = %q, want %q", a.Recommendation.Source, "calibrated")
	}
	if a.Recommendation.Threshold <= 0 {
		t.Errorf("Recommendation.Threshold = %v, want the positive fitted global", a.Recommendation.Threshold)
	}
	if _, stillThere := a.Recommendation.Overrides["tool:bash"]; stillThere {
		t.Errorf("Overrides = %v, want the 0 tool:bash override gone", a.Recommendation.Overrides)
	}
	var dropped []string
	for _, d := range a.Recommendation.OverridesDropped {
		if strings.HasPrefix(d, "tool:bash=0") {
			dropped = append(dropped, d)
		}
	}
	if len(dropped) != 1 {
		t.Errorf("OverridesDropped = %#v, want one \"tool:bash=0 …\" entry", a.Recommendation.OverridesDropped)
	}
	assessWarningWith(t, a, "tool:bash=0")
	assessPositiveOnlyThresholds(t, a)
	assessWellFormedWarnings(t, a)
}

// assessPositiveOnlyThresholds asserts the invariant Step 5 rule 2 exists for:
// no non-positive threshold ever reaches the caller.
func assessPositiveOnlyThresholds(t *testing.T, a Assessment) {
	t.Helper()
	if a.Recommendation.Threshold <= 0 {
		t.Errorf("Recommendation.Threshold = %v, want > 0", a.Recommendation.Threshold)
	}
	for g, v := range a.Recommendation.Overrides {
		if v <= 0 {
			t.Errorf("Overrides[%q] = %v, want > 0", g, v)
		}
	}
}

// TestAssessUsedOutcomesIsTheCoarseExpandPlusHitCount documents rule 3: an
// expand and a hit naming the SAME segment are two different events, so
// UsedOutcomes sums the two ledgers instead of de-duplicating them — the precise
// populations stay available as Expands and Hits.
func TestAssessUsedOutcomesIsTheCoarseExpandPlusHitCount(t *testing.T) {
	recs := assessSpreadRecs(30)
	recs[0].used, recs[0].hit = true, true // both events on one segment
	recs[1].hit = true                     // a hit only
	path := assessWriteLog(t, recs)
	a, err := Assess(path, BackendTypesafe, "enabled", nil, CalibrateMaxLoss, CalibrateMinUsed)
	if err != nil {
		t.Fatalf("Assess() error = %v", err)
	}
	if a.Expands != 1 || a.Hits != 2 {
		t.Errorf("Expands/Hits = %d/%d, want 1/2 (distinct item ids per ledger)", a.Expands, a.Hits)
	}
	if a.UsedOutcomes != 3 {
		t.Errorf("UsedOutcomes = %d, want 3 = Expands+Hits (coarse on purpose: a segment hit AND expanded is two events)", a.UsedOutcomes)
	}
}

// TestAssessScorerSignatures is rule 4 + rule 9's refusal: the three ways a
// scorer stops measuring (Step 3.3), each with its exact warning, and each
// refusing the step to enabled with a reason — flat 0.5 = `--mode static`,
// 0.05/0.95 = no usable top_logprobs (`--mode json`), and a range under 0.01,
// which BLOCKS sufficiency outright.
func TestAssessScorerSignatures(t *testing.T) {
	recsFlat := append(assessGroup("", "", 0.5, 38, 0), assessGroup("", "", 0.2, 2, 0)...)
	recsClamped := append(append(assessGroup("", "", 0.05, 20, 0), assessGroup("", "", 0.95, 18, 0)...), assessGroup("", "", 0.50, 2, 0)...)
	recsDegenFlat := assessGroup("", "", 0.5, 30, 0)
	var recsDegenNarrow []assessRec
	for i := 0; i < 30; i++ {
		sc := 0.505
		if i%2 == 0 {
			sc = 0.50
		}
		recsDegenNarrow = append(recsDegenNarrow, assessRec{score: sc})
	}
	tests := []struct {
		name           string
		recs           []assessRec
		wantFlat       bool
		wantClamped    bool
		wantDegenerate bool
		wantSuff       Verdict
		wantWarning    string
	}{
		{
			name: "flat 0.5 is --mode static", recs: recsFlat,
			wantFlat: true, wantSuff: VerdictReady, wantWarning: warnFlatHalfScores,
		},
		{
			name: "0.05/0.95 is the no-logprobs clamp", recs: recsClamped,
			wantClamped: true, wantSuff: VerdictReady, wantWarning: warnClampedScores,
		},
		{
			name: "one constant score blocks", recs: recsDegenFlat,
			wantFlat: true, wantDegenerate: true, wantSuff: VerdictBlocked, wantWarning: warnDegenerateSpread,
		},
		{
			name: "a range under 0.01 blocks without being flat", recs: recsDegenNarrow,
			wantDegenerate: true, wantSuff: VerdictBlocked, wantWarning: warnDegenerateSpread,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a, err := Assess(assessWriteLog(t, tc.recs), BackendGateway, "shadow", nil, CalibrateMaxLoss, CalibrateMinUsed)
			if err != nil {
				t.Fatalf("Assess() error = %v", err)
			}
			if a.Spread.FlatHalf != tc.wantFlat || a.Spread.Clamped != tc.wantClamped || a.Spread.Degenerate != tc.wantDegenerate {
				t.Errorf("Spread flags = flat:%v clamped:%v degenerate:%v, want %v/%v/%v (%+v)",
					a.Spread.FlatHalf, a.Spread.Clamped, a.Spread.Degenerate, tc.wantFlat, tc.wantClamped, tc.wantDegenerate, a.Spread)
			}
			switch {
			case tc.wantFlat:
				assessHasWarning(t, a, warnFlatHalfScores)
				assessWarningWith(t, a, "--mode static")
			case tc.wantClamped:
				assessHasWarning(t, a, warnClampedScores)
				assessWarningWith(t, a, "--mode json")
			}
			if tc.wantDegenerate {
				assessHasWarning(t, a, fmt.Sprintf(warnDegenerateSpread, a.Spread.Max-a.Spread.Min, a.Spread.Samples))
			}
			if a.Sufficiency != tc.wantSuff {
				t.Errorf("Sufficiency = %q, want %q", a.Sufficiency, tc.wantSuff)
			}
			// Rule 9: a scorer signature refuses the step to enabled AND says
			// why, so the user is not left staring at a silent "shadow".
			if a.SuggestedMode != "" {
				t.Errorf("SuggestedMode = %q, want \"\": a scorer signature must never be enabled on", a.SuggestedMode)
			}
			assessHasWarning(t, a, warnEnableRefused)
			assessWellFormedWarnings(t, a)
		})
	}
}

// TestAssessEndpointSaturationIsClamped is the clamp signature read for what it
// IS — score mass pinned at the ENDS of the range because the scorer emitted no
// probability to measure — rather than for one gateway's two constants. Every
// shape below is two spikes at the walls with nothing graded between them, so
// every one is exactly as uninformative as the documented 0.05/0.95 pair and
// must raise that same warning, and refuse the step to enabled.
func TestAssessEndpointSaturationIsClamped(t *testing.T) {
	// The reported repro: ~40 admits pinned at exactly 0.0 and 1.0, plus two
	// mid scores so the shape is "two spikes at the walls, nothing between".
	pinned := append(append(assessGroup("", "", 0.0, 20, 0), assessGroup("", "", 1.0, 18, 0)...), assessGroup("", "", 0.50, 2, 0)...)
	// A scorer that saturates by arithmetic (a logprob difference big enough to
	// drive sigmoid to the wall) lands a hair INSIDE 0/1 rather than on the
	// literal: the epsilon in atScoreEndpoint is what recognises it.
	saturated := append(append(assessGroup("", "", 1e-9, 20, 0), assessGroup("", "", 1-1e-12, 18, 0)...), assessGroup("", "", 0.50, 2, 0)...)
	// And the pair the docs document (Step 3.3 "Strictly 0.05 and 0.95") is the
	// same signature — TestAssessScorerSignatures pins its wording; this row
	// says the two shapes are judged alike.
	documented := append(append(assessGroup("", "", 0.05, 20, 0), assessGroup("", "", 0.95, 18, 0)...), assessGroup("", "", 0.50, 2, 0)...)
	for _, tc := range []struct {
		name string
		recs []assessRec
	}{
		{"40 admits pinned at 0.0 and 1.0", pinned},
		{"a saturating scorer a hair inside the walls", saturated},
		{"the documented 0.05/0.95 pair", documented},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := mustAssess(t, assessWriteLog(t, tc.recs), BackendGateway, "shadow")
			if !a.Spread.Clamped {
				t.Errorf("Spread.Clamped = false, want true (%+v)", a.Spread)
			}
			// Only the walls are pinned, so this is not the static-mode reading;
			// and it spans the whole range, so it is not the one-number one.
			if a.Spread.FlatHalf || a.Spread.Degenerate {
				t.Errorf("Spread.FlatHalf/Degenerate = %v/%v, want false/false (%+v)",
					a.Spread.FlatHalf, a.Spread.Degenerate, a.Spread)
			}
			assessHasWarning(t, a, warnClampedScores)
			assessWarningWith(t, a, "--mode json")
			assessNoWarning(t, a, "--mode static")
			// Rule 9: the clamp refuses the step to enabled and says why, even
			// though there are plenty of decisions.
			if a.Sufficiency != VerdictReady {
				t.Errorf("Sufficiency = %q, want %q (40 decisions is data; the SCORER is the blocker)", a.Sufficiency, VerdictReady)
			}
			if a.SuggestedMode != "" {
				t.Errorf("SuggestedMode = %q, want \"\": an endpoint-saturated log must never be enabled on", a.SuggestedMode)
			}
			assessHasWarning(t, a, warnEnableRefused)
			assessWellFormedWarnings(t, a)
		})
	}

	// One wall only: every score on 1.0 is BOTH pinned and a single number, and
	// the two reports have to stay consistent instead of contradicting each
	// other — it is the clamp that is pinned, never the static 0.5.
	t.Run("one wall is clamped and degenerate, never flat-half", func(t *testing.T) {
		a := mustAssess(t, assessWriteLog(t, assessGroup("", "", 1.0, 40, 0)), BackendGateway, "shadow")
		if !a.Spread.Clamped || !a.Spread.Degenerate || a.Spread.FlatHalf {
			t.Errorf("Spread flags = clamped:%v degenerate:%v flat:%v, want true/true/false (%+v)",
				a.Spread.Clamped, a.Spread.Degenerate, a.Spread.FlatHalf, a.Spread)
		}
		assessHasWarning(t, a, warnClampedScores)
		assessHasWarning(t, a, fmt.Sprintf(warnDegenerateSpread, a.Spread.Max-a.Spread.Min, a.Spread.Samples))
		assessNoWarning(t, a, "--mode static")
		if a.Sufficiency != VerdictBlocked {
			t.Errorf("Sufficiency = %q, want %q (degenerate still blocks outright)", a.Sufficiency, VerdictBlocked)
		}
		if a.SuggestedMode != "" {
			t.Errorf("SuggestedMode = %q, want \"\"", a.SuggestedMode)
		}
		assessWellFormedWarnings(t, a)
	})
}

// TestAssessEndpointEvidenceIsTheEndsNotTheMiddle pins atScoreEndpoint directly:
// the epsilon covers the walls and the ~nothing a saturating logprob leaves next
// to them, the documented pair still counts, and a score that merely happens to
// be confident does not — 0.02 is the docs' own example of a CALIBRATED answer
// about worthless filler, and it must never read as evidence of a clamp.
func TestAssessEndpointEvidenceIsTheEndsNotTheMiddle(t *testing.T) {
	for _, tc := range []struct {
		score float64
		want  bool
	}{
		{0.0, true},  // the wall
		{1e-9, true}, // underflow a hair inside it
		{1 - 1e-12, true},
		{1.0, true},
		{scoreClampLow, true},  // the documented jev-gateway pair
		{scoreClampHigh, true}, // …
		{0.02, false},          // a graded score, however low
		{0.0499, false},        // just off the documented value is not the documented value
		{0.0501, false},
		{0.5, false},
		{0.9501, false},
		{0.98, false}, // a graded score, however high
		{math.NaN(), false},
	} {
		if got := atScoreEndpoint(tc.score); got != tc.want {
			t.Errorf("atScoreEndpoint(%v) = %v, want %v", tc.score, got, tc.want)
		}
	}
}

// TestAssessGradedBimodalScoresAreNotClamped is the false positive the fix must
// not introduce: a scorer that really does emit probabilities can be confident —
// mass near 0 for pure filler, mass near 1 for pure signal — while confidence
// still varies from segment to segment, which leaves a GRADED TAIL between the
// spikes. That tail is the evidence the scores are measurements, so the same two
// clusters with ~25% of the mass spread across the range must read clear on all
// three signatures, and must be allowed to advance to enabled.
func TestAssessGradedBimodalScoresAreNotClamped(t *testing.T) {
	var recs []assessRec
	recs = append(recs, assessGroup("", "", 0.0, 18, 0)...) // the filler spike, ON the wall
	recs = append(recs, assessGroup("", "", 1.0, 18, 0)...) // the signal spike, ON the wall
	for _, sc := range []float64{0.08, 0.15, 0.22, 0.30, 0.38, 0.45, 0.55, 0.62, 0.70, 0.78, 0.85, 0.92} {
		recs = append(recs, assessGroup("", "", sc, 1, 0)...) // the tail: 12 of 48, graded
	}
	a := mustAssess(t, assessWriteLog(t, recs), BackendGateway, "shadow")
	if a.Spread.Samples != 48 {
		t.Fatalf("Spread.Samples = %d, want 48 (36 on the walls, 12 graded between)", a.Spread.Samples)
	}
	// 36/48 = 75% endpoint mass: a real bimodal scorer, not the 90%+ of a log
	// with nothing between the spikes.
	if a.Spread.Clamped {
		t.Errorf("Spread.Clamped = true, want false: bimodal WITH a graded tail is a measurement (%+v)", a.Spread)
	}
	if a.Spread.FlatHalf || a.Spread.Degenerate {
		t.Errorf("Spread.FlatHalf/Degenerate = %v/%v, want false/false (%+v)",
			a.Spread.FlatHalf, a.Spread.Degenerate, a.Spread)
	}
	assessNoWarning(t, a, "no usable top_logprobs")
	assessNoWarning(t, a, "not suggesting \"enabled\"")
	if a.Sufficiency != VerdictReady {
		t.Errorf("Sufficiency = %q, want %q", a.Sufficiency, VerdictReady)
	}
	// The point of not crying clamp: this is the log the rollout SHOULD be able
	// to step forward on.
	if a.SuggestedMode != modeEnabled {
		t.Errorf("SuggestedMode = %q, want %q (graded evidence, a resolved backend — nothing blocks enabling) warnings %#v",
			a.SuggestedMode, modeEnabled, a.Warnings)
	}
	assessWellFormedWarnings(t, a)
}

// TestAssessHealthyAndFlatLogsKeepTheirOwnSignature pins the two shapes the
// endpoint rule must leave alone: an ordinary graded spread is clear on all
// three signals (so the rule above is not "everything is clamped"), and a flat
// 0.5 log stays the --mode static / one-number reading rather than moving into
// the clamp bucket — the signatures stay three distinct diagnoses.
func TestAssessHealthyAndFlatLogsKeepTheirOwnSignature(t *testing.T) {
	t.Run("a graded spread is clear", func(t *testing.T) {
		a := mustAssess(t, assessWriteLog(t, assessSpreadRecs(40)), BackendGateway, "shadow")
		if a.Spread.Clamped || a.Spread.FlatHalf || a.Spread.Degenerate {
			t.Errorf("Spread = %+v, want 40 samples and no signature", a.Spread)
		}
		assessNoWarning(t, a, "no usable top_logprobs")
		if a.SuggestedMode != modeEnabled {
			t.Errorf("SuggestedMode = %q, want %q", a.SuggestedMode, modeEnabled)
		}
		assessWellFormedWarnings(t, a)
	})

	t.Run("flat 0.5 is flat-half and degenerate, not clamped", func(t *testing.T) {
		a := mustAssess(t, assessWriteLog(t, assessGroup("", "", 0.5, 40, 0)), BackendGateway, "shadow")
		if a.Spread.Clamped {
			t.Errorf("Spread.Clamped = true, want false: 0.5 is not an endpoint (%+v)", a.Spread)
		}
		if !a.Spread.FlatHalf || !a.Spread.Degenerate {
			t.Errorf("Spread.FlatHalf/Degenerate = %v/%v, want true/true (%+v)",
				a.Spread.FlatHalf, a.Spread.Degenerate, a.Spread)
		}
		assessHasWarning(t, a, warnFlatHalfScores)
		assessWarningWith(t, a, "--mode static")
		assessHasWarning(t, a, fmt.Sprintf(warnDegenerateSpread, a.Spread.Max-a.Spread.Min, a.Spread.Samples))
		assessNoWarning(t, a, "no usable top_logprobs")
		if a.SuggestedMode != "" {
			t.Errorf("SuggestedMode = %q, want \"\"", a.SuggestedMode)
		}
		assessHasWarning(t, a, warnEnableRefused)
		assessWellFormedWarnings(t, a)
	})
}

// TestAssessBandChoiceHostedVsLocal is Step 3.4's two bands on the SAME
// candidate table: hosted System One relocates ~25-45% at the 0.35 reference,
// a local jev-gateway row lands in 20-35% — so the same log must produce
// DIFFERENT picks, each inside its own band.
func TestAssessBandChoiceHostedVsLocal(t *testing.T) {
	path := assessBandLog(t) // shares: 12% / 30% / 38% / 55% / 72%
	tests := []struct {
		backend     string
		wantPick    float64
		wantShare   float64
		low, high   float64
		bandInLabel string
	}{
		{BackendTypesafe, 0.35, 0.38, RelocatedShareHostedLow, RelocatedShareHostedHigh, "25-45%"},
		{BackendOpenRouter, 0.35, 0.38, RelocatedShareHostedLow, RelocatedShareHostedHigh, "25-45%"},
		{BackendGateway, 0.20, 0.30, RelocatedShareLocalLow, RelocatedShareLocalHigh, "20-35%"},
		// offline and "" have never produced a hosted-scale score: the narrower
		// local band is the safe one to judge them against.
		{OfflineBackendName, 0.20, 0.30, RelocatedShareLocalLow, RelocatedShareLocalHigh, "20-35%"},
		{"", 0.20, 0.30, RelocatedShareLocalLow, RelocatedShareLocalHigh, "20-35%"},
	}
	picks := map[string]float64{}
	for _, tc := range tests {
		t.Run(tc.backend, func(t *testing.T) {
			a, err := Assess(path, tc.backend, "shadow", nil, CalibrateMaxLoss, CalibrateMinUsed)
			if err != nil {
				t.Fatalf("Assess() error = %v", err)
			}
			if a.Recommendation.Source != "relocated-share" {
				t.Errorf("Source = %q, want %q", a.Recommendation.Source, "relocated-share")
			}
			if a.Recommendation.Threshold != tc.wantPick {
				t.Errorf("pick = %v, want %v", a.Recommendation.Threshold, tc.wantPick)
			}
			row := assessCandidate(t, a, tc.wantPick)
			if !row.InBand {
				t.Errorf("chosen row %+v is not InBand", row)
			}
			if math.Abs(row.RelocatedShare-tc.wantShare) > 1e-9 {
				t.Errorf("chosen share = %v, want %v", row.RelocatedShare, tc.wantShare)
			}
			if row.RelocatedShare < tc.low || row.RelocatedShare > tc.high {
				t.Errorf("chosen share %v outside its band [%v, %v]", row.RelocatedShare, tc.low, tc.high)
			}
			// The rationale states the share as a percentage and names the band.
			if !strings.Contains(a.Recommendation.Rationale, fmt.Sprintf("%.1f%%", tc.wantShare*100)) {
				t.Errorf("Rationale = %q, want it to state the share as a percentage", a.Recommendation.Rationale)
			}
			if !strings.Contains(a.Recommendation.Rationale, tc.bandInLabel) {
				t.Errorf("Rationale = %q, want it to name the %s band", a.Recommendation.Rationale, tc.bandInLabel)
			}
			picks[fmt.Sprintf("%v", tc.backend)] = a.Recommendation.Threshold
		})
	}
	if picks["typesafe"] == picks["gateway"] {
		t.Errorf("hosted and local picked the same threshold (%v) on the same table — the bands are supposed to disagree", picks["typesafe"])
	}
}

// TestAssessTieAndNoInBandPreferLowerShare is Step 3.4's conservatism, twice
// over: equidistant in-band candidates take the LOWER share, and a log whose
// candidates all relocate too much takes the lowest share available rather than
// the nearest one.
func TestAssessTieAndNoInBandPreferLowerShare(t *testing.T) {
	// Hosted band [0.25, 0.45] with midpoint 0.35: 0.30 and 0.40 are BOTH
	// exactly 0.05 away, so the tie-break has to pick the 0.30 row (0.20).
	var tie []assessRec
	tie = append(tie, assessGroup("tool:bash", "log", 0.05, 5, 0)...)
	tie = append(tie, assessGroup("tool:bash", "log", 0.15, 25, 0)...)
	tie = append(tie, assessGroup("tool:bash", "json", 0.25, 10, 0)...)
	tie = append(tie, assessGroup("tool:read", "code", 0.40, 20, 0)...)
	tie = append(tie, assessGroup("tool:read", "code", 0.60, 20, 0)...)
	tie = append(tie, assessGroup("tool:read", "diff", 0.90, 20, 0)...)
	a, err := Assess(assessWriteLog(t, tie), BackendTypesafe, "shadow", nil, CalibrateMaxLoss, CalibrateMinUsed)
	if err != nil {
		t.Fatalf("Assess() error = %v", err)
	}
	if low, high := assessCandidate(t, a, 0.20), assessCandidate(t, a, 0.35); !low.InBand || !high.InBand {
		t.Fatalf("fixture must put BOTH 0.20 (%v) and 0.35 (%v) in band for the tie to exist", low.RelocatedShare, high.RelocatedShare)
	}
	if a.Recommendation.Threshold != 0.20 {
		t.Errorf("tie pick = %v, want 0.20 (the LOWER share)", a.Recommendation.Threshold)
	}

	// Everything relocates above the hosted band: the conservative lowest share
	// wins, and the rationale says no candidate was in band.
	var oob []assessRec
	oob = append(oob, assessGroup("tool:bash", "log", 0.05, 22, 0)...)
	oob = append(oob, assessGroup("tool:bash", "log", 0.15, 2, 0)...)
	oob = append(oob, assessGroup("tool:bash", "json", 0.25, 4, 0)...)
	oob = append(oob, assessGroup("tool:read", "code", 0.40, 4, 0)...)
	oob = append(oob, assessGroup("tool:read", "code", 0.60, 4, 0)...)
	oob = append(oob, assessGroup("tool:read", "diff", 0.90, 4, 0)...)
	b, err := Assess(assessWriteLog(t, oob), BackendTypesafe, "shadow", nil, CalibrateMaxLoss, CalibrateMinUsed)
	if err != nil {
		t.Fatalf("Assess() error = %v", err)
	}
	for _, c := range b.Candidates {
		if c.InBand {
			t.Fatalf("fixture candidate %+v is in band; this case needs none", c)
		}
	}
	if b.Recommendation.Threshold != 0.10 {
		t.Errorf("out-of-band pick = %v, want 0.10 (the lowest share, %.2f)", b.Recommendation.Threshold, assessCandidate(t, b, 0.10).RelocatedShare)
	}
	if !strings.Contains(b.Recommendation.Rationale, "no candidate relocated inside") {
		t.Errorf("Rationale = %q, want it to say nothing was in band", b.Recommendation.Rationale)
	}
	assessWellFormedWarnings(t, a)
	assessWellFormedWarnings(t, b)
}

// TestAssessNoUsableCandidateFallsBackToReferenceDefault is rule 8's last tier:
// with no candidate row backed by a single scored decision there is nothing to
// judge, so the documented 0.35 reference is recommended unchanged (Step 3.4).
func TestAssessNoUsableCandidateFallsBackToReferenceDefault(t *testing.T) {
	path := assessWriteLog(t, nil, `{"ts":"2023-11-14T22:13:20Z","type":"history-run","run":{"shadow":true}}`)
	a, err := Assess(path, BackendTypesafe, "shadow", []float64{0.1, 0.9}, CalibrateMaxLoss, CalibrateMinUsed)
	if err != nil {
		t.Fatalf("Assess() error = %v", err)
	}
	if len(a.Candidates) != 2 {
		t.Fatalf("Candidates = %+v, want the two requested rows", a.Candidates)
	}
	for _, c := range a.Candidates {
		if c.Kept+c.Relocated != 0 {
			t.Fatalf("candidate %+v has decisions behind it; this case needs none", c)
		}
	}
	if a.Recommendation.Source != "reference-default" {
		t.Errorf("Source = %q, want %q", a.Recommendation.Source, "reference-default")
	}
	if a.Recommendation.Threshold != DefaultRelocationThreshold {
		t.Errorf("Threshold = %v, want the documented reference %v", a.Recommendation.Threshold, DefaultRelocationThreshold)
	}
	if !strings.Contains(a.Recommendation.Rationale, "reference threshold") {
		t.Errorf("Rationale = %q, want it to name the documented reference threshold", a.Recommendation.Rationale)
	}
	assessPositiveOnlyThresholds(t, a)
}

// TestAssessNoBackendBlocksSufficiency is rule 5's override: nothing resolved,
// so nothing was ever scored against a model and no amount of log lines makes a
// threshold choice trustworthy — and enabling is off the table.
func TestAssessNoBackendBlocksSufficiency(t *testing.T) {
	a, err := Assess(assessBandLog(t), "", "shadow", nil, CalibrateMaxLoss, CalibrateMinUsed)
	if err != nil {
		t.Fatalf("Assess() error = %v", err)
	}
	if a.Decisions != 100 || a.Spread.Degenerate {
		t.Fatalf("fixture should be healthy (decisions %d, spread %+v)", a.Decisions, a.Spread)
	}
	if a.Sufficiency != VerdictBlocked {
		t.Errorf("Sufficiency = %q, want %q (a healthy log with no backend is still untrustworthy)", a.Sufficiency, VerdictBlocked)
	}
	assessHasWarning(t, a, warnNoBackend)
	if a.SuggestedMode != "" {
		t.Errorf("SuggestedMode = %q, want \"\" — never enable without a backend", a.SuggestedMode)
	}
	assessNoWarning(t, a, "not suggesting \"enabled\"") // the refusal is the backend, not a signature
	if a.Backend != "" {
		t.Errorf("Backend = %q, want the caller's \"\" echoed back", a.Backend)
	}
	assessWellFormedWarnings(t, a)
}

// TestAssessOfflineBackendAlwaysWarns is rule 11 / Step 1 Option C: offline
// scores content hashes, not relevance, and must never stay in a production
// config. The warning is unconditional — even on a healthy log.
func TestAssessOfflineBackendAlwaysWarns(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string
		mode string
	}{
		{"healthy log, shadow", assessBandLog(t), "shadow"},
		{"outcome ledger, enabled", assessCalibLog(t), "enabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, err := Assess(tc.path, OfflineBackendName, tc.mode, nil, CalibrateMaxLoss, CalibrateMinUsed)
			if err != nil {
				t.Fatalf("Assess() error = %v", err)
			}
			assessHasWarning(t, a, warnOfflineBackend)
			assessWarningWith(t, a, "SHA-256 content hashes")
			assessWarningWith(t, a, "never leave it in a production config")
			if a.Backend != OfflineBackendName {
				t.Errorf("Backend = %q, want %q", a.Backend, OfflineBackendName)
			}
			assessWellFormedWarnings(t, a)
		})
	}
}

// TestAssessShadowModeZeroHonesty is rule 10 / Step 3.4's Important note: while
// nothing has been relocated, `still missed` and the false-negative rate read 0
// for a reason that has nothing to do with the threshold — so the assessment has
// to say so, and only while that is actually the state.
func TestAssessShadowModeZeroHonesty(t *testing.T) {
	band := assessBandLog(t) // decisions, no outcomes
	tests := []struct {
		name    string
		path    string
		mode    string
		wantHas bool
	}{
		{"shadow with no outcomes", band, "shadow", true},
		{"shadow with outcomes", assessCalibLog(t), "shadow", false},
		{"enabled with no outcomes", band, "enabled", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a, err := Assess(tc.path, BackendGateway, tc.mode, nil, CalibrateMaxLoss, CalibrateMinUsed)
			if err != nil {
				t.Fatalf("Assess() error = %v", err)
			}
			if tc.wantHas {
				assessHasWarning(t, a, warnShadowZero)
				assessWarningWith(t, a, "0.0% is not evidence")
				assessWarningWith(t, a, "NOTHING was relocated")
			} else {
				assessNoWarning(t, a, "false-negative rate")
			}
		})
	}
}

// TestAssessSuggestedModeTransitions is rule 9. "" means NO mode change;
// enabled is a thresholds-only conversation; shadow→enabled needs the whole
// checklist (sufficient data, no signature, a real backend). Note that offline
// DOES advance the mode — rule 9 does not gate on it — and carries rule 11's
// warning alongside, which is what makes the demo honest.
func TestAssessSuggestedModeTransitions(t *testing.T) {
	band := assessBandLog(t) // ready data, no signature
	flat := assessWriteLog(t, assessGroup("", "", 0.5, 40, 0))
	thin := assessWriteLog(t, assessSpreadRecs(6))
	calib := assessCalibLog(t)
	tests := []struct {
		name    string
		current string
		backend string
		path    string
		want    string
	}{
		{"off advances to shadow", "off", BackendTypesafe, band, "shadow"},
		{"off advances even with nothing logged", "off", "", filepath.Join(t.TempDir(), "none.jsonl"), "shadow"},
		{"shadow advances to enabled on clean data", "shadow", BackendTypesafe, band, "enabled"},
		{"shadow advances with a calibrated ledger too", "shadow", BackendOpenRouter, calib, "enabled"},
		{"shadow stays put without a backend", "shadow", "", band, ""},
		{"shadow stays put on thin data", "shadow", BackendTypesafe, thin, ""},
		{"shadow stays put on a flat scorer", "shadow", BackendTypesafe, flat, ""},
		{"shadow stays put on the offline demo scorer? no — warned, still advances", "shadow", OfflineBackendName, band, "enabled"},
		{"enabled changes nothing", "enabled", BackendTypesafe, calib, ""},
		{"enabled with the offline scorer changes nothing", "enabled", OfflineBackendName, band, ""},
		{"an unrecognised mode changes nothing", "whatever", BackendTypesafe, band, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a, err := Assess(tc.path, tc.backend, tc.current, nil, CalibrateMaxLoss, CalibrateMinUsed)
			if err != nil {
				t.Fatalf("Assess() error = %v", err)
			}
			if a.SuggestedMode != tc.want {
				t.Errorf("SuggestedMode = %q, want %q (sufficiency %q, spread %+v)", a.SuggestedMode, tc.want, a.Sufficiency, a.Spread)
			}
			if a.CurrentMode != tc.current {
				t.Errorf("CurrentMode = %q, want the caller's %q echoed back", a.CurrentMode, tc.current)
			}
		})
	}
}

// TestAssessMalformedLinesAreCounted pins rule 3's tally through to the
// assessment: a torn residue is counted and skipped (never a decision), and a
// segment scored twice is two decisions over ONE distinct segment.
func TestAssessMalformedLinesAreCounted(t *testing.T) {
	recs := assessSpreadRecs(40)
	recs = append(recs, assessRec{segment: "seg-0000", score: 0.77}) // seg-0000 re-scored
	path := assessWriteLog(t, recs, "}{ this is the torn residue of a crash", "[", ``)
	a, err := Assess(path, BackendTypesafe, "shadow", nil, CalibrateMaxLoss, CalibrateMinUsed)
	if err != nil {
		t.Fatalf("Assess() error = %v", err)
	}
	if a.Malformed != 2 {
		t.Errorf("Malformed = %d, want 2 (the blank line is neither an entry nor malformed)", a.Malformed)
	}
	if a.Decisions != 41 {
		t.Errorf("Decisions = %d, want 41 (the garbage lines count for nothing)", a.Decisions)
	}
	if a.DistinctSegments != 40 {
		t.Errorf("DistinctSegments = %d, want 40 (seg-0000 was scored twice; N decisions is not N segments)", a.DistinctSegments)
	}
	if a.Spread.Samples != a.Decisions {
		t.Errorf("Spread.Samples = %d, want it to cover every decision (%d)", a.Spread.Samples, a.Decisions)
	}
	assessWellFormedWarnings(t, a)
}

// TestAssessReadsTheShadowLogExactlyOnce pins rule 2 — the reason the
// *FromEntries helpers exist. Assess takes ONE Snapshot and answers decisions,
// distinct segments, outcomes, the candidate table and the malformed tally from
// the entries in hand; a regression back to per-question accessors would show up
// here as calls > 1.
func TestAssessReadsTheShadowLogExactlyOnce(t *testing.T) {
	recs := assessSpreadRecs(500)
	for i := range recs[:60] {
		recs[i].used = true
	}
	path := assessWriteLog(t, recs)
	lines := assessCountJSONLines(t, path)
	if lines != 560 {
		t.Fatalf("fixture is %d non-empty lines, want 560 (500 decisions + 60 outcomes)", lines)
	}

	orig := readSnapshotOnce
	var calls int
	var seen ShadowSnapshot
	readSnapshotOnce = func(p string) (ShadowSnapshot, error) {
		calls++
		if p != path {
			t.Errorf("read the wrong log: %q, want %q", p, path)
		}
		snap, err := orig(p)
		seen = snap
		return snap, err
	}
	defer func() { readSnapshotOnce = orig }()

	a, err := Assess(path, BackendTypesafe, "enabled", nil, CalibrateMaxLoss, CalibrateMinUsed)
	if err != nil {
		t.Fatalf("Assess() error = %v", err)
	}
	if calls != 1 {
		t.Errorf("Assess read the shadow log %d times, want exactly 1 (Snapshot once, then the *FromEntries helpers)", calls)
	}
	// The single read saw the WHOLE file: every non-empty line became either an
	// entry or a malformed count, and every derived number came from it.
	if got := len(seen.Entries) + seen.Malformed; got != lines {
		t.Errorf("the one read accounted for %d of %d non-empty lines", got, lines)
	}
	if a.Decisions != len(seen.Entries)-60 {
		t.Errorf("Decisions = %d, want %d (the entries minus the 60 outcome lines)", a.Decisions, len(seen.Entries)-60)
	}
	if a.Decisions != 500 || a.DistinctSegments != 500 {
		t.Errorf("Decisions/DistinctSegments = %d/%d, want 500/500", a.Decisions, a.DistinctSegments)
	}
	if a.UsedOutcomes != 60 {
		t.Errorf("UsedOutcomes = %d, want 60", a.UsedOutcomes)
	}
	if a.Malformed != seen.Malformed {
		t.Errorf("Malformed = %d, want the snapshot's %d", a.Malformed, seen.Malformed)
	}
}

// TestAssessCandidateSweepDefaultsAndShareGuard is rule 7: the sweep defaults to
// DefaultCandidateThresholds, follows the caller otherwise, comes back ascending
// (the helper sorts), and the share guard holds over an empty log.
func TestAssessCandidateSweepDefaultsAndShareGuard(t *testing.T) {
	band := assessBandLog(t)
	t.Run("nil uses the documented sweep", func(t *testing.T) {
		a, err := Assess(band, BackendTypesafe, "shadow", nil, CalibrateMaxLoss, CalibrateMinUsed)
		if err != nil {
			t.Fatal(err)
		}
		if len(a.Candidates) != len(DefaultCandidateThresholds) {
			t.Fatalf("Candidates = %+v, want one row per documented threshold", a.Candidates)
		}
		for i, c := range a.Candidates {
			if c.Threshold != DefaultCandidateThresholds[i] {
				t.Errorf("candidate %d = %v, want %v", i, c.Threshold, DefaultCandidateThresholds[i])
			}
			if i > 0 && a.Candidates[i-1].Threshold > c.Threshold {
				t.Errorf("candidates are not ascending: %+v", a.Candidates)
			}
		}
	})
	t.Run("empty slice also uses the documented sweep", func(t *testing.T) {
		a, err := Assess(band, BackendTypesafe, "shadow", []float64{}, CalibrateMaxLoss, CalibrateMinUsed)
		if err != nil {
			t.Fatal(err)
		}
		if len(a.Candidates) != len(DefaultCandidateThresholds) {
			t.Errorf("Candidates = %+v, want the documented sweep", a.Candidates)
		}
	})
	t.Run("a caller's own sweep is respected and sorted", func(t *testing.T) {
		a, err := Assess(band, BackendTypesafe, "shadow", []float64{0.5, 0.1, 0.35, 0.1}, CalibrateMaxLoss, CalibrateMinUsed)
		if err != nil {
			t.Fatal(err)
		}
		want := []float64{0.1, 0.1, 0.35, 0.5}
		for i, c := range a.Candidates {
			if c.Threshold != want[i] {
				t.Errorf("candidate %d = %v, want %v", i, c.Threshold, want[i])
			}
		}
	})
	t.Run("no decisions means a 0 share, never a NaN", func(t *testing.T) {
		a, err := Assess(assessWriteLog(t, nil), BackendTypesafe, "shadow", nil, CalibrateMaxLoss, CalibrateMinUsed)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range a.Candidates {
			if math.IsNaN(c.RelocatedShare) || math.IsInf(c.RelocatedShare, 0) {
				t.Errorf("candidate %+v has a non-finite share (kept+relocated = 0)", c)
			}
			if c.RelocatedShare != 0 || c.InBand {
				t.Errorf("candidate %+v, want a 0 share and InBand false", c)
			}
		}
	})
}

// TestAssessCalibrationKnobsAreThreadedThrough pins Step 5's -calibrate-max-loss
// and -calibrate-min-used actually reach FitThresholds — and that out-of-range
// values fall back to the documented defaults instead of erroring.
func TestAssessCalibrationKnobsAreThreadedThrough(t *testing.T) {
	// 212 used segments: 12 at 0.05 and 200 at 0.6. A 10% loss budget tolerates
	// eliding the 12 (12/212 < 0.1) so the fit climbs to 0.6; a 0% budget may not
	// elide a single used segment, so it stops at 0.05.
	var recs []assessRec
	recs = append(recs, assessGroup("tool:read", "code", 0.05, 12, 12)...)
	recs = append(recs, assessGroup("tool:read", "code", 0.6, 200, 200)...)
	path := assessWriteLog(t, recs)

	strict, err := Assess(path, BackendTypesafe, "enabled", nil, 0, CalibrateMinUsed)
	if err != nil {
		t.Fatalf("Assess() error = %v", err)
	}
	if strict.Recommendation.Threshold != 0.05 {
		t.Errorf("maxLoss 0 → %v, want 0.05 (no used segment may be elided)", strict.Recommendation.Threshold)
	}
	permissive, err := Assess(path, BackendTypesafe, "enabled", nil, CalibrateMaxLoss, CalibrateMinUsed)
	if err != nil {
		t.Fatalf("Assess() error = %v", err)
	}
	if permissive.Recommendation.Threshold != 0.6 {
		t.Errorf("maxLoss %v → %v, want 0.6", CalibrateMaxLoss, permissive.Recommendation.Threshold)
	}
	// Out-of-range knobs mean "unset", not "error".
	for _, knobs := range [][2]float64{{2, 10}, {-1, 10}, {math.NaN(), 10}} {
		got, err := Assess(path, BackendTypesafe, "enabled", nil, knobs[0], int(knobs[1]))
		if err != nil {
			t.Fatalf("Assess(maxLoss=%v) error = %v, want the documented default instead", knobs[0], err)
		}
		if got.Recommendation.Threshold != permissive.Recommendation.Threshold {
			t.Errorf("Assess(maxLoss=%v) → %v, want the same as the default %v", knobs[0], got.Recommendation.Threshold, permissive.Recommendation.Threshold)
		}
	}
	// minUsed is threaded too: raising it above the fixture's 212 used segments
	// refuses the fit rather than fitting noise.
	tight, err := Assess(path, BackendTypesafe, "enabled", nil, CalibrateMaxLoss, 300)
	if err != nil {
		t.Fatalf("Assess() error = %v", err)
	}
	if tight.FitPossible || tight.Calibratability != VerdictThin {
		t.Errorf("FitPossible/Calibratability = %v/%q, want false/%q", tight.FitPossible, tight.Calibratability, VerdictThin)
	}
	if !strings.Contains(tight.FitReason, "fewer than 300 used samples") {
		t.Errorf("FitReason = %q, want the min-used refusal naming the 300 bar", tight.FitReason)
	}
	if tight.Recommendation.Threshold <= 0 {
		t.Errorf("Threshold = %v, want > 0 even when the fit is refused", tight.Recommendation.Threshold)
	}
	// minUsed < 1 means unset → CalibrateMinUsed.
	unset, err := Assess(path, BackendTypesafe, "enabled", nil, CalibrateMaxLoss, 0)
	if err != nil {
		t.Fatalf("Assess() error = %v", err)
	}
	if unset.Recommendation.Threshold != permissive.Recommendation.Threshold {
		t.Errorf("minUsed 0 → %v, want the same fit as the default %v", unset.Recommendation.Threshold, permissive.Recommendation.Threshold)
	}
}

// TestAssessWarningsAreSingleLineAndDeduplicated is rule 12's two helpers: one
// line per string (FitThresholds joins clauses and a samples-file error quotes
// file content, so a multi-line message is a real shape) and first-seen order
// with duplicates folded.
func TestAssessWarningsAreSingleLineAndDeduplicated(t *testing.T) {
	t.Run("oneLine", func(t *testing.T) {
		tests := []struct {
			in, want string
		}{
			{"plain", "plain"},
			{"  padded\n", "padded"},
			{"joined:\nsecond clause", "joined: second clause"},
			{"tabs\tand  double  spaces", "tabs and double spaces"},
			{"crlf\r\nline", "crlf line"},
			{"\n\n", ""},
			{"", ""},
		}
		for _, tc := range tests {
			if got := oneLine(tc.in); got != tc.want {
				t.Errorf("oneLine(%q) = %q, want %q", tc.in, got, tc.want)
			}
		}
	})
	t.Run("dedupe keeps first-seen order", func(t *testing.T) {
		var w warningList
		w.add("first")
		w.addf("second %d", 2)
		w.add("first")     // exact duplicate, folded
		w.add("second  2") // duplicate once normalised, folded
		w.add("first\n")   // the same line with a trailing newline, folded
		w.add("")          // empty warnings are dropped
		w.addf("third %s", "x")
		want := []string{"first", "second 2", "third x"}
		if !reflect.DeepEqual(w.items, want) {
			t.Errorf("warnings = %#v, want %#v", w.items, want)
		}
		// One multi-line message is ONE warning, not several (a table cell).
		var j warningList
		j.add("joined message\nfrom a fitted error")
		if !reflect.DeepEqual(j.items, []string{"joined message from a fitted error"}) {
			t.Errorf("joined = %#v, want one warning", j.items)
		}
	})
	t.Run("a dropped value is normalised", func(t *testing.T) {
		got := droppedEntry("tool:bash\n  json", 0)
		if strings.ContainsAny(got, "\n\r") {
			t.Errorf("droppedEntry = %q, want one line", got)
		}
		if !strings.HasPrefix(got, "tool:bash json=0 (") {
			t.Errorf("droppedEntry = %q, want it to lead with \"tool:bash json=0 (\"", got)
		}
	})
	t.Run("Assess warnings are well formed on every fixture", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			path string
		}{
			{"band", assessBandLog(t)},
			{"calibrated", assessCalibLog(t)},
			{"zero global fit", assessZeroGlobalLog(t)},
			{"zero group override", assessZeroGroupLog(t)},
			{"missing", filepath.Join(t.TempDir(), "none.jsonl")},
		} {
			for _, backend := range []string{BackendTypesafe, BackendGateway, OfflineBackendName, ""} {
				for _, mode := range []string{"off", "shadow", "enabled"} {
					a, err := Assess(tc.path, backend, mode, nil, CalibrateMaxLoss, CalibrateMinUsed)
					if err != nil {
						t.Fatalf("%s/%s/%s: Assess() error = %v", tc.name, backend, mode, err)
					}
					assessWellFormedWarnings(t, a)
					assessPositiveOnlyThresholds(t, a)
				}
			}
		}
	})
}

// TestAssessResolvesTheDefaultShadowPath is rule 1's first clause: "" means
// DefaultShadowPath, and — mirroring the CLI's read-only contract — a missing
// log there creates nothing.
func TestAssessResolvesTheDefaultShadowPath(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	want, err := DefaultShadowPath()
	if err != nil {
		t.Skipf("no home dir available: %v", err)
	}
	a, err := Assess("", BackendTypesafe, "shadow", nil, CalibrateMaxLoss, CalibrateMinUsed)
	if err != nil {
		t.Fatalf("Assess(\"\") error = %v", err)
	}
	if a.ShadowPath != want {
		t.Errorf("ShadowPath = %q, want DefaultShadowPath() %q", a.ShadowPath, want)
	}
	if a.LogPresent {
		t.Error("LogPresent = true in a fresh HOME with no shadow log")
	}
	assessHasWarning(t, a, fmt.Sprintf(warnMissingLog, want))
	if _, err := os.Stat(filepath.Dir(want)); !os.IsNotExist(err) {
		t.Errorf("Assess created %s for a read-only assessment", filepath.Dir(want))
	}
}

// TestAssessDocumentedNumbers pins the exported constants to the doc, so a
// silent numeric change fails a test instead of quietly changing judgement.
func TestAssessDocumentedNumbers(t *testing.T) {
	if AssessMinAdmitDecisions != 24 {
		t.Errorf("AssessMinAdmitDecisions = %d, want 24 (Step 3.4: at least a few dozen admit lines)", AssessMinAdmitDecisions)
	}
	if CalibrateMinUsed != 10 {
		t.Errorf("CalibrateMinUsed = %d, want 10 (Step 4.4: -calibrate-min-used, default 10)", CalibrateMinUsed)
	}
	if CalibrateMaxLoss != 0.1 {
		t.Errorf("CalibrateMaxLoss = %v, want 0.1 (Step 5: -calibrate-max-loss, default 10%%)", CalibrateMaxLoss)
	}
	if RelocatedShareHostedLow != 0.25 || RelocatedShareHostedHigh != 0.45 {
		t.Errorf("hosted band = %v-%v, want 0.25-0.45 (Step 3.4: relocating ~25-45%% of segments)", RelocatedShareHostedLow, RelocatedShareHostedHigh)
	}
	if RelocatedShareLocalLow != 0.20 || RelocatedShareLocalHigh != 0.35 {
		t.Errorf("local band = %v-%v, want 0.20-0.35 (Step 3.4: relocates roughly 20-35%% of segments)", RelocatedShareLocalLow, RelocatedShareLocalHigh)
	}
	if DefaultRelocationThreshold != 0.35 {
		t.Errorf("DefaultRelocationThreshold = %v, want 0.35 (Step 3.4's reference)", DefaultRelocationThreshold)
	}
	want := []float64{0.10, 0.20, 0.35, 0.50, 0.65}
	if !reflect.DeepEqual(DefaultCandidateThresholds, want) {
		t.Errorf("DefaultCandidateThresholds = %v, want %v (Step 3.4's sweep)", DefaultCandidateThresholds, want)
	}
	t.Run("bandFor", func(t *testing.T) {
		for _, tc := range []struct {
			backend   string
			low, high float64
		}{
			{BackendTypesafe, 0.25, 0.45},
			{BackendOpenRouter, 0.25, 0.45},
			{BackendGateway, 0.20, 0.35},
			{OfflineBackendName, 0.20, 0.35},
			{"", 0.20, 0.35},
			{"something-new", 0.20, 0.35}, // unknown backends get the conservative band
		} {
			low, high, label := bandFor(tc.backend)
			if low != tc.low || high != tc.high {
				t.Errorf("bandFor(%q) = %v-%v, want %v-%v", tc.backend, low, high, tc.low, tc.high)
			}
			if label == "" {
				t.Errorf("bandFor(%q) has no label for the rationale", tc.backend)
			}
		}
	})
}

// TestAssessJSONShape pins the wire format a status endpoint or a diagnostic
// dump would carry: real snake_case tags on every field.
func TestAssessJSONShape(t *testing.T) {
	a, err := Assess(assessBandLog(t), BackendGateway, "shadow", nil, CalibrateMaxLoss, CalibrateMinUsed)
	if err != nil {
		t.Fatalf("Assess() error = %v", err)
	}
	buf, err := json.Marshal(a)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var top map[string]any
	if err := json.Unmarshal(buf, &top); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		"shadow_path", "log_present", "decisions", "distinct_segments", "expands", "hits",
		"used_outcomes", "malformed", "backend", "current_mode", "spread", "candidates",
		"sufficiency", "calibratability", "fit_possible", "recommendation", "suggested_mode", "warnings",
	} {
		if _, ok := top[key]; !ok {
			t.Errorf("Assessment JSON is missing %q: %s", key, buf)
		}
	}
	if top["sufficiency"] != string(VerdictReady) {
		t.Errorf("sufficiency = %v, want %q", top["sufficiency"], VerdictReady)
	}
	// This fixture cannot calibrate, so fit_reason carries the refusal; on a
	// fitted log the omitempty field disappears instead of printing "".
	if reason, _ := top["fit_reason"].(string); reason != a.FitReason || reason == "" {
		t.Errorf("fit_reason = %v, want the engine's %q", top["fit_reason"], a.FitReason)
	}
	fittedBuf, err := json.Marshal(mustAssess(t, assessCalibLog(t), BackendTypesafe, "enabled"))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var fitted map[string]any
	if err := json.Unmarshal(fittedBuf, &fitted); err != nil {
		t.Fatal(err)
	}
	if _, ok := fitted["fit_reason"]; ok {
		t.Errorf("fit_reason must be omitted when the fit succeeded: %s", fittedBuf)
	}
	recFitted, _ := fitted["recommendation"].(map[string]any)
	if _, ok := recFitted["overrides"]; !ok {
		t.Errorf("a calibrated recommendation must serialise its overrides: %s", fittedBuf)
	}
	spread, _ := top["spread"].(map[string]any)
	for _, key := range []string{"samples", "min", "max", "mean", "flat_half", "clamped", "degenerate"} {
		if _, ok := spread[key]; !ok {
			t.Errorf("spread JSON is missing %q: %v", key, spread)
		}
	}
	cands, _ := top["candidates"].([]any)
	if len(cands) == 0 {
		t.Fatalf("candidates JSON is empty: %s", buf)
	}
	row, _ := cands[0].(map[string]any)
	for _, key := range []string{"threshold", "kept", "relocated", "relocated_share", "tokens_saved", "still_missed", "in_band"} {
		if _, ok := row[key]; !ok {
			t.Errorf("candidate JSON is missing %q: %v", key, row)
		}
	}
	rec, _ := top["recommendation"].(map[string]any)
	for _, key := range []string{"threshold", "source", "rationale"} {
		if _, ok := rec[key]; !ok {
			t.Errorf("recommendation JSON is missing %q: %v", key, rec)
		}
	}
	// And it round-trips.
	var back Assessment
	if err := json.Unmarshal(buf, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.ShadowPath != a.ShadowPath || back.Sufficiency != a.Sufficiency || len(back.Warnings) != len(a.Warnings) {
		t.Errorf("round trip lost data: %+v vs %+v", back, a)
	}
	if !reflect.DeepEqual(back.Candidates, a.Candidates) {
		t.Errorf("round-tripped candidates = %+v, want %+v", back.Candidates, a.Candidates)
	}
}

// --------------------------------------------------- per-agent attribution --

// assessTag stamps every rec with the agent that allegedly wrote it.
func assessTag(recs []assessRec, agent string) []assessRec {
	for i := range recs {
		recs[i].agent = agent
	}
	return recs
}

// assessMixedLog is the sample a per-agent mode produces on a real machine: the
// root's report-only decisions, a child's applied ones, and a legacy remainder
// written before either agent was recorded — 30/10/20 admit decisions plus 3
// expand outcomes owned by the subagent.
func assessMixedLog(t *testing.T) string {
	t.Helper()
	var recs []assessRec
	recs = append(recs, assessTag(assessGroup("tool:read", "code", 0.80, 30, 0), "main")...)
	recs = append(recs, assessTag(assessGroup("tool:bash", "log", 0.05, 10, 3), "sub-1")...)
	recs = append(recs, assessGroup("tool:read", "code", 0.60, 20, 0)...)
	return assessWriteLog(t, recs)
}

// assessAgent returns the row reported for one agent id.
func assessAgent(t *testing.T, a Assessment, agent string) AgentCounts {
	t.Helper()
	for _, g := range a.Agents {
		if g.Agent == agent {
			return g
		}
	}
	t.Fatalf("no per-agent row for %q in %+v", agent, a.Agents)
	return AgentCounts{}
}

// TestAssessMixedLogSplitsPerAgentAndSaysTheSplitIsIncomplete is the whole
// point of ShadowEntry.Agent: root-shadow and subagent-applied decisions must
// never be blended silently. Each row counts ONLY its own agent's decisions and
// outcomes, and because part of the sample predates attribution the assessment
// must say the split is incomplete rather than let the blended totals read as
// one agent's.
func TestAssessMixedLogSplitsPerAgentAndSaysTheSplitIsIncomplete(t *testing.T) {
	a := mustAssess(t, assessMixedLog(t), BackendGateway, "shadow")
	assessWellFormedWarnings(t, a)

	if len(a.Agents) != 3 {
		t.Fatalf("Agents = %+v, want rows for main, sub-1 and the unattributed bucket", a.Agents)
	}
	if got := a.Agents[len(a.Agents)-1]; got.Agent != "" || !got.Unattributed {
		t.Errorf("the last row must be the unattributed bucket, got %+v", got)
	}

	main := assessAgent(t, a, "main")
	if main.Decisions != 30 || main.DistinctSegments != 30 || main.Expands != 0 || main.ElidedDecisions != 0 {
		t.Errorf("main row = %+v, want 30 decisions/30 segments and no elision (0.80 >= 0.35)", main)
	}
	sub := assessAgent(t, a, "sub-1")
	if sub.Decisions != 10 || sub.DistinctSegments != 10 || sub.Expands != 3 || sub.ElidedDecisions != 10 {
		t.Errorf("sub-1 row = %+v, want 10 decisions/10 segments, 3 expands, 10 below their 0.35 floor", sub)
	}
	legacy := assessAgent(t, a, "")
	if !legacy.Unattributed || legacy.Decisions != 20 || legacy.Expands != 0 {
		t.Errorf("unattributed row = %+v, want 20 decisions and no outcomes", legacy)
	}

	// The blended counts stay the whole log — they ARE the sum, and the warning
	// is what stops them being quoted as one agent's.
	if a.Decisions != 60 || a.Expands != 3 {
		t.Errorf("blended counts changed: decisions %d, expands %d; want 60/3", a.Decisions, a.Expands)
	}
	if a.Unattributed != 20 {
		t.Errorf("Unattributed = %d, want the 20 untagged decisions", a.Unattributed)
	}
	if main.Decisions+sub.Decisions+legacy.Decisions != a.Decisions {
		t.Errorf("rows (%d+%d+%d) must sum to the blended %d",
			main.Decisions, sub.Decisions, legacy.Decisions, a.Decisions)
	}

	assessHasWarning(t, a, fmt.Sprintf(warnPartialAttribution, a.Unattributed))

	line := a.AttributionLine()
	for _, want := range []string{"main dec 30", "sub-1 dec 10", "unattributed dec 20", "INCOMPLETE"} {
		if !strings.Contains(line, want) {
			t.Errorf("AttributionLine() = %q, want it to carry %q", line, want)
		}
	}
	if strings.ContainsAny(line, "\n") {
		t.Errorf("AttributionLine() must be one line: %q", line)
	}
}

// TestAssessAllUnattributedLogKeepsTodayOutput is the regression pin for every
// log that exists today: with no agent id anywhere there is NO split to show,
// so the assessment must stay the single-mode report — no rows, no attribution
// wording, nothing new to print — with today's numbers, so -compaction-assess
// on an existing log cannot regress.
func TestAssessAllUnattributedLogKeepsTodayOutput(t *testing.T) {
	a := mustAssess(t, assessBandLog(t), BackendGateway, "shadow")
	assessWellFormedWarnings(t, a)

	if len(a.Agents) != 0 {
		t.Errorf("Agents = %+v, want none: an all-unattributed log has no split", a.Agents)
	}
	if got := a.AttributionLine(); got != "" {
		t.Errorf("AttributionLine() = %q, want empty for a log with no attribution", got)
	}
	for _, w := range a.Warnings {
		if strings.Contains(w, "per-agent") || strings.Contains(w, "attribution") {
			t.Errorf("an all-unattributed log must not grow an attribution warning: %q", w)
		}
	}
	// Today's numbers on the band fixture, unchanged: 100 decisions over 100
	// distinct segments, and the local band's 0.20 pick.
	if a.Decisions != 100 || a.DistinctSegments != 100 {
		t.Errorf("counts = %d decisions / %d segments, want 100/100", a.Decisions, a.DistinctSegments)
	}
	if a.Recommendation.Threshold != 0.20 || a.Recommendation.Source != recSourceRelocatedShare {
		t.Errorf("recommendation = %+v, want 0.20 from %q", a.Recommendation, recSourceRelocatedShare)
	}
	if a.Unattributed != 100 {
		t.Errorf("Unattributed = %d, want all 100 entries counted as pre-attribution", a.Unattributed)
	}

	// And the JSON stays single-mode: with nothing attributed the omitempty
	// split is absent, so an existing reader sees today's document.
	buf, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]any
	if err := json.Unmarshal(buf, &top); err != nil {
		t.Fatal(err)
	}
	if _, ok := top["agents"]; ok {
		t.Errorf("agents must be omitted when nothing is attributed: %s", buf)
	}
}

// ------------------------------------------- n/a ratios and the fit population --

// assessEntries loads a log's entries for the *FromEntries helpers — the very
// Snapshot a single Assess() read takes, so a reading computed here is computed
// over exactly the data the engine sees.
func assessEntries(t *testing.T, path string) []ShadowEntry {
	t.Helper()
	l, err := NewShadowLogAt(path)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := l.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot() error = %v", err)
	}
	return snap.Entries
}

// assessSkippedLines renders n `skipped` store-read decisions as raw JSONL for
// assessWriteLog: records that fell below the retrieval floor and were never
// injected, so they were never relocation prospects — yet they still carry score
// fields, which is exactly what makes them dangerous to a fitter. Their scores
// are deliberately extreme (most under every candidate threshold, the rest over
// it) so that if a refactor ever let them into the fit, the candidate table
// would move visibly rather than drift by a rounding error.
func assessSkippedLines(t *testing.T, n int) []string {
	t.Helper()
	out := make([]string, 0, n)
	base := time.Unix(1700000900, 0).UTC()
	for i := 0; i < n; i++ {
		score := 0.001
		if i%4 == 3 {
			score = 0.999 // the noise must be able to move `kept` as well as `relocated`
		}
		buf, err := json.Marshal(ShadowEntry{
			TS:        base.Add(time.Duration(i) * time.Second),
			SegmentID: fmt.Sprintf("r-%04d", i),
			Tokens:    40,
			Score:     score,
			Decision:  RetrieveActionSkipped,
			Action:    RetrieveActionSkipped,
			Type:      EntryTypeDecision,
			Kind:      DecisionKindRetrieve,
			Threshold: 0.5,
		})
		if err != nil {
			t.Fatalf("marshal skipped fixture line: %v", err)
		}
		out = append(out, string(buf))
	}
	return out
}

// TestFalseNegativeReadingSaysWhetherItMeasuredAnything is Step 3.4's honesty
// requirement rendered: the rate alone cannot tell a measurement from the
// absence of one, so each of the two ways it cannot be a measurement prints n/a
// WITH its own reason, and — the part a formatter gets wrong — no n/a line may
// carry a '%' sign, because "n/a 0.0%" is precisely the number someone then
// tunes a threshold on.
func TestFalseNegativeReadingSaysWhetherItMeasuredAnything(t *testing.T) {
	// Segments elided at their own 0.35 floor and NO expand/hit line at all: the
	// shadow-mode shape, where the numerator is 0 by construction.
	elidedNoOutcomes := assessWriteLog(t, assessGroup("", "", 0.10, 5, 0))
	// The opposite shape: an outcome ledger exists, but nothing was ever elided
	// (0.35 is not below 0.35), so the FIRST reason must win, not the second.
	nothingElided := assessWriteLog(t, append(
		assessGroup("", "", 0.35, 3, 0), assessGroup("", "", 0.90, 3, 1)...))
	// A real measurement: 4 distinct segments elided at their own threshold, ONE
	// of which the agent demonstrably fetched back (an expand; a hit is a
	// different event and does not enter the numerator).
	var measuredRecs []assessRec
	measuredRecs = append(measuredRecs,
		assessRec{segment: "miss-1", score: 0.10, used: true},
		assessRec{segment: "miss-2", score: 0.12, hit: true},
		assessRec{segment: "miss-3", score: 0.14},
		assessRec{segment: "miss-4", score: 0.16})
	measuredRecs = append(measuredRecs, assessGroup("", "", 0.90, 6, 0)...)
	measured := assessWriteLog(t, measuredRecs)

	tests := []struct {
		name         string
		entries      []ShadowEntry
		wantLine     string
		wantElided   int
		wantOutcomes int
	}{
		{
			name:       "nil entries have no denominator",
			entries:    nil,
			wantLine:   rateLabel + RateNotApplicable + " (" + NARreasonNothingElided + ")",
			wantElided: 0, wantOutcomes: 0,
		},
		{
			name:       "elided segments but no outcome lines",
			entries:    assessEntries(t, elidedNoOutcomes),
			wantLine:   rateLabel + RateNotApplicable + " (" + NARreasonNoOutcomeLines + ")",
			wantElided: 5, wantOutcomes: 0,
		},
		{
			name:       "outcomes but nothing elided at its own threshold",
			entries:    assessEntries(t, nothingElided),
			wantLine:   rateLabel + RateNotApplicable + " (" + NARreasonNothingElided + ")",
			wantElided: 0, wantOutcomes: 1,
		},
		{
			name:       "a measured rate is a percentage",
			entries:    assessEntries(t, measured),
			wantLine:   rateLabel + "25.0%",
			wantElided: 4, wantOutcomes: 2,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := FalseNegativeReadingFromEntries(tc.entries)
			if r.ElidedSegments != tc.wantElided {
				t.Errorf("ElidedSegments = %d, want %d (%+v)", r.ElidedSegments, tc.wantElided, r)
			}
			if r.Outcomes != tc.wantOutcomes {
				t.Errorf("Outcomes = %d, want %d (%+v)", r.Outcomes, tc.wantOutcomes, r)
			}
			// The printed number can never differ from the ledger's own.
			if r.Rate != FalseNegativeRateFromEntries(tc.entries) {
				t.Errorf("Rate = %v, want FalseNegativeRateFromEntries's %v", r.Rate, FalseNegativeRateFromEntries(tc.entries))
			}
			got := r.RateLine()
			if got != tc.wantLine {
				t.Errorf("RateLine() = %q, want %q", got, tc.wantLine)
			}
			if strings.HasPrefix(got, rateLabel+RateNotApplicable) {
				// The whole point: a missing measurement must not look like a
				// zero percentage, not even through a stray format sign.
				if strings.Contains(got, "%") {
					t.Errorf("an n/a RateLine must contain no '%%': %q", got)
				}
				if !strings.Contains(got, "(") || !strings.HasSuffix(got, ")") {
					t.Errorf("an n/a RateLine must carry its reason in parentheses: %q", got)
				}
			} else {
				if !strings.Contains(got, "%") {
					t.Errorf("a measured RateLine must carry a percentage: %q", got)
				}
				if strings.Contains(got, RateNotApplicable) {
					t.Errorf("a measured rate must not print n/a: %q", got)
				}
			}
		})
	}
}

// TestBelowFloorSkippedRecordsNeverReachTheFit is the regression that matters
// most here: a `skipped` retrieval decision is an adjudication of a record that
// never was a relocation prospect, and it carries scores. The exclusion is not
// new code — isAdmitSample (shadow.go) gates the calibration samples and
// isElideDecision gates the replay table — so this test PROVES the gate holds by
// showing that appending a large pile of below-floor noise to a log changes the
// population disclosed, and changes NOTHING the fit or the recommendation is
// built from.
func TestBelowFloorSkippedRecordsNeverReachTheFit(t *testing.T) {
	const noise = 160
	var admit []assessRec
	admit = append(admit, assessSpreadRecs(100)...)

	cleanPath := assessWriteLog(t, admit)
	noisyPath := assessWriteLog(t, admit, assessSkippedLines(t, noise)...)

	clean := mustAssess(t, cleanPath, BackendTypesafe, "shadow")
	noisy := mustAssess(t, noisyPath, BackendTypesafe, "shadow")

	// The fixture must be adversarial rather than decorative: the noise really is
	// in the second log, and it really is disclosed as excluded.
	if clean.Population.Adjudicated != 100 || clean.Population.Fitted != 100 || clean.Population.Skipped != 0 {
		t.Fatalf("clean population = %+v, want 100 adjudicated / 100 fitted / 0 skipped", clean.Population)
	}
	if noisy.Population.Adjudicated != 100+noise || noisy.Population.Skipped != noise {
		t.Fatalf("noisy population = %+v, want %d adjudicated of which %d below-floor skipped",
			noisy.Population, 100+noise, noise)
	}
	if noisy.Population.Share >= clean.Population.Share {
		t.Errorf("the noisy log must disclose a thinner sample: share %v vs clean %v", noisy.Population.Share, clean.Population.Share)
	}
	// …while the fitter was handed exactly the same sample slice either way.
	if noisy.Population.Fitted != clean.Population.Fitted {
		t.Errorf("Fitted = %d on the noisy log, want the clean log's %d — below-floor noise reached the sample set",
			noisy.Population.Fitted, clean.Population.Fitted)
	}

	// THE assertion: the candidate table is identical, row for row.
	if !reflect.DeepEqual(noisy.Candidates, clean.Candidates) {
		t.Errorf("Candidates changed when %d below-floor `skipped` records were appended:\n noisy %+v\n clean %+v",
			noise, noisy.Candidates, clean.Candidates)
	}
	// And so is everything the recommendation says.
	if !reflect.DeepEqual(noisy.Recommendation, clean.Recommendation) {
		t.Errorf("Recommendation changed when %d below-floor `skipped` records were appended:\n noisy %+v\n clean %+v",
			noise, noisy.Recommendation, clean.Recommendation)
	}
	// Guard against the vacuous version of this test: the clean log must have a
	// real replay-table pick for the comparison to mean anything (the noise sits
	// under every candidate threshold, so leaking in would drag every share up
	// and move this pick to a different row).
	if clean.Recommendation.Source != recSourceRelocatedShare || clean.Recommendation.Threshold <= 0 {
		t.Fatalf("clean recommendation = %+v, want a live %q pick to compare against",
			clean.Recommendation, recSourceRelocatedShare)
	}

	// The false-negative ledger is gated by the same predicate, and the noise is
	// written so that leaking in would inflate its denominator by 120 segments.
	cleanRead := FalseNegativeReadingFromEntries(assessEntries(t, cleanPath))
	noisyRead := FalseNegativeReadingFromEntries(assessEntries(t, noisyPath))
	if noisyRead != cleanRead {
		t.Errorf("false-negative reading changed: noisy %+v, clean %+v", noisyRead, cleanRead)
	}
	if cleanRead.ElidedSegments <= 0 || cleanRead.Outcomes != 0 {
		t.Fatalf("clean reading = %+v, want elided segments and no outcome lines (so the noise could only add)", cleanRead)
	}
	assessWellFormedWarnings(t, noisy)
}

// TestAllSkippedLogDisclosesAnEmptyFitAndRecommendsNothing is the log a retrieval
// axis alone produces: nothing but below-floor `skipped` decisions. It adjudicates
// records without ever offering a candidate, so the assessment must report EMPTY
// sufficiency, no fit, the documented reference default, and an n/a population —
// while counting every one of those records as excluded.
func TestAllSkippedLogDisclosesAnEmptyFitAndRecommendsNothing(t *testing.T) {
	const n = 12
	a := mustAssess(t, assessWriteLog(t, nil, assessSkippedLines(t, n)...), BackendTypesafe, "shadow")
	assessWellFormedWarnings(t, a)

	if a.Decisions != 0 {
		t.Errorf("Decisions = %d, want 0: a retrieve decision is not an admit decision", a.Decisions)
	}
	if a.Sufficiency != VerdictEmpty {
		t.Errorf("Sufficiency = %q, want %q", a.Sufficiency, VerdictEmpty)
	}
	if a.FitPossible {
		t.Errorf("FitPossible = true, want false (FitReason %q)", a.FitReason)
	}
	if a.Calibratability != VerdictEmpty {
		t.Errorf("Calibratability = %q, want %q (no samples to fit on at all)", a.Calibratability, VerdictEmpty)
	}
	want := FitPopulation{Adjudicated: n, Fitted: 0, Skipped: n, Injected: 0, Other: 0, Share: 0}
	if a.Population != want {
		t.Errorf("Population = %+v, want %+v", a.Population, want)
	}
	if a.Recommendation.Source != recSourceReference {
		t.Errorf("Recommendation.Source = %q, want %q — no candidate row may compete on skipped noise",
			a.Recommendation.Source, recSourceReference)
	}
	if a.Recommendation.Threshold != DefaultRelocationThreshold {
		t.Errorf("Recommendation.Threshold = %v, want the unchanged reference %v", a.Recommendation.Threshold, DefaultRelocationThreshold)
	}
	if a.Recommendation.Overrides != nil {
		t.Errorf("Recommendation.Overrides = %v, want nil", a.Recommendation.Overrides)
	}
	for _, c := range a.Candidates {
		if c.Kept+c.Relocated != 0 {
			t.Errorf("candidate %+v replayed %d decision(s); the replay table must not see retrieve decisions",
				c, c.Kept+c.Relocated)
		}
	}

	line := a.Population.PopulationLine()
	if !strings.Contains(line, RateNotApplicable) {
		t.Errorf("PopulationLine() = %q, want n/a: nothing was fitted, so there is no percentage to report", line)
	}
	if strings.Contains(line, "%") {
		t.Errorf("PopulationLine() must print no percentage when the numerator is empty: %q", line)
	}
	if !strings.Contains(line, fmt.Sprintf("0 admit decisions of %d adjudicated records", n)) {
		t.Errorf("PopulationLine() = %q, want it to name the empty fit against the %d adjudicated records", line, n)
	}
	if !strings.Contains(line, fmt.Sprintf("%d below-floor `skipped`", n)) {
		t.Errorf("PopulationLine() = %q, want the excluded skipped count (%d)", line, n)
	}
	// The line is the population's own wording, not an assessment-time invention.
	standalone := FitPopulation{Adjudicated: n, Skipped: n}.PopulationLine()
	if a.Population.PopulationLine() != standalone {
		t.Errorf("PopulationLine() = %q, want the same rendering as the standalone population %+v (%q)", a.Population.PopulationLine(), a.Population, standalone)
	}
}

// TestPopulationLineWording pins the sentence that discloses what the fit saw.
// The healthy numbers are the ones measured on a real corpus — 3906 admit
// decisions out of 110646 adjudicated records, 3.5% — so the wording, the
// rounding and the parenthetical are all fixed, not just "contains something".
func TestPopulationLineWording(t *testing.T) {
	// The predecessor's verified corpus numbers: 3906 of 110646 is 3.53%, i.e. a
	// recommendation drawn from 3.5% of the log.
	p := FitPopulation{
		Adjudicated: 110646,
		Fitted:      3906,
		Skipped:     71111,
		Injected:    35600,
		Other:       29,
		Share:       3906.0 / 110646.0,
	}
	line := p.PopulationLine()
	const wantHead = "3906 admit decisions of 110646 adjudicated records (3.5%)"
	if !strings.HasPrefix(line, wantHead) {
		t.Errorf("PopulationLine() = %q, want it to lead with %q", line, wantHead)
	}
	if strings.Contains(line, RateNotApplicable) {
		t.Errorf("a real population has a real percentage; PopulationLine() = %q", line)
	}
	wantTail := fmt.Sprintf("; excluded from the fit: %d below-floor `skipped` and %d `injected` retrieval decisions plus %d other non-candidate lines",
		p.Skipped, p.Injected, p.Other)
	if !strings.Contains(line, wantTail) {
		t.Errorf("PopulationLine() = %q, want it to carry %q", line, wantTail)
	}
	if !strings.Contains(line, "none of them is a relocation prospect") {
		t.Errorf("PopulationLine() = %q, want it to say WHY the excluded lines are excluded", line)
	}
	if strings.ContainsAny(line, "\n\r") {
		t.Errorf("PopulationLine() must be one line: %q", line)
	}

	t.Run("a log with nothing excluded reads 100%", func(t *testing.T) {
		a := mustAssess(t, assessBandLog(t), BackendGateway, "shadow")
		if a.Population.Fitted != 100 || a.Population.Adjudicated != 100 || a.Population.Other != 0 {
			t.Fatalf("population = %+v, want 100 of 100 and nothing excluded", a.Population)
		}
		got := a.Population.PopulationLine()
		if !strings.HasPrefix(got, "100 admit decisions of 100 adjudicated records (100.0%)") {
			t.Errorf("PopulationLine() = %q, want the clean 100/100 head", got)
		}
		if strings.Contains(got, RateNotApplicable) {
			t.Errorf("a fully fitted sample must not read n/a: %q", got)
		}
	})

	t.Run("no adjudicated records at all is n/a without a share", func(t *testing.T) {
		got := FitPopulation{}.PopulationLine()
		if !strings.Contains(got, RateNotApplicable) || strings.Contains(got, "%") {
			t.Errorf("PopulationLine() over an empty population = %q, want n/a and no percentage sign", got)
		}
		if !strings.Contains(got, NARreasonNothingFitted) {
			t.Errorf("PopulationLine() = %q, want the %q reason", got, NARreasonNothingFitted)
		}
		if strings.Contains(got, "excluded from the fit") {
			t.Errorf("an empty log has no exclusions to enumerate: %q", got)
		}
		if strings.Contains(got, "(n/a") {
			t.Errorf("the n/a branch already carries its own parentheses: %q", got)
		}
	})
}
