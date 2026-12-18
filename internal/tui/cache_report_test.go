package tui

import (
	"strconv"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"late/internal/client"
)

// The /cache report: prompt-cache reuse per orchestrator request, read straight
// off the numbers the server sent (timings.cache_n / prompt_n / prompt_ms). Two
// properties dominate everything below. Silence must stay silence — Eval 0 and
// Cached 0 means the server never reported, so a fabricated "0%" or "COLD" would
// accuse a healthy backend of the one fault this page looks for. And the page is
// for a person, so the verdicts and the legend have to say what they mean.

// cacheEpoch anchors every hand-built timeline in this file.
var cacheEpoch = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

// cacheSpec is one request on the endpoint: when it finished, who made it, and
// what the server said about its cache.
type cacheSpec struct {
	tag       string
	after     time.Duration // since cacheEpoch
	cached    int
	eval      int
	prefillMS float64
}

// cacheTimeline turns specs into samples in ascending Seq order, the way the
// client's ring returns them.
func cacheTimeline(specs ...cacheSpec) []client.Sample {
	out := make([]client.Sample, 0, len(specs))
	for i, s := range specs {
		out = append(out, client.Sample{
			Seq:       int64(i + 1),
			TS:        cacheEpoch.Add(s.after),
			Tag:       s.tag,
			Eval:      s.eval,
			Cached:    s.cached,
			PrefillMS: s.prefillMS,
		})
	}
	return out
}

// cacheLines is the page as one string, for substring assertions.
func cacheLines(samples []client.Sample) string {
	return strings.Join(cacheReportLines(samples), "\n")
}

// cacheDataRow returns the fields of the row whose first field is the request
// number n, so a test reads columns by number instead of by character offset.
func cacheDataRow(t *testing.T, lines []string, n int) []string {
	t.Helper()
	want := strconv.Itoa(n)
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) >= 4 && f[0] == want {
			return f
		}
	}
	t.Fatalf("no row %d in the cache report:\n%s", n, strings.Join(lines, "\n"))
	return nil
}

// cacheCol returns the cell of a named column in row n, taking the column index
// from the header row so the assertions survive a column being added or dropped.
func cacheCol(t *testing.T, lines []string, n int, col string) string {
	t.Helper()
	fields := cacheDataRow(t, lines, n)
	for _, l := range lines {
		h := strings.Fields(l)
		if len(h) == 0 || h[0] != "#" {
			continue
		}
		for i, name := range h {
			if name != col {
				continue
			}
			if i >= len(fields) {
				t.Fatalf("row %d has %d columns, no %s:\n%s", n, len(fields), col, strings.Join(lines, "\n"))
			}
			return fields[i]
		}
	}
	t.Fatalf("the cache report has no %s column:\n%s", col, strings.Join(lines, "\n"))
	return ""
}

// cacheTableAndLegend returns the header+data rows and the legend block, i.e.
// every line the renderer must keep inside the font-portable ASCII range.
func cacheTableAndLegend(lines []string) []string {
	var out []string
	inTable := false
	for _, l := range lines {
		f := strings.Fields(l)
		if !inTable && len(f) > 0 && f[0] == "#" {
			inTable = true
		}
		if inTable && len(f) > 0 {
			out = append(out, l)
		}
	}
	return out
}

// A report with no traffic prints one honest line and nothing else.
func TestCacheReportNoSamplesPrintsOneHonestLine(t *testing.T) {
	for name, samples := range map[string][]client.Sample{
		"nil":     nil,
		"empty":   {},
		"trimmed": {},
	} {
		lines := cacheReportLines(samples)
		if len(lines) != 1 {
			t.Errorf("%s: got %d lines, want exactly 1:\n%s", name, len(lines), strings.Join(lines, "\n"))
			continue
		}
		if want := "no request data yet — this report fills in as the session runs"; lines[0] != want {
			t.Errorf("%s: line = %q, want %q", name, lines[0], want)
		}
	}
}

