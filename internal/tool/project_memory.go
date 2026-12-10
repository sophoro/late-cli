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

// maxReadBytes bounds the WHOLE rendered `read` reply, which is the one
// output path here with no per-item bound to lean on: notes are capped at
// projectmem.NotesBudget (8 KiB) and each learning at 1024 B, so 200 entries
// alone would put ~205 KB in context from one argument. The cap sits well
// above the DEFAULT shape (8 KiB notes + 30 entries ~ 38 KiB) so ordinary
// reads are never cut, and only an aggressive limit pays for it.
const maxReadBytes = 64 << 10

// ProjectMemoryTool reads and writes the project-level memory stored under
// <project root>/.late/ (NOTES.md, learnings.jsonl, state.json).
type ProjectMemoryTool struct {
	Root string
}

func (t ProjectMemoryTool) Name() string { return "project_memory" }
func (t ProjectMemoryTool) Description() string {
	return `Read and write the project-level memory of this repository: knowledge that outlives the current run, shared by every late run here and by every subagent working in it. It lives under <project root>/.late/ (NOTES.md, learnings.jsonl, state.json) and is committed to version control unless you gitignore it, so write it as though your teammates will read it. Action "read" is the cheap default and returns the curated notes plus the recent learnings; "append" records ONE durable learning line (a constraint, a gotcha, a decision and why — something a later run cannot rediscover cheaply; no secrets, no credentials, no invented timestamps); "note" REPLACES the entire curated NOTES.md with the text you pass, so read first and pass the full merged document back, and use it with care (main agent only); "status" is read-only and reports where the memory lives, what exists and how large it is.`
}
func (t ProjectMemoryTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"action": {
				"type": "string",
				"enum": ["read", "append", "note", "status"],
				"description": "What to do: 'read' (default) shows notes + recent learnings, 'append' records one durable learning, 'note' REPLACES the whole NOTES.md, 'status' reports paths and sizes (read-only)."
			},
			"text": {
				"type": "string",
				"description": "For 'append': the single-line learning to record. For 'note': the COMPLETE new contents of NOTES.md (this replaces the file)."
			},
			"limit": {
				"type": "integer",
				"description": "For 'read': maximum number of recent learnings to show (default 30, max 200). The total reply is capped, so a large limit yields fewer lines plus a truncation notice rather than the whole log."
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
		Action string `json:"action"`
		Text   string `json:"text"`
		Limit  int    `json:"limit"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return "", fmt.Errorf("invalid parameters: %w", err)
	}

	switch strings.ToLower(strings.TrimSpace(params.Action)) {
	case "read":
		return t.read(params.Limit)
	case "append":
		return t.append(ctx, params.Text)
	case "note":
		return t.note(ctx, params.Text)
	case "status":
		return t.status()
	default:
		return `Unknown action. Use "read" to see notes and recent learnings, "append" to record one durable learning, "note" to replace the entire NOTES.md, or "status" to see where the memory lives.`, nil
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
	out := sb.String()
	if len(out) <= maxReadBytes {
		return out, nil
	}
	cut := cutToByteBudget(out, maxReadBytes)
	marker := fmt.Sprintf("\n[truncated: reply exceeded %d bytes; %d bytes omitted — lower 'limit' and read again (the newest entries are the ones cut)]\n",
		maxReadBytes, len(out)-len(cut))
	return cut + marker, nil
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

// append records one learning. The source is the orchestrator ID, which is
// "main" for the root agent and the child session ID otherwise — exactly the
// attribution a batch needs.
func (t ProjectMemoryTool) append(ctx context.Context, text string) (string, error) {
	line := strings.TrimSpace(text)
	if line == "" {
		return "Nothing to append: action \"append\" requires 'text' with the learning to record (one line). Nothing was written.", nil
	}
	if err := projectmem.AppendLearning(t.Root, common.GetOrchestratorID(ctx), line); err != nil {
		return "", fmt.Errorf("failed to append project learning: %w", err)
	}
	return fmt.Sprintf("Recorded learning: %s", line), nil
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
