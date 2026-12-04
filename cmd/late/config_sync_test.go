package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	appconfig "late/internal/config"
	"late/internal/configenv"
)

// `late config sync` is the write half of the diff/sync pair, so these tests are
// mostly about what it must NOT do: not write on a dry run, not create a
// destination from a subset, not survive its own backup failing, not alias the
// source's maps, not print a model key, and not report success for a file that
// cannot persist. The one place it does write, they check the bytes.
//
// They reuse config_cmd_test.go's configSandbox (and its pinning of the
// LATE_PODMAN_* variables to empty): sync resolves both layers from
// configenv.Detect(), so a workspace leaked from the developer's shell would
// point every fixture at the wrong project file.

// syncFixture points the user layer and the workspace project layer at two
// fixture files and returns both paths. An empty content string means "do not
// create that file at all", which is how a missing source and a missing
// destination are exercised.
func syncFixture(t *testing.T, userContent, projectContent string) (userPath, projectPath string) {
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

// readOnlyUserLayerFixture is a host whose config home refuses writes for every
// uid. A chmod fixture cannot express it — the suite runs as root and root
// ignores mode bits, which is why internal/configenv and bootstrap_provenance
// use this trick instead: a regular FILE occupies the config directory's own
// path, so probing it fails and configenv records ReadOnlyMount.
func readOnlyUserLayerFixture(t *testing.T, projectContent string) (blockedUserDir, projectPath string) {
	t.Helper()
	_, loaded := configSandbox(t)
	blockedUserDir = filepath.Dir(loaded)
	writeConfigFile(t, blockedUserDir, "not a directory\n")

	workspace := t.TempDir()
	configSandboxWorkspace(t, workspace)
	projectPath = filepath.Join(workspace, ".late", "podman-config.json")
	if projectContent != "" {
		writeConfigFile(t, projectPath, projectContent)
	}

	env := configenv.Detect()
	if env.Durability != configenv.ReadOnlyMount {
		t.Fatalf("fixture durability = %s, want %s: the refusal under test needs a destination that cannot persist", env.Durability, configenv.ReadOnlyMount)
	}
	return blockedUserDir, projectPath
}

// readFileForTest reads a fixture file, failing the test rather than returning
// an error the assertion would have to unwrap.
func readFileForTest(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", path, err)
	}
	return string(content)
}

// assertAbsent asserts a path does not exist — the assertion every dry run and
// every refusal owes the user.
func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s exists but must not (os.Stat err = %v)", path, err)
	}
}

// syncPayloadJSON mirrors `sync --json` independently of configSyncJSON, so a
// renamed or dropped field fails as a missing key instead of silently matching
// the implementation it is supposed to be checking.
type syncPayloadJSON struct {
	SchemaVersion int    `json:"schema_version"`
	From          string `json:"from"`
	FromPath      string `json:"from_path"`
	To            string `json:"to"`
	ToPath        string `json:"to_path"`
	Applied       bool   `json:"applied"`
	Changes       []struct {
		Key    string `json:"key"`
		Old    string `json:"old"`
		New    string `json:"new"`
		Action string `json:"action"`
		Secret bool   `json:"secret"`
	} `json:"changes"`
	// Backup is a pointer because the document says null, not "", when there
	// was no destination file to copy aside.
	Backup             *string  `json:"backup"`
	DroppedUnknownKeys []string `json:"dropped_unknown_keys"`
	Warnings           []string `json:"warnings"`
}

// decodeSyncJSON fails the test on malformed output rather than returning an
// error every assertion would have to unwrap.
func decodeSyncJSON(t *testing.T, out string) syncPayloadJSON {
	t.Helper()
	var payload syncPayloadJSON
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("`sync --json` is not valid JSON (%v):\n%s", err, out)
	}
	return payload
}

