package main

// These tests drive configMenuModel directly — Update with hand-built key
// messages, View read back as a string — because the menu's contract is the
// same as every other surface in this package: what it answers, what it refuses
// to answer, and what it must never do (start a program with no terminal,
// disagree with `late config show`, quit on a stray keystroke, write a config
// before the key that means "write it").
//
// A real pty is deliberately not involved: the terminal question is asked
// through the single shared seam (interactiveTerminalAvailable), so both states
// are reachable from `go test`, which always has pipes on both ends. Only the
// FALSE state is ever fed to runConfigMenu — pinning it true would start a real
// Bubble Tea program against two pipes — and the interactive entry point that
// needs a terminal is tested from the caller's side through the
// configMenuLauncher seam (compaction_cli_test.go), where the recorded call IS
// the assertion. The steps' I/O is reached the way Bubble Tea reaches it: take
// the tea.Cmd a key returns, INVOKE it, and feed the message it produces back
// through Update. Nothing in a step happens otherwise.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"late/internal/compaction"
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

	// --- Help is a SCREEN; the menu itself carries no key text -------------
	//
	// UPDATED for the single-help-text decision. This block used to pin a toggle:
	// `?` flipped showHelp, which appended the constant configMenuHelp under
	// whatever step was open, and a second `?` hid it again. That text was one
	// frozen sentence describing every step at once — read over the Overview it
	// listed `a` and `y` as if they were keys of that screen and said nothing
	// about the keys the Overview does have. `?` now JUMPS to the Help step, which
	// describes the screen you were on, so there is one help text with one
	// definition of each key. Pinned here: `?` moves rather than flips, a second
	// `?` cannot hide it, and no other screen carries a key list. The content
	// assertions are TestConfigMenuHelpStepIsTheOnlyHelpText.
	menu := configMenuModel{env: env}
	if strings.Contains(menu.View().Content, "ctrl+c") {
		t.Errorf("the chooser must not carry a help text of its own:\n%s", menu.View().Content)
	}
	opened := sendMenu(t, menu, menuPress('?'))
	if opened.step != configStepHelp {
		t.Fatalf("? from the chooser went to step %d, want the Help step", opened.step)
	}
	if !strings.Contains(opened.View().Content, "ctrl+c") {
		t.Errorf("? must show the keys:\n%s", opened.View().Content)
	}
	twice := sendMenu(t, opened, menuPress('?'))
	if twice.step != configStepHelp {
		t.Errorf("a second ? left the Help step for step %d; there is no second help text to toggle back to", twice.step)
	}
	if !strings.Contains(twice.View().Content, "ctrl+c") {
		t.Errorf("a second ? hid the keys; the Help step is a screen, not a toggle:\n%s", twice.View().Content)
	}

	// --- Every step value renders, including one this build does not have --
	for _, step := range []configMenuStep{
		configStepMenu, configStepOverview, configStepKeys,
		configStepDiff, configStepSync, configStepCompaction, configStepHelp, configStepRaw,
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
	//
	// helpAbout stands in for "any other state the model carries" now that the
	// showHelp toggle is gone: `?` moved the help onto a screen of its own, so the
	// only help-shaped state left is WHICH screen it describes, and an
	// unrecognised key must not have rewritten even that.
	untouched := configMenuModel{env: env, step: configStepKeys, cursor: 1, helpAbout: configStepDiff}
	after, cmd := sendMenuCmd(t, untouched, menuSpecial(tea.KeyPgDown))
	if cmd != nil {
		t.Errorf("an unrecognised key returned a command: %v", cmd)
	}
	if after.step != untouched.step || after.cursor != untouched.cursor || after.helpAbout != untouched.helpAbout {
		t.Errorf("an unrecognised key changed the model: %+v", after)
	}
}

func TestConfigMenuTTYGuardAndRouting(t *testing.T) {
	root, loadedPath := configSandbox(t)
	forceInteractiveTerminal(t, false)

	// --- the guard: refuse, name the verbs, touch nothing ------------------
	// The chooser entry — `late config` with no verb — is the nil-knobs entry:
	// this invocation parsed no -compaction-* flag, so the menu must derive its
	// own rather than carry an override. TestConfigMenuCompactionUsesTheKnobsItWasGiven
	// pins what each state does to a plan.
	var out, errOut bytes.Buffer
	code := runConfigMenu(&out, &errOut, configenv.Detect(), configStepMenu, nil, false)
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

// --- N15/N16: the steps that read, and the two keys that write -------------
//
// These drive the model exactly as Bubble Tea does: hand it a key, take back the
// tea.Cmd, INVOKE it, and feed the message it produces back through Update.
// Invoking it is the point — all of the menu's I/O lives in that command, so a
// test that only sent keys would prove nothing about what a step reads, what it
// passes to its runner, or what it refuses to write.

// menuRunnerStub is the seam the Diff and Sync steps run through. It records
// EVERY argument list the menu passed, in order, and prints canned streams.
//
// It exists because the claims under test are about a CALL and a PASS-THROUGH:
// "the preview carried no --apply and the confirmation did" is only observable
// from inside the runner, and "the sync refusal reached the user verbatim" is
// only provable by printing a refusal here and finding the same bytes in the
// body. The real runners would have to be made to refuse for real, which means
// writing a config to a destination that cannot persist it — the very thing the
// preview must not do.
type menuRunnerStub struct {
	calls   [][]string
	replies []menuReply
}

// menuReply is one stubbed run: what went to stdout, what went to stderr (the
// menu captures BOTH into one body, exactly as a terminal interleaves them), and
// the exit code.
type menuReply struct {
	stdout string
	stderr string
	code   int
}

func (s *menuRunnerStub) run(out, errOut io.Writer, args []string) int {
	call := len(s.calls)
	s.calls = append(s.calls, append([]string(nil), args...))
	reply := menuReply{}
	switch {
	case call < len(s.replies):
		reply = s.replies[call]
	case len(s.replies) > 0:
		reply = s.replies[len(s.replies)-1]
	}
	fmt.Fprint(out, reply.stdout)
	fmt.Fprint(errOut, reply.stderr)
	return reply.code
}

// stubMenuRunners pins both captured runners to one recorder for one test and
// restores them afterwards, so a leaked stub cannot make a later case pass by
// printing something the real runner never would.
func stubMenuRunners(t *testing.T, replies ...menuReply) *menuRunnerStub {
	t.Helper()
	stub := &menuRunnerStub{replies: replies}
	diffOriginal, syncOriginal := configMenuDiffRunner, configMenuSyncRunner
	configMenuDiffRunner = stub.run
	configMenuSyncRunner = stub.run
	t.Cleanup(func() {
		configMenuDiffRunner = diffOriginal
		configMenuSyncRunner = syncOriginal
	})
	return stub
}

// runMenuCmd invokes the command a key produced and returns its message, failing
// rather than nil-dereferencing when a step handed back nothing.
func runMenuCmd(t *testing.T, cmd tea.Cmd) tea.Msg {
	t.Helper()
	if cmd == nil {
		t.Fatal("the step returned no command")
	}
	return cmd()
}

// mustReadFile is the fixture reader, and it fails on a missing file rather than
// returning "": "nothing was written" must never pass because the file was never
// there to begin with.
func mustReadFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	return string(raw)
}

// footerOf returns the last non-empty line of a rendered screen — the footer, by
// construction, because content() writes it after the body.
func footerOf(view string) string {
	lines := strings.Split(strings.TrimSuffix(view, "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) != "" {
			return lines[i]
		}
	}
	return ""
}

// TestConfigMenuAllRowsAreSelectable pins the N15/N16 flip: every row is one
// enter can open, and the steps whose answer comes from outside the model — the
// two config runners, the Compaction chain and the Preflight — hand back a
// command instead of doing the work inside Update.
func TestConfigMenuAllRowsAreSelectable(t *testing.T) {
	configSandbox(t)
	env := configenv.Detect()
	stub := stubMenuRunners(t, menuReply{stdout: "stub output\n"})
	preflight := stubCompactionPreflight(t, preflightReply{report: "stub preflight\n", ok: true})

	for i, entry := range configMenuSteps {
		if !entry.available {
			t.Errorf("row %q is still marked %q; N15/N16 opened every step", entry.title, configMenuNotAvailable)
			continue
		}
		m := configMenuModel{env: env, cursor: i}
		after, cmd := sendMenuCmd(t, m, menuSpecial(tea.KeyEnter))
		if after.step != entry.step {
			t.Fatalf("enter on %q opened step %d, want %d", entry.title, after.step, entry.step)
		}

		switch entry.step {
		case configStepDiff, configStepSync, configStepCompaction, configStepPreflight:
			if cmd == nil {
				t.Errorf("enter on %q returned no command; its I/O must run in a Cmd, not in Update", entry.title)
				continue
			}
			if !after.busy {
				t.Errorf("enter on %q did not mark the model busy, so a second key could start a second run", entry.title)
			}
			// The Preflight reports through its OWN seam, so the runner stub above
			// proves nothing about it: "enter must not run it" has to be asked of
			// the function that actually runs it.
			if n := len(stub.calls) + preflight.calls; n != 0 {
				t.Errorf("enter on %q ran its runner inside Update (%d call(s))", entry.title, n)
			}
			// The wait has to be on screen: an empty frame under a header reads
			// as an empty report, not as work in progress.
			if view := after.View().Content; !strings.Contains(view, "keys are ignored") {
				t.Errorf("enter on %q shows no running state:\n%s", entry.title, view)
			}
		default:
			// Overview, Keys and Help draw from what the model already holds (env,
			// or the code's own key table), so there is nothing to capture; a
			// command here would be a second read of state the step has.
			if cmd != nil {
				t.Errorf("enter on %q returned a command; that step captures nothing", entry.title)
			}
		}
	}

	// The marker is gone from the menu, and every row of the table is still listed.
	menu := configMenuModel{env: env}.View().Content
	if strings.Contains(menu, configMenuNotAvailable) {
		t.Errorf("the menu still advertises %q:\n%s", configMenuNotAvailable, menu)
	}
	for _, entry := range configMenuSteps {
		if !strings.Contains(menu, entry.title) {
			t.Errorf("the menu no longer lists %q:\n%s", entry.title, menu)
		}
	}
}

// TestConfigMenuDiffStepShowsCapturedRunnerOutput is the reuse contract: what the
// Diff step prints IS what `late config diff` prints, because it is the same
// function, called with the verb's own default pair.
func TestConfigMenuDiffStepShowsCapturedRunnerOutput(t *testing.T) {
	_, loadedPath := configSandbox(t)
	workspace := t.TempDir()
	configSandboxWorkspace(t, workspace)
	writeConfigFile(t, loadedPath, `{"theme":"gruvbox","compaction-mode":"enabled","compaction-threshold":0.2}`)
	project := filepath.Join(workspace, ".late", "podman-config.json")
	writeConfigFile(t, project, `{"theme":"gruvbox"}`)
	env := configenv.Detect()

	m := configMenuModel{env: env, cursor: configMenuRow(configStepDiff)}
	after, cmd := sendMenuCmd(t, m, menuSpecial(tea.KeyEnter))
	ran := sendMenu(t, after, runMenuCmd(t, cmd))

	if ran.busy {
		t.Error("the step is still busy after its message landed")
	}
	// VERBATIM, and asserted against the verb's own output rather than a copy of
	// its rules: if either surface changes how a diff is printed they move
	// together or this fails.
	want := runConfigOK(t, "diff").stdout
	if want == "" {
		t.Fatal("`late config diff` printed nothing for this fixture")
	}
	if ran.body != want {
		t.Errorf("the Diff step's body is not `late config diff`'s own output:\nmenu:\n%s\nverb:\n%s", ran.body, want)
	}
	// The fixture's changed keys and the runner's own header are on screen.
	for _, want := range []string{"changes: user -> project (" + project + ")", "compaction-mode", "compaction-threshold"} {
		if !strings.Contains(ran.body, want) {
			t.Errorf("the captured diff is missing %q:\n%s", want, ran.body)
		}
	}
	view := ran.View().Content
	if !strings.Contains(view, "late config — Diff") || !strings.Contains(view, "changes: user -> project") {
		t.Errorf("the Diff screen must show the captured report under its own header:\n%s", view)
	}
	if ran.exitCode != 0 {
		t.Errorf("a successful diff's exit code = %d, want 0", ran.exitCode)
	}

	// `r` re-captures: a second run of the SAME command, not a redraw of the old
	// body. The seam's call count is the proof.
	stub := stubMenuRunners(t, menuReply{stdout: "re-captured\n"})
	reloaded, reloadCmd := sendMenuCmd(t, ran, menuPress('r'))
	if reloadCmd == nil {
		t.Fatal("r must re-run the step's command")
	}
	if !reloaded.busy {
		t.Error("r did not mark the step busy while it re-runs")
	}
	again := sendMenu(t, reloaded, runMenuCmd(t, reloadCmd))
	if len(stub.calls) != 1 {
		t.Fatalf("r ran the runner %d time(s), want exactly 1", len(stub.calls))
	}
	if again.body != "re-captured\n" {
		t.Errorf("r did not replace the body with the new capture:\n%s", again.body)
	}
}

