package compaction

// recall() tests (P4): the lexical prefilter (Store.Search), identifier
// parts, the excerpt windower, the card renderer, and the three-stage
// pipeline recall with filters, name relaxation, budgeted truncation,
// touch(hit), staleness notes and the retrieve log lines.

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func TestStoreSearchBM25Lite(t *testing.T) {
	s := NewStore()
	s.PutRecord(Record{ID: "a", Text: "the traceback mentions ValueError in dates.py dates dates", Kind: RecordKindToolOutput})
	s.PutRecord(Record{ID: "b", Text: "unrelated progress output about builds", Kind: RecordKindToolOutput})
	s.PutRecord(Record{ID: "c", Text: "ValueError once", Kind: RecordKindToolOutput})

	got := s.Search("ValueError dates", 0)
	if len(got) != 2 || got[0].ID != "a" || got[1].ID != "c" {
		ids := []string{}
		for _, r := range got {
			ids = append(ids, r.ID)
		}
		t.Fatalf("search order = %v, want [a c] (term overlap and frequency)", ids)
	}
	if s.Search("!!!!", 0) != nil {
		t.Error("a query without word characters must match nothing")
	}
	if s.Search("builds", 1)[0].ID != "b" {
		t.Error("limit=1 must keep the best match")
	}
}

func TestIdentParts(t *testing.T) {
	cases := map[string][]string{
		"HTTPStatus":  {"HTTP", "Status"},
		"parseMonth":  {"parse", "Month"},
		"ABCdef":      {"AB", "Cdef"},
		"month":       {"month"},
		"ABC":         {"ABC"},
		"parse_month": {"parse", "month"},
	}
	for word, want := range cases {
		got := identParts(word)
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("identParts(%q) = %v, want %v", word, got, want)
		}
	}
	terms := recallTerms("the parse_month failure in test_dates.py")
	for _, want := range []string{"parse_month", "parse", "month", "test_dates", "test", "dates", "failure"} {
		if !terms[want] {
			t.Errorf("recallTerms missing %q: %v", want, terms)
		}
	}
}

func TestRecallExcerpt(t *testing.T) {
	text := strings.Repeat("filler line nothing here\n", 30) + "ValueError: bad month in dates.py\n" + strings.Repeat("filler line nothing here\n", 30)
	// Whole text when it fits.
	if out, truncated := recallExcerpt("short body", "body", 100, 6); out != "short body" || truncated {
		t.Error("a fitting text must pass through verbatim")
	}
	out, truncated := recallExcerpt(text, "ValueError dates", 40, 2)
	if !truncated {
		t.Fatal("long text must truncate")
	}
	if !strings.Contains(out, "ValueError: bad month in dates.py") {
		t.Errorf("excerpt must contain the matching line: %q", out)
	}
	if !strings.Contains(out, "... [line ") {
		t.Errorf("excerpt needs gap markers between windows: %q", out)
	}
	if strings.Count(out, "\n") > 20 {
		t.Errorf("excerpt overran the budget: %d lines", strings.Count(out, "\n"))
	}
}

func TestRecallCardText(t *testing.T) {
	rec := &Record{
		ID: "r:1", Text: "body body", Kind: RecordKindToolOutput,
		Origin:  Origin{Source: "tool:Bash"},
		Names:   []string{"src/a.py", "doThing"},
		Profile: &ProfileAgg{Role: "evidence", Type: "error"},
	}
	card := recallCardText(rec, "a.py", 250, "src/a.py was changed after this output")
	if !strings.HasPrefix(card, "[evidence, error] tool:Bash turn 0; mentions src/a.py, doThing; OUT OF DATE: src/a.py was changed after this output\n") {
		t.Errorf("card header = %q", card)
	}
	if !strings.HasSuffix(card, "body body") {
		t.Error("card body missing")
	}
}

// recallFixture builds a pipeline over a fixture decisions server that
// scores cards by record id, plus a store of profiled records.
func recallFixture(t *testing.T, scores map[string]float64) (*Pipeline, *Store) {
	t.Helper()
	d := newDecisionsServer(t, fixedScoresHandler(scores))
	store := NewStore()
	p := NewPipeline(ResolvedBackend{Backend: Backend{Name: "test", URL: d.srv.URL, Model: "jev-latest"}, APIKey: "k"}, "k", nil, PipelineOptions{})
	p.EnableRelocation(store, 0.35)
	return p, store
}

