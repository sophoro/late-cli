package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"late/internal/client"
	"late/internal/common"
	"late/internal/compaction"
	"late/internal/session"
	"late/internal/tool"
)

// largeDumpTool is a fake tool whose result is configurable: big enough to
// cross MinCompactToolResultChars, multi-paragraph so it segments, with one
// SECRET marker per paragraph placed past the first 60 characters (a
// pointer's preview can therefore never leak it).
type largeDumpTool struct {
	name   string
	output string
}

func (t largeDumpTool) Name() string {
	if t.name == "" {
		return "large_dump"
	}
	return t.name
}
func (t largeDumpTool) Description() string { return "Emits a large multi-paragraph output." }
func (t largeDumpTool) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{}}`)
}
func (t largeDumpTool) RequiresConfirmation(json.RawMessage) bool { return false }
func (t largeDumpTool) CallString(json.RawMessage) string         { return "Dumping..." }
func (t largeDumpTool) Execute(context.Context, json.RawMessage) (string, error) {
	return t.output, nil
}

// largeDumpOutput builds `paras` paragraphs of ~600 chars each (over the
// 80-char tiny-paragraph floor, under the 1200-byte segment cap, so each
// paragraph is exactly one segment).
func largeDumpOutput(paras int) string {
	var b strings.Builder
	for i := 1; i <= paras; i++ {
		b.WriteString(strings.Repeat(fmt.Sprintf("p%d ", i), 200))
		b.WriteString(fmt.Sprintf("PARA-%d-SECRET", i))
		b.WriteString("\n\n")
	}
	return strings.TrimSuffix(b.String(), "\n\n")
}

// stubDecisionsServer is a minimal System One decisions endpoint: every
// request is answered with a score per asked ref, decided by scoreFor. The
// returned counter counts served requests.
func stubDecisionsServer(t *testing.T, scoreFor func(ref string) float64) (*httptest.Server, *int32) {
	t.Helper()
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			t.Errorf("read decisions request body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var req struct {
			Questions map[string]json.RawMessage `json:"questions"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Errorf("decode decisions request body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		answers := make(map[string]any, len(req.Questions))
		for ref := range req.Questions {
			answers[ref] = map[string]any{"type": "noul", "noul": scoreFor(ref)}
		}
		resp, err := json.Marshal(map[string]any{"answers": answers})
		if err != nil {
			t.Errorf("marshal decisions response: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(resp)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// evenBelowOddAbove scores even-numbered segments below the 0.35 threshold
// and odd-numbered ones above it, so relocation has both kinds to work with.
func evenBelowOddAbove(ref string) float64 {
	var n int
	if _, err := fmt.Sscanf(ref, "seg-%d", &n); err == nil && n%2 == 0 {
		return 0.05
	}
	return 0.9
}

// newCompactionSession builds a session with the dump and expand tools
// registered, mirroring main()'s enabled-mode wiring.
func newCompactionSession(t *testing.T, store *compaction.Store) *session.Session {
	t.Helper()
	c := client.NewClient(client.Config{BaseURL: "http://localhost:0"})
	sess := session.New(c, filepath.Join(t.TempDir(), "history.json"), nil, "", true)
	sess.Registry.Register(largeDumpTool{output: largeDumpOutput(8)})
	sess.Registry.Register(largeDumpTool{name: "small_dump", output: "tiny result"})
	sess.Registry.Register(tool.ExpandTool{Store: store})
	return sess
}

// callTool runs one tool call through ExecuteToolCalls and returns the tool
// result message that entered history.
func callTool(t *testing.T, sess *session.Session, id, name, args string) string {
	t.Helper()
	return callToolCtx(t, context.Background(), sess, id, name, args)
}

// callToolCtx is callTool with an explicit context, so a test can carry the
// orchestrator id (common.OrchestratorIDKey) that ExecuteToolCalls resolves
// the per-agent compaction apply policy from.
func callToolCtx(t *testing.T, ctx context.Context, sess *session.Session, id, name, args string) string {
	t.Helper()
	err := ExecuteToolCalls(ctx, sess, []client.ToolCall{
		{ID: id, Function: client.FunctionCall{Name: name, Arguments: args}},
	}, nil)
	if err != nil {
		t.Fatalf("ExecuteToolCalls(%s) error = %v", name, err)
	}
	last := sess.History[len(sess.History)-1]
	if last.Role != "tool" || last.ToolCallID != id {
		t.Fatalf("history tail = role %q id %q, want the tool result for %s", last.Role, last.ToolCallID, id)
	}
	return last.Content.String()
}

func hits(t *testing.T, counter *int32) int {
	t.Helper()
	return int(atomic.LoadInt32(counter))
}

// TestExecuteToolCalls_CompactionEnabledRelocatesAndExpandRetrieves is the
// end-to-end enabled-mode check: an oversized tool result enters history
// compacted (pointers + kept segments + trailer), the elided original never
// leaks into history, and the expand tool retrieves it from the store.
func TestExecuteToolCalls_CompactionEnabledRelocatesAndExpandRetrieves(t *testing.T) {
	srv, counter := stubDecisionsServer(t, evenBelowOddAbove)
	store := compaction.NewStore()
	pipeline := compaction.NewPipeline(
		compaction.ResolvedBackend{Backend: compaction.Backend{Name: "test", URL: srv.URL, Model: "jev-latest"}, APIKey: "k"},
		"k", nil, compaction.PipelineOptions{})
	pipeline.EnableRelocation(store, 0.35)
	SetToolResultCompactor(pipeline)
	t.Cleanup(func() { SetToolResultCompactor(nil) })

	sess := newCompactionSession(t, store)
	output := largeDumpOutput(8)
	if len(output) <= MinCompactToolResultChars {
		t.Fatalf("test output is only %d chars, must exceed the %d-char threshold", len(output), MinCompactToolResultChars)
	}

	dumped := callTool(t, sess, "call_1", "large_dump", "{}")
	// Four non-adjacent paragraphs score below the threshold: four runs, four
	// content-addressed pointers (r:<8hex>) with line ranges.
	if got := strings.Count(dumped, "[[elided id=r:"); got != 4 {
		t.Errorf("history tool result carries %d content-id pointers, want 4:\n%s", got, dumped)
	}
	if !strings.Contains(dumped, " lines=") {
		t.Errorf("history tool result pointers missing the line ranges:\n%s", dumped)
	}
	if !strings.Contains(dumped, "PARA-1-SECRET") || !strings.Contains(dumped, "PARA-3-SECRET") {
		t.Errorf("history tool result lost a high-scoring segment:\n%s", dumped)
	}
	if strings.Contains(dumped, "PARA-2-SECRET") || strings.Contains(dumped, "PARA-4-SECRET") {
		t.Errorf("history tool result leaked an elided original:\n%s", dumped)
	}
	if !strings.Contains(dumped, "4 segments elided — use the expand tool with the elided ids to retrieve originals") {
		t.Errorf("history tool result missing the expand trailer:\n%s", dumped)
	}

	// The elided original sits in the store under its content id — derived
	// exactly as the pipeline does: ContentID(runText, salt=toolName, "r").
	segs := compaction.SegmentSegments(output, 0)
	seg2ID := compaction.ContentID(segs[1].Text, "large_dump", "r")
	if _, ok := store.Get(seg2ID); !ok {
		t.Errorf("store must hold seg-2 under its content id %s", seg2ID)
	}

	// The expand tool retrieves the elided original from the shared store —
	// and its own result must not be re-compacted (no new scoring requests).
	before := hits(t, counter)
	expanded := callTool(t, sess, "call_2", "expand", `{"id":"`+seg2ID+`"}`)
	if hits(t, counter) != before {
		t.Errorf("expand result was re-compacted: %d new scoring requests", hits(t, counter)-before)
	}
	// seg-2 is paragraph 2 plus its trailing blank-line separator.
	want := segs[1].Text
	if expanded != want {
		t.Errorf("expand(%s) = %q, want the stored original %q", seg2ID, truncateForTest(expanded), truncateForTest(want))
	}

	// The byte-for-byte inverse: reconstructing the history result (trailer
	// stripped) restores the tool's raw output. evenBelowOddAbove elides the
	// even segments: seg-2, seg-4, seg-6, seg-8 — none adjacent, so four
	// single-segment runs in segment order.
	ids := []string{
		compaction.ContentID(segs[1].Text, "large_dump", "r"),
		compaction.ContentID(segs[3].Text, "large_dump", "r"),
		compaction.ContentID(segs[5].Text, "large_dump", "r"),
		compaction.ContentID(segs[7].Text, "large_dump", "r"),
	}
	trailer := "\n\n4 segments elided — use the expand tool with the elided ids to retrieve originals (" + strings.Join(ids, ", ") + ")."
	compacted := strings.TrimSuffix(dumped, trailer)
	if compacted == dumped {
		t.Fatalf("history result missing the expand trailer with the elided ids:\n%s", dumped)
	}
	if restored := compaction.Reconstruct(compacted, store); restored != output {
		t.Errorf("Reconstruct(history result) is not byte-for-byte:\n got %q\nwant %q", truncateForTest(restored), truncateForTest(output))
	}

	// Unknown ids produce the documented error result — legacy id shapes too.
	unknown := callTool(t, sess, "call_3", "expand", `{"id":"elide-999"}`)
	if !strings.Contains(unknown, "unknown elided id") {
		t.Errorf("expand(unknown id) = %q, want the unknown-id error result", unknown)
	}
}

// TestExecuteToolCalls_CompactionFileBackedStoreSurvivesReopen is the Step
// 12 end-to-end: enabled mode with the store backed by a real JSONL file.
// The elided original is retrievable in-session, carries its full record
// metadata (tool origin, kind, segment ids, summary, tokens), and — the gap
// this step closes — is still retrievable from a freshly reopened store,
// so [[elided …]] pointers in a persisted session no longer dangle after a
// restart.
func TestExecuteToolCalls_CompactionFileBackedStoreSurvivesReopen(t *testing.T) {
	srv, _ := stubDecisionsServer(t, evenBelowOddAbove)
	storePath := filepath.Join(t.TempDir(), "compaction-store.jsonl")
	store, err := compaction.OpenStore(storePath)
	if err != nil {
		t.Fatalf("OpenStore() error = %v", err)
	}
	pipeline := compaction.NewPipeline(
		compaction.ResolvedBackend{Backend: compaction.Backend{Name: "test", URL: srv.URL, Model: "jev-latest"}, APIKey: "k"},
		"k", nil, compaction.PipelineOptions{})
	pipeline.EnableRelocation(store, 0.35)
	SetToolResultCompactor(pipeline)
	t.Cleanup(func() { SetToolResultCompactor(nil) })

	sess := newCompactionSession(t, store)
	output := largeDumpOutput(8)
	callTool(t, sess, "call_1", "large_dump", "{}")

	segs := compaction.SegmentSegments(output, 0)
	seg2ID := compaction.ContentID(segs[1].Text, "large_dump", "r")

	// The record carries the pipeline's metadata, not just the text — and
	// since P3 the producing tool-call id, so expand can look up the
	// supersession index by it.
	rec, ok := store.GetRecord(seg2ID)
	if !ok {
		t.Fatalf("store must hold a record for %s", seg2ID)
	}
	if rec.Kind != compaction.RecordKindElidedSegment {
		t.Errorf("Kind = %q, want %q", rec.Kind, compaction.RecordKindElidedSegment)
	}
	if rec.Origin != (compaction.Origin{Source: "tool:large_dump", Ref: "call_1", Turn: 0}) {
		t.Errorf("Origin = %+v, want {tool:large_dump call_1 0}", rec.Origin)
	}
	if len(rec.SegmentIDs) != 1 || rec.SegmentIDs[0] != "seg-2" {
		t.Errorf("SegmentIDs = %v, want [seg-2]", rec.SegmentIDs)
	}
	if rec.Tokens != segs[1].Tokens {
		t.Errorf("Tokens = %d, want %d", rec.Tokens, segs[1].Tokens)
	}
	if want := compaction.Summarise(segs[1].Text, compaction.SummaryMaxChars); rec.Summary != want {
		t.Errorf("Summary = %q, want the pointer summary %q", rec.Summary, want)
	}

	// Touch the expand counter the way the expand path will (Step 13).
	if !store.Touch(seg2ID, true, false) {
		t.Fatal("Touch on a stored record must report found")
	}

	// REOPEN — the restart/resume case every in-memory build failed: the
	// persisted record must resolve for both the raw read side and the
	// expand tool wired against the reopened store.
	reopened, err := compaction.OpenStore(storePath)
	if err != nil {
		t.Fatalf("reopen OpenStore() error = %v", err)
	}
	if text, ok := reopened.Get(seg2ID); !ok || text != segs[1].Text {
		t.Errorf("reopened Get(%s) = (%q, %v), want the stored original", seg2ID, truncateForTest(text), ok)
	}
	rec2, ok := reopened.GetRecord(seg2ID)
	if !ok {
		t.Fatalf("reopened store must hold the record for %s", seg2ID)
	}
	if rec2.ExpandCount != 1 {
		t.Errorf("reopened ExpandCount = %d, want 1 (the touch survives reload)", rec2.ExpandCount)
	}
	if rec2.Origin != rec.Origin || rec2.Kind != rec.Kind || rec2.Tokens != rec.Tokens || rec2.Summary != rec.Summary ||
		len(rec2.SegmentIDs) != 1 || rec2.SegmentIDs[0] != "seg-2" {
		t.Errorf("reopened record = %+v, want the original metadata %+v", rec2, rec)
	}

	sess2 := newCompactionSession(t, reopened)
	expanded := callTool(t, sess2, "call_3", "expand", `{"id":"`+seg2ID+`"}`)
	if expanded != segs[1].Text {
		t.Errorf("expand after reopen = %q, want the stored original %q", truncateForTest(expanded), truncateForTest(segs[1].Text))
	}
}

// TestExecuteToolCalls_CompactionShadowMode: shadow mode scores and logs but
// the history result is byte-identical to the tool's output.
func TestExecuteToolCalls_CompactionShadowMode(t *testing.T) {
	srv, counter := stubDecisionsServer(t, evenBelowOddAbove)
	shadowPath := filepath.Join(t.TempDir(), "shadow.jsonl")
	shadow, err := compaction.NewShadowLogAt(shadowPath)
	if err != nil {
		t.Fatal(err)
	}
	pipeline := compaction.NewPipeline(
		compaction.ResolvedBackend{Backend: compaction.Backend{Name: "test", URL: srv.URL, Model: "jev-latest"}, APIKey: "k"},
		"k", shadow, compaction.PipelineOptions{})
	SetToolResultCompactor(pipeline)
	t.Cleanup(func() { SetToolResultCompactor(nil) })

	sess := newCompactionSession(t, compaction.NewStore())
	output := largeDumpOutput(8)
	got := callTool(t, sess, "call_1", "large_dump", "{}")
	if got != output {
		t.Error("shadow mode must leave the history tool result unchanged")
	}

	// The shadow log recorded one decision per segment.
	data, err := os.ReadFile(shadowPath)
	if err != nil {
		t.Fatalf("shadow log missing: %v", err)
	}
	lines := strings.Count(strings.TrimSpace(string(data)), "\n") + 1
	if lines != 8 {
		t.Errorf("shadow log has %d lines, want one per segment (8)", lines)
	}
	if hits(t, counter) == 0 {
		t.Error("shadow mode must still score through the decisions backend")
	}
}

// TestExecuteToolCalls_CompactionOff: no compactor installed → the result
// passes through untouched and the decisions backend is never contacted.
func TestExecuteToolCalls_CompactionOff(t *testing.T) {
	_, counter := stubDecisionsServer(t, evenBelowOddAbove) // server live, but must never be hit
	SetToolResultCompactor(nil)
	t.Cleanup(func() { SetToolResultCompactor(nil) })

	sess := newCompactionSession(t, compaction.NewStore())
	output := largeDumpOutput(8)
	got := callTool(t, sess, "call_1", "large_dump", "{}")
	if got != output {
		t.Error("compaction off must leave the history tool result unchanged")
	}
	if n := hits(t, counter); n != 0 {
		t.Errorf("compaction off must not score, got %d decisions requests", n)
	}
}

// TestExecuteToolCalls_CompactionFailOpenAndSmallResults: a broken backend
// must return the original result (never break a tool call over
// compaction), and results under the size threshold must not be scored at
// all. The 400 status is non-retryable, so the broken-backend case is fast.
func TestExecuteToolCalls_CompactionFailOpenAndSmallResults(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error": {"message": "down"}}`)
	}))
	t.Cleanup(srv.Close)

	store := compaction.NewStore()
	pipeline := compaction.NewPipeline(
		compaction.ResolvedBackend{Backend: compaction.Backend{Name: "test", URL: srv.URL, Model: "jev-latest"}, APIKey: "k"},
		"k", nil, compaction.PipelineOptions{})
	pipeline.EnableRelocation(store, 0.35)
	SetToolResultCompactor(pipeline)
	t.Cleanup(func() { SetToolResultCompactor(nil) })

	sess := newCompactionSession(t, store)
	output := largeDumpOutput(8)
	got := callTool(t, sess, "call_1", "large_dump", "{}")
	if got != output {
		t.Errorf("fail-open must keep the original result, got:\n%s", truncateForTest(got))
	}
	if store.Len() != 0 {
		t.Error("fail-open must not store elided originals")
	}

	// A small result is never offered to the compactor.
	callTool(t, sess, "call_2", "small_dump", "{}")
	if n := atomic.LoadInt32(&hits); n != 1 {
		t.Errorf("scoring requests = %d, want exactly the single (failed) oversized-result attempt", n)
	}
}

