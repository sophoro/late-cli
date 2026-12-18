package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"late/internal/client"
	"late/internal/common"
)

// Prompt-cache evidence in the perf chip. The server's own numbers decide it:
// timings.prompt_n is what it had to evaluate for this request and
// timings.cache_n what it reused from its KV cache, so
// reuse% = 100*cache_n/(cache_n+prompt_n). A backend that sends no timings at
// all must stay silent, not show a fabricated "reuse 0%".

// silentServer is what a non-llama backend puts on the wire: the zero Timings.
var silentServer = client.Timings{}

// warmCache: 48000 tokens reused, 200 evaluated.
var warmCache = client.Timings{CacheN: 48000, PromptN: 200, PromptMS: 38.5, PredictedPerSecond: 0}

// coldCache: nothing reused, 30000 tokens evaluated over 14s.
var coldCache = client.Timings{CacheN: 0, PromptN: 30000, PromptMS: 14000}

// finishedCallWith drives one completed call: first token 1s in, last token at
// 3s, 101 completion tokens. Without server timings that is an average of
// 50.0 t/s, so the chip's pre-existing part is the same in every case below and
// only the cache segment can change the output.
func finishedCallWith(t client.Timings) *perfState { return callFinishedAt(t0, t) }

func callFinishedAt(begin time.Time, t client.Timings) *perfState {
	var p perfState
	p.begin(begin)
	p.observe(common.ContentEvent{Content: "a", Timings: t}, begin.Add(time.Second))
	p.observe(common.ContentEvent{Content: "ab", Timings: t}, begin.Add(2*time.Second))
	p.observe(common.ContentEvent{Content: "ab", Completed: true, Timings: t,
		Usage: client.Usage{PromptTokens: 30200, CompletionTokens: 101}}, begin.Add(3*time.Second))
	return &p
}

// lastSegment returns the cache segment of a rendered chip, i.e. whatever came
// after the final " · " separator ("" when the chip has only one segment).
func lastSegment(t *testing.T, chip string) string {
	t.Helper()
	i := strings.LastIndex(chip, " · ")
	if i < 0 {
		return ""
	}
	return chip[i+len(" · "):]
}

func assertPrintableASCII(t *testing.T, what, s string) {
	t.Helper()
	for _, r := range s {
		if r < 0x20 || r > 0x7e {
			t.Errorf("%s = %q: rune %U is outside printable ASCII (0x20-0x7e)", what, s, r)
		}
	}
}

// (a) A server that reports no timings must leave the chip byte-identical.
func TestPerfCacheChipWithoutTimingsIsByteIdenticalToBefore(t *testing.T) {
	golden := "100 t/s · ttft 1.0s" // the chip as it rendered before cache support

	got := chipText(finishedCallWith(silentServer), t0.Add(4*time.Second))
	if got != golden {
		t.Errorf("chip with a silent server = %q, want the pre-change output %q", got, golden)
	}
	if strings.Contains(got, "reuse") || strings.Contains(got, "re-prefill") {
		t.Errorf("chip = %q, a silent server must not add a cache segment", got)
	}
}

// (d) Edge case 1: "not reported" must never render as 0%. The chip for a
// request whose timings are all zero is the chip for a request with no timings
// at all, whatever prompt_ms says.
func TestPerfCacheChipSilentServerIsNeverZeroPercent(t *testing.T) {
	baseline := chipText(finishedCallWith(silentServer), t0.Add(4*time.Second))

	for _, ti := range []client.Timings{
		{},
		{PromptMS: 9000}, // a cost, but no token counts
		{PredictedPerSecond: 100, PromptMS: 9000},      // speed only
		{PromptN: 0, CacheN: 0, PromptPerSecond: 2100}, // rates only
	} {
		p := finishedCallWith(ti)
		if p.cachedN != 0 || p.evalN != 0 {
			t.Errorf("cachedN/evalN = %d/%d, want 0/0 from %v", p.cachedN, p.evalN, ti)
		}
		got := chipText(p, t0.Add(4*time.Second))
		if got != baseline {
			t.Errorf("chip with timings %+v = %q, want the silent-server chip %q", ti, got, baseline)
		}
		if strings.Contains(got, "0%") {
			t.Errorf("chip with timings %+v = %q, must not claim a measured 0%%", ti, got)
		}
	}

	if lead, val := reuseParts(0, 0, 14000); lead != "" || val != "" {
		t.Errorf("reuseParts(0,0,14000) = %q%q, want nothing at all", lead, val)
	}
}

// (b) A warm cache shows the reuse figure. 48000/(48000+200) truncates to 99%.
func TestPerfCacheChipWarmCacheShowsHighReuse(t *testing.T) {
	p := finishedCallWith(warmCache)
	if p.cachedN != 48000 || p.evalN != 200 {
		t.Errorf("cachedN/evalN = %d/%d, want 48000/200", p.cachedN, p.evalN)
	}

	chip := chipText(p, t0.Add(4*time.Second))
	if want := "100 t/s · ttft 1.0s · reuse 99%"; chip != want {
		t.Errorf("chip = %q, want %q", chip, want)
	}
	if !strings.Contains(chip, "reuse ") {
		t.Fatalf("chip = %q, want a reuse segment", chip)
	}
	if seg := lastSegment(t, chip); seg != "reuse 99%" {
		t.Errorf("last segment = %q, want reuse 99%%", seg)
	}
	// A high figure, and the pre-existing segments are untouched.
	if !strings.HasPrefix(chip, "100 t/s · ttft 1.0s") {
		t.Errorf("chip = %q, want the existing speed and ttft segments first", chip)
	}
}

