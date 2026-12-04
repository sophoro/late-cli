package tui

import (
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"

	"late/internal/configenv"
)

// /config is the TUI half of `late config where`: the same facts, in the same
// words, rendered from the Environment main.go measured once — and with one
// guarantee the shell verbs do not need, because here it is the surprise: this
// view NEVER writes. The in-TUI writes that do exist (/infobar, /model,
// /timestamps, a theme apply) are separate commands with their own
// persist-and-report path; provenance is display only.
//
// Everything below is pure formatting over m.ConfigEnvironment. It never calls
// configenv.Detect (that probes a directory with a real file), never reads a
// config file, and never triggers config.LoadConfig, which CREATES a default
// config.json when one is missing. A fact the value does not carry is reported
// as configNotProbed instead of being measured here — the rule
// CompactionFacts documents for the footer, applied to a full-screen view.

// configNotProbed is what the report says about a fact the passed-in
// Environment does not hold. Naming the absence is the whole point: the
// alternative is a stat or a probe on the render path of a command the user
// can press repeatedly.
const configNotProbed = "not probed"

// The two non-interactive surfaces /config points at, and the one thing it
// will not do. They are constants rather than inline prose so the report and
// its tests quote the same strings, and so the CLI verbs are spelled exactly
// as `late help` spells them.
const (
	configGoFurther = "late config where | layers | show"
	configAssess    = "late -compaction-assess"
	configNoWrite   = "/config never writes config.json — it saves nothing, syncs nothing, and opens no editor"
)

// configLabel renders a "label:   value" line the way `late config where`
// does: fixed label column, one fact per line, so the report reads the same in
// the TUI and on the terminal.
func configLabel(label, value string) string {
	return fmt.Sprintf("%-12s %s", label, value)
}

// configInForceLayer names the layer whose settings this run loaded. The
// container layer is skipped because it shares the user layer's path inside a
// run and answers "will a write survive", not "whose settings are these" —
// the same rule configenv.Environment.Summary and cmd/late's configLoadedLayer
// apply, restated here only because that helper lives in package main. The
// layer NAME printed is configenv's own token, so the two surfaces cannot grow
// different vocabularies.
func configInForceLayer(env configenv.Environment) configenv.Layer {
	for _, li := range env.Layers {
		if li.InForce && li.Layer != configenv.LayerContainer {
			return li.Layer
		}
	}
	return configenv.LayerUser
}

// configDurabilityWords states what a write here is worth, keeping the
// configenv machine word at the front so the plain sentence and the CLI's
// `durability` field are greppable against each other. The three answers are
// not yes/no/maybe: the expensive one is EphemeralCopy, where the write
// succeeds, reports success, and is gone next run — so it is spelled out
// rather than rendered as a flag.
func configDurabilityWords(durability configenv.Durability) string {
	switch durability {
	case configenv.DurableHome:
		return string(configenv.DurableHome) + " — a write here survives to the next run"
	case configenv.ReadOnlyMount:
		return string(configenv.ReadOnlyMount) + " mount — a write here fails: fix the mount or the file's permissions before editing"
	case configenv.EphemeralCopy:
		return string(configenv.EphemeralCopy) + " — a write here succeeds and is LOST when the container exits: edit the workspace file instead"
	case "":
		return "unknown — this run reported no durability at all"
	default:
		return fmt.Sprintf("unknown — this build does not recognise the durability %q", string(durability))
	}
}

// configLayerSentence is one layer's state in the words `late config layers`
// uses: "absent" is not the same finding as "present but shadowed", and
// "writable" without its durability is a half-truth.
func configLayerSentence(li configenv.LayerInfo) string {
	parts := []string{li.Path}
	if li.Exists {
		parts = append(parts, "present")
	} else {
		parts = append(parts, "absent")
	}
	switch {
	case li.InForce:
		parts = append(parts, "IN FORCE")
	case li.ShadowedBy != "":
		parts = append(parts, "shadowed by "+string(li.ShadowedBy))
	default:
		parts = append(parts, "not in force")
	}
	return strings.Join(parts, "  ")
}

// configInForceNote quotes the sentence configenv wrote for the layer this run
// actually reads — mechanism and consequence in one line, from the package
// that owns both, so /config cannot paraphrase a mount into something milder
// than it is. The container layer is asked first: it is the one that answers
// what happens to a write. "" when no in-force layer explained itself.
func configInForceNote(env configenv.Environment) string {
	for _, l := range []configenv.Layer{configenv.LayerContainer, configenv.LayerProject, configenv.LayerUser} {
		li, ok := env.Layer(l)
		if !ok || !li.InForce || li.Explain == "" {
			continue
		}
		return li.Explain
	}
	return ""
}

