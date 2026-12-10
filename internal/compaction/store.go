package compaction

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"late/internal/common"
	"late/internal/pathutil"
)

// RecordKindElidedSegment is the Kind of every record the elide paths
// write (reference store.py parity): a run of segments relocated out of a
// tool output or a history message.
const RecordKindElidedSegment = "elided_segment"

// RecordKindToolOutput is the Kind of the whole-output record the
// profiling gate stores alongside the elided runs (the reference's
// admit(): kind="tool_output", meta carries the aggregated profile, the
// extracted names and every segment id). It is what a later recall finds
// even after the harness compacts the output out of context.
const RecordKindToolOutput = "tool_output"

// RecordKindAction is the Kind of an observed write/edit tool call's verbatim
// arguments stored by ObserveToolCall (reference action_record()), so recall
// can hand back the agent's own earlier edits even after compaction or eviction.
const RecordKindAction = "action"

// OriginSourceToolPrefix prefixes the Origin.Source of records relocated
// from tool outputs: "tool:" + the tool's registry name (the pipeline's
// CompactToolOutput is the only writer on that path and always knows the
// tool it is compacting for).
const OriginSourceToolPrefix = "tool:"

// OriginSourceHistory is the Origin.Source of records relocated from
// session history by session.CompactContext: the walk scores whole
// messages and has no finer-grained ref to attribute the run to.
const OriginSourceHistory = "history"

// Origin names where a stored record's content came from (the reference
// store.py Origin). Turn is the conversation turn the content was produced
// in — turn plumbing does not exist anywhere in the port yet, so every
// writer leaves it 0 for now; the field is here so threading a turn
// through later is a one-line change per writer, not a schema migration.
type Origin struct {
	// Source is the producing surface: "tool:<name>" for tool outputs,
	// "history" for history-compaction runs.
	Source string `json:"source"`
	// Ref is an optional pointer into the source (a tool-call id, a
	// message index); empty when the writer has nothing stable to name.
	Ref string `json:"ref,omitempty"`
	// Turn is the conversation turn the content was produced in; 0 until
	// turn plumbing exists (see the type doc).
	Turn int `json:"turn"`
}

// Record is one entry of the elided-original store (the reference
// store.py Record): the full description of a relocated run, not just its
// text. ID is the pointer id the [[elided …]] line carries —
// content-addressed ("r:<8hex>", ContentID of the run text) for runs this
// pipeline produced, or a legacy "elide-<n>" counter id. The counters
// (ExpandCount/HitCount) are the expand-tool usage ledger Step 13's
// outcomes build on.
type Record struct {
	ID          string   `json:"id"`
	Text        string   `json:"text"`
	Kind        string   `json:"kind,omitempty"`
	Origin      Origin   `json:"origin"`
	Tokens      int      `json:"tokens"`
	CreatedTurn int      `json:"created_turn"`
	Summary     string   `json:"summary,omitempty"`
	SegmentIDs  []string `json:"segment_ids,omitempty"`
	ExpandCount int      `json:"expand_count"`
	HitCount    int      `json:"hit_count"`
	// Profile is the aggregated per-record profile the profiling gate
	// attaches (reference admit(): meta["profile"]) — type/role/lifetime
	// with distributions, the worst injection probability, and whether the
	// profile failed. Additive: legacy records simply lack it.
	Profile *ProfileAgg `json:"profile,omitempty"`
	// Names lists the literal names (paths, definitions, error types, test
	// names) ExtractNames pulled from the record text — the retrieval
	// vocabulary for a later recall. Additive.
	Names []string `json:"names,omitempty"`
	// FullOutputID links an elided-run record to its output's whole-record
	// companion ("o:<8hex>", RecordKindToolOutput): the fragment knows
	// where the full output lives. Additive.
	FullOutputID string `json:"full_output_id,omitempty"`
	// Lifecycle is the record's merged lifetime ("turn"|"task"|"session"|
	// "permanent"); Purge evicts turn/task records past their horizon and
	// never touches the other two. Additive.
	Lifecycle string `json:"lifecycle,omitempty"`
	// TaskID names the task a "task"-lifecycle record belongs to; Purge
	// with that task id evicts it. Additive; empty = no task affinity.
	TaskID string `json:"task_id,omitempty"`
	// Bytes is the exact byte size of Text — what the pointer's bytes=
	// clause carried, kept on the record so the archived size survives even
	// when the pointer is stripped from a transcript. Additive: legacy lines
	// have no key, and persistLocked back-fills an unset value from
	// len(Text) on the marshal copy only, so a record written before this
	// field existed re-emits exactly the bytes it had before.
	Bytes int `json:"bytes,omitempty"`
	// ContentKind is the SEGMENT classification of the archived text —
	// a SegmentKind string ("text"|"json"|"log"|"stacktrace"|"table"|
	// "code"|"diff"), the pointer's own kind= vocabulary. It is deliberately
	// NOT the Kind field: Kind names the RECORD (elided_segment /
	// tool_output / action), ContentKind names the content, so a
	// tool_output and the elided runs cut from it can share a ContentKind
	// while keeping different Kinds. It is not part of classifyRecord's
	// record-kind vocabulary and never feeds scoring. Additive.
	ContentKind string `json:"content_kind,omitempty"`
	// Purpose is what the run was an output of, in the pointer's own
	// vocabulary — the for= clause (PurposeFor's phrase, e.g.
	// "test_output" or a stacktrace headline). Like ContentKind it is the
	// content's label, not the record's, and unlike the pointer it is NOT
	// suppressed when the profile quarantines the run: the record is
	// server-side, only the model-facing pointer keeps classification out.
	// Additive.
	Purpose string `json:"purpose,omitempty"`
}

