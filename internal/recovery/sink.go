package recovery

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf8"

	"late/internal/common"
)

// Budgets the journal does not declare itself. The three text payloads with a
// documented on-disk meaning (goal, output, result) live in journal.go next to
// Record; these bound the payloads the sink alone shapes. They are exported so
// callers and tests assert against the same numbers instead of restating them.
const (
	// RecordErrBudget bounds a formatted error — a tool failure or a panic
	// value — which reports print inline and which therefore must stay short.
	RecordErrBudget = 500
	// RecordTodoTextBudget bounds one todo item's text. Todos are model-written
	// and short; the cap exists for the pathological item.
	RecordTodoTextBudget = 200
	// RecordTodoMaxEntries caps how many items one todos snapshot carries. A
	// real plan is under 30; the cap stops a runaway model turn from writing a
	// megabyte of list into a single journal line.
	RecordTodoMaxEntries = 200
)

// Checkpointer turns live program events into journal records. It is the
// implementation of the consumer interface declared as session.RecoverySink —
// declared THERE, not here, because internal/recovery must not import
// internal/session (session is imported by tui/executor/config and any arrow
// back would close a cycle). The interface is duplicated below as a
// compile-time assertion instead.
//
// Every method is safe to call on a nil *Checkpointer and on one whose Journal
// is nil, and every method swallows the journal's error: the sink is a
// best-effort hint channel bolted onto commit paths that already succeeded, and
// a journal that cannot be written must never change what the agent does next
// or surface as a tool error. (This is why the methods return nothing.)
//
// A session that never opened a journal — no data dir, a failed Open, a test —
// holds NewCheckpointer(nil) == nil and behaves exactly as it did before
// journals existed.
type Checkpointer struct {
	j *Journal
}

// sessionRecoverySink mirrors session.RecoverySink EXACTLY. It is declared
// locally rather than imported: session depends on client/common/tool and is in
// turn imported by executor, tui and cmd/late, so internal/recovery importing
// session would create an import cycle. THE TWO DECLARATIONS MUST STAY IN
// LOCKSTEP — if a method is added, renamed or retyped on one side, add it to
// the other or this assertion silently stops covering the real interface. The
// payloads are shared types (common.TodoItem) rather than lookalikes, so the
// signature can only drift on the method set itself.
type sessionRecoverySink interface {
	TurnCommitted(toolCallIDs []string, historyLen int)
	ToolResult(toolCallID, toolName, result string, toolErr error)
	SubagentStarted(childID, agentType, goal string)
	SubagentFinished(childID, agentType, output string, runErr error)
	SubagentStalled(childID, agentType, reason string)
	Todos(items []common.TodoItem)
}

var _ sessionRecoverySink = (*Checkpointer)(nil)

// NewCheckpointer returns a sink writing to j. It returns nil when j is nil so
// that the "journal failed to open" path can be written
// `sess.SetRecoverySink(recovery.NewCheckpointer(cj))` unconditionally: nil is a
// valid no-op sink (every method is nil-receiver guarded), and the session's
// own accessor keeps a nil interface out of the field anyway.
//
// Note the Go subtlety this relies on: a nil *Checkpointer stored in a
// session.RecoverySink is a NON-nil interface holding a nil pointer. That is
// harmless here precisely because no method dereferences without a guard, and
// it is why session.RecoverySink()'s noop is a separate defence rather than a
// redundant one.
func NewCheckpointer(j *Journal) *Checkpointer {
	if j == nil {
		return nil
	}
	return &Checkpointer{j: j}
}

// LastSeq returns the sequence number of the last record this sink wrote (or of
// the last record found when the journal was opened). Nil-safe (0). cmd/late
// persists it into projectmem.State.LastJournalSeq, which is what lets a resume
// tell "no new journal activity" from "the journal moved on".
func (c *Checkpointer) LastSeq() int64 {
	if c == nil {
		return 0
	}
	return c.j.LastSeq()
}

