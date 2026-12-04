package configenv

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// envLookup adapts a map into the environment source DetectAt takes, so a test
// sets exactly the launcher variables it cares about and inherits nothing from
// the developer's own shell.
func envLookup(values map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	}
}

// mkdir is the fixture for directories: an absent directory and an empty one
// mean different things to the prober, so tests need to make the empty one.
func mkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatalf("MkdirAll(%s): %v", path, err)
	}
}

// writeFile fails the test rather than shrugging: a fixture that silently fails
// to land turns into a passing test about nothing.
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	mkdir(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
}

// world is the fixture every DetectAt test starts from: a config dir holding a
// config.json, a workspace holding nothing, and a staging path in a third
// directory so a staged copy can never be mistaken for a host file. Each test
// bends exactly one of those facts.
type world struct {
	configDir    string
	workspace    string
	stagingPath  string
	loadedPath   string
	projectPath  string
	home         string
	launcherVars map[string]string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	root := t.TempDir()
	w := &world{
		configDir:    filepath.Join(root, "config", "late"),
		workspace:    filepath.Join(root, "repo"),
		stagingPath:  filepath.Join(root, "staging", "config.json"),
		launcherVars: map[string]string{},
	}
	// LateDataDir is HOME-derived and DetectAt resolves it, so the fixture
	// re-homes the test: nothing in the suite reads or stats the real home.
	w.home = filepath.Join(root, "home")
	t.Setenv("HOME", w.home)
	w.loadedPath = filepath.Join(w.configDir, "config.json")
	w.projectPath = filepath.Join(w.workspace, ".late", "podman-config.json")
	writeFile(t, w.loadedPath, "{\n  \"model\": \"jev-latest\"\n}\n")
	mkdir(t, w.workspace) // the workspace exists and has no project file
	return w
}

// detect runs DetectAt over the fixture with the launcher variables as they
// stand, so a test reads as "set one fact, assert what followed".
func (w *world) detect(t *testing.T) Environment {
	t.Helper()
	return DetectAt(w.configDir, w.stagingPath, w.workspace, envLookup(w.launcherVars), w.workspace)
}

// layer fetches a layer and fails the test when the run does not describe it.
func layer(t *testing.T, e Environment, l Layer) LayerInfo {
	t.Helper()
	li, ok := e.Layer(l)
	if !ok {
		t.Fatalf("Environment.Layer(%q) found no such layer; layers = %+v", l, e.Layers)
	}
	return li
}

// TestDetectAtPlainHostRun: a writable config directory with no project file is
// the boring case and must stay boring — durable, user layer in force, nothing
// shadowing anything, loaded path named in the one-liner the CLI prints.
func TestDetectAtPlainHostRun(t *testing.T) {
	w := newWorld(t)
	e := w.detect(t)

	if e.Durability != DurableHome {
		t.Errorf("Durability = %q, want %q", e.Durability, DurableHome)
	}
	if !e.Writable {
		t.Errorf("Writable = false, want true for a fresh writable config dir")
	}
	user := layer(t, e, LayerUser)
	if user.Path != w.loadedPath {
		t.Errorf("user layer Path = %q, want %q", user.Path, w.loadedPath)
	}
	if !user.Exists || !user.InForce || user.ShadowedBy != "" {
		t.Errorf("user layer = exists %v in-force %v shadowed-by %q, want exists, in force, unshadowed",
			user.Exists, user.InForce, user.ShadowedBy)
	}
	if !user.Writable {
		t.Errorf("user layer Writable = false, want true")
	}
	if user.Explain == "" {
		t.Errorf("user layer Explain is empty; every layer owes the user a sentence")
	}
	if e.ProjectPath != w.projectPath {
		t.Errorf("ProjectPath = %q, want %q", e.ProjectPath, w.projectPath)
	}
	if e.ProjectExists || e.ProjectShadowing {
		t.Errorf("ProjectExists %v / ProjectShadowing %v, want both false with no project file",
			e.ProjectExists, e.ProjectShadowing)
	}
	if project := layer(t, e, LayerProject); project.Exists || project.InForce {
		t.Errorf("absent project layer = exists %v in-force %v, want both false", project.Exists, project.InForce)
	}
	// The container layer is evidence-gated, never inferred from durability.
	if _, ok := e.Layer(LayerContainer); ok != e.InContainer {
		t.Errorf("container layer present = %v but InContainer = %v; it must exist exactly inside a container", ok, e.InContainer)
	}
	summary := e.Summary()
	if !strings.Contains(summary, w.loadedPath) {
		t.Errorf("Summary() = %q, want it to name the loaded path %q", summary, w.loadedPath)
	}
	if !strings.Contains(summary, string(DurableHome)) {
		t.Errorf("Summary() = %q, want it to name the durability %q", summary, DurableHome)
	}
	if edit, dur := e.EditThis(); edit != w.loadedPath || dur != DurableHome {
		t.Errorf("EditThis() = (%q, %q), want (%q, %q)", edit, dur, w.loadedPath, DurableHome)
	}
}

