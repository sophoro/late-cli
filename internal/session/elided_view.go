package session

import (
	"errors"
	"fmt"
	"strings"

	"late/internal/compaction"
)

// ElidedTextReader is the read side of an archived-run store: it can look an
// elided run's original back up by pointer id and nothing else.
//
// It is deliberately narrower than ElideStore, the write side the compaction
// walk consumes (NextID/Put/PutRecord): this file is a VIEW over runs that
// compaction already relocated — lookup plus presentation — and a view that
// could also Put would sit one accidental call away from mutating the archive
// it exists only to read. Two stores satisfy it today, which is why the
// richer labels below are reached by an optional assertion instead of being
// required here: *compaction.Store (file-backed, full records, GetRecord) and
// *session.CompactStore (the in-memory history store, text only). Get's
// second result is presence rather than emptiness, so a stored-but-empty
// original is distinguishable from a missing one.
type ElidedTextReader interface {
	Get(id string) (string, bool)
}

// elidedRecordStore is the optional richer read side: the record behind an
// id, carrying the labels a pointer line cannot always keep. It is asserted
// per lookup rather than demanded, because requiring it would lock this view
// out of the session's own in-memory store (whose PutRecord keeps only the
// text — see CompactStore) and buy nothing there.
//
// GetRecord hands back a COPY of the record, which is what lets the view read
// fields freely while the store stays untouched: the view never mutates what
// it is handed, and a copy means it could not corrupt the archive even if it
// did.
type elidedRecordStore interface {
	GetRecord(id string) (*compaction.Record, bool)
}

// ErrElidedRunNotFound is the sentinel behind a read of a pointer id the
// store no longer holds.
//
// It is a sentinel rather than a bare "unknown id" string because that state
// is expected, not exceptional: turn- and task-lifecycle records are purged
// on schedule, and a transcript outlives them every long session. A caller
// that has to distinguish "this run aged out" from "this call was malformed"
// — a TUI panel that offers to retry one and blames the user for the other —
// branches on errors.Is; the wrapped message still names the id.
var ErrElidedRunNotFound = errors.New("elided run is no longer in the store")

// normalizeElidedRef turns whatever a caller reasonably has in hand — a bare
// content id ("r:1a2b3c4d"), a legacy counter id ("elide-3"), either one
// padded with whitespace, or a whole [[elided …]] pointer line copied out of
// a transcript — into the store key.
//
// The rules mirror tool.expandIDFromArg exactly and on purpose: the
// model-facing expand tool and this view must resolve a reference the same
// way, or a pointer the model can expand would read "unavailable" in the
// human-facing surface, which is a bug nobody can reproduce from either side
// alone. Note what is NOT done: the "r:" prefix is not stripped. It is part
// of the content id (compaction.ContentID mints "r:<8hex>") and therefore
// part of the store key — a view that trimmed it would look up "1a2b3c4d",
// miss, and report every content-addressed run as purged. A pointer line
// that fails to parse is returned trimmed rather than empty so a caller's
// error text quotes what it was actually given.
func normalizeElidedRef(ref string) string {
	ref = strings.TrimSpace(ref)
	if strings.Contains(ref, "[[elided") {
		if p, ok := compaction.ParsePointer(ref); ok && p.ID != "" {
			return p.ID
		}
	}
	return ref
}

// ElidedRunReader streams one archived run's original text.
//
// It embeds *strings.Reader, so io.Reader, io.Seeker, io.ReaderAt and
// io.WriterTo — the whole interface set a pager, a diff tool or
// http.ServeContent might ask for — come attached to the snapshot instead of
// being re-derived per call, and the run's id and size travel with it for
// progress strings and "showing N bytes of …" headers. The embedded Reader
// is exported by embedding, so a caller wanting the raw seek behaviour has
// it.
type ElidedRunReader struct {
	*strings.Reader
	id    string
	bytes int
}

