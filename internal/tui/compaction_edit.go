// compaction_edit.go is the DATA MODEL behind the interactive /compaction
// editor: the draft the editor owns, the outcome a commit hands back, the row
// table with its steppers, and the entry validators. No ViewMode, no key
// handling, no rendering — those are the sibling steps, and this file
// deliberately knows nothing about bubbletea so the table and its ranges can be
// reasoned about (and tested) without a terminal.
//
// WHY THIS EDITOR EXISTS: it is the ONLY place a user can change a compaction
// setting and have the change take effect in the RUNNING process. Every other
// route that touches these keys — `late config edit`, `-compaction-setup-apply`,
// the config menu's Compaction step — writes a file for the NEXT start. Hot
// apply is possible at all because cmd/late's liveCompaction holder is what the
// history walk and the executor guard read per invocation, and because the two
// executor hooks are process-global, so one mutation covers the root agent and
// every subagent (see that file's header). Nothing here has to know that; it has
// to say which rows are worth what, which is the next paragraph.
//
// WHY EVERY ROW NAMES ITS OWN config.json KEY, AND CARRIES A SCOPE: a screen of
// unlabeled knobs where some of them silently need a restart is exactly how you
// get a bug report that says "I set it and nothing happened". So each row's
// `key` is the LITERAL key string as it appears in config.json — never a
// paraphrase a reader would have to translate back before `late config show`
// makes sense — and `scope` is one of "live" (applied to this process now),
// "save" (only decides which file a write targets), or "restart" (this run can
// never honour it, so the row is read-only and says why). The two honesty
// markers work the same way: `(!live)` in a row's note when the draft differs
// from what the process is actually applying (the initial values come from the
// live holder, not from the file, because a -compaction-threshold flag makes the
// file a lie), and compactionRowFlagged for a key a startup flag will keep
// overriding for the rest of the process. Both are ASCII on purpose: they sit in
// a table column and must survive every theme and every terminal width.
//
// WHY internal/compaction IS NOT IMPORTED HERE, AND MUST NOT BE: package
// layering, and the rule CompactionFacts documents for the footer — the view
// does not go and fetch state, it is handed state. internal/config is a leaf:
// the vocabularies (CompactionMode*, CompactionRoleNames, IsValidCompactionMode,
// IsCompactionRole, CompactionSegmentKinds) with no engine, no mutexes and no
// disk access. The editor therefore cannot reach a GateConfig or a Pipeline even
// by accident; the cmd/late adapter owns that translation.
package tui

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	appconfig "late/internal/config"
)

// CompactionDraft is the set of values the /compaction editor owns: one field
// per editable key, named after the key it edits. It is a VALUE the editor
// copies in from the live holder, mutates freely, and either commits or throws
// away — which is what makes the whole screen undoable: "esc, changes
// discarded" costs nothing because nothing is mutated in place before a commit,
// and a discard is only ever a Clone.
//
// Field types mirror the config resolvers' return types verbatim (string,
// float64, int, bool, *bool, []string, map[string]float64) so the cmd/late
// adapter is a field-for-field copy with no conversion to get wrong. Values are
// the RESOLVED ones where the runtime has a resolved answer (that is what the
// initial draft is built from) and the user's edits after that; range checks
// happen at entry (the parse* helpers below), not by silent clamping.
//
// The five read-only fields at the bottom are not editable and are not part of a
// commit: they exist so a row can tell the truth about the run it is editing.
type CompactionDraft struct {
	// Mode is compaction-mode: appconfig.CompactionModeOff, Shadow or Enabled.
	// It is the one knob whose apply changes the advertised tool set (expand
	// arms and disarms), so the key handler refuses it while an agent is in
	// flight — the data model only carries it.
	Mode string
	// GateOn is compaction-gate-on: "keep" or "role:<name>" for a name in
	// appconfig.CompactionRoleNames. Honoured only while Profile is on.
	GateOn string
	// Layer is NOT a config key: it is which file a save writes, "user" or
	// "project" — the same tokens as configenv.LayerUser / LayerProject. The
	// row exists because on a container copy the user layer is not worth
	// writing, and switching the destination has to be reachable from the
	// screen that is refusing to write.
	Layer string

	// Threshold is compaction-threshold: the score strictly below which
	// segments are elided. Valid range (0,1]; 0 is not a value, it is "no
	// value here yet", and formatCompactionRatio refuses to print it as "0".
	Threshold float64
	// MaxElidePercent is compaction-max-elide-percent: the elide-fraction
	// tripwire, in percent (1..100).
	MaxElidePercent int
	// ProtectedFloor is compaction-protected-floor, in percent (1..100): the
	// floor under which stacktrace/diff segments may still be elided.
	ProtectedFloor int
	// InjectionPercent is compaction-injection-threshold-percent, in percent
	// (1..100): the injection probability at which a profiled segment is
	// quarantined whatever its keep score says.
	InjectionPercent int

	// Profile is compaction-profile: profile-at-admission. GateOn and
	// InjectionPercent only mean anything with it on, which is why the gate-on
	// row says so in its note rather than relying on the user knowing.
	Profile bool

	// QuarantineRejected is compaction-quarantine-rejected, TRI-state: nil
	// means the key is UNSET, i.e. the pipeline's reference default — quarantine
	// what the scoring service refused to read. That is NOT the same value as an
	// explicit false, and a draft that collapsed nil into false would write a
	// config.json that behaves differently from the file the user thinks they
	// saved. The row renders the distinction; the dirty check preserves it.
	QuarantineRejected *bool

	// ProtectedRoles is compaction-protected-roles: role names whose segments
	// are never elided. Kept in appconfig.CompactionRoleNames order and free of
	// duplicates by every mutation, so "did this edit change anything" is a
	// comparison rather than a set walk.
	ProtectedRoles []string

	// Thresholds is compaction-thresholds: per-source cutoff overrides keyed
	// "tool:<name>" or "tool:<name>/<kind>", values in (0,1]. nil (no key) and
	// an empty map are DIFFERENT here — the writer's rule is that an empty set
	// never removes a user's existing overrides, so the draft must not mint one
	// by browsing.
	Thresholds map[string]float64

	// Retrieval is compaction-retrieval: the record store's read side. It is
	// inert unless Mode is enabled, because the store only fills in enabled mode.
	Retrieval bool
	// Autocompact and AutocompactPercent are jev-autocompact and
	// jev-autocompact-percent: the auto-trigger and the context-usage level
	// that fires it (1..100). They are Model fields the program holds a copy
	// of, which is exactly why the commit outcome reports them back.
	Autocompact        bool
	AutocompactPercent int

	// HandoffPercent is compaction-handoff-percent: the context-usage level
	// (50..90, default 80) at which pre-flight compaction runs and subagents
	// initiate a clean no-tools summarization handoff if they cannot shrink below it.
	HandoffPercent int

	// AppliedMode and AppliedThreshold are what THIS process is applying right
	// now, read from the live holder when the editor opened. The mode and
	// threshold rows print "(!live)" when the draft differs from them: the
	// draft is what a save would write, the Applied values are what the next
	// tool call will do, and those two are only the same thing after an apply.
	AppliedMode      string
	AppliedThreshold float64

	// Backend is the scorer this process actually scores with: the resolved
	// scorer's name, or "offline" for the scripted one, and "" only when nothing
	// resolved (the row then renders "none resolved"). It is the same string the
	// footer chip prints — cmd/late hands the holder the pipeline's own status
	// name — because a table row and a status bar a few lines apart naming two
	// different scorers is the one thing neither surface can explain.
	// Read-only for the process: the pipeline and its
	// scorer are constructed once, so the row is marked "restart" and the editor
	// refuses to pretend otherwise.
	Backend string
	// Model is the decisions model id in force for this run — what
	// pipeline.Status().Model reports, pinned by config.json compaction-model
	// or JEV_MODEL. "" is not "unresolved": it means this run has NO scorer
	// model to name, because it scores offline or the pipeline is stale, which
	// the row renders as "n/a" rather than as the unset sentinel. Read-only for
	// the same reason as Backend — the scorer is constructed once — so the row
	// says "restart" and points at the verb that prints the same id.
	Model string
	// FlagOverrides lists the startup flags that override a row for the rest of
	// the process, by the key name they share with the row ("compaction-threshold",
	// "compaction-mode", ...). It is what the "[flag]" marker reads: a saved
	// value that is correct and still doing nothing for the next hour is the
	// other way to earn a "nothing happened" report.
	FlagOverrides []string

	// BaseConfig carries an isolated deep copy of Model.AppConfig captured on
	// the Update goroutine in applyCommit so the async commit worker never reads
	// live AppConfig concurrently with Update mutations.
	BaseConfig *appconfig.Config
}