// TestDetectAtReadOnlyConfigDir: a config directory that refuses writes is
// read-only, and the probe — not the mount table — is what says so.
func TestDetectAtReadOnlyConfigDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: root bypasses the 0o500 mode bits, so the probe would succeed")
	}
	w := newWorld(t)
	if err := os.Chmod(w.configDir, 0o500); err != nil {
		t.Fatalf("Chmod(%s, 0500): %v", w.configDir, err)
	}
	t.Cleanup(func() { _ = os.Chmod(w.configDir, 0o700) })

	e := w.detect(t)
	if e.Durability != ReadOnlyMount {
		t.Fatalf("Durability = %q, want %q", e.Durability, ReadOnlyMount)
	}
	if e.Writable {
		t.Errorf("Writable = true on a 0o500 directory")
	}
	user := layer(t, e, LayerUser)
	if user.Writable {
		t.Errorf("user layer Writable = true on a read-only config dir")
	}
	if user.Explain == "" {
		t.Errorf("user layer Explain is empty on the read-only path")
	}
	// Read-only durability is not container-ness: on a plain host this is a
	// permissions problem with a chmod-sized fix, and blaming the launcher
	// would send the user looking for a mount that is not there.
	if !e.InContainer && strings.Contains(user.Explain, "late-podman") {
		t.Errorf("user Explain = %q, want a permissions answer rather than a launcher one outside a container", user.Explain)
	}
	// The advice still has to be actionable: the workspace is writable here.
	if edit, dur := e.EditThis(); edit != w.projectPath || dur != DurableHome {
		t.Errorf("EditThis() = (%q, %q), want the durable project file (%q, %q)", edit, dur, w.projectPath, DurableHome)
	}
}

// TestDetectAtStagingMarkerBeatsWritableDir is the case a naive implementation
// gets wrong, asserted explicitly: late-podman keeps the read-only staging
// mount in place exactly when it COPIED the config into the container's own
// filesystem, and that copy is writable. A writability-only check reports
// "durable" there, the user saves, and the next run re-stages the old file.
func TestDetectAtStagingMarkerBeatsWritableDir(t *testing.T) {
	w := newWorld(t)
	writeFile(t, w.stagingPath, "{\n  \"model\": \"staged\"\n}\n")
	w.launcherVars[envWorkspace] = w.workspace

	e := w.detect(t)
	if !e.Writable {
		t.Fatalf("Writable = false; this test only means anything with a writable config dir")
	}
	if e.Durability != EphemeralCopy {
		t.Fatalf("Durability = %q, want %q despite the writable config dir", e.Durability, EphemeralCopy)
	}
	container := layer(t, e, LayerContainer)
	if !container.InForce {
		t.Errorf("container layer InForce = false, want true: the copy IS this run's config")
	}
	if !container.Writable {
		t.Errorf("container layer Writable = false; a write there does succeed — that is the trap")
	}
	if !strings.Contains(container.Explain, "lost") {
		t.Errorf("container layer Explain = %q, want it to warn that the write is lost", container.Explain)
	}
	if user := layer(t, e, LayerUser); !strings.Contains(user.Explain, "copy") {
		t.Errorf("user layer Explain = %q, want it to name the copy mechanism", user.Explain)
	}
	// The recommendation must move off the file that accepts writes.
	if edit, dur := e.EditThis(); edit != w.projectPath || dur != DurableHome {
		t.Errorf("EditThis() = (%q, %q), want the durable project file (%q, %q)", edit, dur, w.projectPath, DurableHome)
	}
	if !strings.Contains(e.Summary(), string(EphemeralCopy)) {
		t.Errorf("Summary() = %q, want it to name the durability %q", e.Summary(), EphemeralCopy)
	}
}

