package compaction

// Supersession tests — the port of the reference's tests/test_supersede.py,
// plus late-side checks (registry tool names, turn-0 note wording).

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func kindKeys(tool string, args map[string]any, cwd string) map[string]bool {
	out := map[string]bool{}
	for _, p := range Footprints(tool, args, cwd) {
		out[p.Kind] = true
	}
	return out
}

func TestSupersedeFootprints(t *testing.T) {
	fp := Footprints("read_file", map[string]any{"path": "/testbed/a.py", "offset": float64(10), "limit": float64(20)}, "/testbed")
	if len(fp) != 1 || fp[0].Kind != FootprintView || fp[0].Key != "/testbed/a.py" ||
		fp[0].Span == nil || fp[0].Span[0] != 10 || fp[0].Span[1] != 29 {
		t.Errorf("read_file footprint = %+v, want view /testbed/a.py (10,29)", fp)
	}

	hasView := func(command, wantKey string, lo, hi float64) {
		t.Helper()
		for _, p := range Footprints("bash", map[string]any{"command": command}, "/testbed") {
			if p.Kind == FootprintView && p.Key == wantKey && p.Span != nil && p.Span[0] == lo &&
				(p.Span[1] == hi || (math.IsInf(hi, 1) && math.IsInf(p.Span[1], 1))) {
				return
			}
		}
		t.Errorf("bash %q: no view of %s (%v,%v)", command, wantKey, lo, hi)
	}
	hasView("sed -n '5,9p' a.py", "/testbed/a.py", 5, 9)
	hasView("cd /testbed/pkg && cat a.py", "/testbed/pkg/a.py", 1, math.Inf(1))
	hasView("head -n 40 a.py", "/testbed/a.py", 1, 40)

	w := Footprints("target_edit", map[string]any{"path": "/testbed/a.py"}, "/testbed")
	if len(w) != 1 || w[0].Kind != FootprintWrite || w[0].Key != "/testbed/a.py" {
		t.Errorf("target_edit footprint = %+v, want write /testbed/a.py", w)
	}

	writes := map[string]bool{}
	for _, p := range Footprints("bash", map[string]any{"command": "sed -i 's/a/b/' a.py b.py && echo hi > out.txt 2>&1"}, "/testbed") {
		if p.Kind == FootprintWrite {
			writes[p.Key] = true
		}
	}
	want := map[string]bool{"/testbed/a.py": true, "/testbed/b.py": true, "/testbed/out.txt": true}
	if len(writes) != len(want) {
		for k := range want {
			if !writes[k] {
				t.Errorf("sed -i writes missing %s: %v", k, writes)
			}
		}
		if len(writes) != len(want) {
			t.Errorf("sed -i writes = %v, want %v", writes, want)
		}
	}

	if k := kindKeys("bash", map[string]any{"command": "git stash"}, "/testbed"); !k[FootprintWrite] {
		t.Error("git stash must write (ANY_FILE)")
	}
	found := false
	for _, p := range Footprints("bash", map[string]any{"command": "git stash"}, "/testbed") {
		if p.Kind == FootprintWrite && p.Key == AnyFile {
			found = true
		}
	}
	if !found {
		t.Error("git stash must write ANY_FILE")
	}
	if k := kindKeys("bash", map[string]any{"command": "git show X | git apply --check"}, "/testbed"); k[FootprintWrite] {
		t.Error("a dry-run apply must not write")
	}
	if k := kindKeys("bash", map[string]any{"command": "cat a.py | grep def"}, "/testbed"); k[FootprintView] {
		t.Error("a pipeline is not a plain view")
	}
	heredoc := kindKeys("bash", map[string]any{"command": "python - <<'EOF'\nprint('>' * 3) > 'x'\nEOF"}, "/testbed")
	if len(heredoc) != 1 || !heredoc[FootprintRun] {
		t.Errorf("heredoc footprints = %v, want only run", heredoc)
	}
	k1 := Footprints("grep", map[string]any{"pattern": "def f"}, "/testbed")
	k2 := Footprints("grep", map[string]any{"pattern": "def f"}, "/testbed")
	if k1[0].Key != k2[0].Key {
		t.Errorf("search key unstable: %q vs %q", k1[0].Key, k2[0].Key)
	}
}

func TestSupersedeRerunOrCoveringView(t *testing.T) {
	x := NewSupersessionIndex("/testbed")
	x.Observe("t1", "bash", map[string]any{"command": "python -m pytest tests/test_a.py -q"}, 1)
	x.Observe("r1", "read_file", map[string]any{"path": "/testbed/a.py", "offset": float64(100), "limit": float64(50)}, 2)
	x.Observe("r2", "read_file", map[string]any{"path": "/testbed/a.py", "offset": float64(120), "limit": float64(10)}, 3)
	if s := x.Status("r1", ""); s != nil {
		t.Errorf("a narrower view must not replace a wider one: %+v", s)
	}
	made := x.Observe("r3", "bash", map[string]any{"command": "cat a.py"}, 4)
	got := map[string]bool{}
	for _, r := range made {
		got[r.Older+"/"+r.Kind] = true
	}
	if !got["r1/superseded"] || !got["r2/superseded"] || len(got) != 2 {
		t.Errorf("cat a.py supersede set = %v, want r1+r2 superseded", got)
	}
	made = x.Observe("t2", "bash", map[string]any{"command": "cd /testbed &&  python -m pytest tests/test_a.py -q"}, 5)
	if len(made) != 1 || made[0].Older != "t1" || made[0].Newer != "t2" || made[0].Kind != "superseded" {
		t.Errorf("rerun (cd-prefixed) supersede = %+v, want t1->t2 superseded", made)
	}
}

