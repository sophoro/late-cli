package main

// These tests drive configMenuModel directly — Update with hand-built key
// messages, View read back as a string — because the menu's contract is the
// same as every other surface in this package: what it answers, what it refuses
// to answer, and what it must never do (start a program with no terminal,
// disagree with `late config show`, quit on a stray keystroke).
//
// A real pty is deliberately not involved: the terminal question is asked
// through the single shared seam (interactiveTerminalAvailable), so both states
// are reachable from `go test`, which always has pipes on both ends.

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"

	appconfig "late/internal/config"
	"late/internal/configenv"

	tea "charm.land/bubbletea/v2"
)

// forceInteractiveTerminal pins the ONE "is there a terminal" predicate for one
// test and restores it afterwards, so a leaked answer cannot poison a later
// case (and so nothing here needs a pty).
func forceInteractiveTerminal(t *testing.T, tty bool) {
	t.Helper()
	original := interactiveTerminalAvailable
	interactiveTerminalAvailable = func() bool { return tty }
	t.Cleanup(func() { interactiveTerminalAvailable = original })
}

// menuPress is a key press as the terminal delivers it: Text carries the
// printable character, so String() answers "q"/"?" exactly as the real decoder
// would, and the menu's own handler is what the test exercises.
func menuPress(r rune) tea.KeyPressMsg {
	return tea.KeyPressMsg(tea.Key{Code: r, Text: string(r)})
}

func menuSpecial(code rune) tea.KeyPressMsg { return tea.KeyPressMsg(tea.Key{Code: code}) }

func menuCtrl(c rune) tea.KeyPressMsg {
	return tea.KeyPressMsg(tea.Key{Code: c, Mod: tea.ModCtrl})
}

// sendMenu runs one message through Update and hands back the model. A model
// that came back as some other type is a bug in Update, and saying so beats a
// type-assertion panic at the call site.
func sendMenu(t *testing.T, m configMenuModel, msg tea.Msg) configMenuModel {
	t.Helper()
	next, _ := m.Update(msg)
	out, ok := next.(configMenuModel)
	if !ok {
		t.Fatalf("Update(%v) returned %T, want configMenuModel", msg, next)
	}
	return out
}

// sendMenuCmd runs one message and returns the command alongside the model.
func sendMenuCmd(t *testing.T, m configMenuModel, msg tea.Msg) (configMenuModel, tea.Cmd) {
	t.Helper()
	next, cmd := m.Update(msg)
	out, ok := next.(configMenuModel)
	if !ok {
		t.Fatalf("Update(%v) returned %T, want configMenuModel", msg, next)
	}
	return out, cmd
}

// isQuit reports whether a command is the quit command, by running it and
// looking at the message it produces (funcs are not comparable in Go).
func isQuit(cmd tea.Cmd) bool {
	if cmd == nil {
		return false
	}
	_, ok := cmd().(tea.QuitMsg)
	return ok
}

// selectableRows returns the indexes enter can honour, in order.
func selectableRows(t *testing.T) []int {
	t.Helper()
	var rows []int
	for i, entry := range configMenuSteps {
		if entry.available {
			rows = append(rows, i)
		}
	}
	if len(rows) == 0 {
		t.Fatal("the menu has no selectable rows at all")
	}
	return rows
}

// collapsed is a table line with its alignment whitespace flattened, so two
// surfaces whose columns are padded differently can still be compared cell for
// cell.
func collapsed(line string) string { return strings.Join(strings.Fields(line), " ") }

