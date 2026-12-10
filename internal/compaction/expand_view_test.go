package compaction

// expand_view_test.go covers the archive's human-facing read side: listing
// order and bounds, the metadata-only explanation (including the legacy
// record's missing labels), the restore line's exact wording, FindArchives'
// honest degradation when the reranker is unavailable, and WriteArchiveOriginal
// — verbatim bytes, 0600, and an id that cannot escape the target directory.

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestListArchivedKeepsStoreOrderAndLabels(t *testing.T) {
	s := NewStore()
	s.PutRecord(Record{
		ID: "r:aaaa1111", Text: strings.Repeat("x", 4096), Kind: RecordKindToolOutput,
		Origin: Origin{Source: "tool:Bash", Ref: "call_9"}, Tokens: 1024, Bytes: 18 * 1024,
		Summary: "go test ./...", ContentKind: "log", Purpose: "test_output",
		HitCount: 3, ExpandCount: 2,
	})
	s.PutRecord(Record{ID: "r:bbbb2222", Text: "history run", Kind: RecordKindElidedSegment,
		Origin: Origin{Source: OriginSourceHistory}, Tokens: 7})
	s.PutRecord(Record{ID: "r:cccc3333", Text: "no origin", Tokens: 1})

	refs := ListArchived(s, 0)
	if len(refs) != 3 {
		t.Fatalf("ListArchived() returned %d refs, want every record", len(refs))
	}
	if refs[0].ID != "r:aaaa1111" || refs[1].ID != "r:bbbb2222" || refs[2].ID != "r:cccc3333" {
		t.Errorf("refs are not in store (first-appearance) order: %v", []string{refs[0].ID, refs[1].ID, refs[2].ID})
	}

	head := refs[0]
	if head.Kind != RecordKindToolOutput || head.Content != "log" || head.Purpose != "test_output" {
		t.Errorf("head labels = %+v, want kind/content/purpose from the record", head)
	}
	if head.Tool != "Bash" {
		t.Errorf("head.Tool = %q, want the tool: prefix stripped", head.Tool)
	}
	if head.Bytes != 18*1024 {
		t.Errorf("head.Bytes = %d, want the record's own Bytes field", head.Bytes)
	}
	if head.Summary != "go test ./..." || head.Hits != 3 || head.Expands != 2 {
		t.Errorf("head ledger/summary = %+v, want summary + 3 hits + 2 expands", head)
	}

	// A non-tool origin yields no tool, not the source quoted back with the
	// prefix logic misfiring.
	if refs[1].Tool != "" {
		t.Errorf("history record Tool = %q, want empty", refs[1].Tool)
	}
	// A legacy record (no Bytes key) falls back to the text length it already
	// has in memory — never a re-read, and never 0.
	if refs[2].Bytes != len("no origin") {
		t.Errorf("legacy ref.Bytes = %d, want len(Text) = %d", refs[2].Bytes, len("no origin"))
	}
	if refs[2].Content != "" {
		t.Errorf("legacy ref.Content = %q, want empty for a record predating ContentKind", refs[2].Content)
	}
}

func TestListArchivedBoundsLimit(t *testing.T) {
	s := NewStore()
	const total = DefaultListArchivedLimit + MaxListArchivedLimit
	for i := 0; i < total; i++ {
		s.PutRecord(Record{ID: "r:" + padIndex(i), Text: "body", Tokens: 1})
	}
	if got := ListArchived(s, 0); len(got) != DefaultListArchivedLimit {
		t.Errorf("limit 0 returned %d refs, want the default %d", len(got), DefaultListArchivedLimit)
	}
	if got := ListArchived(s, -5); len(got) != DefaultListArchivedLimit {
		t.Errorf("negative limit returned %d refs, want the default %d", len(got), DefaultListArchivedLimit)
	}
	if got := ListArchived(s, 3); len(got) != 3 || got[0].ID != "r:"+padIndex(0) {
		t.Errorf("limit 3 returned %d refs starting %q, want 3 from the front", len(got), got[0].ID)
	}
	if got := ListArchived(s, total*2); len(got) != MaxListArchivedLimit {
		t.Errorf("over-cap limit returned %d refs, want the cap %d", len(got), MaxListArchivedLimit)
	}
	if got := ListArchived(nil, 10); got != nil {
		t.Errorf("a nil store must yield nil, got %d refs", len(got))
	}
	if got := ListArchived(NewStore(), 10); len(got) != 0 {
		t.Errorf("an empty store must yield no refs, got %d", len(got))
	}
}

