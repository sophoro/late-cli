// compaction_cli.go holds the CLI surface of the compaction setup flow: the
// five -compaction-setup*/-compaction-assess* booleans, and the single rule
// that decides which combinations of them mean anything at all.
//
// THE INVARIANT: validateCompactionSetupFlags is the ONLY place these
// combinations are judged. main()'s dispatch, the interactive menu and the
// tests all ask it and act on what it returns, so the menu and the flags
// cannot disagree about what a legal invocation is — a combination the menu
// will not offer can never be reached by typing it, and one the flags reject
// can never be talked into running from the menu.
//
// The file is deliberately pure: apart from the compaction types it renders
// and the tabwriter that aligns them, it imports nothing, touches no global,
// and never names the flag package. main.go owns flag.CommandLine and the order
// of the dispatch branches, so it parses the flags and hands the five booleans
// over; that is what makes the rules testable without running main(), and what
// keeps -h rendering single-sourced with the registrations themselves.
package main

import (
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"

	"late/internal/compaction"
)

// compactionSetupFlags is the five setup/assess booleans exactly as parsed —
// no defaults, no resolution, no config: just which of the five the user
// passed. Field names mirror the flag names, so a reader moving between
// main.go's registrations and the dispatch branch never has to translate.
type compactionSetupFlags struct {
	// setup: the interactive config/compaction menu, which confirms before it
	// writes anything.
	setup bool
	// assess: judge the shadow log and print the recommendation. Never writes.
	assess bool
	// assessJSON: the output FORMAT for assess. A format, never a mode: with
	// no assess there is no report to format.
	assessJSON bool
	// apply: build the plan and write it with no prompt. Already prints the
	// plan it applies, so it does not need assess alongside it.
	apply bool
	// projectConfig: which config layer a write lands in — the project layer
	// instead of the user layer. A destination selector, never a mode: with no
	// write in the run it selects nothing.
	projectConfig bool
}

// validateCompactionSetupFlags returns the one-line problems with this
// combination of setup/assess flags, or nil when the combination says exactly
// one thing. It never repairs a combination and never guesses which flag the
// user meant: the whole job is to name the offending flags and say what to run
// instead, because every one of these pairs is ambiguous in a way only the
// user can settle (which one of "ask me" and "do not ask me" did they mean?).
//
// The rules, and the reason each exists:
//
//   - assessJSON without assess: JSON is how the report is printed, not a run
//     that produces one. Silently treating it as assess would emit a JSON
//     document nobody asked to read.
//   - setup with apply: one is "confirm before writing", the other is "write
//     without confirming". Both at once has no answer to the only question
//     that matters.
//   - apply with assess: assess never writes and apply writes, and apply
//     already prints the plan it applies — so the pair is either redundant or
//     a request to both check and commit, which must be two runs.
//   - projectConfig with neither apply nor setup: it picks the file a write
//     goes to, and this run writes nothing. Accepting it would let a
//     read-only run advertise that it targeted the project layer.
//
// An empty set is nil, not a problem: nothing was requested, so nothing can
// be wrong.
func validateCompactionSetupFlags(f compactionSetupFlags) []string {
	var problems []string

	if f.assessJSON && !f.assess {
		problems = append(problems, "-compaction-assess-json is an output format, not a mode: run -compaction-assess -compaction-assess-json for the JSON report, or drop -compaction-assess-json.")
	}
	if f.setup && f.apply {
		problems = append(problems, "-compaction-setup confirms before it writes and -compaction-setup-apply writes without confirming: pass one of them (-compaction-setup for the menu, -compaction-setup-apply for the unattended run).")
	}
	if f.apply && f.assess {
		problems = append(problems, "-compaction-assess never writes while -compaction-setup-apply does, and -compaction-setup-apply already prints the plan it applies: pass one of them (-compaction-assess to read the recommendation, -compaction-setup-apply to write it).")
	}
	if f.projectConfig && !f.apply && !f.setup {
		problems = append(problems, "-compaction-setup-project-config selects the file a write lands in and this run writes nothing: pass it with -compaction-setup-apply or -compaction-setup.")
	}

	return problems
}