// TestMaybeCompactToolResult_Guards pins the executor-side guards without a
// backend: nil compactor, the size threshold, and the expand-tool exemption.
func TestMaybeCompactToolResult_Guards(t *testing.T) {
	SetToolResultCompactor(nil)
	t.Cleanup(func() { SetToolResultCompactor(nil) })

	big := strings.Repeat("x", MinCompactToolResultChars+1)
	if got := maybeCompactToolResult(context.Background(), "large_dump", big); got != big {
		t.Error("nil compactor must pass results through untouched")
	}

	calls := 0
	SetToolResultCompactor(compactorFunc(func(ctx context.Context, toolName, result string) string {
		calls++
		return "compacted"
	}))

	if got := maybeCompactToolResult(context.Background(), "large_dump", strings.Repeat("x", MinCompactToolResultChars)); got != strings.Repeat("x", MinCompactToolResultChars) {
		t.Error("results at the size threshold must not be compacted")
	}
	if got := maybeCompactToolResult(context.Background(), tool.ExpandToolName, big); got != big {
		t.Error("expand results must be exempt from re-compaction")
	}
	if got := maybeCompactToolResult(context.Background(), tool.RecallToolName, big); got != big {
		t.Error("recall results must be exempt from re-compaction (they are originals too)")
	}
	if got := maybeCompactToolResult(context.Background(), "large_dump", big); got != "compacted" {
		t.Errorf("oversized results must reach the compactor, got %q", truncateForTest(got))
	}
	if calls != 1 {
		t.Errorf("compactor invoked %d times, want 1", calls)
	}
}

