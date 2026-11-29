package main

// Wire tests pinned against the GOLDEN fixtures — the exact bytes late's
// DecisionClient emits (request_score.json / request_profile.json) and the
// exact answers late must be able to parse back (response_score.json /
// response_profile.json). If late's protocol ever changes, regeneration of
// the goldens (see README) plus these tests fail the pair.

import (
	"encoding/json"
	"math"
	"os"
	"testing"
)

func readGolden(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatalf("read golden %s: %v", name, err)
	}
	return b
}

func TestWire_GoldenScoreRequest(t *testing.T) {
	var req Request
	if err := json.Unmarshal(readGolden(t, "request_score.json"), &req); err != nil {
		t.Fatal(err)
	}
	if req.Model != "jev-latest" || req.State.Task != "Ship the release" {
		t.Errorf("model/task = %q/%q", req.Model, req.State.Task)
	}
	units, err := ResolveUnits(&req)
	if err != nil {
		t.Fatal(err)
	}
	if len(units) != 2 {
		t.Fatalf("units = %d, want 2", len(units))
	}
	u := units[0]
	if u.Key != "seg-1" || u.Dim != "" || u.Q.Type != TypeNoul {
		t.Errorf("unit0 = %+v/%s", u, u.Q.Type)
	}
	if u.Item.Text != "alpha text" {
		t.Errorf("item text = %q, want the state.items pairing", u.Item.Text)
	}
	tr, fa, err := u.Q.NoulCriteria()
	if err != nil || tr == "" || fa == "" {
		t.Errorf("admit criteria unusable: %v", err)
	}
	if got := u.Q.Instructions; len(got) < len("Considering item seg-1 only: ") ||
		got[:len("Considering item seg-1 only: ")] != "Considering item seg-1 only: " {
		t.Errorf("ref prefix missing from instructions: %q…", got[:min(len(got), 80)])
	}
}

func TestWire_GoldenProfileRequest(t *testing.T) {
	var req Request
	if err := json.Unmarshal(readGolden(t, "request_profile.json"), &req); err != nil {
		t.Fatal(err)
	}
	units, err := ResolveUnits(&req)
	if err != nil {
		t.Fatal(err)
	}
	if len(units) != 5 {
		t.Fatalf("units = %d, want the five profiled dimensions", len(units))
	}
	wantDims := map[string]string{"keep": TypeNoul, "injection": TypeNoul, "type": TypeChoice, "role": TypeChoice, "lifetime": TypeChoice}
	for _, u := range units {
		typ, ok := wantDims[u.Dim]
		if !ok {
			t.Errorf("unexpected dim %q", u.Dim)
			continue
		}
		if u.Q.Type != typ {
			t.Errorf("dim %s type = %q, want %q", u.Dim, u.Q.Type, typ)
		}
		if u.Item.Ref != "o:cafe1234" {
			t.Errorf("dim %s resolved to ref %q, want o:cafe1234 (refs contain ':')", u.Dim, u.Item.Ref)
		}
		if typ == TypeChoice {
			opts, err := u.Q.ChoiceOptions()
			if err != nil || len(opts) == 0 {
				t.Errorf("dim %s options: %v", u.Dim, err)
				continue
			}
			for i := 1; i < len(opts); i++ {
				if opts[i-1].Name > opts[i].Name {
					t.Errorf("options not sorted: %v", opts)
					break
				}
			}
		}
	}
	// The type dimension must offer the reference's vocabulary.
	var typeUnit *Unit
	for i := range units {
		if units[i].Dim == "type" {
			typeUnit = &units[i]
		}
	}
	if typeUnit == nil {
		t.Fatal("no type question")
	}
	opts, _ := typeUnit.Q.ChoiceOptions()
	found := false
	for _, o := range opts {
		if o.Name == "test_output" {
			found = true
		}
	}
	if !found {
		t.Errorf("type options missing test_output: %v", opts)
	}
}

