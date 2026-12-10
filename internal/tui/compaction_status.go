package tui

import (
	"fmt"
	"image/color"
	"strconv"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	appconfig "late/internal/config"
)

// CompactionFacts is the immutable snapshot of live JEV compaction state the
// footer renders. It is display-only and written only by the Update goroutine
// (see CompactionStatusMsg): it is copied in wholesale as a value, so it
// carries no locks and View() can read it without synchronising with anything.
type CompactionFacts struct {
	Mode      string  // appconfig.CompactionModeOff|Shadow|Enabled; "" = compaction not wired
	Backend   string  // "stale"|"typesafe"|"openrouter"|"gateway"|"offline"; "" = none resolved
	Degraded  bool    // auth-poison / backend down: scoring is fail-open for the session
	Reason    string  // short degrade reason
	Threshold float64 // score floor in force

	Runs           int // history runs completed since launch
	TokensSaved    int // cumulative, applied runs only (shadow never adds)
	SegmentsElided int // cumulative, applied runs only
	StoreSize      int // retrievable originals
	// StoreBytes is the exact size of the originals behind those records — what
	// `expand` can still hand back. Read from the live store, never
	// accumulated: the store is the truth about retrievability (duplicate
	// content-addressed puts collapse, records outlive /new).
	StoreBytes   int
	FrozenPrefix int // messages frozen out of scoring scope
	Tripwires    int // cumulative gate vetoes
	Handoffs     int // cumulative subagent graceful context-budget handoffs
	LastErr      string
	LastRun      time.Time

	Decisions       int // shadow decisions appended since launch
	ElidedDecisions int // of those, ones that would be elided at their recorded floor
	Expands         int // distinct items with an expand outcome since launch
	Hits            int
}

const (
	compactionBarGap           = 2
	compactionBarReasonMaxCols = 36
)

// visible reports whether compaction scoring is active (shadow or enabled).
func (f CompactionFacts) visible() bool {
	return f.Mode != "" && f.Mode != appconfig.CompactionModeOff
}