// The case the page exists for: the orchestrator's request after a batch of
// children, reusing nothing. The row must say COLD and name the three children
// that ran in between. The next request, warm again, proves the verdict column
// is per row rather than per page.
func TestCacheReportMarksTheColdRowAfterSubagentTraffic(t *testing.T) {
	lines := cacheReportLines(cacheTimeline(
		cacheSpec{tag: "orchestrator", after: 0, cached: 20000, eval: 400},
		cacheSpec{tag: "subagent", after: 20 * time.Second},
		cacheSpec{tag: "subagent:coder", after: 40 * time.Second},
		cacheSpec{tag: "subagent", after: 60 * time.Second},
		cacheSpec{tag: "orchestrator", after: 80 * time.Second, cached: 0, eval: 31000},
		cacheSpec{tag: "orchestrator", after: 95 * time.Second, cached: 48000, eval: 200},
	))

	if got := cacheCol(t, lines, 2, "reused"); got != "0" {
		t.Errorf("row 2 reused = %q, want 0", got)
	}
	if got := cacheCol(t, lines, 2, "evaluated"); got != "31000" {
		t.Errorf("row 2 evaluated = %q, want 31000", got)
	}
	if got := cacheCol(t, lines, 2, "reuse"); got != "0%" {
		t.Errorf("row 2 reuse = %q, want 0%%", got)
	}
	if got := cacheCol(t, lines, 2, "others"); got != "3" {
		t.Errorf("row 2 others = %q, want the 3 children that completed in between", got)
	}
	if got := cacheCol(t, lines, 2, "verdict"); got != "COLD" {
		t.Errorf("row 2 verdict = %q, want COLD", got)
	}

	// Warm again: 48000/(48000+200) truncates to 99%, and 99% is warm.
	if got := cacheCol(t, lines, 3, "verdict"); got != "warm" {
		t.Errorf("row 3 verdict = %q, want warm", got)
	}
	if got := cacheCol(t, lines, 3, "reuse"); got != "99%" {
		t.Errorf("row 3 reuse = %q, want 99%%", got)
	}
	// Row 1 reuses 20000/20400 = 98%: warm too, so the page is not one badge.
	if got := cacheCol(t, lines, 1, "verdict"); got != "warm" {
		t.Errorf("row 1 verdict = %q, want warm", got)
	}

	// The traffic mix, counted per tag, and the shared-pool clause it implies.
	for _, want := range []string{"orchestrator 3", "subagent 2", "subagent:coder 1", "same endpoint",
		"share its", "cache pool with the orchestrator"} {
		if !strings.Contains(cacheLines(cacheTimeline(
			cacheSpec{tag: "orchestrator", after: 0, cached: 200, eval: 20000},
			cacheSpec{tag: "subagent", after: 20 * time.Second},
			cacheSpec{tag: "subagent:coder", after: 40 * time.Second},
			cacheSpec{tag: "subagent", after: 60 * time.Second},
			cacheSpec{tag: "orchestrator", after: 80 * time.Second, cached: 0, eval: 31000},
			cacheSpec{tag: "orchestrator", after: 95 * time.Second, cached: 48000, eval: 200},
		)), want) {
			t.Errorf("report lost %q", want)
		}
	}

	// The legend explains COLD, both causes, the others column, and the levers.
	page := cacheLines(cacheTimeline(
		cacheSpec{tag: "orchestrator", after: 0, cached: 200, eval: 20000},
		cacheSpec{tag: "subagent", after: 30 * time.Second},
		cacheSpec{tag: "orchestrator", after: 60 * time.Second, cached: 0, eval: 31000, prefillMS: 14000},
	))
	for _, want := range []string{
		"re-evaluated nearly the whole", // what COLD costs
		"paid full price",               // and what it costs the user
		"quiet long",                    // cause 1: the gap
		"overwrote the prefix",          // cause 2: another long context
		"others column",                 // which column points at cause 2
		"leave one inference slot free", // lever 1
		"own endpoint",                  // lever 2
	} {
		if !strings.Contains(page, want) {
			t.Errorf("legend lost %q, got:\n%s", want, page)
		}
	}
}