func profileFor(typ, role string) *ProfileAgg {
	return &ProfileAgg{Type: typ, Role: role, TypePresence: map[string]float64{typ: 1}, RolePresence: map[string]float64{role: 1}}
}

func TestPipeline_RecallThreeStage(t *testing.T) {
	long := "traceback header\n" + strings.Repeat("noise line\n", 200) + "ValueError: month out of range in dates.py\n" + strings.Repeat("noise line\n", 200)
	p, store := recallFixture(t, map[string]float64{
		"want": 0.9,
		"eh":   0.2,
	})
	store.PutRecord(Record{ID: "want", Text: long, Kind: RecordKindToolOutput,
		Origin: Origin{Source: "tool:Bash"}, Names: []string{"dates.py", "ValueError"}, Profile: profileFor("error", "evidence")})
	store.PutRecord(Record{ID: "eh", Text: "a build log that mentions dates.py in passing", Kind: RecordKindToolOutput,
		Origin: Origin{Source: "tool:Bash"}, Profile: profileFor("log", "background")})
	store.PutRecord(Record{ID: "frag", Text: "fragment of want", Kind: RecordKindElidedSegment, FullOutputID: "want",
		Origin: Origin{Source: "tool:Bash"}, Profile: profileFor("error", "evidence")})

	hits, err := p.Recall(context.Background(), RecallParams{Query: "the ValueError from the date tests", BudgetTokens: 400})
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if len(hits) != 1 || hits[0].Record.ID != "want" {
		t.Fatalf("hits = %+v, want only 'want' (score >= 0.4; 'eh' below, fragment excluded)", hits)
	}
	if !hits[0].Truncated || !strings.Contains(hits[0].Text, "ValueError: month out of range") {
		t.Errorf("hit text = %q…, want a budgeted excerpt around the match", hits[0].Text[:min(len(hits[0].Text), 120)])
	}
	rec, ok := store.GetRecord("want")
	if !ok || rec.HitCount != 1 {
		t.Errorf("hit_count = %+v, want the touch(hit=True)", rec)
	}
	rendered := RenderHits(hits)
	if !strings.Contains(rendered, "[[record id=want from tool:Bash turn 0; evidence, error; match 0.90") {
		t.Errorf("rendered header = %q", rendered[:min(len(rendered), 160)])
	}
	if !strings.Contains(rendered, "expand id=want for all") {
		t.Error("truncated hits must advertise expand")
	}
}

func TestPipeline_RecallFiltersAndRelaxation(t *testing.T) {
	p, store := recallFixture(t, map[string]float64{"a": 0.8, "b": 0.8})
	store.PutRecord(Record{ID: "a", Text: "log text alpha.txt", Kind: RecordKindToolOutput,
		Origin: Origin{Source: "tool:Bash"}, Names: []string{"alpha.txt"}, Profile: profileFor("log", "navigation")})
	store.PutRecord(Record{ID: "b", Text: "diff text beta.txt", Kind: RecordKindToolOutput,
		Origin: Origin{Source: "tool:apply"}, Names: []string{"beta.txt"}, Profile: profileFor("diff", "change_site")})

	hits, err := p.Recall(context.Background(), RecallParams{Query: "text", Type: "diff"})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Record.ID != "b" {
		t.Fatalf("type filter: %+v, want b", hits)
	}
	hits, err = p.Recall(context.Background(), RecallParams{Query: "text", Source: "tool:Bash"})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Record.ID != "a" {
		t.Fatalf("source filter: %+v, want a", hits)
	}
	// The name filter matches nothing: relax (and SAY so), not empty.
	hits, err = p.Recall(context.Background(), RecallParams{Query: "text", Name: "nonexistent.rs"})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 || !hits[0].Relaxed {
		t.Fatalf("name relaxation: %+v, want both hits relaxed", hits)
	}
	if !strings.Contains(RenderHits(hits), "No stored output mentions that name") {
		t.Error("relaxed rendering must announce the relaxation")
	}
}

