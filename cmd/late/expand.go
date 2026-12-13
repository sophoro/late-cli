package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"late/internal/compaction"
	"late/internal/helptext"
	"late/internal/pathutil"
)

// expandInlineLimit is the largest original the CLI prints straight to stdout.
//
// An archived run is large by definition — being too big for context is the
// only reason compaction relocated it — so the file spill is the default shape
// for the payload and inline printing is the convenience path for the small
// records a user actually wants in a pipe. The number is a terminal-width
// judgement, not an API limit: 64 KiB is a few hundred lines of dense output,
// which is what a shell reader can still take in, and anything bigger is
// better opened in an editor than scrolled past.
const expandInlineLimit = 64 << 10

// expandDefaultLimit is how many rows -list / -search print when -limit is
// not given. It mirrors the TUI's listing size so both surfaces answer "what
// did you archive?" with the same number of rows.
const expandDefaultLimit = 50

// expandSummaryWidth is the rendered width of the summary column. Summaries
// are one-line digests but unbounded in length, and a listing whose rows wrap
// cannot be scanned — the clip is a display concern only, never a claim about
// the stored text (the id still returns every byte).
const expandSummaryWidth = 60

// handleExpandCommand dispatches `late expand` over the compaction archive and
// returns the process exit code (main() os.Exit's with it, exactly like
// handleConfigCommand): a subcommand that called os.Exit itself would skip the
// deferred cleanup the process relies on, and would be untestable.
//
// Exit codes:
//
//	0  success, or an empty/absent archive (nothing archived is not a failure)
//	1  unknown id, unreadable store, or a failed spill
//	2  no args, no recognised verb, or a bad flag (usage on stderr)
//
// Output is plain text on every path: this command runs over ssh, in CI and
// under a pipe, where a TTY may not exist and an escape sequence would corrupt
// the bytes being captured.
func handleExpandCommand(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("expand", flag.ContinueOnError)
	// The flag package's output is captured instead of forwarded, and its
	// usage func is muted, because ContinueOnError would otherwise print the
	// parse message AND the whole per-flag dump (default Usage calls
	// PrintDefaults) — about fifteen lines for a one-word mistake. What is kept
	// is the message itself, which is the only thing that names the offending
	// flag; the dump becomes opt-in via -h. See the Parse error branch below.
	var parseOut bytes.Buffer
	fs.SetOutput(&parseOut)
	fs.Usage = func() {}
	listFlag := fs.Bool("list", false, "list the compaction archive, newest first")
	searchFlag := fs.String("search", "", "lexical search over archived ids, summaries, purposes, tools, kinds (no ranking)")
	explainFlag := fs.String("explain", "", "explain one archived id as a one-line digest, without its body")
	limitFlag := fs.Int("limit", expandDefaultLimit, fmt.Sprintf("max rows -list/-search print (ceiling %d)", compaction.MaxListArchivedLimit))
	fileFlag := fs.Bool("file", false, "force a file spill even when the original would fit inline")
	outFlag := fs.String("out", "", "directory to spill into (default <data dir>/expanded)")
	helpFlag := fs.Bool("h", false, "print the full flag list (the long form is opt-in; an error costs the short hint)")
	fs.BoolVar(helpFlag, "help", false, "same as -h")

	// A parse failure gets exactly ONE explanation on stderr: the flag
	// package's own words (which say WHICH flag was wrong) as the reason line,
	// then the short hint. The package's own usage dump is muted above, so a
	// mistake costs a hint rather than a screenful — the long form is `-h`.
	if err := fs.Parse(args); err != nil {
		reason := strings.TrimSpace(parseOut.String())
		if reason == "" {
			// Never expected (the package always explains a parse failure), but
			// swallowing the reason silently would be worse than a generic line.
			reason = "the flag is not defined"
		}
		fmt.Fprintf(stderr, "Error: unknown flag for %q: %s\n", "late expand", reason)
		expandUsage(stderr)
		return 2
	}

	// -h/-help is the opt-in long form, on stdout, and succeeds: help was asked
	// for and help was given. It is the only path that prints every flag, and it
	// prints them once, straight from the registrations (see expandUsageDetail).
	if *helpFlag {
		expandUsageDetail(stdout, fs)
		return 0
	}

	// Two positional ids is always a mistake — there is one archive lookup per
	// invocation and no way to guess which id the user meant. Note that the
	// flag package stops at the first non-flag word, so a flag typed after the
	// id arrives as a second positional here; that is the case this catches.
	if fs.NArg() > 1 {
		fmt.Fprintf(stderr, "Error: unexpected argument %q (one id at most; flags go before the id)\n", fs.Arg(1))
		expandUsage(stderr)
		return 2
	}
	id := strings.TrimSpace(fs.Arg(0))

	// Verb validation happens before the store is opened: a usage error is a
	// fact about the command line, and it must not depend on the filesystem,
	// on a data directory existing, or on the archive being readable. `late
	// expand` with no arguments must print usage on a machine with no archive
	// and on a machine where the store file is corrupt, identically.
	if id == "" && !*listFlag && *searchFlag == "" && *explainFlag == "" {
		fmt.Fprintln(stderr, "Error: nothing to do (give an id, or -list, or -search, or -explain)")
		expandUsage(stderr)
		return 2
	}
	// An id alongside -list/-search is ambiguous: one asks for a single run's
	// bytes, the other asks for the whole archive. Guessing would either dump
	// 500 rows the user did not want or restore a run they only wanted listed.
	if id != "" && (*listFlag || *searchFlag != "") {
		fmt.Fprintln(stderr, "Error: an id cannot be combined with -list or -search")
		expandUsage(stderr)
		return 2
	}
	// -list and -search both set is likewise ambiguous: two different row sets,
	// and neither ordering is the "one rule" the listing documents.
	if *listFlag && *searchFlag != "" {
		fmt.Fprintln(stderr, "Error: -list and -search are alternatives, not filters")
		expandUsage(stderr)
		return 2
	}

	store, ok := openExpandStore(stderr)
	if !ok {
		return 1
	}
	if store == nil {
		// openExpandStore only yields a nil store when no archive path could be
		// resolved, i.e. nothing could ever have been written. Say so and exit
		// 0 — reporting "unknown id" here would imply the archive lost the run.
		fmt.Fprintln(stdout, "no compaction archive yet")
		return 0
	}

	switch {
	case *explainFlag != "":
		return expandExplain(store, stdout, stderr, strings.TrimSpace(*explainFlag))
	case *listFlag:
		return expandList(store, stdout, *limitFlag)
	case *searchFlag != "":
		return expandSearch(store, stdout, *searchFlag, *limitFlag)
	default:
		return expandOriginal(store, stdout, stderr, id, *fileFlag, *outFlag)
	}
}

