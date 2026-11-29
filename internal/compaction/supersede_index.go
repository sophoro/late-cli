package compaction

// Supersession, part 2 — the shlex stand-in, the relation index, and the
// note shown above out-of-date originals. Port of the second half of
// jevctx/supersede.py.

import (
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Relation kinds recorded between two tool calls: superseded (a later
// output shows the same thing — the same command or search run again, or
// the same file viewed again over at least the same lines) and stale (a
// later write touched the file an earlier output showed).
const (
	relationSuperseded = "superseded"
	relationStale      = "stale"
)

// Relation is one edge from an older call to the newer call that
// superseded it or made it stale. JSON tags match the reference's
// Relation.to_dict so Load can restore dumped relations.
type Relation struct {
	Older  string `json:"older"`
	Newer  string `json:"newer"`
	Kind   string `json:"kind"`
	Turn   int    `json:"turn"`
	Reason string `json:"reason"`
}

// shlexTokens tokenises one command POSIX-style (whitespace split, quotes
// resolved, backslash escapes), grouping runs of the punctuation
// characters ; & | < > into single tokens the way Python's
// shlex(punctuation_chars=";&|<>") does. ok=false on unbalanced quotes —
// the reference returns None there and stops inferring views/writes.
func shlexTokens(command string) ([]string, bool) {
	const punct = ";&|<>"
	var (
		tokens  []string
		cur     strings.Builder
		started bool
	)
	flush := func() {
		if started {
			tokens = append(tokens, cur.String())
			cur.Reset()
			started = false
		}
	}
	escapeNext := func(i *int, inDouble bool) bool { // handles a backslash at r[*i]
		*i++
		if *i >= len(command) {
			return false
		}
		c := command[*i]
		if inDouble && c != '"' && c != '\\' && c != '$' && c != '`' {
			cur.WriteByte('\\')
		}
		cur.WriteByte(c)
		started = true
		return true
	}
	for i := 0; i < len(command); {
		c := command[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			flush()
			i++
		case c == '\\':
			if !escapeNext(&i, false) {
				i++
			}
		case c == '\'':
			started = true
			i++
			for i < len(command) && command[i] != '\'' {
				cur.WriteByte(command[i])
				i++
			}
			if i >= len(command) {
				return nil, false
			}
			i++
		case c == '"':
			started = true
			i++
			for i < len(command) && command[i] != '"' {
				if command[i] == '\\' {
					if !escapeNext(&i, true) {
						return nil, false
					}
					continue
				}
				cur.WriteByte(command[i])
				i++
			}
			if i >= len(command) {
				return nil, false
			}
			i++
		case c == '`':
			// Python's posix shlex treats backquote as a quote delimiter.
			started = true
			i++
			for i < len(command) && command[i] != '`' {
				if command[i] == '\\' {
					if !escapeNext(&i, true) {
						return nil, false
					}
					continue
				}
				cur.WriteByte(command[i])
				i++
			}
			if i >= len(command) {
				return nil, false
			}
			i++
		case strings.IndexByte(punct, c) >= 0:
			flush()
			j := i
			for j < len(command) && strings.IndexByte(punct, command[j]) >= 0 {
				j++
			}
			tokens = append(tokens, command[i:j])
			i = j
		default:
			started = true
			cur.WriteByte(c)
			i++
		}
	}
	flush()
	return tokens, true
}

// observedOutput is one indexed output: its call id, turn and the
// view/run/search footprints it printed, plus the line ranges later views
// have shown again (the reference's _Output.covered).
type observedOutput struct {
	callID  string
	turn    int
	prints  []Footprint
	covered [][2]float64
}

// SupersessionIndex relates one session's tool calls, built one call at a
// time. Observe every tool call in order — outputs the gate saw and edits
// it did not — and it returns the relations the new call created. All
// methods are safe for concurrent use (subagent tool loops share the
// pipeline's index).
type SupersessionIndex struct {
	CWD string

	mu        sync.Mutex
	relations map[string][]Relation
	outputs   []*observedOutput
}

// NewSupersessionIndex returns an empty index with the session's working
// directory (may be empty).
func NewSupersessionIndex(cwd string) *SupersessionIndex {
	return &SupersessionIndex{CWD: cwd, relations: map[string][]Relation{}}
}

// Observe records one tool call and returns the relations it created.
// turn is the conversation turn (0 while turn plumbing is absent — notes
// then read without the turn phrase).
func (x *SupersessionIndex) Observe(callID, tool string, args map[string]any, turn int) []Relation {
	prints := Footprints(tool, args, x.CWD)
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.relations == nil {
		x.relations = map[string][]Relation{}
	}
	var out []Relation
	writes := map[string]bool{}
	for _, p := range prints {
		if p.Kind == FootprintWrite {
			writes[p.Key] = true
		}
	}
	for _, earlier := range x.outputs {
		if earlier.callID == callID || x.statusLocked(earlier.callID, relationSuperseded) != nil {
			continue
		}
		if reason := supersedes(prints, earlier); reason != "" {
			out = append(out, x.relateLocked(earlier.callID, callID, relationSuperseded, turn, reason))
			continue
		}
		if len(writes) > 0 && x.statusLocked(earlier.callID, relationStale) == nil {
			for _, view := range earlier.prints {
				if view.Kind != FootprintView {
					continue
				}
				if writes[view.Key] || writes[AnyFile] {
					out = append(out, x.relateLocked(earlier.callID, callID, relationStale, turn,
						view.Key+" was changed after this output"))
					break
				}
			}
		}
	}
	{
		has := false
		for _, p := range prints {
			if p.Kind == FootprintView || p.Kind == FootprintRun || p.Kind == FootprintSearch {
				has = true
			}
		}
		if has {
			x.outputs = append(x.outputs, &observedOutput{callID: callID, turn: turn, prints: prints})
		}
	}
	return out
}

// Status returns the relation that matters most for callID — superseded
// before stale — or nil. kind restricts the lookup to one kind ("" = any,
// superseded first).
func (x *SupersessionIndex) Status(callID, kind string) *Relation {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.statusLocked(callID, kind)
}

func (x *SupersessionIndex) statusLocked(callID, kind string) *Relation {
	var wanted []string
	if kind != "" {
		wanted = []string{kind}
	} else {
		wanted = []string{relationSuperseded, relationStale}
	}
	for _, w := range wanted {
		for _, r := range x.relations[callID] {
			if r.Kind == w {
				cp := r
				return &cp
			}
		}
	}
	return nil
}

// Load restores relations saved as Relation JSON (the reference's load():
// outputs are not restored — new calls relate only to calls observed
// after). Used to rehydrate the index when a session resumes.
func (x *SupersessionIndex) Load(relations []Relation) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.relations == nil {
		x.relations = map[string][]Relation{}
	}
	for _, r := range relations {
		x.relations[r.Older] = append(x.relations[r.Older], r)
	}
}

// Relations returns a snapshot of every relation, grouped by older call id.
func (x *SupersessionIndex) Relations() map[string][]Relation {
	x.mu.Lock()
	defer x.mu.Unlock()
	out := make(map[string][]Relation, len(x.relations))
	for k, v := range x.relations {
		cp := make([]Relation, len(v))
		copy(cp, v)
		out[k] = cp
	}
	return out
}

func (x *SupersessionIndex) relateLocked(older, newer, kind string, turn int, reason string) Relation {
	r := Relation{Older: older, Newer: newer, Kind: kind, Turn: turn, Reason: reason}
	x.relations[older] = append(x.relations[older], r)
	return r
}

// supersedes reports why the later footprint set supersedes the earlier
// output ("" when it does not). Side effect matches the reference: a
// re-view of the same file extends the earlier output's covered spans, so
// several narrower views can between them cover it.
func supersedes(later []Footprint, earlier *observedOutput) string {
	for _, old := range earlier.prints {
		for _, nu := range later {
			if old.Kind != nu.Kind || old.Key != nu.Key {
				continue
			}
			switch old.Kind {
			case FootprintRun:
				return "the same command was run again"
			case FootprintSearch:
				return "the same search was run again"
			case FootprintView:
				if old.Span != nil && nu.Span != nil {
					earlier.covered = append(earlier.covered, *nu.Span)
					if covers(earlier.covered, *old.Span) {
						return old.Key + " was viewed again over the same lines"
					}
				}
			}
		}
	}
	return ""
}

// covers: do the spans, taken together, include the target range?
func covers(spans [][2]float64, target [2]float64) bool {
	sorted := make([][2]float64, len(spans))
	copy(sorted, spans)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i][0] != sorted[j][0] {
			return sorted[i][0] < sorted[j][0]
		}
		return sorted[i][1] < sorted[j][1]
	})
	reach := target[0]
	for _, s := range sorted {
		if s[0] > reach {
			break
		}
		if s[1] >= target[1] {
			return true
		}
		if s[1]+1 > reach {
			reach = s[1] + 1
		}
	}
	return false
}

// NoteFor is the one line shown above an out-of-date output ("" for none).
// With turn plumbing absent (Turn 0) the turn phrase is dropped.
func NoteFor(r *Relation) string {
	if r == nil {
		return ""
	}
	if r.Turn == 0 {
		if r.Kind == relationSuperseded {
			return "[note: superseded: " + r.Reason + "; prefer the later output]"
		}
		return "[note: possibly out of date: " + r.Reason + "]"
	}
	if r.Kind == relationSuperseded {
		return "[note: superseded at turn " + itoa(r.Turn) + ": " + r.Reason + "; prefer the later output]"
	}
	return "[note: possibly out of date: " + r.Reason + " (turn " + itoa(r.Turn) + ")]"
}

func itoa(n int) string { return strconv.Itoa(n) }
