// config_menu.go is the single interactive surface behind `late config`: one
// menu, one place that asks the user what to do about configuration, and — by
// construction — no second place that could answer the same question
// differently.
//
// HOW IT REUSES THE CLI, which is the whole design. Every answer the menu
// renders is produced by the same function the corresponding verb prints, so a
// value cannot be true on one surface and stale on the other:
//
//   - Overview prints configenv's own facts (Environment.LoadedPath,
//     configLoadedLayer for "which layer's settings are these",
//     Environment.Durability, Environment.EditThis for the file the user can
//     actually persist, Environment.Layers for the per-layer rows) and the same
//     one-sentence note `late config where` picks (configWhereNote). Nothing is
//     re-derived here; a fourth place to decide "which file is in force" is how
//     three surfaces start disagreeing.
//   - Keys calls the SAME two helpers `late config show` calls:
//     loadConfigUserView (the by-hand read that never creates a config.json)
//     and configShowEntries (key -> effective value + source layer, masked by
//     configMaskedValue). The menu therefore cannot advertise a value `show`
//     denies, which is the failure mode TestConfigMenuViewAgreesWithShow exists
//     to catch: it compares the two surfaces' own output, line for line.
//   - Diff and Sync steps call the SAME runners the verbs run — runConfigDiff and
//     runConfigSync, with the verbs' own default layer pair — and show exactly
//     what those runners printed. TestConfigMenuDiffStepShowsCapturedRunnerOutput
//     pins it by comparing the step's body to `late config diff`'s own stdout.
//   - Compaction runs the same chain as the flags: readCompactionDestination →
//     compaction.Assess → buildPlan → applySetupPlan, rendered through
//     renderAssessReport and renderSetupPlanBlock. There is no third wording of a
//     plan row, an advisory or a refusal anywhere in this file.
//
// THE FRAME IS THE LIMIT: a captured report is clipped to the terminal's height
// and scrolled a line at a time, with a footer saying which lines of how many are
// on screen. A 300-line diff renders 22 of its lines and says so; it never
// produces a 300-line View, because a report that scrolls its own footer off the
// top of the terminal has lost the keys that read it.
//
// THE WRITE PATH. Sync and Compaction can write, and each writes only behind a
// key the user presses on purpose: `a` on the Sync step re-runs the same runner
// WITH --apply (so the menu makes --apply the opt-in exactly as the CLI does),
// and `y` on the Compaction step applies the plan that is on screen. Everything
// else, including every view the menu opens by default, is a preview. The rules
// that make that trustworthy are structural rather than polite:
//
//   - ALL I/O lives in a tea.Cmd. Update and View never open a file, never run a
//     runner and never assess a shadow log; the command does the work and hands
//     the result back as a message. A redraw therefore cannot re-read anything,
//     and a test can drive every step by invoking the command itself — which is
//     what it must do, because under `go test` both stdio ends are pipes and
//     runConfigMenu would only refuse.
//   - What a step shows is its runner's OWN wording, captured into a buffer
//     (both streams, in the order the runner wrote them) and printed clipped to
//     the frame. Nothing here re-formats, summarises or paraphrases: a sync
//     refusal's whole content is the fix the user has to read, and Compaction
//     prints the assess report and the plan through the very renderers
//     -compaction-assess uses.
//   - The Compaction step plans from the AUTHORITATIVE knobs it was handed. A
//     caller that resolved the real command line passes that snapshot in, and
//     `late config` — which parsed no compaction flag and asked no backend
//     question — passes nil, meaning "derive them from the destination with
//     resolveCompactionKnobsFrom", the same resolver call main.go makes. Either
//     way there is exactly one place that turns a config into knobs, the menu
//     never re-types a default, and it never invents a flag override or a
//     backend failure that this run did not actually see.
//   - The Compaction step writes to the DESTINATION it was handed, too. That is
//     the same argument one level up: `-compaction-setup
//     -compaction-setup-project-config` selected a file, so the step plans
//     against it, names its layer in the frame header, and writes it on `y`;
//     every caller that selected nothing (which is every other caller) gets the
//     user layer it has always had. The pair comes from compactionDestination —
//     the helper -compaction-setup-apply uses — so the menu's plan, its header
//     and its write are one decision made in one place, and the menu is never
//     the surface that reads one file and edits another.
//   - A write that has to be refused is SHOWN as a refusal, not hidden behind a
//     disabled key: applySetupPlan already refuses a destination that cannot
//     persist, and its sentence is what reaches the screen.
//
// TWO WAYS IN, ONE SURFACE: `late config` with no verb opens the chooser, and
// `late -compaction-setup` (runCompactionSetup in compaction_cli.go) opens the
// SAME program straight at the Compaction step, through the configMenuLauncher
// seam below. That is the whole point of the file: there is one interactive
// surface in config land, so there is one set of keys that writes, one way to
// render a plan row, and one answer to "did this run ask me first?".
//
// THE TERMINAL, defined once: interactiveTerminalAvailable below is the only
// "is there a terminal" in this package — compaction_cli.go's setup flow uses
// it too, so the flag and the menu can never disagree about whether a run can
// answer a question. Without one, runConfigMenu refuses in two lines and
// touches nothing: no program, no config load, no write.
package main

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"text/tabwriter"

	appconfig "late/internal/config"
	"late/internal/configenv"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/term"
)

// configMenuStep is which screen the menu is showing. configStepMenu is the
// chooser; every other value names a step the chooser can enter. The zero value
// is the chooser on purpose: a zero-valued model is a valid, safe starting
// screen.
type configMenuStep int

const (
	configStepMenu configMenuStep = iota
	configStepOverview
	configStepKeys
	configStepDiff
	configStepSync
	configStepCompaction
)

// configMenuNotAvailable is the marker the menu puts on a row it cannot honour
// yet, in the menu AND on enter. It is a constant because the same words have
// to appear in the row, in the refusal, and in the tests that pin them: a row
// that promises a step this build does not have is the one dishonesty a menu
// like this cannot afford.
const configMenuNotAvailable = "not available yet"

// configMenuEntry is one row of the menu. The menu renders this table and
// nothing else, so adding a step is one row here plus the step's body: the
// cursor rules, the availability marker and the enter refusal all follow from
// the row, which is why there is no separate "what can be selected" list to
// forget to update.
type configMenuEntry struct {
	// step is what entering this row selects.
	step configMenuStep
	// title is the row's name, and the words the header prints while the step
	// is open.
	title string
	// summary is one line saying what the step answers — enough to choose
	// without entering it.
	summary string
	// available is the honest switch. false means: render the row, mark it
	// "not available yet", never move the cursor onto it, and do nothing on
	// enter. Every row is true now that Diff, Sync and Compaction exist; the
	// switch stays because the honest way to lose a step is to mark it, not to
	// delete the row and leave the user looking for a verb that vanished.
	available bool
}