// compactorFunc adapts a function to ToolResultCompactor (tests only).
type compactorFunc func(ctx context.Context, toolName, result string) string

func (f compactorFunc) CompactToolResult(ctx context.Context, toolName, result string) string {
	return f(ctx, toolName, result)
}

func truncateForTest(s string) string {
	if len(s) <= 120 {
		return s
	}
	return s[:117] + "..."
}

// TestExecuteToolCalls_SupersedeNoteOnExpand (P3): records carry the
// producing call id (context stamp); the pipeline's supersession index —
// fed by observeToolCall AND direct observations — turns a later edit into
// a staleness note the expand tool prepends above the original.
func TestExecuteToolCalls_SupersedeNoteOnExpand(t *testing.T) {
	srv, _ := stubDecisionsServer(t, evenBelowOddAbove)
	store := compaction.NewStore()
	pipeline := compaction.NewPipeline(
		compaction.ResolvedBackend{Backend: compaction.Backend{Name: "test", URL: srv.URL, Model: "jev-latest"}, APIKey: "k"},
		"k", nil, compaction.PipelineOptions{})
	pipeline.EnableRelocation(store, 0.35)
	SetToolResultCompactor(pipeline)
	t.Cleanup(func() { SetToolResultCompactor(nil) })

	sess := newCompactionSession(t, store)
	sess.Registry.Register(tool.ExpandTool{Store: store, Notes: pipeline})

	callTool(t, sess, "call_a", "large_dump", "{}")
	var runID string
	for _, r := range store.Records() {
		if r.Kind == compaction.RecordKindElidedSegment && r.Origin.Ref == "call_a" {
			runID = r.ID
			break
		}
	}
	if runID == "" {
		t.Fatal("no elided record attributed to call_a")
	}

	// The call A produced was, in truth, a view of one file; a later edit
	// touches that file. (Real sessions reach the index through
	// observeToolCall; the fake tool stands in for the read.)
	pipeline.ObserveToolCall("call_a", "read_file", `{"path":"/repo/main.go"}`)
	pipeline.ObserveToolCall("call_b", "target_edit", `{"path":"/repo/main.go"}`)

	res, err := sess.ExecuteTool(context.Background(), client.ToolCall{
		ID:       "call_x",
		Function: client.FunctionCall{Name: tool.ExpandToolName, Arguments: `{"id":"` + runID + `"}`},
	})
	if err != nil {
		t.Fatalf("expand error = %v", err)
	}
	if !strings.HasPrefix(res, "[note: possibly out of date:") {
		t.Fatalf("expand output = %q…, want the staleness note on top", truncate(res, 80))
	}
	if strings.Count(res, "\n") < 2 {
		t.Error("expand must return the note AND the original text")
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// --- Per-agent compaction apply policy -------------------------------------

// ctxForAgent tags ctx with the orchestrator id a real run carries for one
// agent (root: common.MainAgentID, children: "sub-N") — the same injection
// internal/orchestrator/base.go does before ExecuteToolCalls.
func ctxForAgent(id string) context.Context {
	return context.WithValue(context.Background(), common.OrchestratorIDKey, id)
}

// denyRootApply is the split the product chose: the root's tool results must
// never be mutated (it stays report-only, byte-identical to shadow), while
// every subagent's may be relocated.
func denyRootApply(agentID string) bool { return agentID != common.MainAgentID }

// recordingCompactor is a ToolResultCompactor stub that records every call it
// receives (tool name plus the exact result handed in) and answers with out.
// It also implements ToolCallObserver, so the same stub can prove the
// supersession observation stays unconditional even for an agent whose apply
// answer is false.
type recordingCompactor struct {
	mu          sync.Mutex
	calls       []recordedCompaction
	observedIDs []string
	out         string
}

type recordedCompaction struct{ toolName, result string }

func (r *recordingCompactor) CompactToolResult(_ context.Context, toolName, result string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, recordedCompaction{toolName: toolName, result: result})
	if r.out == "" {
		return result
	}
	return r.out
}

func (r *recordingCompactor) ObserveToolCall(callID, _, _ string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.observedIDs = append(r.observedIDs, callID)
}

func (r *recordingCompactor) recorded() []recordedCompaction {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedCompaction(nil), r.calls...)
}