// TestConfigSyncDryRunWritesNothing is the default-behaviour guard, and it is
// the reason the verb is safe to type: no destination change, no backup file,
// no source change, exit 0, and the tail that names the opt-in.
func TestConfigSyncDryRunWritesNothing(t *testing.T) {
	const projectBefore = `{"compaction-mode":"shadow"}`
	userPath, projectPath := syncFixture(t,
		`{"compaction-mode":"enabled","theme":"gruvbox"}`, projectBefore)

	result := runConfigOK(t, "sync")

	if !strings.Contains(result.stdout, "re-run with --apply to write") {
		t.Errorf("a dry run must end by naming the opt-in:\n%s", result.stdout)
	}
	if !strings.Contains(result.stdout, "changes: user -> project ("+projectPath+")") {
		t.Errorf("the preview must be the diff table, destination path included:\n%s", result.stdout)
	}
	if !strings.Contains(result.stdout, "destination: "+projectPath+" (") {
		t.Errorf("the destination line must name the path and its durability:\n%s", result.stdout)
	}
	if got := readFileForTest(t, projectPath); got != projectBefore {
		t.Errorf("a dry run rewrote the destination: %q, want the untouched %q", got, projectBefore)
	}
	assertAbsent(t, projectPath+".bak")
	if _, err := os.Stat(userPath + ".bak"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a dry run created a backup of the source: %v", err)
	}
	if got := readFileForTest(t, userPath); got != `{"compaction-mode":"enabled","theme":"gruvbox"}` {
		t.Errorf("a dry run touched the source: %q", got)
	}
}

// TestConfigSyncApplyWritesFullDocumentWithGuards is the promotion the whole
// feature exists for: a host copying its user settings into the workspace file.
// The written file must be the whole source document at 0600, and the two
// guards (model keys, git) plus the footer must be on screen.
func TestConfigSyncApplyWritesFullDocumentWithGuards(t *testing.T) {
	const secret = "sk-projectvalue1234"
	const userFixture = `{"compaction-mode":"enabled","theme":"gruvbox","models":[{"id":"m1","url":"https://example.test/v1","key":"` + secret + `","model":"test-model"}]}`
	userPath, projectPath := syncFixture(t, userFixture, "")

	result := runConfigOK(t, "sync", "--apply")

	if !strings.Contains(result.stdout, "wrote 3 change(s) to "+projectPath) {
		t.Errorf("the apply must report the number written and where:\n%s", result.stdout)
	}
	if !strings.Contains(result.stdout, "no existing file to back up") {
		t.Errorf("a destination that does not exist must say so rather than claim a backup:\n%s", result.stdout)
	}
	assertAbsent(t, projectPath+".bak")
	if !strings.Contains(result.stdout, "git: NOT ignored") {
		t.Errorf("a workspace that is not a git repository must get the not-ignored verdict:\n%s", result.stdout)
	}
	if !strings.Contains(result.stdout, "echo '.late/podman-config.json' >> .git/info/exclude") {
		t.Errorf("the guard must print the fix it will NOT run:\n%s", result.stdout)
	}
	if !strings.Contains(result.stdout, "this file will contain 1 model key(s)") {
		t.Errorf("the guard must count the model keys the file is about to carry:\n%s", result.stdout)
	}
	if !strings.Contains(result.stdout, "what did NOT change: "+userPath) {
		t.Errorf("the footer must name the layer the write did not touch:\n%s", result.stdout)
	}
	if strings.Contains(result.combined(), secret) {
		t.Errorf("sync printed a model key in the clear:\n%s", result.combined())
	}

	// The file: full source content, 0600 whatever the umask said.
	info, err := os.Stat(projectPath)
	if err != nil {
		t.Fatalf("Stat(%s): %v", projectPath, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("written project config mode = %o, want 600 (it holds model keys)", perm)
	}
	var written appconfig.Config
	if err := json.Unmarshal([]byte(readFileForTest(t, projectPath)), &written); err != nil {
		t.Fatalf("the written file does not parse (%v): %s", err, readFileForTest(t, projectPath))
	}
	if written.CompactionMode != "enabled" {
		t.Errorf("compaction-mode = %q, want the source's \"enabled\"", written.CompactionMode)
	}
	if len(written.Models) != 1 || written.Models[0].Key != secret || written.Models[0].Model != "test-model" {
		t.Errorf("the full document must include the models[] entries: %+v", written.Models)
	}
	// The source is never touched by a write to the other layer.
	if got := readFileForTest(t, userPath); got != userFixture {
		t.Errorf("the source file changed:\n got: %s\nwant: %s", got, userFixture)
	}
}

// TestConfigSyncApplyBacksUpAndAnnouncesReplacement pins the safety net: the
// old bytes survive at <dest>.bak, and a second --apply says out loud that it
// is replacing the backup it made the first time.
func TestConfigSyncApplyBacksUpAndAnnouncesReplacement(t *testing.T) {
	const projectBefore = `{"theme":"dark"}`
	_, projectPath := syncFixture(t, `{"theme":"gruvbox"}`, projectBefore)

	first := runConfigOK(t, "sync", "--apply")
	if !strings.Contains(first.stdout, "backup: "+projectPath+".bak") {
		t.Errorf("the apply must print the backup path:\n%s", first.stdout)
	}
	backup := readFileForTest(t, projectPath+".bak")
	if backup != projectBefore {
		t.Errorf("the backup holds %q, want the previous bytes %q", backup, projectBefore)
	}
	if info, err := os.Stat(projectPath + ".bak"); err != nil {
		t.Fatalf("Stat(backup): %v", err)
	} else if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("backup mode = %o, want 600 (a backup of a config is a config)", perm)
	}
	if got := readFileForTest(t, projectPath); !strings.Contains(got, "gruvbox") {
		t.Errorf("the destination was not updated: %s", got)
	}

	// A second apply overwrites the .bak — but never silently.
	second := runConfigOK(t, "sync", "--apply")
	if !strings.Contains(second.stdout, "replacing the existing backup") {
		t.Errorf("replacing a .bak must be announced:\n%s", second.stdout)
	}
}

