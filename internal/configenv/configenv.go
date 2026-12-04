// Package configenv answers one question for every surface that touches
// configuration: which config file is in force right now, can a write to it
// persist, and which file should the user open.
//
// Three files can be called "the config", and the paths alone cannot tell them
// apart: `late` itself only ever reads LateConfigDir()/config.json, the
// late-podman launcher may stage <workspace>/.late/podman-config.json as that
// same filename, and inside a run /root/.config/late/config.json may be a
// read-only bind mount or a copy that --rm throws away. Nothing else in the
// repo reports which one was loaded, so `late config`, the compaction setup
// wizard and the startup banner would each have to re-derive it — and the one
// case that matters most (a write that succeeds and is silently discarded) is
// easy to get wrong.
//
// Detection reads nothing but metadata and never calls config.LoadConfig,
// which CREATES a default config.json when the file is missing
// (internal/config/config.go:446-475); an inspector that "just wants to know"
// must not materialise a config. The single permitted mutation is one probe
// file per probed directory, created with O_EXCL and unlinked immediately.
package configenv

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"late/internal/pathutil"
)

// Layer names a config file by the role it plays rather than by the path it
// sits at, because inside a late-podman run two roles share one path and the
// user's actual question is "my file, the repo's file, or the throwaway one".
// These are the words `late config` prints and the words `sync --from/--to`
// takes.
type Layer string

const (
	// LayerUser is LateConfigDir()/config.json — the only file `late` itself
	// ever loads, user-scoped and durable on a plain host.
	LayerUser Layer = "user"
	// LayerProject is <workspace>/.late/podman-config.json: project-scoped and
	// durable on the host, but read by the late-podman launcher rather than by
	// `late`, so on a host run it is documentation, not settings.
	LayerProject Layer = "project"
	// LayerContainer is the in-run config when it is a staging artifact —
	// /root/.config/late/config.json as late-podman leaves it. Inspection only:
	// a layer that cannot outlive the run is never a write destination.
	LayerContainer Layer = "container"
)

// Durability says what happens to a write that returns no error. It is not
// spelled "writable / not writable" because of EphemeralCopy: there the write
// succeeds, reports success, and evaporates — the most expensive thing a user
// can learn the hard way, and the reason this is a first-class value instead
// of a boolean.
type Durability string

const (
	// DurableHome is an ordinary host run: writes persist.
	DurableHome Durability = "durable"
	// ReadOnlyMount means the launcher mounted the config directory ro=true,
	// so every write fails before it can mislead anyone.
	ReadOnlyMount Durability = "read-only"
	// EphemeralCopy means the config is a copy inside the container's own
	// filesystem: a write SUCCEEDS AND IS LOST when `run --rm` exits, and the
	// next run re-stages it from the host.
	EphemeralCopy Durability = "container-copy"
)

// hashLen is the length of the LayerInfo.Hash prefix: long enough to tell two
// config files apart at a glance, short enough to print in a table cell.
const hashLen = 12

// LayerInfo is the report for one config file: where it is, what the filesystem
// says about it, and what role it plays in this run. Every field is safe to
// print verbatim; nothing is derived from the file's contents beyond the hash
// prefix, so an unreadable config still reports honestly.
type LayerInfo struct {
	// Layer is which role this file plays.
	Layer Layer
	// Path is the file's location as this process sees it.
	Path string
	// Exists is true when os.Stat found the file. A missing file is a normal
	// answer, not an error: the layer exists conceptually, it is just unset.
	Exists bool
	// Mode and ModTime are the stat bits, zero when the file is absent.
	Mode    os.FileMode
	ModTime time.Time
	// Size is the file size in bytes, 0 when absent.
	Size int64
	// Hash is the first 12 hex chars of sha256 over the file bytes, "" when
	// absent or unreadable. It is what `diff` compares and what `sync` uses to
	// prove a copy changed anything.
	Hash string
	// Writable says whether a write to this exact file can succeed — a
	// statement about the filesystem only. Pair it with Durability to learn
	// whether the bytes would still be there next run.
	Writable bool
	// InForce marks the file that actually supplies this run's settings.
	InForce bool
	// ShadowedBy names the higher-precedence layer that hides this one, ""
	// when nothing hides it.
	ShadowedBy Layer
	// Explain is one printable sentence naming the mechanism behind the flags,
	// written for a user who has never read the launcher script.
	Explain string
}

