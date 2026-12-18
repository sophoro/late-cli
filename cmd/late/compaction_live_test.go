package main

// The permanent suite for the live compaction holder (compaction_live.go) and
// its save-and-hot-apply half (compaction_live_tui.go). Three blocks, in the
// order of the risk they carry:
//
//   A. the holder's own contract — a snapshot a walk may hold while an edit
//      lands, nil receivers, and the lock under -race. This is the thing that
//      replaced the shared *GateConfig a history walk used to read unguarded.
//   B. the ANTI-DRIFT guards, written in the source-grep style of
//      TestResolveCompactionKnobsFromMatchesMain because the property is about
//      the shape of main.go, which `go test` never runs: ONE gate builder, and
//      the resolvers' own words reused rather than re-typed.
//   C. commit()'s refusal matrix, each rule proven twice — the message AND the
//      untouched temp tree — reusing planWriteFixture, which is the same
//      "a refusal must leave the disk alone" fixture applySetupPlan uses.
//   D. commit()'s write half, against an isolated HOME (configSandbox), because
//      a save reaches the real filesystem: the destination, its backup, its
//      mode, and the two probes it runs.
//
// WHY THE ENVIRONMENTS ARE VALUES, NOT DETECTIONS (and see HANDOFF "Facts worth
// not re-deriving"): the suite runs as ROOT, so a chmod-based "unwritable"
// fixture never fails and would quietly exercise the durable path instead of the
// refusal. Every durability answer here is handed in as a constructed
// configenv.Environment, the way compaction_plan_test.go's
// environment(durability, projectWritable) helper does. Only the tests that
// really write (block D) need a filesystem under HOME, and they get it from
// configSandbox — which also pins the launcher's forwarded variables empty.
//
// WHAT THE SUIT FOUND, and how each is recorded (none is silently inverted):
//
//   - FIXED, in compaction_live.go / main.go: the Environment and the Config are
//     construction arguments now. They used to arrive through attach(), which
//     only runs when a pipeline was built, so a mode-off run saved with a zero
//     Environment and was told "no config directory or workspace could be
//     resolved" — about a directory main() had measured and loaded long before.
//     TestCommitSavesOnAnUnwiredHolderThatWasGivenEnvAndConfig is that guard.
//   - FIXED, in compaction_live_tui.go: the "saving drops keys late does not
//     know" advisory probed the config file AFTER SaveConfigTo had re-marshalled
//     it, so on a user-layer save it could only ever answer "nothing was
//     dropped" — the warning was unreachable on the one save it exists for.
//     The probe now runs before the backup/write. TestCommitWarnsAboutKeysASaveDrops
//     is its regression guard: it fails against the old ordering.
//   - FIXED, in compaction_live_tui.go / internal/tui: commit() no longer writes
//     the SHARED *appconfig.Config from its own command goroutine. It writes the
//     file there and returns the in-memory mutation as Outcome.CommitLive, which
//     internal/tui's finishCompactionCommit runs on Update — the Config's one
//     writer, where the theme/infobar/timestamps whole-struct saves and the model
//     picker's whole-struct copy live. TestCommitDefersTheLiveConfigMutationToUpdate
//     pins both sides of that handoff; the tests that used to read the live Config
//     straight after commit() now invoke out.CommitLive(), which is what Update does.
//   - PINNED AS BEHAVIOUR (TestCommitOnAFirstInstallWritesTheResolvedDefaults):
//     an untouched draft on a machine with no config.json writes seven defaulted
//     keys rather than reporting "no changes … no file, directory or backup was
//     created", because the diff is staged-config against the live document and
//     draft() carries RESOLVED values while a missing file decodes to zeros. The
//     advisory's promise and this behaviour are two different stories.
//   - PINNED AS BEHAVIOUR (TestCommitRefusesEnabledModeWhenUnwired): refusal 2's
//     "enabled would relocate nothing" wording is unreachable from the editor,
//     because a CHANGES-to-enabled draft always trips refusal 1 first (mode is
//     itself a pipeline row). It is reachable only from a holder already claiming
//     enabled with no pipeline — a state main.go's fallback prevents.
//   - BY DESIGN, asserted so: Outcome.Refused and Outcome.Applied are
//     simultaneously set on the save-refused-but-applied path (the hot-apply half
//     really happened), so the renderer must print both.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"late/internal/common"
	"late/internal/compaction"
	appconfig "late/internal/config"
	"late/internal/configenv"
	"late/internal/session"
	"late/internal/tui"
)

// liveSeedJSON is a destination file that declares EVERY key a draft edits,
// each holding the value the resolvers would answer for it. Two things make it
// the right fixture for the write half:
//
//   - an UNTOUCHED draft of a config built from it diffs to nothing, so "no
//     changes" is proven to be a real answer rather than an artifact of an
//     empty holder comparing zeros with zeros; and
//   - it carries two keys the editor does not show (theme, context-size-tokens),
//     which is what makes "the save wrote only the drafted keys" a claim that
//     can fail.
const liveSeedJSON = `{
  "theme": "gruvbox",
  "context-size-tokens": 131072,
  "compaction-mode": "shadow",
  "compaction-threshold": 0.42,
  "compaction-thresholds": {"tool:read": 0.2},
  "compaction-gate-on": "keep",
  "compaction-max-elide-percent": 60,
  "compaction-protected-floor": 8,
  "compaction-injection-threshold-percent": 75,
  "compaction-profile": true,
  "compaction-quarantine-rejected": false,
  "compaction-protected-roles": ["change_site", "evidence"],
  "jev-autocompact": true,
  "jev-autocompact-percent": 90,
  "compaction-handoff-percent": 80
}`

// --- A. holder semantics ----------------------------------------------------

// TestLiveCompactionSnapshotOwnsItsData is the whole reason liveCompaction
// replaced the shared *GateConfig: a history walk holds one snapshot for its
// entire run while a live edit may replace the holder's gate mid-walk, so the
// snapshot must share no byte of storage with what the holder stores — and the
// holder must own what it was given, or a caller that reuses its own map would
// edit a running process by accident.
//
// Both directions are checked, and nil-ness is checked with them:
// a copy that minted an empty map out of a nil ProtectedKinds would change the
// meaning of the config it copied ("the reference defaults" becomes "protect
// nothing").
func TestLiveCompactionSnapshotOwnsItsData(t *testing.T) {
	thresholds := map[string]float64{"tool:read": 0.2}
	roles := []string{"change_site", "evidence"}
	kinds := map[compaction.SegmentKind]float64{compaction.KindStacktrace: 0.08}

	gate := compaction.GateConfig{
		KeepThreshold:    0.42,
		MaxElideFraction: 0.6,
		ProtectedKinds:   kinds,
		ProtectedRoles:   roles,
		Thresholds:       thresholds,
	}
	l := &liveCompaction{}
	l.set(appconfig.CompactionModeShadow, 0.42, gate, false)

	// Direction 1: the caller's own collections are not the holder's. Mutating
	// what was handed to set() must not reach the applied gate.
	thresholds["tool:read"] = 0.99
	roles[0] = "noise"
	kinds[compaction.KindStacktrace] = 0.99

	s := l.snapshot()
	if got := s.gate.Thresholds["tool:read"]; got != 0.2 {
		t.Errorf("Thresholds = %v, want the untouched 0.2: set() stored the caller's own map", got)
	}
	if got := s.gate.ProtectedRoles; len(got) != 2 || got[0] != "change_site" {
		t.Errorf("ProtectedRoles = %v, want [change_site evidence]: set() stored the caller's own slice", got)
	}
	if got := s.gate.ProtectedKinds[compaction.KindStacktrace]; got != 0.08 {
		t.Errorf("ProtectedKinds[stacktrace] = %v, want the untouched 0.08", got)
	}

	// Direction 2: mutating the snapshot must not reach the holder, and must not
	// reach the NEXT snapshot either — that second read is the one a walk that
	// started before the edit would take.
	s.gate.Thresholds["tool:read"] = 0.11
	s.gate.Thresholds["minted"] = 0.5
	s.gate.ProtectedRoles[1] = "mutated"
	s.gate.ProtectedKinds[compaction.KindStacktrace] = 0.55

	next := l.snapshot()
	if got := next.gate.Thresholds["tool:read"]; got != 0.2 {
		t.Errorf("a second snapshot saw an edit made to the first one: tool:read = %v", got)
	}
	if _, ok := next.gate.Thresholds["minted"]; ok {
		t.Error(`a key added to one snapshot appeared in the holder's gate`)
	}
	if got := next.gate.ProtectedRoles; got[1] != "evidence" {
		t.Errorf("ProtectedRoles[1] = %q, want evidence: a snapshot's slice is the holder's own", got[1])
	}
	if got := next.gate.ProtectedKinds[compaction.KindStacktrace]; got != 0.08 {
		t.Errorf("ProtectedKinds[stacktrace] = %v, want 0.08: a snapshot's map is the holder's own", got)
	}

	// The two maps handed to two different walks must not be one map either.
	if &s.gate == &next.gate {
		t.Error("two snapshots returned the same GateConfig value")
	}
	s.gate.Thresholds["tool:read"] = 0.3
	if got := next.gate.Thresholds["tool:read"]; got != 0.2 {
		t.Errorf("two walks shared one Thresholds map: tool:read = %v", got)
	}

	// nil-ness is preserved, in both directions, because it is the value. A
	// holder with no overrides must not snapshot into empty collections, or
	// "no overrides recorded" turns into "the key was written as {}".
	nilGate := (&liveCompaction{}).snapshot()
	if nilGate.gate.Thresholds != nil || nilGate.gate.ProtectedRoles != nil {
		t.Errorf("a holder with no overrides snapshotted %v/%v, want nil/nil (an empty collection means \"no overrides, and I wrote the key\")",
			nilGate.gate.Thresholds, nilGate.gate.ProtectedRoles)
	}
	l2 := &liveCompaction{}
	l2.set(appconfig.CompactionModeShadow, 0.35, compaction.GateConfig{
		// An EMPTY map is a different instruction from nil, and a copy that
		// normalised it away would re-arm the reference protected floors.
		ProtectedKinds: map[compaction.SegmentKind]float64{},
	}, false)
	if got := l2.snapshot().gate.ProtectedKinds; got == nil || len(got) != 0 {
		t.Errorf("ProtectedKinds = %#v, want an empty non-nil map (\"protect nothing\")", got)
	}
}

// TestLiveCompactionKnobStateOwnsItsData is the same rule on the other
// accessor: draft() keeps what knobState() returns and edits it freely, so a
// discard must not be able to reach the holder's carrier — and, since
// applyStartupKnobs copies main.go's locals IN, main.go's own locals must not
// be able to reach it either.
func TestLiveCompactionKnobStateOwnsItsData(t *testing.T) {
	thresholds := map[string]float64{"tool:read": 0.2}
	roles := []string{"change_site"}
	l := &liveCompaction{}
	l.applyStartupKnobs(startupCompactionKnobs{
		gateOn:         "keep",
		protectedRoles: roles,
		thresholds:     thresholds,
		maxElide:       60,
		protectedFloor: 8,
	})

	// The overlay's own collections were copied in: editing them afterwards (a
	// local main.go could still reach) must not move the holder.
	thresholds["tool:read"] = 0.99
	roles[0] = "noise"

	r := l.knobState()
	if got := r.thresholds["tool:read"]; got != 0.2 {
		t.Errorf("knobState().thresholds = %v, want the untouched 0.2", got)
	}
	if got := r.protectedRoles; len(got) != 1 || got[0] != "change_site" {
		t.Errorf("knobState().protectedRoles = %v, want [change_site]", got)
	}
	// applyStartupKnobs is documented to refresh the APPLIED gate from the
	// overlay; without that refresh a walk would read the pre-overlay gate while
	// the pipeline enforced the overlaid one — two gates in one process.
	if got := l.snapshot().gate.Thresholds["tool:read"]; got != 0.2 {
		t.Errorf("the applied gate never saw the startup overlay: tool:read = %v", got)
	}
	if got := l.snapshot().gate.MaxElideFraction; got != 0.6 {
		t.Errorf("the applied gate's MaxElideFraction = %v, want 0.6 from the overlay", got)
	}

	// And out: mutating what knobState returned must not reach the holder or the
	// next read.
	r.thresholds["tool:read"] = 0.11
	r.protectedRoles[0] = "mutated"
	again := l.knobState()
	if got := again.thresholds["tool:read"]; got != 0.2 {
		t.Errorf("a second knobState saw an edit made to the first: tool:read = %v", got)
	}
	if got := again.protectedRoles; got[0] != "change_site" {
		t.Errorf("protectedRoles[0] = %q, want change_site", got[0])
	}
}

