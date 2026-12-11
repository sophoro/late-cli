package projectmem

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// This file is the retrieval machinery over learnings.jsonl: a tokenizer, an
// inverted index with BM25 scoring, facet lookups, and the on-disk cache for
// the result.
//
// Everything here is DERIVED. learnings.jsonl stays the single source of truth
// (it carries the durability contract and the audit trail), every query path
// can instead score the []Learning slice the caller already read, and the whole
// file can be deleted with `rm .late/memory-index.json` and the next run will
// simply be slower. That is plan invariant 3 — "a corrupt index must never lose
// or hide a memory" — implemented structurally rather than hopefully: LoadIndex
// returns a usable index on every path, no error, no panic, and a garbage cache
// costs one rebuild.
//
// The second invariant this file has to respect is determinism (invariant 2,
// pinned by inject_test.go's "no clock in the render path"): the injected block
// is part of the cached system prompt, so BuildIndex/Query/ByPath/Superseded
// must produce identical output for identical input. Two things could break
// that and both are handled: Go's randomised MAP ITERATION ORDER (no map is ever
// iterated on an output path — accumulators are slices, term lists are sorted
// before they are summed) and TIME (nothing here calls time.Now(); recency is
// log position, not wall clock).

// indexFileName is the cache file, written next to the log inside <root>/.late.
//
// It is DERIVED OUTPUT, not memory: safe to delete at any moment, safe to lose,
// safe to ignore in a backup, and safe to gitignore (it is under .late/, which
// this repo already ignores). It is also SELF-INVALIDATING — the file carries
// the fingerprint of the exact log state it was built from and LoadIndex
// re-validates that on every single load — which is precisely why it is
// harmless that `late-podman` copies .late/ into the container and back out
// again (only .late/podman is excluded from that sync, see late-podman's
// exclusion list). A cache file that arrives from another machine, another
// checkout, or a filesystem whose mtimes moved just fails the fingerprint check
// and gets rebuilt; it can never be mistaken for a newer truth, because it
// asserts nothing about memory beyond "I was built from these bytes".
const indexFileName = "memory-index.json"

// The index's own knobs. indexTempPattern belongs here rather than in
// projectmem.go's notesTempPattern/stateTempPattern block because this file
// owns the file: a reader looking for the cache's write path finds the pattern
// next to the writer, and the same "prefix-*.tmp, same directory as the target"
// rule applies so the rename inside writeAtomic never crosses filesystems.
const (
	// indexTempPattern is the os.CreateTemp pattern for the atomic cache write.
	indexTempPattern = "index-*.json.tmp"

	// indexVersion is the index schema version. A mismatch on load means
	// REBUILD, never migrate: the cache is cheap to produce and expensive to
	// reason about, so a version bump is allowed to be a full discard. Bump it
	// whenever EntryRef/Posting/Index changes shape.
	indexVersion = 1

	// indexMaxEntries caps how many records one index covers, which is the
	// plan's corpus-sizing rule: ≤ 20 000 candidate entries per process. Each
	// record is capped at LearningBudget = 1000 B, so 20 000 entries ≈ 20 MB
	// and a tokenising scan of a few thousand lines is milliseconds — the cap
	// is what keeps the WORST case bounded, not the common one. When the
	// caller hands over more than this, the OLDEST entries are dropped (the
	// newest are the ones a run is about to need) and Truncated is set.
	indexMaxEntries = 20000

	// indexK1 is the BM25 term-frequency saturation constant, taken verbatim
	// from internal/compaction/store.go:368 (bm25K1). Reusing the same value
	// means a term repeated five times in one learning does not five-fold its
	// lead over a learning that mentions it once — the behaviour the tested
	// compaction store already exhibits and that users can therefore expect
	// from `late project search`.
	indexK1 = 1.2

	// indexPathBoost multiplies a term's contribution when the term also
	// appears in an entry's ADDRESSED fields (Paths, Key, Tags). It mirrors the
	// judge-free prior in internal/compaction/recall.go:475-482,
	// `lexical + 5*nameMatches + recency`, where a candidate whose NAME matched
	// the query was worth several units of lexical score.
	//
	// It is a multiplier on that one term's idf·tf contribution rather than a
	// flat additive bonus, so it cannot outrank a record the term dominates:
	// facets are the writer's guess about where a fact belongs, Text is the
	// fact. 3.0 (not compaction's 5) because the boosted signal here is a whole
	// token of a path rather than a filename substring, and because a single
	// mistagged record must not be able to bury the record that actually
	// explains the file.
	indexPathBoost = 3.0

	// indexMinIdentPart is the shortest identifier sub-part accepted as a term,
	// measured in RUNES. It mirrors internal/compaction/recall.go:112
	// (`if len(part) >= 3`), with the unit fixed: compaction compares BYTES, so
	// there one 3-byte CJK rune passes as a "part"; here a part must be three
	// real characters. Without this, splitting would emit terms like "id", "x",
	// "s9" for every identifier in the corpus and the vocabulary — hence the
	// cache file — would grow for terms too generic to discriminate anything.
	// A part identical to the whole token is additionally never re-emitted (see
	// indexTerms), so `id`, `x` and `disarmed` add exactly one term each.
	indexMinIdentPart = 3

	// indexFingerprintWindow is how much of the log Fingerprint is meant to
	// hash from each end. It is a CALLER-SIDE contract, not something
	// Fingerprint enforces: hashing the whole log to decide whether to read the
	// cache would cost the O(size) scan the cache exists to avoid, while
	// size+mtime already catches every append (the log is append-only, so any
	// new record changes the size) and head+tail catches an edited or replaced
	// file of coincidentally identical size.
	indexFingerprintWindow = 8 << 10

	// indexMaxCacheBytes guards the READ of the cache file. A legitimately
	// built index at the design target is a few megabytes; anything past this
	// is not our file (a truncated zip, a hand-redirected shell command), and
	// parsing it would be the expensive part. Bounded so that — unlike
	// learnings.jsonl, whose contract is to be read only from a trailing
	// window — the cache may be read whole.
	indexMaxCacheBytes = 64 << 20
)