// Environment is the answer to "which config is in force": the loaded path,
// what the run's environment implies about persistence and scope, and the
// per-layer detail behind it. Detect always returns a usable value — probing is
// best-effort, so an unexpected filesystem error surfaces as a negative flag
// rather than as a failure the caller has to handle.
type Environment struct {
	// ConfigDir is the directory `late` reads configuration from
	// (pathutil.LateConfigDir()); "" when the process has neither
	// XDG_CONFIG_HOME nor HOME, in which case there is no user layer to
	// describe.
	ConfigDir string
	// LoadedPath is ConfigDir/config.json — where `late` reads, always, no
	// matter which layer supplied the bytes.
	LoadedPath string
	// Durability is what a successful write to LoadedPath means here.
	Durability Durability
	// Writable is the writability of ConfigDir itself, kept separate from
	// Durability because "cannot write" and "writing is pointless" are
	// different problems with different fixes.
	Writable bool
	// InContainer is decided independently of Durability: a read-only config
	// directory on a plain host is a permissions problem, not a container.
	InContainer bool
	// Workspace is the directory that plays the role of /workspace — the host
	// directory bound into a late-podman run, or the CWD outside one.
	Workspace string
	// DataDir is pathutil.LateDataDir(): session histories and the compaction
	// shadow log.
	DataDir string
	// DataShared marks the late-podman-sessions volume. It is mounted into
	// every workspace, so a compaction ledger read from here is NOT
	// project-local: its statistics mix every project the user has ever run in
	// a container, and a per-workspace conclusion drawn from it is wrong.
	DataShared bool
	// LauncherOrigin is how the launcher picked the config it staged
	// (host-config-dir | staged-copy | workspace-project | override), "" when
	// it did not tell us. Used for messaging and precedence only.
	LauncherOrigin string
	// LauncherSourcePath is the host-side file the launcher staged, when it
	// told us. It lives on the host and may not be reachable from here.
	LauncherSourcePath string
	// UserPodmanConfigPath is ConfigDir/podman-config.json — the launcher's
	// user-scoped override, which `late` never reads but users do create.
	UserPodmanConfigPath string
	// ProjectPath is Workspace/.late/podman-config.json.
	ProjectPath string
	// ProjectExists answers the common "does this repo pin its own config?"
	// question without a second stat.
	ProjectExists bool
	// ProjectIsSource is true when the project file's bytes are identical to
	// LoadedPath's: the container's config came from this workspace, so
	// promoting it is a copy, not a merge.
	ProjectIsSource bool
	// ProjectShadowing predicts that a late-podman run started in this
	// workspace will load the project file instead of the user file.
	ProjectShadowing bool
	// Layers holds user and project always, plus container inside a container,
	// in display order (precedence is carried by InForce/ShadowedBy, not by
	// position).
	Layers []LayerInfo
}

// Environmental constants: fixed paths agreed between the launcher and the
// container image. They are constants rather than parameters because the
// launcher hardcodes them; DetectAt overrides the one that ever needs to move.
const (
	// defaultStagingPath is where late-podman bind-mounts the host config file
	// it resolved, ro=true, in separate-config mode.
	defaultStagingPath = "/late-podman/config.json"
	// probeName is the single file this package creates, to measure
	// writability. Dot-prefixed and unlinked in the same breath.
	probeName = ".late-write-probe"

	userConfName    = "config.json"
	podmanConfName  = "podman-config.json"
	projectDirName  = ".late"
	dockerEnvMarker = "/.dockerenv"
	podmanEnvMarker = "/run/.containerenv"
)

