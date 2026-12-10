package compaction

// expand_view.go is the human-facing read side of the archive: what is stored,
// how big it was, where it came from, and the exact line that gets it back.
//
// Everything here is METADATA-ONLY by design. The store holds whole run text —
// a 12 MB tool output is a perfectly legal record — and the surfaces this file
// feeds (a listing, a one-line explanation, a search result) answer questions
// ABOUT archived runs without ever rendering, excerpting or re-tokenising that
// text. The only function that hands the body out at all is
// WriteArchiveOriginal, and it deliberately puts the bytes in a file instead of
// a viewport.
//
// Ranking is delegated, not invented: FindArchives calls the existing Recall
// (BM25-lite shortlist + reranker) and falls back to Store.Search verbatim.
// There is no second scorer, prompt, cache or ordering function in this file.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	// DefaultListArchivedLimit bounds one listing. An archive is append-only
	// and a long session fills it fast, so "what did I compact?" answers with
	// the most recent page rather than an unbounded scroll — and rather than
	// a wall of ArchivedRef structs no caller can print.
	DefaultListArchivedLimit = 50
	// MaxListArchivedLimit keeps a long archive history from flooding a
	// terminal: an explicit -limit above it is clamped, not honoured, because
	// the ceiling protects the reader (the terminal) and not the producer.
	MaxListArchivedLimit = 500
)

// archiveMaxRecallK mirrors Recall's own legal K range (recall.go rejects
// k<1||k>10). FindArchives clamps to it so a caller asking for 200 archived
// hits still gets the ranked top 10 plus a lexical tail instead of an
// out-of-range error and a wholly unranked list. Kept as a local constant,
// with the bound restated in its doc, because Recall's range is validated
// inside the function rather than exported.
const archiveMaxRecallK = 10

// ArchivedRef is one archived run as a listing candidate: what it was, how big,
// where it came from, and the expand id that gets it back.
//
// It is a projection of Record, not a copy of it: the fields a caller needs to
// recognise and pick a run, and nothing that would make listing the whole store
// expensive. Note what is absent — the text itself, the profile, the segment
// ids. A listing of a store holding 12 MB of originals must stay a listing, so
// the body is fetched on demand through Store.GetRecord (the ranking path) or
// written to a file by WriteArchiveOriginal (the restore path).
type ArchivedRef struct {
	// ID is the expand pointer id: content-addressed ("r:<8hex>" /
	// "o:<8hex>") for runs this pipeline produced, or a legacy "elide-<n>".
	ID string
	// Kind names the producing path — elided_segment | tool_output | action |
	// oversized_tool — i.e. the RECORD, which is why it can share a value with
	// Content only by coincidence.
	Kind string
	// Content names what the CONTENT was (the pointer's own kind= vocabulary:
	// text|json|log|stacktrace|table|code|diff). "" when the record predates
	// the ContentKind field: unknown is rendered as absent, never as a guess.
	Content SegmentKind
	// Purpose is the pointer's for= phrase ("test_output", a stacktrace
	// headline): what the run was an output of.
	Purpose string
	// Tool is Origin.Source minus OriginSourceToolPrefix — the producing tool's
	// registry name. "" when the record did not come from a tool (a history
	// run's "history" source, or a legacy record with no Origin at all), which
	// is why the prefix test, not TrimPrefix alone, decides.
	Tool string
	// Tokens is the estimated token cost the run would have had in context.
	Tokens int
	// Bytes is the exact size of the archived original: Record.Bytes when the
	// record carries it, else len(Text). The fallback is free and is never a
	// re-read — Store.Records/GetRecord already copied the full text into
	// memory — so a legacy record reports its real size rather than 0.
	Bytes int
	// Summary is the record's stored pointer summary ("" for records written
	// before summaries; ExplainArchive falls back to the text in that case).
	Summary string
	// Hits and Expands are the usage ledger: how often the record was recalled
	// and how often its original was actually restored.
	Hits    int
	Expands int
}

