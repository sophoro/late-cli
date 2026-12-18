// compaction_live.go is the seam between a RUNNING `late` process and its
// compaction knobs.
//
// WHY THIS FILE EXISTS. Before it, every compaction knob was read exactly once
// at startup into main()'s locals, baked into one compaction.GateConfig value,
// and then captured BY VALUE inside the two history-compaction closures
// (shadow bool, threshold float64, gate *GateConfig). Nothing outside main()
// could reach them, so no edit could take effect without a restart — and the
// one value that WAS shared, the *GateConfig, was read unguarded by
// session.CompactContext from executor goroutines, so it could not safely be
// mutated in place either.
//
// liveCompaction replaces both. After startup it is the single source of truth
// for what a running process applies: the history walk and the executor guard
// read a SNAPSHOT per invocation, and the pipeline is re-applied through
// ApplyGateConfig. That is what lets an edit reach the root agent AND every
// subagent without a restart — subagents keep no compaction state of their own;
// they share the process-global executor hooks (executor.SetToolResultCompactor,
// executor.SetContextCompactor), so mutating the shared pipeline and this holder
// is the whole propagation. There is nothing to iterate over per child.
//
// Handing each walk its own snapshot copy is also what closes the pre-existing
// race above: a per-call local cannot be mutated under a reader.
//
// internal/compaction is deliberately untouched (plan D6): ApplyGateConfig,
// EnableRelocation, Status and publishStatus are already safe for concurrent
// re-application, so the engine's clamping semantics, the shadow log and every
// engine test stay exactly as they are.
//
// THE TWO HALVES OF THIS FILE'S DATA, and which sibling reads them: this file
// is the APPLIED state (snapshot/knobState/set), and compaction_live_tui.go is
// the EDIT path built on it (draft/commit) — the editor's whole save-and-apply
// route, including the one place a running process writes config.json. The
// split is by contract, not by size: nothing in either file may reach for the
// environment or the config file, which is why main()'s Environment and Config
// are handed in at CONSTRUCTION (newLiveCompaction, the one call every run
// reaches) and only the pipeline-era handles — pipeline, store, session,
// registry, backend name, shadow log — arrive later through attach.
package main

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"sync"

	"late/internal/common"
	"late/internal/compaction"
	appconfig "late/internal/config"
	"late/internal/configenv"
	"late/internal/session"
	"late/internal/tui"
)