// TestDetectAtProjectFileShadowsUserInsideARun: inside a late-podman run the
// launcher stages the workspace file as the container's config.json, so that
// file is in force and the user file — the one `late` nominally loads — is the
// shadowed one.
func TestDetectAtProjectFileShadowsUserInsideARun(t *testing.T) {
	w := newWorld(t)
	writeFile(t, w.projectPath, "{\n  \"model\": \"project\"\n}\n")
	w.launcherVars[envWorkspace] = w.workspace
	w.launcherVars[envConfigOrigin] = originWorkspaceProject
	w.launcherVars[envConfigSource] = "/host/repo/.late/podman-config.json"

	e := w.detect(t)
	if !e.ProjectExists {
		t.Errorf("ProjectExists = false, want true for a staged project file")
	}
	if !e.ProjectShadowing {
		t.Errorf("ProjectShadowing = false, want true inside a late-podman run")
	}
	if project := layer(t, e, LayerProject); !project.InForce {
		t.Errorf("project layer InForce = false, want true")
	}
	user := layer(t, e, LayerUser)
	if user.InForce {
		t.Errorf("user layer InForce = true, want false: the project file replaced it")
	}
	if user.ShadowedBy != LayerProject {
		t.Errorf("user layer ShadowedBy = %q, want %q", user.ShadowedBy, LayerProject)
	}
	if e.LauncherOrigin != originWorkspaceProject {
		t.Errorf("LauncherOrigin = %q, want %q", e.LauncherOrigin, originWorkspaceProject)
	}
	if e.LauncherSourcePath != "/host/repo/.late/podman-config.json" {
		t.Errorf("LauncherSourcePath = %q, want the host path the launcher reported", e.LauncherSourcePath)
	}
}

// TestDetectAtOverrideOriginDoesNotShadow: launcher precedence puts --config /
// LATE_PODMAN_CONFIG above .late/podman-config.json, so a project file that
// merely exists is in force for nobody when the run was started with an
// explicit config.
func TestDetectAtOverrideOriginDoesNotShadow(t *testing.T) {
	w := newWorld(t)
	writeFile(t, w.projectPath, "{\n  \"model\": \"project\"\n}\n")
	w.launcherVars[envWorkspace] = w.workspace
	w.launcherVars[envConfigOrigin] = originOverride

	e := w.detect(t)
	if e.ProjectShadowing {
		t.Errorf("ProjectShadowing = true, want false under origin %q", originOverride)
	}
	if project := layer(t, e, LayerProject); project.InForce {
		t.Errorf("project layer InForce = true, want false: an explicit launcher config outranks it")
	}
	user := layer(t, e, LayerUser)
	if !user.InForce {
		t.Errorf("user layer InForce = false, want true: nothing was staged over it")
	}
	if user.ShadowedBy != "" {
		t.Errorf("user layer ShadowedBy = %q, want empty", user.ShadowedBy)
	}
	if explain := layer(t, e, LayerProject).Explain; !strings.Contains(explain, "explicit") {
		t.Errorf("project Explain = %q, want it to name the explicit override", explain)
	}
}

// TestDetectAtProjectWithoutStagingIsNeverInForce: nothing reads the project
// file unless a launcher staged it, so with no staging marker and no forwarded
// workspace it must not be reported as in force — not even when the host
// happens to look like a container by other evidence.
func TestDetectAtProjectWithoutStagingIsNeverInForce(t *testing.T) {
	w := newWorld(t)
	writeFile(t, w.projectPath, "{\n  \"model\": \"project\"\n}\n")

	e := w.detect(t)
	if e.ProjectShadowing {
		t.Errorf("ProjectShadowing = true, want false when nothing staged the project file")
	}
	if project := layer(t, e, LayerProject); project.InForce {
		t.Errorf("project layer InForce = true, want false outside a launcher run")
	}
	user := layer(t, e, LayerUser)
	if !user.InForce || user.ShadowedBy != "" {
		t.Errorf("user layer = in-force %v shadowed-by %q, want in force and unshadowed", user.InForce, user.ShadowedBy)
	}
}