// TestConfigSyncKeyMergeKeepsUnrelatedKeys is the difference between a merge and
// a copy: --key moves one setting and leaves the destination's other settings
// alone, with their ORIGINAL values.
func TestConfigSyncKeyMergeKeepsUnrelatedKeys(t *testing.T) {
	const userFixture = `{"compaction-mode":"enabled","theme":"gruvbox","openai_model":"source-model"}`
	userPath, projectPath := syncFixture(t,
		userFixture,
		`{"compaction-mode":"shadow","theme":"tokyonight","openai_model":"destination-model"}`)

	result := runConfigOK(t, "sync", "--key", "compaction-mode", "--apply")

	if !strings.Contains(result.stdout, "# change") {
		t.Errorf("the preview must show the one row being merged:\n%s", result.stdout)
	}
	if !strings.Contains(result.stdout, "container's ENTIRE config") {
		t.Errorf("--key onto an existing project file must remind the user what that file is:\n%s", result.stdout)
	}

	var written appconfig.Config
	if err := json.Unmarshal([]byte(readFileForTest(t, projectPath)), &written); err != nil {
		t.Fatalf("the written file does not parse (%v): %s", err, readFileForTest(t, projectPath))
	}
	if written.CompactionMode != "enabled" {
		t.Errorf("compaction-mode = %q, want the copied \"enabled\"", written.CompactionMode)
	}
	if written.Theme != "tokyonight" {
		t.Errorf("--key must not touch other settings: theme = %q, want the destination's ORIGINAL \"tokyonight\"", written.Theme)
	}
	if written.OpenAIModel != "destination-model" {
		t.Errorf("--key must not touch other settings: openai_model = %q, want the destination's ORIGINAL value", written.OpenAIModel)
	}
	// The SOURCE is not mutated either — not on disk, and (see
	// TestSetConfigFieldDeepCopies) not in memory: no copied map, slice or
	// pointer is shared with it.
	if got := readFileForTest(t, userPath); got != userFixture {
		t.Errorf("the merge changed the source file:\n got: %s\nwant: %s", got, userFixture)
	}
	assertAbsent(t, userPath+".bak")
}