// Clone returns a copy of the draft that shares no storage with it.
//
// The editor's whole undo story is "discard the copy", so this is a DEEP copy of
// everything mutable, and it is the reason Clone exists instead of a plain
// assignment: a shallow copy of ProtectedRoles or Thresholds would let a toggle
// reach back into the draft the caller kept — the snapshot taken to compare
// against would then agree with the edited draft, "no changes" would be reported,
// and the user's esc would discard changes the screen just said were there.
//
// Two extras beyond the two collections, both for the same reason:
// QuarantineRejected is copied THROUGH (the pointee, not the pointer — tri-state
// edits mint a new *bool, and a shared one would let a commit mutate the
// snapshot it was supposed to compare with), keeping nil as nil; and
// FlagOverrides is copied because the holder owns it, and the editor may outlive
// the snapshot it came from.
func (d CompactionDraft) Clone() CompactionDraft {
	out := d
	out.ProtectedRoles = slices.Clone(d.ProtectedRoles)
	out.Thresholds = maps.Clone(d.Thresholds)
	out.FlagOverrides = slices.Clone(d.FlagOverrides)
	if d.QuarantineRejected != nil {
		rejected := *d.QuarantineRejected
		out.QuarantineRejected = &rejected
	}
	if d.BaseConfig != nil {
		out.BaseConfig = d.BaseConfig.Clone()
	}
	return out
}

// CompactionEditOutcome is what CommitCompaction hands back for one `y`
// (save + apply) or `a` (apply this session only) press, and the only thing the
// outcome block renders. It is a value, not an error, because a refusal is a
// normal, informative answer here rather than an exceptional one: the editor has
// to be able to say "not wired in this run", "this layer is an ephemeral copy",
// or "an agent is running, so a mode change waits" in the same shape it says
// "wrote 3 keys".
type CompactionEditOutcome struct {
	// Applied reports that the running process took the values (the hot-apply
	// half succeeded). Saved reports that a file was written — `a` never sets
	// it, and nothing was written. They are separate because "saved but not
	// applied" (an unwired run) and "applied but not saved" (`a`) are both real
	// states a user needs to tell apart.
	Applied bool
	Saved   bool
	// Applies mirrors Model.CompactionApplies: whether this session's mode is
	// the one that rewrites history (the 413 payload-recovery gate). The
	// program holds a COPY of the model, so main can no longer set that field
	// after a mode change — the outcome is the route back.
	Applies bool
	// Mode is the mode actually in force after the commit, post any
	// enabled→shadow fallback. The renderer sets it on the draft and the
	// CompactionFacts mutation so the footer and the table agree.
	Mode string

	// WrittenPath and BackupPath name what a save produced; both empty when
	// nothing was written. config.json.bak is the byte-identical original, and
	// saying where it is is what makes a config write un-thrilling.
	WrittenPath string
	BackupPath  string

	// Refused is the reason nothing happened, "" when something did. It is
	// printed verbatim and must name the cause the way the CLI refusals do
	// (which layer, which flag, which idle rule), not just "not allowed".
	Refused string

	// Advisories are the warnings that belong to what was just committed —
	// chiefly the resolvers' own wording, so the editor cannot invent a softer
	// sentence than startup uses, plus the flag-override and unknown-key notes.
	Advisories []string
	// Scope is the scope footer: which layer was written and what that is
	// worth, in the same lines the config verbs print for the same write.
	Scope []string

	// Autocompact and AutocompactPercent are the post-commit values of
	// jev-autocompact / jev-autocompact-percent, for the same reason as Applies:
	// they live on the Model, which main no longer holds a pointer into.
	Autocompact        bool
	AutocompactPercent int

	// HandoffPercent is the post-commit value of compaction-handoff-percent
	// (50..90), kept on Model so the footer reflects live changes immediately.
	HandoffPercent int

	// CommitLive is the live-Config mutation commit() would have performed,
	// DEFERRED so it runs on the Update goroutine: the drafted values written
	// onto the shared *config.Config that the rest of the process reads (main.go
	// hands ONE pointer to NewModel and to its compaction holder, so that struct
	// is also m.AppConfig, which everything below writes).
	//
	// It is a callback rather than a line of commit() because that struct has no
	// lock, and the goroutine that owns it is Update — the theme pick,
	// /infobar and /timestamps each assign a field there and hand the WHOLE
	// struct to config.SaveConfig (which marshals every field, the compaction
	// rows included), and the model picker copies the whole struct there. commit
	// runs on applyCommit's command goroutine, so doing it there was a data race
	// against those writers. commit still computes the values and writes the
	// FILE off Update; only the in-memory mutation comes back here, which is
	// what keeps exactly one writer. finishCompactionCommit invokes it.
	//
	// It is nil unless the file write actually succeeded: an `a` commit, every
	// refusal, and the no-change path all leave it unset, so the live Config
	// cannot record a write that did not happen.
	CommitLive func()
}

// compactionEditKind says what a row IS, which is what decides three separate
// things downstream: how the value renders, what left/right do to it, and
// whether typing an exact value is offered at all.
//
// The zero value is deliberately NOT a kind: a row built without one is
// unsteppable by accident rather than silently behaving like an enum.
type compactionEditKind int

const (
	// editEnum cycles a closed vocabulary (compaction-mode, compaction-gate-on,
	// and the "write to" row). Both directions cycle, with wrap-around.
	editEnum compactionEditKind = iota + 1
	// editBool is a plain true/false switch, toggled by either direction and by
	// space. A bool has no invalid value, so there is nothing to validate.
	editBool
	// editTri is the tri-state switch: unset -> true -> false -> unset. Unset is
	// a THIRD state, not false (see CompactionDraft.QuarantineRejected).
	editTri
	// editPercent is an integer percentage in 1..100, stepped coarsely by 5.
	editPercent
	// editRatio is a score in (0,1], stepped by 0.01 and never to 0.
	editRatio
	// editRoles is the multi-toggle list over appconfig.CompactionRoleNames:
	// each press moves the selection by one role, keeping the slice sorted in
	// vocabulary order and free of duplicates.
	editRoles
	// editOverrides is the compaction-thresholds MAP: a collection of
	// key=value entries with a sub-list of their own (add with n, delete with
	// d, type a replacement with enter).
	editOverrides
	// editReadOnly is a row the editor shows and never edits, because the run
	// cannot honour a change to it. It has no step; consult steppable.
	editReadOnly
)

// The three scope tags. They are strings rather than an int enum so the table can
// print the row's tag without a translation table that could drift from the
// footer's legend — and so a test can assert a row is "restart" literally.
const (
	// compactionScopeLive: applying this row changes what this process does,
	// for the next tool call or history walk.
	compactionScopeLive = "live"
	// compactionScopeSave: the row does not change behaviour; it decides which
	// file a write targets.
	compactionScopeSave = "save"
	// compactionScopeRestart: the value is fixed for the life of the process,
	// so the row is read-only and editing it here would be a lie.
	compactionScopeRestart = "restart"
)

// The note strings the table asserts on. They live as constants so the row
// table, the renderer and a test quote one source; the (!live) marker in
// particular is the string the design goal is staked on.
const (
	// compactionNoteNotLive marks a row whose draft value differs from what
	// this process is applying. ASCII: it is a marker in a column, not prose.
	compactionNoteNotLive = "(!live)"
	// compactionNoteFlagged is the other column marker: a startup flag owns this
	// key for the rest of the process, so a save is correct AND still doing
	// nothing. It is not a note any row carries — compactionRowFlagged derives it
	// from FlagOverrides — and it is a constant for the same reason as the one
	// above: the renderer, a test and the screen must quote one string.
	compactionNoteFlagged = "[flag]"
	// compactionNoteGateOn is why the gate-on row carries a note at all: the
	// key is real, editable and, with compaction-profile off, does nothing.
	// This is the row most likely to generate "I set it and nothing happened".
	compactionNoteGateOn = "honoured only while compaction-profile is on"
	// The three read-only rows' reasons — two frozen for the process (which
	// scorer, and therefore which model id), one read by nobody at runtime.
	// Each says WHY, because "read-only" without a reason reads as an unfinished
	// screen. The model row's note also names where the SAME id is printed
	// outside the TUI, so a user vetting a pin offline lands on one answer.
	compactionNoteBackend          = "the scorer is fixed for the life of the process"
	compactionNoteModel            = "pinned by config.json compaction-model or JEV_MODEL; needs a restart — -check-compaction prints the same id"
	compactionNoteThresholdPercent = "not consumed at runtime — only a startup warning reads it"

	// compactionNone is how the roles row renders an empty selection. "none"
	// rather than "" so the cell is visibly answered: an empty cell next to a
	// key named compaction-protected-roles reads as a render bug.
	compactionNone = "none"
	// compactionNoneResolved is the backend row's answer when no scorer was
	// resolved — the state a refusal later names, so the table should show it.
	compactionNoneResolved = "none resolved"
	// compactionUnset is what the numeric rows say for a value that was never
	// set, and the tri row's word for nil. Same reason as compactionNone, plus
	// the ratio row's: "0" would be a real threshold, and a wrong one.
	compactionUnset = "unset"
)

