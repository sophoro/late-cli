package executor

// The executor half of Step 5.6/5.8: the guard is the single producer of the
// transcript's compaction line, so the contract under test is COUNT first and
// CONTENT second. One notice per guard-mediated pass — including the passes that
// free nothing or fail, which are exactly the runs that were silent before and
// whose absence read as "nothing happened" — and NO notice for a Stage 2 that was
// skipped, because reporting a pass that did not run is worse than saying nothing.
//
// Same in-process httptest harness and the same discipline as
// context_min_freed_test.go: assertions are on recorded notices, never on timing.

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	"late/internal/client"
	"late/internal/common"
	"late/internal/session"
	"late/internal/tool"
)

// noticeRecorder collects the notices the guard emits. install* restores the
// previous hook at test end: the guard is process-wide, so no other test in the
// package may observe this one's hook.
type noticeRecorder struct {
	mu      sync.Mutex
	notices []common.CompactionNotice
}

func (r *noticeRecorder) install(t *testing.T) {
	t.Helper()
	contextCompactorMu.RLock()
	prev := compactionNoticeHook
	contextCompactorMu.RUnlock()
	SetCompactionNoticeHook(r.record)
	t.Cleanup(func() { SetCompactionNoticeHook(prev) })
}

func (r *noticeRecorder) record(n common.CompactionNotice) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.notices = append(r.notices, n)
}

func (r *noticeRecorder) all() []common.CompactionNotice {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]common.CompactionNotice(nil), r.notices...)
}

func (r *noticeRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.notices)
}

func (r *noticeRecorder) kinds() []string {
	var out []string
	for _, n := range r.all() {
		out = append(out, n.Kind)
	}
	return out
}

// TestNoticeHookNilIsInert: the hook is optional. Nothing in the executor may
// assume a listener exists — a headless run (or a unit test) installs none.
func TestNoticeHookNilIsInert(t *testing.T) {
	var r noticeRecorder
	r.install(t)
	SetCompactionNoticeHook(nil)
	notifyCompactionNotice(common.CompactionNotice{Kind: common.CompactionNoticeElide})
	notifySubagentHandoff("x") // must not panic either
	if r.count() != 0 {
		t.Errorf("a nil hook collected %d notices, want 0", r.count())
	}
}

