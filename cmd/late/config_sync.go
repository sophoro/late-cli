// config_sync.go implements `late config sync` — the write half of the pair
// whose read half is `late config diff`.
//
// THE PREVIEW IS THE COMMAND. sync prints renderChanges(...) — the very call
// `diff` makes — and by DEFAULT it writes nothing: a dry run is the normal
// invocation and --apply is the opt-in. That only helps the user if the preview
// is honest, so this file owns no comparison logic at all (config_diff.go's
// header states the invariant): layerValues resolves both sides,
// buildLayerChanges computes the rows, renderChanges prints them, and `sync`
// adds only what a writer knows and a reader cannot — the keys a save would
// drop, the model keys the destination is about to carry, whether git would
// commit the file, and whether the destination can persist a write at all.
//
// ONE WRITER. Everything goes through appconfig.SaveConfigTo with a *Config.
// There is deliberately NO raw-JSON writer or patcher here, even though one
// would preserve unknown keys: every existing late save already rewrites the
// whole struct (internal/config/config.go's writeConfigAtomic), so a second
// writer would diverge from it in permission handling and temp-file handling,
// and the two would then disagree about the same file. The consequence of
// picking one writer is stated instead of hidden: keys late does not declare
// are dropped. So BEFORE any write, the source and destination are probed for
// keys the Config struct does not carry and the user is told — see
// syncDroppedKeys, and note it never implies "none" when the probe failed.
//
// KEYS ARE late's VOCABULARY. --key only accepts names late DECLARES
// (appconfig.KnownConfigKeys, through the same gate `show` and `diff` use).
// Copying a key late does not declare is a file operation — cp, or an editor —
// and a command that quietly dropped it on the way through the struct would be
// a file operation pretending to be a late one.
//
// NEVER LoadConfig. LoadConfig CREATES a default config.json when the file is
// missing (internal/config/config.go:455-475), so a sync that "just loads the
// source" would materialise a config in the destination's home while deciding
// whether to write there. Source and destination are read with os.ReadFile plus
// json.Unmarshal, exactly like configenv.RawLayerValues reads a layer.
//
// DEEP COPY, per internal/tui/update.go:952-971: a staged config never aliases
// the config it was staged from. Copying `compaction-thresholds` by assignment
// would put one map in two structs, and the write of one layer would then be
// observable in the other — so setConfigField deep-copies maps, slices and
// pointers instead of assigning them, and the source document is never mutated.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"

	appconfig "late/internal/config"
	"late/internal/configenv"
)

// configSyncDestinationNames lists the layers --to accepts, in the order the
// error message reads them. `effective` is absent for the reason configenv gives
// the container layer: it is not a file, it is an answer about where the caller
// is standing. `container` is absent because a write there is discarded by
// `run --rm` — and unknownConfigLayerError already carries that explanation for
// whoever types it.
var configSyncDestinationNames = []string{string(configenv.LayerUser), string(configenv.LayerProject)}

// parseConfigSyncDestination validates --to. `effective` parses as a layer
// (`diff` accepts it as either side) but is refused here, and the refusal says
// why: "the file this run loads" is a description of where you are standing,
// not a place to copy to — inside a late-podman run it IS the project file
// staged under the user file's name, and on a host it IS the user file. Naming
// the state instead of the file would let a container write to a path that is
// about to be re-staged, and let a user "sync to effective" while having no
// idea which of the two files that meant.
func parseConfigSyncDestination(value string) (string, error) {
	layer, err := parseConfigLayer("--to", value)
	if err != nil {
		return "", err
	}
	if layer == configLayerEffective {
		return "", effectiveLayerNotADestination("--to")
	}
	return layer, nil
}

// effectiveLayerNotADestination is that refusal, owned by one function because
// two verbs make it: `sync --to effective` and `add-model --layer effective`
// (config_models.go's resolveConfigModelTarget). The only thing that differs is
// which flag typed the word, so the flag is the one thing passed in — and the
// sentence stays word-for-word identical, which is what keeps a user who read the
// explanation once from wondering whether the second one means something else.
func effectiveLayerNotADestination(flag string) error {
	return fmt.Errorf("%s effective is not a destination: \"effective\" names the file this run happens to load, which describes where you are standing rather than a file you can write to. Inside a late-podman run that is the project file staged under the user file's name; on a host it is the user file. Name the file you mean (valid destinations: %s)",
		flag, strings.Join(configSyncDestinationNames, " | "))
}

// configSyncOptions is the parsed argument list of `late config sync`.
type configSyncOptions struct {
	from      string
	to        string
	keys      []string
	onlyUnset bool
	apply     bool
	asJSON    bool
}