// compactionEditRow is one editable line of the /compaction table.
//
// `key` is the literal config.json key, verbatim, because it is what the user
// greps for in `late config show` and what an advisory names back to them. The
// one row with no key is the write-destination row, which edits no key and says
// so with the label "write to".
//
// `value` is the CURRENT rendering, so the table is a snapshot the caller
// rebuilds after every edit rather than a live view over the draft.
//
// `scope` is exactly one of "live", "save", "restart" — what pressing the key is
// actually worth. `note` carries the ASCII-only markers ("(!live)") and the
// short reasons; it is where the row stops being a knob and starts being an
// answer.
//
// `step` mutates the draft for a left/right press (dir < 0 is "toward less /
// previous", dir > 0 the other way) and must CLAMP rather than reject: a step is
// a thumb on a slider, and the ranges are the config resolvers'. Exact values go
// through the parse* helpers, which DO report out-of-range instead of clamping —
// a typed value the config layer would reject must never be accepted silently.
type compactionEditRow struct {
	key   string
	label string
	kind  compactionEditKind
	value string
	scope string
	note  string
	step  func(d *CompactionDraft, dir int)
}

// steppable reports whether left/right mean anything on this row. Read-only rows
// have no step, and the handler must not call a nil func to find out — the
// renderer prints "—" in the value column instead.
func (r compactionEditRow) steppable() bool { return r.step != nil }

// compactionEditRows builds the whole table, in this exact order and with these
// exact key strings.
//
// The order is not decoration: it runs mode first (the one switch that changes
// whether everything below it can do anything at all), then the score knobs
// grouped as the pipeline consults them, then the profile group with the note
// that ties them to compaction-profile, then the two history-side switches, then
// where a write goes, and finally the three read-only rows at the bottom — so the
// last thing on screen is the list of things this run cannot change, which is
// where a reader looks for "why did nothing happen".
//
// It takes the draft by pointer and reads only it: no I/O, no configenv.Detect,
// no LoadConfig (both create files), nothing that may run inside Update. The
// enumerations come from internal/config — modes from
// appconfig.CompactionMode{Off,Shadow,Enabled}, roles from
// appconfig.CompactionRoleNames — so this table cannot grow a vocabulary of its
// own that the resolvers then reject.
func compactionEditRows(d *CompactionDraft) []compactionEditRow {
	if d == nil {
		return nil
	}

	rows := make([]compactionEditRow, 0, 18)

	// 1. compaction-mode — the switch everything else hangs off. (!live) here
	// is the commonest case of all: a -compaction-mode flag, or startup's
	// enabled→shadow fallback, both of which make the file and the run disagree
	// before the user has touched anything.
	modeNote := ""
	if d.Mode != d.AppliedMode {
		modeNote = compactionNoteNotLive
	}
	rows = append(rows, compactionEditRow{
		key:   "compaction-mode",
		label: "mode",
		kind:  editEnum,
		value: compactionWordValue(d.Mode),
		scope: compactionScopeLive,
		note:  modeNote,
		step: func(d *CompactionDraft, dir int) {
			d.Mode = cycleCompactionValue(d.Mode, compactionModeOptions(), dir)
		},
	})

	// 2. compaction-threshold — the score cutoff, and the knob the flag can
	// hold open for the whole run (see compactionRowFlagged).
	thresholdNote := ""
	if compactionRatiosDiffer(d.Threshold, d.AppliedThreshold) {
		thresholdNote = compactionNoteNotLive
	}
	rows = append(rows, compactionEditRow{
		key:   "compaction-threshold",
		label: "score threshold",
		kind:  editRatio,
		value: formatCompactionRatio(d.Threshold),
		scope: compactionScopeLive,
		note:  thresholdNote,
		step: func(d *CompactionDraft, dir int) {
			d.Threshold = stepCompactionRatio(d.Threshold, dir)
		},
	})

	// 3-5. The three percentage gates, in the order the admission path applies
	// them: the elide tripwire, the protected-kind floor, the quarantine level.
	rows = append(rows,
		compactionEditRow{
			key:   "compaction-max-elide-percent",
			label: "max elide",
			kind:  editPercent,
			value: compactionPercentValue(d.MaxElidePercent),
			scope: compactionScopeLive,
			step: func(d *CompactionDraft, dir int) {
				d.MaxElidePercent = stepCompactionPercent(d.MaxElidePercent, dir)
			},
		},
		compactionEditRow{
			key:   "compaction-protected-floor",
			label: "protected floor",
			kind:  editPercent,
			value: compactionPercentValue(d.ProtectedFloor),
			scope: compactionScopeLive,
			step: func(d *CompactionDraft, dir int) {
				d.ProtectedFloor = stepCompactionPercent(d.ProtectedFloor, dir)
			},
		},
		compactionEditRow{
			key:   "compaction-injection-threshold-percent",
			label: "quarantine at",
			kind:  editPercent,
			value: compactionPercentValue(d.InjectionPercent),
			scope: compactionScopeLive,
			step: func(d *CompactionDraft, dir int) {
				d.InjectionPercent = stepCompactionPercent(d.InjectionPercent, dir)
			},
		},
	)

	// 6. compaction-gate-on — "keep" plus one "role:<r>" per vocabulary role,
	// and the row that carries the honestest note on the screen: the key is
	// real, this row edits it, and with compaction-profile off it changes
	// nothing at all. Saying that on the row is cheaper than being told by a
	// shadow log.
	rows = append(rows, compactionEditRow{
		key:   "compaction-gate-on",
		label: "gate on",
		kind:  editEnum,
		value: compactionGateOnValue(d.GateOn),
		scope: compactionScopeLive,
		note:  compactionNoteGateOn,
		step: func(d *CompactionDraft, dir int) {
			d.GateOn = cycleCompactionValue(d.GateOn, compactionGateOnOptions(), dir)
		},
	})

	rows = append(rows, compactionEditRow{
		key:   "compaction-profile",
		label: "profile",
		kind:  editBool,
		value: compactionBoolValue(d.Profile),
		scope: compactionScopeLive,
		step:  func(d *CompactionDraft, _ int) { d.Profile = !d.Profile },
	})

	// 8. compaction-quarantine-rejected — the tri-state row, rendered so the
	// unset state is VISIBLE as unset: "false" and unset both mean refused
	// content stays put in behaviour terms only if the pipeline's default is
	// still quarantine, and a row that printed "false" for both would be one
	// config-refactor away from lying.
	rows = append(rows, compactionEditRow{
		key:   "compaction-quarantine-rejected",
		label: "quarantine refused",
		kind:  editTri,
		value: compactionTriValue(d.QuarantineRejected),
		scope: compactionScopeLive,
		step: func(d *CompactionDraft, dir int) {
			d.QuarantineRejected = cycleCompactionTri(d.QuarantineRejected, dir)
		},
	})

	rows = append(rows, compactionEditRow{
		key:   "compaction-protected-roles",
		label: "protected roles",
		kind:  editRoles,
		value: compactionRolesValue(d.ProtectedRoles),
		scope: compactionScopeLive,
		step:  func(d *CompactionDraft, dir int) { cycleCompactionRoles(d, dir) },
	})

	// 10. compaction-thresholds — the map. The value cell counts rather than
	// lists: the keys are long ("tool:bash/stacktrace") and there is a sub-list
	// below for them; the count is what belongs in the column.
	//
	// Its row-level step drives the alphabetically FIRST entry in both
	// directions, which is the only deterministic target this layer has — the
	// sub-cursor is screen state, not draft state (Model.CEditRowCursor), and
	// the row table is built from the draft alone. The per-entry helpers
	// (stepCompactionOverride, setCompactionOverride, deleteCompactionOverride)
	// are what the handler uses once the cursor is inside the sub-list; keeping
	// this step non-nil means a stray left/right adjusts a real value instead of
	// falling off the end of a switch.
	rows = append(rows, compactionEditRow{
		key:   "compaction-thresholds",
		label: "per-tool overrides",
		kind:  editOverrides,
		value: compactionOverridesValue(len(d.Thresholds)),
		scope: compactionScopeLive,
		step: func(d *CompactionDraft, dir int) {
			if keys := compactionOverrideKeys(d); len(keys) > 0 {
				stepCompactionOverride(d, keys[0], dir)
			}
		},
	})

	rows = append(rows, compactionEditRow{
		key:   "compaction-retrieval",
		label: "retrieval",
		kind:  editBool,
		value: compactionBoolValue(d.Retrieval),
		scope: compactionScopeLive,
		step:  func(d *CompactionDraft, _ int) { d.Retrieval = !d.Retrieval },
	})

	rows = append(rows,
		compactionEditRow{
			key:   "jev-autocompact",
			label: "auto-compact",
			kind:  editBool,
			value: compactionBoolValue(d.Autocompact),
			scope: compactionScopeLive,
			step:  func(d *CompactionDraft, _ int) { d.Autocompact = !d.Autocompact },
		},
		compactionEditRow{
			key:   "jev-autocompact-percent",
			label: "auto-compact at",
			kind:  editPercent,
			value: compactionPercentValue(d.AutocompactPercent),
			scope: compactionScopeLive,
			step: func(d *CompactionDraft, dir int) {
				d.AutocompactPercent = stepCompactionPercent(d.AutocompactPercent, dir)
			},
		},
		compactionEditRow{
			key:   "compaction-handoff-percent",
			label: "handoff at",
			kind:  editPercent,
			value: compactionPercentValue(d.HandoffPercent),
			scope: compactionScopeLive,
			step: func(d *CompactionDraft, dir int) {
				d.HandoffPercent = stepCompactionHandoffPercent(d.HandoffPercent, dir)
			},
		},
	)

	// 14. The write destination. No key — it edits no setting — and the only
	// "save"-scoped row on the screen, because choosing a layer changes nothing
	// until a write happens, and which layer gets chosen is the difference
	// between a durable config.json and a copy that dies with the container.
	rows = append(rows, compactionEditRow{
		key:   "",
		label: "write to",
		kind:  editEnum,
		value: compactionWordValue(d.Layer),
		scope: compactionScopeSave,
		step: func(d *CompactionDraft, dir int) {
			d.Layer = cycleCompactionValue(d.Layer, compactionLayerOptions(), dir)
		},
	})

	// 15-17. The read-only rows, last, and each with its reason.
	rows = append(rows,
		compactionEditRow{
			key:   "compaction-backend",
			label: "scorer backend",
			kind:  editReadOnly,
			value: compactionBackendValue(d.Backend),
			scope: compactionScopeRestart,
			note:  compactionNoteBackend,
		},
		compactionEditRow{
			// compaction-model goes directly under the backend it belongs to,
			// because naming the scorer is half an answer: "gateway" says nothing
			// about which decisions model the run actually sends. Read-only for
			// the same structural reason — the decisions client is built once at
			// startup from config.json compaction-model or JEV_MODEL — so this
			// screen can report the pin and must not pretend to change it.
			key:   "compaction-model",
			label: "scorer model",
			kind:  editReadOnly,
			value: compactionModelValue(d.Model),
			scope: compactionScopeRestart,
			note:  compactionNoteModel,
		},
		compactionEditRow{
			// compaction-threshold-percent is read-only for a different and
			// slightly embarrassing reason: no runtime path consumes it at all
			// (only a startup warning reads it), and CompactionDraft carries no
			// field for it because the editor cannot show a value it does not
			// read and must not write a value it cannot apply. "unchanged" is
			// the truthful cell: whatever is in config.json stays there.
			key:   "compaction-threshold-percent",
			label: "context-usage level",
			kind:  editReadOnly,
			value: "unchanged",
			scope: compactionScopeRestart,
			note:  compactionNoteThresholdPercent,
		},
	)

	return rows
}

