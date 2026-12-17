package recovery

import (
	"fmt"
	"reflect"
	"testing"

	"late/internal/client"
)

// rcRec builds a record whose Seq is a REAL journal position: Analyze picks
// every "latest of its kind" by the highest Seq and never by slice position, so
// a fixture of all-zero Seqs proves only that the tie-break happens to be
// append order — it cannot tell the two rules apart.
func rcRec(seq int64, kind string) Record {
	return Record{Seq: seq, Kind: kind}
}

// rcWith stamps an ID on every record so a comparison that forgot SessionID
// still fails loudly instead of agreeing by accident.
func rcWith(id string, recs ...Record) []Record {
	for i := range recs {
		if recs[i].SessionID == "" {
			recs[i].SessionID = id
		}
	}
	return recs
}

// rcCopy deep-copies a record slice — including the slices hanging off each
// record — so an expectation cannot be edited by the function under test, and
// so a caller-mutation check cannot be satisfied by shared backing arrays.
func rcCopy(in []Record) []Record {
	if in == nil {
		return nil
	}
	out := make([]Record, len(in))
	for i, r := range in {
		out[i] = r
		if r.ToolCallIDs != nil {
			out[i].ToolCallIDs = append([]string(nil), r.ToolCallIDs...)
		}
		if r.Todos != nil {
			out[i].Todos = append([]TodoState(nil), r.Todos...)
		}
	}
	return out
}

// rcRotations returns every rotation of s. A rotation is a deterministic,
// order-independent permutation that also puts each record FIRST, which is the
// interesting case for code that initialises a candidate on first sight.
func rcRotations(in []Record) [][]Record {
	outs := make([][]Record, 0, len(in))
	for k := range in {
		rot := make([]Record, 0, len(in))
		rot = append(rot, in[k:]...)
		rot = append(rot, in[:k]...)
		outs = append(outs, rot)
	}
	return outs
}

// rcReversed returns a reversed copy, and the input untouched.
func rcReversed(in []Record) []Record {
	out := make([]Record, 0, len(in))
	for i := len(in) - 1; i >= 0; i-- {
		out = append(out, in[i])
	}
	return out
}

// rcSortBySeq returns a copy sorted by descending Seq: order-independence means
// the answer survives the worst permutation, not only a rotation.
func rcSortBySeqDesc(in []Record) []Record {
	out := rcCopy(in)
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].Seq > out[j-1].Seq; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// rcCrashJournal is a journal mid-ruin: a run started, two turns committed,
// three of the results landed, a child started and never finished, a todo
// snapshot taken, and no run_finished — because there was no orderly end.
func rcCrashJournal() []Record {
	return rcWith("sess-crash",
		Record{Seq: 1, Kind: RunKindStarted, Goal: "do the thing", WorkingDir: "/work"},
		Record{Seq: 2, Kind: RunKindTurnCommitted, ToolCallIDs: []string{"a"}},
		Record{Seq: 3, Kind: RunKindToolResult, ToolCallID: "a", ToolName: "read"},
		Record{Seq: 4, Kind: RunKindSubagentStarted, ChildID: "c1", AgentType: "scout"},
		Record{Seq: 5, Kind: RunKindTurnCommitted, ToolCallIDs: []string{"b", "c"}},
		Record{Seq: 6, Kind: RunKindToolResult, ToolCallID: "b", ToolName: "bash"},
		Record{Seq: 7, Kind: RunKindTodos, Todos: []TodoState{{Text: "unfinished", Done: false}}},
		Record{Seq: 8, Kind: RunKindToolResult, ToolCallID: "c", ToolName: "write"},
		Record{Seq: 9, Kind: RunKindSubagentFinished, ChildID: "c1", Output: "found 3"},
	)
}

// TestAnalyzeEmptyIsZeroReport pins that "nothing recorded" is a valid answer
// rather than a panic.
func TestAnalyzeEmptyIsZeroReport(t *testing.T) {
	if got := Analyze(nil); !reflect.DeepEqual(got, Report{}) {
		t.Errorf("Analyze(nil) = %+v, want the zero Report", got)
	}
	if got := Analyze([]Record{}); !reflect.DeepEqual(got, Report{}) {
		t.Errorf("Analyze([]Record{}) = %+v, want the zero Report", got)
	}
	if got := Analyze(nil).DanglingToolCalls; got != nil {
		t.Errorf("Analyze(nil).DanglingToolCalls = %q, want nil", got)
	}
	if got := Analyze(nil).Todos; got != nil {
		t.Errorf("Analyze(nil).Todos = %+v, want nil", got)
	}
}

// rcCase pairs a journal with the report it must always produce, however its
// records are shuffled.
type rcCase struct {
	name  string
	recs  []Record
	want  Report
	skip  []string // fields not to compare (a fixture that does not pin them)
	slice []string // slice fields to compare (Report has uncomparable slices)
}