// padIndex builds a sortable record id suffix.
func padIndex(i int) string {
	s := []byte{byte('0' + i/100%10), byte('0' + i/10%10), byte('0' + i%10)}
	return string(s)
}

func TestExplainArchiveFullyLabelledRecord(t *testing.T) {
	s := NewStore()
	s.PutRecord(Record{
		ID: "r:1a2b3c4d", Text: "go test ./...\nFAIL dates.py\n", Kind: RecordKindElidedSegment,
		Origin: Origin{Source: "tool:Bash", Ref: "call_9"}, Tokens: 4600, Bytes: 18 * 1024,
		Summary: "go test ./... FAIL dates.py", ContentKind: "log", Purpose: "test_output",
		HitCount: 3, ExpandCount: 2,
	})

	desc, ok := ExplainArchive(s, "r:1a2b3c4d")
	if !ok {
		t.Fatal("ExplainArchive() ok = false for a known id")
	}
	for _, want := range []string{
		RecordKindElidedSegment, "log", "test_output", "18 KB", "4.6k tok",
		"tool:Bash", "call_9", "go test ./... FAIL dates.py",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("desc %q omits %q", desc, want)
		}
	}
	if !strings.HasSuffix(desc, ExpandRestoreLine("r:1a2b3c4d")) {
		t.Errorf("desc %q must end with the restore line %q", desc, ExpandRestoreLine("r:1a2b3c4d"))
	}
	if strings.Contains(desc, "0 B") || strings.Contains(desc, " · · ") {
		t.Errorf("desc %q carries a zero or an empty clause", desc)
	}
}

func TestExplainArchiveOmitsUnknownLabels(t *testing.T) {
	s := NewStore()
	// A legacy record: id and text and nothing else (no tokens, no byte size,
	// no content kind, no purpose, no origin, no summary).
	s.PutRecord(Record{ID: "elide-7", Text: "the only thing we still have"})

	desc, ok := ExplainArchive(s, "elide-7")
	if !ok {
		t.Fatal("ExplainArchive() ok = false for a known legacy id")
	}
	for _, unwanted := range []string{"0 B", "0 tok", "()", " · · ", "  ", "tool:"} {
		if strings.Contains(desc, unwanted) {
			t.Errorf("desc %q renders unknown metadata as %q instead of omitting it", desc, unwanted)
		}
	}
	if !strings.Contains(desc, "the only thing we still have") {
		t.Errorf("desc %q must fall back to a text preview when the record has no summary", desc)
	}
	if !strings.HasSuffix(desc, "expand id=elide-7") {
		t.Errorf("desc %q must still end with the restore line", desc)
	}
}

func TestExplainArchiveUnknownIDAndNilStore(t *testing.T) {
	s := NewStore()
	s.PutRecord(Record{ID: "r:present1", Text: "here", Tokens: 1})

	if desc, ok := ExplainArchive(s, "r:absent00"); ok || desc != "" {
		t.Errorf("ExplainArchive() on an unknown id = (%q, %v), want (\"\", false)", desc, ok)
	}
	if desc, ok := ExplainArchive(nil, "r:present1"); ok || desc != "" {
		t.Errorf("ExplainArchive() on a nil store = (%q, %v), want (\"\", false)", desc, ok)
	}
}

func TestExpandRestoreLineWording(t *testing.T) {
	// Exactly the text a truncated history line and the transcript show, so
	// what a user reads is what they type.
	if got := ExpandRestoreLine("r:1a2b3c4d"); got != "expand id=r:1a2b3c4d" {
		t.Errorf("ExpandRestoreLine() = %q, want %q", got, "expand id=r:1a2b3c4d")
	}
}

func TestFindArchivesWithoutPipelineIsLexical(t *testing.T) {
	s := NewStore()
	s.PutRecord(Record{ID: "r:hit1", Text: "ValueError: month out of range in dates.py",
		Kind: RecordKindToolOutput, Origin: Origin{Source: "tool:Bash"}, Tokens: 20})
	s.PutRecord(Record{ID: "r:miss", Text: "an unrelated progress line",
		Kind: RecordKindToolOutput, Tokens: 5})

	refs, ranked, note := FindArchives(context.Background(), nil, s, "ValueError dates", 5)
	if ranked {
		t.Error("ranked = true without a pipeline; the caller would claim a ranking it never had")
	}
	if strings.TrimSpace(note) == "" {
		t.Error("a fallback must carry a note explaining the ordering")
	}
	if len(refs) == 0 || refs[0].ID != "r:hit1" {
		t.Fatalf("refs = %+v, want the lexical match first", refs)
	}
	if refs[0].Tool != "Bash" {
		t.Errorf("ref = %+v, want the shared record→ref projection on the lexical path too", refs[0])
	}
}

