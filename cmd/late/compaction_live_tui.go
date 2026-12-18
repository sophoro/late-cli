// compaction_live_tui.go is the editor-facing half of the live compaction
// holder: the two methods that turn a RUNNING process's compaction state into a
// tui.CompactionDraft, and turn an edited draft back into (a) what this process
// applies next and (b) optionally, config.json.
//
// WHY THE ADAPTER LIVES HERE AND NOT IN internal/tui. The view model must not
// know what a GateConfig is, must not import internal/compaction (its
// accessors decode whole files under a mutex — see CompactionFacts' doc), and
// must not go and LOOK anything up: it is handed state. So internal/tui owns
// the vocabulary and the row table, and this file owns every translation
// between that vocabulary and the pipeline, the record store, the tool registry
// and the filesystem. It is the only place in package main, other than
// main.go's startup block, that mutates a live compaction setting — and the
// only place a running process writes config.json.
//
// NO I/O IN draft(). NOTHING reachable from either method may call
// configenv.Detect() (it creates and unlinks a probe file) or
// appconfig.LoadConfig() (it creates a default config.json when the file is
// missing). Both are paths a keystroke takes, but NOT on the same goroutine, and
// the difference is load-bearing for commit(): draft() runs on the TUI's Update
// goroutine (it is the CompactionLiveSnapshot call the /compaction dispatch
// makes once, as the screen opens), while commit() runs on the command goroutine
// `a`/`y` return and must never run inline on Update — ApplyGateConfig's status
// publish and the holder's footer push both deliver with p.Send, an unbuffered
// send whose only reader is that Update goroutine (see internal/tui/update.go's
// applyCommit). What each method promises is unaffected by which thread it runs
// on: draft() reads only state the holder was given at construction or by
// attach(), and commit() touches the disk only after its refusal matrix has
// cleared, which is the same discipline applySetupPlan follows.
//
// THE ORDER INSIDE commit IS THE BEHAVIOUR, not a style choice, and each step
// says why: the refusal matrix runs before any mutation or filesystem access;
// the holder is set before the pipeline is re-applied (the last applier of the
// threshold wins, exactly as startup arranges); relocation is armed after the
// gate so the gate's KeepThreshold cannot be overwritten by a stale value; and
// the live Config is written onto only after SaveConfigTo's rename succeeded,
// through the SAME helper that staged the bytes, so "what was written" and
// "what the process now believes" cannot be edited apart. That last step is
// handed BACK to the Update goroutine as outcome.CommitLive rather than done
// here — commit is off Update, and the Config has one writer — so the ordering
// it describes is unchanged and only the thread moves.
package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	appconfig "late/internal/config"
	"late/internal/configenv"
	"late/internal/tool"
	"late/internal/tui"
)

// The config keys a draft edits, for the ones compaction_plan.go does not
// already name. Each literal is the key AS IT APPEARS IN config.json (the
// appconfig.Config json tag) and the same string the editor's row prints, so a
// refusal, an advisory and `late config show` all name one key one way. The
// remaining keys of a draft come from the existing planKey* constants
// (compaction-mode, compaction-threshold, compaction-thresholds,
// jev-autocompact).
const (
	liveKeyGateOn             = "compaction-gate-on"
	liveKeyMaxElide           = "compaction-max-elide-percent"
	liveKeyProtectedFloor     = "compaction-protected-floor"
	liveKeyInjectionPercent   = "compaction-injection-threshold-percent"
	liveKeyProfile            = "compaction-profile"
	liveKeyQuarantineRejected = "compaction-quarantine-rejected"
	liveKeyProtectedRoles     = "compaction-protected-roles"
	liveKeyRetrieval          = "compaction-retrieval"
	liveKeyAutocompactPercent = "jev-autocompact-percent"
	liveKeyHandoffPercent     = "compaction-handoff-percent"
)