// configMenuSteps is the menu, in the order it is drawn.
var configMenuSteps = []configMenuEntry{
	{configStepOverview, "Overview", "which config file is loaded, which layer is in force, where to edit", true},
	{configStepKeys, "Keys", "effective value and source layer for every config key (secrets masked)", true},
	{configStepDiff, "Diff", "compare two config layers (the sync preview)", true},
	{configStepSync, "Sync", "copy settings between config layers (dry run unless applied)", true},
	{configStepCompaction, "Compaction", "assess the shadow log, confirm, write the recommended plan", true},
}

// configMenuEntryFor looks a step up in the table. ok=false means this build
// has no such step, which View must be able to say without panicking: a menu
// that crashes on an unexpected state loses the report it was showing.
func configMenuEntryFor(step configMenuStep) (configMenuEntry, bool) {
	for _, entry := range configMenuSteps {
		if entry.step == step {
			return entry, true
		}
	}
	return configMenuEntry{}, false
}

// configMenuRow is the table index of a step, or -1 when the step is not in the
// table (the chooser itself is not a row, so this is how a step asks "where am
// I in the menu").
func configMenuRow(step configMenuStep) int {
	for i, entry := range configMenuSteps {
		if entry.step == step {
			return i
		}
	}
	return -1
}

// configMenuMove is cursor motion. The cursor only ever sits on a row enter can
// honour, so it SKIPS an unavailable row and CLAMPS at both ends of the
// selectable rows: a user cannot stop on a promise this build cannot keep, and
// cannot scroll off the end of the list either. Returning `row` unchanged is
// the clamp — motion past the last selectable row is not an error, it is the
// last selectable row.
func configMenuMove(row, delta int) int {
	for next := row + delta; next >= 0 && next < len(configMenuSteps); next += delta {
		if configMenuSteps[next].available {
			return next
		}
	}
	return row
}

// configMenuModel is the Bubble Tea model of the whole surface: the chooser plus
// whichever step is open. It holds no writer, no program and no error. Every
// fact it renders it was handed (env), reads through the same read-only helpers
// the CLI verbs use, or was CAPTURED FOR IT by a tea.Cmd (body) — Update and
// View never touch the filesystem, which is what lets a test drive every step by
// invoking the command the model handed back instead of a terminal.
type configMenuModel struct {
	env      configenv.Environment
	step     configMenuStep
	cursor   int // index into configMenuSteps, always a selectable row in practice
	width    int
	height   int
	showHelp bool

	// body is the captured output of the open step — everything its runner
	// printed, on both streams, in the runner's own wording. View clips it to
	// the frame; nothing here edits it.
	body string
	// scroll is the first body line visible in the frame. It is clamped at
	// render time as well as here, so a body that shrank between two frames
	// cannot leave the window past its end.
	scroll int
	// busy says a command is in flight, and is set in exactly one place
	// (beginRun). While it is true every key but ctrl+c is inert, and while a
	// WRITE is in flight so is ctrl+c's only alternative, esc: the outcome of a
	// write is not something the screen may lose.
	busy bool
	// busyLine is what the step prints in body's place while it runs — the
	// command's own invocation, so the wait says what it is waiting for.
	busyLine string
	// busyWrite distinguishes a read in flight (esc may leave, the result has
	// nowhere to go) from a write in flight (nothing may leave).
	busyWrite bool

	// exitCode is what the step's last command returned, shown in the footer.
	// It is the runner's exit code, not a restatement of it: 1 there means the
	// refusal above is the whole answer, and a user reading a log later can see
	// that the run did not succeed.
	exitCode int
	// syncApplied records whether the sync output on screen came from a run
	// WITH --apply. Its only job is the footer: before `a`, the footer has to
	// say the write has NOT happened.
	syncApplied bool

	// outcomeShown says the Compaction step finished with a write or a refusal,
	// and any key now acknowledges that and returns to the chooser.
	outcomeShown bool

	// plan, planCfg and planLoadErr are the Compaction step's read: the plan the
	// user is looking at, the destination config it was built from, and the load
	// error applySetupPlan must refuse on (if any). The assess command captures
	// them ONCE so the write applies exactly the plan that was displayed rather
	// than a fresh assessment the user never read.
	plan        setupPlan
	planCfg     *appconfig.Config
	planLoadErr error
	// assessErr is why the Compaction step has no plan at all — the assessment
	// itself failed. It exists so the footer can say that out loud: the `y` key
	// still works (applySetupPlan refuses an empty plan rather than writing one),
	// but a screen that offered "[y] apply" over a report with no rows would
	// imply there was something to write.
	assessErr error

	// knobs is the authoritative compaction knob snapshot for the Compaction
	// step, or nil. Non-nil means "these are the knobs THIS run resolved" —
	// -compaction-setup hands over main.go's snapshot, whose flagOverrides and
	// backendErr describe the command line and the environment the user really
	// has, so the plan's advisories are about that run and not about a config
	// file read in isolation. nil means "this session resolved no flags", which
	// is `late config`'s state, and the step derives them from the destination
	// with resolveCompactionKnobsFrom. It is session-wide rather than step
	// state — leaveStep does NOT clear it, because esc does not un-type a flag.
	knobs *resolvedCompactionKnobs

	// useProject is the DESTINATION the run was given: true means the Compaction
	// step plans against, and writes, the PROJECT layer (env.ProjectPath, the
	// file late-podman stages for this workspace) instead of the user layer
	// (env.LoadedPath). It arrives from `-compaction-setup
	// -compaction-setup-project-config`, whose whole meaning is "write the file
	// in my workspace", and it is resolved through compactionDestination — the
	// same helper -compaction-setup-apply uses — so the layer the step's header
	// names, the destination its plan block prints and the file `y` writes are
	// one decision rather than three.
	//
	// Like knobs it is SESSION state: leaveStep does not clear it, because esc
	// does not un-type a flag. false is every other way in — `late config`, a
	// plain -compaction-setup, and every hand-built model in these tests — and
	// false means exactly what this field meant before it existed: the user layer.
	useProject bool

	// initCmd is the command Init hands to Bubble Tea, and it is set in exactly
	// one place (newConfigMenuModel) together with the busy state it belongs to.
	// A model built by hand — every step test here — has none, and a chooser
	// session has none either: the menu has nothing to read until the user asks.
	initCmd tea.Cmd
}