// --- the human-readable -compaction-assess report ---------------------------
//
// renderAssessReport is the human half of -compaction-assess: the same
// Assessment the JSON report encodes, laid out in the order the rollout is
// actually read — what was read, whether there is anything in it, whether the
// scorer measured anything at all, what each candidate threshold would have
// done, what the log says overall, what to write, what mode to run next, and
// everything the user must not miss.
//
// It is PURE over its argument: no disk, no configenv, no flag access, and no
// reaching past `a` for a second source. That is what lets a test hand it a
// fixture, and it has one consequence worth naming out loud: a false-negative
// RATE is not part of an Assessment. It is a property of what a session
// actually relocated — and shadow relocates nothing — and its numerator and
// denominator (distinct segments elided at their OWN recorded threshold that
// were later expanded, internal/compaction/shadow.go) are not the numbers a
// replay row carries. Dividing a row's StillMissed by its Relocated would put
// on screen a rate no measurement computed, so this report prints the miss
// COUNTS the Assessment really has and points at -replay-shadow for the rate.
//
// The error result is the write error and nothing else. An absent shadow log is
// the normal state of a fresh install, not a failure: it renders, and returns
// nil.
func renderAssessReport(w io.Writer, a compaction.Assessment) error {
	var b strings.Builder

	// 1. WHAT WAS READ.
	b.WriteString("WHAT WAS READ\n")
	fmt.Fprintf(&b, "shadow log: %s\n", a.ShadowPath)
	if !a.LogPresent {
		// The one case with no further sections. Everything below would print
		// zeros, and a table of zeros reads like a measurement of nothing:
		// 0/0 candidate rows plus a "reference-default" recommendation look
		// like findings when nothing at all was observed. So: what is missing,
		// that it is normal, and the exact command that changes it.
		b.WriteString("\nThere is no shadow log at that path yet — that is normal for a fresh install: compaction modes shadow and enabled are what write it.\n")
		b.WriteString("\nnext step: set compaction-mode: \"shadow\", run a session (a tool result over 4000 bytes and 400 tokens is what gets scored), then run late -compaction-assess again.\n")
		_, err := io.WriteString(w, b.String())
		return err
	}

	// 2. POPULATION — how much there is to judge, and on what.
	b.WriteString("\nPOPULATION\n")
	assessTable(&b, [][]string{
		{"admit decisions (scored samples)", strconv.Itoa(a.Decisions)},
		// The two counts are labelled against each other on purpose: N
		// decisions is not N segments (a segment re-scored in a later turn
		// counts again), and the bar the rollout sets is on decisions.
		{"distinct segments behind those decisions", strconv.Itoa(a.DistinctSegments)},
		{"expand outcomes (distinct item ids)", strconv.Itoa(a.Expands)},
		{"hit outcomes (distinct item ids)", strconv.Itoa(a.Hits)},
		{"used outcomes (expands + hits)", strconv.Itoa(a.UsedOutcomes)},
		{"malformed lines (would not decode)", strconv.Itoa(a.Malformed)},
	})

	// 3. SCORER HEALTH — the Step 3.3 sanity check, stated as what each signal
	// does to the recommendation rather than as a bare bool: a flat log is not
	// a small sample size, and a user who reads "flat_half: true" as "thin
	// data" will keep working in shadow instead of fixing the gateway.
	b.WriteString("\nSCORER HEALTH\n")
	fmt.Fprintf(&b, "score spread: %d samples, min %s, max %s, mean %s\n",
		a.Spread.Samples,
		assessScore(a.Spread.Min), assessScore(a.Spread.Max), assessScore(a.Spread.Mean))
	assessTable(&b, [][]string{
		{"flat-half", assessFlatHalf(a.Spread.FlatHalf)},
		{"clamped", assessClamped(a.Spread.Clamped)},
		{"degenerate", assessDegenerate(a.Spread.Degenerate)},
	})

	// 4. CANDIDATES — the replay sweep. Same column style, same numeric
	// formatting and same tabwriter settings as formatReplayTable
	// (cmd/late/main.go), so the two tables can be read side by side. Rows are
	// printed in the order they arrive — ascending, because that is what
	// ReplayRowsFromEntries promises and what the engine judged — and are never
	// re-sorted here.
	b.WriteString("\nCANDIDATES\n")
	if len(a.Candidates) == 0 {
		b.WriteString("no candidate thresholds were replayed\n")
	} else {
		rows := make([][]string, 0, len(a.Candidates)+1)
		rows = append(rows, []string{"threshold", "kept", "relocated", "share saved", "still missed", "in band"})
		for _, c := range a.Candidates {
			rows = append(rows, []string{
				fmt.Sprintf("%.2f", c.Threshold),
				strconv.Itoa(c.Kept),
				strconv.Itoa(c.Relocated),
				assessShare(c.RelocatedShare),
				strconv.Itoa(c.StillMissed),
				assessInBand(c.InBand),
			})
		}
		assessTable(&b, rows)
		b.WriteString("share saved = relocated / (kept + relocated); in band = that share sits inside the band documented for the resolved backend.\n")
		b.WriteString("still missed counts segments a threshold would have removed that an expand later asked back; the false-negative RATE is not carried by an assessment — late -replay-shadow prints it.\n")
	}

	// 5. VERDICTS — the two axes the recommendation is allowed to rest on.
	b.WriteString("\nVERDICTS\n")
	verdicts := [][]string{
		{"sufficiency", assessText(string(a.Sufficiency))},
		{"calibratability", assessText(string(a.Calibratability))},
	}
	if !a.FitPossible {
		// Only the refusal needs a line: the absence of calibrated overrides
		// is otherwise indistinguishable from a fit that ran and found nothing
		// worth overriding.
		verdicts = append(verdicts, []string{"fit", "not possible: " + assessText(a.FitReason)})
	}
	assessTable(&b, verdicts)

	// 6. RECOMMENDATION — the threshold to write, the tier it came from, and
	// every value that was thrown out on the way to it.
	b.WriteString("\nRECOMMENDATION\n")
	rec := [][]string{
		{"threshold", planFormatFloat(a.Recommendation.Threshold)},
		{"source", assessText(a.Recommendation.Source)},
		{"rationale", assessText(a.Recommendation.Rationale)},
	}
	// Overrides are a map, and map order is not reproducible: sorted, so two
	// runs of the same log produce the same report byte for byte.
	if len(a.Recommendation.Overrides) > 0 {
		keys := make([]string, 0, len(a.Recommendation.Overrides))
		for key := range a.Recommendation.Overrides {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			rec = append(rec, []string{"override " + key, planFormatFloat(a.Recommendation.Overrides[key])})
		}
	}
	// Each dropped entry already names its own reason ("tool:bash=0 (…)"), so
	// it is printed verbatim: the wording is the engine's, shared with the
	// JSON report and the warnings.
	for _, dropped := range a.Recommendation.OverridesDropped {
		rec = append(rec, []string{"dropped", dropped})
	}
	assessTable(&b, rec)

	// 7. NEXT MODE — a suggestion; nothing here writes, and nothing here can.
	b.WriteString("\nNEXT MODE\n")
	if a.SuggestedMode != "" {
		b.WriteString(a.SuggestedMode + "\n")
	} else {
		b.WriteString("no mode change suggested\n")
	}
	b.WriteString("a suggestion only — an assessment never writes; -compaction-setup-apply is what commits a mode.\n")

	// 8. WARNINGS — already deduplicated in first-seen order and normalised to
	// single lines by the engine, so they are copied out verbatim: one per
	// line, never re-flowed, because each one cites the doc step that justifies
	// it and a wrapped citation is a citation nobody follows.
	b.WriteString("\nWARNINGS\n")
	if len(a.Warnings) == 0 {
		b.WriteString("none\n")
	} else {
		for _, msg := range a.Warnings {
			b.WriteString(msg + "\n")
		}
	}

	_, err := io.WriteString(w, b.String())
	return err
}

