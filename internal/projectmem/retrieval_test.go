package projectmem

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// This file pins the RETRIEVAL layer's contracts: the coordinate change from the
// caller's absolute paths to the log's repo-relative ones, the score floor that
// makes `Ranked` a trustworthy word, the difference between dedup and supersede,
// the never-error law, window honesty, Query's filter semantics and the Why
// strings.
//
// Deliberately NOT here, because index_test.go and inject_focus_test.go already
// own them: supersede inside the index (TestIndexSuperseded), ranking
// determinism (TestIndexQueryIsDeterministic), cache corruption survival
// (TestLoadIndexSurvivesCacheCorruption), the entry cap
// (TestBuildIndexEntryCap), byte-identity of the empty-focus block
// (TestRenderBlockForFocusEmptyIsByteIdenticalToRenderBlock), the relevance
// header/sub-budget rules (TestRelevanceHeaderOnlyWhenRanked and friends) and
// focus-rendering determinism (TestRenderBlockForFocusDeterministic). Nothing
// below re-proves those; where a test here touches one, it is only to state the
// half that retrieval — not the index, not the renderer — is responsible for.

// --- retrieval fixtures -----------------------------------------------------

// retrWrite installs records as learnings.jsonl through the raw write path.
// Most of these tests are about READING, and AppendFact's dedup guard would
// silently drop the duplicate-shaped fixtures that the collapse tests need.
func retrWrite(t *testing.T, root string, records ...Learning) {
	t.Helper()
	writeLearningsFile(t, root, learningFileOf(t, records))
}

// retrLineCount counts the records physically on disk. It reads the bytes rather
// than TailLearnings because half of what these tests assert is the difference
// between what is WRITTEN and what is SHOWN.
func retrLineCount(t *testing.T, root string) int {
	t.Helper()
	data, err := os.ReadFile(LearningsPath(root))
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", LearningsPath(root), err)
	}
	if len(data) == 0 {
		return 0
	}
	if data[len(data)-1] != '\n' {
		t.Fatalf("%s does not end in a newline; every count below would be off by one", LearningsPath(root))
	}
	return strings.Count(string(data), "\n")
}

func retrHitTexts(hits []Hit) []string {
	out := make([]string, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.Entry.Text)
	}
	return out
}

func retrLearningTexts(in []Learning) []string {
	out := make([]string, 0, len(in))
	for _, l := range in {
		out = append(out, l.Text)
	}
	return out
}

// retrCorpus is the shared pull-tier log: four records, four distinct keys, four
// distinct kinds, three distinct paths and one distinctive term ("flurb") that
// only the FIRST record carries — so a term match, a path match, a kind filter
// and a key filter can each be isolated from the others, which is the only way
// to tell "the filter worked" from "the scorer happened to like it".
func retrCorpus() []Learning {
	return []Learning{
		{
			TS: "2026-06-01T00:00:00Z", Source: "main",
			Text: "the flurb knob must stay off inside unit tests",
			Key:  "flurb-knob", Kind: KindConstraint,
			Paths: []string{"internal/tui/state.go"}, Tags: []string{"tui"},
		},
		{
			TS: "2026-06-01T00:00:01Z", Source: "coder-subagent-1",
			Text: "make test is the only proof the podman suite needs",
			Key:  "build-order", Kind: KindVerification,
			Paths: []string{"test/late-podman-test.sh"},
		},
		{
			TS: "2026-06-01T00:00:02Z", Source: "coder-subagent-2",
			Text: "the derived cache lives beside the log and is safe to delete",
			Key:  "cache-path", Kind: KindDecision,
			Paths: []string{"internal/projectmem/index.go"},
		},
		{
			TS: "2026-06-01T00:00:03Z", Source: "coder-subagent-3",
			Text: "a grep of the log is not a substitute for a query",
			Key:  "search-semantics", Kind: KindGotcha,
		},
	}
}

// --- RelativizePath ---------------------------------------------------------

