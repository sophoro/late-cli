package compaction

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// openFileStore opens a file-backed store under t.TempDir() and fails the
// test on error.
func openFileStore(t *testing.T, name string) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	s, err := OpenStore(path)
	if err != nil {
		t.Fatalf("OpenStore(%s) error = %v", path, err)
	}
	return s, path
}

// storeLines reads a JSONL file and returns its non-blank lines.
func storeLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read store %s: %v", path, err)
	}
	var lines []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// sampleRecord builds a fully-populated record whose text exercises JSON
// escaping (quotes, backslashes, newlines).
func sampleRecord(id string) Record {
	return Record{
		ID:         id,
		Text:       "line one \"quoted\" \\slash\nline two",
		Kind:       RecordKindElidedSegment,
		Origin:     Origin{Source: "tool:Bash", Ref: "call_9", Turn: 0},
		Tokens:     42,
		Summary:    `line one "quoted" \slash …`,
		SegmentIDs: []string{"seg-2", "seg-3"},
	}
}

// TestStore_PersistReloadRoundTrip is the Step 12 core pin: a record put
// into a file-backed store comes back byte-identical — full Record, not
// just text — from a freshly reopened store, and the legacy Get view still
// answers with the text.
func TestStore_PersistReloadRoundTrip(t *testing.T) {
	s, path := openFileStore(t, "store.jsonl")
	want := sampleRecord("r:aaaa1111")
	s.PutRecord(want)
	legacy := "legacy original text"
	s.Put("elide-3", legacy)

	reopened, err := OpenStore(path)
	if err != nil {
		t.Fatalf("reopen OpenStore(%s) error = %v", path, err)
	}
	got, ok := reopened.GetRecord("r:aaaa1111")
	if !ok {
		t.Fatalf("reopened store must hold a record for r:aaaa1111")
	}
	// The reload carries the byte count persistLocked measured on the way to
	// disk; the live record keeps its zero, which is what tells Bytes() to
	// fall back to len(Text) (see TestStore_BytesTotals).
	stored := want
	stored.Bytes = len(want.Text)
	if !reflect.DeepEqual(got, &stored) {
		t.Errorf("reopened record = %+v, want %+v", got, &stored)
	}
	if live, _ := s.GetRecord("r:aaaa1111"); live.Bytes != 0 {
		t.Errorf("live record Bytes = %d, want the back-fill to stay off the in-memory record", live.Bytes)
	}
	if text, ok := reopened.Get("r:aaaa1111"); !ok || text != want.Text {
		t.Errorf("reopened Get = (%q, %v), want the record text", text, ok)
	}
	if text, ok := reopened.Get("elide-3"); !ok || text != legacy {
		t.Errorf("reopened Get(elide-3) = (%q, %v), want the legacy original", text, ok)
	}
	if reopened.Len() != 2 {
		t.Errorf("reopened Len() = %d, want 2", reopened.Len())
	}
	// Records() reports first-appearance order and the same snapshots.
	recs := reopened.Records()
	if len(recs) != 2 || recs[0].ID != "r:aaaa1111" || recs[1].ID != "elide-3" {
		t.Errorf("Records() ids = %v, want [r:aaaa1111 elide-3]", recIDs(recs))
	}
	if !reflect.DeepEqual(recs[0], got) {
		t.Errorf("Records()[0] = %+v, want the same snapshot as GetRecord", recs[0])
	}
}

// TestStore_PutDefaultsAndLegacyView: a record written through the legacy
// string Put is stored as a full record — default kind, estimated token
// count, pointer summary — so even legacy-written ids carry metadata.
func TestStore_PutDefaultsAndLegacyView(t *testing.T) {
	s, _ := openFileStore(t, "store.jsonl")
	s.Put("elide-7", "some original run text")

	rec, ok := s.GetRecord("elide-7")
	if !ok {
		t.Fatal("Put must create a readable record")
	}
	if rec.Text != "some original run text" {
		t.Errorf("Text = %q, want the stored original", rec.Text)
	}
	if rec.Kind != RecordKindElidedSegment {
		t.Errorf("Kind = %q, want the default %q", rec.Kind, RecordKindElidedSegment)
	}
	if rec.Tokens <= 0 {
		t.Errorf("Tokens = %d, want the estimated count", rec.Tokens)
	}
	if want := Summarise("some original run text", SummaryMaxChars); rec.Summary != want {
		t.Errorf("Summary = %q, want %q", rec.Summary, want)
	}
}

