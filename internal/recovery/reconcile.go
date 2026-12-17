// Reconciliation of a crashed run: fold a session's journal into a machine
// readable report of what died mid-flight.
//
// The functions here are pure — no I/O, no logging, no globals, no errors —
// because they are called from command paths (`late recover`) that must render
// a report even when everything around them is broken, and because folding a
// journal is total: every malformed or missing field has a correct answer that
// is not a panic.

package recovery

import (
	"late/internal/client"
)

// Report is the summary of one run as Analyze derives it from that session's
// journal. It is JSON-encoded verbatim by `late recover`, so every field
// carries a tag, and every field is something the journal can actually prove:
// nothing here is inferred from the clock, the file system or the session
// sidecar.
//
// A Report describes a run that has ended; it never claims to know what the
// process was about to do. Fields no record attests to stay zero, and the
// omitempty tags keep such fields out of the JSON rather than printing a
// misleading zero value.
type Report struct {
	// SessionID is the session the records belong to: the first non-empty
	// Record.SessionID seen.
	SessionID string `json:"session_id"`
	// EndedCleanly reports a run_finished record: such a journal describes
	// nothing that needs recovering, whatever else it contains.
	EndedCleanly bool `json:"ended_cleanly"`
	// TurnsCommitted counts turn_committed records — assistant messages whose
	// tool_calls reached the history.
	TurnsCommitted int `json:"turns_committed"`
	// ToolResultsRecorded counts tool_result records.
	ToolResultsRecorded int `json:"tool_results_recorded"`
	// SubagentsFinished counts subagent_finished records.
	SubagentsFinished int `json:"subagents_finished"`
	// SubagentsUnfinished counts DISTINCT child IDs that were started and never
	// resolved: their latest subagent record (by Seq) is a subagent_started, so
	// nothing in the journal says the child ever came back. Its work may be
	// partially applied — the files it wrote are on disk, its result never
	// reached the parent. Zero when every started child was accounted for.
	SubagentsUnfinished int `json:"subagents_unfinished,omitempty"`
	// SubagentsStalled counts DISTINCT child IDs whose latest subagent record is
	// a subagent_stalled: the watchdog stopped them for going quiet. They are NOT
	// counted as unfinished — a stalled child is known-stopped, not
	// unknown-living — and a child that stalled and then still reported its
	// finish is counted here not at all, only in SubagentsFinished.
	SubagentsStalled int `json:"subagents_stalled,omitempty"`
	// DanglingToolCalls names the tool_calls of the LAST committed turn that no
	// later tool_result answered — the exact gap that makes the next request
	// 400. Nil when the journal holds no turn_committed record, and when the
	// last turn was fully answered.
	DanglingToolCalls []string `json:"dangling_tool_calls,omitempty"`
	// RepairedCount is how many synthetic tool results Repair produced for this
	// report. Analyze leaves it zero: the count is a property of the history
	// Repair was handed, not of the journal, so filling it in is the caller's
	// job.
	RepairedCount int `json:"repaired_count"`
	// LastToolName and LastToolErr describe the highest-Seq tool_result: the
	// last thing the run was doing, and how it failed if it failed.
	LastToolName string `json:"last_tool_name,omitempty"`
	LastToolErr  string `json:"last_tool_err,omitempty"`
	// LastGoal is the goal carried by the highest-Seq run_started record.
	LastGoal string `json:"last_goal,omitempty"`
	// InterruptReason is why the run stopped, when a record says so: the Output
	// of an interrupted record (the sink stores the reason there) or, if there
	// was none, the Err of a crashed record. Empty for a run killed too quickly
	// to write either — which is itself the finding.
	InterruptReason string `json:"interrupt_reason,omitempty"`
	// Todos is the snapshot of the highest-Seq todos record: the work the run
	// believed it had left undone. Nil when no snapshot was taken.
	Todos []TodoState `json:"todos,omitempty"`
	// LastSeq is the highest Seq across every record, and LastTS the timestamp
	// stamped on that record — the journal's position and moment of death.
	LastSeq int64  `json:"last_seq"`
	LastTS  string `json:"last_ts,omitempty"`
}

