package session

import (
	"errors"
	"io"
	"strings"
	"testing"

	"late/internal/compaction"
)

// --- fixtures ------------------------------------------------------------------

// elidedText is a full archived run: multi-line, multi-byte, and long enough
// that a truncated serve would differ from the original somewhere other than
// the last character.
const elidedText = "=== RUN   TestThing\n    thing_test.go:12: got 3, want 4\n" +
	"--- FAIL: TestThing (0.04s)\n" +
	"FAIL\tlate/internal/thing\t0.041s\n" +
	"héllo — multi-byte tail\n"

// mustElidedRecordStore returns a file-less compaction store holding recs —
// the production read side (Get AND GetRecord), in-memory so the test never
// touches a user's archive.
func mustElidedRecordStore(t *testing.T, recs ...compaction.Record) *compaction.Store {
	t.Helper()
	store := compaction.NewStore()
	for _, rec := range recs {
		store.PutRecord(rec)
	}
	for _, rec := range recs {
		if _, ok := store.GetRecord(rec.ID); !ok {
			t.Fatalf("fixture record %s was not stored (empty id or empty text?)", rec.ID)
		}
	}
	return store
}

// elidedFixtureRecord builds a record the way the relocation paths write one:
// content-addressed id over the run text, elided_segment record kind, and a
// tool origin.
func elidedFixtureRecord(text, salt string) compaction.Record {
	return compaction.Record{
		ID:   compaction.ContentID(text, salt, "r"),
		Text: text,
		Kind: compaction.RecordKindElidedSegment,
		Origin: compaction.Origin{
			Source: compaction.OriginSourceToolPrefix + "dump",
		},
	}
}

// legacyPointerLine renders a pointer in the shape written before the
// bytes=/kind=/for= clauses existed — id, tokens and a quoted summary only.
func legacyPointerLine(id, summary string, tokens int) string {
	return compaction.FormatPointer(compaction.Pointer{ID: id, Tokens: tokens, Summary: summary})
}

// --- ElidedTextReader -----------------------------------------------------------

// TestElidedTextReaderServesWholeRun pins the contract the whole reader exists
// for: an archived run comes back byte-identical, and the seek/read-at
// behaviour the embedded *strings.Reader provides works on the snapshot.
func TestElidedTextReaderServesWholeRun(t *testing.T) {
	rec := elidedFixtureRecord(elidedText, "task-1")
	store := mustElidedRecordStore(t, rec)

	reader, err := NewElidedTextReader(store, rec.ID)
	if err != nil {
		t.Fatalf("NewElidedTextReader: %v", err)
	}
	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(got) != elidedText {
		t.Errorf("reader served %q, want the whole archived run %q", got, elidedText)
	}
	if reader.Bytes() != len(elidedText) {
		t.Errorf("Bytes() = %d, want %d", reader.Bytes(), len(elidedText))
	}
	if reader.Size() != int64(len(elidedText)) {
		t.Errorf("Size() = %d, want %d", reader.Size(), len(elidedText))
	}
	if reader.ID() != rec.ID {
		t.Errorf("ID() = %q, want %q", reader.ID(), rec.ID)
	}

	// The embedded Reader's interfaces come free: seek back and read a
	// suffix, then read at an offset without disturbing the cursor.
	if _, err := reader.Seek(5, io.SeekStart); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	suffix, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("ReadAll after Seek: %v", err)
	}
	if string(suffix) != elidedText[5:] {
		t.Errorf("suffix after Seek = %q, want %q", suffix, elidedText[5:])
	}
	at := make([]byte, 4)
	if _, err := reader.ReadAt(at, 0); err != nil {
		t.Fatalf("ReadAt: %v", err)
	}
	if string(at) != elidedText[:4] {
		t.Errorf("ReadAt(0) = %q, want %q", at, elidedText[:4])
	}
}

