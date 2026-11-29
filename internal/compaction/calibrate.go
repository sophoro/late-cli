package compaction

// Fit per-source keep thresholds to what the agent actually used (port of
// jevctx/calibrate.py).
//
// The gate score is a prior: "will a later step need this?". Whether a later
// step DID need it is observable afterwards — the agent expanded the pointer
// or a recall hit it. The shadow log carries both halves: admit decision
// lines (score, tokens, source, kind) and expand/hit outcome lines naming the
// ids that were used. This module turns those (score, used) pairs into keep
// thresholds: for each group of segments (a tool, or a tool and segment
// kind), the highest grid threshold that still elides no more than maxLoss
// of the segments that turned out to be used.
//
// One threshold for everything is the wrong shape: the score separates used
// from unused one tool's output well and another's poorly. A group gets its
// own threshold only when it has at least minUsed used samples; otherwise it
// inherits its parent's (tool:read/code → tool:read → the global default),
// so a thin group never gets a threshold fitted to noise. The fitted values
// go straight into GateConfig.Thresholds / the compaction-thresholds config
// key (the default into compaction-threshold).

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
)

// DefaultGrid is the candidate threshold set, verbatim from the reference:
// 0.0 means "never elide"; the grid is dense near zero because role
// probabilities pile up there and useful change-site thresholds sat at
// 0.01-0.05.
var DefaultGrid = []float64{0.0, 0.01, 0.02, 0.03, 0.05, 0.075,
	0.10, 0.15, 0.20, 0.25, 0.30, 0.35, 0.40, 0.45, 0.50,
	0.55, 0.60, 0.65, 0.70, 0.75, 0.80}

// UsageSample is one observed decision: a segment from source/kind scored
// score over tokens, which the agent did (Used) or did not go on to need.
type UsageSample struct {
	Source string  `json:"source"`
	Kind   string  `json:"kind,omitempty"`
	Score  float64 `json:"score"`
	Tokens int     `json:"tokens"`
	Used   bool    `json:"used"`
}

// Groups returns the sample's groups, most to least specific — matching
// ResolveCompactionThresholds' key vocabulary ("tool:read/code", "tool:read",
// "*").
func (s UsageSample) Groups() [3]string {
	return [3]string{s.Source + "/" + s.Kind, s.Source, "*"}
}

// CurvePoint is one threshold's effect on one group of samples.
type CurvePoint struct {
	Threshold    float64
	ElidedTokens int
	TotalTokens  int
	UsedElided   int
	UsedTotal    int
}

// ElidedShare is the token share elided at this threshold.
func (p CurvePoint) ElidedShare() float64 {
	if p.TotalTokens == 0 {
		return 0
	}
	return float64(p.ElidedTokens) / float64(p.TotalTokens)
}

// Loss is the share of used SEGMENTS this threshold would have elided — the
// quantity the loss budget caps.
func (p CurvePoint) Loss() float64 {
	if p.UsedTotal == 0 {
		return 0
	}
	return float64(p.UsedElided) / float64(p.UsedTotal)
}

// Curve computes tokens elided and used segments lost at each grid
// threshold.
func Curve(samples []UsageSample, grid []float64) []CurvePoint {
	if grid == nil {
		grid = DefaultGrid
	}
	total := 0
	usedTotal := 0
	for _, s := range samples {
		total += s.Tokens
		if s.Used {
			usedTotal++
		}
	}
	points := make([]CurvePoint, 0, len(grid))
	for _, t := range grid {
		p := CurvePoint{Threshold: t, TotalTokens: total, UsedTotal: usedTotal}
		for _, s := range samples {
			if s.Score < t {
				p.ElidedTokens += s.Tokens
				if s.Used {
					p.UsedElided++
				}
			}
		}
		points = append(points, p)
	}
	return points
}

// bestThreshold is the highest grid threshold whose loss stays within
// budget — or 0.0 ("never elide") when none does.
func bestThreshold(points []CurvePoint, maxLoss float64) float64 {
	best := math.NaN()
	for _, p := range points {
		if p.Loss() <= maxLoss && (math.IsNaN(best) || p.Threshold > best) {
			best = p.Threshold
		}
	}
	if math.IsNaN(best) {
		return 0.0
	}
	return best
}