// Record lifetimes (the reference types.Lifecycle). "session" (the default)
// and "permanent" are never purged; "turn" records age out behind the
// current turn and "task" records die with their task.
const (
	LifecycleTurn      = "turn"
	LifecycleTask      = "task"
	LifecycleSession   = "session"
	LifecyclePermanent = "permanent"
)

// Store holds the original text of elided runs, keyed by pointer id, so the
// expand tool can retrieve what compaction removed. It is safe for
// concurrent use: the root agent and every subagent share one store.
//
// Records: the store keeps full Records — text, kind, origin, token count,
// pointer summary, contributing segment ids, and the expand/hit counters —
// not just strings. Get still returns the record's text so the legacy read
// side (tool.ExpandStore, session.ElideStore, Reconstruct) works unchanged;
// GetRecord exposes the rest (Step 13 outcomes and Step 17 retrieval read
// it). An empty Kind defaults to RecordKindElidedSegment when stored.
//
// Persistence: NewStore() is purely in-memory (tests, shadow mode — nothing
// stored there anyway). OpenStore(path) backs the store with an append-only
// JSONL file (0600, parent directories 0700): every Put/PutRecord that
// creates a record and every Touch that bumps a counter appends ONE line —
// a single Write call on an O_APPEND descriptor while holding the mutex, so
// a reader (including another late process) only ever sees whole lines,
// exactly like ShadowLog.Append. Loading is last-writer-wins per id: Touch
// re-appends the whole record rather than a delta line (a few wasted bytes
// per touch in exchange for one append path), and content-addressed ids
// make duplicate puts the exception. Lines that fail to parse are skipped,
// so a torn trailing line — the only damage a crash mid-append can leave —
// cannot poison the records written before it (OpenStore also terminates a
// torn tail so the next append cannot weld itself onto it).
//
// Ids are content-addressed for runs produced by this pipeline
// (ContentID, "r:<8hex>"); the legacy counter (NextID, "elide-<n>") remains
// only so pointers minted by older builds still resolve — on a reloaded
// store the counter resumes past every legacy id already on disk, keeping
// the minted keys distinct. Put is idempotent: storing under an id that
// already exists keeps the first record and appends nothing — two
// compactions of identical text share one record instead of duplicating it,
// and legacy ids, being unique per NextID call, never collide anyway.
//
// Persistence is best-effort by contract: an append failure leaves the
// in-memory record intact (the session keeps working; only cross-restart
// persistence for that record is lost) and is not reported — the no-error
// shape matches Put's existing signature, and open-time failures are where
// callers warn and degrade to the in-memory store. The backing file is
// deliberately never fsynced and no descriptor is held between appends
// (each persist opens, writes, and closes): a process crash can lose at
// most the records of the appends still in the OS page cache, and the
// torn-tail repair below covers the mid-line residue. Durability against a
// machine crash is accepted debt for an append-only JSONL log of
// re-retrievable originals — exactly the trade ShadowLog.Append makes.
type Store struct {
	mu      sync.Mutex
	records map[string]*Record
	// order lists the ids in first-appearance order, so Records() is
	// deterministic (map iteration is not; last-writer-wins loads keep the
	// first position).
	order []string
	// next backs the legacy NextID counter.
	next int
	// path is the JSONL backing file; "" is in-memory only.
	path string
	// shadow is the outcome log the expand tool attributes expand outcomes
	// through (Step 13): wiring attaches the session's shadow log with
	// WithShadowLog, and the expand tool — the only expand path — reads it
	// back to append one outcome per record id and per contributing segment
	// id. nil (the default) disables outcome logging: the expand tool skips
	// it silently.
	shadow *ShadowLog
}