// IndexPath returns <root>/.late/memory-index.json, the derived index cache.
// It is a sibling of NotesPath/LearningsPath/StatePath and obeys the same rule:
// inside <root>/.late, never anywhere else, and it creates nothing.
//
// Deleting this file is a supported operation. It is not a memory file: it is
// an accelerator whose absence costs speed alone, and because .late/podman is
// the only path late-podman excludes from its two-way sync, this file does get
// carried between host and container. That is fine — see indexFileName: it is
// deterministic from the log and re-validated by fingerprint on every load, so
// a copied-in cache is either exactly the one that would have been built here
// or is discarded.
func IndexPath(root string) string {
	return filepath.Join(Dir(root), indexFileName)
}

// indexWordRe is the tokenizer's word class: runs of letters, digits and
// underscores, Unicode-aware.
//
// It is internal/compaction/store.go:365 searchWordRe copied deliberately
// rather than imported. Two reasons, both load-bearing: (1) the pieces worth
// reusing there — searchWordRe, bm25K1, identParts — are all UNEXPORTED, so
// importing internal/compaction would mean exporting them and widening that
// package's API for a consumer it knows nothing about; and (2) the plan's rule
// is that compaction must never come to depend on projectmem, so projectmem
// keeps its distance from compaction's surface too and the lexical stack is
// duplicated with attribution exactly as that plan permits. The duplication is
// three symbols, and the cost of drift is a ranking that disagrees slightly,
// not a broken build.
var indexWordRe = regexp.MustCompile(`[\p{L}\p{N}_]+`)

// indexTerms tokenises text for both the index and the query side: lowercased
// words, PLUS the sub-parts of identifiers that are long enough to mean
// something on their own.
//
// The identifier split is internal/compaction/recall.go:125 identParts (see
// indexIdentParts below), so `AutocompactDisarmed` yields autocompactdisarmed,
// autocompact and disarmed — which is the whole reason this exists: a memory
// note that quotes a Go symbol by its full name must match a query that
// mentions only the interesting half of it, and a query for "disarmed" against
// a corpus written by agents that say "AutocompactDisarmed" would otherwise
// find nothing. Snake case works the same way because the word class includes
// "_", so `parse_month` is one token that also yields parse and month.
//
// Two filters keep the vocabulary from exploding: a part shorter than
// indexMinIdentPart RUNES is dropped, and a part equal to the whole token is
// not re-emitted. `id` → {id}. `x` → {x}. `disarmed` → {disarmed}.
// `GetAgentState` → {getagentstate, get, agent, state}.
//
// Duplicates are KEPT on purpose: the slice is a bag of words, and its repeats
// are a record's term frequency, which BM25's saturation curve needs. Callers
// who want a set must build one.
func indexTerms(s string) []string {
	words := indexWordRe.FindAllString(s, -1)
	if len(words) == 0 {
		return nil
	}
	out := make([]string, 0, len(words))
	for _, w := range words {
		lower := strings.ToLower(w)
		out = append(out, lower)
		// Only tokens that could actually split are worth splitting: a token
		// of indexMinIdentPart runes or fewer can only produce itself, so the
		// scan below is free for ordinary English.
		if utf8.RuneCountInString(w) <= indexMinIdentPart {
			continue
		}
		for _, part := range indexIdentParts(w) {
			if utf8.RuneCountInString(part) < indexMinIdentPart {
				continue // too generic to index ("id", "x", "s9")
			}
			p := strings.ToLower(part)
			if p == lower {
				continue // the token is its own part; nothing new to add
			}
			out = append(out, p)
		}
	}
	return out
}

// indexIdentParts splits an identifier the way internal/compaction/recall.go:125
// identParts does, which is itself a transcription of the reference's
// `[A-Z]?[a-z0-9]+|[A-Z]+(?![a-z])`: camel and acronym runs — HTTPStatus
// yields HTTP and Status, parseMonth yields parse and Month, ABCdef yields AB
// and Cdef (the reference's backtracking quirk included). Separators split
// parts too, so parse_month yields parse and month.
//
// Copied verbatim in behaviour, not imported, for the reasons in indexWordRe's
// comment. Keeping it byte-identical in shape to the compaction version is what
// makes memory search and archive recall agree about what a word is, which is
// worth more than eight lines of deduplication.
func indexIdentParts(word string) []string {
	var parts []string
	rs := []rune(word)
	alnum := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	i := 0
	for i < len(rs) {
		if !alnum(rs[i]) {
			i++ // separators (_ and .) split parts, exactly like the regex
			continue
		}
		if !unicode.IsUpper(rs[i]) {
			k := i
			for k < len(rs) && alnum(rs[k]) && !unicode.IsUpper(rs[k]) {
				k++
			}
			parts = append(parts, string(rs[i:k]))
			i = k
			continue
		}
		j := i
		for j < len(rs) && unicode.IsUpper(rs[j]) {
			j++
		}
		switch {
		case j >= len(rs) || !alnum(rs[j]):
			parts = append(parts, string(rs[i:j]))
			i = j
		case j > i+1:
			// Acronym before a camel word: HTTPStatus -> HTTP, then the
			// shared S starts "Status".
			parts = append(parts, string(rs[i:j-1]))
			i = j - 1
		default:
			k := j
			for k < len(rs) && alnum(rs[k]) && !unicode.IsUpper(rs[k]) {
				k++
			}
			parts = append(parts, string(rs[i:k]))
			i = k
		}
	}
	return parts
}