// archivedRefOf projects one record onto a listing candidate. It is the single
// place that mapping happens, so the listing path (Store.Records) and the
// ranked path (RecallHit.Record, which embeds a Record value) render a run
// identically — a hit and a listing row for the same id never disagree about
// its size or its tool. rec is read, never mutated, and nil yields the zero
// ref.
func archivedRefOf(rec *Record) ArchivedRef {
	if rec == nil {
		return ArchivedRef{}
	}
	ref := ArchivedRef{
		ID:      rec.ID,
		Kind:    rec.Kind,
		Content: SegmentKind(rec.ContentKind),
		Purpose: rec.Purpose,
		Tokens:  rec.Tokens,
		Bytes:   rec.Bytes,
		Summary: rec.Summary,
		Hits:    rec.HitCount,
		Expands: rec.ExpandCount,
	}
	if strings.HasPrefix(rec.Origin.Source, OriginSourceToolPrefix) {
		ref.Tool = strings.TrimPrefix(rec.Origin.Source, OriginSourceToolPrefix)
	}
	if ref.Bytes == 0 {
		// Legacy record: the text is already in hand (see ArchivedRef.Bytes),
		// so measure it instead of quoting an unknown size.
		ref.Bytes = len(rec.Text)
	}
	return ref
}

// ListArchived returns the archive as listing candidates, in store order
// (first-appearance, the order Store.Records guarantees so two listings of the
// same store agree). It is the "what did compaction keep?" answer: bounded,
// deterministic, and metadata-only.
//
// limit <= 0 takes DefaultListArchivedLimit and any limit is clamped to
// MaxListArchivedLimit — a listing is for a human to read, so the caller's
// number is a preference, not a licence to dump the whole store into a
// terminal. A nil store (relocation never wired, or the store failed to open
// and the session degraded to none) yields nil: an empty archive is not an
// error condition, and every caller has a plain "nothing archived" line for it.
func ListArchived(store *Store, limit int) []ArchivedRef {
	if store == nil {
		return nil
	}
	if limit <= 0 {
		limit = DefaultListArchivedLimit
	}
	if limit > MaxListArchivedLimit {
		limit = MaxListArchivedLimit
	}
	records := store.Records()
	if len(records) == 0 {
		return nil
	}
	if len(records) > limit {
		records = records[:limit]
	}
	refs := make([]ArchivedRef, 0, len(records))
	for _, rec := range records {
		refs = append(refs, archivedRefOf(rec))
	}
	return refs
}

// ExplainArchive answers "what was this, and how do I get it back?" for one
// archived id, in one line.
//
// It reads metadata only: the record's labels, its sizes, its provenance, and a
// Summarise-bounded preview of the summary (falling back to the text only when
// the record predates summaries — Summarise stops at the first non-blank line,
// so even then it does not walk a 12 MB body). Conditional clauses are the
// whole shape of the line: an unknown is OMITTED rather than rendered as 0, "0
// B" or an empty parenthesised group, because a legacy record is unlabelled and
// not wrong, and a line full of zeros reads like the archive lost the run
// instead of never having been told about it.
//
// The line always ends with ExpandRestoreLine(id), so the restore instruction
// is present whatever else the record happens to carry.
//
// ok is false when the store is nil or the id is unknown — and only then. A
// caller must say "unknown archived id" plainly in that case rather than invent
// a description for something the store cannot confirm is there.
func ExplainArchive(store *Store, id string) (string, bool) {
	rec, ok := store.GetRecord(id)
	if !ok || rec == nil {
		return "", false
	}
	ref := archivedRefOf(rec)

	var clauses []string
	if ref.Kind != "" {
		clauses = append(clauses, ref.Kind)
	}
	if ref.Content != "" {
		clauses = append(clauses, string(ref.Content))
	}
	if ref.Bytes > 0 {
		clauses = append(clauses, archiveHumanBytes(ref.Bytes))
	}
	if ref.Tokens > 0 {
		clauses = append(clauses, archiveHumanTokens(ref.Tokens)+" tok")
	}
	if rec.Origin.Source != "" {
		source := rec.Origin.Source
		if rec.Origin.Ref != "" {
			source += " " + rec.Origin.Ref
		}
		clauses = append(clauses, source)
	}
	if ref.Purpose != "" {
		clauses = append(clauses, ref.Purpose)
	}
	if ref.Expands > 0 {
		clauses = append(clauses, fmt.Sprintf("expanded %d×", ref.Expands))
	}
	if ref.Hits > 0 {
		clauses = append(clauses, fmt.Sprintf("%d hits", ref.Hits))
	}

	preview := Summarise(ref.Summary, SummaryMaxChars)
	if preview == "" {
		preview = Summarise(rec.Text, SummaryMaxChars)
	}

	line := "archived " + strings.Join(clauses, " · ")
	if preview != "" {
		line += ` "` + preview + `"`
	}
	return line + " — " + ExpandRestoreLine(id), true
}