// TestStore_PutIdempotentKeepsFirstRecord: re-storing under a stored id
// keeps the first record, appends no second line, and reload sees the
// first content — content ids make duplicate puts the norm, and the file
// must not grow for them.
func TestStore_PutIdempotentKeepsFirstRecord(t *testing.T) {
	s, path := openFileStore(t, "store.jsonl")
	first := sampleRecord("r:aaaa2222")
	s.PutRecord(first)
	// Same id, different everything: must be ignored wholesale.
	dup := first
	dup.Text = "second content"
	dup.Tokens = 999
	dup.Origin = Origin{Source: "history"}
	s.PutRecord(dup)
	s.Put("r:aaaa2222", "third content")

	if text, _ := s.Get("r:aaaa2222"); text != first.Text {
		t.Errorf("Get = %q, want the first record's text kept", text)
	}
	if s.Len() != 1 {
		t.Errorf("Len() = %d, want 1", s.Len())
	}
	lines := storeLines(t, path)
	if len(lines) != 1 {
		t.Fatalf("store file has %d lines, want 1 (no line for an idempotent re-put)", len(lines))
	}
	reopened, err := OpenStore(path)
	if err != nil {
		t.Fatalf("reopen error = %v", err)
	}
	got, ok := reopened.GetRecord("r:aaaa2222")
	// Same byte-count back-fill as every reload: the single persisted line is
	// the first record's, with the size persistLocked measured.
	stored := first
	stored.Bytes = len(first.Text)
	if !ok || !reflect.DeepEqual(got, &stored) {
		t.Errorf("reopened record = %+v (%v), want the first record %+v", got, ok, &stored)
	}
}

// TestStore_TouchCountersSurviveReload: Touch bumps the expand/hit
// counters in memory, persists them (last-writer-wins full-record lines),
// leaves unknown ids and flag-less touches alone, and the counters survive
// a reopen.
func TestStore_TouchCountersSurviveReload(t *testing.T) {
	s, path := openFileStore(t, "store.jsonl")
	s.PutRecord(sampleRecord("r:aaaa3333"))
	id := "r:aaaa3333"
	if !s.Touch(id, true, false) || !s.Touch(id, true, false) || !s.Touch(id, false, true) {
		t.Fatal("Touch on a stored record must report found")
	}
	if rec, _ := s.GetRecord(id); rec.ExpandCount != 2 || rec.HitCount != 1 {
		t.Errorf("counters = (expand %d, hit %d), want (2, 1)", rec.ExpandCount, rec.HitCount)
	}
	if s.Touch("r:unknown", true, true) {
		t.Error("Touch on an unknown id must report not-found")
	}
	before := len(storeLines(t, path))
	if !s.Touch(id, false, false) {
		t.Error("flag-less Touch on a stored record reports found")
	}
	if len(storeLines(t, path)) != before {
		t.Error("a flag-less Touch must not append a line")
	}

	reopened, err := OpenStore(path)
	if err != nil {
		t.Fatalf("reopen error = %v", err)
	}
	rec, ok := reopened.GetRecord(id)
	if !ok {
		t.Fatal("reopened store must hold the touched record")
	}
	if rec.ExpandCount != 2 || rec.HitCount != 1 {
		t.Errorf("reopened counters = (expand %d, hit %d), want (2, 1)", rec.ExpandCount, rec.HitCount)
	}
	if rec.Tokens != 42 {
		t.Errorf("reopened Tokens = %d, want the untouched 42", rec.Tokens)
	}
}

// TestStore_NextIDResumesPastLoadedLegacyIDs: the legacy counter restarts
// past every elide-N id already on disk, so minted keys stay distinct from
// loaded ones across restarts.
func TestStore_NextIDResumesPastLoadedLegacyIDs(t *testing.T) {
	s, path := openFileStore(t, "store.jsonl")
	s.Put("elide-1", "one")
	s.Put("elide-3", "three")

	reopened, err := OpenStore(path)
	if err != nil {
		t.Fatalf("reopen error = %v", err)
	}
	if got := reopened.NextID(); got != "elide-4" {
		t.Errorf("NextID() = %q, want elide-4 (resumed past the loaded elide-3)", got)
	}
	// In-memory stores keep the 1-based counter.
	if got := NewStore().NextID(); got != "elide-1" {
		t.Errorf("fresh NextID() = %q, want elide-1", got)
	}
}