// compactionBarView renders the dedicated third sub-nav line below the info bar
// carrying all JEV compaction, auto-compact, and subagent-handoff state. It is
// tied to m.ShowInfoBar && !m.ShowFilePicker (matching compactionBarHeight) so
// footer height stays fixed at 3 lines while ShowInfoBar is on.
func (m *Model) compactionBarView() string {
	if !m.ShowInfoBar || m.ShowFilePicker {
		return ""
	}
	w := max(m.Width, 1)
	avail := max(1, w-2)

	bg := func(c color.Color) lipgloss.Style {
		return lipgloss.NewStyle().Foreground(c).Background(appBgColor)
	}
	dim := bg(mutedTextColor)
	val := bg(subtextColor)
	warn := statusWarningStyle
	good := statusSuccessStyle
	accent := bg(primaryColor).Bold(true)
	sep := dim.Render("  ·  ")
	sepW := lipgloss.Width(sep)

	hp := m.CompactionHandoffPercent
	if hp == 0 {
		hp = appconfig.DefaultCompactionHandoffPercent
	}

	f := m.Compaction
	type barSeg struct {
		seg  infoBarSegment
		keep int
	}
	var candidates []barSeg
	var rightText string

	if !f.visible() {
		candidates = append(candidates, barSeg{newInfoBarSegment(dim.Render("jev off")), 0})
		candidates = append(candidates, barSeg{newInfoBarSegment(dim.Render(fmt.Sprintf("handoff %d%%", hp))), 3})
		if f.Handoffs > 0 {
			candidates = append(candidates, barSeg{newInfoBarSegment(warn.Render(fmt.Sprintf("handoffs %d", f.Handoffs))), 5})
		}
		rightText = dim.Render("/compaction")
	} else {
		var badge string
		switch {
		case m.CompactionRunning:
			badge = accent.Render("jev compacting…")
		case m.Compactor == nil:
			badge = warn.Render("jev ⚠ no backend")
		case f.Degraded:
			badge = warn.Render("jev ⚠ fail-open")
		case f.LastErr != "":
			badge = warn.Render("jev ⚠ error")
		case m.JevAutocompact && m.Root != nil && m.GetAgentState(m.Root.ID()).AutocompactDisarmed:
			badge = warn.Render("jev ⚠ disarmed")
		case f.Mode == appconfig.CompactionModeShadow:
			badge = dim.Render("jev shadow")
		default:
			badge = good.Render("jev enabled")
		}
		candidates = append(candidates, barSeg{newInfoBarSegment(badge), 0})

		if f.Degraded || f.LastErr != "" {
			reason := f.Reason
			if reason == "" {
				reason = f.LastErr
			}
			if reason == "" {
				reason = "backend unavailable"
			}
			candidates = append(candidates, barSeg{
				newInfoBarSegment(warn.Render("⚠ " + clipInfo(reason, compactionBarReasonMaxCols))),
				10,
			})
		}
		if f.Tripwires > 0 {
			candidates = append(candidates, barSeg{
				newInfoBarSegment(warn.Render(fmt.Sprintf("tripped %d", f.Tripwires))),
				7,
			})
		}
		if f.Backend != "" {
			candidates = append(candidates, barSeg{
				newInfoBarSegment(val.Render(f.Backend)),
				6,
			})
		}
		if f.TokensSaved > 0 || f.SegmentsElided > 0 || f.StoreSize > 0 || f.Runs > 0 {
			var parts []string
			if f.TokensSaved > 0 {
				s := "−" + m.formatTokenCount(f.TokensSaved)
				if f.SegmentsElided > 0 {
					s += fmt.Sprintf("·%d", f.SegmentsElided)
				}
				parts = append(parts, good.Render(s))
			} else if f.SegmentsElided > 0 {
				parts = append(parts, good.Render(fmt.Sprintf("%d elided", f.SegmentsElided)))
			}
			if f.StoreSize > 0 {
				parts = append(parts, dim.Render("store ")+val.Render(fmt.Sprintf("%d", f.StoreSize)))
				if f.StoreBytes > 0 {
					parts = append(parts, dim.Render("retained ")+val.Render(humanBytes(f.StoreBytes)))
				}
			}
			if f.Runs > 0 {
				parts = append(parts, dim.Render("runs ")+val.Render(fmt.Sprintf("%d", f.Runs)))
			}
			candidates = append(candidates, barSeg{newInfoBarSegment(strings.Join(parts, dim.Render(" "))), 5})
		}
		// The /expand affordance, from a field the notice handler refreshed rather
		// than from a scan or a store read — compactionBarView is a render path.
		// Deliberately ONE candidate gated on the hint, never a fallback derived
		// from the counters: the bar is already at its width budget (the drop loop
		// sacrifices the right-hand threshold segment before any candidate, so a
		// second always-on segment costs the user their threshold), and a pointer
		// nobody can see is an affordance with no target. The hint text already
		// names /expand, so no extra suffix is needed here.
		if m.ExpandHint != "" {
			candidates = append(candidates, barSeg{newInfoBarSegment(dim.Render(m.ExpandHint)), 2})
		}
		if f.FrozenPrefix > 0 {
			candidates = append(candidates, barSeg{
				newInfoBarSegment(dim.Render("frozen ") + val.Render(fmt.Sprintf("%d", f.FrozenPrefix))),
				4,
			})
		}
		if f.Decisions > 0 {
			shadowTxt := fmt.Sprintf("cand %s (%d%%)", m.formatTokenCount(f.Decisions), f.ElidedDecisions*100/f.Decisions)
			if f.Expands > 0 {
				shadowTxt += fmt.Sprintf(" · exp %d", f.Expands)
			}
			candidates = append(candidates, barSeg{newInfoBarSegment(val.Render(shadowTxt)), 3})
		}
		if m.JevAutocompact {
			pct := m.JevAutocompactPercent
			if pct == 0 {
				pct = appconfig.DefaultJevAutocompactPercent
			}
			candidates = append(candidates, barSeg{
				newInfoBarSegment(dim.Render("auto ") + val.Render(fmt.Sprintf("%d%%", pct))),
				4,
			})
		}
		candidates = append(candidates, barSeg{
			newInfoBarSegment(dim.Render("handoff ") + val.Render(fmt.Sprintf("%d%%", hp))),
			4,
		})
		if f.Handoffs > 0 {
			candidates = append(candidates, barSeg{
				newInfoBarSegment(warn.Render(fmt.Sprintf("handoffs %d", f.Handoffs))),
				8,
			})
		}

		if f.Threshold > 0 {
			rightText = dim.Render("thr " + strconv.FormatFloat(f.Threshold, 'g', -1, 64) + " · /compaction")
		} else {
			rightText = dim.Render("/compaction")
		}
	}

	right := infoBarSegment{}
	if rightText != "" {
		right = newInfoBarSegment(rightText)
	}

	layoutWidth := func() int {
		total := 0
		for i, c := range candidates {
			if i > 0 {
				total += sepW
			}
			total += c.seg.width
		}
		if right.width > 0 {
			total += compactionBarGap + right.width
		}
		return total
	}
	for layoutWidth() > avail {
		if right.width > 0 {
			right = infoBarSegment{}
			continue
		}
		drop := -1
		for i, c := range candidates {
			if c.keep > 0 && (drop < 0 || c.keep < candidates[drop].keep) {
				drop = i
			}
		}
		if drop < 0 {
			break
		}
		candidates = append(candidates[:drop], candidates[drop+1:]...)
	}

	parts := make([]string, len(candidates))
	for i, c := range candidates {
		parts[i] = c.seg.text
	}
	left := strings.Join(parts, sep)
	gap := max(0, avail-lipgloss.Width(left)-right.width)
	row := bg(appBgColor).Render(" ") + left + bg(appBgColor).Render(strings.Repeat(" ", gap)) + right.text + bg(appBgColor).Render(" ")
	row = ansi.Truncate(row, w, "…")
	if rw := ansi.StringWidth(row); rw < w {
		row += bg(appBgColor).Render(strings.Repeat(" ", w-rw))
	}
	return row
}

// humanBytes formats a BYTE count for the compaction bar ("512 B", "12.1 KB",
// "11.8 MB").
//
// It is separate from m.formatTokenCount on purpose: that helper is pinned to
// TOKEN counts — its tests, its suffixes, and every reader of the bar and the
// transcript read its output as tokens the model was billed. A byte figure
// wearing its formatting would be a lie about units, so sizes get plain binary
// units with one decimal and NO thousands separators: a comma-grouped
// "1,048 KB" would read straight back as a token count.
func humanBytes(n int) string {
	if n < 0 {
		return "0 B" // no such thing as a negative payload; 0 is the honest floor
	}
	var num, unit string
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		num, unit = fmt.Sprintf("%.1f", float64(n)/1024), "KB"
	default:
		num, unit = fmt.Sprintf("%.1f", float64(n)/(1024*1024)), "MB"
	}
	return strings.TrimSuffix(num, ".0") + " " + unit
}