// Analyze folds journal records into a Report.
//
// It is ORDER-INDEPENDENT: callers may hand it records in any order (a merged
// or filtered slice, a replayed tail, a hand-built fixture), so every "last"
// below — the last committed turn, the last tool result, the last todo
// snapshot, the last run_started, the last record of any child's lifecycle, the
// journal's high-water mark — is chosen by the HIGHEST Seq and never by slice
// position. Seq is a monotonic total order that Open reseeds on reopen, so it
// survives a restart; slice position stops meaning anything as soon as a caller
// filters. Ties (a fixture whose records
// all carry Seq 0) fall back to the later slice position, which is the append
// order of an intact journal.
//
// A nil or empty slice yields the zero Report: "nothing recorded" is a valid
// answer and must not panic.
func Analyze(records []Record) Report {
	var rep Report
	if len(records) == 0 {
		return rep
	}

	// One candidate per "latest of its kind", each paired with the Seq it was
	// taken at so a later record can displace it. The *Seen flags exist because
	// Seq 0 is a legitimate value: without them, an incumbent at Seq 0 could not
	// tell "nothing yet" from "something at zero".
	var (
		turnSeq, toolSeq, startSeq, todosSeq, intSeq, crashSeq       int64
		turnSeen, toolSeen, startSeen, todosSeen, intSeen, crashSeen bool

		lastTurnIDs []string
		lastTodos   []TodoState
	)

	// abandoned holds the tool-call IDs that an interrupted or crashed record
	// named as known at the moment of death. They are subtracted from the
	// dangling set in a SEPARATE pass from tool results because they attest to
	// something different: a tool_result proves a call was ANSWERED, while an
	// interrupted/crashed record only proves the process had already reported
	// that call — and it is reported there, through InterruptReason. Listing it
	// here as well would count the same gap twice.
	abandoned := make(map[string]bool)

	// tails is the subagent pairing: for each child ID, the subagent record of
	// ANY kind that came last. One child's fate is decided by its latest word,
	// not by a tally, because the three kinds describe one lifecycle —
	// started, then optionally stalled, then finished — and a child ID reused by
	// a re-spawn (the counter restarts after a crash) is judged by its most
	// recent spawn like everything else here.
	tails := make(map[string]subagentTail)

	for _, r := range records {
		if rep.SessionID == "" && r.SessionID != "" {
			rep.SessionID = r.SessionID
		}
		// >= keeps the last of a tie, i.e. append order.
		if r.Seq >= rep.LastSeq {
			rep.LastSeq, rep.LastTS = r.Seq, r.TS
		}

		switch r.Kind {
		case RunKindFinished:
			rep.EndedCleanly = true

		case RunKindTurnCommitted:
			rep.TurnsCommitted++
			if !turnSeen || r.Seq >= turnSeq {
				turnSeen, turnSeq, lastTurnIDs = true, r.Seq, r.ToolCallIDs
			}

		case RunKindToolResult:
			rep.ToolResultsRecorded++
			if !toolSeen || r.Seq >= toolSeq {
				toolSeen, toolSeq = true, r.Seq
				rep.LastToolName, rep.LastToolErr = r.ToolName, r.Err
			}

		case RunKindSubagentFinished:
			rep.SubagentsFinished++
			noteSubagentTail(tails, r)

		case RunKindSubagentStarted, RunKindSubagentStalled:
			noteSubagentTail(tails, r)

		case RunKindStarted:
			if !startSeen || r.Seq >= startSeq {
				startSeen, startSeq = true, r.Seq
				rep.LastGoal = r.Goal
			}

		case RunKindTodos:
			if !todosSeen || r.Seq >= todosSeq {
				todosSeen, todosSeq, lastTodos = true, r.Seq, r.Todos
			}

		case RunKindInterrupted:
			markAbandoned(abandoned, r)
			// An orderly shutdown states its reason; the latest one wins, and an
			// empty Output never clobbers one that has text.
			if r.Output != "" && (!intSeen || r.Seq >= intSeq) {
				intSeen, intSeq = true, r.Seq
				rep.InterruptReason = r.Output
			}

		case RunKindCrashed:
			markAbandoned(abandoned, r)
			// Only used when no interrupted record carried a reason: a panic is
			// the noisier death, but the orderly record is the more precise one.
			if r.Err != "" && rep.InterruptReason == "" && (!crashSeen || r.Seq >= crashSeq) {
				crashSeen, crashSeq = true, r.Seq
				rep.InterruptReason = r.Err
			}
		}
	}

	// A crashed record can arrive BEFORE the interrupted one in a journal whose
	// writer kept going after a recovered panic, so the crash reason is also
	// filled in after the loop when nothing set it.
	if rep.InterruptReason == "" {
		for _, r := range records {
			if r.Kind == RunKindCrashed && r.Err != "" {
				rep.InterruptReason = r.Err
			}
		}
	}

	// The children's fate, from the per-child tails. Whichever subagent record
	// came last IS the answer for that child:
	//
	//   - a started tail means nothing ever resolved it: no finished record and
	//     no stall, so the run died while the child was in flight. Its effects
	//     are already on disk and its result never reached the parent, which is
	//     the finding worth printing.
	//   - a stalled tail means the watchdog stopped it on purpose. That is a
	//     different fact from "still running" — it is known-stopped, with a
	//     reason in Err — so it is counted here and NOT as unfinished.
	//   - a finished tail needs no counter: SubagentsFinished already counts the
	//     records, and a child that stalled and then still unwound to report is
	//     exactly the case the tail rule exists to get right.
	for _, tail := range tails {
		switch tail.kind {
		case RunKindSubagentStarted:
			rep.SubagentsUnfinished++
		case RunKindSubagentStalled:
			rep.SubagentsStalled++
		}
	}

	// Copied, not aliased: a Report is handed to renderers and encoders that
	// must not be able to edit the records they were derived from.
	if todosSeen && len(lastTodos) > 0 {
		rep.Todos = append([]TodoState(nil), lastTodos...)
	}

	if turnSeen {
		// Second pass, by Seq again: which of that turn's calls were answered at
		// or after it. "At or after" is what stops an earlier turn's result for
		// a reused ID from standing in for this one.
		answered := make(map[string]bool)
		for _, r := range records {
			if r.Kind == RunKindToolResult && r.ToolCallID != "" && r.Seq >= turnSeq {
				answered[r.ToolCallID] = true
			}
		}
		seen := make(map[string]bool, len(lastTurnIDs))
		for _, id := range lastTurnIDs {
			if id == "" || seen[id] || answered[id] || abandoned[id] {
				continue
			}
			seen[id] = true
			rep.DanglingToolCalls = append(rep.DanglingToolCalls, id)
		}
	}

	return rep
}

