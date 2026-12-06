package compaction

// The pipeline side of supersession (P3): the executor observes every tool
// call on the installed compactor (type-asserted ToolCallObserver), the
// call id rides the context so relocated records can stamp
// Origin.Ref = call id, and expand prepends the index's staleness note
// above originals whose call has become superseded or stale.

import (
	"encoding/json"
	"fmt"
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
	if store, _ := p.relocationArmed(); store != nil {
		if rec, ok := ActionRecord(toolName, callID, args, 0); ok {
			store.PutRecord(*rec)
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

// OutdatedReason returns why callID is considered out of date ("" if still
// current). When includeStale is false, only "superseded" relations match
// (same command/search re-run or re-read covering the same lines); when
// includeStale is true, "stale" relations (later edit to the viewed file)
// also match.
func (p *Pipeline) OutdatedReason(callID string, includeStale bool) string {
	if p == nil || callID == "" {
		return ""
	}
	p.supMu.Lock()
	idx := p.supIndex
	p.supMu.Unlock()
	if idx == nil {
		return ""
	}
	kind := relationSuperseded
	if includeStale {
		kind = ""
	}
	rel := idx.Status(callID, kind)
	if rel == nil {
		return ""
	}
	if rel.Kind == relationSuperseded {
		return fmt.Sprintf("superseded at turn %d: %s", rel.Turn, rel.Reason)
	}
	return fmt.Sprintf("%s (turn %d)", rel.Reason, rel.Turn)
}

// IsSuperseded reports whether callID has been superseded by a later tool
// call (same command or search re-run, or same file re-viewed covering at
// least the same lines). Stale-only relations (a file write without a
// re-read) return false so callers using IsSuperseded directly keep the
// strict supersession semantics.
func (p *Pipeline) IsSuperseded(callID string) bool {
	return p.OutdatedReason(callID, false) != ""
}

// IsProtectedRoleForCall reports whether the stored admission whole-output
// record for callID carries one of protectedRoles as its top Role or with
// presence probability >= minProb. protectedRoles defaults to ["change_site"]
// and minProb <= 0 defaults to 0.3.
func (p *Pipeline) IsProtectedRoleForCall(callID string, protectedRoles []string, minProb float64) bool {
	if p == nil || callID == "" {
		return false
	}
	store, _ := p.relocationArmed()
	if store == nil {
		return false
	}
	rec, ok := store.FindToolOutputByCallID(callID)
	if !ok || rec.Profile == nil {
		return false
	}
	if len(protectedRoles) == 0 {
		protectedRoles = []string{"change_site"}
	}
	if minProb <= 0 {
		minProb = 0.3
	}
	presence := rec.Profile.RolePresence
	if len(presence) == 0 {
		presence = rec.Profile.RoleProbs
	}
	for _, r := range protectedRoles {
		if rec.Profile.Role == r || presence[r] >= minProb {
			return true
		}
	}
	return false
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