// sessionID derives the session ID from the journal's own file name — the only
// source the sink has for the field on kinds that do not carry it as an
// argument. A hand-built Checkpointer (a Journal with no path) yields "", which
// the Record omits, rather than inventing an ID from a foreign file name.
func (c *Checkpointer) sessionID() string {
	if c == nil || c.j == nil {
		return ""
	}
	base := filepath.Base(c.j.Path())
	if base == "" || base == "." || base == "/" {
		return ""
	}
	id := strings.TrimSuffix(base, journalSuffix)
	if id == base {
		return ""
	}
	return id
}

// append is the single write path: it fills SessionID and drops the (already
// truncated) record. Errors are discarded on purpose — see the type doc.
func (c *Checkpointer) append(r Record) {
	if c == nil || c.j == nil {
		return
	}
	if r.SessionID == "" {
		r.SessionID = c.sessionID()
	}
	_ = c.j.Append(r)
}

// RunStarted records the beginning of a run: the working dir is the project
// root `late recover -project` filters on, and historyLen is the length the run
// resumed from. historyPath is the session history file the run is writing to —
// it may be "" for a run that has not chosen a history file yet, and journals
// written before this field existed simply decode with HistoryPath == "" (the
// omitempty tag keeps those old files byte-identical). Not part of the session
// interface — only the process entry point knows a run started.
func (c *Checkpointer) RunStarted(sessionID, workingDir, historyPath string, historyLen int) {
	if c == nil || c.j == nil {
		return
	}
	c.append(Record{
		Kind:        RunKindStarted,
		SessionID:   sessionID,
		WorkingDir:  truncBytes(workingDir, RecordGoalBudget),
		HistoryPath: historyPath,
		HistoryLen:  historyLen,
	})
}

// RunFinished marks a clean end of run. A journal whose last kind is
// RunKindFinished describes nothing to recover, which is the difference between
// "this session was killed" and "this session stopped" in a report.
func (c *Checkpointer) RunFinished(historyLen int) {
	c.append(Record{
		Kind:       RunKindFinished,
		HistoryLen: historyLen,
	})
}

// TurnCommitted records an assistant message with tool_calls that reached the
// history while none of its tool results have — the window a crash opens
// between the two commit sites in internal/executor. ToolCallIDs are copied so
// a caller re-slicing its own batch afterwards cannot edit the journalled
// record.
func (c *Checkpointer) TurnCommitted(toolCallIDs []string, historyLen int) {
	if c == nil || c.j == nil {
		return
	}
	var ids []string
	if len(toolCallIDs) > 0 {
		ids = append(make([]string, 0, len(toolCallIDs)), toolCallIDs...)
	}
	c.append(Record{
		Kind:        RunKindTurnCommitted,
		ToolCallIDs: ids,
		HistoryLen:  historyLen,
	})
}

// ToolResult records one tool call's outcome. A failure is journalled AS a
// failure (Err set, Result kept as the string the history received), because
// the fact `late recover` needs is which tool_call_ids already have their
// matching role:"tool" message — regardless of whether that message says
// "success" or "permission denied".
func (c *Checkpointer) ToolResult(toolCallID, toolName, result string, toolErr error) {
	if c == nil || c.j == nil {
		return
	}
	r := Record{
		Kind:       RunKindToolResult,
		ToolCallID: toolCallID,
		ToolName:   toolName,
		Result:     truncBytes(result, RecordResultBudget),
	}
	if toolErr != nil {
		r.Err = truncBytes(toolErr.Error(), RecordErrBudget)
	}
	c.append(r)
}

// SubagentStarted records a spawned child: ID, agent type and goal. It is one
// half of the pairing Analyze does (see reconcile.go): a child whose LAST
// subagent record is a started one — no later subagent_finished and no later
// subagent_stalled — is counted in Report.SubagentsUnfinished, which is what
// makes `late recover` report the child as still running with its work possibly
// partially applied.
func (c *Checkpointer) SubagentStarted(childID, agentType, goal string) {
	c.append(Record{
		Kind:      RunKindSubagentStarted,
		ChildID:   childID,
		AgentType: agentType,
		Goal:      truncBytes(goal, RecordGoalBudget),
	})
}

