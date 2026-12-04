package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"late/internal/configenv"
)

// `late config diff` is the preview half of a write pair: `sync` (next step)
// dry-runs through the same buildLayerChanges/renderChanges call, so these tests
// pin three things at once — what counts as a change (formatting never does),
// what must never be printed (a credential), and that the diff is not filtered
// down to the keys the Config struct declares.
//
// They reuse config_cmd_test.go's configSandbox: diff reads the user layer at
// LateConfigDir()/config.json, so a test that leaked into the developer's real
// config home would be asserting about the wrong machine — and the workspace is
// pinned with t.Chdir for the same reason (the project layer falls back to the
// process CWD).

// rawConfig decodes a fixture exactly the way configenv.RawLayerValues decodes a
// layer file, so the unit tests of buildLayerChanges hold the same value shapes
// the CLI holds.
func rawConfig(t *testing.T, content string) map[string]json.RawMessage {
	t.Helper()
	var values map[string]json.RawMessage
	if err := json.Unmarshal([]byte(content), &values); err != nil {
		t.Fatalf("fixture is not a JSON object (%v): %s", err, content)
	}
	return values
}

// changeActions renders one change as "key:action:old -> new" for table-driven
// assertions: a failure then names the whole row rather than one field of it.
func changeActions(changes []configChange) []string {
	rows := make([]string, 0, len(changes))
	for _, c := range changes {
		rows = append(rows, c.Key+":"+c.Action+":"+c.Old+" -> "+c.New)
	}
	return rows
}

// assertChanges compares a change set against the rows a test expects, in the
// sorted-by-key order buildLayerChanges promises.
func assertChanges(t *testing.T, changes []configChange, want ...string) {
	t.Helper()
	got := changeActions(changes)
	if len(got) != len(want) {
		t.Fatalf("changes = %d rows %v, want %d %v", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("change %d = %q, want %q", i, got[i], want[i])
		}
	}
}

// countChangeRows counts rendered change rows — the indented lines carrying an
// old value, the arrow and an action comment — so the human table can be pinned
// against the machine-readable count.
func countChangeRows(rendered string) int {
	count := 0
	for _, line := range strings.Split(rendered, "\n") {
		if strings.HasPrefix(line, "  ") && strings.Contains(line, " -> ") && strings.Contains(line, "# ") {
			count++
		}
	}
	return count
}

func TestBuildLayerChangesIdenticalFilesHaveNoChanges(t *testing.T) {
	source := rawConfig(t, `{"compaction-mode":"shadow","compaction-threshold":0.35,"theme":"gruvbox"}`)
	destination := rawConfig(t, `{"compaction-mode":"shadow","compaction-threshold":0.35,"theme":"gruvbox"}`)

	assertChanges(t, buildLayerChanges(source, destination, nil, false))
}

func TestBuildLayerChangesValueDifferenceIsOneChange(t *testing.T) {
	source := rawConfig(t, `{"compaction-mode":"enabled","theme":"gruvbox"}`)
	destination := rawConfig(t, `{"compaction-mode":"shadow","theme":"gruvbox"}`)

	// Old is the DESTINATION's value and New the source's: the pair reads as
	// "what you have -> what you would get", which is what sync will do.
	assertChanges(t, buildLayerChanges(source, destination, nil, false),
		"compaction-mode:change:shadow -> enabled")
}

func TestBuildLayerChangesKeySetsAreDiffable(t *testing.T) {
	source := rawConfig(t, `{"only-in-source":"yes"}`)
	destination := rawConfig(t, `{"only-in-destination":"yes"}`)

	assertChanges(t, buildLayerChanges(source, destination, nil, false),
		"only-in-destination:remove:yes -> -",
		"only-in-source:set:- -> yes")
}