// Environment-variable names the launcher forwards. Reading them is
// opportunistic: an older launcher sends none, and that must degrade to "the
// launcher did not tell us", never to a wrong answer.
const (
	envWorkspace    = "LATE_PODMAN_WORKSPACE"
	envConfigOrigin = "LATE_PODMAN_CONFIG_ORIGIN"
	envConfigSource = "LATE_PODMAN_CONFIG_SOURCE"
)

// The sanctioned vocabulary of LATE_PODMAN_CONFIG_ORIGIN.
const (
	originHostConfigDir    = "host-config-dir"
	originStagedCopy       = "staged-copy"
	originWorkspaceProject = "workspace-project"
	originOverride         = "override"
)

// Detect reports the configuration environment of the running process,
// resolving paths the way the rest of `late` does. It never writes a config
// file and never loads one: probing must be side-effect free so the CLI can
// call it before, after, or instead of LoadConfig without changing what the
// next run sees.
func Detect() Environment {
	configDir, err := pathutil.LateConfigDir()
	if err != nil {
		// No XDG_CONFIG_HOME and no HOME: there is no user layer to describe.
		// Everything else (container, workspace, project layer) is still worth
		// reporting, so carry an empty ConfigDir rather than failing.
		configDir = ""
	}
	cwd, _ := os.Getwd()
	workspace := strings.TrimSpace(os.Getenv(envWorkspace))
	if workspace == "" {
		workspace = cwd
	}
	return DetectAt(configDir, defaultStagingPath, workspace, os.LookupEnv, cwd)
}

// DetectAt is Detect with every environmental input injected, so the whole
// precedence matrix can be exercised without a container: configDir is the
// directory `late` reads, stagingPath the launcher's staging marker ("" means
// the default), workspaceRoot the workspace ("" means cwd), lookup the
// environment source (nil means os.LookupEnv). cwd is only the fallback for
// workspaceRoot, because a project layer needs a directory to hang off.
func DetectAt(configDir, stagingPath, workspaceRoot string, lookup func(string) (string, bool), cwd string) Environment {
	if stagingPath == "" {
		stagingPath = defaultStagingPath
	}
	if lookup == nil {
		lookup = os.LookupEnv
	}
	if workspaceRoot == "" {
		workspaceRoot = cwd
	}
	dataDir, _ := pathutil.LateDataDir()

	d := &detector{lookup: lookup, dirs: map[string]dirProbe{}}

	var loadedPath, userPodman string
	if configDir != "" {
		loadedPath = filepath.Join(configDir, userConfName)
		userPodman = filepath.Join(configDir, podmanConfName)
	}
	var projectPath string
	if workspaceRoot != "" {
		projectPath = filepath.Join(workspaceRoot, projectDirName, podmanConfName)
	}

	staged := pathExists(stagingPath)
	workspaceEnv := lookupValue(d.lookup, envWorkspace)

	// Container-ness is decided on container evidence, never on Durability: a
	// read-only config dir on a plain host is a permissions problem, and
	// telling that user they are inside a container would send them looking
	// for one that does not exist.
	inContainer := pathExists(dockerEnvMarker) || pathExists(podmanEnvMarker) || workspaceEnv != ""

	dir := d.probeDir(configDir)

	// The durability order is deliberate: the staging marker is checked BEFORE
	// writability. late-podman leaves that read-only staging mount in place
	// exactly when it copied the config into the container's own filesystem
	// (the ro=true mount of /late-podman/config.json plus the container
	// script's `cp /late-podman/config.json /root/.config/late/config.json`),
	// so its presence is authoritative even though the config directory IS
	// writable in that mode. The writable directory is the very lie this
	// package exists to catch: writes into the container layer succeed, report
	// success, and are discarded by `run --rm`. Writability alone can never
	// tell "my home directory" apart from "a copy of someone's home directory".
	durability := DurableHome
	switch {
	case staged:
		durability = EphemeralCopy
	case !dir.writable:
		durability = ReadOnlyMount
	}

	// A launcher run is one where late-podman resolved config precedence and
	// mounted its own volumes: it either staged a config file or forwarded the
	// workspace it bind-mounted. This is narrower than InContainer, which any
	// plain container satisfies via /.dockerenv.
	launcherRun := inContainer && (staged || workspaceEnv != "")

	// DataShared is the late-podman-sessions volume (--volume
	// late-podman-sessions:/root/.local/share/late): one rw volume shared by
	// EVERY workspace, present only in a launcher run. Flagging it matters
	// because the compaction ledger read from there is not project-local — a
	// per-project verdict computed off it averages over every project the user
	// has run in a container.
	dataShared := launcherRun && dataDir != "" && pathExists(dataDir)

	e := Environment{
		ConfigDir:            configDir,
		LoadedPath:           loadedPath,
		Durability:           durability,
		Writable:             dir.writable,
		InContainer:          inContainer,
		Workspace:            workspaceRoot,
		DataDir:              dataDir,
		DataShared:           dataShared,
		LauncherOrigin:       sanitizeOrigin(lookupValue(d.lookup, envConfigOrigin)),
		LauncherSourcePath:   lookupValue(d.lookup, envConfigSource),
		UserPodmanConfigPath: userPodman,
		ProjectPath:          projectPath,
	}
	e.Layers = d.layers(e, dir, launcherRun)

	for _, li := range e.Layers {
		switch li.Layer {
		case LayerUser:
			e.ProjectShadowing = li.ShadowedBy == LayerProject
		case LayerProject:
			e.ProjectExists = li.Exists
		}
	}
	e.ProjectIsSource = bytesEqual(projectPath, loadedPath)

	return e
}