func (c rcCase) check(t *testing.T, got Report, perm string) {
	t.Helper()

	if c.want.SessionID != "" && got.SessionID != c.want.SessionID {
		// SessionID is documented as the FIRST non-empty one, so a permutation
		// legitimately changes it; a permutation must never lose it entirely.
		if got.SessionID == "" {
			t.Errorf("SessionID lost under %s: got \"\", want %q", perm, c.want.SessionID)
		}
	}
	if got.EndedCleanly != c.want.EndedCleanly {
		t.Errorf("EndedCleanly = %v, want %v under %s", got.EndedCleanly, c.want.EndedCleanly, perm)
	}
	if got.TurnsCommitted != c.want.TurnsCommitted {
		t.Errorf("TurnsCommitted = %d, want %d under %s", got.TurnsCommitted, c.want.TurnsCommitted, perm)
	}
	if got.ToolResultsRecorded != c.want.ToolResultsRecorded {
		t.Errorf("ToolResultsRecorded = %d, want %d under %s", got.ToolResultsRecorded, c.want.ToolResultsRecorded, perm)
	}
	if got.SubagentsFinished != c.want.SubagentsFinished {
		t.Errorf("SubagentsFinished = %d, want %d under %s", got.SubagentsFinished, c.want.SubagentsFinished, perm)
	}
	if got.SubagentsUnfinished != c.want.SubagentsUnfinished {
		t.Errorf("SubagentsUnfinished = %d, want %d under %s", got.SubagentsUnfinished, c.want.SubagentsUnfinished, perm)
	}
	if got.SubagentsStalled != c.want.SubagentsStalled {
		t.Errorf("SubagentsStalled = %d, want %d under %s", got.SubagentsStalled, c.want.SubagentsStalled, perm)
	}
	if got.LastSeq != c.want.LastSeq {
		t.Errorf("LastSeq = %d, want %d under %s (the high-water mark is a maximum, not the last element)", got.LastSeq, c.want.LastSeq, perm)
	}
	for _, f := range c.slice {
		switch f {
		case "DanglingToolCalls":
			if !reflect.DeepEqual(got.DanglingToolCalls, c.want.DanglingToolCalls) {
				t.Errorf("DanglingToolCalls = %q, want %q under %s", got.DanglingToolCalls, c.want.DanglingToolCalls, perm)
			}
		case "Todos":
			if !reflect.DeepEqual(got.Todos, c.want.Todos) {
				t.Errorf("Todos = %+v, want %+v under %s", got.Todos, c.want.Todos, perm)
			}
		default:
			t.Errorf("test bug: unknown slice field %q", f)
		}
	}
	if !contains(c.skip, "LastTool") && (got.LastToolName != c.want.LastToolName || got.LastToolErr != c.want.LastToolErr) {
		t.Errorf("LastToolName/Err = %q/%q, want %q/%q under %s", got.LastToolName, got.LastToolErr, c.want.LastToolName, c.want.LastToolErr, perm)
	}
	if !contains(c.skip, "LastGoal") && got.LastGoal != c.want.LastGoal {
		t.Errorf("LastGoal = %q, want %q under %s", got.LastGoal, c.want.LastGoal, perm)
	}
	if !contains(c.skip, "InterruptReason") && got.InterruptReason != c.want.InterruptReason {
		t.Errorf("InterruptReason = %q, want %q under %s", got.InterruptReason, c.want.InterruptReason, perm)
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// TestAnalyzeIsOrderIndependent is the whole point of folding by Seq: a caller
// may hand Analyze a filtered, merged or replayed slice, and slice position
// stops meaning anything the moment it does. Every case is fed forwards,
// reversed, sorted by descending Seq and rotated through every position.
func TestAnalyzeIsOrderIndependent(t *testing.T) {
	cases := []rcCase{
		{
			name: "crash mid turn, last turn half answered",
			recs: rcCrashJournal(),
			want: Report{
				SessionID: "sess-crash", TurnsCommitted: 2, ToolResultsRecorded: 3,
				SubagentsFinished: 1, LastSeq: 9, LastTS: "",
				LastToolName: "write", LastGoal: "do the thing",
				// The journal's only todos record (Seq 7) is the snapshot the
				// report must carry: the last one wins.
				Todos: []TodoState{{Text: "unfinished", Done: false}},
			},
			slice: []string{"DanglingToolCalls", "Todos"},
		},
		{
			name: "clean end of run",
			recs: rcWith("sess-clean",
				Record{Seq: 1, Kind: RunKindStarted, Goal: "g"},
				Record{Seq: 2, Kind: RunKindTurnCommitted, ToolCallIDs: []string{"x"}},
				Record{Seq: 3, Kind: RunKindToolResult, ToolCallID: "x", ToolName: "read"},
				Record{Seq: 4, Kind: RunKindFinished},
			),
			want: Report{SessionID: "sess-clean", EndedCleanly: true, TurnsCommitted: 1,
				ToolResultsRecorded: 1, LastSeq: 4, LastToolName: "read", LastGoal: "g"},
		},
		{
			name: "interrupted run with a reason and a todo snapshot",
			recs: rcWith("sess-int",
				Record{Seq: 5, Kind: RunKindTodos, Todos: []TodoState{{Text: "later", Done: false}, {Text: "now", Done: true}}},
				Record{Seq: 6, Kind: RunKindInterrupted, Output: "signal: terminated"},
			),
			want: Report{SessionID: "sess-int", LastSeq: 6, InterruptReason: "signal: terminated",
				// The last todos record is the plan.
				Todos: []TodoState{{Text: "later", Done: false}, {Text: "now", Done: true}}},
			slice: []string{"Todos"},
		},
		{
			name: "crashed run: the panic value is the reason",
			recs: rcWith("sess-crashed",
				Record{Seq: 7, Kind: RunKindCrashed, Err: "index out of range", Output: "main.go:10 +0x20"},
			),
			want: Report{SessionID: "sess-crashed", LastSeq: 7, InterruptReason: "index out of range"},
		},
		{
			name: "last turn fully answered",
			recs: rcWith("sess-done",
				Record{Seq: 1, Kind: RunKindTurnCommitted, ToolCallIDs: []string{"p", "q"}},
				Record{Seq: 2, Kind: RunKindToolResult, ToolCallID: "p", ToolName: "read"},
				Record{Seq: 3, Kind: RunKindToolResult, ToolCallID: "q", ToolName: "read"},
			),
			want: Report{SessionID: "sess-done", TurnsCommitted: 1, ToolResultsRecorded: 2,
				LastSeq: 3, LastToolName: "read"},
			slice: []string{"DanglingToolCalls"},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			// The forward order is the reference; every permutation must equal it.
			ref := Analyze(rcCopy(tc.recs))
			tc.check(t, ref, "file order")

			perms := map[string][]Record{
				"reversed":       rcReversed(tc.recs),
				"seq descending": rcSortBySeqDesc(tc.recs),
			}
			for k, rot := range rcRotations(tc.recs) {
				perms[fmt.Sprintf("rotation %d", k)] = rot
			}
			for label, recs := range perms {
				if len(tc.recs) > 1 && reflect.DeepEqual(rcCopy(recs), tc.recs) && label != "reversed" {
					// A rotation of a 1-element journal is the same journal.
					continue
				}
				tc.check(t, Analyze(recs), label)
			}
		})
	}
}

// TestAnalyzeLatestOfEachKindBySeq feeds the candidates deliberately OUT OF
// ORDER with non-monotonic Seq, so a slice-position implementation and a
// highest-Seq implementation disagree.
func TestAnalyzeLatestOfEachKindBySeq(t *testing.T) {
	recs := rcWith("sess-latest",
		// Records arrive in a scrambled order, exactly as a merged or filtered
		// tail would.
		Record{Seq: 9, Kind: RunKindTodos, Todos: []TodoState{{Text: "the later snapshot", Done: false}}},
		Record{Seq: 3, Kind: RunKindStarted, Goal: "the latest goal"},
		Record{Seq: 1, Kind: RunKindStarted, Goal: "stale goal"},
		Record{Seq: 7, Kind: RunKindInterrupted, Output: ""},
		Record{Seq: 11, Kind: RunKindInterrupted, Output: "the latest reason"},
		Record{Seq: 4, Kind: RunKindInterrupted, Output: "stale reason"},
		Record{Seq: 6, Kind: RunKindToolResult, ToolCallID: "old", ToolName: "stale tool"},
		Record{Seq: 12, Kind: RunKindToolResult, ToolCallID: "newest", ToolName: "the latest tool", Err: "and its error"},
		Record{Seq: 2, Kind: RunKindTodos, Todos: []TodoState{{Text: "stale snapshot", Done: true}}},
		Record{Seq: 10, Kind: RunKindTurnCommitted, ToolCallIDs: []string{"id-old-a", "id-new-a"}},
		Record{Seq: 5, Kind: RunKindTurnCommitted, ToolCallIDs: []string{"id-stale"}},
	)

	wantByPerm := Report{
		TurnsCommitted: 2, ToolResultsRecorded: 2, LastSeq: 12,
		LastToolName: "the latest tool", LastToolErr: "and its error",
		LastGoal: "the latest goal", InterruptReason: "the latest reason",
		Todos:             []TodoState{{Text: "the later snapshot", Done: false}},
		DanglingToolCalls: []string{"id-old-a", "id-new-a"},
	}

	perms := map[string][]Record{
		"file order":       recs,
		"reversed":         rcReversed(recs),
		"seq descending":   rcSortBySeqDesc(recs),
		"sorted ascending": rcReverseOf(rcSortBySeqDesc(recs)),
	}
	for k, rot := range rcRotations(recs) {
		perms[fmt.Sprintf("rotation %d", k)] = rot
	}

	for label, perm := range perms {
		got := Analyze(perm)
		if got.LastGoal != wantByPerm.LastGoal {
			t.Errorf("LastGoal = %q, want %q under %s", got.LastGoal, wantByPerm.LastGoal, label)
		}
		if got.LastToolName != wantByPerm.LastToolName || got.LastToolErr != wantByPerm.LastToolErr {
			t.Errorf("LastToolName/Err = %q/%q, want %q/%q under %s", got.LastToolName, got.LastToolErr, wantByPerm.LastToolName, wantByPerm.LastToolErr, label)
		}
		if got.InterruptReason != wantByPerm.InterruptReason {
			t.Errorf("InterruptReason = %q, want %q under %s", got.InterruptReason, wantByPerm.InterruptReason, label)
		}
		if !reflect.DeepEqual(got.Todos, wantByPerm.Todos) {
			t.Errorf("Todos = %+v, want %+v under %s (the highest-Seq todos snapshot must win)", got.Todos, wantByPerm.Todos, label)
		}
		if !reflect.DeepEqual(got.DanglingToolCalls, wantByPerm.DanglingToolCalls) {
			t.Errorf("DanglingToolCalls = %q, want %q under %s (the highest-Seq turn_committed must win)", got.DanglingToolCalls, wantByPerm.DanglingToolCalls, label)
		}
		if got.LastSeq != wantByPerm.LastSeq {
			t.Errorf("LastSeq = %d, want %d under %s", got.LastSeq, wantByPerm.LastSeq, label)
		}
		if got.TurnsCommitted != wantByPerm.TurnsCommitted || got.ToolResultsRecorded != wantByPerm.ToolResultsRecorded {
			t.Errorf("Turns/Results = %d/%d, want %d/%d under %s", got.TurnsCommitted, got.ToolResultsRecorded, wantByPerm.TurnsCommitted, wantByPerm.ToolResultsRecorded, label)
		}
	}
}

func rcReverseOf(in []Record) []Record { return rcReversed(in) }

// TestAnalyzeEndedCleanly pins that EndedCleanly reports exactly the presence
// of a run_finished record — nothing else about the journal's shape may set or
// clear it.
func TestAnalyzeEndedCleanly(t *testing.T) {
	t.Run("only a run_finished sets it", func(t *testing.T) {
		if got := Analyze(rcWith("s", Record{Seq: 1, Kind: RunKindFinished})); !got.EndedCleanly {
			t.Error("EndedCleanly = false, want true for a run_finished record")
		}
	})

	t.Run("every other kind leaves it false", func(t *testing.T) {
		for _, kind := range []string{RunKindStarted, RunKindTurnCommitted, RunKindToolResult,
			RunKindSubagentStarted, RunKindSubagentFinished, RunKindTodos,
			RunKindInterrupted, RunKindCrashed} {
			if got := Analyze(rcWith("s", Record{Seq: 1, Kind: kind})); got.EndedCleanly {
				t.Errorf("EndedCleanly = true for kind %q alone, want false: only run_finished proves a clean end", kind)
			}
		}
	})

	t.Run("a run_finished in the middle still counts", func(t *testing.T) {
		// A journal whose LAST kind is not run_finished still describes a run
		// that ended cleanly once and started again; the field reports presence.
		recs := rcWith("s",
			Record{Seq: 1, Kind: RunKindCrashed, Err: "boom"},
			Record{Seq: 2, Kind: RunKindFinished},
			Record{Seq: 3, Kind: RunKindStarted, Goal: "second run"},
		)
		for label, perm := range map[string][]Record{"file order": recs, "reversed": rcReversed(recs)} {
			if got := Analyze(perm); !got.EndedCleanly {
				t.Errorf("EndedCleanly = false under %s, want true", label)
			}
		}
	})

	t.Run("an empty journal leaves it false", func(t *testing.T) {
		if got := Analyze(nil); got.EndedCleanly {
			t.Error("EndedCleanly = true for an empty journal, want false")
		}
	})
}

// TestAnalyzeDanglingToolCalls covers the gap that makes the next request 400.
func TestAnalyzeDanglingToolCalls(t *testing.T) {
	t.Run("the unanswered calls of the last turn", func(t *testing.T) {
		recs := rcWith("sess-dangling",
			Record{Seq: 1, Kind: RunKindTurnCommitted, ToolCallIDs: []string{"a", "b", "c"}},
			Record{Seq: 2, Kind: RunKindToolResult, ToolCallID: "a", ToolName: "read"},
			Record{Seq: 3, Kind: RunKindToolResult, ToolCallID: "b", ToolName: "bash"},
		)
		for label, perm := range rcAllPerms(recs) {
			got := Analyze(perm)
			if want := []string{"c"}; !reflect.DeepEqual(got.DanglingToolCalls, want) {
				t.Errorf("DanglingToolCalls = %q, want %q under %s", got.DanglingToolCalls, want, label)
			}
		}
	})

	t.Run("no turn_committed at all means nil", func(t *testing.T) {
		recs := rcWith("sess-none",
			Record{Seq: 1, Kind: RunKindStarted, Goal: "g"},
			Record{Seq: 2, Kind: RunKindToolResult, ToolCallID: "ghost", ToolName: "read"},
			Record{Seq: 3, Kind: RunKindSubagentFinished, ChildID: "c1"},
			Record{Seq: 4, Kind: RunKindTodos, Todos: []TodoState{{Text: "t"}}},
		)
		for label, perm := range rcAllPerms(recs) {
			if got := Analyze(perm).DanglingToolCalls; got != nil {
				t.Errorf("DanglingToolCalls = %q, want nil with no turn_committed record under %s", got, label)
			}
		}
	})

	t.Run("a failed tool result still answers its call", func(t *testing.T) {
		// The fact `late recover` needs is which call has its role:"tool"
		// message — "permission denied" is still a message.
		recs := rcWith("sess-failed",
			Record{Seq: 1, Kind: RunKindTurnCommitted, ToolCallIDs: []string{"a", "b"}},
			Record{Seq: 2, Kind: RunKindToolResult, ToolCallID: "a", ToolName: "bash", Err: "exit status 1"},
			Record{Seq: 3, Kind: RunKindToolResult, ToolCallID: "b", ToolName: "bash"},
		)
		if got := Analyze(recs).DanglingToolCalls; got != nil {
			t.Errorf("DanglingToolCalls = %q, want nil: a failed result is still a result", got)
		}
	})

	t.Run("an earlier turn's result for a reused id does not count", func(t *testing.T) {
		recs := rcWith("sess-reused",
			Record{Seq: 1, Kind: RunKindTurnCommitted, ToolCallIDs: []string{"dup"}},
			Record{Seq: 2, Kind: RunKindToolResult, ToolCallID: "dup", ToolName: "read"},
			Record{Seq: 3, Kind: RunKindTurnCommitted, ToolCallIDs: []string{"dup"}},
		)
		// The result predates the latest turn, so "at or after" leaves the call
		// open — which is what the doc promises.
		if got := Analyze(recs).DanglingToolCalls; !reflect.DeepEqual(got, []string{"dup"}) {
			t.Errorf("DanglingToolCalls = %q, want %q: a result from before the last turn must not stand in for it", got, []string{"dup"})
		}
	})

	t.Run("duplicates and blanks are reported once and never", func(t *testing.T) {
		recs := rcWith("sess-dup",
			Record{Seq: 1, Kind: RunKindTurnCommitted, ToolCallIDs: []string{"a", "a", "", "b"}},
		)
		if got := Analyze(recs).DanglingToolCalls; !reflect.DeepEqual(got, []string{"a", "b"}) {
			t.Errorf("DanglingToolCalls = %q, want %q", got, []string{"a", "b"})
		}
	})
}

// rcAllPerms returns the input plus its reverse plus every rotation.
func rcAllPerms(in []Record) map[string][]Record {
	perms := map[string][]Record{"file order": rcCopy(in), "reversed": rcReversed(in)}
	for k, rot := range rcRotations(in) {
		perms[fmt.Sprintf("rotation %d", k)] = rot
	}
	return perms
}

// TestAnalyzeTodosFromHighestSeqRecord: the last snapshot wins, and the caller
// gets a copy so a renderer cannot edit the records it was derived from.
func TestAnalyzeTodosFromHighestSeqRecord(t *testing.T) {
	recs := rcWith("sess-todos",
		Record{Seq: 9, Kind: RunKindTodos, Todos: []TodoState{{Text: "later item", Done: false}, {Text: "later done", Done: true}}},
		Record{Seq: 4, Kind: RunKindTodos, Todos: []TodoState{{Text: "earlier item", Done: true}}},
	)

	for label, perm := range rcAllPerms(recs) {
		want := []TodoState{{Text: "later item", Done: false}, {Text: "later done", Done: true}}
		if got := Analyze(perm).Todos; !reflect.DeepEqual(got, want) {
			t.Errorf("Todos = %+v, want %+v (the highest-Seq snapshot wins) under %s", got, want, label)
		}
	}

	t.Run("the snapshot is copied, not aliased", func(t *testing.T) {
		orig := rcCopy(recs)
		got := Analyze(recs)
		if len(got.Todos) > 0 {
			got.Todos[0].Text = "MUTATED"
		}
		if !reflect.DeepEqual(recs, orig) {
			t.Errorf("editing Report.Todos edited the records: %v", recs)
		}
	})

	t.Run("a later empty snapshot does not fabricate an earlier one", func(t *testing.T) {
		empty := rcWith("sess-empty",
			Record{Seq: 1, Kind: RunKindTodos, Todos: []TodoState{{Text: "kept?"}}},
			Record{Seq: 2, Kind: RunKindTodos},
		)
		if got := Analyze(empty).Todos; got != nil {
			t.Errorf("Todos = %+v, want nil: the winning snapshot is empty", got)
		}
	})
}

// ---------- Child fates: started -> (stalled)? -> finished ----------

// TestAnalyzeSubagentFates pins the pairing that makes a stalled child a
// reportable fact rather than a silence: each child's LAST subagent record of
// any kind decides which of the three buckets it lands in, and the buckets are
// mutually exclusive by construction. Every case is checked under every
// permutation, because "latest" is a property of Seq, not of slice position.
func TestAnalyzeSubagentFates(t *testing.T) {
	cases := []struct {
		name                          string
		recs                          []Record
		finished, unfinished, stalled int
	}{
		{
			// The child the watchdog stopped: it is KNOWN stopped, so it is
			// stalled and not also "still running".
			name: "started then stalled is stalled, not unfinished",
			recs: rcWith("s-stall",
				Record{Seq: 1, Kind: RunKindSubagentStarted, ChildID: "c1", AgentType: "scout", Goal: "map the repo"},
				Record{Seq: 2, Kind: RunKindSubagentStalled, ChildID: "c1", AgentType: "scout",
					Err: "no sign of life for 15m0s while streaming"},
			),
			stalled: 1,
		},
		{
			// The crash case: nothing ever resolved the spawn, so the report says
			// the work may be partially applied.
			name: "started only is unfinished, not stalled",
			recs: rcWith("s-lost",
				Record{Seq: 1, Kind: RunKindStarted, Goal: "g"},
				Record{Seq: 2, Kind: RunKindSubagentStarted, ChildID: "c1", AgentType: "scout"},
			),
			unfinished: 1,
		},
		{
			// A stalled child that still unwound and reported: the finish is the
			// last word, so neither of the two alarms may fire for it.
			name: "started, stalled, then finished is finished only",
			recs: rcWith("s-recovered",
				Record{Seq: 1, Kind: RunKindSubagentStarted, ChildID: "c1", AgentType: "scout"},
				Record{Seq: 2, Kind: RunKindSubagentStalled, ChildID: "c1", AgentType: "scout", Err: "quiet 900s"},
				Record{Seq: 3, Kind: RunKindSubagentFinished, ChildID: "c1", AgentType: "scout", Output: "arrived late"},
			),
			finished: 1,
		},
		{
			// Two children in one batch: each is judged on its own records, and
			// the interleaving must not let one child's end answer the other.
			name: "two children, one finished and one stalled",
			recs: rcWith("s-two",
				Record{Seq: 1, Kind: RunKindSubagentStarted, ChildID: "c1", AgentType: "scout"},
				Record{Seq: 2, Kind: RunKindSubagentStarted, ChildID: "c2", AgentType: "coder"},
				Record{Seq: 3, Kind: RunKindSubagentFinished, ChildID: "c1", AgentType: "scout", Output: "ok"},
				Record{Seq: 4, Kind: RunKindSubagentStalled, ChildID: "c2", AgentType: "coder", Err: "quiet 20m while tool bash"},
			),
			finished: 1, stalled: 1,
		},
		{
			// Child IDs are per-process counters, so a resumed run can re-issue
			// "subagent-0". The re-spawn that never came back is unfinished even
			// though the same ID finished once before.
			name: "a re-spawn that never returned is unfinished",
			recs: rcWith("s-respawn",
				Record{Seq: 1, Kind: RunKindSubagentStarted, ChildID: "subagent-0"},
				Record{Seq: 2, Kind: RunKindSubagentFinished, ChildID: "subagent-0", Output: "first run"},
				Record{Seq: 3, Kind: RunKindSubagentStarted, ChildID: "subagent-0"},
			),
			finished: 1, unfinished: 1,
		},
		{
			// subagent_started is NOT fsynced, so a kill -9 can lose it while the
			// later records survive; a lone stall must still be reported.
			name: "a stall with no started record is still a stall",
			recs: rcWith("s-stall-alone",
				Record{Seq: 4, Kind: RunKindSubagentStalled, ChildID: "c9", Err: "quiet 900s while thinking"},
			),
			stalled: 1,
		},
		{
			// A record that names no child cannot be paired with a spawn, and
			// folding all such records into one imaginary child would invent a
			// finding the journal never made.
			name: "records with an empty child id say nothing about any child",
			recs: rcWith("s-blank",
				Record{Seq: 1, Kind: RunKindSubagentStarted},
				Record{Seq: 2, Kind: RunKindSubagentStalled, Err: "quiet"},
				Record{Seq: 3, Kind: RunKindSubagentFinished},
			),
			finished: 1,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			for label, perm := range rcAllPerms(tc.recs) {
				got := Analyze(perm)
				if got.SubagentsFinished != tc.finished {
					t.Errorf("SubagentsFinished = %d, want %d under %s", got.SubagentsFinished, tc.finished, label)
				}
				if got.SubagentsUnfinished != tc.unfinished {
					t.Errorf("SubagentsUnfinished = %d, want %d under %s", got.SubagentsUnfinished, tc.unfinished, label)
				}
				if got.SubagentsStalled != tc.stalled {
					t.Errorf("SubagentsStalled = %d, want %d under %s", got.SubagentsStalled, tc.stalled, label)
				}
			}
		})
	}
}

