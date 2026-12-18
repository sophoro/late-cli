package tui

import (
	"sort"
	"strconv"
	"strings"
	"time"

	"charm.land/lipgloss/v2"

	"late/internal/client"
	"late/internal/common"
)

// inferenceSampler is the consumer-side declaration of the prompt-cache
// evidence the client already records for every request its endpoint answers:
// the orchestrator exposes it (BaseOrchestrator.InferenceSamples) and the TUI
// asks for it, so internal/orchestrator declares nothing and gains no new
// dependency. Declaring the interface here, at the point of use, is the same
// move as historyGenProvider next to historyGenFor (update.go).
type inferenceSampler interface {
	InferenceSamples() []client.Sample
}

// inferenceSamplesFor mirrors historyGenFor (update.go:93): the TUI type-asserts
// for an optional method instead of importing more of the stack, so a mock
// orchestrator without it degrades to "no data" rather than to a compile-time
// demand every test double must answer or to a nil-pointer panic. false means
// there is nothing to report — no orchestrator, or one that exposes no
// samples — and the page renders the honest no-data line, never a zero.
func inferenceSamplesFor(orch common.Orchestrator) ([]client.Sample, bool) {
	if orch == nil {
		return nil, false
	}
	if p, ok := orch.(inferenceSampler); ok {
		return p.InferenceSamples(), true
	}
	return nil, false
}

const (
	// cacheRootTag is the request label the orchestrator's own session stamps
	// (see client.Sample.Tag). It is the only tag that earns a table row: the
	// report answers "did the orchestrator keep its prompt cache?", and the
	// other tags are the traffic that might have taken it.
	cacheRootTag = "orchestrator"

	// cacheUnlabeledTag stands in for a request the caller never tagged, so the
	// header's per-tag count still adds up to the number of requests.
	cacheUnlabeledTag = "unlabeled"

	// cacheDash is "no number here" — a missing measurement, deliberately not a
	// 0. A silent server must never be read as a measured zero.
	cacheDash = "-"

	// cacheNoDataLine is the whole page when there are no samples at all.
	cacheNoDataLine = "no request data yet — this report fills in as the session runs"

	// cacheSilentLine is the honest answer when the endpoint answered requests
	// but never said anything about its cache: Eval and Cached are 0 for every
	// non-llama.cpp backend and for every non-streaming request, so 0/0 is
	// silence, not 0% reuse. Printing "reuse 0%" or "COLD" over silence would
	// accuse a healthy server of the one failure this page exists to detect.
	cacheSilentLine = "this server reports no cache numbers; reuse cannot be measured (llama.cpp does)"

	// cacheNoRootLine covers the ring holding only children — the orchestrator
	// has not finished a request on this endpoint yet, so there is no reuse to
	// judge even though the endpoint is busy.
	cacheNoRootLine = "the orchestrator has not finished a request on this endpoint yet"
)

// cacheReportLines is the whole /cache page as plain text: the endpoint's
// traffic mix, one row per orchestrator request, and the prose that makes the
// rows readable by someone who has never opened this file. Like
// statusGlossaryLines it needs no viewport, no terminal and no filesystem, so a
// test asserts the wording directly.
//
// It is pure and total: any slice, in any order, returns lines — the samples are
// sorted on a copy rather than trusted to arrive ascending, because the renderer
// is handed whatever the client's ring held at that instant.
//
// Every line it prints is printable ASCII 0x20-0x7e apart from the two honesty
// lines quoted verbatim above. The table and the legend use " - " hyphens
// rather than em dashes for the reason TestCompactionBarIsFontPortable pins for
// footer row 3: a glyph a font draws two cells wide makes the measured budget
// smaller than the columns the terminal consumes, and the row wraps.
func cacheReportLines(samples []client.Sample) []string {
	if len(samples) == 0 {
		return []string{cacheNoDataLine}
	}

	in := append([]client.Sample(nil), samples...)
	sort.SliceStable(in, func(i, j int) bool { return in[i].Seq < in[j].Seq })

	// The header describes who used this endpoint, which stays true whatever the
	// server chose to report about its cache, so it prints in every branch.
	lines := cacheHeaderLines(in)

	if !anyCacheNumbersReported(in) {
		return append(lines, "", cacheSilentLine)
	}

	rows := cacheRowsFor(in)
	if len(rows) == 0 {
		return append(lines, "", cacheNoRootLine)
	}

	lines = append(lines, "")
	lines = append(lines, cacheTableLines(rows)...)
	lines = append(lines, "")
	return append(lines, cacheLegendLines()...)
}