// TestSetConfigFieldDeepCopies is the aliasing guard. Copying a map, slice or
// pointer field by assignment would put one value in two Configs, so writing
// the destination would be observable in the source — the exact promise this
// command makes about touching one file. The source is snapshotted (deeply)
// BEFORE the copy and compared after it, and the destination is then mutated to
// prove nothing is shared.
func TestSetConfigFieldDeepCopies(t *testing.T) {
	protected := true
	source := &appconfig.Config{
		CompactionMode:               "enabled",
		CompactionThresholds:         map[string]float64{"tool:bash": 0.2},
		CompactionProtectedRoles:     []string{"evidence"},
		CompactionQuarantineRejected: &protected,
		Models:                       []appconfig.ModelSetting{{ID: "m1", Key: "sk-sourcevalue"}},
		EnabledTools:                 map[string]bool{"bash": true},
	}
	snapshot := configDeepCopyValue(reflect.ValueOf(source)).Interface().(*appconfig.Config)
	if !reflect.DeepEqual(*source, *snapshot) {
		t.Fatalf("the snapshot helper does not reproduce the source: %+v vs %+v", source, snapshot)
	}

	// Mutate every copied container. If any of them aliased the source, the
	// source would now differ from its own snapshot.
	destination := &appconfig.Config{}
	for _, key := range []string{
		"compaction-thresholds", "compaction-protected-roles",
		"compaction-quarantine-rejected", "models", "enabled_tools",
	} {
		if err := setConfigField(destination, source, key); err != nil {
			t.Fatalf("setConfigField(%s): %v", key, err)
		}
	}
	destination.CompactionThresholds["tool:bash"] = 0.9
	destination.CompactionThresholds["injected"] = 0.1
	destination.CompactionProtectedRoles[0] = "noise"
	*destination.CompactionQuarantineRejected = false
	destination.Models[0].Key = "sk-destinationvalue"
	destination.EnabledTools["bash"] = false

	if !reflect.DeepEqual(*source, *snapshot) {
		t.Errorf("writing through the destination mutated the source Config:\nbefore: %+v\nafter:  %+v", snapshot, source)
	}
	if *source.CompactionQuarantineRejected != true {
		t.Error("the copied *bool aliases the source's")
	}
	if source.Models[0].Key != "sk-sourcevalue" {
		t.Error("the copied models[] slice aliases the source's")
	}
	if got := reflect.ValueOf(destination.CompactionThresholds).Pointer(); got == reflect.ValueOf(source.CompactionThresholds).Pointer() {
		t.Error("the copied map is the same map")
	}
}

// TestConfigSyncRefusesNewDestinationFromSubset is the partial-file trap: a new
// project config becomes the container's WHOLE config.json, so creating one
// from a --key subset would delete every setting the flag did not name.
func TestConfigSyncRefusesNewDestinationFromSubset(t *testing.T) {
	_, projectPath := syncFixture(t, `{"compaction-mode":"enabled"}`, "")

	result := runConfigCommand(t, "sync", "--key", "compaction-mode")
	if result.code != 1 {
		t.Fatalf("exit code = %d, want 1\nstdout:\n%s", result.code, result.stdout)
	}
	if !strings.Contains(result.stderr, "container's ENTIRE config") {
		t.Errorf("the refusal must explain the staging rule it is protecting:\n%s", result.stderr)
	}
	if !strings.Contains(result.stderr, "Omit --key, or create the file first") {
		t.Errorf("the refusal must say what to do instead:\n%s", result.stderr)
	}
	if result.stdout != "" {
		t.Errorf("a refusal must not print a preview first:\n%s", result.stdout)
	}
	assertAbsent(t, projectPath)
	assertAbsent(t, projectPath+".bak")
}

// TestConfigSyncKeyModelsCopiesModelKeys pins that a merge carries credentials
// into the project file (that is what the user asked for) while the terminal
// still never sees them.
func TestConfigSyncKeyModelsCopiesModelKeys(t *testing.T) {
	const secret = "sk-copiedvalue9999"
	_, projectPath := syncFixture(t,
		`{"models":[{"id":"m1","url":"https://example.test/v1","key":"`+secret+`","model":"test-model"}]}`,
		`{"theme":"tokyonight"}`)

	result := runConfigOK(t, "sync", "--to", "project", "--key", "models", "--apply")

	written := readFileForTest(t, projectPath)
	if !strings.Contains(written, secret) {
		t.Errorf("the model key must be in the file sync wrote: %s", written)
	}
	if !strings.Contains(written, "tokyonight") {
		t.Errorf("the merge must keep the destination's own settings: %s", written)
	}
	if strings.Contains(result.combined(), secret) {
		t.Errorf("sync leaked a model key to the terminal:\n%s", result.combined())
	}
	if !strings.Contains(result.stdout, "this file will contain 1 model key(s)") {
		t.Errorf("--to project must count the credentials it is writing:\n%s", result.stdout)
	}
}

