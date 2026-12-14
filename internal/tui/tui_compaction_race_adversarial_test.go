package tui

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"late/internal/client"
	"late/internal/common"
	"late/internal/compaction"
	"late/internal/config"
	"late/internal/orchestrator"
	"late/internal/session"
)

type advTUIScorer struct {
	fn func(ctx context.Context, task string, items map[string]compaction.Item) (map[string]float64, error)
}

func (s advTUIScorer) ScoreBatch(ctx context.Context, task string, items map[string]compaction.Item) (map[string]float64, error) {
	return s.fn(ctx, task, items)
}

func advWithTempSessionDirTUI(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	old := session.SessionDir
	session.SessionDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { session.SessionDir = old })
}

func advSampleSession(n int) *session.Session {
	msgs := make([]client.ChatMessage, 0, n)
	for i := 0; i < n; i++ {
		if i%2 == 0 {
			msgs = append(msgs, client.ChatMessage{Role: "user", Content: client.TextContent(fmt.Sprintf("user prompt %d", i))})
		} else {
			msgs = append(msgs, client.ChatMessage{
				Role:      "assistant",
				Content:   client.TextContent(strings.Repeat(fmt.Sprintf("detail %d ", i), 180)),
				ToolCalls: []client.ToolCall{{Index: 0, ID: fmt.Sprintf("call_%d", i), Type: "function", Function: client.FunctionCall{Name: "dump", Arguments: `{}`}}},
			})
		}
	}
	return session.New(client.NewClient(client.Config{}), "", msgs, "sys", false)
}

func advDispatchCmd(cmd tea.Cmd, out chan<- tea.Msg) {
	if cmd == nil {
		return
	}
	go func() {
		msg := cmd()
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, sub := range batch {
				advDispatchCmd(sub, out)
			}
			return
		}
		if msg != nil {
			out <- msg
		}
	}()
}

// TestAdversarial_PB02 verifies INV-GO-01: interrupting/quitting TUI during
// in-flight compaction must cancel the compaction context promptly.
func TestAdversarial_PB02(t *testing.T) {
	advWithTempSessionDirTUI(t)
	sess := advSampleSession(6)
	root := orchestrator.NewBaseOrchestrator(common.MainAgentID, sess, nil, 0)
	m := NewModel(root, nil, &config.Config{})
	m.SetSize(80, 24)
	m.Renderer = m.GetRenderer(80)

	entered := make(chan struct{})
	canceled := make(chan struct{})
	shutdown := make(chan struct{})
	defer close(shutdown)

	var once sync.Once
	m.Compactor = func(ctx context.Context) (session.CompactionReport, error) {
		once.Do(func() { close(entered) })
		select {
		case <-ctx.Done():
			close(canceled)
			return session.CompactionReport{}, ctx.Err()
		case <-shutdown:
			return session.CompactionReport{}, nil
		}
	}

	m.Input.SetValue("/jev-compact-context")
	updated, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(Model)
	if !m.CompactionRunning || cmd == nil {
		t.Fatal("expected compaction to start")
	}

	msgCh := make(chan tea.Msg, 4)
	advDispatchCmd(cmd, msgCh)
	<-entered

	updated, _ = m.Update(ctrlCKeyMsg())
	_ = updated.(Model)

	select {
	case <-canceled:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("INV-GO-01 violated (PB-02): Ctrl+C (tea.Quit) did not cancel in-flight compaction context within 200ms")
	}
}