// A server that never reports cache numbers must not be rendered as a server
// with no reuse. No percent, no COLD, no token columns — the page says it cannot
// measure, and stops.
func TestCacheReportNeverInventsNumbersForASilentServer(t *testing.T) {
	lines := cacheReportLines(cacheTimeline(
		cacheSpec{tag: "orchestrator", after: 0},
		cacheSpec{tag: "subagent", after: 5 * time.Second},
		cacheSpec{tag: "orchestrator", after: 10 * time.Second},
	))
	page := strings.Join(lines, "\n")

	if want := "this server reports no cache numbers; reuse cannot be measured (llama.cpp does)"; !strings.Contains(page, want) {
		t.Errorf("silent server page missing %q, got:\n%s", want, page)
	}
	for _, banned := range []string{"COLD", "cold", "0%", "warm", "thin", "reused"} {
		if strings.Contains(page, banned) {
			t.Errorf("silent server page prints %q, which it has no evidence for:\n%s", banned, page)
		}
	}
	// The header is still true: the traffic mix is counted from request labels,
	// not from timings.
	if !strings.Contains(page, "orchestrator 2") || !strings.Contains(page, "subagent 1") {
		t.Errorf("silent server page lost the traffic mix:\n%s", page)
	}
}

// Root-only samples are the good outcome, and the page has to read that way: the
// children are on another endpoint, so nothing here competes for the prefix.
func TestCacheReportRootOnlySaysChildrenAreOnAnotherEndpoint(t *testing.T) {
	page := cacheLines(cacheTimeline(
		cacheSpec{tag: "orchestrator", after: 0, cached: 12000, eval: 300},
		cacheSpec{tag: "orchestrator", after: 30 * time.Second, cached: 12300, eval: 250},
	))

	for _, want := range []string{"different endpoint", "cache pool", "keeps the orchestrator's prompt prefix to itself"} {
		if !strings.Contains(page, want) {
			t.Errorf("root-only report missing %q, got:\n%s", want, page)
		}
	}
	// Never worded as absent data, and never as a shared endpoint.
	for _, banned := range []string{"same endpoint", "missing", "unknown", "no data", "unavailable"} {
		if strings.Contains(page, banned) {
			t.Errorf("root-only report words the good case as %q:\n%s", banned, page)
		}
	}
}

// idle and others are the two correlates, so their arithmetic is pinned against
// a hand-built timeline rather than to "a number appeared".
func TestCacheReportComputesIdleAndOthersPerGap(t *testing.T) {
	lines := cacheReportLines(cacheTimeline(
		cacheSpec{tag: "orchestrator", after: 0, cached: 1000, eval: 100},
		cacheSpec{tag: "subagent", after: 30 * time.Second},
		cacheSpec{tag: "subagent:coder", after: 35 * time.Second},
		cacheSpec{tag: "orchestrator", after: 90 * time.Second, cached: 900, eval: 200},
		cacheSpec{tag: "subagent", after: 120 * time.Second},
		cacheSpec{tag: "orchestrator", after: 90*time.Second + 150*time.Second, cached: 0, eval: 5000},
	))

	// Row 1 has no previous request, so it has neither a gap nor a window.
	if got := cacheCol(t, lines, 1, "idle"); got != "-" {
		t.Errorf("row 1 idle = %q, want - (no previous request)", got)
	}
	if got := cacheCol(t, lines, 1, "others"); got != "-" {
		t.Errorf("row 1 others = %q, want - (no window to count)", got)
	}

	// 0 -> 90s is the gap; the 30s and 35s children fall inside it.
	if got := cacheCol(t, lines, 2, "idle"); got != turnDuration(90*time.Second) {
		t.Errorf("row 2 idle = %q, want %q", got, turnDuration(90*time.Second))
	}
	if got := cacheCol(t, lines, 2, "others"); got != "2" {
		t.Errorf("row 2 others = %q, want 2", got)
	}

	// 90s -> 240s is 2m30s, with exactly the 120s child inside it: neither the
	// earlier children nor the orchestrator's own requests count.
	if got := cacheCol(t, lines, 3, "idle"); got != turnDuration(150*time.Second) {
		t.Errorf("row 3 idle = %q, want %q", got, turnDuration(150*time.Second))
	}
	if got := cacheCol(t, lines, 3, "others"); got != "1" {
		t.Errorf("row 3 others = %q, want 1", got)
	}
	// 5000 tokens re-evaluated with nothing reused, over a 2m30s gap: cold, and
	// with one child in the window the page points at both candidates.
	if got := cacheCol(t, lines, 3, "verdict"); got != "COLD" {
		t.Errorf("row 3 verdict = %q, want COLD", got)
	}
}