// TestLiveCompactionNilReceiver pins that the unwired run has answers rather
// than a panic: the editor is reachable in a process that built no holder, and
// a history walk or an admission pass may legitimately reach a run where
// compaction was never wired. shadow=true is the safe answer (report-only,
// nothing to apply), retrieval=false is the honest one, and the two mutating
// entry points refuse.
func TestLiveCompactionNilReceiver(t *testing.T) {
	var l *liveCompaction

	s := l.snapshot()
	if !s.shadow {
		t.Error("a nil holder's snapshot must report shadow=true (report-only, nothing wired to apply to)")
	}
	if s.mode != "" || s.threshold != 0 {
		t.Errorf("a nil holder's snapshot = %+v, want the zero state apart from shadow", s)
	}
	if s.gate.Thresholds != nil || s.gate.ProtectedKinds != nil || s.gate.ProtectedRoles != nil {
		t.Errorf("a nil holder's gate carries collections: %+v", s.gate)
	}
	if !reflect.DeepEqual(l.knobState(), resolvedCompactionKnobs{}) {
		t.Errorf("a nil holder's knobState() = %+v, want the zero snapshot", l.knobState())
	}
	if l.retrievalEnabled() {
		t.Error("a nil holder must report retrieval off: an unwired process retrieves nothing")
	}
	if l.wired() {
		t.Error("a nil holder is unwired by definition")
	}

	// draft() is the accessor a screen is opened with, so opening it must never
	// be the thing that panics; it answers with blanks and lets commit refuse.
	d := l.draft()
	if d.Mode != "" || d.Backend != "" {
		t.Errorf("a nil holder's draft() = %+v, want the blanks an unwired run has", d)
	}
	// Layer is the ONE field draft() defaults for a wired run (the write-to row
	// picks the loaded file), and the nil path returns before that default: an
	// editor opened on a run with no holder shows no destination at all, which is
	// exactly what commit() then refuses over.
	if d.Layer != "" {
		t.Errorf("a nil holder's draft().Layer = %q, want the empty string: there is no destination to name", d.Layer)
	}

	for _, persist := range []bool{false, true} {
		out := l.commit(d, persist)
		if out.Refused != commitRefusalNoHolder {
			t.Errorf("commit(persist=%v).Refused = %q, want %q", persist, out.Refused, commitRefusalNoHolder)
		}
		if out.Applied || out.Saved {
			t.Errorf("commit(persist=%v) claims it did something: %+v", persist, out)
		}
	}
}

// TestLiveCompactionRace is the regression the holder exists to be: the applied
// state is read from the TUI's Update goroutine (draft(), as the editor opens),
// from the history walk and from the executor's guard, and written by a live
// edit — commit(), which runs on its own command goroutine, not on Update.
// `set()` is the writer; the readers are the three accessors the runtime calls.
// Run under -race.
//
// The start is deterministic on purpose: a bare `go` per worker would let most
// iterations run un-contended and report a clean race for a holder that has
// none. Every worker parks on `ready` and waits for `start`, so the first
// iteration of every goroutine is already racing when the test begins.
func TestLiveCompactionRace(t *testing.T) {
	const (
		writers = 4
		readers = 6
		iters   = 200
	)

	l := newTestLive(appconfig.CompactionModeShadow, 0.35, nil)

	var ready, done sync.WaitGroup
	start := make(chan struct{})
	done.Add(writers + readers)

	ready.Add(writers)
	for w := 0; w < writers; w++ {
		go func(w int) {
			defer done.Done()
			ready.Done()
			<-start
			for i := 0; i < iters; i++ {
				mode := appconfig.CompactionModeShadow
				if (w+i)%3 == 0 {
					mode = appconfig.CompactionModeEnabled
				}
				gate := compaction.GateConfig{
					KeepThreshold:    float64(i%50) / 100,
					Thresholds:       map[string]float64{fmt.Sprintf("tool:t%d", w): float64(i%10) / 100},
					ProtectedRoles:   []string{"change_site", fmt.Sprintf("evidence%d", i)},
					ProtectedKinds:   map[compaction.SegmentKind]float64{compaction.KindDiff: float64(i%7) / 100},
					MaxElideFraction: 0.7,
				}
				l.set(mode, float64(i%100)/100, gate, i%2 == 0)
			}
		}(w)
	}

	readersEach := readers / 3
	ready.Add(readers)
	for kind := 0; kind < 3; kind++ {
		for r := 0; r < readersEach; r++ {
			go func(kind, r int) {
				defer done.Done()
				ready.Done()
				<-start
				for i := 0; i < iters; i++ {
					switch kind {
					case 0:
						s := l.snapshot()
						// shadow is DERIVED from mode, so a torn read would show
						// up here as well as under the race detector.
						if s.shadow == (s.mode == appconfig.CompactionModeEnabled) {
							t.Errorf("snapshot() derived shadow=%v from mode=%q", s.shadow, s.mode)
							return
						}
					case 1:
						k := l.knobState()
						for range k.thresholds {
						}
						for range k.protectedRoles {
						}
					default:
						_ = l.retrievalEnabled()
					}
				}
			}(kind, r)
		}
	}

	ready.Wait() // every worker is parked on start
	close(start)
	done.Wait()

	// And the holder is still a coherent state after the storm — the writers
	// left it wherever they left it, but shadow must still be mode != enabled and
	// the collections must still be the ones some set() stored, never a mix of
	// two calls' fields.
	final := l.snapshot()
	if final.shadow == (final.mode == appconfig.CompactionModeEnabled) {
		t.Errorf("after the storm, snapshot() derived shadow=%v from mode=%q", final.shadow, final.mode)
	}
	if len(final.gate.Thresholds) != 1 {
		t.Errorf("the final gate carries %d threshold keys, want the 1 each set() writes: %v", len(final.gate.Thresholds), final.gate.Thresholds)
	}
}

// --- B. anti-drift ----------------------------------------------------------

// TestGateAssemblyLivesOnlyInTheBuilder is the drift guard for the gate. Before
// compactionGateFrom, main.go assembled the GateConfig inline inside its
// pipeline block and the live-apply path assembled another one; the two drifted
// the moment either side grew a field, and the failure was a live edit that
// applied a gate startup would never have applied. So the property worth
// pinning is not "the fields match today" (the next test does that) but "there
// is exactly one place in the package that writes those fields".
func TestGateAssemblyLivesOnlyInTheBuilder(t *testing.T) {
	src := mustReadFile(t, "main.go")

	// Every field of compaction.GateConfig, spelled as an assignment target. A
	// tenth field added to GateConfig belongs on this list: the point is that no
	// caller may set one.
	for _, field := range []string{
		"gate.KeepThreshold",
		"gate.MaxElideFraction",
		"gate.ProtectedKinds",
		"gate.Profile",
		"gate.InjectionThreshold",
		"gate.QuarantineRejected",
		"gate.GateOn",
		"gate.ProtectedRoles",
		"gate.Thresholds",
	} {
		if n := strings.Count(src, field); n != 0 {
			t.Errorf("main.go assigns %s %d time(s); the GateConfig may be assembled in compactionGateFrom (compaction_live.go) and nowhere else, or startup and the live path fork into two gate builders", field, n)
		}
	}

	// The corollary: the one builder is actually called by BOTH paths, so
	// deleting either call site is a build failure rather than a silent return
	// to hand-built gates.
	if n := strings.Count(src, "compactionGateFrom("); n < 1 {
		t.Error("main.go must build its startup gate with compactionGateFrom(live.knobState())")
	}
	tuiSrc := mustReadFile(t, "compaction_live_tui.go")
	if n := strings.Count(tuiSrc, "compactionGateFrom("); n < 1 {
		t.Error("commit() must build its gate with compactionGateFrom(r); that call is the other half of one-builder")
	}
	if n := strings.Count(src, "compactionGateFrom(") + strings.Count(tuiSrc, "compactionGateFrom("); n < 2 {
		t.Errorf("compactionGateFrom( appears %d time(s) across startup and commit, want at least 2", n)
	}

	// And the same claim measured the way it is stated: ONE builder with at
	// least two CALLERS somewhere in package main. The per-file counts above pin
	// which callers, this pins how many, so a third path that forgot the builder
	// (or a deleted call site) is a failure rather than a smaller sum.
	if calls := packageGateBuilderCallSites(t); calls < 2 {
		t.Errorf("package main calls compactionGateFrom %d time(s), want at least 2 — startup and commit() are the two paths one builder exists to serve", calls)
	}

	// main.go's pipeline block must reach no gate default of its own: reading
	// DefaultGateConfig() there would mean main.go knows a default the holder
	// does not, which is the same drift with a different spelling.
	block := mustPipelineBlock(t, src)
	if n := strings.Count(block, "DefaultGateConfig"); n != 0 {
		t.Errorf("the pipeline block reads DefaultGateConfig() %d time(s); the defaults belong to compactionGateFrom", n)
	}
	if n := strings.Count(block, "compaction.GateConfig{"); n != 0 {
		t.Errorf("the pipeline block builds a compaction.GateConfig literal %d time(s)", n)
	}
}

// packageGateBuilderCallSites counts the call sites of compactionGateFrom across
// every non-test source file of this package. The needle ends in `(`, so prose
// mentions ("… one carrier (compactionGateFrom) rather than …") do not count;
// the declaration does, and is subtracted, which leaves CALLERS — and "one
// builder, at least two callers" is the property. A sum over two named files
// would shrink quietly if a call site moved files; this cannot.
func packageGateBuilderCallSites(t *testing.T) int {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("Glob(*.go): %v", err)
	}
	calls := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		content := mustReadFile(t, name)
		calls += strings.Count(content, "compactionGateFrom(") - strings.Count(content, "func compactionGateFrom(")
	}
	return calls
}

// mustPipelineBlock cuts main.go's compaction pipeline wiring out of the file —
// from the `var (` that declares the three pipeline locals to the
// live.setMode(compactionMode) that closes the block — so the greps above are
// about that block rather than about comments elsewhere in a 3300-line file.
func mustPipelineBlock(t *testing.T, src string) string {
	t.Helper()
	start := strings.Index(src, "compactionPipeline  *compaction.Pipeline")
	if start < 0 {
		t.Fatal("could not find main.go's pipeline block (compactionPipeline declaration)")
	}
	end := strings.Index(src[start:], "live.setMode(compactionMode)")
	if end < 0 {
		t.Fatal("could not find the end of main.go's pipeline block (live.setMode)")
	}
	return src[start : start+end]
}

// TestCompactionGateFromMatchesStartupBlock pins the OTHER half of the
// one-builder property: the builder produces the gate the startup block used to
// assemble inline, field for field, with the same percentage arithmetic. A
// dropped division by 100 or a forgotten field would be a live edit that
// silently re-tuned the pipeline.
func TestCompactionGateFromMatchesStartupBlock(t *testing.T) {
	quarantine := false
	r := resolvedCompactionKnobs{
		mode:               appconfig.CompactionModeEnabled,
		backend:            appconfig.CompactionBackendOffline,
		gateOn:             "role:change_site",
		threshold:          0.21,
		thresholds:         map[string]float64{"tool:read": 0.11},
		maxElide:           55,
		protectedFloor:     7,
		injectionPercent:   66,
		retrieval:          true,
		profile:            true,
		quarantineRejected: &quarantine,
		protectedRoles:     []string{"change_site", "evidence"},
	}
	got := compactionGateFrom(r)
	defaults := compaction.DefaultGateConfig()

	for _, tc := range []struct {
		field string
		got   any
		want  any
	}{
		{"KeepThreshold", got.KeepThreshold, 0.21},
		// Percentages come in as percents and go out as fractions — every one of
		// these three is a division by 100 that a future edit could drop.
		{"MaxElideFraction", got.MaxElideFraction, 0.55},
		{"InjectionThreshold", got.InjectionThreshold, 0.66},
		{"Profile", got.Profile, true},
		{"GateOn", got.GateOn, "role:change_site"},
		{"ProtectedKinds[stacktrace]", got.ProtectedKinds[compaction.KindStacktrace], 0.07},
		{"ProtectedKinds[diff]", got.ProtectedKinds[compaction.KindDiff], 0.07},
		{"ProtectedKinds len", len(got.ProtectedKinds), 2},
		{"ProtectedRoles", got.ProtectedRoles, []string{"change_site", "evidence"}},
		{"Thresholds", got.Thresholds, map[string]float64{"tool:read": 0.11}},
		// MinGateTokens has no config key: it keeps whatever DefaultGateConfig
		// set. Asserted as a value here rather than as "untouched", because
		// "untouched" is what a re-typed literal would also produce.
		{"MinGateTokens", got.MinGateTokens, defaults.MinGateTokens},
	} {
		if !reflect.DeepEqual(tc.got, tc.want) {
			t.Errorf("compactionGateFrom's %s = %#v, want %#v", tc.field, tc.got, tc.want)
		}
	}

	// The tri-state is passed through, not defaulted: nil means "the pipeline's
	// reference default" and false is a different instruction, so a builder that
	// minted a value for nil would write a decision the config never made.
	if got.QuarantineRejected == nil || *got.QuarantineRejected != false {
		t.Errorf("QuarantineRejected = %v, want a non-nil false passed through", got.QuarantineRejected)
	}
	nilCarrier := compactionGateFrom(resolvedCompactionKnobs{mode: appconfig.CompactionModeShadow})
	if nilCarrier.QuarantineRejected != nil {
		t.Errorf("QuarantineRejected = %v for an unset carrier, want nil (unset is not false)", *nilCarrier.QuarantineRejected)
	}
}