// The refusal sentences this file can return. They are constants with slots —
// never built inline at a return — because a refusal is the only answer a
// refused user gets and it has to name the cause the way the CLI refusals do:
// which rows, which layer, which flag, and what to run instead.
const (
	// commitRefusalNoHolder is the nil-holder answer: not an error path in a
	// wired run, but the editor is reachable in a run that never built a
	// holder, and "nothing is wired" is the honest answer rather than a panic.
	commitRefusalNoHolder = "compaction is not wired in this run"

	// commitRefusalUnwiredRows is refusal 1: the draft changes at least one
	// pipeline-dependent row and there is no pipeline to change. It names the
	// rows (so the user can see which ones a restart is required for), says why
	// there is nothing to apply to, and gives both next steps: the preflight
	// that vets the scorer, and the restart that reads a saved value.
	commitRefusalUnwiredRows = "refusing to apply %s: this run built no compaction pipeline — compaction-mode was %q at startup, or no scoring backend resolved — so there is nothing here to apply to, and nothing was changed. Run late -check-compaction to vet the backend, or restart late so the saved value takes effect."

	// commitRefusalUnwiredEnabled is refusal 2, stated on its own because
	// enabled mode is the one target that cannot be honoured by a process with
	// no scorer even when every other row is untouched: startup itself drops
	// enabled to shadow for exactly this reason, and an editor that let the
	// user set it would advertise a mode that relocates nothing.
	commitRefusalUnwiredEnabled = "refusing to switch compaction-mode to %q: this run built no compaction pipeline and resolved no scorer, so enabled mode would relocate nothing while claiming to. Nothing was changed. Run late -check-compaction to vet the backend, then restart late."

	// commitRefusalNoEnv is the answer for a holder that was handed NO measured
	// configenv.Environment at all. It is a wiring fact about this holder and
	// says so, because the alternative — the sentence below, blaming the
	// filesystem — is a lie about a directory that exists: main() measures
	// configEnv once, unconditionally, and hands it to newLiveCompaction, so
	// every real run (mode "off", unscorable run, diagnostic run) has a real
	// measurement, and a zero Environment can only mean a holder built outside
	// that constructor. Ordering is the behaviour: this is checked BEFORE the
	// destination, because a zero Environment also produces an empty
	// destination, and refusing it with commitRefusalNoDest would report the
	// wrong cause.
	commitRefusalNoEnv = "refusing to save the compaction settings: this run handed its compaction holder no measured config environment, so it has resolved nothing about your filesystem and has no file it is allowed to name. Nothing was written; the values above are applied for this session only."

	// commitRefusalNoDest is the no-destination answer from a run that DID
	// measure its environment and still got no path: same shape as
	// applySetupPlan's rule 0, with the half of it applySetupPlan does not need
	// — the hot-apply half already happened, so the user has to be told the
	// change is live this session and simply has nowhere to be saved. Its scope
	// is deliberately the measurement ("the environment this run measured"),
	// never the filesystem at large: commitRefusalNoEnv owns the case where
	// nothing was measured, and this sentence must not borrow its diagnosis.
	commitRefusalNoDest = "refusing to save the compaction settings: the config environment this run measured resolves neither a config directory nor a workspace, so there is no file to write to. Nothing was written; the values above are applied for this session only."

	// commitRefusalNoConfig guards the case applySetupPlan cannot reach (it is
	// always handed the document it planned against): with no attached Config,
	// the only thing to stage onto is an empty one, and saving THAT would write
	// a near-empty document over the user's file. The guard is DEFENSIVE, not
	// an expected state — and it is NOT the "compaction is unwired" case it
	// once claimed to describe. A mode-off or unscorable run still has both
	// values: main() hands its single configenv.Detect() result and its
	// LoadConfig result to newLiveCompaction, which runs on EVERY path (attach
	// only runs when a pipeline was built, which is exactly why they are not
	// attach's business), so env is a real measurement and cfg a real document
	// even with no pipeline; and LoadConfig returns its defaults (with Degraded
	// set) rather than nil for an unreadable, unparsable or models[]-key-rejected
	// file. The nil this refuses is therefore the belt-and-braces one, reached
	// only by a holder built outside the constructor.
	commitRefusalNoConfig = "refusing to save the compaction settings: this run gave its compaction holder no config to edit, so the only document available to write would be a fresh one — which would delete every setting the editor does not show. Nothing was written; the values above are applied for this session only."

	// commitRefusalDegraded is applySetupPlan's rule 4 in this surface's voice
	// (and saveGuard's, which will refuse the same write at the writer): the
	// in-memory config is late's held defaults, not the user's file, so saving
	// it clobbers a hand-edited config.json with defaults.
	commitRefusalDegraded = "refusing to save the compaction settings to %s: the config in hand is degraded — late could not use the file on disk and is holding its own defaults — so saving it would clobber a hand-edited config.json with defaults. Fix or remove the offending file first. Nothing was written; the values above are applied for this session only."

	// commitRefusalWriteFailure mirrors applySetupPlan rule 8: the in-memory
	// config is deliberately NOT updated, and a backup sitting beside a file
	// this call did not write has to be named.
	commitRefusalWriteFailure = "failed to write the compaction settings to %s: %v. The config in this run's memory is unchanged, and the values above are applied for this session only.%s"

	// commitAdvisoryNoChanges is the empty-diff answer, in planNoChangesSummary's
	// own words so the string scripts grep is one string, with the promise the
	// user cares about attached: nothing was created, not for a first-time user
	// whose config.json does not exist yet.
	commitAdvisoryNoChanges = "%s: %s already holds these values, so no file, directory or backup was created"

	// commitAdvisoryFlagOverride names the other way an edit can appear to do
	// nothing: the saved value is correct, and a startup flag outranks it until
	// the next start. The flag name is the one the user typed.
	commitAdvisoryFlagOverride = "-%s overrides this for the rest of this run; the saved value applies at next start"

	// commitAdvisoryDroppedKeys and commitAdvisoryUnknownCheck are
	// `late config sync`'s two lines about the same fact, reused verbatim in
	// wording: this is a whole-document rewrite, so a key late does not declare
	// does not survive it — and a probe that failed is never reported as "no
	// keys dropped".
	commitAdvisoryDroppedKeys  = "warning: saving drops keys late does not know: %s"
	commitAdvisoryUnknownCheck = "warning: the unknown-key check was unavailable (%v); saving drops any key late does not declare"

	// commitAdvisoryStoreDegraded is the editor-visible half of a record-store
	// open that failed on the enabled path. The store family's own sentence (it
	// names the path and the reason) went to the diagnostics sink and to the
	// durable error log; this says what the failure COSTS, in the outcome the
	// user is looking at, because a toast can expire before anyone reads it.
	// The wording is exact about the scope: relocation works, only
	// cross-restart resolution is lost.
	commitAdvisoryStoreDegraded = "the persistent compaction record store could not be opened, so this session's elided originals are held in memory only: expand still resolves them now, but [[elided id=…]] pointers will not after a restart"
)