// TestBuildLayerChangesFormattingIsNotAChange is the one that decides whether
// users trust the diff: a file that was only re-indented, re-ordered at the top
// level, had a nested object's keys shuffled, or ends with a newline has changed
// nothing, and reporting otherwise would train them to ignore real rows.
func TestBuildLayerChangesFormattingIsNotAChange(t *testing.T) {
	source := rawConfig(t, `{"enabled_tools":{"bash":true,"read_file":true},"compaction-mode":"shadow"}`)
	destination := rawConfig(t, `{
    "compaction-mode":  "shadow",
    "enabled_tools": { "read_file": true,
                       "bash":    true }
}
`)

	if changes := buildLayerChanges(source, destination, nil, false); len(changes) != 0 {
		t.Fatalf("re-indentation, top-level order, nested key order and a trailing newline must not diff:\n%v", changeActions(changes))
	}

	// The same pair with one nested value actually different must report it —
	// proving the case above passed because the values agreed, not because the
	// comparison gave up on nested values.
	changed := rawConfig(t, `{"enabled_tools":{"bash":true,"read_file":false},"compaction-mode":"shadow"}`)
	assertChanges(t, buildLayerChanges(source, changed, nil, false),
		`enabled_tools:change:{"bash":true,"read_file":false} -> {"bash":true,"read_file":true}`)
}

// TestBuildLayerChangesNumbersKeepTheirForm guards the UseNumber choice: 1e6 and
// 1000000 decode to the same float64, so a re-typed number would silently vanish
// from the diff and from sync.
func TestBuildLayerChangesNumbersKeepTheirForm(t *testing.T) {
	assertChanges(t, buildLayerChanges(
		rawConfig(t, `{"max-async-subagents":1e6}`),
		rawConfig(t, `{"max-async-subagents":1000000}`), nil, false),
		"max-async-subagents:change:1000000 -> 1e6")
}

func TestBuildLayerChangesKeyRestrictionAndDedupes(t *testing.T) {
	source := rawConfig(t, `{"compaction-mode":"enabled","theme":"gruvbox","openai_model":"other"}`)
	destination := rawConfig(t, `{"compaction-mode":"shadow","theme":"gruvbox","openai_model":"other"}`)

	assertChanges(t, buildLayerChanges(source, destination, []string{"compaction-mode"}, false),
		"compaction-mode:change:shadow -> enabled")
	// A named key both sides agree on is not a change, and a key named twice is
	// not two rows.
	assertChanges(t, buildLayerChanges(source, destination, []string{"theme"}, false))
	assertChanges(t, buildLayerChanges(source, destination, []string{"compaction-mode", "compaction-mode"}, false),
		"compaction-mode:change:shadow -> enabled")
}

// TestBuildLayerChangesOnlyUnsetNeverOverwritesOrDeletes is the safety mode:
// --only-unset is what a user picks when they do not want their destination
// touched, so it may only ADD keys the destination lacks.
func TestBuildLayerChangesOnlyUnsetNeverOverwritesOrDeletes(t *testing.T) {
	source := rawConfig(t, `{"compaction-mode":"enabled","theme":"gruvbox","only-in-source":"yes"}`)
	destination := rawConfig(t, `{"compaction-mode":"shadow","theme":"gruvbox","only-in-destination":"yes"}`)

	assertChanges(t, buildLayerChanges(source, destination, nil, true),
		"only-in-source:set:- -> yes")

	// Without the flag the same pair moves three keys, which is what makes the
	// one row above a restriction rather than the whole answer.
	full := buildLayerChanges(source, destination, nil, false)
	if len(full) != 3 {
		t.Fatalf("unrestricted diff = %v, want 3 rows", changeActions(full))
	}
	for _, change := range buildLayerChanges(source, destination, nil, true) {
		if change.Action != configActionSet {
			t.Errorf("--only-unset emitted %q, want only %q rows", change.Action, configActionSet)
		}
	}
}

// diffFixture points the user layer and the workspace project layer at two
// fixture files and returns the two paths. An empty content string means "do not
// create that file at all", which is how a missing destination is exercised.
func diffFixture(t *testing.T, userContent, projectContent string) (userPath, projectPath string) {
	t.Helper()
	_, userPath = configSandbox(t)
	workspace := t.TempDir()
	configSandboxWorkspace(t, workspace)
	projectPath = filepath.Join(workspace, ".late", "podman-config.json")
	if userContent != "" {
		writeConfigFile(t, userPath, userContent)
	}
	if projectContent != "" {
		writeConfigFile(t, projectPath, projectContent)
	}
	return userPath, projectPath
}

