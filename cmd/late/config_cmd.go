// config_cmd.go implements the `late config` subcommand family (slice 1: the
// read-only verbs where / path / layers / show / help).
//
// Slice 2 adds the verbs that act on those layers: `diff` (config_diff.go, which
// also owns the change computation the `late config sync` dry-run shares with
// it), `sync` (config_sync.go) and `edit` (config_edit.go). One dispatch table
// below, one exit-code convention across all of them.
//
// `late` has never told the user which config file is in force. Three files can
// claim that name — ~/.config/late/config.json (the only one `late` itself
// loads), <workspace>/.late/podman-config.json (which the late-podman launcher
// stages AS the container's config.json), and the container's own copy that
// `--rm` throws away — and reading the paths cannot separate them.
// internal/configenv answers "which file, is it writable, where do I edit";
// this file is the first surface that says it out loud.
//
// Two rules shape everything below:
//
//   - NOTHING here calls appconfig.LoadConfig. It CREATES a default
//     config.json when the file is missing (internal/config/config.go:455-475),
//     so an inspector that "just wants to know" would materialise the very
//     file it is reporting on — and `late config path` has to work on a machine
//     that has no config yet. Reads go through os.ReadFile plus the nil-safe
//     Resolve* helpers, and through configenv.RawLayerValues.
//   - config.json holds model API keys, so every value this package prints is
//     masked first, in the human and the --json form alike.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"late/internal/compaction"
	appconfig "late/internal/config"
	"late/internal/configenv"
	"late/internal/helptext"
)

// configVerbs is the `late config` verb list. Slice 2 adds the write verbs
// (diff, sync, the setup menu) to this same slice; help.go's Commands block
// repeats these lines because it renders before any command dispatch exists.
//
// The column these summaries start at is not a width counted here: the list
// goes through internal/helptext, the same renderer help.go's `Commands:` block
// uses, so root help and `late config help` are aligned by construction instead
// of by two hand-counted literals. TestConfigVerbListMatchesHelp pins the two
// against each other.
var configVerbs = []struct{ usage, summary string }{
	{"config where [--json]", "Which config file is in force, and where to edit it"},
	{"config path", "Print the loaded config.json path only"},
	{"config layers [--json]", "All config layers: which is in force, shadowed, writable"},
	{"config show [key ...] [--json]", "Effective values with their source layer (secrets masked)"},
	{"config diff [--from L] [--to L]", "Compare two config layers (the sync preview)"},
	{"config sync [--from L] [--to L]", "Copy settings between config layers (dry run unless --apply)"},
	{"config list-models [--url U]", "What an endpoint serves: GET /v1/models (writes nothing)"},
	{"config add-model --url U --model M", "Add a models[] entry (dry run unless --apply)"},
	{"config remove-model ID [--apply]", "Remove a models[] entry (dry run unless --apply)"},
	{"config edit", "Open the config file you can actually persist"},
	{"config help", "This help"},
}

// configScope is a constant today because it is a property of the tool, not of
// the run: `late` only ever loads the user file, so whatever a plain host run
// picked up applies to every project on the machine. (The project layer is
// project-scoped, but the launcher reads that one, not late — `layers` is
// where that distinction is reported.)
const configScope = "user"

// configScopeLine is the human form of the scope, spelled once so `where` and
// any later banner say it identically.
const configScopeLine = configScope + " — every project on this machine"

// configMtimeLayout is RFC 3339 without the seconds field: config files move
// at human speed, and spending three more columns on seconds pushes the PATH
// cell — the column nobody may truncate — off the terminal.
const configMtimeLayout = "2006-01-02T15:04Z07:00"

// configValueUnset fills a cell that has no value to show: a declared key the
// in-force file does not mention, or a stat field (mode, mtime, hash) of a
// layer whose file is absent. It is a dash rather than an empty cell because an
// empty cell is indistinguishable from a rendering bug.
const configValueUnset = "-"