// parseConfigSyncArgs reads sync's flags with the same shape diff uses
// (flag.FlagSet, so --key=key and -key key both work; FlagSet's own output
// discarded because the verb reports failures in its own prose).
func parseConfigSyncArgs(args []string) (configSyncOptions, error) {
	var opts configSyncOptions
	fs := flag.NewFlagSet("late config sync", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var keys configStringList
	fs.StringVar(&opts.from, "from", "", "source layer")
	fs.StringVar(&opts.to, "to", "", "destination layer")
	fs.Var(&keys, "key", "copy only this key (repeatable)")
	fs.BoolVar(&opts.onlyUnset, "only-unset", false, "copy only the keys the destination lacks")
	fs.BoolVar(&opts.apply, "apply", false, "write the changes; without it sync is a dry run")
	fs.BoolVar(&opts.asJSON, "json", false, "machine-readable output")
	if err := fs.Parse(args); err != nil {
		return opts, fmt.Errorf("late config sync: %v", err)
	}
	if rest := fs.Args(); len(rest) > 0 {
		return opts, fmt.Errorf("late config sync: unexpected argument %q", rest[0])
	}
	// An explicit empty value (`--to=`) is a typo for a layer name, not a
	// request for the default — and here the hint differs per flag, because
	// --to accepts fewer names than --from.
	for _, req := range []struct{ name, value, hint string }{
		{"from", opts.from, strings.Join(configLayerNames, " | ")},
		{"to", opts.to, strings.Join(configSyncDestinationNames, " | ")},
	} {
		if isConfigFlagSet(fs, req.name) && req.value == "" {
			return opts, fmt.Errorf("late config sync: --%s requires a layer name (%s)", req.name, req.hint)
		}
	}
	opts.keys = []string(keys)
	return opts, nil
}

// configSyncJSON is the machine-readable form of `sync`. The field list is the
// contract: `changes` is the same row shape `diff --json` emits (one
// computation, one rendering, per config_diff.go), `backup` is null when there
// was no destination file to back up, and `dropped_unknown_keys` names what the
// write deletes because the Config struct does not declare it.
//
// Refusals are NOT encoded here: they exit 1 with prose on stderr, because a
// refusal's whole content is the fix the user has to read (and a consumer that
// wants a machine answer asks the dry run, which exits 0 and does fit).
type configSyncJSON struct {
	SchemaVersion int    `json:"schema_version"`
	From          string `json:"from"`
	FromPath      string `json:"from_path"`
	To            string `json:"to"`
	ToPath        string `json:"to_path"`
	Applied       bool   `json:"applied"`
	// Changes is the preview, which for a dry run is also the promise.
	Changes []configDiffChangeJSON `json:"changes"`
	// Backup is <to_path>.bak once --apply created it, null before that.
	Backup *string `json:"backup"`
	// DroppedUnknownKeys lists the keys the write removes because late does not
	// declare them — from the source AND from the destination, because
	// SaveConfigTo marshals the struct rather than editing the file, so an
	// unrecognised key vanishes from both sides.
	DroppedUnknownKeys []string `json:"dropped_unknown_keys"`
	Warnings           []string `json:"warnings"`
}

// runConfigSync implements
//
//	late config sync --from L --to L [--key K ...] [--only-unset] [--apply] [--json]
//
// moving settings between config layers, dry run unless --apply.
//
// EXIT CODES, which is what a script branches on:
//
//	0  the command did what it could: a dry run (changes reported, nothing
//	   written) or a successful --apply.
//	1  nothing was written and the user has to act: an unknown layer or key, a
//	   source that is missing or unparseable, a destination that cannot keep a
//	   write (read-only mount, throwaway container copy, unwritable workspace),
//	   a new destination asked for as a subset, a failed backup, or a failed
//	   write.
//
// The order of operations is part of the safety story, so it is spelled out
// here and each step is one block below: validate the vocabulary → refuse if
// the destination cannot persist (before any file is touched at all) → resolve
// both layers → load the source → compute the preview → merge the subset onto
// the destination if --key/--only-unset was asked for → compute the warnings →
// (dry run: print and stop) → back up → write → say what did NOT change.
func runConfigSync(out, errOut io.Writer, args []string) int {
	opts, err := parseConfigSyncArgs(args)
	if err != nil {
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return 1
	}
	fromLayer, err := parseConfigLayer("--from", defaultTo(opts.from, configLayerDefaultFrom))
	if err != nil {
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return 1
	}
	toLayer, err := parseConfigSyncDestination(defaultTo(opts.to, configLayerDefaultTo))
	if err != nil {
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return 1
	}
	// The same unknown-key gate `show` and `diff` use, with sync's own reason
	// appended: refusing is the point, and the hint says what to do instead.
	if !configKnownKeyGate(errOut, opts.keys) {
		fmt.Fprintf(errOut, "hint: sync copies the settings late declares; copying a key late does not declare is a file operation, not a late one — copy the file or edit it directly.\n")
		return 1
	}

	env := configenv.Detect()

	// Durability gate: ask about the DESTINATION's fate, not this run's. It
	// runs BEFORE any file is read, for two reasons. A destination that cannot
	// keep a write is refused whatever its contents say, and the refusal is the
	// whole answer — but also because in the very case the gate exists for, the
	// destination may be unreadable in a way no message about file contents
	// should ever stand in for (a config home whose parent is not a directory
	// at all), and "this is not writable here" must be the message the user
	// gets.
	durability, persistent := syncDestinationFate(env, toLayer)
	if !persistent {
		fmt.Fprint(errOut, syncRefusal(env, fromLayer, toLayer, durability))
		return 1
	}

	fromValues, fromPath, err := layerValues(env, fromLayer)
	if err != nil {
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return 1
	}
	toValues, toPath, err := layerValues(env, toLayer)
	if err != nil {
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return 1
	}
	if fromPath == toPath {
		// `--from effective --to user` on a host, or either layer against
		// itself: the two names resolve to one file. Refusing beats reporting
		// "no changes" about a file and then rewriting it with a backup of
		// itself — the answer to "copy this file to itself" is "no".
		fmt.Fprintf(errOut, "Error: --from %s and --to %s are the same file (%s); there is nothing to sync\n", fromLayer, toLayer, toPath)
		return 1
	}

	source, err := loadSyncSource(fromPath)
	if err != nil {
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return 1
	}

	// The preview, computed ONCE. It is both what gets printed and, in merge
	// mode, the list of fields to copy: taking the copy list from the change
	// rows is what makes "the table you read" and "the fields I set" the same
	// fact — including for --only-unset, whose rows are exactly the keys the
	// destination lacks.
	changes := buildLayerChanges(fromValues, toValues, opts.keys, opts.onlyUnset)

	// A subset operation merges onto what is already there; the default
	// operation IS the source document (decision: `late config sync` with no
	// --key copies the whole settings set, because a project config replaces a
	// container's config wholesale — a partial project file deletes every
	// setting it does not name).
	merge := len(opts.keys) > 0 || opts.onlyUnset
	// Whole-document mode writes the source document itself. That is not an
	// alias hazard: SaveConfigTo marshals the struct and never mutates it, and
	// the merge mode below builds a NEW Config (the destination) whose fields
	// are deep copies — so neither mode can leave one value living in two files.
	result := source
	destExists := fileExists(toPath)
	if !destExists && len(opts.keys) > 0 {
		fmt.Fprintf(errOut, "Error: refusing to create %s from a subset of %s: a new project config becomes the container's ENTIRE config.json (late-podman stages it with rm -f then cp), so a partial file would delete every other setting. Omit --key, or create the file first.\n", toPath, fromPath)
		return 1
	}
	if merge {
		destination, err := loadSyncDestinationDocument(toPath)
		if err != nil {
			fmt.Fprintf(errOut, "Error: %v\n", err)
			return 1
		}
		for _, change := range changes {
			if err := setConfigField(destination, source, change.Key); err != nil {
				fmt.Fprintf(errOut, "Error: %v\n", err)
				return 1
			}
		}
		result = destination
	}

	// Warnings are collected, not printed inline: --json must report the same
	// set the human sees, and a check that only runs in one output mode is two
	// checks that drift.
	var warnings []string
	droppedKeys, probeErr := syncDroppedKeys(env,
		configLayerDocument{path: fromPath, values: fromValues},
		configLayerDocument{path: toPath, values: toValues})
	switch {
	case probeErr != "":
		// Never let a failed probe read as "nothing will be dropped".
		warnings = append(warnings, fmt.Sprintf("warning: the unknown-key check was unavailable (%s); saving drops any key late does not declare", probeErr))
	case len(droppedKeys) > 0:
		warnings = append(warnings, fmt.Sprintf("warning: saving drops keys late does not know: %s", strings.Join(droppedKeys, ", ")))
	}
	if merge && destExists && len(changes) > 0 && toLayer == string(configenv.LayerProject) {
		// The reminder the subset modes owe the reader: merging ONE setting
		// into the project file does not make the file partial in
		// late-podman's eyes — it is still staged as the whole config, so
		// everything else in it is whatever it already was, and everything it
		// never had is unset for the run.
		warnings = append(warnings, fmt.Sprintf("note: only the %d key(s) above are copied into %s, which stays the container's ENTIRE config.json — every setting it does not carry is unset for the run.", len(changes), toPath))
	}

	// Secrets / VCS guard, and it only applies to the file that lives in a
	// working tree: ~/.config/late is nobody's repository, .late/ is somebody's.
	if toLayer == string(configenv.LayerProject) {
		if count := configCredentialCount(configDocumentValues(result)); count > 0 {
			warnings = append(warnings, fmt.Sprintf("this file will contain %d model key(s)", count))
		}
		warnings = append(warnings, syncGitGuard(env, toPath))
	}

	// newPayload builds the machine form from the same values the human form
	// prints, with `applied` and `backup` filled in only once a write actually
	// happened. One builder for both output modes is the guard against a --json
	// consumer being told something the terminal was not.
	newPayload := func(applied bool, backup string) configSyncJSON {
		payload := configSyncJSON{
			SchemaVersion:      1,
			From:               fromLayer,
			FromPath:           fromPath,
			To:                 toLayer,
			ToPath:             toPath,
			Applied:            applied,
			Changes:            make([]configDiffChangeJSON, 0, len(changes)),
			DroppedUnknownKeys: droppedKeys,
			Warnings:           warnings,
		}
		if payload.DroppedUnknownKeys == nil {
			// [] rather than null, exactly as `layers` does: a consumer must not
			// have to tell "nothing is unknown" apart from "the probe was
			// skipped" — the probe's failure is a warning line instead.
			payload.DroppedUnknownKeys = []string{}
		}
		if payload.Warnings == nil {
			// Same contract: an empty list means "the checks ran and nothing
			// was worth saying", which `null` cannot distinguish from "this
			// build had no checks".
			payload.Warnings = []string{}
		}
		for _, change := range changes {
			payload.Changes = append(payload.Changes, configDiffChangeJSON{
				Key: change.Key, Old: change.Old, New: change.New, Action: change.Action, Secret: change.Secret,
			})
		}
		if backup != "" {
			payload.Backup = &backup
		}
		return payload
	}

	// The preview comes first, always: even with --apply the user sees exactly
	// what `late config diff --from X --to Y` would have said, and the write
	// that follows is that table made true.
	printPreview := func() {
		renderChanges(out, changes, fromLayer, toLayer, toPath)
		fmt.Fprintf(out, "destination: %s (%s)\n", toPath, durability)
		for _, warning := range warnings {
			fmt.Fprintln(out, warning)
		}
	}

	// DRY RUN, the default: the preview and nothing else.
	if !opts.apply {
		if opts.asJSON {
			return writeConfigJSON(out, errOut, newPayload(false, ""))
		}
		printPreview()
		fmt.Fprintln(out, "re-run with --apply to write")
		return 0
	}

	// APPLY: the same preview, then back up, then write. A backup failure
	// aborts BEFORE any write — a sync that could not protect the old file has
	// no business replacing it.
	if !opts.asJSON {
		printPreview()
	}
	backup, notes, err := backupSyncDestination(toPath)
	if err != nil {
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return 1
	}
	if err := appconfig.SaveConfigTo(result, toPath); err != nil {
		fmt.Fprintf(errOut, "Error: refusing to report success: writing %s failed: %v\n", toPath, err)
		return 1
	}
	if opts.asJSON {
		// The human notes ("replacing the existing backup", "no existing file to
		// back up") have no place in a JSON document; `backup` is the fact.
		return writeConfigJSON(out, errOut, newPayload(true, backup))
	}
	for _, note := range notes {
		fmt.Fprintln(out, note)
	}
	fmt.Fprintf(out, "wrote %d change(s) to %s\n", len(changes), toPath)
	// The footer is the sentence that keeps a successful write from being
	// misread as a global change: the other layer still says what it said.
	fmt.Fprintln(out, syncWhatDidNotChange(env, toLayer))
	return 0
}

// syncWhatDidNotChange is the apply-time footer. Writing one layer changes
// nothing about the other, and the two directions are different mistakes:
// a project file does not reach a plain host run, and a user file does not
// outrank a project file inside a container.
func syncWhatDidNotChange(env configenv.Environment, toLayer string) string {
	if toLayer == string(configenv.LayerProject) {
		return fmt.Sprintf("what did NOT change: %s is still what a plain host late loads — a project config applies only to late-podman runs of this workspace", env.LoadedPath)
	}
	return fmt.Sprintf("what did NOT change: %s (if any) still shadows this file inside late-podman runs", env.ProjectPath)
}

// loadSyncSource reads the SOURCE file into the Config the writer will use.
// It is os.ReadFile plus json.Unmarshal, never appconfig.LoadConfig: LoadConfig
// CREATES a default config.json when the file is missing, and a command that
// "just loads the source" would then materialise a config on the way to
// deciding whether to write one.
//
// A missing file is the error the plan specifies — "nothing to sync from" —
// because unlike `diff`, which may answer about an absent side, sync has to have
// something to copy. An unparseable file names its path: the alternative is
// reporting changes derived from half a document.
func loadSyncSource(path string) (*appconfig.Config, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("nothing to sync from: %s does not exist", path)
		}
		return nil, fmt.Errorf("failed to read %s: %w", path, err)
	}
	if len(bytes.TrimSpace(content)) == 0 {
		// An empty file says nothing, which is a document with no keys rather
		// than a parse failure — the same reading configenv.RawLayerValues
		// gives it, and the two must agree or `layers` and `sync` describe one
		// file two ways.
		return &appconfig.Config{}, nil
	}
	var cfg appconfig.Config
	if err := json.Unmarshal(content, &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse %s: %w", path, err)
	}
	return &cfg, nil
}