// openExpandStore opens the archive for a CLI run. It deliberately does NOT
// reuse cmd/late/main.go's openCompactionStore: that one degrades to a fresh
// in-memory store when the file cannot be opened, which is right for a TUI
// (a session must survive its persistence layer failing) and wrong here — an
// empty in-memory store would make `late expand <id>` report "no such id" for
// an id that is sitting on disk, and the user would conclude the archive lost
// it. A CLI has no session to keep alive, so an unopenable store is an error
// the caller must see, with exit 1.
func openExpandStore(stderr io.Writer) (*compaction.Store, bool) {
	path, err := compaction.DefaultStorePath()
	if err != nil {
		// No resolvable path means no archive could ever have been written:
		// that is an empty archive, not a failure, so the caller prints an
		// honest "nothing archived yet" and exits 0.
		return nil, true
	}
	// The store has no Close method — it flushes on every write, so there is no
	// buffered state to lose on this short-lived process and nothing to defer.
	store, err := compaction.OpenStore(path)
	if err != nil {
		fmt.Fprintf(stderr, "Error: compaction archive at %s is unreadable: %v\n", path, err)
		return nil, false
	}
	return store, true
}

// expandExplain prints one id's digest and nothing else — the body stays in
// the archive, which is the point of `-explain` on an id whose run is megabytes.
func expandExplain(store *compaction.Store, stdout, stderr io.Writer, id string) int {
	if id == "" {
		fmt.Fprintln(stderr, "Error: -explain needs an id")
		expandUsage(stderr)
		return 2
	}
	digest, ok := compaction.ExplainArchive(store, id)
	if !ok {
		fmt.Fprintf(stderr, "Error: unknown archived id %q\n", id)
		return 1
	}
	// ExplainArchive's line already ends with compaction.ExpandRestoreLine(id),
	// so the restore verb a user reads here is the verb they type, spelled once
	// in internal/compaction rather than re-inlined per surface.
	fmt.Fprintln(stdout, digest)
	return 0
}