func TestPipeline_RecallStalenessAndLogLines(t *testing.T) {
	shadow, err := NewShadowLogAt(t.TempDir() + "/shadow.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	d := newDecisionsServer(t, fixedScoresHandler(map[string]float64{"old": 0.9, "new": 0.5}))
	store := NewStore()
	p := NewPipeline(ResolvedBackend{Backend: Backend{Name: "test", URL: d.srv.URL, Model: "jev-latest"}, APIKey: "k"}, "k", shadow, PipelineOptions{})
	p.EnableRelocation(store, 0.35)
	store.PutRecord(Record{ID: "old", Text: "run output for pytest one", Kind: RecordKindToolOutput,
		Origin: Origin{Source: "tool:Bash", Ref: "call_1"}, Profile: profileFor("test_output", "verification")})

	// call_1 is superseded in the index: the card says OUT OF DATE and the
	// hit carries the reason.
	p.ObserveToolCall("call_1", "bash", `{"command":"python -m pytest -q"}`)
	p.ObserveToolCall("call_2", "bash", `{"command":"python -m pytest -q"}`)

	hits, err := p.Recall(context.Background(), RecallParams{
		Query:    "pytest output",
		Outdated: func(rec *Record) string { return p.SupersedeNote(rec.Origin.Ref) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || !strings.Contains(hits[0].Outdated, "superseded") {
		t.Fatalf("hit = %+v, want the supersede reason", hits[0])
	}
	entries, _, err := shadow.readEntries()
	if err != nil {
		t.Fatal(err)
	}
	var retrieve int
	var sawInjected bool
	for _, e := range entries {
		if e.Kind != DecisionKindRetrieve {
			continue
		}
		retrieve++
		if e.Action == RetrieveActionInjected && e.ItemID == "" && e.SegmentID == "old" {
			sawInjected = true
		}
	}
	if retrieve == 0 || !sawInjected {
		t.Errorf("shadow retrieve log = %d entries, want one injected for 'old' (entries %+v)", retrieve, entries)
	}
}

func TestRecallValidation(t *testing.T) {
	p, _ := recallFixture(t, nil)
	if _, err := p.Recall(context.Background(), RecallParams{Query: "  "}); err == nil {
		t.Error("empty query must error")
	}
	if _, err := p.Recall(context.Background(), RecallParams{Query: "x", K: 11}); err == nil {
		t.Error("k out of range must error")
	}
	if _, err := p.Recall(context.Background(), RecallParams{Query: "x", BudgetTokens: 100}); err == nil {
		t.Error("budget out of range must error")
	}
	// Armed but empty store: the empty line, and no server round trip.
	if line, err := p.RecallForAgent(context.Background(), "anything", "", "", "", ""); err != nil {
		t.Fatalf("RecallForAgent with an empty store: %v", err)
	} else if !strings.Contains(line, "No stored output matched") {
		t.Errorf("empty-store RecallForAgent = %q, want the empty line", line)
	}
}

func TestStalePipelineLexicalRecallAndActionRender(t *testing.T) {
	p := NewStalePipeline(PipelineOptions{})
	store := NewStore()
	p.EnableRelocation(store, 0.35)

	p.ObserveToolCall("edit_42", "write_file", `{"path":"pkg/auth/token.go","content":"func VerifyJWT() bool { return true }"}`)
	store.PutRecord(Record{
		ID:      "r:noise",
		Kind:    RecordKindElidedSegment,
		Text:    "unrelated database migration output",
		Summary: "unrelated",
		Tokens:  10,
	})

	rendered, err := p.RecallForAgent(context.Background(), "VerifyJWT", "", "", "", "")
	if err != nil {
		t.Fatalf("RecallForAgent in stale mode error = %v", err)
	}
	if !strings.Contains(rendered, "your own edit") || !strings.Contains(rendered, "VerifyJWT") {
		t.Errorf("expected action edit hit in stale RecallForAgent, got:\n%s", rendered)
	}

	hits, err := p.ProactiveRecall(context.Background(), "Please check VerifyJWT again", store)
	if err != nil {
		t.Fatalf("ProactiveRecall error = %v", err)
	}
	block := ProactiveRecallBlock(hits)
	if !strings.Contains(block, `<recalled note="verbatim from earlier in this session, found for this message">`) || !strings.Contains(block, "VerifyJWT") {
		t.Errorf("unexpected ProactiveRecallBlock:\n%s", block)
	}
}
