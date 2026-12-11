package projectmem

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// --- index fixtures ---------------------------------------------------------

// indexCorpus is this file's shared log: the shape a real learnings.jsonl has
// after the facet fields landed. It deliberately mixes keyed and unkeyed
// records, a facet word that is also prose ("verification"), a term that
// occurs twice in ONE record ("tui", in text and in a path), and an identifier
// a reader would only ever search half of ("AutocompactDisarmed") — because
// those are exactly the shapes the df/boost/supersede rules exist for.
func indexCorpus() []Learning {
	return []Learning{
		{
			TS: "2026-03-01T00:00:00Z", Source: "main",
			Text: "run make test before every commit of the tui",
			Key:  "verify-first", Kind: "constraint",
			Paths: []string{"internal/tui/model.go"}, Tags: []string{"verification"},
		},
		{
			TS: "2026-03-01T00:00:01Z", Source: "coder-subagent-1",
			Text:  "indexTerms splits AutocompactDisarmed so a query for disarmed finds it",
			Paths: []string{"internal/projectmem/index.go"}, Tags: []string{"tokenizer"},
		},
		{
			TS: "2026-03-01T00:00:02Z", Source: "coder-subagent-2",
			Text: "the derived cache lives at .late/memory-index.json and is safe to delete",
			Key:  "verify-first", Kind: "decision",
			Paths: []string{"internal/projectmem/index.go"}, Tags: []string{"cache"},
		},
		{
			TS: "2026-03-01T00:00:03Z", Source: "main",
			Text: "make test also runs the podman suite, which flakes on tar copies",
			Key:  "podman-sync", Kind: "gotcha",
			Paths: []string{"test/late-podman-test.sh"}, Tags: []string{"verification", "podman"},
		},
		{
			TS: "2026-03-01T00:00:04Z", Source: "coder-subagent-3",
			Text:  "parse_month reads better as two small helpers",
			Paths: []string{"internal/projectmem/retrieve.go"}, Tags: []string{"tokenizer"},
		},
	}
}

// tieCorpus returns n records that must score EXACTLY the same for the query
// below: same text, and the query terms appear only in that text (so no facet
// boost can separate them). Equal float scores are the only way to make Go's
// randomised map order visible, which is what TestIndexQueryIsDeterministic
// needs — a corpus with distinct scores would pass even if the scoring loop
// iterated a map.
func tieCorpus(n int) []Learning {
	out := make([]Learning, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, Learning{
			TS:     fmt.Sprintf("2026-04-0%dT00:00:00Z", i%9+1),
			Source: fmt.Sprintf("src-%03d", i),
			Text:   "the flurb knob must stay off in tests",
		})
	}
	return out
}

// capCorpus returns n records that each carry one term no other record has, so
// a query can prove WHICH slice of the log survived the entry cap. Source
// doubles as the identity carrier because EntryRef stores it verbatim and has
// no Text field.
func capCorpus(n int) []Learning {
	out := make([]Learning, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, Learning{
			TS:     "2026-05-01T00:00:00Z",
			Source: fmt.Sprintf("src-%06d", i),
			Text:   fmt.Sprintf("capmarker%06d shared filler words", i),
		})
	}
	return out
}

// queryTerms is the comparison query for the cache tests: one identifier
// sub-part, one prose word shared by two records, and one facet-only word
// (which earns the path boost) — so a rebuilt index and a cached one must agree
// on scores as well as on the hit set.
func queryTerms() map[string]int {
	return map[string]int{"disarmed": 2, "make": 1, "cache": 3}
}

// hitOrdinals flattens a result list, which is what most assertions here are
// really about: the same memories, in the same order.
func hitOrdinals(hits []QueryHit) []int {
	out := make([]int, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.Ordinal)
	}
	return out
}

// readCacheBytesFile reads the cache file verbatim (the package's own reader is
// unexported and, unlike a test, refuses to hand back garbage).
func readCacheFile(t *testing.T, root string) []byte {
	t.Helper()
	data, err := os.ReadFile(IndexPath(root))
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", IndexPath(root), err)
	}
	return data
}

func writeCacheFile(t *testing.T, root string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(Dir(root), 0700); err != nil {
		t.Fatalf("MkdirAll(%s): %v", Dir(root), err)
	}
	if err := os.WriteFile(IndexPath(root), data, 0o600); err != nil {
		t.Fatalf("WriteFile(%s): %v", IndexPath(root), err)
	}
}