// SubagentStalled records that a child was stopped as stalled: it went quiet for
// longer than the operator's ceiling and was cancelled so its parent's turn
// could continue. The reason — which threshold tripped and what the child was
// doing — goes in Err, the field every other failure-ish kind already uses, so
// no new on-disk field is needed and journals written before this kind existed
// still parse unchanged.
//
// Like subagent_started it is NOT fsynced (see fsyncKind): the process is alive
// to write it, and the fsynced record of the same event — the tool result that
// hands the stall notice to the parent — follows it in the same turn. It resolves
// its child for Analyze: counted in Report.SubagentsStalled rather than
// Report.SubagentsUnfinished, because the child is known-stopped, not
// unknown-living. A later SubagentFinished for the same ID (a child that unwound
// and still reported) supersedes it.
func (c *Checkpointer) SubagentStalled(childID, agentType, reason string) {
	if c == nil || c.j == nil {
		return
	}
	r := Record{
		Kind:      RunKindSubagentStalled,
		ChildID:   childID,
		AgentType: agentType,
	}
	if reason != "" {
		r.Err = truncBytes(reason, RecordErrBudget)
	}
	c.append(r)
}

// SubagentFinished records a child's death and its final output — the string
// that otherwise exists only inside the runner closure in cmd/late, and the
// single most valuable fact the journal captures for a batch of children cut
// off part-way.
func (c *Checkpointer) SubagentFinished(childID, agentType, output string, runErr error) {
	if c == nil || c.j == nil {
		return
	}
	r := Record{
		Kind:      RunKindSubagentFinished,
		ChildID:   childID,
		AgentType: agentType,
		Output:    truncBytes(output, RecordOutputBudget),
	}
	if runErr != nil {
		r.Err = truncBytes(runErr.Error(), RecordErrBudget)
	}
	c.append(r)
}

// Todos snapshots the whole todo list; the last such record wins. The
// conversion from common.TodoItem (the tool-facing shape) to TodoState (the
// on-disk shape) happens here so that neither internal/tool nor
// internal/session has to know this package exists.
// An EMPTY snapshot writes nothing. Analyze treats the LAST todos record as
// the plan, so journalling an empty list silently erases the last real plan
// from every report derived from this journal — and the sink cannot tell
// "the plan was emptied" from "the provider has not loaded yet":
// len(GetTodos()) == 0 is exactly what a not-yet-loaded provider reports, so
// the erasure would be attributed to a routine call rather than to the one
// event that genuinely cleared the list. The absence of a record keeps the
// earlier snapshot the answer, which is the safe reading of both cases.
func (c *Checkpointer) Todos(items []common.TodoItem) {
	if c == nil || c.j == nil {
		return
	}
	if len(items) == 0 {
		return
	}
	c.append(Record{
		Kind:  RunKindTodos,
		Todos: todoStates(items),
	})
}

// Interrupted marks an orderly shutdown — SIGTERM/SIGHUP or the exit-time
// checkpoint. Its absence is the signal that the process did not die
// orderlily, so it is one of the fsynced kinds: written at the moment of
// death, it would die with the process otherwise.
func (c *Checkpointer) Interrupted(reason string) {
	c.append(Record{
		Kind:   RunKindInterrupted,
		Output: truncBytes(reason, RecordOutputBudget),
	})
}

// Crashed journalls an unrecovered panic before it is re-raised. The record
// splits in two: Err carries the panic value (short, always present, the thing
// a report prints), and Output carries the first stack frame — the one piece of
// location information a dead process cannot otherwise provide. runtime.Stack's
// own first line names only the goroutine state, so the following non-empty
// line is the interesting one; the whole goroutine dump would blow the budget
// on a deep stack and `late recover` prints one line of it.
//
// Both fields are truncated on a rune boundary: the panic value can carry
// arbitrary UTF-8, and json.Marshal would turn a split rune into U+FFFD.
func (c *Checkpointer) Crashed(v any) {
	if c == nil || c.j == nil {
		return
	}
	c.append(Record{
		Kind:   RunKindCrashed,
		Err:    truncBytes(fmt.Sprintf("%v", v), RecordErrBudget),
		Output: truncBytes(firstStackFrame(), RecordOutputBudget),
	})
}