// TestStore_ConcurrentPutsWriteWholeLines: concurrent puts on a file-backed
// store are race-free (run under -race), every persisted line is complete
// JSON (crash-atomic per line), and a reopen sees every record.
func TestStore_ConcurrentPutsWriteWholeLines(t *testing.T) {
	s, path := openFileStore(t, "store.jsonl")
	const n = 32
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(k int) {
			defer wg.Done()
			rec := sampleRecord(contentIDFor(k))
			s.PutRecord(rec)
			// Concurrent reads race the writes; both are mutex-guarded.
			s.Get(rec.ID)
			s.GetRecord(rec.ID)
		}(i)
	}
	wg.Wait()
	if s.Len() != n {
		t.Errorf("Len() = %d, want %d", s.Len(), n)
	}
	for i, line := range storeLines(t, path) {
		var rec Record
		if err := json.Unmarshal([]byte(line), &rec); err != nil || rec.ID == "" {
			t.Fatalf("store line %d is not a complete JSON record: %v (%q)", i+1, err, line)
		}
	}

	reopened, err := OpenStore(path)
	if err != nil {
		t.Fatalf("reopen error = %v", err)
	}
	for k := 0; k < n; k++ {
		rec, ok := reopened.GetRecord(contentIDFor(k))
		if !ok {
			t.Errorf("reopened store lost record %d", k)
		} else if rec.Tokens != 42 {
			t.Errorf("record %d tokens = %d, want 42", k, rec.Tokens)
		}
	}
}

// contentIDFor mints a distinct id per concurrent writer.
func contentIDFor(k int) string {
	return fmt.Sprintf("r:conc%04d", k)
}

// TestStore_TornTrailingLineSkippedAndRepaired: a crash mid-append leaves
// a torn trailing line; loading skips it, the reopen repairs the framing,
// and records appended afterwards stay readable instead of welding onto
// the tail.
func TestStore_TornTrailingLineSkippedAndRepaired(t *testing.T) {
	s, path := openFileStore(t, "store.jsonl")
	s.PutRecord(sampleRecord("r:aaaa4444"))
	s.Put("elide-5", "second record")

	// Simulate the crash: a torn record line without its newline.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"id":"r:torn","text":"cut o`); err != nil {
		t.Fatal(err)
	}
	f.Close()

	reopened, err := OpenStore(path)
	if err != nil {
		t.Fatalf("reopen with torn tail error = %v", err)
	}
	if _, ok := reopened.GetRecord("r:torn"); ok {
		t.Error("the torn line must not load as a record")
	}
	if reopened.Len() != 2 {
		t.Errorf("reopened Len() = %d, want the 2 intact records", reopened.Len())
	}
	// The repaired framing keeps the next append on its own line.
	reopened.Put("r:aaaa5555", "third record")

	again, err := OpenStore(path)
	if err != nil {
		t.Fatalf("reopen after append error = %v", err)
	}
	if text, ok := again.Get("r:aaaa5555"); !ok || text != "third record" {
		t.Errorf("Get(r:aaaa5555) = (%q, %v), want the post-repair record", text, ok)
	}
	if again.Len() != 3 {
		t.Errorf("Len() = %d, want 3", again.Len())
	}
}

// TestStore_OpenMissingFileAndPerms: opening a store whose file does not
// exist yet is an empty store (not an error); the first append creates the
// file 0600 and OpenStore created the parent directories 0700.
func TestStore_OpenMissingFileAndPerms(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits do not apply on Windows")
	}
	path := filepath.Join(t.TempDir(), "nested", "deeper", "store.jsonl")
	s, err := OpenStore(path)
	if err != nil {
		t.Fatalf("OpenStore on a missing file error = %v, want an empty store", err)
	}
	if s.Len() != 0 {
		t.Errorf("fresh store Len() = %d, want 0", s.Len())
	}
	if _, ok := s.Get("r:anything"); ok {
		t.Error("fresh store must report misses")
	}
	s.Put("r:first", "text")
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("store file not created on first append: %v", err)
	}
	if got := st.Mode().Perm(); got != 0o600 {
		t.Errorf("store file mode = %o, want 600", got)
	}
	dirSt, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatalf("store dir missing: %v", err)
	}
	if got := dirSt.Mode().Perm(); got != 0o700 {
		t.Errorf("store dir mode = %o, want 700", got)
	}
}