// Init hands back the command the menu was OPENED with, and nothing otherwise.
// A chooser session has nothing to read at startup, and a step entered from the
// chooser gets its command from the enter key; but a session OPENED at a step —
// which is what `late -compaction-setup` does — has no keystroke to hang its
// first read off, so its command has to come from Init or the user's first
// screen would be "nothing captured yet". newConfigMenuModel builds the command
// and the busy state together and stores the command here, because Init returns
// only a Cmd: the busy flag has to be on the model already, or the step would
// accept `y` while its plan is still on its way.
func (m configMenuModel) Init() tea.Cmd { return m.initCmd }

// newConfigMenuModel is the menu's entry state, assembled in one place so the
// two ways in cannot drift on where the cursor sits or whether the first read
// starts.
//
// `start` is the step to open; configStepMenu is the chooser, whose cursor sits
// on the first selectable row as always. Any other step is opened directly: the
// cursor moves onto ITS row, so esc back to the chooser lands the user where
// they came from instead of at the top of the list, and the step's own read
// starts immediately. `knobs` is stored verbatim — nil means the step derives
// them from the destination (see the field's doc) — and `useProject` is stored
// verbatim too, because which FILE the step reads and writes is decided by the
// command line, not by the step (see that field's doc).
//
// An unknown `start` is not special-cased here: View already renders "unknown
// step N" honestly, and the cursor stays on the first row so the user is never
// stranded on a screen with no way back.
func newConfigMenuModel(env configenv.Environment, start configMenuStep, knobs *resolvedCompactionKnobs, useProject bool) configMenuModel {
	m := configMenuModel{env: env, step: start, knobs: knobs, useProject: useProject}
	if start == configStepMenu {
		return m
	}
	if row := configMenuRow(start); row >= 0 {
		m.cursor = row
	}
	// beginRun, not stepCmd: it is the only place busy becomes true, and a step
	// opened directly must be as busy as a step entered with enter.
	opened, cmd := m.beginRun(false)
	if model, ok := opened.(configMenuModel); ok {
		model.initCmd = cmd
		return model
	}
	return m
}

// Update handles the keys the menu documents, the three messages its commands
// deliver, and nothing else. Ignoring is load-bearing: a key that fell through
// to a default "quit" would end a session the user did not mean to end.
func (m configMenuModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil

	case configMenuRunMsg:
		if m.step != msg.step {
			// The user pressed esc while the runner ran, so its output has
			// nowhere to be shown. Dropping it is the honest answer: there is no
			// "unread diff" screen to hide it in, and the step re-runs from
			// scratch when it is opened again.
			return m, nil
		}
		m.body, m.exitCode, m.syncApplied = msg.body, msg.code, msg.applied
		m.finishRun()
		return m, nil

	case configMenuAssessMsg:
		if m.step != msg.step {
			return m, nil
		}
		m.body, m.exitCode = msg.body, msg.code
		m.plan, m.planCfg, m.planLoadErr = msg.plan, msg.cfg, msg.loadErr
		m.assessErr = msg.assessErr
		m.finishRun()
		return m, nil

	case configMenuApplyMsg:
		if m.step != msg.step {
			// Unreachable through the keymap — esc is inert while a write runs —
			// and still checked, because a message about a write nobody is
			// looking at must not silently repaint some other step.
			return m, nil
		}
		m.body, m.exitCode = msg.body, msg.code
		m.finishRun()
		// The write has happened or was refused, and that sentence is the whole
		// point of the screen now: any key acks it and goes back to the menu.
		m.outcomeShown = true
		return m, nil

	case tea.KeyPressMsg:
		// Key releases are deliberately not matched: in the kitty keyboard
		// protocol a release carries the same String() as its press, so
		// handling KeyMsg would act twice per keystroke (internal/tui has the
		// same rule for the same reason).
		return m.handleKey(msg)
	default:
		return m, nil
	}
}

// finishRun leaves the busy state after a command delivered its message: the
// new body starts at its top, because a window left scrolled from the previous
// run would open somewhere in the middle of the new one.
func (m *configMenuModel) finishRun() {
	m.busy, m.busyLine, m.busyWrite, m.scroll = false, "", false, 0
}

// leaveStep clears everything an open step put on screen. esc calls it, and so
// does entering a different step: a diff opened after a sync run must not
// inherit the sync body for the frame between the two, and the plan the
// Compaction step captured must not outlive it (a stale plan is a write aimed at
// a config that has moved on).
//
// What it must NOT clear is what the command line handed the session: `knobs` and
// `useProject`. Both are inputs the user typed, and esc backs out of a screen, it
// does not un-type a flag — a menu that forgot the destination selector on esc
// would plan the user layer for the rest of a run whose command line said
// "project", which is the disagreement this field exists to prevent.
func (m *configMenuModel) leaveStep() {
	m.body = ""
	m.scroll = 0
	m.exitCode = 0
	m.syncApplied = false
	m.outcomeShown = false
	m.plan = setupPlan{}
	m.planCfg = nil
	m.planLoadErr = nil
	m.assessErr = nil
	m.finishRun()
}

// handleKey is the whole keymap, in one place, in the order the priorities
// matter: quit-anywhere, then the busy guard, then the help toggle that works
// everywhere, then the step-local keys, then the chooser's own navigation.
func (m configMenuModel) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.String()

	if key == "ctrl+c" {
		// Everywhere, including mid-step and mid-command: it is the one key a
		// user reaches for when they cannot see the way out.
		return m, tea.Quit
	}

	// THE BUSY GUARD, before every other key. While a command is in flight a
	// second `r` must not start a second run of it, `y` must not apply a plan the
	// screen is about to replace, and `enter` must not open a step whose body
	// would be written by two commands. The exception is esc on a READ: a user
	// who changed their mind while a preview runs loses nothing, and the
	// message that lands afterwards is dropped by Update for naming a step that
	// is no longer open. A WRITE gets no such exception — its outcome has to be
	// read.
	if m.busy {
		if key == "esc" && !m.busyWrite {
			m.step = configStepMenu
			m.leaveStep()
		}
		return m, nil
	}

	if key == "?" {
		m.showHelp = !m.showHelp
		return m, nil
	}

	if m.outcomeShown {
		// The write or the refusal is on screen and it is not a screen to
		// browse: any key acknowledges it and returns to the chooser. Re-reading
		// it is what the terminal's scrollback is for.
		m.step = configStepMenu
		m.leaveStep()
		return m, nil
	}

	if m.step != configStepMenu {
		return m.handleStepKey(key)
	}

	switch key {
	case "up":
		m.cursor = configMenuMove(m.cursor, -1)
	case "down":
		m.cursor = configMenuMove(m.cursor, 1)
	case "enter":
		if row := m.cursor; row >= 0 && row < len(configMenuSteps) && configMenuSteps[row].available {
			m.step = configMenuSteps[row].step
			m.leaveStep()
			// The two read steps (Overview, Keys) draw from env and have nothing
			// to capture, so they return nil and stay un-busy; Diff, Sync and
			// Compaction hand back the command that captures their runner's
			// output, and the step shows what is running until it lands.
			return m.beginRun(false)
		}
		// Out of range or not available: nothing happens, and the row's own
		// "not available yet" marker is the answer the user sees.
	case "q":
		return m, tea.Quit
	}
	return m, nil
}