// TestRelativizePath pins the query-side half of NormalizePaths' storage rule.
// A fact is keyed by "internal/tui/state.go" while every caller hands over
// "/workspace/internal/tui/state.go"; if this function ever returns a wrong
// prefix, an empty string for a path that IS inside, or — worst — a "../" guess
// for one that is not, the failure is invisible: the focus set simply comes out
// empty and every run silently falls back to recency.
//
// The "want" column is written with forward slashes on every platform: the
// result is filepath.ToSlash'd because stored paths are slash form, so on
// Windows these cases also pin the separator conversion.
func TestRelativizePath(t *testing.T) {
	root := t.TempDir()
	in := func(parts ...string) string { return filepath.Join(append([]string{root}, parts...)...) }

	tests := []struct {
		name       string
		root, path string
		want       string
	}{
		{
			name: "absolute inside the root becomes repo-relative",
			root: root, path: in("internal", "tui", "state.go"),
			want: "internal/tui/state.go",
		},
		{
			name: "a deep path keeps every segment",
			root: root, path: in("a", "b", "c", "d.go"),
			want: "a/b/c/d.go",
		},
		{
			name: "both sides are cleaned before they are compared",
			root: root + string(filepath.Separator), path: filepath.Join(root, "internal", "..", "x.go"),
			want: "x.go",
		},
		{
			name: "a traversal that resolves back inside the root is fine",
			root: root, path: in("a") + string(filepath.Separator) + ".." + string(filepath.Separator) + "b.go",
			want: "b.go",
		},
		{
			name: "the root itself is not a file in play",
			root: root, path: root,
			want: "",
		},
		{
			name: "the root with a trailing separator is still the root",
			root: root, path: root + string(filepath.Separator),
			want: "",
		},
		{
			name: "a sibling directory is outside the root",
			root: root, path: filepath.Join(filepath.Dir(root), "elsewhere", "x.go"),
			want: "",
		},
		{
			name: "a .. traversal that escapes the root returns nothing",
			root: root, path: in("a") + string(filepath.Separator) + ".." + string(filepath.Separator) + ".." + string(filepath.Separator) + "outside.go",
			want: "",
		},
		{
			name: "an empty root makes an absolute path unmappable",
			root: "", path: in("internal", "tui", "state.go"),
			want: "",
		},
		{
			name: "an empty root still leaves a relative path alone",
			root: "", path: "internal/tui/state.go",
			want: "internal/tui/state.go",
		},
		{
			name: "a relative path is returned unchanged",
			root: root, path: "internal/tui/state.go",
			want: "internal/tui/state.go",
		},
		{
			// NormalisePaths owns canonicalisation and it is applied to the
			// QUERY side afterwards; rewriting here would double-normalise.
			name: "a relative path is not even cleaned",
			root: root, path: "./a/../b.go",
			want: "./a/../b.go",
		},
		{
			name: "an empty path is empty",
			root: root, path: "",
			want: "",
		},
		{
			name: "a whitespace path is empty",
			root: root, path: "   ",
			want: "",
		},
		{
			// The absolute root with an absolute path that is a strict prefix
			// string of it ("/workspace" vs "/workspace-other") must not Rel to
			// a bogus name: this is the classic strings.HasPrefix bug shape.
			name: "a sibling whose name merely starts with the root is outside",
			root: root, path: root + "-other/x.go",
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := RelativizePath(tc.root, tc.path); got != tc.want {
				t.Errorf("RelativizePath(%q, %q) = %q, want %q", tc.root, tc.path, got, tc.want)
			}
		})
	}

	t.Run("the result never keeps a machine-specific prefix", func(t *testing.T) {
		got := RelativizePath(root, in(".late", "learnings.jsonl"))
		if got != ".late/learnings.jsonl" {
			t.Errorf("RelativizePath = %q, want the repo-relative slash form", got)
		}
		if strings.HasPrefix(got, "/") || filepath.IsAbs(got) {
			t.Errorf("RelativizePath returned an absolute path: %q", got)
		}
	})

	// The symlink retry is why macOS (/tmp → /private/tmp) and a linked git
	// worktree do not lose every focus path. Both directions are pinned: a
	// symlinked ROOT and a symlinked PATH, which are the two candidate pairs
	// RelativizePath tries.
	//
	// The leaf has to EXIST for the symlinked-PATH case: filepath.EvalSymlinks
	// lstats every component, so a path whose file is not on disk yet resolves to
	// nothing and only the resolved-root candidate can fire (pinned separately
	// below, because that is exactly the macOS shape).
	symlinkFixture := func(t *testing.T, base string) (realDir, link string) {
		t.Helper()
		realDir = filepath.Join(base, "real")
		if err := os.MkdirAll(filepath.Join(realDir, "sub"), 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(filepath.Join(realDir, "sub", "file.go"), []byte("package sub\n"), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		link = filepath.Join(base, "link")
		if err := os.Symlink(realDir, link); err != nil {
			t.Skipf("this filesystem refuses symlinks: %v", err)
		}
		return realDir, link
	}

	symlinkCase := func(name string, mk func(t *testing.T, base string) (root, p, want string)) {
		t.Run(name, func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("os.Symlink needs elevated privileges on Windows")
			}
			base := t.TempDir()
			root, p, want := mk(t, base)
			if got := RelativizePath(root, p); got != want {
				t.Errorf("RelativizePath(%q, %q) = %q, want %q", root, p, got, want)
			}
		})
	}

	symlinkCase("a symlinked root resolves through to the real tree", func(t *testing.T, base string) (string, string, string) {
		realDir, link := symlinkFixture(t, base)
		return link, filepath.Join(realDir, "sub", "file.go"), "sub/file.go"
	})

	symlinkCase("a symlinked path under a real root resolves too", func(t *testing.T, base string) (string, string, string) {
		realDir, link := symlinkFixture(t, base)
		return realDir, filepath.Join(link, "sub", "file.go"), "sub/file.go"
	})

	symlinkCase("a not-yet-written file under a symlinked root still maps", func(t *testing.T, base string) (string, string, string) {
		realDir, link := symlinkFixture(t, base)
		// EvalSymlinks cannot resolve a leaf that is not on disk, so the only
		// usable candidate is the resolved root against the caller's own path.
		// This is the "the editor handed me a path under /private/tmp and the cwd
		// is under /tmp" case for a file about to be created.
		return link, filepath.Join(realDir, "sub", "new.go"), "sub/new.go"
	})
}

// --- DeriveFocusSet ---------------------------------------------------------

// TestDeriveFocusSetRelativizesCallerPaths is the regression pin for the bug the
// focus feature nearly shipped with: ctx_files, the CLI cwd and an editor buffer
// are ABSOLUTE, while a fact is KEYED by a repo-relative path, so without
// FocusOptions.Root the derived focus set came out empty and the caller fell
// back to the session focus it was supposed to override — a total, silent miss.
func TestDeriveFocusSetRelativizesCallerPaths(t *testing.T) {
	root := t.TempDir()
	ctxFile := filepath.Join(root, "internal", "tui", "state.go")
	planFile := filepath.Join(root, "docs", "plan.md")
	foreign := filepath.Join(filepath.Dir(root), "home-layout", "notes.md")

	withRoot := DeriveFocusSet(FocusOptions{Root: root, Paths: []string{ctxFile, planFile, foreign}})
	if withRoot.Empty() {
		t.Fatalf("DeriveFocusSet with Root set produced an EMPTY focus set from %v; this is the shipped-bug shape",
			[]string{ctxFile, planFile, foreign})
	}
	// Order is the caller's ("dirtiest file first" survives), the outside-root
	// path is dropped rather than repaired, and what is left is slash-form.
	if want := []string{"internal/tui/state.go", "docs/plan.md"}; !reflect.DeepEqual(withRoot.Paths, want) {
		t.Errorf("Paths = %v, want %v", withRoot.Paths, want)
	}

	// Without a root the OLD behaviour must hold exactly: every absolute path is
	// dropped by normaliseFocusPaths, so the focus set says nothing about the run
	// and Empty() must be true — a caller that cannot describe the run must not
	// get a Ranked=true answer built out of a recency tail.
	bare := DeriveFocusSet(FocusOptions{Paths: []string{ctxFile, planFile, foreign}})
	if !bare.Empty() {
		t.Errorf("DeriveFocusSet with no Root kept paths %v; absolute paths must still be dropped", bare.Paths)
	}

	// A path outside the project is dropped even WITH a root: no caller gets to
	// leak a home layout into a shared memory query.
	if !reflect.DeepEqual(DeriveFocusSet(FocusOptions{Root: root, Paths: []string{foreign}}).Paths, []string(nil)) {
		t.Errorf("a path outside the root survived into the focus set")
	}

	// Relative caller paths are unaffected by the presence of a root, keep caller
	// order, and lose only the empties and the repeats.
	rel := DeriveFocusSet(FocusOptions{Root: root, Paths: []string{"b.go", "", "   ", "a/b.go", "b.go"}})
	if want := []string{"b.go", "a/b.go"}; !reflect.DeepEqual(rel.Paths, want) {
		t.Errorf("relative Paths = %v, want %v (order is meaningful, so it must survive)", rel.Paths, want)
	}

	// The whole point of the relativisation, end to end: an absolute ctx_file
	// finds the fact stored under its repo-relative path.
	retrWrite(t, root, Learning{
		TS: "2026-06-02T00:00:00Z", Source: "main",
		Text: "state.go must never reach into the agent state from a render",
		Kind: KindGotcha, Paths: []string{"internal/tui/state.go"},
	})
	sel := SelectForSession(root, withRoot)
	if !sel.Ranked || len(sel.Relevant) != 1 {
		t.Fatalf("SelectForSession with an absolute ctx_file = Ranked %v, Relevant %d; the coordinate change did not reach the scorer",
			sel.Ranked, len(sel.Relevant))
	}
}

