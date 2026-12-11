package projectmem

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// This file is the retrieval layer: it turns "what is this run about?" into an
// ordered list of learnings, on two tiers, and it is the ONLY place in the
// package that decides relevance.
//
//	ambient tier — SelectForSession(root, FocusSet): ranked ONCE at session
//	    start, consumed by the injection renderer (inject.go Step 4).
//	pull tier    — Query(root, QuerySpec): an in-run search behind
//	    project_memory action:"search" and `late project search`.
//
// Both share one read, one index, one collapse and one scorer, so the answer an
// agent searches for is the same answer it was shown at startup — a retrieval
// layer where `search` disagrees with the injected block is worse than none.
//
// Four properties every function here must keep, all of them inherited from
// plan §1's invariants:
//
//   - HONEST (invariant 5). Relevance and recency are different claims and the
//     type system carries the difference: `Ranked bool` plus a `Note` naming the
//     reason, exactly the expand_view.go FindArchives precedent. A renderer can
//     never label a recency fallback "relevant" without contradicting Ranked.
//   - DETERMINISTIC (invariant 2). See rankCandidates: explicit sorts only, no
//     map iteration on any output path, no clock.
//   - BOUNDED (plan's corpus rule). One TailLearnings call at
//     retrieveMaxEntries/retrieveWindowBytes; no whole-file read anywhere.
//   - UNBREAKABLE (invariant 3's law, LoadState's law). Neither exported
//     function returns an error. A memory that cannot be read must LOOK EMPTY —
//     an empty result plus a Note — because an error here would teach callers to
//     treat retrieval as load-bearing, and a run must not be abortable by a file
//     it did not even ask for.

// The retrieval knobs, kept separate from index.go's index* constants on
// purpose: those bound the derived CACHE, these bound a SEARCH, and the two
// have different purposes and therefore different sizes.
const (
	// retrieveMaxEntries is how many records one retrieval may consider. It is
	// indexMaxEntries and nothing else, deliberately: if the search were deeper
	// than the index that accelerates it, every deep query would be a cache
	// miss plus a rebuild, and if it were shallower the cache would be built
	// from a slice too small to answer later queries (LoadIndex caches the
	// slice you hand it). One number, so the two can never disagree — the
	// plan's "≤ 20 000 candidate entries per process".
	retrieveMaxEntries = indexMaxEntries

	// retrieveWindowBytes is the SEARCH read window: 4 MiB.
	//
	// This is not the injection window. inject.go spends a 256 KiB tail
	// (defaultTailBytes) because a tail that size is what a PROMPT can pay for:
	// MaxLearnings = 30 rows of ≤ 1 KiB text, and anything more is tokens the
	// run did not ask for. A search buys its depth with CPU and one bounded
	// pread instead of prompt budget, and the fact you are hunting for is
	// precisely the one that has scrolled out of the newest 30 lines — so
	// searching the injection window would guarantee missing it. 16× wider.
	//
	// It is still a WINDOW, never a whole-file read: learnings.jsonl is
	// append-only and never compacted, so the end is the only bounded place to
	// read from. Whenever that window (or the entry cap, or Index.Truncated)
	// cuts in, Scanned plus Note say "searched the most recent N of the log" —
	// a partial answer is allowed, a silently partial one is not.
	retrieveWindowBytes = 4 << 20

	// retrievePathBoost prices one focus-file overlap. Same magnitude and same
	// justification as indexPathBoost: it is the `5*nameMatches` half of
	// compaction's `lexical + 5*nameMatches + recency` prior (recall.go:475),
	// discounted to 3.0 because one path tag is a coarse claim (the writer's
	// guess about where a fact belongs) and must not be able to bury a record
	// the query terms dominate. It is additive here rather than a multiplier on
	// a term's BM25 contribution because a path overlap is independent evidence
	// from the text match: an entry that names the file you are editing is
	// relevant even when your focus words are prose.
	retrievePathBoost = 3.0

	// retrieveKindBoost is the small nudge for the two kinds that stay true
	// across runs: a constraint ("never call X from Y") and a verification
	// ("make test is how this is proven") are both instructions to a future
	// run, whereas a gotcha or a decision is usually about the run that wrote
	// it. Kept small — 0.5, under retrieveMinScore — so it can only ever break
	// a tie between two entries with real signal, never promote noise.
	// Gotcha/decision/other/"" get nothing: a gotcha is often one-off, and
	// "other" is what an unlabelled record says about itself.
	retrieveKindBoost = 0.5

	// retrieveRecencyStep is the per-record slope of the recency term, and
	// retrieveRecencyCap is its ceiling: recencyTail = cap - step·(records
	// newer than this one), floored at 0, so it saturates 250 records back
	// (0.5 / 0.002) and everything older gets exactly 0.
	//
	// The cap is the whole point and it is stated because it is load-bearing.
	// Its value is picked against the OTHER additive terms: an entry with
	// neither a lexical match nor a path overlap can earn at most
	// retrieveKindBoost + retrieveRecencyCap = 0.5 + 0.4 = 0.9, strictly below
	// retrieveMinScore = 1.0. That one arithmetic fact is what makes it
	// impossible for "recent and well-labelled" to qualify as relevant on its
	// own — an irrelevant record's best case never reaches the ranked list, so
	// one old-but-exact hit cannot be buried by 200 new irrelevant ones. And
	// among entries that DID clear the floor, 0.4 is less than one idf·tf unit
	// of a rare-term match, so recency may break a tie and may not overrule
	// relevance. Uncapped, the newest record would always win and this file
	// would be a `tail -30` with extra steps.
	retrieveRecencyStep = 0.0016
	retrieveRecencyCap  = 0.4

	// retrieveMinScore is the floor an entry must clear to be presented as
	// RELEVANT. 1.0 is chosen against the scale BM25 produces here: a single
	// rare term at tf = 1 with no field boost lands near 0.9, so the floor
	// demands either a real match (a distinctive term, several terms, or a
	// field-boosted one) or a path overlap — and it is strictly above
	// retrieveKindBoost + retrieveRecencyCap, which is what makes "recent"
	// unable to qualify on its own. Nothing clearing the floor is not a failure:
	// see Ranked/Note.
	retrieveMinScore = 1.0

	// retrieveDefaultK is how many learnings a focus set asks for when it does
	// not say. Five is a handful a model can actually hold in mind, and it is
	// well inside the ~2 KiB relevance sub-budget Step 4 gives this block: a
	// learning is up to LearningBudget = 1 KiB of text, so a generous K would be
	// paid for by shrinking notes, which plan invariant 6 forbids.
	retrieveDefaultK = 5

	// retrieveMaxK clamps even an enthusiastic caller, for the same reason:
	// relevance must not crowd the notes slot out of the prompt.
	retrieveMaxK = 20

	// retrieveMaxFocusTerms caps the terms a focus set carries. The prompt or a
	// child goal can be thousands of words; every one of them tokenised would
	// turn a query into |terms| postings walks for words like "the" that idf
	// already prices at nothing. The cap keeps the query cheap and, because the
	// kept subset is chosen by (weight desc, term asc), reproducible.
	retrieveMaxFocusTerms = 64

	// retrieveMaxFocusPaths caps how many focus paths participate in overlap.
	// A dirty worktree is normally a dozen files; 32 is generous and bounds the
	// per-candidate overlap loop. Entries carry at most MaxPaths = 8 anyway.
	retrieveMaxFocusPaths = 32

	// retrieveMaxPathOverlap caps the overlap COUNT that is scored, not the
	// paths tracked: an entry naming all four focus files is not four times
	// more relevant than one naming three, and an unbounded additive term could
	// eventually outrank a rare exact-term match, which is the very failure
	// indexPathBoost's multiplicative design avoids. 3 focus files is already a
	// strong signal.
	retrieveMaxPathOverlap = 3

	// retrieveMaxTermWeight caps one term's focus weight. Mention-count is a
	// hint about salience, not a second ranking: saturation belongs on the
	// DOCUMENT side (indexK1), where it already lives, so a word repeated 40
	// times in a prompt must not weight 40 and outrank every path match.
	retrieveMaxTermWeight = 4

	// retrieveDefaultLimit / retrieveMaxLimit are QuerySpec.Limit's default and
	// clamp, matching compaction's list-search convention: 8 answers is what a
	// caller reads, 50 is what a --json dump can usefully carry, and both bound
	// the cost of Why computation.
	retrieveDefaultLimit = 8
	retrieveMaxLimit     = 50
)