// expandList prints the archive listing.
func expandList(store *compaction.Store, stdout io.Writer, limit int) int {
	// The limit is applied AFTER ordering, not passed down to ListArchived:
	// ListArchived truncates in store order (oldest first), so clamping there
	// and sorting afterwards would show the N OLDEST runs under a listing that
	// promises the newest — the rows a user would then act on are the wrong
	// ones. Asking for the capped window keeps the sort total, and the cap is
	// already the store's own ceiling.
	rows := clampExpandRows(orderExpandRefs(compaction.ListArchived(store, compaction.MaxListArchivedLimit)), limit)
	if len(rows) == 0 {
		// An empty archive is the normal state of a fresh install; exit 0 and
		// say so plainly rather than leaving the user with a bare header.
		fmt.Fprintln(stdout, "no archived runs yet")
		return 0
	}
	writeExpandRows(stdout, rows)
	return 0
}

// expandSearch filters the listing lexically.
//
// There is NO scoring backend in a CLI run: this process opens no pipeline
// client, so there is no semantic ranking available and a caller must not
// assume one. What remains is a case-insensitive substring filter over the
// fields a listing already carries, and the printed header says so — a user
// who wanted "the run about the flaky test" and got an arbitrary lexical order
// has to learn that from the output, not from a later surprise.
func expandSearch(store *compaction.Store, stdout io.Writer, query string, limit int) int {
	q := strings.ToLower(strings.TrimSpace(query))
	// The listing API clamps how many records it will hand back
	// (compaction.MaxListArchivedLimit), and asking for that maximum is the
	// widest window it offers. A run archived before that window therefore
	// cannot match here — which is exactly the limitation the header note
	// warns about, and why -limit does not also raise the searched set.
	candidates := orderExpandRefs(compaction.ListArchived(store, compaction.MaxListArchivedLimit))
	var matches []compaction.ArchivedRef
	for _, ref := range candidates {
		if expandRefMatches(ref, q) {
			matches = append(matches, ref)
		}
	}
	fmt.Fprintln(stdout, "no compaction pipeline — lexical order")
	if len(matches) == 0 {
		// No match is not an error: the query was valid, the archive simply has
		// nothing to say. Exit 0 so `late expand -search x && ...` keeps going.
		fmt.Fprintf(stdout, "no archived runs match %q\n", query)
		return 0
	}
	writeExpandRows(stdout, clampExpandRows(matches, limit))
	return 0
}

// expandRefMatches reports whether any listing field of ref contains q
// (case-folded). An empty q matches everything, which is how "-search \"\""
// degrades to a plain listing rather than to zero rows.
func expandRefMatches(ref compaction.ArchivedRef, q string) bool {
	if q == "" {
		return true
	}
	for _, field := range []string{ref.ID, ref.Summary, ref.Purpose, ref.Tool, ref.Kind, string(ref.Content)} {
		if strings.Contains(strings.ToLower(field), q) {
			return true
		}
	}
	return false
}