// TestCompactionNoticeFromKinds pins the Kind table — the one place that decides
// which mechanism a line names. Error and shadow overwrite the requested lever:
// a failed pass did not elide anything, and a report-only pass rewrote nothing.
//
// The same table asserts the FIGURES for every case. Kind and the counts come out
// of the same function, and a field dropped there is invisible in Kind — it just
// prints "0 segments" and "(0 → 0)" on the transcript. So every case states what
// its pass reported, and the cases that model a real mechanism deliberately
// report non-zero figures: a want of 0 cannot tell "the port reported nothing"
// from "the notice forgot to copy it".
func TestCompactionNoticeFromKinds(t *testing.T) {
	sess := session.NewSubagentSession(mustContextClient(t, "http://127.0.0.1:1", 1234), "",
		[]client.ChatMessage{{Role: "user", Content: client.TextContent("t")}}, "sys")
	ctx := context.WithValue(context.Background(), common.OrchestratorIDKey, "sub-9")

	cases := []struct {
		name        string
		nilSession  bool
		req         ContextCompactionRequest
		outcome     contextCompactionOutcome
		wantKind    string
		wantWindow  int
		wantAgentID string
		// the pass's own figures, which must land on the notice unchanged
		wantSegments int
		wantBefore   int
		wantAfter    int
		wantEvicted  int
		wantArchive  string
	}{
		{name: "standard pass", req: ContextCompactionRequest{Session: sess},
			outcome: contextCompactionOutcome{report: CompactionReport{TokensSaved: 500, MessagesCompacted: 3,
				SegmentsElided: 6, TokensBefore: 12000, TokensAfter: 11500}},
			wantKind: common.CompactionNoticeElide, wantWindow: 1234, wantAgentID: "sub-9",
			wantSegments: 6, wantBefore: 12000, wantAfter: 11500},
		{name: "truncate pass", req: ContextCompactionRequest{Session: sess, TruncateTailToTokens: 900},
			outcome: contextCompactionOutcome{report: CompactionReport{TokensSaved: 200, MessagesCompacted: 1,
				TokensBefore: 9000, TokensAfter: 8800, ArchiveID: "t7"}},
			// the oversized-tool-result pass archives tool OUTPUTS, so it reports no
			// segments and no evicted turns — but it does report its archive id,
			// which is the whole point of its line.
			wantKind:   common.CompactionNoticeTruncate,
			wantWindow: 1234, wantAgentID: "sub-9",
			wantBefore: 9000, wantAfter: 8800, wantArchive: "t7"},
		{name: "emergency pass reports elide", req: ContextCompactionRequest{Session: sess, Emergency: true},
			outcome: contextCompactionOutcome{report: CompactionReport{TokensSaved: 900, MessagesCompacted: 4,
				SegmentsElided: 12, TokensBefore: 40000, TokensAfter: 39100}},
			wantKind:   common.CompactionNoticeElide,
			wantWindow: 1234, wantAgentID: "sub-9",
			wantSegments: 12, wantBefore: 40000, wantAfter: 39100},
		{name: "shadow overwrites the lever", req: ContextCompactionRequest{Session: sess, Emergency: true},
			outcome: contextCompactionOutcome{report: CompactionReport{TokensSaved: 900, ShadowOnly: true,
				SegmentsElided: 4, TokensBefore: 20000, TokensAfter: 19100}},
			// a report-only pass still shows the numbers a mutating run would have
			// produced; the Kind says nothing was applied, the figures are not zeroed.
			wantKind:   common.CompactionNoticeShadow,
			wantWindow: 1234, wantAgentID: "sub-9",
			wantSegments: 4, wantBefore: 20000, wantAfter: 19100},
		{name: "error overwrites everything", req: ContextCompactionRequest{Session: sess, TruncateTailToTokens: 900},
			outcome:    contextCompactionOutcome{err: fmt.Errorf("scorer exploded")},
			wantKind:   common.CompactionNoticeFailed,
			wantWindow: 1234, wantAgentID: "sub-9"},
		// The case the old port could not represent, and the one the deleted
		// comment in compactionNoticeFrom deferred: "when the port grows an
		// EvictedTurns field, the evict Kind belongs here". An emergency pass that
		// archived whole turns must be drawn as eviction — not as the "lossless
		// elision / expand to restore" promise it used to inherit from Emergency.
		{name: "emergency pass that archived turns evicts",
			req: ContextCompactionRequest{Session: sess, Emergency: true},
			outcome: contextCompactionOutcome{report: CompactionReport{TokensSaved: 27000,
				TokensBefore: 118000, TokensAfter: 91000, MessagesCompacted: 3,
				EvictedTurns: 3, ArchiveID: "a1"}},
			wantKind:   common.CompactionNoticeEvict,
			wantWindow: 1234, wantAgentID: "sub-9",
			wantBefore: 118000, wantAfter: 91000, wantEvicted: 3, wantArchive: "a1"},
		// The switch's order is load-bearing in both directions: the LOSSY lever
		// outranks the requested one, but a report-only run outranks even that.
		{name: "eviction outranks the truncate lever",
			req:         ContextCompactionRequest{Session: sess, TruncateTailToTokens: 1000},
			outcome:     contextCompactionOutcome{report: CompactionReport{EvictedTurns: 2}},
			wantKind:    common.CompactionNoticeEvict,
			wantEvicted: 2, wantWindow: 1234, wantAgentID: "sub-9"},
		{name: "shadow outranks eviction",
			req:         ContextCompactionRequest{Session: sess, Emergency: true},
			outcome:     contextCompactionOutcome{report: CompactionReport{ShadowOnly: true, EvictedTurns: 2}},
			wantKind:    common.CompactionNoticeShadow,
			wantEvicted: 2, wantWindow: 1234, wantAgentID: "sub-9"},
		{name: "nil session is survivable", req: ContextCompactionRequest{}, nilSession: true,
			outcome:  contextCompactionOutcome{report: CompactionReport{TokensSaved: 1}},
			wantKind: common.CompactionNoticeElide, wantWindow: 0, wantAgentID: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			callCtx := ctx
			if tc.nilSession {
				callCtx = context.Background() // no orchestrator id either: every field must stay zero, not panic
			}
			got := compactionNoticeFrom(callCtx, tc.req, tc.outcome)
			if got.Kind != tc.wantKind {
				t.Errorf("Kind = %q, want %q", got.Kind, tc.wantKind)
			}
			if got.ContextWindow != tc.wantWindow {
				t.Errorf("ContextWindow = %d, want %d", got.ContextWindow, tc.wantWindow)
			}
			if got.AgentID != tc.wantAgentID {
				t.Errorf("AgentID = %q, want %q", got.AgentID, tc.wantAgentID)
			}
			for _, f := range []struct {
				name      string
				got, want int
			}{
				{"SegmentsElided", got.SegmentsElided, tc.wantSegments},
				{"TokensBefore", got.TokensBefore, tc.wantBefore},
				{"TokensAfter", got.TokensAfter, tc.wantAfter},
				{"EvictedTurns", got.EvictedTurns, tc.wantEvicted},
			} {
				if f.got != f.want {
					t.Errorf("%s = %d, want %d", f.name, f.got, f.want)
				}
			}
			if got.ArchiveID != tc.wantArchive {
				t.Errorf("ArchiveID = %q, want %q", got.ArchiveID, tc.wantArchive)
			}
			// Emergency mirrors the REQUEST, not the Kind: the evict line has to say
			// the pass was forced even though the lever named is eviction.
			if got.Emergency != tc.req.Emergency {
				t.Errorf("Emergency = %v, want the request's %v", got.Emergency, tc.req.Emergency)
			}
		})
	}
}

