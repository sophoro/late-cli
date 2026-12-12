package executor

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"late/internal/compaction"
)

// This file is the storage-agnostic half of context replacement: items in,
// summary out. Applying a summary to a session's history is a later step and
// lives elsewhere; nothing here touches session code, and nothing here calls a
// provider — the model is reached through the ChatFn seam so this stays testable
// and offline-safe.
//
// THE CENTRAL RULE: facts are never the model's job. A weak, truncated or
// hallucinated summary must not be able to lose which files were edited or which
// archived runs exist. FilesModified / RecentToolActivity / ArchivedIDs are
// computed in Go by ExtractFacts; the model writes narrative only; Summary keeps
// them in separate fields so a caller can always prefer the Go truth.

// SummaryKind selects which future a summary is written for. The same summariser
// serves both: condense-to-continue and condense-to-hand-off.
type SummaryKind int

const (
	SummaryContinuation SummaryKind = iota // condense so the run can KEEP GOING
	SummaryTerminal                        // condense to hand off to the parent
)

// String names the kind for prompts and logs.
func (k SummaryKind) String() string {
	if k == SummaryTerminal {
		return "terminal"
	}
	return "continuation"
}

// SummarisableItem is one transcript entry offered to the summariser. ToolName is
// empty for prose. Content is whatever the caller has — a tool result, a tool
// call's JSON arguments, or plain text.
type SummarisableItem struct {
	Role     string // "user" | "assistant"
	ToolName string // empty for prose
	Content  string
}

// SummaryFacts are computed, not authored. They survive any summary text.
type SummaryFacts struct {
	FilesModified      []string // write-shaped tools only, first-seen order, deduped
	RecentToolActivity []string // tail of the tool-name sequence, chronological, duplicates kept
	ArchivedIDs        []string // ids from [[elided …]] pointers only, first-seen order, deduped
}

// Summary is the result of condensing items. The three narrative fields are
// model- or locally-authored prose; Facts always come from ExtractFacts.
type Summary struct {
	CompletedWork string
	KeyFindings   string
	RemainingWork string
	Facts         SummaryFacts
	TokensBefore  int
	TokensAfter   int
	Authored      string // "model" | "local"
}

// ChatFn asks a provider for one assistant reply. A func type so callers pass
// their own closure and tests pass a fake; deliberately NOT a client import.
type ChatFn func(ctx context.Context, system string, user string) (string, error)

// SkipReason says why no provider call was made. It is never returned together
// with an error.
type SkipReason string

const (
	SkipNone           SkipReason = ""
	SkipNoProvider     SkipReason = "no-provider"
	SkipBudgetTooSmall SkipReason = "budget-too-small"
	SkipOffline        SkipReason = "offline"
	SkipAuthDisabled   SkipReason = "auth-disabled"
)

// Who wrote the narrative.
const (
	AuthoredModel = "model"
	AuthoredLocal = "local"
)

const (
	// maxSummaryChars bounds the model-authored narrative
	// (CompletedWork+KeyFindings+RemainingWork), ~1K tokens at ~4 chars/token.
	// Facts are not counted against it: they are short, ours, and must not be
	// truncated to make room for prose.
	maxSummaryChars = 4096

	// minSummaryTokens is the smallest budget worth a provider round trip. Below
	// it the digest cannot hold three sections plus headroom, and the local
	// digest is strictly better because it is free.
	minSummaryTokens = 128

	// perItemTranscriptChars caps one item's content in the model's input, so one
	// 50 KB tool result cannot crowd the rest of the transcript out.
	perItemTranscriptChars = 600

	// recentToolActivityLimit is how many trailing tool calls ExtractFacts keeps.
	recentToolActivityLimit = 8

	// LocalDigest narrative caps: one line per prose item, few lines, clamped to
	// maxSummaryChars like any other output.
	localLineChars = 200
	localLineLimit = 24
)

// transcriptCharPerToken is the crude conversion used for every token estimate in
// this file. TokensBefore/TokensAfter are ESTIMATES built as len(s)/4 — they are
// for reporting and budget arithmetic, never for correctness.
const transcriptCharPerToken = 4