// NewStore returns an empty in-memory original-text store.
func NewStore() *Store {
	return &Store{records: make(map[string]*Record)}
}

// DefaultStorePath returns the record store location:
// ~/.local/share/late/compaction-store.jsonl, resolved through
// pathutil.LateDataDir (mirroring DefaultShadowPath; Windows keeps everything
// under the config dir).
func DefaultStorePath() (string, error) {
	dir, err := pathutil.LateDataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "compaction-store.jsonl"), nil
}

// OpenStore opens the record store at path, loading previously persisted
// records (last-writer-wins per id) so [[elided …]] pointers in resumed
// sessions still resolve after a restart. The parent directory is created
// 0700 if missing; the file itself is created 0600 on first append. A
// missing file is an empty store, not an error (nothing persisted yet); an
// empty path keeps the store in-memory (NewStore). Callers that cannot
// afford a failure degrade to NewStore() with a warning.
func OpenStore(path string) (*Store, error) {
	if path == "" {
		return NewStore(), nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("compaction: create store dir %s: %w", dir, err)
	}
	s := NewStore()
	s.path = path
	s.repairTornTail()
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

// Path returns the backing file path ("" when the store is in-memory).
func (s *Store) Path() string {
	if s == nil {
		return ""
	}
	return s.path
}

// WithShadowLog attaches l as the store's outcome log and returns the store
// for call-site chaining: the expand tool reads it back through ShadowLog
// and appends one "expand" outcome per record id and per contributing
// segment id on every retrieval — the reference pipeline.py expand()
// attribution that ShadowLog.FalseNegativeRate and the replay table's
// still-missed column are built on. A nil log (or a nil store) is accepted
// and simply disables outcome logging, mirroring how a nil shadow log
// disables decision logging on the pipeline. Wiring calls this once at
// startup, before any agent can run a tool call.
func (s *Store) WithShadowLog(l *ShadowLog) *Store {
	if s == nil {
		return s
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shadow = l
	return s
}

// ShadowLog returns the store's attached outcome log, or nil when none was
// set (the expand tool skips outcome logging then).
func (s *Store) ShadowLog() *ShadowLog {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shadow
}

// Get returns the original text stored for id — the record's Text field, so
// the pre-Record call sites (the expand tool, Reconstruct, the session's
// ElideStore read side) keep working unchanged. A nil store — or an unknown
// id — reports ("", false); the expand tool turns the miss into an
// "unknown elided id" error result.
func (s *Store) Get(id string) (string, bool) {
	rec, ok := s.GetRecord(id)
	if !ok {
		return "", false
	}
	return rec.Text, true
}

// GetRecord returns a snapshot of the record stored for id. The returned
// pointer names a copy (including the segment-id slice), so callers can
// read it without racing Touch's counter updates. A nil store — or an
// unknown id — reports (nil, false).
func (s *Store) GetRecord(id string) (*Record, bool) {
	if s == nil {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[id]
	if !ok {
		return nil, false
	}
	snap := *rec
	snap.SegmentIDs = cloneStrings(rec.SegmentIDs)
	return &snap, true
}

// FindToolOutputByCallID returns the stored whole-output record (Kind ==
// RecordKindToolOutput) whose Origin.Ref equals callID, if any.
func (s *Store) FindToolOutputByCallID(callID string) (*Record, bool) {
	if s == nil || callID == "" {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range s.order {
		rec, ok := s.records[id]
		if !ok {
			continue
		}
		if rec.Kind == RecordKindToolOutput && rec.Origin.Ref == callID {
			snap := *rec
			snap.SegmentIDs = cloneStrings(rec.SegmentIDs)
			return &snap, true
		}
	}
	return nil, false
}

// Records returns snapshots of every record in first-appearance order (a
// nil store yields nil). Like GetRecord, each pointer names a copy safe to
// read without the lock.
func (s *Store) Records() []*Record {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Record, 0, len(s.order))
	for _, id := range s.order {
		rec, ok := s.records[id]
		if !ok {
			continue // records and order move together; defensive only
		}
		snap := *rec
		snap.SegmentIDs = cloneStrings(rec.SegmentIDs)
		out = append(out, &snap)
	}
	return out
}

// searchWordRe is the reference store's _WORD (`\w+` with UNICODE): runs of
// letters, digits and underscores. Case is folded with ToLower — the
// reference uses str.casefold, which agrees with ToLower on everything
// tool output realistically contains.
var searchWordRe = regexp.MustCompile(`[\p{L}\p{N}_]+`)

// bm25K1 is the reference store's BM25-lite saturation constant.
const bm25K1 = 1.2

// Search is the BM25-lite prefilter over every record's summary+text (the
// reference store.search): deterministic, no model call — the ranking
// that matters happens later (recall reranks with the scorer). Ordering:
// descending score, then oldest-first (created_turn), then id, so equal
// scores are stable across processes. limit <= 0 means no cap. A query
// without word characters or an empty store yields nothing.
func (s *Store) Search(query string, limit int) []*Record {
	if s == nil {
		return nil
	}
	terms := searchTerms(query)
	if len(terms) == 0 {
		return nil
	}
	records := s.Records()
	if len(records) == 0 {
		return nil
	}
	tokenised := make([]map[string]int, len(records))
	for i, r := range records {
		counts := map[string]int{}
		for t := range searchTerms(r.Summary + "\n" + r.Text) {
			counts[t]++
		}
		tokenised[i] = counts
	}
	total := float64(len(records))
	type row struct {
		score float64
		rec   *Record
	}
	var scored []row
	for i, rec := range records {
		score := 0.0
		for term := range terms {
			frequency := tokenised[i][term]
			if frequency == 0 {
				continue
			}
			documentFrequency := 0
			for _, counts := range tokenised {
				if counts[term] > 0 {
					documentFrequency++
				}
			}
			idf := math.Log(1 + total/float64(documentFrequency))
			score += idf * float64(frequency) / (float64(frequency) + bm25K1)
		}
		if score > 0 {
			scored = append(scored, row{score: score, rec: rec})
		}
	}
	sort.SliceStable(scored, func(i, j int) bool {
		a, b := scored[i], scored[j]
		if a.score != b.score {
			return a.score > b.score
		}
		if a.rec.CreatedTurn != b.rec.CreatedTurn {
			return a.rec.CreatedTurn < b.rec.CreatedTurn
		}
		return a.rec.ID < b.rec.ID
	})
	if limit > 0 && len(scored) > limit {
		scored = scored[:limit]
	}
	out := make([]*Record, len(scored))
	for i, r := range scored {
		out[i] = r.rec
	}
	return out
}

// searchTerms tokenises and case-folds text for Search.
func searchTerms(text string) map[string]bool {
	words := searchWordRe.FindAllString(text, -1)
	if len(words) == 0 {
		return nil
	}
	out := make(map[string]bool, len(words))
	for _, w := range words {
		out[strings.ToLower(w)] = true
	}
	return out
}

// Put stores text under id. Idempotent: an existing id keeps its first
// record (see the Store doc). A nil store is a no-op. The synthesized
// record carries the default kind, an estimated token count, and the
// pointer summary — Put is the metadata-free legacy entry point; writers
// that know more (the pipeline and the history walk) use PutRecord. An
// empty id or empty text is a no-op: an idless record is unreachable through
// any pointer, and an empty original has nothing to reconstruct — storing
// either would only pollute the digest and the record order.
func (s *Store) Put(id, text string) {
	if s == nil || id == "" || text == "" {
		return
	}
	s.PutRecord(Record{
		ID:      id,
		Text:    text,
		Tokens:  common.EstimateTokenCount(text),
		Summary: Summarise(text, SummaryMaxChars),
	})
}

// PutRecord stores rec under rec.ID — the origin-threaded write side. The
// pipeline's CompactToolOutput writes Origin{Source: "tool:<name>"} with
// the run's token count, summary, and contributing segment ids; the
// session's history walk writes Origin{Source: "history"}. Idempotent like
// Put: an existing id keeps its first record and appends nothing. A record
// with an empty id or empty text is a no-op (see Put). A nil store is a
// no-op.
func (s *Store) PutRecord(rec Record) {
	if s == nil || rec.ID == "" || rec.Text == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if stored, inserted := s.upsertLocked(rec, false); inserted {
		_ = s.persistLocked(*stored)
	}
}

// PutRecordChecked stores rec under rec.ID and returns any backing-file
// persistence error. If persistence fails for a newly inserted record, the
// in-memory insertion is rolled back so callers never emit pointers to
// non-durable records.
func (s *Store) PutRecordChecked(rec Record) error {
	if s == nil || rec.ID == "" || rec.Text == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, inserted := s.upsertLocked(rec, false)
	if !inserted {
		return nil
	}
	if err := s.persistLocked(*stored); err != nil {
		s.deleteLocked([]string{rec.ID})
		return err
	}
	return nil
}

// Touch bumps an existing record's counters — expand when the expand tool
// retrieved the original, hit when the content was used after retrieval
// (the reference store's touch; Step 13's expand outcomes build on these).
// It reports whether the record exists; a nil store or unknown id is a
// no-op. With both flags false it is a pure existence check. The updated
// record is re-appended whole when the store is file-backed
// (last-writer-wins on load, so counters survive restarts) — the simplest
// crash-atomic update, documented on the Store type.
func (s *Store) Touch(id string, expand, hit bool) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[id]
	if !ok {
		return false
	}
	if expand {
		rec.ExpandCount++
	}
	if hit {
		rec.HitCount++
	}
	if expand || hit {
		_ = s.persistLocked(*rec)
	}
	return true
}

// Len reports how many records the store holds (tests and diagnostics).
func (s *Store) Len() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.records)
}