// FitThresholds returns the global default and the per-group overrides —
// exactly the pair compaction-threshold / compaction-thresholds consume.
// An override is written only where it differs from what the group would
// inherit, so the mapping stays short and every entry is a real finding.
func FitThresholds(samples []UsageSample, maxLoss float64, minUsed int, grid []float64) (float64, map[string]float64, error) {
	if maxLoss < 0 || maxLoss > 1 {
		return 0, nil, fmt.Errorf("compaction: max_loss must be between 0 and 1, got %v", maxLoss)
	}
	if grid == nil {
		grid = DefaultGrid
	}
	byGroup := map[string][]UsageSample{}
	for _, s := range samples {
		for _, g := range s.Groups() {
			byGroup[g] = append(byGroup[g], s)
		}
	}
	if len(byGroup) == 0 {
		return 0, nil, fmt.Errorf("compaction: no samples")
	}
	fitted := func(group string) (float64, bool) {
		members := byGroup[group]
		used := 0
		for _, s := range members {
			if s.Used {
				used++
			}
		}
		if used < minUsed {
			return 0, false
		}
		return bestThreshold(Curve(members, grid), maxLoss), true
	}
	def, ok := fitted("*")
	if !ok {
		return 0, nil, fmt.Errorf("compaction: fewer than %d used samples overall", minUsed)
	}
	overrides := map[string]float64{}
	sources := []string{}
	for g := range byGroup {
		if !strings.Contains(g, "/") && g != "*" {
			sources = append(sources, g)
		}
	}
	sort.Strings(sources)
	for _, source := range sources {
		own, okOwn := fitted(source)
		sourceThreshold := def
		if okOwn {
			sourceThreshold = own
			if own != def {
				overrides[source] = own
			}
		}
		var fineGroups []string
		for g := range byGroup {
			if strings.HasPrefix(g, source+"/") {
				fineGroups = append(fineGroups, g)
			}
		}
		sort.Strings(fineGroups)
		for _, group := range fineGroups {
			fine, okFine := fitted(group)
			if okFine && fine != sourceThreshold {
				overrides[group] = fine
			}
		}
	}
	return def, overrides, nil
}

// LoadUsageSamples reads a samples.jsonl file ({"source","kind","score",
// "tokens","used"} per line) — the reference's offline input format, so a
// replay harness outside this binary can feed the fitter.
func LoadUsageSamples(path string) ([]UsageSample, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var samples []UsageSample
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	line := 0
	for sc.Scan() {
		line++
		text := strings.TrimSpace(sc.Text())
		if text == "" {
			continue
		}
		var row struct {
			Source *string  `json:"source"`
			Kind   string   `json:"kind"`
			Score  *float64 `json:"score"`
			Tokens *int     `json:"tokens"`
			Used   *bool    `json:"used"`
		}
		if err := json.Unmarshal([]byte(text), &row); err != nil {
			return nil, fmt.Errorf("samples %s line %d: %w", path, line, err)
		}
		if row.Source == nil || row.Score == nil || row.Tokens == nil || row.Used == nil {
			return nil, fmt.Errorf("samples %s line %d: needs source, score, tokens and used", path, line)
		}
		samples = append(samples, UsageSample{Source: *row.Source, Kind: row.Kind, Score: *row.Score, Tokens: *row.Tokens, Used: *row.Used})
	}
	return samples, sc.Err()
}

// UsageSamples rebuilds calibration samples from the log: every admit
// decision line becomes a sample, Used when any expand/hit outcome line
// names its segment (expand writes both the record id and every segment id,
// so pointer expansions and recall hits attribute exactly). Decision lines
// written before Source/SegKind existed contribute under an empty source and
// kind — they still calibrate the global default.
func (l *ShadowLog) UsageSamples() ([]UsageSample, error) {
	entries, _, err := l.readEntries()
	if err != nil {
		return nil, err
	}
	used := map[string]bool{}
	for _, e := range entries {
		if (e.Type == EntryTypeExpand || e.Type == EntryTypeHit) && e.ItemID != "" {
			used[e.ItemID] = true
		}
	}
	var samples []UsageSample
	for _, e := range entries {
		if e.Type != "" && e.Type != EntryTypeDecision {
			continue
		}
		if e.Kind != "" && e.Kind != DecisionKindAdmit {
			continue // retrieve decisions are a different question
		}
		if e.SegmentID == "" || e.Action != "" {
			continue
		}
		samples = append(samples, UsageSample{
			Source: e.Source,
			Kind:   e.SegKind,
			Score:  e.Score,
			Tokens: e.Tokens,
			Used:   used[e.SegmentID],
		})
	}
	return samples, nil
}

// RenderCurve is the per-group diagnostic (reference render()): segment and
// used counts, then the elided/lost share at each grid threshold.
func RenderCurve(samples []UsageSample, groups []string) string {
	var b strings.Builder
	for _, group := range groups {
		var members []UsageSample
		for _, s := range samples {
			for _, g := range s.Groups() {
				if g == group {
					members = append(members, s)
					break
				}
			}
		}
		if len(members) == 0 {
			continue
		}
		used := 0
		for _, s := range members {
			if s.Used {
				used++
			}
		}
		fmt.Fprintf(&b, "%s: %d segments, %d used\n", group, len(members), used)
		b.WriteString("  threshold  elided tokens  used segments lost\n")
		for _, p := range Curve(members, nil) {
			fmt.Fprintf(&b, "  %9.2f  %12.0f%%  %17.0f%%\n",
				p.Threshold, p.ElidedShare()*100, p.Loss()*100)
		}
	}
	return b.String()
}