// handleStepKey is the keymap inside an open step. `q` is NOT bound here on
// purpose: `q` is the chooser's quit, and a user who taps q while reading a
// table should get the menu back, not a closed program.
func (m configMenuModel) handleStepKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "esc":
		// Back to the chooser, and the captured text goes with it: the frame is
		// the report's only home, and a stale body under the menu would read as
		// part of it.
		m.step = configStepMenu
		m.leaveStep()
	case "up":
		m.scroll = configMenuScroll(m.scroll, -1, len(m.bodyLines()), m.bodyBudget())
	case "down":
		m.scroll = configMenuScroll(m.scroll, 1, len(m.bodyLines()), m.bodyBudget())
	case "r":
		// Re-capture, from the same command with the same arguments: the point of
		// `r` is that the file may have changed underneath the menu.
		return m.beginRun(false)
	case "a":
		// THE SYNC WRITE. One key, and the only difference from the run already
		// on screen is the --apply in its argument list — mirroring the CLI,
		// where --apply is what makes a sync write and a dry run is the normal
		// invocation.
		if m.step == configStepSync {
			return m.beginRun(true)
		}
	case "n":
		// Back out of the Compaction step WITHOUT writing, which is what makes
		// `y` a decision rather than the default outcome.
		if m.step == configStepCompaction {
			m.step = configStepMenu
			m.leaveStep()
		}
	case "y":
		// THE COMPACTION WRITE, and the only path from that step to a write: no
		// other key applies, nothing applies on entry, and nothing applies on a
		// timeout. The command calls applySetupPlan, which brings its own
		// refusal matrix with it.
		if m.step == configStepCompaction {
			return m.beginRun(true)
		}
	}
	return m, nil
}

// --- the commands: every byte of I/O the menu does --------------------------
//
// A step that has to read or write anything does it here, inside a tea.Cmd, and
// reports back through a message. That is not decoration: Update and View run on
// the renderer's clock, and a View that read a file would re-read it on every
// keystroke (and, worse, could be re-run after the user pressed `n`). Under
// `go test` the same rule is what makes the steps drivable at all — a test
// invokes the returned command and feeds its message back through Update, with
// no terminal anywhere near it.

// configMenuRunMsg is a captured runner handing its output back to the model.
//
// body carries BOTH streams in the order the runner wrote them: the runners
// write their table to out and their refusal to errOut, and both streams go to
// the same terminal when the CLI runs them, so one buffer reproduces what the
// user would have read. The text is the runner's own, unedited — the menu adds a
// clipped window around it and nothing inside it.
type configMenuRunMsg struct {
	// step is the step that asked for the run, so a result that lands after the
	// user pressed esc has nowhere to be written.
	step configMenuStep
	body string
	// code is the runner's exit code (0 = it answered, 1 = it refused).
	code int
	// applied says whether this run carried --apply, which is what the footer
	// reports: without it the output is a preview and nothing was written.
	applied bool
}

// configMenuAssessMsg is the Compaction step's single message: the rendered
// assess report + plan, the plan itself (so `y` writes the plan the user read and
// not a re-assessment), the destination config the plan was built from, and any
// error — of the destination read or of the assessment.
type configMenuAssessMsg struct {
	step      configMenuStep
	body      string
	code      int
	plan      setupPlan
	cfg       *appconfig.Config
	loadErr   error
	assessErr error
}

// configMenuApplyMsg is what happened when the plan was written: the outcome
// text (written path, backup, applyScopeFooter — or the refusal, verbatim).
type configMenuApplyMsg struct {
	step configMenuStep
	body string
	code int
	err  error
}

// The two runners the Diff and Sync steps call, held in package vars.
//
// They are a seam for two reasons, and the second is the one that matters: a
// test can see the EXACT argument list the menu passes — so "the preview did not
// carry --apply and the confirmation did" is an asserted fact rather than an
// hope — and a test can hand back a refusal the menu must then print verbatim,
// which is the only way to prove the menu does not paraphrase a refusal.
var (
	configMenuDiffRunner = runConfigDiff
	configMenuSyncRunner = runConfigSync
)

// configMenuStepArgs is the argument list the captured steps use: the SAME
// default layer pair `late config diff` and `late config sync` apply when their
// flags are absent (user → project), spelled from the verbs' own constants
// rather than from new literals so that a changed default moves the menu with
// it. --apply is the only thing the menu ever adds, and only on the Sync step's
// `a`.
func configMenuStepArgs(apply bool) []string {
	args := []string{"--from", configLayerDefaultFrom, "--to", configLayerDefaultTo}
	if apply {
		args = append(args, "--apply")
	}
	return args
}

// beginRun starts the open step's command and returns the model in the state that
// step shows while it runs. It is the ONLY place busy becomes true, which is what
// makes the busy guard one check rather than a rule per key, and it returns the
// model rather than mutating through a pointer so the busy state and the command
// can never be applied separately.
//
// `apply` selects the write variant of the step's own command: --apply for sync,
// the plan apply for compaction. A read step has no command at all and returns
// nil, which leaves the model un-busy — Overview and Keys draw from env and have
// nothing to wait for and nothing to refuse.
func (m configMenuModel) beginRun(apply bool) (tea.Model, tea.Cmd) {
	// stepCmd FIRST, on purpose: the Compaction apply command closes over the
	// plan, cfg and load error the assess command captured, and leaveStep below
	// clears those fields. Building the command before the clear is what lets the
	// write carry the plan the user read while the model, once the write is done,
	// holds no plan at all.
	cmd, label, isWrite := m.stepCmd(apply)
	if cmd == nil {
		return m, nil
	}
	// The new run owns the frame: the previous body, scroll position and plan
	// must not survive into it, or a keystroke during the wait could act on a
	// report that is already gone.
	m.leaveStep()
	m.busy, m.busyLine, m.busyWrite = true, label, isWrite
	return m, cmd
}

// stepCmd maps a step (and the read/write choice) onto its command, the line the
// step prints while it waits, and whether that command writes.
func (m configMenuModel) stepCmd(apply bool) (cmd tea.Cmd, label string, isWrite bool) {
	switch m.step {
	case configStepDiff:
		return m.captureCmd(configStepDiff, false)
	case configStepSync:
		return m.captureCmd(configStepSync, apply)
	case configStepCompaction:
		if apply {
			return m.compactionApplyCmd()
		}
		return m.compactionAssessCmd()
	}
	return nil, "", false
}