// ExtractFacts computes the parts of a summary that must not depend on a model.
// It is pure, deterministic, and makes no call.
//
// FilesModified comes only from write-shaped tools (see isWriteTool). Read/search
// tools are deliberately excluded: reading a file is not editing it.
func ExtractFacts(items []SummarisableItem) SummaryFacts {
	f := SummaryFacts{
		FilesModified:      []string{},
		RecentToolActivity: []string{},
		ArchivedIDs:        []string{},
	}
	seenFile := map[string]bool{}
	seenID := map[string]bool{}
	activity := []string{}

	for _, it := range items {
		if it.ToolName != "" {
			activity = append(activity, it.ToolName)
		}
		if it.ToolName != "" && isWriteTool(it.ToolName) {
			for _, p := range filePaths(it.Content) {
				if seenFile[p] {
					continue
				}
				seenFile[p] = true
				f.FilesModified = append(f.FilesModified, p)
			}
		}
		// Pointers are harvested from every item, prose or tool. FindPointers is
		// the only id source on purpose: its charset is [A-Za-z0-9:_.-]+ and it
		// requires the [[elided …]] wrapper, which is exactly what keeps junk like
		// a literal `id=%s` or `id=…)"` out of ArchivedIDs. Do not add a second,
		// looser id scrape.
		for _, p := range compaction.FindPointers(it.Content) {
			if p.ID == "" || seenID[p.ID] {
				continue
			}
			seenID[p.ID] = true
			f.ArchivedIDs = append(f.ArchivedIDs, p.ID)
		}
	}

	if n := len(activity); n > recentToolActivityLimit {
		activity = activity[n-recentToolActivityLimit:]
	}
	f.RecentToolActivity = activity
	return f
}

// Summarise condenses items.
//
// budgetTokens is the token budget the digest has to live in; it sizes the model
// input and gates the call. preSkip lets the CALLER pass a reason this package
// cannot know — an offline compaction backend, an auth-poisoned client, a
// subagent denied the model — and short-circuits to LocalDigest without touching
// chat.
//
// Invariants:
//   - Facts are always ExtractFacts(items), whatever the model said.
//   - An error and a non-empty SkipReason are never both returned.
//   - On provider error it returns (Summary{}, SkipNone, err): "attempted and
//     failed" stays distinguishable from "never tried", and the caller can still
//     fall back to LocalDigest.
//   - A completion that yields no usable narrative degrades to the local digest
//     and reports Authored == AuthoredLocal, never "model".
func Summarise(ctx context.Context, chat ChatFn, items []SummarisableItem, kind SummaryKind, budgetTokens int, preSkip SkipReason) (Summary, SkipReason, error) {
	if preSkip != SkipNone {
		return LocalDigest(items, kind), preSkip, nil
	}
	if chat == nil {
		return LocalDigest(items, kind), SkipNoProvider, nil
	}
	if len(items) == 0 {
		return LocalDigest(items, kind), SkipNone, nil
	}
	if budgetTokens < minSummaryTokens {
		return LocalDigest(items, kind), SkipBudgetTooSmall, nil
	}

	user := summariseUserPrompt(items, kind, budgetTokens)
	reply, err := chat(ctx, summariseSystemPrompt(kind), user)
	if err != nil {
		return Summary{}, SkipNone, err
	}

	completed, findings, remaining := parseSections(reply)
	if completed == "" && findings == "" && remaining == "" {
		return LocalDigest(items, kind), SkipNone, nil
	}
	completed, findings, remaining = clampSections(completed, findings, remaining)

	facts := ExtractFacts(items)
	s := Summary{
		CompletedWork: completed,
		KeyFindings:   findings,
		RemainingWork: remaining,
		Facts:         facts,
		TokensBefore:  estimateTokens(items),
		TokensAfter:   tokensOfParts(completed, findings, remaining, factsText(facts)),
		Authored:      AuthoredModel,
	}
	return s, SkipNone, nil
}

