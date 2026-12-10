package compaction

import (
	"fmt"
	"strings"
)

// maxPurposeTokenChars caps the pointer's for= clause. The clause is a label
// a reader scans, not a sentence — past a few dozen runes it stops being
// something you can take in at a glance, and it is the one clause whose
// value comes from arbitrary run text (PurposeFor's stacktrace phrase), so
// the cap is enforced here rather than trusted from the caller.
const maxPurposeTokenChars = 60

// pointerSummaryCap bounds the pointer's quoted description.
//
// The rule that picks the number: it must stay ABOVE every current
// producer's maximum, so enabling the new clauses never truncates a
// description that used to render whole. The original FormatPointer applied
// no cap at all, and the producers are not all 120-rune producers: the
// summary itself is cut to SummaryMaxChars (120), but
// Pipeline.CompactToolOutput's flushRun prefixes "<role>, <type>: " onto it
// (~160 runes), and the session's flushRun deliberately spends 200 runes on
// its "out of date (…)" reason — the tail of that reason is precisely the
// information the pointer exists to carry, so capping at the summary's own
// width would silently throw it away.
//
// The cap is therefore NOT a formatting budget for normal output; it exists
// only to bound pathological input (a caller handing the renderer a whole
// document as Description could otherwise mint a megabyte pointer line). A
// producer that ever legitimately exceeds 240 runes must RAISE this constant
// rather than let a description lose its tail.
const pointerSummaryCap = 240

// PointerInfo is everything one compaction pointer line can say about
// removed content: which record holds it, where it sat, how big it was, what
// kind of content it was, what it was for, and a preview.
//
// It is the single rendering input for a pointer line, and every field is
// optional in the sense that matters: a zero field emits no clause, so the
// pre-existing callers (which know only id, span, tokens and a summary)
// keep producing byte-identical pointers while the relocation paths that
// also know bytes and classification say more. One writer for the line is
// what keeps the format and pointerPattern in pointer-sync — a producer that
// invented its own clause order would mint pointers no reader parses.
type PointerInfo struct {
	// ID names the store record holding the original — the one field a
	// pointer cannot do without, since it is what the expand tool reads.
	ID string
	// StartLine is the 1-based first line the run occupied; 0 means the
	// span is unknown and no lines clause is emitted.
	StartLine int
	// EndLine is the 1-based last line. The grammar requires both
	// endpoints ("lines=<s>-<e>"), so an unknown end means no lines clause
	// at all rather than an open range: a pointer no reader parses is
	// unrecoverable, which is worse than losing the span.
	EndLine int
	// Bytes is len(original run text); 0 omits the clause. It is measured
	// at elision time and carried, never recomputed at read time.
	Bytes int
	// Kind is the run's content kind from the shared SegmentKind
	// vocabulary; "" omits the clause. Keeping the vocabulary shared is
	// deliberate — a pointer that said "error" or "noise" would name a
	// category the gate does not score against, and a reader could not
	// tell a withheld stacktrace from a withheld log.
	Kind SegmentKind
	// Purpose is the short "what was it for" phrase. It is sanitised on
	// the way out (see SanitizePointerToken) whether or not the caller
	// already sanitised it, so no caller can smuggle a space or a quote
	// into the line. "" omits the clause.
	Purpose string
	// Tokens is the run's estimated token count — mandatory in the
	// grammar, so it renders even at 0.
	Tokens int
	// Description is the pointer's preview of the removed text (the
	// historical "summary"). It is escaped (`\` first, then `"`) and capped
	// at pointerSummaryCap runes — a bound far above what any producer
	// emits, so a description that used to render whole still does (see the
	// constant) — and that is all: its own spacing survives ParsePointer
	// unchanged. A producer that wants a flattened preview flattens it
	// (that is what Summarise does); the renderer must not mutate
	// user-visible text.
	Description string
}