// TestCompactionNoticeCarriesEveryReportField pins the copy itself, for the
// fields the Kind table above does not name one by one: the reasoning strip and
// the write-arg archive are the provenance the transcript line prints after the
// dash, and they arrive only if compactionNoticeFrom copies them. Every field is
// set to a DIFFERENT number, so a swap fails as loudly as a drop.
func TestCompactionNoticeCarriesEveryReportField(t *testing.T) {
	sess := session.NewSubagentSession(mustContextClient(t, "http://127.0.0.1:1", 1234), "",
		[]client.ChatMessage{{Role: "user", Content: client.TextContent("t")}}, "sys")
	got := compactionNoticeFrom(context.Background(),
		ContextCompactionRequest{Session: sess, Emergency: true},
		contextCompactionOutcome{report: CompactionReport{
			TokensSaved: 27000, MessagesCompacted: 3,
			SegmentsElided: 11, TokensBefore: 118000, TokensAfter: 91000,
			EvictedTurns: 3, ArchiveID: "a1",
			ReasoningStripped: 9, ReasoningBytes: 1200,
			WriteArgsElided: 4, WriteArgsBytes: 900,
		}})
	for _, f := range []struct {
		name string
		got  int
		want int
	}{
		{"TokensSaved", got.TokensSaved, 27000},
		{"MessagesCompacted", got.MessagesCompacted, 3},
		{"SegmentsElided", got.SegmentsElided, 11},
		{"TokensBefore", got.TokensBefore, 118000},
		{"TokensAfter", got.TokensAfter, 91000},
		{"EvictedTurns", got.EvictedTurns, 3},
		{"ReasoningStripped", got.ReasoningStripped, 9},
		{"ReasoningBytes", got.ReasoningBytes, 1200},
		{"WriteArgsElided", got.WriteArgsElided, 4},
		{"WriteArgsBytes", got.WriteArgsBytes, 900},
	} {
		if f.got != f.want {
			t.Errorf("%s = %d, want %d", f.name, f.got, f.want)
		}
	}
	if got.ArchiveID != "a1" {
		t.Errorf("ArchiveID = %q, want the report's a1", got.ArchiveID)
	}
	if !got.Emergency {
		t.Error("Emergency = false, want the request's true")
	}
}