// Layer returns one layer's report, and whether this run describes that layer
// at all: the container layer is absent outside a container.
func (e Environment) Layer(l Layer) (LayerInfo, bool) {
	for _, li := range e.Layers {
		if li.Layer == l {
			return li, true
		}
	}
	return LayerInfo{}, false
}

// EditThis is the actionable answer: the file to open, and the durability of
// writing to it. Outside a throwaway environment that is the loaded file;
// inside one the loaded file cannot keep what it is given, so the suggestion
// moves to the project file — the only path that both reaches the next run and
// is writable from in here. It reads no filesystem state (the flags Detect
// already gathered suffice), so it stays cheap on a render path.
func (e Environment) EditThis() (string, Durability) {
	if e.Durability == DurableHome {
		return e.LoadedPath, DurableHome
	}
	if project, ok := e.Layer(LayerProject); ok && project.Writable {
		return e.ProjectPath, DurableHome
	}
	// Nowhere durable to put it: report the loaded path with the honest
	// durability so the caller can say "fix the mount first".
	return e.LoadedPath, e.Durability
}

// Summary is the one-line provenance string for `late config where` and the
// startup banner: what was loaded, which layer and durability that implies,
// and the file to open. One line is the budget — the banner slot is shared
// with config load errors, which outrank it.
func (e Environment) Summary() string {
	if e.LoadedPath == "" {
		return "config: none — no config directory could be resolved, so nothing was loaded"
	}
	inForce := LayerUser
	for _, li := range e.Layers {
		if li.InForce && li.Layer != LayerContainer {
			inForce = li.Layer
			break
		}
	}
	edit, editDur := e.EditThis()
	return fmt.Sprintf("config: loaded -> %s (%s, %s) / edit -> %s (%s)", e.LoadedPath, inForce, e.Durability, edit, editDur)
}