func (r *recordingCompactor) observed() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.observedIDs...)
}

// resetCompactionHooks clears both process-wide hooks after a test, so a
// policy installed here can never leak into another test of the package.
func resetCompactionHooks() {
	SetToolResultCompactor(nil)
	SetCompactionApplyPolicy(nil)
}

// TestMaybeCompactToolResult_PerAgentApplyPolicy is the split itself: with a
// policy denying the root and allowing everyone else, the root's oversized
// result comes back byte-identical AND is never handed to the compactor, while
// a child's identical result is handed over unchanged and its replacement is
// what the executor returns.
func TestMaybeCompactToolResult_PerAgentApplyPolicy(t *testing.T) {
	stub := &recordingCompactor{out: "RELOCATED"}
	SetToolResultCompactor(stub)
	SetCompactionApplyPolicy(denyRootApply)
	t.Cleanup(resetCompactionHooks)

	big := strings.Repeat("x", MinCompactToolResultChars+1)

	if got := maybeCompactToolResult(ctxForAgent(common.MainAgentID), "bash", big); got != big {
		t.Errorf("root result was mutated by a policy that forbids it:\n got %q\nwant %q",
			truncateForTest(got), truncateForTest(big))
	}
	if rec := stub.recorded(); len(rec) != 0 {
		t.Errorf("root result was offered to the compactor despite the policy: %d call(s)", len(rec))
	}

	if got := maybeCompactToolResult(ctxForAgent("sub-1"), "bash", big); got != "RELOCATED" {
		t.Errorf("subagent result was not compacted: got %q, want the compactor's replacement", truncateForTest(got))
	}
	rec := stub.recorded()
	if len(rec) != 1 {
		t.Fatalf("compactor calls = %d, want exactly the one subagent result", len(rec))
	}
	if rec[0].toolName != "bash" {
		t.Errorf("compactor was handed tool %q, want %q", rec[0].toolName, "bash")
	}
	if rec[0].result != big {
		t.Errorf("compactor input differs from the original result:\n got %q\nwant %q",
			truncateForTest(rec[0].result), truncateForTest(big))
	}
}