// Bytes reports how many bytes of original text the store still holds: the
// sum of Record.Bytes over every live record, where a zero (legacy) value
// counts len(Text) — the same fallback persistLocked uses on the way to disk,
// so the number is the same whether or not the record was written before the
// field existed. This is the live footprint the TUI quotes ("N KB of originals
// still expandable"); it is the archived text only, not the JSONL file's size
// (which also carries pointers, tombstones and re-appended counter lines).
//
// "Live" means reachable through s.order — the ordering Records(),
// FindToolOutputByCallID and Purge walk — not merely present in s.records.
// Every write keeps the two collections together, but the order is the
// authority on what a caller can still expand: an id the index holds while the
// order does not is a record no pointer can reach (a purge tombstone replayed
// from a file-backed log is the case in point — the record line it names stays
// in the append-only file, which is replay semantics, not a leak). Summing the
// map would quote such a record's archived bytes as "still expandable";
// iterating the order and looking each id up keeps Bytes() agreeing with
// Purge() whatever the index holds.
func (s *Store) Bytes() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	total := 0
	for _, id := range s.order {
		rec, ok := s.records[id]
		if !ok {
			continue // records and order move together; defensive only
		}
		if rec.Bytes != 0 {
			total += rec.Bytes
			continue
		}
		total += len(rec.Text)
	}
	return total
}