// TestConfigMenuCapturedBodyIsClippedAndScrolls is the frame rule: a 300-line
// diff must never produce a 300-line View, and the footer's numbers are how the
// user knows how much of the report is still unread.
func TestConfigMenuCapturedBodyIsClippedAndScrolls(t *testing.T) {
	configSandbox(t)
	env := configenv.Detect()

	const total, height = 300, 24
	var long strings.Builder
	for i := 1; i <= total; i++ {
		fmt.Fprintf(&long, "line %03d\n", i)
	}
	stubMenuRunners(t, menuReply{stdout: long.String()})

	m := sendMenu(t, configMenuModel{env: env, step: configStepDiff}, tea.WindowSizeMsg{Width: 80, Height: height})
	_, cmd := sendMenuCmd(t, m, menuPress('r'))
	ran := sendMenu(t, m, runMenuCmd(t, cmd))

	if len(ran.bodyLines()) != total {
		t.Fatalf("the captured body is %d lines, want %d", len(ran.bodyLines()), total)
	}
	view := ran.View().Content
	lines := strings.Split(strings.TrimSuffix(view, "\n"), "\n")
	if len(lines) > height {
		t.Errorf("a %d-line diff produced %d rendered lines in a %d-row frame:\n%s", total, len(lines), height, view)
	}
	// One header line and one footer line, so the body gets height-2.
	if !strings.Contains(view, fmt.Sprintf("lines 1-%d of %d", height-2, total)) {
		t.Errorf("the footer must report the window it is showing (the frame allows %d body rows):\n%s", height-2, view)
	}
	if strings.Contains(view, "line 300") {
		t.Errorf("the clipped view shows the END of a %d-line body:\n%s", total, view)
	}

	// up/down scroll BY LINE, and the footer's numbers move with the window —
	// otherwise a scroll is indistinguishable from a redraw that lost the plot.
	before := footerOf(view)
	down := sendMenu(t, ran, menuSpecial(tea.KeyDown))
	if footerOf(down.View().Content) == before {
		t.Errorf("down did not change the footer: %q", before)
	}
	if !strings.Contains(down.View().Content, fmt.Sprintf("lines 2-%d of %d", height-1, total)) {
		t.Errorf("after one down the footer should read lines 2-%d of %d:\n%s", height-1, total, down.View().Content)
	}
	if !strings.Contains(down.View().Content, "line 002") || strings.Contains(down.View().Content, "line 001\n") {
		t.Errorf("after one down the window should start at line 002:\n%s", down.View().Content)
	}
	// And it cannot scroll off the end: the clamp is the last page.
	tail := ran
	for i := 0; i < 2*total; i++ {
		tail = sendMenu(t, tail, menuSpecial(tea.KeyDown))
	}
	if !strings.Contains(tail.View().Content, fmt.Sprintf("lines %d-%d of %d", total-height+3, total, total)) {
		t.Errorf("down never clamped to the last page:\n%s", tail.View().Content)
	}
	back := sendMenu(t, tail, menuSpecial(tea.KeyUp))
	if !strings.Contains(back.View().Content, fmt.Sprintf("lines %d-%d of %d", total-height+2, total-1, total)) {
		t.Errorf("up from the last page did not move the window:\n%s", back.View().Content)
	}

	// esc goes back AND clears: the next screen must not inherit a body.
	cleared := sendMenu(t, tail, menuSpecial(tea.KeyEscape))
	if cleared.step != configStepMenu || cleared.body != "" || cleared.scroll != 0 {
		t.Errorf("esc left step %d with %d byte(s) of body and scroll %d", cleared.step, len(cleared.body), cleared.scroll)
	}
}

// TestConfigMenuBusyGuard: while a command is in flight no other key may start a
// second one. Two diff runs writing one body is a report nobody can attribute,
// and a second `y` is a second write.
func TestConfigMenuBusyGuard(t *testing.T) {
	configSandbox(t)
	env := configenv.Detect()
	stub := stubMenuRunners(t, menuReply{stdout: "one run\n"})
	preflight := stubCompactionPreflight(t, preflightReply{report: "one preflight\n", ok: true})

	for _, step := range []configMenuStep{configStepDiff, configStepSync, configStepCompaction, configStepPreflight} {
		// Every count below is relative to HERE: the previous iteration
		// deliberately ran its pending command at the bottom of the loop, and an
		// absolute count would read that as a keystroke starting a run. The
		// preflight is counted with the runners because it reports through its own
		// seam, and "no second run" means no second run of ANY of them.
		callsBefore := len(stub.calls) + preflight.calls
		m := configMenuModel{env: env, cursor: configMenuRow(step)}
		after, cmd := sendMenuCmd(t, m, menuSpecial(tea.KeyEnter))
		if cmd == nil {
			t.Fatalf("enter on step %d returned no command", step)
		}
		if len(stub.calls)+preflight.calls != callsBefore {
			t.Fatalf("enter on step %d ran its runner inside Update", step)
		}

		for _, key := range []tea.KeyPressMsg{
			menuPress('r'), menuPress('y'), menuPress('a'), menuPress('n'), menuPress('p'), menuSpecial(tea.KeyEnter),
		} {
			got, gotCmd := sendMenuCmd(t, after, key)
			if gotCmd != nil {
				t.Errorf("%q while step %d was busy returned a second command", key.String(), step)
			}
			if got.busy != after.busy || got.step != after.step || got.body != after.body || got.scroll != after.scroll {
				t.Errorf("%q while step %d was busy changed the model: %+v vs %+v", key.String(), step, got, after)
			}
		}
		if n := len(stub.calls) + preflight.calls; n != callsBefore {
			t.Errorf("keys started %d runner call(s) while the first run was still in flight", n-callsBefore)
		}

		// ctrl+c is the one key that stays live: it is how a user leaves a run
		// that is not finishing, and it writes nothing.
		if _, quit := sendMenuCmd(t, after, menuCtrl('c')); !isQuit(quit) {
			t.Errorf("ctrl+c while step %d was busy must still quit", step)
		}

		// The pending run's message still lands, and clears the busy state.
		done := sendMenu(t, after, runMenuCmd(t, cmd))
		if done.busy || done.body == "" {
			t.Errorf("step %d is still busy or empty after its message landed (busy=%t, body=%q)", step, done.busy, done.body)
		}
	}
}

// TestConfigMenuSyncPreviewThenApply is the N15 write contract: opening the step
// shows a PREVIEW and writes nothing, `a` is the only thing that reaches the
// runner as --apply, and a refusal comes back to the screen whole.
//
// Part (a) uses the REAL sync runner, so "the preview wrote nothing" is a fact
// about a dry run rather than about a stub. Part (b) uses the seam, because the
// argument list is only observable from inside the runner — and because a
// destination that cannot persist a write is not something `go test` can arrange
// for real (the suite runs as root, so a chmod'd directory still takes bytes;
// the same reason compaction_plan_test.go hands durability as a value).
func TestConfigMenuSyncPreviewThenApply(t *testing.T) {
	_, loadedPath := configSandbox(t)
	workspace := t.TempDir()
	configSandboxWorkspace(t, workspace)
	writeConfigFile(t, loadedPath, `{"compaction-mode":"enabled","theme":"gruvbox"}`)
	project := filepath.Join(workspace, ".late", "podman-config.json")
	writeConfigFile(t, project, `{"theme":"gruvbox"}`)
	before := mustReadFile(t, project)
	env := configenv.Detect()

	// --- (a) the real runner: a dry run is a dry run ----------------------
	m := configMenuModel{env: env, cursor: configMenuRow(configStepSync)}
	entered, cmd := sendMenuCmd(t, m, menuSpecial(tea.KeyEnter))
	ran := sendMenu(t, entered, runMenuCmd(t, cmd))

	if got := mustReadFile(t, project); got != before {
		t.Errorf("opening the Sync step wrote the destination:\nbefore: %s\nafter:  %s", before, got)
	}
	if _, err := os.Stat(project + ".bak"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the preview produced a backup (%s.bak); a dry run backs up nothing", project)
	}
	// The body IS `late config sync`'s own output for the same default pair.
	verb := runConfigCommand(t, "sync")
	if verb.code != 0 {
		t.Fatalf("`late config sync` exit code = %d, want 0\n%s", verb.code, verb.combined())
	}
	if ran.body != verb.stdout+verb.stderr {
		t.Errorf("the Sync step is not the verb's own preview:\nmenu:\n%s\nverb:\n%s", ran.body, verb.combined())
	}
	// And the pending state is stated, not implied.
	if view := ran.View().Content; !strings.Contains(view, "NOTHING HAS BEEN WRITTEN") {
		t.Errorf("before `a` the footer must say the write has NOT happened:\n%s", view)
	}

	// --- (b) the seam: what the menu asked for, and what it showed back ---
	refusal := syncRefusal(env, configLayerDefaultFrom, configLayerDefaultTo, configenv.ReadOnlyMount)
	stub := stubMenuRunners(t,
		menuReply{stdout: "changes: user -> project (" + project + ")\n  theme  gruvbox  ->  gruvbox  # change\n1 change(s)\n"},
		menuReply{stderr: "Error: " + refusal, code: 1},
	)

	fresh := configMenuModel{env: env, cursor: configMenuRow(configStepSync)}
	previewed, previewCmd := sendMenuCmd(t, fresh, menuSpecial(tea.KeyEnter))
	done := sendMenu(t, previewed, runMenuCmd(t, previewCmd))

	afterA, applyCmd := sendMenuCmd(t, done, menuPress('a'))
	if applyCmd == nil {
		t.Fatal("`a` on the Sync step must re-run the same runner with --apply")
	}
	if !afterA.busy || !afterA.busyWrite {
		t.Error("`a` must mark the step busy with a WRITE in flight, so esc cannot walk away from its outcome")
	}
	if _, second := sendMenuCmd(t, afterA, menuPress('a')); second != nil {
		t.Error("a second `a` started a second write")
	}
	applied := sendMenu(t, afterA, runMenuCmd(t, applyCmd))

	if len(stub.calls) != 2 {
		t.Fatalf("the runner ran %d time(s), want 2 (preview then apply)", len(stub.calls))
	}
	previewArgs, applyArgs := strings.Join(stub.calls[0], " "), strings.Join(stub.calls[1], " ")
	if want := "--from " + configLayerDefaultFrom + " --to " + configLayerDefaultTo; previewArgs != want {
		t.Errorf("the Sync step must ask for the verb's own default pair %q, got %q", want, previewArgs)
	}
	if strings.Contains(previewArgs, "--apply") {
		t.Errorf("opening the step must not ask for a write: %q", previewArgs)
	}
	if !strings.HasSuffix(applyArgs, "--apply") {
		t.Errorf("`a` must reach the runner as --apply on the same pair, got %q", applyArgs)
	}
	// VERBATIM: the refusal is the runner's sentence, prefix and all, because its
	// whole content is the fix the user has to read.
	if !strings.Contains(applied.body, refusal) {
		t.Errorf("the sync refusal did not reach the menu verbatim:\n%s", applied.body)
	}
	if applied.exitCode != 1 {
		t.Errorf("the step must carry the runner's exit code, got %d", applied.exitCode)
	}
	if view := applied.View().Content; !strings.Contains(view, "exit 1") {
		t.Errorf("the footer must show that the run refused:\n%s", view)
	}
	if got := mustReadFile(t, project); got != before {
		t.Errorf("the destination changed even though the runner refused:\n%s", got)
	}
}