// LocalDigest is the deterministic, call-free digest. It is what every skip path
// returns and what the caller falls back to after a provider failure, so its
// Facts are identical to ExtractFacts(items) by construction. Narrative is the
// first line of each prose item, capped.
func LocalDigest(items []SummarisableItem, kind SummaryKind) Summary {
	facts := ExtractFacts(items)

	lines := []string{}
	for _, it := range items {
		if it.ToolName != "" {
			continue // prose only: tool output is local noise, facts cover it
		}
		line := firstLine(it.Content)
		if line == "" {
			continue
		}
		lines = append(lines, "- "+truncateRunes(line, localLineChars))
		if len(lines) >= localLineLimit {
			break
		}
	}

	completed := strings.Join(lines, "\n")
	if completed == "" {
		completed = "(local digest: no prose items, no model call)"
	}
	remaining := "(local digest: no model-authored plan; re-read the files listed under Facts before any further edit)"
	if kind == SummaryTerminal {
		remaining = "(local hand-off digest written without a model: state is unverified; confirm the files under Facts before finishing the task)"
	}
	completed, findings, remaining := clampSections(completed, factsText(facts), remaining)

	return Summary{
		CompletedWork: completed,
		KeyFindings:   findings,
		RemainingWork: remaining,
		Facts:         facts,
		TokensBefore:  estimateTokens(items),
		TokensAfter:   tokensOfParts(completed, findings, remaining),
		Authored:      AuthoredLocal,
	}
}

// summariseSystemPrompt asks ONLY for the narrative sections. It states plainly
// that file paths and archived ids are recorded elsewhere so the model has no
// reason to invent them, and that any list it writes is discarded.
func summariseSystemPrompt(kind SummaryKind) string {
	var b strings.Builder
	b.WriteString("You compress one coding-agent transcript into a context-replacement digest.\n")
	if kind == SummaryTerminal {
		b.WriteString("Your reader is the orchestrator that never saw this transcript: write a hand-off digest a fresh subagent could resume from, and be explicit about what is finished and what is not.\n")
	} else {
		b.WriteString("Your reader is the SAME agent, mid-task, whose earlier turns are about to be dropped from context: it KEEPS WORKING. Say what was in flight at the cut, what was checked and what was not, and what to check next, in order.\n")
	}
	b.WriteString("\nWrite exactly these sections, with these headings, in this order:\n\n")
	b.WriteString("## Completed Work\n")
	b.WriteString("## Key Findings\n\n")
	b.WriteString("## Remaining Work & Next Steps\n\n")
	b.WriteString("report only what the transcript shows; do not invent files, commands, or outcomes\n\n")
	b.WriteString("- Do NOT write a files-modified list and do NOT list archived run ids: the harness computes \"Files Modified\" and the archived ids in Go and stores them in separate fields. Your copies are discarded, and a path you guessed is worse than no path.\n")
	b.WriteString("- Concrete beats fluent: exact symbols, error strings, decisions and their reasons.\n")
	b.WriteString("- Distinguish what was VERIFIED from what was merely ATTEMPTED. Never report unverified work as done.\n")
	if kind == SummaryContinuation {
		b.WriteString("- In Remaining Work, lead with the change that was in flight and the next 2-4 checks, in the order to run them.\n")
	} else {
		b.WriteString("- In Remaining Work, write the resume instructions a fresh subagent needs, including anything only this transcript knows.\n")
	}
	b.WriteString("- No preamble, no code fences, no apologies. Under 350 words total.\n")
	return b.String()
}

// summariseUserPrompt renders the transcript for the model. It is deterministic:
// one whitespace-collapsed line per item, and when the budget is tight the OLDEST
// items are dropped, never the newest.
func summariseUserPrompt(items []SummarisableItem, kind SummaryKind, budgetTokens int) string {
	body := renderTranscript(items, budgetTokens*transcriptCharPerToken)
	return "TRANSCRIPT (" + kind.String() + "):\n" + body +
		"\n\nEND OF TRANSCRIPT\nWrite the digest now, narrative sections only."
}

func renderTranscript(items []SummarisableItem, maxChars int) string {
	if maxChars < 1 {
		maxChars = 1
	}
	lines := make([]string, 0, len(items))
	for _, it := range items {
		lines = append(lines, renderItem(it))
	}
	kept := make([]string, 0, len(lines))
	used := 0
	for i := len(lines) - 1; i >= 0; i-- {
		if len(lines[i]) > maxChars {
			lines[i] = truncateRunes(lines[i], maxChars)
		}
		if used+len(lines[i])+1 > maxChars {
			break
		}
		used += len(lines[i]) + 1
		kept = append(kept, lines[i])
	}
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	return strings.Join(kept, "\n")
}