// The verdict bands, at their edges.
func TestCacheReportVerdictBands(t *testing.T) {
	cases := []struct {
		cached, eval int
		want         string
	}{
		{10000, 0, "warm"},
		{500, 500, "warm"}, // exactly 50% is warm
		{499, 501, "thin"}, // just under it is thin
		{50, 950, "thin"},  // exactly 5% is thin
		{40, 900, "-"},     // cold-ish but the prompt is small: no verdict
		{0, 1001, "COLD"},  // under 5% and over 1000 tokens evaluated
		{40, 960, "-"},     // 4% but only 960 tokens evaluated
		{0, 0, "-"},        // silence is not a verdict
	}
	for _, c := range cases {
		r := cacheRow{n: 1, cached: c.cached, eval: c.eval, reported: c.cached != 0 || c.eval != 0}
		if got := cacheVerdict(r); got != c.want {
			t.Errorf("cached=%d eval=%d verdict = %q, want %q", c.cached, c.eval, got, c.want)
		}
	}
}

// cacheHasCol reports whether the table's header row carries a column, which is
// how a test checks that an unmeasured column is absent — the legend legitimately
// uses the same words in prose.
func cacheHasCol(lines []string, col string) bool {
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) == 0 || f[0] != "#" {
			continue
		}
		for _, name := range f {
			if name == col {
				return true
			}
		}
		return false
	}
	return false
}

// A server that reports token counts but no prompt_ms gets no prefill column at
// all; one number anywhere brings it back.
func TestCacheReportPrefillColumnAppearsOnlyWhenMeasured(t *testing.T) {
	quiet := cacheReportLines(cacheTimeline(
		cacheSpec{tag: "orchestrator", after: 0, cached: 1000, eval: 100},
	))
	if cacheHasCol(quiet, "prefill") {
		t.Errorf("prefill column printed with no prompt_ms reported:\n%s", strings.Join(quiet, "\n"))
	}

	costly := cacheReportLines(cacheTimeline(
		cacheSpec{tag: "orchestrator", after: 0, cached: 1000, eval: 100},
		cacheSpec{tag: "orchestrator", after: time.Minute, cached: 0, eval: 31000, prefillMS: 14000},
	))
	if !cacheHasCol(costly, "prefill") {
		t.Fatalf("prefill column missing once a cost was reported:\n%s", strings.Join(costly, "\n"))
	}
	if got := cacheCol(t, costly, 2, "prefill"); got != "14s" {
		t.Errorf("row 2 prefill = %q, want 14s", got)
	}
	// The request that reported no cost prints a dash, not a 0ms.
	if got := cacheCol(t, costly, 1, "prefill"); got != "-" {
		t.Errorf("row 1 prefill = %q, want - (nothing reported)", got)
	}
}

// Font portability, the reason the table and legend use ASCII hyphens: a glyph a
// font draws two cells wide makes the row wider than the terminal thinks it is,
// and it wraps.
func TestCacheReportTableAndLegendArePrintableASCII(t *testing.T) {
	fixtures := map[string][]client.Sample{
		"warm and cold, with prefill": cacheTimeline(
			cacheSpec{tag: "orchestrator", after: 0, cached: 48000, eval: 200, prefillMS: 38.5},
			cacheSpec{tag: "subagent", after: 30 * time.Second},
			cacheSpec{tag: "subagent:coder", after: 45 * time.Second},
			cacheSpec{tag: "orchestrator", after: 90 * time.Second, cached: 0, eval: 31000, prefillMS: 14000},
		),
		"root only": cacheTimeline(
			cacheSpec{tag: "orchestrator", after: 0, cached: 12000, eval: 300, prefillMS: 12},
		),
		"unlabelled traffic": cacheTimeline(
			cacheSpec{tag: "", after: 5 * time.Second},
			cacheSpec{tag: "orchestrator", after: 10 * time.Second, cached: 600, eval: 400},
		),
	}
	for name, samples := range fixtures {
		rows := cacheTableAndLegend(cacheReportLines(samples))
		if len(rows) == 0 {
			t.Errorf("%s: no table rows to check", name)
			continue
		}
		for _, row := range rows {
			assertPrintableASCII(t, name+" row", row)
		}
	}
}