// orderExpandRefs returns the listing rows in display order: newest first.
//
// One rule, two surfaces — this mirrors internal/tui.sortExpandEntries so the
// terminal listing and the TUI's expand view never disagree about which run is
// "the last one archived". ListArchived returns insertion order, so its index
// is the sequence number; newest is therefore the largest Seq, i.e. the
// reverse of what the store hands back. Bytes desc then ID asc break ties
// without a second read of the store: they are what keeps a listing total (and
// so stable) when two records share a sequence position, exactly as in the TUI.
func orderExpandRefs(refs []compaction.ArchivedRef) []compaction.ArchivedRef {
	rows := make([]expandRowRef, 0, len(refs))
	for i, ref := range refs {
		rows = append(rows, expandRowRef{ArchivedRef: ref, seq: i})
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].seq != rows[j].seq {
			return rows[i].seq > rows[j].seq
		}
		if rows[i].Bytes != rows[j].Bytes {
			return rows[i].Bytes > rows[j].Bytes
		}
		return rows[i].ID < rows[j].ID
	})
	out := make([]compaction.ArchivedRef, len(rows))
	for i, row := range rows {
		out[i] = row.ArchivedRef
	}
	return out
}

// expandRowRef pairs a listing row with its store sequence index, which
// orderExpandRefs needs for the newest-first comparison and ArchivedRef
// deliberately does not carry (it is a projection of a record, not of the
// store's ordering).
type expandRowRef struct {
	compaction.ArchivedRef
	seq int
}

// clampExpandRows applies -limit to already-ordered rows, clamping the same way
// compaction.ListArchived does: a caller asking for more than the ceiling gets
// the ceiling, because the limit protects the reader and not the producer. A
// non-positive -limit is treated as the default rather than as "print nothing"
// — printing nothing for a typo is how a user concludes the archive is empty.
func clampExpandRows(refs []compaction.ArchivedRef, limit int) []compaction.ArchivedRef {
	if limit <= 0 {
		limit = expandDefaultLimit
	}
	if limit > compaction.MaxListArchivedLimit {
		limit = compaction.MaxListArchivedLimit
	}
	if len(refs) > limit {
		return refs[:limit]
	}
	return refs
}

// writeExpandRows renders the listing header and rows. Plain text, fixed
// columns: this output is grepped and pasted into issues, so it must survive
// without colour, and a wrapped row cannot be scanned.
func writeExpandRows(stdout io.Writer, rows []compaction.ArchivedRef) {
	fmt.Fprintf(stdout, "%-16s %-16s %-18s %10s %8s %5s %8s  %s\n",
		"ID", "KIND", "FOR", "BYTES", "TOKENS", "HITS", "EXPANDS", "SUMMARY")
	for _, ref := range rows {
		fmt.Fprintf(stdout, "%-16s %-16s %-18s %10d %8d %5d %8d  %s\n",
			ref.ID, dashEmpty(ref.Kind), dashEmpty(ref.Purpose),
			ref.Bytes, ref.Tokens, ref.Hits, ref.Expands,
			clipExpandSummary(ref.Summary))
	}
}

// dashEmpty renders an absent field as "-" so a column never collapses into
// the next one. Unknown is shown as absent, never guessed.
func dashEmpty(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// clipExpandSummary cuts a summary to the summary column on a rune boundary.
// An empty summary (a record written before summaries existed) stays empty —
// the id still explains it via -explain, which falls back to the text.
func clipExpandSummary(s string) string {
	if expandSummaryWidth < 2 {
		return ""
	}
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) <= expandSummaryWidth {
		return string(r)
	}
	return string(r[:expandSummaryWidth-1]) + "…"
}