// The numeric ranges and step sizes. Named because they are the config
// resolvers' ranges (config.go: percentages 1..100 with the 0-means-default
// convention, scores in (0,1]) and a step that disagreed with them could produce
// a draft no resolver would accept.
const (
	compactionPercentMin        = 1
	compactionPercentMax        = 100
	compactionPercentStep       = 5
	compactionHandoffPercentMin = appconfig.MinCompactionHandoffPercent
	compactionHandoffPercentMax = appconfig.MaxCompactionHandoffPercent
	// compactionRatioStep is deliberately coarse: the row is a thumb, and 0.01
	// across (0,1] is 100 presses at most. Exact values are typed.
	compactionRatioStep = 0.01
	// compactionRatioQuantum rounds step arithmetic to 4 decimals. Repeated
	// +/- 0.01 in binary float otherwise drifts (0.35 -> 0.38999999999999996),
	// and a draft that drifts makes dirty-comparison and a future writer chase
	// representation noise. 1e-4 is far below any value a user can type at the
	// row's 2-decimal display, so no real edit is lost to it.
	compactionRatioQuantum = 1e4
	// compactionRatioEpsilon is what "differs" means for a score. It exists so
	// the (!live) marker cannot fire on float noise between a resolver's answer
	// and the draft copied out of it, while a real 0.01 change always fires.
	compactionRatioEpsilon = 1e-9

	// compactionGateOnKeep is the gate-on vocabulary's first value: gate on the
	// keep question (the config package's own default, restated here only
	// because config exports the role names but not this literal).
	compactionGateOnKeep = "keep"

	// The "write to" row's two values, spelled as configenv.LayerUser and
	// configenv.LayerProject do. container is deliberately absent: a layer that
	// cannot outlive the run is never a write destination.
	compactionLayerUser    = "user"
	compactionLayerProject = "project"
)

// The range sentences the parse errors carry. An error here has to name the
// allowed range because the row that rejected the input is a text field: "bad
// value" would send the user back to the docs, and the whole point of the
// validator is that it is the doc.
const (
	compactionRatioRange          = "a score in (0,1], e.g. 0.35 or 35%"
	compactionPercentRange        = "an integer percentage from 1 to 100"
	compactionHandoffPercentRange = "an integer percentage from 50 to 90"
)

// compactionModeOptions is the compaction-mode vocabulary, in the order the
// staged rollout goes: off, shadow, enabled. Straight from the config constants
// so a fourth mode added there appears here on the next build.
func compactionModeOptions() []string {
	return []string{
		appconfig.CompactionModeOff,
		appconfig.CompactionModeShadow,
		appconfig.CompactionModeEnabled,
	}
}

// compactionGateOnOptions is the compaction-gate-on vocabulary: "keep" first,
// then one "role:<r>" per role in appconfig.CompactionRoleNames — the exact
// shape appconfig.ResolveCompactionGateOn accepts, so nothing this row can
// produce can be rejected at load time.
func compactionGateOnOptions() []string {
	options := make([]string, 0, len(appconfig.CompactionRoleNames)+1)
	options = append(options, compactionGateOnKeep)
	for _, role := range appconfig.CompactionRoleNames {
		options = append(options, "role:"+role)
	}
	return options
}

// compactionLayerOptions is the write-destination vocabulary.
func compactionLayerOptions() []string {
	return []string{compactionLayerUser, compactionLayerProject}
}

// cycleCompactionValue moves through a closed vocabulary, wrapping at both ends.
//
// A value outside the vocabulary (a config.json that predates it, or a draft
// built by a test) is not silently replaced: from an unknown current value,
// dir > 0 lands on the first option and dir < 0 on the last, so the first press
// always produces a legal value and neither direction can lose the user's entry
// before they meant to.
func cycleCompactionValue(current string, options []string, dir int) string {
	if len(options) == 0 {
		return current
	}
	idx := slices.Index(options, current)
	if dir < 0 {
		if idx < 0 {
			return options[len(options)-1]
		}
		return options[(idx-1+len(options))%len(options)]
	}
	if idx < 0 {
		return options[0]
	}
	return options[(idx+1)%len(options)]
}

// stepCompactionPercent moves a percentage by the coarse step and CLAMPS at the
// bounds: a step is not a request to leave the range the resolver accepts, and
// pressing right at 100 staying at 100 is the correct answer, not an error.
func stepCompactionPercent(value, dir int) int {
	if dir < 0 {
		value -= compactionPercentStep
	} else {
		value += compactionPercentStep
	}
	if value < compactionPercentMin {
		value = compactionPercentMin
	}
	if value > compactionPercentMax {
		value = compactionPercentMax
	}
	return value
}

// stepCompactionHandoffPercent moves compaction-handoff-percent by 5 and
// clamps within [50, 90].
func stepCompactionHandoffPercent(value, dir int) int {
	if value < compactionHandoffPercentMin || value > compactionHandoffPercentMax {
		if dir < 0 {
			return compactionHandoffPercentMax
		}
		return compactionHandoffPercentMin
	}
	if dir < 0 {
		value -= compactionPercentStep
	} else {
		value += compactionPercentStep
	}
	if value < compactionHandoffPercentMin {
		value = compactionHandoffPercentMin
	}
	if value > compactionHandoffPercentMax {
		value = compactionHandoffPercentMax
	}
	return value
}