// captureCmd runs one of the existing `late config` runners into a buffer and
// delivers what it printed. Nothing here interprets the output, and nothing here
// turns an exit code into a verdict: the runner's prose already says whether it
// refused.
func (m configMenuModel) captureCmd(step configMenuStep, apply bool) (tea.Cmd, string, bool) {
	runner, verb := configMenuDiffRunner, "diff"
	if step == configStepSync {
		runner, verb = configMenuSyncRunner, "sync"
	}
	args := configMenuStepArgs(apply)
	label := "running late config " + verb + " " + strings.Join(args, " ")
	return func() tea.Msg {
		// ONE buffer for both streams on purpose: it keeps a refusal in the
		// position the runner printed it, so the text reads as one report instead
		// of stdout followed by a bolted-on complaint.
		var buf bytes.Buffer
		code := runner(&buf, &buf, args)
		return configMenuRunMsg{step: step, body: buf.String(), code: code, applied: apply}
	}, label, apply
}

// compactionAssessCmd is the Compaction step's assess → plan read: destination →
// knobs → one assessment → plan. All four happen here, in the command, so Update
// and View never touch a file.
//
// THE DESTINATION is the run's, not this step's guess: compactionDestination
// resolves `m.useProject` to the pair the CLI uses, so `-compaction-setup
// -compaction-setup-project-config` plans against, and `y` writes,
// env.ProjectPath, while every other way into the menu keeps env.LoadedPath. The
// layer travels with the path into renderSetupPlanBlock below, so the table on
// screen says which file its rows would change — and stepTitle puts the same word
// in the frame header, so a project-layer plan can never be read as a user-layer
// one by the person deciding whether to press `y`.
//
// The destination is read BY HAND (readCompactionDestination) for the same reason
// the CLI reads it by hand — appconfig.LoadConfig CREATES a config.json when the
// file is missing, and opening a menu must not materialise the file it came to
// look at.
//
// THE KNOBS come from whoever called the menu, and both states are honest:
//
//   - m.knobs non-nil (set by runConfigMenu from the caller's snapshot, which is
//     how -compaction-setup arrives): used VERBATIM. That snapshot carries
//     flagOverrides and backendErr, i.e. the knobs this command line took out of
//     config.json's hands and whether this environment can score at all — the
//     two facts a file read in isolation cannot know. The plan's advisories then
//     describe the run the user is actually in, which is the difference between
//     "compaction-mode -> enabled" and that row plus the sentence saying a
//     -compaction-mode flag would override it again next run.
//   - m.knobs nil (`late config` — no compaction flag was ever parsed, no
//     backend question asked): resolveCompactionKnobsFrom applied to THAT
//     destination config, so the menu plans against the same values the runtime
//     would honour for the same file and invents no advisory of either kind.
func (m configMenuModel) compactionAssessCmd() (tea.Cmd, string, bool) {
	env := m.env
	knobs := m.knobs
	useProject := m.useProject
	return func() tea.Msg {
		layer, dest := compactionDestination(env, useProject)
		cfg, raw, loadErr := readCompactionDestination(dest)

		resolved := resolvedCompactionKnobs{}
		if knobs != nil {
			resolved = *knobs
		} else {
			resolved = resolveCompactionKnobsFrom(cfg)
		}

		// ONE assessment, on the knobs this config resolves to, with the
		// engine's own defaults for the two fit inputs (NaN/0 = "unset"),
		// because the menu passes no calibration flags.
		a, assessErr := compactionAssess("", resolved.backend, resolved.mode, nil, math.NaN(), 0)
		if assessErr != nil {
			// Every section of the report would otherwise print zeros that read
			// like findings, so the failure is the body (compaction_cli.go's
			// dispatch says the same thing with the same wording, from the same
			// constant).
			return configMenuAssessMsg{
				step:      configStepCompaction,
				body:      fmt.Sprintf(compactionAssessFailure, assessErr),
				code:      1,
				cfg:       cfg,
				loadErr:   loadErr,
				assessErr: assessErr,
			}
		}

		plan := buildPlan(cfg, raw, a, resolved)

		var b strings.Builder
		// The same header and the same report -compaction-assess prints, then the
		// same plan block both CLI runners print: one way to render each, so the
		// menu cannot be the surface that words a finding differently.
		fmt.Fprintf(&b, "COMPACTION ASSESSMENT\nbackend: %s\ncurrent mode: %s\n", assessText(a.Backend), assessText(a.CurrentMode))
		_ = renderAssessReport(&b, a)
		fmt.Fprint(&b, "\nWOULD CHANGE\n")
		renderSetupPlanBlock(&b, plan, layer, dest)
		if loadErr != nil {
			// runCompactionAssess's own sentence for this state, plus the
			// consequence here: `y` still works and applySetupPlan still refuses
			// (rule 1: never write over a file this run could not read). The key
			// is not disabled to hide that — the refusal is the useful text.
			fmt.Fprintf(&b, "\nError: the compaction setup destination %s could not be read: %v\n", dest, loadErr)
			b.WriteString("applying this plan will be refused until the file can be read; nothing has been written.\n")
		}
		return configMenuAssessMsg{
			step: configStepCompaction, body: b.String(),
			plan: plan, cfg: cfg, loadErr: loadErr, assessErr: assessErr,
		}
	}, "assessing the shadow log", false
}

// compactionApplyCmd writes the plan that is on screen, and only that plan: it
// re-reads nothing, re-assesses nothing, and hands applySetupPlan the same
// (cfg, plan, loadErr) triple the assess command captured.
//
// It also hands it the SAME `useProject` the plan was built with — read off the
// model, the same field compactionAssessCmd resolved its destination from, so
// there is no state a caller could pass that points the write at a different
// layer than the table above it. That pairing is the whole promise of `y`: press
// it and the file that changes is the file the plan block named. Passing a
// literal false here, however convenient, would make the menu plan one layer and
// write another.
//
// The outcome text is the CLI apply runner's own shape — "wrote N change(s)
// to", the backup line, applyScopeFooter — because the menu and
// `-compaction-setup-apply` must not describe one write in two voices. A refusal
// is printed as `refused: <the whole sentence>` for the same reason: that
// sentence is the fix, and the destination cannot persist a write is a fact the
// user has to be told rather than have hidden behind a key that does nothing.
func (m configMenuModel) compactionApplyCmd() (tea.Cmd, string, bool) {
	env := m.env
	plan, cfg, loadErr := m.plan, m.planCfg, m.planLoadErr
	useProject := m.useProject
	layer, _ := compactionDestination(env, useProject)
	return func() tea.Msg {
		written, backup, err := applySetupPlan(cfg, plan, loadErr, env, useProject)
		var b strings.Builder
		if err != nil {
			fmt.Fprintf(&b, "refused: %v\n", err)
			return configMenuApplyMsg{step: configStepCompaction, body: b.String(), code: 1, err: err}
		}
		fmt.Fprintf(&b, "wrote %d change(s) to %s\n", len(plan.Changes), written)
		if backup != "" {
			fmt.Fprintf(&b, "backup: %s\n", backup)
		} else {
			fmt.Fprintln(&b, "no backup: the file did not exist")
		}
		fmt.Fprintln(&b, applyScopeFooter(env, written, layer))
		return configMenuApplyMsg{step: configStepCompaction, body: b.String()}
	}, "applying the compaction setup plan", true
}

