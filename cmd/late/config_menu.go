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
//
// WHAT IS NOT HERE: a write path. Diff, Sync and Compaction appear in the menu
// as rows marked "not available yet" and enter on them does nothing, so the
// menu is an honest index of this build rather than a list of dead options
// (N15 adds Diff/Sync on top of the existing runners; N16 adds Compaction, and
// N17 makes -compaction-setup open the menu at that step).
//
// THE TERMINAL, defined once: interactiveTerminalAvailable below is the only
// "is there a terminal" in this package — compaction_cli.go's setup flow uses
// it too, so the flag and the menu can never disagree about whether a run can
// answer a question. Without one, runConfigMenu refuses in two lines and
// touches nothing: no program, no config load, no write.
package main

import (
	"fmt"
	"io"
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
	// enter. N15/N16 flip the last three rows to true when their steps exist.
	available bool
}

// configMenuSteps is the menu, in the order it is drawn.
var configMenuSteps = []configMenuEntry{
	{configStepOverview, "Overview", "which config file is loaded, which layer is in force, where to edit", true},
	{configStepKeys, "Keys", "effective value and source layer for every config key (secrets masked)", true},
	{configStepDiff, "Diff", "compare two config layers (the sync preview)", false},
	{configStepSync, "Sync", "copy settings between config layers (dry run unless applied)", false},
	{configStepCompaction, "Compaction", "assess the shadow log, confirm, write the recommended plan", false},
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

// configMenuModel is the Bubble Tea model of the whole surface: the chooser
// plus whichever step is open. It holds no writer, no program and no error —
// every fact it renders it was handed (env) or reads through the same read-only
// helpers the CLI verbs use.
type configMenuModel struct {
	env      configenv.Environment
	step     configMenuStep
	cursor   int // index into configMenuSteps, always a selectable row in practice
	width    int
	height   int
	showHelp bool
}

// Init does nothing: the menu has no command to run at startup, no spinner and
// no async probe. Everything it can say it already knows from env.
func (m configMenuModel) Init() tea.Cmd { return nil }

// Update handles exactly the keys the menu documents and ignores every other
// message. Ignoring is load-bearing: a key that fell through to a default
// "quit" would end a session the user did not mean to end, and the menu has no
// unsaved state worth that risk — it cannot write anything at all.
func (m configMenuModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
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

// handleKey is the whole keymap, in one place, in the order the priorities
// matter: quit-anywhere, then the help toggle that works everywhere, then the
// step-local keys, then the chooser's own navigation.
func (m configMenuModel) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "ctrl+c":
		// Everywhere, including mid-step: it is the one key a user reaches for
		// when they cannot see the way out, and this screen can lose nothing.
		return m, tea.Quit
	case "?":
		m.showHelp = !m.showHelp
		return m, nil
	}

	if m.step != configStepMenu {
		// Inside a step the only way out is back to the chooser. `q` is NOT
		// bound here on purpose: `q` is the chooser's quit, and a user who
		// taps q while reading the key table should get the menu back, not a
		// closed program.
		if msg.String() == "esc" {
			m.step = configStepMenu
		}
		return m, nil
	}

	switch msg.String() {
	case "up":
		m.cursor = configMenuMove(m.cursor, -1)
	case "down":
		m.cursor = configMenuMove(m.cursor, 1)
	case "enter":
		if row := m.cursor; row >= 0 && row < len(configMenuSteps) && configMenuSteps[row].available {
			m.step = configMenuSteps[row].step
		}
		// Out of range or not available: nothing happens, and the row's own
		// "not available yet" marker is the answer the user sees.
	case "q":
		return m, tea.Quit
	}
	return m, nil
}

// View renders the current screen. It NEVER sets View.AltScreen: the menu runs
// in the main buffer so the overview and the key table stay in the terminal's
// scrollback after it exits — the report is the point of the run, and an
// alt-screen would erase the thing the user came to read.
func (m configMenuModel) View() tea.View {
	return tea.NewView(m.content())
}

// content assembles header + body + the optional help line. It is total: every
// step value, including one this table does not contain, renders a line rather
// than panicking, because a panic inside View tears down the terminal as well
// as the report.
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
	default:
		// A step this build cannot draw yet (Diff, Sync, Compaction) — or one
		// that is not in the table at all. Say which, and do not invent a body
		// or name a shell command that may not exist for this step.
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

// header names the tool and the screen, so a scrollback full of menu output can
// still be attributed line by line.
func (m configMenuModel) header() string {
	return fmt.Sprintf("late config — %s", m.stepTitle())
}

func (m configMenuModel) stepTitle() string {
	if m.step == configStepMenu {
		return "menu"
	}
	if entry, ok := configMenuEntryFor(m.step); ok {
		return entry.title
	}
	return fmt.Sprintf("unknown step %d", int(m.step))
}

// The key hints live in ONE line, shown only when toggled, so the menu body is
// the report and not chrome — and so a test can pin "the help line appears
// exactly when ? was pressed" by looking for a phrase that exists nowhere else.
const configMenuHint = "press ? for keys"
const configMenuHelp = "keys: up/down choose · enter open · esc back to the menu · q quit (menu only) · ctrl+c quit anywhere · ? toggle this help"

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

// runConfigMenu is `late config` with no verb.
//
// It REFUSES without a terminal: prints the two lines above and returns 1
// without starting a Bubble Tea program, without loading a config and without
// touching a file — an interactive surface invoked from a pipe, a cron entry or
// a CI job must fail fast and leave the machine alone. (Note the asymmetry with
// `late config` in main.go: with no terminal that path still prints the where
// report and the verb list, because scripts read that output and the menu is an
// extra, not a replacement for it.)
//
// With a terminal it runs in the MAIN buffer (no alt screen), so the overview
// and the key table the user was reading stay in scrollback after the menu
// exits, and one closing line records that the run happened. The exit code is 0
// whenever the program ran to completion and 1 when it died, because a menu
// that stopped on an internal error is not a run that answered anything.
func runConfigMenu(out, errOut io.Writer, env configenv.Environment) int {
	if !interactiveTerminalAvailable() {
		fmt.Fprintln(errOut, configMenuNoTTYLine)
		fmt.Fprintln(errOut, configMenuNoTTYVerbs)
		return 1
	}

	model := configMenuModel{env: env, step: configStepMenu}
	if _, err := tea.NewProgram(model).Run(); err != nil {
		fmt.Fprintf(errOut, "Error: the config menu stopped before it was done: %v\n", err)
		return 1
	}
	fmt.Fprintln(out, "late config menu closed")
	return 0
}