// TestAdversarial_PC06 verifies INV-GO-01 & INV-GO-02: Esc/Ctrl+C during
// compaction must cancel the compaction worker context and clear CompactionRunning.
func TestAdversarial_PC06(t *testing.T) {
	advWithTempSessionDirTUI(t)
	sess := advSampleSession(6)
	root := orchestrator.NewBaseOrchestrator(common.MainAgentID, sess, nil, 0)
	m := NewModel(root, nil, &config.Config{})
	m.SetSize(80, 24)
	m.Renderer = m.GetRenderer(80)

	entered := make(chan struct{})
	canceled := make(chan struct{})
	shutdown := make(chan struct{})
	defer close(shutdown)

	var once sync.Once
	m.Compactor = func(ctx context.Context) (session.CompactionReport, error) {
		once.Do(func() { close(entered) })
		select {
		case <-ctx.Done():
			close(canceled)
			return session.CompactionReport{}, ctx.Err()
		case <-shutdown:
			return session.CompactionReport{}, nil
		}
	}

	m.Input.SetValue("/jev-compact-context")
	updated, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(Model)

	msgCh := make(chan tea.Msg, 4)
	advDispatchCmd(cmd, msgCh)
	<-entered

	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	m = updated.(Model)

	select {
	case <-canceled:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("INV-GO-01 violated (PC-06): Esc did not cancel in-flight compaction context within 200ms")
	}
}

// TestAdversarial_PC01_TUI verifies INV-TEA-01 / INV-GO-04: TUI Update/transcript
// rendering reading m.Focused.History() must not race concurrent CompactContext.
func TestAdversarial_PC01_TUI(t *testing.T) {
	advWithTempSessionDirTUI(t)
	sess := advSampleSession(8)
	root := orchestrator.NewBaseOrchestrator(common.MainAgentID, sess, nil, 0)
	m := NewModel(root, nil, &config.Config{})
	m.SetSize(80, 24)
	m.Renderer = m.GetRenderer(80)

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	scorer := advTUIScorer{fn: func(_ context.Context, _ string, items map[string]compaction.Item) (map[string]float64, error) {
		once.Do(func() { close(entered) })
		<-release
		out := make(map[string]float64, len(items))
		for id := range items {
			out[id] = 0.0
		}
		return out, nil
	}}
	m.Compactor = func(ctx context.Context) (session.CompactionReport, error) {
		return sess.CompactContext(ctx, scorer, session.NewCompactStore(), session.CompactionOptions{})
	}

	m.Input.SetValue("/jev-compact-context")
	updated, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(Model)

	msgCh := make(chan tea.Msg, 4)
	advDispatchCmd(cmd, msgCh)
	<-entered

	// Trigger renderTranscriptCmd / History() read on Update goroutine while CompactContext mutates History.
	for i := 0; i < 10; i++ {
		updated, _ = m.Update(OrchestratorEventMsg{Event: common.ContentEvent{ID: m.Focused.ID(), Content: "delta"}})
		m = updated.(Model)
		updated, _ = m.Update(transcriptFrameMsg{})
		m = updated.(Model)
		_ = m.View()
	}

	close(release)
	res := <-msgCh
	updated, _ = m.Update(res)
	_ = updated.(Model)
}

// TestAdversarial_PC03_TUI verifies INV-TEA-02: ViewRewind must not proceed
// while CompactionRunning is true, and stale compactionResultMsg must be ignored.
func TestAdversarial_PC03_TUI(t *testing.T) {
	advWithTempSessionDirTUI(t)
	sess := advSampleSession(6)
	root := orchestrator.NewBaseOrchestrator(common.MainAgentID, sess, nil, 0)
	m := NewModel(root, nil, &config.Config{})
	m.SetSize(80, 24)
	m.Renderer = m.GetRenderer(80)
	m.Compactor = okRunner(session.CompactionReport{TokensSaved: 100})

	m.Input.SetValue("/jev-compact-context")
	updated, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(Model)
	if !m.CompactionRunning {
		t.Fatal("expected CompactionRunning=true")
	}

	m.Input.SetValue("/rewind")
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(Model)
	if m.Mode == ViewRewind {
		updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		m = updated.(Model)
		if len(root.History()) < 6 {
			t.Fatalf("INV-TEA-02 violated (PC-03): /rewind executed while CompactionRunning=true (len=%d)", len(root.History()))
		}
	}
}