// Purge evicts records by lifecycle (the reference store.purge): "turn"
// records created strictly before `turn`, and "task" records belonging to
// `taskID` (an empty taskID leaves task records alone — a task that cannot
// be named cannot end). "session" and "permanent" are never touched. The
// file-backed store appends a tombstone line naming the evicted ids, so a
// reload replays the eviction; Purge returns how many records went.
func (s *Store) Purge(turn int, taskID string) int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var doomed []string
	for _, id := range s.order {
		rec, ok := s.records[id]
		if !ok {
			continue
		}
		if (rec.Lifecycle == LifecycleTurn && rec.CreatedTurn < turn) ||
			(rec.Lifecycle == LifecycleTask && taskID != "" && rec.TaskID == taskID) {
			doomed = append(doomed, id)
		}
	}
	if len(doomed) == 0 {
		return 0
	}
	sort.Strings(doomed) // deterministic tombstone lines
	s.deleteLocked(doomed)
	s.persistPurgeLocked(doomed)
	return len(doomed)
}

// deleteLocked removes the ids from the index and the order list. Caller
// holds mu.
func (s *Store) deleteLocked(ids []string) {
	doomed := make(map[string]bool, len(ids))
	for _, id := range ids {
		delete(s.records, id)
		doomed[id] = true
	}
	kept := s.order[:0]
	for _, id := range s.order {
		if !doomed[id] {
			kept = append(kept, id)
		}
	}
	s.order = kept
}