// TestCompactionKnobWarnings pins that the editor says "that value was rejected"
// in startup's own words (plan D9) — byte-identical, because a paraphrase is a
// second sentence to maintain and the first one to drift.
func TestCompactionKnobWarnings(t *testing.T) {
	t.Run("a valid config says nothing", func(t *testing.T) {
		cfg, _, err := readCompactionDestination(writeLiveSeed(t, t.TempDir()))
		if err != nil {
			t.Fatalf("readCompactionDestination: %v", err)
		}
		if warnings := compactionKnobWarnings(cfg); warnings != nil {
			t.Errorf("compactionKnobWarnings() = %q, want nil: a config that resolves clean must add no line", warnings)
		}
		// Non-vacuity: the fixture is not simply a nil config, whose resolvers
		// would answer with defaults and no warnings too.
		if cfg.CompactionMaxElidePercent != 60 || cfg.CompactionThreshold != 0.42 {
			t.Fatalf("the fixture did not load the knobs it declares: %+v", cfg)
		}
	})

	t.Run("an invalid mode, backend and model yield the resolvers' own three lines", func(t *testing.T) {
		cfg := &appconfig.Config{
			CompactionMode:    "shadoww",  // one character off, and the mode is not this run's
			CompactionBackend: "gatewayy", // not a scorer late knows
			CompactionModel:   "bad id",   // a space, so not the one token a model id is
		}
		got := compactionKnobWarnings(cfg)
		_, modeWarning := appconfig.ResolveCompactionMode(cfg)
		if modeWarning == "" {
			t.Fatal("ResolveCompactionMode did not warn about the invalid mode; the case proves nothing")
		}
		_, backendWarning := appconfig.ResolveCompactionBackend(cfg)
		if backendWarning == "" {
			t.Fatal("ResolveCompactionBackend did not warn about the invalid backend; the case proves nothing")
		}
		_, modelWarning := appconfig.ResolveCompactionModel(cfg)
		if modelWarning == "" {
			t.Fatal("ResolveCompactionModel did not warn about the invalid model; the case proves nothing")
		}

		if len(got) != 3 {
			t.Fatalf("compactionKnobWarnings() = %q, want exactly the three lines this config deserves", got)
		}
		// BYTE-IDENTICAL, and in startup's order (mode is the first resolver
		// asked, backend the eighth, and model the NINTH — main.go resolves the
		// model immediately after the backend it qualifies, so a reordered pair
		// here is a drift this test is the only thing that would catch): `!=` is
		// the whole assertion, because a softer sentence about the same rejected
		// value is what this test exists to catch.
		if got[0] != modeWarning {
			t.Errorf("the mode advisory drifted from the resolver's:\n got  %q\nwant  %q", got[0], modeWarning)
		}
		if got[1] != backendWarning {
			t.Errorf("the backend advisory drifted from the resolver's:\n got  %q\nwant  %q", got[1], backendWarning)
		}
		if got[2] != modelWarning {
			t.Errorf("the model advisory drifted from the resolver's:\n got  %q\nwant  %q", got[2], modelWarning)
		}
	})
}

// TestDraftBackendNamesTheOfflineScorer is the drift guard for the
// compaction-backend row, and it exists because the row used to lie.
//
// With compaction-backend "offline" the footer chip read
// pipeline.Status().Backend — "offline", because NewOfflinePipeline names the
// scripted scorer precisely so an offline demo is distinguishable from an
// unnamed test pipeline — while the holder was attached with a name derived from
// `compactionBackend`, the resolved *ResolvedBackend, which the offline path
// never builds. The result was one screen making two claims a few lines apart:
// "none resolved" in the table, "offline" in the bar.
//
// The fix is that BOTH surfaces read one accessor, so the test is that
// accessor: the row's value is the footer's value, "" still means "nothing
// resolved", and main.go may not go back to deriving the holder's name from the
// resolution.
func TestDraftBackendNamesTheOfflineScorer(t *testing.T) {
	f := newPlanWriteFixture(t, liveSeedJSON)
	cfg := mustLiveSeedConfig(t, f.configPath)
	r := resolveCompactionKnobsFrom(cfg)

	// Non-vacuity: the scripted pipeline really is the surface the footer reads.
	pipeline := compaction.NewOfflinePipeline(compaction.PipelineOptions{})
	if got := pipeline.Status().Backend; got != compaction.OfflineBackendName {
		t.Fatalf("fixture bug: the offline pipeline's Status().Backend = %q, want %q",
			got, compaction.OfflineBackendName)
	}

	l := newLiveCompaction(cfg, f.durableHost(), r.mode, r.threshold)
	l.attach(pipeline, compaction.NewStore(), nil, nil, pipeline.Status().Backend,
		true, pipeline.Status().Model, nil)
	if got := l.draft().Backend; got != compaction.OfflineBackendName {
		t.Errorf("draft().Backend = %q, want %q: the editor's compaction-backend row would print %q while the footer prints %q",
			got, compaction.OfflineBackendName, "none resolved", compaction.OfflineBackendName)
	}

	// The other side of the same cell: "" is reserved for a run that resolved
	// nothing, so it must not become the offline run's value OR disappear.
	blank := newLiveCompaction(cfg, f.durableHost(), r.mode, r.threshold)
	blank.attach(nil, compaction.NewStore(), nil, nil, "", false, "", nil)
	if got := blank.draft().Backend; got != "" {
		t.Errorf("an unattached holder's draft().Backend = %q, want \"\" (the row's \"none resolved\")", got)
	}

	// The pinned id rides the same path: the scripted scorer has no model, so
	// the row must fall back to its n/a rendering rather than show a stale id.
	if got := l.draft().Model; got != "" {
		t.Errorf("draft().Model = %q, want the empty string for the scripted scorer", got)
	}
	if got := blank.draft().Model; got != "" {
		t.Errorf("an unattached holder drafts Model %q, want the empty string", got)
	}

	// And the attach site itself: reading the name off the resolution again is
	// exactly the regression this pins out, and it is invisible to every other
	// test here because none of them runs main().
	block := mustPipelineBlock(t, mustReadFile(t, "main.go"))
	flat := strings.Join(strings.Fields(block), " ")
	start := strings.Index(flat, "live.attach(")
	if start < 0 {
		t.Fatal("main.go's pipeline block no longer calls live.attach — this guard has to be re-pointed, not deleted")
	}
	call := flat[start:]
	if end := strings.Index(call, "compactionShadowLog)"); end >= 0 {
		call = call[:end]
	}
	if !strings.Contains(call, "pipeline.Status().Backend") {
		t.Errorf("main.go attaches the holder with %s: it must hand it pipeline.Status().Backend, the same accessor the footer chip renders, so one run cannot name two scorers", call)
	}
	if strings.Contains(call, "compactionBackend") {
		t.Errorf("main.go attaches the holder from `compactionBackend` (%s): that *ResolvedBackend is nil on the offline path, and the \"\" it produced is the lying row", call)
	}
}

// --- C. commit()'s refusal matrix ------------------------------------------
//
// Every case here asserts the pair that makes a refusal a refusal: the sentence
// AND the untouched tree. planWriteFixture walks its whole temp root, so an
// unexpected file, directory or backup anywhere under it fails the case even
// when the test author never thought to look there.

// liveOn builds the holder a refusal or save test needs on top of a
// planWriteFixture: `wired` decides whether there is a pipeline to re-apply to
// (plan D2 — mode off, or no scorer, is exactly this state), cfg is the Config
// commit() would save, and env is the MEASURED environment handed to
// newLiveCompaction, never re-detected — the way main() hands its single
// configenv.Detect() value to the holder BEFORE deciding whether a pipeline is
// worth building, so an unwired holder here is an unwired holder in a real run.
func liveOn(t *testing.T, env configenv.Environment, cfg *appconfig.Config, wired bool) *liveCompaction {
	t.Helper()
	// newLiveCompaction, not newTestLive: the holder must be the one this config
	// would produce (resolved knobs, applied mode, applied threshold), because a
	// test that commits a draft off a holder whose threshold is the default 0.35
	// while the file says 0.42 is asserting against a difference its fixture
	// invented.
	r := resolveCompactionKnobsFrom(cfg)
	l := newLiveCompaction(cfg, env, r.mode, r.threshold)
	var pipeline *compaction.Pipeline
	if wired {
		pipeline = compaction.NewOfflinePipeline(compaction.PipelineOptions{})
	}
	// The store is attached even when wired: commit() opens the PERSISTENT store
	// lazily on an enabled apply, and that path resolves a real
	// ~/.local/share/late path — a test that wanted an offline pipeline wanted
	// none of that.
	l.attach(pipeline, compaction.NewStore(), nil, nil, "typesafe", false, "", nil)
	return l
}

// TestCommitRefusesPipelineRowsWhenUnwired is refusal 1, per rule, and each
// subtest names the row it refused on. The row list is the interesting half:
// everything the applied gate or mode acts on must be there, and the two
// auto-compaction rows plus the write-to selector must NOT be (the next test
// pins the boundary from the other side).
func TestCommitRefusesPipelineRowsWhenUnwired(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*tui.CompactionDraft)
		wantKey string
	}{
		{"mode", func(d *tui.CompactionDraft) { d.Mode = appconfig.CompactionModeOff }, planKeyMode},
		{"threshold", func(d *tui.CompactionDraft) { d.Threshold = 0.2 }, planKeyThreshold},
		{"max elide", func(d *tui.CompactionDraft) { d.MaxElidePercent = 42 }, liveKeyMaxElide},
		{"protected floor", func(d *tui.CompactionDraft) { d.ProtectedFloor = 42 }, liveKeyProtectedFloor},
		{"injection percent", func(d *tui.CompactionDraft) { d.InjectionPercent = 42 }, liveKeyInjectionPercent},
		{"gate on", func(d *tui.CompactionDraft) { d.GateOn = "role:evidence" }, liveKeyGateOn},
		{"profile", func(d *tui.CompactionDraft) { d.Profile = !d.Profile }, liveKeyProfile},
		{"quarantine rejected", func(d *tui.CompactionDraft) { d.QuarantineRejected = boolAddr(true) }, liveKeyQuarantineRejected},
		{"protected roles", func(d *tui.CompactionDraft) { d.ProtectedRoles = []string{"noise"} }, liveKeyProtectedRoles},
		{"thresholds", func(d *tui.CompactionDraft) { d.Thresholds = map[string]float64{"tool:x": 0.2} }, planKeyThresholds},
		{"retrieval", func(d *tui.CompactionDraft) { d.Retrieval = true }, liveKeyRetrieval},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlanWriteFixture(t, liveSeedJSON)
			cfg := mustLiveSeedConfig(t, f.configPath)
			l := liveOn(t, f.durableHost(), cfg, false)

			d := l.draft()
			tc.mutate(&d)
			out := l.commit(d, true)

			if out.Refused == "" {
				t.Fatalf("a %s change on an unwired run applied; refusal matrix rule 1 is the only thing that may let a pipeline row through, and it refuses", tc.name)
			}
			if !strings.Contains(out.Refused, tc.wantKey) {
				t.Errorf("refusal %q must name the row it refused on (%s) — the user has to see which rows a restart is required for", out.Refused, tc.wantKey)
			}
			for _, want := range []string{"late -check-compaction", "nothing was changed"} {
				if !strings.Contains(out.Refused, want) {
					t.Errorf("refusal %q must contain %q", out.Refused, want)
				}
			}
			if out.Applied || out.Saved {
				t.Errorf("a refused commit reports Applied=%v Saved=%v", out.Applied, out.Saved)
			}
			// Nothing was created: not the destination (it already existed —
			// the sentinel must be byte-identical), not a backup, not a
			// directory.
			f.assertNothingTouchedDisk(t)
		})
	}
}