// cacheHeaderLines counts the endpoint's traffic per tag and says what that mix
// means for the orchestrator's cache. Two answers are possible and neither is
// "missing data": children share this server (their long contexts compete for
// the same KV-cache pool), or they answered a different endpoint (the
// orchestrator's prefix is nobody else's business — the good case, and the one
// to aim for).
func cacheHeaderLines(samples []client.Sample) []string {
	counts := make(map[string]int, 4)
	order := make([]string, 0, 4)
	for _, s := range samples {
		tag := s.Tag
		if tag == "" {
			tag = cacheUnlabeledTag
		}
		if _, seen := counts[tag]; !seen {
			order = append(order, tag)
		}
		counts[tag]++
	}

	// Deterministic order: the orchestrator first because it is the subject of
	// the page, then the other tags by name so two runs of the same traffic
	// render identically.
	rest := make([]string, 0, len(order))
	for _, tag := range order {
		if tag != cacheRootTag {
			rest = append(rest, tag)
		}
	}
	sort.Strings(rest)
	if counts[cacheRootTag] > 0 {
		order = append([]string{cacheRootTag}, rest...)
	} else {
		order = rest
	}

	parts := make([]string, 0, len(order))
	for _, tag := range order {
		parts = append(parts, tag+" "+strconv.Itoa(counts[tag]))
	}
	mix := strings.Join(parts, " | ")

	if len(order) == 1 && order[0] == cacheRootTag {
		return []string{
			mix + " - the only traffic on this endpoint",
			"  subagents answer a different endpoint, so this server's cache pool",
			"  keeps the orchestrator's prompt prefix to itself: nothing else",
			"  overwrites what the orchestrator is reusing",
		}
	}
	return []string{
		mix + " - same endpoint",
		"  every request counted above hit the same server, so children share its",
		"  cache pool with the orchestrator",
	}
}

// anyCacheNumbersReported is false only when EVERY sample has Eval 0 and Cached
// 0, which is exactly the "this server never told us" case documented on
// client.Sample. One reported number anywhere is enough to render the table:
// rows the server said nothing about then print dashes of their own.
func anyCacheNumbersReported(samples []client.Sample) bool {
	for _, s := range samples {
		if s.Eval != 0 || s.Cached != 0 {
			return true
		}
	}
	return false
}

// cacheRow is one orchestrator request kept as numbers, not as text: which
// columns exist (prefill only when some request reported a cost) and how wide
// they are has to be decided from the whole set, so formatting happens once,
// afterwards, in cacheTableLines.
type cacheRow struct {
	n      int // 1-based position among the orchestrator's requests, oldest first
	cached int
	eval   int
	// reported distinguishes a measured 0 from a server that stayed silent.
	reported bool
	// idle and others describe the gap since the PREVIOUS orchestrator request;
	// both are false on the first row, where there is no gap to measure.
	hasIdle bool
	idle    time.Duration
	others  int
	// prefillMS is timings.prompt_ms: what evaluating this prompt already cost.
	prefillMS float64
}

// cacheRowsFor keeps the orchestrator's own requests, oldest first, and for each
// one measures the two correlates that explain a cold row: how long the
// orchestrator was quiet (a cache expires) and how many other requests completed
// in the same window (another long context overwrote the prefix).
//
// The window is (previous, this] in completion time. Both bounds are request
// completions rather than starts, because that is the only instant the client
// records — and a child that finished inside the window certainly ran on the
// server in between.
func cacheRowsFor(samples []client.Sample) []cacheRow {
	rows := make([]cacheRow, 0, len(samples))
	var prev time.Time
	for _, s := range samples {
		if s.Tag != cacheRootTag {
			continue
		}

		r := cacheRow{
			n:         len(rows) + 1,
			cached:    s.Cached,
			eval:      s.Eval,
			reported:  s.Eval != 0 || s.Cached != 0,
			prefillMS: s.PrefillMS,
		}
		if len(rows) > 0 {
			r.hasIdle = true
			r.others = countOtherTraffic(samples, prev, s.TS)
			if !s.TS.IsZero() && !prev.IsZero() {
				if gap := s.TS.Sub(prev); gap > 0 {
					r.idle = gap
				}
			}
		}
		rows = append(rows, r)
		prev = s.TS
	}
	return rows
}