func TestFindArchivesRerankerOutageStillLists(t *testing.T) {
	// A fresh fixture: a failing backend poisons the client for auth-class
	// errors, so this outage test must not share one with anything else.
	d := newDecisionsServer(t, statusHandler(http.StatusInternalServerError, `{"error": {"message": "reranker down"}}`))
	store := NewStore()
	p := NewPipeline(ResolvedBackend{Backend: Backend{Name: "test", URL: d.srv.URL, Model: "jev-latest"}, APIKey: "k"}, "k", nil, PipelineOptions{})
	p.EnableRelocation(store, 0.35)
	store.PutRecord(Record{ID: "r:hit1", Text: "ValueError: month out of range in dates.py",
		Kind: RecordKindToolOutput, Origin: Origin{Source: "tool:Bash"}, Tokens: 20})
	store.PutRecord(Record{ID: "r:hit2", Text: "traceback with ValueError in dates.py too",
		Kind: RecordKindToolOutput, Tokens: 18})

	refs, ranked, note := FindArchives(context.Background(), p, store, "ValueError dates", 5)
	if ranked {
		t.Error("ranked = true while the reranker is failing")
	}
	if len(refs) == 0 {
		t.Fatal("an outage must not cost the user their archive list")
	}
	if strings.TrimSpace(note) == "" {
		t.Error("the degraded result must carry the reason")
	}
	// A nil store degrades the same way rather than panicking.
	if got, ranked, _ := FindArchives(context.Background(), p, nil, "anything", 5); ranked || len(got) != 0 {
		t.Errorf("nil store = (%d refs, ranked %v), want no refs and no ranking claim", len(got), ranked)
	}
}

func TestWriteArchiveOriginalRoundTripsVerbatim(t *testing.T) {
	s, _ := openFileStore(t, "records.jsonl")
	rec := sampleRecord("r:1a2b3c4d") // text carries quotes, a backslash and newlines
	s.PutRecord(rec)

	dir := filepath.Join(t.TempDir(), "expands") // does not exist yet
	path, err := WriteArchiveOriginal(s, "r:1a2b3c4d", dir)
	if err != nil {
		t.Fatalf("WriteArchiveOriginal() error = %v", err)
	}
	if filepath.Base(path) != "late-expand-r:1a2b3c4d.txt" {
		t.Errorf("path = %q, want late-expand-<sanitised id>.txt", path)
	}
	if filepath.Dir(path) != dir {
		t.Errorf("path %q is not under %q", path, dir)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(data) != rec.Text {
		t.Errorf("spilled text = %q, want the record verbatim %q", string(data), rec.Text)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("file mode = %o, want 0600", perm)
	}
	if dirInfo, err := os.Stat(dir); err != nil || dirInfo.Mode().Perm()&0o077 != 0 {
		t.Errorf("dir mode = %v, want no group/other access", dirInfo.Mode())
	}
}

func TestWriteArchiveOriginalRefusesEscapingAndUnknownIDs(t *testing.T) {
	s := NewStore()
	// A store can legitimately hold a hostile id (a reloaded JSONL line); the
	// file-name path must still refuse it.
	hostile := "../../etc/passwd"
	s.PutRecord(Record{ID: hostile, Text: "escape attempt", Tokens: 3})
	s.PutRecord(Record{ID: `winsy\path`, Text: "separator", Tokens: 2})

	dir := t.TempDir()
	for _, id := range []string{hostile, `winsy\path`, "/absolute/id", "", "   ", "r:absent00"} {
		path, err := WriteArchiveOriginal(s, id, dir)
		if err == nil {
			t.Errorf("WriteArchiveOriginal(%q) error = nil, want a refusal (wrote %s)", id, path)
		}
		if path != "" {
			t.Errorf("WriteArchiveOriginal(%q) returned path %q alongside the error", id, path)
		}
	}
	if _, err := os.Stat(filepath.Clean(filepath.Join(dir, "..", "..", "etc", "passwd"))); err == nil {
		t.Error("the traversal id wrote outside the target directory")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("refusals left %d files behind: %v", len(entries), entries)
	}
	if _, err := WriteArchiveOriginal(nil, "r:1a2b3c4d", dir); err == nil {
		t.Error("a nil store must be refused, not silently ignored")
	}
}