// TestCommitAppliesAutocompactWhenUnwired is the boundary of refusal 1 stated
// from the side that must NOT refuse: jev-autocompact and
// jev-autocompact-percent are Model fields the auto-trigger reads, not gate
// state, and the write-to row picks a file. Refusing them would mean a run with
// compaction off could never switch the auto-trigger on — the one thing that run
// is most likely to want.
//
// BOTH auto-compaction rows get their own case, because pipelineRowDiffs lists
// neither: the switch and its percent are separate keys, and a future edit that
// put one of them on the pipeline side (they are ints/bools like
// compaction-max-elide-percent, so it is an easy mistake) would otherwise be
// caught for the percent only.
func TestCommitAppliesAutocompactWhenUnwired(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*tui.CompactionDraft)
		key    string
		want   any
		// outcome reads back one of the two Autocompact fields of the result.
		check func(t *testing.T, out tui.CompactionEditOutcome)
	}{
		{
			// The written value is the KEY'S ABSENCE: `jev-autocompact` is
			// `omitempty` in appconfig.Config, and absent is precisely how
			// config.json says "the auto-trigger never fires"
			// (ResolveAutocompact reads a missing key as false). So the switch
			// off really is saved, spelled the only way the file spells it.
			name:   "jev-autocompact",
			mutate: func(d *tui.CompactionDraft) { d.Autocompact = false }, // the seed turns it on
			key:    "jev-autocompact",
			want:   nil,
			check: func(t *testing.T, out tui.CompactionEditOutcome) {
				if out.Autocompact {
					t.Error("Outcome.Autocompact = true, want the drafted false")
				}
			},
		},
		{
			name:   "jev-autocompact-percent",
			mutate: func(d *tui.CompactionDraft) { d.AutocompactPercent = 75 },
			key:    "jev-autocompact-percent",
			want:   75.0,
			check: func(t *testing.T, out tui.CompactionEditOutcome) {
				if out.AutocompactPercent != 75 {
					t.Errorf("Outcome.AutocompactPercent = %d, want the drafted 75 (the TUI holds a copy of the Model, so the outcome is the only route back)", out.AutocompactPercent)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlanWriteFixture(t, liveSeedJSON)
			cfg := mustLiveSeedConfig(t, f.configPath)
			l := liveOn(t, f.durableHost(), cfg, false)
			if l.wired() {
				t.Fatal("the fixture must be unwired: this test is about the unwired boundary")
			}

			d := l.draft()
			tc.mutate(&d)
			out := l.commit(d, true)

			if out.Refused != "" {
				t.Fatalf("an autocompact-only change on an unwired run was refused: %q", out.Refused)
			}
			if !out.Applied {
				t.Error("Applied = false; the auto-trigger row is applicable in an unwired run")
			}
			tc.check(t, out)
			if !out.Saved {
				t.Fatal("Saved = false: the row is savable too, and this destination is durable")
			}
			// The one thing this must cost: the file, and its backup. Nothing else.
			missing, added := pathDiff(f.baseline, planTreePaths(t, f.root))
			if len(missing) != 0 {
				t.Errorf("the save deleted %v", missing)
			}
			want := []string{f.configPath + ".bak"}
			if len(added) != len(want) || added[0] != want[0] {
				t.Errorf("the save created %v, want only the backup %v (the destination already existed)", added, want)
			}
			reloaded, err := os.ReadFile(f.configPath)
			if err != nil {
				t.Fatalf("ReadFile(%s): %v", f.configPath, err)
			}
			var written map[string]any
			if err := json.Unmarshal(reloaded, &written); err != nil {
				t.Fatalf("the written file does not parse: %v\n%s", err, reloaded)
			}
			// A nil `want` means the KEY MUST NOT BE THERE (see the case), and a
			// missing map key reads as nil too, so presence is asked for by name
			// rather than inferred — a literal `null` in the file would otherwise
			// pass as "absent".
			if got, present := written[tc.key]; got != tc.want || (tc.want == nil) != !present {
				t.Errorf("%s = %v (present %v), want %v", tc.key, got, present, tc.want)
			}
			if written["compaction-threshold"] != 0.42 {
				t.Errorf("compaction-threshold = %v, want the untouched 0.42 — an unwired run must not rewrite gate keys it was never asked about", written["compaction-threshold"])
			}
		})
	}
}

// TestCommitRefusesEnabledModeWhenUnwired is refusal 2, on its own because
// enabled mode is the one target a process with no scorer cannot honour even
// when every other row matches: startup itself drops enabled to shadow for
// exactly this reason, so an editor that let it through would advertise a mode
// that relocates nothing.
func TestCommitRefusesEnabledModeWhenUnwired(t *testing.T) {
	t.Run("a switch to enabled is refused with the row it refused on", func(t *testing.T) {
		f := newPlanWriteFixture(t, liveSeedJSON)
		cfg := mustLiveSeedConfig(t, f.configPath)
		l := liveOn(t, f.durableHost(), cfg, false)

		d := l.draft()
		d.Mode = appconfig.CompactionModeEnabled
		out := l.commit(d, true)

		if out.Refused == "" {
			t.Fatal("an enabled mode with no pipeline applied; the run would claim to relocate while eliding nothing")
		}
		for _, want := range []string{planKeyMode, "no compaction pipeline", "nothing was changed", "late -check-compaction"} {
			if !strings.Contains(out.Refused, want) {
				t.Errorf("refusal %q must contain %q", out.Refused, want)
			}
		}
		if out.Applied || out.Mode != "" {
			t.Errorf("a refused mode change reports Applied=%v Mode=%q", out.Applied, out.Mode)
		}
		// The holder still says what it said: the refusal ran before a single
		// field was written.
		if got := l.snapshot().mode; got == appconfig.CompactionModeEnabled {
			t.Errorf("the holder took the refused mode anyway: %q", got)
		}
		f.assertNothingTouchedDisk(t)
	})

	t.Run("an enabled draft on a holder with no pipeline is refused on its own", func(t *testing.T) {
		// THE OTHER REFUSAL, reached only from this state: mode is itself a
		// pipeline row, so any CHANGES-to-enabled draft is stopped by refusal 1
		// first (the subtest above). refusal 2 — the sentence that explains why
		// enabled specifically cannot be honoured — only fires when enabled is
		// what the holder already claims and there is still nothing to apply to.
		// main.go's enabled->shadow fallback makes that state unreachable in a
		// real run; the holder is where the guarantee lives, so it is pinned
		// here (and reported as a finding: refusal 2's wording is not reachable
		// through the editor).
		f := newPlanWriteFixture(t, liveSeedJSON)
		cfg := mustLiveSeedConfig(t, f.configPath)
		l := liveOn(t, f.durableHost(), cfg, false)
		l.setMode(appconfig.CompactionModeEnabled)

		out := l.commit(l.draft(), true)
		if out.Refused == "" {
			t.Fatal("an enabled mode with no pipeline reported success")
		}
		for _, want := range []string{"enabled", "no compaction pipeline", "relocate nothing", "Nothing was changed", "late -check-compaction"} {
			if !strings.Contains(out.Refused, want) {
				t.Errorf("refusal %q must contain %q", out.Refused, want)
			}
		}
		f.assertNothingTouchedDisk(t)
	})
}

// TestCommitRefusesADegradedConfig is the applySetupPlan rule-4 twin, and the
// same bug class: the in-memory config is late's held defaults, not the user's
// file, so saving it clobbers a hand-edited config.json.
func TestCommitRefusesADegradedConfig(t *testing.T) {
	f := newPlanWriteFixture(t, `{"theme":"gruvbox","models":[{"nope":true}]}`)
	degraded := &appconfig.Config{Degraded: true}
	for _, wired := range []bool{false, true} {
		t.Run(fmt.Sprintf("wired=%v", wired), func(t *testing.T) {
			l := liveOn(t, f.durableHost(), degraded, wired)
			// A jev-autocompact edit: it is due a write, and it is NOT a
			// pipeline row, so an unwired run reaches the degraded guard instead
			// of stopping at refusal 1 (which is the next test's subject).
			d := l.draft()
			d.AutocompactPercent = 61
			out := l.commit(d, true)

			if out.Refused == "" {
				t.Fatal("a degraded config was saved")
			}
			for _, want := range []string{"degraded", "defaults", "clobber", "Nothing was written", f.configPath} {
				if !strings.Contains(out.Refused, want) {
					t.Errorf("refusal %q must say %q — it has to explain the clobbering it prevented", out.Refused, want)
				}
			}
			if out.Saved {
				t.Error("Saved = true on a refused save")
			}
			f.assertNothingTouchedDisk(t)
		})
	}
}

// TestCommitRefusesADestinationThatCannotPersist is the durability refusal,
// told from both layers and both non-durable answers — and the refusal text is
// checked against notDurableRefusal's OWN builders rather than re-typed, which
// is the only way this file can prove the editor and `late config sync` tell one
// container one story.
//
// The workspace advice is the point of the wording: the user is already inside
// the one interface that can move the write-to selector, so the sentence tells
// them to move the row — never to run a CLI flag they cannot run from here.
func TestCommitRefusesADestinationThatCannotPersist(t *testing.T) {
	tests := []struct {
		name       string
		durability configenv.Durability
		useProject bool
		// projectWritable is the workspace's own answer; the user-layer cases
		// keep it true so the workspace alternative is on offer, and the
		// project-layer case needs it false to be refused at all.
		projectWritable bool
		wantLayer       string
		wantDurability  string
		// wantPath is the file the refusal must name.
		path func(f *planWriteFixture) string
		// wantRow is the in-run opt-in this caller spells.
		wantRow bool
	}{
		{
			name: "read-only mount, user layer", durability: configenv.ReadOnlyMount,
			projectWritable: true,
			wantLayer:       string(configenv.LayerUser), wantDurability: string(configenv.ReadOnlyMount),
			path: func(f *planWriteFixture) string { return f.configPath }, wantRow: true,
		},
		{
			name: "throwaway container copy, user layer", durability: configenv.EphemeralCopy,
			projectWritable: true,
			wantLayer:       string(configenv.LayerUser), wantDurability: string(configenv.EphemeralCopy),
			path: func(f *planWriteFixture) string { return f.configPath }, wantRow: true,
		},
		{
			// The user layer here is a perfectly durable host: the refusal is
			// about the DESTINATION that was asked for, which is why durability
			// is asked of syncDestinationFate per layer.
			name: "read-only workspace, project layer", durability: configenv.DurableHome,
			useProject: true, projectWritable: false,
			wantLayer: string(configenv.LayerProject), wantDurability: string(configenv.ReadOnlyMount),
			path: func(f *planWriteFixture) string { return f.projectPath },
		},
		{
			name: "container copy, project layer", durability: configenv.EphemeralCopy,
			useProject: true, projectWritable: false,
			wantLayer: string(configenv.LayerProject), wantDurability: string(configenv.EphemeralCopy),
			path: func(f *planWriteFixture) string { return f.projectPath },
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlanWriteFixture(t, liveSeedJSON)
			env := f.environment(tc.durability, tc.projectWritable)
			cfg := mustLiveSeedConfig(t, f.configPath)
			l := liveOn(t, env, cfg, true)

			d := l.draft()
			d.Threshold = 0.2
			// The row is the test's to set: draft() defaults it to the project
			// file whenever this run's own file cannot keep a write
			// (Environment.EditThis), so leaving it alone would ask the durable
			// workspace for a write the case is refusing on the other layer.
			if tc.useProject {
				d.Layer = string(configenv.LayerProject)
			} else {
				d.Layer = string(configenv.LayerUser)
			}
			out := l.commit(d, true)
			if out.Refused == "" {
				t.Fatalf("a write to a %s destination was accepted", tc.wantDurability)
			}

			dest := tc.path(f)
			for _, want := range []string{
				fmt.Sprintf("refusing to write the compaction settings to the %s layer", tc.wantLayer),
				dest, string(tc.wantDurability), "Nothing was written",
			} {
				if !strings.Contains(out.Refused, want) {
					t.Errorf("refusal %q must contain %q", out.Refused, want)
				}
			}

			// The shared guidance, taken from the functions that render it, so a
			// copy of the sentences here could not pass this test while drifting
			// from sync.
			if !strings.Contains(out.Refused, strings.TrimSuffix(syncHostFixLine("late config edit"), "\n")) {
				t.Errorf("refusal %q must reuse sync's host-fix line verbatim", out.Refused)
			}
			if tc.wantRow {
				if !strings.Contains(out.Refused, strings.TrimSuffix(syncCopyBackLine(env.LoadedPath), "\n")) {
					t.Errorf("refusal %q must reuse sync's copy-back asymmetry line verbatim", out.Refused)
				}
				alt := syncWorkspaceAlternativeLine(env, "switch the \"write to\" row to the project layer")
				if alt == "" {
					t.Fatal("the fixture offers no workspace alternative; the row advice would go unasserted")
				}
				if !strings.Contains(out.Refused, strings.TrimSuffix(alt, "\n")) {
					t.Errorf("refusal %q must reuse sync's workspace-alternative line verbatim: %q", out.Refused, alt)
				}
			}

			// And what it must NOT say: a CLI flag is no use to someone inside
			// the editor, and neither is `late config sync`.
			for _, banned := range []string{"-compaction-setup-project-config", "late config sync"} {
				if strings.Contains(out.Refused, banned) {
					t.Errorf("refusal %q must not tell the user to run %q from inside the editor", out.Refused, banned)
				}
			}
			if out.Saved || out.WrittenPath != "" || out.BackupPath != "" {
				t.Errorf("a non-persistent destination reported Saved=%v Written=%q Backup=%q", out.Saved, out.WrittenPath, out.BackupPath)
			}
			f.assertNothingTouchedDisk(t)
		})
	}
}