// View renders the current screen. It NEVER sets View.AltScreen: the menu runs
// in the main buffer so the overview and the key table stay in the terminal's
// scrollback after it exits — the report is the point of the run, and an
// alt-screen would erase the thing the user came to read.
func (m configMenuModel) View() tea.View {
	return tea.NewView(m.content())
}

// content assembles header + body + the step's footer + the optional help line,
// and the whole of it is bounded by the frame. It is total: every step value,
// including one this table does not contain, renders a line rather than
// panicking, because a panic inside View tears down the terminal as well as the
// report.
func (m configMenuModel) content() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n", m.header())

	switch m.step {
	case configStepMenu:
		b.WriteString(m.menuBody())
	case configStepOverview:
		b.WriteString(m.overviewBody())
	case configStepKeys:
		b.WriteString(m.keysBody())
	case configStepDiff, configStepSync, configStepCompaction:
		b.WriteString(m.capturedBody())
	default:
		// A step this table does not contain (or one marked unavailable again, if
		// a step is ever withdrawn). Say which, and do not invent a body or name a
		// shell command that may not exist for this step.
		if entry, ok := configMenuEntryFor(m.step); ok {
			fmt.Fprintf(&b, "%s — %s\n", entry.title, configMenuNotAvailable)
		} else {
			fmt.Fprintf(&b, "unknown step %d\n", int(m.step))
		}
		b.WriteString("esc returns to the menu.\n")
	}

	if m.showHelp {
		b.WriteString("\n" + configMenuHelp + "\n")
	}
	return b.String()
}

// configMenuDefaultHeight is the frame height assumed until a WindowSizeMsg
// arrives (Bubble Tea sends one at startup, but a model built by hand — or by a
// test — has no height at all). Clipping to 0 would render an empty step, which
// is a worse answer than clipping to a plausible terminal.
const configMenuDefaultHeight = 24

// bodyBudget is how many lines the captured body may print: the frame minus the
// header line, the footer line, and the help block when it is toggled on. Never
// less than one, because a frame with no body line cannot even say it is busy.
func (m configMenuModel) bodyBudget() int {
	frame := m.height
	if frame < 1 {
		frame = configMenuDefaultHeight
	}
	used := 2 // header + footer
	if m.showHelp {
		used += 2 // content() writes a blank line, then the help line
	}
	if budget := frame - used; budget > 0 {
		return budget
	}
	return 1
}

// bodyLines is what the step has to show: the captured text split into lines, or
// the single "running" line while a command is in flight, or one honest line when
// nothing has been captured yet (a step opened directly, with no command run, is
// a real state — a redraw of it must not look like an empty report).
func (m configMenuModel) bodyLines() []string {
	if m.busy {
		return []string{m.busyLine + "…"}
	}
	if strings.TrimSpace(m.body) == "" {
		return []string{configMenuNoBodyYet}
	}
	// TrimRight rather than SplitN on a trailing newline: the runner's own text
	// is kept line for line, and only the empty line a final "\n" would add is
	// dropped, so "lines 1-2 of 2" counts report lines and not a phantom.
	return strings.Split(strings.TrimRight(m.body, "\n"), "\n")
}

// capturedBody draws the captured output CLIPPED to the frame and adds the
// footer. This is the only place the menu can produce more lines than the
// terminal has, and so the only place that has to prove it cannot: a 300-line
// diff renders 24 of its lines and says which 24, and `down` moves the window
// rather than the length of the View.
//
// Lines are never wrapped or truncated sideways: the runner's wording has to
// reach the user verbatim, and a mid-line cut is how a refusal stops making
// sense.
func (m configMenuModel) capturedBody() string {
	lines := m.bodyLines()
	budget := m.bodyBudget()

	// Clamped here as well as in the key handler: the body can shrink between
	// two frames (a re-run returned a shorter report), and a window past the end
	// would render nothing under a footer claiming lines.
	start := m.scroll
	if maxStart := len(lines) - budget; start > maxStart {
		start = maxStart
	}
	if start < 0 {
		start = 0
	}
	end := start + budget
	if end > len(lines) {
		end = len(lines)
	}

	var b strings.Builder
	for _, line := range lines[start:end] {
		b.WriteString(line + "\n")
	}
	fmt.Fprintf(&b, "%s\n", m.stepFooter(len(lines), start, end))
	return b.String()
}

// stepFooter is the one line under the clipped body, and it carries three facts
// the body itself cannot: how much of the report is NOT on screen (so `down` is
// discoverable and "did that table end?" is answerable), the step's own keys, and
// for Sync whether the write has happened.
//
// The last of those is the reason the footer exists. A preview that does not say
// it is a preview is a write waiting to be assumed, so until `a` is pressed the
// line states, in the frame the user's eye is already on, that nothing was
// written.
func (m configMenuModel) stepFooter(total, start, end int) string {
	parts := make([]string, 0, 4)

	switch {
	case m.busy:
		// No window to report — the lines it would describe are on their way.
		parts = append(parts, "keys are ignored until it finishes")
	default:
		parts = append(parts, fmt.Sprintf("lines %d-%d of %d", start+1, end, total))
		if m.exitCode != 0 {
			// The runner's own verdict, not a paraphrase of it: 1 there means the
			// text above is a refusal.
			parts = append(parts, fmt.Sprintf("exit %d", m.exitCode))
		}
		parts = append(parts, m.stepHints()...)
	}
	return strings.Join(parts, " · ")
}

// stepHints is the key line of each captured step, in the order the user needs
// them: what writes, then how to re-run, then how to read the rest of the report,
// then how to leave.
func (m configMenuModel) stepHints() []string {
	switch m.step {
	case configStepDiff:
		return []string{"r re-run", "up/down scroll", "esc back"}
	case configStepSync:
		if m.syncApplied {
			return []string{"the run above WAS the write (see its output)", "r preview again", "up/down scroll", "esc back"}
		}
		return []string{configMenuSyncNotApplied, "r re-run the preview", "up/down scroll", "esc back"}
	case configStepCompaction:
		if m.outcomeShown {
			return []string{"any key returns to the menu"}
		}
		var hints []string
		if m.assessErr != nil {
			// Say there is no plan instead of advertising a write over an empty
			// table. `y` still runs — applySetupPlan refuses an empty plan rather
			// than creating a file — so nothing is hidden behind a dead key, but
			// nothing is promised either.
			hints = append(hints, "no plan: the assessment failed, so there is nothing to write")
		}
		return append(hints, "[y] apply  [n] back", "r re-assess", "up/down scroll", "esc back")
	}
	return []string{"esc back"}
}