// FindArchives searches the archive for query and reports whether the refs came
// back RANKED, plus a one-line NOTE explaining otherwise.
//
// With a pipeline it uses Recall verbatim — BM25-lite shortlist, reranker,
// filters, budgeted text — so the archive search is the same ranking the agent
// sees, not a second approximation of it. K is the caller's limit clamped into
// Recall's legal 1..10 range (see archiveMaxRecallK).
//
// Honest degradation is the point, not a convenience: a reranker outage, a
// disabled decision backend, a query the scorer found nothing about, or an
// out-of-range limit must not cost the user their archive list. Every such path
// falls through to the lexical Store.Search and returns ranked == false with a
// note naming the reason, so the surface can print "lexical order" instead of
// silently presenting unranked hits as if they were ranked. Callers show the
// note verbatim; they must not relabel the result.
//
// A nil pipeline is the ordinary no-compaction-backend case, so it takes the
// same shape with no error: lexical order, note "no compaction pipeline —
// lexical order". A nil store yields no refs on every path (Store.Search and
// Recall are both nil-safe), which the caller renders as an empty archive.
func FindArchives(ctx context.Context, p *Pipeline, store *Store, query string, limit int) (refs []ArchivedRef, ranked bool, note string) {
	if limit <= 0 {
		limit = DefaultListArchivedLimit
	}
	if limit > MaxListArchivedLimit {
		limit = MaxListArchivedLimit
	}
	if p != nil {
		k := limit
		if k > archiveMaxRecallK {
			k = archiveMaxRecallK
		}
		hits, err := p.Recall(ctx, RecallParams{Query: query, K: k, Store: store})
		if err == nil && len(hits) > 0 {
			refs := make([]ArchivedRef, 0, len(hits))
			for i := range hits {
				refs = append(refs, archivedRefOf(&hits[i].Record))
			}
			return refs, true, ""
		}
		if err != nil {
			return lexicalArchives(store, query, limit), false,
				fmt.Sprintf("ranked recall unavailable (%v) — lexical order", err)
		}
		return lexicalArchives(store, query, limit), false,
			fmt.Sprintf("no ranked match for %q — lexical order", query)
	}
	return lexicalArchives(store, query, limit), false, "no compaction pipeline — lexical order"
}

// lexicalArchives is the fallback ordering: Store.Search's deterministic
// BM25-lite scoring, projected through the same ref builder the ranked path
// uses. Reaching for nothing else here is deliberate — the archive has exactly
// two orderings, the reranker's and this one.
func lexicalArchives(store *Store, query string, limit int) []ArchivedRef {
	records := store.Search(query, limit)
	if len(records) == 0 {
		return nil
	}
	refs := make([]ArchivedRef, 0, len(records))
	for _, rec := range records {
		refs = append(refs, archivedRefOf(rec))
	}
	return refs
}

// ExpandRestoreLine renders the restore instruction for one archived id.
//
// It is exactly "expand id=<id>" because that is the text the model already
// sees on a truncated hit ("… expand id=<id> for all", recall.go) and the text
// the transcript prints ("(expand id=<id>)"): what a user reads is what they
// type, with nothing to translate in between. Centralising it here means a
// wording change to the restore verb is one edit and every surface — listing,
// explanation, CLI hint — moves together.
func ExpandRestoreLine(id string) string {
	return "expand id=" + id
}