// stepCompactionRatio moves a score by 0.01 and clamps into (0,1] — never 0,
// because 0 is not a threshold but the config package's sentinel for "unset",
// and a draft that reached 0 would be written as an absent key and silently
// revert to the default.
//
// A value already at or below one step is left ALONE on the way down: the floor
// is min(0.01, value), so a typed 0.005 is not pushed up by a decrement, and the
// minimum reachable from a normal value is 0.01.
func stepCompactionRatio(value float64, dir int) float64 {
	delta := compactionRatioStep
	if dir < 0 {
		delta = -compactionRatioStep
	}
	next := quantizeCompactionRatio(value + delta)
	if next > 1 {
		next = 1
	}
	if next <= 0 {
		if value > 0 && value <= compactionRatioStep {
			return quantizeCompactionRatio(value)
		}
		// Unset (or already invalid): one step inside the range, in the
		// direction asked, rather than staying out of it.
		next = compactionRatioStep
	}
	return next
}

// quantizeCompactionRatio rounds to the step quantum, killing binary drift only.
func quantizeCompactionRatio(v float64) float64 {
	return math.Round(v*compactionRatioQuantum) / compactionRatioQuantum
}

// compactionRatiosDiffer is "not the same score", with the epsilon that keeps
// representation noise off the (!live) marker.
func compactionRatiosDiffer(a, b float64) bool {
	return math.Abs(a-b) > compactionRatioEpsilon
}

// cycleCompactionTri walks the tri-state switch: unset -> true -> false -> unset
// going up, the reverse going down, wrapping in both directions.
//
// Every result is a FRESH *bool: the draft must never hold the same pointer as
// the snapshot it is being compared against, and nothing here may mutate through
// a pointer it was handed (Clone minted its own copy of the pointee for exactly
// this reason).
func cycleCompactionTri(current *bool, dir int) *bool {
	yes, no := true, false
	switch {
	case current == nil:
		// From unset, "down" wraps to false rather than to true: the unset
		// state sits BEFORE true in the cycle documented above.
		if dir < 0 {
			return &no
		}
		return &yes
	case *current:
		if dir < 0 {
			return nil
		}
		return &no
	default:
		if dir < 0 {
			return &yes
		}
		return nil
	}
}

// cycleCompactionRoles moves the role selection by one, forward and back, over
// appconfig.CompactionRoleNames: dir > 0 protects the first role not yet
// protected (and wraps to none when all are), dir < 0 releases the last protected
// one (and wraps to all when none are).
//
// WHY THE CURSOR IS DERIVED AND NOT PASSED: the sub-cursor is screen state
// (Model.CEditRowCursor), while this layer is built from the draft alone, so the
// draft is the only thing a step may consult. Deriving it keeps the two
// directions inverses of each other — right then left removes what right just
// added — which is what a stepper has to be for the table to be undoable by
// pressing keys. A handler that wants to toggle one NAMED role (a click, or a
// cursor it owns) calls toggleCompactionRole instead; both go through the same
// normalisation, so they cannot produce differently-shaped slices.
func cycleCompactionRoles(d *CompactionDraft, dir int) {
	if d == nil {
		return
	}
	if dir > 0 {
		for _, role := range appconfig.CompactionRoleNames {
			if !slices.Contains(d.ProtectedRoles, role) {
				d.ProtectedRoles = appendCompactionRole(d.ProtectedRoles, role)
				return
			}
		}
		// All roles protected: wrap to none, the same way an enum wraps.
		d.ProtectedRoles = nil
		return
	}
	for i := len(appconfig.CompactionRoleNames) - 1; i >= 0; i-- {
		role := appconfig.CompactionRoleNames[i]
		if slices.Contains(d.ProtectedRoles, role) {
			d.ProtectedRoles = removeCompactionRole(d.ProtectedRoles, role)
			return
		}
	}
	// Nothing protected: wrap to protecting everything.
	d.ProtectedRoles = slices.Clone(appconfig.CompactionRoleNames)
}

// toggleCompactionRole turns one named role on or off, reporting whether
// anything changed (a handler needs that to decide whether the draft became
// dirty). Names outside the vocabulary are refused, not added: the config
// resolver drops unknown entries with a warning at load, so accepting one here
// would hand the user a value that cannot survive a round trip.
func toggleCompactionRole(d *CompactionDraft, role string) bool {
	if d == nil || !appconfig.IsCompactionRole(role) {
		return false
	}
	if slices.Contains(d.ProtectedRoles, role) {
		d.ProtectedRoles = removeCompactionRole(d.ProtectedRoles, role)
		return true
	}
	updated := appendCompactionRole(d.ProtectedRoles, role)
	if len(updated) == len(d.ProtectedRoles) {
		return false
	}
	d.ProtectedRoles = updated
	return true
}

// appendCompactionRole adds one role, if legal and not already present,
// returning a slice in appconfig.CompactionRoleNames order and free of
// duplicates.
//
// Rebuilding from the vocabulary is what makes sorted-and-deduplicated the
// structure's invariant rather than a rule each caller has to remember; the side
// effect is that an entry the resolver would drop with a warning does not survive
// an edit here, which is fine because a resolved draft can never contain one.
func appendCompactionRole(roles []string, role string) []string {
	if !appconfig.IsCompactionRole(role) || slices.Contains(roles, role) {
		return roles
	}
	out := make([]string, 0, len(roles)+1)
	for _, candidate := range appconfig.CompactionRoleNames {
		if candidate == role || slices.Contains(roles, candidate) {
			out = append(out, candidate)
		}
	}
	return out
}

// removeCompactionRole drops one role, leaving the rest in order. It returns a
// fresh slice so the draft never shares a backing array with a snapshot.
func removeCompactionRole(roles []string, role string) []string {
	out := make([]string, 0, len(roles))
	for _, r := range roles {
		if r != role {
			out = append(out, r)
		}
	}
	return out
}