// Posting is one (document, term-frequency) pair inside a postings list.
//
// Ordinal is a 0-based position in Index.Entries — NOT a line number in
// learnings.jsonl and not an offset; the index is a view, and its ordinals are
// view coordinates (see Index.Entries). uint16 for TF is the deliberate
// cheapness: a record is capped at LearningBudget = 1000 bytes of text plus a
// few hundred bytes of facets, so a single term cannot occur more than a few
// hundred times, and halving the postings list's size halves the cache file
// (postings dominate it). BuildIndex clamps rather than overflowing.
type Posting struct {
	Ordinal uint32 `json:"o"`
	TF      uint16 `json:"tf"`
}

// EntryRef is the index's copy of what a caller needs from one learning to
// render and de-duplicate a hit WITHOUT going back to the log: identity, and
// the facet fields a filter compares against.
//
// Note what is NOT here: Text. The index is an accelerator, not a second copy
// of memory — storing the text again would double the cache file and, far
// worse, create a version of the fact that could disagree with the log. A hit
// therefore carries enough to locate and label the record, and the caller reads
// the line it wants (or already has it in the slice it passed to BuildIndex).
type EntryRef struct {
	// Ordinal is this entry's position in Index.Entries, which is log order,
	// oldest first. It is the index's only notion of recency.
	Ordinal uint32 `json:"ordinal"`
	// TS and Source are copied so a hit can be rendered with its provenance.
	TS     string `json:"ts,omitempty"`
	Source string `json:"source,omitempty"`
	// Key is stored NORMALISED (NormalizeKey, applied at build) even though
	// AppendFact already normalises at write time: NormalizeKey is idempotent,
	// so this costs nothing for records the package wrote and it means a
	// hand-edited line with the key "Build Order" collapses into the same slot
	// as "build-order" instead of silently escaping supersede.
	Key string `json:"key,omitempty"`
	// Kind is the fact's role as stored (ValidKind's output at write time). It
	// is indexed for search but deliberately NOT field-boosted: a kind is a
	// hint about how to read a fact, not an address, and boosting it would let
	// "constraint" outrank every other constraint on a query for
	// "constraint".
	Kind string `json:"kind,omitempty"`
	// Paths and Tags are stored AS WRITTEN, not re-normalised.
	//
	// Re-normalising is not a safe idempotence here, unlike Key: NormalizePaths
	// rejects any entry containing ".." and truncateUTF8 marks a cut with
	// "...", so a path that was legitimately truncated at 200 bytes on the way
	// in would be DELETED on the way out by its own ellipsis. The log is the
	// canonical form; the index mirrors it, and the query side normalises
	// instead (see ByPath — both sides apply the same cut, so they meet).
	Paths []string `json:"paths,omitempty"`
	Tags  []string `json:"tags,omitempty"`
	// Bytes is len(Text) in bytes: what one rendered row of this record will
	// cost the caller's prompt budget, so selection can be budgeted without
	// reading the log. It is the TEXT only — facets are not counted, because
	// the row a renderer emits is "[ts] source: text" and that is the byte the
	// budget pays for.
	Bytes int64 `json:"bytes,omitempty"`
	// Hash is the SAME normalized-text hash the writer uses for dedup
	// (dedupHash: sha256 of the trimmed, whitespace-collapsed, lowercased
	// text), so a hit can be de-duplicated against the caller's candidate set
	// — or against the tail it already renders — without re-reading and
	// re-normalising the line. "" means the text normalises to nothing, and
	// by dedupHash's own rule such a record is a duplicate of nothing.
	Hash string `json:"hash,omitempty"`
}

// Index is a derived, disposable view over learnings.jsonl: term → postings,
// plus the facet references retrieval filters on. It is never the source of
// truth — every query path can fall back to scoring entries straight off the
// log — so a missing, stale or corrupt index costs speed and nothing else.
//
// Ordinal space: Index.Entries is in LOG ORDER, oldest first, and every
// ordinal in this file (in Postings, and in the []int / map[int] results of
// ByPath, ByKey, Superseded) is an index into Entries. It is not a line number
// in learnings.jsonl. When Truncated is set, ordinal 0 is the oldest KEPT
// entry, not the oldest record in the log — resolve a hit through
// Index.Entries (or through EntryRef.TS/Hash) rather than assuming a position.
type Index struct {
	// Version is the index schema version (indexVersion). A file written by a
	// different version is discarded, not upgraded.
	Version int `json:"version"`
	// Fingerprint identifies the exact log state this index was built from
	// (see Fingerprint). It is the cache's whole invalidation story.
	Fingerprint string `json:"fingerprint"`
	// Entries is ordinal order == log order, oldest first.
	Entries  []EntryRef           `json:"entries"`
	Postings map[string][]Posting `json:"postings"`
	// DocFreq is how many entries contain each term, computed ONCE at build.
	//
	// This field is the reason the index exists beyond convenience.
	// internal/compaction/store.go:400-421 (Store.Search) recomputes
	// documentFrequency by scanning every tokenised document for every
	// (term, document) pair — O(terms · N²), which is tolerable for a store of
	// a few hundred records and is not tolerable here. BuildIndex counts each
	// (term, document) pair exactly once while it builds the postings, so df
	// costs O(total terms) for the whole build and a query never computes it
	// at all. Do not "simplify" this back into a scan inside the scoring loop.
	DocFreq map[string]int `json:"doc_freq"`
	// Total is the document count the idf formula uses: always len(Entries),
	// including after a Truncated build, so idf is computed against the
	// collection actually indexed rather than against a log the index never
	// saw. It is a field rather than len(Entries) at call time because a
	// persisted file whose counters disagree with its entries is then
	// detectable — and rejected — at load.
	Total int `json:"total"`
	// Truncated reports that the caller handed BuildIndex more than
	// indexMaxEntries and the OLDEST were left out of the index.
	//
	// It exists because of plan invariant 5 (honest degradation, the
	// expand_view.go FindArchives `ranked bool` + note precedent): a partial
	// index must never be presented as a complete one. Callers must surface it
	// — "searched the newest 20 000 of the 41 300 entries you read" — and they
	// can compute the exact number without another field, because they are the
	// ones who passed the slice in (len(entries) - indexMaxEntries). Storing a
	// second count would just create one more thing that can disagree.
	Truncated bool `json:"truncated,omitempty"`
}

