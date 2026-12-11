package projectmem

import "strings"

// Budgets for the project-memory surface. They live here, next to the single
// renderer that spends them, because the renderer is what makes the trade-off:
// notes and learnings compete for one prompt block, and the block is what a
// run pays tokens for.
const (
	// DefaultBudget is the fallback used by the `budget <= 0` branch of
	// RenderBlock/RenderBlockForFocus.
	//
	// Be honest about its reach: it is UNREACHABLE in production. Both real
	// callers choose explicitly — cmd/late/main.go passes NotesBudget for the
	// orchestrator and internal/agent.projectMemorySection passes
	// NotesBudget/2 for a subagent — so no shipped path ever lands here. What
	// it still buys is a defined, non-zero answer for a caller that passes 0
	// (a zero budget would otherwise mean "render nothing but the header",
	// which is a worse failure mode than an arbitrary-but-documented 6 KiB),
	// and it remains the budget inject_test.go renders through. Do not treat
	// it as "what the block actually costs": read the two call sites.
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

	// RelevanceBudget caps the "## Learnings relevant to this task" section on
	// its own, and it is the mechanism behind the load-bearing rule that
	// relevance may never displace notes: the selected rows spend a SUB-budget
	// rather than competing for the notes' slot, so a noisy search result can
	// only ever shrink itself. The effective sub-budget is
	// min(RelevanceBudget, budget/4), which keeps the ratio honest at both
	// production call sites — the orchestrator's NotesBudget (8192) gets the
	// full 2048, and a subagent's NotesBudget/2 (4096) gets 1024, so the block
	// a child receives still fits the half-budget contract agent_test.go pins.
	RelevanceBudget = 2048

	// retrieveDefaultKSection is how many relevant rows the block shows when
	// the focus set does not say (FocusSet.K <= 0). Six is roughly the point
	// where a list of "facts about this task" stops being context and starts
	// being reading: below it the section is too thin to change behaviour,
	// above it the reader skims. A focus set that knows its own mind wins.
	retrieveDefaultKSection = 6
)

// blockHeader is the fixed first line. The text of this block is stable on
// purpose: same notes + same learnings + same root must produce byte-identical
// output, both so a prompt prefix can be cached and so two subagents of one
// batch see literally the same project context. It therefore never contains a
// timestamp of "now" and never calls time.Now().
const blockHeader = "# Project memory (.late/)"

// learningsHeader separates the curated notes from the append-only tail.
const learningsHeader = "## Recent learnings"

// relevanceHeader labels the section that Selection.Ranked content gets. It is
// a CLAIM, not decoration: it says these rows were picked for what this run is
// about. That is why it is emitted only over ranked rows and never over a
// recency-ordered fallback — presenting "the newest facts" as "the facts about
// your task" would teach the reader to distrust the header the next time the
// ranking is real.
const relevanceHeader = "## Learnings relevant to this task"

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
// It is the no-focus case of RenderBlockForFocus and nothing more: delegating
// with an empty FocusSet is what guarantees that the block a run has always
// received is byte-for-byte the block it receives now, which is both the
// prompt-cache contract (inject_test.go) and the caller contract in
// agent_test.go. An empty focus set means "this run has no declared topic", so
// no relevance section is computed, no search runs, and the tail is rendered
// exactly as before.
//
// It is best-effort by construction: a failed read degrades to "no notes" /
// "no learnings" instead of returning an error, because project memory is an
// enrichment and must never be able to abort a run. It is deterministic: the
// output depends only on its arguments and on the current file contents, never
// on the clock (see blockHeader).
func RenderBlock(root string, budget int) string {
	return RenderBlockForFocus(root, FocusSet{}, budget)
}