// persistPurgeLocked appends the {"op":"purge","ids":[…]} tombstone (the
// reference JSONLStore._on_purge): append-only like every other write, and
// load() applies it — a purge must survive the restart that motivated it.
func (s *Store) persistPurgeLocked(ids []string) {
	if s.path == "" {
		return
	}
	line, err := json.Marshal(struct {
		Op  string   `json:"op"`
		IDs []string `json:"ids"`
	}{Op: "purge", IDs: ids})
	if err != nil {
		return // defensive
	}
	line = append(line, '\n')
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		common.LogErrorf("compaction-store", "append purge tombstone to %s failed (in-memory eviction only): %v", s.path, err)
		return
	}
	defer f.Close()
	if _, err := f.Write(line); err != nil {
		common.LogErrorf("compaction-store", "append purge tombstone to %s failed (in-memory eviction only): %v", s.path, err)
	}
}

// NextID mints the next legacy elide-pointer id ("elide-<n>", 1-based).
// New pointers are content-addressed and never mint ids; the counter exists
// only so pre-content-id stores keep minting distinct legacy keys — on a
// reloaded file-backed store it resumes past every legacy id already on
// disk. A nil store returns "".
func (s *Store) NextID() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next++
	return fmt.Sprintf("elide-%d", s.next)
}

// upsertLocked inserts rec when its id is new (copying it, with its
// segment ids, into the store and returning the stored record and true) or
// — with lastWriterWins — replaces the existing record in place (keeping
// its order position; returning false, nothing new to persist). Without
// lastWriterWins an existing id keeps its first record (Put idempotency).
// Caller holds mu.
func (s *Store) upsertLocked(rec Record, lastWriterWins bool) (*Record, bool) {
	if existing, ok := s.records[rec.ID]; ok {
		if !lastWriterWins {
			return existing, false
		}
		*existing = rec
		return existing, false
	}
	if rec.Kind == "" {
		rec.Kind = RecordKindElidedSegment
	}
	stored := rec
	stored.SegmentIDs = cloneStrings(rec.SegmentIDs)
	s.records[rec.ID] = &stored
	s.order = append(s.order, rec.ID)
	return &stored, true
}

// persistLocked appends rec as one JSON line to the backing file. Caller
// holds mu. One marshal, one OpenFile (O_CREATE|O_WRONLY|O_APPEND, 0600),
// one Write of the whole line — the ShadowLog.Append crash-atomic shape:
// concurrent processes interleave whole lines, and a crash leaves either a
// complete line or a torn trailing one that loads skip.
//
// A failed append is swallowed by contract (Put/PutRecord cannot return an
// error) but never silently: the record lives in memory while the backing
// file does not have it, so the session's pointers resolve until restart and
// then become "unknown elided id" — exactly the operational failure the
// critical-error log exists to record.
func (s *Store) persistLocked(rec Record) error {
	if s.path == "" {
		return nil
	}
	// Back-fill an unset Bytes from len(Text) on the MARSHAL COPY only: the
	// in-memory record keeps its zero, which is what tells Bytes() to fall
	// back to len(Text) (the same fallback a legacy record gets). A writer
	// that supplied Bytes keeps its value verbatim, and a record whose Text
	// is empty still has no bytes key at all — so an old line re-appended by
	// Touch is exactly the bytes it was before this field existed, field
	// order included (the new fields sit at the end of the struct).
	if rec.Bytes == 0 {
		rec.Bytes = len(rec.Text)
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshal compaction record %s: %w", rec.ID, err)
	}
	line = append(line, '\n')
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		common.LogErrorf("compaction-store", "append to %s failed (record %s not persisted): %v", s.path, rec.ID, err)
		return err
	}
	if _, err := f.Write(line); err != nil {
		_ = f.Close()
		common.LogErrorf("compaction-store", "append to %s failed (record %s not persisted): %v", s.path, rec.ID, err)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		common.LogErrorf("compaction-store", "sync %s failed (record %s may not be durable): %v", s.path, rec.ID, err)
		return err
	}
	if err := f.Close(); err != nil {
		common.LogErrorf("compaction-store", "close %s failed (record %s may not be durable): %v", s.path, rec.ID, err)
		return err
	}
	return nil
}