// TestDeriveFocusSetCapsAndIsDeterministic pins the two caps that keep a query
// cheap, the weight saturation that keeps a shouted prompt from outranking a path
// overlap, and the (weight desc, term asc) tie-break that keeps the derived set —
// and therefore the injected block, which is cached prompt bytes — a function of
// the input rather than of Go's map order.
func TestDeriveFocusSetCapsAndIsDeterministic(t *testing.T) {
	root := t.TempDir()

	words := make([]string, 0, 100)
	for i := 0; i < 100; i++ {
		words = append(words, fmt.Sprintf("zzterm%02d", i)) // already in lexical order
	}
	shouted := "plugh"
	text := strings.Join(words, " ") + " " + strings.Repeat(shouted+" ", retrieveMaxTermWeight*3)

	f := DeriveFocusSet(FocusOptions{Root: root, Texts: []string{text}})
	if len(f.Terms) != retrieveMaxFocusTerms {
		t.Fatalf("len(Terms) = %d, want the cap %d", len(f.Terms), retrieveMaxFocusTerms)
	}
	if got := f.Terms[shouted]; got != retrieveMaxTermWeight {
		t.Errorf("weight of a %d-mention word = %d, want the saturation cap %d (mention count is a hint, not a second ranking)",
			retrieveMaxTermWeight*3, got, retrieveMaxTermWeight)
	}
	// Every other term ties at 1, so WHICH 63 survive is decided purely by the
	// term-ascending tie-break. Anything but the lexical first 63 means a map
	// order reached the output.
	want := map[string]int{shouted: retrieveMaxTermWeight}
	for _, w := range words[:retrieveMaxFocusTerms-1] {
		want[w] = 1
	}
	if !reflect.DeepEqual(f.Terms, want) {
		t.Errorf("the kept term set is not the (weight desc, term asc) top %d:\n got %v\nwant %v",
			retrieveMaxFocusTerms, f.Terms, want)
	}

	// Determinism, three ways: rebuilds, a reordered text list, and a text whose
	// mention counts arrive in a different order.
	for i := 0; i < 10; i++ {
		if again := DeriveFocusSet(FocusOptions{Root: root, Texts: []string{text}}); !reflect.DeepEqual(again.Terms, f.Terms) {
			t.Fatalf("rebuild %d disagreed with the first derivation", i)
		}
		reversed := make([]string, 0, len(words))
		for i := len(words) - 1; i >= 0; i-- {
			reversed = append(reversed, words[i])
		}
		split := DeriveFocusSet(FocusOptions{Root: root, Texts: []string{strings.Join(reversed[:50], " "), strings.Join(reversed[50:], " ") + " " + strings.Repeat(shouted+" ", retrieveMaxTermWeight*3)}})
		if !reflect.DeepEqual(split.Terms, f.Terms) {
			t.Fatalf("the same bag of words split across texts in a different order gave a different focus set:\n got %v\nwant %v", split.Terms, f.Terms)
		}
	}

	// Paths: capped, in caller order, and the cap keeps the FIRST entries (the
	// caller's most-recently-touched files), not an arbitrary subset.
	many := make([]string, 0, retrieveMaxFocusPaths+10)
	for i := 0; i < retrieveMaxFocusPaths+10; i++ {
		many = append(many, filepath.Join(root, fmt.Sprintf("f%02d.go", i)))
	}
	pf := DeriveFocusSet(FocusOptions{Root: root, Paths: many})
	if len(pf.Paths) != retrieveMaxFocusPaths {
		t.Fatalf("len(Paths) = %d, want the cap %d", len(pf.Paths), retrieveMaxFocusPaths)
	}
	if pf.Paths[0] != "f00.go" || pf.Paths[retrieveMaxFocusPaths-1] != fmt.Sprintf("f%02d.go", retrieveMaxFocusPaths-1) {
		t.Errorf("capped Paths = %v … %v, want the caller's first %d", pf.Paths[0], pf.Paths[retrieveMaxFocusPaths-1], retrieveMaxFocusPaths)
	}

	// K: defaulted on the way in, clamped on the way out, and never 0 (a K of 0
	// would ask the ambient tier to inject nothing at all).
	if got := DeriveFocusSet(FocusOptions{}).K; got != retrieveDefaultK {
		t.Errorf("K with no caller value = %d, want %d", got, retrieveDefaultK)
	}
	if got := DeriveFocusSet(FocusOptions{K: -5}).K; got != retrieveDefaultK {
		t.Errorf("K with a negative caller value = %d, want %d", got, retrieveDefaultK)
	}
	if got := (FocusSet{K: 10_000}).k(); got != retrieveMaxK {
		t.Errorf("k() = %d, want the clamp %d", got, retrieveMaxK)
	}
	if got := (FocusSet{}).k(); got != retrieveDefaultK {
		t.Errorf("k() on a zero focus set = %d, want %d", got, retrieveDefaultK)
	}
}

// TestFocusSetEmptyChecksUsableContent pins that Empty means "says nothing
// USABLE", not "len() > 0": a hand-built git-status focus set carrying only
// blank paths or only vetoed weights must take the recency path, because ranking
// it would return Ranked = true with nothing but a recency tail behind it.
func TestFocusSetEmptyChecksUsableContent(t *testing.T) {
	empty := []FocusSet{
		{},
		{Paths: []string{"", "  ", "\t"}},
		{Terms: map[string]int{"disarmed": 0, "tui": -3}},
		{Paths: []string{"  "}, Terms: map[string]int{"": 5}},
	}
	for i, f := range empty {
		if !f.Empty() {
			t.Errorf("empty[%d] = %+v reported itself as focus", i, f)
		}
	}
	for i, f := range []FocusSet{
		{Paths: []string{"a.go"}},
		{Terms: map[string]int{"disarmed": 1}},
	} {
		if f.Empty() {
			t.Errorf("empty[%d] = %+v reported itself as EMPTY", i, f)
		}
	}
}