// indexBuildMu guards rebuilds, process-wide. Rebuilding is process-local work
// — a few milliseconds of tokenising — and a batch of subagents finishing at
// once, each calling LoadIndex against a cold or just-invalidated cache, would
// otherwise each rebuild and each rewrite the file for the same answer.
// LoadIndex holds it across the rebuild plus the save, with a re-check of the
// cache taken inside the lock, so the Nth waiter gets the first one's result.
//
// There is NO file lock, deliberately: no flock exists anywhere in this repo
// (the cross-process write contract is O_APPEND plus one Write for the log, and
// temp-file-then-rename for whole files), and one is unnecessary here because
// two racing rebuilds derive the SAME content from the same log state — so
// writeAtomic's rename making it last-writer-wins is harmless by construction.
// Adding a lock would add a failure mode (a held lock with no owner) to
// optimise something that is already safe.
var indexBuildMu sync.Mutex

// BuildIndex indexes entries (log order, oldest first, as TailLearnings
// returns them) into a fresh Index.
//
// Cost is one pass over the entries and one pass over each entry's own term
// map: O(total tokens) time, O(distinct terms + total distinct terms) memory.
// Document frequency is accumulated in that same pass, once per (term,
// document) — see Index.DocFreq for why that is non-negotiable.
//
// Postings come out SORTED BY ORDINAL by construction: the outer loop walks
// ordinals ascending and appends, so every postings list is already in
// increasing ordinal order and needs no sort. (Order in a postings list cannot
// affect a score either way — a term occurs at most once per document, so each
// document's accumulation order is the term order, which Query pins.)
//
// entries longer than indexMaxEntries keeps the NEWEST ones and sets
// Truncated; callers report that, they never swallow it. A nil/empty slice
// yields a valid empty index (never nil): the caller can then Query it and get
// nothing, which is the truth, rather than having to nil-check a cache miss.
func BuildIndex(entries []Learning) *Index {
	ix := &Index{
		Version:  indexVersion,
		Postings: make(map[string][]Posting),
		DocFreq:  make(map[string]int),
	}
	if len(entries) == 0 {
		return ix
	}

	// Keep the tail of the input when it is over budget: a run is about the
	// files it is editing now, and the facts about those files are overwhelmingly
	// the recent ones. Truncation is reported, never silent.
	start := 0
	if over := len(entries) - indexMaxEntries; over > 0 {
		start = over
		ix.Truncated = true
	}

	ix.Entries = make([]EntryRef, 0, len(entries)-start)
	for i := start; i < len(entries); i++ {
		e := entries[i]
		ordinal := uint32(i - start)
		ix.Entries = append(ix.Entries, EntryRef{
			Ordinal: ordinal,
			TS:      e.TS,
			Source:  e.Source,
			Key:     NormalizeKey(e.Key),
			Kind:    e.Kind,
			Paths:   e.Paths,
			Tags:    e.Tags,
			Bytes:   int64(len(e.Text)),
			Hash:    hashOrEmpty(e.Text),
		})

		counts := indexDocCounts(e)
		for term, tf := range counts {
			// Appending while walking ordinals ascending keeps the list sorted;
			// see the function comment.
			ix.Postings[term] = append(ix.Postings[term], Posting{
				Ordinal: ordinal,
				TF:      clampTF(tf),
			})
			// df, once, here: `counts` is a map so a term occurring 50 times in
			// one record increments DocFreq exactly once.
			ix.DocFreq[term]++
		}
	}
	ix.Total = len(ix.Entries)
	return ix
}

// hashOrEmpty is dedupHash without the two-value dance: the hash of a
// learning's normalised text, or "" when it normalises to nothing (which
// dedupHash spells as ok == false, and which must stay distinguishable from a
// real hash rather than become a shared zero that makes every empty record look
// like a duplicate of every other).
func hashOrEmpty(text string) string {
	h, ok := dedupHash(text)
	if !ok {
		return ""
	}
	return h
}

// indexDocCounts counts each indexed term once per occurrence in one learning,
// over EVERY field: Text (the fact), Key, Kind, Paths, Tags (the facets the
// writer chose) and Source (who said it — searchable so "what did the
// coder-subagents record" is a query, not a grep).
//
// Text and facets are pooled into one count, BM25F-lite: a term occurring in
// both simply has a higher tf, and Query's field boost recognises the facet
// occurrence separately. Pooling keeps one postings list per term, which is
// what makes a query cost |terms| list walks instead of |terms| × |fields|.
func indexDocCounts(l Learning) map[string]int {
	counts := make(map[string]int, 32)
	add := func(s string) {
		for _, t := range indexTerms(s) {
			counts[t]++
		}
	}
	add(l.Text)
	add(l.Key)
	add(l.Kind)
	add(l.Source)
	for _, p := range l.Paths {
		add(p)
	}
	for _, t := range l.Tags {
		add(t)
	}
	return counts
}

// clampTF narrows a term frequency to Posting's uint16 without wrapping. The
// caps make wrapping unreachable in practice (a record holds ≤ ~1 KiB of text
// plus a few hundred bytes of facets, so a term's count is bounded in the low
// four digits), but an index that silently recorded tf == 3 as tf == 65539 would
// be wrong in exactly the way nobody notices: so it saturates instead, and the
// saturation curve cannot tell 65535 from 70000 anyway.
func clampTF(tf int) uint16 {
	const maxTF = ^uint16(0)
	if tf > int(maxTF) {
		return maxTF
	}
	return uint16(tf)
}