// TestAnalyzeSubagentFatesTiesKeepAppendOrder pins the tie arm: a hand-built
// fixture with one journal whose records all carry Seq 0 must fall back to the
// append order, exactly like every other latest-of-a-kind in Analyze.
func TestAnalyzeSubagentFatesTiesKeepAppendOrder(t *testing.T) {
	stallThenFinish := rcWith("s-ties",
		Record{Kind: RunKindSubagentStarted, ChildID: "c1"},
		Record{Kind: RunKindSubagentStalled, ChildID: "c1", Err: "quiet"},
		Record{Kind: RunKindSubagentFinished, ChildID: "c1", Output: "late"},
	)
	if got := Analyze(stallThenFinish); got.SubagentsStalled != 0 || got.SubagentsUnfinished != 0 {
		t.Errorf("stall then finish (all Seq 0) = unfinished %d stalled %d, want 0/0: the appended finish is the last word",
			got.SubagentsUnfinished, got.SubagentsStalled)
	}

	finishThenStall := rcWith("s-ties2",
		Record{Kind: RunKindSubagentStarted, ChildID: "c1"},
		Record{Kind: RunKindSubagentFinished, ChildID: "c1", Output: "late"},
		Record{Kind: RunKindSubagentStalled, ChildID: "c1", Err: "quiet"},
	)
	if got := Analyze(finishThenStall); got.SubagentsStalled != 1 {
		t.Errorf("finish then stall (all Seq 0) = stalled %d, want 1: the appended stall is the last word",
			got.SubagentsStalled)
	}
}