// compactionOverrideKeys lists the override keys in sorted order: a map has no
// order, and a list a cursor can sit on must have one that is the same on every
// frame (rendering order, the sub-list, and the row-level step all read this).
func compactionOverrideKeys(d *CompactionDraft) []string {
	if d == nil || len(d.Thresholds) == 0 {
		return nil
	}
	keys := make([]string, 0, len(d.Thresholds))
	for key := range d.Thresholds {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// setCompactionOverride writes one entry, minting the map only when an entry is
// actually added: a nil map means "the file never said anything", and an empty
// one is a different statement to the writer (see the draft's field doc), so
// browsing the row must not be able to create it.
func setCompactionOverride(d *CompactionDraft, key string, value float64) {
	if d == nil || key == "" {
		return
	}
	if d.Thresholds == nil {
		d.Thresholds = map[string]float64{}
	}
	d.Thresholds[key] = value
}

// deleteCompactionOverride removes one entry, reporting whether it was there. It
// deliberately leaves an emptied map in place rather than restoring nil: the
// user deleted the last override, which IS a change from having none recorded,
// and compactionDraftDirty compares nil against empty for exactly that reason.
func deleteCompactionOverride(d *CompactionDraft, key string) bool {
	if d == nil || len(d.Thresholds) == 0 {
		return false
	}
	if _, ok := d.Thresholds[key]; !ok {
		return false
	}
	delete(d.Thresholds, key)
	return true
}

// stepCompactionOverride steps ONE entry's score by the same range-correct rule
// as the threshold row, reporting whether anything changed. Keys that are not
// present are ignored rather than created: a step is an edit of an existing
// value, and inventing a "tool:whatever" key on a stray keypress would write a
// cutoff for a tool nobody named.
func stepCompactionOverride(d *CompactionDraft, key string, dir int) bool {
	if d == nil {
		return false
	}
	current, ok := d.Thresholds[key]
	if !ok {
		return false
	}
	next := stepCompactionRatio(current, dir)
	if next == current {
		return false
	}
	d.Thresholds[key] = next
	return true
}

// compactionPercentValue renders a percentage row's value cell.
func compactionPercentValue(v int) string {
	if v < compactionPercentMin {
		// 0 is the config package's "unset — the default applies" sentinel, not
		// a percentage. Printing "0%" would claim a level that means nothing.
		return compactionUnset
	}
	return strconv.Itoa(v) + "%"
}

// compactionBoolValue renders a switch. "true"/"false" are the words config.json
// uses, so the row and `late config show` say the same thing about one setting.
func compactionBoolValue(v bool) string {
	return strconv.FormatBool(v)
}

// compactionTriValue renders the tri-state row. Unset is spelled out WITH the
// default it inherits, because the distinction between "unset, so quarantine"
// and "false, so do not" is the entire content of the row.
func compactionTriValue(v *bool) string {
	if v == nil {
		return "unset (default: quarantine)"
	}
	return strconv.FormatBool(*v)
}

// compactionRolesValue renders the role list as a comma list, or "none".
func compactionRolesValue(roles []string) string {
	if len(roles) == 0 {
		return compactionNone
	}
	return strings.Join(roles, ", ")
}

// compactionOverridesValue renders the count, singular for one entry: "1
// overrides" is the kind of sloppiness that makes a user doubt the number next
// to it.
func compactionOverridesValue(n int) string {
	if n == 1 {
		return "1 override"
	}
	return fmt.Sprintf("%d overrides", n)
}

// compactionWordValue renders a string-valued row's cell. An empty value prints
// as compactionUnset rather than as nothing: a blank cell in a table whose whole
// contract is that every row is answered reads as a render bug — and for the two
// rows this covers (mode, write-to) empty really means "this run carries no
// answer" (compaction never wired; no destination resolved), which is a fact
// worth printing, not a fact worth hiding.
func compactionWordValue(v string) string {
	if v == "" {
		return compactionUnset
	}
	return v
}

// compactionGateOnValue renders the gate-on cell, mapping the empty value to
// "keep" rather than to "unset". That is the one string row where an absent
// value HAS an answer: appconfig.ResolveCompactionGateOn resolves an unset entry
// to "keep", so "keep" is what this run does and what `late config show` will
// report, and printing "unset" here would make the table disagree with the file.
func compactionGateOnValue(v string) string {
	if v == "" {
		return compactionGateOnKeep
	}
	return v
}

// compactionBackendValue renders the read-only backend row.
func compactionBackendValue(backend string) string {
	if backend == "" {
		return compactionNoneResolved
	}
	return backend
}

// compactionModelValue renders the read-only scorer-model row: the decisions
// model id verbatim, because an id is exactly the kind of string that must not
// be paraphrased (a row reading "jev-lts" where config.json says
// "~typesafe/jev-lts" is a row nobody can grep for).
//
// Empty prints "n/a" and NOT compactionUnset. "unset" would say "no pin, so set
// one", and that is the wrong truth here: an empty Model means this run has no
// scorer model to name at all — it scores with the scripted offline scorer, or
// the pipeline is stale and keeps its last decision — which is a state with no
// value to type into any field, and one the backend row beside it already
// spells out as "offline" or "stale".
func compactionModelValue(model string) string {
	if model == "" {
		return "n/a"
	}
	return model
}

// compactionRowFlagged reports whether a startup flag overrides this row's key
// for the rest of the process, so the renderer can print "[flag]" beside it.
//
// It is the second half of the honesty pair: "(!live)" says the draft and the run
// disagree now, "[flag]" says they will keep disagreeing however many times the
// user saves, because -compaction-threshold (and friends) were on the command
// line. A saved value that is correct and still not in effect is precisely the
// "I set it and nothing happened" report, so the screen says it before the user
// has to ask.
func compactionRowFlagged(d CompactionDraft, key string) bool {
	if key == "" || len(d.FlagOverrides) == 0 {
		return false
	}
	return slices.Contains(d.FlagOverrides, key)
}

// parseCompactionRatio parses a typed score for the ratio row and for an
// override's value.
//
// It REJECTS instead of clamping, and its error names the range: a typed value
// the config layer would refuse (ResolveCompactionScoreThreshold warns and falls
// back to the default for anything outside (0,1]) must never be accepted
// silently here, or the editor would show a number config.json then quietly
// replaces. Accepted spellings: "0.4", ".4", "1", "40%" (a percent is divided by
// 100, because the row's neighbours are percentages and people read a score as
// one), surrounding spaces, and anything Go's float syntax accepts.
func parseCompactionRatio(raw string) (float64, error) {
	text := strings.TrimSpace(raw)
	isPercent := strings.HasSuffix(text, "%")
	if isPercent {
		text = strings.TrimSpace(strings.TrimSuffix(text, "%"))
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		// NaN and ±Inf parse successfully under Go's float syntax and would
		// slip through the range test's comparisons below, so they are refused
		// with the bad number rather than becoming a threshold no scorer could
		// ever meet.
		return 0, fmt.Errorf("%q is not a number: a compaction threshold is %s", raw, compactionRatioRange)
	}
	if isPercent {
		value /= 100
	}
	if value <= 0 || value > 1 {
		return 0, fmt.Errorf("%q is outside (0,1]: a compaction threshold is %s", raw, compactionRatioRange)
	}
	return value, nil
}

// parseCompactionPercent parses a typed percentage for the percentage rows
// (1..100), rejecting a non-integer and anything out of range with the range in
// the message — the same range every config percentage resolver enforces, and
// for the same reason: 0 is the resolver's "unset" sentinel, so accepting a
// typed 0 would show the user a value that resolves back to the default.
func parseCompactionPercent(raw string) (int, error) {
	text := strings.TrimSpace(raw)
	text = strings.TrimSpace(strings.TrimSuffix(text, "%"))
	value, err := strconv.Atoi(text)
	if err != nil {
		return 0, fmt.Errorf("%q is not an integer: a percentage row takes %s", raw, compactionPercentRange)
	}
	if value < compactionPercentMin || value > compactionPercentMax {
		return 0, fmt.Errorf("%q is outside 1..100: a percentage row takes %s", raw, compactionPercentRange)
	}
	return value, nil
}

// parseCompactionHandoffPercent parses a typed percentage for
// compaction-handoff-percent (50..90), rejecting out-of-range inputs.
func parseCompactionHandoffPercent(raw string) (int, error) {
	text := strings.TrimSpace(raw)
	text = strings.TrimSpace(strings.TrimSuffix(text, "%"))
	value, err := strconv.Atoi(text)
	if err != nil {
		return 0, fmt.Errorf("%q is not an integer: compaction-handoff-percent takes %s", raw, compactionHandoffPercentRange)
	}
	if value < compactionHandoffPercentMin || value > compactionHandoffPercentMax {
		return 0, fmt.Errorf("%q is outside 50..90: compaction-handoff-percent takes %s", raw, compactionHandoffPercentRange)
	}
	return value, nil
}

// parseCompactionMode validates a typed compaction-mode against the config
// package's own vocabulary (appconfig.IsValidCompactionMode) rather than a
// private list, so the editor cannot accept a mode the loader would warn about
// and replace with DefaultCompactionMode.
func parseCompactionMode(raw string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(raw))
	if !appconfig.IsValidCompactionMode(mode) {
		return "", fmt.Errorf("%q is not a compaction mode: %s", raw,
			strings.Join(compactionModeOptions(), "|"))
	}
	return mode, nil
}

// parseCompactionGateOn validates a typed compaction-gate-on value: "keep" or
// "role:<name>" with a role from appconfig.CompactionRoleNames — the exact
// vocabulary the row cycles, so the enumeration is stated once.
//
// It restates appconfig.ResolveCompactionGateOn's rule because that resolver only
// WARNS and falls back to "keep", which is the right behaviour for loading a file
// and the wrong behaviour for a value someone just typed: here it is an error
// naming the accepted forms.
func parseCompactionGateOn(raw string) (string, error) {
	value := strings.ToLower(strings.TrimSpace(raw))
	if slices.Index(compactionGateOnOptions(), value) < 0 {
		return "", fmt.Errorf("%q is not a gate-on value: %s", raw,
			strings.Join(compactionGateOnOptions(), "|"))
	}
	return value, nil
}

// parseCompactionOverride parses one "key=value" entry for the
// compaction-thresholds row: the key is "tool:<name>" with an optional
// "/<kind>" suffix from appconfig.CompactionSegmentKinds, and the value goes
// through parseCompactionRatio, so an override cannot be more permissive than
// the threshold row itself.
//
// The key shape is restated from config.validThresholdKey (unexported there, and
// its resolver drops malformed entries with a warning rather than returning an
// error — which is right for loading a file and wrong for typing a value you are
// about to be told was ignored). Keep the two in step: if config's rules change,
// this must too, or the editor will accept keys that vanish at the next start.
func parseCompactionOverride(raw string) (string, float64, error) {
	keyPart, valuePart, ok := strings.Cut(raw, "=")
	if !ok {
		return "", 0, fmt.Errorf("%q is not key=value: an override is \"tool:<name>%s=<%s>\"",
			raw, "/<kind>", compactionRatioRange)
	}
	key := strings.TrimSpace(keyPart)
	if err := validCompactionOverrideKey(key); err != nil {
		return "", 0, fmt.Errorf("%q: %s", raw, err)
	}
	value, err := parseCompactionRatio(valuePart)
	if err != nil {
		return "", 0, fmt.Errorf("%q: %s", raw, err)
	}
	return key, value, nil
}

// validCompactionOverrideKey checks one compaction-thresholds key shape: a
// "tool:" prefix, a non-empty tool name of [A-Za-z0-9_]+, and an optional known
// segment kind after a single "/". The error states the accepted shape, because
// that is what the user is typing toward.
func validCompactionOverrideKey(key string) error {
	base, kind, hasKind := strings.Cut(key, "/")
	if hasKind && !appconfig.IsCompactionSegmentKind(kind) {
		return fmt.Errorf("unknown segment kind %q (known kinds: %s)", kind,
			strings.Join(appconfig.CompactionSegmentKinds, "|"))
	}
	name, ok := strings.CutPrefix(base, "tool:")
	if !ok || name == "" {
		return fmt.Errorf(`expected "tool:<name>" or "tool:<name>/<kind>"`)
	}
	for _, r := range name {
		if r == '_' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			continue
		}
		return fmt.Errorf("tool name %q must be [A-Za-z0-9_]+", name)
	}
	return nil
}

