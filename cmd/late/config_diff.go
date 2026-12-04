// config_diff.go implements `late config diff` plus the change computation the
// `late config sync` dry-run shares with it (slice 2).
//
// THE INVARIANT, stated once because everything here follows from it: the
// preview a user reads must be exactly what `sync` would do, or the preview is
// a guess. So diff owns no comparison logic of its own — it resolves the two
// layers, calls buildLayerChanges, and hands the result to renderChanges; sync
// (next step) calls the SAME two functions and adds only its own write-side
// warnings. A third surface that "knows what would change" is a bug: the plan in
// Step 10 renders through renderChanges for the same reason.
//
// Two further rules:
//
//   - buildLayerChanges takes no writer, no Environment and no path: it is a
//     pure function over map[string]json.RawMessage, so a test can pin "these
//     two value sets produce exactly these changes" without a CLI, and sync
//     cannot drift from diff by re-reading the filesystem differently.
//     renderChanges takes an io.Writer and nothing else — it is a renderer over
//     its arguments, never a second computation.
//   - Values travel already masked. Masking happens once, in configMaskedValue
//     (shared with `show`), so no rendering path can print a credential that
//     the inspector would hide — and no rendering path can widen what is
//     masked either.
//
// Like the rest of `late config`, nothing here calls appconfig.LoadConfig,
// which CREATES a default config.json when the file is missing: reads go
// through configenv.RawLayerValues.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"

	appconfig "late/internal/config"
	"late/internal/configenv"
)

// configLayerEffective is the fourth layer word, spelled here rather than in
// configenv because it names no file of its own: it is the file configenv
// already reported as loaded, seen from the point of view of "what this run
// actually applies". Inside a late-podman run it is the project file staged
// under the user file's name — which is precisely why diff needs the word: it
// lets a user compare "what this run uses" against the host file, rather than
// only against paths.
const configLayerEffective = "effective"

// configLayerNames lists the layers diff (and sync) accept as --from/--to in
// the order the error message reads them. `container` is deliberately absent:
// it is the throwaway config of the run you are standing in, so it is neither a
// place to copy from (its settings are already in force) nor a place to copy to
// (a write there is discarded by `run --rm`). configenv keeps it as an
// inspection-only layer for the same reason.
var configLayerNames = []string{string(configenv.LayerUser), string(configenv.LayerProject), configLayerEffective}

// configLayerNamesHint is the tail every layer-name error carries, so the
// message is self-correcting: the valid words are printed by the failure that
// names the wrong one.
var configLayerNamesHint = "valid layers: " + strings.Join(configLayerNames, " | ")

// configLayerDefault is the pair `late config diff` uses with no flags, chosen
// for the promotion flow in the plan: the user file is what a host run applies,
// the project file is what the next container run will get, and "what would the
// container change about my settings?" is the question worth asking by default.
const (
	configLayerDefaultFrom = string(configenv.LayerUser)
	configLayerDefaultTo   = string(configenv.LayerProject)
)

// configChange is one key moving from one value to another. It is shared with
// the compaction setup plan so every "here is what would change" surface in
// late renders identically.
type configChange struct {
	Key string
	// Old is the value on the DESTINATION side — "-" when the key is absent
	// there, which is what makes "set" readable in a table.
	Old string
	// New is the value the source side has and the destination would receive,
	// "-" when the key must be REMOVED from the destination.
	New string
	// Action is "set" | "remove" | "change", the three things a write can do.
	Action string
	// Secret records that the value was masked, so a --json consumer can tell
	// "this cell is redacted" from "this cell is short".
	Secret bool
	// Rationale is the one-line reason a plan recommends the change. `diff`
	// leaves it empty (a diff has no opinion); the compaction setup plan fills
	// it in, and renderChanges prints it after the action comment.
	Rationale string
	// NewRaw is the exact JSON text config.json will hold for New, set only by
	// planners (never by file-to-file diff, which already has the raw value on
	// the source side). Renderers ignore it.
	//
	// It exists because Old/New are DISPLAY strings, and rendering is lossy in
	// both directions: compaction-gate-on displays bare `keep` while the file
	// holds `"keep"`, compaction-protected-roles displays the compact JSON array
	// `["change_site","evidence"]` while `config show` would print the same
	// value joined with commas, and a threshold printed from a float can carry
	// noise the comparison already hid. A writer that reconstructed a value
	// from New would have to re-guess that type — quoting `keep` as a number or
	// a bare word both produce a file config refuses to use — so the planner
	// states the bytes once, next to the text it prints. `json:"-"` keeps it out
	// of any payload: it is a write-side fact, and the JSON verbs
	// (configDiffChangeJSON) publish display values on purpose.
	NewRaw json.RawMessage `json:"-"`
}