// diffChangeJSON is one element of `diff --json`'s changes array, decoded with
// generic maps so a missing or renamed field fails as a diff instead of a cast.
type diffChangeJSON struct {
	Key    string `json:"key"`
	Old    string `json:"old"`
	New    string `json:"new"`
	Action string `json:"action"`
	Secret bool   `json:"secret"`
}

type diffPayloadJSON struct {
	SchemaVersion  int              `json:"schema_version"`
	From           string           `json:"from"`
	FromPath       string           `json:"from_path"`
	To             string           `json:"to"`
	ToPath         string           `json:"to_path"`
	OnlyUnset      bool             `json:"only_unset"`
	Changes        []diffChangeJSON `json:"changes"`
	UnknownOnSide  []string         `json:"unknown_on_either_side"`
	UnknownKeysErr string           `json:"unknown_keys_error"`
}

// decodeDiffJSON fails the test on malformed output rather than returning an
// error the assertion would have to unwrap.
func decodeDiffJSON(t *testing.T, out string) diffPayloadJSON {
	t.Helper()
	var payload diffPayloadJSON
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("`diff --json` is not valid JSON (%v):\n%s", err, out)
	}
	return payload
}

// changeByKey finds one row of the JSON payload.
func changeByKey(t *testing.T, payload diffPayloadJSON, key string) diffChangeJSON {
	t.Helper()
	for _, change := range payload.Changes {
		if change.Key == key {
			return change
		}
	}
	t.Fatalf("`diff --json` has no row for %q: %+v", key, payload.Changes)
	return diffChangeJSON{}
}

func TestConfigDiffReportsOneChangeBetweenLayers(t *testing.T) {
	_, projectPath := diffFixture(t,
		`{"compaction-mode":"enabled"}`,
		`{"compaction-mode":"shadow"}`)

	result := runConfigOK(t, "diff")
	out := result.stdout

	if !strings.Contains(out, "changes: user -> project ("+projectPath+")") {
		t.Errorf("the header must name both layers and the destination path:\n%s", out)
	}
	row := lineStartingWith(out, "compaction-mode")
	if row == "" {
		t.Fatalf("the differing key must get a row:\n%s", out)
	}
	// Old -> New, destination first: the row reads as "what project has -> what
	// user would give it", and the trailing comment states the action.
	if !strings.Contains(row, "shadow") || !strings.Contains(row, "->") || !strings.Contains(row, "enabled") {
		t.Errorf("row = %q, want the project value, the arrow and the user value", row)
	}
	if !strings.Contains(row, "# change") {
		t.Errorf("a value that exists on both sides is a %q, not a set or remove: %q", configActionChange, row)
	}
	if !strings.Contains(out, "1 change(s)") {
		t.Errorf("the footer must count the rows:\n%s", out)
	}
	if got := countChangeRows(out); got != 1 {
		t.Errorf("change rows = %d, want exactly 1:\n%s", got, out)
	}
	if strings.Contains(out, "no changes") {
		t.Errorf("a real difference must not print the no-changes line:\n%s", out)
	}

	// Naming the key changes the scope, not the answer.
	scoped := runConfigOK(t, "diff", "--key", "compaction-mode").stdout
	if got := countChangeRows(scoped); got != 1 {
		t.Errorf("`diff --key compaction-mode` = %d rows, want 1:\n%s", got, scoped)
	}

	// --json states the same change, with the field names scripts key on.
	payload := decodeDiffJSON(t, runConfigOK(t, "diff", "--json").stdout)
	if payload.SchemaVersion != 1 {
		t.Errorf("schema_version = %d, want 1", payload.SchemaVersion)
	}
	if payload.From != "user" || payload.To != "project" {
		t.Errorf("from/to = %q/%q, want user/project by default", payload.From, payload.To)
	}
	if payload.FromPath == "" || payload.ToPath != projectPath {
		t.Errorf("from_path/to_path = %q/%q, want the resolved paths (to_path = %q)", payload.FromPath, payload.ToPath, projectPath)
	}
	if len(payload.Changes) != 1 {
		t.Fatalf("changes = %+v, want exactly 1", payload.Changes)
	}
	change := payload.Changes[0]
	if change.Key != "compaction-mode" || change.Old != "shadow" || change.New != "enabled" || change.Action != "change" || change.Secret {
		t.Errorf("change = %+v, want {compaction-mode shadow enabled change secret:false}", change)
	}
}