// TestCommitReportsNoChangesWithoutCreatingAnything is the refusal matrix's one
// non-refusal, and the one case whose subject is a first-time user: there is no
// config.json yet, so "these are already your values" must mean nothing at all
// was created — no file, no directory, no backup.
//
// FINDING (pinned as behaviour, not as intent): this answer is only reachable
// when the DESTINATION file already agrees with the drafted values. With no file
// at all the in-memory Config is late's defaults (mode "", threshold 0), while
// draft() shows the RESOLVED values (shadow, 0.35), so draftedConfigDiffKeys
// sees thirteen differences and the first `y` writes a file. The advisory text
// promises otherwise ("not for a first-time user whose config.json does not
// exist yet"). See the report; the case below asserts the reachable half.
func TestCommitReportsNoChangesWithoutCreatingAnything(t *testing.T) {
	f := newPlanWriteFixture(t, liveSeedJSON)
	cfg := mustLiveSeedConfig(t, f.configPath)
	l := liveOn(t, f.durableHost(), cfg, true)

	out := l.commit(l.draft(), true)

	if out.Refused != "" {
		t.Fatalf("an unchanged draft was refused: %q", out.Refused)
	}
	if out.Saved || out.WrittenPath != "" || out.BackupPath != "" {
		t.Errorf("an unchanged draft wrote: Saved=%v Written=%q Backup=%q", out.Saved, out.WrittenPath, out.BackupPath)
	}
	if len(out.Advisories) != 1 {
		t.Fatalf("Advisories = %v, want the one no-changes line", out.Advisories)
	}
	want := fmt.Sprintf(commitAdvisoryNoChanges, planNoChangesSummary, f.configPath)
	if out.Advisories[0] != want {
		t.Errorf("advisory = %q,\nwant  %q", out.Advisories[0], want)
	}
	if !strings.Contains(out.Advisories[0], planNoChangesSummary) {
		t.Errorf("the no-changes answer must reuse planNoChangesSummary (scripts grep it), got %q", out.Advisories[0])
	}
	// Provable nothing: the tree is exactly as it was, so no backup and no
	// materialised config appeared for a user who did nothing.
	f.assertNothingTouchedDisk(t)
}

// TestCommitOnAFirstInstallWritesTheResolvedDefaults pins a FINDING rather than
// an intent, and is here so the discrepancy cannot be forgotten or "fixed" by
// inverting the assertion above.
//
// commitAdvisoryNoChanges promises the user whose config.json does not exist yet
// that nothing was created. That answer is unreachable on a first install:
// draft() carries the RESOLVED values (mode shadow, 0.35, 70, 5, 80, "keep",
// percent 99) while the Config the run holds carries the FILE's values, which for
// a missing file are the zero values (mode "", threshold 0, percents 0).
// draftedConfigDiffKeys compares the staged copy against the live document
// — deliberately, and its own doc says so — so an UNTOUCHED editor pressed with
// `y` sees seven defaulted keys written to a brand-new config.json.
//
// Whether that is wrong is a design question (the screen really does display
// those seven values, and saving what the screen shows is the editor's whole
// contract); what is not in question is that the advisory text and this
// behaviour are two different stories. Both halves are asserted here.
func TestCommitOnAFirstInstallWritesTheResolvedDefaults(t *testing.T) {
	f := newLiveWriteFixture(t, "")
	l := f.holder(t)

	out := l.commit(l.draft(), true)

	if out.Refused != "" {
		t.Fatalf("a first install with a durable destination was refused: %q", out.Refused)
	}
	if !out.Saved || out.WrittenPath != f.configPath {
		t.Fatalf("Saved=%v WrittenPath=%q: the first `y` creates the file (the finding), so the no-changes advisory below can never be its answer", out.Saved, out.WrittenPath)
	}
	if out.BackupPath != "" {
		t.Errorf("BackupPath = %q, want \"\": a file that did not exist has nothing to back up", out.BackupPath)
	}
	for _, advisory := range out.Advisories {
		if strings.Contains(advisory, planNoChangesSummary) {
			t.Errorf("the no-changes advisory fired while the save reported writing: %q", advisory)
		}
	}
	raw, err := os.ReadFile(f.configPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", f.configPath, err)
	}
	var written map[string]any
	if err := json.Unmarshal(raw, &written); err != nil {
		t.Fatalf("the created file does not parse: %v\n%s", err, raw)
	}
	// The seven keys nothing in this session ever chose.
	for key, want := range map[string]any{
		planKeyMode:                              appconfig.DefaultCompactionMode,
		planKeyThreshold:                         appconfig.DefaultCompactionThreshold,
		"compaction-max-elide-percent":           float64(appconfig.DefaultCompactionMaxElidePercent),
		"compaction-injection-threshold-percent": float64(appconfig.DefaultCompactionInjectionThresholdPercent),
		"jev-autocompact-percent":                float64(appconfig.DefaultJevAutocompactPercent),
		"compaction-handoff-percent":             float64(appconfig.DefaultCompactionHandoffPercent),
	} {
		if written[key] != want {
			t.Errorf("the fresh file materialises %s = %v, want the resolver default %v", key, written[key], want)
		}
	}
}

// TestCommitRefusesWithoutAConfigIsThe defensive guard: with no attached
// Config, the only document to stage onto is a fresh one, and saving THAT would
// delete every setting the editor does not show. It must fire before a byte is
// written and before a backup is taken.
func TestCommitRefusesWithoutAConfig(t *testing.T) {
	f := newPlanWriteFixture(t, liveSeedJSON)
	// The sentinel says what would be lost, so the case is about not losing it
	// rather than about an empty directory.
	l := liveOn(t, f.durableHost(), nil, true)

	d := l.draft()
	d.Threshold = 0.2
	out := l.commit(d, true)

	if out.Refused == "" {
		t.Fatalf("a save with no attached config ran; the only document it could write is a fresh one, over %s", f.configPath)
	}
	for _, want := range []string{"no config to edit", "delete every setting", "Nothing was written"} {
		if !strings.Contains(out.Refused, want) {
			t.Errorf("refusal %q must contain %q", out.Refused, want)
		}
	}
	// A nil Config must not be reached by a refusal either — the guard reads it,
	// it does not write through it.
	f.assertNothingTouchedDisk(t)
}

// TestCommitRefusesWithoutAnEnvironment pins the NEW refusal: a holder that was
// handed no configenv.Environment at all. It is the defensive twin of
// TestCommitRefusesWithoutAConfig, and the pair exists to keep the two sentences
// from collapsing into each other again — the failure mode being a run that never
// measured its environment reporting that the user's config directory does not
// exist. It must refuse BEFORE the destination check (a zero Environment also has
// no path, and that is not the same fact) and before any write.
func TestCommitRefusesWithoutAnEnvironment(t *testing.T) {
	f := newPlanWriteFixture(t, liveSeedJSON)
	cfg := mustLiveSeedConfig(t, f.configPath)
	l := liveOn(t, configenv.Environment{}, cfg, true)
	if l.hasEnvironment() {
		t.Fatal("the fixture handed over a measured environment; the case proves nothing")
	}

	d := l.draft()
	d.AutocompactPercent = 75
	out := l.commit(d, true)

	if out.Refused == "" {
		t.Fatalf("a holder with no Environment saved to %q: it cannot know that path is durable, or even that a config directory exists", f.configPath)
	}
	for _, want := range []string{"no measured config environment", "Nothing was written"} {
		if !strings.Contains(out.Refused, want) {
			t.Errorf("refusal %q must contain %q", out.Refused, want)
		}
	}
	// The honest half: this refusal is about the holder's wiring, so it must not
	// recruit commitRefusalNoDest's claim about the filesystem.
	if strings.Contains(out.Refused, "neither a config directory nor a workspace") {
		t.Errorf("refusal %q states a destination finding the run never measured", out.Refused)
	}
	if out.Saved {
		t.Error("Saved = true on a refused save")
	}
	f.assertNothingTouchedDisk(t)
}

// --- D. commit()'s write half ----------------------------------------------

// liveWriteFixture is a commit() save against a REAL filesystem: configSandbox
// points HOME, XDG_CONFIG_HOME and APPDATA at a fresh temp dir (and pins
// late-podman's forwarded variables empty), so the destination, its backup and
// appconfig.UnknownTopLevelKeys' probe all land inside the sandbox.
//
// Remember pathutil.LateDataDir IGNORES XDG_DATA_HOME (it is $HOME/.local/share)
// — that is why the isolation is HOME, not an XDG variable.
type liveWriteFixture struct {
	root       string
	configPath string
	env        configenv.Environment
	cfg        *appconfig.Config
	baseline   []string
}

func newLiveWriteFixture(t *testing.T, seed string) *liveWriteFixture {
	t.Helper()
	root, loadedPath := configSandbox(t)
	// The config DIRECTORY is created even for the no-file case: SaveConfigTo
	// hardens its own directory before writing, and a directory that was never
	// there fails the write with a permissions error rather than answering the
	// question the first-install case asks.
	if err := os.MkdirAll(filepath.Dir(loadedPath), 0o700); err != nil {
		t.Fatalf("MkdirAll(%s): %v", filepath.Dir(loadedPath), err)
	}
	if seed != "" {
		writeConfigFile(t, loadedPath, seed)
	}
	workspace := filepath.Join(root, "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", workspace, err)
	}
	projectPath := filepath.Join(workspace, ".late", "podman-config.json")
	// A missing file decodes to late's own defaults — the zero Config, which is
	// what LoadConfig hands back apart from the keys it always fills.
	cfg := &appconfig.Config{}
	if seed != "" {
		cfg = mustLiveSeedConfig(t, loadedPath)
	}
	f := &liveWriteFixture{
		root:       root,
		configPath: loadedPath,
		cfg:        cfg,
		env: configenv.Environment{
			ConfigDir:   filepath.Dir(loadedPath),
			LoadedPath:  loadedPath,
			Durability:  configenv.DurableHome,
			Writable:    true,
			Workspace:   workspace,
			ProjectPath: projectPath,
			Layers: []configenv.LayerInfo{
				{Layer: configenv.LayerUser, Path: loadedPath, Exists: seed != "", Writable: true},
				{Layer: configenv.LayerProject, Path: projectPath, Exists: false, Writable: true},
			},
		},
	}
	f.baseline = planTreePaths(t, root)
	return f
}

func (f *liveWriteFixture) holder(t *testing.T) *liveCompaction {
	t.Helper()
	pipeline := compaction.NewOfflinePipeline(compaction.PipelineOptions{})
	r := resolveCompactionKnobsFrom(f.cfg)
	l := newLiveCompaction(f.cfg, f.env, r.mode, r.threshold)
	// The store is the in-memory one on purpose: an enabled apply would
	// otherwise open (and create) the persistent record store under HOME, which
	// is a different test's subject.
	l.attach(pipeline, compaction.NewStore(), nil, nil, "typesafe", false, "", nil)
	return l
}

// mustLiveSeedConfig decodes a destination file the way the CLI does. It is
// deliberately NOT appconfig.LoadConfig, which CREATES a default config.json
// when the file is missing and would turn a "nothing was written" assertion
// into a passing one.
func mustLiveSeedConfig(t *testing.T, path string) *appconfig.Config {
	t.Helper()
	cfg, _, err := readCompactionDestination(path)
	if err != nil {
		t.Fatalf("readCompactionDestination(%s): %v", path, err)
	}
	if cfg == nil {
		t.Fatalf("%s decoded to nil", path)
	}
	return cfg
}

// writeLiveSeed lands liveSeedJSON in a fresh config file and returns its path.
func writeLiveSeed(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "config.json")
	writeConfigFile(t, path, liveSeedJSON)
	return path
}

