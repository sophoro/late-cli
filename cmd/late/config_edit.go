// config_edit.go implements `late config edit`: open the file the user can
// ACTUALLY persist, then tell them whether what they typed parses.
//
// Two decisions worth stating:
//
//   - WHICH FILE. `late config path` prints the file this run loads, which
//     inside a late-podman run is a copy that --rm throws away. Editing that
//     file is the mistake this command exists to prevent, so it opens
//     Environment.EditThis() — the loaded path on a durable host, the workspace
//     project file whenever the loaded path cannot keep what it is given. The
//     answer comes from configenv, the same source `where` and `sync` use, so
//     the three cannot advertise three different files.
//   - WHY RE-VALIDATE. Before this verb existed, a typo in a config file was
//     discovered at the NEXT start, by which time the user had forgotten what
//     they changed and LoadConfig had already fallen back to defaults
//     (Degraded). Re-parsing on editor exit moves that discovery back into the
//     session where it is cheap — and the warnings printed are the output of
//     the very Resolve* helpers late runs on, so "it parses" and "here is what
//     late will actually do with it" arrive together.
//
// Like the rest of `late config`, nothing here calls appconfig.LoadConfig (it
// CREATES a default config.json when the file is missing, and an editor that
// quits without saving must leave a machine exactly as it found it).
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"

	"mvdan.cc/sh/v3/shell"

	appconfig "late/internal/config"
	"late/internal/configenv"
)

// configEditorDefault is the editor used when neither $VISUAL nor $EDITOR is
// set. vi because every machine that has a terminal has something called vi,
// and this command is only useful on one.
const configEditorDefault = "vi"

// configEditor is a resolved editor: the program to run and the flags to run it
// with. The file to edit is deliberately NOT one of the args —
// runEditorCommand appends it last — which is what lets `EDITOR=vi` and
// `EDITOR="code -w"` reach the same call shape, and what lets the "not on
// PATH" failure name the program alone instead of the whole setting.
type configEditor struct {
	program string
	args    []string
	// source names the variable the value came from — "VISUAL", "EDITOR", or ""
	// for the built-in default — so a missing editor can be blamed on the right
	// thing: "$VISUAL and $EDITOR are unset" is a fib when one of them is set
	// and points at a program that is not installed.
	source string
}

// configEditorCommand resolves the editor: $VISUAL then $EDITOR, then vi. VISUAL
// first is the conventional order (it is what git, sudo and cron do), and
// set-but-blank counts as unset — `export VISUAL=` means "I did not set it",
// not "run a program named empty string".
//
// The value is split into program and flags the way a shell splits a command
// line (see configEditorWords), because an editor that needs a flag is the
// normal case, not the exotic one: `EDITOR="code -w"` means `code` with `-w`,
// and `-w` is what makes a VS Code-family editor WAIT for the file instead of
// returning while the user is still typing. Splitting on spaces alone would
// have broken the other half of the population, whose editor path contains a
// space; it survives here because it is quoted, exactly as it would be in a
// shell.
func configEditorCommand() configEditor {
	for _, name := range []string{"VISUAL", "EDITOR"} {
		value := strings.TrimSpace(os.Getenv(name))
		if value == "" {
			continue
		}
		words, err := configEditorWords(value)
		if err == nil && len(words) == 0 {
			// The value expanded to NOTHING (`EDITOR="$unset"`), which is the
			// same statement as `export EDITOR=`: keep looking, and land on the
			// default. Falling back here rather than looking up "" is also what
			// stops late from exec'ing the current directory.
			continue
		}
		if err != nil || words[0] == "" {
			// Either no shell can parse the value (`EDITOR="vi '"`, or one
			// carrying a command substitution late must not run on its own
			// behalf while asking to open a file), or the flags came first and
			// the program half is empty. Use the value VERBATIM as one program
			// name, which is what this command always did: nothing is guessed,
			// and the LookPath failure below then names exactly what it
			// searched for.
			return configEditor{program: value, source: name}
		}
		return configEditor{program: words[0], args: words[1:], source: name}
	}
	return configEditor{program: configEditorDefault}
}