// handleConfigCommand dispatches `late config <verb>` and returns the process
// exit code (0 success, 1 on any error).
//
// The writers are injected rather than taken from os.Stdout/os.Stderr the way
// handleSessionCommand does it: this command's whole product is its output —
// which path is in force, which layer shadows it, which secret must NOT appear
// — and those are exactly the assertions a test has to make. os.Exit from
// inside a subcommand would also skip the deferred cleanup the tests rely on,
// so failures travel back as an exit code and main() exits.
func handleConfigCommand(args []string, out, errOut io.Writer) int {
	if len(args) == 0 {
		// No verb is the interactive menu's own invocation: `late config` with a
		// terminal on both ends opens config_menu.go, which is the one surface
		// that asks the user what to look at.
		//
		// It opens at the CHOOSER with no knobs of its own: this invocation
		// parsed no -compaction-* flag and asked no backend question, so the
		// Compaction step must derive its knobs from the destination rather than
		// invent an override nobody typed (config_menu.go's nil state).
		//
		// It also opens with NO destination selector: -compaction-setup-project-config
		// is a flag of the main command, not of `late config`, so this path has
		// never selected a layer and selects none — false is the user layer it has
		// always planned and written (config_menu.go's useProject).
		//
		// Without a terminal NOTHING changes for a caller: the where report and
		// the verb list, on stdout, exit 0. A script that runs `late config` to
		// ask which file is in force must keep getting that answer, and must
		// never be answered with "this needs a terminal" — the menu is an extra
		// for humans, not a replacement for the text this path has always
		// printed. The verbs below stay callable either way.
		if interactiveTerminalAvailable() {
			return runConfigMenu(out, errOut, configenv.Detect(), configStepMenu, nil, false)
		}
		writeConfigWhere(out, configenv.Detect())
		fmt.Fprintln(out)
		writeConfigVerbList(out)
		return 0
	}

	verb, rest := args[0], args[1:]
	switch verb {
	case "path":
		return runConfigPath(out, errOut)
	case "where":
		_, asJSON, err := configJSONFlag(verb, rest)
		if err != nil {
			fmt.Fprintln(errOut, err)
			return 1
		}
		env := configenv.Detect()
		if asJSON {
			return writeConfigJSON(out, errOut, configWherePayload(env))
		}
		writeConfigWhere(out, env)
		return 0
	case "layers":
		_, asJSON, err := configJSONFlag(verb, rest)
		if err != nil {
			fmt.Fprintln(errOut, err)
			return 1
		}
		return writeConfigLayers(out, errOut, configenv.Detect(), asJSON)
	case "show":
		keys, asJSON, err := configJSONFlag(verb, rest)
		if err != nil {
			fmt.Fprintln(errOut, err)
			return 1
		}
		return runConfigShow(out, errOut, keys, asJSON)
	case "diff":
		// The verb lives in config_diff.go: its change computation is shared
		// with the `sync` dry-run, so it is one code path, not two that happen
		// to print the same table.
		return runConfigDiff(out, errOut, rest)
	case "sync":
		// The verb lives in config_sync.go and previews through the two
		// functions above, which is the whole reason it can promise that what
		// `diff` printed is what it writes.
		return runConfigSync(out, errOut, rest)
	case "list-models":
		// The verb lives in config_models.go. It is the only one in this dispatch
		// that talks to a server, and the only one that must work with no config
		// file at all — hence the raw read inside it, never LoadConfig.
		return runConfigListModels(out, errOut, rest)
	case "add-model":
		return runConfigAddModel(out, errOut, rest)
	case "remove-model":
		return runConfigRemoveModel(out, errOut, rest)
	case "edit":
		// No flags today. Reject arguments rather than ignore them: a user who
		// typed `late config edit --json` should hear "there is no such form"
		// instead of watching an editor open.
		if len(rest) > 0 {
			fmt.Fprintf(errOut, "Error: late config edit takes no arguments, got %q\n", strings.Join(rest, " "))
			return 1
		}
		return runConfigEdit(out, errOut)
	case "help", "-h", "--help":
		writeConfigVerbList(out)
		return 0
	default:
		fmt.Fprintf(errOut, "Unknown config command: %s\n", verb)
		writeConfigVerbList(errOut)
		return 1
	}
}

// writeConfigVerbList prints the verb list through helptext.WriteRows — the
// same renderer the root `Commands:` block uses, so the two share one
// description column. It goes to stdout for `help`/no args and to stderr after
// an unknown verb, which is what makes `late config frobnicate`
// self-correcting instead of a bare error.
func writeConfigVerbList(w io.Writer) {
	fmt.Fprintln(w, "Usage: late config <command> [args...]")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Commands:")
	rows := make([]helptext.Row, 0, len(configVerbs))
	for _, v := range configVerbs {
		rows = append(rows, helptext.Row{Name: v.usage, Desc: v.summary})
	}
	helptext.WriteRows(w, rows)
}

// configJSONFlag consumes the one verb-local flag this slice defines. It is
// matched by hand instead of with flag.NewFlagSet because `show [key ...]
// --json` puts a positional word first, where flag.Parse stops — so the flag at
// the end would be silently read as a key name. Any other flag is reported
// rather than swallowed: a typo'd --json must not print the human table and
// claim it is the JSON one.
func configJSONFlag(verb string, args []string) (rest []string, asJSON bool, err error) {
	for _, arg := range args {
		switch {
		case arg == "--json" || arg == "-json":
			if asJSON {
				return nil, false, fmt.Errorf("late config %s: --json given twice", verb)
			}
			asJSON = true
		case strings.HasPrefix(arg, "-") && arg != "-":
			return nil, false, fmt.Errorf("late config %s: unknown flag %q", verb, arg)
		default:
			rest = append(rest, arg)
		}
	}
	return rest, asJSON, nil
}

// writeConfigJSON encodes one --json payload: two-space indent for the human
// who cats it into a pager, plus the trailing newline MarshalIndent does not
// write — a JSON document that ends mid-line makes `late config where --json`
// glue onto the next shell prompt and makes consecutive runs diff as changed.
func writeConfigJSON(out, errOut io.Writer, payload any) int {
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		fmt.Fprintf(errOut, "Error: encoding config report: %v\n", err)
		return 1
	}
	if _, err := out.Write(append(data, '\n')); err != nil {
		fmt.Fprintf(errOut, "Error: writing config report: %v\n", err)
		return 1
	}
	return 0
}

// runConfigPath implements `late config path`: the loaded path and nothing
// else, so `vi "$(late config path)"` opens exactly the file late reads. No
// decoration, no header, no warning line on stdout — the same reason
// `go env GOROOT` prints one bare value.
func runConfigPath(out, errOut io.Writer) int {
	env := configenv.Detect()
	if env.LoadedPath == "" {
		// No HOME and no XDG_CONFIG_HOME: there is no path to hand back. The
		// empty string is not a usable answer for a command substitution
		// ($vi would open an untitled buffer), so fail loudly on stderr and
		// leave stdout empty.
		fmt.Fprintln(errOut, "Error: no config directory could be resolved (set XDG_CONFIG_HOME or HOME)")
		return 1
	}
	fmt.Fprintln(out, env.LoadedPath)
	return 0
}