// TestElidedTextReaderAcceptsPointerLine asserts the reader normalises its ref
// the way the expand tool does: a whole pointer line copied out of a
// transcript opens the same run as the bare id inside it.
func TestElidedTextReaderAcceptsPointerLine(t *testing.T) {
	rec := elidedFixtureRecord(elidedText, "task-2")
	store := mustElidedRecordStore(t, rec)
	line := compaction.PointerLine(compaction.PointerInfo{
		ID:          rec.ID,
		StartLine:   1,
		EndLine:     5,
		Bytes:       len(elidedText),
		Kind:        compaction.KindLog,
		Purpose:     "test_output",
		Tokens:      31,
		Description: "failing test output",
	})

	reader, err := NewElidedTextReader(store, line)
	if err != nil {
		t.Fatalf("NewElidedTextReader(pointer line): %v", err)
	}
	if reader.ID() != rec.ID {
		t.Errorf("ID() = %q, want the pointer's id %q", reader.ID(), rec.ID)
	}
	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(got) != elidedText {
		t.Errorf("pointer-line ref served %q, want %q", got, elidedText)
	}
}

// TestElidedTextReaderUnknownIDIsSentinel pins the branchable error: a purged
// run reports ErrElidedRunNotFound (a caller offers "aged out"), and the
// message still names the id (a caller shows the user what they clicked).
func TestElidedTextReaderUnknownIDIsSentinel(t *testing.T) {
	store := mustElidedRecordStore(t, elidedFixtureRecord(elidedText, "task-3"))
	const missing = "r:00000000"

	_, err := NewElidedTextReader(store, missing)
	if err == nil {
		t.Fatal("unknown id: want an error, got nil")
	}
	if !errors.Is(err, ErrElidedRunNotFound) {
		t.Fatalf("error = %v, want it to wrap ErrElidedRunNotFound", err)
	}
	if !strings.Contains(err.Error(), missing) {
		t.Errorf("error %q does not name the missing id %q", err, missing)
	}
}

// TestElidedTextReaderRejectsNilStoreAndEmptyID pins that a malformed request
// is NOT reported as a purge: neither error may satisfy ErrElidedRunNotFound,
// or a caller would tell the user their run aged out when no store was wired.
func TestElidedTextReaderRejectsNilStoreAndEmptyID(t *testing.T) {
	store := mustElidedRecordStore(t, elidedFixtureRecord(elidedText, "task-4"))

	for _, tc := range []struct {
		name  string
		store ElidedTextReader
		id    string
	}{
		{"nil store", nil, "r:11111111"},
		{"empty id", store, ""},
		{"whitespace id", store, "   \t\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader, err := NewElidedTextReader(tc.store, tc.id)
			if err == nil {
				t.Fatalf("want an error, got reader %+v", reader)
			}
			if reader != nil {
				t.Errorf("want a nil reader alongside the error, got %+v", reader)
			}
			if errors.Is(err, ErrElidedRunNotFound) {
				t.Errorf("error %q must not read as a purge", err)
			}
		})
	}
}

// --- ElidedRecordsFrom ----------------------------------------------------------