// liveCompaction holds the compaction settings a RUNNING process applies.
//
// After startup it is the single source of truth for what this process does
// with compaction: the history walk (/jev-compact-context and the auto-trigger)
// and the executor's context guard read a snapshot PER INVOCATION, and the
// pipeline is re-applied through ApplyGateConfig. That is what lets a settings
// edit reach the root agent and every subagent without a restart, because
// subagents keep no compaction state of their own — they share the
// process-global executor hooks — so one mutation here plus one ApplyGateConfig
// call is all the propagation there is.
type liveCompaction struct {
	// mu guards mode/threshold/gate/retrieval only. Those four are the applied
	// state a history walk or an admission pass reads, and they are the state a
	// live edit replaces, so they are read and written under this lock. The
	// fields below it are wired once by main() before tea.NewProgram runs, and
	// the goroutines that read them (the TUI loop, the bootstrap goroutine, the
	// startup probe) all start after that — the same happens-before argument
	// main.go uses for diagSink and compactionPush. A live edit that ever
	// mutates one of them has to widen this comment and the lock with it.
	//
	// TWO things below the lock are still mutated once the program is running,
	// and this is that widening: commit() writes the COMPACTION/AUTOCOMPACT
	// fields of appConfig (never the pointer itself, and never another key) once
	// a save has succeeded, and moves toolsRegistered when it arms relocation.
	// toolsRegistered moves on the COMMIT's command goroutine — `a`/`y` return a
	// tea.Cmd and the commit runs on it (internal/tui/update.go's applyCommit) —
	// with no lock, exactly as it did before the editor existed. The appConfig
	// fields do NOT: that mutation is handed back to the Update goroutine as
	// outcome.CommitLive, so the Config keeps exactly one writer (the theme,
	// /infobar, /timestamps and /model writers are all on Update). Neither is
	// under this mutex, and the lock's own guarantee is untouched by either: what
	// a walk or an admission reads is the four fields above, and a commit
	// replaces those only through set()/setKnobs, both under this lock. Of the
	// other readers of that Config, main's model-pick closure runs on Update and
	// the subagent spawn closure on tool goroutines, and what they read is model
	// and tool keys, which no draft touches; the out.CommitLive assignment in
	// compaction_live_tui.go keeps the honest account of what DOES overlap.
	// env, push, diag and shadowLog stay write-once before the program runs, and
	// appConfig's pointer never moves after newLiveCompaction.
	mu             sync.Mutex
	mode           string // resolved, post-fallback: the enabled->shadow downgrade already happened
	threshold      float64
	gate           compaction.GateConfig
	retrieval      bool
	handoffPercent int
	// minFreedPercent is the effective compaction-min-freed-percent floor: the
	// smallest percentage of the model's context window a guard-mediated
	// compaction pass must reclaim before another pass — or a retried request —
	// is worth the prompt-cache break that pass already caused.
	//
	// It sits HERE, beside handoffPercent, and deliberately OUTSIDE
	// liveCompactionState/snapshot(): it is not applied state a history walk or
	// an admission pass reads, so copying it into every snapshot would clone a
	// value nobody consumes. It reaches the executor the same way handoffPercent
	// does — through a process-global provider closure that calls
	// minFreedPercentValue() on each lookup, which is also why it is guarded by
	// mu rather than by the snapshot discipline above.
	minFreedPercent int

	pipeline *compaction.Pipeline // nil ⇒ no live apply (see draft/commit)
	store    *compaction.Store
	// backend is the scorer this process actually scores with, and it is the
	// SAME string the footer chip renders (pipeline.Status().Backend), because
	// attach takes it from there: the editor's compaction-backend row and the
	// status bar are one fact about one run, and deriving the holder's copy
	// from the resolved *ResolvedBackend instead left it blank on the offline
	// scripted path — "none resolved" on the row next to "offline" in the bar.
	// "" therefore means exactly one thing: nothing resolved.
	backend string
	// model is the decisions model id the footer and the editor show, taken
	// from pipeline.Status().Model by attach for the same reason the name is:
	// one run must not be able to show two scorer models. "" means this run has
	// no scorer model at all (offline or stale), which the row renders as n/a.
	model   string
	offline bool

	// env is main()'s ONE already-measured configenv.Detect() result, handed in
	// at construction so EVERY run — including one that builds no pipeline — can
	// name and vet a write destination (compactionDestination,
	// syncDestinationFate, notDurableRefusal, syncGitGuard, applyScopeFooter)
	// without asking the environment again.
	//
	// HARD INVARIANT, and it is the reason this is a field rather than a call:
	// NOTHING reachable from anything that reads this value may call
	// configenv.Detect() or appconfig.LoadConfig() — and that covers every line
	// of both draft(), which runs on the TUI's Update goroutine as the editor
	// opens, and commit(), which runs on its own command goroutine (see
	// internal/tui/update.go's applyCommit). The invariant is about the work, not
	// the thread, so it survives that split unchanged.
	// Detect measures writability by CREATING and UNLINKING a probe file in the
	// config directory, and LoadConfig CREATES a default config.json when the
	// file is missing; a screen the user opens to LOOK at their settings would
	// otherwise write to the filesystem — materialising the very file it is
	// about to refuse to save — on a path taken per keypress. main.go measures
	// once, next to its own LoadConfig, and passes the measurement down.
	env configenv.Environment
	// shadowLog is the outcome log main() opened at startup, kept because the
	// live path can arm relocation long after that block ran: a store opened
	// there without the log silently stops recording expand outcomes, which is
	// the ledger -replay-shadow and the false-negative rate read. nil means
	// startup could not open one, and a live-armed store degrades exactly as
	// startup's did. Like env it is a process HANDLE, not a knob: no edit
	// changes it.
	shadowLog *compaction.ShadowLog
	// appConfig is main()'s OWN *Config pointer — not a copy — handed in at
	// construction (the Config LoadConfig returned exists on every path, so an
	// unwired run still has the document a save stages onto). It is what makes a
	// saved edit land on the config the rest of the process reads instead of on a
	// parallel one that only this file believes. commit() writes onto it only
	// after SaveConfigTo's rename succeeded, and only through
	// applyDraftToConfig, so the bytes and the in-memory values cannot disagree
	// (the same commit-last discipline applySetupPlan uses) — and it does NOT do
	// that on the command goroutine: the mutation travels back to the TUI as
	// outcome.CommitLive and runs on Update, where every other writer of this
	// struct lives. draft() reads it on the Update goroutine, and so does
	// main()'s model-pick closure; the subagent spawn closure reads it on tool
	// goroutines, which is the pre-existing mismatch this does not resolve. What
	// the deferral does and does not put in flight is stated at the
	// out.CommitLive assignment in compaction_live_tui.go.
	appConfig *appconfig.Config

	// knobs is the resolved snapshot this holder was built from — the same
	// resolvedCompactionKnobs the setup planner reads — so the startup gate and
	// any later gate are assembled from one carrier (compactionGateFrom) rather
	// than from main()'s locals. It is written at construction and once more by
	// applyStartupKnobs, both on main()'s goroutine before any reader exists; a
	// live edit replaces the gate (and reads the carrier) under mu instead —
	// and stores the carrier it applied back here (setKnobs), so the next
	// draft() shows what this process is applying rather than what startup
	// resolved.
	knobs resolvedCompactionKnobs

	sess     *session.Session
	registry *common.ToolRegistry
	// push is main()'s facts push (pushCompaction), handed over by setPush
	// rather than by attach because it cannot be captured that early. commit()
	// reads it to refresh the footer's Mode row; nil means the footer refreshes
	// on the next pipeline status instead.
	push func(mut func(*tui.CompactionFacts))
	// diag is main()'s mid-session diagnostics sink, handed over by setDiag for
	// the same reason push is. It exists because commit() can open the record
	// store long after startup, and that path's warnings must not be raw
	// `fmt.Fprintf(os.Stderr, …)` writes: inside the TUI's alternate screen
	// they paint over the display, which is exactly why diagSink exists.
	// Write-once before the program runs, like every field above, and read only
	// by commit() — on that commit's command goroutine, not on Update.
	diag func(msg string)

	// toolsRegistered records whether the relocation-facing tools (expand,
	// recall) have been registered on the root registry. It exists because they
	// are never unregistered (D7: disabling relocation on an enabled→shadow
	// switch must not orphan the [[elided …]] pointers already written into a
	// live history), so "armed" is a fact about this process, not about the
	// current mode.
	toolsRegistered bool
}