// RawLayerValues reads one layer's file as raw JSON values rather than as a
// Config struct. It has to exist because SaveConfig is a whole-struct rewrite
// that drops keys it does not know, so an inspector that wants to show or diff
// every key present cannot route through it — and because LoadConfig CREATES a
// default config.json when the file is missing, which a read-only inspection
// must never trigger.
//
// A missing file returns an error satisfying errors.Is(err, os.ErrNotExist):
// callers must be able to tell "this layer says nothing" from "this layer says
// nothing explicitly", and an empty file therefore returns an empty non-nil map
// instead. A directory is rejected rather than read.
func RawLayerValues(path string) (map[string]json.RawMessage, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("config path is a directory, not a config file: %s", path)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", path, err)
	}
	if len(strings.TrimSpace(string(content))) == 0 {
		return map[string]json.RawMessage{}, nil
	}
	values := map[string]json.RawMessage{}
	if err := json.Unmarshal(content, &values); err != nil {
		return nil, fmt.Errorf("failed to parse %s: %w", path, err)
	}
	return values, nil
}

// dirProbe is the outcome of probing one directory for writability.
type dirProbe struct {
	// exists is false when the directory itself is not there yet: a normal
	// first-run state rather than a probing failure, and one whose prose has to
	// promise creation rather than report a problem.
	exists bool
	// inWay is true when something that is NOT a directory sits at the path —
	// unwritable for a reason no chmod fixes, and not worth blaming on the
	// launcher.
	inWay    bool
	writable bool
}

// detector carries the environment lookup and, more importantly, the probe
// cache. Several layers share one parent directory, and a probe is the only
// mutation this package is allowed to perform, so it happens once per directory
// per Detect rather than once per question.
type detector struct {
	lookup func(string) (string, bool)
	dirs   map[string]dirProbe
}

// probeDir measures whether new entries can appear in dir by creating and
// immediately unlinking probeName. The expected failures are EROFS (the
// launcher's ro=true mount) and EACCES/EPERM (os.ErrPermission covers the last
// two; EROFS arrives unmapped), so any probe failure means "cannot write"
// rather than being sniffed per errno — which also keeps this portable.
//
// A directory that does not exist is not a probing failure: nothing can have
// been mounted read-only over a directory that isn't there, and the first save
// creates it (MkdirAll at 0700, internal/config/config.go:461). The probe
// therefore falls back to the parent — and past the parent while the whole
// chain is missing, because that is exactly what MkdirAll would create. The
// climb stops at the first existing entry: a directory that can take entries
// makes its missing children creatable, and a NON-directory in the way is a
// blocker no permission change fixes, which is why it gets its own flag rather
// than reading as "writable".
func (d *detector) probeDir(dir string) dirProbe {
	if dir == "" {
		return dirProbe{}
	}
	if p, ok := d.dirs[dir]; ok {
		return p
	}
	p := dirProbe{}
	for anchor := dir; ; {
		info, err := os.Stat(anchor)
		if err != nil {
			parent := filepath.Dir(anchor)
			if parent == anchor {
				break // reached the root with nothing to probe: report not writable
			}
			anchor = parent
			continue
		}
		if !info.IsDir() {
			p.exists = anchor == dir
			p.inWay = true
			break
		}
		p.exists = anchor == dir
		p.writable = canCreate(anchor)
		break
	}
	d.dirs[dir] = p
	return p
}

// canCreate performs the probe. Removal is deferred so no error path can leave
// a stray dotfile behind in the user's config directory.
func canCreate(dir string) bool {
	probe := filepath.Join(dir, probeName)
	f, err := os.OpenFile(probe, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return false
	}
	defer func() {
		_ = f.Close()
		_ = os.Remove(probe)
	}()
	return true
}

// pathWritable says whether a write to path could succeed: the containing
// directory must accept entries, and an existing file must carry its owner
// write bit — except for uid 0, which ignores that bit exactly as it ignores
// the mode bits that make a 0o500 config directory unwritable for everyone
// else.
func (d *detector) pathWritable(path string, exists bool, mode os.FileMode) bool {
	if path == "" {
		return false
	}
	if !d.probeDir(filepath.Dir(path)).writable {
		return false
	}
	if exists && mode&0o200 == 0 && os.Geteuid() != 0 {
		return false
	}
	return true
}