// TestElidedRecordsFromMixedRefs walks the ref shapes a caller actually hands
// over and asserts the two things that matter to a list view: one row per ref,
// in order, and Found saying exactly which rows have bytes behind them.
func TestElidedRecordsFromMixedRefs(t *testing.T) {
	labelled := elidedFixtureRecord(elidedText, "mixed-labelled")
	labelled.Summary = "record summary wins"
	labelled.ContentKind = string(compaction.KindJSON)
	labelled.Purpose = "json_document"
	labelled.Tokens = 42
	labelled.Bytes = 999

	bare := elidedFixtureRecord("bare archived run\n", "mixed-bare")
	store := mustElidedRecordStore(t, labelled, bare)

	// A pointer whose clauses DISAGREE with the record on purpose: the
	// record is the server-side label and must win.
	disagreeing := compaction.PointerLine(compaction.PointerInfo{
		ID:          labelled.ID,
		StartLine:   3,
		EndLine:     9,
		Bytes:       5,
		Kind:        compaction.KindLog,
		Purpose:     "command_output",
		Tokens:      7,
		Description: "pointer summary loses",
	})
	// A pre-clause pointer over a record that carries no labels of its own:
	// the pointer's clauses must survive.
	legacy := legacyPointerLine(bare.ID, "legacy pointer preview", 12)
	const unknown = "r:ffffffff"

	refs := []string{bare.ID, labelled.ID, disagreeing, legacy, unknown}
	got := ElidedRecordsFrom(store, refs)
	if len(got) != len(refs) {
		t.Fatalf("got %d rows for %d refs, want one per ref: %+v", len(got), len(refs), got)
	}

	// Row 0: a bare content id resolves (and the "r:" prefix must NOT be
	// stripped — a view that trimmed it would miss every content id).
	if row := got[0]; !row.Found || row.Text != "bare archived run\n" || row.ID != bare.ID {
		t.Errorf("row 0 = %+v, want the bare run resolved by its raw id", row)
	}
	// Row 1: the record's labels beat the ref's; here the ref has none.
	if row := got[1]; !row.Found || row.Description != "record summary wins" ||
		row.Kind != compaction.KindJSON || row.Purpose != "json_document" ||
		row.Tokens != 42 || row.Bytes != 999 {
		t.Errorf("row 1 = %+v, want every label from the record", row)
	}
	// Row 2: record wins every field the record has; the span still comes
	// from the pointer, because records carry none.
	if row := got[2]; !row.Found || row.Text != elidedText ||
		row.Description != "record summary wins" || row.Kind != compaction.KindJSON ||
		row.Purpose != "json_document" || row.Tokens != 42 || row.Bytes != 999 ||
		row.StartLine != 3 || row.EndLine != 9 {
		t.Errorf("row 2 = %+v, want the record's labels over the pointer's, span from the pointer", row)
	}
	// Row 3: the record has no Summary/ContentKind/Purpose/Tokens, so the
	// pointer's preview and token count stand, and Bytes falls through to
	// len(Text) — the legacy-record path.
	if row := got[3]; !row.Found || row.Description != "legacy pointer preview" ||
		row.Kind != "" || row.Purpose != "" || row.Tokens != 12 ||
		row.Bytes != len("bare archived run\n") {
		t.Errorf("row 3 = %+v, want the pointer's labels with Bytes falling back to len(Text)", row)
	}
	// Row 4: an unknown id is a row, not an error — and its labels come
	// from nowhere, so the renderer shows "unavailable".
	if row := got[4]; row.Found || row.ID != unknown || row.Text != "" || row.Bytes != 0 {
		t.Errorf("row 4 = %+v, want an unfound row keyed by %q", row, unknown)
	}
}

// TestElidedRecordsFromPurgedRunKeepsPointerLabels is the other half of the
// precedence argument: after a purge the pointer is all the reader has, so the
// description, kind, purpose, size and span must survive the miss even though
// the text is gone.
func TestElidedRecordsFromPurgedRunKeepsPointerLabels(t *testing.T) {
	store := mustElidedRecordStore(t) // nothing archived — everything aged out
	line := compaction.PointerLine(compaction.PointerInfo{
		ID:          "r:abc12345",
		StartLine:   2,
		EndLine:     40,
		Bytes:       4096,
		Kind:        compaction.KindStacktrace,
		Purpose:     "panic_runtime_error",
		Tokens:      512,
		Description: "panic: runtime error: index out of range",
	})

	rows := ElidedRecordsFrom(store, []string{line})
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	row := rows[0]
	if row.Found || row.Text != "" {
		t.Errorf("row = %+v, want Found false with no text for a purged run", row)
	}
	if row.ID != "r:abc12345" || row.Description != "panic: runtime error: index out of range" ||
		row.Kind != compaction.KindStacktrace || row.Purpose != "panic_runtime_error" ||
		row.Tokens != 512 || row.Bytes != 4096 || row.StartLine != 2 || row.EndLine != 40 {
		t.Errorf("row = %+v, want every pointer clause preserved", row)
	}
	if got := row.Category(); got != "error" {
		t.Errorf("Category() = %q, want \"error\" for a purged stacktrace pointer", got)
	}
}