func renderItem(it SummarisableItem) string {
	role := it.Role
	if role == "" {
		role = "item"
	}
	body := strings.Join(strings.Fields(it.Content), " ")
	body = truncateRunes(body, perItemTranscriptChars)
	if it.ToolName != "" {
		return role + " [" + it.ToolName + "] " + body
	}
	return role + ": " + body
}

// parseSections splits a model reply into the three narrative sections. Unknown
// headings fold into the section above them (or Completed Work at the start), and
// a model-authored Files Modified section is DROPPED: Facts owns it. Invalid UTF-8
// in the reply is sanitised here so hostile bytes cannot reach storage.
func parseSections(reply string) (completed, findings, remaining string) {
	bufs := [4]*strings.Builder{{}, {}, {}, {}}
	current := secCompleted
	for _, line := range strings.Split(reply, "\n") {
		if label, ok := headingLabel(line); ok {
			current = classifyHeading(label)
			continue
		}
		bufs[current].WriteString(line)
		bufs[current].WriteString("\n")
	}
	return clean(bufs[secCompleted]), clean(bufs[secFindings]), clean(bufs[secRemaining])
}

// Section buckets for parseSections.
const (
	secCompleted = iota
	secFindings
	secRemaining
	secIgnored // a model-authored files list: dropped, Facts owns it
)

func clean(b *strings.Builder) string {
	if b == nil {
		return ""
	}
	return strings.TrimSpace(strings.ToValidUTF8(b.String(), string(utf8.RuneError)))
}

// headingLabel reports whether a line is a section heading, returning its text.
func headingLabel(line string) (string, bool) {
	t := strings.TrimSpace(line)
	if t == "" || len(t) > 80 {
		return "", false
	}
	if strings.HasPrefix(t, "#") {
		return strings.TrimSpace(strings.TrimLeft(t, "#")), true
	}
	if strings.HasSuffix(t, ":") && len(strings.Fields(t)) <= 5 {
		return strings.TrimSpace(strings.TrimSuffix(t, ":")), true
	}
	return "", false
}

func classifyHeading(label string) int {
	only := strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) {
			return r
		}
		return -1
	}, strings.ToLower(label))
	switch {
	case (strings.Contains(only, "file") || strings.Contains(only, "files")) && strings.Contains(only, "modified"):
		return secIgnored // the harness computes this list
	case strings.Contains(only, "finding"), strings.Contains(only, "discovery"):
		return secFindings
	case strings.Contains(only, "remaining"), strings.Contains(only, "next"),
		strings.Contains(only, "todo"), strings.Contains(only, "step"):
		return secRemaining
	case strings.Contains(only, "complete"), strings.Contains(only, "done"), strings.Contains(only, "work"):
		return secCompleted
	default:
		return secCompleted
	}
}

// clampSections keeps the authored narrative inside maxSummaryChars: if it
// overflows, each section gets an equal share so one runaway section cannot
// starve the others. Truncation is rune-safe.
func clampSections(completed, findings, remaining string) (string, string, string) {
	if len(completed)+len(findings)+len(remaining) <= maxSummaryChars {
		return completed, findings, remaining
	}
	share := maxSummaryChars / 3
	return truncateRunes(completed, share), truncateRunes(findings, share), truncateRunes(remaining, share)
}

func truncateRunes(s string, max int) string {
	if len(s) <= max {
		return s
	}
	const ell = "…"
	if max < len(ell) {
		return ""
	}
	budget := max - len(ell)
	cut := 0
	for i, r := range s {
		w := utf8.RuneLen(r)
		if i+w > budget {
			break
		}
		cut = i + w
	}
	return s[:cut] + ell
}

func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(line); t != "" {
			return t
		}
	}
	return ""
}

// estimateTokens is the len(s)/4 estimate over every item's bytes.
func estimateTokens(items []SummarisableItem) int {
	n := 0
	for _, it := range items {
		n += len(it.Content) + len(it.ToolName) + len(it.Role)
	}
	return n / transcriptCharPerToken
}

func tokensOfParts(parts ...string) int {
	n := 0
	for _, p := range parts {
		n += len(p)
	}
	return n / transcriptCharPerToken
}