// configEditorWords splits one editor setting into the words of a command line
// with mvdan.cc/sh/v3 — the shell parser late already depends on and already
// uses to read a command line in internal/tool. Reusing it is the reason a
// quoted path with spaces survives as ONE program: quote removal, single and
// double quotes and backslash escapes all behave as they do in a shell, so
// `EDITOR="'/Applications/My Editor.app/Contents/MacOS/code' -w"` is two words
// and not five.
//
// Two shell behaviours are deliberately absent, and not only because this
// package's simple API leaves them out: command substitution (`$(…)` comes
// back as an error rather than as a command late runs while opening a config
// file), and pathname expansion (a stray `*` stays a `*` instead of quietly
// becoming the files of whatever directory the user was standing in).
func configEditorWords(value string) ([]string, error) {
	return shell.Fields(value, os.Getenv)
}

// runEditorCommand hands the terminal to the editor for one file and waits.
//
// It is a package var for two reasons, both about tests: everything else in
// this verb is untestable without a terminal, so a test substitutes a fake
// editor (a shell script that writes a document and exits) by pointing $EDITOR
// at it; and the program-plus-flags that splitting produced is only observable
// from this side of the call, so config_edit_test.go records the invocation
// rather than trying to run a real editor. Stdin/stdout/stderr are inherited so
// the editor gets the real screen; nothing of late's is written while it has
// it. The file to edit goes LAST, after any flags — which is the argument order
// every editor expects, and the reason `EDITOR="code -w"` works.
var runEditorCommand = func(program string, args []string, path string) error {
	cmd := exec.Command(program, append(slices.Clone(args), path)...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// runConfigEdit implements `late config edit`.
//
// EXIT CODES: 0 when the file the editor left parses — including when it parses
// with warnings, because a warning is late saying "I will use something else",
// which the user can read and act on. 1 when nothing usable is there: no path
// could be resolved, no editor could be found, or the file does not parse.
//
// An editor that exits non-zero is reported and does NOT stop the validation:
// vi returns 1 on Ctrl-C after a partially written buffer, and whether the file
// is usable is a question about the file, not about the editor's mood.
func runConfigEdit(out, errOut io.Writer) int {
	env := configenv.Detect()
	path, durability := env.EditThis()
	if path == "" {
		// Same failure `late config path` reports: without a config directory
		// there is no file to open, and opening "" would put the editor in an
		// untitled buffer the user cannot save to a meaningful place.
		fmt.Fprintln(errOut, "Error: no config file could be resolved (set XDG_CONFIG_HOME or HOME)")
		return 1
	}
	if durability != configenv.DurableHome {
		// EditThis already moved to the durable file when it could; a
		// non-durable answer here means NOTHING is durable, so say so before
		// the editor rather than after the user has typed into it.
		fmt.Fprintf(errOut, "warning: %s does not persist writes in this run (%s); what you save here may be lost\n", path, durability)
	}

	editor := configEditorCommand()
	editorPath, err := exec.LookPath(editor.program)
	if err != nil {
		// The name here is the PROGRAM half of the setting: `EDITOR="code -w"`
		// is missing `code`, and quoting the whole value back would report a
		// program nobody could install and hide the flag that was fine. The
		// branch on source keeps the sentence true as well: the two variables
		// are only "unset" when the built-in default is what failed.
		//
		// The message carries the path anyway: the user is one command away
		// from the same result, and a TTY-less run (CI, a pipe, this test
		// suite) has no way to run a full-screen editor at all.
		if editor.source == "" {
			fmt.Fprintf(errOut, "Error: no editor available — $VISUAL and $EDITOR are unset and %q is not on PATH.\n", editor.program)
		} else {
			fmt.Fprintf(errOut, "Error: no editor available — $%s names %q, which is not on PATH.\n", editor.source, editor.program)
		}
		fmt.Fprintf(errOut, "the file to edit is: %s\n", path)
		fmt.Fprintf(errOut, "set $EDITOR (or run `late config show` to inspect it without editing), or open that path with the editor of your choice.\n")
		return 1
	}
	// Make it possible to SAVE a first config: an editor creates files, not
	// directories, so on a machine where ~/.config/late has never existed the
	// user would type a config into a buffer that cannot be written. The policy
	// is the one SaveConfigTo already uses for a non-default path — create a
	// missing parent at 0700, never chmod a directory that already exists —
	// and it stops at the directory: this command never writes a config.json
	// itself, so quitting without saving leaves the machine exactly as it was.
	createdDir, err := ensureEditParentDir(path)
	if err != nil {
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return 1
	}
	if createdDir != "" {
		fmt.Fprintf(out, "created %s (mode 0700) so a first config can be saved there\n", createdDir)
	}
	if err := runEditorCommand(editorPath, editor.args, path); err != nil {
		fmt.Fprintf(errOut, "warning: the editor exited with an error (%v); validating the file as it stands\n", err)
	}
	return configEditValidate(out, errOut, path)
}

// ensureEditParentDir creates the directory that holds an editable config when
// it does not exist yet, and returns the directory it created ("" when it
// created nothing, which is the normal case).
//
// It exists because editors create FILES, not directories: on a machine where
// ~/.config/late has never existed, `late config edit` would otherwise hand the
// user a buffer they cannot save. The permissions policy is the one
// appconfig.SaveConfigTo already applies to a non-default path — create a
// missing parent at 0700, never chmod a directory that already exists, because
// a repository's .late directory is the user's business. It stops at the
// directory: this command never writes a config file itself, so an editor that
// quits without saving leaves the machine exactly as it was.
func ensureEditParentDir(path string) (string, error) {
	dir := filepath.Dir(path)
	if dir == "" {
		return "", nil
	}
	if _, err := os.Stat(dir); err == nil {
		return "", nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("cannot inspect %s: %w", dir, err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("cannot create %s so a config can be saved there: %w", dir, err)
	}
	return dir, nil
}

// configEditValidate re-reads the file and reports what late would do with it.
//
// The report has two halves on purpose. The values are printed so the user can
// see the edit land — the file on disk, not the buffer they thought they saved;
// the warnings are printed because parsing is not the interesting failure:
// `"compaction-mode":"enabled "` parses and means something other than what
// was typed.
func configEditValidate(out, errOut io.Writer, path string) int {
	content, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// The editor was opened and quit without saving. That is not an
			// error — it is the same state as before the command ran, and late
			// runs on defaults exactly as it did.
			fmt.Fprintf(out, "nothing at %s: no file was saved, so late runs on its built-in defaults\n", path)
			return 0
		}
		fmt.Fprintf(errOut, "Error: cannot read %s after editing: %v\n", path, err)
		return 1
	}

	// The same typed decode LoadConfig performs, minus LoadConfig's side
	// effects. json.Unmarshal is strict about shape and lenient about unknown
	// keys, which is the right pair here: the user gets told when the document
	// is broken, and is not scolded for a key a newer late understands.
	var cfg appconfig.Config
	if err := json.Unmarshal(content, &cfg); err != nil {
		fmt.Fprintf(errOut, "Error: %s does not parse: %v\n", path, err)
		fmt.Fprintf(errOut, "nothing late loads changed; fix the file and run `late config edit` again (`late config show` reads it without editing).\n")
		return 1
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(content, &raw); err != nil {
		fmt.Fprintf(errOut, "Error: %s does not parse: %v\n", path, err)
		return 1
	}

	warnings := configEditReport(out, &cfg, raw)
	// The ok line is the summary a script or a shell one-liner greps, and it is
	// printed LAST so it is the last thing on screen when the editor's own
	// output has scrolled away.
	fmt.Fprintf(out, "ok: %s parses, %d warning(s)\n", path, len(warnings))
	return 0
}

// configEditReport prints the keys the file actually states, each with the value
// late will act on, plus every warning the resolvers produced. It returns the
// warnings so the caller can count them in the summary line.
//
// Only keys the file mentions are listed: the full default dump is `late config
// show`'s job, and after an edit the user's question is "did what I typed take,
// and is late going to warn me about it". Resolved keys go through
// configResolveValue — the same table `show` uses — so a value here can never
// disagree with the value `show` reports or the value late applies. Values are
// masked like every other print path: config.json holds model keys, and an
// echo of the file is still a print.
func configEditReport(out io.Writer, cfg *appconfig.Config, raw map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(raw))
	for key := range raw {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	warnings := []string{}
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	for _, key := range keys {
		value, warning, resolved := configResolveValue(cfg, key)
		if !resolved {
			value = configMaskedValue(key, raw[key])
		}
		fmt.Fprintf(tw, "%s\t%s", key, value)
		if warning != "" {
			fmt.Fprintf(tw, "\twarning: %s", warning)
			warnings = append(warnings, key+": "+warning)
		}
		fmt.Fprintln(tw)
	}
	tw.Flush()
	return warnings
}