// TestElidedRecordsFromTextOnlyStore covers *CompactStore, the session's own
// in-memory store, which satisfies Get but has no records to hand back: the
// view must still resolve text and fall back to the pointer's labels.
func TestElidedRecordsFromTextOnlyStore(t *testing.T) {
	var textOnly ElidedTextReader = NewCompactStore()
	if _, ok := textOnly.(elidedRecordStore); ok {
		t.Fatal("fixture: CompactStore must not satisfy the record lens")
	}
	store := NewCompactStore()
	const id = "elide-3" // a legacy counter id, as CompactStore mints
	store.Put(id, "legacy counter original\n")

	line := legacyPointerLine(id, "counter preview", 9)
	rows := ElidedRecordsFrom(store, []string{id, line, "elide-404"})
	if len(rows) != 3 {
		t.Fatalf("got %d rows, want 3", len(rows))
	}
	for i, wantID := range []string{id, id, "elide-404"} {
		if rows[i].ID != wantID {
			t.Errorf("row %d ID = %q, want %q", i, rows[i].ID, wantID)
		}
	}
	if rows[0].Text != "legacy counter original\n" || rows[0].Bytes != len("legacy counter original\n") {
		t.Errorf("raw-id row = %+v, want the text and a len(Text) byte count", rows[0])
	}
	if rows[1].Description != "counter preview" || rows[1].Tokens != 9 {
		t.Errorf("pointer row = %+v, want the pointer's labels (no record lens here)", rows[1])
	}
	if rows[2].Found {
		t.Errorf("unknown counter row = %+v, want Found false", rows[2])
	}
}

// TestElidedRecordsFromNilStore renders a history before a store is open:
// labels only, nothing found, no panic.
func TestElidedRecordsFromNilStore(t *testing.T) {
	line := compaction.PointerLine(compaction.PointerInfo{
		ID: "r:cafe0001", Tokens: 4, Description: "no store wired",
	})
	rows := ElidedRecordsFrom(nil, []string{"r:cafe0001", line})
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(rows))
	}
	for i, row := range rows {
		if row.Found || row.Text != "" {
			t.Errorf("row %d = %+v, want unfound with no text", i, row)
		}
		if row.ID != "r:cafe0001" {
			t.Errorf("row %d ID = %q, want %q", i, row.ID, "r:cafe0001")
		}
	}
	if rows[1].Description != "no store wired" {
		t.Errorf("pointer row lost its description with no store: %+v", rows[1])
	}
	if got := ElidedRecordsFrom(nil, nil); got != nil {
		t.Errorf("no refs = %+v, want nil", got)
	}
}