// --- N16: assess -> plan -> confirm -> apply -------------------------------
//
// Both cases use a real temp tree (planWriteFixture) rather than a stub
// destination, because the claim is about BYTES: entering the step, reading the
// log, drawing the plan and scrolling it must leave the config file exactly as it
// was, down to not creating a directory or a backup.

// openCompactionStep drives the menu from the chooser into the Compaction step
// and delivers the assessment, returning the model with the plan on screen.
func openCompactionStep(t *testing.T, env configenv.Environment) configMenuModel {
	t.Helper()
	m := configMenuModel{env: env, cursor: configMenuRow(configStepCompaction)}
	after, cmd := sendMenuCmd(t, m, menuSpecial(tea.KeyEnter))
	if cmd == nil {
		t.Fatal("enter on Compaction returned no command")
	}
	if view := after.View().Content; !strings.Contains(view, "assessing the shadow log") {
		t.Errorf("the step must say it is assessing the shadow log while it runs:\n%s", view)
	}
	return sendMenu(t, after, runMenuCmd(t, cmd))
}

// TestConfigMenuCompactionWritesNothingUntilY is N16's central promise: everything
// up to `y` is a read. The step renders the assess report and the plan, and every
// key except `y` — including `r`, which re-reads — leaves the destination file
// byte-identical and the tree otherwise untouched.
func TestConfigMenuCompactionWritesNothingUntilY(t *testing.T) {
	f := newPlanWriteFixture(t, setupApplyOriginal)
	env := f.durableHost()
	counter := stubCompactionAssess(t, setupApplyAssessment(), nil)

	ran := openCompactionStep(t, env)
	if counter.calls != 1 {
		t.Fatalf("compaction.Assess called %d time(s) for one assess, want 1", counter.calls)
	}

	// The report is the CLI's own: the assess report, then the WOULD CHANGE plan
	// block through renderSetupPlanBlock (so the plan's advisories and refusals
	// are in it too, prefixed rather than re-worded).
	body := ran.body
	for _, want := range []string{
		"COMPACTION ASSESSMENT",
		"POPULATION",
		"WOULD CHANGE",
		"changes: " + compactionChangesFromLabel + " -> " + string(configenv.LayerUser) + " (" + f.configPath + ")",
		planKeyMode,
		"13 change(s)",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the Compaction step's report is missing %q:\n%s", want, body)
		}
	}
	// The confirmation is on the screen the user reads BEFORE deciding.
	if line := footerOf(ran.View().Content); !strings.Contains(line, "[y] apply  [n] back") {
		t.Errorf("the Compaction footer must offer [y] apply  [n] back:\n%s", line)
	}

	// Every key except y. `r` re-assesses (a read), and its command is invoked
	// like the event loop would; the others are scroll and navigation.
	//
	// `?` is NOT in this list any more: it now LEAVES the step (it jumps to Help,
	// which is where the keys are defined), so pressing it here would have left
	// `r` typed on a help page instead of on the plan. It is checked separately,
	// below, for the same promise — a read that writes nothing.
	steps := []tea.KeyPressMsg{
		menuSpecial(tea.KeyDown), menuSpecial(tea.KeyUp), menuSpecial(tea.KeyPgDown),
	}
	current := ran
	for _, key := range steps {
		next, cmd := sendMenuCmd(t, current, key)
		if cmd != nil {
			t.Errorf("%q on the Compaction step started a command: %v", key.String(), cmd)
		}
		current = next
	}
	// `r` really does re-read, and really does not write.
	reloaded, reload := sendMenuCmd(t, current, menuPress('r'))
	ran = sendMenu(t, reloaded, runMenuCmd(t, reload))
	if counter.calls != 2 {
		t.Errorf("r re-assessed %d time(s), want 1 more call", counter.calls-1)
	}
	// `?` from the plan goes to Help — and, like every key here, it writes
	// nothing and starts no command (the help is the code's own key table).
	helped, helpCmd := sendMenuCmd(t, ran, menuPress('?'))
	if helpCmd != nil {
		t.Errorf("? started a command: %v", helpCmd)
	}
	if helped.step != configStepHelp {
		t.Errorf("? from the Compaction step landed on step %d, want Help", helped.step)
	}
	// `n` and `esc` leave without writing.
	if left := sendMenu(t, ran, menuPress('n')); left.step != configStepMenu {
		t.Errorf("n left step %d, want the menu", left.step)
	}
	again := openCompactionStep(t, env)
	if left := sendMenu(t, again, menuSpecial(tea.KeyEscape)); left.step != configStepMenu {
		t.Errorf("esc left step %d, want the menu", left.step)
	}

	// The whole point: not one byte, backup or directory.
	f.assertNothingTouchedDisk(t)
}

// TestConfigMenuCompactionApply is the other half of `y`: on a destination that
// CAN keep the write the file changes and the screen names the file and the
// backup; on one that cannot, the screen shows applySetupPlan's refusal and the
// file is untouched. The refusal is reached through `y`, never by the key being
// disabled — a hidden key teaches the user nothing about their mount.
func TestConfigMenuCompactionApply(t *testing.T) {
	const refusalWantsBackup = "backup:"

	t.Run("a durable destination is written and backed up", func(t *testing.T) {
		f := newPlanWriteFixture(t, setupApplyOriginal)
		env := f.durableHost()
		stubCompactionAssess(t, setupApplyAssessment(), nil)

		ran := openCompactionStep(t, env)
		after, apply := sendMenuCmd(t, ran, menuPress('y'))
		if apply == nil {
			t.Fatal("y on the Compaction step must run applySetupPlan in a command")
		}
		if !after.busy || !after.busyWrite {
			t.Error("y must mark the step busy with a WRITE in flight")
		}
		// No second write while the first is running.
		if _, second := sendMenuCmd(t, after, menuPress('y')); second != nil {
			t.Error("a second y started a second write")
		}
		// And esc cannot walk away from a write in flight: its outcome has to be
		// read, so the key is inert here even though it works for a preview.
		if escaped, cmd := sendMenuCmd(t, after, menuSpecial(tea.KeyEscape)); cmd != nil || escaped.step != configStepCompaction {
			t.Error("esc left the step while a write was in flight")
		}

		done := sendMenu(t, after, runMenuCmd(t, apply))
		content := done.View().Content

		// The file changed, and it reloads as the plan that was on screen
		// (checked through the resolver rather than against a byte pattern: the
		// writer pretty-prints, and a claim about the CONFIG is the claim here).
		now := mustReadFile(t, f.configPath)
		if now == setupApplyOriginal {
			t.Errorf("y wrote nothing; %s still holds %s", f.configPath, now)
		}
		written, _, err := readCompactionDestination(f.configPath)
		if err != nil {
			t.Fatalf("the written config does not reload: %v", err)
		}
		if resolved := resolveCompactionKnobsFrom(written); resolved.mode != appconfig.CompactionModeEnabled || resolved.threshold != 0.42 {
			t.Errorf("the destination reloads as mode %q threshold %s, want enabled at 0.42:\n%s",
				resolved.mode, planFormatFloat(resolved.threshold), now)
		}
		// The backup holds the bytes that were there before.
		backupPath := f.configPath + ".bak"
		if got := mustReadFile(t, backupPath); got != setupApplyOriginal {
			t.Errorf("the backup holds %q, want the previous file %q", got, setupApplyOriginal)
		}
		// The footer names BOTH paths, in the CLI apply runner's own words.
		for _, want := range []string{
			"wrote 13 change(s) to " + f.configPath,
			refusalWantsBackup + " " + backupPath,
			applyScopeFooter(env, f.configPath, string(configenv.LayerUser)),
		} {
			if !strings.Contains(content, want) {
				t.Errorf("the apply outcome must say %q:\n%s", want, content)
			}
		}
		if !done.outcomeShown {
			t.Error("a finished apply must wait for an acknowledgement before redrawing the menu")
		}
		// Any key goes back to the chooser — and the captured plan goes with it.
		back := sendMenu(t, done, menuPress('x'))
		if back.step != configStepMenu {
			t.Errorf("any key after the outcome should return to the menu, stayed on step %d", back.step)
		}
		if back.plan.Summary != "" || back.planCfg != nil {
			t.Error("the applied plan survived leaving the step; a stale plan is a write aimed at a moved-on config")
		}
	})

	t.Run("a read-only destination shows the refusal and writes nothing", func(t *testing.T) {
		f := newPlanWriteFixture(t, setupApplyOriginal)
		env := f.environment(configenv.ReadOnlyMount, false)
		stubCompactionAssess(t, setupApplyAssessment(), nil)

		ran := openCompactionStep(t, env)
		after, apply := sendMenuCmd(t, ran, menuPress('y'))
		if apply == nil {
			t.Fatal("the key must stay live on a destination that cannot persist, so the refusal is shown rather than hidden")
		}
		done := sendMenu(t, after, runMenuCmd(t, apply))
		content := done.View().Content

		if !strings.Contains(content, "refused:") {
			t.Errorf("a refused write must be reported as a refusal:\n%s", content)
		}
		if !strings.Contains(content, "refusing to write the compaction setup plan to the user layer") {
			t.Errorf("applySetupPlan's own refusal sentence must reach the screen verbatim:\n%s", content)
		}
		if !strings.Contains(content, "Nothing was written") {
			t.Errorf("the refusal must say nothing was written:\n%s", content)
		}
		if done.exitCode == 0 {
			t.Error("a refused apply must carry a non-zero exit code in the footer")
		}
		f.assertNothingTouchedDisk(t)
	})

	t.Run("a failed assessment says there is nothing to write, and writes nothing", func(t *testing.T) {
		f := newPlanWriteFixture(t, setupApplyOriginal)
		env := f.durableHost()
		stubCompactionAssess(t, compaction.Assessment{}, errors.New("the shadow log is unreadable"))

		ran := openCompactionStep(t, env)
		if !strings.Contains(ran.body, "the compaction assessment could not be computed") {
			t.Errorf("a failed assessment must be the report, not a blank screen:\n%s", ran.body)
		}
		if ran.exitCode == 0 {
			t.Error("a failed assessment must carry a non-zero exit code")
		}
		line := footerOf(ran.View().Content)
		if !strings.Contains(line, "no plan") {
			t.Errorf("the footer must say there is no plan rather than advertise a write:\n%s", line)
		}
		// `y` is not disabled — it runs, and applySetupPlan refuses the empty
		// plan it is handed. The user is told, not blocked silently.
		after, apply := sendMenuCmd(t, ran, menuPress('y'))
		if apply == nil {
			t.Fatal("y must still run, so the refusal is shown rather than hidden")
		}
		done := sendMenu(t, after, runMenuCmd(t, apply))
		if !strings.Contains(done.View().Content, "nothing to apply") {
			t.Errorf("an empty plan must be refused in applySetupPlan's own words:\n%s", done.View().Content)
		}
		f.assertNothingTouchedDisk(t)
	})
}