// TestDetectAtProjectIsSource: byte equality between the project file and the
// loaded file is what tells `sync` a promotion is a copy rather than a merge.
func TestDetectAtProjectIsSource(t *testing.T) {
	w := newWorld(t)
	loaded, err := os.ReadFile(w.loadedPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", w.loadedPath, err)
	}

	writeFile(t, w.projectPath, string(loaded))
	if e := w.detect(t); !e.ProjectIsSource {
		t.Errorf("ProjectIsSource = false for byte-identical files, want true")
	}

	writeFile(t, w.projectPath, "{\n  \"model\": \"other-longer-name\"\n}\n")
	if e := w.detect(t); e.ProjectIsSource {
		t.Errorf("ProjectIsSource = true for bytes of a different length, want false")
	}

	// Same length, different content: a length-only shortcut would pass here.
	writeFile(t, w.projectPath, "{\n  \"model\": \"jev-oldes\"\n}\n")
	if e := w.detect(t); e.ProjectIsSource {
		t.Errorf("ProjectIsSource = true for same-length different-content bytes, want false")
	}

	// A loaded file that is gone cannot be "the same as" anything.
	if err := os.Remove(w.loadedPath); err != nil {
		t.Fatalf("Remove(%s): %v", w.loadedPath, err)
	}
	if e := w.detect(t); e.ProjectIsSource {
		t.Errorf("ProjectIsSource = true with no loaded file, want false")
	}
}

// TestDetectAtMissingConfigDir: no config directory yet is the first-run state,
// not a broken one. The parent is probed in its place, so the directory counts
// as writable, and the explanation has to promise creation rather than imply a
// failure.
func TestDetectAtMissingConfigDir(t *testing.T) {
	w := newWorld(t)
	if err := os.RemoveAll(w.configDir); err != nil {
		t.Fatalf("RemoveAll(%s): %v", w.configDir, err)
	}

	e := w.detect(t)
	if !e.Writable {
		t.Errorf("Writable = false, want true: the parent accepts entries, so the dir is creatable")
	}
	if e.Durability != DurableHome {
		t.Errorf("Durability = %q, want %q for a creatable config dir", e.Durability, DurableHome)
	}
	user := layer(t, e, LayerUser)
	if user.Exists {
		t.Errorf("user layer Exists = true for an absent directory")
	}
	if user.Hash != "" {
		t.Errorf("user layer Hash = %q for an absent file, want empty", user.Hash)
	}
	if !strings.Contains(user.Explain, "will be created") {
		t.Errorf("user Explain = %q, want it to promise the directory will be created", user.Explain)
	}
	if !strings.Contains(user.Explain, "0700") {
		t.Errorf("user Explain = %q, want it to name the 0700 mode the first save uses", user.Explain)
	}
	// Detection must not "help" by creating the directory it just described.
	if _, err := os.Stat(w.configDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("config dir stat err = %v after Detect; probing must not create anything", err)
	}
}

// TestDetectAtUnusableConfigDirPath: something that is not a directory sitting
// at the config path is unwritable for every uid, so this is the portable
// stand-in for the read-only case — it exercises the durability branch the
// chmod fixture above cannot reach when the suite runs as root.
func TestDetectAtUnusableConfigDirPath(t *testing.T) {
	w := newWorld(t)
	if err := os.RemoveAll(w.configDir); err != nil {
		t.Fatalf("RemoveAll(%s): %v", w.configDir, err)
	}
	writeFile(t, w.configDir, "i am in the way\n")

	e := w.detect(t)
	if e.Durability != ReadOnlyMount {
		t.Errorf("Durability = %q, want %q: nothing can be created under a regular file", e.Durability, ReadOnlyMount)
	}
	if e.Writable {
		t.Errorf("Writable = true with a regular file at the config dir path")
	}
	user := layer(t, e, LayerUser)
	if user.Writable {
		t.Errorf("user layer Writable = true under a path that is not a directory")
	}
	if !strings.Contains(user.Explain, "not a directory") {
		t.Errorf("user Explain = %q, want it to say the path is not a directory rather than blame a mount", user.Explain)
	}
}