// TestAdversarial_PC04 verifies INV-PERSIST-03: ViewRewind must detect history
// mutation/eviction between /rewind open and Enter confirmation, and exclude
// synthetic eviction marker messages.
func TestAdversarial_PC04(t *testing.T) {
	advWithTempSessionDirTUI(t)
	sess := advSampleSession(10)
	root := orchestrator.NewBaseOrchestrator(common.MainAgentID, sess, nil, 0)
	m := NewModel(root, nil, &config.Config{})
	m.SetSize(80, 24)
	m.Renderer = m.GetRenderer(80)

	m.Input.SetValue("/rewind")
	updated, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(Model)
	if m.Mode != ViewRewind || len(m.RewindEntries) < 3 {
		t.Fatalf("expected ViewRewind with >=3 entries, got mode=%v len=%d", m.Mode, len(m.RewindEntries))
	}
	targetEntry := m.RewindEntries[len(m.RewindEntries)-1]

	// Evict oldest turns in background while ViewRewind is open, shifting indices!
	if _, err := sess.EvictOldestTurns(session.NewCompactStore(), 500); err != nil {
		t.Fatalf("EvictOldestTurns: %v", err)
	}
	postEvictLen := len(root.History())

	// Press Enter in ViewRewind: stale index should NOT truncate wrong turn or out-of-bounds.
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(Model)
	if m.Err == nil && len(root.History()) != postEvictLen {
		// If it succeeded without error, verify it refreshed targets instead of truncating at a shifted index.
		t.Fatalf("INV-PERSIST-03 violated (PC-04): ViewRewind Enter applied stale index %d after EvictOldestTurns shifted history (new len=%d, want %d)",
			targetEntry.Index, len(root.History()), postEvictLen)
	}
	if m.Err != nil {
		t.Fatalf("INV-PERSIST-03 violated (PC-04): ViewRewind Enter failed with stale index %d error=%v instead of refreshing/detecting epoch",
			targetEntry.Index, m.Err)
	}

	// Sub-check: eviction marker messages must not appear as user rewind targets.
	sess2 := advSampleSession(10)
	if _, err := sess2.EvictOldestTurns(session.NewCompactStore(), 500); err != nil {
		t.Fatalf("EvictOldestTurns: %v", err)
	}
	root2 := orchestrator.NewBaseOrchestrator(common.MainAgentID, sess2, nil, 0)
	m2 := NewModel(root2, nil, &config.Config{})
	m2.SetSize(80, 24)
	m2.Input.SetValue("/rewind")
	updated2, _ := m2.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m2 = updated2.(Model)
	for _, entry := range m2.RewindEntries {
		if strings.HasPrefix(entry.Content, "[context eviction:") {
			t.Fatalf("INV-PERSIST-03 violated (PC-04): /rewind exposed synthetic eviction marker %q as rewind target", entry.Content)
		}
	}
}