// loadSyncDestinationDocument reads a DESTINATION file for a merge. Absent is
// allowed and yields an empty Config: --key onto a destination that exists is
// the only case that reaches here (creating a new destination from a subset is
// refused before this point), and "start from nothing" keeps the caller from
// nil-checking its way through the copy.
func loadSyncDestinationDocument(path string) (*appconfig.Config, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &appconfig.Config{}, nil
		}
		return nil, fmt.Errorf("failed to read %s: %w", path, err)
	}
	if len(bytes.TrimSpace(content)) == 0 {
		return &appconfig.Config{}, nil
	}
	var cfg appconfig.Config
	if err := json.Unmarshal(content, &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse %s: %w", path, err)
	}
	return &cfg, nil
}

// syncDestinationFate reports the durability a write to this destination would
// have, and whether that write would still be there next run.
//
// It is a question about the DESTINATION, which is why it is not just
// env.Durability: inside a throwaway run the loaded path evaporates while the
// workspace file in the same run is perfectly durable, so the same environment
// answers differently for `--to user` and `--to project`. configenv already
// measured both halves (Durability for the config directory, the project
// layer's Writable for the workspace), so this only pairs a layer with its
// measurement rather than inventing a third probe.
func syncDestinationFate(env configenv.Environment, toLayer string) (configenv.Durability, bool) {
	if toLayer == string(configenv.LayerUser) {
		switch env.Durability {
		case configenv.ReadOnlyMount, configenv.EphemeralCopy:
			return env.Durability, false
		default:
			return env.Durability, true
		}
	}
	// The project layer: the file itself, or its parent directory, has to be
	// able to take the bytes. configenv's pathWritable is exactly that test
	// (parent accepts new entries + an existing file carries a write bit), so
	// a read-only workspace bind refuses here for the same reason the config
	// directory does.
	project, ok := env.Layer(configenv.LayerProject)
	if ok && project.Writable {
		return configenv.DurableHome, true
	}
	if env.Durability == configenv.EphemeralCopy {
		return configenv.EphemeralCopy, false
	}
	return configenv.ReadOnlyMount, false
}

