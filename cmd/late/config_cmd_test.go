package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"late/internal/pathutil"
)

// These tests drive handleConfigCommand directly, with both writers captured,
// because the command's whole contract is what it prints and what it refuses to
// print (a model API key must not reach a terminal or a --json consumer).
//
// Config-home isolation lives here rather than being borrowed: cmd/late has no
// such helper today (the TUI tests that need one live in internal/tui), and
// every case below either asserts on the config home or asserts that it was NOT
// written to, so a test that leaked into the developer's ~/.config/late would
// be wrong twice over.

// configSandbox points every config-root lookup at a fresh temp dir and returns
// that root together with the config.json path `late` resolves inside it.
func configSandbox(t *testing.T) (root, loadedPath string) {
	t.Helper()

	root = t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("HOME", root)
	t.Setenv("APPDATA", root) // windows keeps all app state under AppData

	// The launcher's forwarded variables are pinned EMPTY, not merely unset:
	// configenv reads LATE_PODMAN_WORKSPACE as evidence of a launcher run, and
	// one inherited from the developer's shell would flip the project layer to
	// "in force" for every test in this file. Set-but-blank is what configenv
	// treats as absent, and t.Setenv cannot unset.
	t.Setenv("LATE_PODMAN_WORKSPACE", "")
	t.Setenv("LATE_PODMAN_CONFIG_ORIGIN", "")
	t.Setenv("LATE_PODMAN_CONFIG_SOURCE", "")

	configDir, err := pathutil.LateConfigDir()
	if err != nil {
		t.Fatalf("LateConfigDir(): %v", err)
	}
	if !filepath.IsAbs(configDir) || filepath.Dir(configDir) != filepath.Clean(root) {
		t.Fatalf("config home not isolated: %s did not resolve under %s", configDir, root)
	}
	return root, filepath.Join(configDir, "config.json")
}

// configRun is one handleConfigCommand invocation with both writers captured.
type configRun struct {
	code   int
	stdout string
	stderr string
}

// combined is everything the command emitted, for the assertions that something
// must appear NOWHERE (a leaked secret can surface on either stream).
func (r configRun) combined() string { return r.stdout + r.stderr }

func runConfigCommand(t *testing.T, args ...string) configRun {
	t.Helper()
	var out, errOut bytes.Buffer
	code := handleConfigCommand(args, &out, &errOut)
	return configRun{code: code, stdout: out.String(), stderr: errOut.String()}
}

// runConfigOK fails first if the verb errored, so a broken output assertion
// reads as an output problem instead of masking an exit code.
func runConfigOK(t *testing.T, args ...string) configRun {
	t.Helper()
	result := runConfigCommand(t, args...)
	if result.code != 0 {
		t.Fatalf("handleConfigCommand(%v) exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s",
			args, result.code, result.stdout, result.stderr)
	}
	return result
}

// writeConfigFile lands a fixture file (and its parent directories), failing
// the test rather than shrugging: a config that silently failed to write turns
// into a passing assertion about nothing.
func writeConfigFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("MkdirAll(%s): %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
}