// ---------- Repair ----------

// rcMsg builds a history message.
func rcMsg(role, toolCallID, content string) client.ChatMessage {
	m := client.ChatMessage{Role: role, ToolCallID: toolCallID}
	if content != "" {
		m.Content = client.TextContent(content)
	}
	return m
}

// rcTurn builds an assistant message declaring the named tool calls.
func rcTurn(ids ...string) client.ChatMessage {
	calls := make([]client.ToolCall, 0, len(ids))
	for i, id := range ids {
		calls = append(calls, client.ToolCall{Index: i, ID: id, Type: "function",
			Function: client.FunctionCall{Name: "bash", Arguments: `{}`}})
	}
	return client.ChatMessage{Role: "assistant", Content: client.TextContent("thinking"), ToolCalls: calls}
}

// rcCopyHistory deep-copies a history, including the ToolCalls slices, so a
// "did not mutate the caller's data" assertion cannot be satisfied by a shared
// backing array.
func rcCopyHistory(in []client.ChatMessage) []client.ChatMessage {
	if in == nil {
		return nil
	}
	out := make([]client.ChatMessage, len(in))
	for i, m := range in {
		out[i] = m
		if m.ToolCalls != nil {
			out[i].ToolCalls = append([]client.ToolCall(nil), m.ToolCalls...)
		}
	}
	return out
}