// QueryHit is one ranked result: the ordinal, its score, and the entry it came
// from so the caller can render or filter without a second lookup.
type QueryHit struct {
	Ordinal int
	Score   float64
	Entry   EntryRef
}

// termWeight is a normalised query term with its weight, in a form that can be
// sorted. Map iteration order must never reach a score (see Query).
type termWeight struct {
	term   string
	weight int
}

// Query scores entries with BM25 and returns the hits, best first.
//
// The formula is the tested one from internal/compaction/store.go:415-416 in
// shape, with the Robertson-Waller idf the plan specifies:
//
//	idf = log(1 + (Total - df + 0.5) / (df + 0.5))
//	score(term) = weight · idf · tf / (tf + indexK1)
//
// and the term's contribution is multiplied by indexPathBoost when the term
// also appears in that entry's Paths/Key/Tags, which is the analogue of the
// compaction prior's `5*nameMatches` (see indexPathBoost for why 3.0, and why
// multiplicatively).
//
// terms maps a term to its weight; weights ≤ 0 are ignored (a caller can veto
// a term by zeroing it instead of deleting the key, which keeps a focus-set
// map reusable). Keys are lowercased defensively so a hand-written map still
// matches the lowercase index — but they are NOT re-split into identifier
// parts, because a weight is a statement about THAT term. Callers building a
// query from prose should use indexTerms, which does split, and give the parts
// the weights they mean them to have.
//
// Ordering is fully deterministic, because this package has a determinism
// contract (the injected block is cached prompt bytes — see inject.go's
// blockHeader and inject_test.go) and because a UI that reshuffles identical
// results between keystrokes is a bug report waiting to happen:
//
//  1. score descending;
//  2. then NEWER FIRST, where recency is the log position (ordinal descending).
//     Entry.TS is deliberately not compared: AppendFact writes RFC3339Nano,
//     which trims trailing zeros in the fractional part, so a textual compare
//     of two timestamps is not reliably chronological (".5Z" sorts above
//     ".500000000Z" for equal instants), and a time.Parse per comparison would
//     be the most expensive thing in the sort. The log's order IS the truth
//     about which record came later — it is append-only, written by O_APPEND.
//  3. then ordinal, which is unique, so the order above is total and no
//     secondary map order or unstable-sort residue can survive.
//
// limit <= 0 means "no cap" (matching Store.Search's convention); the caller
// that clamps to a sane 1..50 is the retrieval layer, not this file.
//
// A nil index, an empty query or an empty index yield nil. Nothing here reads
// the clock or the filesystem.
func (ix *Index) Query(terms map[string]int, limit int) []QueryHit {
	if ix == nil || len(terms) == 0 || len(ix.Entries) == 0 {
		return nil
	}

	q := normaliseQueryTerms(terms)
	if len(q) == 0 {
		return nil
	}

	// Per-ordinal accumulator in ordinal order: a slice, so that no map ever
	// decides the order in which scores are produced or compared.
	scores := make([]float64, len(ix.Entries))
	// Field-term sets, memoised per ordinal so a multi-term query tokenises an
	// entry's facets at most once. Bounded by the candidate set, and lazily
	// built so a query whose terms are all prose never touches it.
	fieldCache := make(map[uint32]map[string]struct{})

	total := float64(ix.Total)
	for _, tw := range q {
		df := ix.DocFreq[tw.term]
		if df == 0 {
			continue // the term is nowhere in the corpus: idf would be log(2+N/0.5) applied to nothing
		}
		idf := math.Log(1 + (total-float64(df)+0.5)/(float64(df)+0.5))
		if idf <= 0 {
			continue // cannot happen while df ≤ Total, but a corrupt cache file could
		}
		for _, p := range ix.Postings[tw.term] {
			if int(p.Ordinal) >= len(scores) {
				continue // hand-edited or half-written cache: ignore, never panic
			}
			tf := float64(p.TF)
			if tf <= 0 {
				continue
			}
			contrib := float64(tw.weight) * idf * tf / (tf + indexK1)
			if _, named := fieldTermsOf(ix, p.Ordinal, fieldCache)[tw.term]; named {
				contrib *= indexPathBoost
			}
			scores[p.Ordinal] += contrib
		}
	}

	hits := make([]QueryHit, 0, 64)
	for ord, s := range scores {
		if s <= 0 {
			continue // no matched term at all: not a hit, and never a zero-score "match"
		}
		hits = append(hits, QueryHit{Ordinal: ord, Score: s, Entry: ix.Entries[ord]})
	}

	// sort.SliceStable, not sort.Slice: the comparator above is already total,
	// so stability costs nothing, and it guarantees that a future edit which
	// accidentally makes it partial degrades to input order rather than to a
	// different order per run.
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].Ordinal > hits[j].Ordinal // newer (later in the log) first
	})
	if limit > 0 && len(hits) > limit {
		hits = hits[:limit]
	}
	return hits
}

// normaliseQueryTerms lowercases the query's keys and merges any that collide,
// returning them SORTED BY TERM.
//
// The sort is not cosmetic. Float addition is not associative, so summing
// (a + b) and (b + a) can differ in the last bits — and a last-bit difference
// between two equal-looking candidates decides their order. Iterating `terms`
// directly would therefore let Go's deliberately randomised map order change
// the output of Query between two runs of the same binary on the same data,
// which breaks this package's determinism contract for prompt caching.
func normaliseQueryTerms(terms map[string]int) []termWeight {
	merged := make(map[string]int, len(terms))
	for k, w := range terms {
		if w <= 0 {
			continue
		}
		t := strings.ToLower(strings.TrimSpace(k))
		if t == "" {
			continue
		}
		merged[t] += w
	}
	if len(merged) == 0 {
		return nil
	}
	out := make([]termWeight, 0, len(merged))
	for t, w := range merged {
		if w <= 0 {
			continue // an explicit veto can cancel a positive weight; drop the pair
		}
		out = append(out, termWeight{term: t, weight: w})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].term < out[j].term })
	return out
}