func TestWire_GoldenResponsesRoundTrip(t *testing.T) {
	// The golden response bodies must decode as the shim's own answer
	// shapes (late parses the same shapes on its side — profile_client.go
	// parseChoiceAnswer / parseScore are the authority).
	var score struct {
		Answers map[string]NoulAnswer `json:"answers"`
		Usage   Usage                 `json:"usage"`
	}
	if err := json.Unmarshal(readGolden(t, "response_score.json"), &score); err != nil {
		t.Fatal(err)
	}
	if len(score.Answers) != 2 || score.Usage.InputTokens != 120 {
		t.Errorf("score response = %+v", score)
	}
	for k, a := range score.Answers {
		if a.Type != "noul" || a.Noul < 0 || a.Noul > 1 {
			t.Errorf("answer %s = %+v, want noul in [0,1]", k, a)
		}
	}
	// And the shim's marshaling produces exactly that encoding:
	b, err := json.Marshal(NoulAnswer{Type: "noul", Noul: 0.75})
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"type":"noul","noul":0.75}` {
		t.Errorf("noul marshaling = %s", b)
	}
	b, err = json.Marshal(ChoiceAnswer{Type: "choice", Choice: "session"})
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"type":"choice","choice":"session"}` {
		t.Errorf("probs-less choice marshaling = %s (omitempty required)", b)
	}
	var prof struct {
		Answers map[string]struct {
			Type          string             `json:"type"`
			Choice        string             `json:"choice"`
			Noul          *float64           `json:"noul"`
			Probabilities map[string]float64 `json:"probabilities"`
		} `json:"answers"`
	}
	if err := json.Unmarshal(readGolden(t, "response_profile.json"), &prof); err != nil {
		t.Fatal(err)
	}
	if len(prof.Answers) != 5 {
		t.Fatalf("profile response answers = %d, want 5", len(prof.Answers))
	}
	if got := prof.Answers["o:cafe1234:type"].Choice; got != "test_output" {
		t.Errorf("type choice = %q", got)
	}
	if p := prof.Answers["o:cafe1234:lifetime"].Probabilities; p != nil && len(p) != 0 {
		t.Errorf("lifetime probabilities = %v, want absent", p)
	}
	if math.Abs(*prof.Answers["o:cafe1234:keep"].Noul-0.91) > 1e-9 {
		t.Error("keep noul drifted")
	}
}

func TestWire_ResolveUnitsRejections(t *testing.T) {
	cases := map[string]*Request{
		"empty questions": {State: State{Items: []Item{{Ref: "a"}}}},
		"empty items":     {Questions: map[string]Question{"a": {Type: TypeNoul}}},
		"unknown type": {State: State{Items: []Item{{Ref: "a"}}},
			Questions: map[string]Question{"a": {Type: "vibe"}}},
		"unresolvable key": {State: State{Items: []Item{{Ref: "s:1"}}},
			Questions: map[string]Question{"other:keep": {Type: TypeNoul}}},
	}
	for name, req := range cases {
		if _, err := ResolveUnits(req); err == nil {
			t.Errorf("%s accepted, want rejection", name)
		}
	}
}

func TestWire_LongestRefMatch(t *testing.T) {
	items := []Item{{Ref: "o:ab"}, {Ref: "o:ab:keep"}}
	byRef := map[string]*Item{}
	for i := range items {
		byRef[items[i].Ref] = &items[i]
	}
	// An exact ref beats the shorter prefix.
	it, dim := longestItemMatch("o:ab:keep", byRef)
	if it == nil || it.Ref != "o:ab:keep" || dim != "" {
		t.Errorf("exact-match precedence failed: %+v dim=%q", it, dim)
	}
	// With no exact match, the longest prefix wins.
	it, dim = longestItemMatch("o:ab:role", byRef)
	if it == nil || it.Ref != "o:ab" || dim != "role" {
		t.Errorf("prefix match failed: %+v dim=%q", it, dim)
	}
}
