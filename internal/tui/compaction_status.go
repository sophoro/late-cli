package tui

import (
	"fmt"
	"strings"
	"time"

	"charm.land/lipgloss/v2"

	appconfig "late/internal/config"
)

// CompactionFacts is the immutable snapshot of live JEV compaction state the
// footer renders. It is display-only and written only by the Update goroutine
// (see CompactionStatusMsg): it is copied in wholesale as a value, so it
// carries no locks and statusBarView can read it without synchronising with
// anything, at the frame clock's 60 fps.
//
// The render path deliberately knows nothing about how to obtain these
// numbers: it never calls into the compaction package and never reads disk.
// The cheap-looking accessors there are not cheap — ShadowLog.Stats()/Replay()
// re-read and JSON-decode the entire log while holding the log mutex, and
// Store.Records() does the same for the record store — so calling one from
// View() would stall the renderer and every live append behind it.
// cmd/late/main.go owns the numbers and pushes snapshots instead.
//
// The counters are process-scoped: they read "since launch", not "since /new",
// and are deliberately NOT reset when the conversation restarts. /new resets
// the history, but the elide store and the content it holds live on disk
// across the reset — the retrievable originals, the tokens they saved, and the
// frozen prefix that keeps the next walk from re-scoring them. Zeroing the
// totals at /new would report a session that had compacted nothing while its
// context still carries everything those runs relocated.
type CompactionFacts struct {
	Mode      string  // appconfig.CompactionModeOff|Shadow|Enabled; "" = compaction not wired
	Backend   string  // "typesafe"|"openrouter"|"gateway"|"offline"; "" = none resolved
	Degraded  bool    // auth-poison / backend down: scoring is fail-open for the session
	Reason    string  // short degrade reason (info-bar detail only)
	Threshold float64 // score floor in force

	Runs           int // history runs completed since launch
	TokensSaved    int // cumulative, applied runs only (shadow never adds)
	SegmentsElided int // cumulative, applied runs only
	StoreSize      int // retrievable originals
	FrozenPrefix   int // messages frozen out of scoring scope
	Tripwires      int // cumulative gate vetoes
	LastErr        string
	LastRun        time.Time

	Decisions       int // shadow decisions appended since launch
	ElidedDecisions int // of those, ones that were/would be elided at their recorded floor
	Expands         int // distinct items with an expand outcome since launch
	Hits            int
}

const (
	// compactionChipMinWidth is the narrowest terminal that gets the chip:
	// it neighbours perfMinWidth = 90 (perf.go:36), so the two chips do not
	// clutter small terminals together.
	compactionChipMinWidth = 96
	// compactionChipMaxCols bounds the chip. The status bar has no final
	// truncation of its own (unlike the info bar), so an over-long right
	// section wraps the row; a fixed cap is what keeps the numbers growing
	// without the footer reflowing.
	compactionChipMaxCols = 16
	// compactionInfoMaxCols bounds the info-bar detail segment. The bar
	// drops whole segments before truncating, but the degrade reason and
	// LastErr carry free-form pipeline/provider text, so the segment bounds
	// itself rather than crowding the model and approval segments out.
	compactionInfoMaxCols = 40
	// compactionReasonMaxCols bounds the warning text ALONE, inside the
	// segment cap. Without its own sub-cap a long provider/pipeline error
	// string would take the whole of compactionInfoMaxCols and swallow every
	// other part (mode, backend, savings) instead of just its own share.
	compactionReasonMaxCols = 22
)

// visible reports whether compaction is wired at all: an empty Mode means the
// pipeline was never constructed, and "off" means it is deliberately disabled.
// Both render nothing — a footer indicator for a feature the user turned off is
// noise, and its absence is the answer.
func (f CompactionFacts) visible() bool {
	return f.Mode != "" && f.Mode != appconfig.CompactionModeOff
}

// capChip bounds an already-styled chip to compactionChipMaxCols columns.
// Measurement is on visible width, so the ⚠/−/▸/· markers count as the one
// cell they paint; strings inside the cap are returned untouched, keeping the
// style's own reset sequence intact.
func capChip(chip string) string {
	if lipgloss.Width(chip) <= compactionChipMaxCols {
		return chip
	}
	return clipInfo(chip, compactionChipMaxCols)
}