// countOtherTraffic counts the requests that are not the orchestrator's and
// completed after from, up to and including to. Zero timestamps cannot place a
// request in a window, so they are skipped rather than counted everywhere.
func countOtherTraffic(samples []client.Sample, from, to time.Time) int {
	if from.IsZero() || to.IsZero() {
		return 0
	}
	n := 0
	for _, s := range samples {
		if s.Tag == cacheRootTag {
			continue
		}
		if s.TS.IsZero() {
			continue
		}
		if s.TS.After(from) && !s.TS.After(to) {
			n++
		}
	}
	return n
}

// cacheTableLines lays the rows out as # reused evaluated reuse idle others
// [prefill] verdict, padded to one width per column.
//
// The prefill column is dropped when no request reported a cost: a column of
// dashes would advertise a measurement the server never made, and the page is
// already in the business of not inventing numbers.
func cacheTableLines(rows []cacheRow) []string {
	showPrefill := false
	for _, r := range rows {
		if r.prefillMS > 0 {
			showPrefill = true
			break
		}
	}

	headers := []string{"#", "reused", "evaluated", "reuse", "idle", "others"}
	if showPrefill {
		headers = append(headers, "prefill")
	}
	headers = append(headers, "verdict")

	cells := make([][]string, 0, len(rows))
	for _, r := range rows {
		row := []string{
			strconv.Itoa(r.n),
			cacheCountCell(r.cached, r.reported),
			cacheCountCell(r.eval, r.reported),
			cacheReuseCell(r),
			cacheIdleCell(r),
			cacheOthersCell(r),
		}
		if showPrefill {
			row = append(row, cachePrefillCell(r))
		}
		cells = append(cells, append(row, cacheVerdict(r)))
	}
	return padCacheColumns(headers, cells)
}

// cacheCountCell prints a token count, or the dash for a server that never
// reported one — a silent row must not read as "0 tokens reused".
func cacheCountCell(v int, reported bool) string {
	if !reported {
		return cacheDash
	}
	return strconv.Itoa(v)
}

// cacheReuseCell is the share of the prompt the server did not have to evaluate,
// truncated (a reuse that rounds up to 100% would claim a hit the server did not
// report). Dash means the server said nothing, which is not 0%.
func cacheReuseCell(r cacheRow) string {
	if !r.reported {
		return cacheDash
	}
	return strconv.Itoa(cacheReusePct(r.cached, r.eval)) + "%"
}

func cacheReusePct(cached, eval int) int {
	total := cached + eval
	if total <= 0 {
		return 0
	}
	return 100 * cached / total
}

// cacheIdleCell is the wait since the orchestrator's previous request — the
// first row has no previous, so it has no gap either.
func cacheIdleCell(r cacheRow) string {
	if !r.hasIdle {
		return cacheDash
	}
	return turnDuration(r.idle)
}

// cacheOthersCell is how many non-orchestrator requests completed inside that
// same gap. Like idle it needs a previous request to be measured against, so the
// first row prints the dash rather than a count of traffic that has no window.
func cacheOthersCell(r cacheRow) string {
	if !r.hasIdle {
		return cacheDash
	}
	return strconv.Itoa(r.others)
}

// cachePrefillCell names the cost of evaluating the prompt. The column only
// exists when some row reported one, so a 0 here means this particular request
// got its prompt for free — worth showing as the dash it is.
func cachePrefillCell(r cacheRow) string {
	if r.prefillMS <= 0 {
		return cacheDash
	}
	return fmtDuration(time.Duration(r.prefillMS * float64(time.Millisecond)))
}

// cacheVerdict is the one-word reading of a row. COLD is reserved for the case
// worth reacting to: almost nothing reused AND a prompt big enough that
// re-evaluating it cost real time. A small cold prompt is a shrug, and a row the
// server said nothing about gets no verdict at all.
func cacheVerdict(r cacheRow) string {
	if !r.reported {
		return cacheDash
	}
	reuse := cacheReusePct(r.cached, r.eval)
	switch {
	case reuse >= 50:
		return "warm"
	case reuse >= 5:
		return "thin"
	case reuse < 5 && r.eval > 1000:
		return "COLD"
	default:
		return cacheDash
	}
}