// --- THE FLOOR --------------------------------------------------------------

// TestScoreFloorIsArithmetic states the invariant that makes `Ranked` mean
// something, in the form the code itself uses: an entry with neither a lexical
// match nor a path overlap can earn at most the kind boost plus the recency cap,
// and that sum must be STRICTLY below the floor. Break it and "recent, and
// happens to be a constraint" becomes a relevance claim — which is the one
// failure mode the whole honest-degradation design exists to prevent, and the
// number docs/project-memory.md quotes to the user ("0.9 < 1.0").
func TestScoreFloorIsArithmetic(t *testing.T) {
	if best := retrieveKindBoost + retrieveRecencyCap; best >= retrieveMinScore {
		t.Fatalf("retrieveKindBoost(%v) + retrieveRecencyCap(%v) = %v must stay STRICTLY below retrieveMinScore(%v)",
			retrieveKindBoost, retrieveRecencyCap, best, retrieveMinScore)
	}
	if retrievePathBoost <= retrieveMinScore {
		t.Errorf("retrievePathBoost(%v) should clear the floor on its own — the file you are editing is a relevance claim that needs no keywords",
			retrievePathBoost)
	}

	// Recency: capped at the newest record, floored at 0, monotone going back,
	// and never large enough to matter on its own.
	if got := recencyTail(500, 500); got != retrieveRecencyCap {
		t.Errorf("recencyTail of the newest record = %v, want the cap %v", got, retrieveRecencyCap)
	}
	if got := recencyTail(500, 0); got != 0 {
		t.Errorf("recencyTail of an old record = %v, want 0 (saturated, not negative)", got)
	}
	// Walking BACK from the newest record: the tail may only ever shrink.
	prev := retrieveRecencyCap + 1
	for ord := 500; ord >= 0; ord-- {
		got := recencyTail(500, ord)
		if got > prev {
			t.Fatalf("recencyTail went UP for an older record (ord %d: %v after %v)", ord, got, prev)
		}
		if got > retrieveRecencyCap || got < 0 {
			t.Fatalf("recencyTail(500, %d) = %v outside [0, %v]", ord, got, retrieveRecencyCap)
		}
		prev = got
	}

	// Only the two kinds that are instructions to a FUTURE run earn the nudge.
	for _, k := range []string{KindConstraint, KindVerification} {
		if !kindBoosted(k) {
			t.Errorf("kindBoosted(%q) = false", k)
		}
	}
	for _, k := range []string{KindGotcha, KindDecision, KindOther, ""} {
		if kindBoosted(k) {
			t.Errorf("kindBoosted(%q) = true; a gotcha/decision/other is news about the run that wrote it", k)
		}
	}
}

// TestFloorDecidesWhatIsRanked is the behavioural half of the floor: the newest
// constraint in the log, with a focus set that overlaps nothing, must NOT be
// presented as relevant — and its best possible score is exactly the number the
// arithmetic above allows. A focus path that does match must clear it.
//
// (inject_focus_test.go pins what the RENDERER does with Ranked; this pins what
// decides it.)
func TestFloorDecidesWhatIsRanked(t *testing.T) {
	t.Run("no path and no term overlap is not ranked, and says so", func(t *testing.T) {
		root := t.TempDir()
		retrWrite(t, root,
			Learning{TS: "2026-07-01T00:00:00Z", Source: "main", Text: "the widget registry is built at startup",
				Paths: []string{"internal/widget/registry.go"}},
			// The newest record IS a constraint, so it reaches the ceiling of
			// what relevance-free evidence can buy.
			Learning{TS: "2026-07-01T00:00:01Z", Source: "sub", Kind: KindConstraint,
				Text: "the widget registry must be re-read after a reload"},
		)

		sel := SelectForSession(root, FocusSet{
			Paths: []string{"some/other/repo/main.go"},
			Terms: map[string]int{"glorpnotaterm": retrieveMaxTermWeight},
			K:     3,
		})
		if sel.Ranked {
			t.Errorf("Ranked = true with Relevant = %v for a focus set that overlaps nothing; recency just passed itself off as relevance",
				retrLearningTexts(sel.Relevant))
		}
		if sel.Relevant != nil {
			t.Errorf("Relevant = %v on an unranked selection; the renderer's contract depends on this being nil",
				retrLearningTexts(sel.Relevant))
		}
		if !strings.Contains(sel.Note, "nothing cleared the score floor") {
			t.Errorf("Note = %q, want it to name the score floor as the reason", sel.Note)
		}
		// The quoted best score is the ceiling, exactly: nothing snuck through.
		wantBest := fmt.Sprintf("(%g; best %g)", retrieveMinScore, retrieveKindBoost+retrieveRecencyCap)
		if !strings.Contains(sel.Note, wantBest) {
			t.Errorf("Note = %q, want it to quote the best score as %q", sel.Note, wantBest)
		}
		if len(sel.Recent) != 2 {
			t.Errorf("Recent = %v, want the whole tail handed over labelled as recency", retrLearningTexts(sel.Recent))
		}

		// Same story on the pull tier: the caller cannot tell "nothing matched"
		// from "nothing matched WELL" without the floor number.
		res := Query(root, QuerySpec{Query: "glorpnotaterm"})
		if res.Ranked {
			t.Errorf("Query returned Ranked = true on a query nobody can match")
		}
		if !strings.Contains(res.Note, "no candidate cleared the score floor") {
			t.Errorf("Query Note = %q, want it to name the floor", res.Note)
		}
		for i, h := range res.Hits {
			if h.Why != "recency" || h.Score != 0 {
				t.Errorf("fallback hit %d = {Score %v, Why %q}, want a 0/recency row so no renderer can dress it as a match", i, h.Score, h.Why)
			}
		}
	})

	t.Run("one focus-path overlap clears the floor", func(t *testing.T) {
		root := t.TempDir()
		retrWrite(t, root,
			Learning{TS: "2026-07-02T00:00:00Z", Source: "main", Text: "the flurb knob must stay off in tests"},
			Learning{TS: "2026-07-02T00:00:01Z", Source: "sub", Kind: KindGotcha,
				Text:  "state.go must never reach into the agent state from a render",
				Paths: []string{"internal/tui/state.go"}},
		)

		sel := SelectForSession(root, FocusSet{Paths: []string{"internal/tui/state.go"}})
		if !sel.Ranked {
			t.Fatalf("Ranked = false for a focus path that matches: %q", sel.Note)
		}
		if len(sel.Relevant) != 1 {
			t.Fatalf("Relevant = %v, want exactly the path-matched record (the other one cannot reach the floor)",
				retrLearningTexts(sel.Relevant))
		}
		if !strings.Contains(sel.Relevant[0].Text, "state.go") {
			t.Errorf("Relevant[0] = %q, want the record that names the focus file", sel.Relevant[0].Text)
		}
		// No fact may appear in both halves: showing one twice reads as two facts.
		if got := retrLearningTexts(sel.Recent); len(got) != 1 || strings.Contains(got[0], "state.go") {
			t.Errorf("Recent = %v, want the other record only", got)
		}
		// A complete scan, a ranked answer and a clean log: nothing to caveat.
		if sel.Note != "" {
			t.Errorf("Note = %q, want empty for a complete scan that ranked", sel.Note)
		}
		if sel.Scanned != 2 || sel.Total != 2 {
			t.Errorf("Scanned/Total = %d/%d, want 2/2", sel.Scanned, sel.Total)
		}
	})
}