// TestNoticeFromNilClientWindow: a client that never discovered a window must
// yield 0 rather than a panic, and the renderer turns that into "no percentage".
func TestNoticeFromNilClientWindow(t *testing.T) {
	sess := session.NewSubagentSession(client.NewClient(client.Config{BaseURL: "http://127.0.0.1:1"}), "",
		[]client.ChatMessage{{Role: "user", Content: client.TextContent("t")}}, "sys")
	got := compactionNoticeFrom(context.Background(), ContextCompactionRequest{Session: sess},
		contextCompactionOutcome{report: CompactionReport{TokensSaved: 5}})
	if got.ContextWindow != 0 {
		t.Errorf("ContextWindow = %d for an undiscovered window, want 0", got.ContextWindow)
	}
}

// A reactive marginal pass on a subagent produces exactly TWO lines: the pass the
// guard ran, and the escalation the guard decided. Neither is optional — the first
// is the only place the tokens-saved number is ever shown, the second is the only
// place the refusal to retry is — and neither may appear twice, because the
// transcript keeps six and a duplicate pushes a real event out of the store.
func TestReactivePassAndEscalationEachEmitOneNotice(t *testing.T) {
	installMinFreedProvider(t, nil)
	var r noticeRecorder
	r.install(t)
	// A FULL report, not just the two decision fields: the pass's own figures have
	// to survive the port and land on the notice the transcript draws, and this is
	// the one end-to-end site that reads the notice the guard actually emitted.
	compactor := &scriptedCompactor{report: CompactionReport{TokensSaved: 100, MessagesCompacted: 1,
		SegmentsElided: 5, TokensBefore: 9000, TokensAfter: 8900}}
	installCompactor(t, compactor.compact)
	installHandoffHook(t, func(string) {})

	rs, _ := captureServer(t, func(w http.ResponseWriter, rec recordedRequest) {
		if !rec.hasTools {
			serveHandoffSummary(w)
			return
		}
		serveStatus(w, http.StatusBadRequest, "This model's maximum context length is 8192 tokens")
	})

	subSess := session.NewSubagentSession(mustContextClient(t, rs.server.URL, 10000), "",
		[]client.ChatMessage{{Role: "user", Content: client.TextContent("subagent task")}}, "sys")
	var todos []tool.Todo
	subSess.Registry.Register(tool.ListTodosTool{Todos: &todos})

	ctx := context.WithValue(noRetryCtx(t), common.OrchestratorIDKey, "sub-42")
	if _, err := RunLoop(ctx, subSess, 1, nil, nil, nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("RunLoop err = %v, want the clean handoff", err)
	}

	notices := r.all()
	if got := compactor.calls(); got != len(notices)-1 {
		// one notice per pass, plus exactly the escalation line
		t.Errorf("compactor ran %d times but %d notices were emitted (%v): want one per pass plus one escalation",
			got, len(notices), r.kinds())
	}
	if len(notices) != 2 {
		t.Fatalf("notices = %v, want exactly [pass, escalated]", r.kinds())
	}
	pass, escalated := notices[0], notices[1]
	if pass.Kind != common.CompactionNoticeElide {
		t.Errorf("pass notice Kind = %q, want %q", pass.Kind, common.CompactionNoticeElide)
	}
	if escalated.Kind != common.CompactionNoticeEscalated {
		t.Errorf("second notice Kind = %q, want %q", escalated.Kind, common.CompactionNoticeEscalated)
	}
	for _, n := range notices {
		if n.AgentID != "sub-42" {
			t.Errorf("notice AgentID = %q, want the orchestrator id it ran under (sub-42)", n.AgentID)
		}
		if n.ContextWindow != 10000 {
			t.Errorf("notice ContextWindow = %d, want the session client's declared 10000", n.ContextWindow)
		}
	}
	if pass.TokensSaved != 100 {
		t.Errorf("pass notice TokensSaved = %d, want the report's 100", pass.TokensSaved)
	}
	if pass.SegmentsElided != 5 || pass.TokensBefore != 9000 || pass.TokensAfter != 8900 {
		t.Errorf("pass notice figures = %d segments, %d → %d, want the report's 5 segments and 9000 → 8900",
			pass.SegmentsElided, pass.TokensBefore, pass.TokensAfter)
	}
	if escalated.MinFreedPercent != defaultMinFreedPercent {
		t.Errorf("escalated notice MinFreedPercent = %d, want the floor in force (%d)", escalated.MinFreedPercent, defaultMinFreedPercent)
	}
}

