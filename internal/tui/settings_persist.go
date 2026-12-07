package tui

import (
	"fmt"
	"late/internal/config"
	"late/internal/configenv"
	"late/internal/pathutil"
	"path/filepath"
	"strings"
)

// persistSettings writes cfg to the durable location for this run's config
// environment and returns a one-sentence report of where it landed.
//
// The sentence always names the scope explicitly: a save inside a container
// copy writes <workspace>/.late/podman-config.json, which affects this
// workspace only, and the message must never let the user believe the
// change is global. When the resolver attached a Warning (the explicit
// override case), it is appended as a second sentence.
//
// Before a write to a non-default destination, the file is probed for
// top-level keys the Config struct does not declare: SaveConfigTo marshals
// the whole struct, so those keys are dropped by the write itself. The probe
// must run BEFORE the write — afterwards the keys are already gone from the
// file — and the path is only known from the resolver, so resolution runs
// first (it is pure and does no I/O), then the probe, then the actual save.
// A resolution error here is not returned directly: it falls through to
// SaveRuntimeSettings so the guard-then-resolve error precedence is
// unchanged. The loss warning fires at most once per path per session
// (settingsWarnedKeys); a probe failure is silent and never blocks the save.
//
// On any error nothing is reported and nothing is written: the error is
// returned to the caller, which surfaces it in the site-appropriate way.
//
// Neither a refused nor a successful save here leaves a <file>.bak beside the
// destination. That is by design, not an oversight in this caller — see
// config.SaveRuntimeSettings for the full rationale.
func (m *Model) persistSettings(cfg *config.Config) (string, error) {
	var unknownKeys []string
	if target, resolveErr := config.ResolveSaveTarget(m.ConfigEnvironment); resolveErr == nil &&
		shouldProbeUnknownKeys(target.Path) && !m.settingsWarnedKeys[target.Path] {
		// Errors from the probe mean "check unavailable", not "no unknown
		// keys": stay silent rather than block or fail a save over them.
		if keys, probeErr := config.UnknownTopLevelKeysAt(target.Path); probeErr == nil {
			unknownKeys = keys
		}
	}

	target, err := config.SaveRuntimeSettings(cfg, m.ConfigEnvironment)
	if err != nil {
		return "", err
	}
	var msg string
	if target.Layer == configenv.LayerProject {
		msg = "saved to project config — this workspace only: " + target.Path
	} else {
		msg = "saved to user config: " + target.Path
	}
	if target.Warning != "" {
		msg += " " + target.Warning
	}
	if len(unknownKeys) > 0 {
		// Only mark after the save actually succeeded: a refused write leaves
		// the keys in place, so the next attempt must still be able to warn.
		if m.settingsWarnedKeys == nil {
			m.settingsWarnedKeys = make(map[string]bool)
		}
		m.settingsWarnedKeys[target.Path] = true
		msg += fmt.Sprintf(" note: this write does not preserve the unrecognized top-level key(s): %s — they will be dropped from %s",
			strings.Join(unknownKeys, ", "), target.Path)
	}
	return msg, nil
}

// shouldProbeUnknownKeys reports whether a save to path should be probed for
// keys the write would silently drop. The default user-layer destination,
// LateConfigDir()/config.json, is exempt to preserve the exact pre-probe
// behavior there; a LateConfigDir failure is ignored, in which case the path
// is treated as non-default and probed anyway.
func shouldProbeUnknownKeys(path string) bool {
	if lateConfigDir, dirErr := pathutil.LateConfigDir(); dirErr == nil {
		if path == filepath.Join(lateConfigDir, "config.json") {
			return false
		}
	}
	return true
}