// layers builds the report for every layer this run can talk about, including
// the InForce/ShadowedBy assignment and the prose. e must already carry the
// scalar fields, because the explanations quote them.
func (d *detector) layers(e Environment, dir dirProbe, launcherRun bool) []LayerInfo {
	user := d.inspect(LayerUser, e.LoadedPath)
	project := d.inspect(LayerProject, e.ProjectPath)

	// Which file supplies this run is subtle, because `late` and the launcher
	// have different precedence rules and only one of them is ever consulted
	// by both:
	//
	//   - `late` can ONLY ever read ConfigDir/config.json. Outside a
	//     late-podman run that file is in force by definition and a project
	//     file is simply not read — reporting it as in force, or letting it
	//     shadow the user file, would tell users their host runs are being
	//     overridden by a file nothing ever opens.
	//   - Inside a late-podman run the launcher has already applied its own
	//     precedence (--config > LATE_PODMAN_CONFIG > .late/podman-config.json
	//     > ~/.config/late/podman-config.json > ~/.config/late/config.json) and
	//     staged the winner AS config.json. So the project file is what this
	//     run reads, and the user file — same path, different role — is
	//     shadowed by it.
	//   - An explicit launcher config (`--config` / LATE_PODMAN_CONFIG, origin
	//     "override") wins over the project file, so the project file is in
	//     force for nobody. Only that origin is trusted to outrank it; the
	//     others merely describe how the staged file was chosen.
	//
	// The gate is launcher evidence (a staged file, or the workspace the
	// launcher forwarded), not InContainer alone: a container that late-podman
	// did not start has staged nothing, and `late` inside it still reads its
	// own file. Container evidence alone would also make this a property of
	// whatever host the binary happens to run on.
	override := e.LauncherOrigin == originOverride
	projectLeads := launcherRun && project.Exists && !override

	user.InForce = !projectLeads
	if projectLeads {
		user.ShadowedBy = LayerProject
	}
	project.InForce = projectLeads

	// The container layer shares its path with the user layer inside a run: it
	// is not a second file but the same file seen as the throwaway artifact it
	// is. Both can be InForce at once in copy mode with no project file, and
	// that is the truth — the file is what this run reads AND it will not last.
	container := d.inspect(LayerContainer, e.LoadedPath)
	container.InForce = e.Durability == EphemeralCopy

	// Prose is written before the values go into the slice: LayerInfo is held
	// by value, so setting Explain afterwards would edit a copy.
	user.Explain = explainUser(e, user, dir)
	project.Explain = explainProject(e, project)

	out := []LayerInfo{user, project}
	if e.InContainer {
		container.Explain = explainContainer(e)
		out = append(out, container)
	}
	return out
}

// inspect stats one layer's file. A missing file is an ordinary answer: the
// layer stays in the report with Exists false and an empty Hash so
// `late config layers` can show the whole stack, gaps included.
func (d *detector) inspect(l Layer, path string) LayerInfo {
	li := LayerInfo{Layer: l, Path: path}
	info, err := os.Stat(path)
	if err != nil {
		li.Writable = d.pathWritable(path, li.Exists, li.Mode)
		return li
	}
	li.Exists = true
	li.Mode = info.Mode()
	li.ModTime = info.ModTime()
	li.Size = info.Size()
	// The hash needs the bytes, and a config.json is small by construction. A
	// file that cannot be read still reports its stat.
	if content, readErr := os.ReadFile(path); readErr == nil {
		sum := sha256.Sum256(content)
		li.Hash = hex.EncodeToString(sum[:])[:hashLen]
	}
	li.Writable = d.pathWritable(path, li.Exists, li.Mode)
	return li
}