// markAbandoned records the tool-call IDs an interrupted or crashed record knew
// about — in either the single or the plural field, since which one is set
// depends on the call site — so they are not also reported as dangling.
func markAbandoned(set map[string]bool, r Record) {
	if r.ToolCallID != "" {
		set[r.ToolCallID] = true
	}
	for _, id := range r.ToolCallIDs {
		if id != "" {
			set[id] = true
		}
	}
}

// subagentTail is what became of one child ID: the kind of the latest subagent
// record that named it, and the Seq that record carried.
type subagentTail struct {
	seq  int64
	kind string
}

// noteSubagentTail folds one subagent record into the per-child tails.
//
// "Latest" means the highest Seq, with ties broken by slice position (>=), the
// same rule Analyze applies to every other last-of-a-kind — so the answer is
// unchanged when a caller hands it a filtered, merged or shuffled slice, and an
// intact journal still answers "the record appended last wins".
//
// A record with an empty ChildID is dropped rather than filed under "": a record
// that names no child cannot be paired with a spawn, and merging every such
// record into one imaginary child would invent a finding the journal does not
// make.
func noteSubagentTail(tails map[string]subagentTail, r Record) {
	if r.ChildID == "" {
		return
	}
	prev, ok := tails[r.ChildID]
	if !ok || r.Seq >= prev.seq {
		tails[r.ChildID] = subagentTail{seq: r.Seq, kind: r.Kind}
	}
}