func rcIDs(in []client.ChatMessage) []string {
	out := make([]string, 0, len(in))
	for _, m := range in {
		if m.Role == "tool" {
			out = append(out, m.ToolCallID)
			continue
		}
		out = append(out, m.Role)
	}
	return out
}

// TestRepairSynthesisesTheMissingResult is the -continue usability fix: an
// assistant message with 3 tool calls and only 2 results is a guaranteed HTTP
// 400, and Repair must close exactly the gap.
func TestRepairSynthesisesTheMissingResult(t *testing.T) {
	history := []client.ChatMessage{
		rcMsg("system", "", "sys"),
		rcTurn("tc-1", "tc-2", "tc-3"),
		rcMsg("tool", "tc-1", "result one"),
		rcMsg("tool", "tc-2", "result two"),
	}

	got, n := Repair(history, Report{})
	if n != 1 {
		t.Fatalf("Repair() count = %d, want 1 (%v)", n, rcIDs(got))
	}
	if len(got) != len(history)+1 {
		t.Fatalf("len(result) = %d, want %d: %+v", len(got), len(history)+1, rcIDs(got))
	}

	// Inserted immediately after the turn's existing tool results, not at the
	// end of the history and not before the real results: the existing result
	// for tc-2 stays at index 3, and the synthesised one lands at 4.
	if got[3].Role != "tool" || got[3].ToolCallID != "tc-2" {
		t.Fatalf("history[3] = %+v, want the existing result for tc-2 to stay put", got[3])
	}
	if got[4].Role != "tool" {
		t.Errorf("inserted message Role = %q, want \"tool\"", got[4].Role)
	}
	if got[4].ToolCallID != "tc-3" {
		t.Errorf("inserted message ToolCallID = %q, want the missing call %q", got[4].ToolCallID, "tc-3")
	}
	if !containsText(got[4].Content.UIString(), "recovery") {
		t.Errorf("inserted Content = %q, want it to mention \"recovery\" so the model knows the result is synthetic", got[4].Content.UIString())
	}
	if got[4].Content.UIString() != CrashedToolCallNote {
		t.Errorf("inserted Content = %q, want exactly CrashedToolCallNote", got[4].Content.UIString())
	}
	// The originals survive untouched.
	for i := 0; i < 4; i++ {
		if !reflect.DeepEqual(got[i], history[i]) {
			t.Errorf("history[%d] changed: got %+v, want %+v", i, got[i], history[i])
		}
	}
}

