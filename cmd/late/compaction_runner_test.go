package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"late/internal/client"
	"late/internal/compaction"
	appconfig "late/internal/config"
	"late/internal/executor"
	"late/internal/session"
	"late/internal/tui"
)

// fakeHistoryScorer scores every segment with one fixed score, standing in
// for the compaction pipeline's decision client.
type fakeHistoryScorer struct {
	score float64
}

func (f fakeHistoryScorer) ScoreBatch(_ context.Context, _ string, items map[string]compaction.Item) (map[string]float64, error) {
	out := make(map[string]float64, len(items))
	for id := range items {
		out[id] = f.score
	}
	return out, nil
}

func compactionTestSession(t *testing.T, path string) *session.Session {
	t.Helper()
	// A completing mutating run persists the compaction high-water mark
	// through the session meta sidecar — sandbox SessionDir so these tests
	// never write into the real user sessions directory (t.TempDir paths
	// keep everything inside the test sandbox).
	sessionDir := t.TempDir()
	originalSessionDir := session.SessionDir
	session.SessionDir = func() (string, error) { return sessionDir, nil }
	t.Cleanup(func() { session.SessionDir = originalSessionDir })
	return session.New(nil, path, []client.ChatMessage{
		{Role: "user", Content: client.TextContent("Please analyze this build log.")},
		// The compaction candidate: assistant content annotating a tool
		// call. (A pure-prose assistant message — no tool calls — is never
		// compacted; the walk preserves it byte-identically.)
		{
			Role:      "assistant",
			Content:   client.TextContent(strings.Repeat("verbose analysis ", 200)),
			ToolCalls: []client.ToolCall{{Index: 0, ID: "call_1", Type: "function", Function: client.FunctionCall{Name: "Bash", Arguments: `{"cmd":"make build"}`}}},
		},
	}, "system prompt", false)
}

// newTestLive builds the liveCompaction holder a test controls outright: it
// writes the applied state straight into a holder VALUE through set (same
// package, so the unexported method is fine) and never through
// newLiveCompaction — that constructor re-resolves every knob from an
// *appconfig.Config, so a test that called it would be pinning the resolvers
// instead of the mode/threshold/gate the fixture named.
//
// mode is the ONLY carrier of the `shadow bool` these call sites used to pass:
// snapshot() derives shadow as `mode != appconfig.CompactionModeEnabled`, so
// CompactionModeShadow reproduces shadow=true and CompactionModeEnabled
// reproduces shadow=false — precisely the old value, with no room for a case to
// flip shadow behind its own back.
//
// A nil gate stores the ZERO compaction.GateConfig rather than
// compaction.DefaultGateConfig(), because that is what the old nil produced
// downstream: CompactContext normalizes a gate whose KeepThreshold is unset to
// the walk's own threshold (internal/session/compact.go:409), so GateFloorFor
// answers that threshold for every kind exactly as the nil branch at :674 does,
// and MaxElideFraction 0 leaves the :679 tripwire branch closed exactly as nil
// left it. DefaultGateConfig() would instead arm a 0.7-fraction tripwire and
// per-kind protected floors no nil-gate case ever had.
//
// retrieval is false for the same reason: it selects the record-store read side
// (live.retrievalEnabled), which none of these call sites ever passed, and no
// history walk reads it.
func newTestLive(mode string, threshold float64, gate *compaction.GateConfig) *liveCompaction {
	l := &liveCompaction{}
	var g compaction.GateConfig
	if gate != nil {
		g = *gate
	}
	l.set(mode, threshold, g, false)
	return l
}