// draft builds the editor's starting values from what this process is ACTUALLY
// applying — not from config.json, which a -compaction-mode or
// -compaction-threshold flag may have overridden, and not from the requested
// mode, which startup's enabled→shadow fallback may already have downgraded.
//
// THREE SOURCES, deliberately distinct:
//
//   - snapshot() for mode/threshold, because those are the APPLIED pair and
//     snapshot is the only accessor that carries the post-fallback mode
//     (knobState().mode is the REQUESTED one — main.go builds the holder before
//     the fallback exists and calls setMode after it);
//   - knobState() for the gate-only values, because they are what the applied
//     GateConfig was assembled from and knobState deep-copies them out, so the
//     draft can own its edits and a discard cannot reach the holder;
//   - the attached Config for jev-autocompact*, because those two are Model
//     fields resolved from config.json rather than holder state, and the TUI
//     holds a COPY of the model, so the draft is the route back to the outcome.
//
// It reads no file, no environment probe and no flag, and takes no lock beyond
// the two the accessors take for their own fields: everything it returns is a
// copy the editor may mutate freely.
func (l *liveCompaction) draft() tui.CompactionDraft {
	s := l.snapshot()
	r := l.knobState()
	// AppliedMode/AppliedThreshold are the same live pair as Mode/Threshold at
	// the moment the editor opens: the (!live) marker is about a draft drifting
	// away from them, which is only possible after an edit, and the row prints
	// it from these fields rather than from a second read (a second read could
	// disagree with the values on screen).
	d := tui.CompactionDraft{
		Mode:             s.mode,
		Threshold:        s.threshold,
		AppliedMode:      s.mode,
		AppliedThreshold: s.threshold,
		GateOn:           r.gateOn,
		MaxElidePercent:  r.maxElide,
		ProtectedFloor:   r.protectedFloor,
		InjectionPercent: r.injectionPercent,
		Profile:          r.profile,
		// The tri-state is copied THROUGH: knobState hands back the holder's
		// own pointer (it clones the map and the slice, not the *bool), and an
		// editor that minted edits into that pointer would rewrite the
		// holder's applied value without ever committing.
		QuarantineRejected: copyCompactionTri(r.quarantineRejected),
		ProtectedRoles:     r.protectedRoles,
		Thresholds:         r.thresholds,
		Retrieval:          l.retrievalEnabled(),
		// The holder owns flagOverrides and never mutates it, and Clone copies
		// it on the TUI side before anything compares against it.
		FlagOverrides: r.flagOverrides,
	}
	if l == nil {
		// Every accessor above is nil-safe and answered with the zero state;
		// the three reads below are fields, and an unwired process has no
		// backend name, no environment and no config to report. An editor
		// opened on such a run shows blanks and gets commit's refusal —
		// opening it must never be the thing that panics.
		return d
	}
	// The name attach was handed, which is pipeline.Status().Backend: the
	// resolved scorer's name, "offline" for the scripted scorer (it resolves no
	// ResolvedBackend, so this used to arrive as "" and the row said "none
	// resolved" while the footer, reading the same Status(), said "offline"), and
	// "" ONLY when nothing resolved — the state the row renders as "none
	// resolved" (compactionNoneResolved) and that refusal 1 later names. Blanking
	// or guessing it here would break the one thing the row exists to say.
	d.Backend = l.backend
	d.Model = l.model
	d.Autocompact, d.AutocompactPercent, _ = appconfig.ResolveAutocompact(l.appConfig)
	d.HandoffPercent = l.handoffPercentValue()
	if l.appConfig != nil {
		d.BaseConfig = l.appConfig.Clone()
	}
	// The write destination defaults to the file this run would actually edit:
	// configenv's own EditThis() answer is the project file inside a throwaway
	// container (the only path that both survives the run and is writable from
	// in there) and the loaded user file on a host. The empty-path test is what
	// keeps a run with neither — no HOME and no workspace — from defaulting to
	// "project": there is no project file to write, and commit would then
	// refuse over a destination the row claimed.
	editPath, _ := l.env.EditThis()
	if editPath != "" && editPath == l.env.ProjectPath {
		d.Layer = string(configenv.LayerProject)
	} else {
		d.Layer = string(configenv.LayerUser)
	}
	return d
}