// The sentence the Sync step must show until the user presses `a`. It is a
// constant because the same words have to appear in the footer and in the test
// that pins the footer: the claim "nothing has been written yet" is the one thing
// on this screen a reader must never have to infer.
const configMenuSyncNotApplied = "NOTHING HAS BEEN WRITTEN — this is the preview; a applies it"

// configMenuNoBodyYet is what a captured step shows before its command has
// delivered anything.
const configMenuNoBodyYet = "nothing captured yet — r runs this step's command, esc returns to the menu"

// configMenuScroll moves the window by delta lines and CLAMPS it at both ends:
// scrolling past the last page is not an error, it is the last page. Clamping is
// what lets up/down be pressed blindly, which is how a long report is actually
// read.
func configMenuScroll(current, delta, total, visible int) int {
	maxStart := total - visible
	if maxStart < 0 {
		maxStart = 0
	}
	next := current + delta
	if next < 0 {
		return 0
	}
	if next > maxStart {
		return maxStart
	}
	return next
}

// header names the tool and the screen, so a scrollback full of menu output can
// still be attributed line by line.
func (m configMenuModel) header() string {
	return fmt.Sprintf("late config — %s", m.stepTitle())
}

// stepTitle names the screen, and for the Compaction step it names the LAYER too:
// "Compaction · project layer" vs "Compaction · user layer". The frame header is
// the one line on that screen that is present before the report is read, while
// the user is deciding whether to press `y`, and it is the only line that stays
// attached to a clipped report as it scrolls. A project plan whose header said
// only "Compaction" would let a reader approve a write to their workspace while
// believing they were editing ~/.config/late — the two plans touch different
// files, and the difference has to be on screen where the decision is made, not
// only inside the plan table's destination column.
//
// The word is compactionDestination's own — the same layer string the plan block
// and applyScopeFooter print — so the header cannot disagree with the write.
func (m configMenuModel) stepTitle() string {
	if m.step == configStepMenu {
		return "menu"
	}
	entry, ok := configMenuEntryFor(m.step)
	if !ok {
		return fmt.Sprintf("unknown step %d", int(m.step))
	}
	if m.step == configStepCompaction {
		layer, _ := compactionDestination(m.env, m.useProject)
		return entry.title + " · " + layer + " layer"
	}
	return entry.title
}

// The key hints live in ONE line, shown only when toggled, so the menu body is
// the report and not chrome — and so a test can pin "the help line appears
// exactly when ? was pressed" by looking for a phrase that exists nowhere else.
const configMenuHint = "press ? for keys"

// configMenuHelp spells out the step-local keys too, because the two that WRITE
// (`a` and `y`) must never be a key a user discovers by accident — the footer
// shows them on the step itself, and this line is where they are named together.
const configMenuHelp = "keys: up/down choose · enter open · esc back to the menu · q quit (menu only) · ctrl+c quit anywhere · " +
	"inside a step: up/down scroll · r re-run · a apply the sync preview (WRITES) · y apply the compaction plan (WRITES) · " +
	"n back (compaction) · ? toggle this help"

// menuBody draws the table. Cursor marker, title, summary, and the availability
// marker on every row this build cannot honour.
func (m configMenuModel) menuBody() string {
	var b strings.Builder
	fmt.Fprintf(&b, "choose a step (%s):\n", configMenuHint)
	for i, entry := range configMenuSteps {
		marker := "  "
		if i == m.cursor {
			marker = "> "
		}
		line := fmt.Sprintf("%s%-12s %s", marker, entry.title, entry.summary)
		if !entry.available {
			line += " — " + configMenuNotAvailable
		}
		b.WriteString(line + "\n")
	}
	return b.String()
}

// overviewBody answers the provenance question in the order it is asked: what
// was loaded, whose settings those are, what a write there is worth, and which
// file to open. Every line is a fact configenv or `where` already owns.
func (m configMenuModel) overviewBody() string {
	env := m.env

	var b strings.Builder
	loaded := env.LoadedPath
	if loaded == "" {
		loaded = "none — no config directory could be resolved"
	}
	fmt.Fprintf(&b, "loaded:     %s\n", loaded)
	fmt.Fprintf(&b, "layer:      %s — the layer whose settings this run acts on\n", configLoadedLayer(env))
	fmt.Fprintf(&b, "durability: %s\n", configDurabilityWords(env.Durability))

	edit, editDur := env.EditThis()
	fmt.Fprintf(&b, "edit:       %s (%s)\n", edit, editDur)

	fmt.Fprintf(&b, "scope:      %s\n", configScopeLine)
	fmt.Fprintf(&b, "note:       %s\n", configWhereNote(env))

	b.WriteString("\nlayers:\n")
	for _, li := range env.Layers {
		fmt.Fprintf(&b, "  %-9s %s\n", li.Layer, configMenuLayerLine(li))
	}
	return b.String()
}

// configMenuLayerLine renders one configenv.LayerInfo. It is prose, not a
// table, because the three flags a layer carries mean different things in
// different runs and the sentence can say which one applies: "absent" is not
// the same finding as "present but shadowed".
func configMenuLayerLine(li configenv.LayerInfo) string {
	parts := make([]string, 0, 4)
	if li.Exists {
		parts = append(parts, "present")
	} else {
		parts = append(parts, "absent")
	}
	switch {
	case li.InForce:
		parts = append(parts, "IN FORCE")
	case li.ShadowedBy != "":
		parts = append(parts, "shadowed by "+string(li.ShadowedBy))
	default:
		parts = append(parts, "not in force")
	}
	parts = append(parts, "writable="+configYesNo(li.Writable))
	parts = append(parts, li.Path)
	return strings.Join(parts, "  ")
}

// configDurabilityWords states what a write here is worth in plain words, and
// keeps the machine word in the sentence so a reader can grep for it. The
// three answers are not "yes/no/maybe": the expensive one is EphemeralCopy,
// where the write succeeds, reports success, and is gone next run — so it has
// to be spelled out rather than rendered as a flag.
func configDurabilityWords(durability configenv.Durability) string {
	switch durability {
	case configenv.DurableHome:
		return "durable — a write here survives to the next run"
	case configenv.ReadOnlyMount:
		return "read-only — a write here fails: fix the mount or the file's permissions before editing"
	case configenv.EphemeralCopy:
		return "throwaway — a write here succeeds and is LOST when this container exits: edit the workspace file instead"
	case "":
		return "unknown — this run reported no durability at all"
	default:
		return fmt.Sprintf("unknown — this build does not recognise the durability %q", string(durability))
	}
}