// TestAdversarial_PC04Compose verifies INV-PERSIST-03 on the compose path:
// /rewind-compose pins the generation of the history its entries were built
// from, so an eviction that shifts indices while the picker is open refreshes
// the targets instead of handing $EDITOR — and then history — an index that
// names a different message. Twin of TestAdversarial_PC04.
func TestAdversarial_PC04Compose(t *testing.T) {
	advWithTempSessionDirTUI(t)
	sess := advSampleSession(10)
	root := orchestrator.NewBaseOrchestrator(common.MainAgentID, sess, nil, 0)
	m := NewModel(root, nil, &config.Config{})
	m.SetSize(80, 24)
	m.Renderer = m.GetRenderer(80)

	m.Input.SetValue("/rewind-compose")
	updated, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(Model)
	if m.Mode != ViewRewind || !m.RewindCompose || len(m.RewindEntries) < 3 {
		t.Fatalf("expected ViewRewind in compose mode with >=3 entries, got mode=%v compose=%v len=%d",
			m.Mode, m.RewindCompose, len(m.RewindEntries))
	}
	// (a) The picker pins the live generation of the history it was built from.
	pinned, pinnedOK := historyGenFor(m.Focused)
	if !m.RewindHasHistoryGen || !pinnedOK {
		t.Fatalf("INV-PERSIST-03 violated (PC-04 compose): /rewind-compose opened without pinning a history generation (RewindHasHistoryGen=%v, orchestrator exposes HistoryGen=%v)",
			m.RewindHasHistoryGen, pinnedOK)
	}
	if m.RewindHistoryGen != pinned {
		t.Fatalf("INV-PERSIST-03 violated (PC-04 compose): pinned generation %d, live generation %d at open", m.RewindHistoryGen, pinned)
	}
	targetEntry := m.RewindEntries[len(m.RewindEntries)-1]

	// Evict oldest turns while the compose picker is open, shifting indices!
	if _, err := sess.EvictOldestTurns(session.NewCompactStore(), 500); err != nil {
		t.Fatalf("EvictOldestTurns: %v", err)
	}
	postEvictLen := len(root.History())

	// Press Enter in the compose picker: the stale index must NOT be applied,
	// and it must not reach $EDITOR either — the entries refresh instead.
	updated, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(Model)
	if m.Err == nil && len(root.History()) != postEvictLen {
		// If it succeeded without error, verify it refreshed targets instead of truncating at a shifted index.
		t.Fatalf("INV-PERSIST-03 violated (PC-04 compose): compose picker Enter applied stale index %d after EvictOldestTurns shifted history (new len=%d, want %d)",
			targetEntry.Index, len(root.History()), postEvictLen)
	}
	if m.Err != nil {
		t.Fatalf("INV-PERSIST-03 violated (PC-04 compose): compose picker Enter failed with stale index %d error=%v instead of refreshing/detecting epoch",
			targetEntry.Index, m.Err)
	}
	if cmd != nil {
		t.Fatalf("INV-PERSIST-03 violated (PC-04 compose): compose picker Enter launched $EDITOR from stale index %d instead of refreshing the targets", targetEntry.Index)
	}
	if m.Mode != ViewRewind || !strings.Contains(m.ToastMessage, "refreshed") {
		t.Fatalf("INV-PERSIST-03 violated (PC-04 compose): stale Enter left mode=%v toast=%q, want the picker open with a refreshed-targets warning", m.Mode, m.ToastMessage)
	}

	// Sub-check: eviction marker messages must not appear as compose targets.
	sess3 := advSampleSession(10)
	if _, err := sess3.EvictOldestTurns(session.NewCompactStore(), 500); err != nil {
		t.Fatalf("EvictOldestTurns: %v", err)
	}
	root3 := orchestrator.NewBaseOrchestrator(common.MainAgentID, sess3, nil, 0)
	m3 := NewModel(root3, nil, &config.Config{})
	m3.SetSize(80, 24)
	m3.Input.SetValue("/rewind-compose")
	updated3, _ := m3.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m3 = updated3.(Model)
	for _, entry := range m3.RewindEntries {
		if strings.HasPrefix(entry.Content, session.EvictionMarkerPrefix) {
			t.Fatalf("INV-PERSIST-03 violated (PC-04 compose): /rewind-compose exposed synthetic eviction marker %q as rewind target", entry.Content)
		}
	}
}