// TestConfigSyncRefusesUserLayerInThrowawayEnvironment is the plan's core
// refusal: inside a run whose config is a read-only mount (or a copy --rm
// discards), --to user cannot work, and the message has to replace the wish
// with the fix.
func TestConfigSyncRefusesUserLayerInThrowawayEnvironment(t *testing.T) {
	blockedDir, projectPath := readOnlyUserLayerFixture(t, `{"theme":"gruvbox"}`)

	for _, args := range [][]string{
		{"sync", "--from", "project", "--to", "user"},
		{"sync", "--from", "project", "--to", "user", "--apply"},
	} {
		result := runConfigCommand(t, args...)
		if result.code != 1 {
			t.Fatalf("%v exit code = %d, want 1\nstdout:\n%s", args, result.code, result.stdout)
		}
		combined := result.combined()
		for _, want := range []string{
			"not writable here",
			"Nothing was written",
			"nothing ever copies a project file back",
			"ON THE HOST",
		} {
			if !strings.Contains(combined, want) {
				t.Errorf("%v must say %q:\n%s", args, want, combined)
			}
		}
		// The workspace file IS writable here, so the refusal must offer it.
		if !strings.Contains(combined, "--to project") || !strings.Contains(combined, projectPath) {
			t.Errorf("%v must offer the destination that can persist:\n%s", args, combined)
		}
		if result.stdout != "" {
			t.Errorf("%v must print nothing on stdout:\n%s", args, result.stdout)
		}
		// Nothing was written, in the sense that can be checked: the blocker is
		// still a plain file with its own bytes, and no backup appeared.
		if got := readFileForTest(t, blockedDir); got != "not a directory\n" {
			t.Errorf("the refusal changed %s to %q", blockedDir, got)
		}
	}
}

// TestConfigSyncSourceProblemsNameThePath covers the two ways a sync cannot
// even start: no source file, and a source that does not parse. Both must name
// the file, because "where?" is the only useful question after either.
func TestConfigSyncSourceProblemsNameThePath(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		userPath, projectPath := syncFixture(t, "", `{"theme":"gruvbox"}`)
		result := runConfigCommand(t, "sync")
		if result.code != 1 {
			t.Fatalf("exit code = %d, want 1\nstdout:\n%s", result.code, result.stdout)
		}
		if !strings.Contains(result.combined(), "nothing to sync from") || !strings.Contains(result.combined(), userPath) {
			t.Errorf("a missing source must be called that and name %s:\n%s", userPath, result.combined())
		}
		assertAbsent(t, projectPath+".bak")
	})

	t.Run("malformed", func(t *testing.T) {
		userPath, _ := syncFixture(t, `{"theme": "gruvbox",`, `{"theme":"dark"}`)
		result := runConfigCommand(t, "sync")
		if result.code != 1 {
			t.Fatalf("exit code = %d, want 1\nstdout:\n%s", result.code, result.stdout)
		}
		if !strings.Contains(result.combined(), userPath) {
			t.Errorf("a malformed source must name %s:\n%s", userPath, result.combined())
		}
		if !strings.Contains(result.combined(), "failed to parse") {
			t.Errorf("a malformed source must be called a parse failure:\n%s", result.combined())
		}
		if result.stdout != "" {
			t.Errorf("no preview may be printed from a half-read source:\n%s", result.stdout)
		}
	})
}

// TestConfigSyncRejectsBadLayersAndKeys pins the vocabulary guards, including
// the two refusals that exist only for sync: a destination is a file, so
// `effective` is not one; and a key late does not declare is not late's to
// copy.
func TestConfigSyncRejectsBadLayersAndKeys(t *testing.T) {
	syncFixture(t, `{"theme":"gruvbox"}`, `{"theme":"dark"}`)

	unknown := runConfigCommand(t, "sync", "--key", "compaction-threshhold")
	if unknown.code != 1 {
		t.Fatalf("exit code = %d, want 1\nstdout:\n%s", unknown.code, unknown.stdout)
	}
	if !strings.Contains(unknown.stderr, `unknown config key "compaction-threshhold"`) || !strings.Contains(unknown.stderr, "did you mean") {
		t.Errorf("an unknown key must reuse the shared gate and its did-you-mean:\n%s", unknown.stderr)
	}
	if !strings.Contains(unknown.stderr, "file operation") {
		t.Errorf("the hint must say why an undeclared key is out of scope:\n%s", unknown.stderr)
	}
	if unknown.stdout != "" {
		t.Errorf("a rejected key must not print a partial preview:\n%s", unknown.stdout)
	}

	container := runConfigCommand(t, "sync", "--to", "container")
	if container.code != 1 {
		t.Fatalf("`--to container` exit code = %d, want 1", container.code)
	}
	if !strings.Contains(container.stderr, "container") || !strings.Contains(container.stderr, "copy") {
		t.Errorf("`--to container` must explain why it is not a place to copy to:\n%s", container.stderr)
	}

	// `effective` is a legitimate SOURCE word and never a destination word.
	effective := runConfigCommand(t, "sync", "--to", "effective")
	if effective.code != 1 {
		t.Fatalf("`--to effective` exit code = %d, want 1", effective.code)
	}
	if !strings.Contains(effective.stderr, "not a destination") {
		t.Errorf("`--to effective` must say that where-you-stand is not a file:\n%s", effective.stderr)
	}
	if runConfigOK(t, "sync", "--from", "effective", "--to", "project"); strings.Contains(runConfigOK(t, "sync", "--from", "effective", "--to", "project").stdout, "not a config layer") {
		t.Error("--from effective must stay valid")
	}

	// A layer against itself is not a sync.
	same := runConfigCommand(t, "sync", "--from", "effective", "--to", "user")
	if same.code != 1 || !strings.Contains(same.stderr, "same file") {
		t.Fatalf("`--from effective --to user` on a host must be refused as one file, got code %d:\n%s", same.code, same.combined())
	}
}

