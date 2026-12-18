package compaction

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// PipelineStatus is the immutable snapshot the TUI status bar is fed, and
// SetStatusSink is how a transition reaches the render goroutine without the
// renderer ever calling into the scoring path. Two properties carry all the
// weight and are pinned here: the snapshot reports the state as it is AFTER
// the transition that triggered it, and a sink is always invoked with NO
// pipeline lock held (the real sink calls straight back into Status and into
// the UI, so emitting under statusMu/authMu/relocMu would self-deadlock).

// statusSink records every snapshot pushed to it, from whatever goroutine the
// pipeline happened to emit on.
type statusSink struct {
	mu   sync.Mutex
	seen []PipelineStatus
}

func (s *statusSink) fn(st PipelineStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = append(s.seen, st)
}

// calls is the number of snapshots received so far.
func (s *statusSink) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.seen)
}

// last returns the most recent snapshot, failing the test when the sink never
// fired.
func (s *statusSink) last(t *testing.T) PipelineStatus {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.seen) == 0 {
		t.Fatal("status sink received nothing, want a snapshot")
	}
	return s.seen[len(s.seen)-1]
}

// quietPipeline returns an offline pipeline whose one-time auth warning goes
// nowhere: noteAuthFailure's warning is a stderr write by default, and these
// tests poison on purpose.
func quietPipeline(t *testing.T) *Pipeline {
	t.Helper()
	p := NewOfflinePipeline(PipelineOptions{})
	p.warnTo = io.Discard
	return p
}

// TestPipelineStatus_NilReceiverIsSafe: the status surface is read from the
// wiring in cmd/late/main.go, where a pipeline may legitimately not exist at
// all (compaction off, or no scorer resolved). Status must answer with the
// zero snapshot and SetStatusSink must swallow the install rather than panic
// (the same nil-tolerance DisableAuth already has).
func TestPipelineStatus_NilReceiverIsSafe(t *testing.T) {
	var p *Pipeline

	if got := p.Status(); got != (PipelineStatus{}) {
		t.Errorf("(*Pipeline)(nil).Status() = %+v, want the zero snapshot", got)
	}
	// No panic, and obviously no emission: there is nothing to publish about.
	p.SetStatusSink(func(PipelineStatus) { t.Error("sink fired on a nil pipeline") })
	p.SetStatusSink(nil)
	p.DisableAuth("no pipeline")
	if got := p.Status(); got != (PipelineStatus{}) {
		t.Errorf("(*Pipeline)(nil).Status() after DisableAuth = %+v, want the zero snapshot", got)
	}
}