// factsText renders facts for a human-readable digest. It is a convenience view;
// callers that need the truth read SummaryFacts.
func factsText(f SummaryFacts) string {
	return fmt.Sprintf("Files modified (%d): %s\nRecent tool activity: %s\nArchived run ids: %s",
		len(f.FilesModified), joinOrNone(f.FilesModified), joinOrNone(f.RecentToolActivity), joinOrNone(f.ArchivedIDs))
}

func joinOrNone(ss []string) string {
	if len(ss) == 0 {
		return "none"
	}
	return strings.Join(ss, ", ")
}

// isWriteTool reports whether a tool can change files. The three names are the
// repo's writers; any name containing "edit" or "write" is ALSO treated as
// write-shaped. That is deliberate: a newly added writer (or an MCP tool from
// outside this repo) must not silently drop out of FilesModified. The cost of a
// false positive is one extra path in a list; the cost of a false negative is a
// lost edit.
func isWriteTool(name string) bool {
	n := strings.ToLower(name)
	switch n {
	case "write_file", "target_edit", "write_implementation_plan":
		return true
	}
	return strings.Contains(n, "edit") || strings.Contains(n, "write")
}

// argsPathRe reads a path out of the JSON arguments a tool call carries. This is
// the authoritative tier.
var argsPathRe = regexp.MustCompile(`"(?:file|path|file_path|notebook_path)"\s*:\s*"([^"\\\n]{1,512})"`)

// loosePathRe finds dotted filenames in prose such as "Successfully wrote to
// /workspace/x/y.go". It is the conservative tier and is filtered hard below.
var loosePathRe = regexp.MustCompile(`[A-Za-z0-9_.~/-]*[A-Za-z0-9_~/-]\.[A-Za-z][A-Za-z0-9]{0,7}`)

// codeExts qualify an unqualified name ("summarise.go"). Without a slash, a token
// is only trusted if it ends in something a source tree actually contains, which
// is what keeps "example.com" out of Files Modified.
var codeExts = map[string]bool{
	".go": true, ".mod": true, ".sum": true, ".py": true, ".ts": true, ".tsx": true,
	".js": true, ".jsx": true, ".mjs": true, ".json": true, ".jsonl": true, ".yaml": true,
	".yml": true, ".toml": true, ".md": true, ".mdx": true, ".txt": true, ".rs": true,
	".c": true, ".h": true, ".cc": true, ".cpp": true, ".hpp": true, ".java": true,
	".rb": true, ".sh": true, ".bash": true, ".sql": true, ".html": true, ".css": true,
	".scss": true, ".xml": true, ".proto": true, ".tf": true, ".vue": true, ".svelte": true,
}

// filePaths extracts file paths from one write-shaped tool item: first the JSON
// argument, then dotted filenames in the result prose.
func filePaths(content string) []string {
	out := []string{}
	seen := map[string]bool{}
	add := func(s string) {
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	for _, m := range argsPathRe.FindAllStringSubmatch(content, -1) {
		if sanePathToken(m[1]) {
			add(m[1])
		}
	}
	for _, m := range loosePathRe.FindAllString(content, -1) {
		if !sanePathToken(m) {
			continue
		}
		if !strings.Contains(m, "/") && !codeExts[strings.ToLower(path.Ext(m))] {
			continue
		}
		add(m)
	}
	return out
}

// sanePathToken rejects the shapes that burned real handoffs: printf residue
// (`id=%s`), clipped unicode (`id=…)"`), placeholders and punctuation-only tails.
func sanePathToken(s string) bool {
	if s == "" || len(s) > 512 {
		return false
	}
	if !utf8.ValidString(s) {
		return false
	}
	if strings.ContainsAny(s, " \t\n\r\"'`()[]{}<>|&$*?!#,;:%^~+=@") {
		return false
	}
	if strings.Contains(s, "..") {
		return false
	}
	if strings.HasPrefix(s, ".") && !strings.HasPrefix(s, "./") {
		return false
	}
	if strings.HasPrefix(s, "-") || strings.HasPrefix(s, "/") && len(s) < 2 {
		return false
	}
	base := path.Base(s)
	if base == "" || base == "." || base == "/" || base == "-" {
		return false
	}
	return true
}