// FocusSet is what "contextual" means here: the files and terms this run is
// actually about. Built ONCE at session start and reused for the whole run,
// because the injected block is part of the CACHED system prompt — re-ranking
// per turn would invalidate the prompt cache on every keystroke (and this
// package pins that rendering carries no clock).
//
// It is deliberately inert DATA, not a thing that discovers anything: the
// caller (cmd/late, internal/agent) owns where the dirty paths and the prompt
// came from, and Step 7 must be able to log the exact focus set that produced
// the exact injected block. A FocusSet value plus the log state determines the
// block, which is the property that makes a prompt-cache miss debuggable.
type FocusSet struct {
	// Paths are repo-relative files in play: dirty paths from git status, the
	// plan file, the ctx_files handed to a subagent. Stored in the CALLER's
	// order (order is meaningful: it is how "most recently touched" survives),
	// normalised on the query side by normaliseFocusPaths, never here. A caller
	// holding absolute paths (ctx_files always do) gets them converted by
	// DeriveFocusSet via RelativizePath — see FocusOptions.Root.
	Paths []string
	// Terms are weighted terms from the prompt / plan / child goal. Weights are
	// positive; a weight <= 0 vetoes a term without deleting it, which keeps a
	// focus map reusable (Index.Query honours the same rule).
	Terms map[string]int
	// K is how many learnings to surface (retrieveDefaultK when <= 0, clamped
	// to retrieveMaxK).
	K int
}

// FocusOptions is pure data the CALLER gathers. DeriveFocusSet runs no git,
// reads no config and imports nothing but the standard library: the git status,
// the plan file and the user prompt belong to cmd/late, not to this package.
// (Its one possible filesystem touch is RelativizePath's EvalSymlinks retry,
// which exists only because a path cannot be made repo-relative without
// knowing what the root's own name resolves to.)
//
// Keeping derivation data-shaped is also what keeps projectmem importable from
// internal/agent, whose subagent focus set comes from the child's goal and
// ctx_files: the package must not grow a dependency on git or on a TUI model to
// answer "what is this run about".
type FocusOptions struct {
	// Root: the project root used to make absolute paths repo-relative. It is
	// here because a fact is KEYED by a repo-relative path (NormalizePaths
	// refuses to store an absolute one) while every caller hands over absolute
	// ones: ctx_files arrive as /workspace/internal/tui/state.go, the CLI has a
	// cwd, an editor buffer has a filename. Without a root the mismatch is
	// silent and total — the child's focus set comes out empty and it falls
	// back to the session focus it was supposed to override.
	//
	// An EMPTY Root keeps today's behaviour exactly: absolute paths are dropped
	// by normaliseFocusPaths and nothing else changes.
	Root string
	// Paths: dirty files, the plan file, ctx files. With Root set, an absolute
	// path inside the project is converted by RelativizePath before
	// normalisation; a path outside it, or anything with a ".." segment, is
	// still dropped rather than repaired, so no caller can leak a home layout
	// into a shared memory query.
	Paths []string
	// Texts: the user's prompt, the plan file's body, the child's goal. Each is
	// tokenised with indexTerms; order affects only nothing at all, since
	// weighting is a count.
	Texts []string
	// K: how many to surface (0 = retrieveDefaultK).
	K int
}

// RelativizePath maps one path into the repo-relative form a learning is keyed
// by. It is the QUERY-SIDE half of NormalizePaths' storage rule: a fact is
// stored as "internal/tui/state.go" because a memory file must not leak a home
// layout, but the callers that want to find that fact hold
// "/workspace/internal/tui/state.go" (ctx_files, the CLI cwd, an editor buffer).
// Relativizing before normalising is the only way the two can ever meet;
// NormalizePaths itself stays as it is, because the STORAGE side must keep
// refusing absolutes for the reason written on it.
//
// Rules:
//
//   - both sides are cleaned before they are compared;
//   - a path that is NOT absolute is returned unchanged — it is already in the
//     form the index uses, and normaliseFocusPaths owns its canonicalisation;
//   - an empty root returns "": without a root an absolute path is unmappable,
//     and returning "" is honest while returning a "../…" guess would be a
//     bogus path that NormalizePaths would then have to reject anyway;
//   - a computed result of ".", "", or anything starting with ".." plus a
//     separator returns "" — the path is the root itself or outside it, and
//     neither is a file in play.
//
// The result is filepath.ToSlash'd, because stored paths are slash form.
//
// It is symlink-tolerant, deliberately at the cost of one filesystem call:
// if filepath.Rel fails or its result is rejected, it retries ONCE with
// filepath.EvalSymlinks applied to root and/or p on a best-effort basis (a side
// that cannot be resolved is skipped rather than treated as a failure). The
// real cases are macOS, where /tmp is a symlink to /private/tmp so a cwd under
// /tmp never Rel-matches a path the OS reported under /private/tmp, and a
// checked-out git worktree, where the worktree path and the path a tool derived
// from the main checkout differ by exactly one symlink hop. Without the retry
// those two environments would silently lose every focus path again.
//
// Apart from that bounded retry this does no IO and never reads the clock.
func RelativizePath(root, p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if !filepath.IsAbs(p) {
		return p // already repo-relative (or doomed); leave it to NormalizePaths
	}
	root = strings.TrimSpace(root)
	if root == "" {
		return "" // unmappable, and never a fabricated ".."
	}
	root = filepath.Clean(root)
	p = filepath.Clean(p)

	if rel, ok := relUnderRoot(root, p); ok {
		return rel
	}

	// Best-effort symlink retry: try both sides resolved, then each side on its
	// own. Order is fixed (not map-driven), so the answer is a function of the
	// two paths and the filesystem, never of iteration order.
	resolvedRoot, rootErr := filepath.EvalSymlinks(root)
	if rootErr != nil {
		resolvedRoot = ""
	}
	resolvedPath, pathErr := filepath.EvalSymlinks(p)
	if pathErr != nil {
		resolvedPath = ""
	}
	cands := make([][2]string, 0, 3)
	if resolvedRoot != "" && resolvedPath != "" {
		cands = append(cands, [2]string{resolvedRoot, resolvedPath})
	}
	if resolvedPath != "" {
		cands = append(cands, [2]string{root, resolvedPath})
	}
	if resolvedRoot != "" {
		cands = append(cands, [2]string{resolvedRoot, p})
	}
	for _, c := range cands {
		if rel, ok := relUnderRoot(c[0], c[1]); ok {
			return rel
		}
	}
	return ""
}