// readCacheFields decodes the cache as a JSON object so a test can hand-edit
// exactly one field — the corruption a user with a text editor could cause,
// which is the only corruption this package promises to survive.
func readCacheFields(t *testing.T, root string) map[string]json.RawMessage {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(readCacheFile(t, root), &fields); err != nil {
		t.Fatalf("the cache this package just wrote is not a JSON object: %v", err)
	}
	return fields
}

func writeCacheFields(t *testing.T, root string, fields map[string]json.RawMessage) {
	t.Helper()
	data, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("Marshal(corrupted cache): %v", err)
	}
	writeCacheFile(t, root, data)
}

// noIndexTempResidue mirrors tmpResidue's rule for the index cache: an atomic
// write that succeeded leaves nothing but memory-index.json behind.
func noIndexTempResidue(t *testing.T, root string) {
	t.Helper()
	if r := tmpResidue(t, Dir(root)); len(r) != 0 {
		t.Errorf("temp residue after an index write: %v", r)
	}
}

// --- the log stays readable across the schema change ------------------------

// TestLegacyFacetlessLineStillIndexed pins that learnings.jsonl written by an
// OLDER binary survives the facet change. The log is the durable artifact and
// the only copy of these facts there is; a release whose index could not read a
// pre-facet line would not merely rank worse, it would hide every memory a
// project had accumulated before Key/Kind/Paths/Tags existed.
func TestLegacyFacetlessLineStillIndexed(t *testing.T) {
	root := t.TempDir()
	const legacy = `{"ts":"2025-11-02T09:30:00Z","source":"main","text":"the tui must not repaint on every keystroke"}`

	// Guard the fixture itself: if this line ever grows a facet field, the test
	// below stops proving anything.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(legacy), &raw); err != nil {
		t.Fatalf("legacy fixture is not JSON: %v", err)
	}
	for k := range raw {
		if k != "ts" && k != "source" && k != "text" {
			t.Fatalf("legacy fixture carries facet %q; it must be pre-facet", k)
		}
	}

	// Raw bytes, not AppendFact: the point is that a line written by an older
	// binary — with no facet fields at all — still reads. learningLine
	// terminates the record that follows it, the raw fixture needs its own "\n".
	writeLearningsFile(t, root, legacy+"\n"+learningLine(t, indexCorpus()[1]))

	entries, err := TailLearnings(root, 50, 0)
	if err != nil {
		t.Fatalf("TailLearnings: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("TailLearnings returned %d entries, want 2", len(entries))
	}
	old := entries[0]
	if old.Key != "" || old.Kind != "" || old.Paths != nil || old.Tags != nil {
		t.Errorf("legacy line came back with facets: %+v", old)
	}
	if old.Text != "the tui must not repaint on every keystroke" {
		t.Errorf("legacy text = %q", old.Text)
	}

	// Indexed, and findable — by a word only the legacy text carries.
	ix := BuildIndex(entries)
	hits := ix.Query(map[string]int{"repaint": 1}, 0)
	if len(hits) != 1 || hits[0].Ordinal != 0 {
		t.Fatalf("Query(repaint) = %v, want the legacy record at ordinal 0", hitOrdinals(hits))
	}
	if h := hits[0].Entry; h.TS != "2025-11-02T09:30:00Z" || h.Source != "main" ||
		h.Bytes != int64(len(old.Text)) || h.Hash == "" {
		t.Errorf("legacy EntryRef lost identity: %+v (text len %d)", h, len(old.Text))
	}
	if ix.Total != 2 {
		t.Errorf("Total = %d, want %d", ix.Total, 2)
	}

	// The unkeyed legacy record is a plain append-only fact: nothing shadows it.
	if s := ix.Superseded(); s[0] {
		t.Errorf("Superseded() marked the unkeyed legacy record: %v", s)
	}

	// And the cached path answers it identically, so the schema change cannot
	// strand old lines depending on how the index was produced.
	cached := LoadIndex(root, entries)
	if !reflect.DeepEqual(hitOrdinals(cached.Query(map[string]int{"repaint": 1}, 0)), []int{0}) {
		t.Errorf("cached index does not find the legacy line: %v", hitOrdinals(cached.Query(map[string]int{"repaint": 1}, 0)))
	}
}

// --- document frequency is a build-time fact --------------------------------