// syncRefusal is `late config sync`'s voice for a destination that cannot
// persist a write. Everything it says about the DESTINATION — the path, the
// durability, and the guidance under it — comes from notDurableRefusal, which
// the compaction setup plan calls too; only the wording built by
// syncRefusalWording belongs to sync. See notDurableRefusal for why the
// sharing matters.
func syncRefusal(env configenv.Environment, fromLayer, toLayer string, durability configenv.Durability) string {
	return notDurableRefusal(env, toLayer, durability, syncRefusalWording(fromLayer, toLayer))
}

// syncRefusalWording is sync's half of the shared refusal: the header names the
// verb and the refused layer, the fix echoes the full sync command so it can be
// retyped on the host, and the in-run alternative is spelled the way sync asks
// for it.
func syncRefusalWording(fromLayer, toLayer string) notDurableWording {
	return notDurableWording{
		header:         fmt.Sprintf("Error: refusing to sync to the %s layer", toLayer),
		hostCommand:    fmt.Sprintf("late config sync --from %s --to %s --apply", fromLayer, toLayer),
		workspaceOptIn: "re-run with --to project",
	}
}

// notDurableWording is the CALLER-SPECIFIC half of a "this destination cannot
// keep a write" refusal: the three places where two commands may legitimately
// say different things. Everything else is shared (see notDurableRefusal).
type notDurableWording struct {
	// header is the whole first clause up to the colon that introduces the
	// path, e.g. "Error: refusing to sync to the user layer". It carries the
	// caller's own "Error: " prefix because the caller decides who prints it:
	// sync Fprint()s the refusal straight to stderr, while a function returning
	// an error lets its caller print "Error: %v".
	header string
	// hostCommand is echoed verbatim under the "fix: … ON THE HOST" line,
	// because the person reading it is inside a container typing at a shell.
	hostCommand string
	// workspaceOptIn is the verb-specific spelling of the in-run alternative
	// (sync's "--to project", the setup plan's project-config flag).
	workspaceOptIn string
}