// configWhereJSON is the machine-readable form of `where`. Field order is the
// order declared here (encoding/json marshals struct fields in declaration
// order), which is what makes the --json output diffable across releases.
type configWhereJSON struct {
	SchemaVersion  int    `json:"schema_version"`
	LoadedPath     string `json:"loaded_path"`
	Layer          string `json:"layer"`
	Durability     string `json:"durability"`
	Scope          string `json:"scope"`
	InContainer    bool   `json:"in_container"`
	Workspace      string `json:"workspace"`
	DataDir        string `json:"data_dir"`
	DataShared     bool   `json:"data_shared"`
	LauncherOrigin string `json:"launcher_origin"`
	LauncherSource string `json:"launcher_source"`
	ProjectPath    string `json:"project_path"`
	ProjectExists  bool   `json:"project_exists"`
	ProjectInForce bool   `json:"project_in_force"`
	EditPath       string `json:"edit_path"`
	EditDurability string `json:"edit_durability"`
	// LoadedExists answers the question `loaded_path` on its own cannot:
	// whether the file named there is actually on disk. A fresh home has a
	// perfectly resolvable path holding nothing, and a consumer that read
	// loaded_path as "this file is in force" would report a config that does
	// not exist. It is the same fact `layers` reports in its EXISTS column for
	// the user row, and it is read from the same LayerInfo — the two verbs
	// cannot disagree.
	//
	// It is LAST rather than next to loaded_path so every field this payload
	// already had keeps its position in the printed document.
	LoadedExists bool `json:"loaded_exists"`
}

// configWherePayload builds the --json payload. `layer` is the layer whose
// bytes the loaded path holds, which inside a late-podman run is the project
// file staged under the user file's name — the distinction the command exists
// to make.
func configWherePayload(env configenv.Environment) configWhereJSON {
	edit, editDur := env.EditThis()
	project, _ := env.Layer(configenv.LayerProject)
	return configWhereJSON{
		SchemaVersion:  1,
		LoadedPath:     env.LoadedPath,
		Layer:          string(configLoadedLayer(env)),
		Durability:     string(env.Durability),
		Scope:          configScope,
		InContainer:    env.InContainer,
		Workspace:      env.Workspace,
		DataDir:        env.DataDir,
		DataShared:     env.DataShared,
		LauncherOrigin: env.LauncherOrigin,
		LauncherSource: env.LauncherSourcePath,
		ProjectPath:    env.ProjectPath,
		ProjectExists:  env.ProjectExists,
		ProjectInForce: project.InForce,
		EditPath:       edit,
		EditDurability: string(editDur),
		LoadedExists:   configLoadedExists(env),
	}
}

// configLoadedExists reports whether the file `where` names as loaded exists.
//
// It reads the answer out of the layer evidence configenv already gathered —
// the user layer is the layer whose path IS LoadedPath — rather than stat-ing
// the path again here, so `where` and the EXISTS column of `layers` are the
// same measurement and cannot diverge over one file. A run with no config
// directory has no path to exist, which is false and not a third state: the
// prose for that case is configWhereNote's, and it outranks this one.
func configLoadedExists(env configenv.Environment) bool {
	if env.LoadedPath == "" {
		return false
	}
	user, ok := env.Layer(configenv.LayerUser)
	return ok && user.Exists
}

// configLoadedLayer names the layer that supplies the loaded file's settings.
// The container layer is skipped: it shares the user layer's path inside a run
// and answers "will this write survive", not "whose settings are these" —
// configenv.Environment.Summary applies the same rule.
func configLoadedLayer(env configenv.Environment) configenv.Layer {
	for _, li := range env.Layers {
		if li.InForce && li.Layer != configenv.LayerContainer {
			return li.Layer
		}
	}
	return configenv.LayerUser
}

// writeConfigWhere renders the human report: what was loaded, whether that file
// is real, the scope of what was loaded, the file to open, the workspace and its
// project file, and one sentence about the catch that applies right now.
//
// The existence line is printed only when the file is MISSING, which is both
// the one case where the answer is news and the one case where printing
// `loaded: <path>` alone is a false statement: on a fresh home the path
// resolves perfectly and nothing is there, so every value late will use is a
// built-in default. Existing files keep the wording they have always had.
// Everything else stays one line per fact.
func writeConfigWhere(w io.Writer, env configenv.Environment) {
	loaded := env.LoadedPath
	if loaded == "" {
		loaded = "none — no config directory could be resolved"
	}
	project := env.ProjectPath
	if project == "" {
		project = "none"
	}
	edit, editDur := env.EditThis()
	fmt.Fprintf(w, "loaded:  %s (%s, %s)\n", loaded, configLoadedLayer(env), env.Durability)
	if env.LoadedPath != "" && !configLoadedExists(env) {
		// Named on its own line rather than appended to `loaded:` so the path
		// stays the thing a script can cut; the command to fix it is part of
		// the sentence, because "there is no file" without a next step is half
		// an answer.
		fmt.Fprint(w, "exists:  no — nothing at that path yet, so late runs on its built-in defaults; create one with: late config edit\n")
	}
	fmt.Fprintf(w, "scope:   %s\n", configScopeLine)
	fmt.Fprintf(w, "edit:    %s (%s)\n", edit, editDur)
	fmt.Fprintf(w, "workspace: %s   project config: %s\n", env.Workspace, project)
	fmt.Fprintf(w, "note:    %s\n", configWhereNote(env))
}