// TestConfigDiffMissingDestinationIsNotAnError is what lets the next step's sync
// create a file: a layer that does not exist yet diffs as "everything would be
// set", and the path is printed so the user sees which file sync would write.
func TestConfigDiffMissingDestinationIsNotAnError(t *testing.T) {
	_, projectPath := diffFixture(t, `{"compaction-mode":"enabled","theme":"gruvbox"}`, "")

	result := runConfigOK(t, "diff")
	out := result.stdout

	if !strings.Contains(out, "changes: user -> project ("+projectPath+")") {
		t.Errorf("the missing destination path must be shown:\n%s", out)
	}
	if got := countChangeRows(out); got != 2 {
		t.Errorf("change rows = %d, want every source key (2):\n%s", got, out)
	}
	for _, key := range []string{"compaction-mode", "theme"} {
		row := lineStartingWith(out, key)
		if row == "" || !strings.Contains(row, "# set") {
			t.Errorf("%q must be reported as a set, got %q", key, row)
		}
		if strings.Contains(row, "# remove") {
			t.Errorf("a key absent from the destination is a set (old \"-\"), never a remove: %q", row)
		}
	}
	if !strings.Contains(out, "2 change(s)") {
		t.Errorf("footer must count 2:\n%s", out)
	}

	payload := decodeDiffJSON(t, runConfigOK(t, "diff", "--json").stdout)
	if payload.ToPath != projectPath {
		t.Errorf("to_path = %q, want the missing destination %q", payload.ToPath, projectPath)
	}
	for _, change := range payload.Changes {
		if change.Action != "set" || change.Old != "-" {
			t.Errorf("change = %+v, want action=set with old=\"-\"", change)
		}
	}
}

func TestConfigDiffBothMissingSaysSoInOneLine(t *testing.T) {
	diffFixture(t, "", "")

	result := runConfigOK(t, "diff")
	want := "no changes: user and project already agree\n"

	// Exact equality: scripts grep for this line, so a header, a count or a
	// stray blank line above it would break `grep -c`.
	if result.stdout != want {
		t.Fatalf("stdout = %q, want exactly %q", result.stdout, want)
	}
	if result.stderr != "" {
		t.Errorf("stderr = %q, want empty", result.stderr)
	}
	// --json answers with an empty list rather than the sentence.
	payload := decodeDiffJSON(t, runConfigOK(t, "diff", "--json").stdout)
	if len(payload.Changes) != 0 {
		t.Errorf("changes = %+v, want none", payload.Changes)
	}
}