// firstStackFrame returns the FILE line of the panicking goroutine's first
// frame that is not this package's own recorder, or "" when the stack cannot be
// read or holds no frame. It is deliberately one line: the cost is a 4 KiB
// buffer and a short walk, taken only on the crash path.
//
// Returning the FILE line rather than the function line is what makes the
// recorded frame name the PANICKING CALL SITE instead of the recorder: the
// function line of the frame below Crashed is
// "late/internal/recovery.firstStackFrame(...)" — the helper describing itself —
// while the tab-indented line beneath it is the caller's
// "…/internal/recovery/sink.go:NN". runtime.Stack alternates the two, so the
// frames are walked in pairs: a non-indented, non-"goroutine" line is a frame
// header, and the indented line after it is its file. A header naming this
// package's recorder (firstStackFrame or recovery.(*Checkpointer)) is skipped
// TOGETHER WITH ITS FILE LINE, so the answer is the first user frame.
func firstStackFrame() string {
	buf := make([]byte, 4096)
	n := runtime.Stack(buf, false)
	if n == 0 {
		return ""
	}
	lines := strings.Split(string(buf[:n]), "\n")
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		// The "goroutine N [running]:" header and every indented file line are
		// not frame headers; only an unindented, non-header line is one.
		if line == "" || strings.HasPrefix(line, "goroutine ") || strings.HasPrefix(line, "\t") {
			continue
		}
		// i is a frame header. Its file line is the indented line below it.
		var file string
		if i+1 < len(lines) {
			if next := lines[i+1]; strings.HasPrefix(next, "\t") {
				file = strings.TrimSpace(next)
			}
		}
		if strings.Contains(line, "firstStackFrame") ||
			strings.Contains(line, "recovery.(*Checkpointer)") {
			// Skip this recorder frame AND its file line.
			i++
			continue
		}
		if file != "" {
			return file
		}
		// No file line followed (a truncated buffer): the header itself is
		// still better than nothing, and still within budget.
		return strings.TrimSpace(line)
	}
	return ""
}

// todoStates converts and shapes a todo snapshot: at most RecordTodoMaxEntries
// items (the FIRST ones — a truncated plan still shows where work resumed) and
// RecordTodoTextBudget bytes each, in the caller's order with the Done flags
// intact.
func todoStates(items []common.TodoItem) []TodoState {
	if len(items) == 0 {
		return nil
	}
	if len(items) > RecordTodoMaxEntries {
		items = items[:RecordTodoMaxEntries]
	}
	out := make([]TodoState, len(items))
	for i, it := range items {
		out[i] = TodoState{
			Text: truncBytes(it.Text, RecordTodoTextBudget),
			Done: it.Done,
		}
	}
	return out
}

// truncBytes truncates s to at most max BYTES without ever splitting a
// multi-byte rune, appending "..." when it cut. Semantics follow
// internal/projectmem's local copy (itself copied from the unexported
// session.truncateUTF8), with the rune walk written against byte widths so the
// cut lands on a boundary even when the input has no runes near the limit.
//
// The ellipsis is reserved INSIDE the budget, never appended past it; when max
// leaves no room for marker plus at least one rune the result is empty rather
// than over-budget. Invalid UTF-8 stops the walk instead of being rounded up:
// the journal prefers losing the tail of a corrupt payload to emitting a line
// json.Marshal would rewrite with replacement characters.
func truncBytes(s string, max int) string {
	const ellipsis = "..."
	if max <= 0 || s == "" {
		return ""
	}
	if len(s) <= max {
		return s
	}
	limit := max - len(ellipsis)
	if limit <= 0 {
		return ""
	}
	cut := 0
	for cut < limit {
		r, size := utf8.DecodeRuneInString(s[cut:])
		if r == utf8.RuneError && size <= 1 {
			break
		}
		if cut+size > limit {
			break
		}
		cut += size
	}
	return s[:cut] + ellipsis
}
