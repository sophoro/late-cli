package config

import (
	"errors"
	"fmt"
	"late/internal/configenv"
	"late/internal/pathutil"
	"path/filepath"
)

// SaveTarget is where a save inside this run should land, and what the write
// will actually mean. It is the resolved answer, not a suggestion: Path is
// the file SaveConfigTo should be pointed at, Durability is what a
// successful write there implies, and Warning qualifies a write that will
// succeed but not do what the caller intended (see the override case in
// ResolveSaveTarget).
type SaveTarget struct {
	// Path is the file to write.
	Path string
	// Layer is the role the file plays: project when the path is the
	// workspace's .late/podman-config.json, user otherwise.
	Layer configenv.Layer
	// Durability is what a successful write to Path means here. Callers
	// that only care about persistence should check for DurableHome; a
	// non-durable write is refused by ResolveSaveTarget before it can
	// happen, so a returned target always carries DurableHome unless the
	// zero-valued-environment fallback applies.
	Durability configenv.Durability
	// Warning is non-empty when the write succeeds but the caller must
	// qualify it — today, only the explicit-override case, where the new
	// settings will not affect the run that is already using them.
	Warning string
}

// ErrNoPersistTarget reports that the environment names no file to save to:
// the resolved edit path was empty, which outside a broken probe means there
// is no config directory and no workspace to anchor a project file either.
var ErrNoPersistTarget = errors.New("no config file to save to: the environment resolved neither a config path nor a workspace project file")

// ErrConfigNotPersistable is the sentinel under every NotPersistableError,
// so a caller can ask errors.Is(err, ErrConfigNotPersistable) to mean "the
// refusal was about where the bytes would go, not about the bytes".
var ErrConfigNotPersistable = errors.New("config file is not persistent in this environment")

// NotPersistableError is the refusal to write into a location that discards
// the write. late-podman runs the container with --rm and syncs out only the
// workspace volume, so a write to the config directory inside a container
// copy succeeds, reports success, and is thrown away when the container
// exits; the next run re-stages the config from the host and the change was
// never there. A setting that silently evaporates is worse than a stated
// refusal — the user would have no way to learn of the loss short of noticing
// the setting reverted — so this error names the path, the durability that
// condemns it, and the remedy.
type NotPersistableError struct {
	// Path is the file that would have received the write.
	Path string
	// Durability is why the location cannot keep a write: the config
	// directory was mounted read-only, or it is a copy inside the
	// container's own throwaway filesystem.
	Durability configenv.Durability
}

// Error implements error, naming the file, the durability verdict, and the
// fix. The remedy differs by cause, and both are stated because the message
// is often the only guidance a container user gets: the config directory's
// mount is the launcher's to change, and a read-only or copy-mode write
// cannot be coaxed into persistence from inside.
func (e *NotPersistableError) Error() string {
	return fmt.Sprintf("refusing to save config to %s: a successful write there would not survive this run (%s durability); fix the config mount or make the workspace writable and save from the host instead", e.Path, e.Durability)
}

// Unwrap exposes ErrConfigNotPersistable for errors.Is classification.
func (e *NotPersistableError) Unwrap() error { return ErrConfigNotPersistable }