// formatCompactionRatio renders a score at two decimals with trailing zeros
// stripped ("0.35", "0.5", "1"), and NEVER as a bare "0".
//
// The never-0 rule is not cosmetic. A score of 0 is the config package's
// sentinel for "unset", and "0" printed in a value column is exactly what
// "elide everything scoring below zero" would look like — so an unset draft
// renders "unset", and a positive score too small to show at two decimals
// renders "<0.01", which states the precision limit instead of inventing a
// threshold.
func formatCompactionRatio(v float64) string {
	if v <= 0 {
		return compactionUnset
	}
	text := strings.TrimSuffix(strings.TrimRight(strconv.FormatFloat(v, 'f', 2, 64), "0"), ".")
	if text == "" || text == "0" {
		return "<0.01"
	}
	return text
}

// compactionDraftDirty reports whether the draft differs from what is applied —
// which is what makes the esc toast honest ("unapplied changes discarded" only
// when something would actually be discarded) and lets the handler skip a commit
// that would write nothing.
//
// Every EDITABLE field is compared; the read-only context (AppliedMode,
// AppliedThreshold, Backend, FlagOverrides) is not, because a draft built from a
// snapshot differs from that snapshot in exactly those fields by construction.
//
// Two comparison rules carry weight:
//   - Thresholds distinguishes nil from an empty map, because they are different
//     instructions to the writer (an empty set must never delete a user's
//     recorded overrides), so "no overrides recorded" and "overrides cleared"
//     are different edits.
//   - ProtectedRoles is compared IN ORDER and treats nil and empty alike: order
//     is what the row's own normalisation guarantees, and toggling a role on and
//     back off must read as clean, not as a pending change to a list whose
//     order no reader consults.
func compactionDraftDirty(d, applied CompactionDraft) bool {
	if d.Mode != applied.Mode {
		return true
	}
	if d.GateOn != applied.GateOn {
		return true
	}
	if compactionRatiosDiffer(d.Threshold, applied.Threshold) {
		return true
	}
	if d.MaxElidePercent != applied.MaxElidePercent ||
		d.ProtectedFloor != applied.ProtectedFloor ||
		d.InjectionPercent != applied.InjectionPercent ||
		d.AutocompactPercent != applied.AutocompactPercent ||
		d.HandoffPercent != applied.HandoffPercent {
		return true
	}
	if d.Profile != applied.Profile ||
		d.Retrieval != applied.Retrieval ||
		d.Autocompact != applied.Autocompact {
		return true
	}
	if !compactionTriEqual(d.QuarantineRejected, applied.QuarantineRejected) {
		return true
	}
	if !slices.Equal(d.ProtectedRoles, applied.ProtectedRoles) {
		return true
	}
	return !compactionThresholdsEqual(d.Thresholds, applied.Thresholds)
}

// compactionEditRowList is Model.CEditRowCursor's "the cursor is on the ROW
// list, not inside a sub-list" value.
//
// It is negative because 0 is a real entry index: a draft whose first row is a
// list would otherwise open with the cursor already descended, and the handler
// would step an entry the user never selected. The editor opens with this value,
// `up`/`down` walk the rows from it, and `right`/`enter` on a row that owns a
// list is what descends (see Model.moveCompactionCursor) — which is the only
// order that keeps every row in the table reachable from the keyboard.
const compactionEditRowList = -1

// compactionEditSubList is the row's own list, in the order the editor shows
// it, or nil when the row has none.
//
// It exists because TWO rows are lists rather than single values —
// compaction-thresholds is a map and compaction-protected-roles a multi-toggle —
// and the cursor that walks them is screen state (Model.CEditRowCursor), which
// the draft cannot see. Returning the sorted keys / the vocabulary in one place
// is what keeps the sub-list, the renderer and the stepping code agreeing on
// WHICH entry index 3 is; a map iteration would make the cursor point at a
// different entry on every keystroke.
func compactionEditSubList(d *CompactionDraft, row compactionEditRow) []string {
	if d == nil {
		return nil
	}
	switch row.kind {
	case editOverrides:
		return compactionOverrideKeys(d)
	case editRoles:
		return appconfig.CompactionRoleNames
	default:
		return nil
	}
}

// compactionEditSubSelected is the entry the sub-cursor names, "" when the
// cursor is on the row list rather than inside a sub-list, or when the list
// shrank under it (a delete elsewhere can invalidate it).
func compactionEditSubSelected(d *CompactionDraft, row compactionEditRow, cursor int) string {
	list := compactionEditSubList(d, row)
	if cursor < 0 || cursor >= len(list) {
		return ""
	}
	return list[cursor]
}

// compactionRowTypable reports whether `enter` opens a text entry for this row.
//
// Only the free-form value rows: a score and a percentage (any value in range
// is reachable, and two presses of right cannot reach 0.37) and the override
// map (a key has to be spelled out, there is no other way to name it).
// Everything else is a closed vocabulary or a switch, which left/right already
// covers exactly, so `enter` on those rows steps instead of opening an entry
// that could only hold what a step can already produce.
func compactionRowTypable(row compactionEditRow) bool {
	switch row.kind {
	case editRatio, editPercent, editOverrides:
		return true
	default:
		return false
	}
}

// compactionTypeHint is the entry prompt's example of the expected form. It
// states the SHAPE, not the range — the parser's rejection names the range, and
// repeating it here would put two wordings of one rule on screen at once.
func compactionTypeHint(d *CompactionDraft, row compactionEditRow, sub string) string {
	switch row.kind {
	case editRatio:
		return "0.40"
	case editPercent:
		return "40"
	case editOverrides:
		if sub != "" {
			// Descended into the list: the key is already chosen, so the hint
			// is the entry as it will be written, and a bare score is accepted
			// for it too (see compactionEditEntryTarget).
			return sub + "=" + formatCompactionRatio(d.Thresholds[sub])
		}
		return "tool:<name>[/<kind>]=<0..1>"
	default:
		return ""
	}
}

// compactionEditEntryTarget writes one typed entry into the draft, REJECTING
// anything out of range rather than clamping it: a value the config layer would
// warn about and replace must not be accepted silently here, or the table shows
// a number the next start quietly changes. The errors come from the parse*
// helpers, which name the accepted range, and the handler keeps the entry open
// so the user can fix the text instead of retyping it.
//
// `sub` is the sub-list entry the cursor was on. It matters only for the
// override rows: inside the list, a bare score ("0.2") means "this entry's
// value", because the key is already selected on screen and retyping it is
// busywork; a full "key=value" is still accepted, and is what re-naming an
// entry looks like (it adds the new key; deleting the old one is `d`).
func compactionEditEntryTarget(d *CompactionDraft, row compactionEditRow, sub, raw string) error {
	if d == nil {
		return fmt.Errorf("no draft to edit")
	}
	switch row.kind {
	case editRatio:
		value, err := parseCompactionRatio(raw)
		if err != nil {
			return err
		}
		switch row.key {
		case "compaction-threshold":
			d.Threshold = value
			return nil
		default:
			return fmt.Errorf("%s is not an editable score row", row.key)
		}

	case editPercent:
		if row.key == "compaction-handoff-percent" {
			value, err := parseCompactionHandoffPercent(raw)
			if err != nil {
				return err
			}
			d.HandoffPercent = value
			return nil
		}
		value, err := parseCompactionPercent(raw)
		if err != nil {
			return err
		}
		switch row.key {
		case "compaction-max-elide-percent":
			d.MaxElidePercent = value
		case "compaction-protected-floor":
			d.ProtectedFloor = value
		case "compaction-injection-threshold-percent":
			d.InjectionPercent = value
		case "jev-autocompact-percent":
			d.AutocompactPercent = value
		default:
			return fmt.Errorf("%s is not an editable percentage row", row.key)
		}
		return nil

	case editOverrides:
		if sub != "" && !strings.Contains(raw, "=") {
			value, err := parseCompactionRatio(raw)
			if err != nil {
				return err
			}
			setCompactionOverride(d, sub, value)
			return nil
		}
		key, value, err := parseCompactionOverride(raw)
		if err != nil {
			return err
		}
		setCompactionOverride(d, key, value)
		return nil

	default:
		return fmt.Errorf("%s has no typed value", rowDisplayName(row))
	}
}