// openCompactionStepDirectly is the OTHER way into the step: `-compaction-setup`
// opens the menu AT Compaction instead of entering it from the chooser, so its
// first read has to come from Init (no keystroke starts it). It also pins the
// two things a direct open owes the user: the busy state that the enter key
// would have set, and a cursor already on the Compaction row so esc back to the
// chooser lands where they came from.
//
// `useProject` is the destination the command line selected, so a test can drive
// either layer through the exact entry point `-compaction-setup` uses.
func openCompactionStepDirectly(t *testing.T, env configenv.Environment, knobs *resolvedCompactionKnobs, useProject bool) configMenuModel {
	t.Helper()
	m := newConfigMenuModel(env, configStepCompaction, knobs, useProject)
	if m.step != configStepCompaction {
		t.Fatalf("opened at step %d, want configStepCompaction", m.step)
	}
	if m.cursor != configMenuRow(configStepCompaction) {
		t.Errorf("cursor = %d, want the Compaction row %d: esc must return the user to the step they came from", m.cursor, configMenuRow(configStepCompaction))
	}
	if !m.busy {
		t.Error("a step opened directly must be busy while its first read runs, or y could apply a plan that is still on its way")
	}
	cmd := m.Init()
	if cmd == nil {
		t.Fatal("Init returned no command: a step opened without enter would show \"nothing captured yet\" as its first screen")
	}
	return sendMenu(t, m, runMenuCmd(t, cmd))
}

// planChangeKeys is which keys a plan would write — read from the plan struct
// rather than from the rendered table, because these assertions are about WHICH
// rows exist, not about how many spaces sit between two cells.
func planChangeKeys(p setupPlan) []string {
	keys := make([]string, 0, len(p.Changes))
	for _, change := range p.Changes {
		keys = append(keys, change.Key)
	}
	return keys
}

// TestConfigMenuCompactionUsesTheKnobsItWasGiven is the seam's whole promise seen
// from inside the menu, in both states:
//
//   - handed a snapshot (what -compaction-setup passes): the step plans from it
//     VERBATIM. A `-compaction-mode enabled` run therefore sees no mode row —
//     the mode it is already running is the recommended one — and sees the two
//     advisories only that run can have: the flag override and the backend
//     failure. Both come from fields resolveCompactionKnobsFrom leaves nil, so
//     this cannot pass by re-deriving.
//   - handed nothing (what `late config` passes): the step derives the knobs
//     from the destination and invents NEITHER advisory. A chooser session that
//     printed "flag -compaction-mode was passed on the command line" would be
//     describing a command line that never existed.
func TestConfigMenuCompactionUsesTheKnobsItWasGiven(t *testing.T) {
	t.Run("handed the run's snapshot, used verbatim", func(t *testing.T) {
		f := newPlanWriteFixture(t, setupApplyOriginal) // the file says mode: shadow
		env := f.durableHost()
		stubCompactionAssess(t, setupApplyAssessment(), nil) // …which recommends: enabled

		// The snapshot main.go builds for `late -compaction-setup
		// -compaction-mode enabled` in an environment that cannot score: the
		// destination is shadow, this run is enabled, and the two fields a
		// plain menu cannot know are both set.
		knobs := shadowResolved()
		knobs.mode = appconfig.CompactionModeEnabled
		knobs.flagOverrides = []string{"compaction-mode"}
		knobs.backendErr = errors.New("no logprob server reachable at JEV_GATEWAY_URL")

		ran := openCompactionStepDirectly(t, env, &knobs, false)
		body := ran.body
		for _, want := range []string{
			"advisory: flag -compaction-mode was passed on the command line",
			"advisory: the compaction backend is unusable (no logprob server reachable at JEV_GATEWAY_URL)",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the plan printed by a run that DID pass the flag and DID fail the backend is missing %q:\n%s", want, body)
			}
		}
		// And the plan itself moved with the snapshot: resolved mode already
		// enabled means there is no mode change to write.
		keys := planChangeKeys(ran.plan)
		if slices.Contains(keys, planKeyMode) {
			t.Errorf("the plan would write %s even though the knobs it was handed already say %q: keys %v", planKeyMode, appconfig.CompactionModeEnabled, keys)
		}
		if !slices.Contains(keys, planKeyThreshold) {
			t.Errorf("the plan wrote no %s row at all, so this case proved nothing about the snapshot being used: keys %v", planKeyThreshold, keys)
		}
		f.assertNothingTouchedDisk(t)
	})

	t.Run("handed nothing, derived from the destination", func(t *testing.T) {
		f := newPlanWriteFixture(t, setupApplyOriginal)
		env := f.durableHost()
		stubCompactionAssess(t, setupApplyAssessment(), nil)

		ran := openCompactionStepDirectly(t, env, nil, false)
		body := ran.body
		for _, forbidden := range []string{
			"was passed on the command line",
			"the compaction backend is unusable",
		} {
			if strings.Contains(body, forbidden) {
				t.Errorf("a plain `late config` session invented an advisory about %q it never observed:\n%s", forbidden, body)
			}
		}
		// The derived knobs are the DESTINATION's: mode shadow resolves from the
		// file, the assessment recommends enabled, so the mode row is back — and
		// it is there because the step read this config, not a nil one.
		keys := planChangeKeys(ran.plan)
		if !slices.Contains(keys, planKeyMode) {
			t.Errorf("the derived plan has no %s row, though the destination says %q and the assessment recommends %q: keys %v",
				planKeyMode, appconfig.CompactionModeShadow, appconfig.CompactionModeEnabled, keys)
		}
		if !strings.Contains(body, "changes: "+compactionChangesFromLabel+" -> "+string(configenv.LayerUser)+" ("+f.configPath+")") {
			t.Errorf("the derived plan must still name the destination it read:\n%s", body)
		}
		f.assertNothingTouchedDisk(t)
	})
}

// TestConfigMenuCompactionWritesTheLayerItWasGiven is N17b seen from inside the
// menu: a step opened WITH the project selector plans against
// `<workspace>/.late/podman-config.json`, SAYS which layer it means before the
// user decides, and writes exactly that file — with a backup of that file's own
// previous bytes — when `y` is pressed. The second case enters the same step
// WITHOUT the selector and must still plan and write the USER layer: the fix is
// the selector being honoured, not the default moving, and a menu that wrote a
// workspace file for a user who never asked is the same bug aimed the other way.
//
// Every layer claim here is read off `compactionDestination` / the fixture rather
// than typed, and the OTHER layer is asserted untouched, because "planned against
// the project file" and "wrote the project file" are two different failures and
// only one of them shows up in the file the test happened to look at.
func TestConfigMenuCompactionWritesTheLayerItWasGiven(t *testing.T) {
	// Both layers start with real, DIFFERENT bytes: the destination's file so the
	// backup has something to hold, and the other layer's file so "the other layer
	// was not touched" is a byte comparison rather than the absence of a file that
	// was never going to exist.
	const projectBefore = `{"compaction-mode":"shadow","compaction-threshold":0.9}`

	for _, tc := range []struct {
		name       string
		useProject bool
	}{
		{"opened with the project selector plans and writes the project layer", true},
		{"opened without it plans and writes the user layer", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlanWriteFixture(t, setupApplyOriginal)
			writeConfigFile(t, f.projectPath, projectBefore)
			env := f.durableHost()
			stubCompactionAssess(t, setupApplyAssessment(), nil)

			wantLayer, wantPath := compactionDestination(env, tc.useProject)
			otherPath := f.configPath
			if !tc.useProject {
				otherPath = f.projectPath
			}

			ran := openCompactionStepDirectly(t, env, nil, tc.useProject)

			// (a) THE HEADER NAMES THE LAYER. The header is the one line that is
			// on screen before the report is read and while it scrolls, so it is
			// where "which file am I about to change?" has to be answered.
			header := strings.SplitN(ran.View().Content, "\n", 2)[0]
			if !strings.Contains(header, wantLayer+" layer") {
				t.Errorf("the Compaction step header must name the %q layer it plans against, got %q", wantLayer, header)
			}

			// (b) THE PLAN BLOCK NAMES THE DESTINATION, and only that one: the
			// table the user reads has to point at the file `y` will write.
			if !strings.Contains(ran.body, "changes: "+compactionChangesFromLabel+" -> "+wantLayer+" ("+wantPath+")") {
				t.Errorf("the plan must be printed against %s (%s):\n%s", wantLayer, wantPath, ran.body)
			}

			// (c) `y` WRITES THAT FILE, and backs up THAT file.
			after, apply := sendMenuCmd(t, ran, menuPress('y'))
			if apply == nil {
				t.Fatal("y must run applySetupPlan with the step's destination")
			}
			done := sendMenu(t, after, runMenuCmd(t, apply))
			content := done.View().Content
			if done.exitCode != 0 {
				t.Errorf("a durable destination must accept the write, exit code %d:\n%s", done.exitCode, content)
			}
			for _, want := range []string{
				fmt.Sprintf("wrote %d change(s) to %s", len(ran.plan.Changes), wantPath),
				"backup: " + wantPath + ".bak",
				applyScopeFooter(env, wantPath, wantLayer),
			} {
				if !strings.Contains(content, want) {
					t.Errorf("the apply outcome must say %q:\n%s", want, content)
				}
			}

			// The bytes: the destination reloads as the plan that was on screen, its
			// backup holds what THAT file said before, and the layer that was NOT
			// selected is byte-identical to what this test put there. Both layers
			// exist with different content, so none of these three can pass by
			// comparing a missing file against a missing file.
			written, _, err := readCompactionDestination(wantPath)
			if err != nil {
				t.Fatalf("the written destination %s does not reload: %v", wantPath, err)
			}
			if resolved := resolveCompactionKnobsFrom(written); resolved.mode != appconfig.CompactionModeEnabled || resolved.threshold != 0.42 {
				t.Errorf("%s reloads as mode %q threshold %s, want enabled at 0.42", wantPath, resolved.mode, planFormatFloat(resolved.threshold))
			}
			wantBackup := setupApplyOriginal
			otherBefore := projectBefore
			if tc.useProject {
				wantBackup, otherBefore = projectBefore, setupApplyOriginal
			}
			if got := mustReadFile(t, wantPath+".bak"); got != wantBackup {
				t.Errorf("the backup of %s holds %q, want the file's own previous bytes %q", wantPath, got, wantBackup)
			}
			if got := mustReadFile(t, otherPath); got != otherBefore {
				t.Errorf("the %s layer was changed by a write aimed at the other one: got %q, want the untouched %q", otherLayerOf(wantLayer), got, otherBefore)
			}
		})
	}
}

// otherLayerOf is the layer a write did NOT target, for the message above.
func otherLayerOf(layer string) string {
	if layer == string(configenv.LayerProject) {
		return string(configenv.LayerUser)
	}
	return string(configenv.LayerProject)
}

// TestConfigMenuPlainEntryPassesNoKnobs pins the wiring the test above cannot
// reach from inside: `late config` with no verb — the only invocation of
// runConfigMenu besides the -compaction-setup launcher — opens the CHOOSER with
// nil knobs AND no destination selector. It reads config_cmd.go's one call the way
// compaction_cli_test.go reads main.go's dispatch, because "a plain menu session
// invents no flag override and selects no layer" is a fact about what that call
// site passes. `late config` has no -compaction-setup-project-config of its own
// (that flag belongs to the main command), so a `true` here would have the
// chooser plan and write the workspace file of a user who never asked for it.
func TestConfigMenuPlainEntryPassesNoKnobs(t *testing.T) {
	raw, err := os.ReadFile("config_cmd.go")
	if err != nil {
		t.Fatalf("read config_cmd.go: %v", err)
	}
	src := string(raw)
	if n := strings.Count(src, "runConfigMenu("); n != 1 {
		t.Fatalf("config_cmd.go must call runConfigMenu exactly once (found %d)", n)
	}
	if n := strings.Count(src, "runConfigMenu(out, errOut, configenv.Detect(), configStepMenu, nil, false)"); n != 1 {
		t.Errorf("config_cmd.go must open the chooser with nil knobs and useProject=false — runConfigMenu(out, errOut, …, configStepMenu, nil, false) — so a plain session derives its own knobs and keeps the user layer (found %d)", n)
	}
}

