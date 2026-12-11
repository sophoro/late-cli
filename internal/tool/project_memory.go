package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"

	"late/internal/common"
	"late/internal/projectmem"
)

// maxLearningsLimit bounds how many learnings a caller may ask for with
// "limit". clampLimit's upper bound keeps a hand-written limit from turning a
// cheap read into an unbounded one.
const maxLearningsLimit = 200

// maxReadBytes bounds the WHOLE rendered reply of the two bulk actions, `read`
// and `search`, which are the only output paths here with no per-item bound to
// lean on: notes are capped at projectmem.NotesBudget (8 KiB) and each learning
// at 1024 B, so 200 entries alone would put ~205 KB in context from one
// argument. The cap sits well above the DEFAULT shape (8 KiB notes + 30 entries
// ~ 38 KiB; a default search is 8 hits plus their Why lines) so ordinary calls
// are never cut, and only an aggressive limit pays for it.
const maxReadBytes = 64 << 10

// ProjectMemoryTool reads and writes the project-level memory stored under
// <project root>/.late/ (NOTES.md, learnings.jsonl, state.json).
type ProjectMemoryTool struct {
	Root string
}

func (t ProjectMemoryTool) Name() string { return "project_memory" }

// Description is paid for on every request, so it stays roughly one paragraph.
// Its job is to make the agent reach for "search" BEFORE re-deriving a fact or
// re-reading a file (the whole point of the pull tier: an unreachable memory is
// a memory that is not written at all), and to make the writer attach the
// facets — key/kind/paths — it already knows, because a fact with no path can
// never surface on the tab that touches that file.
func (t ProjectMemoryTool) Description() string {
	return `Read and write the project-level memory of this repository: knowledge that outlives the current run, shared by every late run here and by every subagent working in it. It lives under <project root>/.late/ (NOTES.md, learnings.jsonl, state.json), committed unless you gitignore it, so write it as teammates will read it. SEARCH first — before re-deriving a fact or re-reading a file — with action "search" (query, optional path/key/kind): an earlier run may already know. "read" returns the curated notes plus the recent learnings. "append" records ONE durable fact (constraint, gotcha, decision, verification — no secrets, no invented timestamps) and takes optional key/kind/paths/tags; a keyed append SUPERSEDES the earlier fact with that key instead of duplicating it, so reuse a key to update a fact and name the files it is about in paths. "note" REPLACES the entire NOTES.md with the text you pass (main agent only): read first, pass the full merged document back. "status" is read-only: where the memory lives and how large it is.`
}
func (t ProjectMemoryTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"action": {
				"type": "string",
				"enum": ["read", "append", "note", "status", "search"],
				"description": "What to do: 'read' (default) shows notes + recent learnings, 'append' records one durable fact (with optional key/kind/paths/tags), 'note' REPLACES the whole NOTES.md, 'status' reports paths and sizes (read-only), 'search' queries the whole log by text and/or path/key/kind."
			},
			"text": {
				"type": "string",
				"description": "For 'append': the single-line learning to record. For 'note': the COMPLETE new contents of NOTES.md (this replaces the file)."
			},
			"limit": {
				"type": "integer",
				"description": "For 'read': maximum number of recent learnings to show (default 30, max 200). For 'search': maximum hits to return (default 8, max 50). The total reply is capped, so a large limit yields fewer lines plus a truncation notice rather than the whole log."
			},
			"query": {
				"type": "string",
				"description": "For 'search': free text to look for — prose, a symbol, a half-remembered error. Identifiers are split, so 'disarmed' finds 'AutocompactDisarmed'. Without 'query' a search lists the newest matches and says it is NOT ranked by relevance."
			},
			"path": {
				"type": "string",
				"description": "For 'search': repo-relative file to scope the search to, e.g. internal/tui/state.go. Also boosts the entries naming that file."
			},
			"key": {
				"type": "string",
				"description": "For 'append': the logical slot this fact fills (e.g. 'build-order'). Appending a second fact with the same key SUPERSEDES the earlier one at read time instead of duplicating it. For 'search': narrow to one key."
			},
			"kind": {
				"type": "string",
				"description": "For 'append': the fact's role — 'constraint', 'gotcha', 'decision', 'verification' or 'other'; anything else is stored unlabelled. For 'search': narrow to one kind."
			},
			"paths": {
				"type": "array",
				"items": {"type": "string"},
				"description": "For 'append': repo-relative files this fact is about (absolute paths and '..' are dropped, max 8). This is what makes the fact surface on the tab that touches that file."
			},
			"tags": {
				"type": "array",
				"items": {"type": "string"},
				"description": "For 'append': lowercase labels for facets 'paths' cannot express — a subsystem, a tool, a phase of the work (max 16)."
			}
		},
		"required": ["action"]
	}`)
}
func (t ProjectMemoryTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	// Without a project root there is no memory to read or write. Never fall
	// back to a relative ".late" — that would scatter state into whatever cwd
	// the process happens to have.
	if strings.TrimSpace(t.Root) == "" {
		return "project memory is unavailable: no project root was configured", nil
	}

	var params struct {
		Action string   `json:"action"`
		Text   string   `json:"text"`
		Limit  int      `json:"limit"`
		Query  string   `json:"query"`
		Path   string   `json:"path"`
		Key    string   `json:"key"`
		Kind   string   `json:"kind"`
		Paths  []string `json:"paths"`
		Tags   []string `json:"tags"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return "", fmt.Errorf("invalid parameters: %w", err)
	}

	switch strings.ToLower(strings.TrimSpace(params.Action)) {
	case "read":
		return t.read(params.Limit)
	case "append":
		return t.append(ctx, appendArgs{
			text:  params.Text,
			key:   params.Key,
			kind:  params.Kind,
			paths: params.Paths,
			tags:  params.Tags,
		})
	case "note":
		return t.note(ctx, params.Text)
	case "status":
		return t.status()
	case "search":
		return t.search(searchArgs{
			query: params.Query,
			path:  params.Path,
			key:   params.Key,
			kind:  params.Kind,
			limit: params.Limit,
		})
	default:
		return `Unknown action. Use "search" to look up what earlier runs learned, "read" to see notes and recent learnings, "append" to record one durable fact, "note" to replace the entire NOTES.md, or "status" to see where the memory lives.`, nil
	}
}
func (t ProjectMemoryTool) RequiresConfirmation(args json.RawMessage) bool { return false }
func (t ProjectMemoryTool) CallString(args json.RawMessage) string {
	action := getToolParam(args, "action")
	if action == "" {
		action = "read"
	}
	return fmt.Sprintf("Project memory: %s", action)
}