// An EFFECTIVE pass is retried and never escalated: one notice, the pass itself.
// Without this the "one notice per pass" claim would be indistinguishable from
// "one notice per doomed request".
func TestEffectivePassEmitsOnlyItsOwnNotice(t *testing.T) {
	installMinFreedProvider(t, nil)
	var r noticeRecorder
	r.install(t)
	compactor := &scriptedCompactor{report: CompactionReport{TokensSaved: 2000, MessagesCompacted: 4}}
	installCompactor(t, compactor.compact)
	installHandoffHook(t, func(string) {})

	var served atomic.Int64
	rs, _ := captureServer(t, func(w http.ResponseWriter, rec recordedRequest) {
		if !rec.hasTools {
			serveHandoffSummary(w)
			return
		}
		if served.Add(1) == 1 {
			serveStatus(w, http.StatusBadRequest, "This model's maximum context length is 8192 tokens")
			return
		}
		serveSSE(w)
	})

	subSess := session.NewSubagentSession(mustContextClient(t, rs.server.URL, 10000), "",
		[]client.ChatMessage{{Role: "user", Content: client.TextContent("subagent task")}}, "sys")
	var todos []tool.Todo
	subSess.Registry.Register(tool.ListTodosTool{Todos: &todos})

	ctx := context.WithValue(noRetryCtx(t), common.OrchestratorIDKey, "sub-7")
	if _, err := RunLoop(ctx, subSess, 1, nil, nil, nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("RunLoop err = %v", err)
	}
	if got := r.kinds(); len(got) != 1 || got[0] != common.CompactionNoticeElide {
		t.Errorf("notices = %v, want exactly one elide (an effective pass is not an escalation)", got)
	}
}

// A SKIPPED Stage 2 must produce no notice of its own. The skip is a decision not
// to run a pass; emitting for it would put a second "context compacted" line on
// screen for a pass that never touched history. What the run emits is the Stage-1
// pass and the escalated decision — and nothing else.
func TestSkippedStageTwoEmitsNoPassNotice(t *testing.T) {
	installMinFreedProvider(t, nil)
	installHandoffProvider(t, func() int { return 50 })
	var r noticeRecorder
	r.install(t)
	compactor := &scriptedCompactor{report: CompactionReport{TokensSaved: 10, MessagesCompacted: 1}}
	installCompactor(t, compactor.compact)
	installHandoffHook(t, func(string) {})

	rs, _ := captureServer(t, func(w http.ResponseWriter, rec recordedRequest) {
		serveHandoffSummary(w)
	})

	subSess := session.NewSubagentSession(mustContextClient(t, rs.server.URL, 1000), "",
		oversizedSubagentHistory(), "sys")
	requireLadderBand(t, subSess)
	var todos []tool.Todo
	subSess.Registry.Register(tool.ListTodosTool{Todos: &todos})

	ctx := context.WithValue(noRetryCtx(t), common.OrchestratorIDKey, "sub-2")
	if _, err := RunLoop(ctx, subSess, 1, nil, nil, nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("RunLoop err = %v", err)
	}
	if compactor.stageTwoRan() {
		t.Fatal("fixture: Stage 2 ran, so this case proves nothing about the skip")
	}
	if got := compactor.calls(); got != 1 {
		t.Fatalf("compactor ran %d times, want 1 (Stage 1 only)", got)
	}
	notices := r.all()
	if len(notices) != 2 {
		t.Fatalf("notices = %v, want exactly [pass, escalated]: a skipped Stage 2 must not add a pass notice", r.kinds())
	}
	// The escalated line reports the SAME pass's saving (it is a decision about
	// that pass, not a second pass), so the two lines can never show two different
	// numbers for one event.
	if notices[1].TokensSaved != notices[0].TokensSaved {
		t.Errorf("escalated notice TokensSaved = %d, want the pass's own %d", notices[1].TokensSaved, notices[0].TokensSaved)
	}
	if notices[0].Kind != common.CompactionNoticeElide || notices[1].Kind != common.CompactionNoticeEscalated {
		t.Errorf("notices = %v, want [elide, escalated]", r.kinds())
	}
}