// fieldTermsOf returns the set of terms in one entry's ADDRESSED fields — Key,
// Paths, Tags — memoised in cache per ordinal.
//
// Kind and Source are excluded from the boost on purpose: they are indexed
// (they must be findable) but they are not addresses the writer chose for this
// fact, and boosting them would let every record tagged "verification" win a
// query for "verification".
//
// This recomputes a few dozen tokens per candidate instead of storing a second
// postings map: the alternative (a parallel name-index) would roughly double
// the cache file to save a regexp pass over ≤ ~1.4 KiB of facet text per
// candidate, and facets are the small fields by construction (KeyBudget +
// MaxPaths·PathBudget + MaxTags·40).
func fieldTermsOf(ix *Index, ordinal uint32, cache map[uint32]map[string]struct{}) map[string]struct{} {
	if set, ok := cache[ordinal]; ok {
		return set
	}
	set := make(map[string]struct{}, 16)
	if int(ordinal) < len(ix.Entries) {
		e := ix.Entries[ordinal]
		add := func(s string) {
			for _, t := range indexTerms(s) {
				set[t] = struct{}{}
			}
		}
		add(e.Key)
		for _, p := range e.Paths {
			add(p)
		}
		for _, t := range e.Tags {
			add(t)
		}
	}
	cache[ordinal] = set
	return set
}

// ByPath returns the ordinals of the entries that name p, oldest first.
//
// The query goes through the SAME NormalizePaths the writer used, and that is
// what makes a lookup work: NormalizePaths is not idempotent on its own output
// (a path truncated at PathBudget ends in "...", which its own ".." rejection
// would delete), so normalising the STORED values would silently drop records.
// Normalising the QUERY instead means both sides apply the same trim, slash
// conversion, "./" strip and 200-byte cut, so a query for
// "internal/tui/state.go" matches a stored "internal/tui/state.go", "./x"
// matches "x", and even an over-budget path matches the truncated form that was
// stored.
//
// Matching is exact after normalisation. It is not a subtree match: use Query
// for that, because paths are tokenised ("internal/tui/state.go" is indexed as
// internal, tui, state, go) and a path token gets the field boost, so a search
// for "tui" already ranks the directory's records highly.
//
// Two query shapes can never match, by the same rules that made the write path
// refuse them: an absolute path (which would leak a home layout into a shared
// memory file) and anything containing "..". Both return nil rather than being
// repaired — a caller passing one has a bug, and matching it would hide it.
func (ix *Index) ByPath(p string) []int {
	if ix == nil {
		return nil
	}
	want := NormalizePaths([]string{p})
	if len(want) == 0 {
		return nil
	}
	return ix.matchEntries(func(e EntryRef) bool {
		for _, stored := range e.Paths {
			if stored == want[0] {
				return true
			}
		}
		return false
	})
}

// ByKey returns the ordinals of the entries in one logical slot, oldest first —
// which, read backwards, is exactly "superseded … superseded … current". The
// caller usually wants the last element (the live record); Superseded is the
// set of the others.
//
// The argument goes through NormalizeKey so "Build Order", "build_order" and
// "build--order" find the same slot the writer used. An empty or unnormalisable
// key returns nil and NOT every unkeyed record: an empty Key means "append-only
// fact, no slot", so treating "" as a slot name would turn a lookup into a
// dump of every legacy line in the log.
func (ix *Index) ByKey(key string) []int {
	if ix == nil {
		return nil
	}
	want := NormalizeKey(key)
	if want == "" {
		return nil
	}
	return ix.matchEntries(func(e EntryRef) bool { return e.Key == want })
}

// matchEntries collects ordinals accepted by keep, in ordinal order. Going
// through Entries rather than any map is what makes the result sorted and
// stable — the ordinal space is already the log's order, so there is nothing
// left to sort and nothing to leak.
func (ix *Index) matchEntries(keep func(EntryRef) bool) []int {
	var out []int
	for i := range ix.Entries {
		if keep(ix.Entries[i]) {
			out = append(out, i)
		}
	}
	return out
}

// Superseded returns the ordinals shadowed by a newer record with the same Key:
// for every non-empty key, every ordinal except the newest one.
//
// This is plan invariant 1, and it is the reason learnings.jsonl never has to
// be rewritten. The LOG is append-only and immutable — the older fact stays
// exactly where it was, as the audit trail of what used to be true — while the
// VIEW is mutable, because the reader collapses each key to its newest record.
// "This constraint changed" is therefore recorded by appending, and nothing
// ever needs a compaction pass over a file whose durability contract is a
// single O_APPEND Write per line.
//
// Entries are walked in log order, so the last ordinal seen for a key is by
// definition the newest record of that fact (newer than its siblings in the
// file, which is the ordering that matters — see Query's note on why the log
// position, not TS, is the truth about recency).
//
// Empty keys are skipped: an unkeyed record is a plain append-only fact,
// never shadowed by anything, which is the shape every pre-facet line has.
//
// Returns nil when nothing is superseded; a nil map answers false for every
// ordinal, which is the correct answer, and len() of the result is the
// "Shadowed" count the status surface reports.
func (ix *Index) Superseded() map[int]bool {
	if ix == nil {
		return nil
	}
	newest := make(map[string]uint32)
	for i := range ix.Entries {
		if k := ix.Entries[i].Key; k != "" {
			newest[k] = ix.Entries[i].Ordinal
		}
	}
	if len(newest) == 0 {
		return nil
	}
	var out map[int]bool
	for i := range ix.Entries {
		e := ix.Entries[i]
		if e.Key == "" || newest[e.Key] == e.Ordinal {
			continue
		}
		if out == nil {
			out = make(map[int]bool)
		}
		out[i] = true
	}
	return out
}