// TestRepairIdempotent is the load-bearing property: -continue may run Repair
// on a history that a previous resume already repaired, and a second pass must
// not invent a second synthetic result for the call it just covered.
func TestRepairIdempotent(t *testing.T) {
	cases := []struct {
		name string
		in   []client.ChatMessage
	}{
		{"one turn, last call missing", []client.ChatMessage{
			rcTurn("t1", "t2", "t3"),
			rcMsg("tool", "t1", "ok"),
			rcMsg("tool", "t2", "ok"),
		}},
		{"one turn, every call missing", []client.ChatMessage{
			rcMsg("system", "", "sys"),
			rcTurn("a", "b"),
		}},
		{"two broken turns", []client.ChatMessage{
			rcTurn("x1", "x2"),
			rcMsg("tool", "x1", "ok"),
			rcMsg("user", "", "and then"),
			rcTurn("y1", "y2"),
			rcMsg("tool", "y2", "ok"),
		}},
		{"already valid", []client.ChatMessage{
			rcTurn("z1"),
			rcMsg("tool", "z1", "ok"),
			rcMsg("assistant", "", "done"),
		}},
		{"foreign tool result in the turn", []client.ChatMessage{
			rcTurn("q1"),
			rcMsg("tool", "other", "not declared here"),
		}},
		{"empty", []client.ChatMessage{}},
		{"nil", nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			once, n1 := Repair(tc.in, Report{})
			twice, n2 := Repair(once, Report{})
			if !reflect.DeepEqual(twice, once) {
				t.Errorf("Repair(Repair(h)) != Repair(h)\n first  = %v\n second = %v", rcIDs(once), rcIDs(twice))
			}
			if !reflect.DeepEqual(twice, deepCopyOf(once)) {
				t.Errorf("the second pass changed a message field (first = %v)", once)
			}
			if n2 != 0 {
				t.Errorf("second Repair() count = %d, want 0: the results the first pass synthesised must count as coverage (first pass added %d)", n2, n1)
			}
		})
	}
}