// NewElidedTextReader resolves id once against store and returns a reader
// over the original text it found — a whole archived run as an io.Reader.
//
// The lookup happens exactly once, here, and never on the read path. That
// snapshot is the point: the compaction store purges turn- and
// task-lifecycle records while a session is live, so a reader that consulted
// the store on every Read could serve the first half of a run and then fail
// mid-way because a Purge landed between two calls — leaving a half-written
// file, a hash of a partial document, or a diff against a truncated
// original. Resolving once makes the failure atomic and puts it where it
// belongs (the call that asked for the run), and lets Bytes answer without a
// second lookup.
//
// A nil store or an empty ref is a plain error — the request itself is
// malformed, there is nothing to have looked up. An unknown id reports
// ErrElidedRunNotFound wrapped with the id, so callers can branch on the
// condition while the message still names what was asked for. The ref is
// normalised first (see normalizeElidedRef), so a whole pointer line is as
// good an argument as the bare id.
func NewElidedTextReader(store ElidedTextReader, id string) (*ElidedRunReader, error) {
	if store == nil {
		return nil, errors.New("no elided-text store is wired — nothing to read")
	}
	key := normalizeElidedRef(id)
	if key == "" {
		return nil, errors.New("elided run id is required (use an id from an [[elided id=...]] pointer line)")
	}
	text, ok := store.Get(key)
	if !ok {
		return nil, fmt.Errorf("reading elided run %q: %w", key, ErrElidedRunNotFound)
	}
	return &ElidedRunReader{Reader: strings.NewReader(text), id: key, bytes: len(text)}, nil
}

// ID returns the store key the reader was built from — the normalised id,
// not the raw ref it was handed, so logs and filenames derived from it match
// the record the bytes actually came from.
func (r *ElidedRunReader) ID() string { return r.id }

// Bytes returns the size of the archived run the reader snapshots. It is
// measured once at construction, which means it can never disagree with what
// the reader goes on to serve: an expanding counter sampled from the store
// would.
func (r *ElidedRunReader) Bytes() int { return r.bytes }

// ElidedRecordInfo is one archived elided run seen through both lenses that
// describe it: the store's record (labels written when the bytes were
// archived) and the pointer line left in context (labels written when the
// run was cut). It is a presentation struct — it exists so a renderer can
// show a run without knowing which of the two sources is authoritative for
// each field.
//
// PRECEDENCE RULE, in one sentence: the record's own fields win, and the
// pointer's clauses are the fallback, field by field, with "winning" meaning
// "non-zero".
//
// Why that order, when the pointer is what the model was shown: neither
// source is reliably the fresher one, and each can be the only one that
// exists. A pointer outlives its record when the record's lifecycle expires
// and Purge evicts it — then the pointer's clauses are all a reader gets, and
// "unknown kind" is a worse answer than the kind the run was cut with. A
// record outlives or outdates its pointer in the other direction: pointers
// written before the bytes=/kind=/for= clauses existed carry none of them,
// while their records were always relabelled server-side (the record keeps
// ContentKind and Purpose even when the profile quarantines the run and the
// pointer is deliberately stripped of classification). Per-field fallback is
// also the only rule that survives a partial record — a legacy record has
// Bytes 0 and ContentKind "" but a real Summary, and a pointer may have
// bytes= without kind=. A single "trust the record wholesale" switch would
// throw away the pointer's half-populated clauses in exactly the legacy case
// the fallback exists for.
//
// The one exception is the line span: StartLine/EndLine come only from the
// pointer, because records carry no span at all — there is nothing for them
// to win with.
type ElidedRecordInfo struct {
	// ID is the store key: a content id ("r:<8hex>") or a legacy
	// counter id ("elide-<n>"). Never empty unless the ref itself was
	// unparseable, and it is the field that decides whether a lookup is
	// even attempted.
	ID string
	// Text is the run's original bytes when the store still holds them,
	// and "" after a purge — which is precisely why Found exists: an
	// empty Text and a missing run are different states a caller must
	// render differently.
	Text string
	// Description is the human-facing preview: the record's Summary, or
	// the pointer's quoted summary when the record has none (the same
	// text the pointer rendered in context, unescaped).
	Description string
	// StartLine is the 1-based first line the run occupied; 0 means no
	// pointer said (see the type doc for why only a pointer can).
	StartLine int
	// EndLine is the 1-based last line; 0 means unknown.
	EndLine int
	// Bytes is the run's size: the record's recorded Bytes, else the
	// length of Text when we have it, else the pointer's bytes= clause.
	// That order is the truth-for-the-bytes order — the record measured
	// the archive, Text is the archive, and the pointer only remembers
	// what it was told at elision time.
	Bytes int
	// Kind is the content kind in the shared SegmentKind vocabulary
	// ("text"|"json"|"log"|"stacktrace"|"table"|"code"|"diff"): the
	// record's ContentKind, else the pointer's kind=. It carries
	// compaction.SegmentKind rather than a local string so this view cannot
	// grow its own kind vocabulary and a renderer gets the same type the
	// classifier produced — Line passes it through unchanged. The zero
	// value "" means neither the record nor the pointer said, which is why
	// it stays a typed string instead of gaining an Unknown constant.
	Kind compaction.SegmentKind
	// Purpose is the short "what was it for" phrase (the for= clause
	// vocabulary — patch_applied, test_output, fenced_source, a stacktrace
	// headline): the record's Purpose, else the pointer's.
	Purpose string
	// Tokens is the run's estimated token count: the record's, else the
	// pointer's tokens=. A 0 here means neither source said, NOT that the
	// run was free — renderers should show nothing rather than "0".
	Tokens int
	// Found reports whether the store still holds this run. Labels can
	// be fully populated with Found false — that is the purged case: the
	// pointer describes what was lost, and Text is what is missing.
	Found bool
}

