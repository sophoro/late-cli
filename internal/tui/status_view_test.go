package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// TestStatusCommandListed pins /status into the command table with a
// description, so the command exists and the /help view has something to show
// for it. Without a description a command renders as a bare name in the help
// list, which is worse than not listing it at all.
func TestStatusCommandListed(t *testing.T) {
	found := false
	for _, cmd := range AvailableCommands {
		if cmd.Name == "/status" {
			found = true
			if cmd.Description == "" {
				t.Fatal("/status should carry a description for the help view")
			}
		}
	}
	if !found {
		t.Fatal("/status missing from AvailableCommands")
	}
}

// TestStatusGlossaryNamesEveryFooterEntry is the drift guard, and the reason
// this file exists: renaming or rewording a footer segment in
// compaction_status.go / infobar.go / view.go must fail here, because the
// in-app page and the code are two copies of one vocabulary and only a test
// keeps them honest. Each miss is reported by name so a failure says which
// segment left the page rather than only that the page is short.
//
// The second half is the reverse direction: ↩, ▸ and shadow·N belong to a
// pre-row-3 design and were purged from the docs; the page must not resurrect
// them. Note what is deliberately NOT asserted here — "stored" — because the
// page legitimately says "restored".
func TestStatusGlossaryNamesEveryFooterEntry(t *testing.T) {
	page := strings.Join(statusGlossaryLines(), "\n")

	wants := []string{
		// row 1, the status bar
		"prompt 64%",
		"context bar",
		"workers",
		"⎇",
		"📎",
		// row 2, the info bar
		"approval ask",
		"todos",
		"subagents",
		"turn 1m42s",
		"/infobar",
		// row 3, the compaction badges
		"jev compacting…",
		"jev ⚠ no backend",
		"jev ⚠ fail-open",
		"jev ⚠ error",
		"jev ⚠ disarmed",
		"jev shadow",
		"jev enabled",
		"jev off",
		"(main)",
		"(subagents)",
		// row 3, the compaction segments
		"tripped <N>",
		"typesafe",
		"openrouter",
		"gateway",
		"offline",
		"stale",
		"store <N>",
		"retained <size>",
		"runs <N>",
		"archived",
		"frozen <N>",
		"cand <N> (<P>%)",
		"exp <N>",
		"auto <P>%",
		"handoff <P>%",
		"handoffs <N>",
		"thr <floor>",
		// the commands the page points at, and the help key
		"/compaction",
		"/expand",
		"ctrl+h",
	}
	for _, want := range wants {
		if !strings.Contains(page, want) {
			t.Errorf("status glossary lost %q — the footer still prints it", want)
		}
	}

	for _, gone := range []string{"↩", "▸", "shadow·N"} {
		if strings.Contains(page, gone) {
			t.Errorf("status glossary resurrects the pre-row-3 form %q — it was purged from the docs", gone)
		}
	}
}

// TestStatusGlossaryLinesFitANarrowTerminal bounds every glossary element. The
// page renders into the shared viewport with PaddingLeft(2), so an over-wide
// element silently reflows and the two-column look dies — nothing else in the
// build would notice, because the same string is perfectly readable when it is
// wrapped.
func TestStatusGlossaryLinesFitANarrowTerminal(t *testing.T) {
	const maxWidth = 78

	worst, worstWidth := "", 0
	for _, line := range statusGlossaryLines() {
		if w := lipgloss.Width(line); w > maxWidth && w > worstWidth {
			worst, worstWidth = line, w
		}
	}
	if worst != "" {
		t.Errorf("glossary line is %d columns wide, over the %d limit: %q",
			worstWidth, maxWidth, worst)
	}
}

// TestStatusCommandOpensViewAndDismisses covers the /status dispatch, the
// glossary reaching the viewport, and the two properties that matter for a
// full-screen read-only page: a stray keystroke cannot submit a prompt or
// mutate the conversation, and normal typing works again after the dismissal.
func TestStatusCommandOpensViewAndDismisses(t *testing.T) {
	m := NewModel(&mockOrchestrator{}, nil, nil)
	m.SetSize(120, 40)

	m.Input.SetValue("/status")
	m = pressEnter(t, m)
	if m.Mode != ViewStatus {
		t.Fatalf("Mode after /status = %v, want ViewStatus", m.Mode)
	}
	if m.Input.Value() != "" {
		t.Errorf("input = %q after /status, want it cleared", m.Input.Value())
	}
	rendered := ansi.Strip(m.Viewport.GetContent())
	for _, want := range []string{"Status bar", "HOW THEY RELATE", "jev ⚠ fail-open", "/compaction"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("status view missing %q, got:\n%s", want, rendered)
		}
	}

	// A key that is not a dismissal changes nothing: the conversation, the
	// input box, and the mode all stay put. The page reads nothing and writes
	// nothing, so no keystroke here may reach the pipeline.
	before := len(m.Focused.History())
	updated, cmd := m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	m2, ok := updated.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want tui.Model", updated)
	}
	if m2.Mode != ViewStatus {
		t.Errorf("typing y closed the view: Mode = %v", m2.Mode)
	}
	if cmd != nil {
		t.Error("typing into the status view returned a command; it must consume the key")
	}
	if m2.Input.Value() != "" {
		t.Errorf("input = %q while the view was open, want it untouched", m2.Input.Value())
	}
	if len(m2.Focused.History()) != before {
		t.Errorf("the status view mutated the conversation: %d messages, was %d",
			len(m2.Focused.History()), before)
	}

	// esc closes it...
	updated, cmd = m2.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	m3, ok := updated.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want tui.Model", updated)
	}
	if m3.Mode != ViewChat {
		t.Fatalf("Mode after esc = %v, want ViewChat", m3.Mode)
	}
	if cmd != nil {
		t.Error("esc from the status view returned a command; it must not quit")
	}

	// ...and typing works again from the next keystroke.
	updated, _ = m3.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	m4, ok := updated.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want tui.Model", updated)
	}
	if m4.Input.Value() != "a" {
		t.Errorf("input = %q after dismissing the view, want normal typing back ('a')", m4.Input.Value())
	}
}
