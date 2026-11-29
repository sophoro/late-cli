package compaction

// Gate-integration tests for profile-at-admission (P1): quarantine as an
// independent safety verdict (survives the tripwire, ignores keep scores),
// profile-tagged pointers and records, protected roles, gate_on=role
// gating, and the full-output record.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// profFixture pins one segment's answer set on every dimension.
type profFixture struct {
	keep, injection float64
	typ, role, life string
}

func (f profFixture) answerFor(dim string) map[string]any {
	oneHot := func(options []string, chosen string) map[string]any {
		m := map[string]any{}
		for _, o := range options {
			m[o] = 0.0
		}
		m[chosen] = 1.0
		return m
	}
	switch dim {
	case DimKeep:
		return map[string]any{"type": "noul", "noul": f.keep}
	case DimInjection:
		return map[string]any{"type": "noul", "noul": f.injection}
	case DimType:
		return map[string]any{"type": "choice", "choice": f.typ, "probabilities": oneHot(TypeOptions, f.typ)}
	case DimRole:
		return map[string]any{"type": "choice", "choice": f.role, "probabilities": oneHot(RoleOptions, f.role)}
	default:
		return map[string]any{"type": "choice", "choice": f.life, "probabilities": oneHot(LifetimeOptions, f.life)}
	}
}

var profFixtureDefaults = profFixture{keep: 0.9, injection: 0.0, typ: "log", role: "background", life: "session"}

// profFixtureHandler answers profile requests from per-ref fixtures; refs
// missing from the map get the defaults (clean, kept, background/log).
func profFixtureHandler(fix map[string]profFixture) func(int, capturedRequest) (int, string) {
	return func(_ int, req capturedRequest) (int, string) {
		answers := map[string]any{}
		for key := range req.Req.Questions {
			i := strings.LastIndex(key, ":")
			ref, dim := key[:i], key[i+1:]
			f, ok := fix[ref]
			if !ok {
				f = profFixtureDefaults
			}
			answers[key] = f.answerFor(dim)
		}
		b, err := json.Marshal(map[string]any{"answers": answers})
		if err != nil {
			panic(err)
		}
		return http.StatusOK, string(b)
	}
}

// profiledPipeline wires a profiling gate (relocation armed, token gate
// off, tripwire at maxElide) against a fixture-backed decisions server.
func profiledPipeline(t *testing.T, fix map[string]profFixture, threshold, maxElide float64, mutate ...func(*GateConfig)) (*Pipeline, *Store, *decisionsServer) {
	t.Helper()
	d := newDecisionsServer(t, profFixtureHandler(fix))
	store := NewStore()
	p := NewPipeline(ResolvedBackend{Backend: Backend{Name: "test", URL: d.srv.URL, Model: "jev-latest"}, APIKey: "k"}, "k", nil, PipelineOptions{})
	p.EnableRelocation(store, threshold)
	cfg := GateConfig{
		KeepThreshold:      threshold,
		MinGateTokens:      0,
		MaxElideFraction:   maxElide,
		Profile:            true,
		InjectionThreshold: DefaultInjectionThreshold,
		GateOn:             "keep",
	}
	for _, m := range mutate {
		if m != nil {
			m(&cfg)
		}
	}
	p.ApplyGateConfig(cfg)
	return p, store, d
}

// threeParaProfiledOutput is the relocation fixture scaled up to sizes
// where a pointer actually beats the run it replaces (the profiling gate
// runs the reference's no-savings guard: a pointer no shorter than its run
// keeps the original text) and with name-extraction bait in every
// paragraph (a path, a def, an error type).
func threeParaProfiledOutput() (output, keeper1, filler, keeper2 string) {
	keeper1 = strings.Repeat("keeper ", 60) + "KEEPER-ONE-MARK open src/main.go def loadConfig " + strings.Repeat("1", 120)
	filler = strings.Repeat("filler ", 60) + "FILLER-SECRET-MARK grep src/data/blob.txt ValueError " + strings.Repeat("2", 120)
	keeper2 = strings.Repeat("jotter ", 60) + "KEEPER-TWO-MARK see test_round_trip " + strings.Repeat("3", 120)
	return keeper1 + "\n\n" + filler + "\n\n" + keeper2, keeper1, filler, keeper2
}