// TestAdversarial_PC03Compose verifies INV-TEA-02 on the compose path: the
// /rewind-compose picker must be refused while CompactionRunning is true, so a
// run that evicts turns cannot shift the indices under the picker (and, on this
// path, carry them into $EDITOR). Twin of TestAdversarial_PC03_TUI.
func TestAdversarial_PC03Compose(t *testing.T) {
	advWithTempSessionDirTUI(t)
	sess := advSampleSession(6)
	root := orchestrator.NewBaseOrchestrator(common.MainAgentID, sess, nil, 0)
	m := NewModel(root, nil, &config.Config{})
	m.SetSize(80, 24)
	m.Renderer = m.GetRenderer(80)
	m.Compactor = okRunner(session.CompactionReport{TokensSaved: 100})

	m.Input.SetValue("/jev-compact-context")
	updated, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(Model)
	if !m.CompactionRunning {
		t.Fatal("expected CompactionRunning=true")
	}

	m.Input.SetValue("/rewind-compose")
	updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(Model)
	if m.Mode == ViewRewind {
		t.Fatalf("INV-TEA-02 violated (PC-03 compose): /rewind-compose opened the picker while CompactionRunning=true (len=%d)", len(root.History()))
	}
	if len(m.RewindEntries) != 0 {
		t.Fatalf("INV-TEA-02 violated (PC-03 compose): /rewind-compose built rewind entries while CompactionRunning=true: %+v", m.RewindEntries)
	}
	if m.RewindCompose {
		t.Fatal("INV-TEA-02 violated (PC-03 compose): /rewind-compose armed compose mode while CompactionRunning=true")
	}
	const wantStatus = "cannot rewind while a context compaction is running — try again when it finishes"
	if got := m.GetAgentState(m.Focused.ID()).StatusText; got != wantStatus {
		t.Fatalf("INV-TEA-02 violated (PC-03 compose): StatusText = %q, want %q", got, wantStatus)
	}
	if len(root.History()) != 6 {
		t.Fatalf("INV-TEA-02 violated (PC-03 compose): history truncated while CompactionRunning=true (len=%d, want 6)", len(root.History()))
	}
}

// TestAdversarial_PC07 verifies INV-TEA-05: Update() during submitMessage must not
// block for >25ms waiting on s.historyMu held by CompactContext across scorer I/O.
func TestAdversarial_PC07(t *testing.T) {
	advWithTempSessionDirTUI(t)
	sess := advSampleSession(6)
	root := orchestrator.NewBaseOrchestrator(common.MainAgentID, sess, nil, 0)
	// Drain events so Submit's StatusEvent never blocks after AddMessage returns.
	stopDrain := make(chan struct{})
	defer close(stopDrain)
	go func() {
		for {
			select {
			case <-root.Events():
			case <-stopDrain:
				return
			}
		}
	}()
	t.Cleanup(root.Cancel)

	m := NewModel(root, nil, &config.Config{})
	m.SetSize(80, 24)
	m.Renderer = m.GetRenderer(80)

	entered := make(chan struct{})
	var once sync.Once
	scorer := advTUIScorer{fn: func(_ context.Context, _ string, items map[string]compaction.Item) (map[string]float64, error) {
		once.Do(func() { close(entered) })
		time.Sleep(250 * time.Millisecond)
		out := make(map[string]float64, len(items))
		for id := range items {
			out[id] = 0.9
		}
		return out, nil
	}}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = sess.CompactContext(context.Background(), scorer, session.NewCompactStore(), session.CompactionOptions{})
	}()
	<-entered

	m.Input.SetValue("user follow-up during compaction")
	start := time.Now()
	updated, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	elapsed := time.Since(start)
	_ = updated.(Model)
	root.Cancel()
	<-done

	if elapsed > 50*time.Millisecond {
		t.Fatalf("INV-TEA-05 violated (PC-07): Model.Update(Enter/submitMessage) blocked %v waiting on historyMu held by CompactContext", elapsed)
	}
}