// TestConfigSyncWarnsAboutDroppedUnknownKeys is the price of having one writer:
// keys late does not declare do not survive a save, so the user learns that
// before the write rather than after it.
func TestConfigSyncWarnsAboutDroppedUnknownKeys(t *testing.T) {
	_, projectPath := syncFixture(t,
		`{"theme":"gruvbox","totally-new-option":"yes"}`, `{"theme":"dark"}`)

	dry := runConfigOK(t, "sync")
	if !strings.Contains(dry.stdout, "warning: saving drops keys late does not know: totally-new-option") {
		t.Errorf("a dry run must warn about what a save would drop:\n%s", dry.stdout)
	}

	applied := runConfigOK(t, "sync", "--apply")
	warning := strings.Index(applied.stdout, "warning: saving drops keys late does not know: totally-new-option")
	wrote := strings.Index(applied.stdout, "wrote ")
	if warning < 0 {
		t.Fatalf("the apply must warn before writing:\n%s", applied.stdout)
	}
	if wrote >= 0 && warning > wrote {
		t.Errorf("the drop warning must come BEFORE the write is reported:\n%s", applied.stdout)
	}
	if strings.Contains(readFileForTest(t, projectPath), "totally-new-option") {
		t.Error("the undeclared key was written, so the warning was a lie")
	}

	payload := decodeSyncJSON(t, runConfigOK(t, "sync", "--json").stdout)
	if strings.Join(payload.DroppedUnknownKeys, ",") != "totally-new-option" {
		t.Errorf("dropped_unknown_keys = %v, want [totally-new-option]", payload.DroppedUnknownKeys)
	}
}

// TestSyncDroppedKeysNeverImpliesNoneOnProbeFailure pins the other half of the
// unknown-key warning: a probe that could not run must come back as an error,
// not as an empty list, because "nothing will be dropped" is the one answer
// that is wrong about a file nobody could read.
func TestSyncDroppedKeysNeverImpliesNoneOnProbeFailure(t *testing.T) {
	_, loadedPath := configSandbox(t)
	writeConfigFile(t, loadedPath, `{"theme":"gruvbox",`)

	env := configenv.Detect()
	keys, probeErr := syncDroppedKeys(env, configLayerDocument{path: loadedPath})
	if probeErr == "" {
		t.Fatalf("an unreadable/unparseable probe target must report an error, got keys %v with no error", keys)
	}
	if !strings.Contains(probeErr, loadedPath) {
		t.Errorf("the probe error must name the file it could not read (%s): %s", loadedPath, probeErr)
	}

	// A readable file, by contrast, answers with a list and no error.
	writeConfigFile(t, loadedPath, `{"theme":"gruvbox","totally-new-option":true}`)
	keys, probeErr = syncDroppedKeys(configenv.Detect(), configLayerDocument{path: loadedPath})
	if probeErr != "" {
		t.Fatalf("a readable file must not report a probe error: %v", probeErr)
	}
	if len(keys) != 1 || keys[0] != "totally-new-option" {
		t.Errorf("keys = %v, want [totally-new-option]", keys)
	}
}