// commit applies an edited draft to THIS process and, when persist is true,
// saves it. It returns an outcome rather than an error because a refusal here
// is an ordinary, informative answer — "not wired", "that layer cannot keep the
// bytes", "nothing differs from the file" — that the editor renders beside the
// table it refused to write.
//
// THE REFUSAL MATRIX runs first, before a single field is written or a single
// path is opened (same rule applySetupPlan states: a refused user must find
// their home directory exactly as they left it, including the directories that
// did not exist yet):
//
//  1. a pipeline-dependent row differs and there is no pipeline;
//  2. the draft asks for enabled mode with no pipeline.
//
// Rows that are NOT pipeline-dependent — jev-autocompact,
// jev-autocompact-percent and the write-to selector — are applicable and
// savable in an unwired run: the first two are Model fields the auto-trigger
// reads, not gate state, and the third only picks a file. Refusing them would
// mean a run with compaction off could never switch the auto-trigger on, which
// is the one thing that run is most likely to want.
//
// THE APPLY, in this order: the holder first (a history walk reads it per
// invocation), then the pipeline's gate, then relocation, then the footer. The
// ordering rule is startup's own: ApplyGateConfig and EnableRelocation both
// write the pipeline's threshold, and the LAST applier wins, so relocation gets
// the draft's threshold AFTER the gate — which is exactly how main.go keeps a
// -compaction-threshold flag in force.
//
// THE SAVE reproduces applySetupPlan's discipline (destination, degraded
// config, durability, no-op, backup, write, commit) and shares its helpers, so
// the editor cannot be the one write path that skips a check. Every "always"
// field (Applied, Mode, Applies, Autocompact*) is set on the
// save-refused-but-applied path too: the hot-apply half really happened, and
// the TUI needs those values to keep its footer and its trigger honest.
//
// WHICH GOROUTINE, because the last step of that list is the one that cannot
// happen here: commit runs on applyCommit's COMMAND goroutine (it publishes
// pipeline status and pushes footer facts with p.Send, whose only reader is
// Update), while the shared *appconfig.Config it also has to update has one
// writer by convention — Update. So the file write stays here and the in-memory
// mutation leaves as outcome.CommitLive for Update to run; see the note at that
// assignment. Nothing else about the order below moves.
func (l *liveCompaction) commit(d tui.CompactionDraft, persist bool) tui.CompactionEditOutcome {
	if l == nil {
		return tui.CompactionEditOutcome{Refused: commitRefusalNoHolder}
	}

	s := l.snapshot()
	r := l.knobState()

	// --- refusal 1: a pipeline-dependent row, and no pipeline ---------------
	if !l.wired() {
		if keys := pipelineRowDiffs(d, s, r, l.retrievalEnabled()); len(keys) > 0 {
			return tui.CompactionEditOutcome{
				Refused: fmt.Sprintf(commitRefusalUnwiredRows, strings.Join(keys, ", "), s.mode),
			}
		}
		// --- refusal 2: enabled mode with nothing to relocate with ----------
		if d.Mode == appconfig.CompactionModeEnabled {
			return tui.CompactionEditOutcome{
				Refused: fmt.Sprintf(commitRefusalUnwiredEnabled, d.Mode),
			}
		}
	}

	// --- the apply: the draft laid over the holder's snapshot ---------------
	// One carrier, one builder (compactionGateFrom), so the gate a live edit
	// applies has the same shape as the gate startup applied. The reference
	// fields are cloned rather than aliased: the draft belongs to the editor,
	// which keeps mutating it after this returns, and set()/setKnobs must not
	// leave the holder reading a slice or map the screen is still editing.
	r.mode = d.Mode
	r.threshold = d.Threshold
	r.gateOn = d.GateOn
	r.maxElide = d.MaxElidePercent
	r.protectedFloor = d.ProtectedFloor
	r.injectionPercent = d.InjectionPercent
	r.profile = d.Profile
	r.quarantineRejected = copyCompactionTri(d.QuarantineRejected)
	r.protectedRoles = slices.Clone(d.ProtectedRoles)
	r.thresholds = compactionThresholdsForConfig(d.Thresholds)
	r.retrieval = d.Retrieval
	gate := compactionGateFrom(r)

	l.set(r.mode, r.threshold, gate, r.retrieval)
	if d.HandoffPercent >= appconfig.MinCompactionHandoffPercent &&
		d.HandoffPercent <= appconfig.MaxCompactionHandoffPercent {
		l.setHandoffPercent(d.HandoffPercent)
	}
	// Storing the carrier is what makes draft() show what was just applied
	// rather than what startup resolved.
	l.setKnobs(r)

	// A nil pipeline is a documented no-op on both calls, so an unwired run
	// whose draft touched only the non-pipeline rows gets here safely: the
	// holder took the (unchanged) applied pair, and there is nothing else to
	// tell.
	l.pipeline.ApplyGateConfig(gate)

	// Records that this commit had to open the persistent record store and
	// could not, so the degradation is in the outcome as well as in the sink.
	// Declared here because the advisory is appended to `out` below, where the
	// other advisories live, while the open happens above them.
	var storeDegraded bool
	if r.mode == appconfig.CompactionModeEnabled {
		// Startup opens a persistent store only in enabled mode, so a session
		// that starts in shadow reaches here with none. Opening it now is what
		// makes pointers written from this moment resolve after a restart; the
		// shadow log rides along for the expand-outcome attribution startup
		// would have attached (nil-safe).
		//
		// THE WARNING GOES THROUGH THE SINK. This is the TUI's Update
		// goroutine, inside the alternate screen, where a raw
		// fmt.Fprintf(os.Stderr, …) paints text over the display — the reason
		// main() handed the holder a diagnostics sink at all (setDiag), and the
		// reason this call is the sink variant rather than the startup one.
		// diagnostic's own stderr fallback keeps a sink-less holder (a test, a
		// CLI flow) hearing the same warning startup hears. The durable
		// critical-error log is written either way, by the store family itself.
		//
		// `degraded` records that it happened, so the outcome below can say so
		// in the editor: a toast can expire while the user is still reading the
		// table, and "these pointers die with the process" is a fact about the
		// settings they just committed.
		if l.store == nil {
			l.store = openCompactionStoreWithSink(func(msg string) {
				storeDegraded = true
				l.diagnostic(msg)
			}).WithShadowLog(l.shadowLog)
		}
		l.pipeline.EnableRelocation(l.store, r.threshold)
		// expand and recall are registered on the ROOT registry, so children
		// spawned after this inherit them; Register overwrites by name, which
		// is what makes re-arming on every enabled commit idempotent instead of
		// a duplicate registration to explain.
		l.armRelocationTools()
	} else {
		// Disarm relocation only. The tools stay (see armRelocationTools):
		// switching enabled → shadow must not orphan the [[elided id=…]]
		// pointers already written into this history.
		l.pipeline.EnableRelocation(nil, 0)
	}

	// The footer's Mode row: applyPipelineStatus refreshes Backend, Degraded,
	// Reason and Threshold when the pipeline publishes a status (the calls
	// above each publish one), but it never touches Mode, so without this the
	// bar would keep printing the mode the process left behind. Targeted
	// mutation ONLY — re-seeding with seedCompactionFacts would zero the
	// since-launch counters, which internal/tui/compaction_status.go documents
	// as forbidden: the store, the savings and the frozen prefix all outlive a
	// settings edit, exactly as they outlive /new.
	//
	// l.push is main()'s pushCompaction, handed to the holder by setPush (it
	// cannot be captured where the holder is built — see setPush for the
	// ordering). Calling it from here is the point: pushCompaction ends in
	// p.Send, which is legal precisely because this is the command goroutine and
	// the Update goroutine is free to read it. A nil push stays supported — the
	// footer refreshes on the next pipeline status instead — because a panic on
	// this goroutine ends the run rather than losing one row.
	if l.push != nil {
		l.push(func(f *tui.CompactionFacts) { f.Mode = r.mode })
	}

	out := tui.CompactionEditOutcome{
		Applied: true,
		// The mode now in force. No fallback is applied here: an enabled
		// target with no pipeline was refused above, so what the draft asked
		// for is what this process is running.
		Mode:               r.mode,
		Applies:            r.mode == appconfig.CompactionModeEnabled,
		Autocompact:        d.Autocompact,
		AutocompactPercent: d.AutocompactPercent,
		HandoffPercent:     l.handoffPercentValue(),
	}
	if storeDegraded {
		// Set on the way out of the lazy store-open above, so EVERY return from
		// here carries it: the `a` path, each save refusal, and the saved path
		// all print it as an advisory under the table the user just committed.
		out.Advisories = append(out.Advisories, commitAdvisoryStoreDegraded)
	}
	if !persist {
		// `a` — this session only. Nothing was written, and Saved/WrittenPath
		// say so by staying zero.
		return out
	}

	// --- the save: applySetupPlan's refusal matrix, same order --------------
	// The MEASUREMENT is asked before the DESTINATION, and that order is the
	// difference between an honest refusal and a false accusation: a holder with
	// no Environment also resolves no path, and answering "no config directory
	// could be resolved" about a run that never looked would blame a directory
	// that exists. Nothing here detects anything: l.env is main()'s already
	// measured value (see the invariant on the field), and compactionDestination
	// only reads paths out of it.
	if !l.hasEnvironment() {
		out.Refused = commitRefusalNoEnv
		return out
	}
	layer, dest := compactionDestination(l.env, d.Layer == string(configenv.LayerProject))
	if dest == "" {
		out.Refused = commitRefusalNoDest
		return out
	}
	base := d.BaseConfig
	if base == nil {
		if l.appConfig == nil {
			out.Refused = commitRefusalNoConfig
			return out
		}
		base = configDeepCopyConfig(l.appConfig)
	}
	if base.Degraded {
		out.Refused = fmt.Sprintf(commitRefusalDegraded, dest)
		return out
	}
	// Durability is asked of the DESTINATION, not of this run: inside a
	// throwaway container the loaded path evaporates while the workspace file in
	// the same run is perfectly durable, so the editor's write-to row genuinely
	// changes the answer — which is why the refusal tells the user to move the
	// row rather than telling them to run a command (they are already inside
	// the one interface that can move it).
	durability, persistent := syncDestinationFate(l.env, layer)
	if !persistent {
		out.Refused = strings.TrimSuffix(notDurableRefusal(l.env, layer, durability, notDurableWording{
			header:         fmt.Sprintf("refusing to write the compaction settings to the %s layer", layer),
			hostCommand:    "late config edit",
			workspaceOptIn: "switch the \"write to\" row to the project layer",
		}), "\n")
		return out
	}

	// Stage the draft onto a DEEP COPY, so a refusal below can abort without
	// having touched the Config the rest of the process reads (the same
	// staged-copy-then-swap idiom stageSetupPlan exists for), and compute the
	// diff from THAT pair: "does a write change anything?" is a question about
	// the bytes, answered against the document the user has.
	staged := base.Clone()
	applyDraftToConfig(staged, d)
	edited := draftedConfigDiffKeys(staged, base)
	if len(edited) == 0 {
		// Reported, not refused: the values ARE applied. And provably nothing
		// was created — this returns before backupConfigFile and before
		// SaveConfigTo, so no file, no directory and no .bak appears for a user
		// whose config.json does not exist yet.
		out.Advisories = append(out.Advisories, fmt.Sprintf(commitAdvisoryNoChanges, planNoChangesSummary, dest))
		return out
	}

	// What this whole-document rewrite DROPS, measured BEFORE the rename.
	// Warned, never blocked — the same posture as `late config sync`, whose two
	// lines these are, because SaveConfigTo marshals the Config struct and a key
	// it does not declare does not survive the write.
	//
	// The probe runs here rather than after the write for the one reason that
	// matters: the write DELETES the evidence. `late config sync` warns before
	// applying (config_sync_test's TestConfigSyncWarnsAboutDroppedUnknownKeys
	// pins the ordering there), and probing a file that has already been
	// re-marshalled from the Config struct can only ever answer "no keys were
	// dropped" — the advisory would be unreachable on exactly the save it
	// exists for. Reading is not writing: this sits after the refusal matrix has
	// cleared and after the no-op check, so a refusal still touches nothing, and
	// a refusal from the write itself appends no advisory at all.
	//
	// Known limit, stated rather than papered over: UnknownTopLevelKeys probes
	// the USER config file, so for a project-layer save this names the user
	// file's doomed keys rather than the file about to be written (buildPlan
	// makes the same point about the same probe and reads `raw` instead).
	// Naming the destination would mean reading it, and a save path that reads
	// the file it is replacing has no business claiming it touched nothing on a
	// refusal.
	unknown, unknownErr := appconfig.UnknownTopLevelKeys()

	// The backup runs BEFORE any byte is written and aborts the write when it
	// cannot be made — a save that could not protect the previous file has no
	// business replacing it.
	backupPath, err := backupConfigFile(dest)
	if err != nil {
		out.Refused = err.Error()
		return out
	}
	if err := appconfig.SaveConfigTo(staged, dest); err != nil {
		// The live Config is deliberately left alone (see commitRefusalWriteFailure):
		// the file was not changed, so the in-memory config must not claim it
		// was. The applied values above stand on their own — they are this
		// process's state, not the file's.
		note := ""
		if backupPath != "" {
			note = fmt.Sprintf(" A backup of the previous file is at %s.", backupPath)
		}
		out.Refused = fmt.Sprintf(commitRefusalWriteFailure, dest, err, note)
		return out
	}

	// The write is a fact, and the in-memory Config has to agree with it — but
	// not from this goroutine. The shared *appconfig.Config has no lock, so by
	// convention it has exactly ONE writer: the Update goroutine, where the theme
	// pick, `/infobar` and `/timestamps` assign into m.AppConfig and then call
	// config.SaveConfig, which MARSHALS EVERY FIELD (the compaction rows
	// included), and where the model picker copies the whole struct. This commit
	// runs on applyCommit's COMMAND goroutine, so it computes the values and
	// writes the file here and hands the in-memory mutation back to Update as
	// out.CommitLive (internal/tui/update.go's finishCompactionCommit invokes
	// it). It is set only here, after the rename succeeded — every refusal above
	// and the no-change path leave it nil, and the live Config stays exactly as
	// it was. Capturing `d` is safe: applyCommit hands commit a Clone the command
	// goroutine owns, and applyDraftToConfig copies the map, the slice and the
	// tri-state on assignment, so the live Config never ends up sharing storage
	// with the editor's draft.
	//
	// ACCEPTED CONSEQUENCE: if the program quits before the Cmd's msg is
	// delivered, the file IS written and the in-memory Config is not updated. The
	// process is exiting, and the next start reads the file.
	//
	// What this does NOT fix, so nobody reads it as "Config is thread-safe":
	// main.go's subagent-spawn closure reads appConfig (GetModelForAgent) on TOOL
	// goroutines while Update writes it. That mismatch predates this file — the
	// /model picker has always assigned m.AppConfig.AgentModels on Update against
	// those readers — and it stays exactly as it was. Nor does commit become a
	// synchronised READER: it still copies this document (configDeepCopyConfig)
	// to stage the bytes, off Update, so a theme or `/model` save landing
	// mid-staging can still be mixed into what gets written. That residual is
	// about BYTES reaching the file, never about what this session does: for the
	// running process the HOLDER is authoritative, not appConfig. Every
	// mode/threshold/gate/retrieval read goes through snapshot()/knobState()
	// under l.mu, and this commit already installed its values there through
	// set()/setKnobs.
	out.CommitLive = func() { applyDraftToConfig(l.appConfig, d) }
	out.Saved = true
	out.WrittenPath = dest
	out.BackupPath = backupPath
	out.Scope = append(out.Scope, applyScopeFooter(l.env, dest, layer))

	// The project layer lives in a working tree, and this file is about to
	// carry model keys: syncGitGuard's verdict is the one piece of advice that
	// changes what the user does next, and it never runs the fix (editing
	// .git/info/exclude is the user's repository to change).
	if layer == string(configenv.LayerProject) {
		out.Advisories = append(out.Advisories, syncGitGuard(l.env, dest))
	}

	// The drop verdict measured above, before the write removed the evidence.
	switch {
	case unknownErr != nil:
		out.Advisories = append(out.Advisories, fmt.Sprintf(commitAdvisoryUnknownCheck, unknownErr))
	case len(unknown) > 0:
		out.Advisories = append(out.Advisories, fmt.Sprintf(commitAdvisoryDroppedKeys, strings.Join(unknown, ", ")))
	}

	// The resolvers' own words about the values that just went into the file
	// (plan D9): the editor must not have a softer sentence for a rejected knob
	// than startup had. Verbatim, one line each, nothing invented here.
	out.Advisories = append(out.Advisories, compactionKnobWarnings(staged)...)

	// And the second half of the honesty pair: a knob a startup flag owns was
	// just saved correctly and is STILL not in effect for the rest of this run.
	// Only for the keys the draft actually edited — an override on a row the
	// user never touched is trivia about a file that did not change.
	if overrides := l.knobState().flagOverrides; len(overrides) > 0 {
		for _, name := range overrides {
			if slices.Contains(edited, name) {
				out.Advisories = append(out.Advisories, fmt.Sprintf(commitAdvisoryFlagOverride, name))
			}
		}
	}
	return out
}