// TestResolveCompactionKnobsFromMatchesMain is the drift guard that justifies
// step 1. The menu plans from a code path where no compaction flag was ever
// parsed, so it builds its knobs with resolveCompactionKnobsFrom; main.go builds
// the same struct for the same config and puts only the flag- and environment-
// derived facts on top. Both halves are pinned: the values (the helper must call
// the resolvers, never re-type a default) and the shape of main's block (only
// four fields may be assigned over it).
func TestResolveCompactionKnobsFromMatchesMain(t *testing.T) {
	_, loadedPath := configSandbox(t)
	// Every knob is set to something OTHER than its default, so a helper that
	// re-typed a default instead of calling the resolver cannot pass.
	// compaction-quarantine-rejected is set EXPLICITLY (to false, which no
	// default spells — unset is nil and the pipeline reads that as true): a
	// fixture that left it unset would compare nil against nil and prove nothing
	// about the field being populated at all. The same reasoning puts
	// compaction-protected-roles in the fixture.
	writeConfigFile(t, loadedPath, `{
		"compaction-mode": "enabled",
		"compaction-threshold": 0.21,
		"compaction-thresholds": {"tool:read": 0.11},
		"compaction-gate-on": "keep",
		"compaction-max-elide-percent": 55,
		"compaction-protected-floor": 7,
		"compaction-injection-threshold-percent": 66,
		"compaction-retrieval": true,
		"compaction-profile": true,
		"compaction-quarantine-rejected": false,
		"compaction-protected-roles": ["change_site", "evidence"],
		"compaction-backend": "offline"
	}`)

	cfg, _, err := readCompactionDestination(loadedPath)
	if err != nil {
		t.Fatalf("readCompactionDestination(%s): %v", loadedPath, err)
	}
	got := resolveCompactionKnobsFrom(cfg)

	mode, _ := appconfig.ResolveCompactionMode(cfg)
	backend, _ := appconfig.ResolveCompactionBackend(cfg)
	gateOn, _ := appconfig.ResolveCompactionGateOn(cfg)
	threshold, _ := appconfig.ResolveCompactionScoreThreshold(cfg, 0)
	thresholds, _ := appconfig.ResolveCompactionThresholds(cfg)
	maxElide, _ := appconfig.ResolveCompactionMaxElidePercent(cfg)
	protectedFloor, _ := appconfig.ResolveCompactionProtectedFloor(cfg)
	injection, _ := appconfig.ResolveCompactionInjectionThresholdPercent(cfg)
	retrieval, _ := appconfig.ResolveCompactionRetrieval(cfg)
	profile, _ := appconfig.ResolveCompactionProfile(cfg)
	// The two the gate builder needs and the struct used not to carry: one is
	// resolved inline by main.go at its gate-assembly site, the other was left
	// out of the snapshot on planner grounds that do not apply to a runtime
	// carrier. Both are compared here anyway, because a shared gate builder that
	// dropped one would be a drift this test exists to catch.
	quarantineRejected := appconfig.ResolveCompactionQuarantineRejected(cfg)
	protectedRoles, _ := appconfig.ResolveCompactionProtectedRoles(cfg)

	for _, tc := range []struct {
		field string
		got   any
		want  any
	}{
		{"mode", got.mode, mode},
		{"backend", got.backend, backend},
		{"gateOn", got.gateOn, gateOn},
		{"threshold", got.threshold, threshold},
		{"thresholds", got.thresholds, thresholds},
		{"maxElide", got.maxElide, maxElide},
		{"protectedFloor", got.protectedFloor, protectedFloor},
		{"injectionPercent", got.injectionPercent, injection},
		{"retrieval", got.retrieval, retrieval},
		{"profile", got.profile, profile},
		{"quarantineRejected", got.quarantineRejected, quarantineRejected},
		{"protectedRoles", got.protectedRoles, protectedRoles},
	} {
		if !reflect.DeepEqual(tc.got, tc.want) {
			t.Errorf("resolveCompactionKnobsFrom's %s = %#v, but %s says %#v", tc.field, tc.got, "appconfig.Resolve*", tc.want)
		}
	}
	// Non-vacuity: the fixture really moved these knobs off their defaults.
	if got.mode != appconfig.CompactionModeEnabled || got.threshold != 0.21 || got.maxElide != 55 ||
		got.protectedFloor != 7 || got.injectionPercent != 66 || !got.retrieval || !got.profile ||
		got.backend != appconfig.CompactionBackendOffline || got.gateOn != "keep" || got.thresholds["tool:read"] != 0.11 ||
		got.quarantineRejected == nil || *got.quarantineRejected != false ||
		!reflect.DeepEqual(got.protectedRoles, []string{"change_site", "evidence"}) {
		t.Errorf("the fixture did not resolve to the settings it declares: %+v", got)
	}
	// The two fields the menu leaves alone are the two it cannot know: it parsed
	// no flags and asks no backend question. main.go fills both in.
	if got.flagOverrides != nil {
		t.Errorf("flagOverrides = %#v; a run that resolved no flags must report none", got.flagOverrides)
	}
	if got.backendErr != nil {
		t.Errorf("backendErr = %v; the resolver reads no environment", got.backendErr)
	}

	// --- the shape of main.go's block --------------------------------------
	//
	// main() never runs under `go test`, so the only way to catch a future edit
	// hand-resolving a fifth knob in main (and re-opening the drift this helper
	// closed) is to read the source, the way TestCompactionSetupDispatchOrderIn-
	// Main reads the block's position.
	src := mustReadFile(t, "main.go")
	start := strings.Index(src, "setupResolved := resolveCompactionKnobsFrom(")
	if start < 0 {
		t.Fatal("main.go must build its snapshot with resolveCompactionKnobsFrom(appConfig): the menu builds the same struct, and two lists of resolvers is what that prevents")
	}
	call := strings.Index(src[start:], "os.Exit(runCompactionSetupCLI(")
	if call < 0 {
		t.Fatal("could not find the dispatch call after the snapshot")
	}
	block := src[start : start+call]

	var assigned []string
	for _, line := range strings.Split(block, "\n") {
		line = strings.TrimSpace(line)
		const prefix = "setupResolved."
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		field := strings.TrimSpace(strings.SplitN(strings.TrimPrefix(line, prefix), "=", 2)[0])
		if field == "" {
			continue
		}
		assigned = append(assigned, field)
		if strings.Contains(line, "appconfig.Resolve") {
			t.Errorf("main.go re-resolves %s inside the dispatch block: the snapshot is the invariant\n%s", field, line)
		}
	}
	sort.Strings(assigned)
	want := []string{"backendErr", "flagOverrides", "mode", "threshold"}
	if !reflect.DeepEqual(assigned, want) {
		t.Errorf("main.go may only put the flag- and environment-derived fields on top of the shared snapshot (%s); it assigns %v", want, assigned)
	}
	if strings.Contains(src, "setupResolved := resolvedCompactionKnobs{") {
		t.Error("main.go hand-builds resolvedCompactionKnobs again; that is the second copy of the resolver list this test exists to stop")
	}
}

// --- T4: the Help step, the `d` raw-JSON view, and "not used here" ----------

// helpSplit cuts a rendered Help screen into the per-screen key list and the
// write-policy block. They make different claims and must not be read as one
// blob: the key list describes ONLY the screen the user pressed `?` on, while the
// policy block names both write keys from whatever screen the help was opened
// from. Left joined, a policy sentence could satisfy an assertion about a key.
func helpSplit(t *testing.T, screen string) (keys, policy string) {
	t.Helper()
	i := strings.Index(screen, configMenuWritesHeader)
	if i < 0 {
		t.Fatalf("the Help screen states no write policy at all:\n%s", screen)
	}
	// collapsed() because the key column is padded: the claim is about the words,
	// not about how many spaces sit between them.
	return collapsed(screen[:i]), collapsed(screen[i:])
}

// TestConfigMenuHelpStepIsTheOnlyHelpText pins the Help step: it is a real,
// selectable row at the end of the table; `?` ENTERS it from the chooser and from
// inside any other step; its content is the keys of the screen the user was on
// plus both write keys; and the inline toggle it replaced is gone.
func TestConfigMenuHelpStepIsTheOnlyHelpText(t *testing.T) {
	configSandbox(t)
	env := configenv.Detect()

	// --- Help is a row, and the last one of the table ----------------------
	row := configMenuRow(configStepHelp)
	if row < 0 {
		t.Fatal("Help is not in configMenuSteps; `?` must land on a real, selectable step")
	}
	if row != len(configMenuSteps)-1 {
		t.Errorf("Help is row %d of %d; the plan puts it at the end of the menu", row, len(configMenuSteps))
	}
	entry, _ := configMenuEntryFor(configStepHelp)
	if !entry.available {
		t.Errorf("the Help row is marked %q, so the cursor can never rest on it", configMenuNotAvailable)
	}
	menuScreen := configMenuModel{env: env}.View().Content
	if !strings.Contains(menuScreen, entry.title) {
		t.Errorf("the menu does not list the Help row:\n%s", menuScreen)
	}
	if opened := sendMenu(t, configMenuModel{env: env, cursor: row}, menuSpecial(tea.KeyEnter)); opened.step != configStepHelp {
		t.Errorf("enter on the Help row opened step %d, want Help", opened.step)
	}

	// --- `?` enters Help from the chooser and from inside every step -------
	for _, step := range []configMenuStep{
		configStepMenu, configStepOverview, configStepKeys,
		configStepDiff, configStepSync, configStepCompaction, configStepPreflight, configStepRaw,
	} {
		after, cmd := sendMenuCmd(t, configMenuModel{env: env, step: step}, menuPress('?'))
		if cmd != nil {
			t.Errorf("? from step %d started a command; the help is the code's own key table and reads nothing", step)
		}
		if after.step != configStepHelp {
			t.Fatalf("? from step %d landed on step %d, want the Help step", step, after.step)
		}
		keys, policy := helpSplit(t, after.View().Content)

		// Contextual: it names the screen it is describing, and that screen is
		// the one the user left.
		name := configMenuScreenName(step)
		if !strings.Contains(keys, "keys on "+name) {
			t.Errorf("? from %s did not describe %s:\n%s", name, name, after.View().Content)
		}
		// Both write keys are named from EVERY screen: "what can write a file?"
		// is the question the help exists to answer without walking the steps.
		for _, want := range []string{
			"a on the Sync step", "y on the Compaction step",
			"show the plan first", "can refuse",
		} {
			if !strings.Contains(policy, want) {
				t.Errorf("help opened from %s does not say %q:\n%s", name, want, policy)
			}
		}
	}

	// --- the per-screen list is that screen's keys, and only those ---------
	for _, tc := range []struct {
		step configMenuStep
		want []string
		deny []string
	}{
		{configStepDiff, []string{"r re-run `late config diff`", "scroll the report"}, []string{"APPLY"}},
		{configStepSync, []string{"a APPLY the sync preview", "re-run the preview"}, nil},
		// The preflight key is documented where it is pressable: the plan whose
		// backend advisory says "run -check-compaction to vet it" now names the key
		// that answers it, and the Preflight's own screen names no write key.
		{configStepCompaction, []string{"y APPLY the plan on screen", "n back out without writing", "p run the compaction preflight", "REAL requests"}, nil},
		{configStepPreflight, []string{"r run the preflight again", "scroll the report"}, []string{"APPLY"}},
		{configStepRaw, []string{"d read the destination file again", "scroll the JSON"}, []string{"APPLY"}},
		// The negative half, and the reason the change was worth making: the
		// Overview has no write key, and the old always-the-same help line said
		// otherwise.
		{configStepOverview, []string{"nothing to run or scroll"}, []string{"APPLY", "r re-run"}},
	} {
		after := sendMenu(t, configMenuModel{env: env, step: tc.step}, menuPress('?'))
		keys, _ := helpSplit(t, after.View().Content)
		for _, want := range tc.want {
			if !strings.Contains(keys, want) {
				t.Errorf("help for step %d is missing %q:\n%s", tc.step, want, keys)
			}
		}
		for _, deny := range tc.deny {
			if strings.Contains(keys, deny) {
				t.Errorf("help for step %d describes %q, which is not a key of that screen:\n%s", tc.step, deny, keys)
			}
		}
	}

	// The write policy, for the Preflight specifically. Adding a step that talks to
	// the network is exactly the change that could have made "exactly two keys ever
	// write" false, so the sentence has to name the new key as a non-writer AND
	// state the cost the read-only sentence would otherwise hide.
	preflightPolicy := sendMenu(t, configMenuModel{env: env, step: configStepPreflight}, menuPress('?'))
	_, policy := helpSplit(t, preflightPolicy.View().Content)
	for _, want := range []string{"not p", "REAL requests", "the timeout is what stops it"} {
		if !strings.Contains(policy, want) {
			t.Errorf("the write policy opened from the Preflight does not say %q:\n%s", want, policy)
		}
	}

	// --- THE OLD INLINE TOGGLE IS GONE -------------------------------------
	// Asserted, not merely absent, and this is why the test changed rather than
	// the assertion: `?` used to flip a showHelp flag that appended the constant
	// configMenuHelp under whatever screen was open. One frozen text for every
	// screen was the wrong shape — it listed `a` and `y` over the Overview, where
	// neither is a key, and never mentioned the keys the Overview does have — and
	// two places defining keys is two places that can drift. There is now ONE help
	// text, on a screen. Pinned structurally three ways: no other screen renders
	// it, `?` moves instead of flipping, and `?` cannot hide it.
	for _, step := range []configMenuStep{
		configStepMenu, configStepOverview, configStepKeys,
		configStepDiff, configStepSync, configStepCompaction, configStepPreflight, configStepRaw,
	} {
		if screen := (configMenuModel{env: env, step: step, helpAbout: step}).View().Content; strings.Contains(screen, configMenuWritesHeader) {
			t.Errorf("step %d still appends a help block of its own; the help is a step now:\n%s", step, screen)
		}
	}
	onHelp := sendMenu(t, sendMenu(t, configMenuModel{env: env, step: configStepDiff}, menuPress('?')), menuPress('?'))
	if onHelp.step != configStepHelp {
		t.Errorf("a second ? left the Help step for step %d; there is no second help text to swap in", onHelp.step)
	}
	if !strings.Contains(onHelp.View().Content, configMenuWriteKeys) {
		t.Errorf("a second ? HID the help — the toggle behaviour is supposed to be gone:\n%s", onHelp.View().Content)
	}
	// One text means one definition: the policy appears exactly once on the screen.
	if n := strings.Count(onHelp.View().Content, configMenuWriteKeys); n != 1 {
		t.Errorf("the write policy appears %d time(s) on one Help screen; there must be exactly one definition", n)
	}
	// And it is still about the screen the user came from, not about itself.
	if keys, _ := helpSplit(t, onHelp.View().Content); !strings.Contains(keys, "keys on Diff") {
		t.Errorf("a second ? stopped describing the screen `?` was pressed on:\n%s", onHelp.View().Content)
	}
	// esc leaves Help the way it leaves every step: to the chooser, not out.
	if back := sendMenu(t, onHelp, menuSpecial(tea.KeyEscape)); back.step != configStepMenu {
		t.Errorf("esc from Help left step %d, want the chooser", back.step)
	}
}