// TestSessionGetElidedRecordsIsTheStoreParameterisedView pins why this is a
// method taking a store rather than a method reading one off the Session: the
// store is injected (main.go shares one across agents; shadow runs use
// CompactStore), while the ids come from the session's own pointers.
func TestSessionGetElidedRecordsIsTheStoreParameterisedView(t *testing.T) {
	rec := elidedFixtureRecord(elidedText, "session-method")
	rec.ContentKind = string(compaction.KindLog)
	rec.Purpose = "test_output"
	store := mustElidedRecordStore(t, rec)

	s := newCompactSession(nil)
	line := compaction.PointerLine(compaction.PointerInfo{
		ID: rec.ID, Tokens: 31, Description: "failing test output",
	})
	gone := legacyPointerLine("r:dead0001", "gone", 2)
	text := "… see " + line + " and " + gone

	// Ids harvested from the transcript: enough to find the run, not enough
	// to describe one that is already aged out.
	rows := s.GetElidedRecords(store, ElidedRecordIDs(text))
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want one per pointer in the transcript: %+v", len(rows), rows)
	}
	if !rows[0].Found || rows[0].Kind != compaction.KindLog ||
		rows[0].Purpose != "test_output" || rows[0].Bytes != len(elidedText) {
		t.Errorf("row 0 = %+v, want the session's pointer resolved against the injected store", rows[0])
	}
	if rows[1].Found || rows[1].Description != "" {
		t.Errorf("row 1 = %+v, want an unfound bare-id row with no labels to show", rows[1])
	}
	// The whole pointer lines instead: the same call, and now a row for the
	// run the store dropped still has its preview to render.
	lines := s.GetElidedRecords(store, []string{line, gone})
	if len(lines) != 2 || !lines[0].Found || lines[0].Description != "failing test output" {
		t.Fatalf("line refs = %+v, want the first run resolved with its preview", lines)
	}
	if lines[1].Found || lines[1].Description != "gone" || lines[1].Tokens != 2 {
		t.Errorf("aged-out row = %+v, want an unfound row that keeps its pointer preview", lines[1])
	}
	plain := ElidedRecordsFrom(store, ElidedRecordIDs(text))
	if len(plain) != len(rows) {
		t.Errorf("method and function disagree on row count: %d vs %d", len(rows), len(plain))
	}
	for i := range plain {
		if plain[i] != rows[i] {
			t.Errorf("method row %d = %+v, function row = %+v; the method must only delegate", i, rows[i], plain[i])
		}
	}
}

// --- Line -----------------------------------------------------------------------

// TestElidedRecordInfoLineRoundTrip proves a re-rendered pointer still parses
// to the same run: a restored or copied pointer must not lose its size, kind,
// purpose or description on the way back out.
func TestElidedRecordInfoLineRoundTrip(t *testing.T) {
	rec := elidedFixtureRecord(elidedText, "round-trip")
	rec.Summary = "failing test output"
	rec.ContentKind = string(compaction.KindLog)
	rec.Purpose = "test_output"
	rec.Tokens = 31
	rec.Bytes = len(elidedText)
	store := mustElidedRecordStore(t, rec)

	rows := ElidedRecordsFrom(store, []string{rec.ID})
	if len(rows) != 1 || !rows[0].Found {
		t.Fatalf("fixture rows = %+v, want the run resolved", rows)
	}
	// The span only a pointer can supply (records carry none), so a
	// re-render of a run resolved by bare id would lose it: set it the way
	// a pointer-derived row would have it.
	rows[0].StartLine, rows[0].EndLine = 3, 12

	line := rows[0].Line()
	p, ok := compaction.ParsePointer(line)
	if !ok {
		t.Fatalf("Line() %q does not parse back as a pointer", line)
	}
	if p.ID != rec.ID || p.Bytes != len(elidedText) || p.Kind != compaction.KindLog ||
		p.Purpose != "test_output" || p.Tokens != 31 ||
		p.Summary != "failing test output" {
		t.Errorf("round trip = %+v, from row %+v", p, rows[0])
	}
	if p.Lines == nil || *p.Lines != [2]int{3, 12} {
		t.Errorf("round-tripped span = %v, want [3 12]", p.Lines)
	}
	// Re-rendering the parsed pointer is stable: a transcript that stores
	// the re-render never drifts a second time.
	if again := ElidedRecordsFrom(store, []string{line}); again[0].Line() != line {
		t.Errorf("second render drifted:\n first: %s\nsecond: %s", line, again[0].Line())
	}
}

// --- ElidedRecordIDs -------------------------------------------------------------