// The whole page (header line included) stays inside the width the /status page
// is held to, so a row cannot silently reflow inside the viewport.
func TestCacheReportLinesFitANarrowTerminal(t *testing.T) {
	const maxWidth = 78

	lines := cacheReportLines(cacheTimeline(
		cacheSpec{tag: "orchestrator", after: 0, cached: 48000, eval: 200, prefillMS: 38.5},
		cacheSpec{tag: "subagent", after: 30 * time.Second},
		cacheSpec{tag: "subagent:reviewer", after: 45 * time.Second},
		cacheSpec{tag: "orchestrator", after: 2 * time.Minute, cached: 0, eval: 131000, prefillMS: 64200},
	))
	for _, line := range lines {
		if w := lipgloss.Width(line); w > maxWidth {
			t.Errorf("cache report line is %d columns wide, over the %d limit: %q", w, maxWidth, line)
		}
	}
}

// inferenceSamplesFor is the optional-interface seam: absence is a normal
// answer, and it must come back as (nil, false) rather than a panic or a
// plausible-looking empty report.
func TestCacheInferenceSamplesForIsOptional(t *testing.T) {
	if got, ok := inferenceSamplesFor(nil); ok || got != nil {
		t.Errorf("inferenceSamplesFor(nil) = %v/%v, want nil/false", got, ok)
	}

	// mockOrchestrator implements common.Orchestrator and nothing else, which is
	// exactly the shape a test double (or a future wrapper) has.
	if got, ok := inferenceSamplesFor(&mockOrchestrator{}); ok || got != nil {
		t.Errorf("inferenceSamplesFor(mockOrchestrator) = %v/%v, want nil/false", got, ok)
	}

	want := cacheTimeline(cacheSpec{tag: "orchestrator", after: 0, cached: 10, eval: 2})
	orch := &samplingOrchestrator{mockOrchestrator: &mockOrchestrator{}, samples: want}
	got, ok := inferenceSamplesFor(orch)
	if !ok {
		t.Fatal("inferenceSamplesFor did not see InferenceSamples")
	}
	if len(got) != 1 || got[0].Cached != 10 {
		t.Errorf("inferenceSamplesFor = %+v, want the sampler's own samples", got)
	}
}

// The renderer resolves the root through the non-creating FindOrchestrator, so a
// model whose root cannot answer renders the no-data line, and one that can
// renders the table.
func TestRenderCacheViewResolvesTheRootsSamples(t *testing.T) {
	plainModel := NewModel(&mockOrchestrator{}, nil, nil)
	plain := ansi.Strip(renderCacheView(plainModel))
	if want := "no request data yet"; !strings.Contains(plain, want) {
		t.Errorf("a root with no sampler should render %q, got:\n%s", want, plain)
	}

	samples := cacheTimeline(
		cacheSpec{tag: "orchestrator", after: 0, cached: 20000, eval: 400, prefillMS: 30},
		cacheSpec{tag: "subagent", after: 20 * time.Second},
		cacheSpec{tag: "subagent", after: 25 * time.Second},
		cacheSpec{tag: "orchestrator", after: 40 * time.Second, cached: 0, eval: 31000, prefillMS: 14000},
	)
	root := &samplingOrchestrator{
		mockOrchestrator: &mockOrchestrator{},
		samples:          samples,
	}
	rendered := ansi.Strip(renderCacheView(NewModel(root, nil, nil)))

	for _, want := range []string{"reused", "evaluated", "verdict", "COLD", "others", "14s"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("rendered report missing %q, got:\n%s", want, rendered)
		}
	}
	if strings.Contains(rendered, "no request data yet") {
		t.Errorf("the sampler's data was dropped, got:\n%s", rendered)
	}
}