// relUnderRoot is the pure half of RelativizePath: filepath.Rel plus the
// rejection of everything that is not strictly inside the root. Lookup-free and
// filesystem-free so both attempts share one definition of "inside".
func relUnderRoot(root, p string) (string, bool) {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return "", false
	}
	if rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false // the root itself, or outside it
	}
	return filepath.ToSlash(rel), true
}

// relativizeFocusPaths applies RelativizePath to every caller path, dropping
// the ones that map to nothing and leaving relative entries exactly as they
// came. Caller order is preserved and no map is touched, so the output order is
// still the caller's ("dirtiest file first" survives to the overlap loop).
//
// With an empty root it is the identity on non-empty entries minus the ones
// RelativizePath refuses — i.e. exactly today's behaviour, since every absolute
// path then maps to "" and is dropped below.
func relativizeFocusPaths(root string, in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, raw := range in {
		p := RelativizePath(root, raw)
		if p == "" {
			continue
		}
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// DeriveFocusSet turns the caller's raw material into a FocusSet.
//
// It is pure in the sense that matters here: no git, no clock, no config, no
// state. The one filesystem touch on any of its paths is the bounded
// EvalSymlinks retry inside RelativizePath, and only for an absolute path that
// did not Rel-match (see there); with a relative path list or an empty Root it
// reads nothing at all. The weighting is a
// bag-of-words count with a per-term cap (retrieveMaxTermWeight — see there),
// then the retrieveMaxFocusTerms most-weighted terms are kept, chosen by
// (weight desc, term asc). The tie-break by term is not decoration: without it
// "the N best terms of this map" would be decided by Go's randomised map order
// and two runs of one binary on one prompt would inject different blocks,
// busting the prompt cache for no reason at all.
//
// Paths are relativized against o.Root FIRST and then normalised, so an
// absolute ctx_file becomes the repo-relative handle the index actually stores
// (FocusOptions.Root). Order is the caller's throughout: relativizeFocusPaths
// and normaliseFocusPaths both walk the input in order and use their maps for
// lookups only, so nothing iterated reaches the output.
//
// Generic words survive the cap (in prose "the" out-counts "disarmed"), and
// that is harmless: idf prices a corpus-wide word near zero, so a stopword
// taking a slot costs a slot and never takes a rank. Filtering a stopword list
// would instead delete the domain words that happen to be common ones.
func DeriveFocusSet(o FocusOptions) FocusSet {
	f := FocusSet{Paths: normaliseFocusPaths(relativizeFocusPaths(o.Root, o.Paths)), K: o.K}
	if f.K <= 0 {
		f.K = retrieveDefaultK
	}

	counts := make(map[string]int, 64)
	for _, text := range o.Texts {
		// indexTerms, not strings.Fields: identifier splitting is what makes a
		// prompt that mentions AutocompactDisarmed match a note that says only
		// "disarmed", and vice versa.
		for _, term := range indexTerms(text) {
			// Saturating add: the result is min(total, cap) whatever order the
			// texts arrive in.
			if v := counts[term] + 1; v > retrieveMaxTermWeight {
				counts[term] = retrieveMaxTermWeight
			} else {
				counts[term] = v
			}
		}
	}
	f.Terms = topTerms(counts, retrieveMaxFocusTerms)
	return f
}

// termWeightPair is a term and its weight in a sortable form (see topTerms).
type termWeightPair struct {
	term   string
	weight int
}

// topTerms reduces a term→count map to at most `keep` entries, highest weight
// first, ties broken by term ascending, and returns a fresh map.
//
// The intermediate slice + sort is the point: it is the only way to make "the
// top N of a map" a function of the map's CONTENT rather than of the iteration
// order Go happens to choose, and this package has a prompt-cache determinism
// contract. Returns nil for an empty input so FocusSet.Empty can see absence as
// a nil map rather than as an empty non-nil one.
func topTerms(counts map[string]int, keep int) map[string]int {
	list := make([]termWeightPair, 0, len(counts))
	for t, w := range counts {
		if w <= 0 || t == "" {
			continue
		}
		list = append(list, termWeightPair{term: t, weight: w})
	}
	if len(list) == 0 {
		return nil
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].weight != list[j].weight {
			return list[i].weight > list[j].weight
		}
		return list[i].term < list[j].term
	})
	if keep > 0 && len(list) > keep {
		list = list[:keep]
	}
	out := make(map[string]int, len(list))
	for _, p := range list {
		out[p.term] = p.weight
	}
	return out
}

// Empty reports whether the focus set says nothing at all about this run, which
// SelectForSession uses to take the "reproduce today's block" path instead of
// pretending to rank.
//
// It checks for USABLE content rather than len() > 0: a FocusSet hand-built
// from git status could carry only empty strings or only vetoed weights, and
// treating that as "focus" would spend a ranking pass to produce a Ranked=true
// answer whose every score is the recency tail. That is precisely the lie the
// Ranked flag exists to prevent.
func (f FocusSet) Empty() bool {
	for _, p := range f.Paths {
		if strings.TrimSpace(p) != "" {
			return false
		}
	}
	for term, w := range f.Terms {
		if w > 0 && strings.TrimSpace(term) != "" {
			return false
		}
	}
	return true
}

// k returns how many learnings the focus set asks for, always in
// 1..retrieveMaxK.
func (f FocusSet) k() int {
	k := f.K
	if k <= 0 {
		k = retrieveDefaultK
	}
	if k > retrieveMaxK {
		k = retrieveMaxK
	}
	return k
}