// CrashedToolCallNote is the body of every tool result Repair synthesises. It
// says what actually happened — the call was cut off, its effects are unknown —
// because the model reading it must decide whether to repeat the call, and a
// confident fake result ("no output") would invite it to.
const CrashedToolCallNote = "[recovery] this tool call was interrupted by a process crash before returning a result; its side effects may or may not have happened — re-verify before repeating it."

// Repair makes a crash-truncated OpenAI-format history resumable again.
//
// Every assistant message carrying ToolCalls must be followed by one
// role:"tool" message per tool_call ID; a history truncated mid-turn
// violates that and OpenAI-compatible backends answer HTTP 400, which is
// why -continue is unusable after a crash. Repair synthesises a tool
// result for each uncovered call.
//
// Idempotent: the coverage test is purely "does a role:tool message with
// this ToolCallID already exist in this turn", so a synthesised result
// satisfies it and Repair(Repair(h,r),r) == Repair(h,r).
//
// report is accepted so callers can thread the Analyze output through and
// compare rep.RepairedCount with the returned count, but it is DELIBERATELY
// not consulted for which calls are missing: report.DanglingToolCalls is
// derived from the journal, which only remembers the LAST committed turn and
// only what the dead process got around to writing, while the history is the
// thing about to be sent to the backend and is complete for every turn. A
// history gap the journal never saw is still a 400, so the history is the
// source of truth here — keeping it that way is what stops the two functions
// from agreeing on a broken request.
//
// The caller's slice and messages are never mutated: the result is a fresh
// slice with the original messages copied in by value (their ToolCalls
// backing arrays stay shared but are only ever read) and brand-new messages
// inserted for the gaps.
func Repair(history []client.ChatMessage, report Report) ([]client.ChatMessage, int) {
	out := make([]client.ChatMessage, 0, len(history))
	repaired := 0
	_ = report // the history, not report.DanglingToolCalls, is the source of truth

	for i := 0; i < len(history); i++ {
		m := history[i]
		if m.Role != "assistant" || len(m.ToolCalls) == 0 {
			out = append(out, m)
			continue
		}

		// The calls this turn declared, in declaration order, empty and
		// duplicate IDs dropped: an ID declared twice needs one result, and
		// an empty one could never be matched by a tool message.
		declared := make([]string, 0, len(m.ToolCalls))
		isDeclared := make(map[string]bool, len(m.ToolCalls))
		for _, tc := range m.ToolCalls {
			if tc.ID == "" || isDeclared[tc.ID] {
				continue
			}
			isDeclared[tc.ID] = true
			declared = append(declared, tc.ID)
		}

		// Scan forward to the end of this turn — the FIRST message whose role is
		// not tool — for what was already answered. lastResult is the index of
		// the turn's final tool result, i.e. where new results belong so they
		// stay adjacent to the assistant message that asked. Stopping at any
		// non-tool role (not merely at the next assistant message) is what keeps
		// a user message from being swept into the turn's block and duplicated
		// by the append below.
		covered := make(map[string]bool, len(declared))
		lastResult := i
		for j := i + 1; j < len(history) && history[j].Role == "tool"; j++ {
			lastResult = j
			if id := history[j].ToolCallID; id != "" && isDeclared[id] {
				covered[id] = true
			}
		}

		out = append(out, history[i:lastResult+1]...)
		for _, id := range declared {
			if covered[id] {
				continue
			}
			out = append(out, client.ChatMessage{
				Role:       "tool",
				ToolCallID: id,
				Content:    client.TextContent(CrashedToolCallNote),
			})
			repaired++
		}
		i = lastResult
	}

	return out, repaired
}