// configWhereNote picks the one sentence worth reading. Order matters: the
// throwaway case outranks everything because it is the only one where a
// successful write is a lie, and the unresolvable-directory case has to come
// before the read-only one — with no config directory there is nothing to
// probe, which configenv records as "not writable" and would otherwise read as
// "your config is mounted read-only".
func configWhereNote(env configenv.Environment) string {
	switch {
	case env.LoadedPath == "":
		return "no config directory could be resolved, so late runs entirely on built-in defaults"
	case env.Durability == configenv.EphemeralCopy:
		return "the config here is a copy late-podman re-stages each run; write the workspace file instead"
	case env.Durability == configenv.ReadOnlyMount:
		return "this config rejects writes, so saving from late or by hand fails until the mount or its permissions change"
	case configLoadedLayer(env) == configenv.LayerProject:
		return fmt.Sprintf("%s is NOT consulted by this container: late-podman stages %s as the config.json it loads", env.LoadedPath, env.ProjectPath)
	case env.ProjectPath != "":
		return fmt.Sprintf("late reads only the loaded file; %s takes effect only when late-podman stages it into a container", env.ProjectPath)
	default:
		return "late reads only the loaded file"
	}
}

// configLayersJSON is the machine-readable form of `layers`. The environment
// block is the `where` payload verbatim so one --json consumer can read both
// verbs without reconciling two spellings of the same facts.
type configLayersJSON struct {
	SchemaVersion int               `json:"schema_version"`
	Environment   configWhereJSON   `json:"environment"`
	Layers        []configLayerJSON `json:"layers"`
	UnknownKeys   []string          `json:"unknown_keys"`
	DriftKeys     int               `json:"drift_keys"`
	// UnknownKeysError carries the probe failure instead of leaving an empty
	// list to imply "no unknown keys": a config.json that cannot be parsed is
	// exactly the file most likely to be holding a doomed key. It is an extra
	// field rather than a value in unknown_keys so a consumer's list stays a
	// list of keys.
	UnknownKeysError string `json:"unknown_keys_error,omitempty"`
}

// configLayerJSON is one row of the layer table. Mode and mtime are strings
// because that is how a filesystem reports them and a number would just be
// re-formatted by whoever reads it; both are empty for a layer whose file is
// absent.
type configLayerJSON struct {
	Layer      string `json:"layer"`
	Path       string `json:"path"`
	Exists     bool   `json:"exists"`
	Mode       string `json:"mode"`
	MTime      string `json:"mtime"`
	Size       int64  `json:"size"`
	Hash       string `json:"hash"`
	Writable   bool   `json:"writable"`
	InForce    bool   `json:"in_force"`
	ShadowedBy string `json:"shadowed_by"`
}

// writeConfigLayers implements `late config layers`. It returns 1 only when a
// layer file that exists could not be parsed — the table itself is still
// printed, because a config that cannot be read is precisely what the table is
// for.
func writeConfigLayers(out, errOut io.Writer, env configenv.Environment, asJSON bool) int {
	// The notes below the table are computed first in the text form too, so
	// the exit code reflects a parse failure without suppressing any row.
	driftKeys, driftErr := configDriftKeys(env)
	unknownKeys, unknownErr := appconfig.UnknownTopLevelKeys()
	driftCount := len(driftKeys)
	if driftErr != nil {
		driftCount = 0
	}

	if asJSON {
		payload := configLayersJSON{
			SchemaVersion: 1,
			Environment:   configWherePayload(env),
			Layers:        configLayerPayloads(env),
			UnknownKeys:   unknownKeys,
			DriftKeys:     driftCount,
		}
		if payload.UnknownKeys == nil {
			// [] rather than null: a consumer iterating unknown_keys must not
			// have to special-case "the probe found nothing" from "the probe
			// was skipped".
			payload.UnknownKeys = []string{}
		}
		if unknownErr != nil {
			payload.UnknownKeysError = unknownErr.Error()
		}
		return writeConfigJSON(out, errOut, payload)
	}

	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "LAYER\tIN FORCE\tWRITABLE\tEXISTS\tMODE\tMTIME\tSIZE\tSHA\tPATH")
	for _, li := range env.Layers {
		mode, mtime := configValueUnset, configValueUnset
		if li.Exists {
			mode = li.Mode.Perm().String()
			mtime = li.ModTime.Format(configMtimeLayout)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n",
			li.Layer, configYesNo(li.InForce), configYesNo(li.Writable), configYesNo(li.Exists),
			mode, mtime, li.Size, configDashIfEmpty(li.Hash), li.Path)
	}
	tw.Flush()

	// Notes, in decreasing order of "this explains the whole run":
	// how the config arrived, then what shadows what, then how far apart the
	// two files have drifted, then what a save would drop.
	if container, ok := env.Layer(configenv.LayerContainer); ok && container.Explain != "" {
		fmt.Fprintf(out, "how this run got its config: %s\n", container.Explain)
	}
	if env.ProjectShadowing {
		fmt.Fprintf(out, "shadowed: %s is not consulted while %s exists\n", env.LoadedPath, env.ProjectPath)
	}
	switch {
	case driftErr != nil:
		// Honest, not optimistic: "drift: unavailable" instead of silence,
		// which would read as "both files agree".
		fmt.Fprintf(out, "drift: unavailable (%v)\n", driftErr)
	case driftCount > 0:
		fmt.Fprintf(out, "drift: %d top-level keys differ between user and project\n", driftCount)
		// The count without a next step is only half an answer, and the number
		// IS the row count of the diff it names (configDriftKeys calls
		// buildLayerChanges), so the two verbs can never disagree about it.
		fmt.Fprintln(out, "run: late config diff")
	}
	if unknownErr != nil {
		fmt.Fprintf(out, "unknown keys: unavailable (%v)\n", unknownErr)
	} else if len(unknownKeys) > 0 {
		fmt.Fprintf(out, "unknown keys: %s (saving config.json drops them)\n", strings.Join(unknownKeys, ", "))
	}
	if driftErr != nil {
		return 1
	}
	return 0
}