// --- dedup vs supersede -----------------------------------------------------

// TestDedupAndSupersedeAreDifferentThings is the whole update story in two
// subtests, through the real writer and the real reader:
//
//   - the SAME fact again (whitespace differs) is a no-op write;
//   - a DIFFERENT fact in the SAME slot is an append that shadows the old one.
//
// They must not be conflated: dedup is a bounded guard on the WRITE path that
// keeps a repeated sentence from looking more authoritative, while supersede is a
// READ-time view that lets a constraint change without ever rewriting the log. If
// dedup ever matched on Key, an update would be silently refused; if supersede
// ever matched on text, two facts about the same file would delete each other.
func TestDedupAndSupersedeAreDifferentThings(t *testing.T) {
	t.Run("the same fact re-recorded is not written twice", func(t *testing.T) {
		root := t.TempDir()
		first, wroteFirst, err := AppendFact(root, "main", Fact{
			Text: "never call GetAgentState from the view render path", Key: "view-call", Kind: KindConstraint,
		})
		if err != nil || !wroteFirst {
			t.Fatalf("AppendFact = (wrote %v, err %v), want it to write the first record", wroteFirst, err)
		}

		// Differing only in runs of whitespace (and a newline, which is what a
		// caller pasting a multi-line note produces): one fact, one write.
		again, wroteAgain, err := AppendFact(root, "coder-subagent-7", Fact{
			Text: "never  call\nGetAgentState\t  from the view\nrender path", Key: "view-call", Kind: KindConstraint,
		})
		if err != nil {
			t.Fatalf("AppendFact: %v", err)
		}
		if wroteAgain {
			t.Error("the whitespace variant was written; dedup keys on the normalised text, not the bytes")
		}
		if again.TS != first.TS || again.Source != first.Source {
			t.Errorf("the refused write returned %+v, want the EXISTING record (TS %q, Source %q)", again, first.TS, first.Source)
		}
		if got := retrLineCount(t, root); got != 1 {
			t.Errorf("learnings.jsonl has %d lines, want 1", got)
		}
	})

	t.Run("the same key with new text is an update: two lines, one live", func(t *testing.T) {
		root := t.TempDir()
		oldText := "build order is make first, always"
		newText := "build order is go build ./... then make test"

		if _, wrote, err := AppendFact(root, "main", Fact{Text: oldText, Key: "build-order", Kind: KindConstraint}); err != nil || !wrote {
			t.Fatalf("first AppendFact = (wrote %v, err %v)", wrote, err)
		}
		if _, wrote, err := AppendFact(root, "coder-subagent-2", Fact{Text: newText, Key: "build-order", Kind: KindConstraint}); err != nil || !wrote {
			t.Fatalf("second AppendFact = (wrote %v, err %v); a different fact in the same slot must NOT be deduped away", wrote, err)
		}

		// The log is append-only: BOTH lines are still there, the older one as the
		// audit trail. Nothing here compacts, and that is invariant 1.
		if got := retrLineCount(t, root); got != 2 {
			t.Fatalf("learnings.jsonl has %d lines, want 2 (supersede is a view, never a rewrite)", got)
		}
		raw := string(mustReadFile(t, LearningsPath(root)))
		if !strings.Contains(raw, oldText) {
			t.Error("the superseded line was removed from the log")
		}

		// Pull tier: the slot has exactly one current fact, and the count of what
		// was shadowed is reported rather than merely implied by a smaller Total.
		res := Query(root, QuerySpec{Key: "build-order"})
		if len(res.Hits) != 1 || res.Hits[0].Entry.Text != newText {
			t.Fatalf("Query(key) = %v, want only the newer text %q", retrHitTexts(res.Hits), newText)
		}
		if res.Superseded != 1 {
			t.Errorf("Superseded = %d, want 1", res.Superseded)
		}
		if res.Scanned != 2 || res.Total != 1 {
			t.Errorf("Scanned/Total = %d/%d, want 2/1 (two records read, one live candidate)", res.Scanned, res.Total)
		}
		if !strings.Contains(res.Note, "1 superseded") {
			t.Errorf("Note = %q, want the collapse count reported", res.Note)
		}

		// An unscoped search must not resurrect the stale fact either.
		if got := Query(root, QuerySpec{}); len(got.Hits) != 1 || got.Hits[0].Entry.Text != newText {
			t.Errorf("Query() = %v, want only the current fact", retrHitTexts(got.Hits))
		}

		// Ambient tier: no Superseded field there, so the number must ride in the
		// Note — a caller has to be able to say it out loud.
		sel := SelectForSession(root, FocusSet{})
		if len(sel.Recent) != 1 || sel.Recent[0].Text != newText {
			t.Errorf("Recent = %v, want only the current fact", retrLearningTexts(sel.Recent))
		}
		if !strings.Contains(sel.Note, "1 superseded") {
			t.Errorf("Selection Note = %q, want %q in it", sel.Note, "1 superseded")
		}
		if sel.Total != 1 || sel.Scanned != 2 {
			t.Errorf("Selection Total/Scanned = %d/%d, want 1/2", sel.Total, sel.Scanned)
		}
	})

	t.Run("a duplicate fact under a different key is collapsed and counted", func(t *testing.T) {
		// The dedup guard is bounded by its own window, so a repeat CAN reach the
		// log (a sibling wrote it after the window moved on). The read side still
		// shows it once, and says how many it dropped — with a plural, because
		// these notes are shown to people.
		root := t.TempDir()
		retrWrite(t, root,
			Learning{TS: "2026-06-03T00:00:00Z", Source: "main", Text: "the podman suite flakes on tar copies", Key: "one"},
			Learning{TS: "2026-06-03T00:00:01Z", Source: "sub", Text: "The podman suite  flakes on tar copies", Key: "two"},
		)
		res := Query(root, QuerySpec{})
		if len(res.Hits) != 1 {
			t.Fatalf("Query() = %v, want the duplicate collapsed to the newest", retrHitTexts(res.Hits))
		}
		if res.Hits[0].Entry.Key != "two" {
			t.Errorf("kept %q, want the NEWER duplicate", res.Hits[0].Entry.Key)
		}
		if res.Superseded != 0 {
			t.Errorf("Superseded = %d, want 0: a duplicate is not a shadowed record", res.Superseded)
		}
		if !strings.Contains(res.Note, "1 duplicate fact dropped") {
			t.Errorf("Note = %q, want the dedup count with correct grammar", res.Note)
		}
	})
}