// readDestinationWithD drives the menu's `d` key the way Bubble Tea does: take the
// command it hands back, INVOKE it, feed its message in. The invocation is the
// premise — the file read has to live in that command — and the checks on the way
// prove Update and View read nothing: while the command is in flight the screen
// shows the wait line and none of the file.
func readDestinationWithD(t *testing.T, env configenv.Environment, useProject bool) configMenuModel {
	t.Helper()

	after, cmd := sendMenuCmd(t, configMenuModel{env: env, useProject: useProject}, menuPress('d'))
	if cmd == nil {
		t.Fatal("`d` returned no command: the destination must be read in a tea.Cmd, never in Update or View")
	}
	if !after.busy {
		t.Error("`d` must mark the model busy while it reads, or another key could start a second read")
	}
	if after.busyWrite {
		t.Error("`d` must not mark its read a WRITE — esc stays usable while only looking at a file")
	}
	if view := after.View().Content; strings.Contains(view, "compaction-mode") || strings.Contains(view, "api_key") {
		t.Errorf("`d` rendered the destination before its command ran, so View read the file:\n%s", view)
	}
	return sendMenu(t, after, runMenuCmd(t, cmd))
}

// TestConfigMenuRawJSONViewMasksAndWritesNothing is the `d` screen's whole
// bargain: it shows the file a compaction plan would write, with every
// credential-shaped value redacted by the SAME masking `late config show` and
// `late config diff` use, and it changes nothing on the way through. The planted
// secrets are checked twice — absent, and replaced by exactly what the shared
// masking function renders — because "redacted" and "redacted the way the other
// surfaces redact it" are different claims, and only the second one means a
// credential cannot be readable on one screen and masked on another.
func TestConfigMenuRawJSONViewMasksAndWritesNothing(t *testing.T) {
	const plantedKey = "sk-plantedsupersecretvalue"
	const plantedNested = "nested-model-entry-secret"
	const userFixture = `{"compaction-mode":"enabled","compaction-threshold":0.2,` +
		`"openai_api_key":"` + plantedKey + `",` +
		`"models":[{"name":"m-1","key":"` + plantedNested + `"}]}`

	t.Run("the user layer is the destination of a plain run", func(t *testing.T) {
		f := newPlanWriteFixture(t, userFixture)
		env := f.durableHost()

		done := readDestinationWithD(t, env, false)
		if done.step != configStepRaw {
			t.Errorf("`d` left the model on step %d, want the raw-JSON screen", done.step)
		}
		body := done.body // the whole captured report, not the clipped window

		// The notice: redacted here, and unchanged on disk.
		if !strings.Contains(body, configMenuRawNotice) {
			t.Errorf("the raw view must print the redaction notice verbatim:\n%s", body)
		}
		for _, want := range []string{"CREDENTIALS REDACTED", "changed nothing on disk"} {
			if !strings.Contains(body, want) {
				t.Errorf("the raw view must say %q:\n%s", want, body)
			}
		}

		// Which file this is, named with the pair the RUNNERS resolve.
		layer, dest := compactionDestination(env, false)
		if dest != f.configPath {
			t.Fatalf("compactionDestination(env, false) = %q, want the user layer file %q", dest, f.configPath)
		}
		if !strings.Contains(body, dest) || !strings.Contains(body, layer) {
			t.Errorf("the raw view must name the destination %s (%s layer):\n%s", dest, layer, body)
		}

		// The planted credentials are nowhere on screen, in either shape: the
		// top-level key and the secret nested inside models[].
		for _, secret := range []string{plantedKey, plantedNested} {
			if strings.Contains(body, secret) {
				t.Errorf("the raw view printed a credential in the clear (%q):\n%s", secret, body)
			}
		}
		// What replaced them is configMaskedValue's own output — the function
		// `late config show` and `late config diff` render through — compared to
		// THAT rather than to a re-typed pattern, so this test fails the moment
		// the view grows its own masking.
		for _, want := range []string{
			`"openai_api_key": "` + configMaskedValue("openai_api_key", json.RawMessage(strconv.Quote(plantedKey))) + `"`,
			`"key": "` + configMaskedValue("key", json.RawMessage(strconv.Quote(plantedNested))) + `"`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the raw view does not mask the way show/diff mask, want %q:\n%s", want, body)
			}
		}

		// A non-secret key still shows its value: this is a redaction of
		// credentials, not a blanking of the file.
		for _, want := range []string{`"compaction-mode": "enabled"`, `"compaction-threshold": 0.2`, `"name": "m-1"`} {
			if !strings.Contains(body, want) {
				t.Errorf("the raw view lost a non-secret value (%s):\n%s", want, body)
			}
		}

		// The header names the layer, so a clipped, scrolled view still says
		// which file is on screen.
		if header := strings.SplitN(done.View().Content, "\n", 2)[0]; !strings.Contains(header, configMenuRawTitle) || !strings.Contains(header, layer) {
			t.Errorf("the raw view's header must name %s and the %s layer, got: %s", configMenuRawTitle, layer, header)
		}

		// And the bargain that makes viewing a credential store acceptable: the
		// file is byte-identical, and nothing anywhere under the root appeared.
		if got := mustReadFile(t, f.configPath); got != userFixture {
			t.Errorf("`d` modified the destination file:\nbefore: %s\nafter:  %s", userFixture, got)
		}
		f.assertNothingTouchedDisk(t)
	})

	t.Run("the project selector points the view at the project file", func(t *testing.T) {
		f := newPlanWriteFixture(t, userFixture)
		const projectFixture = `{"project-marker":"seen","anthropic_api_key":"` + plantedKey + `"}`
		writeConfigFile(t, f.projectPath, projectFixture)
		baseline := planTreePaths(t, f.root)

		env := f.durableHost()
		// The same resolution the assess/apply runners use, asserted before the
		// view is opened: this is the file the screen must show.
		layer, dest := compactionDestination(env, true)
		if dest != f.projectPath {
			t.Fatalf("the project destination is %q, want %q", dest, f.projectPath)
		}

		done := readDestinationWithD(t, env, true)
		body := done.body
		if !strings.Contains(body, dest) || !strings.Contains(body, layer) {
			t.Errorf("the view must name the project destination (%s layer, %s):\n%s", layer, dest, body)
		}
		if !strings.Contains(body, "project-marker") {
			t.Errorf("the view showed the user layer while the run selected the project layer:\n%s", body)
		}
		if strings.Contains(body, "compaction-mode") {
			t.Errorf("the view mixed the user layer into a project-layer destination:\n%s", body)
		}
		if strings.Contains(body, plantedKey) {
			t.Errorf("the project view printed the credential in the clear:\n%s", body)
		}
		if !strings.Contains(body, `"anthropic_api_key": "`+configMaskSecret(plantedKey)+`"`) {
			t.Errorf("the project view does not mask like show/diff:\n%s", body)
		}

		if got := mustReadFile(t, f.projectPath); got != projectFixture {
			t.Errorf("`d` modified the project destination:\nbefore: %s\nafter:  %s", projectFixture, got)
		}
		if got := mustReadFile(t, f.configPath); got != userFixture {
			t.Errorf("`d` touched the user layer while showing the project layer:\nbefore: %s\nafter:  %s", userFixture, got)
		}
		missing, added := pathDiff(baseline, planTreePaths(t, f.root))
		for _, path := range missing {
			t.Errorf("`d` deleted %s", path)
		}
		for _, path := range added {
			t.Errorf("`d` created %s", path)
		}
	})
}