// PointerLine renders one [[elided …]] pointer line — the exact shape
// ParsePointer parses back, with clause order id, lines, bytes, kind, for,
// tokens, then the quoted description.
//
// Compatibility rule, pinned by tests: with Bytes == 0 && Kind == "" &&
// Purpose == "" the output equals the pre-clause FormatPointer bytes
// exactly. Pointers already written to transcripts, shadow logs and JSONL
// archives use that older shape, and readers in other packages match it with
// their own local regexes; optional clauses that appear only when set keep
// those bytes stable while letting new pointers self-describe.
func PointerLine(info PointerInfo) string {
	var b strings.Builder
	b.WriteString("[[elided id=")
	b.WriteString(info.ID)
	if info.StartLine > 0 && info.EndLine > 0 {
		fmt.Fprintf(&b, " lines=%d-%d", info.StartLine, info.EndLine)
	}
	if info.Bytes != 0 {
		fmt.Fprintf(&b, " bytes=%d", info.Bytes)
	}
	if info.Kind != "" {
		fmt.Fprintf(&b, " kind=%s", info.Kind)
	}
	if purpose := SanitizePointerToken(info.Purpose); purpose != "" {
		fmt.Fprintf(&b, " for=%s", purpose)
	}
	fmt.Fprintf(&b, " tokens=%d", info.Tokens)
	fmt.Fprintf(&b, ` "%s"`, escapePointerSummary(info.Description))
	b.WriteString("]]")
	return b.String()
}

// escapePointerSummary escapes a pointer description and nothing else:
// backslashes are escaped before quotes — order matters, escaping quotes
// first would escape the inserted backslashes a second time — and the result
// is capped at pointerSummaryCap runes.
//
// The description's own bytes are deliberately preserved: a summary is
// user-visible text that ParsePointer must hand back unchanged, so
// normalising whitespace here would silently mutate it (a tab-separated
// table preview coming back space-separated, "a  b" coming back "a b") and
// break the round trip the pre-existing round-trip test pins. Flattening is
// the SUMMARY producer's job — Summarise already flattens the line it
// extracts, and every pointer-producing caller in this port passes its
// summary through Summarise — not the renderer's. The one thing the pointer
// itself must not carry is a newline, which escaping cannot fix; callers
// that build a description from arbitrary text are expected to keep it to
// one line (again: Summarise does).
//
// The cap is applied after escaping so the emitted line cannot exceed the
// budget the escape inflated it by; a cut ending on a lone backslash would
// leave a dangling escape the parser reads as escaping the closing quote, so
// such a tail is dropped. It is pointerSummaryCap, NOT SummaryMaxChars: the
// summary producer's 120-rune budget is not the description's, and reusing it
// here would truncate the "<role>, <type>: …" and "out of date (…)"
// descriptions that are longer than the summary they embed (see the
// constant).
func escapePointerSummary(s string) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, `"`, `\"`)
	runes := []rune(s)
	if len(runes) <= pointerSummaryCap {
		return s
	}
	cut := string(runes[:pointerSummaryCap])
	// Drop a trailing backslash: "\ is not a valid escape, and leaving it
	// would let the summary swallow its own closing quote.
	for strings.HasSuffix(cut, `\`) {
		cut = cut[:len(cut)-1]
	}
	return cut
}

// SanitizePointerToken reduces arbitrary text to a token safe for a
// whitespace-delimited, quote-terminated pointer clause: whitespace runs
// become single underscores, characters that could end the clause, open or
// close a pointer, or be read as a clause separator (" " [ ] = , backslash
// and NUL) are removed, and the result is capped at
// maxPurposeTokenChars runes.
//
// Idempotent, and the empty string stays empty (a caller that found nothing
// to say gets no clause rather than "for=none"). It is exported because the
// for= phrase is computed in one place (PurposeFor) but constrained here,
// and any future clause carrying free text should pass through the same
// funnel rather than invent its own rules.
func SanitizePointerToken(s string) string {
	if s == "" {
		return ""
	}
	out := strings.Join(strings.Fields(s), "_")
	out = strings.NewReplacer(
		`"`, "", `[`, "", `]`, "", `=`, "", `,`, "", `\`, "", "\x00", "",
	).Replace(out)
	runes := []rune(out)
	if len(runes) > maxPurposeTokenChars {
		out = string(runes[:maxPurposeTokenChars])
	}
	return out
}