// TestIndexDocFreqMatchesPostings pins the invariant that makes BM25 honest
// here: df is counted once per (term, document) during the build, so it always
// equals the length of that term's postings list. If a future edit moved the
// count into the scoring loop, or counted a term per OCCURRENCE, idf would
// drift silently — every ranking in the product would change without a single
// test failing on structure alone.
func TestIndexDocFreqMatchesPostings(t *testing.T) {
	ix := BuildIndex(indexCorpus())

	// Terms chosen to cover the interesting shapes: prose-only, facet-only, a
	// path token, an identifier and its sub-parts.
	for _, term := range []string{"make", "tui", "verification", "index", "go", "autocompactdisarmed", "disarmed", "month"} {
		postings, ok := ix.Postings[term]
		if !ok {
			t.Fatalf("term %q is not in the index at all", term)
		}
		if got := ix.DocFreq[term]; got != len(postings) {
			t.Errorf("DocFreq[%q] = %d, want len(Postings[%q]) = %d", term, got, term, len(postings))
		}
		if got := ix.DocFreq[term]; got > ix.Total {
			t.Errorf("DocFreq[%q] = %d exceeds Total = %d", term, got, ix.Total)
		}
	}

	// The case the invariant exists for: "tui" occurs twice in record 0 (once
	// in prose, once in its path) and nowhere else, so tf must be 2 while df
	// stays 1. A per-occurrence df would report 2 here.
	if got := ix.DocFreq["tui"]; got != 1 {
		t.Errorf("DocFreq[tui] = %d, want 1 (once per document, not per occurrence)", got)
	}
	if ps := ix.Postings["tui"]; len(ps) != 1 || ps[0].TF != 2 || ps[0].Ordinal != 0 {
		t.Errorf("Postings[tui] = %+v, want one posting {ordinal 0, tf 2}", ps)
	}

	// The shared word really is shared, or the check above is vacuous.
	if got := ix.DocFreq["make"]; got != 2 {
		t.Errorf("DocFreq[make] = %d, want 2 (records 0 and 3)", got)
	}
	if ix.Total != len(ix.Entries) {
		t.Errorf("Total = %d, want len(Entries) = %d", ix.Total, len(ix.Entries))
	}
}

// --- determinism ------------------------------------------------------------

// TestIndexQueryIsDeterministic is the prompt-cache contract for the retrieval
// half of this package: Query's output feeds the injected block, which is part
// of the cached system prompt, so two builds of the same log must produce the
// same order or every later run pays for a cache miss (and a UI reshuffles
// identical results between keystrokes). The fixture is tie-heavy on purpose —
// only equal scores let map iteration order reach the output at all.
func TestIndexQueryIsDeterministic(t *testing.T) {
	entries := tieCorpus(9)

	terms := map[string]int{"flurb": 2, "knob": 1}

	t.Run("building twice yields the same ordinal order", func(t *testing.T) {
		want := BuildIndex(entries)
		wantOrd := hitOrdinals(want.Query(terms, 0))
		// A tie-heavy fixture must return every record, or the comparison
		// below could pass on two empty answers.
		if len(wantOrd) != len(entries) {
			t.Fatalf("fixture produced %d hits for %d records; it does not tie", len(wantOrd), len(entries))
		}
		for i := 0; i < 20; i++ {
			again := BuildIndex(entries)
			got := again.Query(terms, 0)
			if !reflect.DeepEqual(hitOrdinals(got), wantOrd) {
				t.Fatalf("rebuild #%d disagree: %v vs %v", i, hitOrdinals(got), wantOrd)
			}
			if !reflect.DeepEqual(got, want.Query(terms, 0)) {
				t.Fatalf("rebuild #%d disagrees on scores or entries", i)
			}
		}
	})

	t.Run("equal scores come back newest first, always", func(t *testing.T) {
		ix := BuildIndex(entries)
		hits := ix.Query(map[string]int{"flurb": 2, "knob": 1}, 0)
		if len(hits) != len(entries) {
			t.Fatalf("got %d hits, want %d", len(hits), len(entries))
		}
		for i := range hits {
			if hits[i].Score != hits[0].Score {
				t.Fatalf("fixture stopped tying: %v", scoresOf(hits))
			}
			if want := len(entries) - 1 - i; hits[i].Ordinal != want {
				t.Fatalf("hit %d = ordinal %d, want %d (ties break by log position)", i, hits[i].Ordinal, want)
			}
		}
	})

	t.Run("the same weights asked twice give the same answer", func(t *testing.T) {
		ix := BuildIndex(indexCorpus())
		terms := queryTerms()
		first := ix.Query(terms, 0)
		if len(first) == 0 {
			t.Fatal("the comparison query matched nothing; the test would be vacuous")
		}
		for i := 0; i < 20; i++ {
			if !reflect.DeepEqual(ix.Query(terms, 0), first) {
				t.Fatalf("repeat %d differed: %v vs %v", i, hitOrdinals(ix.Query(terms, 0)), hitOrdinals(first))
			}
		}
		// A freshly built map with the same contents is the same query.
		rebuilt := map[string]int{"cache": 3, "disarmed": 2, "make": 1}
		if !reflect.DeepEqual(ix.Query(rebuilt, 0), first) {
			t.Errorf("map literal layout changed the answer: %v vs %v", hitOrdinals(ix.Query(rebuilt, 0)), hitOrdinals(first))
		}
	})
}

