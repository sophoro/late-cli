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
	"sort"
	"strings"
	"text/tabwriter"

	appconfig "late/internal/config"
	"late/internal/configenv"
)

// configEditorDefault is the editor used when neither $VISUAL nor $EDITOR is
// set. vi because every machine that has a terminal has something called vi,
// and this command is only useful on one.
const configEditorDefault = "vi"

// configEditorCommand resolves the editor: $VISUAL then $EDITOR, then vi. VISUAL
// first is the conventional order (it is what git, sudo and cron do), and
// set-but-blank counts as unset — `export VISUAL=` means "I did not set it",
// not "run a program named empty string".
func configEditorCommand() string {
	for _, name := range []string{"VISUAL", "EDITOR"} {
		if value := strings.TrimSpace(os.Getenv(name)); value != "" {
			return value
		}
	}
	return configEditorDefault
}

// runEditorCommand hands the terminal to the editor for one file and waits.
//
// It is a function taking the command name for one reason: everything else in
// this verb is untestable without a terminal, and a test needs to substitute a
// fake editor (a shell script that writes a document and exits) by pointing
// $EDITOR at it. Stdin/stdout/stderr are inherited so the editor gets the real
// screen; nothing of late's is written while it has it.
func runEditorCommand(command, path string) error {
	cmd := exec.Command(command, path)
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

	command := configEditorCommand()
	editorPath, err := exec.LookPath(command)
	if err != nil {
		// The message carries the path anyway: the user is one command away
		// from the same result, and a TTY-less run (CI, a pipe, this test
		// suite) has no way to run a full-screen editor at all.
		fmt.Fprintf(errOut, "Error: no editor available — $VISUAL and $EDITOR are unset and %q is not on PATH.\n", command)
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
	if err := runEditorCommand(editorPath, path); err != nil {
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