// ElidedRecordsFrom resolves refs into one ElidedRecordInfo per ref, in the
// order given, and never returns an error.
//
// No error is the whole design: this feeds a list view that must show every
// pointer the history mentions, including the ones whose records aged out.
// An error return would force the caller to choose between dropping rows and
// abandoning the view, and "unavailable" is a legitimate row — misses come
// back as entries with Found == false and whatever labels the ref itself
// carried, so a purged run still tells the reader what was lost. A nil store
// produces the same shape for every ref (labels, no text), which is what
// lets a surface render a history before a store has been opened.
//
// Each ref may be a bare id, an "r:"-prefixed content id, or a whole
// [[elided …]] pointer line of either the current or the pre-clause shape;
// all are normalised through compaction.ParsePointer (see
// normalizeElidedRef). An empty refs slice yields nil.
func ElidedRecordsFrom(store ElidedTextReader, refs []string) []ElidedRecordInfo {
	if len(refs) == 0 {
		return nil
	}
	out := make([]ElidedRecordInfo, 0, len(refs))
	for _, ref := range refs {
		out = append(out, elidedRecordFrom(store, ref))
	}
	return out
}

// elidedRecordFrom resolves one ref. Split out of ElidedRecordsFrom so the
// per-field precedence rule is stated once, in one straight-line function a
// reader can check against the type doc without tracking a loop.
func elidedRecordFrom(store ElidedTextReader, ref string) ElidedRecordInfo {
	key := normalizeElidedRef(ref)
	info := ElidedRecordInfo{ID: key}

	// Layer 1: what the pointer itself remembers. A ref that is not a
	// pointer line contributes nothing here, and every clause is optional
	// by construction, so a pre-clause pointer leaves the zero values.
	if p, ok := compaction.ParsePointer(ref); ok {
		if p.ID != "" {
			info.ID = p.ID
		}
		if p.Lines != nil {
			info.StartLine, info.EndLine = p.Lines[0], p.Lines[1]
		}
		info.Description = p.Summary
		info.Kind = p.Kind
		info.Purpose = p.Purpose
		info.Tokens = p.Tokens
		info.Bytes = p.Bytes
	}

	if store == nil || info.ID == "" {
		return info
	}

	// Layer 2: the record, when this store keeps records at all. The
	// assertion is the only way to reach ContentKind/Purpose/Bytes for a
	// store like *compaction.Store, and its absence (the in-memory
	// CompactStore) is a normal configuration, not a failure.
	var rec *compaction.Record
	if rs, ok := store.(elidedRecordStore); ok {
		if r, ok := rs.GetRecord(info.ID); ok {
			rec = r
		}
	}

	text, found := store.Get(info.ID)
	if rec != nil && text == "" {
		// A store whose Get declines but whose record carries the text
		// still has the bytes; showing them beats showing nothing.
		text = rec.Text
	}
	info.Text = text
	info.Found = found || rec != nil

	// Layer 3: overlay, per field — a record label replaces the pointer's,
	// an absent one leaves it standing (see the type doc for why neither
	// source can win wholesale). A missing record is not a failure either:
	// it is the purged-run case, where the pointer is all there is to say.
	if rec != nil {
		if rec.Text != "" {
			info.Text = rec.Text
		}
		if rec.Summary != "" {
			info.Description = rec.Summary
		}
		if rec.ContentKind != "" {
			info.Kind = compaction.SegmentKind(rec.ContentKind)
		}
		if rec.Purpose != "" {
			info.Purpose = rec.Purpose
		}
		if rec.Tokens != 0 {
			info.Tokens = rec.Tokens
		}
	}
	// Bytes has one rung the other labels do not: the record's own
	// measurement, else the size of the text we actually resolved, else the
	// pointer's remembered value. In-memory records written before Bytes
	// existed keep a zero there (persistLocked back-fills only the marshal
	// copy), and a store without a record lens never has one at all, so
	// len(Text) is what makes those runs report a real size — and it beats a
	// pointer clause measured against an older body. The pointer's clause
	// survives only when there is no text to measure: a purged run keeps the
	// size it advertised.
	switch {
	case rec != nil && rec.Bytes != 0:
		info.Bytes = rec.Bytes
	case info.Text != "":
		info.Bytes = len(info.Text)
	}
	return info
}