// read renders NOTES.md followed by the tail of the learning log. Both halves
// state explicitly when they are empty: silence here reads as "the memory was
// lost" rather than "nobody wrote anything yet". The finished reply is capped
// at maxReadBytes so one call cannot flood the context.
func (t ProjectMemoryTool) read(limit int) (string, error) {
	notes, err := projectmem.LoadNotes(t.Root, projectmem.NotesBudget)
	if err != nil {
		return "", fmt.Errorf("failed to read project notes: %w", err)
	}
	learnings, err := projectmem.TailLearnings(t.Root, clampLimit(limit), 0)
	if err != nil {
		return "", fmt.Errorf("failed to read project learnings: %w", err)
	}

	var sb strings.Builder
	sb.WriteString("# Project memory\n\n")

	sb.WriteString("## Notes (NOTES.md)\n\n")
	if trimmed := strings.TrimSpace(notes); trimmed == "" {
		sb.WriteString("(no curated notes yet — use action \"note\" to write NOTES.md)\n")
	} else {
		sb.WriteString(trimmed)
		sb.WriteString("\n")
	}

	sb.WriteString("\n## Learnings (most recent last)\n\n")
	if len(learnings) == 0 {
		sb.WriteString("(no learnings recorded yet — use action \"append\" to record one)\n")
	}
	for _, l := range learnings {
		sb.WriteString(fmt.Sprintf("- [%s] %s: %s\n", l.TS, l.Source, l.Text))
	}

	// The cap is applied to the finished reply, not to the entry count: notes
	// and learnings have different sizes, so only the rendered total is the
	// thing worth bounding. A silent cut would read as "that is all there is",
	// so the marker states how much was omitted and how to get the rest.
	return capReply(sb.String(), "lower 'limit' and read again (the newest entries are the ones cut)"), nil
}

// capReply bounds a rendered reply to maxReadBytes and, when it cuts, appends
// the notice that quantifies the omission. `advice` is the "how do I get the
// rest" half, which differs per action because the knobs differ.
//
// Shared by "read" and "search" on purpose: the cap is one promise about how
// much of the context any one project_memory call may take, and two copies of
// it would drift into two different promises.
func capReply(out, advice string) string {
	if len(out) <= maxReadBytes {
		return out
	}
	cut := cutToByteBudget(out, maxReadBytes)
	marker := fmt.Sprintf("\n[truncated: reply exceeded %d bytes; %d bytes omitted — %s]\n",
		maxReadBytes, len(out)-len(cut), advice)
	return cut + marker
}