// escalatedNotice pulls the one escalated notice out of a recording and fails if
// the run produced none or two — the decision line is emitted once per ladder that
// stopped, never per retry.
func escalatedNotice(t *testing.T, r *noticeRecorder) common.CompactionNotice {
	t.Helper()
	var found []common.CompactionNotice
	for _, n := range r.all() {
		if n.Kind == common.CompactionNoticeEscalated {
			found = append(found, n)
		}
	}
	if len(found) != 1 {
		t.Fatalf("escalated notices = %d (%v), want exactly 1", len(found), r.kinds())
	}
	return found[0]
}

// HandedOff is the escalated line's ending, and it is a DECISION the executor
// makes — not something to read off routing data. The reactive site sits BEFORE
// the sess.IsSubagent() branch, so it fires for the root as well, and the root's
// orchestrator id is non-empty (common.MainAgentID): a renderer that asked
// "AgentID != ?" would tell a root user their run was "handed off to the
// orchestrator", a handoff that never happens. These are the three escalation
// sites, pinned at the producer, with AgentID asserted populated everywhere —
// clearing it would misroute a subagent's line to the root's transcript.
func TestEscalatedNoticeHandedOffPerSite(t *testing.T) {
	t.Run("reactive root has no handoff target but keeps its id", func(t *testing.T) {
		installMinFreedProvider(t, nil) // floor 1200 of a 10000 window
		var r noticeRecorder
		r.install(t)
		compactor := &scriptedCompactor{report: CompactionReport{TokensSaved: 100, MessagesCompacted: 1}}
		installCompactor(t, compactor.compact)

		rs, _ := captureServer(t, func(w http.ResponseWriter, rec recordedRequest) {
			serveStatus(w, http.StatusBadRequest, "This model's maximum context length is 8192 tokens")
		})
		sess := newRetryTestSession(t, rs.server.URL) // a ROOT session
		sess.SetClient(mustContextClient(t, rs.server.URL, 10000))

		ctx := context.WithValue(noRetryCtx(t), common.OrchestratorIDKey, common.MainAgentID)
		if _, err := RunLoop(ctx, sess, 1, nil, nil, nil, nil, nil, nil, nil); err == nil {
			t.Fatal("RunLoop err = nil, want the typed context-exhaustion verdict")
		}
		n := escalatedNotice(t, &r)
		if n.HandedOff {
			t.Error("a ROOT escalation claims a handoff; the root has no orchestrator to hand to — it stops")
		}
		if n.AgentID != common.MainAgentID {
			t.Errorf("a ROOT escalation must still carry its id for routing, got %q", n.AgentID)
		}
	})

	t.Run("reactive subagent hands off", func(t *testing.T) {
		installMinFreedProvider(t, nil)
		var r noticeRecorder
		r.install(t)
		compactor := &scriptedCompactor{report: CompactionReport{TokensSaved: 100, MessagesCompacted: 1}}
		installCompactor(t, compactor.compact)
		installHandoffHook(t, func(string) {})

		rs, _ := captureServer(t, func(w http.ResponseWriter, rec recordedRequest) {
			if !rec.hasTools {
				serveHandoffSummary(w)
				return
			}
			serveStatus(w, http.StatusBadRequest, "This model's maximum context length is 8192 tokens")
		})
		subSess := session.NewSubagentSession(mustContextClient(t, rs.server.URL, 10000), "",
			[]client.ChatMessage{{Role: "user", Content: client.TextContent("subagent task")}}, "sys")
		var todos []tool.Todo
		subSess.Registry.Register(tool.ListTodosTool{Todos: &todos})

		ctx := context.WithValue(noRetryCtx(t), common.OrchestratorIDKey, "sub-42")
		if _, err := RunLoop(ctx, subSess, 1, nil, nil, nil, nil, nil, nil, nil); err != nil {
			t.Fatalf("RunLoop err = %v, want the clean handoff", err)
		}
		n := escalatedNotice(t, &r)
		if !n.HandedOff {
			t.Error("a SUBAGENT escalation must report the handoff it actually performed")
		}
		if n.AgentID != "sub-42" {
			t.Errorf("escalated AgentID = %q, want the subagent's own id (routing depends on it)", n.AgentID)
		}
	})

	t.Run("pre-flight Stage-2 skip hands off", func(t *testing.T) {
		installMinFreedProvider(t, nil)
		installHandoffProvider(t, func() int { return 50 })
		var r noticeRecorder
		r.install(t)
		compactor := &scriptedCompactor{report: CompactionReport{TokensSaved: 10, MessagesCompacted: 1}}
		installCompactor(t, compactor.compact)
		installHandoffHook(t, func(string) {})

		rs, _ := captureServer(t, func(w http.ResponseWriter, rec recordedRequest) {
			serveHandoffSummary(w)
		})
		subSess := session.NewSubagentSession(mustContextClient(t, rs.server.URL, 1000), "",
			oversizedSubagentHistory(), "sys")
		requireLadderBand(t, subSess)
		var todos []tool.Todo
		subSess.Registry.Register(tool.ListTodosTool{Todos: &todos})

		ctx := context.WithValue(noRetryCtx(t), common.OrchestratorIDKey, "sub-2")
		if _, err := RunLoop(ctx, subSess, 1, nil, nil, nil, nil, nil, nil, nil); err != nil {
			t.Fatalf("RunLoop err = %v", err)
		}
		if compactor.stageTwoRan() {
			t.Fatal("fixture: Stage 2 ran, so this case says nothing about the skip site")
		}
		// stageTwoSkipped requires sess.IsSubagent(), so this site is the handoff
		// branch by construction — the line must not claim a root-style stop.
		if got := escalatedNotice(t, &r); !got.HandedOff {
			t.Error("the Stage-2-skipped site is subagent-only and must report HandedOff: true")
		}
	})

	t.Run("a nil session is not a handoff", func(t *testing.T) {
		installMinFreedProvider(t, nil)
		var r noticeRecorder
		r.install(t)
		notifyEscalatedCompaction(context.Background(), nil,
			contextCompactionOutcome{report: CompactionReport{TokensSaved: 10}}, 1000)
		if got := escalatedNotice(t, &r); got.HandedOff {
			t.Error("a nil session has no handoff target and must not claim one")
		}
	})
}

