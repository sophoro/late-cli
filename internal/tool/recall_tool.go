package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"late/internal/compaction"
)

// RecallToolName is the agent-facing search over the compaction record
// store (reference recall.py + agent.py RECALL_SCHEMA): find earlier tool
// output from a loose description, including output that was elided or
// left the conversation when the harness compacted it.
const RecallToolName = "recall"

// RecallBackend scores the query against the record store and renders the
// hits; *compaction.Pipeline implements it (RecallForAgent).
type RecallBackend interface {
	RecallForAgent(ctx context.Context, query, name, typ, role, task string) (string, error)
}

// RecallTool searches stored tool output by description.
type RecallTool struct {
	Backend RecallBackend
	// Task, when set, supplies the current-task digest the reranker scores
	// against (the session's last user message, truncated; empty is fine —
	// the query is the primary signal).
	Task func() string
}

func (t *RecallTool) Name() string { return RecallToolName }

func (t *RecallTool) Description() string {
	return "Search earlier tool output from this task, including output that was elided or " +
		"is no longer in the conversation. Describe what you are looking for; optionally " +
		"narrow by a file/function/error name it mentions, what kind of output it was, or " +
		"what it was for. Also finds your own earlier edits, verbatim, if you need to make " +
		"the same change again. Returns original text."
}

func (t *RecallTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"query": {"type": "string", "description": "What you are looking for, in words"},
			"name": {"type": "string", "description": "A path, function, class, error or test name"},
			"type": {"type": "string", "enum": [` + enumList(compaction.TypeOptions) + `]},
			"role": {"type": "string", "enum": [` + enumList(compaction.RoleOptions) + `]}
		},
		"required": ["query"],
		"additionalProperties": false
	}`)
}

func enumList(options []string) string {
	parts := make([]string, len(options))
	for i, o := range options {
		parts[i] = `"` + o + `"`
	}
	return strings.Join(parts, ", ")
}

func (t *RecallTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	if t.Backend == nil {
		return "", fmt.Errorf("no compaction store is wired — nothing to recall")
	}
	var params struct {
		Query string `json:"query"`
		Name  string `json:"name"`
		Type  string `json:"type"`
		Role  string `json:"role"`
	}
	if err := json.Unmarshal(args, &params); err != nil {
		return "", fmt.Errorf("invalid parameters for recall: %w", err)
	}
	if strings.TrimSpace(params.Query) == "" {
		return "", fmt.Errorf("query is required — describe what you are looking for")
	}
	switch params.Type {
	case "", "all":
		params.Type = "" // "all" is an accepted alias for "no type filter"
	default:
		if !containsString(compaction.TypeOptions, params.Type) {
			return "", fmt.Errorf("unknown type %q (known: %s)", params.Type, strings.Join(compaction.TypeOptions, ", "))
		}
	}
	if params.Role != "" && !containsString(compaction.RoleOptions, params.Role) {
		return "", fmt.Errorf("unknown role %q (known: %s)", params.Role, strings.Join(compaction.RoleOptions, ", "))
	}
	task := ""
	if t.Task != nil {
		task = t.Task()
	}
	return t.Backend.RecallForAgent(ctx, params.Query, params.Name, params.Type, params.Role, task)
}

func containsString(options []string, want string) bool {
	for _, o := range options {
		if o == want {
			return true
		}
	}
	return false
}

func (t *RecallTool) RequiresConfirmation(args json.RawMessage) bool { return false }

func (t *RecallTool) CallString(args json.RawMessage) string {
	var params struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal(args, &params); err != nil || strings.TrimSpace(params.Query) == "" {
		return "Searching stored tool output..."
	}
	return "Searching stored tool output for: " + truncate(params.Query, 60) + "..."
}