// A reuse figure so low that the prompt had to be evaluated again is the
// expensive case, so it is the loud one: the cost replaces the percent.
func TestPerfCacheChipColdCacheShowsPrefillCost(t *testing.T) {
	p := finishedCallWith(coldCache)
	if p.prefillMS != 14000 {
		t.Errorf("prefillMS = %v, want 14000", p.prefillMS)
	}

	chip := chipText(p, t0.Add(4*time.Second))
	if want := "100 t/s · ttft 1.0s · re-prefill 14s"; chip != want {
		t.Errorf("chip = %q, want %q", chip, want)
	}
	if strings.Contains(chip, "reuse ") {
		t.Errorf("chip = %q, a cold large prompt shows the cost, not a bare percent", chip)
	}
	seg := lastSegment(t, chip)
	assertPrintableASCII(t, "re-prefill segment", seg)
	if !strings.HasPrefix(seg, "re-prefill ") {
		t.Errorf("segment = %q, want the re-prefill form", seg)
	}
	if d := strings.TrimPrefix(seg, "re-prefill "); d != "14s" {
		t.Errorf("cost = %q, want about 14s", d)
	}
}

// A cold prompt too small to be worth shouting about, and a server that reports
// tokens but no prompt_ms, keep the plain percent.
func TestPerfCacheChipSmallColdPromptKeepsPercent(t *testing.T) {
	cases := []struct {
		name           string
		ti             client.Timings
		wantLast       string
		zeroIsMeasured bool
	}{
		{"partial", client.Timings{CacheN: 100, PromptN: 500, PromptMS: 90}, "reuse 16%", false},
		{"tiny and cold", client.Timings{CacheN: 0, PromptN: 900, PromptMS: 400}, "reuse 0%", true},
		{"no cost reported", client.Timings{CacheN: 0, PromptN: 30000}, "reuse 0%", true},
	}
	for _, c := range cases {
		chip := chipText(finishedCallWith(c.ti), t0.Add(4*time.Second))
		seg := lastSegment(t, chip)
		if seg != c.wantLast {
			t.Errorf("%s: chip = %q, want the segment %q", c.name, chip, c.wantLast)
		}
		assertPrintableASCII(t, c.name+" segment", seg)
		if c.zeroIsMeasured {
			// The server did report token counts, so 0% is a measurement, not
			// silence. Only cache_n+prompt_n == 0 means "not reported".
			if c.ti.CacheN+c.ti.PromptN == 0 {
				t.Errorf("%s: fixture is silent, cannot expect a percent", c.name)
			}
		}
	}
}

// (e) The new text is printable ASCII: no separator glyph, no ellipsis, no
// emoji. The chip's own " · " is pre-existing and stays.
func TestPerfCacheChipNewTextIsPrintableASCII(t *testing.T) {
	fixtures := map[string]client.Timings{
		"warm":    warmCache,
		"cold":    coldCache,
		"partial": {CacheN: 100, PromptN: 500, PromptMS: 90},
		"full":    {CacheN: 30200, PromptN: 0, PromptMS: 0},
	}
	for name, ti := range fixtures {
		lead, val := reuseParts(ti.CacheN, ti.PromptN, ti.PromptMS)
		if lead == "" {
			t.Errorf("%s: expected a segment", name)
			continue
		}
		assertPrintableASCII(t, name+" lead", lead)
		assertPrintableASCII(t, name+" value", val)

		chip := chipText(finishedCallWith(ti), t0.Add(4*time.Second))
		assertPrintableASCII(t, name+" segment", lastSegment(t, chip))
		if strings.Count(chip, " · ") != 2 {
			t.Errorf("%s: chip = %q, want exactly the two existing separators", name, chip)
		}
	}
}

// The segment belongs to a finished call only, and goes stale with the rest of
// the chip.
func TestPerfCacheChipWaitsForTheCallAndGoesStale(t *testing.T) {
	var p perfState
	p.begin(t0)
	p.observe(common.ContentEvent{Content: "a", Timings: coldCache}, t0.Add(time.Second))
	if got := chipText(&p, t0.Add(2*time.Second)); got != "ttft 1.0s" {
		t.Errorf("mid-call chip = %q, want only the existing ttft segment", got)
	}
	p.observe(common.ContentEvent{Content: "a", Completed: true, Timings: coldCache}, t0.Add(2*time.Second))
	if got := chipText(&p, t0.Add(3*time.Second)); !strings.Contains(got, "re-prefill 14s") {
		t.Errorf("finished chip = %q, want the cache segment", got)
	}
	if got := chipText(&p, t0.Add(10*time.Minute)); got != "" {
		t.Errorf("stale chip = %q, want nothing", got)
	}
}

// The whole status bar keeps its shape with the widest cache segment at the
// narrowest width that still shows the chip.
func TestPerfCacheChipFitsTheStatusBar(t *testing.T) {
	for _, w := range []int{perfMinWidth, 120} {
		m := newStatusBarModel(t, &mockOrchestrator{})
		m.SetSize(w, 30)
		s := m.GetAgentState(m.Focused.ID())
		now := time.Now()
		s.Perf = *callFinishedAt(now.Add(-3*time.Second), coldCache)

		bar := ansi.Strip(m.statusBarView())
		if !strings.Contains(bar, "re-prefill 14s") {
			t.Fatalf("width %d status bar = %q, want the cache segment", w, bar)
		}
		lead, val := reuseParts(coldCache.CacheN, coldCache.PromptN, coldCache.PromptMS)
		assertPrintableASCII(t, "cache segment in the bar", lead+val)
		for _, line := range strings.Split(bar, "\n") {
			if n := m.cellWidth().of(line); n > w {
				t.Errorf("width %d: status bar line is %d columns: %q", w, n, line)
			}
		}
	}
}
