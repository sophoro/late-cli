package compaction

// Record-level profile aggregation and literal-name extraction — the
// reference's profile.aggregate and profile.extract_names.

import (
	"regexp"
	"sort"
)

// ProfileAgg is one record's combined profile (profile.py aggregate's
// dict): what the record mostly IS (token-weighted probability mixes) and
// what it CONTAINS (presence maxima) — a 60-line build log ending in a
// 4-line traceback is mostly "log" but contains "error", and retrieval
// filters on presence for exactly that reason. Lifetime merges to the
// longest, injection to the highest: the conservative direction each way.
// JSON tags are the reference's aggregate keys.
type ProfileAgg struct {
	Keep         float64            `json:"keep"`
	Injection    float64            `json:"injection"`
	Type         string             `json:"type"`
	Role         string             `json:"role"`
	Lifetime     string             `json:"lifetime"`
	TypeProbs    map[string]float64 `json:"type_probs,omitempty"`
	RoleProbs    map[string]float64 `json:"role_probs,omitempty"`
	TypePresence map[string]float64 `json:"type_presence,omitempty"`
	RolePresence map[string]float64 `json:"role_presence,omitempty"`
	Failed       bool               `json:"failed"`
}

// Aggregate combines per-segment profiles into one record profile. weights
// are the segments' token counts (parallel arrays; mismatched lengths use
// the shorter). All-failed inputs aggregate to the conservative defaults
// with Failed set.
func Aggregate(profiles []Profile, weights []int) ProfileAgg {
	type pw struct {
		p Profile
		w int
	}
	var usable []pw
	for i, p := range profiles {
		if p.Failed {
			continue
		}
		w := 0
		if i < len(weights) {
			w = weights[i]
		}
		usable = append(usable, pw{p: p, w: w})
	}
	if len(usable) == 0 {
		return ProfileAgg{
			Keep: keepScore, Injection: 0,
			Type: FailedType, Role: FailedRole, Lifetime: FailedLifetime,
			Failed: true,
		}
	}
	total := 0
	for _, u := range usable {
		total += u.w
	}
	if total <= 0 {
		total = 1
	}

	mix := func(probs func(Profile) map[string]float64, fallback func(Profile) string) map[string]float64 {
		mixed := map[string]float64{}
		for _, u := range usable {
			dist := probs(u.p)
			if len(dist) == 0 {
				dist = map[string]float64{fallback(u.p): 1.0}
			}
			for name, p := range dist {
				mixed[name] += p * float64(u.w) / float64(total)
			}
		}
		for k, v := range mixed {
			mixed[k] = round4(v)
		}
		return mixed
	}
	presence := func(probs func(Profile) map[string]float64, fallback func(Profile) string) map[string]float64 {
		best := map[string]float64{}
		for _, u := range usable {
			dist := probs(u.p)
			if len(dist) == 0 {
				dist = map[string]float64{fallback(u.p): 1.0}
			}
			for name, p := range dist {
				if v := round4(p); v > best[name] {
					best[name] = v
				}
			}
		}
		return best
	}

	typeProbs := mix(func(p Profile) map[string]float64 { return p.TypeProbs }, func(p Profile) string { return p.Type })
	roleProbs := mix(func(p Profile) map[string]float64 { return p.RoleProbs }, func(p Profile) string { return p.Role })

	agg := ProfileAgg{
		TypeProbs:    typeProbs,
		RoleProbs:    roleProbs,
		TypePresence: presence(func(p Profile) map[string]float64 { return p.TypeProbs }, func(p Profile) string { return p.Type }),
		RolePresence: presence(func(p Profile) map[string]float64 { return p.RoleProbs }, func(p Profile) string { return p.Role }),
	}
	for _, u := range usable {
		if u.p.Keep > agg.Keep {
			agg.Keep = u.p.Keep
		}
		if u.p.Injection > agg.Injection {
			agg.Injection = u.p.Injection
		}
		if idx := lifetimeIndex(u.p.Lifetime); idx > lifetimeIndex(agg.Lifetime) {
			agg.Lifetime = u.p.Lifetime
		}
	}
	agg.Type = topKey(typeProbs, FailedType)
	agg.Role = topKey(roleProbs, FailedRole)
	if agg.Lifetime == "" {
		agg.Lifetime = FailedLifetime
	}
	return agg
}