func TestSupersedeWritesStaleViews(t *testing.T) {
	x := NewSupersessionIndex("/testbed")
	x.Observe("r1", "read_file", map[string]any{"path": "/testbed/a.py"}, 1)
	x.Observe("r2", "read_file", map[string]any{"path": "/testbed/b.py"}, 1)
	x.Observe("g1", "grep", map[string]any{"pattern": "parse"}, 1)
	made := x.Observe("e1", "target_edit", map[string]any{"path": "/testbed/a.py"}, 2)
	if len(made) != 1 || made[0].Older != "r1" || made[0].Kind != "stale" {
		t.Fatalf("edit stale set = %+v, want only r1 stale", made)
	}
	note := NoteFor(x.Status("r1", ""))
	if !strings.Contains(note, "out of date") {
		t.Errorf("stale note = %q, want the out-of-date wording", note)
	}
	// Reading it again after the edit supersedes the stale copy, and that
	// is what status shows.
	x.Observe("r3", "read_file", map[string]any{"path": "/testbed/a.py"}, 3)
	if s := x.Status("r1", ""); s == nil || s.Kind != "superseded" {
		t.Errorf("status(r1) = %+v, want superseded beats stale", s)
	}
	if s := x.Status("r3", ""); s != nil {
		t.Errorf("status(r3) = %+v, want fresh", s)
	}
	// git stash may have changed every file.
	made = x.Observe("s", "bash", map[string]any{"command": "git stash"}, 4)
	older := map[string]bool{}
	for _, r := range made {
		older[r.Older] = true
	}
	if !older["r2"] || !older["r3"] || len(older) != 2 {
		t.Errorf("git stash staleness = %v, want r2+r3", older)
	}
}

func TestSupersedeRelationsRoundTrip(t *testing.T) {
	x := NewSupersessionIndex("")
	x.Observe("a", "bash", map[string]any{"command": "ls"}, 1)
	x.Observe("b", "bash", map[string]any{"command": "ls"}, 2)
	var saved []Relation
	for _, rs := range x.Relations() {
		saved = append(saved, rs...)
	}
	b, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	var loaded []Relation
	if err := json.Unmarshal(b, &loaded); err != nil {
		t.Fatal(err)
	}
	y := NewSupersessionIndex("")
	y.Load(loaded)
	got, want := y.Status("a", ""), x.Status("a", "")
	if got == nil || want == nil || *got != *want {
		t.Errorf("restored status(a) = %+v, want %+v", got, want)
	}
}

func TestSupersedeNarrowerViewsTogether(t *testing.T) {
	x := NewSupersessionIndex("/testbed")
	x.Observe("r1", "read_file", map[string]any{"path": "/testbed/a.py", "offset": float64(100), "limit": float64(50)}, 1)
	x.Observe("s1", "bash", map[string]any{"command": "sed -n '90,130p' a.py"}, 2)
	if s := x.Status("r1", ""); s != nil {
		t.Errorf("partial covering must not supersede: %+v", s)
	}
	made := x.Observe("s2", "bash", map[string]any{"command": "sed -n '131,160p' a.py"}, 3)
	if len(made) != 1 || made[0].Older != "r1" || made[0].Kind != "superseded" {
		t.Errorf("together-covering views supersede: %+v", made)
	}
}

func TestSupersedeFiltersAndStashRoundTrip(t *testing.T) {
	x := NewSupersessionIndex("/testbed")
	x.Observe("r1", "read_file", map[string]any{"path": "/testbed/a.py"}, 1)
	x.Observe("t1", "bash", map[string]any{"command": "python -m pytest tests/t.py 2>&1 | tail -20"}, 1)
	// Checking the old code and restoring the change leaves every file as
	// it was.
	made := x.Observe("t2", "bash", map[string]any{"command": "git stash && python -m pytest tests/t.py; git stash pop"}, 2)
	if len(made) != 0 {
		t.Errorf("stash round trip must relate nothing: %+v", made)
	}
	if made := x.Observe("l", "bash", map[string]any{"command": "git stash list"}, 3); len(made) != 0 {
		t.Errorf("git stash list must relate nothing: %+v", made)
	}
	made = x.Observe("t3", "bash", map[string]any{"command": "python -m pytest tests/t.py | grep FAIL"}, 4)
	if len(made) != 1 || made[0].Older != "t1" || made[0].Kind != "superseded" {
		t.Errorf("output-filtered rerun = %+v, want t1 superseded", made)
	}
}