// --- the NEVER-ERROR law ----------------------------------------------------

// TestUnreadableMemoryIsEmptyNotError is invariant 3's law applied to retrieval:
// neither exported function may return an error, so a memory that cannot be read
// must LOOK EMPTY and say why. An error here would teach callers to treat
// retrieval as load-bearing, and a run must not be abortable by a file it only
// wanted to peek at.
//
// The prefix of the Note is load-bearing outside this package too: cmd/late's
// `project search` exit code is 1 exactly when the Note starts with this wording,
// so a paraphrase changes the CLI's contract.
func TestUnreadableMemoryIsEmptyNotError(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(Dir(root), 0o700); err != nil {
		t.Fatalf("MkdirAll(%s): %v", Dir(root), err)
	}
	// A DIRECTORY where learnings.jsonl belongs: unparseable, unreadable and not
	// a not-exist, so it takes the error branch of TailLearnings rather than the
	// "no memory yet" one. (A chmod-000 file would not do: root reads anything.)
	if err := os.Mkdir(LearningsPath(root), 0o700); err != nil {
		t.Fatalf("Mkdir(%s): %v", LearningsPath(root), err)
	}

	// Both tiers, both the ranked and the unranked entry points, and the filter
	// paths too: nothing may panic and nothing may report a number as if it had
	// read something.
	res := Query(root, QuerySpec{Query: "anything at all", Path: "internal/tui/state.go", Kind: KindConstraint, Limit: 5})
	if res.Hits != nil || res.Total != 0 || res.Scanned != 0 || res.Superseded != 0 {
		t.Errorf("Query on an unreadable log = %+v, want a wholly empty Result", res)
	}
	if res.Ranked {
		t.Error("Ranked = true without reading a single record")
	}
	if !strings.HasPrefix(res.Note, "project memory could not be read") {
		t.Errorf("Query Note = %q, want the prefix cmd/late keys its exit code on", res.Note)
	}
	if !strings.Contains(res.Note, "treating it as empty") {
		t.Errorf("Query Note = %q, want it to say the memory is being treated as empty", res.Note)
	}

	bare := Query(root, QuerySpec{})
	if bare.Hits != nil || bare.Ranked || !strings.HasPrefix(bare.Note, "project memory could not be read") {
		t.Errorf("Query() on an unreadable log = %+v", bare)
	}

	sel := SelectForSession(root, FocusSet{Paths: []string{"internal/tui/state.go"}, Terms: map[string]int{"state": 2}, K: 3})
	if sel.Relevant != nil || sel.Recent != nil || sel.Ranked || sel.Total != 0 || sel.Scanned != 0 {
		t.Errorf("SelectForSession on an unreadable log = %+v, want a wholly empty Selection", sel)
	}
	if !strings.HasPrefix(sel.Note, "project memory could not be read") {
		t.Errorf("Selection Note = %q, want the same degradation wording", sel.Note)
	}

	// The renderer downstream must therefore print "no memory", never a broken
	// block — the one line of inject.go this test needs to confirm is reachable.
	if block := RenderBlockForFocus(root, FocusSet{Paths: []string{"internal/tui/state.go"}}, DefaultBudget); strings.Contains(block, "Learnings relevant") {
		t.Errorf("a broken memory produced a relevance block anyway:\n%s", block)
	}
}

// --- window honesty ---------------------------------------------------------