func scoresOf(hits []QueryHit) []float64 {
	out := make([]float64, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.Score)
	}
	return out
}

// --- identifier splitting ---------------------------------------------------

// TestIndexFindsIdentifierBySubPart pins the reason the tokenizer splits
// identifiers at all: memory notes quote Go symbols by their whole name, while
// a reader searching for one types the half they remember. Without this, a
// query for "disarmed" against a corpus that says "AutocompactDisarmed" finds
// nothing — which is indistinguishable from "this project never learned it".
func TestIndexFindsIdentifierBySubPart(t *testing.T) {
	ix := BuildIndex(indexCorpus())

	t.Run("camel case is findable by either half", func(t *testing.T) {
		for _, term := range []string{"disarmed", "autocompact", "autocompactdisarmed"} {
			hits := ix.Query(map[string]int{term: 1}, 0)
			if len(hits) != 1 || hits[0].Ordinal != 1 {
				t.Errorf("Query(%q) = %v, want ordinal 1", term, hitOrdinals(hits))
			}
		}
	})

	t.Run("snake case is findable by either half", func(t *testing.T) {
		// The word class keeps "_" inside a token, so the stored token is
		// parse_month and the parts are parse and month.
		for _, term := range []string{"month", "parse", "parse_month"} {
			hits := ix.Query(map[string]int{term: 1}, 0)
			if len(hits) != 1 || hits[0].Ordinal != 4 {
				t.Errorf("Query(%q) = %v, want ordinal 4", term, hitOrdinals(hits))
			}
		}
	})

	t.Run("a sub-part too short to mean anything is not indexed", func(t *testing.T) {
		// "go" is a real token here (the path extension) and stays findable,
		// while identifier parts below indexMinIdentPart never enter the
		// vocabulary — otherwise the cache file grows for terms that cannot
		// discriminate any two records.
		if _, ok := ix.Postings["mo"]; ok {
			t.Error(`Postings["mo"] exists; short identifier parts must be dropped`)
		}
		if _, ok := ix.Postings["par"]; ok {
			t.Error(`Postings["par"] exists; short identifier parts must be dropped`)
		}
	})
}

// --- supersede is a view, not a rewrite ------------------------------------