// notDurableRefusal is the destination/durability core of a refusal to write a
// config layer that cannot keep the bytes — the message `late config sync`
// prints and the compaction setup plan returns as one function, so one
// container cannot be told two different stories about how to get its settings
// onto the host.
//
// It has to carry four things, in this order, because they are the four
// questions a user standing in a container asks in that order: what failed,
// whether anything was lost, why the obvious workaround (the project file)
// cannot reach the place they wanted, and what to actually do about it.
//
// The path comes out of env rather than out of a read, because this message is
// the last one the user may get: the destination it names might be a path that
// cannot even be stat'ed, and a refusal that failed while looking up its own
// filename would be no answer at all.
//
// The rendered text ends with a newline because it is printed as-is; a caller
// that wraps it into an error trims that one, since an error gets its own
// terminator on the way out.
func notDurableRefusal(env configenv.Environment, toLayer string, durability configenv.Durability, wording notDurableWording) string {
	toPath := env.LoadedPath
	if toLayer == string(configenv.LayerProject) {
		toPath = env.ProjectPath
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s is not writable here (%s). Nothing was written.\n", wording.header, toPath, durability)
	if toLayer == string(configenv.LayerUser) {
		// The asymmetry that makes this refusal worth a paragraph: the launcher
		// copies the WORKSPACE out and never the config, so a project file a
		// container wrote does come home, while a config write inside the run
		// has no path to the host at all.
		b.WriteString(syncCopyBackLine(env.LoadedPath))
	}
	b.WriteString(syncHostFixLine(wording.hostCommand))
	if toLayer == string(configenv.LayerUser) {
		b.WriteString(syncWorkspaceAlternativeLine(env, wording.workspaceOptIn))
	}
	return b.String()
}

// syncCopyBackLine is the sentence that closes the obvious workaround: the
// launcher syncs the workspace out and NEVER the config directory, so a file
// written inside the run has no route to the user's config.json. Every refusal
// to write a non-persistent user layer owes the reader this, because "write the
// project file" looks like the answer and is not one for the user layer.
func syncCopyBackLine(userConfigPath string) string {
	return fmt.Sprintf("  nothing ever copies a project file back to the user config (%s): late-podman syncs the workspace out and never the config directory.\n", userConfigPath)
}

// syncHostFixLine is the fix itself: outside the container every layer is a
// plain file, so the same command just works. The command is printed verbatim
// because the person reading it is inside a container typing at a shell.
func syncHostFixLine(hostCommand string) string {
	return fmt.Sprintf("  fix: run the same command ON THE HOST, where every layer is a plain file:\n    %s\n", hostCommand)
}

// syncWorkspaceAlternativeLine offers the one in-run destination that DOES
// persist — but only when the workspace can actually take a write, because
// suggesting a second destination that also fails wastes a run. `how` is the
// verb-specific spelling of the opt-in ("re-run with --to project" for sync,
// "re-run with -compaction-setup-project-config" for the compaction setup plan
// — see notDurableWording), which is the only part of the sentence a caller
// other than sync has to change.
func syncWorkspaceAlternativeLine(env configenv.Environment, how string) string {
	project, ok := env.Layer(configenv.LayerProject)
	if !ok || !project.Writable {
		return ""
	}
	return fmt.Sprintf("  or, from in here, write the workspace layer instead — %s (%s), which late-podman stages into every run of this workspace.\n", how, env.ProjectPath)
}

// configLayerDocument names one layer's file for the unknown-key probe.
type configLayerDocument struct {
	path   string
	values map[string]json.RawMessage
}

// syncDroppedKeys returns the sorted union of the keys that would vanish from
// these documents because the Config struct does not declare them, plus the
// probe's error text ("" when the probe worked).
//
// Both sides belong in the answer even though the plan says "probe the source":
// SaveConfigTo marshals the struct, so the DESTINATION's unrecognised keys
// disappear on a write just as surely as the source's — a warning that listed
// only the source would understate what the write deletes. The second return
// value exists so a failed probe can never be reported as "no keys dropped"
// (configenv and `layers` keep the same contract).
func syncDroppedKeys(env configenv.Environment, docs ...configLayerDocument) ([]string, string) {
	var problems []string
	union := map[string]bool{}
	for _, doc := range docs {
		keys, err := configLayerUnknownKeys(env, doc.path, doc.values)
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		for _, key := range keys {
			union[key] = true
		}
	}
	names := make([]string, 0, len(union))
	for key := range union {
		names = append(names, key)
	}
	sort.Strings(names)
	return names, strings.Join(problems, "; ")
}

// configCredentialCount counts the values of a document that look like
// credentials: a top-level key whose NAME reads like a credential
// (key/token/secret/password — configIsSecretName, the same fail-closed
// substring test every print path masks with) plus one per models[] entry that
// carries a key.
//
// It counts the document that WOULD be written, not the source file, because
// that is the file the warning is about — and the count is what makes the git
// verdict actionable: "this file will contain 2 model key(s)" followed by "git:
// NOT ignored" is a decision, where either line alone is trivia.
func configCredentialCount(values map[string]json.RawMessage) int {
	count := 0
	for key, raw := range values {
		if key == "models" {
			// The top-level name says nothing, so look inside: every entry's
			// own `key` is a credential.
			var entries []map[string]json.RawMessage
			if err := json.Unmarshal(raw, &entries); err != nil {
				continue
			}
			for _, entry := range entries {
				if inner, ok := entry["key"]; ok && configValueCarriesSecret(inner) {
					count++
				}
			}
			continue
		}
		if configIsSecretName(key) && configValueCarriesSecret(raw) {
			count++
		}
	}
	return count
}

// configValueCarriesSecret reports whether a value under a credential-shaped
// name actually holds something. An empty string is not a credential, and
// anything that is not a string is counted (fail closed: "we cannot prove this
// is not a secret" is not a licence to commit it).
func configValueCarriesSecret(raw json.RawMessage) bool {
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return true
	}
	switch typed := value.(type) {
	case nil:
		return false
	case string:
		return typed != ""
	default:
		return true
	}
}