// TestConfigMenuRawJSONWithNoDestinationSaysWhatItLookedFor covers the two states
// in which there is no JSON to show. Neither may panic (a panic inside View takes
// the terminal down with the report), both must name the path they tried, and
// neither may leave a file behind — the by-hand read exists precisely so that
// looking at a config cannot materialise one.
func TestConfigMenuRawJSONWithNoDestinationSaysWhatItLookedFor(t *testing.T) {
	t.Run("the user layer file is absent", func(t *testing.T) {
		f := newPlanWriteFixture(t, "") // a fresh install: no config.json anywhere
		env := f.durableHost()

		done := readDestinationWithD(t, env, false)
		if !strings.Contains(done.body, f.configPath) {
			t.Errorf("the screen must name the path it looked for (%s):\n%s", f.configPath, done.body)
		}
		if !strings.Contains(done.body, "does not exist") {
			t.Errorf("the screen must say the destination does not exist:\n%s", done.body)
		}
		// A missing destination is the normal state of a fresh install, so it is
		// an answer (0) and not a refusal (1): the footer must not read like the
		// view failed.
		if done.exitCode != 0 {
			t.Errorf("a missing destination reported exit %d, want 0\n%s", done.exitCode, done.body)
		}
		// It renders, which is the "does not panic" half.
		if view := done.View().Content; !strings.Contains(view, "late config") {
			t.Errorf("the empty-destination screen rendered no header:\n%s", view)
		}
		f.assertNothingTouchedDisk(t)
	})

	t.Run("the selected project file is absent", func(t *testing.T) {
		f := newPlanWriteFixture(t, `{"compaction-mode":"enabled"}`)
		env := f.durableHost()

		done := readDestinationWithD(t, env, true)
		if !strings.Contains(done.body, f.projectPath) {
			t.Errorf("the screen must name the project path it looked for (%s):\n%s", f.projectPath, done.body)
		}
		// Looking for the project file must not create the .late directory.
		f.assertNothingTouchedDisk(t)
	})

	t.Run("an Environment that resolved no path at all", func(t *testing.T) {
		done := readDestinationWithD(t, configenv.Environment{}, false)
		if !strings.Contains(done.body, "no destination file") {
			t.Errorf("with no path to look for the screen must say so:\n%s", done.body)
		}
		if view := done.View().Content; !strings.Contains(view, "late config") {
			t.Errorf("the no-path screen rendered no header:\n%s", view)
		}
	})
}

// TestConfigMenuOverviewNamesShadowedLayers is the Overview's "not used here"
// block: when a project file shadows the user file, the Overview has to name the
// layer that exists but is NOT in force and say plainly that editing it does
// nothing for this run. The layer table above the block already carries the flags
// ("present  shadowed by project"); reading flags is not the same as being told.
// The wording is configenv's own (LayerInfo.Explain) and appears exactly once.
func TestConfigMenuOverviewNamesShadowedLayers(t *testing.T) {
	const userPath = "/home/dev/.config/late/config.json"
	const projectPath = "/work/app/.late/podman-config.json"
	const userExplain = "the file late loads directly, but a late-podman run in this workspace stages " +
		projectPath + " as its config.json, so it does not supply this run"
	const projectExplain = "late-podman stages this file as the container's config.json, so it replaces the user config for every run in this workspace"

	shadowing := func() []configenv.LayerInfo {
		return []configenv.LayerInfo{
			{Layer: configenv.LayerUser, Path: userPath, Exists: true, InForce: false, ShadowedBy: configenv.LayerProject, Writable: true, Explain: userExplain},
			{Layer: configenv.LayerProject, Path: projectPath, Exists: true, InForce: true, Writable: true, Explain: projectExplain},
		}
	}
	env := configenv.Environment{
		ConfigDir: filepath.Dir(userPath), LoadedPath: userPath,
		Durability: configenv.DurableHome, Writable: true,
		ProjectPath: projectPath, ProjectExists: true, ProjectShadowing: true,
		Layers: shadowing(),
	}

	overview := configMenuModel{env: env, step: configStepOverview}.View().Content

	// The block is there, and it says the plain thing.
	if !strings.Contains(overview, configMenuUnusedLayersHeader) {
		t.Errorf("the Overview has no \"not used here\" block:\n%s", overview)
	}
	for _, want := range []string{"not used here", "do NOT supply this run's settings", "editing them does nothing for this run"} {
		if !strings.Contains(overview, want) {
			t.Errorf("the Overview must state %q:\n%s", want, overview)
		}
	}

	// The SHADOWED layer is named, with its path, in the block — and it is the
	// shared helper's own line, so the Overview renders the one definition of a
	// "not used here" row rather than restating it inline.
	userLayer, ok := env.Layer(configenv.LayerUser)
	if !ok {
		t.Fatal("the hand-built Environment has no user layer")
	}
	if line := configMenuUnusedLayerLine(userLayer); !strings.Contains(overview, line) {
		t.Errorf("the Overview does not print the shared row for the shadowed layer (%s):\n%s", line, overview)
	}
	// configenv's sentence, not a new one written for this screen.
	if !strings.Contains(overview, userExplain) {
		t.Errorf("the block must quote LayerInfo.Explain rather than re-word it:\n%s", overview)
	}
	// …exactly once: the same sentence printed twice in one report is two
	// sentences that can disagree.
	if n := strings.Count(overview, userExplain); n != 1 {
		t.Errorf("the shadowing sentence appears %d time(s) in one Overview; it belongs to the block only", n)
	}
	if n := strings.Count(overview, configMenuUnusedLayersHeader); n != 1 {
		t.Errorf("the block header appears %d time(s) in one Overview", n)
	}

	// The layer that IS in force is not in the block, and the block holds exactly
	// the one row — including when a container layer shares the user layer's path
	// (its own story is the durability line, and printing one path twice reads as
	// two files).
	withContainer := env
	withContainer.Durability = configenv.EphemeralCopy
	withContainer.InContainer = true
	withContainer.Layers = append(shadowing(), configenv.LayerInfo{
		Layer: configenv.LayerContainer, Path: userPath, Exists: true, InForce: false, Writable: true,
		Explain: "the config in this container is a copy that late-podman re-stages on every run and --rm discards; a write here is lost",
	})
	block := strings.SplitN(configMenuModel{env: withContainer, step: configStepOverview}.View().Content, configMenuUnusedLayersHeader, 2)[1]
	rows := []string{}
	for _, line := range strings.Split(block, "\n") {
		if strings.TrimSpace(line) != "" {
			rows = append(rows, line)
		}
	}
	if len(rows) != 1 {
		t.Errorf("the block must hold exactly the layers that exist but are not in force, got %d row(s):\n%s", len(rows), strings.Join(rows, "\n"))
	}
	if len(rows) == 1 && rows[0] != configMenuUnusedLayerLine(userLayer) {
		t.Errorf("the block row is not the shared helper's line for the user layer:\n got: %s\nwant: %s", rows[0], configMenuUnusedLayerLine(userLayer))
	}
	if strings.Contains(block, configMenuUnusedLayerLine(configenv.LayerInfo{Layer: configenv.LayerContainer, Path: userPath, Exists: true})) {
		t.Errorf("the container layer is listed as a file to leave alone; inside a run it is the user layer's own path:\n%s", block)
	}

	// And when nothing is shadowed the block says so instead of going quiet, so
	// "no rows" cannot be mistaken for "the screen forgot to answer".
	inForce := configenv.Environment{
		ConfigDir: filepath.Dir(userPath), LoadedPath: userPath,
		Durability: configenv.DurableHome, Writable: true, ProjectPath: projectPath,
		Layers: []configenv.LayerInfo{
			{Layer: configenv.LayerUser, Path: userPath, Exists: true, InForce: true, Writable: true, Explain: "the file late loads directly; it is user-scoped and applies to every project"},
			{Layer: configenv.LayerProject, Path: projectPath, Exists: false, Writable: true},
		},
	}
	plain := configMenuModel{env: inForce, step: configStepOverview}.View().Content
	if !strings.Contains(plain, configMenuUnusedLayersNone) {
		t.Errorf("with nothing shadowed the Overview must say none, in the shared words:\n%s", plain)
	}
}

// --- T5: the Preflight step (the preflight -check-compaction runs, in the menu)

// preflightReply is one stubbed preflight: the report the seam hands back, and the
// verdict that goes with it. The two are separate because the report's own
// "result:" line is prose while the verdict is what the footer's "exit N" comes
// from — pinning both is the only way to notice a step that printed a FAIL and
// reported success.
type preflightReply struct {
	report string
	ok     bool
}

// preflightStub stands in for main.go's compactionPreflight seam, and records what
// it was asked: how many runs, against which scorer, at which model pin, under
// which bound.
//
// Like the diff/sync runner stub it exists for two reasons. The obvious one is that
// the alternative is sending real requests at whatever backend the test machine's
// environment happens to resolve — which the suite must never do, and must never
// depend on either. The one that matters is that "the step prints the preflight's
// OWN bytes, verbatim" can only be proved against bytes this test wrote: against a
// real report, a paraphrase passes just as well.
type preflightStub struct {
	replies  []preflightReply
	calls    int
	offline  []bool
	models   []string
	timeouts []time.Duration
	reports  []string
}

func (s *preflightStub) run(offline bool, model string, timeout time.Duration) (string, bool) {
	s.calls++
	s.offline = append(s.offline, offline)
	s.models = append(s.models, model)
	s.timeouts = append(s.timeouts, timeout)
	if len(s.replies) == 0 {
		// Forward: the real report function, ONE run, so a caller can compare what a
		// surface printed against what that call returned (the stage latencies in a
		// real report are not reproducible across two runs, so a test that wants
		// byte equality has to be looking at one).
		report, ok := compactionPreflightReport(offline, model, timeout)
		s.reports = append(s.reports, report)
		return report, ok
	}
	reply := s.replies[min(s.calls-1, len(s.replies)-1)]
	s.reports = append(s.reports, reply.report)
	return reply.report, reply.ok
}

// stubCompactionPreflight pins the ONE preflight seam for one test and restores it
// afterwards, so a leaked stub cannot make a later case pass by printing a report
// no backend ever sent. With no replies it forwards to the real
// compactionPreflightReport, which is how a test asserts a surface prints exactly
// what that function returned without a key or a network (the offline scripted
// scorer needs neither).
func stubCompactionPreflight(t *testing.T, replies ...preflightReply) *preflightStub {
	t.Helper()
	stub := &preflightStub{replies: replies}
	original := compactionPreflight
	compactionPreflight = stub.run
	t.Cleanup(func() { compactionPreflight = original })
	return stub
}

// failPreflightReport is a failing preflight rendered by the SAME renderer the flag
// prints, so the stage names, the verdict line and the cost line are the
// preflight's own wording rather than wording this test would like.
func failPreflightReport() string {
	return compaction.FormatCheckReport([]compaction.CheckResult{
		{Stage: compaction.CheckStageBackend, OK: true, Detail: `backend "gateway" url http://127.0.0.1:4317/v1 model "scorer" (api key: env GATEWAY_KEY)`},
		{Stage: compaction.CheckStageQuestions, OK: false, Latency: 2 * time.Second, Detail: "unreachable or erroring backend: dial tcp 127.0.0.1:4317: connect: connection refused"},
	}, false)
}

// openPreflightStep drives the menu to a finished Preflight report: enter on the
// row, INVOKE the command the row handed back, deliver its message. The invocation
// is the premise — the requests have to be sent from inside that Cmd.
func openPreflightStep(t *testing.T, env configenv.Environment) configMenuModel {
	t.Helper()
	after, cmd := sendMenuCmd(t, configMenuModel{env: env, cursor: configMenuRow(configStepPreflight)}, menuSpecial(tea.KeyEnter))
	if cmd == nil {
		t.Fatal("enter on Preflight returned no command: the preflight must run in a tea.Cmd, never in Update or View")
	}
	if !after.busy {
		t.Error("enter on Preflight did not mark the model busy, so a second key could start a second run of real requests")
	}
	if after.busyWrite {
		t.Error("the preflight must not be marked a WRITE: it sends requests and writes nothing, so esc has to stay usable while it runs")
	}
	return sendMenu(t, after, runMenuCmd(t, cmd))
}