// configLayerPayloads renders every layer this run can describe.
func configLayerPayloads(env configenv.Environment) []configLayerJSON {
	rows := make([]configLayerJSON, 0, len(env.Layers))
	for _, li := range env.Layers {
		row := configLayerJSON{
			Layer:      string(li.Layer),
			Path:       li.Path,
			Exists:     li.Exists,
			Writable:   li.Writable,
			InForce:    li.InForce,
			ShadowedBy: string(li.ShadowedBy),
			Size:       li.Size,
			Hash:       li.Hash,
		}
		if li.Exists {
			row.Mode = li.Mode.Perm().String()
			row.MTime = li.ModTime.Format(time.RFC3339)
		}
		rows = append(rows, row)
	}
	return rows
}

// configDriftKeys names the top-level keys on which the user file and the
// project file disagree: keys present in one and absent from the other, plus
// keys whose values differ. A layer that does not exist, or a pair of paths that
// are the same file, means "no drift to report" with no error.
//
// It delegates the comparison to buildLayerChanges rather than owning one.
// That is not laziness: `layers` used to compare with json.Compact while
// `late config diff` compared with a canonical re-encode, and the two rules
// disagree about a value whose NESTED object was re-ordered — so `layers`
// printed "drift: 1 … run: late config diff" and the command it named answered
// that the files agree. A tool that contradicts itself inside one screen is
// worse than either rule on its own, and the fix is not to pick a side but to
// have ONE notion of "different", which is the one the diff owns
// (configValueEqual, i.e. decode-and-re-encode). The count is now literally the
// row count of the diff the hint tells the user to run.
func configDriftKeys(env configenv.Environment) ([]string, error) {
	if env.LoadedPath == "" || env.ProjectPath == "" || env.LoadedPath == env.ProjectPath {
		return nil, nil
	}
	userValues, err := configenv.RawLayerValues(env.LoadedPath)
	if err != nil {
		// The user layer is the one late loads: only its own absence is
		// ordinary, so report anything else rather than claim agreement.
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	projectValues, err := configenv.RawLayerValues(env.ProjectPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}

	changes := buildLayerChanges(userValues, projectValues, nil, false)
	if len(changes) == 0 {
		return nil, nil
	}
	differing := make([]string, 0, len(changes))
	for _, change := range changes {
		differing = append(differing, change.Key)
	}
	// buildLayerChanges already sorts by key and never repeats one, so no
	// de-dup or sort is needed here — and adding one would only hide the fact
	// that the row list IS the answer.
	return differing, nil
}

func configYesNo(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}

func configDashIfEmpty(s string) string {
	if s == "" {
		return configValueUnset
	}
	return s
}

// configUserView is `show`'s read-only view of the layer `late` loads. cfg is
// nil when no config.json exists: the Resolve* helpers are nil-safe and return
// the built-in defaults, which is exactly the answer for a machine with no
// config — and the reason this package never calls LoadConfig (which would
// write a default file here).
type configUserView struct {
	cfg    *appconfig.Config
	raw    map[string]json.RawMessage
	path   string
	exists bool
}

// loadConfigUserView reads the user layer by hand. A parse failure is fatal to
// the verb (exit 1): guessing at a half-parsed config is how an inspector
// starts printing values late never applies.
func loadConfigUserView(errOut io.Writer) (configUserView, int) {
	env := configenv.Detect()
	view := configUserView{path: env.LoadedPath}
	if env.LoadedPath == "" {
		return view, 0 // nothing resolvable: everything is a default, which is a reportable answer
	}
	content, err := os.ReadFile(env.LoadedPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return view, 0
		}
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return view, 1
	}
	view.exists = true
	if len(bytes.TrimSpace(content)) == 0 {
		// An empty file is in force and says nothing, so every value is a
		// default. LoadConfig calls this a parse error; an inspector still has
		// to answer, and what it answers is "the file is empty".
		view.cfg = &appconfig.Config{}
		view.raw = map[string]json.RawMessage{}
		return view, 0
	}
	var cfg appconfig.Config
	if err := json.Unmarshal(content, &cfg); err != nil {
		fmt.Fprintf(errOut, "Error: failed to parse %s: %v\n", env.LoadedPath, err)
		return view, 1
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(content, &raw); err != nil {
		// Unreachable after the typed decode succeeded, but a map decode is a
		// separate step and a top-level value that is not an object would
		// otherwise leave `show` reporting an empty file.
		fmt.Fprintf(errOut, "Error: failed to parse %s: %v\n", env.LoadedPath, err)
		return view, 1
	}
	view.cfg = &cfg
	view.raw = raw
	return view, 0
}

// configResolvedKeys are the keys whose EFFECTIVE value comes from an
// appconfig.Resolve* helper — i.e. every key with validation, fallback or
// combination semantics — in the order `late config show` prints them. The
// compaction surface is the whole point of this command right now (it is the
// setting family with the most knobs and the least visibility), and these are
// also the only keys whose printed value can differ from what config.json
// literally says, which is the difference between an inspector and a cat.
var configResolvedKeys = []string{
	"compaction-mode",
	"compaction-threshold",
	"compaction-threshold-percent",
	"compaction-thresholds",
	"compaction-backend",
	"compaction-max-elide-percent",
	"compaction-protected-floor",
	"compaction-protected-roles",
	"compaction-injection-threshold-percent",
	"compaction-gate-on",
	"compaction-retrieval",
	"compaction-profile",
	"compaction-quarantine-rejected",
	"jev-autocompact",
	"jev-autocompact-percent",
}

// configShowEntry is one reported key: the value late will act on, where it
// came from, and the resolver's warning when it has one.
type configShowEntry struct {
	Key     string
	Value   string
	Layer   string
	Path    string
	Source  string
	Warning string
}

// configShowEntryJSON is the machine-readable entry. Values are strings for
// every type so masking can be uniform: a bool-shaped secret has to be as
// impossible to leak as a string-shaped one, and a consumer that wants a type
// can read the schema for the key.
type configShowEntryJSON struct {
	Key     string `json:"key"`
	Value   string `json:"value"`
	Layer   string `json:"layer"`
	Path    string `json:"path"`
	Warning string `json:"warning,omitempty"`
}

// configShowJSON is the machine-readable form of `show`.
type configShowJSON struct {
	SchemaVersion int                   `json:"schema_version"`
	ConfigPath    string                `json:"config_path"`
	ConfigExists  bool                  `json:"config_exists"`
	Keys          []configShowEntryJSON `json:"keys"`
}

// runConfigShow implements `late config show [key ...] [--json]`.
func runConfigShow(out, errOut io.Writer, keys []string, asJSON bool) int {
	view, code := loadConfigUserView(errOut)
	if code != 0 {
		return code
	}

	// Unknown keys are all rejected before anything is printed: half a report
	// followed by an error sends the reader hunting through output they should
	// not have trusted.
	if !configKnownKeyGate(errOut, keys) {
		return 1
	}

	entries := configShowEntries(view, keys)

	if asJSON {
		payload := configShowJSON{SchemaVersion: 1, ConfigPath: view.path, ConfigExists: view.exists, Keys: make([]configShowEntryJSON, 0, len(entries))}
		for _, e := range entries {
			payload.Keys = append(payload.Keys, configShowEntryJSON{
				Key: e.Key, Value: e.Value, Layer: e.Layer, Path: e.Path, Warning: e.Warning,
			})
		}
		return writeConfigJSON(out, errOut, payload)
	}

	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "KEY\tVALUE\tSOURCE")
	for _, e := range entries {
		// The warning rides on the same line as the value it qualifies: split
		// across lines it would be attributed to whichever key a reader's eye
		// lands on.
		fmt.Fprintf(tw, "%s\t%s\t%s", e.Key, e.Value, e.Source)
		if e.Warning != "" {
			fmt.Fprintf(tw, "\twarning: %s", e.Warning)
		}
		fmt.Fprintln(tw)
	}
	tw.Flush()
	return 0
}