// TestConfigDiffRejectsUnknownLayers is the vocabulary guard: the layer words are
// the whole interface, so a wrong one has to teach rather than guess.
func TestConfigDiffRejectsUnknownLayers(t *testing.T) {
	diffFixture(t, `{"theme":"gruvbox"}`, `{"theme":"dark"}`)

	for _, args := range [][]string{
		{"diff", "--to", "container"},
		{"diff", "--from", "container"},
		{"diff", "--to", "bogus"},
		{"diff", "--from", "nonsense"},
		{"diff", "--to", ""},
	} {
		result := runConfigCommand(t, args...)
		if result.code != 1 {
			t.Fatalf("%v exit code = %d, want 1\nstdout:\n%s", args, result.code, result.stdout)
		}
		if result.stdout != "" {
			t.Errorf("%v must not print a partial diff:\n%s", args, result.stdout)
		}
		for _, layer := range configLayerNames {
			if !strings.Contains(result.stderr, layer) {
				t.Errorf("%v must name the valid layer %q:\n%s", args, layer, result.stderr)
			}
		}
	}

	// `container` gets the explanation on top of the list: it is the one wrong
	// answer that is a reasonable thing to try, and the reason it is refused is
	// the reason the command exists.
	container := runConfigCommand(t, "diff", "--to", "container")
	if !strings.Contains(container.stderr, "container") || !strings.Contains(container.stderr, "copy") {
		t.Errorf("`--to container` must explain why it is not a place to copy to:\n%s", container.stderr)
	}

	// Every valid word is accepted, including `effective`, which names this
	// run's loaded file rather than a role.
	for _, layer := range configLayerNames {
		if result := runConfigOK(t, "diff", "--from", layer, "--to", "project"); strings.Contains(result.stdout, "not a config layer") {
			t.Errorf("--from %s must be accepted:\n%s", layer, result.stdout)
		}
	}
}

func TestConfigDiffUnknownKey(t *testing.T) {
	diffFixture(t, `{"compaction-mode":"enabled"}`, `{"compaction-mode":"shadow"}`)

	result := runConfigCommand(t, "diff", "--key", "compaction-threshhold")
	if result.code != 1 {
		t.Fatalf("exit code = %d, want 1\nstdout:\n%s", result.code, result.stdout)
	}
	if !strings.Contains(result.stderr, `unknown config key "compaction-threshhold"`) {
		t.Errorf("the unknown key must be named on stderr:\n%s", result.stderr)
	}
	if !strings.Contains(result.stderr, "did you mean") || !strings.Contains(result.stderr, "compaction-threshold") {
		t.Errorf("a key one edit away must get a did-you-mean:\n%s", result.stderr)
	}
	if result.stdout != "" {
		t.Errorf("a rejected key must not print a partial diff:\n%s", result.stdout)
	}
}

// TestConfigDiffMalformedDestinationRefuses is the anti-partial-diff guard: a
// side that cannot be parsed is not an empty side, and diffing a real file
// against a guess would report keys as removed that a `}` merely hid.
func TestConfigDiffMalformedDestinationRefuses(t *testing.T) {
	_, projectPath := diffFixture(t, `{"compaction-mode":"enabled","theme":"gruvbox"}`, `{"compaction-mode": "shadow",`)

	result := runConfigCommand(t, "diff")
	if result.code != 1 {
		t.Fatalf("exit code = %d, want 1\nstdout:\n%s", result.code, result.stdout)
	}
	if !strings.Contains(result.combined(), projectPath) {
		t.Errorf("the unparseable path must be named:\n%s", result.combined())
	}
	if !strings.Contains(result.combined(), "failed to parse") {
		t.Errorf("the failure must be called a parse failure:\n%s", result.combined())
	}
	if result.stdout != "" {
		t.Errorf("no diff may be printed when a side is unparseable:\n%s", result.stdout)
	}
	if got := countChangeRows(result.combined()); got != 0 {
		t.Errorf("change rows = %d, want 0", got)
	}

	// The same broken file on the SOURCE side must refuse too.
	brokenSource, _ := diffFixture(t, `{"compaction-mode": "enabled",`, `{"compaction-mode":"shadow"}`)
	result = runConfigCommand(t, "diff")
	if result.code != 1 || !strings.Contains(result.combined(), brokenSource) {
		t.Fatalf("a broken source must name %s and exit 1, got code %d:\n%s", brokenSource, result.code, result.combined())
	}
}