// WriteArchiveOriginal writes one archived record's verbatim text into dir as
// "late-expand-<sanitised id>.txt" (directory 0700, file 0600) and returns the
// path.
//
// Rationale: a multi-megabyte original belongs in a file, not a viewport. The
// whole reason compaction relocated the text is that it did not fit in context;
// printing it back into a terminal defeats the archive and loses the bytes to
// scrollback anyway. Spilling it gives the user a real artifact to open in an
// editor or diff against the working tree, and gives the caller a path to quote
// instead of a string to truncate. The text is written unmodified — no summary,
// no truncation, no trailing newline invented — so the file is the original.
//
// The id is untrusted input for file-naming purposes: it reaches here from a
// user argument, and SanitizePointerToken (which makes an id safe as a POINTER
// clause) leaves "/" and "." alone. So the id is rejected outright when it is
// empty, holds a path separator, contains "..", or is absolute, and the joined
// path is additionally verified to stay inside dir — belt and braces, because
// the consequence of one escape is silently writing outside the data directory.
//
// Errors: a nil store, an unknown id, an unsafe id, or any filesystem failure.
// Writing the same id twice replaces the earlier spill (the name is
// deterministic, so `late expand <id> -file` is idempotent per directory).
func WriteArchiveOriginal(store *Store, id, dir string) (string, error) {
	if store == nil {
		return "", fmt.Errorf("compaction: no compaction store to restore %q from", id)
	}
	if strings.TrimSpace(id) == "" {
		return "", fmt.Errorf("compaction: cannot write an archive original for an empty id")
	}
	if filepath.IsAbs(id) || strings.ContainsAny(id, `/\`) || strings.Contains(id, "..") {
		return "", fmt.Errorf("compaction: archive id %q is not a usable file name", id)
	}
	name := SanitizePointerToken(id)
	if name == "" || name == "." || name == ".." {
		return "", fmt.Errorf("compaction: archive id %q sanitises to an empty file name", id)
	}
	rec, ok := store.GetRecord(id)
	if !ok || rec == nil {
		return "", fmt.Errorf("compaction: unknown archived id %q", id)
	}
	if dir == "" {
		return "", fmt.Errorf("compaction: no directory to write the archive original into")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("compaction: create expand dir %s: %w", dir, err)
	}
	path := filepath.Join(dir, "late-expand-"+name+".txt")
	if !archivePathInside(dir, path) {
		return "", fmt.Errorf("compaction: archive id %q would write outside %s", id, dir)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", fmt.Errorf("compaction: write archive original %s: %w", path, err)
	}
	if _, err := f.WriteString(rec.Text); err != nil {
		_ = f.Close()
		return "", fmt.Errorf("compaction: write archive original %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("compaction: close %s: %w", path, err)
	}
	return path, nil
}

// archivePathInside reports whether path resolves inside dir (dir itself does
// not count — the caller writes a file, not the directory). Both sides are made
// absolute and cleaned first so a relative dir and a symlink-free-but-dotted
// join compare on the same footing.
func archivePathInside(dir, path string) bool {
	absDir, err := filepath.Abs(filepath.Clean(dir))
	if err != nil {
		return false
	}
	absPath, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return false
	}
	sep := string(os.PathSeparator)
	rel, err := filepath.Rel(absDir, absPath)
	if err != nil {
		return false
	}
	return rel != ".." && rel != "." && !strings.HasPrefix(rel, ".."+sep)
}

// archiveHumanBytes renders a byte count for a human line: "912 B", "18 KB",
// "3.4 MB", "1.2 GB". One decimal, with a pointless ".0" trimmed, because these
// appear inside a sentence and "18.0 KB" reads like a measurement nobody took.
// Bytes below 1024 stay exact — an archived fragment is often a few hundred
// bytes, and rounding it to "0 KB" would hide the run that is easiest to restore.
func archiveHumanBytes(n int) string {
	const (
		kb = 1 << 10
		mb = 1 << 20
		gb = 1 << 30
	)
	switch {
	case n < kb:
		return fmt.Sprintf("%d B", n)
	case n < mb:
		return archiveFixed(float64(n)/kb) + " KB"
	case n < gb:
		return archiveFixed(float64(n)/mb) + " MB"
	default:
		return archiveFixed(float64(n)/gb) + " GB"
	}
}

// archiveHumanTokens renders a token count compactly ("412", "4.6k", "1.2M"):
// token figures are estimates, so the precision a byte count earns would be
// false here, and a listing that quotes "4623 tokens" next to "18 KB" reads as
// if both were exact.
func archiveHumanTokens(n int) string {
	switch {
	case n < 1_000:
		return fmt.Sprintf("%d", n)
	case n < 1_000_000:
		return archiveFixed(float64(n)/1_000) + "k"
	default:
		return archiveFixed(float64(n)/1_000_000) + "M"
	}
}

// archiveFixed renders a magnitude with one decimal and drops a trailing ".0",
// so a round 18 KB says "18 KB" rather than "18.0 KB" while 3.4 MB keeps the
// digit that distinguishes it.
func archiveFixed(v float64) string {
	return strings.TrimSuffix(fmt.Sprintf("%.1f", v), ".0")
}