// TestConfigMenuPreflightRowRunsUnderTheBusyGuard is the row's contract: it is a
// row at all, it warns before the user chooses it, it runs the report in a Cmd
// rather than in Update, and — because this is the one step that spends something
// — a second `r` while the first is in flight must not start a second run.
func TestConfigMenuPreflightRowRunsUnderTheBusyGuard(t *testing.T) {
	configSandbox(t)
	env := configenv.Detect()
	stub := stubCompactionPreflight(t, preflightReply{report: "late compaction preflight\nresult: PASS (4/4 stages ok)\n", ok: true})

	row := configMenuRow(configStepPreflight)
	if row < 0 {
		t.Fatal("Preflight has no row in configMenuSteps; the menu recommends vetting a backend it cannot vet")
	}
	entry := configMenuSteps[row]
	if !entry.available {
		t.Errorf("the Preflight row is marked %q, so the cursor can never rest on it", configMenuNotAvailable)
	}

	// BEFORE it is chosen. This is the last screen the user reads before entering
	// something that costs requests and time, so the row cannot be the vague
	// "check the backend" a local read would deserve.
	menu := configMenuModel{env: env}.View().Content
	if !strings.Contains(menu, entry.title) {
		t.Fatalf("the menu does not list the Preflight row:\n%s", menu)
	}
	for _, want := range []string{"real requests", "writes nothing"} {
		if !strings.Contains(menu, want) {
			t.Errorf("the Preflight row must warn the user %q before they choose it:\n%s", want, menu)
		}
	}

	// WHILE it runs: the wait line names the cost and the bound, because a frame
	// with inert keys is a price that has to be stated.
	after, cmd := sendMenuCmd(t, configMenuModel{env: env, cursor: row}, menuSpecial(tea.KeyEnter))
	if cmd == nil {
		t.Fatal("enter on Preflight returned no command")
	}
	if stub.calls != 0 {
		t.Errorf("enter sent %d preflight run(s) inside Update", stub.calls)
	}
	view := after.View().Content
	for _, want := range []string{"REAL requests", compactionCheckTimeout.String(), "keys are ignored"} {
		if !strings.Contains(view, want) {
			t.Errorf("the running Preflight must say %q:\n%s", want, view)
		}
	}
	if !strings.Contains(view, "writes nothing") {
		t.Errorf("even while it runs the step has to say no file is written:\n%s", view)
	}

	for _, key := range []tea.KeyPressMsg{
		menuPress('r'), menuPress('p'), menuPress('y'), menuPress('a'), menuPress('n'),
		menuSpecial(tea.KeyEnter), menuSpecial(tea.KeyDown),
	} {
		got, gotCmd := sendMenuCmd(t, after, key)
		if gotCmd != nil {
			t.Errorf("%q while the Preflight was pending returned a second command", key.String())
		}
		if !got.busy || got.step != configStepPreflight || got.body != "" {
			t.Errorf("%q while the Preflight was pending changed the model (busy=%t step=%d body=%q)", key.String(), got.busy, got.step, got.body)
		}
	}
	if stub.calls != 0 {
		t.Errorf("keys started %d preflight run(s) while the first was still in flight", stub.calls)
	}

	// ctrl+c still quits (it is how a user leaves a run that is not finishing), and
	// esc leaves too — this reads no more than the other previews do, so losing the
	// result loses nothing the user cannot re-run.
	if _, quit := sendMenuCmd(t, after, menuCtrl('c')); !isQuit(quit) {
		t.Error("ctrl+c while the Preflight was pending must still quit")
	}
	left, escCmd := sendMenuCmd(t, after, menuSpecial(tea.KeyEscape))
	if escCmd != nil || left.step != configStepMenu {
		t.Error("esc could not leave a pending preflight; only a WRITE may hold the screen")
	}
	// The message that lands afterwards has nowhere to be written.
	if late := sendMenu(t, left, runMenuCmd(t, cmd)); late.body != "" || late.step != configStepMenu {
		t.Errorf("a dropped preflight result still reached the chooser (step=%d body=%q)", late.step, late.body)
	}

	// Delivered while the step is still open, it clears the busy state and shows the
	// report.
	done := sendMenu(t, after, runMenuCmd(t, cmd))
	if done.busy || done.body == "" {
		t.Errorf("the Preflight is still busy or empty after its message landed (busy=%t body=%q)", done.busy, done.body)
	}
	if !strings.Contains(done.View().Content, "result: PASS") {
		t.Errorf("the delivered report is not on screen:\n%s", done.View().Content)
	}
}

// TestConfigMenuPreflightReportIsVerbatimAndWritesNothing is the step's other half:
// it shows the preflight's bytes unedited — a FAIL and all, with its stage names
// and its own verdict — and it is read-only in the strict, checkable sense: the
// config root is byte-identical afterwards and not one path appeared.
func TestConfigMenuPreflightReportIsVerbatimAndWritesNothing(t *testing.T) {
	const fixture = `{"compaction-mode":"shadow","compaction-backend":"offline","compaction-model":"~typesafe/jev-lts"}`
	failReport := failPreflightReport()

	f := newPlanWriteFixture(t, fixture)
	env := f.durableHost()
	stub := stubCompactionPreflight(t, preflightReply{report: failReport, ok: false})

	ran := openPreflightStep(t, env)
	if stub.calls != 1 {
		t.Fatalf("the step ran the preflight %d time(s) for one entry, want 1", stub.calls)
	}
	// WHICH scorer: the destination this run resolves says compaction-backend
	// "offline", so the step must run the scripted preflight rather than send
	// anything at a real endpoint — main.go's rule, read from the same knobs the
	// plan above it used.
	if !stub.offline[0] {
		t.Error("the destination selects the offline backend, so the step must not send real requests")
	}
	// WHICH MODEL: the destination pins compaction-model, so the step must hand the
	// preflight THAT id and not the backend's compiled-in one — the pin is resolved
	// from the same knobs the plan above it used, which is the only reason vetting
	// here says anything about the run the plan would configure. A NON-empty pin is
	// in the fixture for this: "" would mean the step dropped it.
	if stub.models[0] != "~typesafe/jev-lts" {
		t.Errorf(`the destination pins compaction-model "~typesafe/jev-lts", but the step asked the preflight for %q`, stub.models[0])
	}
	if stub.timeouts[0] != compactionCheckTimeout {
		t.Errorf("the step bounded its run by %v, want the flag's own %v: two bounds would be two different checks", stub.timeouts[0], compactionCheckTimeout)
	}

	// VERBATIM — equal, not contained-in. The step adds no heading, no apology and
	// no re-formatting; clipping happens when the frame is drawn, never to the text.
	if ran.body != failReport {
		t.Errorf("the step did not print the report verbatim:\n got: %q\nwant: %q", ran.body, failReport)
	}
	view := ran.View().Content
	for _, want := range []string{
		"late compaction preflight",
		"[FAIL] " + compaction.CheckStageQuestions,
		fmt.Sprintf("result: FAIL (stage %q failed)", compaction.CheckStageQuestions),
		"connect: connection refused",
		"exit 1",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("a FAIL preflight must reach the screen with %q intact:\n%s", want, view)
		}
	}
	if strings.Contains(view, "result: PASS") {
		t.Errorf("the step softened a FAIL report:\n%s", view)
	}

	// The footer carries both halves of the bargain: the verdict is above it, and it
	// says the run wrote nothing and what a re-run costs.
	footer := footerOf(view)
	for _, want := range []string{"writes nothing", "r run it again"} {
		if !strings.Contains(footer, want) {
			t.Errorf("the Preflight footer must say %q, got: %s", want, footer)
		}
	}

	// `r` re-runs it — the point being that a timeout or a refused connection is
	// retried by a keystroke rather than by leaving the menu.
	again, reload := sendMenuCmd(t, ran, menuPress('r'))
	if reload == nil {
		t.Fatal("r on the Preflight returned no command")
	}
	if stub.calls != 1 {
		t.Error("r re-ran the preflight inside Update")
	}
	ran = sendMenu(t, again, runMenuCmd(t, reload))
	if stub.calls != 2 {
		t.Errorf("r re-ran the preflight %d time(s), want exactly 1 more call", stub.calls-1)
	}
	if ran.body != failReport || ran.scroll != 0 {
		t.Errorf("the re-run's report did not replace the old one at the top of the frame (scroll=%d)", ran.scroll)
	}

	// And the read-only promise, asserted the way every other read here asserts it:
	// the file is the bytes it was, and nothing else under the root exists now.
	if got := mustReadFile(t, f.configPath); got != fixture {
		t.Errorf("the preflight modified the destination file:\nbefore: %s\nafter:  %s", fixture, got)
	}
	f.assertNothingTouchedDisk(t)
}

// TestConfigMenuCompactionStepOpensPreflightWithP is the gap this step closes: the
// plan's backend advisory tells the user to run -check-compaction, and
// -compaction-setup -check-compaction is a usage error, so the key has to exist
// HERE — and adding it must not disturb the two keys that write.
func TestConfigMenuCompactionStepOpensPreflightWithP(t *testing.T) {
	f := newPlanWriteFixture(t, setupApplyOriginal)
	env := f.durableHost()
	stubCompactionAssess(t, setupApplyAssessment(), nil)
	preflight := stubCompactionPreflight(t, preflightReply{report: failPreflightReport(), ok: false})

	ran := openCompactionStep(t, env)
	if preflight.calls != 0 {
		t.Errorf("opening the Compaction step ran the preflight %d time(s); it is a step the user enters, never a side effect of assessing", preflight.calls)
	}

	after, cmd := sendMenuCmd(t, ran, menuPress('p'))
	if after.step != configStepPreflight {
		t.Fatalf("`p` from the Compaction step landed on step %d, want the Preflight", after.step)
	}
	if cmd == nil {
		t.Fatal("`p` returned no command: the preflight has to run in a tea.Cmd like every other read")
	}
	if !after.busy || after.busyWrite {
		t.Errorf("`p` must mark a READ in flight (busy=%t busyWrite=%t)", after.busy, after.busyWrite)
	}
	if preflight.calls != 0 {
		t.Error("`p` ran the preflight inside Update")
	}
	// The plan goes with the screen that showed it: a preflight cannot be run over
	// a plan the user is no longer reading, and cannot leave one armed behind it.
	if len(after.plan.Changes) != 0 {
		t.Error("`p` left a compaction plan armed on a screen that is not showing it")
	}

	done := sendMenu(t, after, runMenuCmd(t, cmd))
	if preflight.calls != 1 {
		t.Errorf("the preflight ran %d time(s) for one `p`, want 1", preflight.calls)
	}
	if !strings.Contains(done.View().Content, "result: FAIL") {
		t.Errorf("the preflight report is not on screen after `p`:\n%s", done.View().Content)
	}
	// The whole route — assess, `p`, two reports — touched no file.
	f.assertNothingTouchedDisk(t)

	// esc goes back to the chooser, not to the plan, and clears the report like
	// every other step: re-entering Compaction re-assesses.
	back := sendMenu(t, done, menuSpecial(tea.KeyEscape))
	if back.step != configStepMenu || back.body != "" {
		t.Errorf("esc from the Preflight left step %d with %d byte(s) of body", back.step, len(back.body))
	}

	// `y` is untouched by all of this: still the only key that writes, still the
	// CLI's own apply, still reached from the plan.
	wrote := openCompactionStep(t, env)
	arming, apply := sendMenuCmd(t, wrote, menuPress('y'))
	if apply == nil {
		t.Fatal("`y` stopped applying: adding the Preflight must not touch the write path")
	}
	if !arming.busy || !arming.busyWrite {
		t.Error("`y` must still mark a WRITE in flight")
	}
	res := sendMenu(t, arming, runMenuCmd(t, apply))
	if res.exitCode != 0 || preflight.calls != 1 {
		t.Errorf("`y` reached the preflight seam (exit %d, %d preflight call(s))", res.exitCode, preflight.calls)
	}
	if mustReadFile(t, f.configPath) == setupApplyOriginal {
		t.Error("`y` wrote nothing; the plan route has to still work")
	}

	// And `p` is a key of the Compaction step only: from the chooser it is not a key
	// at all, so there is no way to reach the preflight by accident.
	idle, idleCmd := sendMenuCmd(t, configMenuModel{env: env, step: configStepMenu}, menuPress('p'))
	if idleCmd != nil || idle.step != configStepMenu {
		t.Error("`p` from the chooser started something; it belongs to the plan that recommends it")
	}
}