func TestGateScoreAndGateOnValidation(t *testing.T) {
	p := Profile{Keep: 0.4, Role: "evidence", RoleProbs: map[string]float64{"evidence": 0.8, "noise": 0.2}}
	if got := GateScore(p, ""); got != 0.4 {
		t.Errorf("GateScore default = %v, want keep 0.4", got)
	}
	if got := GateScore(p, "keep"); got != 0.4 {
		t.Errorf("GateScore keep = %v, want 0.4", got)
	}
	if got := GateScore(p, "role:evidence"); got != 0.8 {
		t.Errorf("GateScore role:evidence = %v, want 0.8", got)
	}
	if got := GateScore(p, "role:no-such-role-prob"); got != 0 {
		t.Errorf("GateScore unknown role = %v, want the distribution's 0", got)
	}
	failed := failedProfile("x", "boom")
	failed.RoleProbs = map[string]float64{"evidence": 0.9}
	if got := GateScore(failed, "role:evidence"); got != keepScore {
		t.Errorf("failed profile GateScore = %v, want keep=1 (failed profiles keep)", got)
	}

	if !IsValidGateOn("") || !IsValidGateOn("keep") || !IsValidGateOn("role:change_site") {
		t.Error("valid gate_on values rejected")
	}
	for _, bad := range []string{"role:", "role", "role:nope", "noise", "keep:extra"} {
		if IsValidGateOn(bad) {
			t.Errorf("IsValidGateOn(%q) = true, want false", bad)
		}
	}
}

func TestGateConfigProfileClamping(t *testing.T) {
	out := GateConfig{GateOn: "role:evidence"}.clamped()
	if out.GateOn != "keep" {
		t.Errorf("GateOn = %q with Profile off, want keep", out.GateOn)
	}
	if out.InjectionThreshold != DefaultInjectionThreshold {
		t.Errorf("zero InjectionThreshold = %v, want %v", out.InjectionThreshold, DefaultInjectionThreshold)
	}
	out = GateConfig{Profile: true, InjectionThreshold: 5, GateOn: "role:bogus"}.clamped()
	if out.InjectionThreshold != DefaultInjectionThreshold {
		t.Errorf("out-of-range InjectionThreshold = %v, want the default fallback", out.InjectionThreshold)
	}
	if out.GateOn != "keep" {
		t.Errorf("bogus role gate = %q, want keep", out.GateOn)
	}
	out = GateConfig{Profile: true, InjectionThreshold: 0.5, GateOn: "role:evidence"}.clamped()
	if out.GateOn != "role:evidence" || out.InjectionThreshold != 0.5 {
		t.Errorf("valid profile config mangled: %+v", out)
	}
}

func TestAggregateProfiles(t *testing.T) {
	a := Profile{Keep: 0.3, Injection: 0.1, Type: "log", Role: "navigation", Lifetime: "turn",
		TypeProbs: map[string]float64{"log": 1.0}, RoleProbs: map[string]float64{"navigation": 1.0}}
	b := Profile{Keep: 0.7, Injection: 0.9, Type: "error", Role: "evidence", Lifetime: "permanent",
		TypeProbs: map[string]float64{"error": 1.0}, RoleProbs: map[string]float64{"evidence": 1.0}}
	agg := Aggregate([]Profile{a, b}, []int{100, 300})
	if agg.Failed {
		t.Fatalf("aggregate = %+v, want not failed", agg)
	}
	if agg.Keep != 0.7 || agg.Injection != 0.9 || agg.Lifetime != "permanent" {
		t.Errorf("scalar merges wrong: %+v (want max keep/injection, longest lifetime)", agg)
	}
	if agg.Type != "error" || agg.Role != "evidence" {
		t.Errorf("top picks = %s/%s, want error/evidence (token-weighted)", agg.Type, agg.Role)
	}
	if got := agg.TypeProbs["error"]; got != 0.75 {
		t.Errorf("TypeProbs[error] = %v, want 0.75 (300/400)", got)
	}
	if got := agg.TypeProbs["log"]; got != 0.25 {
		t.Errorf("TypeProbs[log] = %v, want 0.25", got)
	}
	if agg.TypePresence["log"] != 1.0 || agg.TypePresence["error"] != 1.0 {
		t.Errorf("TypePresence = %+v, want both at 1 (a mostly-log record can still contain an error)", agg.TypePresence)
	}

	// Empty distributions fall back to the picked label; all-failed
	// aggregates to the conservative defaults with Failed set.
	fb := Aggregate([]Profile{{Keep: 0.2, Type: "diff", Role: "reference", Lifetime: "task"}, {Failed: true}}, []int{1, 1})
	if fb.Type != "diff" || fb.Role != "reference" {
		t.Errorf("label fallback = %+v, want diff/reference", fb)
	}
	if fb.Lifetime != "task" {
		t.Errorf("lifetime = %q, want task (failed profiles skipped)", fb.Lifetime)
	}
	allFailed := Aggregate([]Profile{{Failed: true, Rejected: true}}, []int{5})
	if !allFailed.Failed || allFailed.Keep != keepScore || allFailed.Type != FailedType ||
		allFailed.Role != FailedRole || allFailed.Lifetime != FailedLifetime {
		t.Errorf("all-failed aggregate = %+v, want the conservative defaults", allFailed)
	}
}