// TestConfigDiffMasksSecrets is the mandatory one: the config holds model API
// keys, and a diff is precisely the surface that prints values from two files
// side by side — including one value only one of them has.
func TestConfigDiffMasksSecrets(t *testing.T) {
	const secret = "sk-abcdefghij1234"
	diffFixture(t, `{"openai_api_key":"`+secret+`"}`, `{"theme":"dark"}`)

	human := runConfigOK(t, "diff")
	if strings.Contains(human.combined(), "abcdefghij") {
		t.Errorf("`diff` leaked part of an API key:\n%s", human.combined())
	}
	if !strings.Contains(human.stdout, "sk-a…") {
		t.Errorf("`diff` must print the masked form (first four characters plus an ellipsis):\n%s", human.stdout)
	}

	machine := runConfigOK(t, "diff", "--json")
	if strings.Contains(machine.combined(), "abcdefghij") {
		t.Errorf("`diff --json` leaked part of an API key:\n%s", machine.combined())
	}
	payload := decodeDiffJSON(t, machine.stdout)
	change := changeByKey(t, payload, "openai_api_key")
	if !change.Secret {
		t.Errorf("secret = false for a credential-shaped key, want true: %+v", change)
	}
	if change.New != "sk-a…" {
		t.Errorf("new = %q, want the masked form %q", change.New, "sk-a…")
	}

	// The flag must also fire when the credential is nested rather than named:
	// a models[] entry's `key` is masked by the tree walk, and a consumer that
	// read secret:false there would assume the cell was complete.
	nested := rawConfig(t, `{"models":[{"id":"m1","key":"`+secret+`"}]}`)
	empty := map[string]json.RawMessage{}
	changes := buildLayerChanges(nested, empty, nil, false)
	if len(changes) != 1 || !changes[0].Secret {
		t.Fatalf("a nested credential must be reported as secret: %+v", changes)
	}
	if strings.Contains(changes[0].New, "abcdefghij") {
		t.Errorf("a nested credential leaked: %+v", changes[0])
	}
}

// TestConfigDiffIsNotLimitedToDeclaredKeys is the reason diff reads raw JSON
// instead of a Config struct: an unrecognised key is a key the next save drops,
// and a comparison that decoded through the struct could never show it.
func TestConfigDiffIsNotLimitedToDeclaredKeys(t *testing.T) {
	_, _ = diffFixture(t,
		`{"theme":"gruvbox","totally-new-option":"yes"}`,
		`{"theme":"dark"}`)

	human := runConfigOK(t, "diff")
	row := lineStartingWith(human.stdout, "totally-new-option")
	if row == "" || !strings.Contains(row, "# set") {
		t.Errorf("a key late does not declare must still get a diff row, got %q:\n%s", row, human.stdout)
	}

	payload := decodeDiffJSON(t, runConfigOK(t, "diff", "--json").stdout)
	if changeByKey(t, payload, "totally-new-option").Action != "set" {
		t.Errorf("changes = %+v, want a set row for the undeclared key", payload.Changes)
	}
	if !strings.Contains(strings.Join(payload.UnknownOnSide, ","), "totally-new-option") {
		t.Errorf("unknown_on_either_side = %v, want it to name the undeclared key", payload.UnknownOnSide)
	}
	// Declared keys are not listed as unknown, or the field would be noise.
	for _, key := range payload.UnknownOnSide {
		if key == "theme" {
			t.Errorf("theme is declared in Config and must not be listed as unknown: %v", payload.UnknownOnSide)
		}
	}
	// The probe worked, so it must not report a failure: an empty list and an
	// error string would be two different answers, and only one of them is true.
	if payload.UnknownKeysErr != "" {
		t.Errorf("unknown_keys_error = %q, want it absent when both files parsed", payload.UnknownKeysErr)
	}
}

