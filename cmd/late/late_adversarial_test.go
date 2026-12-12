package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"late/internal/common"
	"late/internal/compaction"
	appconfig "late/internal/config"
	"late/internal/executor"
	"late/internal/orchestrator"
	"late/internal/session"
	"late/internal/tui"
)

type advBlockingScorer struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	calls   atomic.Int32
}

func (s *advBlockingScorer) ScoreBatch(_ context.Context, _ string, items map[string]compaction.Item) (map[string]float64, error) {
	s.calls.Add(1)
	s.once.Do(func() { close(s.entered) })
	<-s.release
	out := make(map[string]float64, len(items))
	for id := range items {
		out[id] = 0.0
	}
	return out, nil
}

// TestAdversarial_PB03 verifies INV-TEA-03: concurrent TUI compaction runner and
// executor context compactor on the same Session must enforce per-session exclusivity.
func TestAdversarial_PB03(t *testing.T) {
	sess := compactionTestSession(t, filepath.Join(t.TempDir(), "history.json"))
	live := newTestLive(appconfig.CompactionModeEnabled, 0.35, nil)
	store := compaction.NewStore()

	scorer := &advBlockingScorer{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	// shadowFor nil: no per-agent split, so the holder answers for everyone (today).
	tuiRunner := newHistoryCompactionRunner(sess, scorer, store, live, nil, 0, nil, nil)
	execCompactor := newExecutorContextCompactor(sess, scorer, store, live, nil, 0, nil, nil, nil)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = tuiRunner(context.Background())
	}()
	<-scorer.entered
	go func() {
		defer wg.Done()
		_, _ = execCompactor(context.Background(), executor.ContextCompactionRequest{
			Session:   sess,
			Emergency: false,
		})
	}()
	time.Sleep(25 * time.Millisecond)
	close(scorer.release)
	wg.Wait()

	if got := scorer.calls.Load(); got > 1 {
		t.Fatalf("INV-TEA-03 violated (PB-03): concurrent TUI + executor compaction executed %d passes on the same Session, want 1", got)
	}
}

// TestAdversarial_PC05 verifies INV-TEA-03: predictive/reactive executor
// compaction runs concurrently with TUI auto/manual compaction without coordination.
func TestAdversarial_PC05(t *testing.T) {
	sess := compactionTestSession(t, filepath.Join(t.TempDir(), "history.json"))
	live := newTestLive(appconfig.CompactionModeEnabled, 0.35, nil)
	store := compaction.NewStore()

	scorer := &advBlockingScorer{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	tuiRunner := newHistoryCompactionRunner(sess, scorer, store, live, nil, 0, nil, nil)
	execCompactor := newExecutorContextCompactor(sess, scorer, store, live, nil, 0, nil, nil, nil)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = tuiRunner(session.WithAutoCompactionMeta(context.Background(), 96))
	}()
	<-scorer.entered
	go func() {
		defer wg.Done()
		_, _ = execCompactor(context.Background(), executor.ContextCompactionRequest{
			Session:   sess,
			Emergency: true,
		})
	}()
	time.Sleep(25 * time.Millisecond)
	close(scorer.release)
	wg.Wait()

	if got := scorer.calls.Load(); got > 1 {
		t.Fatalf("INV-TEA-03 violated (PC-05): executor Emergency compaction bypassed TUI in-flight state and ran %d passes on the same Session", got)
	}
}

// TestAdversarial_PC02 verifies INV-TEA-01 / INV-GO-04: liveCompaction.commit
// running on a tea.Cmd goroutine must not data-race Update() mutating m.AppConfig.
func TestAdversarial_PC02(t *testing.T) {
	f := newPlanWriteFixture(t, liveSeedJSON)
	t.Setenv("XDG_CONFIG_HOME", filepath.Dir(filepath.Dir(f.configPath)))
	t.Setenv("HOME", t.TempDir())

	cfg := mustLiveSeedConfig(t, f.configPath)
	l := liveOn(t, f.durableHost(), cfg, true)

	sess := compactionTestSession(t, filepath.Join(t.TempDir(), "history.json"))
	root := orchestrator.NewBaseOrchestrator(common.MainAgentID, sess, nil, 0)
	m := tui.NewModel(root, nil, cfg)
	m.SetSize(100, 30)
	m.CommitCompaction = l.commit
	m.CompactionLiveSnapshot = l.draft

	draft := l.draft()
	draft.Threshold = 0.42

	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 20; i++ {
			d := draft.Clone()
			if i%2 == 0 {
				d.Threshold = 0.42
			} else {
				d.Threshold = 0.35
			}
			_ = l.commit(d, true)
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 40; i++ {
			m.Input.SetValue("/infobar")
			updated, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			m = updated.(tui.Model)
		}
	}()
	close(start)
	wg.Wait()
}

// TestAdversarial_PC08 verifies INV-TEA-06: runStartupCompactionProbe fails
// on a 401 backend, delivers a warning BootstrapStatusMsg via send, and never
// writes raw bytes to os.Stderr over the Bubble Tea alternate screen.
func TestAdversarial_PC08(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
	}))
	defer srv.Close()

	origStderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	defer func() { os.Stderr = origStderr }()

	var sent []tui.BootstrapStatusMsg
	runStartupCompactionProbe(context.Background(), nil, compaction.ResolvedBackend{
		Backend: compaction.Backend{Name: "test", URL: srv.URL, Model: "m"},
		APIKey:  "bad",
	}, func(msg any) {
		if b, ok := msg.(tui.BootstrapStatusMsg); ok {
			sent = append(sent, b)
		}
	})

	_ = w.Close()
	os.Stderr = origStderr
	captured, _ := io.ReadAll(r)
	_ = r.Close()

	if len(captured) > 0 {
		t.Fatalf("INV-TEA-06 violated (PC-08): startup probe wrote directly to raw os.Stderr: %q", string(captured))
	}
	if len(sent) != 1 || !sent[0].Warning {
		t.Fatalf("expected 1 warning BootstrapStatusMsg, got %+v", sent)
	}
}

// TestAdversarial_PD07 verifies INV-PERSIST-04 / INV-TEA-06: ShadowLog.AppendRun
// failures inside runSessionHistoryCompaction must not write directly to raw os.Stderr.
func TestAdversarial_PD07(t *testing.T) {
	sess := compactionTestSession(t, filepath.Join(t.TempDir(), "history.json"))
	dirAsFile := filepath.Join(t.TempDir(), "shadow-is-dir")
	shadowLog, err := compaction.NewShadowLogAt(dirAsFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirAsFile, 0o700); err != nil {
		t.Fatal(err)
	}

	origStderr := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	defer func() { os.Stderr = origStderr }()

	_, _ = runSessionHistoryCompaction(context.Background(), sess, fakeHistoryScorer{score: 0}, compaction.NewStore(), historyCompactionParams{
		shadow:    false,
		threshold: 0.35,
		shadowLog: shadowLog,
	})

	_ = w.Close()
	os.Stderr = origStderr
	captured, _ := io.ReadAll(r)
	_ = r.Close()

	if len(captured) > 0 {
		t.Fatalf("INV-TEA-06/INV-PERSIST-04 violated (PD-07): runSessionHistoryCompaction wrote directly to raw os.Stderr: %q", string(captured))
	}
}