// TestIndexSuperseded pins the rule that lets the log stay append-only forever:
// the newest record of a Key wins in the VIEW while every older one stays on
// disk as the audit trail. If Superseded ever marked the newest too, callers
// would drop the only current fact; if it ever treated an empty Key as a slot,
// one shared "" slot would shadow every unkeyed line in the file.
func TestIndexSuperseded(t *testing.T) {
	t.Run("every ordinal but the newest of a key is marked", func(t *testing.T) {
		entries := []Learning{
			{TS: "1", Source: "a", Text: "build order is make first", Key: "build-order"},
			{TS: "2", Source: "a", Text: "unkeyed fact, never shadowed"},
			{TS: "3", Source: "b", Text: "build order is go build first", Key: "build-order"},
			{TS: "4", Source: "b", Text: "another unkeyed fact"},
			{TS: "5", Source: "c", Text: "build order is make test", Key: "build-order"},
			{TS: "6", Source: "c", Text: "a different slot", Key: "cache-path"},
		}
		ix := BuildIndex(entries)
		got := ix.Superseded()
		want := map[int]bool{0: true, 2: true}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("Superseded() = %v, want %v", got, want)
		}
		// ByKey read backwards is the same story: superseded … superseded … live.
		if kb := ix.ByKey("build-order"); !reflect.DeepEqual(kb, []int{0, 2, 4}) {
			t.Errorf("ByKey = %v, want [0 2 4] with the newest last", kb)
		}
	})

	t.Run("an empty key is never marked, however many share it", func(t *testing.T) {
		ix := BuildIndex([]Learning{
			{TS: "1", Source: "a", Text: "first unkeyed fact"},
			{TS: "2", Source: "a", Text: "second unkeyed fact"},
			{TS: "3", Source: "a", Text: "third unkeyed fact"},
		})
		if got := ix.Superseded(); len(got) != 0 {
			t.Errorf("Superseded() = %v, want nothing: an unkeyed record is append-only", got)
		}
		if got := ix.ByKey(""); got != nil {
			t.Errorf(`ByKey("") = %v, want nil (no slot named ""), not every unkeyed record`, got)
		}
	})

	t.Run("a key is normalised the same way the writer normalises it", func(t *testing.T) {
		// A hand-edited line with "Build Order" must collapse into the same
		// slot as "build-order"; otherwise it silently escapes supersede and two
		// "current" facts are returned for one question.
		ix := BuildIndex([]Learning{
			{TS: "1", Source: "a", Text: "old", Key: "build-order"},
			{TS: "2", Source: "b", Text: "new", Key: "Build Order"},
		})
		if got := ix.Superseded(); !reflect.DeepEqual(got, map[int]bool{0: true}) {
			t.Errorf("Superseded() = %v, want ordinal 0 shadowed by the hand-edited spelling", got)
		}
	})
}

// --- cache honesty ----------------------------------------------------------