// TestConfigDiffOnlyUnsetFlag checks the flag reaches the shared computation
// through the CLI, and that --json records it.
func TestConfigDiffOnlyUnsetFlag(t *testing.T) {
	diffFixture(t,
		`{"compaction-mode":"enabled","theme":"gruvbox","only-in-user":"yes"}`,
		`{"compaction-mode":"shadow","theme":"gruvbox","only-in-project":"yes"}`)

	out := runConfigOK(t, "diff", "--only-unset").stdout
	if got := countChangeRows(out); got != 1 {
		t.Fatalf("change rows = %d, want only the unset one:\n%s", got, out)
	}
	row := lineStartingWith(out, "only-in-user")
	if row == "" || !strings.Contains(row, "# set") {
		t.Errorf("--only-unset must report only-in-user as a set, got %q", row)
	}
	for _, banned := range []string{"# remove", "compaction-mode"} {
		if strings.Contains(out, banned) {
			t.Errorf("--only-unset must not %s:\n%s", banned, out)
		}
	}

	payload := decodeDiffJSON(t, runConfigOK(t, "diff", "--only-unset", "--json").stdout)
	if !payload.OnlyUnset {
		t.Errorf("only_unset = false, want true")
	}
	if len(payload.Changes) != 1 || payload.Changes[0].Action != configActionSet {
		t.Errorf("changes = %+v, want one set row", payload.Changes)
	}
}