// TestWindowHonestyReportsAPartialScan is rule 5's other half: a partial answer
// is allowed, a SILENTLY partial one is not. retrieveWindowBytes is an unexported
// constant with no knob, so the only way to make the byte window cut through the
// public API is to write a log larger than it. That is what this does — one ~4.6
// MiB file, in a single write, for the three reads below.
//
// (The entry-cap branch of the same `limited` list needs indexMaxEntries = 20 000
// records; index_test.go's TestBuildIndexEntryCap pins the cap itself, so this
// test pins only the shape of the promise retrieval makes about it.)
func TestWindowHonestyReportsAPartialScan(t *testing.T) {
	root := t.TempDir()

	const written = 1500
	const pad = 3000 // ≈3.1 kB/record → ≈4.6 MiB, comfortably over the 4 MiB window

	records := make([]Learning, 0, written)
	for i := 0; i < written; i++ {
		text := fmt.Sprintf("learning %04d %s", i, strings.Repeat("x", pad))
		switch i {
		case 0:
			text = "oldestmarker " + text
		case written - 1:
			text = "newestmarker " + text
		}
		records = append(records, Learning{
			TS:     "2026-08-01T00:00:00Z",
			Source: fmt.Sprintf("src-%04d", i),
			Text:   text,
		})
	}
	retrWrite(t, root, records...)

	info, err := os.Stat(LearningsPath(root))
	if err != nil {
		t.Fatalf("Stat(%s): %v", LearningsPath(root), err)
	}
	if info.Size() <= int64(retrieveWindowBytes) {
		t.Fatalf("fixture is %d bytes, under the %d-byte window: it would not cut, so every assertion below is vacuous",
			info.Size(), retrieveWindowBytes)
	}

	res := Query(root, QuerySpec{Query: "newestmarker"})
	if res.Scanned <= 0 {
		t.Fatalf("Scanned = %d; the fixture should be readable", res.Scanned)
	}
	if res.Scanned >= written {
		t.Errorf("Scanned = %d of %d written records; the window did not cut", res.Scanned, written)
	}
	if !res.Ranked {
		t.Fatalf("the newest record was not found: %q", res.Note)
	}

	// The exact sentence, with the exact numbers: the count it quotes must be the
	// count it reports as Scanned (a stale or optimistic number here is the whole
	// lie), and the byte size must be the file's real size.
	wantPartial := fmt.Sprintf("searched the most recent %d of the log (the %s search window covered %d of the log's %d bytes)",
		res.Scanned, humanBytes(retrieveWindowBytes), res.Scanned, info.Size())
	if !strings.Contains(res.Note, wantPartial) {
		t.Errorf("Note =\n  %q\nwant it to contain\n  %q", res.Note, wantPartial)
	}
	if humanBytes(retrieveWindowBytes) != "4 MiB" {
		t.Errorf("the search window is %s, not the 4 MiB the docs promise", humanBytes(retrieveWindowBytes))
	}
	// Ranked and partial are INDEPENDENT caveats: clearing the floor does not
	// retire the warning, and dropping it would make the answer look complete.
	if res.Total > res.Scanned {
		t.Errorf("Total = %d above Scanned = %d; the population must be drawn from what was read", res.Total, res.Scanned)
	}

	// The honesty that matters most: a fact that exists in the log but outside
	// the window must come back as a partial miss, never as a bare "nothing found".
	missed := Query(root, QuerySpec{Query: "oldestmarker"})
	if missed.Ranked {
		t.Error("a record outside the read window answered a search; the window was not honoured")
	}
	if !strings.Contains(missed.Note, "searched the most recent") {
		t.Errorf("a partial miss reported %q with no partiality caveat", missed.Note)
	}
	if missed.Scanned != res.Scanned {
		t.Errorf("two searches of one log state reported Scanned %d and %d", missed.Scanned, res.Scanned)
	}

	// The ambient tier carries the same caveat, or the injected block would read
	// as a complete picture of the project.
	sel := SelectForSession(root, FocusSet{Terms: map[string]int{"newestmarker": 2}})
	if !sel.Ranked {
		t.Fatalf("the ambient tier did not rank a marker match: %q", sel.Note)
	}
	if !strings.Contains(sel.Note, "searched the most recent") {
		t.Errorf("Selection Note = %q, want the partial-scan caveat", sel.Note)
	}
	if sel.Scanned != res.Scanned {
		t.Errorf("the two tiers scanned %d and %d records of one log; they must agree", sel.Scanned, res.Scanned)
	}
}

// --- Query filter semantics -------------------------------------------------

func TestQueryFiltersAndLimit(t *testing.T) {
	root := t.TempDir()
	retrWrite(t, root, retrCorpus()...)
	corpus := retrCorpus()

	t.Run("a key filter narrows and normalises", func(t *testing.T) {
		res := Query(root, QuerySpec{Key: "Build Order"}) // the spelling a human types
		if len(res.Hits) != 1 || res.Hits[0].Entry.Key != "build-order" {
			t.Fatalf("Query(Key) = %v, want the one build-order record", retrHitTexts(res.Hits))
		}
		if res.Ranked {
			t.Error("Ranked = true: an empty query with a filter is a listing, and there is no relevance judgement to make with no query")
		}
		if !strings.Contains(res.Note, "filtered by key:build-order") || !strings.Contains(res.Note, "not ranked") {
			t.Errorf("Note = %q, want the filter and the not-ranked reason", res.Note)
		}
		// Total is the population BEFORE filters — comparing it with len(Hits) is
		// how a surface shows how much the filter removed.
		if res.Total != len(corpus) || res.Scanned != len(corpus) {
			t.Errorf("Total/Scanned = %d/%d, want %d/%d", res.Total, res.Scanned, len(corpus), len(corpus))
		}
	})

	t.Run("a kind filter narrows, case-insensitively", func(t *testing.T) {
		for kind, wantText := range map[string]string{
			"constraint":   corpus[0].Text,
			"VERIFICATION": corpus[1].Text,
			"Gotcha":       corpus[3].Text,
		} {
			res := Query(root, QuerySpec{Kind: kind})
			if len(res.Hits) != 1 || res.Hits[0].Entry.Text != wantText {
				t.Errorf("Query(Kind %q) = %v, want exactly %q", kind, retrHitTexts(res.Hits), wantText)
			}
		}
		// An unknown kind matches nothing rather than matching everything:
		// ValidKind would have refused to store it.
		if res := Query(root, QuerySpec{Kind: "wisdom"}); len(res.Hits) != 0 {
			t.Errorf("Query(Kind wisdom) = %v, want nothing", retrHitTexts(res.Hits))
		}
	})

	t.Run("filters compose", func(t *testing.T) {
		res := Query(root, QuerySpec{Path: "internal/tui/state.go", Kind: KindConstraint})
		if len(res.Hits) != 1 || res.Hits[0].Entry.Text != corpus[0].Text {
			t.Fatalf("Path+Kind = %v, want the one record that satisfies both", retrHitTexts(res.Hits))
		}
		// The same pair, one facet apart, must be empty — otherwise one of the
		// two filters is being ignored.
		if res := Query(root, QuerySpec{Path: "internal/tui/state.go", Kind: KindVerification}); len(res.Hits) != 0 {
			t.Errorf("Path+Kind = %v, want nothing", retrHitTexts(res.Hits))
		}
	})

	t.Run("a filter that matches nothing says so instead of answering broadly", func(t *testing.T) {
		res := Query(root, QuerySpec{Key: "no-such-slot"})
		if res.Hits != nil {
			t.Errorf("hits = %v, want none", retrHitTexts(res.Hits))
		}
		if !strings.Contains(res.Note, "filters matched no learnings") {
			t.Errorf("Note = %q", res.Note)
		}
		if res.Total != len(corpus) {
			t.Errorf("Total = %d, want the population reported even when the filter empties the hits", res.Total)
		}
	})

	t.Run("an absolute path filter is refused, never silently widened", func(t *testing.T) {
		// NormalizePaths rejects absolutes, so ByPath on one is an empty set.
		// Silently dropping the filter would hand back the whole log — a wider
		// answer than the caller asked for, which is the opposite of a filter.
		absPath := filepath.Join(root, "internal", "tui", "state.go")
		res := Query(root, QuerySpec{Path: absPath})
		if len(res.Hits) != 0 {
			t.Errorf("Query(Path %q) = %v, want no hits and a rejection", absPath, retrHitTexts(res.Hits))
		}
		if !strings.Contains(res.Note, "(rejected: not repo-relative)") {
			t.Errorf("Note = %q, want the rejection stated", res.Note)
		}
		// And the supported spelling — the same path through RelativizePath —
		// finds it. Together these two lines are the CLI's -path contract.
		fixed := Query(root, QuerySpec{Path: RelativizePath(root, absPath)})
		if len(fixed.Hits) != 1 || fixed.Hits[0].Entry.Text != corpus[0].Text {
			t.Errorf("Query(Path %q) = %v, want the state.go record", RelativizePath(root, absPath), retrHitTexts(fixed.Hits))
		}
	})

	t.Run("an empty query with no filter is the newest N, and calls itself that", func(t *testing.T) {
		res := Query(root, QuerySpec{})
		if res.Ranked {
			t.Error("Ranked = true for a search with no query and no filter")
		}
		if !strings.Contains(res.Note, fmt.Sprintf("no query and no filter: the newest %d learnings, not a search", retrieveDefaultLimit)) {
			t.Errorf("Note = %q, want it to say plainly that this is not a search", res.Note)
		}
		texts := retrLearningTexts(corpus)
		if len(res.Hits) != len(texts) {
			t.Fatalf("hits = %d, want all %d records", len(res.Hits), len(texts))
		}
		// Newest first, and every row self-labels as recency with no score.
		for i, h := range res.Hits {
			if want := texts[len(texts)-1-i]; h.Entry.Text != want {
				t.Errorf("hit %d = %q, want %q (newest first)", i, h.Entry.Text, want)
			}
			if h.Why != "recency" || h.Score != 0 {
				t.Errorf("hit %d = {Score %v, Why %q}, want 0/recency", i, h.Score, h.Why)
			}
		}
	})

	t.Run("a query of prose with no indexable term is recency, not a match", func(t *testing.T) {
		res := Query(root, QuerySpec{Query: "!!! ?? ---"})
		if res.Ranked {
			t.Error("Ranked = true for a query that tokenises to nothing")
		}
		if !strings.Contains(res.Note, "no indexable terms") {
			t.Errorf("Note = %q, want the reason stated as an unindexable query", res.Note)
		}
	})

	t.Run("limit clamps to 1..50 and is never ignored", func(t *testing.T) {
		deep := t.TempDir()
		big := make([]Learning, 0, 60)
		for i := 0; i < 60; i++ {
			big = append(big, Learning{TS: fmt.Sprintf("2026-09-%02dT00:00:00Z", i%28+1), Source: "main",
				Text: fmt.Sprintf("filler%04d about the widget", i)})
		}
		retrWrite(t, deep, big...)

		for _, tc := range []struct{ in, want int }{
			{0, retrieveDefaultLimit},  // unset → the default a caller reads
			{-7, retrieveDefaultLimit}, // nonsense → the default, not an error
			{1, 1},                     // the floor is honoured, not widened
			{retrieveMaxLimit, retrieveMaxLimit},
			{5000, retrieveMaxLimit}, // clamped, because Query does not error
			{1 << 30, retrieveMaxLimit},
		} {
			res := Query(deep, QuerySpec{Limit: tc.in})
			if len(res.Hits) != tc.want {
				t.Errorf("Query(Limit %d) returned %d hits, want %d", tc.in, len(res.Hits), tc.want)
			}
			if res.Total != 60 {
				t.Errorf("Total = %d, want the whole 60-record population regardless of Limit", res.Total)
			}
		}
	})
}