// syncGitGuard asks git whether the project config is ignored, and prints the
// verdict. NEVER running the suggested fix is the point: writing to
// .git/info/exclude is a change to the user's repository, and a command that
// quietly edited it would be doing git's job without git's consent.
//
// Every failure means "not ignored": no git binary, a workspace that is not a
// repository, an unreadable index. That is the conservative answer — the
// warning is the one that tells the user to protect the file, so assuming
// protection when git could not be asked would fail in the expensive direction.
func syncGitGuard(env configenv.Environment, toPath string) string {
	relative := relativeToWorkspace(env.Workspace, toPath)
	if configGitIgnored(env.Workspace, relative) {
		return "git: ignored — safe from accidental commit"
	}
	return fmt.Sprintf("git: NOT ignored — add it to .git/info/exclude: echo '%s' >> .git/info/exclude", filepath.ToSlash(relative))
}

// relativeToWorkspace paths a destination for git (and for the echo hint the
// user copy-pastes). A path outside the workspace, or a workspace that could
// not be resolved, stays absolute: git would then answer about it as a path it
// does not know, which is "not ignored" — again the safe answer.
func relativeToWorkspace(workspace, path string) string {
	if workspace == "" || path == "" {
		return path
	}
	relative, err := filepath.Rel(workspace, path)
	if err != nil || strings.HasPrefix(relative, "..") {
		return path
	}
	return relative
}