// expandOriginal restores one archived original: inline when it is small, as a
// file when it is not.
//
// Inline mode keeps stdout byte-pure — the explain digest goes to stderr — so
// `late expand r:abcd > out.txt` produces the original bytes and NOTHING else:
// no header, no size line, and no trailing newline that the archive never
// held. That is the whole contract of the redirect, and it is why the digest
// cannot be printed first on stdout even though it would read better there.
//
// There is deliberately no truncated-inline mode: half an original printed on
// stdout is indistinguishable from the whole one to whatever consumed the
// pipe, so an oversized payload spills to a file instead and the printed line
// names the path. Consequently no "… [N more bytes]" note is ever emitted.
func expandOriginal(store *compaction.Store, stdout, stderr io.Writer, id string, forceFile bool, out string) int {
	text, ok := store.Get(id)
	if !ok {
		fmt.Fprintf(stderr, "Error: unknown archived id %q\n", id)
		return 1
	}
	// The digest is printed whenever it can be obtained, so a user who asked
	// for an id by copy-paste out of a pointer line can confirm the run is the
	// one they meant before opening 60 KiB of output.
	digest, _ := compaction.ExplainArchive(store, id)

	if !forceFile && len(text) <= expandInlineLimit {
		if digest != "" {
			fmt.Fprintln(stderr, digest)
		}
		// Verbatim: the archive holds exactly what was taken out of context,
		// and WriteArchiveOriginal's rule (no trailing newline invented)
		// applies to the inline path too.
		fmt.Fprint(stdout, text)
		return 0
	}

	dir, tempFallback := expandSpillDir(out)
	path, err := compaction.WriteArchiveOriginal(store, id, dir)
	if err != nil {
		// Includes an -out that cannot be created (read-only mount, a file in
		// the way) and an id that is not a usable file name. Both mean the
		// restore did not happen, so the user must get a non-zero status.
		fmt.Fprintf(stderr, "Error: cannot restore %s: %v\n", id, err)
		return 1
	}
	if digest != "" {
		fmt.Fprintln(stdout, digest)
	}
	line := fmt.Sprintf("restored %s · %s", id, path)
	if tempFallback {
		// Say so: a spill into the temp dir does not survive a reboot, and the
		// alternative — dying on an unreadable data directory — loses the
		// original outright.
		line += " (temp dir)"
	}
	fmt.Fprintln(stdout, line)
	return 0
}

// expandSpillDir resolves the spill destination: -out verbatim when given
// (errors from creating it surface through WriteArchiveOriginal, so the user
// sees the real filesystem message rather than a fallback they never asked
// for), otherwise <data dir>/expanded, otherwise the temp dir.
func expandSpillDir(override string) (dir string, tempFallback bool) {
	if override != "" {
		return override, false
	}
	lateDir, err := pathutil.LateDataDir()
	if err != nil {
		return os.TempDir(), true
	}
	return filepath.Join(lateDir, "expanded"), false
}

// expandSynopsis is expand's headline line. It stays at column 0 — a synopsis is
// a headline, not a row, and every other subcommand prints its own at column 0 —
// and it says `Usage:` with a capital U because that is what the rest of the
// binary says; expand was the last lowercase holdout.
const expandSynopsis = "Usage: late expand [-list] [-search <q>] [-explain <id>] [-limit N] [-file] [-out <dir>] [-h] [<id>]"

// expandRules is the pair of rules a first-time caller actually needs. It is
// printed verbatim at column 0 rather than through helptext.WriteParagraph: the
// second line quotes the pointer-line shape byte for byte, and re-wrapping it
// would make the help document an id that no longer reads like a real one — the
// same reason cmd/late/help.go prints its own "[[elided …]]" example raw.
const expandRules = `Flags must come before the id. An id comes from a pointer line's id= clause,
e.g. the "r:1a2b3c4d" in "[[elided id=r:1a2b3c4d lines=12-40 tokens=310 ...]]".`

// expandArgRow documents the positional operand. It is not a flag, so it is the
// one row that no FlagSet can supply; both forms print it, and it is the row a
// reader needs most, since an id is the normal way to invoke the command.
var expandArgRow = helptext.Row{
	Name: "<id>",
	Desc: "print one archived original (inline when small, a file when large)",
}