// Rows come out oldest first whatever order the ring handed over, and the
// renderer never sorts the caller's slice.
func TestCacheReportSortsWithoutMutatingTheInput(t *testing.T) {
	samples := cacheTimeline(
		cacheSpec{tag: "orchestrator", after: 0, cached: 9000, eval: 100},
		cacheSpec{tag: "subagent", after: 10 * time.Second},
		cacheSpec{tag: "orchestrator", after: 20 * time.Second, cached: 0, eval: 5000},
	)
	shuffled := []client.Sample{samples[2], samples[0], samples[1]}

	lines := cacheReportLines(shuffled)
	if got := cacheCol(t, lines, 1, "reused"); got != "9000" {
		t.Errorf("row 1 reused = %q, want the OLDEST request first", got)
	}
	if got := cacheCol(t, lines, 2, "verdict"); got != "COLD" {
		t.Errorf("row 2 verdict = %q, want COLD", got)
	}
	if shuffled[0].Seq != 3 || shuffled[2].Seq != 2 {
		t.Errorf("the renderer reordered the caller's slice: %+v", shuffled)
	}
}

// samplingOrchestrator is a mock root that does expose request samples, i.e. the
// shape BaseOrchestrator has.
type samplingOrchestrator struct {
	*mockOrchestrator
	samples []client.Sample
}

func (s *samplingOrchestrator) InferenceSamples() []client.Sample { return s.samples }

// cacheDispatchModel is a model whose root has request data, so the page that
// opens has rows to show rather than the no-data line — which is what makes
// "the report reached the viewport" a real assertion.
func cacheDispatchModel() Model {
	m := NewModel(&samplingOrchestrator{
		mockOrchestrator: &mockOrchestrator{},
		samples: cacheTimeline(
			cacheSpec{tag: "orchestrator", after: 0, cached: 20000, eval: 400, prefillMS: 30},
			cacheSpec{tag: "subagent", after: 20 * time.Second},
			cacheSpec{tag: "subagent", after: 25 * time.Second},
			cacheSpec{tag: "orchestrator", after: 40 * time.Second, cached: 0, eval: 31000, prefillMS: 14000},
		),
	}, nil, nil)
	m.SetSize(120, 40)
	return m
}