// armRelocationTools registers the two relocation-facing tools on the root
// registry, which is what makes them available to the root agent AND to every
// child spawned afterwards (children inherit the parent registry).
//
// IT NEVER UNREGISTERS ANYTHING, AND THAT IS DECISION D7, NOT AN OMISSION. A
// live history already contains [[elided id=…]] pointers written while
// relocation was armed; expand and recall are the only way those pointers
// resolve back into the originals the user was promised, so removing the tools
// on an enabled→shadow switch would silently make part of the conversation
// unreadable while looking like a clean downgrade. Keeping them armed in shadow
// mode costs nothing (a shadow run relocates nothing new, so the tool sets are
// the only visible difference and the pointers already in place still work), and
// toolsRegistered records that "armed" is a fact about this process rather than
// about the current mode.
//
// The guards are for a holder that was never attached at all (no registry, no
// session): an enabled commit on such a run was refused before reaching here,
// so this is defence in depth, not a supported path.
func (l *liveCompaction) armRelocationTools() {
	if l.pipeline == nil || l.registry == nil || l.sess == nil {
		return
	}
	l.registry.Register(tool.ExpandTool{Store: l.store, Notes: l.pipeline})
	l.registry.Register(&tool.RecallTool{Backend: l.pipeline, Task: l.sess.CompactionTask})
	if !l.toolsRegistered {
		l.setToolsRegistered(true)
	}
}