// TestElidedRecordIDsOrderAndDedupe mixes the old and new pointer shapes in
// one transcript — including the same run pointed at twice — and pins that the
// ids come back in reading order, once each.
func TestElidedRecordIDsOrderAndDedupe(t *testing.T) {
	const legacyID = "elide-7"
	newFirst := compaction.PointerLine(compaction.PointerInfo{
		ID: "r:1111aaaa", StartLine: 1, EndLine: 4, Bytes: 128,
		Kind: compaction.KindTable, Purpose: "tabular_output", Tokens: 20,
		Description: "table of results",
	})
	legacy := legacyPointerLine(legacyID, "older pointer", 6)
	newSecond := compaction.PointerLine(compaction.PointerInfo{
		ID: "r:2222bbbb", Tokens: 3, Description: "a panic: runtime error: nil map",
	})
	text := "header\n" + newFirst + "\n…\n" + legacy + "\n" + newFirst +
		"\n" + newSecond + "\nand a literal [[elided nope]] that is not a pointer\n"

	got := ElidedRecordIDs(text)
	want := []string{"r:1111aaaa", legacyID, "r:2222bbbb"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("ElidedRecordIDs = %v, want %v (reading order, deduped)", got, want)
	}
	if empty := ElidedRecordIDs("nothing was elided here"); empty != nil {
		t.Errorf("pointer-free text = %v, want nil", empty)
	}
	// The ids it mints are ids the store can be asked for: feeding them
	// straight back yields one row per id rather than an error.
	store := mustElidedRecordStore(t)
	if rows := ElidedRecordsFrom(store, got); len(rows) != len(want) {
		t.Errorf("round trip through the store gave %d rows, want %d", len(rows), len(want))
	}
}

// --- Category --------------------------------------------------------------------

// TestElidedRecordInfoCategory pins the display buckets. It exists to keep the
// label coarse and total — every input gets a word, including the unknown
// ones — not to re-derive classification: these are labels over Kind and
// Purpose as already decided upstream, never persisted and never scored.
func TestElidedRecordInfoCategory(t *testing.T) {
	for _, tc := range []struct {
		name    string
		kind    string
		purpose string
		want    string
	}{
		{"nothing known", "", "", "unknown"},
		{"prose", "text", "", "documentation"},
		{"bare log", "log", "", "log output"},
		{"test log", "log", "test_output", "test output"},
		{"build log", "log", "build_output", "build output"},
		{"command log", "log", "command_output", "command output"},
		{"applied patch", "diff", "patch_applied", "patch"},
		{"bare diff", "diff", "", "patch"},
		{"fenced source", "code", "fenced_source", "source"},
		{"bare code", "code", "", "source"},
		{"json doc", "json", "json_document", "structured data"},
		{"table", "table", "tabular_output", "structured data"},
		{"panic trace", "stacktrace", "panic_runtime_error", "error"},
		{"bare trace", "stacktrace", "", "error"},
		{"purpose outranks prose kind", "text", "panic_runtime_error", "error"},
		{"purpose outranks log kind", "log", "traceback_most_recent_call_last", "error"},
		{"unclassified kind, plain purpose", "nonsense", "other", "unknown"},
		{"whitespace and case are tolerated", " JSON ", " JSON_DOCUMENT ", "structured data"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := ElidedRecordInfo{ID: "r:00000000", Kind: compaction.SegmentKind(tc.kind), Purpose: tc.purpose}
			if got := info.Category(); got != tc.want {
				t.Errorf("Category(kind=%q, purpose=%q) = %q, want %q", tc.kind, tc.purpose, got, tc.want)
			}
		})
	}
	// Category is pure: labelling must not touch the fields it reads, or a
	// renderer calling it per frame would corrupt its own row.
	info := ElidedRecordInfo{ID: "r:00000000", Text: elidedText, Kind: "diff", Purpose: "patch_applied", Bytes: 7}
	before := info
	_ = info.Category()
	if info != before {
		t.Errorf("Category mutated its receiver: %+v -> %+v", before, info)
	}
}