func TestSupersedeNoteWithoutTurn(t *testing.T) {
	x := NewSupersessionIndex("/testbed")
	x.Observe("a", "read_file", map[string]any{"path": "/testbed/a.py"}, 0)
	x.Observe("b", "read_file", map[string]any{"path": "/testbed/a.py"}, 0)
	n := NoteFor(x.Status("a", ""))
	if n != "[note: superseded: /testbed/a.py was viewed again over the same lines; prefer the later output]" {
		t.Errorf("turn-0 note = %q, want the phrase-less form", n)
	}
	if NoteFor(nil) != "" {
		t.Error("no relation, no note")
	}
}

func TestPipelineIsSuperseded(t *testing.T) {
	var nilPipeline *Pipeline
	if nilPipeline.IsSuperseded("c1") {
		t.Error("nil pipeline must report false")
	}

	p := &Pipeline{}
	if p.IsSuperseded("") || p.IsSuperseded("c1") {
		t.Error("fresh pipeline must report false")
	}

	// Editing a viewed file marks it stale, NOT superseded.
	p.ObserveToolCall("read_stale", "read_file", `{"path":"foo.go"}`)
	p.ObserveToolCall("write_1", "edit_file", `{"path":"foo.go"}`)
	if p.IsSuperseded("read_stale") {
		t.Error("stale-only file view must not report IsSuperseded=true")
	}
	if note := p.SupersedeNote("read_stale"); note == "" {
		t.Error("stale file view should still produce a SupersedeNote")
	}

	// Re-reading the same file (or re-running the same command) supersedes the
	// earlier call without superseding the newer call.
	p.ObserveToolCall("read_new", "read_file", `{"path":"foo.go"}`)
	if !p.IsSuperseded("read_stale") {
		t.Error("re-read must mark earlier view as IsSuperseded=true")
	}
	if p.IsSuperseded("read_new") {
		t.Error("latest view must not report IsSuperseded=true")
	}

	p.ObserveToolCall("bash_1", "bash", `{"command":"go test ./..."}`)
	p.ObserveToolCall("bash_2", "bash", `{"command":"go test ./..."}`)
	if !p.IsSuperseded("bash_1") {
		t.Error("re-running the same command must mark earlier bash call superseded")
	}
	if p.IsSuperseded("bash_2") {
		t.Error("latest bash call must not be superseded")
	}
}

func TestOutdatedReasonAndActionMemory(t *testing.T) {
	p := NewStalePipeline(PipelineOptions{})
	store := NewStore()
	p.EnableRelocation(store, 0.35)

	p.ObserveToolCall("read_a", "read_file", `{"path":"internal/foo.go"}`)
	p.ObserveToolCall("edit_a", "target_edit", `{"path":"internal/foo.go","search":"oldFunc()","replace":"newFunc()"}`)

	if reason := p.OutdatedReason("read_a", false); reason != "" {
		t.Errorf("OutdatedReason(false) on stale-only = %q, want empty", reason)
	}
	if reason := p.OutdatedReason("read_a", true); reason == "" {
		t.Error("OutdatedReason(true) on stale-after-edit should be non-empty")
	}

	// Action Memory stored verbatim on ObserveToolCall for edit_a.
	recs := store.Records()
	var found *Record
	for _, r := range recs {
		if r.Kind == RecordKindAction && r.Origin.Ref == "edit_a" {
			found = r
			break
		}
	}
	if found == nil {
		t.Fatalf("expected ActionRecord in store after ObserveToolCall, got %+v", recs)
	}
	if !strings.Contains(found.Text, "newFunc()") || !strings.Contains(found.Summary, "internal/foo.go") {
		t.Errorf("unexpected ActionRecord: text=%q summary=%q", found.Text, found.Summary)
	}
	// Deterministic ContentID across identical calls.
	rec2, ok := ActionRecord("target_edit", "edit_a", map[string]any{
		"replace": "newFunc()", "path": "internal/foo.go", "search": "oldFunc()",
	}, 0)
	if !ok || rec2.ID != found.ID {
		t.Errorf("ActionRecord not deterministic: ok=%v id1=%q id2=%q", ok, found.ID, rec2.ID)
	}
}

func TestPipelineProtectedRoleForCall(t *testing.T) {
	p := NewOfflinePipeline(PipelineOptions{})
	store := NewStore()
	p.EnableRelocation(store, 0.35)

	store.PutRecord(Record{
		ID:     "o:cs",
		Kind:   RecordKindToolOutput,
		Text:   "func target() {}",
		Origin: Origin{Source: "tool:read_file", Ref: "call_cs"},
		Profile: &ProfileAgg{
			Role:         "change_site",
			RolePresence: map[string]float64{"change_site": 0.9},
		},
	})
	if !p.IsProtectedRoleForCall("call_cs", nil, 0) {
		t.Error("change_site call should be protected by default")
	}
	if p.IsProtectedRoleForCall("call_missing", nil, 0) {
		t.Error("missing call must not report protected")
	}
}