func TestConfigMenuNavigation(t *testing.T) {
	configSandbox(t)
	env := configenv.Detect()
	rows := selectableRows(t)
	first, last := rows[0], rows[len(rows)-1]

	// Down to the bottom: every selectable row is visited, no non-selectable
	// row is ever rested on, and the cursor clamps instead of running off the
	// end of the table.
	m := configMenuModel{env: env, step: configStepMenu}
	if m.cursor != first {
		t.Fatalf("initial cursor = %d, want the first selectable row %d", m.cursor, first)
	}
	visited := map[int]bool{}
	for i := 0; i < 2*len(configMenuSteps); i++ {
		visited[m.cursor] = true
		m = sendMenu(t, m, menuSpecial(tea.KeyDown))
	}
	if m.cursor != last {
		t.Errorf("after pressing down repeatedly the cursor is %d, want it clamped to the last selectable row %d", m.cursor, last)
	}
	for _, row := range rows {
		if !visited[row] {
			t.Errorf("down never reached selectable row %d (%s)", row, configMenuSteps[row].title)
		}
	}
	for i, entry := range configMenuSteps {
		if !entry.available && visited[i] {
			t.Errorf("the cursor rested on %q, which enter cannot honour", entry.title)
		}
	}

	// And back up, clamped at the other end.
	for i := 0; i < 2*len(configMenuSteps); i++ {
		m = sendMenu(t, m, menuSpecial(tea.KeyUp))
	}
	if m.cursor != first {
		t.Errorf("after pressing up repeatedly the cursor is %d, want it clamped to the first selectable row %d", m.cursor, first)
	}

	// Enter opens a selectable step; esc comes back to the chooser.
	for _, row := range rows {
		opened := sendMenu(t, configMenuModel{env: env, cursor: row}, menuSpecial(tea.KeyEnter))
		if opened.step != configMenuSteps[row].step {
			t.Errorf("enter on %q selected step %d, want %d", configMenuSteps[row].title, opened.step, configMenuSteps[row].step)
		}
		back := sendMenu(t, opened, menuSpecial(tea.KeyEscape))
		if back.step != configStepMenu {
			t.Errorf("esc from %q left step %d, want the menu", configMenuSteps[row].title, back.step)
		}
	}

	// A not-yet-available row is entered NOWHERE, and says so. The cursor is
	// placed there by hand because normal navigation skips it: enter must still
	// refuse rather than open an empty screen.
	for _, entry := range configMenuSteps {
		if entry.available {
			continue
		}
		row := configMenuRow(entry.step)
		at := configMenuModel{env: env, cursor: row}
		after, cmd := sendMenuCmd(t, at, menuSpecial(tea.KeyEnter))
		if cmd != nil {
			t.Errorf("enter on %q returned a command; a row that does not exist yet must do nothing", entry.title)
		}
		if after.step != configStepMenu {
			t.Errorf("enter on %q entered step %d; it must stay on the menu", entry.title, after.step)
		}
		content := after.View().Content
		if !strings.Contains(content, "late config — menu") {
			t.Errorf("after enter on %q the menu is no longer on screen:\n%s", entry.title, content)
		}
		marked := false
		for _, line := range strings.Split(content, "\n") {
			if !strings.Contains(line, entry.title) {
				continue
			}
			marked = true
			if !strings.Contains(line, configMenuNotAvailable) {
				t.Errorf("the %q row is not marked %q:\n%s", entry.title, configMenuNotAvailable, line)
			}
		}
		if !marked {
			t.Errorf("the menu does not list %q at all:\n%s", entry.title, content)
		}
	}
}

func TestConfigMenuView(t *testing.T) {
	_, loadedPath := configSandbox(t)
	const secret = "sk-secretvalue123"
	writeConfigFile(t, loadedPath, `{"compaction-mode":"enabled","compaction-threshold":0.2,"openai_api_key":"`+secret+`"}`)
	env := configenv.Detect()

	// --- Overview: the provenance answer, in configenv's own facts ---------
	overview := configMenuModel{env: env, step: configStepOverview}.View().Content
	if !strings.Contains(overview, loadedPath) {
		t.Errorf("Overview must print the loaded config path:\n%s", overview)
	}
	if edit, _ := env.EditThis(); !strings.Contains(overview, edit) {
		t.Errorf("Overview must print the edit-this-file path from Environment.EditThis:\n%s", overview)
	}
	if !strings.Contains(overview, string(env.Durability)) {
		t.Errorf("Overview must keep the durability word (%s) greppable:\n%s", env.Durability, overview)
	}
	if !strings.Contains(overview, "survives to the next run") {
		t.Errorf("Overview must state the durability in plain words:\n%s", overview)
	}
	if !strings.Contains(overview, string(configLoadedLayer(env))) {
		t.Errorf("Overview must name the layer in force:\n%s", overview)
	}

	// --- Keys: every key, and no secrets ----------------------------------
	keys := configMenuModel{env: env, step: configStepKeys}.View().Content
	for _, key := range appconfig.KnownConfigKeys() {
		if lineStartingWith(keys, key) == "" {
			t.Errorf("the Keys step must list every declared config key; %q is missing:\n%s", key, keys)
		}
	}
	if strings.Contains(keys, "secretvalue") {
		t.Errorf("the Keys step leaked part of an API key:\n%s", keys)
	}
	if !strings.Contains(keys, "sk-s…") {
		t.Errorf("the Keys step must print the masked form of a credential:\n%s", keys)
	}

	// --- Keys and `late config show` must agree ----------------------------
	// Asserted against the show runner's OWN output, not against a copy of its
	// rules: if either surface changes how a value or a source is rendered, the
	// two lines stop matching and this fails.
	for _, key := range []string{"compaction-mode", "compaction-threshold"} {
		want := collapsed(lineStartingWith(runConfigOK(t, "show", key).stdout, key))
		got := collapsed(lineStartingWith(keys, key))
		if want == "" {
			t.Fatalf("`late config show %s` printed no row for the key:\n%s", key, runConfigOK(t, "show", key).stdout)
		}
		if got != want {
			t.Errorf("the menu and `late config show %s` disagree about value and source:\n menu: %s\n show: %s", key, got, want)
		}
	}

	// --- The help line exists only when asked for --------------------------
	menu := configMenuModel{env: env}
	if strings.Contains(menu.View().Content, "ctrl+c") {
		t.Errorf("the help line must be hidden until ? is pressed:\n%s", menu.View().Content)
	}
	toggled := sendMenu(t, menu, menuPress('?'))
	if !strings.Contains(toggled.View().Content, "ctrl+c") {
		t.Errorf("? must show the help line:\n%s", toggled.View().Content)
	}
	if again := sendMenu(t, toggled, menuPress('?')); strings.Contains(again.View().Content, "ctrl+c") {
		t.Errorf("a second ? must hide the help line again:\n%s", again.View().Content)
	}

	// --- Every step value renders, including one this build does not have --
	for _, step := range []configMenuStep{
		configStepMenu, configStepOverview, configStepKeys,
		configStepDiff, configStepSync, configStepCompaction,
		configMenuStep(4242), // a value the table does not contain
	} {
		content := configMenuModel{env: env, step: step}.View().Content
		if !strings.Contains(content, "late config") {
			t.Errorf("step %d rendered no header naming the tool:\n%s", step, content)
		}
	}
}