func deepCopyOf(in []client.ChatMessage) []client.ChatMessage { return rcCopyHistory(in) }

func containsText(haystack, needle string) bool {
	return len(needle) == 0 || (len(haystack) >= len(needle) && indexOf(haystack, needle) >= 0)
}

func indexOf(haystack, needle string) int {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return i
		}
	}
	return -1
}

// TestRepairDoesNotMutateTheCaller pins that the history handed to Repair is
// exactly what the caller wrote: its length, its order, and every message.
func TestRepairDoesNotMutateTheCaller(t *testing.T) {
	history := []client.ChatMessage{
		rcMsg("system", "", "sys"),
		rcTurn("tc-1", "tc-2"),
		rcMsg("tool", "tc-1", "result one"),
		rcMsg("user", "", "and then"),
		rcTurn("tc-3"),
	}
	before := rcCopyHistory(history)

	got, n := Repair(history, Report{})
	if n != 2 {
		t.Fatalf("Repair() count = %d, want 2 (tc-2 and tc-3)", n)
	}
	if !reflect.DeepEqual(history, before) {
		t.Errorf("Repair mutated the caller's history:\n got  = %v\n want = %v", rcIDs(history), rcIDs(before))
	}
	if len(got) == len(history) {
		t.Fatalf("Repair returned the caller's length; nothing was inserted")
	}
	// The result must not share the caller's message slice either: writing
	// through the returned slice's index 0 must not reach the caller's
	// history[0]. The write goes to a DEEP COPY of got — `scratch := got` would
	// alias got's backing array and corrupt it before the idempotence check
	// below could read it.
	if len(got) > 0 {
		scratch := rcCopyHistory(got)
		scratch[0] = rcMsg("system", "", "OVERWRITTEN")
		if !reflect.DeepEqual(history, before) {
			t.Error("writing to the returned slice changed the caller's history (the slice was aliased, not copied)")
		}
	}
	// And a second Repair on the ORIGINAL history must produce the same answer
	// the first one did — the first pass left no state behind.
	again, nAgain := Repair(history, Report{})
	if nAgain != n || !reflect.DeepEqual(again, got) {
		t.Errorf("a second Repair of the untouched input = (%v, %d), want (%v, %d)", rcIDs(again), nAgain, rcIDs(got), n)
	}
}

// TestRepairLeavesValidHistoryAlone pins that the common case is a no-op: a
// resume of a run that did not crash must not gain synthetic messages.
func TestRepairLeavesValidHistoryAlone(t *testing.T) {
	history := []client.ChatMessage{
		rcMsg("system", "", "sys"),
		rcMsg("user", "", "do it"),
		rcTurn("tc-1", "tc-2"),
		rcMsg("tool", "tc-1", "one"),
		rcMsg("tool", "tc-2", "two"),
		rcTurn("tc-3"),
		rcMsg("tool", "tc-3", "three"),
		rcMsg("assistant", "", "all finished"),
	}

	got, n := Repair(history, Report{})
	if n != 0 {
		t.Errorf("Repair() count = %d, want 0 for a history with no gaps: %v", n, rcIDs(got))
	}
	if !reflect.DeepEqual(got, history) {
		t.Errorf("Repair changed a valid history:\n got  = %v\n want = %v", rcIDs(got), rcIDs(history))
	}
}