// Fingerprint fingerprints the state of learnings.jsonl, and is what an index
// is stamped with: sha256 over the file size, its mtime as
// modTime.UTC().UnixNano(), the head bytes and the tail bytes, hex-encoded.
//
// CALLERS PASS AT MOST 8 KiB OF head AND AT MOST 8 KiB OF tail (see
// indexFingerprintWindow), and Fingerprint hashes exactly what it is given — it
// does not truncate, because truncating here would let two callers that read
// different amounts disagree about one file. The window is what keeps this
// cheap: the size + mtime pair already catches every append (the log is
// append-only, so a write always changes the size), and head+tail catches a
// replaced or hand-edited file whose size happened to repeat.
//
// The fields are written length-prefixed and delimited so no two distinct
// states can encode to the same byte stream — without len(head) in the digest,
// (head="ab", tail="c") and (head="a", tail="bc") would collide.
//
// sha256.Write never returns an error (hash.Hash documents that it never
// errors), which is why the return values are dropped rather than handled.
//
// mtime is the one soft input: filesystems without nanosecond timestamps will
// fingerprint differently after a same-size, same-nanosecond rewrite, and that
// costs a rebuild. Never correctness — a fingerprint that does not match is a
// cache miss, and the caller still has its entries.
func Fingerprint(size int64, modTime time.Time, head, tail []byte) string {
	h := sha256.New()
	h.Write([]byte("size:"))
	h.Write(strconv.AppendInt(nil, size, 10))
	h.Write([]byte("\nmtime:"))
	h.Write(strconv.AppendInt(nil, modTime.UTC().UnixNano(), 10))
	h.Write([]byte("\nheadlen:"))
	h.Write(strconv.AppendInt(nil, int64(len(head)), 10))
	h.Write([]byte("\n"))
	h.Write(head)
	h.Write(tail)
	return hex.EncodeToString(h.Sum(nil))
}

// logFingerprint fingerprints the log at path, reading at most
// indexFingerprintWindow bytes from each end (so it is O(16 KiB) whatever the
// file's size — the file itself is unbounded by design and is never read whole
// here). "" means "the log could not be inspected", which callers must treat as
// "no trustworthy cache" rather than as an error.
//
// A concurrent append during the read yields a fingerprint that matches
// nothing on disk, so the cost is a rebuild. A file that SHRINKS mid-read
// (someone deleted or truncated it, which is legal — it is not authoritative
// either) yields a short read, which is used as-is for the same reason: worst
// case is a rebuild.
func logFingerprint(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return "" // usually ErrNotExist: no log, no cache to trust
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return ""
	}
	size := info.Size()
	if size <= 0 {
		// An empty log still has a well-defined fingerprint, and it is NOT the
		// empty string: "there is no memory yet" is a state a cache may
		// legitimately represent, whereas "" means "unknown".
		return Fingerprint(0, info.ModTime(), nil, nil)
	}

	headLen := int64(indexFingerprintWindow)
	if size < headLen {
		headLen = size
	}
	head := make([]byte, headLen)
	n, err := f.ReadAt(head, 0)
	if err != nil && !isShortRead(err) {
		return ""
	}
	head = head[:n]

	tailLen := int64(indexFingerprintWindow)
	if size < tailLen {
		tailLen = size
	}
	tail := make([]byte, tailLen)
	n, err = f.ReadAt(tail, size-tailLen)
	if err != nil && !isShortRead(err) {
		return ""
	}
	tail = tail[:n]

	return Fingerprint(size, info.ModTime(), head, tail)
}