// liveCompactionState is one invocation's view of the applied settings: the
// value a history walk or the executor guard builds its parameters from, so a
// walk never reads mutable holder state while it runs.
//
// gate is a COPY, not the holder's own config — see snapshot.
type liveCompactionState struct {
	mode string
	// shadow is derived, not stored: it is exactly the flag main.go passed to
	// the runner before the holder existed, `mode != "enabled"`. Deriving it
	// here keeps a live mode edit from applying a new mode while an old shadow
	// flag is still sitting in a closure.
	shadow    bool
	threshold float64
	gate      compaction.GateConfig
}

// newLiveCompaction builds the holder for a startup that resolved `mode` and
// `threshold` for `cfg`, measured in the environment `environment`.
//
// Everything else comes from resolveCompactionKnobsFrom, i.e. from the same
// resolvers the setup planner reads, so the process and the planner cannot
// disagree about a knob. The two arguments are the flag-aware values main.go
// already folded precedence into: config.json cannot know that
// -compaction-mode or an explicitly passed -compaction-threshold overrode it.
// That is the same four-field rule main.go's setup dispatch follows — mode,
// threshold, flagOverrides, backendErr are the ONLY things layered on top of the
// shared snapshot — and here only the first two can apply, because a flag
// override and a backend question are reported by the planner, not applied by
// the runtime. So exactly these two fields of the snapshot are overwritten, and
// the stored gate is built from the overwritten result (never from the
// config-only one).
//
// `environment` and `cfg` are CONSTRUCTION arguments and NOT attach() ones, and
// that split is the whole point, not tidiness. attach runs only inside main()'s
// pipeline block, so a run with `-compaction-mode off` — or one that resolved no
// scorer — never reaches it; when these two travelled with attach, such a run
// held a zero Environment and a nil Config, its editor resolved no destination,
// and SAVE answered "no config directory or workspace could be resolved". That
// is a FALSE diagnosis: the directory exists, because main() measures configEnv
// and loads the config unconditionally, long before the pipeline decision. The
// Environment and the Config are not pipeline handles; they are what a save
// needs to NAME a file and to stage a document, and construction is the only
// point every run reaches. So an unwired run saves (the editor's non-pipeline
// rows persist), while a pipeline-dependent LIVE apply is still refused by
// `wired()`, which attach alone decides.
//
// THE ORDERING INVARIANT, restated where the field is filled: `environment` is
// main()'s single already-measured configenv.Detect() value — main.go's
// `configEnv := configenv.Detect()` sits above this call — and `cfg` is the
// Config its LoadConfig returned. Nothing here, and nothing reachable from any
// reader of these two fields, may call configenv.Detect() or
// appconfig.LoadConfig(): Detect creates and unlinks a probe file in the config
// directory and LoadConfig CREATES a default config.json, so re-asking would
// write to disk from a screen whose promise is that it writes only behind
// commit()'s refusal matrix.
func newLiveCompaction(cfg *appconfig.Config, environment configenv.Environment, mode string, threshold float64) *liveCompaction {
	r := resolveCompactionKnobsFrom(cfg)
	r.mode = mode
	r.threshold = threshold
	hp, _ := appconfig.ResolveCompactionHandoffPercent(cfg)
	mp, _ := appconfig.ResolveCompactionMinFreedPercent(cfg)
	return &liveCompaction{
		mode:            r.mode,
		threshold:       r.threshold,
		gate:            compactionGateFrom(r),
		retrieval:       r.retrieval,
		handoffPercent:  hp,
		minFreedPercent: mp,
		knobs:           r,
		env:             environment,
		appConfig:       cfg,
	}
}

