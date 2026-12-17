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
// them. The guard now also pins row 3 to the ASCII-only vocabulary — ⚠, − and
// the "… /expand to list them" hint are retired forms, and the marks row 3 used
// to print (·, ⚠, −, …) are East-Asian-Ambiguous or emoji-capable, so a font
// drawing one of them two cells wide makes the measured budget smaller than the
// columns the terminal consumes, the row overflows m.Width, and the terminal
// wraps it. The check runs over the row-3 section and the prose that explains
// it rather than the whole page, because row 1 still prints ⚠ legitimately
// ("⚠ coder #0 needs approval · tab to switch") and rows 1-2 keep their ·
// separators. Note what is deliberately NOT asserted here — "stored" — because
// the page legitimately says "restored".
func TestStatusGlossaryNamesEveryFooterEntry(t *testing.T) {
	page := strings.Join(statusGlossaryLines(), "\n")

	wants := []string{
		// row 1, the status bar
		"prompt 64%",
		"context bar",
		"workers",
		"⎇",
		"📎",
		"⚠ coder #0 quiet for 4m (streaming) · tab to switch",
		// row 2, the info bar
		"approval ask",
		"todos",
		"subagents",
		"', 1 stalled'",
		"turn 1m42s",
		"/infobar",
		// row 3, the compaction badges
		"jev compacting...",
		"jev ! no backend",
		"jev ! fail-open",
		"jev ! error",
		"jev ! disarmed",
		"jev shadow",
		"jev enabled",
		"jev off",
		"(main)",
		"(subagents)",
		// row 3, the compaction segments
		"tripped <N>",
		// row 3 prints the abbreviated scorer, so the page must carry both
		// halves: what the row shows and the full name behind it.
		"tsafe",
		"router",
		"gw",
		"typesafe",
		"openrouter",
		"gateway",
		"offline",
		"stale",
		"store <N>",
		"retained <size>",
		"runs <N>",
		// The two entries that carry a second clause pin the COMMA join
		// verbatim: "(main)" and "(subagents)" alone would still pass if the
		// badge went back to a pipe, and a pipe inside one entry reads as an
		// entry boundary.
		"archived <id>, /expand",
		"<N> archived, /expand",
		"jev shadow (main), enabled (subagents)",
		"frozen <N>",
		"cand <N> (<P>%)",
		"exp <N>",
		"auto <P>%",
		"handoff <P>%",
		"handoffs <N>",
		"thr <floor>, /compaction",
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

	// Scoped to the row-3 section plus the prose that explains it, not the whole
	// page: row 1 prints "⚠ coder #0 needs approval · tab to switch" and rows 1-2
	// keep their · separators, so a page-wide ban would make this guard force the
	// glossary to misdescribe the rows it is not about.
	split := strings.SplitN(page, "── ROW 3", 2)
	if len(split) != 2 {
		t.Fatal("glossary lost its ROW 3 section header, so the retired forms cannot be checked")
	}
	row3Onward := "── ROW 3" + split[1]
	for _, gone := range []string{"↩", "▸", "shadow·N", "⚠", "−", "expand to list them"} {
		if strings.Contains(row3Onward, gone) {
			t.Errorf("status glossary resurrects the retired row-3 form %q — row 3 prints ASCII-only marks now", gone)
		}
	}

	// The punctuation rule, checked over the WHOLE page: on row 3 " | " means
	// NEXT entry and ", " means MORE ABOUT THIS entry, so a pipe inside the
	// /expand hint or the thr entry would tell the reader those two clauses are
	// separate entries. Pinned as the exact strings "| /expand" and
	// "| /compaction" rather than a bare pipe: the page legitimately shows the
	// entry separator " | " (see the punctuation clause above), so only these two
	// spellings are retired.
	for _, gone := range []string{"| /expand", "| /compaction"} {
		if strings.Contains(page, gone) {
			t.Errorf("status glossary resurrects the retired intra-entry pipe %q — a pipe on row 3 means NEXT entry, and both of these are one entry", gone)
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
	for _, want := range []string{"Status bar", "HOW THEY RELATE", "jev ! fail-open", "/compaction"} {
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