// applyDraftToConfig writes every key the draft edits onto cfg, and is the ONLY
// place a draft reaches an appconfig.Config. commit() calls it twice — once on
// the staged copy that becomes the file's bytes, once on the live config after
// the rename (deferred onto Update through outcome.CommitLive) — and that single
// helper behind both is the whole reason "what was written" and "what the
// process now believes" cannot be edited apart: a field added to the draft has
// one place to be handled, and forgetting it fails both the file and the
// in-memory read identically.
//
// The copying below is also what lets that second call happen LATER: the draft
// it captured keeps being edited by the screen in the meantime, so a call that
// aliased d's map, slice or *bool into the live Config would let the editor
// change a saved document after the save.
//
// It writes the draft's values as-given (the editor validated them at entry),
// including an empty CompactionMode or a 0 threshold — the draft is what the
// screen shows, and compactionKnobWarnings is how a value the resolvers reject
// gets said out loud after the write rather than silently repaired behind the
// user's back.
//
// The reference values are copied in, never aliased: cfg must not end up
// sharing a map or a *bool with the editor's draft, which the screen keeps
// mutating (a tri-state edit mints a new pointer; an override step writes into
// the map it holds). An empty override set is stored as NIL rather than as an
// empty map, because that is the difference between "this key is unset" and
// "this key says nothing at all" for every reader that distinguishes them — and
// `omitempty` would drop the empty map from the bytes while leaving the
// in-memory document claiming a key the file does not have.
//
// d.Layer is NOT a config key — it selects the destination — so it is
// deliberately absent here; a Config has no field for it and must not grow one.
func applyDraftToConfig(cfg *appconfig.Config, d tui.CompactionDraft) {
	if cfg == nil {
		return
	}
	cfg.CompactionMode = d.Mode
	cfg.CompactionThreshold = d.Threshold
	cfg.CompactionGateOn = d.GateOn
	cfg.CompactionMaxElidePercent = d.MaxElidePercent
	cfg.CompactionProtectedFloor = d.ProtectedFloor
	cfg.CompactionInjectionThresholdPercent = d.InjectionPercent
	cfg.CompactionProfile = d.Profile
	cfg.CompactionQuarantineRejected = copyCompactionTri(d.QuarantineRejected)
	cfg.CompactionProtectedRoles = slices.Clone(d.ProtectedRoles)
	cfg.CompactionThresholds = compactionThresholdsForConfig(d.Thresholds)
	cfg.CompactionRetrieval = d.Retrieval
	cfg.JevAutocompact = d.Autocompact
	cfg.JevAutocompactPercent = d.AutocompactPercent
	cfg.CompactionHandoffPercent = d.HandoffPercent
}