// TestConfigDiffRenderMatchesJSONCount pins the design invariant by
// construction: the human table and the machine-readable array come from ONE
// computation. The next step's `sync` dry-run calls the same two functions, so
// if this test holds, the preview it prints cannot disagree with its own --json.
func TestConfigDiffRenderMatchesJSONCount(t *testing.T) {
	// enabled_tools is deliberately longer than configValueRenderLimit: it is
	// the row that used to stretch the value column until every other row's
	// action comment wrapped off the screen. It also proves the truncation is
	// display-only — the --json rows below must still carry both full values.
	const longTools = `{"bash":true,"read_file":true,"write_file":true,"search_content":true,"spawn_subagent":true}`
	const shortTools = `{"bash":true}`
	const userFixture = `{"both":"one","changed":"new","only-in-user":"yes","undeclared-key":"kept","enabled_tools":` + longTools + `,"openai_api_key":"sk-abcdefghij1234"}`
	const projectFixture = `{"both":"one","changed":"old","only-in-project":"yes","enabled_tools":` + shortTools + `,"openai_api_key":"sk-zzzzzzzzzzzz"}`
	diffFixture(t, userFixture, projectFixture)

	// The CLI path, machine form.
	payload := decodeDiffJSON(t, runConfigOK(t, "diff", "--json").stdout)

	// The library path the sync dry-run will use, on the same two files.
	env := configenv.Detect()
	fromValues, _, err := layerValues(env, string(configenv.LayerUser))
	if err != nil {
		t.Fatalf("layerValues(user): %v", err)
	}
	toValues, toPath, err := layerValues(env, string(configenv.LayerProject))
	if err != nil {
		t.Fatalf("layerValues(project): %v", err)
	}
	changes := buildLayerChanges(fromValues, toValues, nil, false)
	var rendered bytes.Buffer
	renderChanges(&rendered, changes, string(configenv.LayerUser), string(configenv.LayerProject), toPath)

	if got, want := countChangeRows(rendered.String()), len(payload.Changes); got != want {
		t.Fatalf("rendered %d change rows but --json reports %d:\n%s", got, want, rendered.String())
	}
	if got := countChangeRows(runConfigOK(t, "diff").stdout); got != len(payload.Changes) {
		t.Fatalf("the CLI table rendered %d rows but --json reports %d", got, len(payload.Changes))
	}

	// And the two forms agree key for key, not just in length — otherwise the
	// count matching would be a coincidence.
	if len(changes) != len(payload.Changes) {
		t.Fatalf("buildLayerChanges returned %d, --json returned %d", len(changes), len(payload.Changes))
	}
	for i, change := range changes {
		row := payload.Changes[i]
		if change.Key != row.Key || change.Old != row.Old || change.New != row.New || change.Action != row.Action || change.Secret != row.Secret {
			t.Errorf("change %d: library %+v vs --json %+v", i, change, row)
		}
	}

	// A long value is shortened on screen and marked as shortened, and the row
	// keeps the action it was computed with: `grep '# change'` must still find
	// it, because a truncation that lost the action comment would turn a
	// readable table into a wrong one.
	renderedTools := lineStartingWith(rendered.String(), "enabled_tools")
	if renderedTools == "" {
		t.Fatalf("the long-value row disappeared from the table:\n%s", rendered.String())
	}
	if !strings.Contains(renderedTools, "… (+") || !strings.Contains(renderedTools, " chars)") {
		t.Errorf("the long row must show the ellipsis and the hidden-character count:\n%s", renderedTools)
	}
	if strings.Contains(renderedTools, longTools) {
		t.Errorf("the long row was not truncated:\n%s", renderedTools)
	}
	if !strings.Contains(renderedTools, "# change") {
		t.Errorf("a truncated row must still report its action:\n%s", renderedTools)
	}
	// Only the display truncated: the machine form still carries both full
	// values, so nothing a script decides on was shortened. (The masked render
	// canonicalises JSON key order, so the row is compared by length and by
	// absence from the table rather than against the fixture bytes.)
	toolsRow := changeByKey(t, payload, "enabled_tools")
	if len([]rune(toolsRow.New)) <= configValueRenderLimit {
		t.Fatalf("the fixture value is not long enough to exercise truncation (%d runes): %q", len([]rune(toolsRow.New)), toolsRow.New)
	}
	if strings.Contains(renderedTools, toolsRow.New) {
		t.Errorf("the table printed the full %d-rune value:\n%s", len([]rune(toolsRow.New)), renderedTools)
	}
	if want := "… (+" + strconv.Itoa(len([]rune(toolsRow.New))-configValueRenderLimit) + " chars)"; !strings.Contains(renderedTools, want) {
		t.Errorf("the hidden-character count must name exactly the runes that were dropped (%s):\n%s", want, renderedTools)
	}
	if got := strings.Count(renderedTools, " chars)"); got != 1 {
		t.Errorf("only the long value may carry a truncation marker, found %d:\n%s", got, renderedTools)
	}
	if toolsRow.Old != shortTools {
		t.Errorf("--json lost the short value: old=%q, want %q", toolsRow.Old, shortTools)
	}
	// And the row count is unchanged by shortening, which is the invariant the
	// rest of this test pins.
	if got := countChangeRows(rendered.String()); got != len(payload.Changes) {
		t.Errorf("truncation changed the row count: %d vs %d", got, len(payload.Changes))
	}

	// The helper itself, including the boundary cases a table can hit: exactly
	// at the limit (no marker), one over (one hidden character), a limit of 0
	// (no truncation at all), and multi-byte text measured in RUNES.
	for _, tc := range []struct {
		name  string
		value string
		limit int
		want  string
	}{
		{"short", "0.35", 60, "0.35"},
		{"exactly at the limit", "abcdef", 6, "abcdef"},
		{"one over", "abcdefg", 6, "abcdef… (+1 chars)"},
		{"limit 0 means no limit", "abcdefg", 0, "abcdefg"},
		{"runes, not bytes", "héllo→wörld", 6, "héllo→… (+5 chars)"},
	} {
		if got := truncateRenderedValue(tc.value, tc.limit); got != tc.want {
			t.Errorf("truncateRenderedValue(%q, %d) [%s] = %q, want %q", tc.value, tc.limit, tc.name, got, tc.want)
		}
	}
}

// TestConfigDiffNeverCreatesAConfigFile: diff is an inspector. It reads two
// files and prints; the missing-file case above must not materialise either one.
func TestConfigDiffNeverCreatesAConfigFile(t *testing.T) {
	root, userPath := configSandbox(t)
	workspace := t.TempDir()
	configSandboxWorkspace(t, workspace)
	projectPath := filepath.Join(workspace, ".late", "podman-config.json")

	for _, args := range [][]string{
		{"diff"},
		{"diff", "--json"},
		{"diff", "--from", "effective", "--to", "project"},
		{"diff", "--only-unset"},
	} {
		runConfigOK(t, args...)
		for _, path := range []string{userPath, projectPath} {
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("`late config %s` created %s (os.Stat err = %v)", strings.Join(args, " "), path, err)
			}
		}
		assertNoConfigWritten(t, root)
	}
}