// TestCommitWritesOnlyTheDraftedKeys is the data-safety half of the save: the
// write is the caller's config plus the edit, not the edit alone, and the file
// that appears is one a config-carrying file must always be — 0600.
func TestCommitWritesOnlyTheDraftedKeys(t *testing.T) {
	f := newLiveWriteFixture(t, liveSeedJSON)
	l := f.holder(t)

	d := l.draft()
	d.Threshold = 0.33
	d.Mode = appconfig.CompactionModeEnabled
	out := l.commit(d, true)
	if out.Refused != "" {
		t.Fatalf("a durable save was refused: %q", out.Refused)
	}
	if !out.Saved || out.WrittenPath != f.configPath {
		t.Fatalf("Saved=%v WrittenPath=%q, want a write to %s", out.Saved, out.WrittenPath, f.configPath)
	}

	raw, err := os.ReadFile(f.configPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", f.configPath, err)
	}
	var written map[string]any
	if err := json.Unmarshal(raw, &written); err != nil {
		t.Fatalf("the written file does not parse: %v\n%s", err, raw)
	}
	if written[planKeyThreshold] != 0.33 || written[planKeyMode] != appconfig.CompactionModeEnabled {
		t.Errorf("the drafted keys did not land: %s=%v %s=%v\n%s", planKeyThreshold, written[planKeyThreshold], planKeyMode, written[planKeyMode], raw)
	}
	// The keys the editor never shows survive: this is a whole-document rewrite
	// of the CALLER's config, and a save that lost the user's model settings
	// would be the worst thing this screen could do.
	if written["theme"] != "gruvbox" {
		t.Errorf("theme = %v, want gruvbox: a save writes cfg plus the edit, not the edit alone", written["theme"])
	}
	if written[planKeyContextSize] != 131072.0 {
		t.Errorf("context-size-tokens = %v, want 131072", written[planKeyContextSize])
	}
	// Keys the draft carries but did NOT change keep the file's values, because
	// the draft was built from them.
	if written["compaction-max-elide-percent"] != 60.0 {
		t.Errorf("compaction-max-elide-percent = %v, want the untouched 60", written["compaction-max-elide-percent"])
	}

	info, err := os.Stat(f.configPath)
	if err != nil {
		t.Fatalf("Stat(%s): %v", f.configPath, err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("the written file is mode %O, want 0600 (a config carries model keys)", info.Mode().Perm())
	}

	// And the live Config the rest of the process reads moved with the file:
	// "what was written" and "what this run believes" must not be editable apart.
	// The move happens when Update runs the mutation commit handed back (see
	// internal/tui/update.go's finishCompactionCommit), so this direct-call test
	// plays that half itself — TestCommitDefersTheLiveConfigMutationToUpdate pins
	// that it has not happened BEFORE the call.
	if out.CommitLive == nil {
		t.Fatal("a saved outcome carries no CommitLive: nothing will move the live Config, so the file and this run's reads disagree")
	}
	out.CommitLive()
	if f.cfg.CompactionThreshold != 0.33 || f.cfg.CompactionMode != appconfig.CompactionModeEnabled {
		t.Errorf("the attached Config still says %q/%v after a save; the file says 0.33/enabled",
			f.cfg.CompactionMode, f.cfg.CompactionThreshold)
	}
	// A save is a save: exactly one new path, the backup.
	_, added := pathDiff(f.baseline, planTreePaths(t, f.root))
	if len(added) != 1 || added[0] != f.configPath+".bak" {
		t.Errorf("the save created %v, want only %s.bak", added, f.configPath)
	}
}

// TestCommitDefersTheLiveConfigMutationToUpdate is the single-writer pin: the
// shared *appconfig.Config has exactly one writer — the TUI's Update goroutine —
// and commit() is NOT it. So commit computes and writes the FILE on its command
// goroutine and hands the in-memory mutation back as outcome.CommitLive, which
// internal/tui/update.go's finishCompactionCommit invokes.
//
// The assertions are ordered across the handoff, which is what makes them say
// anything:
//
//   - after running the Cmd (commit() itself) and BEFORE delivering its msg, the
//     destination file holds the drafted values while the live Config still
//     holds the OLD ones, and outcome.CommitLive is non-nil;
//   - delivering the msg (calling what finishCompactionCommit calls) is what puts
//     the new values in the live Config;
//   - on a save refusal, an `a` (apply-only) commit and a no-change commit,
//     CommitLive is nil and the live Config never moves — so the Config can
//     never record a write that did not happen, which is the half of
//     TestCommitWritesOnlyTheDraftedKeys' promise that a mutation-on-Update still
//     has to keep.
//
// These tests call commit() directly, so "ran the Cmd, have not delivered the
// msg" is spelled "commit() returned, CommitLive not yet called" — the same
// window Bubble Tea's program sits in between the command goroutine finishing
// and Update taking the message.
func TestCommitDefersTheLiveConfigMutationToUpdate(t *testing.T) {
	t.Run("a saved commit moves the file, never the live Config, until Update runs it", func(t *testing.T) {
		f := newLiveWriteFixture(t, liveSeedJSON)
		l := f.holder(t)
		if f.cfg.CompactionThreshold != 0.42 || f.cfg.CompactionMode != appconfig.CompactionModeShadow {
			t.Fatalf("the fixture's live Config says %q/%v, want the seed's shadow/0.42",
				f.cfg.CompactionMode, f.cfg.CompactionThreshold)
		}

		d := l.draft()
		d.Threshold = 0.33
		d.Mode = appconfig.CompactionModeEnabled
		out := l.commit(d, true) // the tea.Cmd's body, off Update
		if out.Refused != "" || !out.Saved {
			t.Fatalf("the save did not happen: %+v", out)
		}

		// The file it wrote is already the new one — the deferral is only ever
		// about the in-memory document.
		raw, err := os.ReadFile(f.configPath)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", f.configPath, err)
		}
		var written map[string]any
		if err := json.Unmarshal(raw, &written); err != nil {
			t.Fatalf("the written file does not parse: %v\n%s", err, raw)
		}
		if written[planKeyThreshold] != 0.33 || written[planKeyMode] != appconfig.CompactionModeEnabled {
			t.Errorf("the file is not the drafted one yet: %s=%v %s=%v", planKeyThreshold, written[planKeyThreshold], planKeyMode, written[planKeyMode])
		}

		// THE RACE THIS CLOSES, asserted before anything else: an Update-side
		// reader (whole-struct SaveConfig, the model picker's
		// `stagedConfig := *m.AppConfig`) still sees the OLD values at this
		// instant, because nothing but Update may write that struct.
		if f.cfg.CompactionThreshold != 0.42 || f.cfg.CompactionMode != appconfig.CompactionModeShadow {
			t.Errorf("commit() mutated the live Config on its command goroutine: %q/%v — Update is the only writer, which is why the mutation is returned, not applied",
				f.cfg.CompactionMode, f.cfg.CompactionThreshold)
		}
		if out.CommitLive == nil {
			t.Fatal("a saved outcome carries no CommitLive: the file moved and nothing will ever move the live Config with it")
		}

		// Delivering the msg (what finishCompactionCommit does) lands it.
		out.CommitLive()
		if f.cfg.CompactionThreshold != 0.33 || f.cfg.CompactionMode != appconfig.CompactionModeEnabled {
			t.Errorf("after CommitLive the live Config says %q/%v, want enabled/0.33: the file and this run's reads cannot be edited apart",
				f.cfg.CompactionMode, f.cfg.CompactionThreshold)
		}
		// And the value it applied to the holder is the same pair — the holder
		// took the draft on the command goroutine, and the Config now agrees.
		if got := l.snapshot(); got.threshold != 0.33 || got.mode != appconfig.CompactionModeEnabled {
			t.Errorf("the holder says %q/%v while the Config says %q/%v", got.mode, got.threshold, f.cfg.CompactionMode, f.cfg.CompactionThreshold)
		}
		// The deferred call copies what it stores. It runs LATER, over a draft the
		// screen keeps editing, so a Config that shared the draft's map would be
		// edited by keystrokes long after the file was written.
		d.Thresholds["tool:read"] = 0.9
		if f.cfg.CompactionThresholds["tool:read"] == 0.9 {
			t.Error("CommitLive stored the draft's own override map: the editor can still write a saved document")
		}
	})

	t.Run("a refused save hands back nothing and leaves the Config alone", func(t *testing.T) {
		f := newLiveWriteFixture(t, liveSeedJSON)
		// An EPHEMERAL destination: the hot apply happens, the write is refused,
		// so this is the path where a mutation handed back anyway would be a
		// Config that describes a file nobody wrote.
		env := f.env
		env.Durability = configenv.EphemeralCopy
		if i, ok := layerIndex(env, configenv.LayerUser); ok {
			env.Layers[i].Writable = false
		}
		r := resolveCompactionKnobsFrom(f.cfg)
		l := newLiveCompaction(f.cfg, env, r.mode, r.threshold)
		l.attach(compaction.NewOfflinePipeline(compaction.PipelineOptions{}), compaction.NewStore(), nil, nil, "typesafe", false, "", nil)

		d := l.draft()
		d.Threshold = 0.33
		d.Layer = string(configenv.LayerUser)
		out := l.commit(d, true)
		if out.Refused == "" {
			t.Fatal("an ephemeral destination accepted the save; the case proves nothing")
		}
		if !out.Applied {
			t.Error("Applied = false: the hot-apply half happened, so the nil CommitLive below is a claim about the SAVE, not about the commit being inert")
		}
		if out.CommitLive != nil {
			t.Error("a refused save still hands Update a live-Config mutation: the in-memory document would claim a write the file never got")
		}
		if f.cfg.CompactionThreshold != 0.42 {
			t.Errorf("the live Config moved on a refused save: %v, want the seed's 0.42", f.cfg.CompactionThreshold)
		}
		if _, added := pathDiff(f.baseline, planTreePaths(t, f.root)); len(added) != 0 {
			t.Errorf("the refused save created %v", added)
		}
	})

	t.Run("apply-only hands back nothing", func(t *testing.T) {
		// `a` writes no file, so it owes the live Config nothing — even though
		// it applied, and even though the holder now differs from the file.
		f := newLiveWriteFixture(t, liveSeedJSON)
		l := f.holder(t)

		d := l.draft()
		d.Threshold = 0.33
		applied := l.commit(d, false)
		if applied.Refused != "" || !applied.Applied || applied.Saved {
			t.Fatalf("`a` should have applied without saving: %+v", applied)
		}
		if applied.CommitLive != nil {
			t.Error("`a` hands back a live-Config mutation: nothing was written, so the document the rest of the process reads must not move")
		}
		if f.cfg.CompactionThreshold != 0.42 {
			t.Errorf("`a` moved the live Config to %v, want the file's 0.42", f.cfg.CompactionThreshold)
		}
		if _, added := pathDiff(f.baseline, planTreePaths(t, f.root)); len(added) != 0 {
			t.Errorf("`a` wrote to disk: %v", added)
		}
	})

	t.Run("a no-change commit hands back nothing", func(t *testing.T) {
		// Its own fixture and holder: an EDITED holder whose file was never
		// written differs from the document by design, and that difference is a
		// write waiting to happen, not the no-op this case is about.
		f := newLiveWriteFixture(t, liveSeedJSON)
		l := f.holder(t)

		unchanged := l.commit(l.draft(), true)
		if unchanged.Refused != "" || unchanged.Saved {
			t.Fatalf("an unchanged draft should be a reported no-op: %+v", unchanged)
		}
		if unchanged.CommitLive != nil {
			t.Error("a no-change commit hands back a live-Config mutation, so an in-process read would change with no file behind the change")
		}
		if f.cfg.CompactionThreshold != 0.42 {
			t.Errorf("the no-change commit moved the live Config to %v", f.cfg.CompactionThreshold)
		}
		if _, added := pathDiff(f.baseline, planTreePaths(t, f.root)); len(added) != 0 {
			t.Errorf("the no-change commit wrote to disk: %v", added)
		}
	})
}