// TestDetectAtEditThisFollowsProjectWritability: the advice degrades in the
// order a user can act on. Inside a throwaway run, prefer the workspace file;
// when even that is out of reach, hand back the loaded path WITH the throwaway
// durability rather than promising durability that cannot be kept.
func TestDetectAtEditThisFollowsProjectWritability(t *testing.T) {
	w := newWorld(t)
	writeFile(t, w.stagingPath, "{}\n")
	w.launcherVars[envWorkspace] = w.workspace

	e := w.detect(t)
	if e.Durability != EphemeralCopy {
		t.Fatalf("Durability = %q, want %q", e.Durability, EphemeralCopy)
	}
	if edit, dur := e.EditThis(); edit != w.projectPath || dur != DurableHome {
		t.Errorf("EditThis() = (%q, %q), want the writable project file (%q, %q)", edit, dur, w.projectPath, DurableHome)
	}

	// The same run against a workspace that cannot hold a project file: a
	// regular file sits where the directory should be, which fails the probe for
	// every uid (a chmod fixture would be bypassed by root).
	inWay := filepath.Join(filepath.Dir(w.workspace), "in-the-way")
	writeFile(t, inWay, "not a directory\n")
	stuckWorkspace := filepath.Join(inWay, "nested")

	e = DetectAt(w.configDir, w.stagingPath, stuckWorkspace, envLookup(w.launcherVars), stuckWorkspace)
	if e.Durability != EphemeralCopy {
		t.Fatalf("Durability = %q, want %q", e.Durability, EphemeralCopy)
	}
	if project := layer(t, e, LayerProject); project.Writable {
		t.Fatalf("project layer Writable = true under %q, want false", stuckWorkspace)
	}
	if edit, dur := e.EditThis(); edit != w.loadedPath || dur != EphemeralCopy {
		t.Errorf("EditThis() = (%q, %q), want (%q, %q): with no durable target, report the truth",
			edit, dur, w.loadedPath, EphemeralCopy)
	}
}

// hashPattern is the shape LayerInfo.Hash promises: 12 lowercase hex chars.
var hashPattern = regexp.MustCompile(`^[0-9a-f]{12}$`)

// TestDetectAtLayerHash: the hash prefix is what `late config diff` compares,
// so it must be stable per content, sensitive to content, and empty when there
// is nothing to hash.
func TestDetectAtLayerHash(t *testing.T) {
	w := newWorld(t)

	before := layer(t, w.detect(t), LayerUser)
	if !hashPattern.MatchString(before.Hash) {
		t.Fatalf("user layer Hash = %q, want 12 lowercase hex chars", before.Hash)
	}
	if before.Size == 0 || before.ModTime.IsZero() || before.Mode == 0 {
		t.Errorf("user layer stat fields = size %d mtime %v mode %v, want all populated", before.Size, before.ModTime, before.Mode)
	}
	if again := layer(t, w.detect(t), LayerUser); again.Hash != before.Hash {
		t.Errorf("Hash changed between two reads of unchanged content: %q then %q", before.Hash, again.Hash)
	}

	writeFile(t, w.loadedPath, "{\n  \"model\": \"changed\"\n}\n")
	after := layer(t, w.detect(t), LayerUser)
	if !hashPattern.MatchString(after.Hash) {
		t.Fatalf("Hash after an edit = %q, want 12 lowercase hex chars", after.Hash)
	}
	if after.Hash == before.Hash {
		t.Errorf("Hash = %q before and after an edit; content changes have to show up", after.Hash)
	}

	// Two layers over the same bytes hash the same, which is exactly how
	// `late config diff user project` decides they agree.
	writeFile(t, w.projectPath, "{\n  \"model\": \"changed\"\n}\n")
	if p := layer(t, w.detect(t), LayerProject); p.Hash != after.Hash {
		t.Errorf("project Hash = %q, want it to match the user layer Hash %q for identical bytes", p.Hash, after.Hash)
	}

	if err := os.RemoveAll(w.projectPath); err != nil {
		t.Fatalf("RemoveAll(%s): %v", w.projectPath, err)
	}
	if missing := layer(t, w.detect(t), LayerProject); missing.Hash != "" {
		t.Errorf("absent project layer Hash = %q, want empty", missing.Hash)
	}
}