// compactionChip renders the session-level compaction indicator for the status
// bar's right section, or "" when it is hidden. It is PURE FORMATTING: no I/O,
// no locks, and no calls into internal/compaction or internal/session — it
// reads only m.Compaction, the pushed snapshot, plus the two flags the Update
// goroutine already owns (CompactionRunning, Compactor).
//
// The rows are a priority list, first match wins, and the order is the point:
// an in-flight run outranks everything (it is the one thing worth hiding
// savings behind), the three ⚠ rows come next because each means compaction is
// NOT protecting the session, and only then does the chip report what
// compaction has done or would do.
//
// Every styled run carries .Background(appBgColor): sanitizeVTE
// (view.go:117-147) repaints the row background after each SGR reset, so an
// unstyled run here paints a colour stripe across the whole status row.
func (m *Model) compactionChip() string {
	// 1. A run is in flight (manual command, auto-trigger, or 413 recovery —
	// all share the CompactionRunning guard).
	if m.CompactionRunning {
		return capChip(lipgloss.NewStyle().
			Foreground(primaryColor).Bold(true).Background(appBgColor).
			Render("compacting…"))
	}

	f := m.Compaction
	if !f.visible() {
		return ""
	}

	// 2. The mode says compaction is live but no pipeline was wired (no
	// scorer resolved): today that is only discoverable by running
	// /jev-compact-context and reading the refusal.
	if m.Compactor == nil {
		return capChip(statusWarningStyle.Render("jev ⚠ no backend"))
	}

	// 3. Auth-poison or backend down: scoring stopped for the whole session,
	// so oversized tool output now flows through unfiltered. The one-shot
	// warning toast long expired; this row does not.
	if f.Degraded {
		return capChip(statusWarningStyle.Render("jev ⚠ fail-open"))
	}

	// 4. The auto-trigger already fired for this conversation and has not
	// re-armed, so the configured threshold no longer protects it. Read off
	// the ROOT agent's state, never the focused one: the auto-trigger and the
	// 413 recovery watch and rewrite the root session only, while the focused
	// agent may be a subagent whose context is never compacted here.
	if m.JevAutocompact && m.Root != nil && m.GetAgentState(m.Root.ID()).AutocompactDisarmed {
		return capChip(statusWarningStyle.Render("jev ⚠ disarmed"))
	}

	// 5. Shadow mode saves nothing, so the honest number is how much it has
	// looked at. It counts decisions scored through this process, not the
	// on-disk lifetime ledger (-replay-shadow reports that).
	if f.Mode == appconfig.CompactionModeShadow {
		text := "shadow·" + m.formatTokenCount(f.Decisions)
		if f.Expands > 0 {
			// Retried reads are the false-positive signal: a segment the
			// scorer elided that the model then asked for again.
			text += fmt.Sprintf("↩%d", f.Expands)
		}
		return capChip(lipgloss.NewStyle().
			Foreground(mutedTextColor).Background(appBgColor).
			Render(text))
	}

	// 6. Applied savings, with the retrievable-record count next to them:
	// the originals are still on disk, so "saved" never means "lost".
	if f.TokensSaved > 0 {
		return capChip(statusSuccessStyle.Render(
			fmt.Sprintf("jev −%s·%d", m.formatTokenCount(f.TokensSaved), f.StoreSize)))
	}

	// 7. Armed and idle: the share of the context window the auto-trigger
	// waits for, which is what sits between the user and a compaction.
	if m.JevAutocompact {
		return capChip(statusTextStyle.Render(fmt.Sprintf("jev ▸%d%%", m.JevAutocompactPercent)))
	}

	// 8. Compaction runs only when asked for.
	return capChip(statusTextStyle.Render("jev on"))
}

// compactionInfoText renders the fuller compaction detail for the info bar's
// second row: the mode, then the failure state if there is one, then backend,
// then whatever has actually happened. Zero and empty parts are dropped, so an
// idle enabled session says only "jev enabled" while a shadow session reports
// its calibration numbers. Returns "" when compaction is not visible, so the
// info bar's drop loop simply never sees the segment.
//
// Like the chip it is pure formatting off m.Compaction. Unlike the chip it is
// one flat segment in one style (statusTextStyle, the bar's own text style):
// the bar composes emphasis from whole segments, and a detail row with
// per-part colour would compete with the model and approval segments.
func (m *Model) compactionInfoText() string {
	f := m.Compaction
	if !f.visible() {
		return ""
	}

	parts := []string{"jev " + f.Mode}
	if f.Degraded || f.LastErr != "" {
		// The warning is emitted FIRST, immediately after the mode, and not
		// last where it "reads naturally": the whole segment is clipped to
		// compactionInfoMaxCols below, and in the old order a fully populated
		// degraded snapshot filled the cap with backend + savings + store +
		// frozen + scored and cut the warning off the row entirely
		// ("jev enabled · openrouter · −4k 3runs · …"). Clipping must never be
		// able to hide the one state that means "compaction is silently off"
		// — the auth-poison / backend-down state is exactly why this feature
		// exists — so no other part may get a chance to spend its room.
		reason := f.Reason
		if reason == "" {
			reason = f.LastErr
		}
		if reason == "" {
			// Degraded with no text at all still says what stopped protecting
			// the session; an empty warning would read as a clean row.
			reason = "backend unavailable"
		}
		// Sub-cap the reason alone so free-form provider text cannot swallow
		// the rest of the segment (see compactionReasonMaxCols).
		parts = append(parts, "⚠ "+clipInfo(reason, compactionReasonMaxCols))
	}
	if f.Backend != "" {
		parts = append(parts, f.Backend)
	}
	if f.TokensSaved > 0 {
		// U+2212 MINUS SIGN, not a hyphen: it is the width-1 glyph the
		// palette's other markers are sized against. Admission compaction can
		// save tokens before any full-history run has happened (Runs == 0), so
		// omit the run suffix until a history run completes.
		if f.Runs > 0 {
			parts = append(parts, fmt.Sprintf("−%s %druns", m.formatTokenCount(f.TokensSaved), f.Runs))
		} else {
			parts = append(parts, fmt.Sprintf("−%s", m.formatTokenCount(f.TokensSaved)))
		}
	}
	if f.StoreSize > 0 {
		parts = append(parts, fmt.Sprintf("%d stored", f.StoreSize))
	}
	if f.FrozenPrefix > 0 {
		// Explains a run that saved nothing: the head of history is frozen
		// out of the scorer's scope and never shrinks back.
		parts = append(parts, fmt.Sprintf("%d frozen", f.FrozenPrefix))
	}
	if f.Decisions > 0 {
		// The would-elide share is the number to watch before flipping
		// shadow → enabled.
		parts = append(parts, fmt.Sprintf("%d scored %d%%",
			f.Decisions, f.ElidedDecisions*100/f.Decisions))
	}
	// Everything after the mode is ordered as before (backend, savings,
	// store, frozen, scored); only the warning moved up, because it is the
	// one part that must survive the cap below.

	return statusTextStyle.Render(clipInfo(strings.Join(parts, " · "), compactionInfoMaxCols))
}