// configShowEntries resolves the effective value and the source layer for the
// keys a surface reports: an empty key list means the resolved compaction keys
// in configResolvedKeys order, anything else is reported verbatim (the caller
// has already put unknown names through configKnownKeyGate). One function
// because two surfaces — `late config show` and the interactive menu's Keys
// step (config_menu.go) — must answer "what is this key's value and where does
// it come from" with the same bytes, and a second copy of this three-line loop
// is exactly how a masked value in one view and an unmasked one in another get
// written.
//
// It reads only the view it is handed: no disk, no Detect, no config load.
func configShowEntries(view configUserView, keys []string) []configShowEntry {
	reported := keys
	if len(reported) == 0 {
		reported = append([]string(nil), configResolvedKeys...)
	}
	entries := make([]configShowEntry, 0, len(reported))
	for _, key := range reported {
		entries = append(entries, view.entryForKey(key))
	}
	return entries
}

// configKnownKeyGate rejects key names the Config struct does not declare,
// printing every bad one plus a did-you-mean, and returns false when anything
// was rejected — the caller then returns 1 without printing a report.
//
// It is shared by `show` and `diff` so the two verbs cannot disagree about what
// a key name means: silently selecting nothing is worse than refusing, because
// "no changes" and "you asked about a key that does not exist" would otherwise
// look identical. A key that exists only in a config file — one late does not
// declare — is still diffable; it just has to be reached without --key, and
// `diff --json` lists such keys under unknown_on_either_side.
func configKnownKeyGate(errOut io.Writer, keys []string) bool {
	if len(keys) == 0 {
		return true
	}
	known := appconfig.KnownConfigKeys()
	knownSet := make(map[string]bool, len(known))
	for _, key := range known {
		knownSet[key] = true
	}
	bad := false
	for _, key := range keys {
		if knownSet[key] {
			continue
		}
		bad = true
		fmt.Fprintf(errOut, "unknown config key %q\n", key)
		if suggestions := configKeySuggestions(key, known); len(suggestions) > 0 {
			fmt.Fprintf(errOut, "did you mean: %s?\n", strings.Join(suggestions, ", "))
		}
	}
	return !bad
}