// pipelineRowDiffs returns the pipeline-dependent keys of the draft that differ
// from what this process is applying, in the order the editor's rows list them
// (so a refusal reads in the order of the table above it).
//
// It is the line refusal 1 draws, so the two lists that define it are both
// load-bearing: everything the applied GateConfig or the applied mode acts on
// is HERE, and the two auto-compaction rows plus the write-to selector are NOT.
// The first two are Model fields the auto-trigger reads rather than gate state,
// so an unwired run can honour them; the third picks a file and edits nothing.
// A row added to the editor has to be put on one side of this line or the
// other, and the honest test for which side is "does a running process do
// anything different because of it?".
//
// Floats compare under planFormatFloat, the same rule buildPlan uses to avoid
// proposing a row for a difference the file could not show.
func pipelineRowDiffs(d tui.CompactionDraft, s liveCompactionState, r resolvedCompactionKnobs, retrieval bool) []string {
	var keys []string
	if d.Mode != s.mode {
		keys = append(keys, planKeyMode)
	}
	if planFormatFloat(d.Threshold) != planFormatFloat(s.threshold) {
		keys = append(keys, planKeyThreshold)
	}
	if d.MaxElidePercent != r.maxElide {
		keys = append(keys, liveKeyMaxElide)
	}
	if d.ProtectedFloor != r.protectedFloor {
		keys = append(keys, liveKeyProtectedFloor)
	}
	if d.InjectionPercent != r.injectionPercent {
		keys = append(keys, liveKeyInjectionPercent)
	}
	if d.GateOn != r.gateOn {
		keys = append(keys, liveKeyGateOn)
	}
	if d.Profile != r.profile {
		keys = append(keys, liveKeyProfile)
	}
	if !compactionTriEqual(d.QuarantineRejected, r.quarantineRejected) {
		keys = append(keys, liveKeyQuarantineRejected)
	}
	if !slices.Equal(d.ProtectedRoles, r.protectedRoles) {
		keys = append(keys, liveKeyProtectedRoles)
	}
	if thresholdSetsDiffer(d.Thresholds, r.thresholds) {
		keys = append(keys, planKeyThresholds)
	}
	if d.Retrieval != retrieval {
		keys = append(keys, liveKeyRetrieval)
	}
	return keys
}