// topKey is Python's next(iter(probs)) over the reference's descending-
// sorted dict: the highest-probability option, ties broken by option name
// for determinism (Go maps have no insertion order; the reference's tie
// order is incidental, its name order is not).
func topKey(probs map[string]float64, fallback string) string {
	best, bestV := fallback, 0.0
	found := false
	for k, v := range probs {
		if !found || v > bestV || (v == bestV && k < best) {
			best, bestV, found = k, v, true
		}
	}
	return best
}

func lifetimeIndex(l string) int {
	for i, v := range LifetimeOrder {
		if v == l {
			return i
		}
	}
	return -1
}

func round4(v float64) float64 {
	// Round to 4 decimals without importing math for one op: v*1e4 rounds
	// via the float→int conversion bias, so use the +0.5 offset for the
	// positive-only probability domain.
	return float64(int64(v*10000+0.5)) / 10000
}

const maxExtractNamesBytes = 64 * 1024

// ExtractNames returns the literal names a text mentions — paths, defined
// names, error types, test names (profile.py extract_names), in order of
// first appearance, capped at limit (<=0 uses DefaultNameLimit). The
// scorer cannot write text, so the retrieval vocabulary is regex-extracted
// by code. Inputs exceeding maxExtractNamesBytes are capped on a UTF-8
// boundary to keep regex matching bounded on pathological multi-megabyte tool
// outputs.
func ExtractNames(text string, limit int) []string {
	if limit <= 0 {
		limit = DefaultNameLimit
	}
	if len(text) > maxExtractNamesBytes {
		cut := maxExtractNamesBytes
		for cut > 0 && (text[cut]&0xc0) == 0x80 {
			cut--
		}
		text = text[:cut]
	}
	type found struct {
		pos   int
		order int
	}
	seen := map[string]found{}
	order := 0
	add := func(name string, pos int) {
		if name == "" {
			return
		}
		if _, ok := seen[name]; !ok {
			seen[name] = found{pos: pos, order: order}
			order++
		}
	}

	for _, re := range namePatterns {
		for _, m := range re.FindAllStringSubmatchIndex(text, -1) {
			// Group 1 when the pattern captures one (definitions), else the
			// whole match — the reference's `group(1) if pattern.groups
			// else group(0)`.
			g := 0
			if len(m) >= 4 {
				g = 2
			}
			if m[g] < 0 {
				continue
			}
			name := text[m[g]:m[g+1]]
			// Pattern 1 is the only one leaning on lookaround the RE2
			// engine lacks ((?<![\w./-]) … (?![\w/]) in profile.py):
			// enforce them against the source bytes. The other patterns
			// use plain \b, which RE2 matches natively.
			if re == namePathRe {
				if m[0] > 0 && isPathContByte(text[m[0]-1]) {
					continue
				}
				if m[1] < len(text) && isPathNextByte(text[m[1]]) {
					continue
				}
			}
			add(name, m[0])
		}
	}

	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := seen[out[i]], seen[out[j]]
		if a.pos != b.pos {
			return a.pos < b.pos
		}
		return a.order < b.order
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// DefaultNameLimit is extract_names' limit=40.
const DefaultNameLimit = 40

var (
	// namePathRe: a/b/c.py — path-shaped file names. Lookarounds replaced
	// by the explicit source-byte checks in ExtractNames.
	namePathRe = regexp.MustCompile(`(?:[\w.\-]+/)+[\w.\-]+\.\w{1,5}`)
	// Single-word file names with a known source/config extension.
	nameFileRe = regexp.MustCompile(`\b[\w\-]+\.(?:py|pyx|pyi|js|ts|tsx|rs|go|java|c|h|cpp|rst|md|toml|cfg|ini|yaml|yml|json)\b`)
	// Definitions capture the name (the only capturing pattern).
	nameDefRe = regexp.MustCompile(`\b(?:def|class|function|fn)\s+([A-Za-z_]\w*)`)
	// Error/exception/warning type names.
	nameErrRe = regexp.MustCompile(`\b[A-Z]\w*(?:Error|Exception|Warning)\b`)
	// Test names.
	nameTestRe = regexp.MustCompile(`\btest_\w+`)

	namePatterns = []*regexp.Regexp{namePathRe, nameFileRe, nameDefRe, nameErrRe, nameTestRe}
)

func isPathContByte(b byte) bool {
	return b == '_' || b == '.' || b == '/' || b == '-' ||
		(b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isPathNextByte(b byte) bool {
	return b == '/' || (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') || b == '_'
}