// TestHistoryCompactionRunnerPersistsMutatingRun: an enabled-mode run
// compacts the session history in place and persists it to the session's
// history path, mirroring the orchestrator's own SaveHistory call sites.
func TestHistoryCompactionRunnerPersistsMutatingRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.json")
	sess := compactionTestSession(t, path)
	store := compaction.NewStore()

	runner := historyCompactionRunner(sess, fakeHistoryScorer{score: 0}, store, false, compaction.DefaultRelocationThreshold, nil, nil)
	report, err := runner(context.Background())
	if err != nil {
		t.Fatalf("runner() error = %v", err)
	}
	if report.ShadowOnly {
		t.Fatal("mutating run must not report ShadowOnly")
	}
	if report.SegmentsElided == 0 || report.TokensSaved <= 0 {
		t.Fatalf("expected a real elision, report = %+v", report)
	}
	if !strings.Contains(sess.History[1].Content.Text, "[[elided") {
		t.Fatal("compaction must rewrite the assistant message in place")
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("SaveHistory did not write %s: %v", path, err)
	}
	var saved []client.ChatMessage
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatalf("saved history is not valid JSON: %v", err)
	}
	if len(saved) != 2 {
		t.Fatalf("saved history has %d messages, want 2", len(saved))
	}
	if !strings.Contains(saved[1].Content.String(), "[[elided") {
		t.Fatal("the persisted history must contain the compacted message")
	}
}

// TestHistoryCompactionRunnerShadowRunSkipsPersistence: a shadow run computes
// the honest would-save report without mutating history or writing the
// session file.
func TestHistoryCompactionRunnerShadowRunSkipsPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.json")
	sess := compactionTestSession(t, path)
	store := compaction.NewStore()
	original := sess.History[1].Content.Text

	runner := historyCompactionRunner(sess, fakeHistoryScorer{score: 0}, store, true, compaction.DefaultRelocationThreshold, nil, nil)
	report, err := runner(context.Background())
	if err != nil {
		t.Fatalf("runner() error = %v", err)
	}
	if !report.ShadowOnly {
		t.Fatal("shadow run must report ShadowOnly")
	}
	if report.SegmentsElided == 0 || report.TokensSaved <= 0 {
		t.Fatalf("shadow report must quantify the would-save, report = %+v", report)
	}
	if sess.History[1].Content.Text != original {
		t.Fatal("shadow run must not mutate history")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("shadow run must not write the history file, stat error = %v", err)
	}
	if _, ok := store.Get("elide-1"); ok {
		t.Fatal("shadow run must not store originals")
	}
}

// failingHistoryScorer returns no usable scores at all, standing in for a
// wholesale scorer failure (the mid-walk abort path).
type failingHistoryScorer struct{}

func (failingHistoryScorer) ScoreBatch(_ context.Context, _ string, _ map[string]compaction.Item) (map[string]float64, error) {
	return nil, errors.New("scorer down")
}

// readShadowLines reads the JSONL shadow log and decodes each line.
func readShadowLines(t *testing.T, path string) []compaction.ShadowEntry {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read shadow log %s: %v", path, err)
	}
	var entries []compaction.ShadowEntry
	for i, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var e compaction.ShadowEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("shadow log line %d is not valid JSON: %v (%q)", i, err, line)
		}
		entries = append(entries, e)
	}
	return entries
}