// TestRepairMidHistoryAndBlankToolCallIDs covers the two shapes a single-tail
// implementation gets wrong: a gap that is not the last turn, and a tool
// message whose ToolCallID is empty (which covers nothing).
func TestRepairMidHistoryAndBlankToolCallIDs(t *testing.T) {
	t.Run("a gap in the middle is repaired in place", func(t *testing.T) {
		history := []client.ChatMessage{
			rcMsg("system", "", "sys"),
			rcTurn("m1", "m2"),
			rcMsg("tool", "m1", "one"),
			rcMsg("user", "", "continue"),
			rcTurn("m3"),
			rcMsg("tool", "m3", "three"),
			rcMsg("tool", "m4", "a result nobody declared"),
		}
		got, n := Repair(history, Report{})
		if n != 1 {
			t.Fatalf("Repair() count = %d, want 1 (m2 only); got %v", n, rcIDs(got))
		}
		// The synthetic result belongs to the FIRST turn — right after m1's
		// result, before the user message — not at the end of the history.
		if got[3].Role != "tool" || got[3].ToolCallID != "m2" {
			t.Errorf("inserted message landed at index 3: %+v, want the tool result for m2 immediately after m1's", got[3])
		}
		if got[4].Role != "user" {
			t.Errorf("index 4 = %q, want the user message to follow the repaired turn", got[4].Role)
		}
		// The second turn stays complete, including its undeclared result. The
		// repaired first turn makes the whole history 8 entries:
		// [system, assistant, m1, m2syn, user, assistant, m3, m4].
		if got[6].ToolCallID != "m3" || got[7].ToolCallID != "m4" {
			t.Errorf("the second turn was rewritten: %v", rcIDs(got))
		}
	})

	t.Run("a tool message with an empty ToolCallID covers nothing", func(t *testing.T) {
		history := []client.ChatMessage{
			rcTurn("tc-1", "tc-2"),
			rcMsg("tool", "", "an orphan result"),
		}
		got, n := Repair(history, Report{})
		if n != 2 {
			t.Errorf("Repair() count = %d, want 2: a blank tool_call_id cannot match a declared call; got %v", n, rcIDs(got))
		}
		var inserted []string
		for _, m := range got[len(history):] {
			inserted = append(inserted, m.ToolCallID)
		}
		if !reflect.DeepEqual(inserted, []string{"tc-1", "tc-2"}) {
			t.Errorf("inserted ToolCallIDs = %q, want %q", inserted, []string{"tc-1", "tc-2"})
		}
	})

	t.Run("duplicate declarations need one result", func(t *testing.T) {
		history := []client.ChatMessage{rcTurn("d1", "d1", "d2")}
		got, n := Repair(history, Report{})
		if n != 2 {
			t.Errorf("Repair() count = %d, want 2 (d1 once, d2 once); got %v", n, rcIDs(got))
		}
	})

	t.Run("an empty declared id is not a gap", func(t *testing.T) {
		history := []client.ChatMessage{rcTurn("", "e1")}
		_, n := Repair(history, Report{})
		if n != 1 {
			t.Errorf("Repair() count = %d, want 1 (e1 only): an id the backend can never match must not gain a result", n)
		}
	})

	t.Run("an assistant message without tool calls needs nothing", func(t *testing.T) {
		history := []client.ChatMessage{
			rcMsg("assistant", "", "a plain answer"),
			rcMsg("user", "", "and again"),
			rcMsg("assistant", "", "plain again"),
		}
		got, n := Repair(history, Report{})
		if n != 0 || !reflect.DeepEqual(got, history) {
			t.Errorf("Repair() = (%v, %d), want the history unchanged", rcIDs(got), n)
		}
	})
}

// TestRepairNilHistory pins the total-function promise: no history is not an
// error and not a panic.
func TestRepairNilHistory(t *testing.T) {
	got, n := Repair(nil, Report{})
	if n != 0 {
		t.Errorf("Repair(nil) count = %d, want 0", n)
	}
	if len(got) != 0 {
		t.Errorf("Repair(nil) = %v, want nothing", rcIDs(got))
	}
	// Idempotent at the degenerate end too.
	again, n2 := Repair(got, Report{})
	if n2 != 0 || len(again) != 0 {
		t.Errorf("Repair(Repair(nil)) = (%v, %d), want nothing", rcIDs(again), n2)
	}
}

// TestRepairIgnoresTheReportForTheHistory is the documented separation of
// duties: the journal only ever saw the LAST committed turn, so a history gap
// it never recorded must still be closed — otherwise the two functions agree on
// a request the backend will reject.
func TestRepairIgnoresTheReportForTheHistory(t *testing.T) {
	history := []client.ChatMessage{
		rcTurn("tc-1"),
		rcMsg("tool", "tc-1", "ok"),
		rcTurn("tc-2"), // the crash: the journal never got this far
	}
	// A report claiming nothing dangling (an empty journal, a lost tail — the
	// un-fsynced turn_committed is exactly what kill -9 loses).
	got, n := Repair(history, Report{SessionID: "s", EndedCleanly: false})
	if n != 1 {
		t.Fatalf("Repair() count = %d, want 1: the history is the source of truth, got %v", n, rcIDs(got))
	}
	// Locate the synthesised message by what it IS rather than by a hardcoded
	// index: the second assistant turn occupies index 2, so the new result
	// belongs after it. Position is asserted RELATIVE TO ITS OWN TURN — the
	// result must sit immediately after the turn that declared it (and after
	// that turn's real results), not at some absolute offset.
	synth := -1
	for i, m := range got {
		if m.Role == "tool" && m.ToolCallID == "tc-2" {
			synth = i
		}
	}
	if synth < 0 {
		t.Fatalf("no tool result for the undeclared turn's call was produced: %v", rcIDs(got))
	}
	if got[synth].Content.UIString() != CrashedToolCallNote {
		t.Errorf("synthesised result Content = %q, want exactly CrashedToolCallNote", got[synth].Content.UIString())
	}
	// The turn it belongs to: the nearest preceding assistant message with tool
	// calls. Every message between it and the synthesised result must be a tool
	// result of that same turn — i.e. the new result is adjacent to its own
	// turn's block, not parked at the end past someone else's messages.
	turn := -1
	for i := synth - 1; i >= 0; i-- {
		if got[i].Role == "assistant" && len(got[i].ToolCalls) > 0 {
			turn = i
			break
		}
	}
	if turn < 0 {
		t.Fatalf("no assistant turn precedes the synthesised result: %v", rcIDs(got))
	}
	if got[turn].ToolCalls[0].ID != "tc-2" {
		t.Errorf("the synthesised result follows the turn declaring %q, want the turn declaring %q: %v",
			got[turn].ToolCalls[0].ID, "tc-2", rcIDs(got))
	}
	for i := turn + 1; i < synth; i++ {
		if got[i].Role != "tool" {
			t.Errorf("index %d = %q, want a tool result: the synthesised result must stay inside its own turn's block: %v",
				i, got[i].Role, rcIDs(got))
		}
	}
}