// queryTerms re-tokenises the focus set's terms with indexTerms and returns
// them as Index.Query's term→weight map.
//
// The re-tokenising is not redundant work: Index.Query lowercases its keys but
// deliberately does NOT split them (a weight is a statement about THAT term),
// so without this pass a focus term "AutocompactDisarmed" would look up the
// single token "autocompactdisarmed" and miss the note that mentions only
// "disarmed" — the exact miss indexTerms exists to prevent, re-introduced on
// the query side. Splitting here gives the whole family {autocompactdisarmed,
// autocompact, disarmed} the weight the caller gave the term.
//
// Weights saturate at retrieveMaxTermWeight whatever the accumulation order
// (min is associative and commutative), so a hand-built map with overlapping
// keys ("disarmed" AND "AutocompactDisarmed") cannot produce a term weight that
// dwarfs a path overlap.
func (f FocusSet) queryTerms() map[string]int {
	if len(f.Terms) == 0 {
		return nil
	}
	out := make(map[string]int, len(f.Terms)*2)
	for key, weight := range f.Terms {
		if weight <= 0 {
			continue // an explicit veto
		}
		if weight > retrieveMaxTermWeight {
			weight = retrieveMaxTermWeight
		}
		for _, part := range indexTerms(key) {
			if v := out[part] + weight; v > retrieveMaxTermWeight {
				out[part] = retrieveMaxTermWeight
			} else {
				out[part] = v
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// normalisedPaths is the focus set's paths in query-normalised form.
func (f FocusSet) normalisedPaths() []string {
	return normaliseFocusPaths(f.Paths)
}

// normaliseFocusPaths canonicalises caller paths: at most
// retrieveMaxFocusPaths, unique, in the CALLER's order.
//
// Each path goes through NormalizePaths — the writer's own normaliser, and the
// one ByPath applies — because that is what makes both sides meet: the SAME
// trim, ToSlash, "./" strip and PathBudget cut. It is applied to the QUERY and
// never to stored values, because NormalizePaths is not idempotent on its own
// output (truncateUTF8's "..." marker trips its own ".." rejection), so
// re-normalising stored paths would silently delete records. See ByPath.
//
// Absolute paths and ".." entries are dropped rather than repaired, exactly as
// the write path drops them: an absolute path cannot match a stored
// repo-relative one and would leak a home layout into whatever gets logged
// about the query. This is the LAST gate and it stays as strict as the writer,
// which is why absolute caller paths must be mapped BEFORE they get here —
// DeriveFocusSet does that with RelativizePath when FocusOptions.Root is set.
//
// Determinism note: no map is iterated — the `seen` map is lookup-only — so the
// output order is the caller's input order, which is meaningful (a caller may
// list its dirtiest file first).
func normaliseFocusPaths(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, retrieveMaxFocusPaths)
	seen := make(map[string]struct{}, len(in))
	for _, raw := range in {
		want := NormalizePaths([]string{raw})
		if len(want) == 0 {
			continue
		}
		p := want[0]
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
		if len(out) == retrieveMaxFocusPaths {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// QuerySpec is one pull-tier request. All fields are optional; the combinations
// are documented on Query, and the ordering of this struct has no meaning.
type QuerySpec struct {
	// Query is free text: prose, a symbol, a half-remembered error.
	Query string
	// Path narrows to the entries that name this file, matched ByPath.
	//
	// It is expected REPO-RELATIVE ("internal/tui/state.go"), because that is
	// the only form a stored path can take. A caller holding an absolute path —
	// a CLI cwd, an editor buffer, a ctx_file — must run it through
	// RelativizePath(root, p) first: NormalizePaths (and therefore ByPath)
	// rejects absolutes, so an unmapped "/workspace/x/y.go" is a filter that
	// matches nothing, reported as rejected rather than silently widened.
	Path string
	// Key narrows to one logical slot (NormalizeKey'd by ByKey, so "Build
	// Order" finds "build-order").
	Key string
	// Kind narrows to one kind (constraint|gotcha|decision|verification|
	// other). Unnormalised input is lowercased; an unknown kind matches
	// nothing, which is honest — ValidKind would have refused to store it.
	Kind string
	// Limit is clamped to 1..retrieveMaxLimit; 0 means retrieveDefaultLimit.
	Limit int
}

// Hit is one result: the record itself, its score, and why it was picked.
type Hit struct {
	Entry Learning
	Score float64
	// Why is human-readable provenance for the score, e.g.
	// "path:internal/tui/state.go term:disarmed kind:constraint". It exists for
	// `late project search -explain` and for the tool reply: a ranked list
	// nobody can explain is a list nobody trusts, and trust is the whole
	// argument for judge-free retrieval.
	Why string
}

// Result is a pull-tier answer. Ranked + Note are the honest-degradation pair
// (plan invariant 5, the expand_view.go FindArchives precedent): they say
// whether Hits are ordered by relevance at all, and why not.
type Result struct {
	Hits []Hit
	// Ranked is false for a recency fallback — never present those as
	// relevance-ordered, in a prompt or on a terminal.
	Ranked bool
	// Note explains why ranking was skipped, and/or that the scan was partial
	// ("searched the most recent N of the log …"). Joined with "; " and "" when
	// there is genuinely nothing to caveat.
	Note string
	// Total is the candidate count AFTER supersede collapse and dedup — the
	// population the hits were drawn from, pre-filters. Comparing it with
	// Scanned is how a surface shows how much of the log was shadowed.
	Total int
	// Scanned is how many records the one bounded read returned.
	Scanned int
	// Superseded is how many of those were shadowed by a newer record with the
	// same Key. This is the "Shadowed" count the plan wants `status` to report;
	// it is a read-time property of the log, not a stored one, so a caller that
	// wants it has to ask retrieval for it.
	Superseded int
}

// Selection is the ambient tier's answer: what to put in the prompt, already
// split into the block that may claim relevance and the block that may not.
//
// The split is the API. Step 4 renders Relevant under
// "## Learnings relevant to this task" ONLY when Ranked, and Recent under the
// existing "## Recent learnings" header, so a recency fallback is labelled
// recency by construction rather than by the renderer remembering to check.
type Selection struct {
	// Relevant clears the floor, best first, at most FocusSet.K entries.
	// nil whenever Ranked is false, including on an Empty() focus set.
	Relevant []Learning
	// Recent is the tail: oldest→newest (the order inject.go renders), with
	// superseded entries, duplicate facts and the Relevant ones removed, capped
	// at MaxLearnings — i.e. the newest MaxLearnings survivors of the scan.
	// Capped rather than "everything read" because a 20 000-record Recent slice
	// is not today's block and would just be truncated again downstream.
	Recent []Learning
	// Ranked says whether Relevant is a relevance claim (true) or nothing was
	// ranked (false, and Relevant is nil).
	Ranked bool
	// Note: why ranking was skipped, and/or that the scan was partial. "" when
	// the scan was complete and Ranked is true.
	Note string
	// Total is the candidate count after supersede/dedup; Scanned the records
	// the bounded read returned.
	Total   int
	Scanned int
}

// memoryScan is one bounded read of the log plus the collapsed candidate set,
// shared by both tiers so they cannot disagree.
//
// Its ordinal space is Index.Entries' (0-based, oldest first, NOT a line number
// in learnings.jsonl); `offset` maps an ordinal back into `entries`, which is
// what lets a hit carry its full Learning when EntryRef deliberately does not
// store Text. See Index.Entries on why ordinal 0 may be the oldest KEPT entry
// rather than the oldest record.
type memoryScan struct {
	entries []Learning // the window, oldest→newest, exactly as read
	ix      *Index     // never nil once bad == ""
	offset  int        // entries[offset+ord] is this ordinal's Learning

	cands []int // surviving ordinals, ASCENDING (log order)

	scanned    int
	superseded int
	dupes      int

	// limited records WHY the scan may be partial ("read window …", "index
	// truncated …"); empty means the scan saw everything readable.
	limited []string

	// bad is non-empty when the read failed: the scan is empty and bad is the
	// Note the caller must report. Never an error return value — see the file
	// header's UNBREAKABLE rule.
	bad string
}

// scanMemory does THE read and the collapse.
//
// One bounded read (rule 1): TailLearnings at retrieveMaxEntries/
// retrieveWindowBytes, both passed explicitly. Passing 0/0 would silently mean
// MaxLearnings = 30 inside a 256 KiB window — the injection window — and a
// search over the newest 30 records is a search that finds only what the prompt
// already shows. The explicit pair is the reason this function exists rather
// than each tier calling TailLearnings itself.
//
// Then LoadIndex gets that same widest slice, because LoadIndex caches what it
// is handed: fill the cache from a shallow read and every later deep query is
// answered shallowly out of a cache file that looks fresh.
func scanMemory(root string) memoryScan {
	entries, err := TailLearnings(root, retrieveMaxEntries, retrieveWindowBytes)
	if err != nil {
		// Rule 8: degrade to an empty memory with a Note. A missing file is not
		// this path (TailLearnings returns nil, nil for that); this is EACCES,
		// an EIO, or a directory that is not ours to read.
		return memoryScan{bad: "project memory could not be read; treating it as empty: " + err.Error()}
	}

	// ixTruncated records that the index handed to us covered fewer records than
	// exist, which is a partial-scan fact whatever caused it (rule 1: Index.
	// Truncated must reach the Note).
	var ixTruncated bool

	ix := LoadIndex(root, entries)
	// LoadIndex never returns nil, but a nil would panic on len() below and the
	// cost of defending is one line: never an error path, so nothing here may
	// become one.
	if ix == nil {
		ix = BuildIndex(entries)
	}

	// Depth check. A cached index stamped with the CURRENT fingerprint may
	// still have been built from a shallower read than ours — the fingerprint
	// pins the log's bytes, not the depth of whoever read them, and
	// TailLearnings' tails nest (30 records and 20 000 records of one log state
	// share one fingerprint). Scoring such an index would answer from 30 records
	// while reporting Scanned = 4000: exactly the silently partial answer this
	// file forbids. So rebuild in memory (cost: one pass, nothing written —
	// overwriting the cache with our own depth would only make the next
	// shallow caller rebuild in the other direction) and report it.
	if len(ix.Entries) != len(entries) || ix.Truncated {
		if ix.Truncated {
			// Index.Truncated cut in: keep that fact, then make the ordinal
			// space ours again.
			ixTruncated = true
		}
		rebuilt := BuildIndex(entries)
		rebuilt.Fingerprint = ix.Fingerprint
		ix = rebuilt
	}

	s := memoryScan{entries: entries, ix: ix, scanned: len(entries)}
	// Ordinal → entries index. BuildIndex keeps the NEWEST records when it
	// truncates, and any cached index from a TailLearnings tail is also the
	// newest N of that log state, so the offset arithmetic holds for both.
	s.offset = len(entries) - len(ix.Entries)

	// Report partiality from the log's own size (one stat, never a read): if
	// the file is bigger than the window, older records exist that nobody
	// looked at. Same for the entry cap.
	if info, err := os.Stat(LearningsPath(root)); err == nil && info.Size() > int64(retrieveWindowBytes) {
		s.limited = append(s.limited, fmt.Sprintf("the %s search window covered %d of the log's %d bytes",
			humanBytes(retrieveWindowBytes), len(entries), info.Size()))
	}
	if len(entries) >= retrieveMaxEntries {
		s.limited = append(s.limited, fmt.Sprintf("the %d-entry search cap was reached", retrieveMaxEntries))
	}
	if ixTruncated {
		s.limited = append(s.limited, fmt.Sprintf("the index was truncated at %d entries", indexMaxEntries))
	}

	// --- collapse (rule 2) ---------------------------------------------------
	//
	// Supersede first: Index.Superseded gives the shadowed ordinals (newest
	// record per Key wins; the log is never rewritten — plan invariant 1, and
	// the reason an update needs no compaction pass). Then de-duplicate
	// identical facts by Hash keeping the NEWEST, walking descending so the
	// newest record is the one that stays and the repeats are what get counted.
	//
	// Hash is the same normalised-text hash the WRITE path uses (dedupHash), so
	// "the same fact twice" means one thing across the whole package. Empty
	// hashes are skipped: "" means the text normalises to nothing, and such a
	// record is a duplicate of nothing by dedupHash's own rule — collapsing them
	// all into one would silently delete every blank-text line in the log.
	//
	// Superseded records are excluded from the dedup walk so a record is never
	// counted twice (once as shadowed, once as duplicate).
	shadowed := ix.Superseded()
	dup := make(map[string]struct{}, len(ix.Entries))
	keptDesc := make([]int, 0, len(ix.Entries))
	for ord := len(ix.Entries) - 1; ord >= 0; ord-- {
		if shadowed[ord] {
			s.superseded++
			continue
		}
		if h := ix.Entries[ord].Hash; h != "" {
			if _, seen := dup[h]; seen {
				s.dupes++
				continue
			}
			dup[h] = struct{}{}
		}
		keptDesc = append(keptDesc, ord)
	}
	// Reverse to ascending (log order): every consumer either wants log order
	// or sorts explicitly, and neither may depend on this walk's order.
	s.cands = make([]int, len(keptDesc))
	for i, ord := range keptDesc {
		s.cands[len(keptDesc)-1-i] = ord
	}
	return s
}

// learning resolves an ordinal back to the stored record. ok is false for an
// out-of-range ordinal, which can only mean a cache whose ordinal space is not
// ours — treated as "no such record", never as a panic and never as a hit.
func (s memoryScan) learning(ord int) (Learning, bool) {
	i := s.offset + ord
	if i < 0 || i >= len(s.entries) || ord < 0 || ord >= len(s.ix.Entries) {
		return Learning{}, false
	}
	return s.entries[i], true
}

// ref returns the index's facet view of an ordinal, or the zero EntryRef.
func (s memoryScan) ref(ord int) EntryRef {
	if ord < 0 || ord >= len(s.ix.Entries) {
		return EntryRef{}
	}
	return s.ix.Entries[ord]
}

// newestOrdinal is the highest ordinal in the scan — the recency reference
// point. It is a LOG POSITION, never a timestamp: AppendFact writes
// RFC3339Nano, which trims trailing zeros in the fractional part, so a textual
// compare of two TS values is not reliably chronological (see Index.Query on
// the same trap). The append-only log's order is the truth about which record
// came later.
func (s memoryScan) newestOrdinal() int { return len(s.ix.Entries) - 1 }

// partialNote reports a partial scan in the exact shape this file promises:
// "searched the most recent N of the log" plus the reason. "" when the scan was
// complete.
func (s memoryScan) partialNote() string {
	if len(s.limited) == 0 {
		return ""
	}
	return fmt.Sprintf("searched the most recent %d of the log (%s)", s.scanned, strings.Join(s.limited, ", "))
}

// countsNote reports the collapse, so a caller can say "1 superseded, 2
// duplicate facts dropped" without recomputing it. Query also carries Superseded
// as a field; Selection has no such field, which is why the counts ride in the
// Note there — the numbers are reported, never merely implied by a smaller
// Total. Zero components are omitted rather than printed as "0 duplicates", so a
// clean log contributes no noise to the Note.
func (s memoryScan) countsNote() string {
	switch {
	case s.superseded == 0 && s.dupes == 0:
		return ""
	case s.dupes == 0:
		return fmt.Sprintf("%d superseded", s.superseded)
	case s.superseded == 0:
		return fmt.Sprintf("%d duplicate fact%s dropped", s.dupes, plural(s.dupes))
	default:
		return fmt.Sprintf("%d superseded, %d duplicate fact%s dropped",
			s.superseded, s.dupes, plural(s.dupes))
	}
}

// plural is grammar for the notes above; "1 duplicate dropped" has to read
// properly because these notes are shown to people.
func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// joinNotes composes the Note from its parts, dropping empties. Notes are
// joined rather than overwritten so that a partial scan is still reported when
// ranking was also skipped — the two caveats are independent and dropping
// either one would make the result look more trustworthy than it is.
func joinNotes(parts ...string) string {
	kept := make([]string, 0, len(parts))
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			kept = append(kept, p)
		}
	}
	if len(kept) == 0 {
		return ""
	}
	return strings.Join(kept, "; ")
}

// humanBytes renders a byte count for a Note. Written here rather than pulled
// from a dependency: the notes are the only user-visible string in this file
// and a rounding library is not worth an import.
func humanBytes(n int) string {
	const mib = 1 << 20
	if n >= mib && n%(mib) == 0 {
		return fmt.Sprintf("%d MiB", n/mib)
	}
	if n >= 1024 && n%1024 == 0 {
		return fmt.Sprintf("%d KiB", n/1024)
	}
	return fmt.Sprintf("%d B", n)
}

// scored is one candidate's offline score plus the evidence for its Why.
type scored struct {
	ord   int
	score float64
	// paths are the focus paths this entry names, in focus order (so Why is
	// deterministic). Kept as data rather than a pre-joined string because only
	// the handful of returned hits ever need Why computed.
	paths []string
}

// bm25Scores runs the index once and fans the scores out per ordinal.
//
// It goes through Index.Query rather than re-implementing BM25 here: that
// function owns the tested formula, the field boost, the sorted-term
// accumulation and the deterministic tie-break, and duplicating it would create
// a second ranking for the same corpus. limit 0 means "no cap" because the cap
// here is the floor and K, not |terms| walks.
func (s memoryScan) bm25Scores(terms map[string]int) []float64 {
	out := make([]float64, len(s.ix.Entries))
	if len(terms) == 0 {
		return out
	}
	for _, h := range s.ix.Query(terms, 0) {
		if h.Ordinal >= 0 && h.Ordinal < len(out) {
			out[h.Ordinal] = h.Score
		}
	}
	return out
}

// recencyTail is the bounded ordinal-derived recency term. See
// retrieveRecencyStep/retrieveRecencyCap for why the ceiling sits below the
// score floor — in one sentence: recency may break a tie, never win.
func recencyTail(newest, ord int) float64 {
	d := newest - ord
	if d <= 0 {
		return retrieveRecencyCap
	}
	t := retrieveRecencyCap - retrieveRecencyStep*float64(d)
	if t < 0 {
		return 0
	}
	return t
}

// kindBoosted reports the kinds that earn retrieveKindBoost: the two that are
// instructions to a future run rather than news about the current one.
func kindBoosted(kind string) bool {
	return kind == KindConstraint || kind == KindVerification
}

// rankCandidates scores `ords` offline and returns them best first.
//
//	score = bm25 + pathOverlap·retrievePathBoost + kindBoost + recencyTail
//
// which is compaction's judge-free prior `lexical + 5*nameMatches + recency`
// (recall.go:475-482) with the two additions this corpus needs: a kind term,
// and a path overlap that works with zero query terms (the ambient tier's
// strongest signal is the file you are editing, not a keyword).
//
// DETERMINISM, which is why this function is written the way it is: this
// package has a prompt-cache determinism contract — inject.go's blockHeader
// pins that the injected block is byte-stable for stable inputs and
// inject_test.go TestRenderBlockDeterministic proves it, because the block is a
// cached system-prompt prefix and a rerank that flipped two equal candidates
// between turns would invalidate that prefix on every keystroke. So:
//
//   - `ords` arrives in ascending ordinal order from scanMemory, and the
//     candidate loop walks it in that order, so scores are accumulated in a
//     fixed order;
//   - path overlap is counted and reported by walking the focus-path list in
//     caller order (the map is lookup-only, never iterated), so a candidate's
//     Why cannot depend on map order;
//   - the final order is an explicit sort.SliceStable on (score desc, ordinal
//     desc), which is a TOTAL order — ordinal is unique — so there is no residue
//     for instability or for a future partial comparator to leak.
//
// It does not read the clock. It does not read the filesystem.
func (s memoryScan) rankCandidates(ords []int, terms map[string]int, focus []string) []scored {
	bm25 := s.bm25Scores(terms)

	// focus path → index, for lookups only. Collisions are impossible:
	// normaliseFocusPaths already de-duplicates.
	focusIndex := make(map[string]int, len(focus))
	for i, p := range focus {
		focusIndex[p] = i
	}

	newest := s.newestOrdinal()
	// Reused overlap scratch, reset from `touched` so the reset is O(matches)
	// rather than O(|focus|) per candidate. Its CONTENT never reaches an
	// output — only the order of `focus` does.
	matched := make([]bool, len(focus))
	touched := make([]int, 0, 8)

	out := make([]scored, 0, len(ords))
	for _, ord := range ords {
		ref := s.ref(ord)

		// pathOverlap: how many of the focus files this entry names, counted
		// against the entry's VERBATIM stored paths (which the writer already
		// normalised) compared with the normalised focus path. That is ByPath's
		// rule; re-normalising stored paths would drop records whose path was
		// truncated on the way in.
		touched = touched[:0]
		for _, stored := range ref.Paths {
			if i, ok := focusIndex[stored]; ok && !matched[i] {
				matched[i] = true
				touched = append(touched, i)
			}
		}
		overlap := len(touched)
		if overlap > retrieveMaxPathOverlap {
			overlap = retrieveMaxPathOverlap // caps the SCORE, not the evidence
		}

		score := bm25[ord] + float64(overlap)*retrievePathBoost
		if kindBoosted(ref.Kind) {
			score += retrieveKindBoost
		}
		score += recencyTail(newest, ord)

		var paths []string
		if len(touched) > 0 {
			// Collected in focus order for a deterministic Why.
			paths = make([]string, 0, len(touched))
			for i := range focus {
				if matched[i] {
					paths = append(paths, focus[i])
				}
			}
		}
		for _, i := range touched {
			matched[i] = false
		}
		out = append(out, scored{ord: ord, score: score, paths: paths})
	}

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].score != out[j].score {
			return out[i].score > out[j].score
		}
		return out[i].ord > out[j].ord // newer first, and then the order is total
	})
	return out
}

// why renders a hit's explanation: "path:a.go path:b.go term:x term:y
// kind:constraint".
//
// Terms are matched by re-tokenising the CANDIDATE (indexDocCounts, the writer's
// own field pooling) and reporting against the SORTED query term list — so the
// term order in Why is a property of the terms, not of the map that held them.
// Only the handful of hits actually returned get this treatment, which is why
// rankCandidates does not pay for it across all candidates.
func (s memoryScan) why(sc scored, terms []string) string {
	parts := make([]string, 0, len(sc.paths)+len(terms)+1)
	for _, p := range sc.paths {
		parts = append(parts, "path:"+p)
	}
	if len(terms) > 0 {
		if l, ok := s.learning(sc.ord); ok {
			counts := indexDocCounts(l)
			for _, t := range terms {
				if _, ok := counts[t]; ok {
					parts = append(parts, "term:"+t)
				}
			}
		}
	}
	if ref := s.ref(sc.ord); kindBoosted(ref.Kind) {
		parts = append(parts, "kind:"+ref.Kind)
	}
	if len(parts) == 0 {
		// A hit whose only contribution was recency. Reachable only on a
		// fallback path (the floor is above the whole recency term), and
		// reported as such rather than dressed up as a match.
		return "recency"
	}
	return strings.Join(parts, " ")
}

// sortedTerms lists a term map's keys in term order, for deterministic Why.
func sortedTerms(terms map[string]int) []string {
	out := make([]string, 0, len(terms))
	for t, w := range terms {
		if w > 0 {
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

// queryTermsOf tokenises QuerySpec.Query with the same splitter the index uses,
// so a search for "disarmed" finds "AutocompactDisarmed" and a search pasted
// from a stack trace splits into the identifiers that matter. Weights are
// mention counts, saturated (see retrieveMaxTermWeight).
func queryTermsOf(query string) map[string]int {
	words := indexTerms(query)
	if len(words) == 0 {
		return nil
	}
	out := make(map[string]int, len(words))
	for _, t := range words {
		if v := out[t] + 1; v > retrieveMaxTermWeight {
			out[t] = retrieveMaxTermWeight
		} else {
			out[t] = v
		}
	}
	return out
}

// clampLimit applies QuerySpec.Limit's 1..retrieveMaxLimit clamp. An
// out-of-range limit is clamped rather than rejected because Query never
// errors: a caller that passed -limit 5000 asked for a lot, and the honest
// answer is the most it is allowed, not a failure.
func clampLimit(limit int) int {
	if limit <= 0 {
		return retrieveDefaultLimit
	}
	if limit > retrieveMaxLimit {
		return retrieveMaxLimit
	}
	return limit
}

// applyFilters narrows the candidate set by Path/Key/Kind BEFORE any scoring.
//
// A path filter is the single most useful narrowing there is — "what do we know
// about internal/tui/state.go?" — and leaving it to scoring would return the
// best-scoring entries about some other file the query words happened to match.
// Filters are set algebra, not weights: intersect first, rank inside the
// remainder.
//
// It walks s.cands (ascending) and tests membership in maps built from
// ByPath/ByKey, so the result is ascending ordinal order with no map iteration
// anywhere near it.
func (s memoryScan) applyFilters(spec QuerySpec) (ords []int, applied []string) {
	var pathSet, keySet map[int]bool
	if p := strings.TrimSpace(spec.Path); p != "" {
		// ByPath applies NormalizePaths itself and returns nil for a path that
		// cannot be normalised (absolute, or containing ".."): an empty set is
		// therefore "this filter matches nothing", reported as such rather than
		// repaired into a broader match.
		pathSet = ordinalSet(s.ix.ByPath(p))
		if np := normaliseFocusPaths([]string{p}); len(np) > 0 {
			applied = append(applied, "path:"+np[0])
		} else {
			applied = append(applied, "path:"+p+" (rejected: not repo-relative)")
		}
	}
	if k := NormalizeKey(spec.Key); k != "" {
		keySet = ordinalSet(s.ix.ByKey(k))
		applied = append(applied, "key:"+k)
	}
	kind := strings.ToLower(strings.TrimSpace(spec.Kind))
	if kind != "" {
		applied = append(applied, "kind:"+kind)
	}
	if pathSet == nil && keySet == nil && kind == "" {
		return s.cands, nil
	}
	for _, ord := range s.cands {
		if pathSet != nil && !pathSet[ord] {
			continue
		}
		if keySet != nil && !keySet[ord] {
			continue
		}
		if kind != "" && s.ref(ord).Kind != kind {
			continue
		}
		ords = append(ords, ord)
	}
	return ords, applied
}

// ordinalSet converts a []int of ordinals into a lookup set. Lookup-only: no
// code iterates it, so it cannot influence an output order.
func ordinalSet(ords []int) map[int]bool {
	set := make(map[int]bool, len(ords))
	for _, o := range ords {
		set[o] = true
	}
	return set
}

// recencyHits returns the newest `limit` of ords, newest first, for every path
// where ranking was skipped. Score is 0 and Why says "recency": both are the
// renderer's cue that this list is not a relevance claim.
func (s memoryScan) recencyHits(ords []int, limit int, why string) []Hit {
	if len(ords) == 0 || limit <= 0 {
		return nil
	}
	start := len(ords) - limit
	if start < 0 {
		start = 0
	}
	hits := make([]Hit, 0, len(ords)-start)
	for i := len(ords) - 1; i >= start; i-- {
		l, ok := s.learning(ords[i])
		if !ok {
			continue
		}
		hits = append(hits, Hit{Entry: l, Score: 0, Why: why})
	}
	return hits
}

// Query is the pull tier: one search over project memory.
//
// Behaviour, in the order the branches are taken (each sets Ranked/Note
// honestly — rule 6):
//
//   - Query text supplied: BM25 over the terms plus path/kind/recency terms,
//     hits that clear retrieveMinScore, Ranked = true. The path filter, when
//     set, doubles as the path-boost focus path so a search scoped to a file
//     ranks that file's records first for a reason the Why shows.
//   - No query text but a filter set: the filter's matches, newest first,
//     Ranked = false. "What do we know about state.go" is a listing, not a
//     relevance judgement, and there is no judgement to make with no query.
//   - Nothing supplied at all: the newest Limit, Ranked = false, with a Note
//     saying it is not a search.
//   - Query text that scores nothing above the floor: the newest Limit of the
//     filtered set, Ranked = false, Note naming the floor. Rule 4 — the renderer
//     must never be able to label a recency fallback as relevance, and the only
//     way to guarantee that is to refuse to rank when there is nothing to rank.
//
// It never errors (rule 8): an unreadable memory is an empty Result plus a
// Note, the same law LoadState follows. Callers render "no memory" rather than
// failing a run over a file they only wanted to peek at.
func Query(root string, spec QuerySpec) Result {
	limit := clampLimit(spec.Limit)

	s := scanMemory(root)
	if s.bad != "" {
		return Result{Note: s.bad}
	}

	notes := []string{s.partialNote(), s.countsNote()}
	total := len(s.cands)
	res := func(hits []Hit, ranked bool, why string) Result {
		return Result{
			Hits:       hits,
			Ranked:     ranked,
			Note:       joinNotes(append(notes, why)...),
			Total:      total,
			Scanned:    s.scanned,
			Superseded: s.superseded,
		}
	}

	if total == 0 {
		return res(nil, false, "no learnings recorded yet")
	}

	ords, applied := s.applyFilters(spec)
	if len(ords) == 0 {
		return res(nil, false, "filters matched no learnings ("+strings.Join(applied, " ")+")")
	}

	terms := queryTermsOf(spec.Query)
	if len(terms) == 0 {
		// Rule 6: recency, never relevance, when there is nothing to score.
		why := "no query text: newest first, not ranked by relevance"
		if strings.TrimSpace(spec.Query) != "" {
			why = "query had no indexable terms: newest first, not ranked by relevance"
		} else if len(applied) == 0 {
			why = fmt.Sprintf("no query and no filter: the newest %d learnings, not a search", limit)
		} else {
			why = "filtered by " + strings.Join(applied, " ") + ", newest first, not ranked by relevance"
		}
		return res(s.recencyHits(ords, limit, "recency"), false, why)
	}

	// The path filter also acts as this search's focus path, so a scoped search
	// ranks the scoped file's records first for a score reason and not merely by
	// surviving a filter.
	var focus []string
	if p := strings.TrimSpace(spec.Path); p != "" {
		if np := normaliseFocusPaths([]string{p}); len(np) > 0 {
			focus = np
		}
	}

	ranked := s.rankCandidates(ords, terms, focus)
	n := 0
	for n < len(ranked) && n < limit && ranked[n].score >= retrieveMinScore {
		n++
	}
	if n == 0 {
		// Rule 4. Best score reported, so a user can tell "nothing matched"
		// from "nothing matched well" without a second -explain run.
		why := fmt.Sprintf("no candidate cleared the score floor (%g; best %g): newest first, not ranked by relevance",
			retrieveMinScore, ranked[0].score)
		return res(s.recencyHits(ords, limit, "recency"), false, why)
	}

	whyTerms := sortedTerms(terms)
	hits := make([]Hit, 0, n)
	for _, sc := range ranked[:n] {
		l, ok := s.learning(sc.ord)
		if !ok {
			continue // a cache with an ordinal space not ours: drop it, do not guess
		}
		hits = append(hits, Hit{Entry: l, Score: sc.score, Why: s.why(sc, whyTerms)})
	}
	return res(hits, true, "")
}

// SelectForSession is the ambient tier: what to inject, given this run's focus
// set. Called ONCE per session (rule 5) — the result feeds a cached prompt
// prefix, so calling it per turn would re-rank against a moving file set and
// invalidate that prefix; see FocusSet.
//
// On an Empty() focus set it returns Relevant == nil and Recent == the tail,
// which is what lets Step 4 delegate an empty focus set and reproduce today's
// block: the newest MaxLearnings survivors in log order. For a legacy log — no
// keys, and no duplicate hashes because the write path dedups inside its own
// window — that slice is exactly TailLearnings(root, MaxLearnings, …), same
// records, same order; keyed and duplicated records are the only lines it can
// drop, and those are the lines this step makes possible. Ranked is false and
// the Note says no focus set was supplied, so the renderer's header stays
// "## Recent learnings" rather than claiming relevance it did not compute.
//
// It never errors (rule 8): an unreadable memory selects nothing, which renders
// as "no memory", never as a broken run.
func SelectForSession(root string, f FocusSet) Selection {
	s := scanMemory(root)
	if s.bad != "" {
		return Selection{Note: s.bad}
	}

	// Notes carried by every return path: a partial scan and the collapse
	// counts are facts about the answer whatever branch it took.
	notes := []string{s.partialNote(), s.countsNote()}

	recent := func(exclude map[int]bool) []Learning {
		out := make([]Learning, 0, MaxLearnings)
		// Newest-first walk to collect the cap, then flip to log order, because
		// inject.go renders oldest→newest and dropping the OLDEST to fit a
		// budget is its existing policy.
		for i := len(s.cands) - 1; i >= 0 && len(out) < MaxLearnings; i-- {
			ord := s.cands[i]
			if exclude[ord] {
				continue
			}
			if l, ok := s.learning(ord); ok {
				out = append(out, l)
			}
		}
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}

	sel := func(relevant, recent []Learning, ranked bool, why string) Selection {
		return Selection{
			Relevant: relevant,
			Recent:   recent,
			Ranked:   ranked,
			Note:     joinNotes(append(notes, why)...),
			Total:    len(s.cands),
			Scanned:  s.scanned,
		}
	}

	if len(s.cands) == 0 {
		return sel(nil, nil, false, "no learnings recorded yet")
	}

	if f.Empty() {
		return sel(nil, recent(nil), false, "no focus set: recent tail, not ranked by relevance")
	}

	terms := f.queryTerms()
	focus := f.normalisedPaths()
	// A focus set that is all paths and all prose-free is still rankable: the
	// path term alone (3.0 per overlap) clears the floor, which is the point —
	// "this fact is about the file you are editing" is a relevance claim that
	// needs no keywords.
	ranked := s.rankCandidates(s.cands, terms, focus)

	k := f.k()
	n := 0
	for n < len(ranked) && n < k && ranked[n].score >= retrieveMinScore {
		n++
	}
	if n == 0 {
		// Rule 4, ambient form: nothing relevant, so inject recency and say
		// that is what it is. The renderer's contract (FindArchives) is that it
		// must not claim relevance while Ranked is false.
		why := fmt.Sprintf("nothing cleared the score floor (%g; best %g): recent tail only, not relevance",
			retrieveMinScore, ranked[0].score)
		return sel(nil, recent(nil), false, why)
	}

	relevant := make([]Learning, 0, n)
	exclude := make(map[int]bool, n)
	for _, sc := range ranked[:n] {
		l, ok := s.learning(sc.ord)
		if !ok {
			continue
		}
		relevant = append(relevant, l)
		exclude[sc.ord] = true
	}
	// Relevant first, Recent underneath it, with no entry in both: showing the
	// same fact twice costs budget and reads as two facts, which inflates the
	// apparent weight of whatever it is about.
	return sel(relevant, recent(exclude), true, "")
}