// padCacheColumns pads every row to one width per column and returns the header
// row followed by the data rows. A ragged right edge makes the verdict column
// read as though it belongs to whichever row happens to be longer.
func padCacheColumns(headers []string, rows [][]string) []string {
	widths := make([]int, len(headers))
	for i, h := range headers {
		widths[i] = lipgloss.Width(h)
	}
	for _, row := range rows {
		for i, cell := range row {
			if w := lipgloss.Width(cell); i < len(widths) && w > widths[i] {
				widths[i] = w
			}
		}
	}

	out := make([]string, 0, len(rows)+1)
	out = append(out, padCacheRow(headers, widths))
	for _, row := range rows {
		out = append(out, padCacheRow(row, widths))
	}
	return out
}

// padCacheRow right-aligns every column but the last: numbers share a right edge
// so 512 and 31000 compare at a glance, while the verdict stays a word read from
// its own left edge. Columns are separated by two spaces and no cell contains
// one, so a row still reads as words if the padding ever goes wrong.
func padCacheRow(cells []string, widths []int) string {
	var b strings.Builder
	for i, cell := range cells {
		if i > 0 {
			b.WriteString("  ")
		}
		if i == len(cells)-1 {
			b.WriteString(cell)
			continue
		}
		if pad := widths[i] - lipgloss.Width(cell); pad > 0 {
			b.WriteString(strings.Repeat(" ", pad))
		}
		b.WriteString(cell)
	}
	return b.String()
}

// cacheLegendLines is the page's prose half, written for the person reading it
// cold: what a COLD row costs, the two ordinary causes, which column tells them
// apart, and the two things they can actually do about it. It deliberately does
// not name internal types.
func cacheLegendLines() []string {
	return []string{
		"  reused and evaluated are the server's own numbers: tokens it took from",
		"  its KV cache, and tokens it had to work out again. reuse is the first as",
		"  a share of the prompt, truncated.",
		"  A dash means the server sent no number for that cell. It is NOT a zero,",
		"  and it is never a verdict.",
		"  COLD is the expensive row: the server re-evaluated nearly the whole",
		"  prompt, so that turn paid full price and waited through the prefill",
		"  before its first token. warm means most of the prompt came back from the",
		"  cache, thin means partly.",
		"  Two ordinary things cause a COLD row. The orchestrator was quiet long",
		"  enough for the cached prefix to expire - read that in the idle column.",
		"  Or another long context, usually a subagent, landed on this same server",
		"  and overwrote the prefix the orchestrator was reusing - read that in the",
		"  others column, which counts exactly those requests. A COLD row next to",
		"  others 0 is a timing problem; a COLD row next to others 3 or more is the",
		"  children.",
		"  Two levers follow: leave one inference slot free on this server so a",
		"  child cannot crowd out the orchestrator's prefix, or give subagents their",
		"  own endpoint, so their contexts never touch this cache at all.",
	}
}

// renderCacheView paints the report into the shared viewport, mirroring
// renderStatusView: a header rule, plain rows under one style, a footer hint.
// The sample lookup goes through the non-creating FindOrchestrator and the
// optional inferenceSampler interface, so a mock root or a torn-down tree
// renders the no-data line instead of panicking, and no keypress on this page
// can reach the pipeline.
//
// It returns the joined content rather than setting it, so the command wiring
// owns the viewport: the caller's job is SetContent(renderCacheView(m)).
func renderCacheView(m Model) string {
	var samples []client.Sample
	if m.Root != nil {
		if got, ok := inferenceSamplesFor(m.FindOrchestrator(m.Root.ID())); ok {
			samples = got
		}
	}

	// One style for the whole page, as on /status: every row is one styled run,
	// so a table row survives the terminal as a contiguous string. The report has
	// no second, advice-shaped half that needs its own dimmer style — the legend
	// is part of the report.
	rowStyle := lipgloss.NewStyle().
		Foreground(textColor).
		Background(appBgColor).
		PaddingLeft(2)

	lines := []string{viewHeaderStyle.Render("── Prompt cache · reuse per request ──────────────"), ""}
	for _, line := range cacheReportLines(samples) {
		lines = append(lines, rowStyle.Render(line))
	}
	lines = append(lines, "", viewFooterStyle.Render("pgup/pgdn scroll · esc / q back — this page never changes anything"))

	return strings.Join(lines, "\n")
}