// expandShortRows is the CHEAP flag table: what an error path prints without a
// FlagSet in hand and without spending a screen on a mistake. The order is
// mnemonic (verb, then the modifiers of that verb) rather than the alphabetical
// order the flag package would give, and the text is deliberately terser than
// the registration prose.
//
// Two rules keep it honest, both pinned by
// TestExpandUsageListsEveryRegisteredFlagOnce: every registered flag must have
// exactly one row here (a new flag must never be listable but undocumented), and
// a row here must not be the ONLY place a fact is written down — the durable
// wording lives in the registration usage string, which is what `-h` renders.
// The two "(default …)" mentions below are the exception the rule allows: this
// table is not rendered from DefValue, so it has to state them or say nothing.
var expandShortRows = []helptext.Row{
	{Name: "-list", Desc: "list the archive, newest first"},
	{Name: "-search <q>", Desc: "lexical filter over id/summary/for/tool/kind (no ranking)"},
	{Name: "-explain <id>", Desc: "one-line digest of one id, without its body"},
	{Name: "-limit N", Desc: "rows for -list/-search (default 50, ceiling 500)"},
	{Name: "-file", Desc: "spill to a file even when the original would fit inline"},
	{Name: "-out <dir>", Desc: "spill directory (default <data dir>/expanded)"},
	{Name: "-h", Desc: "print the full flag list (the long form is opt-in; an error costs the short hint)"},
	{Name: "-help", Desc: "same as -h"},
}

// expandUsage prints the subcommand's SHORT usage: the synopsis, one line per
// verb/flag, and the two closing rules. Every usage-error path passes stderr —
// usage there explains a mistake, and a mistake must stay cheap to read, which
// is why this is the terse table and never the whole flag dump.
//
// The rows go through helptext rather than a hand-padded literal: this block used
// to pad its descriptions to column 18 while every other help surface in the
// binary moved to helptext.DescColumn, so `late expand` was the one misaligned
// table left.
func expandUsage(w io.Writer) {
	expandUsageWithRows(w, expandShortRows)
}

// expandUsageDetail is the LONG form. Only `-h`/`-help` reaches here, and it goes
// to stdout — help was asked for, so it is not an error and must not be billed as
// one.
//
// It prints the same synopsis and the same closing rules as the short hint, but
// ONE flag table, built from the live FlagSet via VisitAll, in place of the short
// rows. That is the fix for the old shape, which printed the short block AND a
// flag.PrintDefaults() dump: the same seven flags twice, in two styles, worded
// differently, with the dump's TAB-indented descriptions landing at a column of
// its own. Deriving the rows from the registrations means the value names come
// from UnquoteUsage and the "(default X)" clause from DefValue — the long form can
// no longer contradict the flags it documents, and a registration edit shows up in
// help by construction. Rows come from cmd/late/help.go's flagRow, which is in
// this same package, so there is one row-building implementation, not two.
func expandUsageDetail(w io.Writer, fs *flag.FlagSet) {
	rows := make([]helptext.Row, 0, fs.NFlag())
	fs.VisitAll(func(f *flag.Flag) {
		rows = append(rows, flagRow(f))
	})
	expandUsageWithRows(w, rows)
}

// expandUsageWithRows renders the fixed parts of expand's help around one flag
// table, so the short and long forms can never diverge in their synopsis, their
// blank lines, or their closing rules. The positional row is prepended here
// because neither the static table nor the FlagSet carries it.
func expandUsageWithRows(w io.Writer, flags []helptext.Row) {
	fmt.Fprintln(w, expandSynopsis)
	fmt.Fprintln(w)
	helptext.WriteRows(w, append([]helptext.Row{expandArgRow}, flags...))
	fmt.Fprintln(w)
	fmt.Fprintln(w, expandRules)
}