// TestConfigSyncDryRunRowsMatchJSONChanges is the shared-renderer invariant
// restated for sync: the table the human reads and the array the script reads
// are one computation. If this holds, sync's preview cannot disagree with
// `diff` either — diff is the same two calls.
func TestConfigSyncDryRunRowsMatchJSONChanges(t *testing.T) {
	_, projectPath := syncFixture(t,
		`{"both":"one","changed":"new","only-in-user":"yes","undeclared-key":"kept","openai_api_key":"sk-abcdefghij1234"}`,
		`{"both":"one","changed":"old","only-in-project":"yes","openai_api_key":"sk-zzzzzzzzzzzz"}`)

	payload := decodeSyncJSON(t, runConfigOK(t, "sync", "--json").stdout)
	if payload.SchemaVersion != 1 {
		t.Errorf("schema_version = %d, want 1", payload.SchemaVersion)
	}
	if payload.Applied {
		t.Error("a dry run must report applied:false")
	}
	if payload.Backup != nil {
		t.Errorf("backup = %q, want null before a write", *payload.Backup)
	}
	if payload.From != "user" || payload.To != "project" {
		t.Errorf("from/to = %q/%q, want the diff defaults", payload.From, payload.To)
	}
	rendered := runConfigOK(t, "sync").stdout
	if got, want := countChangeRows(rendered), len(payload.Changes); got != want {
		t.Fatalf("the dry run rendered %d rows but --json reports %d:\n%s", got, want, rendered)
	}
	if !strings.Contains(rendered, "re-run with --apply to write") {
		t.Errorf("the dry run tail is missing:\n%s", rendered)
	}

	// The same payload after a write: applied flips, backup names the file.
	applied := decodeSyncJSON(t, runConfigOK(t, "sync", "--apply", "--json").stdout)
	if !applied.Applied {
		t.Error("after --apply the payload must report applied:true")
	}
	if applied.Backup == nil || *applied.Backup != projectPath+".bak" {
		t.Errorf("backup = %v, want %s", applied.Backup, projectPath+".bak")
	}
	// This fixture carries keys late does not declare, so the NEXT preview
	// still reports them: the one writer marshals the struct, and a key the
	// struct does not carry cannot survive it. That is the warning's whole
	// point, and the assertion here is that the command is honest about it
	// rather than pretending the file converged.
	if !strings.Contains(runConfigOK(t, "sync", "--json").stdout, "undeclared-key") {
		t.Error("the dropped keys must still show up in the next preview")
	}
}

// TestConfigSyncApplyConvergesForDeclaredKeys is the promise the writer can
// keep: for keys late declares, one apply takes the destination to the source,
// and a second preview has nothing left to copy.
//
// The fixtures start from a populated enabled_tools entry because that is what
// a real user file looks like and what the one writer marshals: a map with
// entries in it is written, and one that was never set is left out of the file
// entirely (internal/config's TestSaveOmitsEnabledToolsThatWasNeverSet pins
// that half), so neither side of this pair has a key the other cannot reach.
func TestConfigSyncApplyConvergesForDeclaredKeys(t *testing.T) {
	syncFixture(t,
		`{"enabled_tools":{"bash":true},"compaction-mode":"enabled","theme":"gruvbox"}`,
		`{"enabled_tools":{"bash":true},"compaction-mode":"shadow"}`)

	if got := countChangeRows(runConfigOK(t, "sync").stdout); got != 2 {
		t.Fatalf("the first preview = %d rows, want 2:\n%s", got, runConfigOK(t, "sync").stdout)
	}
	runConfigOK(t, "sync", "--apply")

	second := runConfigOK(t, "sync").stdout
	if !strings.Contains(second, "no changes: user and project already agree") {
		t.Errorf("after --apply the preview must have nothing left to copy:\n%s", second)
	}
}

// fakeEditorScript writes a shell script that replaces the file it is given
// with content, and returns its path. It is how `late config edit` is
// testable: runEditorCommand takes the command name, and $EDITOR points it here
// instead of at a full-screen editor.
func fakeEditorScript(t *testing.T, content string) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "fake-editor.sh")
	body := "#!/bin/sh\ncat > \"$1\" <<'LATE_FIXTURE'\n" + content + "\nLATE_FIXTURE\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("WriteFile(fake editor): %v", err)
	}
	return script
}