// The three write actions. Constants because a typo in a comparison against a
// bare string literal would silently drop rows from the diff.
const (
	configActionSet    = "set"
	configActionRemove = "remove"
	configActionChange = "change"
)

// layerValues returns the raw top-level keys of one layer plus the absolute
// path it came from. The "effective" layer is the file configenv says this run
// loaded; "user" is LateConfigDir()/config.json; "project" is the workspace
// .late/podman-config.json. A missing file is an EMPTY set, not an error:
// "the other side has nothing" is a legitimate diff, and sync must be able to
// create a missing destination.
func layerValues(env configenv.Environment, layer string) (map[string]json.RawMessage, string, error) {
	var path string
	switch layer {
	case string(configenv.LayerUser), configLayerEffective:
		// The two words that name the file `late` loads. They resolve to the
		// same path on purpose and differ only in what the caller means by it:
		// "the user layer" is a role, "effective" is this run's answer.
		path = env.LoadedPath
	case string(configenv.LayerProject):
		path = env.ProjectPath
	default:
		// parseConfigLayer rejects every name the CLI can hand here, so this is
		// a caller that bypassed it (a future sync bug, not a user typo). Name
		// the layer rather than guess which flag produced it.
		return nil, "", unknownConfigLayerError("config layer", layer)
	}
	if path == "" {
		// No config directory (no XDG_CONFIG_HOME, no HOME) or no workspace:
		// there is no file to be missing, so there is no side to diff. Report
		// it rather than silently diffing an empty set against nothing, which
		// would print "already agree" about two files that were never named.
		return nil, "", fmt.Errorf("config layer %q has no file: no config directory or workspace could be resolved (set XDG_CONFIG_HOME or HOME)", layer)
	}
	values, err := configenv.RawLayerValues(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// Absent is a value, not a failure — see the doc comment.
			return map[string]json.RawMessage{}, path, nil
		}
		// A parse failure, a directory, a permission problem: the caller must
		// name the path and stop. Half a layer diffed is a wrong diff.
		return nil, path, err
	}
	return values, path, nil
}

// unknownConfigLayerError is the one wording for a layer name diff cannot use.
// It names the offending flag so `--to container` is not reported against
// `--from`.
func unknownConfigLayerError(flag, value string) error {
	if value == string(configenv.LayerContainer) {
		return fmt.Errorf("%s container is not a layer you can copy from or to: it is the config of the run you are standing in, which late-podman re-stages every run and --rm throws away. "+
			"Compare the files that outlive the run instead — %s", flag, configLayerNamesHint)
	}
	return fmt.Errorf("%s %q is not a config layer. %s", flag, value, configLayerNamesHint)
}

// parseConfigLayer validates one --from/--to value. An empty value is returned
// as "" so the caller can apply its own default (diff defaults from=user and
// to=project; sync will default the same way but refuses more, and that
// refusal belongs to sync).
func parseConfigLayer(flag, value string) (string, error) {
	switch value {
	case "":
		return "", nil
	case string(configenv.LayerUser), string(configenv.LayerProject), configLayerEffective:
		return value, nil
	default:
		return "", unknownConfigLayerError(flag, value)
	}
}