// TestHistoryCompactionRunnerAppendsRunSummary: every mutating run appends
// exactly one "history-run" summary line carrying the report's totals, keyed
// by the same task hash the per-segment decisions use.
func TestHistoryCompactionRunnerAppendsRunSummary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.json")
	sess := compactionTestSession(t, path)
	store := compaction.NewStore()
	shadowLog, err := compaction.NewShadowLogAt(filepath.Join(t.TempDir(), "shadow.jsonl"))
	if err != nil {
		t.Fatal(err)
	}

	runner := historyCompactionRunner(sess, fakeHistoryScorer{score: 0}, store, false, compaction.DefaultRelocationThreshold, shadowLog, nil)
	report, err := runner(context.Background())
	if err != nil {
		t.Fatalf("runner() error = %v", err)
	}

	entries := readShadowLines(t, shadowLog.Path())
	if len(entries) != 1 {
		t.Fatalf("got %d shadow log lines, want 1 run summary", len(entries))
	}
	e := entries[0]
	if e.Type != compaction.EntryTypeHistoryRun {
		t.Errorf("Type = %q, want %q", e.Type, compaction.EntryTypeHistoryRun)
	}
	if e.SegmentID != "" || e.Decision != "" {
		t.Errorf("run summary must carry no decision fields, got segment_id=%q decision=%q", e.SegmentID, e.Decision)
	}
	if e.TS.IsZero() {
		t.Error("run summary TS was not defaulted to now")
	}
	if want := compaction.HashTask("Please analyze this build log."); e.TaskHash != want {
		t.Errorf("TaskHash = %q, want the session task's digest %q", e.TaskHash, want)
	}
	if e.TaskHash != report.TaskHash {
		t.Errorf("TaskHash = %q, want the report's %q", e.TaskHash, report.TaskHash)
	}
	if e.Run == nil {
		t.Fatal("run summary Run is nil")
	}
	if e.Run.Scanned != report.MessagesScanned ||
		e.Run.Scored != report.MessagesScored ||
		e.Run.Elided != report.SegmentsElided ||
		e.Run.TokensBefore != report.TokensBefore ||
		e.Run.TokensAfter != report.TokensAfter ||
		e.Run.TokensSaved != report.TokensSaved {
		t.Errorf("Run counts = %+v, want scanned=%d scored=%d elided=%d before=%d after=%d saved=%d",
			*e.Run, report.MessagesScanned, report.MessagesScored, report.SegmentsElided,
			report.TokensBefore, report.TokensAfter, report.TokensSaved)
	}
	if e.Run.Trigger != "manual" {
		t.Errorf("Run.Trigger = %q, want %q", e.Run.Trigger, "manual")
	}
	if e.Run.FrozenPrefix != sess.CompactionHighWater() {
		t.Errorf("Run.FrozenPrefix = %d, want %d", e.Run.FrozenPrefix, sess.CompactionHighWater())
	}
	if e.Run.DurationMS < 0 {
		t.Errorf("Run.DurationMS = %d, want >= 0", e.Run.DurationMS)
	}
	if e.Run.Shadow {
		t.Error("a mutating run must not report Shadow in its summary")
	}
	if e.Run.Err != "" {
		t.Errorf("a clean run must log no error, got %q", e.Run.Err)
	}
}

// TestHistoryCompactionRunnerLogsFailedRunSummary: a run that fails still
// appends its summary (with the error string), and a shadow run's summary
// says so — the failure must not cost the audit trail.
func TestHistoryCompactionRunnerLogsFailedRunSummary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.json")
	sess := compactionTestSession(t, path)
	store := compaction.NewStore()
	shadowLog, err := compaction.NewShadowLogAt(filepath.Join(t.TempDir(), "shadow.jsonl"))
	if err != nil {
		t.Fatal(err)
	}

	runner := historyCompactionRunner(sess, failingHistoryScorer{}, store, true, compaction.DefaultRelocationThreshold, shadowLog, nil)
	report, err := runner(context.Background())
	if err == nil {
		t.Fatal("runner() error = nil, want the scorer failure")
	}

	entries := readShadowLines(t, shadowLog.Path())
	if len(entries) != 1 {
		t.Fatalf("got %d shadow log lines, want 1 run summary even for the failed run", len(entries))
	}
	e := entries[0]
	if e.Type != compaction.EntryTypeHistoryRun || e.Run == nil {
		t.Fatalf("entry = %+v, want a history-run summary", e)
	}
	if !e.Run.Shadow {
		t.Error("a shadow run must report Shadow in its summary")
	}
	if e.Run.Err != err.Error() {
		t.Errorf("Run.Err = %q, want the runner error %q", e.Run.Err, err.Error())
	}
	if e.Run.Scored != report.MessagesScored {
		t.Errorf("Run.Scored = %d, want the report's %d", e.Run.Scored, report.MessagesScored)
	}
}

