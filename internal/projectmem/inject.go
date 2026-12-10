package projectmem

import "strings"

// Budgets for the project-memory surface. They live here, next to the single
// renderer that spends them, because the renderer is what makes the trade-off:
// notes and learnings compete for one prompt block, and the block is what a
// run pays tokens for.
const (
	// DefaultBudget is the total size of the injected block when the caller
	// does not choose: ~6 KiB of prompt, which is small enough to add to every
	// orchestrator and subagent prompt on every turn.
	DefaultBudget = 6144

	// NotesBudget caps how much of NOTES.md is ever READ off disk. It is a
	// read guard against an unbounded file, not the prompt budget: a NOTES.md
	// larger than the injection budget is truncated by RenderBlock.
	NotesBudget = 8192

	// MaxLearnings bounds how many trailing learnings are considered, so the
	// renderer drops entries by age rather than by an arbitrary slice.
	MaxLearnings = 30

	// LearningBudget caps one learning's text on disk, so no single record —
	// which is written by any agent at any moment — can dominate the tail.
	LearningBudget = 1000
)

// blockHeader is the fixed first line. The text of this block is stable on
// purpose: same notes + same learnings + same root must produce byte-identical
// output, both so a prompt prefix can be cached and so two subagents of one
// batch see literally the same project context. It therefore never contains a
// timestamp of "now" and never calls time.Now().
const blockHeader = "# Project memory (.late/)"

// learningsHeader separates the curated notes from the append-only tail.
const learningsHeader = "## Recent learnings"

// noNotesText stands in for missing notes so the block always has a line in
// the notes slot — and so an agent with no curated memory is told how to make
// one, which is the whole point of the block.
const noNotesText = "(no curated notes yet — record durable decisions with the project_memory tool)"

// omittedText is emitted only when learnings were dropped to fit the budget,
// so the reader knows the list is a window and how to read the rest.
const omittedText = `(older learnings omitted — call project_memory with action "read")`

// RenderBlock returns the project-memory block for root, or "" when there is
// nothing to say (no notes and no learnings) — an empty string means the
// caller appends nothing at all rather than a header announcing emptiness.
//
// It is best-effort by construction: a failed read degrades to "no notes" /
// "no learnings" instead of returning an error, because project memory is an
// enrichment and must never be able to abort a run. It is deterministic: the
// output depends only on its arguments and on the current file contents, never
// on the clock (see blockHeader).
//
// Budget policy: everything is rendered first, then the OLDEST learnings are
// dropped one at a time (age is the least valuable thing to lose second), and
// only when no learnings remain and the block is still too big are the notes
// truncated. The header lines are always kept. A budget <= 0 means
// DefaultBudget; the result is always at most budget bytes when budget > 0,
// and carries no trailing newline because callers append "\n\n".
func RenderBlock(root string, budget int) string {
	if budget <= 0 {
		budget = DefaultBudget
	}

	// Best-effort reads: an unreadable memory is an empty memory.
	notes, err := LoadNotes(root, NotesBudget)
	if err != nil {
		notes = ""
	}
	learnings, err := TailLearnings(root, MaxLearnings, 0)
	if err != nil {
		learnings = nil
	}

	notes = strings.TrimSpace(notes)
	if notes == "" && len(learnings) == 0 {
		return ""
	}
	if notes == "" {
		notes = noNotesText
	}

	block := assemble(root, notes, learnings, false)
	dropped := 0
	for len(block) > budget && len(learnings) > 0 {
		learnings = learnings[1:] // oldest first
		dropped++
		block = assemble(root, notes, learnings, dropped > 0)
	}

	// Nothing left to drop and still too big: the notes alone exceed the
	// budget, so they must shrink. fixed is the block's cost with an empty
	// notes slot, which is exactly what the notes may not crowd out.
	if len(block) > budget {
		fixed := len(assemble(root, noNotesText, learnings, dropped > 0)) - len(noNotesText)
		if limit := budget - fixed; limit > 0 {
			block = assemble(root, truncateUTF8(notes, limit), learnings, dropped > 0)
		} else {
			// Even the placeholder does not fit: last resort, cut the whole
			// thing so the caller's budget is never exceeded.
			block = truncateUTF8(block, budget)
		}
	}
	return block
}

// assemble is RenderBlock's pure text layer: no filesystem, no clock. Tests
// exercise the exact shape and the exact byte layout through this function.
//
// Layout (single "\n" separators, blank line only between notes and the
// learnings header, no trailing newline):
//
//	# Project memory (.late/)
//	Project root: <root>
//	<notes>
//
//	## Recent learnings
//	- [TS] source: text
//	(older learnings omitted — call project_memory with action "read")
//
// The "[TS] " and "source: " prefixes are omitted when their fields are empty,
// so a record written without a timestamp or source still reads as a sentence
// rather than as "- [ ] : text". dropped appends the omission marker; it is
// independent of whether any learning survives, because "there was more" is
// true even when everything was dropped.
func assemble(root, notes string, learnings []Learning, dropped bool) string {
	var b strings.Builder
	b.WriteString(blockHeader)
	b.WriteString("\nProject root: ")
	b.WriteString(root)
	b.WriteString("\n")
	b.WriteString(notes)

	if len(learnings) > 0 {
		b.WriteString("\n\n")
		b.WriteString(learningsHeader)
		for _, l := range learnings {
			b.WriteString("\n- ")
			if l.TS != "" {
				b.WriteString("[")
				b.WriteString(l.TS)
				b.WriteString("] ")
			}
			if l.Source != "" {
				b.WriteString(l.Source)
				b.WriteString(": ")
			}
			// oneLine defensively: a record read from disk is one JSON line
			// already, but a hand-edited file must not be able to inject a
			// fake header into the prompt.
			b.WriteString(oneLine(l.Text))
		}
	}
	if dropped {
		b.WriteString("\n")
		b.WriteString(omittedText)
	}

	// No trailing newline: callers append "\n\n" and a trailing blank line
	// here would render as a gap in the prompt.
	return strings.TrimRight(b.String(), " \t\n\r")
}