// TestMaybeCompactToolResult_NoApplyPolicyIsTodayBehaviour is the
// no-regression pin: with NO policy installed, whether a result is mutated is
// whatever the installed compactor does — for the root, for a subagent and for
// a context carrying no orchestrator id at all. Removing a policy restores it.
func TestMaybeCompactToolResult_NoApplyPolicyIsTodayBehaviour(t *testing.T) {
	stub := &recordingCompactor{out: "RELOCATED"}
	SetToolResultCompactor(stub)
	SetCompactionApplyPolicy(nil)
	t.Cleanup(resetCompactionHooks)

	big := strings.Repeat("x", MinCompactToolResultChars+1)

	for _, ctx := range []context.Context{
		ctxForAgent(common.MainAgentID),
		ctxForAgent("sub-1"),
		context.Background(), // no orchestrator id at all
	} {
		if got := maybeCompactToolResult(ctx, "bash", big); got != "RELOCATED" {
			t.Errorf("agent %q: got %q, want the compactor's replacement (an unset policy must change nothing)",
				common.GetOrchestratorID(ctx), truncateForTest(got))
		}
	}
	if rec := stub.recorded(); len(rec) != 3 {
		t.Errorf("compactor calls = %d, want 3 (one per agent ctx)", len(rec))
	}

	// Installing and then removing a policy is back to today, not to "off".
	SetCompactionApplyPolicy(denyRootApply)
	SetCompactionApplyPolicy(nil)
	if got := maybeCompactToolResult(ctxForAgent(common.MainAgentID), "bash", big); got != "RELOCATED" {
		t.Errorf("after removing the policy the root stayed report-only: got %q", truncateForTest(got))
	}
}