// configFactLines builds the facts half of the report from env alone. It takes
// no receiver so a test can hand it an Environment built literally — no temp
// dirs, no stats, nothing created.
func configFactLines(env configenv.Environment) []string {
	loaded := env.LoadedPath
	if loaded == "" {
		// The same wording `late config where` uses for this case, so the
		// two surfaces describe a HOME-less run identically.
		loaded = "none — no config directory could be resolved"
	}

	lines := []string{
		// configenv's own one-line provenance, which is also the startup
		// banner's: sharing the string is what keeps CLI and TUI from
		// telling two stories about one run.
		env.Summary(),
		"",
		configLabel("loaded:", loaded),
		configLabel("layer:", string(configInForceLayer(env))+
			" — the layer whose settings this run acts on"),
		configLabel("durability:", configDurabilityWords(env.Durability)),
	}

	workspace := env.Workspace
	if workspace == "" {
		workspace = configNotProbed
	}
	lines = append(lines, configLabel("workspace:", workspace))

	if project, ok := env.Layer(configenv.LayerProject); ok && env.ProjectPath != "" {
		lines = append(lines, configLabel("project:", configLayerSentence(project)))
	} else {
		lines = append(lines, configLabel("project:",
			configNotProbed+" — this run resolved no workspace, so there is no project layer"))
	}

	edit, editDur := env.EditThis()
	if edit == "" {
		edit = configNotProbed
	}
	lines = append(lines, configLabel("edit this:", fmt.Sprintf("%s (%s)", edit, editDur)))

	// The one fact this view genuinely does not have: the settings themselves.
	// Reading them means opening the file, and a view the user can open on
	// every frame must not do that — `late config show` does, on purpose.
	lines = append(lines, configLabel("settings:",
		configNotProbed+" — this view reads no file; run `late config show [key]`"))

	if note := configInForceNote(env); note != "" {
		lines = append(lines, configLabel("note:", note))
	}

	return lines
}

// configAdviceLines is the second half of the report: the two ways to go on
// without the TUI, and the thing this command will not do. It carries no
// per-run facts, so it is a plain slice.
func configAdviceLines() []string {
	return []string{
		"go further — both are non-interactive and both print the same facts:",
		fmt.Sprintf("  %s", configGoFurther),
		"      provenance, the whole layer stack, and every key's effective value",
		fmt.Sprintf("  %s", configAssess),
		"      the read-only verdict on the shadow log, plus the plan it would write",
		"",
		configNoWrite,
	}
}

// configReportLines is the whole report as plain text: the facts, then the
// advice. The view renders it row by row, and a test asserts against it
// without a viewport, a filesystem, or a terminal.
func configReportLines(env configenv.Environment) []string {
	return append(configFactLines(env), append([]string{""}, configAdviceLines()...)...)
}

// configReportText is configReportLines as one string.
func configReportText(env configenv.Environment) string {
	return strings.Join(configReportLines(env), "\n")
}

// renderConfigView paints /config into the viewport, mirroring
// renderCommitLogView: a header rule, text rows, a footer hint, and nothing
// else. Each report row is one styled run, so a row's text survives the
// terminal as a contiguous string.
func (m *Model) renderConfigView() {
	s := m.GetAgentState(m.Focused.ID())
	s.LastTotalContent = ""

	rowStyle := lipgloss.NewStyle().
		Foreground(textColor).
		Background(appBgColor).
		PaddingLeft(2)
	hintStyle := lipgloss.NewStyle().
		Foreground(subtextColor).
		Background(appBgColor).
		PaddingLeft(2)

	lines := []string{viewHeaderStyle.Render("── Config · read-only ────────────────────────────"), ""}
	for _, line := range configFactLines(m.ConfigEnvironment) {
		lines = append(lines, rowStyle.Render(line))
	}
	lines = append(lines, "")
	for _, line := range configAdviceLines() {
		lines = append(lines, hintStyle.Render(line))
	}
	lines = append(lines, "", viewFooterStyle.Render("pgup/pgdn scroll · esc / q back — nothing here writes"))

	m.Viewport.SetContent(strings.Join(lines, "\n"))
}