// TestLoadIndexSurvivesCacheCorruption is the durability claim of the whole
// design: the index cache is DERIVED, so no state it can be in may lose or hide
// a memory. Every mode below must produce an index that answers exactly like a
// freshly built one. LoadIndex has no error to return by design — an error
// would teach callers to treat the index as load-bearing, which is how a
// derived file becomes a single point of failure — so the assertions are
// "usable, and identical to the rebuild"; a panic fails the run on its own.
func TestLoadIndexSurvivesCacheCorruption(t *testing.T) {
	tests := []struct {
		name string
		// corrupt damages root (and/or its log) and returns the entries a
		// well-behaved caller would hand LoadIndex afterwards.
		corrupt func(t *testing.T, root string, entries []Learning) []Learning
	}{
		{
			// The normal cold start, included because "no cache" and
			// "broken cache" must be the same code path.
			name: "file absent",
			corrupt: func(t *testing.T, root string, entries []Learning) []Learning {
				if err := os.Remove(IndexPath(root)); err != nil {
					t.Fatalf("Remove(%s): %v", IndexPath(root), err)
				}
				return entries
			},
		},
		{
			// The shape of a create-that-never-wrote: a crash, or a full disk
			// between Create and Write.
			name: "empty file",
			corrupt: func(t *testing.T, root string, entries []Learning) []Learning {
				writeCacheFile(t, root, nil)
				return entries
			},
		},
		{
			// A torn write: half a JSON document on disk.
			name: "truncated mid-JSON",
			corrupt: func(t *testing.T, root string, entries []Learning) []Learning {
				data := readCacheFile(t, root)
				cut := data[:len(data)/2]
				var probe Index
				if json.Unmarshal(cut, &probe) == nil {
					t.Fatal("the truncation point happened to parse; this subtest proves nothing")
				}
				writeCacheFile(t, root, cut)
				return entries
			},
		},
		{
			// Somebody redirected another tool's output over our file: it is
			// JSON, it is not an index.
			name: "valid JSON but unrelated contents",
			corrupt: func(t *testing.T, root string, entries []Learning) []Learning {
				writeCacheFile(t, root, []byte(`{"completely":"unrelated","records":[1,2,3],"fingerprint":null}`))
				return entries
			},
		},
		{
			// A cache written by a different schema version. Rebuild, never
			// migrate: the file asserts nothing we can trust field by field.
			name: "wrong indexVersion",
			corrupt: func(t *testing.T, root string, entries []Learning) []Learning {
				fields := readCacheFields(t, root)
				fields["version"] = json.RawMessage(strconv.Itoa(indexVersion + 7))
				writeCacheFields(t, root, fields)
				return entries
			},
		},
		{
			// The cache describes some other log state — a file copied in by
			// late-podman, or a checkout swapped under it.
			name: "stored fingerprint hand-edited",
			corrupt: func(t *testing.T, root string, entries []Learning) []Learning {
				fields := readCacheFields(t, root)
				fields["fingerprint"] = json.RawMessage(`"` + strings.Repeat("f", 64) + `"`)
				writeCacheFields(t, root, fields)
				return entries
			},
		},
		{
			// The realistic invalidation: the log moved after the cache was
			// built, so the cache is a lie about what the caller is searching.
			name: "log appended after the cache was built",
			corrupt: func(t *testing.T, root string, entries []Learning) []Learning {
				extra := Learning{
					TS: "2026-03-02T00:00:00Z", Source: "main",
					Text:  "the flurb knob is now on by default, disarmed per test",
					Paths: []string{"internal/tui/model.go"}, Tags: []string{"cache"},
				}
				f, err := os.OpenFile(LearningsPath(root), os.O_APPEND|os.O_WRONLY, 0o600)
				if err != nil {
					t.Fatalf("OpenFile(%s): %v", LearningsPath(root), err)
				}
				if _, err := f.WriteString(learningLine(t, extra)); err != nil {
					t.Fatalf("append: %v", err)
				}
				if err := f.Close(); err != nil {
					t.Fatalf("Close: %v", err)
				}
				// The caller re-reads, and hands THAT to LoadIndex.
				grown, err := TailLearnings(root, 50, 0)
				if err != nil {
					t.Fatalf("TailLearnings: %v", err)
				}
				if len(grown) != len(entries)+1 {
					t.Fatalf("log grew to %d entries, want %d", len(grown), len(entries)+1)
				}
				return grown
			},
		},
		{
			// A counter that disagrees with its entries is the tell of a
			// hand-doctored file, and the only structural check available.
			name: "total disagrees with the entry list",
			corrupt: func(t *testing.T, root string, entries []Learning) []Learning {
				fields := readCacheFields(t, root)
				fields["total"] = json.RawMessage(strconv.Itoa(len(entries) + 3))
				writeCacheFields(t, root, fields)
				return entries
			},
		},
		{
			// The nastier residue: a cache that passes every check but names
			// documents that do not exist. Scoring must step over them rather
			// than panic on a slice that is not there.
			name: "postings point at ordinals past the end",
			corrupt: func(t *testing.T, root string, entries []Learning) []Learning {
				fields := readCacheFields(t, root)
				var postings map[string][]Posting
				if err := json.Unmarshal(fields["postings"], &postings); err != nil {
					t.Fatalf("decode postings: %v", err)
				}
				postings["cache"] = append(postings["cache"], Posting{Ordinal: 1 << 20, TF: 9})
				postings["make"] = append(postings["make"], Posting{Ordinal: uint32(len(entries)), TF: 4})
				raw, err := json.Marshal(postings)
				if err != nil {
					t.Fatalf("Marshal(postings): %v", err)
				}
				fields["postings"] = raw
				writeCacheFields(t, root, fields)
				return entries
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			entries := indexCorpus()
			writeLearningsFile(t, root, learningFileOf(t, entries))

			// Prime a real cache first, so the modes below damage something
			// rather than silently exercising the "no file" branch.
			primed := LoadIndex(root, entries)
			if primed == nil || primed.Total != len(entries) {
				t.Fatalf("priming LoadIndex gave %+v; every mode would pass vacuously", primed)
			}
			if _, err := os.Stat(IndexPath(root)); err != nil {
				t.Fatalf("LoadIndex wrote no cache to corrupt: %v", err)
			}

			want := tc.corrupt(t, root, entries)
			got := LoadIndex(root, want) // no error to check by design
			if got == nil {
				t.Fatal("LoadIndex returned nil; callers may not nil-check a cache miss")
			}

			terms := queryTerms()
			// An index that lost the postings would answer "nothing" for
			// everything, so pin non-emptiness before comparing.
			gotHits := got.Query(terms, 0)
			if len(gotHits) < 3 {
				t.Fatalf("Query after %s returned %v; the index is not usable", tc.name, hitOrdinals(gotHits))
			}
			wantHits := BuildIndex(want).Query(terms, 0)
			if !reflect.DeepEqual(hitOrdinals(gotHits), hitOrdinals(wantHits)) {
				t.Errorf("Query ordinals after %s = %v, want %v",
					tc.name, hitOrdinals(gotHits), hitOrdinals(wantHits))
			}
			if !reflect.DeepEqual(gotHits, wantHits) {
				t.Errorf("Query hits after %s differ from a fresh build:\ngot  %+v\nwant %+v", tc.name, gotHits, wantHits)
			}
			if !reflect.DeepEqual(got.Superseded(), BuildIndex(want).Superseded()) {
				t.Errorf("Superseded after %s = %v, want %v", tc.name, got.Superseded(), BuildIndex(want).Superseded())
			}
			if r := tmpResidue(t, Dir(root)); len(r) != 0 {
				t.Errorf("temp residue after recovering from %s: %v", tc.name, r)
			}
		})
	}
}