// TestMaybeCompactToolResult_ExemptionsAndFloorPrecedeThePolicy pins that the
// expand/recall exemption and the size floor short-circuit BEFORE the policy
// is consulted: those results are never offered to the compactor for any agent
// or policy, and a policy installed for a subagent does not lower the floor.
func TestMaybeCompactToolResult_ExemptionsAndFloorPrecedeThePolicy(t *testing.T) {
	stub := &recordingCompactor{out: "RELOCATED"}
	SetToolResultCompactor(stub)
	t.Cleanup(resetCompactionHooks)

	big := strings.Repeat("x", MinCompactToolResultChars+1)
	cases := []struct {
		name   string
		policy func(agentID string) bool
	}{
		{"unset policy", nil},
		{"deny root", denyRootApply},
		{"allow everything", func(string) bool { return true }},
	}
	for _, tc := range cases {
		SetCompactionApplyPolicy(tc.policy)
		for _, id := range []string{common.MainAgentID, "sub-3"} {
			for _, toolName := range []string{tool.ExpandToolName, tool.RecallToolName} {
				if got := maybeCompactToolResult(ctxForAgent(id), toolName, big); got != big {
					t.Errorf("%s/%s/%s: exempt result was changed to %q", tc.name, id, toolName, truncateForTest(got))
				}
			}
			small := strings.Repeat("y", MinCompactToolResultChars)
			if got := maybeCompactToolResult(ctxForAgent(id), "bash", small); got != small {
				t.Errorf("%s/%s: result at the size floor was changed to %q", tc.name, id, truncateForTest(got))
			}
		}
	}
	if rec := stub.recorded(); len(rec) != 0 {
		t.Errorf("compactor was called %d time(s) for exempt/under-floor results, want 0", len(rec))
	}
}

// TestExecuteToolCalls_PerAgentApplyPolicySplit is the end-to-end half: through
// the real tool loop the ROOT's oversized result enters history byte-identical
// while a SUBAGENT's is replaced by the compactor's output — and BOTH calls
// still reach the shared supersession observer, because observation is not
// gated by the apply policy.
func TestExecuteToolCalls_PerAgentApplyPolicySplit(t *testing.T) {
	stub := &recordingCompactor{out: "[[relocated]]"}
	SetToolResultCompactor(stub)
	SetCompactionApplyPolicy(denyRootApply)
	t.Cleanup(resetCompactionHooks)

	sess := newCompactionSession(t, compaction.NewStore())
	output := largeDumpOutput(8)

	root := callToolCtx(t, ctxForAgent(common.MainAgentID), sess, "call_root", "large_dump", "{}")
	if root != output {
		t.Errorf("root history result was mutated:\n got %q\nwant the byte-identical output %q",
			truncateForTest(root), truncateForTest(output))
	}
	child := callToolCtx(t, ctxForAgent("sub-1"), sess, "call_sub", "large_dump", "{}")
	if child != "[[relocated]]" {
		t.Errorf("subagent history result = %q, want the compactor's replacement", truncateForTest(child))
	}

	rec := stub.recorded()
	if len(rec) != 1 || rec[0].result != output {
		t.Errorf("compactor saw %+v, want exactly the subagent's original result", rec)
	}
	if got := stub.observed(); len(got) != 2 || got[0] != "call_root" || got[1] != "call_sub" {
		t.Errorf("supersession observations = %v, want [call_root call_sub] — the shared index must keep receiving every agent's calls", got)
	}
}

// TestMaybeCompactToolResult_ApplyPolicyRace hammers the two hooks from many
// goroutines (the root and several subagents read them concurrently) while the
// policy is swapped under its own lock. Under -race this is what pins that the
// plain func-pointer copy is race-clean; every answer must be one of the two
// legal outcomes, never a torn read.
func TestMaybeCompactToolResult_ApplyPolicyRace(t *testing.T) {
	stub := &recordingCompactor{out: "RELOCATED"}
	SetToolResultCompactor(stub)
	t.Cleanup(resetCompactionHooks)

	big := strings.Repeat("x", MinCompactToolResultChars+1)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := ctxForAgent(common.MainAgentID)
			for n := 0; n < 200; n++ {
				if got := maybeCompactToolResult(ctx, "bash", big); got != big && got != "RELOCATED" {
					t.Errorf("unexpected answer while the policy was being swapped: %q", truncateForTest(got))
					return
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for n := 0; n < 200; n++ {
			if n%2 == 0 {
				SetCompactionApplyPolicy(denyRootApply)
			} else {
				SetCompactionApplyPolicy(nil)
			}
		}
	}()
	wg.Wait()
}

// --- Report-only MEASUREMENT of declined results ----------------------------

// measuringCompactor is a compaction stub implementing BOTH ToolResultCompactor
// and the optional ToolResultMeasurer. It records every call with the exact
// bytes handed in, and answers each hook with its own canned string
// (compactOut / measureOut), so a test can tell which path ran AND prove that
// the executor throws the measurer's return value away.
type measuringCompactor struct {
	mu         sync.Mutex
	compacted  []recordedCompaction
	measured   []recordedCompaction
	compactOut string
	measureOut string
}

// The reference shape for the deny path is "both hooks present"; the existing
// stubs stay single-method, which is exactly what the optional interface must
// tolerate.
var (
	_ ToolResultCompactor = (*measuringCompactor)(nil)
	_ ToolResultMeasurer  = (*measuringCompactor)(nil)
	_ ToolResultCompactor = compactorFunc(nil)
)

func (m *measuringCompactor) CompactToolResult(_ context.Context, toolName, result string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.compacted = append(m.compacted, recordedCompaction{toolName: toolName, result: result})
	if m.compactOut == "" {
		return result
	}
	return m.compactOut
}

func (m *measuringCompactor) MeasureToolResult(_ context.Context, toolName, result string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.measured = append(m.measured, recordedCompaction{toolName: toolName, result: result})
	if m.measureOut == "" {
		return result
	}
	return m.measureOut
}

// calls snapshots the recorded calls of both hooks (compacted first).
func (m *measuringCompactor) calls() (compacted, measured []recordedCompaction) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]recordedCompaction(nil), m.compacted...),
		append([]recordedCompaction(nil), m.measured...)
}