// RenderBlockForFocus is the ambient tier: the same block as RenderBlock, but
// with a section of learnings selected for what this run is about. Relevance
// gets its OWN sub-budget and may never shrink the notes — curated guidance is
// the part a human wrote, and a noisy search result must not evict it.
//
// Selection happens once per session, by the caller, over a focus set computed
// once (plan invariant 2): re-ranking per turn would both spend a scan per
// turn and change the cached prompt prefix per turn. This function itself adds
// no clock and no state, so given the same files and the same focus set it
// returns the same bytes.
//
// Layout with a focus set whose Selection is ranked:
//
//	# Project memory (.late/)
//	Project root: <root>
//	<notes>
//
//	## Learnings relevant to this task
//	- [TS] source: text
//
//	## Recent learnings
//	- [TS] source: text
//	(older learnings omitted — call project_memory with action "read")
//
// When the Selection is NOT ranked — nothing cleared the relevance floor, so
// what came back is a recency fallback — the relevance header is not rendered
// at all and the block looks exactly like the unranked one: notes plus
// "## Recent learnings". See relevanceHeader for why the label is a claim this
// function refuses to make falsely.
//
// Budget policy, in full, is in fitBlock: relevance rows are dropped first,
// then the OLDEST recency rows, and only then are the notes truncated. A
// budget <= 0 means DefaultBudget; the result is always at most budget bytes
// when budget > 0, and carries no trailing newline because callers append
// "\n\n".
//
// Two fields of Selection are deliberately NOT rendered: Note, Scanned/Total
// describe a search run rather than project memory, and the ambient block is
// the cached part of a prompt — a per-run diagnostic line there would be
// prompt noise that busts nothing but costs tokens on every child. They belong
// to the pull tier (the tool's `search` action and `late project search`),
// which is where a user asks and can read a caveat.
func RenderBlockForFocus(root string, f FocusSet, budget int) string {
	if budget <= 0 {
		budget = DefaultBudget
	}

	// Best-effort read: an unreadable NOTES.md is an empty NOTES.md.
	notes, err := LoadNotes(root, NotesBudget)
	if err != nil {
		notes = ""
	}
	notes = strings.TrimSpace(notes)

	// No focus set: no search, no relevance section, and — deliberately — the
	// same read RenderBlock has always performed (TailLearnings with the
	// default window), so the legacy block is reproduced from the same inputs
	// rather than from an equivalent-looking path.
	if f.Empty() {
		learnings, err := TailLearnings(root, MaxLearnings, 0)
		if err != nil {
			learnings = nil
		}
		if notes == "" && len(learnings) == 0 {
			return ""
		}
		return fitBlock(root, notesSlot(notes), nil, learnings, budget, 0)
	}

	sel := SelectForSession(root, f)

	// The renderer's own view of K, so the section's size is a property of this
	// function even if a future SelectForSession applies K differently.
	relevant := sel.Relevant
	if !sel.Ranked {
		relevant = nil
	} else if limit := f.K; limit <= 0 {
		relevant = firstLearnings(relevant, retrieveDefaultKSection)
	} else {
		relevant = firstLearnings(relevant, limit)
	}

	if notes == "" && len(relevant) == 0 && len(sel.Recent) == 0 {
		return ""
	}
	return fitBlock(root, notesSlot(notes), relevant, sel.Recent, budget, relevanceSubBudget(budget))
}

// relevanceSubBudget is RelevanceBudget as a fraction of the caller's budget:
// min(RelevanceBudget, budget/4). The quarter is what makes the sub-budget
// scale down instead of bite — at the orchestrator's NotesBudget it is the
// whole 2 KiB, at a subagent's NotesBudget/2 it is 1 KiB, so half of the
// block's own half-budget stays available to the notes and the tail.
//
// budget must already be positive (the callers normalise it).
func relevanceSubBudget(budget int) int {
	if quarter := budget / 4; quarter < RelevanceBudget {
		return quarter
	}
	return RelevanceBudget
}

// notesSlot fills the empty notes slot with the placeholder, so the block
// always has a line where the curated guidance goes.
func notesSlot(notes string) string {
	if notes == "" {
		return noNotesText
	}
	return notes
}

// firstLearnings returns the first n entries of in, or all of them when shorter. It
// shares the underlying array, which is fine here: the renderer only reads.
func firstLearnings(in []Learning, n int) []Learning {
	if n < 0 {
		n = 0
	}
	if len(in) <= n {
		return in
	}
	return in[:n]
}