// rowDisplayName is how a row is called in prose: its config.json key, since
// that is the string `late config show` answers with, falling back to the label
// for the one row that edits no key.
func rowDisplayName(row compactionEditRow) string {
	if row.key != "" {
		return row.key
	}
	if row.label != "" {
		return row.label
	}
	return "this row"
}

// compactionEditStep applies one left/right press, honouring where the sub
// cursor is. This is the only place the cursor and the draft's steppers meet,
// which is why it dispatches on kind rather than calling row.step blindly:
//
//   - the override LIST steps the entry under the cursor, not the map's first
//     entry (row.step's documented fallback, used when the cursor is on the row
//     list and there is nothing more specific to mean);
//   - the ROLES list toggles the named role, which is what a cursor over a
//     multi-toggle has to do — the row-level cycle would add or remove a role
//     the cursor is not pointing at, so the row and the screen would disagree
//     about what the key changed.
//
// Read-only rows are skipped by the steppable() guard: their step is nil, and
// finding that out by calling it is a panic on a stray keypress.
func compactionEditStep(d *CompactionDraft, row compactionEditRow, sub string, dir int) {
	if d == nil || !row.steppable() {
		return
	}
	switch row.kind {
	case editOverrides:
		if sub != "" {
			stepCompactionOverride(d, sub, dir)
			return
		}
	case editRoles:
		if sub != "" {
			// Direction-aware, because toggleCompactionRole is the row's only
			// "name this role" mutator and left/right must not both do the
			// same thing: right protects the role if it is unprotected, left
			// releases it if it is protected, and a press that would change
			// nothing changes nothing.
			protected := slices.Contains(d.ProtectedRoles, sub)
			if (dir > 0 && !protected) || (dir < 0 && protected) {
				toggleCompactionRole(d, sub)
			}
			return
		}
	}
	row.step(d, dir)
}

// compactionDraftChanges lists what the draft differs from `applied` by, one
// "key: old -> new" line per changed key, in the order the table shows them.
//
// It is compactionDraftDirty's rendering twin: same field list, same two
// structural rules (a tri-state's nil is a value of its own, and the override
// map is compared entry by entry so "cleared" reads as cleared). Both go
// through the same equality helpers on purpose — a row the dirty check calls
// changed and the list does not show would be the worst kind of lie on a screen
// whose whole promise is that it says which knobs moved.
//
// The values are printed by the table's own formatters, so a pending-change
// line and the row above it can never describe one value two ways.
func compactionDraftChanges(d, applied CompactionDraft) []string {
	var lines []string
	change := func(key, from, to string) {
		lines = append(lines, fmt.Sprintf("%s: %s -> %s", key, from, to))
	}

	if d.Mode != applied.Mode {
		change("compaction-mode", compactionWordValue(applied.Mode), compactionWordValue(d.Mode))
	}
	if compactionRatiosDiffer(d.Threshold, applied.Threshold) {
		change("compaction-threshold", formatCompactionRatio(applied.Threshold), formatCompactionRatio(d.Threshold))
	}
	if d.MaxElidePercent != applied.MaxElidePercent {
		change("compaction-max-elide-percent", compactionPercentValue(applied.MaxElidePercent), compactionPercentValue(d.MaxElidePercent))
	}
	if d.ProtectedFloor != applied.ProtectedFloor {
		change("compaction-protected-floor", compactionPercentValue(applied.ProtectedFloor), compactionPercentValue(d.ProtectedFloor))
	}
	if d.InjectionPercent != applied.InjectionPercent {
		change("compaction-injection-threshold-percent", compactionPercentValue(applied.InjectionPercent), compactionPercentValue(d.InjectionPercent))
	}
	if d.GateOn != applied.GateOn {
		change("compaction-gate-on", compactionGateOnValue(applied.GateOn), compactionGateOnValue(d.GateOn))
	}
	if d.Profile != applied.Profile {
		change("compaction-profile", compactionBoolValue(applied.Profile), compactionBoolValue(d.Profile))
	}
	if !compactionTriEqual(d.QuarantineRejected, applied.QuarantineRejected) {
		change("compaction-quarantine-rejected", compactionTriValue(applied.QuarantineRejected), compactionTriValue(d.QuarantineRejected))
	}
	if !slices.Equal(d.ProtectedRoles, applied.ProtectedRoles) {
		change("compaction-protected-roles", compactionRolesValue(applied.ProtectedRoles), compactionRolesValue(d.ProtectedRoles))
	}
	if !compactionThresholdsEqual(d.Thresholds, applied.Thresholds) {
		for _, key := range compactionMergedOverrideKeys(d, applied) {
			from, hadFrom := applied.Thresholds[key]
			to, hadTo := d.Thresholds[key]
			if hadFrom && hadTo {
				if compactionRatiosDiffer(from, to) {
					change("compaction-thresholds", key+"="+formatCompactionRatio(from), key+"="+formatCompactionRatio(to))
				}
				continue
			}
			if hadFrom {
				change("compaction-thresholds", key+"="+formatCompactionRatio(from), "removed")
			} else {
				change("compaction-thresholds", "none", key+"="+formatCompactionRatio(to))
			}
		}
	}
	if d.Retrieval != applied.Retrieval {
		change("compaction-retrieval", compactionBoolValue(applied.Retrieval), compactionBoolValue(d.Retrieval))
	}
	if d.Autocompact != applied.Autocompact {
		change("jev-autocompact", compactionBoolValue(applied.Autocompact), compactionBoolValue(d.Autocompact))
	}
	if d.AutocompactPercent != applied.AutocompactPercent {
		change("jev-autocompact-percent", compactionPercentValue(applied.AutocompactPercent), compactionPercentValue(d.AutocompactPercent))
	}
	if d.HandoffPercent != applied.HandoffPercent {
		change("compaction-handoff-percent", compactionPercentValue(applied.HandoffPercent), compactionPercentValue(d.HandoffPercent))
	}
	return lines
}

// compactionOutcomeLines renders one commit's outcome: the refusal, or what the
// commit did, then the backup, the scope lines and every advisory.
//
// The literal "nothing was written" on a non-persisted apply is not decoration:
// `a` and `y` differ by exactly that, and Applied=true without the sentence
// would leave a user guessing whether a file changed from a word like "applied".
// The backup line prints whenever a backup exists — including on a write that
// then failed, whose refusal names it too — because a config.json.bak sitting in
// the user's config directory is a fact whether or not the write completed.
//
// No key COUNT is printed, on purpose: CompactionEditOutcome carries a path, a
// backup, scope and advisories, and no number of keys, and the number the editor
// could compute itself (rows differing from the snapshot it opened with) is not
// the number the writer diffed against the file. A wrong count on the one line
// that says what was written is worse than no count; the PENDING CHANGES block
// above prints the key-by-key list, which is the same information honestly.
func compactionOutcomeLines(out CompactionEditOutcome) []string {
	var lines []string
	switch {
	case out.Refused != "":
		lines = append(lines, "refused: "+out.Refused)
	case out.Saved:
		lines = append(lines, "applied to this session; wrote to "+out.WrittenPath)
	default:
		lines = append(lines, "applied to this session; nothing was written")
	}
	if out.BackupPath != "" {
		lines = append(lines, "backup of the previous file: "+out.BackupPath)
	}
	for _, scope := range out.Scope {
		lines = append(lines, scope)
	}
	for _, advisory := range out.Advisories {
		lines = append(lines, fmt.Sprintf("advisory: %s", advisory))
	}
	return lines
}

// compactionMergedOverrideKeys is the sorted union of two override sets' keys:// a deleted entry has to be listed too, so iterating one map alone would report
// removals as nothing.
func compactionMergedOverrideKeys(d, applied CompactionDraft) []string {
	seen := make(map[string]struct{}, len(d.Thresholds)+len(applied.Thresholds))
	for key := range d.Thresholds {
		seen[key] = struct{}{}
	}
	for key := range applied.Thresholds {
		seen[key] = struct{}{}
	}
	keys := make([]string, 0, len(seen))
	for key := range seen {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// compactionTriEqual compares two tri-state switches, nil included: nil and
// false are DIFFERENT values here (unset inherits the reference default), so a
// plain pointer deref comparison would have to get that wrong on purpose.
func compactionTriEqual(a, b *bool) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	if a == nil {
		return true
	}
	return *a == *b
}

// compactionThresholdsEqual compares two override sets, nil distinct from empty.
func compactionThresholdsEqual(a, b map[string]float64) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	if len(a) != len(b) {
		return false
	}
	for key, value := range a {
		other, ok := b[key]
		if !ok || compactionRatiosDiffer(value, other) {
			return false
		}
	}
	return true
}