// TestStore_InMemoryAndEmptyPath: NewStore() and OpenStore("") are purely
// in-memory (no path, nothing persisted) — the tests/legacy contract.
func TestStore_InMemoryAndEmptyPath(t *testing.T) {
	s := NewStore()
	if s.Path() != "" {
		t.Errorf("NewStore().Path() = %q, want empty", s.Path())
	}
	s.Put("r:mem", "in-memory")
	if text, ok := s.Get("r:mem"); !ok || text != "in-memory" {
		t.Errorf("Get = (%q, %v), want the in-memory text", text, ok)
	}

	empty, err := OpenStore("")
	if err != nil {
		t.Fatalf("OpenStore(\"\") error = %v, want the in-memory store", err)
	}
	if empty.Path() != "" {
		t.Errorf("OpenStore(\"\").Path() = %q, want empty", empty.Path())
	}
	empty.Put("r:mem2", "also in-memory")
	if empty.Len() != 1 {
		t.Errorf("Len() = %d, want 1", empty.Len())
	}
}

// TestStore_NilStoreNoOps pins the nil-store contract: every method is a
// safe no-op with zero-value results.
func TestStore_NilStoreNoOps(t *testing.T) {
	var s *Store
	if text, ok := s.Get("r:x"); text != "" || ok {
		t.Error("nil Get must report a miss")
	}
	if rec, ok := s.GetRecord("r:x"); rec != nil || ok {
		t.Error("nil GetRecord must report a miss")
	}
	if recs := s.Records(); recs != nil {
		t.Error("nil Records must be nil")
	}
	if s.Len() != 0 {
		t.Error("nil Len must be 0")
	}
	if id := s.NextID(); id != "" {
		t.Error("nil NextID must be empty")
	}
	if p := s.Path(); p != "" {
		t.Error("nil Path must be empty")
	}
	s.Put("r:x", "text")                         // must not panic
	s.PutRecord(Record{ID: "r:x", Text: "text"}) // must not panic
	if s.Touch("r:x", true, true) {
		t.Error("nil Touch must report not-found")
	}
}

// recIDs maps records to their ids (test helper).
func recIDs(recs []*Record) []string {
	out := make([]string, 0, len(recs))
	for _, r := range recs {
		out = append(out, r.ID)
	}
	return out
}

// legacyStoreLine is a record line exactly as a build from before the
// Bytes/ContentKind/Purpose fields wrote it: no "bytes", no "content_kind",
// no "purpose" key anywhere, and the keys it does carry sit in the struct's
// declaration order (id, text, kind, origin, tokens, created_turn, summary,
// segment_ids, expand_count, hit_count, names, full_output_id, lifecycle,
// task_id). It is the wire-format fossil every later record line is
// measured against.
const legacyStoreLine = `{"id":"elide-7","text":"line one \"quoted\" \\slash\nline two","kind":"elided_segment","origin":{"source":"tool:Bash","ref":"call_9","turn":3},"tokens":42,"created_turn":3,"summary":"line one \"quoted\" \\slash …","segment_ids":["seg-2","seg-3"],"expand_count":2,"hit_count":1,"names":["main.go","TestFoo"],"full_output_id":"o:abcd1234","lifecycle":"task","task_id":"task-9"}` + "\n"

// legacyWantRecord is what legacyStoreLine must decode to — the fossil's
// field-for-field meaning, with the three self-describing fields left at
// their zero values because the line simply does not name them.
func legacyWantRecord() Record {
	return Record{
		ID:   "elide-7",
		Text: "line one \"quoted\" \\slash\nline two",
		Kind: RecordKindElidedSegment,
		Origin: Origin{
			Source: "tool:Bash",
			Ref:    "call_9",
			Turn:   3,
		},
		Tokens:       42,
		CreatedTurn:  3,
		Summary:      "line one \"quoted\" \\slash …",
		SegmentIDs:   []string{"seg-2", "seg-3"},
		ExpandCount:  2,
		HitCount:     1,
		Names:        []string{"main.go", "TestFoo"},
		FullOutputID: "o:abcd1234",
		Lifecycle:    LifecycleTask,
		TaskID:       "task-9",
	}
}