// TestDetectAtDataSharedVolume: the container's data dir is one volume shared
// by EVERY workspace, so a compaction ledger read from it is not project-local.
// That has to be visible, or per-project verdicts get computed off a mix of
// every project the user has ever run.
func TestDetectAtDataSharedVolume(t *testing.T) {
	w := newWorld(t)
	dataDir := filepath.Join(w.home, ".local", "share", "late")
	w.launcherVars[envWorkspace] = w.workspace

	if e := w.detect(t); e.DataShared {
		t.Errorf("DataShared = true before the data dir exists, want false")
	}
	mkdir(t, dataDir)

	e := w.detect(t)
	if e.DataDir != dataDir {
		t.Errorf("DataDir = %q, want %q", e.DataDir, dataDir)
	}
	if !e.DataShared {
		t.Errorf("DataShared = false with the launcher's shared volume present, want true")
	}

	// The same directory outside a launcher run is just the user's own data.
	delete(w.launcherVars, envWorkspace)
	if e := w.detect(t); e.DataShared {
		t.Errorf("DataShared = true outside a late-podman run, want false")
	}
}

// TestDetectAtLauncherOriginSanitised: precedence decisions hinge on the
// origin, so an unrecognised token has to clear to "" rather than be guessed at.
func TestDetectAtLauncherOriginSanitised(t *testing.T) {
	w := newWorld(t)
	for _, origin := range []string{originHostConfigDir, originStagedCopy, originWorkspaceProject, originOverride} {
		w.launcherVars[envConfigOrigin] = origin
		if got := w.detect(t).LauncherOrigin; got != origin {
			t.Errorf("LauncherOrigin = %q, want %q to survive sanitising", got, origin)
		}
	}
	for _, junk := range []string{"OVERRIDE", "some-new-origin", "who knows"} {
		w.launcherVars[envConfigOrigin] = junk
		if got := w.detect(t).LauncherOrigin; got != "" {
			t.Errorf("LauncherOrigin = %q for %q, want empty", got, junk)
		}
	}

	w.launcherVars[envConfigOrigin] = originOverride
	w.launcherVars[envConfigSource] = "/host/elsewhere.json"
	if got := w.detect(t).LauncherSourcePath; got != "/host/elsewhere.json" {
		t.Errorf("LauncherSourcePath = %q, want the reported source path", got)
	}
	// An absent lookup yields "" rather than a panic or a stale value.
	if got := DetectAt(w.configDir, w.stagingPath, w.workspace, envLookup(nil), w.workspace).LauncherSourcePath; got != "" {
		t.Errorf("LauncherSourcePath = %q with no launcher variables, want empty", got)
	}
}

// TestRawLayerValuesKeepsUnknownKeys: SaveConfig rewrites a whole struct and
// drops what it does not know, so the read side must not — an inspector shows
// what the file actually says.
func TestRawLayerValuesKeepsUnknownKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	writeFile(t, path, "{\n  \"model\": \"jev-latest\",\n  \"future_key\": {\"nested\": true},\n  \"count\": 7\n}\n")

	values, err := RawLayerValues(path)
	if err != nil {
		t.Fatalf("RawLayerValues(%s): %v", path, err)
	}
	if len(values) != 3 {
		t.Fatalf("got %d keys, want 3: %+v", len(values), values)
	}
	if got := string(values["model"]); got != `"jev-latest"` {
		t.Errorf(`values["model"] = %s, want the raw JSON scalar`, got)
	}
	future, ok := values["future_key"]
	if !ok {
		t.Fatalf("unknown key future_key was dropped: %+v", values)
	}
	if !strings.Contains(string(future), `"nested"`) {
		t.Errorf(`values["future_key"] = %s, want the raw nested object preserved`, future)
	}
}

// TestRawLayerValuesMissingFile: absent and empty are different answers, so the
// not-exist error has to survive as an error instead of arriving as an empty
// map.
func TestRawLayerValuesMissingFile(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "config.json")
	values, err := RawLayerValues(missing)
	if err == nil {
		t.Fatalf("RawLayerValues(%s) = %v, want an error for a missing file", missing, values)
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("error = %v, want it to satisfy errors.Is(err, os.ErrNotExist)", err)
	}
	if values != nil {
		t.Errorf("values = %v, want nil alongside the error", values)
	}
}