// --- the cache write is skipped, and clean ----------------------------------

// TestSaveIndexSkipsUnchangedWrite pins the two promises the fsync budget
// depends on: an index whose fingerprint already matches is not rewritten (a
// rewrite would be a temp file, an fsync, a rename and a directory fsync for
// zero bytes of change), and a write that does happen leaves no temp name
// behind — the same rule TestSaveNotesModesRewriteAndResidue pins for NOTES.md.
func TestSaveIndexSkipsUnchangedWrite(t *testing.T) {
	// The rewrite detector is the inode, not the clock: an atomic save renames a
	// fresh temp file over the target, so a rewrite changes the inode and a skip
	// cannot. That holds on filesystems with coarse or faked mtimes, where a
	// mod-time assertion would pass for the wrong reason.
	setup := func(t *testing.T) (string, *Index) {
		t.Helper()
		root := t.TempDir()
		entries := indexCorpus()
		writeLearningsFile(t, root, learningFileOf(t, entries))
		ix := LoadIndex(root, entries)
		if _, err := os.Stat(IndexPath(root)); err != nil {
			t.Fatalf("LoadIndex wrote no cache: %v", err)
		}
		return root, ix
	}

	t.Run("a matching fingerprint does not rewrite the file", func(t *testing.T) {
		root, ix := setup(t)
		before := statCache(t, root)

		SaveIndex(root, ix)

		if after := statCache(t, root); !os.SameFile(before, after) {
			t.Error("SaveIndex rewrote an index whose fingerprint already matched")
		}
		noIndexTempResidue(t, root)
	})

	t.Run("a different fingerprint does rewrite the file", func(t *testing.T) {
		// Guards the subtest above from passing because the detector is blind.
		root, _ := setup(t)
		before := statCache(t, root)

		other := BuildIndex(indexCorpus())
		other.Fingerprint = strings.Repeat("a", 64)
		SaveIndex(root, other)

		if os.SameFile(before, statCache(t, root)) {
			t.Error("inode detector is blind: a new fingerprint did not rewrite the cache")
		}
		noIndexTempResidue(t, root)
	})

	t.Run("an index with no fingerprint is never written", func(t *testing.T) {
		// A cache stamped with nothing can validate against nothing: writing it
		// would be dead weight that also looks like a real cache to a reader.
		root := t.TempDir()
		writeLearningsFile(t, root, learningFileOf(t, indexCorpus()))

		SaveIndex(root, BuildIndex(indexCorpus())) // Fingerprint is ""
		if _, err := os.Stat(IndexPath(root)); !os.IsNotExist(err) {
			t.Errorf("cache after SaveIndex of an unstamped index: Stat err = %v, want not-exist", err)
		}
		noIndexTempResidue(t, root)
	})

	t.Run("saving twice leaves no temp residue", func(t *testing.T) {
		root, ix := setup(t)
		SaveIndex(root, ix)
		other := BuildIndex(indexCorpus())
		other.Fingerprint = strings.Repeat("b", 64)
		SaveIndex(root, other)
		noIndexTempResidue(t, root)

		if got := LoadIndex(root, indexCorpus()); got.Total != len(indexCorpus()) {
			// The fingerprint we stamped is a lie, so this must rebuild rather
			// than serve the doctored file — and still be complete.
			t.Errorf("LoadIndex after a doctored stamp gave Total %d", got.Total)
		}
		noIndexTempResidue(t, root)
	})
}

func statCache(t *testing.T, root string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(IndexPath(root))
	if err != nil {
		t.Fatalf("Stat(%s): %v", IndexPath(root), err)
	}
	return info
}

// --- the entry cap ----------------------------------------------------------