func TestConfigMenuQuit(t *testing.T) {
	configSandbox(t)
	env := configenv.Detect()

	// q quits from the chooser.
	_, cmd := sendMenuCmd(t, configMenuModel{env: env, step: configStepMenu}, menuPress('q'))
	if !isQuit(cmd) {
		t.Error("q from the menu must return tea.Quit")
	}

	// q inside a step does NOT quit: it is the chooser's key, and tapping it
	// while reading a table must not close the program.
	for _, step := range []configMenuStep{configStepOverview, configStepKeys} {
		after, cmd := sendMenuCmd(t, configMenuModel{env: env, step: step}, menuPress('q'))
		if cmd != nil {
			t.Errorf("q inside step %d returned a command; only the menu binds q", step)
		}
		if isQuit(cmd) {
			t.Errorf("q inside step %d quit", step)
		}
		if after.step != step {
			t.Errorf("q inside step %d changed the step to %d", step, after.step)
		}
	}

	// ctrl+c quits anywhere, including mid-step: it is the key a user reaches
	// for when they cannot see a way out.
	for _, step := range []configMenuStep{configStepMenu, configStepOverview, configStepKeys, configStepDiff} {
		if _, cmd := sendMenuCmd(t, configMenuModel{env: env, step: step}, menuCtrl('c')); !isQuit(cmd) {
			t.Errorf("ctrl+c in step %d must quit", step)
		}
	}

	// An unknown key changes nothing and quits nothing — the failure mode this
	// guards is a menu that ends a session because it did not recognise a
	// keystroke.
	untouched := configMenuModel{env: env, step: configStepKeys, cursor: 1, showHelp: true}
	after, cmd := sendMenuCmd(t, untouched, menuSpecial(tea.KeyPgDown))
	if cmd != nil {
		t.Errorf("an unrecognised key returned a command: %v", cmd)
	}
	if after.step != untouched.step || after.cursor != untouched.cursor || after.showHelp != untouched.showHelp {
		t.Errorf("an unrecognised key changed the model: %+v", after)
	}
}

func TestConfigMenuTTYGuardAndRouting(t *testing.T) {
	root, loadedPath := configSandbox(t)
	forceInteractiveTerminal(t, false)

	// --- the guard: refuse, name the verbs, touch nothing ------------------
	var out, errOut bytes.Buffer
	code := runConfigMenu(&out, &errOut, configenv.Detect())
	if code == 0 {
		t.Fatalf("runConfigMenu returned 0 with no terminal; a menu that cannot ask must not claim to have run")
	}
	combined := out.String() + errOut.String()
	if !strings.Contains(combined, "needs a terminal") {
		t.Errorf("the refusal must say the interactive menu needs a terminal:\n%s", combined)
	}
	// The verbs-to-use line is the useful half of a refusal.
	for _, verb := range []string{"late config where", "late config show", "late config diff", "late config sync"} {
		if !strings.Contains(combined, verb) {
			t.Errorf("the refusal must name the non-interactive verbs instead (%q):\n%s", verb, combined)
		}
	}
	if strings.Contains(combined, configMenuNotAvailable) {
		t.Errorf("a refused menu must not have drawn the menu at all:\n%s", combined)
	}
	if _, err := os.Stat(loadedPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("runConfigMenu with no terminal created %s (os.Stat err = %v)", loadedPath, err)
	}
	assertNoConfigWritten(t, root)

	// --- the routing: `late config` with no verb is UNCHANGED without a
	// terminal. The text is pinned structurally: the no-verb answer is exactly
	// `late config where`, a blank line, then `late config help` — the same
	// bytes it printed before the menu existed, because scripts read them.
	noArgs := runConfigOK(t)
	where := runConfigOK(t, "where").stdout
	usage := runConfigOK(t, "help").stdout
	if want := where + "\n" + usage; noArgs.stdout != want {
		t.Errorf("`late config` with no verb and no terminal changed what it prints:\ngot:\n%s\nwant:\n%s", noArgs.stdout, want)
	}
	if !strings.Contains(noArgs.stdout, "loaded:") || !strings.Contains(noArgs.stdout, "Usage: late config") {
		t.Errorf("`late config` with no verb must still print the where report and the verb list:\n%s", noArgs.stdout)
	}
	assertNoConfigWritten(t, root)
}