// TestRawLayerValuesEmptyFile: an empty file means "this layer says nothing",
// which is an answer rather than a failure — and it must come back non-nil so
// callers can tell it apart from the missing case above.
func TestRawLayerValuesEmptyFile(t *testing.T) {
	for name, content := range map[string]string{"empty": "", "whitespace": "\n \t\n"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			writeFile(t, path, content)
			values, err := RawLayerValues(path)
			if err != nil {
				t.Fatalf("RawLayerValues(%s): %v", path, err)
			}
			if values == nil {
				t.Fatalf("values = nil, want an empty non-nil map")
			}
			if len(values) != 0 {
				t.Errorf("values = %v, want an empty map", values)
			}
		})
	}
}

// TestRawLayerValuesRejectsDirectory: a directory at a config path is a mistake,
// not an empty layer, and reading it yields a confusing JSON error.
func TestRawLayerValuesRejectsDirectory(t *testing.T) {
	dir := t.TempDir()
	values, err := RawLayerValues(dir)
	if err == nil {
		t.Fatalf("RawLayerValues(%s) = %v, want an error for a directory", dir, values)
	}
	if values != nil {
		t.Errorf("values = %v, want nil alongside the error", values)
	}
	if errors.Is(err, os.ErrNotExist) {
		t.Errorf("error = %v, want a not-a-file error rather than a missing-file error", err)
	}
}

// TestRawLayerValuesRejectsGarbage keeps a truncated config from looking like an
// empty layer.
func TestRawLayerValuesRejectsGarbage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	writeFile(t, path, "{\n  \"model\": ")
	values, err := RawLayerValues(path)
	if err == nil {
		t.Fatalf("RawLayerValues(%s) = %v, want a parse error", path, values)
	}
	if errors.Is(err, os.ErrNotExist) {
		t.Errorf("error = %v, want a parse failure, not a missing-file error", err)
	}
	var syntaxErr *json.SyntaxError
	if !errors.As(err, &syntaxErr) {
		t.Errorf("error = %v, want it to wrap a *json.SyntaxError", err)
	}
}

// TestDetectInIsolatedEnvironment: the production entry point resolves its own
// paths from HOME and XDG_CONFIG_HOME, so it must survive a bare environment
// without touching anything — no config file created, no panic, and still an
// answer worth printing.
func TestDetectInIsolatedEnvironment(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv(envWorkspace, "")
	t.Setenv(envConfigOrigin, "")
	t.Setenv(envConfigSource, "")
	// The workspace layer resolves against the CWD, and probing the project
	// file's parent writes the probe file there — so run from a temp dir and
	// keep the repository (and the real home) untouched.
	t.Chdir(home)

	e := Detect()
	wantConfigDir := filepath.Join(home, ".config", "late")
	if e.ConfigDir == "" {
		t.Fatalf("Detect().ConfigDir is empty, want the resolved <xdg>/late")
	}
	if e.ConfigDir != wantConfigDir {
		t.Errorf("ConfigDir = %q, want %q", e.ConfigDir, wantConfigDir)
	}
	if want := filepath.Join(wantConfigDir, "config.json"); e.LoadedPath != want {
		t.Errorf("LoadedPath = %q, want %q", e.LoadedPath, want)
	}
	if e.Workspace == "" {
		t.Errorf("Workspace is empty, want the process CWD")
	}
	if len(e.Layers) < 2 {
		t.Fatalf("Layers = %+v, want at least the user and project layers", e.Layers)
	}
	for _, li := range e.Layers {
		if li.Explain == "" {
			t.Errorf("layer %q carries no explanation: %+v", li.Layer, li)
		}
	}
	if _, ok := e.Layer(LayerContainer); ok != e.InContainer {
		t.Errorf("container layer present = %v but InContainer = %v", ok, e.InContainer)
	}
	if e.Summary() == "" {
		t.Errorf("Summary() is empty")
	}
	if _, dur := e.EditThis(); dur == "" {
		t.Errorf("EditThis() returned an empty Durability")
	}

	// The hard constraint: Detect probes, it does not install a config — and it
	// leaves no probe file behind either.
	if _, err := os.Stat(filepath.Join(wantConfigDir, "config.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Detect() created a config file (stat err = %v); detection must be side-effect free", err)
	}
	for _, dir := range []string{wantConfigDir, filepath.Join(home, ".config")} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.Name() == probeName {
				t.Errorf("Detect() left the %s probe file in %s", probeName, dir)
			}
		}
		if dir == wantConfigDir && len(entries) > 0 {
			t.Errorf("Detect() left %d entries in the config dir: %v", len(entries), entries)
		}
	}
}