// fitBlock assembles and then enforces the byte budget, dropping in a fixed
// order that encodes what the block is for:
//
//  1. RELEVANCE rows, from the END of the list first. Selection.Relevant is
//     score-ordered (and recency-ordered within a tie), so the tail of the
//     slice is the lowest-ranked and oldest of them — the first thing worth
//     losing. This loop also enforces the sub-budget: the section shrinks to
//     fit relBudget even when the whole block would fit, because a relevance
//     section that grew into the notes' share has already lost the argument.
//  2. RECENCY rows, OLDEST first — the pre-existing policy and the reason
//     RenderBlock is still byte-identical: with no relevance rows the first
//     loop is a no-op and this is the only thing that runs.
//  3. NOTES, truncated — the last resort, reached only when there is nothing
//     left to drop and the block is still over budget. Curated notes are what
//     a human wrote; losing them is the most expensive byte this function can
//     spend, which is the whole reason relevance has its own sub-budget.
//
// Any drop appends the omission marker: "there was more" is true whether the
// withheld rows were old or merely out of budget, and the marker's second half
// says how to go read them. The header lines are always kept, except in the
// final-resort cut below, which exists only so the caller's budget is never
// exceeded.
func fitBlock(root, notes string, relevant, recent []Learning, budget, relBudget int) string {
	dropped := 0
	block := assembleFocused(root, notes, relevant, recent, false)

	for len(relevant) > 0 && (len(relevanceSection(relevant)) > relBudget || len(block) > budget) {
		relevant = relevant[:len(relevant)-1] // lowest-ranked first
		dropped++
		block = assembleFocused(root, notes, relevant, recent, dropped > 0)
	}

	for len(block) > budget && len(recent) > 0 {
		recent = recent[1:] // oldest first
		dropped++
		block = assembleFocused(root, notes, relevant, recent, dropped > 0)
	}

	// Nothing left to drop and still too big: the notes alone exceed the
	// budget, so they must shrink. fixed is the block's cost with an empty
	// notes slot, which is exactly what the notes may not crowd out.
	if len(block) > budget {
		fixed := len(assembleFocused(root, noNotesText, relevant, recent, dropped > 0)) - len(noNotesText)
		if limit := budget - fixed; limit > 0 {
			block = assembleFocused(root, truncateUTF8(notes, limit), relevant, recent, dropped > 0)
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
//
// This is the relevance-free shape, and it is exactly what assembleFocused
// produces for a nil relevance slice — which is how the byte layout pinned
// here and by inject_test.go survives the arrival of the focus tier.
func assemble(root, notes string, learnings []Learning, dropped bool) string {
	return assembleFocused(root, notes, nil, learnings, dropped)
}

// assembleFocused is assemble plus the optional relevance section: still pure
// text, still no filesystem and no clock.
//
// Both learning sections are rendered by the same code path (learningRow), so
// a relevant row and a recency row are indistinguishable in shape. That is the
// point: the header carries the difference in provenance, and a reader — or a
// later parser — never has to learn a second line format for "selected" rows.
//
// The no-focus layout (relevant == nil) is byte-identical to assemble's.
func assembleFocused(root, notes string, relevant, recent []Learning, dropped bool) string {
	var b strings.Builder
	b.WriteString(blockHeader)
	b.WriteString("\nProject root: ")
	b.WriteString(root)
	b.WriteString("\n")
	b.WriteString(notes)

	if len(relevant) > 0 {
		b.WriteString("\n\n")
		b.WriteString(relevanceSection(relevant))
	}

	if len(recent) > 0 {
		b.WriteString("\n\n")
		b.WriteString(learningsHeader)
		for _, l := range recent {
			b.WriteString("\n")
			b.WriteString(learningRow(l))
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

// relevanceSection renders the relevance block on its own — its header and its
// rows, without the blank line that separates it from what precedes it —
// because that is what RelevanceBudget measures: the section's own content
// cost. The two separator bytes are left out of the accounting, which is exact
// enough to be worth the simpler rule.
func relevanceSection(relevant []Learning) string {
	var b strings.Builder
	b.WriteString(relevanceHeader)
	for _, l := range relevant {
		b.WriteString("\n")
		b.WriteString(learningRow(l))
	}
	return b.String()
}

// learningRow renders one "- [TS] source: text" row. Empty fields drop their
// prefix so a bare record reads as a sentence rather than as "- [ ] : ".
func learningRow(l Learning) string {
	var b strings.Builder
	b.WriteString("- ")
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
	return b.String()
}