// TestStore_LegacyLinesLoadUnchanged is the compatibility pin for the three
// additive record fields: a JSONL line written before "bytes",
// "content_kind" and "purpose" existed loads with the new fields zero, the
// file is not rewritten on open or on read, and re-marshalling the loaded
// record reproduces the original line BYTE FOR BYTE — the strongest form of
// "nothing changed on disk".
//
// Byte-identity holds precisely because persistLocked back-fills Bytes on
// its MARSHAL COPY and not on the stored record, and because all three
// fields are omitempty: a zero value emits no key at all. Note what this
// test therefore deliberately does NOT do: assert identity through a
// re-append. A re-persisted legacy record GAINS "bytes":len(Text) — the
// back-fill doing its job — and that is the intended behaviour, pinned at
// the end of this test rather than hidden from it.
func TestStore_LegacyLinesLoadUnchanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.jsonl")
	if err := os.WriteFile(path, []byte(legacyStoreLine), 0o600); err != nil {
		t.Fatalf("seed legacy store: %v", err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read seeded store: %v", err)
	}

	s, err := OpenStore(path)
	if err != nil {
		t.Fatalf("OpenStore(%s) error = %v", path, err)
	}
	want := legacyWantRecord()

	got, ok := s.GetRecord(want.ID)
	if !ok {
		t.Fatalf("the legacy %s record must load", want.ID)
	}
	if !reflect.DeepEqual(got, &want) {
		t.Errorf("legacy record = %+v, want %+v", got, &want)
	}
	// Spelled out again, because these three ARE the regression: a legacy
	// line has no key for them, so they must stay zero rather than pick up a
	// synthesised default.
	if got.Bytes != 0 {
		t.Errorf("legacy Bytes = %d, want 0 (no \"bytes\" key on the line)", got.Bytes)
	}
	if got.ContentKind != "" {
		t.Errorf("legacy ContentKind = %q, want \"\" (no \"content_kind\" key on the line)", got.ContentKind)
	}
	if got.Purpose != "" {
		t.Errorf("legacy Purpose = %q, want \"\" (no \"purpose\" key on the line)", got.Purpose)
	}

	// Reading must not touch the file: no rewrite, no reformat, no new line.
	if after, err := os.ReadFile(path); err != nil {
		t.Fatalf("re-read store: %v", err)
	} else if string(after) != string(before) {
		t.Errorf("store file changed on open/read:\n got %q\nwant %q", after, before)
	}

	// The hard pin: the loaded record marshals back to exactly the line it
	// came from, key order included.
	line, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal loaded record: %v", err)
	}
	if string(line) != strings.TrimSuffix(legacyStoreLine, "\n") {
		t.Errorf("re-marshalled legacy record changed the wire format:\n got %s\nwant %s",
			line, strings.TrimSuffix(legacyStoreLine, "\n"))
	}

	// Bytes() still quotes the footprint of a record that carries no
	// "bytes" key: the len(Text) fallback, matching what the writer would
	// have back-filled on the way to disk.
	if got := s.Bytes(); got != len(want.Text) {
		t.Errorf("Bytes() = %d, want the %d-byte fallback over len(Text)", got, len(want.Text))
	}

	// The accepted difference, pinned so the contrast above cannot be
	// mistaken for "Bytes is never written": touching the fossil re-appends
	// it WITH a back-filled "bytes":len(Text) tail.
	if !s.Touch(want.ID, true, false) {
		t.Fatal("Touch on the legacy record must report found")
	}
	lines := storeLines(t, path)
	if len(lines) != 2 {
		t.Fatalf("store file has %d lines, want the fossil plus the re-appended one", len(lines))
	}
	if wantKey := fmt.Sprintf(`"bytes":%d`, len(want.Text)); !strings.Contains(lines[1], wantKey) {
		t.Errorf("re-persisted legacy line = %s, want it to carry %s", lines[1], wantKey)
	}
	reopened, err := OpenStore(path)
	if err != nil {
		t.Fatalf("reopen error = %v", err)
	}
	relodded, ok := reopened.GetRecord(want.ID)
	if !ok {
		t.Fatal("the re-appended legacy record must reload")
	}
	if relodded.Bytes != len(want.Text) {
		t.Errorf("reloaded Bytes = %d, want the back-filled %d", relodded.Bytes, len(want.Text))
	}
}