// TestBuildIndexEntryCap pins honest degradation at the corpus limit: past
// indexMaxEntries the OLDEST records are the ones dropped (a run is about the
// files it is editing now), the survivor count and idf basis stay at the cap,
// and Truncated tells the caller the answer is partial. A cap that silently
// kept the oldest records would serve stale facts as if they were current.
func TestBuildIndexEntryCap(t *testing.T) {
	t.Run("exactly the cap is not truncated", func(t *testing.T) {
		entries := capCorpus(indexMaxEntries)
		ix := BuildIndex(entries)
		if ix.Truncated {
			t.Error("Truncated set at exactly indexMaxEntries")
		}
		if ix.Total != indexMaxEntries || len(ix.Entries) != indexMaxEntries {
			t.Errorf("Total = %d, len(Entries) = %d, want %d", ix.Total, len(ix.Entries), indexMaxEntries)
		}
		// The oldest record is still reachable.
		hits := ix.Query(map[string]int{"capmarker000000": 1}, 0)
		if len(hits) != 1 || hits[0].Ordinal != 0 {
			t.Errorf("oldest record not indexed: %v", hitOrdinals(hits))
		}
	})

	t.Run("over the cap keeps the newest and says so", func(t *testing.T) {
		dropped := 7
		entries := capCorpus(indexMaxEntries + dropped)
		ix := BuildIndex(entries)
		if !ix.Truncated {
			t.Error("Truncated not set past indexMaxEntries; a partial index would be sold as complete")
		}
		if len(ix.Entries) != indexMaxEntries {
			t.Fatalf("len(Entries) = %d, want %d", len(ix.Entries), indexMaxEntries)
		}
		if ix.Total != len(ix.Entries) {
			t.Errorf("Total = %d, want len(Entries) = %d (idf must describe the collection actually indexed)", ix.Total, len(ix.Entries))
		}
		// Ordinal 0 is the oldest KEPT record, not the oldest in the log.
		if got := ix.Entries[0].Source; got != fmt.Sprintf("src-%06d", dropped) {
			t.Errorf("Entries[0].Source = %s, want src-%06d (oldest kept)", got, dropped)
		}
		last := ix.Entries[len(ix.Entries)-1]
		if want := fmt.Sprintf("src-%06d", len(entries)-1); last.Source != want {
			t.Errorf("newest kept record = %s, want %s", last.Source, want)
		}
		if last.Ordinal != uint32(indexMaxEntries-1) {
			t.Errorf("last Ordinal = %d, want %d", last.Ordinal, indexMaxEntries-1)
		}

		// The dropped head is genuinely out of this index, and the surviving
		// tail is addressable at its NEW ordinal — which is why callers must
		// resolve hits through Entries, never assume a line number.
		if hits := ix.Query(map[string]int{fmt.Sprintf("capmarker%06d", dropped-1): 1}, 0); len(hits) != 0 {
			t.Errorf("dropped record still answers a query: %v", hitOrdinals(hits))
		}
		if hits := ix.Query(map[string]int{fmt.Sprintf("capmarker%06d", dropped): 1}, 0); len(hits) != 1 || hits[0].Ordinal != 0 {
			t.Errorf("first kept record not at ordinal 0: %v", hitOrdinals(hits))
		}
		if hits := ix.Query(map[string]int{fmt.Sprintf("capmarker%06d", len(entries)-1): 1}, 0); len(hits) != 1 || hits[0].Ordinal != indexMaxEntries-1 {
			t.Errorf("newest record not at the last ordinal: %v", hitOrdinals(hits))
		}
	})

	t.Run("an empty log yields a usable empty index", func(t *testing.T) {
		// Never nil: the caller may Query a cache miss and must get "nothing",
		// which is the truth, instead of nil-checking an absent optimisation.
		ix := BuildIndex(nil)
		if ix == nil {
			t.Fatal("BuildIndex(nil) returned nil")
		}
		if ix.Postings == nil || ix.DocFreq == nil {
			t.Errorf("BuildIndex(nil) left maps nil: %+v", ix)
		}
		if ix.Truncated || ix.Total != 0 {
			t.Errorf("empty index reports Truncated=%v Total=%d", ix.Truncated, ix.Total)
		}
		if got := ix.Query(queryTerms(), 0); got != nil {
			t.Errorf("Query on an empty index = %v, want nil", got)
		}
		if got := ix.Superseded(); len(got) != 0 {
			t.Errorf("Superseded on an empty index = %v, want empty", got)
		}
	})
}