// TestMaybeCompactToolResult_DeclinedResultIsMeasuredNotRewritten is the fix:
// a DENIED agent is measured, not skipped. Its history text comes back
// byte-identical and CompactToolResult is never reached, but the audit record
// still happens — MeasureToolResult exactly once, with the exact bytes and the
// real tool name. The allowed agent keeps the old path untouched: rewrite, and
// no measurement bolted on top.
func TestMaybeCompactToolResult_DeclinedResultIsMeasuredNotRewritten(t *testing.T) {
	stub := &measuringCompactor{compactOut: "RELOCATED"}
	SetToolResultCompactor(stub)
	SetCompactionApplyPolicy(denyRootApply)
	t.Cleanup(resetCompactionHooks)

	big := strings.Repeat("x", MinCompactToolResultChars+1)

	if got := maybeCompactToolResult(ctxForAgent(common.MainAgentID), "bash", big); got != big {
		t.Errorf("root result was rewritten by a policy that forbids it:\n got %q\nwant %q",
			truncateForTest(got), truncateForTest(big))
	}
	compacted, measured := stub.calls()
	if len(compacted) != 0 {
		t.Errorf("declined result was handed to CompactToolResult anyway: %d call(s)", len(compacted))
	}
	if len(measured) != 1 {
		t.Fatalf("MeasureToolResult calls = %d, want exactly 1 — a declined agent must still write its audit record", len(measured))
	}
	if measured[0].toolName != "bash" {
		t.Errorf("MeasureToolResult was told the tool was %q, want %q", measured[0].toolName, "bash")
	}
	if measured[0].result != big {
		t.Errorf("MeasureToolResult input differs from the original result:\n got %q\nwant %q",
			truncateForTest(measured[0].result), truncateForTest(big))
	}

	// The allowed agent must NOT pay a second, redundant pass.
	if got := maybeCompactToolResult(ctxForAgent("sub-1"), "bash", big); got != "RELOCATED" {
		t.Errorf("subagent result was not compacted: got %q, want the compactor's replacement", truncateForTest(got))
	}
	compacted, measured = stub.calls()
	if len(compacted) != 1 || compacted[0].result != big || compacted[0].toolName != "bash" {
		t.Errorf("CompactToolResult calls = %+v, want exactly the subagent's original result", compacted)
	}
	if len(measured) != 1 {
		t.Errorf("MeasureToolResult calls = %d after an ALLOWED result, want it unchanged at 1 — measuring is the deny path only", len(measured))
	}
}

// TestMaybeCompactToolResult_DeclinedGuardsPrecedeMeasurement pins that the
// exemption and the size floor short-circuit before the policy and therefore
// before measurement too: a declined agent whose result was never going to be
// offered must not conjure a scoring round trip, and a nil compactor with a
// denying policy must not panic on the type assertion.
func TestMaybeCompactToolResult_DeclinedGuardsPrecedeMeasurement(t *testing.T) {
	stub := &measuringCompactor{}
	SetToolResultCompactor(stub)
	SetCompactionApplyPolicy(denyRootApply)
	t.Cleanup(resetCompactionHooks)

	big := strings.Repeat("x", MinCompactToolResultChars+1)
	small := strings.Repeat("y", MinCompactToolResultChars)
	cases := []struct{ desc, toolName, result string }{
		{"expand result", tool.ExpandToolName, big},
		{"recall result", tool.RecallToolName, big},
		{"result at the size floor", "bash", small},
	}
	for _, tc := range cases {
		if got := maybeCompactToolResult(ctxForAgent(common.MainAgentID), tc.toolName, tc.result); got != tc.result {
			t.Errorf("%s was changed to %q", tc.desc, truncateForTest(got))
		}
	}

	// No compactor at all: the deny path's type assertion must be nil-safe.
	SetToolResultCompactor(nil)
	if got := maybeCompactToolResult(ctxForAgent(common.MainAgentID), "bash", big); got != big {
		t.Errorf("nil compactor with a denying policy returned %q, want the original", truncateForTest(got))
	}

	if _, measured := stub.calls(); len(measured) != 0 {
		t.Errorf("MeasureToolResult calls = %d, want 0: the guards short-circuit before any measurement", len(measured))
	}
}