// assertNoConfigWritten is the create-side-effect guard: `late config` dispatches
// before LoadConfig precisely so that inspecting the config cannot materialise
// one, and this walks the sandbox for any config.json at any depth.
func assertNoConfigWritten(t *testing.T, root string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && entry.Name() == "config.json" {
			return errors.New(path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("`late config` created a config file it was only asked about: %v", err)
	}
}

// configSandboxWorkspace makes a temp workspace the current directory, so the
// project layer of configenv.Detect() — which falls back to the process CWD —
// points at the fixture instead of at the repo the tests run in. t.Chdir also
// keeps these tests out of the parallel set, which matters because the CWD is
// process-wide state.
func configSandboxWorkspace(t *testing.T, workspace string) {
	t.Helper()
	t.Chdir(workspace)
}

// rowPattern matches one layer table row's leading LAYER and IN FORCE cells. It
// stops after the second cell so a workspace path containing spaces cannot
// shift the columns of the assertion.
func rowPattern(layer string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^` + layer + `\s+(\S+)\s+`)
}

// countPrefixLines counts the output lines starting with prefix, for the
// assertions that a report line appears exactly once.
func countPrefixLines(out, prefix string) int {
	count := 0
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, prefix) {
			count++
		}
	}
	return count
}

func TestConfigPathPrintsOnlyThePath(t *testing.T) {
	root, loadedPath := configSandbox(t)

	result := runConfigOK(t, "path")

	// Exact equality, not a trimmed compare: a header line, a trailing space or
	// two newlines would all still pass a trimmed check and would all break
	// `vi "$(late config path)"`.
	if result.stdout != loadedPath+"\n" {
		t.Fatalf("path output = %q, want exactly %q", result.stdout, loadedPath+"\n")
	}
	if result.stderr != "" {
		t.Errorf("path wrote to stderr: %q", result.stderr)
	}
	assertNoConfigWritten(t, root)
}

func TestConfigWhereOnFreshHome(t *testing.T) {
	root, loadedPath := configSandbox(t)

	result := runConfigOK(t, "where")
	out := result.stdout

	// A writable home must report a durable config — the answer that says a
	// write will still be there next run.
	if !strings.Contains(out, "durable") {
		t.Errorf("`where` on a writable home must report durability durable:\n%s", out)
	}
	if !strings.Contains(out, "scope:") {
		t.Errorf("`where` must report the scope line:\n%s", out)
	}
	if !strings.Contains(out, "loaded:  "+loadedPath) {
		t.Errorf("`where` must name the loaded path on the loaded line:\n%s", out)
	}
	if !strings.Contains(out, "edit:") || !strings.Contains(out, "note:") {
		t.Errorf("`where` must print the edit and note lines:\n%s", out)
	}
	// Fresh home: the path resolves and NOTHING lives there, so the report must
	// say so rather than let `loaded: <path>` read as "this file is in force".
	assertWhereAbsenceStated(t, out)
	// Six lines, no more: the five facts the report has always carried, plus the
	// one that says the file is missing. The where block is a screen, not a
	// report — and the missing file is the fact this screen most often gets
	// wrong.
	if got := strings.Count(strings.TrimRight(out, "\n"), "\n") + 1; got != 6 {
		t.Errorf("`where` printed %d lines on a fresh home, want 6:\n%s", got, out)
	}
	assertNoConfigWritten(t, root)
}

// whereAbsenceLine is the prefix of the line that states the loaded file is
// missing. It is a prefix rather than a full sentence so the wording can be
// improved without editing tests, while "one line, one fact" stays pinned.
const whereAbsenceLine = "exists:"

// assertWhereAbsenceStated asserts the absence is stated exactly once, that it
// says what is true about the values (defaults), and that it names the command
// that would create the file.
func assertWhereAbsenceStated(t *testing.T, out string) {
	t.Helper()

	line := ""
	if n := countPrefixLines(out, whereAbsenceLine); n != 1 {
		t.Errorf("the absence must be stated on exactly one line, found %d:\n%s", n, out)
	} else {
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, whereAbsenceLine) {
				line = l
			}
		}
	}
	if !strings.Contains(line, "no") {
		t.Errorf("the absence line must say the file is absent:\n%s", line)
	}
	if !strings.Contains(line, "default") {
		t.Errorf("the absence line must say what late runs on instead:\n%s", line)
	}
	if !strings.Contains(line, "late config edit") {
		t.Errorf("the absence line must name the command that would create a file:\n%s", line)
	}
}

// TestConfigWhereExistingFileUnchanged is the half the fix must not disturb: a
// file that IS there is still reported in the same five lines, with no
// absence sentence and no second reading of `loaded:`.
func TestConfigWhereExistingFileUnchanged(t *testing.T) {
	_, loadedPath := configSandbox(t)
	writeConfigFile(t, loadedPath, `{"theme":"gruvbox"}`)

	out := runConfigOK(t, "where").stdout

	if n := countPrefixLines(out, whereAbsenceLine); n != 0 {
		t.Errorf("a file that exists must not be reported as missing:\n%s", out)
	}
	if !strings.Contains(out, "loaded:  "+loadedPath) {
		t.Errorf("`where` must still name the loaded path:\n%s", out)
	}
	if got := strings.Count(strings.TrimRight(out, "\n"), "\n") + 1; got != 5 {
		t.Errorf("`where` printed %d lines for an existing file, want the original 5:\n%s", got, out)
	}
}

// TestConfigWhereJSONLoadedExists pins the machine-readable answer on both
// sides of the same path: a resolvable path is not a loaded file.
func TestConfigWhereJSONLoadedExists(t *testing.T) {
	_, loadedPath := configSandbox(t)

	fresh := decodeConfigJSON(t, runConfigOK(t, "where", "--json").stdout)
	if got, ok := fresh["loaded_exists"].(bool); !ok || got {
		t.Errorf("loaded_exists = %v on a fresh home, want false", fresh["loaded_exists"])
	}
	// The path is still reported: it is where a file WOULD be loaded from, and
	// dropping it would break every consumer that already reads it.
	if got, _ := fresh["loaded_path"].(string); got != loadedPath {
		t.Errorf("loaded_path = %q, want %q even when the file is absent", got, loadedPath)
	}

	writeConfigFile(t, loadedPath, `{"theme":"gruvbox"}`)
	written := decodeConfigJSON(t, runConfigOK(t, "where", "--json").stdout)
	if got, ok := written["loaded_exists"].(bool); !ok || !got {
		t.Errorf("loaded_exists = %v with a file present, want true", written["loaded_exists"])
	}
}

// TestConfigWhereAndLayersAgreeOnExistence keeps the two verbs that answer "is
// there a config?" telling one story about ONE fixture. `layers` has always
// said `exists: no`; `where` used to print only the path. Both are read here
// from the same sandbox rather than restating an expectation, so the pair
// cannot drift into two answers again.
func TestConfigWhereAndLayersAgreeOnExistence(t *testing.T) {
	_, loadedPath := configSandbox(t)

	for _, state := range []struct {
		name  string
		write bool
	}{
		{"absent", false},
		{"present", true},
	} {
		if state.write {
			writeConfigFile(t, loadedPath, `{"theme":"gruvbox"}`)
		}
		t.Run(state.name, func(t *testing.T) {
			where := decodeConfigJSON(t, runConfigOK(t, "where", "--json").stdout)
			layers := decodeConfigJSON(t, runConfigOK(t, "layers", "--json").stdout)

			user := layersRow(t, layers, "user")
			loadedExists, _ := where["loaded_exists"].(bool)
			rowExists, _ := user["exists"].(bool)
			if loadedExists != rowExists {
				t.Errorf("where says loaded_exists=%v while layers says user exists=%v", loadedExists, rowExists)
			}

			// And the TEXT of the two verbs agrees with their JSON: the absence
			// line is present exactly when the layers table's EXISTS cell for
			// the user row reads "no".
			text := runConfigOK(t, "where").stdout
			cell := layersTextCell(t, runConfigOK(t, "layers").stdout, "user", "EXISTS")
			if got := countPrefixLines(text, whereAbsenceLine) > 0; got != (cell == "no") {
				t.Errorf("where absence line present = %v, but the layers EXISTS cell reads %q:\n%s", got, cell, text)
			}
		})
	}
}

// decodeConfigJSON decodes one --json payload into a generic map, failing the
// test on anything a consumer could not read.
func decodeConfigJSON(t *testing.T, out string) map[string]any {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("--json output is not valid JSON (%v):\n%s", err, out)
	}
	return payload
}

// layersRow returns one layer's row of a `layers --json` payload.
func layersRow(t *testing.T, payload map[string]any, layer string) map[string]any {
	t.Helper()
	rows, _ := payload["layers"].([]any)
	for _, entry := range rows {
		row, _ := entry.(map[string]any)
		if name, _ := row["layer"].(string); name == layer {
			return row
		}
	}
	t.Fatalf("the layers payload has no %q row:\n%v", layer, payload)
	return nil
}

// layersTextCell returns one cell of one row of the text table, named by its
// header.
//
// The split is on runs of TWO OR MORE spaces rather than on whitespace: the
// table is drawn by text/tabwriter with padding 2, so a column separator is
// always at least two spaces while a value's own single spaces (a PATH under
// `Program Files`) survive — and splitting on whitespace alone would also break
// the header, whose "IN FORCE" is two words in one column.
func layersTextCell(t *testing.T, out, layer, column string) string {
	t.Helper()
	var headers []string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "LAYER") {
			headers = layersCellSplit(line)
			continue
		}
		if headers == nil || !strings.HasPrefix(line, layer+" ") {
			continue
		}
		cells := layersCellSplit(line)
		for i, header := range headers {
			if header == column && i < len(cells) {
				return cells[i]
			}
		}
		t.Fatalf("the layers table has no %q column:\n%s", column, out)
	}
	t.Fatalf("the layers table has no %q row:\n%s", layer, out)
	return ""
}

// layersCellSep is the column separator of a rendered table row: tabwriter
// pads every column by at least two spaces.
var layersCellSep = regexp.MustCompile(` {2,}`)

// layersCellSplit splits one rendered table row into its cells.
func layersCellSplit(line string) []string { return layersCellSep.Split(line, -1) }

func TestConfigWhereJSON(t *testing.T) {
	root, loadedPath := configSandbox(t)

	result := runConfigOK(t, "where", "--json")

	var payload map[string]any
	if err := json.Unmarshal([]byte(result.stdout), &payload); err != nil {
		t.Fatalf("`where --json` is not valid JSON (%v):\n%s", err, result.stdout)
	}
	if version, _ := payload["schema_version"].(float64); version != 1 {
		t.Errorf("schema_version = %v, want 1", payload["schema_version"])
	}
	editPath, _ := payload["edit_path"].(string)
	if editPath == "" {
		t.Error("edit_path must name the file to open even when no config exists yet")
	}
	// On a durable host the file to edit IS the loaded file; the interesting
	// cases (container copy, read-only mount) are configenv's to decide.
	if editPath != loadedPath {
		t.Errorf("edit_path = %q, want the loaded path %q on a durable host", editPath, loadedPath)
	}
	if path, _ := payload["loaded_path"].(string); path != loadedPath {
		t.Errorf("loaded_path = %q, want %q", path, loadedPath)
	}
	if scope, _ := payload["scope"].(string); scope != "user" {
		t.Errorf("scope = %q, want \"user\"", scope)
	}
	assertNoConfigWritten(t, root)
}

// TestConfigLayersProjectLayerOutsideContainer pins the answer that is easiest
// to get wrong: a repo carrying .late/podman-config.json does NOT have that
// file in force on a host run, because `late` only ever opens the user file —
// the launcher is what stages the project file, and there is no launcher here.
func TestConfigLayersProjectLayerOutsideContainer(t *testing.T) {
	_, loadedPath := configSandbox(t)
	workspace := t.TempDir()
	configSandboxWorkspace(t, workspace)
	writeConfigFile(t, loadedPath, `{"compaction-mode":"shadow","theme":"gruvbox"}`)
	projectPath := filepath.Join(workspace, ".late", "podman-config.json")
	writeConfigFile(t, projectPath, `{"compaction-mode":"enabled","openai_model":"other-model"}`)

	result := runConfigOK(t, "layers")
	out := result.stdout

	for _, want := range []string{"LAYER", "IN FORCE", "WRITABLE", "MODE", "MTIME", "SIZE", "SHA", "PATH"} {
		if !strings.Contains(out, want) {
			t.Errorf("`layers` header must contain %q:\n%s", want, out)
		}
	}
	userRow := rowPattern("user").FindStringSubmatch(out)
	projectRow := rowPattern("project").FindStringSubmatch(out)
	if userRow == nil || projectRow == nil {
		t.Fatalf("`layers` must show a user row and a project row:\n%s", out)
	}
	if projectRow[1] != "no" {
		t.Errorf("project layer IN FORCE = %q, want \"no\": late never reads the project file outside a late-podman run", projectRow[1])
	}
	if userRow[1] != "yes" {
		t.Errorf("user layer IN FORCE = %q, want \"yes\": it is the only file late loads", userRow[1])
	}
	// Both files exist and disagree on compaction-mode, and each carries a key
	// the other lacks — three differing top-level keys, reported once, with the
	// hint that names the verb (slice 2) worth running next.
	if got := countPrefixLines(out, "drift:"); got != 1 {
		t.Errorf("drift lines = %d, want exactly 1:\n%s", got, out)
	}
	if !strings.Contains(out, "drift: 3 top-level keys differ between user and project") {
		t.Errorf("drift count must include key-set differences (3 here):\n%s", out)
	}
	if !strings.Contains(out, "run: late config diff") {
		t.Errorf("drift must be followed by the hint line:\n%s", out)
	}
	if strings.Contains(out, "shadowed:") {
		t.Errorf("nothing shadows the user file outside a container:\n%s", out)
	}

	// The project file existing must not move the answer either verb gives
	// about what late itself loads.
	if got := strings.TrimSpace(runConfigOK(t, "path").stdout); got != loadedPath {
		t.Errorf("`path` reported %q, want the user path %q", got, loadedPath)
	}
	where := runConfigOK(t, "where").stdout
	if !strings.Contains(where, loadedPath) {
		t.Errorf("`where` must keep reporting the user path %q:\n%s", loadedPath, where)
	}
}

// TestConfigLayersDriftIsFormattingInsensitive guards the drift count against
// the one thing it must never measure: layout. A project that reformatted its
// config (indentation, key order) has changed nothing, and reporting drift
// there would train users to ignore the line.
func TestConfigLayersDriftIsFormattingInsensitive(t *testing.T) {
	_, loadedPath := configSandbox(t)
	workspace := t.TempDir()
	configSandboxWorkspace(t, workspace)
	projectPath := filepath.Join(workspace, ".late", "podman-config.json")

	// Same settings spelled differently: the project file pretty-printed with
	// the top-level keys swapped, and — the part a map-based comparison alone
	// would miss — a nested object whose own indentation and spacing differ
	// from the one-line form in the user file.
	writeConfigFile(t, loadedPath, `{"compaction-mode":"shadow","theme":"gruvbox","enabled_tools":{"bash":true,"read_file":true}}`)
	writeConfigFile(t, projectPath, `{
    "theme":           "gruvbox",
    "enabled_tools":   { "bash": true,
                         "read_file": true },
    "compaction-mode": "shadow"
}
`)

	if out := runConfigOK(t, "layers").stdout; strings.Contains(out, "drift:") {
		t.Errorf("re-indentation and key order are not drift:\n%s", out)
	}

	// Now one nested value actually differs, which is drift even though both
	// files keep the same top-level shape.
	writeConfigFile(t, projectPath, `{
    "theme":           "gruvbox",
    "enabled_tools":   { "bash": true,
                         "read_file": false },
    "compaction-mode": "shadow"
}
`)
	out := runConfigOK(t, "layers").stdout
	if !strings.Contains(out, "drift: 1 top-level keys differ between user and project") {
		t.Errorf("one differing value must report drift 1:\n%s", out)
	}
}

// TestConfigLayersDriftAndDiffAgree pins the two verbs to ONE definition of
// "different". They used to have two: `layers` counted drift on json.Compact
// bytes while `diff` compared a canonical re-encode, and the two disagree about
// a NESTED object whose keys were shuffled — so `layers` printed
// "drift: 1 … run: late config diff" and the very command it named answered that
// the files agree. Contradicting the user inside one command is worse than
// either rule, so both now route through buildLayerChanges, and this test pins
// both halves: formatting is never drift in either verb, and a real difference
// is the SAME number in both.
func TestConfigLayersDriftAndDiffAgree(t *testing.T) {
	_, loadedPath := configSandbox(t)
	workspace := t.TempDir()
	configSandboxWorkspace(t, workspace)
	projectPath := filepath.Join(workspace, ".late", "podman-config.json")

	// Layout-only difference: top-level keys swapped, the nested object
	// re-indented AND its own keys reordered.
	writeConfigFile(t, loadedPath, `{"compaction-mode":"shadow","enabled_tools":{"bash":true,"read_file":true}}`)
	writeConfigFile(t, projectPath, `{
    "compaction-mode": "shadow",
    "enabled_tools":   { "read_file": true,
                         "bash":    true }
}
`)

	layers := runConfigOK(t, "layers").stdout
	if strings.Contains(layers, "drift:") {
		t.Errorf("nested key order and indentation must not print a drift line:\n%s", layers)
	}
	if diff := runConfigOK(t, "diff").stdout; !strings.Contains(diff, "no changes: user and project already agree") {
		t.Errorf("the same pair must diff as no changes:\n%s", diff)
	}

	// A real value difference plus a key one file lacks: two, in both verbs.
	writeConfigFile(t, projectPath, `{"compaction-mode":"enabled","enabled_tools":{"read_file":true,"bash":true},"theme":"gruvbox"}`)

	layers = runConfigOK(t, "layers").stdout
	driftCount, ok := driftCountFromLayers(layers)
	if !ok {
		t.Fatalf("`layers` printed no drift count:\n%s", layers)
	}
	if driftCount != 2 {
		t.Errorf("`layers` drift count = %d, want 2 (compaction-mode changed, theme only in project):\n%s", driftCount, layers)
	}
	diff := runConfigOK(t, "diff").stdout
	changeCount, ok := changeCountFromDiff(diff)
	if !ok {
		t.Fatalf("`diff` printed no change count:\n%s", diff)
	}
	if changeCount != driftCount {
		t.Errorf("`layers` reports drift %d but `diff` reports %d change(s); the two must be one number:\n%s\n%s", driftCount, changeCount, layers, diff)
	}
}

// driftCountFromLayers reads the N of `drift: N top-level keys differ …`.
func driftCountFromLayers(out string) (int, bool) {
	for _, line := range strings.Split(out, "\n") {
		rest, ok := strings.CutPrefix(line, "drift: ")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			return 0, false
		}
		count, err := strconv.Atoi(fields[0])
		if err != nil {
			return 0, false
		}
		return count, true
	}
	return 0, false
}

// changeCountFromDiff reads the N of the `N change(s)` footer.
func changeCountFromDiff(out string) (int, bool) {
	for _, line := range strings.Split(out, "\n") {
		count, suffix, found := strings.Cut(line, " change(s)")
		if !found || suffix != "" {
			continue
		}
		n, err := strconv.Atoi(count)
		if err != nil {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

func TestConfigShowWithoutConfigFile(t *testing.T) {
	root, _ := configSandbox(t)

	out := runConfigOK(t, "show").stdout

	// The nil-config path: defaults, plainly labelled as such, and named as
	// coming from the absence of a file rather than from a file.
	for _, want := range []string{
		"no config.json",
		"compaction-mode", "shadow",
		"compaction-threshold", "0.35",
		"jev-autocompact-percent", "99",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("`show` with no config file must print %q:\n%s", want, out)
		}
	}
	assertNoConfigWritten(t, root)
}

func TestConfigShowReportsEffectiveValuesWithSource(t *testing.T) {
	_, loadedPath := configSandbox(t)
	writeConfigFile(t, loadedPath, `{"compaction-mode":"enabled","compaction-threshold":0.2}`)

	out := runConfigOK(t, "show").stdout

	if !strings.Contains(out, "enabled") {
		t.Errorf("`show` must print the configured compaction-mode:\n%s", out)
	}
	if !strings.Contains(out, "0.2") {
		t.Errorf("`show` must print the configured compaction-threshold:\n%s", out)
	}
	if !strings.Contains(out, "user "+loadedPath) {
		t.Errorf("`show` must name the source layer and its path:\n%s", out)
	}
}

// TestConfigShowInvalidValueShowsFallbackAndWarning pins the difference between
// this command and `cat config.json`: the value printed is the one late acts
// on, and the reason it is not the one written is on the same line.
func TestConfigShowInvalidValueShowsFallbackAndWarning(t *testing.T) {
	_, loadedPath := configSandbox(t)
	writeConfigFile(t, loadedPath, `{"compaction-mode":"bogus"}`)

	out := runConfigOK(t, "show", "compaction-mode").stdout

	if !strings.Contains(out, "shadow") {
		t.Errorf("an invalid compaction-mode must print the fallback value:\n%s", out)
	}
	if !strings.Contains(out, "warning:") || !strings.Contains(out, `compaction-mode "bogus"`) {
		t.Errorf("an invalid value must print the resolver warning:\n%s", out)
	}
	if strings.Contains(out, "\tbogus\t") || strings.Contains(out, "value: bogus") {
		t.Errorf("the rejected value must not be presented as the effective one:\n%s", out)
	}
}

func TestConfigShowNonCompactionKey(t *testing.T) {
	_, loadedPath := configSandbox(t)
	writeConfigFile(t, loadedPath, `{"models":[{"id":"m1","url":"https://example.test/v1","key":"short","model":"test-model"}]}`)

	// A declared key with no Resolve* helper is read from the raw file, so the
	// whole config is inspectable through one command, not just compaction.
	out := runConfigOK(t, "show", "models").stdout
	if !strings.Contains(out, "models") || !strings.Contains(out, "test-model") {
		t.Errorf("`show models` must print the configured models:\n%s", out)
	}

	// A declared key the file does not mention is not an error: it is an
	// answer about the default. The value cell must say "-" rather than render
	// blank, because a blank cell is indistinguishable from a broken report.
	missing := runConfigOK(t, "show", "theme").stdout
	line := lineStartingWith(missing, "theme")
	if line == "" {
		t.Fatalf("`show theme` must report the absent key rather than fail:\n%s", missing)
	}
	if fields := strings.Fields(line); len(fields) < 3 || fields[1] != "-" {
		t.Errorf("`show theme` value cell = %q, want %q in line %q", strings.Fields(line), "-", line)
	}
	if !strings.Contains(line, "default") {
		t.Errorf("an absent key must be sourced from the default, not from the file:\n%s", line)
	}
}

// lineStartingWith returns the first output line whose first field is field.
func lineStartingWith(output, field string) string {
	for _, line := range strings.Split(output, "\n") {
		if first := strings.Fields(line); len(first) > 0 && first[0] == field {
			return line
		}
	}
	return ""
}

// TestConfigShowMasksSecrets is the mandatory one: config.json holds model API
// keys, and an inspector that prints them turns a terminal scrollback, a CI log
// or a pasted --json document into a credential leak.
func TestConfigShowMasksSecrets(t *testing.T) {
	_, loadedPath := configSandbox(t)
	const secret = "sk-secretvalue123"
	writeConfigFile(t, loadedPath, `{
		"openai_api_key": "`+secret+`",
		"models": [{"id":"m1","url":"https://example.test/v1","key":"`+secret+`","model":"test-model"}]
	}`)

	// Both the top-level key and the models[] entry's key field, in both
	// output forms — masking is not a human-only concern.
	for _, args := range [][]string{
		{"show", "openai_api_key", "models"},
		{"show", "--json", "openai_api_key", "models"},
	} {
		result := runConfigOK(t, args...)
		if combined := result.combined(); strings.Contains(combined, "secretvalue") {
			t.Errorf("`late config %s` leaked part of an API key:\n%s%s", strings.Join(args, " "), result.stdout, result.stderr)
		}
		if !strings.Contains(result.stdout, "sk-s…") {
			t.Errorf("`late config %s` must print the masked form (first four characters plus an ellipsis):\n%s",
				strings.Join(args, " "), result.stdout)
		}
	}

	// The non-secret fields of the same models[] entry stay readable, which is
	// the point of masking a field instead of the entry.
	if out := runConfigOK(t, "show", "models").stdout; !strings.Contains(out, "test-model") {
		t.Errorf("masking a models[] entry must not hide its model name:\n%s", out)
	}
}

// summaryColumn returns the column at which the description starts on the
// command-list line that names verb (and whether such a line exists), so two
// renderings of the same list can be compared cell for cell.
func summaryColumn(output, verb string) (int, bool) {
	for _, line := range strings.Split(output, "\n") {
		if !strings.HasPrefix(line, "  ") || !strings.Contains(line, verb) {
			continue
		}
		index := strings.Index(line, verb) + len(verb)
		rest := line[index:]
		return index + len(rest) - len(strings.TrimLeft(rest, " ")), true
	}
	return 0, false
}

// TestConfigVerbListMatchesHelp guards the two spellings of the `config` verb
// list — the static Commands block in help.go and the live list this command
// prints — against drifting apart: `late -h` and `late config frobnicate` must
// advertise the same verbs in the same columns, because a user who reads one
// and runs the other must never be told a verb does not exist.
func TestConfigVerbListMatchesHelp(t *testing.T) {
	var buf bytes.Buffer
	writeHelp(&buf, newHelpTestFlagSet(t))
	help := buf.String()
	list := runConfigOK(t, "help").stdout

	if !strings.Contains(help, "late config <command> [args]") {
		t.Errorf("`late -h` Usage block must list `late config <command> [args]`:\n%s", help)
	}
	for _, verb := range []string{
		"config where [--json]", "config path", "config layers [--json]",
		"config show [key ...] [--json]", "config diff [--from L] [--to L]",
		"config sync [--from L] [--to L]", "config edit", "config help",
		"config list-models [--url U]", "config add-model --url U --model M",
		"config remove-model ID [--apply]",
	} {
		helpColumn, inHelp := summaryColumn(help, verb)
		listColumn, inList := summaryColumn(list, verb)
		if !inHelp {
			t.Errorf("`late -h` Commands block is missing %q:\n%s", verb, help)
		}
		if !inList {
			t.Errorf("`late config help` is missing %q:\n%s", verb, list)
		}
		if inHelp && inList && helpColumn != listColumn {
			t.Errorf("%q summary starts at column %d in `late -h` but %d in `late config help`",
				verb, helpColumn, listColumn)
		}
	}
}

func TestConfigShowUnknownKey(t *testing.T) {
	configSandbox(t)

	// One edit away from a real key, so the suggestion is the whole point.
	result := runConfigCommand(t, "show", "compaction-threshhold")
	if result.code != 1 {
		t.Fatalf("exit code = %d, want 1\nstdout:\n%s", result.code, result.stdout)
	}
	if !strings.Contains(result.stderr, `unknown config key "compaction-threshhold"`) {
		t.Errorf("an unknown key must be named on stderr:\n%s", result.stderr)
	}
	if !strings.Contains(result.stderr, "did you mean") || !strings.Contains(result.stderr, "compaction-threshold") {
		t.Errorf("an unknown key one edit away must get a did-you-mean naming a real key:\n%s", result.stderr)
	}
	if result.stdout != "" {
		t.Errorf("a rejected key must not print a partial report on stdout:\n%s", result.stdout)
	}

	// Nothing close: still an error, still no crash and no invented value.
	far := runConfigCommand(t, "show", "bogus-key")
	if far.code != 1 {
		t.Fatalf("exit code for an unrelated key = %d, want 1", far.code)
	}
	if !strings.Contains(far.stderr, `unknown config key "bogus-key"`) {
		t.Errorf("stderr = %q, want the unknown-key line", far.stderr)
	}
}

func TestConfigUnknownVerb(t *testing.T) {
	configSandbox(t)

	result := runConfigCommand(t, "frobnicate")
	if result.code != 1 {
		t.Fatalf("exit code = %d, want 1", result.code)
	}
	if !strings.Contains(result.stderr, "frobnicate") {
		t.Errorf("the unknown verb must be named:\n%s", result.stderr)
	}
	// The verb list belongs with the mistake: on stderr, where the user is
	// already looking.
	for _, want := range []string{"config where", "config path", "config layers", "config show"} {
		if !strings.Contains(result.stderr, want) {
			t.Errorf("unknown verb must print the verb list containing %q on stderr:\n%s", want, result.stderr)
		}
	}
}

func TestConfigNoArgs(t *testing.T) {
	root, _ := configSandbox(t)

	result := runConfigOK(t)

	// The answer first, then the verbs — a later step replaces this with the
	// interactive menu, which is why the exit code stays 0 either way.
	if !strings.Contains(result.stdout, "loaded:") {
		t.Errorf("no-args output must lead with the where report:\n%s", result.stdout)
	}
	if !strings.Contains(result.stdout, "config where") {
		t.Errorf("no-args output must list the verbs:\n%s", result.stdout)
	}
	assertNoConfigWritten(t, root)
}

// TestConfigNeverCreatesAConfigFile is the reason `late config` dispatches
// before LoadConfig in main(): the four read-only verbs must leave a machine
// with no config exactly as they found it.
func TestConfigNeverCreatesAConfigFile(t *testing.T) {
	root, loadedPath := configSandbox(t)

	for _, args := range [][]string{
		{"path"},
		{"where"},
		{"where", "--json"},
		{"layers"},
		{"layers", "--json"},
		{"show"},
		{"show", "--json"},
		{"help"},
	} {
		runConfigOK(t, args...)
		if _, err := os.Stat(loadedPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("`late config %s` created %s (os.Stat err = %v)", strings.Join(args, " "), loadedPath, err)
		}
		assertNoConfigWritten(t, root)
	}
}