// ResolveSaveTarget decides where a save should go in this environment,
// consulting no filesystem state beyond what Detect already gathered.
//
// The rules, and why each exists:
//
//   - A zero-valued Environment (no LoadedPath and no Durability) means
//     detection never ran — provenance is unknown, not hostile. The honest
//     answer is the default destination SaveConfig would use,
//     LateConfigDir()/config.json, which is right for a plain host run and
//     no worse than anything else in the unknown case. A directory that
//     cannot be resolved at all propagates its error.
//   - DurableHome is an ordinary host run: the loaded file is the file to
//     write, exactly as SaveConfig has always done.
//   - Anything else — EphemeralCopy or ReadOnlyMount — means the loaded file
//     cannot keep what it is given, so the destination moves to
//     Environment.EditThis(): <workspace>/.late/podman-config.json, the one
//     path that is inside a mounted volume (late-podman syncs out only the
//     workspace), survives --rm, and is re-resolved by the launcher on the
//     next run. If EditThis finds no writable project layer it reports the
//     loaded path with its non-durable durability; here that becomes a
//     NotPersistableError rather than a write, because a refused save the
//     user can act on beats a saved setting that vanishes with the
//     container. An empty resolved path is ErrNoPersistTarget.
//   - LauncherOrigin "override" (the launcher's --config /
//     $LATE_PODMAN_CONFIG; the origin constant is unexported in configenv,
//     so it is compared by its literal — see configenv.go:548, where the
//     same literal gates the precedence verdict) still writes to the
//     project path when that is durable: the edit is worth persisting for
//     the runs that do NOT use the override. But the override outranks
//     project- and user-level config for THIS run (configenv's projectLeads
//     is false under an override), so the settings cannot affect the run
//     that is already reading them — hence the Warning rather than silence.
func ResolveSaveTarget(env configenv.Environment) (SaveTarget, error) {
	// Provenance unknown: fall back to the default destination, the same
	// one SaveConfig resolves, so an undetected environment gets the
	// behavior every caller already expects on a host.
	if env.LoadedPath == "" && env.Durability == "" {
		lateConfigDir, err := pathutil.LateConfigDir()
		if err != nil {
			return SaveTarget{}, err
		}
		return SaveTarget{
			Path:       filepath.Join(lateConfigDir, "config.json"),
			Layer:      configenv.LayerUser,
			Durability: configenv.DurableHome,
		}, nil
	}

	// A durable environment writes the loaded file, layer user.
	if env.Durability == configenv.DurableHome {
		return SaveTarget{
			Path:       env.LoadedPath,
			Layer:      configenv.LayerUser,
			Durability: configenv.DurableHome,
		}, nil
	}

	// Container-copy or read-only: the loaded file cannot persist a write,
	// so EditThis points at the workspace project file — the only durable
	// destination this environment has.
	path, durability := env.EditThis()
	if path == "" {
		return SaveTarget{}, ErrNoPersistTarget
	}
	if durability != configenv.DurableHome {
		return SaveTarget{}, &NotPersistableError{Path: path, Durability: durability}
	}

	target := SaveTarget{Path: path, Durability: durability}
	// Layer by resolved path: the project file when it is the workspace's
	// own, user otherwise (EditThis only ever returns one of the two).
	if env.ProjectPath != "" && filepath.Clean(path) == filepath.Clean(env.ProjectPath) {
		target.Layer = configenv.LayerProject
	} else {
		target.Layer = configenv.LayerUser
	}

	// "override" is configenv's originOverride, which stays unexported;
	// configenv.go:548 is where the same literal gates precedence, and the
	// two must agree on the spelling.
	if env.LauncherOrigin == "override" {
		target.Warning = "this run uses an explicit config override (--config or $LATE_PODMAN_CONFIG), which ignores project- and user-level config, so this change will not affect this run"
	}
	return target, nil
}

// SaveRuntimeSettings writes cfg to the durable location for this
// environment and reports where it landed. It is the TUI's entry point for
// "save my settings": instead of guessing between SaveConfig (always the
// host default) and SaveConfigTo (caller-chosen path), it lets
// ResolveSaveTarget apply the environment's own verdict.
//
// The order matters and nothing is written on any error: saveGuard first,
// so a nil or degraded config is rejected before any path is even resolved;
// then the durability check, so a container-copy or read-only environment
// refuses before a byte is created — a silently-lost setting is worse than
// a stated refusal. The target is returned alongside a non-nil error so a
// caller can compose "we refused to save to X because Y" without re-running
// the resolution.
//
// This writer takes no backup, unlike the cmd/late routes that rewrite the
// same file — `late config sync --apply`, `late config edit`,
// `-compaction-setup-apply` and the TUI's `/compaction`, which all run
// backupConfigFile/backupSyncDestination before writing. The omission is
// deliberate. These are runtime toggles, made constantly and best-effort, so
// a <file>.bak per toggle would litter the working tree; it is also the
// pre-existing property this route preserves rather than a regression, since
// SaveConfig/SaveConfigTo have never taken a backup on the user layer. Where
// the write can land in the repository (<workspace>/.late/podman-config.json)
// a sibling .bak would double the gitignore burden users are already asked to
// carry, which is the specific reason no backup was added. What the backup
// would have covered is said out loud instead: the destination path is always
// named in the report, and unknown top-level keys are probed and warned about
// once per path per session before the write (see tui.Model.persistSettings).
func SaveRuntimeSettings(cfg *Config, env configenv.Environment) (SaveTarget, error) {
	if err := saveGuard(cfg); err != nil {
		return SaveTarget{}, err
	}
	target, err := ResolveSaveTarget(env)
	if err != nil {
		return target, err
	}
	if err := SaveConfigTo(cfg, target.Path); err != nil {
		return target, err
	}
	return target, nil
}