// TestCommitBacksUpTheBytesItReplaces is the promise that makes a config write
// un-thrilling: config.json.bak holds the previous file, byte for byte, and is
// itself 0600 because it holds the same model keys.
func TestCommitBacksUpTheBytesItReplaces(t *testing.T) {
	f := newLiveWriteFixture(t, liveSeedJSON)
	before, err := os.ReadFile(f.configPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", f.configPath, err)
	}
	l := f.holder(t)

	d := l.draft()
	d.ProtectedFloor = 3
	out := l.commit(d, true)
	if out.Refused != "" {
		t.Fatalf("a durable save was refused: %q", out.Refused)
	}
	if out.BackupPath != f.configPath+".bak" {
		t.Fatalf("BackupPath = %q, want %s", out.BackupPath, f.configPath+".bak")
	}

	backed, err := os.ReadFile(out.BackupPath)
	if err != nil {
		t.Fatalf("the backup is missing: %v", err)
	}
	if !bytes.Equal(backed, before) {
		t.Errorf("the backup is not the file it replaced:\nbackup %s\nwanted %s", backed, before)
	}
	written, err := os.ReadFile(f.configPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", f.configPath, err)
	}
	if bytes.Equal(written, before) {
		t.Error("the destination is unchanged, so the backup proves nothing about this write")
	}
	info, err := os.Stat(out.BackupPath)
	if err != nil {
		t.Fatalf("Stat(%s): %v", out.BackupPath, err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("the backup is mode %O, want 0600", info.Mode().Perm())
	}
}

// TestCommitIsIdempotent is the same discipline TestApplySetupPlan… runs twice:
// a second identical save has nothing to say, writes nothing, and above all does
// NOT mint a second backup — a .bak that gets rewritten by a no-op save has
// stopped being the user's previous file.
func TestCommitIsIdempotent(t *testing.T) {
	f := newLiveWriteFixture(t, liveSeedJSON)
	l := f.holder(t)

	first := l.commit(editedThreshold(l, 0.33), true)
	if first.Refused != "" || !first.Saved {
		t.Fatalf("the first save should have written: %+v", first)
	}
	// The half Update does: the saved outcome carries the live-Config mutation,
	// and the second `y` is a no-op only once that has run (the file was already
	// written when commit returned). A test that skipped it would be re-discovering
	// the deferred write rather than testing idempotence.
	if first.CommitLive == nil {
		t.Fatal("the first save returned no CommitLive, so nothing can bring the live Config up to date")
	}
	first.CommitLive()
	bakBefore, err := os.ReadFile(first.BackupPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", first.BackupPath, err)
	}
	statBefore, err := os.Stat(first.BackupPath)
	if err != nil {
		t.Fatalf("Stat(%s): %v", first.BackupPath, err)
	}
	afterFirst := planTreePaths(t, f.root)

	// The same edit again: the live Config took the values on the first save, so
	// the staged copy differs from nothing.
	second := l.commit(editedThreshold(l, 0.33), true)
	if second.Refused != "" {
		t.Fatalf("the second identical commit was refused: %q", second.Refused)
	}
	if second.Saved || second.WrittenPath != "" || second.BackupPath != "" {
		t.Errorf("the second identical commit wrote: Saved=%v Written=%q Backup=%q", second.Saved, second.WrittenPath, second.BackupPath)
	}
	if len(second.Advisories) == 0 || !strings.Contains(second.Advisories[0], planNoChangesSummary) {
		t.Errorf("Advisories = %v, want the no-changes summary first", second.Advisories)
	}

	bakAfter, err := os.ReadFile(first.BackupPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", first.BackupPath, err)
	}
	if !bytes.Equal(bakBefore, bakAfter) {
		t.Error("a no-op save rewrote the backup, which stopped holding the previous file")
	}
	statAfter, err := os.Stat(first.BackupPath)
	if err != nil {
		t.Fatalf("Stat(%s): %v", first.BackupPath, err)
	}
	if !statBefore.ModTime().Equal(statAfter.ModTime()) || statBefore.Size() != statAfter.Size() {
		t.Errorf("a no-op save touched the backup: mtime %v -> %v, size %d -> %d",
			statBefore.ModTime(), statAfter.ModTime(), statBefore.Size(), statAfter.Size())
	}
	missing, added := pathDiff(afterFirst, planTreePaths(t, f.root))
	if len(missing) != 0 || len(added) != 0 {
		t.Errorf("a no-op save changed the tree: -%v +%v", missing, added)
	}
}

// TestCommitWarnsAboutKeysASaveDrops is the price of having one writer, shown on
// the editor's own save: a key late does not declare does not survive a
// whole-document rewrite, so the user hears it from the screen that did it, in
// `late config sync`'s words. (Same approach as
// TestConfigSyncWarnsAboutDroppedUnknownKeys: assert the sentence AND that the
// key really is gone, because a warning about a delete that did not happen is
// its own lie.)
func TestCommitWarnsAboutKeysASaveDrops(t *testing.T) {
	f := newLiveWriteFixture(t, `{
  "theme": "gruvbox",
  "totally-new-option": "yes",
  "compaction-threhsold": 0.4,
  "compaction-mode": "shadow",
  "compaction-threshold": 0.42
}`)
	// The probe the save runs reads the USER config file, which for this fixture
	// IS the destination; state that, so a future project-layer save cannot
	// quietly make this assertion about a different file.
	keys, probeErr := appconfig.UnknownTopLevelKeys()
	if probeErr != nil || len(keys) != 2 {
		t.Fatalf("UnknownTopLevelKeys() = (%v, %v), want the two doomed keys", keys, probeErr)
	}

	l := f.holder(t)
	d := l.draft()
	d.MaxElidePercent = 61
	out := l.commit(d, true)
	if out.Refused != "" || !out.Saved {
		t.Fatalf("the save should have written: %+v", out)
	}

	joined := strings.Join(out.Advisories, "\n")
	want := "warning: saving drops keys late does not know: compaction-threhsold, totally-new-option"
	if !strings.Contains(joined, want) {
		t.Errorf("advisories %q must contain %q", joined, want)
	}
	if strings.Contains(joined, "unknown-key check was unavailable") {
		t.Errorf("a probe that worked must never be reported as unavailable: %q", joined)
	}

	raw, err := os.ReadFile(f.configPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", f.configPath, err)
	}
	for _, doomed := range []string{"totally-new-option", "compaction-threhsold"} {
		if strings.Contains(string(raw), doomed) {
			t.Errorf("%s survived the write, so the warning was about nothing", doomed)
		}
	}
	if !strings.Contains(string(raw), `"theme"`) {
		t.Errorf("a declared key the editor never shows was dropped:\n%s", raw)
	}
}

// TestCommitNamesTheFlagThatStillOwnsTheValue is the second half of the honesty
// pair: a knob a startup flag owns was saved correctly and is STILL not in
// effect for the rest of this run. Only for a key the draft actually edited —
// an override on a row nobody touched is trivia about a file that did not
// change.
func TestCommitNamesTheFlagThatStillOwnsTheValue(t *testing.T) {
	t.Run("the edited key carries the advisory", func(t *testing.T) {
		f := newLiveWriteFixture(t, liveSeedJSON)
		l := f.holder(t)
		knobs := l.knobState()
		knobs.flagOverrides = []string{planKeyThreshold}
		l.setKnobs(knobs)

		d := l.draft()
		d.Threshold = 0.33
		out := l.commit(d, true)
		if out.Refused != "" {
			t.Fatalf("a durable save was refused: %q", out.Refused)
		}
		want := fmt.Sprintf(commitAdvisoryFlagOverride, planKeyThreshold)
		if !slices.Contains(out.Advisories, want) {
			t.Errorf("advisories %q must contain %q", out.Advisories, want)
		}
	})

	t.Run("an unrelated edit does not", func(t *testing.T) {
		f := newLiveWriteFixture(t, liveSeedJSON)
		l := f.holder(t)
		knobs := l.knobState()
		knobs.flagOverrides = []string{planKeyThreshold}
		l.setKnobs(knobs)

		d := l.draft()
		d.ProtectedFloor = 9
		out := l.commit(d, true)
		if out.Refused != "" {
			t.Fatalf("a durable save was refused: %q", out.Refused)
		}
		for _, advisory := range out.Advisories {
			if strings.Contains(advisory, planKeyThreshold) {
				t.Errorf("advisory %q names a key this edit never touched", advisory)
			}
		}
		if slices.Contains(out.Advisories, fmt.Sprintf(commitAdvisoryFlagOverride, planKeyThreshold)) {
			t.Error("the flag-override advisory fired for an unrelated edit")
		}
	})
}

// TestCommitArmsAndDisarmsRelocationKeepingTheTools covers decision D7 from both
// sides of the switch. Arming registers expand and recall on the ROOT registry
// (children inherit it); disarming stops new elision but must NOT unregister
// them, because a live history already carries [[elided id=…]] pointers and the
// only way back to their originals is those two tools. Re-arming is idempotent
// because the registry is keyed by name — so presence is the assertion, not a
// count.
func TestCommitArmsAndDisarmsRelocationKeepingTheTools(t *testing.T) {
	f := newLiveWriteFixture(t, liveSeedJSON)
	pipeline := compaction.NewOfflinePipeline(compaction.PipelineOptions{})
	registry := common.NewToolRegistry()
	sess := newLiveTestSession(t)
	r := resolveCompactionKnobsFrom(f.cfg)
	l := newLiveCompaction(f.cfg, f.env, r.mode, r.threshold)
	l.attach(pipeline, compaction.NewStore(), sess, registry, "typesafe", false, "", nil)

	armed := func() bool { return pipeline.Status().RelocationArmed }
	registered := func(name string) bool { return registry.Get(name) != nil }

	if armed() || registered("expand") || registered("recall") {
		t.Fatal("the fixture starts armed or registered; the test would assert nothing")
	}

	// shadow -> enabled: relocation armed, tools registered.
	d := l.draft()
	d.Mode = appconfig.CompactionModeEnabled
	out := l.commit(d, false)
	if out.Refused != "" {
		t.Fatalf("an enabled apply on a wired run was refused: %q", out.Refused)
	}
	if !armed() {
		t.Error("an enabled commit did not arm relocation")
	}
	if !registered("expand") || !registered("recall") {
		t.Errorf("expand/recall not registered after an enabled commit: %v", registryNames(registry))
	}

	// enabled -> shadow: disarmed, tools KEPT (D7).
	d = l.draft()
	d.Mode = appconfig.CompactionModeShadow
	out = l.commit(d, false)
	if out.Refused != "" {
		t.Fatalf("a shadow apply was refused: %q", out.Refused)
	}
	if armed() {
		t.Error("an enabled->shadow commit left relocation armed")
	}
	if !registered("expand") || !registered("recall") {
		t.Errorf("an enabled->shadow commit unregistered the tools that resolve the pointers already in this history (D7): %v", registryNames(registry))
	}

	// enabled again: still exactly one entry per name (Register overwrites), and
	// armed once more.
	d = l.draft()
	d.Mode = appconfig.CompactionModeEnabled
	if out = l.commit(d, false); out.Refused != "" {
		t.Fatalf("the second enabled apply was refused: %q", out.Refused)
	}
	if !armed() {
		t.Error("re-arming did not take")
	}
	if names := registryNames(registry); len(names) != 2 {
		t.Errorf("the registry holds %v after three commits, want expand and recall once each", names)
	}
}

// TestCommitOutcomeCarriesTheAppliedModeOnARefusedSave is what the TUI reads:
// the hot-apply half of a commit really happened even when the save half was
// refused, so Mode/Applies/Autocompact must describe the mode now in force and
// not go blank because WrittenPath stayed empty.
//
// FINDING (pinned as behaviour): Outcome.Refused and Outcome.Applied are
// simultaneously set on this path, which the field docs describe as separate
// facts but which the editor's renderer may read as "nothing happened". The
// test asserts the pair the code is designed to produce, and the report names
// the string the renderer has to show beside it.
func TestCommitOutcomeCarriesTheAppliedModeOnARefusedSave(t *testing.T) {
	f := newLiveWriteFixture(t, liveSeedJSON)
	pipeline := compaction.NewOfflinePipeline(compaction.PipelineOptions{})
	registry := common.NewToolRegistry()
	r := resolveCompactionKnobsFrom(f.cfg)
	// An EPHEMERAL destination: the apply happens, the save is refused. The
	// measurement is built BEFORE the holder because the holder takes its
	// Environment at construction — the same ordering main() has.
	env := f.env
	env.Durability = configenv.EphemeralCopy
	if i, ok := layerIndex(env, configenv.LayerUser); ok {
		env.Layers[i].Writable = false
	}
	l := newLiveCompaction(f.cfg, env, r.mode, r.threshold)
	l.attach(pipeline, compaction.NewStore(), newLiveTestSession(t), registry, "typesafe", false, "", nil)

	var pushed []string
	l.setPush(func(mut func(*tui.CompactionFacts)) {
		facts := tui.CompactionFacts{Mode: appconfig.CompactionModeShadow, Runs: 3}
		mut(&facts)
		pushed = append(pushed, facts.Mode)
	})

	d := l.draft()
	d.Mode = appconfig.CompactionModeEnabled
	d.Autocompact = true
	d.AutocompactPercent = 88
	// The row stays on the user layer on purpose: an EphemeralCopy environment
	// would default draft().Layer to the project file (EditThis' answer), and the
	// refusal this case is about is the one the USER layer earns.
	d.Layer = string(configenv.LayerUser)
	out := l.commit(d, true)

	if out.Refused == "" {
		t.Fatal("the save was supposed to be refused by the ephemeral destination")
	}
	if !out.Applied {
		t.Error("Applied = false, but the hot-apply half really happened")
	}
	if out.Mode != appconfig.CompactionModeEnabled {
		t.Errorf("Outcome.Mode = %q, want the mode now in force (enabled) — this is the value the footer's Mode row and the draft's Mode row are set from", out.Mode)
	}
	if !out.Applies {
		t.Error("Outcome.Applies = false for an enabled mode; the 413 payload-recovery gate keys off it")
	}
	if !out.Autocompact || out.AutocompactPercent != 88 {
		t.Errorf("Outcome.Autocompact* = (%v, %d), want (true, 88) on a save-refused-but-applied path", out.Autocompact, out.AutocompactPercent)
	}
	if out.Saved || out.WrittenPath != "" || out.BackupPath != "" {
		t.Errorf("a refused save reported Saved=%v Written=%q Backup=%q", out.Saved, out.WrittenPath, out.BackupPath)
	}
	if got := l.snapshot().mode; got != appconfig.CompactionModeEnabled {
		t.Errorf("the holder says %q while the outcome says %q", got, out.Mode)
	}
	if got := pipeline.Status().RelocationArmed; !got {
		t.Error("the pipeline was never re-applied on this path")
	}
	if len(pushed) != 1 || pushed[0] != appconfig.CompactionModeEnabled {
		t.Errorf("the footer push = %v, want one push of the new mode", pushed)
	}
}

// TestCommitSavesOnAnUnwiredHolderThatWasGivenEnvAndConfig is the regression
// guard for the false "no config directory could be resolved" diagnosis.
//
// The Environment and the Config used to travel into the holder through attach(),
// which lives inside main()'s pipeline block. So a run that built no pipeline —
// `-compaction-mode off`, or `shadow`/`enabled` with nothing that could resolve
// a scorer — reached SAVE with a zero Environment and a nil Config, resolved no
// destination, and was told its config directory could not be resolved. That is
// a claim about the user's filesystem main() had already disproved: configEnv is
// measured and the config is loaded unconditionally, long before the pipeline
// decision. Both values are now construction arguments, and construction is the
// one step every run takes.
//
// THE HOLDER HERE IS THEREFORE NEVER attach()ed — that call is the pipeline
// block's step, and this run never reached it — and both halves of the new
// contract are asserted, because either one alone can regress quietly:
//
//   - the SAVE works: the non-pipeline row lands, the file is 0600, and the file
//     that was already there is backed up (a real destination is a real
//     destination, and `y` onto it takes a .bak);
//   - a pipeline-dependent LIVE apply is STILL refused, by row name, writing
//     nothing: reaching construction does not wire a run, and `wired()` is what
//     says so.
func TestCommitSavesOnAnUnwiredHolderThatWasGivenEnvAndConfig(t *testing.T) {
	f := newLiveWriteFixture(t, liveSeedJSON)
	r := resolveCompactionKnobsFrom(f.cfg)
	l := newLiveCompaction(f.cfg, f.env, r.mode, r.threshold)

	// Non-vacuity, in the order the two facts matter: no pipeline (so every
	// refusal rule about the gate still applies) and a real measurement plus a
	// real document (so the save rules no longer apply).
	if l.wired() {
		t.Fatal("the fixture built a pipeline; this test is about the run that never reached attach()")
	}
	if !l.hasEnvironment() {
		t.Fatal("the holder has no Environment: an unwired run would be back to reporting that no config directory exists")
	}
	if got := l.draft().AutocompactPercent; got != 90 {
		t.Fatalf("draft().AutocompactPercent = %d, want the seed's 90: the Config handed to the constructor is not reaching draft()", got)
	}

	// --- the save: a non-pipeline row, persisted ----------------------------
	d := l.draft()
	d.AutocompactPercent = 75
	out := l.commit(d, true)
	if out.Refused != "" {
		t.Fatalf("an unwired run with a measured environment and a real config refused to save: %q", out.Refused)
	}
	if !out.Applied || !out.Saved {
		t.Fatalf("Applied=%v Saved=%v, want both: the row is a Model field the auto-trigger reads, and this destination is durable", out.Applied, out.Saved)
	}
	if out.WrittenPath != f.configPath {
		t.Errorf("WrittenPath = %q, want %s", out.WrittenPath, f.configPath)
	}
	if out.BackupPath != f.configPath+".bak" {
		t.Fatalf("BackupPath = %q, want %s.bak: the destination already existed, so this save had a previous file to protect", out.BackupPath, f.configPath)
	}
	for _, path := range []string{f.configPath, out.BackupPath} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("Stat(%s): %v", path, err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s is mode %O, want 0600 (a config carries model keys)", path, info.Mode().Perm())
		}
	}
	raw, err := os.ReadFile(f.configPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", f.configPath, err)
	}
	var written map[string]any
	if err := json.Unmarshal(raw, &written); err != nil {
		t.Fatalf("the written file does not parse: %v\n%s", err, raw)
	}
	if written["jev-autocompact-percent"] != 75.0 {
		t.Errorf("jev-autocompact-percent = %v, want the drafted 75", written["jev-autocompact-percent"])
	}
	if written[planKeyThreshold] != 0.42 {
		t.Errorf("compaction-threshold = %v, want the untouched 0.42: an unwired save must not rewrite gate rows it never edited", written[planKeyThreshold])
	}
	// One new path, the backup — no second file, no directory.
	_, added := pathDiff(f.baseline, planTreePaths(t, f.root))
	if len(added) != 1 || added[0] != f.configPath+".bak" {
		t.Errorf("the save created %v, want only %s.bak", added, f.configPath)
	}
	afterSave := planTreePaths(t, f.root)

	// --- the LIVE apply that must still be refused --------------------------
	d = l.draft()
	d.Threshold = 0.2
	out = l.commit(d, true)
	if out.Refused == "" {
		t.Fatal("a gate row applied on a run with no pipeline: reaching construction must not wire a run that attach() never touched")
	}
	for _, want := range []string{planKeyThreshold, "no compaction pipeline", "nothing was changed"} {
		if !strings.Contains(out.Refused, want) {
			t.Errorf("refusal %q must contain %q", out.Refused, want)
		}
	}
	// THE FALSE DIAGNOSIS, spelled out as an assertion: the reason this run
	// cannot apply the row is that it built no pipeline, never that its config
	// directory is missing — that directory exists, and the save above just
	// wrote into it.
	for _, blame := range []string{"could be resolved", "no config directory"} {
		if strings.Contains(out.Refused, blame) {
			t.Errorf("refusal %q says %q, which blames the filesystem for a wiring fact and contradicts the save two lines above", out.Refused, blame)
		}
	}
	if out.Applied || out.Saved {
		t.Errorf("a refused live apply reports Applied=%v Saved=%v", out.Applied, out.Saved)
	}
	if got := l.snapshot().threshold; got != r.threshold {
		t.Errorf("the refused apply moved the holder's threshold to %v, want the applied %v", got, r.threshold)
	}
	// Nothing was written or created by the refusal, so the tree is exactly what
	// the successful save left behind.
	if missing, added := pathDiff(afterSave, planTreePaths(t, f.root)); len(missing) != 0 || len(added) != 0 {
		t.Errorf("the refused apply changed the tree: missing %v added %v", missing, added)
	}

	// compaction-handoff-percent is independent of the compaction scorer pipeline:
	// editing and saving it succeeds even on an unwired ("off") holder.
	d = l.draft()
	d.HandoffPercent = 75
	out = l.commit(d, false)
	if out.Refused != "" || !out.Applied || out.HandoffPercent != 75 || l.handoffPercentValue() != 75 {
		t.Fatalf("handoffPercent edit on unwired holder failed: out=%+v live=%d", out, l.handoffPercentValue())
	}
}