// entryForKey reports the effective value of one key. Resolved keys go through
// the same Resolve* helper the TUI uses, so `show` can never advertise a value
// late would not act on; any other declared key is read from the raw file,
// which makes non-compaction settings visible without adding a struct field
// per key — and, because the raw bytes are what the file holds, shows values a
// typed decode would have hidden. Both paths mask secrets.
func (v configUserView) entryForKey(key string) configShowEntry {
	layer, path, source := v.sourceFor(key)
	entry := configShowEntry{Key: key, Layer: layer, Path: path, Source: source}
	if value, warning, ok := configResolveValue(v.cfg, key); ok {
		entry.Value = value
		entry.Warning = warning
		return entry
	}
	raw, ok := v.raw[key]
	if !ok {
		// Declared, not present: the dash and the source together say
		// "nothing sets this", which an empty cell could only imply.
		entry.Value = configValueUnset
		return entry
	}
	entry.Value = configMaskedValue(key, raw)
	return entry
}

// sourceFor says where a key's value comes from. Three answers, because the
// question has three real answers: there is no file at all, the in-force file
// states this key, or the in-force file exists and stays silent about it.
// Path stays set for the last one — it is still the file to edit.
func (v configUserView) sourceFor(key string) (layer, path, source string) {
	switch {
	case !v.exists:
		return "default", "", "default (no config.json)"
	case v.raw[key] != nil:
		return configScope, v.path, configScope + " " + v.path
	default:
		return "default", v.path, "default (key absent)"
	}
}

// configResolveValue maps a key onto its resolver, returning ok=false for keys
// with no resolution semantics at all. Values are rendered as strings.
func configResolveValue(cfg *appconfig.Config, key string) (value string, warning string, ok bool) {
	switch key {
	case "compaction-mode":
		v, w := appconfig.ResolveCompactionMode(cfg)
		return v, w, true
	case "compaction-threshold":
		// flagValue 0 means "the -compaction-threshold flag was not passed",
		// which is the only honest input for an inspector that never parses the
		// root flags: 0 is the resolver's own unset sentinel.
		v, w := appconfig.ResolveCompactionScoreThreshold(cfg, 0)
		return strconv.FormatFloat(v, 'g', -1, 64), w, true
	case "compaction-threshold-percent":
		v, w := appconfig.ResolveCompactionThreshold(cfg)
		return strconv.Itoa(v), w, true
	case "compaction-thresholds":
		v, w := appconfig.ResolveCompactionThresholds(cfg)
		return configFormatFloatMap(v), w, true
	case "compaction-backend":
		// "" is a real effective value here: the env-based resolution
		// (JEV_API / auto-detection) stays in charge, which a blank cell would
		// read as "nothing".
		v, w := appconfig.ResolveCompactionBackend(cfg)
		if v == "" {
			v = "(env)"
		}
		return v, w, true
	case "compaction-max-elide-percent":
		v, w := appconfig.ResolveCompactionMaxElidePercent(cfg)
		return strconv.Itoa(v), w, true
	case "compaction-protected-floor":
		v, w := appconfig.ResolveCompactionProtectedFloor(cfg)
		return strconv.Itoa(v), w, true
	case "compaction-protected-roles":
		v, w := appconfig.ResolveCompactionProtectedRoles(cfg)
		if len(v) == 0 {
			return configValueUnset, w, true
		}
		return strings.Join(v, ", "), w, true
	case "compaction-injection-threshold-percent":
		v, w := appconfig.ResolveCompactionInjectionThresholdPercent(cfg)
		return strconv.Itoa(v), w, true
	case "compaction-gate-on":
		v, w := appconfig.ResolveCompactionGateOn(cfg)
		return v, w, true
	case "compaction-retrieval":
		v, w := appconfig.ResolveCompactionRetrieval(cfg)
		return strconv.FormatBool(v), w, true
	case "compaction-profile":
		v, w := appconfig.ResolveCompactionProfile(cfg)
		return strconv.FormatBool(v), w, true
	case "compaction-quarantine-rejected":
		// nil means the reference default of true, which is a value the user
		// needs to see — printing "-" would imply no default.
		if v := appconfig.ResolveCompactionQuarantineRejected(cfg); v != nil {
			return strconv.FormatBool(*v), "", true
		}
		return "true (default)", "", true
	case "jev-autocompact":
		enabled, _, _ := appconfig.ResolveAutocompact(cfg)
		return strconv.FormatBool(enabled), "", true
	case "jev-autocompact-percent":
		_, percent, w := appconfig.ResolveAutocompact(cfg)
		// The warning is about the percent, so it is attached to this line
		// only — printing it twice (once per key ResolveAutocompact answers)
		// would read as two separate problems.
		return strconv.Itoa(percent), w, true
	case "compaction-handoff-percent":
		v, w := appconfig.ResolveCompactionHandoffPercent(cfg)
		return strconv.Itoa(v), w, true
	case "compaction-min-freed-percent":
		// Resolvable but deliberately NOT in configResolvedKeys: the key has no
		// /compaction editor row either (config-only, like
		// compaction-cache-guard), so it answers a named `show <key>` request
		// without joining the printed sweep.
		v, w := appconfig.ResolveCompactionMinFreedPercent(cfg)
		return strconv.Itoa(v), w, true
	case "compaction-cache-guard":
		econ, w := appconfig.ResolveCompactionCacheEconomics(cfg)
		return strconv.FormatBool(econ != nil), w, true
	case "compaction-pressure-percent":
		econ, w := appconfig.ResolveCompactionCacheEconomics(cfg)
		if econ == nil {
			return strconv.Itoa(compaction.DefaultPressurePercent), w, true
		}
		return strconv.Itoa(econ.EffectivePressurePercent()), w, true
	}
	return "", "", false
}