// configGitIgnored runs `git check-ignore -q` in the workspace. check-ignore's
// exit status IS the answer (0 ignored, 1 not ignored, 128 an error such as
// "not a git repository"), and -q keeps it silent; any non-zero outcome,
// including a missing git binary, becomes false.
func configGitIgnored(workspace, relative string) bool {
	if workspace == "" || relative == "" {
		return false
	}
	cmd := exec.Command("git", "check-ignore", "-q", "--", relative)
	cmd.Dir = workspace
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	return cmd.Run() == nil
}

// backupSyncDestination copies the current destination bytes to
// <destination>.bak at 0600 before anything overwrites them, and returns the
// backup path ("" when there is no destination file) plus the notes the human
// output should print about it.
//
// Every failure is returned as an error, and the caller aborts on it BEFORE
// writing: a backup that could not be made is not a reason to write anyway.
// An existing .bak is replaced — but said out loud first, because an old .bak
// is sometimes the last copy of a working config and silently losing it to a
// second --apply is the kind of thing a user does not forgive.
func backupSyncDestination(toPath string) (string, []string, error) {
	content, err := os.ReadFile(toPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", []string{"no existing file to back up"}, nil
		}
		return "", nil, fmt.Errorf("refusing to write %s: it exists but cannot be read to be backed up: %w", toPath, err)
	}
	backupPath := toPath + ".bak"
	var notes []string
	if _, err := os.Stat(backupPath); err == nil {
		notes = append(notes, fmt.Sprintf("replacing the existing backup: %s", backupPath))
	}
	if err := os.WriteFile(backupPath, content, 0o600); err != nil {
		return "", nil, fmt.Errorf("refusing to write %s: could not create the backup %s: %w", toPath, backupPath, err)
	}
	// WriteFile applies the mode only when it CREATES the file, and the whole
	// point of a backup of a config is that it holds the same model keys: set
	// it explicitly so a replaced .bak is never left at the umask default.
	if err := os.Chmod(backupPath, 0o600); err != nil {
		return "", nil, fmt.Errorf("refusing to write %s: could not secure the backup %s: %w", toPath, backupPath, err)
	}
	notes = append(notes, fmt.Sprintf("backup: %s", backupPath))
	return backupPath, notes, nil
}