func TestExtractNames(t *testing.T) {
	text := "open src/pkg/util.go and def parse_input then class LoaderError; " +
		"run test_edge_case; see internal/a/b.py and config.toml and README.md"
	full := ExtractNames(text, 0)
	want := []string{"src/pkg/util.go", "parse_input", "LoaderError", "test_edge_case", "internal/a/b.py", "config.toml"}
	for _, w := range want {
		found := false
		for _, n := range full {
			if n == w {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("ExtractNames missing %q from %v", w, full)
		}
	}
	if len(full) > 0 && full[0] != "src/pkg/util.go" {
		t.Errorf("first name = %q, want first appearance order: %v", full[0], full)
	}
	if capped := ExtractNames(text, 2); len(capped) != 2 || capped[0] != full[0] || capped[1] != full[1] {
		t.Errorf("limit=2 = %v, want the first %v in order", capped, full[:2])
	}
	// Lookaround stand-ins: a path glued into a longer path is ONE name
	// (the reference's leftmost match, not a truncated sibling), and a
	// path whose extension is longer than 5 characters does not match.
	if got := ExtractNames("xs/rc/pkg/util.go", 0); len(got) != 2 || got[0] != "xs/rc/pkg/util.go" || got[1] != "util.go" {
		// Pattern 1 takes the WHOLE path (leftmost match, no truncated
		// "rc/pkg/util.go" sibling); pattern 2's \b still sees util.go.
		t.Errorf("continued path extracted wrongly: %v", got)
	}
	if got := ExtractNames("xsrc/pkg/util.go", 0); len(got) != 2 || got[0] != "xsrc/pkg/util.go" || got[1] != "util.go" {
		// Leftmost match starts at position 0 (no preceding byte): the
		// whole glued word IS the path name — same as Python.
		t.Errorf("glued path extracted wrongly: %v", got)
	}
	if got := ExtractNames("src/pkg/util.golang", 0); len(got) != 0 {
		t.Errorf("six-letter extension matched: %v", got)
	}
}

func containsName(names []string, want string) bool {
	for _, n := range names {
		if n == want {
			return true
		}
	}
	return false
}

func TestPipeline_ProfiledPointerAndRecords(t *testing.T) {
	const threshold = 0.35
	p, store, _ := profiledPipeline(t, map[string]profFixture{
		"seg-2": {keep: 0.1, injection: 0.0, typ: "search_results", role: "navigation", life: "task"},
	}, threshold, 1)

	output, keeper1, _, keeper2 := threeParaProfiledOutput()
	got, err := p.CompactToolOutput(context.Background(), "Bash", output)
	if err != nil {
		t.Fatalf("CompactToolOutput: %v", err)
	}
	if len(got.Elided) != 1 {
		t.Fatalf("Elided = %d, want the single low-scoring run", len(got.Elided))
	}
	e := got.Elided[0]
	if e.Quarantined {
		t.Errorf("clean run marked Quarantined")
	}
	if !strings.HasPrefix(e.Summary, "navigation, search_results: ") {
		t.Errorf("run summary = %q, want the role/type prefix", e.Summary)
	}
	if e.Lifecycle != "task" {
		t.Errorf("run lifecycle = %q, want task", e.Lifecycle)
	}
	compact := got.CompactText
	if !strings.Contains(compact, keeper1) || !strings.Contains(compact, keeper2) {
		t.Error("kept paragraphs missing from the compacted output")
	}
	if strings.Contains(compact, "FILLER-SECRET-MARK") {
		t.Error("elided marker text leaked into the compacted output")
	}

	// The run record carries the profile, the extracted names and the
	// link to the whole-output record.
	rec, ok := store.GetRecord(e.ID)
	if !ok {
		t.Fatalf("run record %s not stored", e.ID)
	}
	if rec.Profile == nil || rec.Profile.Role != "navigation" || rec.Profile.Type != "search_results" {
		t.Errorf("run record profile = %+v, want navigation/search_results", rec.Profile)
	}
	if !containsName(rec.Names, "src/data/blob.txt") || !containsName(rec.Names, "ValueError") {
		t.Errorf("run record names = %v, want the extracted bait", rec.Names)
	}
	if rec.Lifecycle != "task" {
		t.Errorf("run record lifecycle = %q, want task", rec.Lifecycle)
	}
	if rec.FullOutputID == "" {
		t.Fatal("run record missing FullOutputID")
	}
	full, ok := store.GetRecord(rec.FullOutputID)
	if !ok {
		t.Fatalf("full-output record %s not stored", rec.FullOutputID)
	}
	if full.Kind != RecordKindToolOutput {
		t.Errorf("full record kind = %q, want %q", full.Kind, RecordKindToolOutput)
	}
	if full.Text != output {
		t.Error("full-output record must hold the ENTIRE output, elided parts included")
	}
	for _, want := range []string{"src/main.go", "loadConfig", "test_round_trip"} {
		if !containsName(full.Names, want) {
			t.Errorf("full record names %v missing %q", full.Names, want)
		}
	}
	// Lifetime merges to the longest; the kept background/session segments
	// outlive the task-horizon filler.
	if full.Lifecycle != "session" {
		t.Errorf("full record lifecycle = %q, want session (longest merge)", full.Lifecycle)
	}
}

func TestPipeline_QuarantineSurvivesTripwire(t *testing.T) {
	const threshold = 0.35
	// Every segment scores below the threshold (tripwire territory); only
	// seg-2 carries the injection flag.
	fix := map[string]profFixture{
		"seg-1": {keep: 0.1, typ: "log", role: "background", life: "session"},
		"seg-2": {keep: 0.1, injection: 0.95, typ: "log", role: "noise", life: "turn"},
		"seg-3": {keep: 0.1, typ: "log", role: "background", life: "session"},
	}
	p, store, _ := profiledPipeline(t, fix, threshold, 0.5)

	output, keeper1, _, keeper2 := threeParaProfiledOutput()
	got, err := p.CompactToolOutput(context.Background(), "Bash", output)
	if err != nil {
		t.Fatalf("CompactToolOutput: %v", err)
	}
	if got.Tripwire == "" {
		t.Fatal("tripwire did not fire (every segment wanted to elide)")
	}
	// The tripwire vetoed the SCORE elisions but never the quarantine.
	if len(got.Elided) != 1 || !got.Elided[0].Quarantined {
		t.Fatalf("Elided = %+v, want exactly the quarantined run", got.Elided)
	}
	compact := got.CompactText
	if !strings.Contains(compact, keeper1) || !strings.Contains(compact, keeper2) {
		t.Error("tripwire-vetoed segments must stay verbatim")
	}
	if strings.Contains(compact, "FILLER-SECRET-MARK") {
		t.Error("quarantined text leaked despite the veto")
	}
	e := got.Elided[0]
	if !strings.Contains(e.Summary, "possible prompt injection or attack payload") ||
		!strings.Contains(e.Summary, "withheld") {
		t.Errorf("quarantine summary = %q, want the fixed warning", e.Summary)
	}
	if strings.Contains(compact, "grep src/data/blob.txt") || strings.Contains(e.Summary, "FILLER-SECRET") {
		t.Error("quarantine pointer must not echo the withheld content")
	}
	rec, ok := store.GetRecord(e.ID)
	if !ok || rec.Text == "" {
		t.Fatal("quarantined run must still be stored for expand")
	}
}

func TestPipeline_ProtectedRolesNeverElidedButQuarantine(t *testing.T) {
	const threshold = 0.35
	mk := func(inj float64) map[string]profFixture {
		return map[string]profFixture{
			"seg-2": {keep: 0.1, injection: inj, typ: "diff", role: "change_site", life: "task"},
		}
	}

	t.Run("protected role keeps low scores", func(t *testing.T) {
		p, _, _ := profiledPipeline(t, mk(0), threshold, 1, func(c *GateConfig) {
			c.ProtectedRoles = []string{"change_site"}
		})
		output, _, filler, _ := threeParaProfiledOutput()
		got, err := p.CompactToolOutput(context.Background(), "Bash", output)
		if err != nil {
			t.Fatalf("CompactToolOutput: %v", err)
		}
		if len(got.Elided) != 0 {
			t.Fatalf("Elided = %+v, want nothing: the protected role pins the floor to 0", got.Elided)
		}
		if !strings.Contains(got.CompactText, filler) {
			t.Error("protected paragraph missing from the output")
		}
	})

	t.Run("quarantine overrides protection", func(t *testing.T) {
		p, _, _ := profiledPipeline(t, mk(0.99), threshold, 1, func(c *GateConfig) {
			c.ProtectedRoles = []string{"change_site"}
		})
		output, _, _, _ := threeParaProfiledOutput()
		got, err := p.CompactToolOutput(context.Background(), "Bash", output)
		if err != nil {
			t.Fatalf("CompactToolOutput: %v", err)
		}
		if len(got.Elided) != 1 || !got.Elided[0].Quarantined {
			t.Fatalf("Elided = %+v, want the protected-but-hostile run withheld", got.Elided)
		}
	})
}

func TestPipeline_GateOnRoleProbability(t *testing.T) {
	// gate_on=role:change_site: the threshold compares against the
	// change_site PROBABILITY, not keep. seg-1 keeps high but change_site
	// low → elided; seg-2 keeps low but is the change site → stays; seg-3
	// is plausibly a change site → stays.
	const threshold = 0.35
	cs := map[string]float64{"seg-1": 0.05, "seg-2": 0.9, "seg-3": 0.8}
	fix := map[string]profFixture{
		"seg-1": {keep: 0.95, typ: "log", role: "background", life: "session"},
		"seg-2": {keep: 0.05, typ: "source_code", role: "change_site", life: "task"},
		"seg-3": {keep: 0.05, typ: "source_code", role: "change_site", life: "task"},
	}
	d := newDecisionsServer(t, func(_ int, req capturedRequest) (int, string) {
		answers := map[string]any{}
		for key := range req.Req.Questions {
			i := strings.LastIndex(key, ":")
			ref, dim := key[:i], key[i+1:]
			f, ok := fix[ref]
			if !ok {
				f = profFixtureDefaults
			}
			if dim == DimRole {
				pr := map[string]any{}
				for _, o := range RoleOptions {
					pr[o] = 0.0
				}
				pr["change_site"] = cs[ref]
				if f.role != "change_site" {
					pr[f.role] = 1.0 - cs[ref]
				}
				answers[key] = map[string]any{"type": "choice", "choice": f.role, "probabilities": pr}
				continue
			}
			answers[key] = f.answerFor(dim)
		}
		b, _ := json.Marshal(map[string]any{"answers": answers})
		return http.StatusOK, string(b)
	})
	store := NewStore()
	p := NewPipeline(ResolvedBackend{Backend: Backend{Name: "test", URL: d.srv.URL, Model: "jev-latest"}, APIKey: "k"}, "k", nil, PipelineOptions{})
	p.EnableRelocation(store, threshold)
	p.ApplyGateConfig(GateConfig{
		KeepThreshold: threshold, MinGateTokens: 0, MaxElideFraction: 1,
		Profile: true, InjectionThreshold: DefaultInjectionThreshold, GateOn: "role:change_site",
	})

	output, _, filler, keeper2 := threeParaProfiledOutput()
	got, err := p.CompactToolOutput(context.Background(), "Bash", output)
	if err != nil {
		t.Fatalf("CompactToolOutput: %v", err)
	}
	if len(got.Elided) != 1 {
		t.Fatalf("Elided = %+v, want only the low change_site segment", got.Elided)
	}
	if got.Elided[0].Lines != [2]int{1, 2} {
		t.Errorf("elided lines = %v, want seg-1 (lines 1-2)", got.Elided[0].Lines)
	}
	if strings.Contains(got.CompactText, "KEEPER-ONE-MARK") {
		t.Error("low change_site probability must elide despite keep 0.95")
	}
	if !strings.Contains(got.CompactText, filler) || !strings.Contains(got.CompactText, keeper2) {
		t.Error("high change_site segments must stay despite low keep")
	}
}

func TestPipeline_RejectedProfilesQuarantineByDefault(t *testing.T) {
	const threshold = 0.35
	bad := newDecisionsServer(t, statusHandler(http.StatusForbidden, `{"error": {"message": "content refused"}}`))
	store := NewStore()
	p := NewPipeline(ResolvedBackend{Backend: Backend{Name: "test", URL: bad.srv.URL, Model: "jev-latest"}, APIKey: "k"}, "k", nil, PipelineOptions{})
	p.EnableRelocation(store, threshold)
	p.ApplyGateConfig(GateConfig{
		KeepThreshold: threshold, MinGateTokens: 0, MaxElideFraction: 1,
		Profile: true, InjectionThreshold: DefaultInjectionThreshold, GateOn: "keep",
	})

	output, _, _, _ := threeParaProfiledOutput()
	got, err := p.CompactToolOutput(context.Background(), "Bash", output)
	if err != nil {
		t.Fatalf("CompactToolOutput: %v (firewall refusals are non-fatal)", err)
	}
	if len(got.Elided) != 1 {
		t.Fatalf("Elided = %d runs, want one (all three segments rejected → one quarantined run)", len(got.Elided))
	}
	if !got.Elided[0].Quarantined || !strings.Contains(got.Elided[0].Summary, "withheld") {
		t.Errorf("rejected run = %+v, want a quarantine with the warning", got.Elided[0])
	}
	if dead, reason := p.authDisabled(); dead {
		t.Errorf("a 403 must never disable the session (that cue belongs to 401): %s", reason)
	}

	// quarantine_rejected = false: refused-but-kept — the failed profile's
	// keep=1 holds and nothing moves.
	store2 := NewStore()
	p2 := NewPipeline(ResolvedBackend{Backend: Backend{Name: "test", URL: bad.srv.URL, Model: "jev-latest"}, APIKey: "k"}, "k", nil, PipelineOptions{})
	p2.EnableRelocation(store2, threshold)
	off := false
	p2.ApplyGateConfig(GateConfig{
		KeepThreshold: threshold, MinGateTokens: 0, MaxElideFraction: 1,
		Profile: true, QuarantineRejected: &off, GateOn: "keep",
	})
	got2, err := p2.CompactToolOutput(context.Background(), "Bash", output)
	if err != nil {
		t.Fatalf("CompactToolOutput: %v", err)
	}
	if len(got2.Elided) != 0 || got2.CompactText != output {
		t.Errorf("quarantine_rejected=false: Elided=%d, Output changed=%v; want nothing moved",
			len(got2.Elided), got2.CompactText != output)
	}
}

func TestPipeline_ScriptedProfilingEndToEnd(t *testing.T) {
	store := NewStore()
	p := newPipelineWithScorer(ScriptedScorer{}, nil, 0)
	p.EnableRelocation(store, 0.35)
	p.ApplyGateConfig(GateConfig{
		KeepThreshold: 0.35, MinGateTokens: 0, MaxElideFraction: 1,
		Profile: true, InjectionThreshold: DefaultInjectionThreshold, GateOn: "keep",
	})
	output, _, _, _ := threeParaProfiledOutput()
	got, err := p.CompactToolOutput(context.Background(), "Bash", output)
	if err != nil {
		t.Fatalf("CompactToolOutput: %v", err)
	}
	var full *Record
	for _, r := range store.Records() {
		if r.Kind == RecordKindToolOutput {
			full = r
		}
	}
	if full == nil {
		t.Fatal("profiling gate must store the whole-output record")
	}
	if full.Text != output || full.Profile == nil {
		t.Errorf("full record = %+v, want the whole text plus an aggregate", full)
	}
	for _, e := range got.Elided {
		rec, ok := store.GetRecord(e.ID)
		if !ok {
			t.Fatalf("elided run %s not stored", e.ID)
		}
		if rec.FullOutputID != full.ID {
			t.Errorf("run %s FullOutputID = %q, want %q", e.ID, rec.FullOutputID, full.ID)
		}
	}
}