// repairTornTail terminates a torn trailing line — the residue of a crash
// mid-append — with a newline, so the next append starts on a fresh line
// instead of welding a good record onto the unparsable tail (the torn bytes
// stay on their own skipped line). A no-op when the file ends cleanly.
func (s *Store) repairTornTail() {
	f, err := os.OpenFile(s.path, os.O_RDWR, 0o600)
	if err != nil {
		return // missing file: nothing to repair
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() == 0 {
		return
	}
	last := make([]byte, 1)
	if _, err := f.ReadAt(last, st.Size()-1); err != nil {
		return
	}
	if last[0] != '\n' {
		if _, err := f.WriteAt([]byte{'\n'}, st.Size()); err != nil {
			return
		}
	}
}

// load reads the backing file into memory: one JSON record per line,
// last-writer-wins per id (Touch re-appends whole records, so a later line
// carries newer counters). Malformed or id-less lines are skipped — a torn
// trailing line must not poison the records before it. Legacy "elide-<n>"
// ids advance the NextID counter so minted keys stay distinct from loaded
// ones.
func (s *Store) load() error {
	f, err := os.Open(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // first run: nothing persisted yet
		}
		return fmt.Errorf("compaction: open store %s: %w", s.path, err)
	}
	defer f.Close()

	// Records carry full run text (a giant tool output is a legal record),
	// so lines have no fixed bound; bufio.Reader grows per line as needed
	// and the last line may lack its newline (EOF returns it whole).
	r := bufio.NewReaderSize(f, 64*1024)
	for {
		line, rerr := r.ReadString('\n')
		if ids, ok := parsePurgeLine(line); ok {
			s.mu.Lock()
			s.deleteLocked(ids)
			s.mu.Unlock()
		} else if rec, ok := parseRecordLine(line); ok {
			s.mu.Lock()
			s.upsertLocked(rec, true)
			if n, ok := legacyElideNumber(rec.ID); ok && n > s.next {
				s.next = n
			}
			s.mu.Unlock()
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return nil
			}
			return fmt.Errorf("compaction: read store %s: %w", s.path, rerr)
		}
	}
}

// parseRecordLine decodes one JSONL record line; blank and malformed lines
// (torn appends) report false.
func parseRecordLine(line string) (Record, bool) {
	line = strings.TrimSpace(line)
	if line == "" {
		return Record{}, false
	}
	var rec Record
	if err := json.Unmarshal([]byte(line), &rec); err != nil || rec.ID == "" {
		return Record{}, false
	}
	return rec, true
}

// parsePurgeLine recognises the purge tombstone ({"op":"purge","ids":[…]}):
// Record lines have no "op" field, so the two shapes never collide, and a
// torn tombstone simply fails to parse (skipped like any other malformed
// line — the records it named were already appended earlier, so at worst an
// eviction replays as a no-op or is retried by the next Purge).
func parsePurgeLine(line string) ([]string, bool) {
	line = strings.TrimSpace(line)
	if line == "" || !strings.Contains(line, `"op"`) {
		return nil, false
	}
	var op struct {
		Op  string   `json:"op"`
		IDs []string `json:"ids"`
	}
	if err := json.Unmarshal([]byte(line), &op); err != nil || op.Op != "purge" || len(op.IDs) == 0 {
		return nil, false
	}
	return op.IDs, true
}

// legacyElideNumber parses the counter of a legacy "elide-<n>" id; false
// for content ids and anything else.
func legacyElideNumber(id string) (int, bool) {
	rest, ok := strings.CutPrefix(id, "elide-")
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// cloneStrings copies a string slice (nil stays nil).
func cloneStrings(in []string) []string {
	if in == nil {
		return nil
	}
	return append([]string(nil), in...)
}