// TestStore_SelfDescribingFieldsRoundTrip: the record-side twins of the
// pointer's bytes=/kind=/for= clauses survive the JSONL round trip — put
// them, reopen, read them back.
func TestStore_SelfDescribingFieldsRoundTrip(t *testing.T) {
	s, path := openFileStore(t, "store.jsonl")
	rec := sampleRecord("r:selfdesc")
	rec.Bytes = len(rec.Text)
	rec.ContentKind = string(KindStacktrace)
	rec.Purpose = "panic:_boom"
	s.PutRecord(rec)

	line := storeLines(t, path)
	if len(line) != 1 {
		t.Fatalf("store file has %d lines, want 1", len(line))
	}
	for _, want := range []string{
		fmt.Sprintf(`"bytes":%d`, len(rec.Text)),
		`"content_kind":"stacktrace"`,
		`"purpose":"panic:_boom"`,
	} {
		if !strings.Contains(line[0], want) {
			t.Errorf("persisted line %s, want it to carry %s", line[0], want)
		}
	}

	reopened, err := OpenStore(path)
	if err != nil {
		t.Fatalf("reopen error = %v", err)
	}
	got, ok := reopened.GetRecord(rec.ID)
	if !ok {
		t.Fatal("the self-describing record must reload")
	}
	if !reflect.DeepEqual(got, &rec) {
		t.Errorf("reloaded record = %+v, want %+v", got, &rec)
	}
	if got.Bytes != len(rec.Text) || got.ContentKind != string(KindStacktrace) || got.Purpose != "panic:_boom" {
		t.Errorf("reloaded trio = (bytes %d, content_kind %q, purpose %q), want (%d, %q, %q)",
			got.Bytes, got.ContentKind, got.Purpose, len(rec.Text), string(KindStacktrace), "panic:_boom")
	}
	// ContentKind names the CONTENT, Kind names the RECORD: the two coexist
	// and never overwrite each other.
	if got.Kind != RecordKindElidedSegment {
		t.Errorf("Kind = %q, want the record kind %q untouched by ContentKind", got.Kind, RecordKindElidedSegment)
	}
}

// TestStore_BytesTotals pins Store.Bytes() as the LIVE footprint: one
// contribution per id (an idempotent re-put adds nothing), len(Text) for a
// record with no Bytes of its own, the declared value for one that has it,
// and nothing at all for a record Purge evicted. The number is the same
// across a reopen, where every record does carry its own "bytes" key.
func TestStore_BytesTotals(t *testing.T) {
	s, path := openFileStore(t, "store.jsonl")

	// No Bytes of its own → counts len(Text).
	legacy := Record{ID: "r:sum1", Text: strings.Repeat("a", 100)}
	s.PutRecord(legacy)
	// Same id again, far larger: Put is idempotent, so this text must not
	// count once, let alone twice.
	repeat := Record{ID: "r:sum1", Text: strings.Repeat("b", 5000), Bytes: 5000}
	s.PutRecord(repeat)
	// Declared Bytes counts as declared, whatever len(Text) says.
	declared := Record{ID: "r:sum2", Text: "short", Bytes: 77}
	s.PutRecord(declared)
	// Doomed by lifecycle: a purged record is not "still expandable".
	doomed := Record{ID: "r:sum3", Text: strings.Repeat("c", 900),
		Lifecycle: LifecycleTurn, CreatedTurn: 1}
	s.PutRecord(doomed)

	if s.Len() != 3 {
		t.Fatalf("Len() = %d, want 3 live records", s.Len())
	}
	// Pre-purge every one of the three is live, so all three count — the
	// repeat put under r:sum1 contributes nothing, and the doomed record only
	// leaves the total when Purge evicts it.
	live := len(legacy.Text) + declared.Bytes + len(doomed.Text)
	if got := s.Bytes(); got != live {
		t.Errorf("Bytes() = %d, want %d (100-byte fallback + declared 77 + the 900 still-live doomed bytes)", got, live)
	}
	// What survives: the fallback record and the declared one.
	want := len(legacy.Text) + declared.Bytes
	if n := s.Purge(2, ""); n != 1 {
		t.Fatalf("Purge(2, \"\") = %d, want the one turn record", n)
	}
	if got := s.Bytes(); got != want {
		t.Errorf("Bytes() after Purge = %d, want %d (the evicted 900 bytes must go)", got, want)
	}

	reopened, err := OpenStore(path)
	if err != nil {
		t.Fatalf("reopen error = %v", err)
	}
	if got := reopened.Bytes(); got != want {
		t.Errorf("reopened Bytes() = %d, want the same %d from the persisted \"bytes\" keys", got, want)
	}
	var nilStore *Store
	if got := nilStore.Bytes(); got != 0 {
		t.Errorf("nil Bytes() = %d, want 0", got)
	}
}