// --- the Why strings --------------------------------------------------------

// TestWhyStringsAreStable pins the provenance format verbatim:
// "path:<file> term:<word> kind:<kind>", and the literal "recency" for a row that
// was not ranked. These are not internal detail — cmd/late's
// `project search -explain` and the project_memory tool's search reply print
// h.Why unchanged, so the shape of the string IS the user-visible documentation
// of why a result was picked, and a rename or a reorder is a silent doc break.
func TestWhyStringsAreStable(t *testing.T) {
	root := t.TempDir()
	retrWrite(t, root, retrCorpus()...)

	t.Run("path, term and kind evidence, in that order", func(t *testing.T) {
		res := Query(root, QuerySpec{Query: "flurb", Path: "internal/tui/state.go"})
		if !res.Ranked {
			t.Fatalf("not ranked: %q", res.Note)
		}
		if len(res.Hits) != 1 {
			t.Fatalf("hits = %v, want the one flurb record", retrHitTexts(res.Hits))
		}
		if got, want := res.Hits[0].Why, "path:internal/tui/state.go term:flurb kind:constraint"; got != want {
			t.Errorf("Why = %q, want %q", got, want)
		}
		if res.Hits[0].Score < retrieveMinScore {
			t.Errorf("Score = %v, below the floor %v on a Ranked result", res.Hits[0].Score, retrieveMinScore)
		}
	})

	t.Run("a term-only match names the term and invents no path", func(t *testing.T) {
		res := Query(root, QuerySpec{Query: "flurb"})
		if !res.Ranked || len(res.Hits) != 1 {
			t.Fatalf("Ranked %v, hits %d: %q", res.Ranked, len(res.Hits), res.Note)
		}
		why := res.Hits[0].Why
		if !strings.Contains(why, "term:flurb") {
			t.Errorf("Why = %q, want it to credit the term match", why)
		}
		if strings.Contains(why, "path:") {
			t.Errorf("Why = %q, but no focus path was supplied — a fabricated path in the explanation is a lie about the score", why)
		}
		if !strings.HasSuffix(why, "kind:"+KindConstraint) {
			t.Errorf("Why = %q, want the kind term last (the order documented on Hit.Why)", why)
		}
	})

	t.Run("a recency fallback row says recency", func(t *testing.T) {
		for _, spec := range []QuerySpec{{}, {Path: "internal/tui/state.go"}, {Kind: KindVerification}} {
			res := Query(root, spec)
			if res.Ranked {
				t.Errorf("Query(%+v) ranked with no query text", spec)
			}
			if len(res.Hits) == 0 {
				t.Fatalf("Query(%+v) returned no rows to check", spec)
			}
			for i, h := range res.Hits {
				if h.Why != "recency" {
					t.Errorf("Query(%+v) hit %d Why = %q, want exactly %q", spec, i, h.Why, "recency")
				}
				if h.Score != 0 {
					t.Errorf("Query(%+v) hit %d Score = %v, want 0: a recency row carries no relevance score", spec, i, h.Score)
				}
			}
		}
	})
}

// mustReadFile is the one place these tests need raw bytes with a fatal error.
func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	return data
}