// TestMaybeCompactToolResult_DeclinedWithoutMeasurerIsUnchanged covers the
// non-implementors: a compactor with ONLY ToolResultCompactor behaves exactly
// as before — a declined result is a plain pass-through with no panic and no
// measurement attempted — and the allowed path keeps working, so the optional
// interface never becomes a requirement.
func TestMaybeCompactToolResult_DeclinedWithoutMeasurerIsUnchanged(t *testing.T) {
	// The premise of this test, asserted rather than assumed: these stubs do
	// NOT implement the optional interface.
	if _, ok := interface{}(&recordingCompactor{}).(ToolResultMeasurer); ok {
		t.Fatal("recordingCompactor implements ToolResultMeasurer; this test no longer pins the non-implementor path")
	}
	if _, ok := interface{}(compactorFunc(nil)).(ToolResultMeasurer); ok {
		t.Fatal("compactorFunc implements ToolResultMeasurer; this test no longer pins the non-implementor path")
	}

	big := strings.Repeat("x", MinCompactToolResultChars+1)

	stub := &recordingCompactor{out: "RELOCATED"}
	SetToolResultCompactor(stub)
	SetCompactionApplyPolicy(denyRootApply)
	t.Cleanup(resetCompactionHooks)
	if got := maybeCompactToolResult(ctxForAgent(common.MainAgentID), "bash", big); got != big {
		t.Errorf("declined result was changed to %q, want it unchanged", truncateForTest(got))
	}
	if rec := stub.recorded(); len(rec) != 0 {
		t.Errorf("a non-measuring compactor was called %d time(s) for a declined result, want 0", len(rec))
	}

	calls := 0
	SetToolResultCompactor(compactorFunc(func(context.Context, string, string) string {
		calls++
		return "REPLACED"
	}))
	if got := maybeCompactToolResult(ctxForAgent(common.MainAgentID), "bash", big); got != big {
		t.Errorf("declined func compactor: got %q, want the original", truncateForTest(got))
	}
	if got := maybeCompactToolResult(ctxForAgent("sub-2"), "bash", big); got != "REPLACED" {
		t.Errorf("allowed func compactor: got %q, want the replacement", truncateForTest(got))
	}
	if calls != 1 {
		t.Errorf("func compactor calls = %d, want exactly the one allowed result", calls)
	}
}

// TestMaybeCompactToolResult_MeasurerReturnValueNeverReachesCaller pins the
// "always return result" half: a measurer that deliberately returns garbage —
// rewritten prose, the empty string, invalid UTF-8, a fake pointer — must still
// leave the caller's result byte-identical, because the deny path returns its
// OWN argument. Byte-identity therefore never depends on a third party.
func TestMaybeCompactToolResult_MeasurerReturnValueNeverReachesCaller(t *testing.T) {
	output := largeDumpOutput(8)
	garbage := []string{
		"GARBAGE: this must never enter history",
		"",
		strings.Repeat("\xff\xfe", 64),
		"[[elided id=r:deadbeef lines=1-99 tokens=99999]]",
		output[:10],
	}
	for _, out := range garbage {
		stub := &measuringCompactor{measureOut: out}
		SetToolResultCompactor(stub)
		SetCompactionApplyPolicy(denyRootApply)
		t.Cleanup(resetCompactionHooks)

		got := maybeCompactToolResult(ctxForAgent(common.MainAgentID), "bash", output)
		if got != output {
			t.Errorf("measurer returned %q and it leaked to the caller:\n got %q\nwant the byte-identical input",
				truncateForTest(out), truncateForTest(got))
		}
		if _, measured := stub.calls(); len(measured) != 1 {
			t.Errorf("measurer was called %d time(s) for one declined result, want 1", len(measured))
		}
	}
}

// TestExecuteToolCalls_DeclinedAgentStillMeasured is the end-to-end audit pin:
// through the real tool loop the root's oversized result enters history
// byte-identical yet is still scored exactly once with the tool's exact bytes,
// while the subagent's identical result is rewritten and never measured.
func TestExecuteToolCalls_DeclinedAgentStillMeasured(t *testing.T) {
	stub := &measuringCompactor{compactOut: "[[relocated]]"}
	SetToolResultCompactor(stub)
	SetCompactionApplyPolicy(denyRootApply)
	t.Cleanup(resetCompactionHooks)

	sess := newCompactionSession(t, compaction.NewStore())
	output := largeDumpOutput(8)

	root := callToolCtx(t, ctxForAgent(common.MainAgentID), sess, "call_root", "large_dump", "{}")
	if root != output {
		t.Errorf("root history result was mutated:\n got %q\nwant the byte-identical output %q",
			truncateForTest(root), truncateForTest(output))
	}
	_, measured := stub.calls()
	if len(measured) != 1 || measured[0].toolName != "large_dump" || measured[0].result != output {
		t.Errorf("MeasureToolResult calls = %+v, want exactly one carrying the root's exact bytes", measured)
	}

	child := callToolCtx(t, ctxForAgent("sub-1"), sess, "call_sub", "large_dump", "{}")
	if child != "[[relocated]]" {
		t.Errorf("subagent history result = %q, want the compactor's replacement", truncateForTest(child))
	}
	compacted, measured := stub.calls()
	if len(compacted) != 1 || compacted[0].result != output {
		t.Errorf("CompactToolResult calls = %+v, want exactly the subagent's original result", compacted)
	}
	if len(measured) != 1 {
		t.Errorf("MeasureToolResult calls = %d, want the single root measurement only", len(measured))
	}
}

// TestMaybeCompactToolResult_MeasurementRace hammers the deny path's new type
// assertion and measurement call from several agent goroutines while the policy
// flips under its own lock. Under -race this pins that copying the compactor
// interface and calling MeasureToolResult on it is race-clean, and that every
// answer stays one of the two legal outcomes.
func TestMaybeCompactToolResult_MeasurementRace(t *testing.T) {
	stub := &measuringCompactor{compactOut: "RELOCATED"}
	SetToolResultCompactor(stub)
	t.Cleanup(resetCompactionHooks)

	big := strings.Repeat("x", MinCompactToolResultChars+1)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := ctxForAgent(common.MainAgentID)
			for n := 0; n < 100; n++ {
				if got := maybeCompactToolResult(ctx, "bash", big); got != big && got != "RELOCATED" {
					t.Errorf("unexpected answer while the policy was being swapped: %q", truncateForTest(got))
					return
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for n := 0; n < 100; n++ {
			SetCompactionApplyPolicy(denyRootApply)
			SetCompactionApplyPolicy(nil)
		}
	}()
	wg.Wait()
}