// cutToByteBudget returns the longest prefix of s that is at most maxBytes
// long and ends on a rune boundary, so a capped reply can never hand the model
// half a multi-byte character. It adds no ellipsis of its own — the caller
// writes the truncation marker, and keeping the cut exact is what makes the
// reported "bytes omitted" arithmetic honest.
//
// There is no exported rune-safe truncate in internal/common to reuse: the
// package's one helper (truncateErrorMessage) is unexported and owns its own
// marker, and tool.truncate slices bytes without regard to rune boundaries.
func cutToByteBudget(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	// s[maxBytes] starts the rune that the naive cut would split; walk back to
	// the start of that rune. Valid UTF-8 walks back at most 3 bytes.
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// appendArgs is the "append" half of the argument object, grouped so the
// method signature says what belongs to a write and stays readable when the
// facet list grows.
type appendArgs struct {
	text  string
	key   string
	kind  string
	paths []string
	tags  []string
}

// append records one fact with its facets. The source is the orchestrator ID,
// which is "main" for the root agent and the child session ID otherwise —
// exactly the attribution a batch needs.
//
// Normalisation is deliberately NOT done twice. AppendFact already runs every
// facet through NormalizeKey / ValidKind / NormalizePaths / NormalizeTags, and
// re-normalising a NORMALISED path would be a bug rather than a redundancy:
// NormalizePaths is not idempotent on its own output, because a path it had to
// cut carries truncateUTF8's "..." marker and its own ".." check then rejects
// the legitimate long path. So a caller's paths reach the writer after exactly
// one step of their own — relativising absolute ones against t.Root, which is a
// change of coordinate system rather than a second normalisation (see
// relativizePaths) — and NormalizePaths still owns the stored value and still
// refuses absolutes and ".." for storage. The reply echoes the STORED record
// rather than the request, which is also what makes the echoed key trustworthy
// for supersede, since supersede only works when the key matches the canonical
// spelling exactly, and what makes a lost path visible to the writer.
func (t ProjectMemoryTool) append(ctx context.Context, a appendArgs) (string, error) {
	line := strings.TrimSpace(a.text)
	if line == "" {
		return "Nothing to append: action \"append\" requires 'text' with the learning to record (one line). Nothing was written.", nil
	}
	// Paths are relativised here, NOT normalised here: an agent holds
	// "/workspace/x/y.go" and storage keys the fact by "x/y.go", so without this
	// step the most common shape of 'paths' in practice would be dropped whole.
	stored, written, err := projectmem.AppendFact(t.Root, common.GetOrchestratorID(ctx), projectmem.Fact{
		Text:  line,
		Key:   a.key,
		Kind:  a.kind,
		Paths: relativizePaths(t.Root, a.paths),
		Tags:  a.tags,
	})
	if err != nil {
		return "", fmt.Errorf("failed to append project learning: %w", err)
	}
	// An invented kind is dropped rather than stored (ValidKind's law: a facet
	// is lost, the fact is not). Silence here is expensive — an agent that
	// believes it labelled the fact will later search by that kind, find
	// nothing, and conclude the memory lost it.
	kindNote := ""
	if want := strings.TrimSpace(a.kind); want != "" && stored.Kind == "" {
		kindNote = fmt.Sprintf(" Note: kind %q is not constraint|gotcha|decision|verification|other, so it was dropped and the fact is stored unlabelled.", want)
	}
	// written == false means the text duplicated a record already inside the
	// dedup window and NOTHING was appended. Reporting that as "recorded" would
	// be the lie this fixes: the agent would believe a second copy exists, and
	// an update it meant to make (a new key, new paths) silently did not happen.
	if !written {
		return fmt.Sprintf("Already recorded at [%s] — nothing was written: the same fact is in the log (from %s). To UPDATE a fact, append the new wording with the same 'key'; a keyed append supersedes the older fact instead of duplicating it.%s",
			stored.TS, orNone(stored.Source), kindNote), nil
	}
	return fmt.Sprintf("Recorded learning: %s%s%s", line, facetSuffix(stored), kindNote), nil
}

// relativizePaths maps a caller's 'paths' into the repo-relative form a stored
// fact is keyed by, and is the write-side mirror of what DeriveFocusSet does for
// the read side (FocusOptions.Root): projectmem.RelativizePath converts an
// absolute path that lies inside the project root, returns a relative path
// untouched, and returns "" for anything it cannot map — a path outside the
// root, or the root itself.
//
// Why here at all: NormalizePaths drops an absolute entry rather than storing it
// (a shared memory file must not leak a home layout), so an agent that passes
// "/workspace/x/y.go" — the shape every ctx_file, editor buffer and `find`
// result has — would otherwise lose the whole facet and get a fact that can only
// ever be found by text. Relativising first records "x/y.go" instead. An
// unmappable entry is dropped, which is precisely what NormalizePaths would have
// done to it a step later, so nothing is stored that could not be stored before.
//
// This is not the forbidden double-normalisation: it runs on the RAW caller
// paths, once, before AppendFact hands them to NormalizePaths, which stays the
// single owner of the stored form (truncation, ".." rejection, the MaxPaths cap,
// de-dup). A nil return for an empty or wholly unmappable list keeps the read
// path's nil-vs-empty distinction intact.
func relativizePaths(root string, in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, raw := range in {
		if p := projectmem.RelativizePath(root, raw); p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// facetSuffix echoes the facets that survived normalisation, so a writer sees
// that its key was registered (supersede depends on the key matching exactly)
// and can notice a facet it passed that got dropped. Returns "" when the record
// carries none, which keeps the plain-append reply exactly as it was.
func facetSuffix(l projectmem.Learning) string {
	parts := make([]string, 0, 4)
	if l.Key != "" {
		parts = append(parts, "key="+l.Key)
	}
	if l.Kind != "" {
		parts = append(parts, "kind="+l.Kind)
	}
	if len(l.Paths) > 0 {
		parts = append(parts, "paths="+strings.Join(l.Paths, ","))
	}
	if len(l.Tags) > 0 {
		parts = append(parts, "tags="+strings.Join(l.Tags, ","))
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, " ") + ")"
}

// searchArgs is the "search" half of the argument object: the free-text query
// plus the three facet filters and a result cap. All optional — an empty spec
// is a legitimate request for "the newest things", which Query labels as such.
type searchArgs struct {
	query string
	path  string
	key   string
	kind  string
	limit int
}

// search is the pull tier: one query over the whole log, rendered with its
// honesty fields.
//
// The three rules of the rendering:
//
//   - Ranked decides the header word. A Ranked == false result is recency, not
//     relevance, and the header says so with the reason copied from Note rather
//     than the word "relevant" — plan invariant 5, the expand_view.go
//     FindArchives precedent. The tool is the surface where an agent decides
//     whether a fact is worth trusting, so it is the surface that must not be
//     allowed to misread a tail as a match.
//   - Every hit carries its Why on a continuation line when there is one. A
//     ranked list nobody can explain is a list nobody should trust.
//   - The `path` filter is matched against STORED paths, which are always
//     repo-relative, so an absolute path the agent is holding is converted with
//     RelativizePath first (see below) — and a path that cannot be converted is
//     refused instead of dropped, because dropping a filter would silently widen
//     the search to the whole log.
//
// It never errors on the query itself: projectmem.Query's law is that an
// unreadable memory is an EMPTY result plus a Note, so a memory the agent did
// not even ask about cannot abort the run.
func (t ProjectMemoryTool) search(a searchArgs) (string, error) {
	// The agent's `path` is the file it is holding — "/workspace/internal/tui/
	// state.go" — while Query matches on the repo-relative handle the writer
	// stored, because NormalizePaths refuses to store an absolute one. Without
	// this step the natural call is a filter that can match nothing, reported as
	// "rejected: not repo-relative": true of the string, wrong about the cause,
	// and an answer that sends the agent off to rewrite a path that was already
	// right. RelativizePath is the query-side half of that storage rule (the same
	// conversion FocusOptions.Root applies to the ambient tier), so the search
	// accepts exactly the paths this project prints.
	//
	// "" back means "outside this root", and no stored fact can name it: refused
	// plainly rather than searched with the filter quietly removed.
	if raw := strings.TrimSpace(a.path); raw != "" {
		rel := projectmem.RelativizePath(t.Root, raw)
		if rel == "" {
			return fmt.Sprintf("Search path %q is outside the project root %s, so no learning recorded here can name it; nothing was searched. Pass a path inside the project — facts are stored under their repo-relative form, e.g. internal/tui/state.go.", raw, t.Root), nil
		}
		a.path = rel
	}

	res := projectmem.Query(t.Root, projectmem.QuerySpec{
		Query: a.query,
		Path:  a.path,
		Key:   a.key,
		Kind:  a.kind,
		Limit: a.limit,
	})

	var sb strings.Builder
	sb.WriteString("# Project memory search\n\n")
	sb.WriteString(fmt.Sprintf("Query: %s\n", describeSearch(a)))

	// The honesty header. Ranked is the only state allowed to say "relevant";
	// otherwise the label comes from the Note verbatim so the reply cannot
	// upgrade a fallback into a judgement.
	if res.Ranked {
		sb.WriteString("Ranked by relevance (best first).\n")
	} else {
		sb.WriteString("NOT ranked by relevance — recency fallback. Do not read this order as relevance.\n")
	}
	if res.Note != "" {
		sb.WriteString("Note: " + res.Note + "\n")
	}
	sb.WriteString(fmt.Sprintf("Matches: %d of %d candidate(s) | scanned %d record(s) | superseded: %d\n\n",
		len(res.Hits), res.Total, res.Scanned, res.Superseded))

	if len(res.Hits) == 0 {
		sb.WriteString("(no matching learnings — widen the query, drop the filters, or use action \"read\" for the recent tail)\n")
	}
	for _, h := range res.Hits {
		sb.WriteString(fmt.Sprintf("%.2f | [%s] %s | %s\n", h.Score, h.Entry.TS, h.Entry.Source, h.Entry.Text))
		if facets := facetSuffix(h.Entry); facets != "" {
			sb.WriteString("      facets:" + facets + "\n")
		}
		if why := strings.TrimSpace(h.Why); why != "" {
			sb.WriteString("      why: " + why + "\n")
		}
	}
	return capReply(sb.String(), "lower 'limit' or narrow the query and search again (the last hits are the ones cut)"), nil
}

// describeSearch echoes what was actually asked for, filters and all, so the
// agent can tell a narrow search from an empty one — and so a query that was
// dropped as unindexable is visible as such next to Query's Note. The path shown
// is the one Query filtered on (search has already relativised it), for the same
// reason the key is shown slugified: the caller's spelling is not what narrowed
// the log.
func describeSearch(a searchArgs) string {
	parts := make([]string, 0, 5)
	if q := strings.TrimSpace(a.query); q != "" {
		parts = append(parts, "text="+q)
	}
	if p := strings.TrimSpace(a.path); p != "" {
		parts = append(parts, "path="+p)
	}
	if k := projectmem.NormalizeKey(a.key); k != "" {
		parts = append(parts, "key="+k)
	}
	if k := strings.ToLower(strings.TrimSpace(a.kind)); k != "" {
		parts = append(parts, "kind="+k)
	}
	parts = append(parts, fmt.Sprintf("limit=%d", searchLimitLabel(a.limit)))
	if len(parts) == 1 {
		return "(no query, no filters: the newest learnings)"
	}
	return strings.Join(parts, " ")
}

// searchLimitLabel turns the caller's limit into the number Query will actually
// honour, for the echoed header only. Query owns the clamp; this mirrors its
// default so the reply does not claim "limit=0".
func searchLimitLabel(limit int) int {
	if limit <= 0 {
		return 8 // projectmem's retrieveDefaultLimit; the tool does not re-clamp.
	}
	if limit > 50 {
		return 50
	}
	return limit
}

// note rewrites the curated document wholesale, so it is restricted to the
// main agent (a subagent's partial view must not clobber shared memory) and it
// refuses an empty body rather than silently wiping curated notes.
func (t ProjectMemoryTool) note(ctx context.Context, text string) (string, error) {
	// Only the main agent may replace the curated notes; subagents must never
	// overwrite memory shared by every run of this project.
	if id := common.GetOrchestratorID(ctx); id != "" && id != common.MainAgentID {
		return "Error: project memory action \"note\" is restricted to the main agent; subagents cannot replace NOTES.md. Use action \"append\" to record a learning instead.", nil
	}
	if strings.TrimSpace(text) == "" {
		return "Nothing to write: action \"note\" replaces the ENTIRE NOTES.md, so 'text' must carry the complete new contents. Pass the full document (read first, then merge) — an empty text is refused so curated notes are never wiped by accident. To clear them deliberately, pass a placeholder like \"(no project notes)\".", nil
	}
	if err := projectmem.SaveNotes(t.Root, text); err != nil {
		return "", fmt.Errorf("failed to write project notes: %w", err)
	}
	return fmt.Sprintf("Replaced NOTES.md with %d byte(s).", len(text)), nil
}

// status reports what exists without creating anything: os.Stat only, never
// MkdirAll. Asking where memory lives must not itself bring it into being.
func (t ProjectMemoryTool) status() (string, error) {
	notesInfo, err := statOrNil(projectmem.NotesPath(t.Root))
	if err != nil {
		return "", fmt.Errorf("failed to stat project notes: %w", err)
	}
	learningsInfo, err := statOrNil(projectmem.LearningsPath(t.Root))
	if err != nil {
		return "", fmt.Errorf("failed to stat project learnings: %w", err)
	}
	stateInfo, err := statOrNil(projectmem.StatePath(t.Root))
	if err != nil {
		return "", fmt.Errorf("failed to stat project state: %w", err)
	}

	// TailLearnings never creates the file and skips lines it cannot parse,
	// so the count it returns is the count of readable records.
	all, err := projectmem.TailLearnings(t.Root, maxLearningsLimit, 0)
	if err != nil {
		return "", fmt.Errorf("failed to read project learnings: %w", err)
	}
	st, err := projectmem.LoadState(t.Root)
	if err != nil {
		return "", fmt.Errorf("failed to read project state: %w", err)
	}

	var sb strings.Builder
	sb.WriteString("# Project memory status\n\n")
	sb.WriteString(fmt.Sprintf("Project root: %s\n", t.Root))
	sb.WriteString(fmt.Sprintf("Memory directory: %s\n\n", projectmem.Dir(t.Root)))
	sb.WriteString(describeFile("Notes", projectmem.NotesPath(t.Root), notesInfo))
	sb.WriteString(describeFile("Learnings", projectmem.LearningsPath(t.Root), learningsInfo))
	sb.WriteString(describeFile("State", projectmem.StatePath(t.Root), stateInfo))
	sb.WriteString(fmt.Sprintf("\nLearnings recorded: %d\n", len(all)))
	// Facet tally, computed from the tail already read above — no extra IO,
	// because asking for a status must stay as cheap as asking it. Facets are
	// what retrieval has to work with, so their absence is the thing worth
	// telling the agent: a log with no paths can only ever be searched by text.
	if len(all) > 0 {
		var withKey, withKind, withPaths int
		for _, l := range all {
			if l.Key != "" {
				withKey++
			}
			if l.Kind != "" {
				withKind++
			}
			if len(l.Paths) > 0 {
				withPaths++
			}
		}
		sb.WriteString(fmt.Sprintf("Facets on the records read: %d with a key, %d with a kind, %d with paths\n",
			withKey, withKind, withPaths))
		sb.WriteString("Tip: record file-scoped facts with 'paths' (and a 'key' to update one later) so they surface on the tab that touches that file.\n")
	}
	sb.WriteString(fmt.Sprintf("Last session: %s\n", orNone(st.LastSessionID)))
	sb.WriteString(fmt.Sprintf("Last updated: %s\n", formatUpdatedAt(st)))
	return sb.String(), nil
}

// clampLimit maps a caller-supplied limit onto the range the read paths will
// honour: unset means the package default, and the ceiling keeps one call from
// asking for an unbounded read of an append-only file.
func clampLimit(limit int) int {
	if limit <= 0 {
		return projectmem.MaxLearnings
	}
	if limit > maxLearningsLimit {
		return maxLearningsLimit
	}
	return limit
}

// statOrNil returns nil for a path that does not exist; any other error is
// real and is passed to the caller.
func statOrNil(path string) (os.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	return info, nil
}

func describeFile(label, path string, info os.FileInfo) string {
	if info == nil {
		return fmt.Sprintf("%s: %s (does not exist)\n", label, path)
	}
	return fmt.Sprintf("%s: %s exists (%d bytes)\n", label, path, info.Size())
}

func orNone(s string) string {
	if strings.TrimSpace(s) == "" {
		return "(none)"
	}
	return s
}

// formatUpdatedAt keeps the zero time out of the output: a State with no
// UpdatedAt means "never written", and printing 0001-01-01 invites the reader
// to believe there is a real timestamp.
func formatUpdatedAt(st projectmem.State) string {
	if st.UpdatedAt.IsZero() {
		return "(never)"
	}
	return st.UpdatedAt.Format("2006-01-02 15:04:05 MST")
}