// buildLayerChanges returns the changes that would make `to` agree with `from`
// for the requested keys. keys empty => every key present on either side.
// onlyUnset => restrict to keys ABSENT from the destination (never overwrite).
// Values are compared on normalised bytes, so formatting, key order inside an
// object, and trailing newlines are not reported as changes. json.Compact alone
// is not enough for that promise — it preserves the order of keys nested inside
// a value — so configCanonicalValue decodes and re-encodes, which is what makes
// a re-indented or re-ordered file diff as the no-op it is.
//
// The result is sorted by key and carries no duplicates, so two runs over the
// same files print byte-identically (a diff whose row order moved would look
// like a different diff), and rows are only emitted for real differences —
// "no changes" is the honest answer for two files that agree.
func buildLayerChanges(from, to map[string]json.RawMessage, keys []string, onlyUnset bool) []configChange {
	names := keys
	if len(names) == 0 {
		names = configKeyUnion(from, to)
	}

	changes := make([]configChange, 0, len(names))
	seen := make(map[string]bool, len(names))
	for _, key := range names {
		if seen[key] {
			continue // --key given twice must not print the row twice
		}
		seen[key] = true

		fromRaw, inFrom := from[key]
		toRaw, inTo := to[key]
		switch {
		case inFrom && inTo:
			if onlyUnset {
				continue // the destination already has it: never overwrite
			}
			if configValueEqual(fromRaw, toRaw) {
				continue
			}
			changes = append(changes, configChange{
				Key:    key,
				Old:    configMaskedValue(key, toRaw),
				New:    configMaskedValue(key, fromRaw),
				Action: configActionChange,
				Secret: configValueIsSecret(key, fromRaw) || configValueIsSecret(key, toRaw),
			})
		case inFrom:
			// The destination lacks it: this is the one action --only-unset
			// keeps, and the reason a missing destination file is not an error.
			changes = append(changes, configChange{
				Key:    key,
				Old:    configValueUnset,
				New:    configMaskedValue(key, fromRaw),
				Action: configActionSet,
				Secret: configValueIsSecret(key, fromRaw),
			})
		case inTo:
			if onlyUnset {
				// Deleting is not "filling in what is unset". --only-unset is
				// the mode a user picks to be safe, so it never removes.
				continue
			}
			changes = append(changes, configChange{
				Key:    key,
				Old:    configMaskedValue(key, toRaw),
				New:    configValueUnset,
				Action: configActionRemove,
				Secret: configValueIsSecret(key, toRaw),
			})
		}
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Key < changes[j].Key })
	return changes
}

// configKeyUnion returns every key present on either side, sorted: the scope of
// a diff with no --key list. Unknown keys are included because they are exactly
// what a raw comparison exists to surface — a key late does not declare is a
// key the next SaveConfig drops, and a diff limited to declared fields could
// never tell you that.
func configKeyUnion(from, to map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(from)+len(to))
	for key := range from {
		keys = append(keys, key)
	}
	for key := range to {
		if _, ok := from[key]; !ok {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

// configValueEqual reports whether two raw values say the same thing.
//
// Comparison is on a canonical encoding — decode, re-encode with Go's
// key-sorted map marshalling — rather than on the file bytes: indentation,
// spacing, a trailing newline and the key order INSIDE a nested object are all
// layout, and reporting them as changes would train users to ignore the diff.
// Numbers are decoded with UseNumber so 1e6 and 1000000 stay distinguishable
// (configMaskedValue's comment is the reason: a re-formatted number is a
// rewritten value). An undecodable value falls back to its compact literal —
// both sides came from a file that already failed to parse, and the parse error
// is reported by the verb before any diff is printed.
func configValueEqual(a, b json.RawMessage) bool {
	return configCanonicalValue(a) == configCanonicalValue(b)
}

func configCanonicalValue(raw json.RawMessage) string {
	var value any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&value); err != nil {
		return configCompact(raw)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return configCompact(raw)
	}
	return strings.TrimRight(buf.String(), "\n")
}

// configCompact normalises insignificant whitespace. It is the FALLBACK inside
// configCanonicalValue for a value that will not decode at all — the canonical
// encoding is the comparison, and this only keeps an undecodable blob
// comparable with itself instead of degenerating to raw bytes that carry the
// file's indentation. Both sides of such a pair came from a file that already
// failed to parse, and the verb reports that parse error before printing any
// diff, so nothing here is a second notion of "different".
func configCompact(raw json.RawMessage) string {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err == nil {
		return buf.String()
	}
	return string(raw)
}

// configValueIsSecret reports whether rendering this value redacted something.
//
// A key name that looks like a credential is the obvious case. The subtler one
// is a structure with a credential inside it — models[] entries carry `key` —
// where the top-level name says nothing but configMaskTree still redacts. That
// is detected by comparing the masked render with the plain render of the SAME
// decoded value, which reports a redaction without inventing a second, wider
// list of secret-looking key names: masking itself is untouched.
func configValueIsSecret(key string, raw json.RawMessage) bool {
	if configIsSecretName(key) {
		return true
	}
	var value any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&value); err != nil {
		return false
	}
	return configRenderMasked(value) != configMaskedValue(key, raw)
}

