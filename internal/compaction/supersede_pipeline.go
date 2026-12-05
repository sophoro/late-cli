package compaction

// The pipeline side of supersession (P3): the executor observes every tool
// call on the installed compactor (type-asserted ToolCallObserver), the
// call id rides the context so relocated records can stamp
// Origin.Ref = call id, and expand prepends the index's staleness note
// above originals whose call has become superseded or stale.

import (
	"encoding/json"
	"os"
)

// ObserveToolCall feeds one tool call to the pipeline's supersession
// index: relations form from the call's TOOL AND ARGUMENTS (never its
// output), so shadow mode and enabled mode both keep the index warm at
// zero decision cost. argsJSON is the raw tool-call argument object (bad
// JSON observes an empty argument map — the call still relates).
func (p *Pipeline) ObserveToolCall(callID, toolName, argsJSON string) {
	if p == nil || callID == "" {
		return
	}
	var args map[string]any
	if argsJSON != "" {
		if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
			args = map[string]any{}
		}
	}
	p.supMu.Lock()
	if p.supIndex == nil {
		cwd, _ := os.Getwd()
		p.supIndex = NewSupersessionIndex(cwd)
	}
	idx := p.supIndex
	p.supMu.Unlock()
	idx.Observe(callID, toolName, args, 0)
}

// SupersedeNote returns the one-line staleness note for a recorded tool
// call ("" when nothing superseded it — the expand tool prepends it to the
// original text it returns).
func (p *Pipeline) SupersedeNote(callID string) string {
	if p == nil || callID == "" {
		return ""
	}
	p.supMu.Lock()
	idx := p.supIndex
	p.supMu.Unlock()
	if idx == nil {
		return ""
	}
	return NoteFor(idx.Status(callID, ""))
}

// IsSuperseded reports whether callID has been superseded by a later tool
// call (same command or search re-run, or same file re-viewed covering at
// least the same lines). Stale-only relations (a file write without a
// re-read) return false so history compaction only auto-elides outputs
// whose replacement is already in context.
func (p *Pipeline) IsSuperseded(callID string) bool {
	if p == nil || callID == "" {
		return false
	}
	p.supMu.Lock()
	idx := p.supIndex
	p.supMu.Unlock()
	if idx == nil {
		return false
	}
	return idx.Status(callID, relationSuperseded) != nil
}

// SupersedeRelations snapshots every relation the index recorded (JSON
// round-trippable for a later session resume).
func (p *Pipeline) SupersedeRelations() map[string][]Relation {
	if p == nil {
		return nil
	}
	p.supMu.Lock()
	idx := p.supIndex
	p.supMu.Unlock()
	if idx == nil {
		return nil
	}
	return idx.Relations()
}