// draftedConfigDiffKeys returns the drafted keys whose staged value differs from
// the live document's — the whole test for "would this write change any byte?".
//
// Both sides are compared as the CONFIG states them (not as resolved values),
// because the question is about the file: comparing the draft's resolved
// numbers against a sparse file's zeros would call every defaulted knob a
// change and write it, which is the behaviour this check exists to decide
// honestly rather than hide. A caller that wanted presence-instead-of-value
// semantics has buildPlan and its `raw` map for that; an editor whose rows each
// display one resolved value can only mean this comparison.
//
// A nil live config is the zero Config, the same reading configDeepCopyConfig
// gives it: "nothing was loaded" stages as the file a fresh install writes, so
// the comparison compares against an empty document rather than crashing or
// calling everything a change on a fresh install.
func draftedConfigDiffKeys(staged, live *appconfig.Config) []string {
	if staged == nil {
		staged = &appconfig.Config{}
	}
	if live == nil {
		live = &appconfig.Config{}
	}
	var keys []string
	if staged.CompactionMode != live.CompactionMode {
		keys = append(keys, planKeyMode)
	}
	if planFormatFloat(staged.CompactionThreshold) != planFormatFloat(live.CompactionThreshold) {
		keys = append(keys, planKeyThreshold)
	}
	if staged.CompactionGateOn != live.CompactionGateOn {
		keys = append(keys, liveKeyGateOn)
	}
	if staged.CompactionMaxElidePercent != live.CompactionMaxElidePercent {
		keys = append(keys, liveKeyMaxElide)
	}
	if staged.CompactionProtectedFloor != live.CompactionProtectedFloor {
		keys = append(keys, liveKeyProtectedFloor)
	}
	if staged.CompactionInjectionThresholdPercent != live.CompactionInjectionThresholdPercent {
		keys = append(keys, liveKeyInjectionPercent)
	}
	if staged.CompactionProfile != live.CompactionProfile {
		keys = append(keys, liveKeyProfile)
	}
	if !compactionTriEqual(staged.CompactionQuarantineRejected, live.CompactionQuarantineRejected) {
		keys = append(keys, liveKeyQuarantineRejected)
	}
	if !slices.Equal(staged.CompactionProtectedRoles, live.CompactionProtectedRoles) {
		keys = append(keys, liveKeyProtectedRoles)
	}
	if thresholdSetsDiffer(staged.CompactionThresholds, live.CompactionThresholds) {
		keys = append(keys, planKeyThresholds)
	}
	if staged.CompactionRetrieval != live.CompactionRetrieval {
		keys = append(keys, liveKeyRetrieval)
	}
	if staged.JevAutocompact != live.JevAutocompact {
		keys = append(keys, planKeyAutocompact)
	}
	if staged.JevAutocompactPercent != live.JevAutocompactPercent {
		keys = append(keys, liveKeyAutocompactPercent)
	}
	if staged.CompactionHandoffPercent != live.CompactionHandoffPercent {
		keys = append(keys, liveKeyHandoffPercent)
	}
	return keys
}

// thresholdSetsDiffer is "these two override sets are not the same statement",
// with nil distinguished from empty because they are different instructions to
// every reader that consults the key (an empty set must never be read as
// "delete the overrides I recorded"), and the value comparison delegated to
// planOverridesEqual so the float rule is stated once for the whole package.
func thresholdSetsDiffer(want, have map[string]float64) bool {
	if (want == nil) != (have == nil) {
		return true
	}
	return !planOverridesEqual(want, have)
}

// compactionTriEqual compares two tri-state switches, nil included: nil and
// false are DIFFERENT values here (unset inherits the pipeline's reference
// default), so comparing pointers or dereferencing blindly would be wrong on
// purpose. It is the same rule internal/tui's draft comparison states — written
// here because package main must not reach into an unexported tui helper, and
// because the two files agree on WHY, not merely on the shape.
func compactionTriEqual(a, b *bool) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	if a == nil {
		return true
	}
	return *a == *b
}

// copyCompactionTri copies a tri-state switch through, keeping nil as nil: the
// distinction between "unset, so the pipeline's reference default" and "an
// explicit false" is the value, and sharing the pointer would let one editor
// mutate another holder's applied setting.
func copyCompactionTri(v *bool) *bool {
	if v == nil {
		return nil
	}
	copied := *v
	return &copied
}

// compactionThresholdsForConfig copies an override map for storage in a Config,
// mapping an empty set to nil (unset) as applyDraftToConfig's doc explains.
func compactionThresholdsForConfig(values map[string]float64) map[string]float64 {
	if len(values) == 0 {
		return nil
	}
	return maps.Clone(values)
}