// setConfigField copies the Config field whose `json` tag names key from src to
// dst, deep-copying it. Unknown tag names cannot reach here — configKnownKeyGate
// rejects every key appconfig.KnownConfigKeys() does not list, and that list is
// derived from these same tags — so a miss is a bug, reported as one instead of
// panicking or quietly doing nothing.
func setConfigField(dst, src *appconfig.Config, key string) error {
	dstValue := reflect.ValueOf(dst).Elem()
	srcValue := reflect.ValueOf(src).Elem()
	fields := dstValue.Type()
	for i := 0; i < fields.NumField(); i++ {
		tag, _, _ := strings.Cut(fields.Field(i).Tag.Get("json"), ",")
		if tag != key {
			continue
		}
		field := dstValue.Field(i)
		if !field.CanSet() {
			return fmt.Errorf("config key %q maps to a field late cannot write", key)
		}
		field.Set(configDeepCopyValue(srcValue.Field(i)))
		return nil
	}
	return fmt.Errorf("config key %q is not a setting late declares", key)
}

// configDeepCopyValue returns a copy of v that shares no storage with it.
//
// The staged-config idiom (internal/tui/update.go:952-971) hand-copies the one
// map that was about to change; sync copies an arbitrary set of fields chosen
// by a stranger at a shell prompt, so the discipline has to be generic:
// maps, slices and pointers are freshly allocated, and the source document is
// left alone. Aliasing them instead would put one map in two Configs, and then
// writing the destination could be observed in the source — which is precisely
// the "it only changed one file" promise this command makes.
//
// Structs are copied whole and then have their EXPORTED fields overwritten with
// deep copies: assigning the whole value first is what carries unexported
// fields (which reflect cannot set individually) without a panic, and recursing
// over the exported ones is what catches a map or slice nested inside a struct
// value, e.g. the entries of enabled_external_tools.
func configDeepCopyValue(v reflect.Value) reflect.Value {
	switch v.Kind() {
	case reflect.Map:
		if v.IsNil() {
			return v
		}
		out := reflect.MakeMapWithSize(v.Type(), v.Len())
		iter := v.MapRange()
		for iter.Next() {
			out.SetMapIndex(iter.Key(), configDeepCopyValue(iter.Value()))
		}
		return out
	case reflect.Slice, reflect.Array:
		if v.Kind() == reflect.Slice && v.IsNil() {
			return v
		}
		out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		for i := 0; i < v.Len(); i++ {
			out.Index(i).Set(configDeepCopyValue(v.Index(i)))
		}
		return out
	case reflect.Pointer:
		if v.IsNil() {
			return v
		}
		out := reflect.New(v.Type().Elem())
		out.Elem().Set(configDeepCopyValue(v.Elem()))
		return out
	case reflect.Interface:
		if v.IsNil() {
			return v
		}
		out := reflect.New(v.Type()).Elem()
		out.Set(configDeepCopyValue(v.Elem()))
		return out
	case reflect.Struct:
		out := reflect.New(v.Type()).Elem()
		out.Set(v)
		for i := 0; i < v.NumField(); i++ {
			if !v.Type().Field(i).IsExported() {
				continue
			}
			out.Field(i).Set(configDeepCopyValue(v.Field(i)))
		}
		return out
	default:
		return v
	}
}

// configDocumentValues renders a Config the way SaveConfigTo would write it, as
// top-level raw values, so the checks that describe the RESULT of a write
// (which credentials will the file carry?) read the document rather than
// guessing from two inputs. A Config that cannot marshal cannot be written
// either, and SaveConfigTo reports that with its own error.
func configDocumentValues(cfg *appconfig.Config) map[string]json.RawMessage {
	data, err := json.Marshal(cfg)
	if err != nil {
		return map[string]json.RawMessage{}
	}
	var values map[string]json.RawMessage
	if err := json.Unmarshal(data, &values); err != nil {
		return map[string]json.RawMessage{}
	}
	return values
}

// fileExists reports whether a path is there, treating every error as "not
// there": the answer is used to choose between "back this up" and "there is
// nothing to back up", and a path that cannot be stat'ed is not a file to back
// up. The write itself still reports any real error.
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