// Suite 2.1: Stale compaction result after user input / tool call.
func TestAdversarial_Race_StaleCompactionAfterUserInput(t *testing.T) {
	advWithTempSessionDirTUI(t)
	orch := &mockOrchestrator{
		history: []client.ChatMessage{
			{Role: "user", Content: client.TextContent("initial")},
			{Role: "assistant", Content: client.TextContent("reply")},
		},
	}
	m := NewModel(orch, nil, &config.Config{})
	m.SetSize(80, 24)

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	m.Compactor = func(ctx context.Context) (session.CompactionReport, error) {
		once.Do(func() { close(entered) })
		<-release
		return session.CompactionReport{TokensSaved: 120, SegmentsElided: 2, MessagesScanned: 2, MessagesScored: 2}, nil
	}

	m.Input.SetValue("/jev-compact-context")
	updated, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(Model)

	msgCh := make(chan tea.Msg, 4)
	advDispatchCmd(cmd, msgCh)
	<-entered

	// Pump 3 new user messages + 1 streaming response + 1 tool call while compaction is paused.
	for i := 0; i < 3; i++ {
		m.Input.SetValue(fmt.Sprintf("new user prompt %d", i))
		updated, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		m = updated.(Model)
		orch.history = append(orch.history, client.ChatMessage{Role: "user", Content: client.TextContent(fmt.Sprintf("new user prompt %d", i))})
	}
	updated, _ = m.Update(OrchestratorEventMsg{Event: common.ContentEvent{
		ID: m.Root.ID(), Content: "streaming response", Completed: true,
		Usage: client.Usage{TotalTokens: 9999},
	}})
	m = updated.(Model)
	orch.history = append(orch.history, client.ChatMessage{
		Role:      "assistant",
		ToolCalls: []client.ToolCall{{ID: "tc_new", Type: "function", Function: client.FunctionCall{Name: "read", Arguments: "{}"}}},
	})
	orch.history = append(orch.history, client.ChatMessage{
		Role: "tool", ToolCallID: "tc_new", Content: client.TextContent("tool result"),
	})

	// Manually set real API usage on root state so we can verify stale compaction doesn't clobber it.
	rootState := m.GetAgentState(m.Root.ID())
	rootState.CumulativeTokenCount = 9999

	close(release)
	deadline := time.After(2 * time.Second)
waitResult:
	for {
		select {
		case res := <-msgCh:
			updated, _ = m.Update(res)
			m = updated.(Model)
			if _, ok := res.(compactionResultMsg); ok {
				break waitResult
			}
		case <-deadline:
			t.Fatal("timed out waiting for compactionResultMsg")
		}
	}
	_ = m.View()

	if m.CompactionRunning {
		t.Fatal("CompactionRunning must be false after compactionResultMsg")
	}
	if orch.submitCount != 3 {
		t.Fatalf("lost user submissions: got %d, want 3", orch.submitCount)
	}
	if got := m.GetAgentState(m.Root.ID()).CumulativeTokenCount; got != 9999 {
		t.Fatalf("INV-TEA-02 violated: stale compactionResultMsg clobbered CumulativeTokenCount from 9999 to %d", got)
	}
}

// Suite 2.2: Mid-stream compaction + resize storm (including {0,0}).
func TestAdversarial_Race_MidStreamCompactionAndResizeStorm(t *testing.T) {
	advWithTempSessionDirTUI(t)
	orch := &mockOrchestrator{
		history: []client.ChatMessage{
			{Role: "user", Content: client.TextContent("hello")},
			{Role: "assistant", Content: client.TextContent("world")},
		},
	}
	m := NewModel(orch, nil, &config.Config{JevAutocompact: true, JevAutocompactPercent: 80})
	m.SetSize(80, 24)
	m.Compactor = func(ctx context.Context) (session.CompactionReport, error) {
		return session.CompactionReport{TokensSaved: 20, SegmentsElided: 1}, nil
	}

	sizes := []tea.WindowSizeMsg{
		{Width: 0, Height: 0},
		{Width: 1, Height: 1},
		{Width: 200, Height: 60},
		{Width: 80, Height: 24},
	}
	scrollKeys := []tea.KeyPressMsg{
		{Code: tea.KeyPgUp},
		{Code: tea.KeyPgDown},
		{Code: tea.KeyUp},
		{Code: tea.KeyDown},
	}

	msgCh := make(chan tea.Msg, 64)
	for i := 0; i < 50; i++ {
		start := time.Now()
		updated, cmd := m.Update(OrchestratorEventMsg{Event: common.ContentEvent{
			ID:        m.Root.ID(),
			Content:   fmt.Sprintf("chunk %d ", i),
			Completed: i%10 == 9,
			Usage:     client.Usage{TotalTokens: 90},
		}})
		if dt := time.Since(start); dt > 50*time.Millisecond {
			t.Logf("warning: Update(ContentEvent) took %v", dt)
		}
		m = updated.(Model)
		advDispatchCmd(cmd, msgCh)
		_ = m.View()

		if i < 20 {
			updated, _ = m.Update(sizes[i%len(sizes)])
			m = updated.(Model)
			_ = m.View()

			updated, _ = m.Update(scrollKeys[i%len(scrollKeys)])
			m = updated.(Model)
			_ = m.View()
		}

		select {
		case msg := <-msgCh:
			updated, _ = m.Update(msg)
			m = updated.(Model)
			_ = m.View()
		default:
		}
	}
}