// A pass that FAILS still reports: silence is what made a broken scorer
// indistinguishable from a healthy context.
func TestFailedPassStillEmitsOneNotice(t *testing.T) {
	var r noticeRecorder
	r.install(t)
	failing := func(context.Context, ContextCompactionRequest) (CompactionReport, error) {
		return CompactionReport{}, fmt.Errorf("scorer exploded")
	}
	installCompactor(t, failing)

	var served atomic.Int64
	rs, _ := captureServer(t, func(w http.ResponseWriter, rec recordedRequest) {
		if served.Add(1) == 1 {
			serveStatus(w, http.StatusBadRequest, "This model's maximum context length is 8192 tokens")
			return
		}
		serveSSE(w)
	})
	sess := newRetryTestSession(t, rs.server.URL)
	sess.SetClient(mustContextClient(t, rs.server.URL, 10000))
	// The run itself is expected to fail (a doomed request with a compactor that
	// cannot recover): what this case pins is that the FAILURE is spoken about.
	if _, err := RunLoop(noRetryCtx(t), sess, 1, nil, nil, nil, nil, nil, nil, nil); err == nil {
		t.Fatal("RunLoop err = nil, want the typed context-exhaustion failure")
	}
	if got := r.kinds(); len(got) != 1 || got[0] != common.CompactionNoticeFailed {
		t.Errorf("notices = %v, want exactly one failed notice", got)
	}
}