// TestPipelineStatus_NeverArmedReportsZeroThreshold pins the pure-shadow
// shape of the snapshot, because it is the common case and it looks like
// missing data: RelocationArmed false AND Threshold 0.
//
// WHY 0 AND NOT THE CONFIGURED FLOOR: Pipeline.threshold is written by
// EnableRelocation and by ApplyGateConfig with a KeepThreshold in (0,1] —
// nothing else. A shadow-only session that never armed relocation and never
// applied a gate therefore has no floor in force at all, and Status reports
// that honestly instead of inventing DefaultRelocationThreshold. The
// consequence lives in cmd/late/main.go: the info bar shows main's own
// resolved -compaction-threshold (applyPipelineStatus's displayThreshold
// parameter), because the pipeline snapshot cannot supply it here.
func TestPipelineStatus_NeverArmedReportsZeroThreshold(t *testing.T) {
	shadow, err := NewShadowLogAt(filepath.Join(t.TempDir(), "shadow.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	p := NewOfflinePipeline(PipelineOptions{Shadow: shadow})

	st := p.Status()
	if st.RelocationArmed {
		t.Error("RelocationArmed = true on a pipeline that never called EnableRelocation, want false")
	}
	if st.Threshold != 0 {
		t.Errorf("Threshold = %v on a never-armed pipeline, want 0 "+
			"(threshold is only written by EnableRelocation/ApplyGateConfig; the "+
			"display floor for a pure shadow session comes from main's resolved value)", st.Threshold)
	}
	// Everything else is quiet too: no poison, no downed backend.
	if st.AuthDisabled || st.AuthReason != "" {
		t.Errorf("fresh snapshot carries auth state (%v, %q), want (false, \"\")", st.AuthDisabled, st.AuthReason)
	}
	if st.BackendDown {
		t.Error("BackendDown = true for the offline scorer, want false (a scripted scorer cannot go down)")
	}
	// The zero is not a gate default masking a real floor: the gate the elide
	// path resolves reads the SAME field, so shadow mode is consistent about
	// having no floor in force (elision is impossible anyway — no store is
	// armed, so CompactToolOutput returns the output unchanged).
	if keep := p.resolveGate().keep; keep != 0 {
		t.Errorf("resolveGate().keep = %v, want 0 — the snapshot and the decision path must read one field", keep)
	}
}

// TestPipelineStatus_RelocationArmState pins what the armed/disarm row of the
// snapshot reports, including the threshold-normalisation quirk that a
// disarm-through-EnableRelocation(nil, 0) also rewrites the floor.
func TestPipelineStatus_RelocationArmState(t *testing.T) {
	t.Run("armed with an explicit threshold", func(t *testing.T) {
		p := NewOfflinePipeline(PipelineOptions{})
		p.EnableRelocation(NewStore(), 0.42)
		st := p.Status()
		if !st.RelocationArmed {
			t.Error("RelocationArmed = false after EnableRelocation with a store, want true")
		}
		if st.Threshold != 0.42 {
			t.Errorf("Threshold = %v, want the 0.42 that was armed", st.Threshold)
		}
	})

	t.Run("KNOWN BEHAVIOUR: a disarm with threshold 0 resets the floor to the default", func(t *testing.T) {
		// EnableRelocation normalises the threshold BEFORE storing it, so any
		// value outside (0,1] — including the 0 a caller passes because it is
		// disarming anyway — becomes DefaultRelocationThreshold. The armed bit
		// still goes false (the store is what arms), but the floor reported
		// afterwards is 0.35, not the 0.42 that was in force. Pinned as-is:
		// nothing elides while no store is armed, and re-arming always passes
		// a real threshold, so no decision is made against this stale-looking
		// value. Do not "fix" it by skipping the write: -compaction-threshold
		// and ApplyGateConfig both rely on this same normalisation.
		p := NewOfflinePipeline(PipelineOptions{})
		p.EnableRelocation(NewStore(), 0.42)
		p.EnableRelocation(nil, 0)

		st := p.Status()
		if st.RelocationArmed {
			t.Error("RelocationArmed = true after arming with a nil store, want false")
		}
		if st.Threshold != DefaultRelocationThreshold {
			t.Errorf("Threshold = %v, want DefaultRelocationThreshold (%v) — 0 is outside (0,1]",
				st.Threshold, DefaultRelocationThreshold)
		}
	})

	t.Run("an out-of-range threshold falls back to the default", func(t *testing.T) {
		for _, th := range []float64{-0.5, 1.5} {
			p := NewOfflinePipeline(PipelineOptions{})
			p.EnableRelocation(NewStore(), th)
			if got := p.Status().Threshold; got != DefaultRelocationThreshold {
				t.Errorf("EnableRelocation(store, %v): Threshold = %v, want %v",
					th, got, DefaultRelocationThreshold)
			}
		}
	})

	t.Run("a nil store disarms and keeps an in-range threshold", func(t *testing.T) {
		p := NewOfflinePipeline(PipelineOptions{})
		p.EnableRelocation(NewStore(), 0.42)
		p.EnableRelocation(nil, 0.5)
		st := p.Status()
		if st.RelocationArmed {
			t.Error("RelocationArmed = true with a nil store, want false (shadow-only again)")
		}
		if st.Threshold != 0.5 {
			t.Errorf("Threshold = %v, want the in-range 0.5 to survive the disarm", st.Threshold)
		}
	})
}

// TestPipelineStatus_BackendNameAndShadowPath pins the two identity fields:
// the constructors report the backend the status chip shows ("" means "no
// named backend", which the chip must not guess at), and ShadowPath is the
// log's path — "" exactly when shadow logging is disabled.
func TestPipelineStatus_BackendNameAndShadowPath(t *testing.T) {
	t.Run("offline pipeline reports the offline name", func(t *testing.T) {
		shadow, err := NewShadowLogAt(filepath.Join(t.TempDir(), "shadow.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		p := NewOfflinePipeline(PipelineOptions{Shadow: shadow})
		st := p.Status()
		if st.Backend != OfflineBackendName {
			t.Errorf("Backend = %q, want %q", st.Backend, OfflineBackendName)
		}
		if st.ShadowPath != shadow.Path() {
			t.Errorf("ShadowPath = %q, want the log path %q", st.ShadowPath, shadow.Path())
		}
	})

	t.Run("resolved backend reports its name", func(t *testing.T) {
		// The decisions server is never called here; it only exists to give
		// the resolved backend a URL, exactly as production ResolveBackend
		// would fill one in.
		d := newDecisionsServer(t, echoHandler)
		backend := ResolvedBackend{Backend: Backend{Name: "typesafe", URL: d.srv.URL, Model: "jev-latest"}, APIKey: "k"}
		p := NewPipeline(backend, "k", nil, PipelineOptions{})
		st := p.Status()
		if st.Backend != "typesafe" {
			t.Errorf("Backend = %q, want the resolved name %q", st.Backend, "typesafe")
		}
		if st.ShadowPath != "" {
			t.Errorf("ShadowPath = %q with a nil shadow log, want \"\" (logging disabled)", st.ShadowPath)
		}
	})

	t.Run("a pipeline built straight from a scorer has no name", func(t *testing.T) {
		// The preflight/test path: no backend was resolved, so the chip shows
		// "no named backend" rather than guessing — and must not leak
		// "offline" just because the scorer happens to be the scripted one.
		p := newPipelineWithScorer(ScriptedScorer{}, nil, 0)
		if got := p.Status().Backend; got != "" {
			t.Errorf("Backend = %q, want \"\" for an unnamed scorer", got)
		}
	})
}

// TestPipelineStatus_ModelReportsTheResolvedId pins the Model row: it is the
// decisions model id in force, which is the id the request bytes carry
// (client.go sends backend.Backend.Model). The footer and the /compaction row
// render this value, so they cannot drift from what is actually sent — a pin
// from config.json compaction-model / JEV_MODEL is already folded in by
// ResolveBackend before NewPipeline sees it. A pipeline with no scorer model
// answers "" rather than guessing at a registry default it never calls.
func TestPipelineStatus_ModelReportsTheResolvedId(t *testing.T) {
	t.Run("resolved backend reports the id it will send", func(t *testing.T) {
		// Never called: the server only supplies a URL, as ResolveBackend
		// would. The id here is a pinned alias, not the registry default, so
		// the assertion cannot pass by reading a compiled-in constant.
		d := newDecisionsServer(t, echoHandler)
		backend := ResolvedBackend{Backend: Backend{Name: "test", URL: d.srv.URL, Model: "~typesafe/jev-lts"}, APIKey: "k"}
		p := NewPipeline(backend, "k", nil, PipelineOptions{})
		if got := p.Status().Model; got != "~typesafe/jev-lts" {
			t.Errorf("Model = %q, want the resolved backend's id %q", got, "~typesafe/jev-lts")
		}
	})

	t.Run("a pipeline with no scorer model reports \"\"", func(t *testing.T) {
		// Offline and stale runs resolve no backend at all, so there is no
		// model in force — and a pipeline built straight from a scorer is the
		// same story. Reporting the registry default here would make the
		// footer claim an id that can never be sent.
		if got := NewOfflinePipeline(PipelineOptions{}).Status().Model; got != "" {
			t.Errorf("offline Model = %q, want \"\" (the scripted scorer has no model id)", got)
		}
		if got := NewStalePipeline(PipelineOptions{}).Status().Model; got != "" {
			t.Errorf("stale Model = %q, want \"\" (judge-free mode has no model id)", got)
		}
		if got := newPipelineWithScorer(ScriptedScorer{}, nil, 0).Status().Model; got != "" {
			t.Errorf("Model = %q for a pipeline built straight from a scorer, want \"\"", got)
		}
	})
}

// TestPipelineStatus_DisableAuthPoisonsSnapshot pins the auth-poison half of
// the surface — the state the whole feature exists to make visible after its
// one-shot toast expires — including the rule that only the TRANSITION is
// published.
func TestPipelineStatus_DisableAuthPoisonsSnapshot(t *testing.T) {
	p := quietPipeline(t)
	sink := &statusSink{}
	p.SetStatusSink(sink.fn)

	p.DisableAuth("boom")

	st := p.Status()
	if !st.AuthDisabled {
		t.Error("AuthDisabled = false after DisableAuth, want true (scoring is off for the session)")
	}
	if st.AuthReason != "boom" {
		t.Errorf("AuthReason = %q, want the reason passed to DisableAuth", st.AuthReason)
	}
	// The push carried the poisoned snapshot, not a pre-call one.
	if sink.calls() != 1 {
		t.Fatalf("sink received %d snapshots, want exactly 1", sink.calls())
	}
	pushed := sink.last(t)
	if !pushed.AuthDisabled || pushed.AuthReason != "boom" {
		t.Errorf("pushed snapshot = (AuthDisabled=%v, AuthReason=%q), want the poison it announces",
			pushed.AuthDisabled, pushed.AuthReason)
	}
	if pushed != st {
		t.Errorf("pushed snapshot %+v differs from Status() %+v", pushed, st)
	}

	// KNOWN BEHAVIOUR TO PIN: a SECOND DisableAuth emits NOTHING. The poison
	// is one-shot (no second warning, no second push) because a bad key will
	// not heal and every later tool call would otherwise re-announce it; the
	// state itself stays exactly as poisoned, and the first reason stands.
	p.DisableAuth("boom again")
	if got := sink.calls(); got != 1 {
		t.Errorf("sink received %d snapshots after a second DisableAuth, want 1 (only the transition fires)", got)
	}
	st2 := p.Status()
	if !st2.AuthDisabled || st2.AuthReason != "boom" {
		t.Errorf("snapshot after the second DisableAuth = (%v, %q), want (true, \"boom\") — the first reason stands",
			st2.AuthDisabled, st2.AuthReason)
	}
}

// TestPipelineStatus_SinkMayReenterPipeline is the load-bearing concurrency
// test: the real sink (cmd/late/main.go's TUI push) calls back into
// p.Status() — and may even remove itself — from inside the callback. That is
// only safe because publishStatus builds the snapshot first, copies statusFn
// under statusMu, and invokes it with NO lock held. If any emission site ever
// calls a sink while holding statusMu/authMu/relocMu, this deadlocks.
//
// Every case runs the emitting call on its own goroutine behind a done
// channel, so a regression FAILS the test in ~2s instead of hanging CI (a
// deadlock inside a test goroutine would otherwise wait for the 10-minute
// package timeout under -race).
func TestPipelineStatus_SinkMayReenterPipeline(t *testing.T) {
	// reentrant drives emit and asserts it completes while the sink re-enters
	// the pipeline.
	reentrant := func(t *testing.T, name string, emit func(p *Pipeline)) {
		t.Helper()
		p := quietPipeline(t)
		var mu sync.Mutex
		var snapshots []PipelineStatus
		var inner []PipelineStatus
		p.SetStatusSink(func(st PipelineStatus) {
			// Re-enter through the public accessors, exactly as main.go's
			// sink does (it reads Status and hands a message to the UI).
			got := p.Status()
			// …and mutate the sink from inside the callback: SetStatusSink
			// takes statusMu, so this self-deadlocks if the emitter holds it.
			p.SetStatusSink(nil)
			mu.Lock()
			snapshots = append(snapshots, st)
			inner = append(inner, got)
			mu.Unlock()
		})

		done := make(chan struct{})
		go func() {
			emit(p)
			close(done)
		}()

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s deadlocked: the status sink was invoked while a pipeline lock was held", name)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(snapshots) != 1 {
			t.Fatalf("%s: sink received %d snapshots, want exactly 1", name, len(snapshots))
		}
		// The reentrant Status() call saw the same state the push carries —
		// proof the emitter released its locks before calling out, and that
		// the snapshot describes the post-transition state.
		if inner[0] != snapshots[0] {
			t.Errorf("%s: pushed %+v but the sink's own Status() read %+v", name, snapshots[0], inner[0])
		}
	}

	t.Run("DisableAuth", func(t *testing.T) {
		reentrant(t, "DisableAuth", func(p *Pipeline) { p.DisableAuth("x") })
	})
	t.Run("EnableRelocation", func(t *testing.T) {
		// relocMu is the interesting one here: Status() takes it, and
		// EnableRelocation must have unlocked it before publishing.
		reentrant(t, "EnableRelocation", func(p *Pipeline) { p.EnableRelocation(NewStore(), 0.42) })
	})
	t.Run("ApplyGateConfig", func(t *testing.T) {
		reentrant(t, "ApplyGateConfig", func(p *Pipeline) {
			p.ApplyGateConfig(GateConfig{KeepThreshold: 0.5, MinGateTokens: 0, MaxElideFraction: 1})
		})
	})

	// Removing the sink from inside the callback really takes: the next
	// transition (a poison, say) must find no sink and still complete.
	t.Run("sink removed from inside the callback stops receiving", func(t *testing.T) {
		p := quietPipeline(t)
		var mu sync.Mutex
		var calls int
		p.SetStatusSink(func(PipelineStatus) {
			mu.Lock()
			calls++
			mu.Unlock()
			p.SetStatusSink(nil)
		})

		done := make(chan struct{})
		go func() {
			p.EnableRelocation(NewStore(), 0.3)
			p.DisableAuth("after removal")
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("removing the sink from inside its own callback deadlocked")
		}

		mu.Lock()
		defer mu.Unlock()
		if calls != 1 {
			t.Errorf("sink fired %d times, want 1 (the callback removed itself)", calls)
		}
		// Both transitions still landed in the state, sink or no sink.
		st := p.Status()
		if !st.RelocationArmed || st.Threshold != 0.3 || !st.AuthDisabled {
			t.Errorf("snapshot after the self-removal = %+v, want the armed+poisoned state", st)
		}
	})
}

// TestPipelineStatus_SinkFiresOnTransitionsWithNewState pins the two state
// changes a status indicator exists to show — arming relocation, and applying
// a gate — and that the snapshot each carries describes the NEW state. A push
// of the pre-call state would leave a bar showing "shadow" for the rest of a
// session that just went enabled.
func TestPipelineStatus_SinkFiresOnTransitionsWithNewState(t *testing.T) {
	t.Run("EnableRelocation pushes the armed state", func(t *testing.T) {
		shadow, err := NewShadowLogAt(filepath.Join(t.TempDir(), "shadow.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		p := NewOfflinePipeline(PipelineOptions{Shadow: shadow})
		sink := &statusSink{}
		p.SetStatusSink(sink.fn)
		// Pre-condition for the whole point of this test: the state the push
		// must NOT carry is this one.
		before := p.Status()
		if before.RelocationArmed {
			t.Fatal("pre-condition broken: pipeline already armed")
		}

		p.EnableRelocation(NewStore(), 0.42)

		if sink.calls() != 1 {
			t.Fatalf("sink received %d snapshots after EnableRelocation, want 1", sink.calls())
		}
		pushed := sink.last(t)
		if !pushed.RelocationArmed || pushed.Threshold != 0.42 {
			t.Errorf("pushed snapshot = (armed=%v, threshold=%v), want (true, 0.42) — the NEW state",
				pushed.RelocationArmed, pushed.Threshold)
		}
		if pushed == before {
			t.Error("pushed snapshot is the pre-call snapshot")
		}
		if pushed != p.Status() {
			t.Errorf("pushed %+v differs from Status() %+v", pushed, p.Status())
		}
		// Identity fields ride along on every push.
		if pushed.Backend != OfflineBackendName || pushed.ShadowPath != shadow.Path() {
			t.Errorf("pushed snapshot lost its identity: backend=%q shadow=%q", pushed.Backend, pushed.ShadowPath)
		}
	})

	t.Run("ApplyGateConfig pushes the new floor", func(t *testing.T) {
		p := NewOfflinePipeline(PipelineOptions{})
		p.EnableRelocation(NewStore(), 0.2) // armed BEFORE the sink exists: its push is lost by design
		sink := &statusSink{}
		p.SetStatusSink(sink.fn)
		if sink.calls() != 0 {
			t.Fatalf("sink received %d snapshots on install, want 0", sink.calls())
		}

		p.ApplyGateConfig(GateConfig{KeepThreshold: 0.6, MinGateTokens: 0, MaxElideFraction: 1})

		if sink.calls() != 1 {
			t.Fatalf("sink received %d snapshots after ApplyGateConfig, want 1", sink.calls())
		}
		pushed := sink.last(t)
		if pushed.Threshold != 0.6 {
			t.Errorf("pushed Threshold = %v, want the gate's 0.6 (whichever of EnableRelocation/ApplyGateConfig ran last wins)",
				pushed.Threshold)
		}
		if !pushed.RelocationArmed {
			t.Error("pushed RelocationArmed = false, want the armed store to survive a gate apply")
		}
		if pushed != p.Status() {
			t.Errorf("pushed %+v differs from Status() %+v", pushed, p.Status())
		}
	})

	t.Run("a gate apply in pure shadow mode still pushes", func(t *testing.T) {
		// main.go applies the gate in BOTH modes (before the enabled branch),
		// so a shadow session's very first status push is this one — with no
		// store armed and, when the config carries no keep threshold, with
		// the floor still 0.
		p := NewOfflinePipeline(PipelineOptions{})
		sink := &statusSink{}
		p.SetStatusSink(sink.fn)

		p.ApplyGateConfig(GateConfig{MinGateTokens: 0, MaxElideFraction: 1})

		if sink.calls() != 1 {
			t.Fatalf("sink received %d snapshots, want 1 (every gate apply publishes)", sink.calls())
		}
		pushed := sink.last(t)
		if pushed.RelocationArmed {
			t.Error("a gate apply must not arm relocation, want RelocationArmed false")
		}
		if pushed.Threshold != 0 {
			t.Errorf("pushed Threshold = %v, want 0 — KeepThreshold 0 means \"unset\", leaving the (never-armed) floor alone",
				pushed.Threshold)
		}
	})

	t.Run("an unrelated transition does not re-emit auth", func(t *testing.T) {
		// Poison first, then arm: arming's push must carry the poison (state,
		// not events), while the poison itself emits only once.
		p := quietPipeline(t)
		sink := &statusSink{}
		p.SetStatusSink(sink.fn)
		p.DisableAuth("boom")
		p.EnableRelocation(NewStore(), 0.4)

		if sink.calls() != 2 {
			t.Fatalf("sink received %d snapshots, want 2 (one per transition)", sink.calls())
		}
		pushed := sink.last(t)
		if !pushed.AuthDisabled || pushed.AuthReason != "boom" {
			t.Errorf("arming snapshot = (%v, %q), want it to still carry the poison", pushed.AuthDisabled, pushed.AuthReason)
		}
		if !pushed.RelocationArmed || pushed.Threshold != 0.4 {
			t.Errorf("arming snapshot = %+v, want armed/0.4", pushed)
		}
	})
}

// TestPipelineStatus_InstallingSinkDoesNotEmit pins the wiring contract that
// makes the startup-probe poison survivable: SetStatusSink is inert, so the
// caller MUST push Status() itself right after wiring (that is exactly what
// cmd/late/main.go does). If installing ever emitted, that explicit push
// would become a double push — harmless but duplicated — and today's
// guarantee that a pre-wiring transition is reported would silently move to
// "whatever the sink happened to miss".
func TestPipelineStatus_InstallingSinkDoesNotEmit(t *testing.T) {
	p := quietPipeline(t)

	// A transition that happens BEFORE any sink exists: the Step 16 startup
	// probe's shape. Nothing can be delivered to a sink that isn't there yet.
	p.DisableAuth("poisoned before the sink existed")

	emissions := 0
	p.SetStatusSink(func(PipelineStatus) { emissions++ })
	if emissions != 0 {
		t.Errorf("installing a sink emitted %d snapshots, want 0 (installing is inert)", emissions)
	}
	// Replacing a sink is inert too, and removing it is inert too.
	p.SetStatusSink(func(PipelineStatus) { emissions += 100 })
	if emissions != 0 {
		t.Errorf("replacing a sink emitted %d, want 0", emissions)
	}
	p.SetStatusSink(nil)
	if emissions != 0 {
		t.Errorf("removing a sink emitted %d, want 0", emissions)
	}
	// No sink was installed while the poison landed, so nothing was missed by
	// accident — but the state is fully recoverable, which is why main.go's
	// explicit post-wire Status() push closes the gap instead of relying on
	// the sink.
	if st := p.Status(); !st.AuthDisabled || st.AuthReason != "poisoned before the sink existed" {
		t.Errorf("Status() after a pre-wiring poison = (%v, %q), want the poison still reported",
			st.AuthDisabled, st.AuthReason)
	}
	// And once a sink does exist, the NEXT transition is delivered — proving
	// the zero counts above came from the install being inert, not from the
	// sink never working.
	p.EnableRelocation(NewStore(), 0.25)
	if emissions != 0 {
		t.Errorf("emissions after SetStatusSink(nil) = %d, want 0 (the removed sink must not fire)", emissions)
	}
	installed := &statusSink{}
	p.SetStatusSink(installed.fn)
	p.ApplyGateConfig(GateConfig{KeepThreshold: 0.55, MinGateTokens: 0, MaxElideFraction: 1})
	if installed.calls() != 1 {
		t.Fatalf("freshly installed sink received %d snapshots after a transition, want 1", installed.calls())
	}
	if pushed := installed.last(t); pushed.Threshold != 0.55 || !pushed.RelocationArmed || !pushed.AuthDisabled {
		t.Errorf("pushed snapshot = %+v, want the full current state (gate floor, armed, poisoned)", pushed)
	}
}

// TestPipelineAdmissionSink verifies tool-result admission events: nil-safe,
// silent in shadow mode, firing lock-free on armed relocation, and reporting
// tripwire vetoes.
func TestPipelineAdmissionSink(t *testing.T) {
	var nilP *Pipeline
	nilP.SetAdmissionSink(func(AdmissionEvent) { t.Error("nil pipeline fired admission sink") })

	sample := strings.Join([]string{
		strings.Repeat("alpha ", 90),
		strings.Repeat("beta ", 90),
		strings.Repeat("gamma ", 90),
	}, "\n\n")

	t.Run("shadow mode does not fire admission sink", func(t *testing.T) {
		p := quietPipeline(t)
		p.ApplyGateConfig(GateConfig{KeepThreshold: 1.0, MinGateTokens: 0, MaxElideFraction: 1.0, ProtectedKinds: map[SegmentKind]float64{}})
		fired := 0
		p.SetAdmissionSink(func(AdmissionEvent) { fired++ })
		if _, err := p.CompactToolOutput(context.Background(), "bash", sample); err != nil {
			t.Fatalf("CompactToolOutput: %v", err)
		}
		if fired != 0 {
			t.Fatalf("shadow mode fired admission sink %d times, want 0", fired)
		}
	})

	t.Run("armed relocation emits savings and allows reentrant Status", func(t *testing.T) {
		p := quietPipeline(t)
		store := NewStore()
		p.EnableRelocation(store, 1.0)
		p.ApplyGateConfig(GateConfig{KeepThreshold: 1.0, MinGateTokens: 0, MaxElideFraction: 1.0, ProtectedKinds: map[SegmentKind]float64{}})

		var got []AdmissionEvent
		p.SetAdmissionSink(func(ev AdmissionEvent) {
			_ = p.Status() // must not deadlock on any pipeline mutex
			got = append(got, ev)
		})
		res, err := p.CompactToolOutput(context.Background(), "bash", sample)
		if err != nil {
			t.Fatalf("CompactToolOutput: %v", err)
		}
		if len(res.Elided) == 0 {
			t.Fatal("expected segments to be elided at threshold 1.0")
		}
		if len(got) != 1 {
			t.Fatalf("got %d admission events, want 1", len(got))
		}
		ev := got[0]
		if ev.ToolName != "bash" || ev.TokensSaved <= 0 || ev.SegmentsElided <= 0 || ev.StoreSize != store.Len() || ev.Tripwire {
			t.Fatalf("unexpected admission event: %+v (store.Len=%d)", ev, store.Len())
		}
	})

	t.Run("tripwire veto emits tripwire admission event", func(t *testing.T) {
		p := quietPipeline(t)
		store := NewStore()
		p.EnableRelocation(store, 1.0)
		p.ApplyGateConfig(GateConfig{KeepThreshold: 1.0, MinGateTokens: 0, MaxElideFraction: 0.01, ProtectedKinds: map[SegmentKind]float64{}})

		var got []AdmissionEvent
		p.SetAdmissionSink(func(ev AdmissionEvent) { got = append(got, ev) })
		res, err := p.CompactToolOutput(context.Background(), "bash", sample)
		if err != nil {
			t.Fatalf("CompactToolOutput: %v", err)
		}
		if res.Tripwire == "" {
			t.Fatal("expected max_elide_fraction tripwire")
		}
		if len(got) != 1 || !got[0].Tripwire || got[0].TokensSaved != 0 || got[0].SegmentsElided != 0 {
			t.Fatalf("unexpected tripwire admission events: %+v", got)
		}
	})
}