// explainUser writes the sentence for the file `late` loads. The durability
// problem outranks the precedence one: a user who cannot write the file does
// not care which layer won.
func explainUser(e Environment, li LayerInfo, dir dirProbe) string {
	switch {
	case dir.inWay:
		return fmt.Sprintf("something that is not a directory sits in the way of %s, so nothing can be loaded from or saved to it", e.ConfigDir)
	case !dir.exists && e.ConfigDir != "":
		return fmt.Sprintf("%s does not exist yet, so nothing was loaded from it; it will be created 0700 on the first save", e.ConfigDir)
	case e.Durability == ReadOnlyMount:
		if e.InContainer {
			return fmt.Sprintf("%s is mounted read-only by late-podman; nothing can be written here", e.ConfigDir)
		}
		// A read-only config directory outside a container is a permissions
		// problem with a chmod-sized fix; blaming the launcher here would
		// send the user looking for a container that does not exist.
		return fmt.Sprintf("%s rejects writes from this user, so every save will fail until its owner or mode changes", e.ConfigDir)
	case e.Durability == EphemeralCopy:
		return "the config in this container is a copy that late-podman re-stages on every run and --rm discards; a write here is lost"
	case li.ShadowedBy == LayerProject:
		return fmt.Sprintf("the file late loads directly, but a late-podman run in this workspace stages %s as its config.json, so it does not supply this run", e.ProjectPath)
	default:
		return "the file late loads directly; it is user-scoped and applies to every project"
	}
}

// explainProject writes the sentence for the workspace file, whose whole
// difficulty is that whether it is read depends on which process opens it.
func explainProject(e Environment, li LayerInfo) string {
	switch {
	case !li.Exists:
		return fmt.Sprintf("not present; creating %s gives every late-podman run in this workspace a project-scoped config that replaces the user file wholesale", e.ProjectPath)
	case li.InForce:
		return "late-podman stages this file as the container's config.json, so it replaces the user config for every run in this workspace"
	case e.LauncherOrigin == originOverride:
		return "present but unused: the launcher was given an explicit config, which wins precedence over the project file"
	case !e.InContainer:
		return "late never reads this file on a host run; it takes effect only when late-podman stages it into a container"
	default:
		return "present but not the file this run loaded"
	}
}

// explainContainer writes the sentence for the in-run file. It is the one layer
// that must never be a write destination, so the sentence says what happens to
// a write rather than what the file holds.
func explainContainer(e Environment) string {
	switch e.Durability {
	case EphemeralCopy:
		return "the config in this container is a copy that late-podman re-stages on every run and --rm discards; a write here is lost"
	case ReadOnlyMount:
		return fmt.Sprintf("%s is mounted read-only by late-podman; nothing can be written here", e.ConfigDir)
	default:
		return "the container's own config directory, which no host run of late reads; treat it as inspection-only even though it is writable"
	}
}

// sanitizeOrigin keeps only the four origins the launcher can emit. An
// unrecognised value (a newer launcher, a typo, a shell leftover) becomes "":
// the precedence decision hinges on "override", and guessing at an unknown
// token is worse than not deciding.
func sanitizeOrigin(raw string) string {
	switch raw {
	case originHostConfigDir, originStagedCopy, originWorkspaceProject, originOverride:
		return raw
	default:
		return ""
	}
}

// lookupValue reads one environment value, treating set-but-blank as absent:
// `export LATE_PODMAN_WORKSPACE=` means "not in a run", not "in a run whose
// workspace is the empty string".
func lookupValue(lookup func(string) (string, bool), key string) string {
	if lookup == nil {
		return ""
	}
	value, ok := lookup(key)
	if !ok {
		return ""
	}
	return strings.TrimSpace(value)
}

// pathExists stats a marker path; any error, including permission denied,
// counts as absent, which is the conservative reading of /.dockerenv-style
// evidence.
func pathExists(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

// bytesEqual compares two files' contents, reporting false on any read error:
// "we could not prove they are the same file" must never be reported as "they
// are the same file", and never as an error to the caller.
func bytesEqual(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	first, err := os.ReadFile(a)
	if err != nil {
		return false
	}
	second, err := os.ReadFile(b)
	if err != nil {
		return false
	}
	if len(first) != len(second) {
		return false
	}
	for i := range first {
		if first[i] != second[i] {
			return false
		}
	}
	return true
}