// --- helpers ---------------------------------------------------------------

// editedThreshold is the draft a test commits when it wants the SAME edit twice:
// re-derived from the holder rather than held across the first commit, which is
// what makes TestCommitIsIdempotent a claim about a repeated `y` rather than
// about a reused value.
func editedThreshold(l *liveCompaction, v float64) tui.CompactionDraft {
	d := l.draft()
	d.Threshold = v
	return d
}

// newLiveTestSession is the session armRelocationTools needs (it reads
// sess.CompactionTask through the recall tool). compactionTestSession from
// compaction_runner_test.go is the package's one session fixture and already
// sandboxes session.SessionDir, so the history file it names lives in a temp
// dir; the session is never saved by these tests.
func newLiveTestSession(t *testing.T) *session.Session {
	t.Helper()
	return compactionTestSession(t, filepath.Join(t.TempDir(), "live-history.json"))
}

func registryNames(registry *common.ToolRegistry) []string {
	var names []string
	for _, tool := range registry.All() {
		names = append(names, tool.Name())
	}
	return names
}

func layerIndex(env configenv.Environment, layer configenv.Layer) (int, bool) {
	for i, li := range env.Layers {
		if li.Layer == layer {
			return i, true
		}
	}
	return 0, false
}

// --- the subagent continuation-summary gates (cmd/late side) ----------------

// summaryTestBool hands a table a *bool for the tri-state `subagent-summary`
// key. It is local to this file rather than a shared boolAddr so the file
// compiles independently of whatever another file in the package happens to
// define.
func summaryTestBool(b bool) *bool { return &b }

// TestSubagentSummaryFeatureGates pins the two PURE decisions that stand between
// a subagent and a paid continuation digest: WHETHER the stage may run at all,
// and WHICH model pays for it.
//
// The "may it run" question has exactly one answer in the program —
// subagentSummaryEnabled — because the startup notice and the hook installation
// both read it, so the line the user is shown can never disagree with the hook
// that was actually wired. A second call site that re-derived the rule would be
// free to get nil-was-false wrong, and every unset config in the field would
// silently flip off.
//
// Both UNSET cases are the load-bearing ones: a nil config and an absent key are
// the state every existing config file is in, and an empty `summary-model` is
// what every existing run does, so those rows describe real behaviour rather
// than a hypothetical — and continuationSummaryModel's fallback is the expensive
// case (the digest re-reads the history it is condensing inside the turn that is
// already the costly one), which is exactly why the named model wins.
func TestSubagentSummaryFeatureGates(t *testing.T) {
	enabledCases := []struct {
		name string
		cfg  *appconfig.Config
		want bool
	}{
		// nil is a real state, not paranoia: a run that never loaded a config
		// still has to answer this, and the accessor's contract is nil-means-on.
		{"a nil config is on", nil, true},
		{"an absent key is on", &appconfig.Config{}, true},
		{"an explicit true is on", &appconfig.Config{SubagentSummary: summaryTestBool(true)}, true},
		{"an explicit false is off", &appconfig.Config{SubagentSummary: summaryTestBool(false)}, false},
	}
	for _, tc := range enabledCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := subagentSummaryEnabled(tc.cfg); got != tc.want {
				t.Errorf("subagentSummaryEnabled(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}

	const agentModel = "the-agents-own-model"
	modelCases := []struct {
		name  string
		named string
		want  string
	}{
		{"unset falls back to the agent's model", "", agentModel},
		// Whitespace-only is how an unset key looks after a hand edit, and the
		// trim is what stops a digest request naming " " as its model.
		{"blank falls back to the agent's model", "   ", agentModel},
		{"a named model wins", "cheap-model", "cheap-model"},
	}
	for _, tc := range modelCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := continuationSummaryModel(tc.named, agentModel); got != tc.want {
				t.Errorf("continuationSummaryModel(%q, %q) = %q, want %q", tc.named, agentModel, got, tc.want)
			}
		})
	}
}

// TestSubagentSummaryStartupLine pins what the user is told about the
// continuation stage at startup.
//
// The disabled case must be the EMPTY string rather than a line saying "off":
// the caller prints whatever it is handed, so any non-empty answer for a stage
// that will never run advertises spend to a user who switched it off.
//
// The enabled case is checked twice on purpose. The exact string pins the
// wording; the second case hands in a config that says 85 and requires 85 back,
// which is the only assertion here proving the percent is READ from the config
// rather than baked into the format. That is the whole reason `percent` is a
// parameter of subagentSummaryStartupLine instead of a literal — a re-typed 70
// would keep advertising 70 to a user who configured something else, and the
// wording test above would still pass.
func TestSubagentSummaryStartupLine(t *testing.T) {
	if got := subagentSummaryStartupLine(false, (&appconfig.Config{}).ResolveSubagentSummaryPercent()); got != "" {
		t.Errorf("the disabled startup line = %q, want the empty string", got)
	}

	const wantDefault = "subagent continuation summaries: on (at 70% of context)\n"
	if got := subagentSummaryStartupLine(true, (&appconfig.Config{}).ResolveSubagentSummaryPercent()); got != wantDefault {
		t.Errorf("the default startup line = %q, want %q", got, wantDefault)
	}

	configured := &appconfig.Config{SubagentSummaryPercent: 85}
	line := subagentSummaryStartupLine(subagentSummaryEnabled(configured), configured.ResolveSubagentSummaryPercent())
	if !strings.Contains(line, "85") {
		t.Errorf("the startup line %q does not carry the configured percent 85", line)
	}
	if strings.Contains(line, "70") {
		t.Errorf("the startup line %q still advertises the default 70 to a config that says 85", line)
	}
}

// TestDraftModelCarriesThePinnedId pins the /compaction scorer model cell to
// pipeline.Status().Model: the id the editor shows has to be the id the request
// bytes carry, which is the whole point of pinning one.
func TestDraftModelCarriesThePinnedId(t *testing.T) {
	f := newPlanWriteFixture(t, liveSeedJSON)
	cfg := mustLiveSeedConfig(t, f.configPath)
	r := resolveCompactionKnobsFrom(cfg)

	pipeline := compaction.NewPipeline(compaction.ResolvedBackend{
		Backend: compaction.Backend{Name: "openrouter", URL: "http://127.0.0.1:1/decisions", Model: "~typesafe/jev-lts"},
	}, "", nil, compaction.PipelineOptions{})
	if got := pipeline.Status().Model; got != "~typesafe/jev-lts" {
		t.Fatalf("fixture bug: the pipeline reports Status().Model %q", got)
	}

	l := newLiveCompaction(cfg, f.durableHost(), r.mode, r.threshold)
	l.attach(pipeline, compaction.NewStore(), nil, nil, pipeline.Status().Backend,
		false, pipeline.Status().Model, nil)
	if got := l.draft().Model; got != "~typesafe/jev-lts" {
		t.Errorf("draft().Model = %q, want the pinned id the pipeline reports", got)
	}
}