// isShortRead reports whether err is the ordinary "the file was smaller than I
// hoped" end of a ReadAt, which is data rather than failure.
func isShortRead(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

// LoadIndex is THE entry point for everything outside this file: it hands back
// a usable index for the current state of the log, from the cache when the
// cache provably describes that state and from a rebuild otherwise.
//
// Contract, all three parts of plan invariant 3:
//
//   - It NEVER returns an error and NEVER panics. A missing cache file, a
//     zero-byte one, a truncated one, one full of garbage, one written by a
//     future version of this package, one whose counters disagree with its
//     entries: all of them mean "rebuild", not "fail". A corrupt index must
//     lose speed and nothing else, and an error it could not handle would be
//     worse than that — a caller forced to branch on it would start treating
//     the index as load-bearing.
//   - The return value is always non-nil and always usable, so callers never
//     have to distinguish "cached" from "just built". They also never need a
//     fallback of their own, though they are entitled to one: scoring the
//     entries slice directly is always available.
//   - `entries` is what the caller ALREADY read (normally
//     TailLearnings(root, …)). The cold path therefore adds no second read of
//     the log: the only extra IO is a ≤ 16 KiB fingerprint window plus, when
//     invalidating, one write of the index.
//
// The fingerprint pins the LOG, and the index contains what `entries`
// contained. Those agree only if the caller read at least as much as it intends
// to search — the cache is as deep as the read that filled it. Callers that
// will later want a wide search must pass the wide slice on the call that
// fills the cache; Total (== len(Entries)) is how a caller can see the depth it
// got.
//
// Rebuilds are serialised by indexBuildMu with a re-check inside the lock, so
// a batch of subagents arriving at a cold cache pays for ONE rebuild, not N
// (the first writer wins and the waiters get its file).
func LoadIndex(root string, entries []Learning) *Index {
	fp := logFingerprint(LearningsPath(root))

	// Hot path, lock-free: a fresh cache is a stat, a ≤ 16 KiB fingerprint read,
	// a cache read and one decode. Concurrent readers must not queue behind a
	// rebuild that has nothing to do with them.
	if fp != "" {
		if ix := readCachedIndex(root, fp); ix != nil {
			return ix
		}
	}

	indexBuildMu.Lock()
	defer indexBuildMu.Unlock()

	// Double-check: while we waited for the mutex, another goroutine in this
	// process may have written exactly the index we are about to build.
	if fp != "" {
		if ix := readCachedIndex(root, fp); ix != nil {
			return ix
		}
	}

	ix := BuildIndex(entries)
	ix.Fingerprint = fp
	// An unknown fingerprint (unreadable log) means the cache we would write
	// could never be validated by anyone, including us. Skip it; the next load
	// rebuilds from its own entries, which is the correct answer at slightly
	// more cost.
	if fp != "" {
		SaveIndex(root, ix)
	}
	return ix
}

// readCachedIndex loads and validates the cache file, returning nil when it is
// absent, unreadable, oversized, unparseable, of another version, stamped with
// another fingerprint, or internally inconsistent.
//
// The Total == len(Entries) check is the only cheap structural check available
// on a file nobody can be trusted to have written: a truncated JSON blob fails
// Unmarshal, and a doctored one that parses is very unlikely to have its
// counters agree with its entries. Beyond that, Query is written to survive a
// disagreeing postings list by ignoring out-of-range ordinals, so a bad cache
// can produce a bad score but never a panic and never a lost record the caller
// could not recover by rebuilding.
func readCachedIndex(root, fingerprint string) *Index {
	data, ok := readCacheBytes(root)
	if !ok {
		return nil
	}
	var ix Index
	if err := json.Unmarshal(data, &ix); err != nil {
		return nil // garbage, or a torn write that lost the rename race
	}
	if ix.Version != indexVersion || ix.Fingerprint != fingerprint {
		return nil // stale, or built from a different log state
	}
	if ix.Total != len(ix.Entries) {
		return nil
	}
	// A file that omits the maps entirely (an older writer, a hand-edit) still
	// describes the right documents; empty maps are honest, and Query on them
	// returns nothing, which the caller may also verify by scoring entries.
	if ix.Postings == nil {
		ix.Postings = make(map[string][]Posting)
	}
	if ix.DocFreq == nil {
		ix.DocFreq = make(map[string]int)
	}
	return &ix
}

// readCacheBytes reads the cache file whole — the only file in this package a
// whole read is allowed on, because it is derived, bounded by construction, and
// guarded by indexMaxCacheBytes — and reports whether it yielded anything
// usable.
func readCacheBytes(root string) ([]byte, bool) {
	path := IndexPath(root)
	info, err := os.Stat(path)
	if err != nil || info.Size() <= 0 || info.Size() > indexMaxCacheBytes {
		return nil, false
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, indexMaxCacheBytes))
	if err != nil || len(data) == 0 {
		return nil, false
	}
	return data, true
}

// SaveIndex writes ix to <root>/.late/memory-index.json through the package's
// atomic rewrite (temp file in the same directory → Chmod 0600 → Sync → Close →
// Rename → dir fsync), so a reader sees either the old index or the new one and
// a crash leaves neither a half file nor a stray temp name.
//
// It is BEST-EFFORT BY DESIGN and has no error to give back: the index is an
// accelerator, and the common reason this write fails is that the mount is
// read-only (the config directory is mounted ro in late-podman; a user may
// mount a repo ro, or the disk may be full). Failing a whole agent run because
// an optimisation could not be cached would be a bug, so every failure here is
// swallowed. How is it reported, then? By its own absence: nothing was written,
// so the next LoadIndex finds no matching fingerprint and rebuilds, and any
// status surface can show index state absent/stale from exactly that check. The
// file IS the report.
//
// The write is SKIPPED when the file on disk already carries ix.Fingerprint:
// rewriting an identical index would cost a temp file, an fsync, a rename and a
// directory fsync for zero change, and on a device where fsyncs are expensive
// that is a real cost. The comparison reads the existing file and decodes only
// the fingerprint field — parsing a few megabytes of JSON we already have is
// still cheaper than four syscalls that hit the platter, and indexMaxCacheBytes
// bounds the read.
//
// An empty ix.Fingerprint is never written: a cache stamped with nothing can
// match nothing, so it would be dead weight on disk.
//
// Two racing rebuilds in two processes both derive the same content from the
// same log state, so writeAtomic's rename making it last-writer-wins is
// harmless; that is also why no file lock is involved anywhere (see
// indexBuildMu).
func SaveIndex(root string, ix *Index) {
	if ix == nil || ix.Fingerprint == "" {
		return
	}
	if onDisk := readCachedFingerprint(root); onDisk == ix.Fingerprint {
		return
	}
	data, err := json.Marshal(ix)
	if err != nil {
		return // only unmarshalable content can do this, and Index has none
	}
	// writeAtomic creates <root>/.late with 0700 and lands the file at 0600 —
	// the same shape as SaveNotes/SaveState, and the same reason: nothing in
	// this package writes outside .late/ or wider than the owner can read.
	_ = writeAtomic(Dir(root), IndexPath(root), indexTempPattern, data)
}

// readCachedFingerprint returns the fingerprint stamped on the cache file, or ""
// when there is no readable/parseable one. It decodes a single field on purpose
// (see SaveIndex for the cost trade) and treats "cannot tell" as "no match",
// which is always the safe direction: it can only cause a write, never skip one
// that was needed.
func readCachedFingerprint(root string) string {
	data, ok := readCacheBytes(root)
	if !ok {
		return ""
	}
	var hdr struct {
		Fingerprint string `json:"fingerprint"`
	}
	if err := json.Unmarshal(data, &hdr); err != nil {
		return ""
	}
	return hdr.Fingerprint
}