// GetElidedRecords resolves refs against store for this session — the method
// form of ElidedRecordsFrom, and the entry point callers holding a Session
// should use.
//
// It exists as a method for discoverability and for the shape every other
// store-touching Session method already has (CompactContext, EvictOldestTurns,
// TruncateOversizedToolResults, InjectRetrieved): the STORE stays a
// parameter, because a Session does not own one — main.go wires the single
// shared *compaction.Store that the root agent, every subagent and the
// expand tool all read, and history compaction may be handed the in-memory
// CompactStore instead. The ids, by contrast, come from the session's own
// history: refs is what ElidedRecordIDs pulled out of the transcript this
// session holds, so the pairing of "my pointers" with "the store you give
// me" is exactly the seam that keeps the session testable without a global.
//
// Like the function it delegates to, it never errors: a purged run is a row
// with Found == false, not a failed call.
func (s *Session) GetElidedRecords(store ElidedTextReader, refs []string) []ElidedRecordInfo {
	return ElidedRecordsFrom(store, refs)
}

// Line re-renders the run as a [[elided …]] pointer line, via the single
// writer of that format (compaction.PointerLine).
//
// Re-rendering rather than keeping the original line is what makes a pointer
// survive the round trip through this view: a run restored from an older
// transcript, or copied between sessions, may have had its description, size,
// kind or purpose updated by the record it was looked up in, and the stale
// line the transcript carried would hide that. Going through PointerLine also
// keeps the format in one place — this view does not get to invent a clause
// order ParsePointer cannot read (and a pointer no reader parses loses its
// id, which is worse than losing its labels). Unknown fields simply emit no
// clause, so a bare re-render of a pre-clause run reproduces the pre-clause
// bytes.
func (i ElidedRecordInfo) Line() string {
	return compaction.PointerLine(compaction.PointerInfo{
		ID:          i.ID,
		StartLine:   i.StartLine,
		EndLine:     i.EndLine,
		Bytes:       i.Bytes,
		Kind:        i.Kind,
		Purpose:     i.Purpose,
		Tokens:      i.Tokens,
		Description: i.Description,
	})
}