// configValueRenderLimit is the longest single value renderChanges prints, in
// runes. tabwriter sizes a column to its widest cell, so one long value — an
// enabled_tools object, a thresholds map — stretches every row of the table and
// pushes the action comment (the part that says whether this is a set or a
// remove) off the end of a wrapped line. Truncating the DISPLAY keeps the table
// readable at any value size; the comparison that produced the row stays
// full-value, so a truncation can never hide a difference or invent one, and
// `--json` consumers keep the complete values (they read configChange, not this
// rendering). It is a package-level var rather than a literal so a test — or a
// future `--width`-style flag — can retune it in one place.
var configValueRenderLimit = 60

// truncateRenderedValue shortens one cell to limit runes, marking that it was
// shortened with a trailing ellipsis plus how many characters were dropped. A
// limit <= 0 means "no limit". The count is what makes the ellipsis honest:
// "…" alone cannot tell a value that is one character long from one that is a
// page.
func truncateRenderedValue(value string, limit int) string {
	if limit <= 0 {
		return value
	}
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	hidden := len(runes) - limit
	return string(runes[:limit]) + "… (+" + strconv.Itoa(hidden) + " chars)"
}

// renderChanges prints a change set the way every "here is what would change"
// surface in late prints it:
//
//	changes: user -> project (/repo/.late/podman-config.json)
//	  compaction-mode       enabled  ->  shadow            # set
//	  compaction-threshold  0.35     ->  -                 # remove
//	2 change(s)
//
// Values arrive masked from buildLayerChanges, so this function never sees a
// credential to hide and never gets to mask anything wider than the shared
// helper already did. The destination path is on the header line because it is
// the fact a user checks before running sync — "which file would this touch".
//
// Values are shortened to configValueRenderLimit runes for display only (see
// truncateRenderedValue); the row itself is never filtered or re-decided.
//
// With nothing to report it prints exactly one line, `no changes: <from> and
// <to> already agree`, and nothing else: scripts grep for that line, and a
// header or a count above it would make `grep -c` wrong.
func renderChanges(out io.Writer, changes []configChange, fromLayer, toLayer, toPath string) {
	if len(changes) == 0 {
		fmt.Fprintf(out, "no changes: %s and %s already agree\n", fromLayer, toLayer)
		return
	}
	fmt.Fprintf(out, "changes: %s -> %s (%s)\n", fromLayer, toLayer, toPath)
	// The same tabwriter geometry (0,4,2,space) as `layers` and `show`, so all
	// three read as one table. The action goes in the trailing comment cell,
	// which tabwriter never pads, so the value columns stay aligned.
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	for _, change := range changes {
		comment := change.Action
		if change.Rationale != "" {
			comment = change.Action + " — " + change.Rationale
		}
		fmt.Fprintf(tw, "  %s\t%s\t->\t%s\t# %s\n",
			change.Key,
			truncateRenderedValue(change.Old, configValueRenderLimit),
			truncateRenderedValue(change.New, configValueRenderLimit),
			comment)
	}
	tw.Flush()
	fmt.Fprintf(out, "%d change(s)\n", len(changes))
}