// snapshot returns one invocation's copy of the applied state.
//
// The copy is the point. GateConfig carries reference types (Thresholds,
// ProtectedRoles, ProtectedKinds), and a history walk holds a *GateConfig for
// the whole walk while a live edit may replace the holder's gate mid-walk;
// handing the walk the holder's own config would put a writer under a reader
// — the exact race the shared *GateConfig was before this holder existed. So
// the maps and the slice are copied out, and nil-ness is PRESERVED while doing
// it: GateConfig documents nil ProtectedKinds as "the reference defaults" and an
// empty non-nil map as "no protected kinds", so cloning must never turn one
// into the other (maps.Clone and slices.Clone both keep nil nil).
//
// A nil holder is not a bug here: it means compaction was never wired, and the
// answer is a zero state with shadow set — report-only, nothing to apply, and
// no panic on a path that can legitimately reach an unwired run.
func (l *liveCompaction) snapshot() liveCompactionState {
	if l == nil {
		return liveCompactionState{shadow: true}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return liveCompactionState{
		mode:      l.mode,
		shadow:    l.mode != appconfig.CompactionModeEnabled,
		threshold: l.threshold,
		gate:      copyGateConfig(l.gate),
	}
}

// knobState returns the resolved snapshot the holder carries, deep-copied the
// same way snapshot copies its gate out: a caller may keep it, edit it to build
// the next one, and never reach the holder's own map or slice.
//
// It is the startup path's accessor — main.go builds its one GateConfig from it
// so the process and the live-apply path start from identical knobs. A nil
// holder answers with the zero snapshot, which is what an unwired run resolved.
func (l *liveCompaction) knobState() resolvedCompactionKnobs {
	if l == nil {
		return resolvedCompactionKnobs{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.knobs
	r.thresholds = maps.Clone(l.knobs.thresholds)
	r.protectedRoles = slices.Clone(l.knobs.protectedRoles)
	return r
}

// startupCompactionKnobs is the overlay main.go's startup block writes onto
// the holder before the pipeline's gate is assembled.
//
// WHY AN EXPLICITLY-FIELDED STRUCT RATHER THAN A DELETION. These are exactly the
// seven main() locals the inline gate assembly used to read (compactionGateOn,
// compactionProtectedRoles, compactionThresholds, compactionMaxElidePercent,
// compactionProtectedFloorPercent, compactionInjectionPercent, compactionProfile),
// and moving the assembly out of main.go strands them: Go fails the build on a
// declared-and-unused local, and one of them (compactionProtectedFloorPercent) is
// a literal a source-order test indexes into, so it can be neither deleted nor
// blanked with `_ =`. Passing them BY NAME into this struct keeps them genuinely
// used — the compile proves every knob still reaches the gate, which is what a
// `_ =` would throw away — while startup and the live path still go through ONE
// builder.
//
// THE AUTHORITY RULE: at startup these locals are the authority. They are the
// warn-on-invalid resolutions main.go printed warnings for, and they are what
// this run actually honoured, so they are layered over the holder's config-only
// snapshot rather than re-derived from it. The live-apply path fills the SAME
// struct from the editor's draft. One carrier, one overlay, one builder
// (compactionGateFrom) — so the gate a live edit applies cannot differ in shape
// from the gate startup applied, which is the drift this whole file exists to
// keep out.
//
// quarantineRejected is deliberately NOT a field: no main.go local holds it (it
// was resolved straight into the GateConfig), and the snapshot already carries
// the resolver's tri-state answer, so the overlay would only re-type a value
// resolveCompactionKnobsFrom owns.
//
// threshold/mode are absent for the same reason: newLiveCompaction takes the
// flag-aware pair directly, because config.json cannot know a flag outranked it.
type startupCompactionKnobs struct {
	gateOn           string
	protectedRoles   []string
	thresholds       map[string]float64
	maxElide         int
	protectedFloor   int
	injectionPercent int
	profile          bool
}

// applyStartupKnobs lays the startup resolutions onto the holder's snapshot and
// refreshes the applied gate from the result, so the next knobState() reads them
// and snapshot() hands a walk the SAME gate main.go is about to hand
// pipeline.ApplyGateConfig.
//
// Refreshing l.gate is the point, not a convenience. compactionGateFrom is the
// only gate builder, but the holder's applied gate starts out assembled from the
// CONFIG-ONLY snapshot; without this line the overlay would reach the pipeline
// while history walks kept reading the pre-overlay gate — two gates in one
// process, which is the exact fork this holder was introduced to close. Today the
// two happen to agree (same resolvers, same config), so a missing refresh would
// be invisible until the first knob whose runtime value is not pure config.json.
//
// It takes the lock because knobState reads under it: the call itself happens on
// main()'s goroutine before the pipeline exists (so no reader can be in flight),
// but a lock guard is a rule about the fields, not about one call site's lucky
// ordering.
//
// The reference fields are copied IN for the same reason set copies the gate in
// and snapshot copies it out: the holder must own what it stores. main.go never
// touches these locals again after this call, but a map handed straight through
// would mean a later edit to main's map reached the applied gate.
func (l *liveCompaction) applyStartupKnobs(o startupCompactionKnobs) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.knobs.gateOn = o.gateOn
	l.knobs.protectedRoles = slices.Clone(o.protectedRoles)
	l.knobs.thresholds = maps.Clone(o.thresholds)
	l.knobs.maxElide = o.maxElide
	l.knobs.protectedFloor = o.protectedFloor
	l.knobs.injectionPercent = o.injectionPercent
	l.knobs.profile = o.profile
	// copyGateConfig, not the bare builder: compactionGateFrom stores the
	// snapshot's own map and slice in the GateConfig, so without a copy the
	// holder's knobs.thresholds and gate.Thresholds would be the same map.
	// Nothing mutates either in place today (both are replaced wholesale), but
	// snapshot() and knobState() each copy OUT for exactly this reason, and the
	// holder owning one collection twice is the rule that keeps them honest.
	l.gate = copyGateConfig(compactionGateFrom(l.knobs))
}

// retrievalEnabled reports whether the record-store read side is on. A nil
// holder says no: an unwired process retrieves nothing.
func (l *liveCompaction) retrievalEnabled() bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.retrieval
}

// handoffPercentValue returns the live pre-flight compaction and subagent
// handoff percentage threshold (50..90, default 80). Nil-safe.
func (l *liveCompaction) handoffPercentValue() int {
	if l == nil {
		return appconfig.DefaultCompactionHandoffPercent
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.handoffPercent >= appconfig.MinCompactionHandoffPercent &&
		l.handoffPercent <= appconfig.MaxCompactionHandoffPercent {
		return l.handoffPercent
	}
	return appconfig.DefaultCompactionHandoffPercent
}

// setHandoffPercent updates the live pre-flight compaction and subagent handoff
// percentage threshold when v is within 50..90.
func (l *liveCompaction) setHandoffPercent(v int) {
	if l == nil || v < appconfig.MinCompactionHandoffPercent || v > appconfig.MaxCompactionHandoffPercent {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.handoffPercent = v
}

// minFreedPercentValue returns the live minimum-freed floor (1..50, default 12):
// the smallest percentage of the model's context window a compaction pass must
// reclaim for another pass or a retried request to be worth its cache break.
// Nil-safe — an unwired process answers with the default, which is the floor
// the executor would mirror anyway.
//
// There is deliberately no setMinFreedPercent beside this, unlike the
// handoffPercentValue/setHandoffPercent pair above: the floor is resolved once
// at startup into the holder and read from then on through the provider closure
// main installs on the executor, and the /compaction editor has no row for this
// key (the knob is config-only, like compaction-cache-guard), so nothing could
// ever commit through a setter. An unwired knob is not a symmetric API; a
// future live row adds the setter TOGETHER with the row that calls it.
func (l *liveCompaction) minFreedPercentValue() int {
	if l == nil {
		return appconfig.DefaultCompactionMinFreedPercent
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.minFreedPercent >= appconfig.MinCompactionMinFreedPercent &&
		l.minFreedPercent <= appconfig.MaxCompactionMinFreedPercent {
		return l.minFreedPercent
	}
	return appconfig.DefaultCompactionMinFreedPercent
}

// wired reports whether there is a pipeline to re-apply settings to. It is the
// one question that decides whether a live apply is possible at all (plan D2):
// mode "off", or "enabled"/"shadow" with no resolvable scorer, leaves
// compactionPipeline nil at startup, and constructing one mid-session would
// mean duplicating startup's backend resolution and its enabled→shadow fallback.
// A nil holder is unwired by definition.
func (l *liveCompaction) wired() bool {
	if l == nil {
		return false
	}
	return l.pipeline != nil
}

// hasEnvironment reports whether this holder was ever handed a measured
// configenv.Environment — the question commit() must ask BEFORE it resolves a
// destination, because a zero Environment resolves an empty path too, and the
// two states need different sentences: one is "this run never looked", the
// other is "this run looked and found no directory", and only the second may say
// so to the user.
//
// A measurement always names something. configenv.Detect fills Workspace from the
// process CWD even with no XDG_CONFIG_HOME and no HOME, and fills ConfigDir /
// LoadedPath whenever a config directory exists, so an Environment with all
// three empty is not a bleak filesystem — it is a holder nobody constructed
// through newLiveCompaction, which is the single place main() passes its one
// configenv.Detect() value down.
//
// A nil holder has no environment by definition, like wired().
func (l *liveCompaction) hasEnvironment() bool {
	if l == nil {
		return false
	}
	return l.env.ConfigDir != "" || l.env.LoadedPath != "" || l.env.Workspace != ""
}

// setMode records the mode this process really runs at, after main.go's
// enabled→shadow fallback. Nothing else moves: the mode is resolved long before
// the pipeline exists, and attach/set follow with the rest.
func (l *liveCompaction) setMode(mode string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.mode = mode
}

// set replaces the applied state in one step, under the lock.
//
// Order matters at the call site, not here: the holder is what the history walk
// reads per invocation, so it is updated first and the pipeline gets
// ApplyGateConfig after — which is also why the threshold ends up consistent
// whichever of the two a reader sees mid-apply (the last applier of the
// threshold wins, exactly as GateConfig.KeepThreshold and EnableRelocation
// already document against each other).
//
// The gate is copied in for the same reason snapshot copies it out: the holder
// must own what it stores, so a caller that reuses or mutates the config it
// passed in cannot reach the applied state afterwards.
//
// No nil-receiver guard: a nil holder here means a live apply was attempted on
// a process that was never wired, and that is a wiring bug worth the panic
// rather than a write that silently goes nowhere.
func (l *liveCompaction) set(mode string, threshold float64, gate compaction.GateConfig, retrieval bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.mode = mode
	l.threshold = threshold
	l.gate = copyGateConfig(gate)
	l.retrieval = retrieval
}

// attach wires ONLY the pipeline-era handles main() resolved: the pipeline, the
// elide store, the root session and registry, which scorer is in force and
// whether it is the scripted one, and the shadow log the live path can attach to
// a store it opens long after startup. It is called once, from main.go's
// pipeline block, before tea.NewProgram takes the model by value — which is what
// makes the unlocked writes safe (the TUI loop, the bootstrap goroutine and the
// startup probe all start after it, and none of them can observe the holder
// earlier).
//
// Every argument is optional by construction: a run that built no pipeline
// attaches nothing and stays unwired (wired() is the answer, and it is what
// refuses a pipeline-dependent LIVE apply), and a shadow run has a store but no
// registered tools. The values are stored as given, including nils, because
// callers distinguish "no store" from "a store" exactly as main.go's locals do.
//
// The Environment and main()'s Config pointer are deliberately NOT parameters
// here: they belong to the run, not to the pipeline, and they are filled by
// newLiveCompaction so a run that never reaches this call still has a
// destination it can name and a document it can stage — see that function for
// why a save must not depend on the pipeline block having run. THE HARD
// INVARIANT travels with them: nothing that reads either field may call
// configenv.Detect() (it CREATES and UNLINKS a probe file in the config
// directory) or appconfig.LoadConfig() (it CREATES a default config.json when
// the file is missing). commit() therefore reads the environment out of l.env
// (compactionDestination, syncDestinationFate, notDurableRefusal, syncGitGuard,
// applyScopeFooter all take it as an argument and measure nothing), and reads no
// config file at all: it holds the decoded one.
func (l *liveCompaction) attach(p *compaction.Pipeline, st *compaction.Store, s *session.Session, reg *common.ToolRegistry, backendName string, offline bool, modelName string, shadowLog *compaction.ShadowLog) {
	l.pipeline = p
	l.store = st
	l.sess = s
	l.registry = reg
	l.backend = backendName
	l.model = modelName
	l.offline = offline
	l.shadowLog = shadowLog
}

// setPush hands the holder main()'s compaction-facts push, which is what lets
// commit() refresh the footer's Mode row instead of waiting for the next
// pipeline status.
//
// WHY A SETTER AT ALL, and the ordering, is exactly the argument main.go's
// compactionPush comment makes about the local variable that one wraps: the
// push cannot be captured where the holder is built — newLiveCompaction runs
// before the setup dispatch and attach only inside the pipeline block, while
// pushCompaction is defined much further down, once the model exists — so it is
// assigned later and read through this field when a commit fires. The write is
// ordered before every goroutine that can read it: l.push is read only by
// commit(), which runs on the command goroutine a commit key returns (see
// internal/tui/update.go's applyCommit), and no such command can exist until the
// TUI can accept a submitted message — which is after this assignment and after
// tea.NewProgram.
//
// No lock, for the same reason attach takes none: one write from main() before
// the program runs is not a mutation racing a reader. A nil push is supported
// (commit() tests the field) rather than dereferenced: the panic that would
// follow is on a command goroutine, where it ends the run instead of leaving one
// footer row stale.
func (l *liveCompaction) setPush(fn func(mut func(*tui.CompactionFacts))) {
	l.push = fn
}

// setDiag hands the holder main()'s mid-session diagnostics sink, so a
// degradation this file reports reaches the live TUI (a warning toast, plus the
// durable error log main()'s sink writes) instead of raw stderr over the
// alternate screen.
//
// Same reason and same ordering as setPush: the sink does not exist where the
// holder is built — main() creates it only once the tea program does — so it is
// assigned later and read through the field. main() wires a closure that reads
// its diagSink VARIABLE at call time and falls back to os.Stderr when that is
// nil, mirroring the retrieval hook, so a run that never reached the TUI keeps
// its warning on stderr rather than losing it.
func (l *liveCompaction) setDiag(fn func(msg string)) {
	l.diag = fn
}

// diagnostic reports one mid-session degradation through the sink setDiag
// installed, falling back to os.Stderr when the holder has none (a CLI flow, a
// test, a run that never started the TUI) — the same rule
// openCompactionStoreWithSink states for a nil warn, so a notice cannot be
// dropped merely because nobody installed a sink. msg is handed over exactly as
// the stderr writer would have printed it, newline included: main()'s sink
// trims it.
func (l *liveCompaction) diagnostic(msg string) {
	if l.diag != nil {
		l.diag(msg)
		return
	}
	fmt.Fprintf(os.Stderr, "%s", msg)
}

// setKnobs stores the resolved snapshot a live apply just applied, so the
// carrier and the applied gate cannot be two generations: knobState() is what
// draft() builds the editor's gate rows from, and storing nothing after an
// apply would re-open the editor showing what startup resolved while the
// pipeline enforces what the user just chose.
//
// It takes the lock for the same reason knobState does — the rule is about the
// field, not about one call site's goroutine. The snapshot handed in must
// already own its own map and slice (commit clones the draft's), because from
// here on they are the holder's applied collections, exactly as applyStartupKnobs
// copies main.go's locals IN for the same reason.
func (l *liveCompaction) setKnobs(r resolvedCompactionKnobs) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.knobs = r
}

// setToolsRegistered records that the relocation-facing tools are on the root
// registry (or, on the way back from a failed apply, that they are not). Its two
// callers are on two different goroutines: main()'s startup call runs before
// tea.NewProgram, where attach's unlocked-write argument holds, and
// armRelocationTools calls it from a commit, on that commit's command goroutine,
// where the TUI's CEditBusy guard (one commit in flight, ever) is what keeps two
// writes of the flag from overlapping. See toolsRegistered for why the flag is
// never taken back by a mode change alone.
func (l *liveCompaction) setToolsRegistered(registered bool) {
	l.toolsRegistered = registered
}

// copyGateConfig returns a GateConfig that shares no storage with in.
//
// Nil-ness of each reference field is preserved on purpose: nil ProtectedKinds
// means "the reference defaults" while an empty non-nil map means "protect
// nothing", and nil Thresholds/ProtectedRoles mean "no overrides" — a copy that
// minted empty collections would change the semantics of the config it copied.
func copyGateConfig(in compaction.GateConfig) compaction.GateConfig {
	out := in
	out.ProtectedKinds = maps.Clone(in.ProtectedKinds)
	out.Thresholds = maps.Clone(in.Thresholds)
	out.ProtectedRoles = slices.Clone(in.ProtectedRoles)
	return out
}

// compactionGateFrom assembles the pipeline's gate from a resolved snapshot.
//
// THIS IS THE ONLY PLACE IN PACKAGE MAIN THAT BUILDS A GateConfig. Startup and
// the live-apply path both call it, so the two cannot drift: the body is the
// transcription of the block main.go used to hold inline inside its pipeline
// wiring, field for field, in the same order, with the same arithmetic
// (percentages divided by 100 on the way in, because config.json speaks in
// percents and GateConfig in fractions).
//
// MinGateTokens is deliberately absent: no config key exists for it, so it keeps
// whatever DefaultGateConfig sets. Do not "helpfully" add a line for a knob
// config.json does not declare — that is how a gate grows a value no resolver
// owns and no plan can explain.
func compactionGateFrom(r resolvedCompactionKnobs) compaction.GateConfig {
	gate := compaction.DefaultGateConfig()
	gate.KeepThreshold = r.threshold
	gate.MaxElideFraction = float64(r.maxElide) / 100
	protectedFloor := float64(r.protectedFloor) / 100
	gate.ProtectedKinds = map[compaction.SegmentKind]float64{
		compaction.KindStacktrace: protectedFloor,
		compaction.KindDiff:       protectedFloor,
	}
	gate.Profile = r.profile
	gate.InjectionThreshold = float64(r.injectionPercent) / 100
	gate.QuarantineRejected = r.quarantineRejected
	gate.GateOn = r.gateOn
	gate.ProtectedRoles = r.protectedRoles
	gate.Thresholds = r.thresholds
	return gate
}

// compactionKnobWarnings returns the advisories the compaction resolvers produce
// for cfg, and is how the live editor says "that value was rejected" in
// startup's own words (plan D9).
//
// It calls the resolvers for the same reason resolveCompactionKnobsFrom does —
// one list, so a warning cannot exist on one surface and not another — and
// drops nothing but the values. Two differences from that function are
// deliberate:
//
//   - the order is main.go's startup order for the warning-producing knobs, kept
//     so that reading the two side by side is the check that neither drifted.
//     THE ORDER IS THE CONTRACT, and main.go is the only thing it is measured
//     against — not alphabetical, not grouped by subsystem. So the pair main.go
//     resolves back to back appears back to back here too: compaction-backend
//     immediately followed by the compaction-model pin that qualifies it,
//     because main.go resolves the model right after the backend it qualifies;
//   - ResolveCompactionScoreThreshold is asked with 0, i.e. "no flag value was
//     passed". A warning here is about config.json, which is what an editor is
//     about; the flag-aware threshold belongs to the caller that parsed flags.
//
// Note the one knob it does NOT ask about: compaction-threshold-percent is read
// by no runtime path (ResolveCompactionThreshold is a startup warning only), and
// compaction-retrieval's warning is about an inert combination rather than a bad
// value — it is still included, because the editor edits that key and the user
// should hear what startup would have said.
//
// Returns nil when nothing would be warned about, so a caller can append the
// result to an advisory list without inventing a placeholder line.
func compactionKnobWarnings(cfg *appconfig.Config) []string {
	var warnings []string
	add := func(warning string) {
		if warning != "" {
			warnings = append(warnings, warning)
		}
	}

	_, warning := appconfig.ResolveCompactionMode(cfg)
	add(warning)
	_, warning = appconfig.ResolveCompactionRetrieval(cfg)
	add(warning)
	_, warning = appconfig.ResolveCompactionProfile(cfg)
	add(warning)
	_, warning = appconfig.ResolveCompactionInjectionThresholdPercent(cfg)
	add(warning)
	_, warning = appconfig.ResolveCompactionGateOn(cfg)
	add(warning)
	_, warning = appconfig.ResolveCompactionProtectedRoles(cfg)
	add(warning)
	_, warning = appconfig.ResolveCompactionThresholds(cfg)
	add(warning)
	_, warning = appconfig.ResolveCompactionBackend(cfg)
	add(warning)
	_, warning = appconfig.ResolveCompactionModel(cfg)
	add(warning)
	_, warning = appconfig.ResolveCompactionScoreThreshold(cfg, 0)
	add(warning)
	_, warning = appconfig.ResolveCompactionMaxElidePercent(cfg)
	add(warning)
	_, warning = appconfig.ResolveCompactionProtectedFloor(cfg)
	add(warning)
	_, warning = appconfig.ResolveCompactionHandoffPercent(cfg)
	add(warning)
	_, warning = appconfig.ResolveCompactionMinFreedPercent(cfg)
	add(warning)
	return warnings
}