// ElidedRecordIDs returns the store ids of every [[elided …]] pointer in
// model-facing text, in order of appearance and de-duplicated.
//
// Order is what makes the result useful: it is the order the reader meets the
// pointers, so a list built from it lines up with the transcript instead of
// jumping around. Duplicates are collapsed because a compaction pass can
// legitimately leave the same run pointed at twice — the same oversized tool
// output re-summarised in a later message, or a history restored on top of
// itself — and a list view showing one row per mention would look like the
// run was archived repeatedly (it was not: content ids are
// content-addressed, so there is exactly one record). The first occurrence
// wins the position; ids are taken from compaction.FindPointers, so old and
// new pointer shapes are both recognised by the one parser that defines them
// rather than by a second regex this view could drift from.
func ElidedRecordIDs(text string) []string {
	ptrs := compaction.FindPointers(text)
	if len(ptrs) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(ptrs))
	out := make([]string, 0, len(ptrs))
	for _, p := range ptrs {
		if p.ID == "" || seen[p.ID] {
			continue
		}
		seen[p.ID] = true
		out = append(out, p.ID)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// elidedFailureMarkers are the substrings that make a free-form for= phrase
// name a failure rather than a routine output. A stacktrace's purpose IS its
// failure line (compaction.PurposeFor hands back failureLinePhrase), so it
// cannot be matched against a fixed list of phrases the way the log, diff,
// code, JSON and table purposes can — but it is still the single most
// important thing a view can flag, hence this coarse vocabulary test.
var elidedFailureMarkers = []string{"panic", "error", "exception", "traceback", "fatal", "fail"}

// Category returns a short display label for the run — "error",
// "test output", "patch", "source", … — derived from its Kind and Purpose.
//
// It is a LABEL OVER THE EXISTING CLASSIFICATION and nothing more, and the
// distinction is load-bearing: nothing here classifies, scores or
// re-derives content. Kind and Purpose were decided once, upstream, by
// compaction's classifier (SegmentKind) and PurposeFor, and Category only
// folds those two already-decided words into the coarser buckets a human
// scans. Consequently its result is never persisted and never fed to the
// gate or any scorer — collapsing a protected "diff" into a bucket and then
// letting that bucket drive an elide decision would launder the protected
// kinds out of existence, which is the opposite of why the buckets exist
// (they exist to answer "what did I lose?" in one word, not "should we
// keep this?"). It is pure, so a renderer may call it per row per frame.
//
// It deliberately does NOT reuse compaction.TypeOptions. That taxonomy is
// the LLM's — the eleven profile-question options the scoring client answers
// with, complete with criteria written for a model and a distribution it
// picks from — and Record.Profile is the only place it appears on a record.
// Reusing it here would mean a display bucket was absent whenever the
// profile call failed or was skipped (offline profiles, quarantine), i.e. a
// UI that goes blank on exactly the degraded path it is supposed to explain.
// These buckets are computed from what the classifier already knows locally,
// so they are always populated; the two vocabularies are allowed to agree on
// words like "error" and "test output" without one depending on the other.
//
// Purpose is consulted first because it is the more specific of the two
// signals — a "log" that was a test run's output is a test output, and the
// kind alone cannot say so — with the kind as the fallback and "unknown"
// reserved for a run where neither lens said anything.
func (i ElidedRecordInfo) Category() string {
	purpose := strings.ToLower(strings.TrimSpace(i.Purpose))
	kind := strings.ToLower(strings.TrimSpace(string(i.Kind)))

	// The fixed purpose phrases (compaction.PurposeFor's vocabulary, one
	// underscore-joined token each).
	switch purpose {
	case "test_output":
		return "test output"
	case "build_output":
		return "build output"
	case "command_output":
		return "command output"
	case "patch_applied", "diff_output":
		return "patch"
	case "fenced_source":
		return "source"
	case "json_document", "tabular_output":
		return "structured data"
	}

	// A free-form purpose phrase that names a failure outranks the kind:
	// "panic_runtime_error" says more than "log" or "text" does, and the
	// one thing a reader should never have to scan past is the run that
	// recorded something breaking.
	if purpose != "" {
		for _, marker := range elidedFailureMarkers {
			if strings.Contains(purpose, marker) {
				return "error"
			}
		}
	}

	switch kind {
	case "stacktrace":
		return "error"
	case "diff":
		return "patch"
	case "code":
		return "source"
	case "json", "table":
		return "structured data"
	case "log":
		return "log output"
	case "text":
		return "documentation"
	}
	return "unknown"
}