// keysBody is the key table, built from the two helpers `late config show`
// builds its own report from. The key list here is the full
// appconfig.KnownConfigKeys() set rather than show's compaction-focused
// default, because the menu is where a user who has never heard of
// compaction-mode goes to see what config.json can hold; for any key both
// surfaces print, the value and the source cell are the same bytes.
func (m configMenuModel) keysBody() string {
	var problems strings.Builder
	view, code := loadConfigUserView(&problems)

	var b strings.Builder
	if code != 0 {
		// The by-hand read failed (unreadable, or a config.json that will not
		// parse). Printing defaults here would present values late is not
		// acting on, so say what failed instead.
		fmt.Fprintf(&b, "no values can be reported: %s\n", strings.TrimSpace(problems.String()))
		return b.String()
	}

	source := view.path
	if source == "" {
		source = "no config directory could be resolved"
	}
	fmt.Fprintf(&b, "effective values for every config key, from %s\n", source)
	b.WriteString("(the value and source cells are exactly what `late config show KEY` prints; secrets masked)\n\n")

	keys := appconfig.KnownConfigKeys()
	tw := tabwriter.NewWriter(&b, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "KEY\tVALUE\tSOURCE")
	for _, entry := range configShowEntries(view, keys) {
		// Same cell order as show, and the warning rides on the row it
		// qualifies for the same reason: split across lines it lands under
		// whichever key the eye happens to reach.
		fmt.Fprintf(tw, "%s\t%s\t%s", entry.Key, entry.Value, entry.Source)
		if entry.Warning != "" {
			fmt.Fprintf(tw, "\twarning: %s", entry.Warning)
		}
		fmt.Fprintln(tw)
	}
	tw.Flush()
	return b.String()
}

// interactiveTerminalAvailable is the ONE definition of "is there a terminal"
// in this package. Both ends have to be one: the menu reads an answer AND draws
// a table, so a pipe on either side means half the conversation goes somewhere
// nobody is looking. It is a package var so tests can force either state
// (`go test` always has pipes on both ends); nothing else may re-derive the
// answer at render time — it cannot change during a run, and term.IsTerminal is
// a syscall.
//
// compaction_cli.go's -compaction-setup flow calls this too (it used to own a
// private copy), which is what keeps `late config` and
// `late -compaction-setup` from disagreeing about whether a run can be asked a
// question.
var interactiveTerminalAvailable = func() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}

// The refusal a non-terminal run gets: two lines, no program, no read, no
// write. The verbs are named because they are the answer this run can act on,
// and a refusal that does not say what to do instead is a dead end with an
// exit code.
const (
	configMenuNoTTYLine  = "the interactive `late config` menu needs a terminal on stdin AND stdout, and this run does not have both: nothing was read and nothing was written."
	configMenuNoTTYVerbs = "use the non-interactive verbs instead: late config where | late config path | late config layers | late config show [key ...] | late config diff | late config sync | late config edit (all of them: late config help)"
)

// runConfigMenu runs the menu. It has TWO callers and they differ only in where
// they open, who owns the knobs, and which layer they write:
//
//   - `late config` with no verb (config_cmd.go): start configStepMenu, knobs
//     nil and useProject false — the chooser, planning from the user-layer
//     destination file because this run parsed no compaction flag and selected
//     no destination.
//   - `late -compaction-setup` (runCompactionSetup in compaction_cli.go, via the
//     configMenuLauncher seam): start configStepCompaction, the knobs main.go
//     resolved, and useProject from -compaction-setup-project-config — so the
//     step the user lands on is the one that flag is about, its advisories are
//     about that command line, and its write goes to the file that command line
//     picked. The destination has to reach the model or the selector is dropped
//     on the floor: validation accepts the pair, the menu then plans and writes
//     the user layer anyway, and the tool has said one thing and done another.
//
// It REFUSES without a terminal: prints the two lines above and returns 1
// without starting a Bubble Tea program, without loading a config and without
// touching a file — an interactive surface invoked from a pipe, a cron entry or
// a CI job must fail fast and leave the machine alone. (Note the asymmetry with
// `late config` in main.go: with no terminal that path still prints the where
// report and the verb list, because scripts read that output and the menu is an
// extra, not a replacement for it. -compaction-setup has its own honest fallback
// for the same state, and it is a report rather than a refusal.)
//
// With a terminal it runs in the MAIN buffer (no alt screen), so the overview
// and the key table the user was reading stay in scrollback after the menu
// exits, and one closing line records that the run happened. The exit code is 0
// whenever the program ran to completion and 1 when it died, because a menu
// that stopped on an internal error is not a run that answered anything.
func runConfigMenu(out, errOut io.Writer, env configenv.Environment, start configMenuStep, knobs *resolvedCompactionKnobs, useProject bool) int {
	if !interactiveTerminalAvailable() {
		fmt.Fprintln(errOut, configMenuNoTTYLine)
		fmt.Fprintln(errOut, configMenuNoTTYVerbs)
		return 1
	}

	model := newConfigMenuModel(env, start, knobs, useProject)
	if _, err := tea.NewProgram(model).Run(); err != nil {
		fmt.Fprintf(errOut, "Error: the config menu stopped before it was done: %v\n", err)
		return 1
	}
	fmt.Fprintln(out, "late config menu closed")
	return 0
}

// configMenuLauncher is the ONE way anything other than `late config` reaches
// the interactive menu, and it is a package var so a test can watch the call
// instead of needing a pty: under `go test` both stdio ends are pipes, so
// runConfigMenu would only ever take its refusal branch, and "the
// -compaction-setup flag opens the menu AT the Compaction step WITH these knobs
// and AGAINST that layer" is a claim about a call and its arguments. Nothing but
// runCompactionSetup calls it, and nothing else may start a Bubble Tea program:
// one launcher is what keeps a second interactive surface from appearing in
// config land.
//
// `useProject` is on this signature because the menu is the thing that writes, so
// the destination cannot stop at the dispatch that validated the flag: a selector
// recorded at the seam and dropped before the model is a plan for one file and a
// write to another, which is exactly what a test could not otherwise see.
var configMenuLauncher = func(out, errOut io.Writer, env configenv.Environment, start configMenuStep, knobs *resolvedCompactionKnobs, useProject bool) int {
	return runConfigMenu(out, errOut, env, start, knobs, useProject)
}