// TestHistoryCompactionRunnerThreadsGate: the runner hands the pipeline's
// GateConfig down to the walk, so the gate's max-elide-fraction tripwire
// fires per message (nothing elided, Tripwires counted, one tripwire shadow
// entry next to the run summary) where a nil-gate runner would elide
// everything.
func TestHistoryCompactionRunnerThreadsGate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.json")
	sess := compactionTestSession(t, path)
	store := compaction.NewStore()
	shadowLog, err := compaction.NewShadowLogAt(filepath.Join(t.TempDir(), "shadow.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	gate := compaction.DefaultGateConfig()
	gate.KeepThreshold = compaction.DefaultRelocationThreshold
	gate.MaxElideFraction = 0.5

	runner := historyCompactionRunner(sess, fakeHistoryScorer{score: 0}, store, false, compaction.DefaultRelocationThreshold, shadowLog, &gate)
	report, err := runner(context.Background())
	if err != nil {
		t.Fatalf("runner() error = %v", err)
	}
	if report.Tripwires != 1 {
		t.Fatalf("Tripwires = %d, want 1 (every segment scores 0 — the whole message trips the fraction)", report.Tripwires)
	}
	if report.SegmentsElided != 0 || report.TokensSaved != 0 {
		t.Errorf("the tripwire must elide nothing, report = %+v", report)
	}
	if strings.Contains(sess.History[1].Content.Text, "[[elided") {
		t.Fatal("the tripped message must stay byte-identical (no pointers)")
	}

	// The shadow log holds the walk's tripwire entry plus the run summary.
	entries := readShadowLines(t, shadowLog.Path())
	if len(entries) != 2 {
		t.Fatalf("got %d shadow log lines, want 1 tripwire + 1 run summary", len(entries))
	}
	if entries[0].Type != compaction.EntryTypeTripwire || entries[0].Action != compaction.TripwireAction {
		t.Errorf("entry[0] Type/Action = %q/%q, want the walk's tripwire", entries[0].Type, entries[0].Action)
	}
	if entries[1].Type != compaction.EntryTypeHistoryRun {
		t.Errorf("entry[1] Type = %q, want the run summary", entries[1].Type)
	}
}

func TestExecutorContextCompactorTargetsSubagentSession(t *testing.T) {
	rootPath := filepath.Join(t.TempDir(), "root-history.json")
	rootSess := compactionTestSession(t, rootPath)
	rootOrig := rootSess.History[1].Content.Text

	subSess := session.NewSubagentSession(nil, "", []client.ChatMessage{
		{Role: "user", Content: client.TextContent("Analyze subagent output.")},
		{
			Role:      "assistant",
			Content:   client.TextContent(strings.Repeat("subagent verbose trace ", 200)),
			ToolCalls: []client.ToolCall{{Index: 0, ID: "call_sub", Type: "function", Function: client.FunctionCall{Name: "Bash", Arguments: `{"cmd":"ls"}`}}},
		},
	}, "subagent prompt")

	store := compaction.NewStore()
	facts := tui.CompactionFacts{FrozenPrefix: 9}
	push := func(mut func(*tui.CompactionFacts)) { mut(&facts) }

	compactor := newExecutorContextCompactor(
		rootSess,
		fakeHistoryScorer{score: 0},
		store,
		newTestLive(appconfig.CompactionModeEnabled, compaction.DefaultRelocationThreshold, nil),
		nil,
		0,
		nil,
		push,
		nil, // shadowFor: no per-agent split, holder answers for everyone (today)
	)

	report, err := compactor(context.Background(), executor.ContextCompactionRequest{
		Session:   subSess,
		Emergency: false,
	})
	if err != nil {
		t.Fatalf("compactor(subSess) error = %v", err)
	}
	if report.TokensSaved <= 0 || report.MessagesCompacted != 1 {
		t.Fatalf("compactor(subSess) report = %+v, want compacted subagent message", report)
	}
	if !strings.Contains(subSess.History[1].Content.Text, "[[elided") {
		t.Fatal("subagent history must be compacted")
	}
	if rootSess.History[1].Content.Text != rootOrig {
		t.Fatal("root history must remain untouched when subagent compacts")
	}
	if facts.Runs != 1 || facts.TokensSaved <= 0 || facts.StoreSize <= 0 {
		t.Errorf("footer facts not updated after subagent compaction: %+v", facts)
	}
	if facts.FrozenPrefix != 9 {
		t.Errorf("FrozenPrefix = %d, want 9 (subagent compaction must not overwrite root's FrozenPrefix)", facts.FrozenPrefix)
	}

	// Compaction for rootSess compacts root history and updates FrozenPrefix.
	rootReport, err := compactor(context.Background(), executor.ContextCompactionRequest{
		Session:   rootSess,
		Emergency: false,
	})
	if err != nil {
		t.Fatalf("compactor(rootSess) error = %v", err)
	}
	if rootReport.TokensSaved <= 0 || rootReport.MessagesCompacted != 1 {
		t.Fatalf("compactor(rootSess) report = %+v, want compacted root message", rootReport)
	}
	if !strings.Contains(rootSess.History[1].Content.Text, "[[elided") {
		t.Fatal("root history must be compacted when target is rootSess")
	}
	if facts.Runs != 2 || facts.FrozenPrefix != 1 {
		t.Errorf("footer facts after root compaction = %+v, want Runs=2 and FrozenPrefix=1", facts)
	}
}

func TestExecutorContextCompactorEmergencyBypassesTripwire(t *testing.T) {
	gate := compaction.DefaultGateConfig()
	gate.KeepThreshold = compaction.DefaultRelocationThreshold
	gate.MaxElideFraction = 0.5

	// Non-emergency predictive run honors the tripwire (elides nothing).
	sessNormal := compactionTestSession(t, filepath.Join(t.TempDir(), "normal.json"))
	factsNormal := tui.CompactionFacts{}
	compNormal := newExecutorContextCompactor(
		sessNormal,
		fakeHistoryScorer{score: 0},
		compaction.NewStore(),
		newTestLive(appconfig.CompactionModeEnabled, compaction.DefaultRelocationThreshold, &gate),
		nil,
		0,
		nil,
		func(mut func(*tui.CompactionFacts)) { mut(&factsNormal) },
		nil, // shadowFor: no split
	)
	repNormal, err := compNormal(context.Background(), executor.ContextCompactionRequest{
		Session:   sessNormal,
		Emergency: false,
	})
	if err != nil {
		t.Fatalf("non-emergency compactor error = %v", err)
	}
	if repNormal.TokensSaved != 0 || repNormal.MessagesCompacted != 0 {
		t.Errorf("non-emergency run should tripwire to zero savings, got %+v", repNormal)
	}
	if strings.Contains(sessNormal.History[1].Content.Text, "[[elided") {
		t.Fatal("non-emergency tripwire must keep message untouched")
	}
	if factsNormal.Tripwires != 1 {
		t.Errorf("factsNormal.Tripwires = %d, want 1", factsNormal.Tripwires)
	}

	// Emergency recovery run bypasses the tripwire so context overflow can recover.
	sessEmergency := compactionTestSession(t, filepath.Join(t.TempDir(), "emergency.json"))
	factsEmergency := tui.CompactionFacts{}
	compEmergency := newExecutorContextCompactor(
		sessEmergency,
		fakeHistoryScorer{score: 0},
		compaction.NewStore(),
		newTestLive(appconfig.CompactionModeEnabled, compaction.DefaultRelocationThreshold, &gate),
		nil,
		0,
		nil,
		func(mut func(*tui.CompactionFacts)) { mut(&factsEmergency) },
		nil, // shadowFor: no split
	)
	repEmergency, err := compEmergency(context.Background(), executor.ContextCompactionRequest{
		Session:   sessEmergency,
		Emergency: true,
	})
	if err != nil {
		t.Fatalf("emergency compactor error = %v", err)
	}
	if repEmergency.TokensSaved <= 0 || repEmergency.MessagesCompacted != 1 {
		t.Errorf("emergency run must compact past the tripwire, got %+v", repEmergency)
	}
	if !strings.Contains(sessEmergency.History[1].Content.Text, "[[elided") {
		t.Fatal("emergency run must emit pointer")
	}
	if factsEmergency.Tripwires != 0 {
		t.Errorf("factsEmergency.Tripwires = %d, want 0", factsEmergency.Tripwires)
	}
}

func TestExecutorContextCompactorEmergencyRewalksFrozenAndElidesSuperseded(t *testing.T) {
	sess := compactionTestSession(t, filepath.Join(t.TempDir(), "frozen-rewalk.json"))
	// Add a superseded tool call at the end of history.
	sess.History = append(sess.History, client.ChatMessage{
		Role:       "tool",
		ToolCallID: "call_1",
		Content:    client.TextContent(strings.Repeat("superseded file content ", 200)),
	})
	store := compaction.NewStore()

	// Non-emergency predictive run keeps non-superseded index 1 (score 0.9),
	// while IsSuperseded still elides call_1 without scoring.
	facts := tui.CompactionFacts{}
	compactor := newExecutorContextCompactor(
		sess,
		fakeHistoryScorer{score: 0.9},
		store,
		newTestLive(appconfig.CompactionModeEnabled, compaction.DefaultRelocationThreshold, nil),
		nil,
		0,
		func(callID string) bool { return callID == "call_1" },
		func(mut func(*tui.CompactionFacts)) { mut(&facts) },
		nil, // shadowFor: no split
	)
	if _, err := compactor(context.Background(), executor.ContextCompactionRequest{
		Session:   sess,
		Emergency: false,
	}); err != nil {
		t.Fatalf("first compactor pass error = %v", err)
	}
	if strings.Contains(sess.History[1].Content.Text, "[[elided") {
		t.Fatal("non-superseded message scored 0.9 should stay uncompacted on first pass")
	}
	if !strings.Contains(sess.History[2].Content.Text, "[[elided") {
		t.Fatal("superseded call_1 must elide even when scorer keeps everything")
	}
	if sess.CompactionHighWater() != len(sess.History) {
		t.Fatalf("high-water = %d, want %d after first pass", sess.CompactionHighWater(), len(sess.History))
	}

	// Emergency recovery with a lower score re-walks frozen index 1.
	emCompactor := newExecutorContextCompactor(
		sess,
		fakeHistoryScorer{score: 0.0},
		store,
		newTestLive(appconfig.CompactionModeEnabled, compaction.DefaultRelocationThreshold, nil),
		nil,
		0,
		nil,
		func(mut func(*tui.CompactionFacts)) { mut(&facts) },
		nil, // shadowFor: no split
	)
	rep, err := emCompactor(context.Background(), executor.ContextCompactionRequest{
		Session:   sess,
		Emergency: true,
	})
	if err != nil {
		t.Fatalf("emergency rewalk compactor error = %v", err)
	}
	if rep.MessagesCompacted != 1 || rep.TokensSaved <= 0 {
		t.Errorf("emergency rewalk report = %+v, want frozen index 1 compacted", rep)
	}
	if !strings.Contains(sess.History[1].Content.Text, "[[elided") {
		t.Fatal("emergency rewalk must compact previously frozen message at index 1")
	}
}

func TestExecutorContextCompactorEmergencyFallbackEvictsWhenJevFreesNothing(t *testing.T) {
	// All-prose history: JEV leaves pure-prose assistant and user messages
	// untouched, so JEV saves 0 tokens on its own — triggering emergency
	// oldest-turn eviction when Emergency is true.
	mkProseSess := func() *session.Session {
		return session.NewSubagentSession(nil, "", []client.ChatMessage{
			{Role: "user", Content: client.TextContent(strings.Repeat("initial prompt ", 120))},
			{Role: "assistant", Content: client.TextContent(strings.Repeat("prose plan ", 120))},
			{Role: "user", Content: client.TextContent("step 2")},
			{Role: "assistant", Content: client.TextContent("latest prose")},
		}, "sys")
	}

	t.Run("prose-only history evicts only on Emergency", func(t *testing.T) {
		sessNonEm := mkProseSess()
		factsNonEm := tui.CompactionFacts{}
		compNonEm := newExecutorContextCompactor(
			sessNonEm,
			fakeHistoryScorer{score: 0},
			compaction.NewStore(),
			newTestLive(appconfig.CompactionModeEnabled, compaction.DefaultRelocationThreshold, nil),
			nil,
			0,
			nil,
			func(mut func(*tui.CompactionFacts)) { mut(&factsNonEm) },
			nil, // shadowFor: no split
		)
		repNonEm, err := compNonEm(context.Background(), executor.ContextCompactionRequest{
			Session:   sessNonEm,
			Emergency: false,
		})
		if err != nil {
			t.Fatalf("non-emergency error = %v", err)
		}
		if repNonEm.TokensSaved != 0 || len(sessNonEm.History) != 4 {
			t.Errorf("non-emergency should not evict prose turns: rep=%+v len=%d", repNonEm, len(sessNonEm.History))
		}

		sessEm := mkProseSess()
		store := compaction.NewStore()
		factsEm := tui.CompactionFacts{}
		compEm := newExecutorContextCompactor(
			sessEm,
			fakeHistoryScorer{score: 0},
			store,
			newTestLive(appconfig.CompactionModeEnabled, compaction.DefaultRelocationThreshold, nil),
			nil,
			0,
			nil,
			func(mut func(*tui.CompactionFacts)) { mut(&factsEm) },
			nil, // shadowFor: no split
		)
		repEm, err := compEm(context.Background(), executor.ContextCompactionRequest{
			Session:   sessEm,
			Emergency: true,
		})
		if err != nil {
			t.Fatalf("emergency fallback expected recovery without error, got %v", err)
		}
		if repEm.TokensSaved <= 0 || repEm.MessagesCompacted <= 0 {
			t.Errorf("emergency eviction report = %+v, want positive savings", repEm)
		}
		if !strings.HasPrefix(sessEm.History[0].Content.String(), "[context eviction:") {
			t.Errorf("History[0] = %q, want eviction marker", sessEm.History[0].Content.String())
		}
		if store.Len() == 0 {
			t.Error("expected evicted turns archived in store")
		}
	})

	t.Run("failing scorer over compactable candidate recovers via eviction", func(t *testing.T) {
		sessFail := session.NewSubagentSession(nil, "", []client.ChatMessage{
			{Role: "user", Content: client.TextContent(strings.Repeat("task goal ", 150))},
			{
				Role:      "assistant",
				Content:   client.TextContent(strings.Repeat("compactable candidate ", 200)),
				ToolCalls: []client.ToolCall{{Index: 0, ID: "call_fail", Type: "function", Function: client.FunctionCall{Name: "Bash", Arguments: `{"cmd":"ls"}`}}},
			},
			{Role: "tool", ToolCallID: "call_fail", Content: client.TextContent("ok")},
			{Role: "user", Content: client.TextContent("step 2")},
			{Role: "assistant", Content: client.TextContent("latest prose")},
		}, "sys")
		store := compaction.NewStore()
		facts := tui.CompactionFacts{}
		comp := newExecutorContextCompactor(
			sessFail,
			failingHistoryScorer{},
			store,
			newTestLive(appconfig.CompactionModeEnabled, compaction.DefaultRelocationThreshold, nil),
			nil,
			0,
			nil,
			func(mut func(*tui.CompactionFacts)) { mut(&facts) },
			nil, // shadowFor: no split
		)
		rep, err := comp(context.Background(), executor.ContextCompactionRequest{
			Session:   sessFail,
			Emergency: true,
		})
		if err != nil {
			t.Fatalf("emergency eviction should clear scorer error on recovery, got %v", err)
		}
		if rep.TokensSaved <= 0 || rep.MessagesCompacted <= 0 {
			t.Errorf("report = %+v, want positive savings", rep)
		}
		if store.Len() == 0 {
			t.Error("expected evicted turns archived in store")
		}
	})

	t.Run("nil scorer error backfills TokensBefore without negative TokensSaved", func(t *testing.T) {
		sessNil := mkProseSess()
		store := compaction.NewStore()
		facts := tui.CompactionFacts{}
		comp := newExecutorContextCompactor(
			sessNil,
			nil,
			store,
			newTestLive(appconfig.CompactionModeEnabled, compaction.DefaultRelocationThreshold, nil),
			nil,
			0,
			nil,
			func(mut func(*tui.CompactionFacts)) { mut(&facts) },
			nil, // shadowFor: no split
		)
		rep, err := comp(context.Background(), executor.ContextCompactionRequest{
			Session:   sessNil,
			Emergency: true,
		})
		if err != nil {
			t.Fatalf("emergency eviction after nil scorer error expected clean recovery, got %v", err)
		}
		if rep.TokensSaved <= 0 || facts.TokensSaved <= 0 {
			t.Errorf("expected positive TokensSaved (never negative), rep=%+v facts=%+v", rep, facts)
		}
	})
}

// TestHistoryRunnerReadsTheHolderNotItsBirth pins what liveCompaction exists
// for: newHistoryCompactionRunner captures the HOLDER, never the knob values,
// so an edit applied after the runner was built reaches the runner's NEXT
// invocation — no restart, no rebuild, and the same goes for every subagent
// sharing the process-global executor guard.
//
// One holder, one runner, one session and one fake scorer (every segment scores
// 0.3) serve both runs; only live.set separates them, and BOTH values it changes
// are required for the second run's outcome, so a runner that had frozen its
// knobs at birth cannot produce it whichever knob it froze:
//
//   - threshold 0.2 -> 0.5 lifts the elide floor above the 0.3 score, which is
//     what makes the segment elidable at all (at the birth floor it is kept, so
//     the gate is never even reached);
//   - gate MaxElideFraction 0.5 -> 1.0 stops that whole-message elision from
//     tripping the fraction (the birth gate would veto it, count a tripwire and
//     leave the history byte-identical).
//
// Both gates therefore leave KeepThreshold UNSET on purpose: that is the one
// configuration in which the floor comes from the walk's own threshold —
// internal/session/compact.go:409 substitutes it for an unset/out-of-range
// KeepThreshold — so the floor under test really is the holder's threshold and
// not a number the test baked into the gate. (Production sets KeepThreshold to
// the same resolved threshold through compactionGateFrom, so the two agree
// there; here they must not, or the threshold knob would be unobservable.)
//
// recencyWindow 1 is load-bearing for the experiment too, not decoration: the
// first run is a mutating run that saves nothing, and a mutating run still
// advances the high-water mark to the end of history minus the window. Without
// it the second run would find message 1 frozen and could report a vacuous zero.
func TestHistoryRunnerReadsTheHolderNotItsBirth(t *testing.T) {
	path := filepath.Join(t.TempDir(), "live-holder.json")
	sess := compactionTestSession(t, path)
	original := sess.History[1].Content.Text
	store := compaction.NewStore()

	live := newTestLive(appconfig.CompactionModeEnabled, 0.2, &compaction.GateConfig{MaxElideFraction: 0.5})
	// shadowFor nil: no per-agent split, so the holder's single answer stands —
	// which is the point of the test (the holder, not the birth values).
	runner := newHistoryCompactionRunner(sess, fakeHistoryScorer{score: 0.3}, store, live, nil, 1, nil, nil)

	first, err := runner(context.Background())
	if err != nil {
		t.Fatalf("runner() at the birth knobs error = %v", err)
	}
	if first.SegmentsElided != 0 || first.TokensSaved != 0 {
		t.Fatalf("a 0.3 score must be kept at the birth floor 0.2, report = %+v", first)
	}
	if first.Tripwires != 0 {
		t.Errorf("nothing was elidable, so the armed 0.5 fraction must not trip, report = %+v", first)
	}
	if sess.History[1].Content.Text != original {
		t.Fatal("the kept message must stay byte-identical")
	}
	if store.Len() != 0 {
		t.Fatalf("a run that elides nothing must store nothing, store.Len() = %d", store.Len())
	}

	// The live edit — the thing that used to require a restart.
	live.set(appconfig.CompactionModeEnabled, 0.5, compaction.GateConfig{MaxElideFraction: 1.0}, false)

	second, err := runner(context.Background())
	if err != nil {
		t.Fatalf("runner() after the live edit error = %v", err)
	}
	if second.SegmentsElided == 0 || second.TokensSaved <= 0 {
		t.Fatalf("the new floor 0.5 must elide the 0.3 segment, report = %+v", second)
	}
	if second.Tripwires != 0 {
		t.Errorf("the new fraction 1.0 must not trip where the birth 0.5 would have, report = %+v", second)
	}
	if !strings.Contains(sess.History[1].Content.Text, "[[elided") {
		t.Fatal("the second run must rewrite history with the pointer the new floor authorised")
	}
	if store.Len() == 0 {
		t.Error("the elided original must be retrievable from the store the runner was built with")
	}
}