// assessTable writes one aligned block and flushes its tabwriter exactly once,
// so no literal '\t' can survive into a report. The settings are copied from
// formatReplayTable verbatim (minwidth 0, tabwidth 4, padding 2, ' ' padchar,
// no flags) and the last cell of a row is left unterminated for the same reason
// it is left unterminated there: the last column is never padded, so a report
// line never ends in invisible spaces.
//
// Every block gets its own writer deliberately. One writer over the whole
// report would put every section in the same column-1 block, and because a
// heading line ENDS its line inside that column, tabwriter caps the block at
// the widest heading — the candidate table would stop matching
// -replay-shadow's column widths, which is the one thing this layout promises.
func assessTable(b *strings.Builder, rows [][]string) {
	tw := tabwriter.NewWriter(b, 0, 4, 2, ' ', 0)
	for _, row := range rows {
		switch len(row) {
		case 0:
			continue
		case 1:
			fmt.Fprintln(tw, row[0])
		default:
			fmt.Fprintln(tw, strings.Join(row[:len(row)-1], "\t")+"\t"+row[len(row)-1])
		}
	}
	tw.Flush()
}

// assessScore renders a sample score the way the replay table renders a
// threshold: two decimals, the same two-decimal grid the whole report reads on.
func assessScore(v float64) string {
	return fmt.Sprintf("%.2f", v)
}