// TestStore_BytesIgnoresNonLiveStub pins the LIVE-set rule underneath
// TestStore_BytesTotals: Bytes() walks s.order — the ordering Purge, Len and
// Records respect — and looks each id up in s.records, so a record the index
// still holds while the live order does not contributes nothing. That is
// exactly the residue a file-backed store's log replay leaves for a purged id
// (the record line stays in the append-only file for replay semantics, so a
// stub can outlive its eviction), and summing the map would quote its stale
// size as "still expandable".
func TestStore_BytesIgnoresNonLiveStub(t *testing.T) {
	s := NewStore()
	s.PutRecord(Record{ID: "r:live", Text: strings.Repeat("x", 120)})
	if got := s.Bytes(); got != 120 {
		t.Fatalf("Bytes() = %d, want the 120 live bytes", got)
	}

	// Forge the replay residue: out of the order, still in the index, with a
	// stale archived size of its own.
	s.mu.Lock()
	s.records["r:ghost"] = &Record{ID: "r:ghost", Bytes: 900}
	s.mu.Unlock()

	if s.Len() != 2 {
		t.Fatalf("Len() = %d, want the live record plus the stub (Len counts the index, Bytes the live order)", s.Len())
	}
	if got := len(s.Records()); got != 1 {
		t.Errorf("Records() = %d, want the one live record: the stub is not in the order", got)
	}
	if got := s.Bytes(); got != 120 {
		t.Errorf("Bytes() = %d, want 120: a record outside the live order must not count", got)
	}
}

// TestStore_ExplicitBytesPreserved: the back-fill is a fallback, not an
// override. A caller that measured the bytes itself keeps its number on
// disk and on reload, even where len(Text) disagrees — which is exactly the
// case the pointer's bytes= clause can differ from the stored text (a run
// stored with surrounding bytes trimmed).
func TestStore_ExplicitBytesPreserved(t *testing.T) {
	s, path := openFileStore(t, "store.jsonl")
	rec := sampleRecord("r:explicit")
	rec.Bytes = 999 // deliberately NOT len(rec.Text)
	if rec.Bytes == len(rec.Text) {
		t.Fatal("the fixture must disagree with len(Text) to prove anything")
	}
	s.PutRecord(rec)

	lines := storeLines(t, path)
	if len(lines) != 1 {
		t.Fatalf("store file has %d lines, want 1", len(lines))
	}
	if !strings.Contains(lines[0], `"bytes":999`) {
		t.Errorf("persisted line = %s, want the caller's \"bytes\":999 verbatim", lines[0])
	}
	if in, ok := s.GetRecord(rec.ID); !ok || in.Bytes != 999 {
		t.Errorf("in-memory Bytes = %+v (%v), want the caller's 999", in, ok)
	}

	reopened, err := OpenStore(path)
	if err != nil {
		t.Fatalf("reopen error = %v", err)
	}
	got, ok := reopened.GetRecord(rec.ID)
	if !ok {
		t.Fatal("the record must reload")
	}
	if got.Bytes != 999 {
		t.Errorf("reloaded Bytes = %d, want 999 (the back-fill must not overwrite a set value)", got.Bytes)
	}
}