// configDiffOptions is the parsed argument list of `late config diff`.
type configDiffOptions struct {
	from      string
	to        string
	keys      []string
	onlyUnset bool
	asJSON    bool
}

// configStringList collects a repeatable --key flag.
type configStringList []string

func (l *configStringList) String() string { return strings.Join(*l, ",") }

func (l *configStringList) Set(value string) error {
	*l = append(*l, value)
	return nil
}

// parseConfigDiffArgs reads diff's flags. Unlike `show [key ...] --json`, diff
// takes no positionals, so flag.FlagSet can do the work (including --key=key
// and -key key spelling); the values are then validated by the verb, which is
// where the layer vocabulary and the unknown-key suggestion live.
func parseConfigDiffArgs(args []string) (configDiffOptions, error) {
	var opts configDiffOptions
	fs := flag.NewFlagSet("late config diff", flag.ContinueOnError)
	fs.SetOutput(io.Discard) // the verb reports failures in its own prose, not FlagSet's
	var keys configStringList
	fs.StringVar(&opts.from, "from", "", "source layer")
	fs.StringVar(&opts.to, "to", "", "destination layer")
	fs.Var(&keys, "key", "restrict the diff to this key (repeatable)")
	fs.BoolVar(&opts.onlyUnset, "only-unset", false, "only keys absent from the destination")
	fs.BoolVar(&opts.asJSON, "json", false, "machine-readable output")
	if err := fs.Parse(args); err != nil {
		return opts, fmt.Errorf("late config diff: %v", err)
	}
	if rest := fs.Args(); len(rest) > 0 {
		return opts, fmt.Errorf("late config diff: unexpected argument %q", rest[0])
	}
	// An explicit empty value (`--to=`) is a typo for a layer name, not a
	// request for the default: defaulting there would run a diff the user did
	// not ask for. An absent flag still gets the verb's default.
	for _, req := range []struct{ name, value string }{{"from", opts.from}, {"to", opts.to}} {
		if isConfigFlagSet(fs, req.name) && req.value == "" {
			return opts, fmt.Errorf("late config diff: --%s requires a layer name (%s)", req.name, strings.Join(configLayerNames, " | "))
		}
	}
	opts.keys = []string(keys)
	return opts, nil
}

// isConfigFlagSet reports whether the flag appeared at all, which is how an
// explicit empty value is told apart from an omitted flag.
func isConfigFlagSet(fs *flag.FlagSet, name string) bool {
	seen := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			seen = true
		}
	})
	return seen
}

// runConfigDiff implements `late config diff [--from LAYER] [--to LAYER]
// [--key K ...] [--only-unset] [--json]`.
//
// EXIT CODES, because they are the part a script depends on: 0 means the diff
// RAN — including when it found changes to report. A diff is a question, not a
// patch, and "these files differ" is a successful answer. 1 is reserved for the
// cases where no answer was possible: an unknown layer, an unknown key name, or
// a side whose file could not be parsed.
func runConfigDiff(out, errOut io.Writer, args []string) int {
	opts, err := parseConfigDiffArgs(args)
	if err != nil {
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return 1
	}
	fromLayer, err := parseConfigLayer("--from", defaultTo(opts.from, configLayerDefaultFrom))
	if err != nil {
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return 1
	}
	toLayer, err := parseConfigLayer("--to", defaultTo(opts.to, configLayerDefaultTo))
	if err != nil {
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return 1
	}

	env := configenv.Detect()
	// Both sides are read before anything is printed and before the --key
	// gate: a destination that cannot be parsed must fail on its own merits,
	// and a partial diff is never better than no diff.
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

	// A key name late does not declare is a typo or a stale muscle memory, and
	// `--key compaction-threshhold` selecting nothing would read as "these
	// files agree". Same gate `show` uses, same wording.
	if !configKnownKeyGate(errOut, opts.keys) {
		return 1
	}

	changes := buildLayerChanges(fromValues, toValues, opts.keys, opts.onlyUnset)

	if opts.asJSON {
		payload := configDiffJSON{
			SchemaVersion: 1,
			From:          fromLayer,
			FromPath:      fromPath,
			To:            toLayer,
			ToPath:        toPath,
			OnlyUnset:     opts.onlyUnset,
			Changes:       make([]configDiffChangeJSON, 0, len(changes)),
		}
		for _, change := range changes {
			payload.Changes = append(payload.Changes, configDiffChangeJSON{
				Key: change.Key, Old: change.Old, New: change.New, Action: change.Action, Secret: change.Secret,
			})
		}
		payload.UnknownOnEitherSide, payload.UnknownKeysError = configDiffUnknownKeys(env, fromPath, fromValues, toPath, toValues)
		return writeConfigJSON(out, errOut, payload)
	}

	renderChanges(out, changes, fromLayer, toLayer, toPath)
	return 0
}