// assessShare renders relocated share as a percentage, matching
// formatReplayTable's one-decimal rate line so the two read as the same kind of
// number.
func assessShare(v float64) string {
	return fmt.Sprintf("%.1f%%", v*100)
}

// assessInBand is the candidate table's band marker. Yes/no rather than a
// glyph: the marker is read next to the share column, and the band itself is
// spelled out under the table.
func assessInBand(inBand bool) string {
	if inBand {
		return "yes"
	}
	return "no"
}

// assessText is the fallback for a string the engine may legitimately leave
// empty (an unset verdict, a source with no tier). A blank cell reads as a
// value that was judged and found blank; "not reported" says who did not say.
func assessText(s string) string {
	if s == "" {
		return "not reported"
	}
	return s
}

// assessFlatHalf states the Step 3.3 "Flat 0.5" signature by what it does to
// the recommendation: a gateway answering --mode static has measured nothing,
// so every row of the candidate table is a constant re-decided against itself.
func assessFlatHalf(flat bool) string {
	if flat {
		return "the scorer returned ~0.5 for everything: the gateway is answering with a constant (--mode static), so the candidate table measures nothing and no threshold read from it is a measurement — fix the wiring first"
	}
	return "clear: the scores are not the constant 0.5 a static-mode gateway answers with, so the candidate table reads as measurements"
}

// assessClamped states the no-logprobs clamp the same way: the 0.05/0.95 pair
// is the scorer's fallback, so the threshold picked from it is a fallback too.
func assessClamped(clamped bool) string {
	if clamped {
		return "no usable top_logprobs: the scores are pinned to the 0.05/0.95 clamp, which is the fallback the scorer uses when the server sends no logprobs, so the recommendation is a fallback as well — enable logprobs or restart jev-gateway with --mode json before picking a threshold"
	}
	return "clear: no score is pinned to the 0.05/0.95 no-logprobs clamp, so the scores came from real logprobs"
}

// assessDegenerate states the third way a scorer fails to measure: one number
// over the whole log separates nothing, so no threshold can be chosen from it
// however many samples there are.
func assessDegenerate(degenerate bool) string {
	if degenerate {
		return "max-min is under 0.01 across the samples: the scorer returns one number, so no threshold can separate essential from noise and the candidate table cannot be used to pick one (Step 3.3)"
	}
	return "clear: the scores span enough that a threshold can separate essential from noise"
}