// configFormatFloatMap renders a map deterministically: map iteration order
// would otherwise make the same config print differently on two runs, and
// `late config show > before` then `show > after` would report a change that
// never happened.
func configFormatFloatMap(values map[string]float64) string {
	if len(values) == 0 {
		return configValueUnset
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf("%s=%s", key, strconv.FormatFloat(values[key], 'g', -1, 64)))
	}
	return strings.Join(parts, ", ")
}

// secretKeyFragments marks a key name as carrying a credential. The match is
// substring-based on purpose: it is cheap, it has no allow-list to maintain,
// and it fails closed — a name nobody thought of still gets masked when it
// contains one of these words.
var secretKeyFragments = []string{"key", "token", "secret", "password"}

// configIsSecretName reports whether a key name looks like a credential.
func configIsSecretName(name string) bool {
	lower := strings.ToLower(name)
	for _, fragment := range secretKeyFragments {
		if strings.Contains(lower, fragment) {
			return true
		}
	}
	return false
}

// configMaskSecret prints just enough of a credential to identify which one it
// is: the first four characters. Four is the shortest prefix that tells two
// "sk-…" keys apart and far too little of a key to be worth leaking. Anything
// eight characters or shorter is masked to a bare ellipsis, because on a short
// string a four-character prefix would be most of the secret.
func configMaskSecret(value string) string {
	runes := []rune(value)
	if len(runes) > 8 {
		return string(runes[:4]) + "…"
	}
	return "…"
}

// configMaskedValue renders one raw config value with every credential masked,
// including the credentials nested inside structures — a models[] entry's key
// field is as much a secret as top-level openai_api_key, and printing the
// array is the natural way to show "which models are configured".
func configMaskedValue(key string, raw json.RawMessage) string {
	var value any
	dec := json.NewDecoder(bytes.NewReader(raw))
	// UseNumber keeps 1e6 and 1000000 distinguishable: re-encoding through
	// float64 would silently rewrite a number the user typed.
	dec.UseNumber()
	if err := dec.Decode(&value); err != nil {
		// The value came out of a decoded map, so this is unreachable; printing
		// the literal bytes beats printing nothing, and an undecodable blob
		// cannot be a credential we can prove otherwise.
		value = string(raw)
	}
	if configIsSecretName(key) {
		return configRenderMasked(configMaskScalar(value))
	}
	return configRenderMasked(configMaskTree(value))
}

// configMaskTree walks a decoded JSON value and masks every string stored under
// a credential-shaped key name (which covers every models[] entry's "key").
func configMaskTree(value any) any {
	switch node := value.(type) {
	case map[string]any:
		for name, child := range node {
			if configIsSecretName(name) {
				node[name] = configMaskScalar(child)
				continue
			}
			node[name] = configMaskTree(child)
		}
		return node
	case []any:
		for i, child := range node {
			node[i] = configMaskTree(child)
		}
		return node
	}
	return value
}

// configMaskScalar masks whatever sits under a credential-shaped name. A
// non-string is masked wholesale: "we could not prove this is not a secret"
// must never print in the clear.
func configMaskScalar(value any) any {
	if text, ok := value.(string); ok {
		return configMaskSecret(text)
	}
	return "…"
}

// configRenderMasked turns a (masked) decoded value back into printable text:
// a bare string for strings — nobody wants to see quotes around a model name —
// and compact JSON for anything structured.
func configRenderMasked(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	// EscapeHTML off so a URL query (& → \u0026) stays readable; masking has
	// already happened, so nothing unsafe can ride through unescaped.
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return fmt.Sprint(value)
	}
	return strings.TrimRight(buf.String(), "\n")
}

// configMaxSuggestionDistance is the largest edit distance still worth
// proposing. It re-declares internal/config's models_entry_keys.go constant —
// whose closestMatch/levenshtein pair is unexported — because exporting eleven
// lines of edit distance would widen the config package's API for no benefit,
// and because a did-you-mean list has to stay short enough to read.
const configMaxSuggestionDistance = 3

// configMaxSuggestions caps the did-you-mean list: the top hit is the useful
// one, and a screenful of near misses is a search result, not a suggestion.
const configMaxSuggestions = 3

// configKeySuggestions returns the candidates tied at the smallest edit
// distance to target, at most configMaxSuggestionDistance away, in the order
// candidates arrive (appconfig.KnownConfigKeys() is sorted, so ties come out
// alphabetically). Empty means nothing is close enough to be worth claiming.
func configKeySuggestions(target string, candidates []string) []string {
	best := configMaxSuggestionDistance + 1
	for _, candidate := range candidates {
		if distance := configLevenshtein(target, candidate); distance < best {
			best = distance
		}
	}
	if best > configMaxSuggestionDistance {
		return nil
	}
	var suggestions []string
	for _, candidate := range candidates {
		if configLevenshtein(target, candidate) != best {
			continue
		}
		suggestions = append(suggestions, candidate)
		if len(suggestions) == configMaxSuggestions {
			break
		}
	}
	return suggestions
}

// configLevenshtein is the standard edit distance over runes.
func configLevenshtein(a, b string) int {
	ar, br := []rune(a), []rune(b)
	if len(ar) == 0 {
		return len(br)
	}
	if len(br) == 0 {
		return len(ar)
	}
	prev := make([]int, len(br)+1)
	curr := make([]int, len(br)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ar); i++ {
		curr[0] = i
		for j := 1; j <= len(br); j++ {
			cost := 1
			if ar[i-1] == br[j-1] {
				cost = 0
			}
			curr[j] = min(min(curr[j-1]+1, prev[j]+1), prev[j-1]+cost)
		}
		prev, curr = curr, prev
	}
	return prev[len(br)]
}