// TestCacheCommandOpensViewAndDismisses covers the /cache dispatch arm, the
// measured report reaching the viewport, and the two properties that matter for
// a full-screen read-only page: no keystroke submits a prompt or mutates the
// conversation, and normal typing works again after the dismissal.
//
// The arm is load-bearing rather than cosmetic: an unrecognised slash command
// falls through to submitMessage, so without it "/cache" would be a message to
// the model. That is asserted here by the history length, and the command
// table's ordering is plugin_test.go's assertion, not this one's.
func TestCacheCommandOpensViewAndDismisses(t *testing.T) {
	m := cacheDispatchModel()

	// Autocomplete open the way typing "/ca" leaves it, so the reset the arm
	// performs is checked against a real dropdown rather than against a field
	// that was already empty. Enter accepts the highlighted command and submits
	// it, which is exactly the path a user takes.
	m.ShowAutocomplete = true
	m.AutocompleteKind = autocompleteCommand
	m.AutocompleteItems = []CommandDef{{Name: "/cache", Description: "Show prompt-cache reuse per request"}}
	m.AutocompleteIndex = 0

	historyBefore := len(m.Focused.History())

	m.Input.SetValue("/cache")
	m = pressEnter(t, m)

	if m.Mode != ViewCache {
		t.Fatalf("Mode after /cache = %v, want ViewCache", m.Mode)
	}
	if m.Input.Value() != "" {
		t.Errorf("input = %q after /cache, want it cleared", m.Input.Value())
	}
	if m.ShowAutocomplete {
		t.Error("autocomplete still open after /cache")
	}
	if m.AutocompleteItems != nil {
		t.Errorf("autocomplete items left behind after /cache: %v", m.AutocompleteItems)
	}
	if m.AutocompleteIndex != 0 {
		t.Errorf("AutocompleteIndex = %d after /cache, want 0", m.AutocompleteIndex)
	}
	if len(m.Focused.History()) != historyBefore {
		t.Errorf("/cache was submitted to the model: %d messages, was %d",
			len(m.Focused.History()), historyBefore)
	}

	rendered := ansi.Strip(m.Viewport.GetContent())
	for _, want := range []string{"Prompt cache", "reused", "evaluated", "verdict", "COLD", "others"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("cache view missing %q, got:\n%s", want, rendered)
		}
	}
	if strings.Contains(rendered, "no request data yet") {
		t.Errorf("the page rendered no-data although the root has samples:\n%s", rendered)
	}

	// A key that is not a dismissal changes nothing. The mode is in the
	// forwardToInput=false list, so the character must not reach the textarea
	// either — a "y" typed into the report is a "y" that leaves with the next
	// enter.
	updated, cmd := m.Update(tea.KeyPressMsg{Code: 'y', Text: "y"})
	m2, ok := updated.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want tui.Model", updated)
	}
	if m2.Mode != ViewCache {
		t.Errorf("typing y closed the view: Mode = %v", m2.Mode)
	}
	if cmd != nil {
		t.Error("typing into the cache view returned a command; it must consume the key")
	}
	if m2.Input.Value() != "" {
		t.Errorf("input = %q while the view was open, want it untouched", m2.Input.Value())
	}
	if len(m2.Focused.History()) != historyBefore {
		t.Errorf("the cache view mutated the conversation: %d messages, want %d",
			len(m2.Focused.History()), historyBefore)
	}
	// The page is painted once, on open: updateViewport has no ViewCache branch,
	// so a swallowed keystroke must leave the measured rows on screen rather
	// than repaint the transcript over them.
	if still := ansi.Strip(m2.Viewport.GetContent()); !strings.Contains(still, "verdict") {
		t.Errorf("a keystroke in the cache view repainted the page, got:\n%s", still)
	}

	// esc closes it, and closes it as a dismissal: nothing is sent.
	updated, cmd = m2.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	m3, ok := updated.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want tui.Model", updated)
	}
	if m3.Mode != ViewChat {
		t.Fatalf("Mode after esc = %v, want ViewChat", m3.Mode)
	}
	if cmd != nil {
		t.Error("esc from the cache view returned a command; it must not quit")
	}
	if len(m3.Focused.History()) != historyBefore {
		t.Errorf("dismissing the cache view sent to the model: %d messages, want %d",
			len(m3.Focused.History()), historyBefore)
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

// TestCacheViewDismissesWithQ covers the other half of the dismissal pair. The
// /cache page shares /status's key block, and the footer it prints promises
// "esc / q back", so q has to leave the page rather than keep the user reading.
//
// It deliberately does NOT assert the input box: dismissing a report with q
// leaves the q itself in the prompt, because forwardToInput is decided after
// updateChat has already restored ViewChat, so the character is typed into the
// textarea. /status does exactly the same, which is the behaviour this page is
// specified to match — the important half, asserted here, is that the key does
// not submit anything and does not quit the app.
func TestCacheViewDismissesWithQ(t *testing.T) {
	m := cacheDispatchModel()
	m.Input.SetValue("/cache")
	m = pressEnter(t, m)
	if m.Mode != ViewCache {
		t.Fatalf("Mode after /cache = %v, want ViewCache", m.Mode)
	}

	historyBefore := len(m.Focused.History())
	updated, _ := m.Update(tea.KeyPressMsg{Code: 'q', Text: "q"})
	m2, ok := updated.(Model)
	if !ok {
		t.Fatalf("Update returned %T, want tui.Model", updated)
	}
	if m2.Mode != ViewChat {
		t.Errorf("Mode after q = %v, want ViewChat", m2.Mode)
	}
	if len(m2.Focused.History()) != historyBefore {
		t.Errorf("q sent to the model: %d messages, want %d",
			len(m2.Focused.History()), historyBefore)
	}
}