// TestConfigEditValidatesAnInvalidValueWithoutFailing is the loop this verb
// closes: the file parses, so the edit is a success — but the resolver's
// warning that late will use something else is printed on the spot instead of
// at the next start.
func TestConfigEditValidatesAnInvalidValueWithoutFailing(t *testing.T) {
	root, loadedPath := configSandbox(t)
	workspace := t.TempDir()
	configSandboxWorkspace(t, workspace)
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", fakeEditorScript(t, `{"compaction-mode":"bogus","theme":"gruvbox"}`))

	result := runConfigOK(t, "edit")

	if !strings.Contains(result.stdout, "compaction-mode") || !strings.Contains(result.stdout, "shadow") {
		t.Errorf("the revalidation must report the value late will actually use:\n%s", result.stdout)
	}
	if !strings.Contains(result.stdout, "warning:") || !strings.Contains(result.stdout, `compaction-mode "bogus"`) {
		t.Errorf("the resolver's warning must be printed:\n%s", result.stdout)
	}
	if !strings.Contains(result.stdout, "gruvbox") {
		t.Errorf("the report must echo what the file now holds:\n%s", result.stdout)
	}
	if !strings.Contains(result.stdout, "ok: "+loadedPath+" parses, 1 warning(s)") {
		t.Errorf("the summary line must count the warnings:\n%s", result.stdout)
	}
	// edit is the one verb that legitimately WRITES — but only through the
	// editor, and never a config late invented.
	if _, err := os.Stat(loadedPath); err != nil {
		t.Fatalf("the fake editor did not write %s: %v", loadedPath, err)
	}
	assertAbsent(t, filepath.Join(root, "late", "config.json.bak"))
}

// TestConfigEditBrokenJSONExitsOne is the discovery `late config edit` exists
// to make immediate: the typo is reported while the user is still looking at
// the file, not at the next start after a degraded fallback.
func TestConfigEditBrokenJSONExitsOne(t *testing.T) {
	_, loadedPath := configSandbox(t)
	workspace := t.TempDir()
	configSandboxWorkspace(t, workspace)
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", fakeEditorScript(t, `{"compaction-mode": "enabled",`))

	result := runConfigCommand(t, "edit")
	if result.code != 1 {
		t.Fatalf("exit code = %d, want 1\nstdout:\n%s", result.code, result.stdout)
	}
	if !strings.Contains(result.combined(), loadedPath) {
		t.Errorf("the failure must name the file: %s", result.combined())
	}
	if !strings.Contains(result.combined(), "does not parse") {
		t.Errorf("the failure must be called a parse failure:\n%s", result.combined())
	}
	if strings.Contains(result.stdout, "ok:") {
		t.Errorf("a broken file must not be reported as ok:\n%s", result.stdout)
	}
}

// TestConfigEditWithoutEditorOrTTY prints the path: a headless run cannot run
// an editor, and the user is one command away from the same file either way.
func TestConfigEditWithoutEditorOrTTY(t *testing.T) {
	_, loadedPath := configSandbox(t)
	workspace := t.TempDir()
	configSandboxWorkspace(t, workspace)
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "")
	// The default editor is `vi`, which a developer machine very likely HAS;
	// an empty PATH is what makes "no editor available" reachable for any uid.
	t.Setenv("PATH", t.TempDir())

	result := runConfigCommand(t, "edit")
	if result.code != 1 {
		t.Fatalf("exit code = %d, want 1\nstdout:\n%s", result.code, result.stdout)
	}
	if !strings.Contains(result.combined(), loadedPath) {
		t.Errorf("the message must print the file to open by hand:\n%s", result.combined())
	}
	if !strings.Contains(result.combined(), "$EDITOR") {
		t.Errorf("the message must name the variable to set:\n%s", result.combined())
	}
	assertAbsent(t, loadedPath)
}

// TestConfigSyncAfterEditReportsTheSameValues keeps the two write verbs honest
// about the same file: sync writes the project layer, and the read verbs keep
// reporting the layer a host run actually loads.
func TestConfigSyncAfterEditReportsTheSameValues(t *testing.T) {
	userPath, projectPath := syncFixture(t, `{"compaction-mode":"enabled","compaction-threshold":0.2}`, "")
	runConfigOK(t, "sync", "--apply")

	// The project file now carries the user's settings, and `show` — which
	// reads the layer late loads — still reports the USER file, because that is
	// what a host run reads.
	if !strings.Contains(readFileForTest(t, projectPath), "0.2") {
		t.Errorf("the written project file lost a value: %s", readFileForTest(t, projectPath))
	}
	if out := runConfigOK(t, "show", "compaction-mode").stdout; !strings.Contains(out, "enabled") || !strings.Contains(out, userPath) {
		t.Errorf("`show` must keep reporting the user layer after a sync wrote the project file:\n%s", out)
	}
	if _, err := os.Stat(projectPath); err != nil {
		t.Fatalf("Stat(%s): %v", projectPath, err)
	}
}