// defaultTo applies a verb default to an absent flag value.
func defaultTo(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// configDiffJSON is the machine-readable form of `diff`. Field order is
// declaration order (encoding/json), which keeps the document diffable across
// releases, and it carries both paths because "which file would sync touch" is
// the question a caller is really asking.
type configDiffJSON struct {
	SchemaVersion       int                    `json:"schema_version"`
	From                string                 `json:"from"`
	FromPath            string                 `json:"from_path"`
	To                  string                 `json:"to"`
	ToPath              string                 `json:"to_path"`
	OnlyUnset           bool                   `json:"only_unset"`
	Changes             []configDiffChangeJSON `json:"changes"`
	UnknownOnEitherSide []string               `json:"unknown_on_either_side"`
	// UnknownKeysError carries a failed unknown-key probe instead of leaving an
	// empty list to imply "nothing unknown" — the same contract `layers` uses.
	UnknownKeysError string `json:"unknown_keys_error,omitempty"`
}

// configDiffChangeJSON is one change row. `rationale` is deliberately absent:
// diff states facts, and a consumer of a diff must never be handed a
// recommendation it might mistake for one.
type configDiffChangeJSON struct {
	Key    string `json:"key"`
	Old    string `json:"old"`
	New    string `json:"new"`
	Action string `json:"action"`
	Secret bool   `json:"secret"`
}

// configDiffUnknownKeys returns the sorted union of the keys each side carries
// that Config does not declare — the keys late does not understand, and hence
// the keys a save would drop. They are reported even though they are already
// visible as diff rows, because "unknown to late" is a property of the file,
// not of this comparison.
//
// For the user layer this is appconfig.UnknownTopLevelKeys() verbatim, which is
// authoritative and owns the known-key derivation. It reads exactly one path
// (LateConfigDir()/config.json), so it cannot answer for any other side; those
// get the identical comparison done here against appconfig.KnownConfigKeys().
// The second return is that probe's error text — never swallow it, because an
// empty list with a swallowed error claims "no unknown keys" about a file that
// could not be read at all.
func configDiffUnknownKeys(env configenv.Environment, fromPath string, fromValues map[string]json.RawMessage, toPath string, toValues map[string]json.RawMessage) ([]string, string) {
	var problems []string
	union := map[string]bool{}
	for _, side := range []struct {
		path   string
		values map[string]json.RawMessage
	}{{fromPath, fromValues}, {toPath, toValues}} {
		keys, err := configLayerUnknownKeys(env, side.path, side.values)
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

// configLayerUnknownKeys lists one layer's keys that are not Config json tags.
// See configDiffUnknownKeys for why only the user side can ask the probe.
func configLayerUnknownKeys(env configenv.Environment, path string, values map[string]json.RawMessage) ([]string, error) {
	if path != "" && path == env.LoadedPath {
		return appconfig.UnknownTopLevelKeys()
	}
	known := appconfig.KnownConfigKeys()
	knownSet := make(map[string]bool, len(known))
	for _, key := range known {
		knownSet[key] = true
	}
	var unknown []string
	for key := range values {
		if !knownSet[key] {
			unknown = append(unknown, key)
		}
	}
	sort.Strings(unknown)
	return unknown, nil
}