// Suite 2.3: Cancel storm & goroutine leak check.
func TestAdversarial_Race_CancelStormAndGoroutineLeak(t *testing.T) {
	advWithTempSessionDirTUI(t)
	time.Sleep(15 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	orch := &mockOrchestrator{}
	m := NewModel(orch, nil, &config.Config{})
	m.SetSize(80, 24)

	entered := make(chan struct{})
	canceled := make(chan struct{})
	shutdown := make(chan struct{})
	defer close(shutdown)

	var once sync.Once
	m.Compactor = func(ctx context.Context) (session.CompactionReport, error) {
		once.Do(func() { close(entered) })
		select {
		case <-ctx.Done():
			close(canceled)
			return session.CompactionReport{}, ctx.Err()
		case <-shutdown:
			return session.CompactionReport{}, nil
		}
	}

	m.Input.SetValue("/jev-compact-context")
	updated, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = updated.(Model)

	msgCh := make(chan tea.Msg, 4)
	advDispatchCmd(cmd, msgCh)
	<-entered

	updated, _ = m.Update(ctrlCKeyMsg())
	m = updated.(Model)

	select {
	case <-canceled:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("INV-GO-01/02 violated: compaction ctx.Done() not observed within 200ms after Ctrl+C")
	}

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= baseline {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	if cur := runtime.NumGoroutine(); cur > baseline+1 {
		t.Fatalf("INV-GO-02 violated: goroutines=%d > baseline=%d after cancel", cur, baseline)
	}
}

// Suite 2.4: Thundering herd double-trigger.
func TestAdversarial_Race_ThunderingHerdDoubleTrigger(t *testing.T) {
	advWithTempSessionDirTUI(t)
	orch := &mockOrchestrator{}
	m := NewModel(orch, nil, &config.Config{JevAutocompact: true, JevAutocompactPercent: 80})
	m.SetSize(80, 24)

	var runs atomic.Int32
	release := make(chan struct{})
	m.Compactor = func(ctx context.Context) (session.CompactionReport, error) {
		runs.Add(1)
		<-release
		return session.CompactionReport{TokensSaved: 10}, nil
	}

	var cmds []tea.Cmd
	for i := 0; i < 20; i++ {
		updated, cmd := m.Update(OrchestratorEventMsg{Event: common.ContentEvent{
			ID:      m.Root.ID(),
			Content: "token ",
			Usage:   client.Usage{TotalTokens: 95},
		}})
		m = updated.(Model)
		if cmd != nil {
			cmds = append(cmds, cmd)
		}
	}

	msgCh := make(chan tea.Msg, 32)
	for _, c := range cmds {
		advDispatchCmd(c, msgCh)
	}
	time.Sleep(20 * time.Millisecond)
	close(release)
	time.Sleep(20 * time.Millisecond)

	if got := runs.Load(); got != 1 {
		t.Fatalf("INV-TEA-03 violated: expected 1 compaction run during thundering herd, got %d", got)
	}
}
