// compaction_cli.go holds the CLI surface of the compaction setup flow: the
// five -compaction-setup*/-compaction-assess* booleans, the three older
// compaction diagnostics they must not be combined with (-replay-shadow,
// -calibrate-compaction, -check-compaction), and the single rule that decides
// which combinations of them mean anything at all.
//
// THE INVARIANT: validateCompactionSetupFlags is the ONLY place these
// combinations are judged. main()'s dispatch, the interactive menu and the
// tests all ask it and act on what it returns, so the menu and the flags
// cannot disagree about what a legal invocation is — a combination the menu
// will not offer can never be reached by typing it, and one the flags reject
// can never be talked into running from the menu. main.go asks it TWICE, from
// two positions that exist for different reasons (early, before the
// diagnostics can print and exit, and again inside runCompactionSetupCLI); two
// calls of one rule is redundancy, two rules would be drift, and this file is
// what keeps them the same sentence.
//
// The file is deliberately pure: it reads no file, no environment and no
// global, never names the flag package, and reaches outside itself only for
// values passed in — the compaction types it renders, the tabwriter that
// aligns them, and (for the JSON envelope) the configenv types it describes a
// destination with plus the shared helpers that already own the facts it
// restates: configMaskedValue, so a value cannot be masked in one surface and
// unmasked in another; syncDestinationFate, so the envelope cannot claim a
// write would persist where applySetupPlan refuses to write; and
// configDurabilityWords, joined only by durabilityPhrase, so the human
// `writes to:` line states the fate of a destination in the same words `/config`
// uses — and states each durability once, rather than naming it and then naming
// it again inside the sentence that explains it. main.go owns
// flag.CommandLine and the order of the dispatch branches, so it parses the
// flags and hands the selection over — the five setup booleans plus which
// diagnostics the same command line asked for; that is what makes the rules
// testable without running main(), and what keeps -h rendering single-sourced
// with the registrations themselves.
//
// THE ONE EXCEPTION is the block at the bottom of the file: the dispatch
// (runCompactionSetupCLI) and the three runners it routes to. They are the only
// code here that touches a filesystem, and between them they touch exactly two
// files:
//
//   - THE SHADOW LOG, read AT MOST ONCE per command through the compactionAssess
//     seam and never by a runner: the dispatch creates the one memoising closure
//     (onceCompactionAssess), the assess and apply routes measure through it, and
//     the setup route passes it on so its no-terminal fallback can print a report
//     — with a terminal the menu measures inside its own command instead, and
//     nothing is read here. main.go hands over no assessment of its own, but it
//     also reads nothing: every runner takes a computed compaction.Assessment, so
//     "assess wrote nothing" stays a property of the code and the single-read
//     contract stays countable from a test.
//   - THE DESTINATION it is about to print or write, through
//     readCompactionDestination, which reads it BY HAND (configenv.RawLayerValues
//     plus config_sync.go's loadSyncDestinationDocument) precisely because
//     appconfig.LoadConfig CREATES a default config.json when the file is
//     missing: a read-only assess, or an apply that is about to refuse, must
//     never materialise the file it came to inspect.
//
// Everything above that block stays pure.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"

	"late/internal/compaction"
	appconfig "late/internal/config"
	"late/internal/configenv"
)

// compactionSetupFlags is what the command line asked a compaction-setup run to
// do, exactly as parsed — no defaults, no resolution, no config: which of the
// five setup/assess flags the user passed, plus which of the three older
// compaction diagnostics the SAME command line passed. Field names mirror the
// flag names, so a reader moving between main.go's registrations and the
// dispatch branch never has to translate.
//
// The three diagnostics are here because they are the one category of flag this
// surface can be paired with catastrophically and silently: each of them prints
// its own report and exits main() BEFORE the setup dispatch, so
// `-compaction-setup-apply -check-compaction` runs a preflight, exits with the
// PREFLIGHT's status, and writes no plan. A CI script reading that exit code
// believes it wrote a plan. They are not "modes" and never compete for a route
// — they are the reason the validator has to see more than the five booleans.
type compactionSetupFlags struct {
	// setup: the interactive config/compaction menu, which confirms before it
	// writes anything.
	setup bool
	// assess: judge the shadow log and print the recommendation. Never writes.
	assess bool
	// assessJSON: the output FORMAT, and it belongs to whichever command
	// produces the output — assess's read-only report, or apply's record of
	// the write it just made. A format, never a mode: with neither of those on
	// the command line there is nothing to format, and with the interactive
	// menu there is no single document to print, because the menu asks
	// questions and a jq pipe cannot answer them.
	assessJSON bool
	// apply: build the plan and write it with no prompt. Already prints the
	// plan it applies, so it does not need assess alongside it.
	apply bool
	// projectConfig: which config layer a write lands in — the project layer
	// instead of the user layer. A destination selector, never a mode: with no
	// write in the run it selects nothing.
	projectConfig bool

	// replayShadow: -replay-shadow, whose value is the threshold list; "" means
	// the flag was not passed, exactly as flag.String reports it.
	replayShadow string
	// calibrateCompaction: -calibrate-compaction, the fit sibling of the replay.
	calibrateCompaction bool
	// checkCompaction: -check-compaction, the live preflight. It exits later
	// than the other two (config has to load first) but just as surely before
	// the setup dispatch.
	checkCompaction bool
}

// requested reports whether this run named ANY of the five setup/assess
// flags. main.go's dispatch branch uses it as its single entry condition, and it
// deliberately includes the two modifiers (assessJSON, projectConfig) that name
// no mode of their own: `-compaction-assess-json` on its own must reach
// validateCompactionSetupFlags and get the one sentence that explains it, not a
// silent no-op and not a second, slightly different rule written inline in
// main(). Two rules for one surface is how a CLI ends up accepting from the
// flags what the menu refuses, which is exactly what this file exists to
// prevent.
//
// It deliberately ignores the three diagnostics: a plain `-replay-shadow` /
// `-calibrate-compaction` / `-check-compaction` run is not a compaction-setup
// run, and must stay exactly the run it was before this struct knew about them.
// The diagnostics matter to the rules only as what a setup flag may NOT be
// paired with — see validateCompactionSetupFlags.
func (f compactionSetupFlags) requested() bool {
	return f.setup || f.assess || f.assessJSON || f.apply || f.projectConfig
}

// isCompactionSetupFlagName reports whether a flag name is one of the five
// setup/assess flags. It is the exclusion list for main.go's flag.Visit walk of
// the compaction KNOBS (compaction_plan.go's resolved.flagOverrides): these
// five say what the run DOES — open the menu, judge the log, write the plan,
// pick the layer — and none of them is a value config.json holds, so listing
// one as a flag override would print the plan advisory "flag -compaction-assess
// was passed on the command line, so it overrides config.json for this run"
// about a flag that overrides nothing. The names are asserted against main.go's
// registrations in compaction_cli_test.go, so a sixth flag cannot be added
// without noticing it belongs here too.
func isCompactionSetupFlagName(name string) bool {
	switch name {
	case "compaction-setup", "compaction-assess", "compaction-assess-json",
		"compaction-setup-apply", "compaction-setup-project-config":
		return true
	}
	return false
}

// compactionSetupFamily names the five setup/assess flags in the order main.go
// registers them, each with the one clause saying what a run that passes it is
// asking for. It backs the diagnostic-conflict rules below, so the order is also
// the order those problems are reported in — deterministic, because these
// strings are printed at a terminal and asserted by a test, never assembled from
// a map walk.
var compactionSetupFamily = []struct {
	flag string
	want string
	set  func(compactionSetupFlags) bool
}{
	{"-compaction-setup", "open the setup menu", func(f compactionSetupFlags) bool { return f.setup }},
	{"-compaction-assess", "print the recommendation", func(f compactionSetupFlags) bool { return f.assess }},
	{"-compaction-assess-json", "print that report as JSON", func(f compactionSetupFlags) bool { return f.assessJSON }},
	{"-compaction-setup-apply", "write the plan", func(f compactionSetupFlags) bool { return f.apply }},
	{"-compaction-setup-project-config", "write to the project layer", func(f compactionSetupFlags) bool { return f.projectConfig }},
}

// compactionEarlyDiagnostics names the three read-only compaction diagnostics that
// main.go runs BEFORE the setup dispatch, in the order main.go reaches them,
// each with the one clause saying what it prints before it exits.
//
// These three are the whole of the conflict class: they are the only flags that
// answer a command line by printing and calling os.Exit (or returning from
// main()) ahead of the dispatch, which is what makes pairing them with a setup
// flag silent rather than merely odd. They are NOT judged against each other
// here — which of them wins when two are passed is the pre-existing precedence
// of main.go's branches, not something this rule set ever owned.
var compactionEarlyDiagnostics = []struct {
	flag string
	did  string
	set  func(compactionSetupFlags) bool
}{
	{"-replay-shadow", "prints the shadow-log replay table", func(f compactionSetupFlags) bool { return f.replayShadow != "" }},
	{"-calibrate-compaction", "prints the fitted keep thresholds", func(f compactionSetupFlags) bool { return f.calibrateCompaction }},
	{"-check-compaction", "prints the compaction preflight report", func(f compactionSetupFlags) bool { return f.checkCompaction }},
}

// validateCompactionSetupFlags returns the one-line problems with this
// combination of setup/assess flags and compaction diagnostics, or nil when the
// combination says exactly one thing. It never repairs a combination and never
// guesses which flag the user meant: the whole job is to name the offending flags
// and say what to run instead, because every one of these pairs is ambiguous in a
// way only the user can settle (which one of "ask me" and "do not ask me" did
// they mean?).
//
// The rules, and the reason each exists:
//
//   - assessJSON with NEITHER assess NOR apply: JSON is how a report is
//     printed, not a run that produces one. It now rides on either of the two
//     commands that produce output — assess's read-only report, or apply's
//     record of the write it just made — because the run a CI job actually
//     wants is "apply, and tell me what happened", and refusing that pairing
//     made the machine-readable answer unavailable from the one command that
//     changes anything. Silently treating a bare -compaction-assess-json as
//     assess would still emit a JSON document nobody asked to read.
//   - setup with apply: one is "confirm before writing", the other is "write
//     without confirming". Both at once has no answer to the only question
//     that matters.
//   - setup with assessJSON: the menu confirms before it writes and prints its
//     own text, so there is no single document for the format to apply to —
//     an interactive question and a jq pipe are not one command. The
//     unattended apply carrying the same format is the answer, and the problem
//     says so.
//   - apply with assess: assess never writes and apply writes, and apply
//     already prints the plan it applies — so the pair is either redundant or
//     a request to both check and commit, which must be two runs.
//   - projectConfig with neither apply nor setup: it picks the file a write
//     goes to, and this run writes nothing. Accepting it would let a
//     read-only run advertise that it targeted the project layer.
//   - ANY of the five setup flags with ANY of the three diagnostics, ONE
//     PROBLEM PER CONFLICTING PAIR: the diagnostic runs first and exits, so
//     the setup half of the command line never happens. Unlike the five rules
//     above this one is not about meaning two things — it is about doing one
//     thing while reporting another. -compaction-setup-apply -check-compaction
//     exits with the PREFLIGHT's status after writing nothing, and a script
//     that reads that 0 as "the plan was written" is wrong in the direction
//     that costs the most: the config it believes is set is not set. A pair is
//     reported per pair (not one line naming everything) because the advice
//     differs per pair, and because a user who passed three flags deserves to
//     learn which of them cost which.
//
// An empty set is nil, not a problem: nothing was requested, so nothing can be
// wrong. A diagnostic-only set is nil for the same reason — a plain
// -replay-shadow / -calibrate-compaction / -check-compaction run is exactly the
// run it always was, and must stay byte-for-byte identical.
func validateCompactionSetupFlags(f compactionSetupFlags) []string {
	var problems []string

	if f.assessJSON && !f.assess && !f.apply {
		problems = append(problems, "-compaction-assess-json is an output format, not a mode: run -compaction-assess -compaction-assess-json for the JSON report, -compaction-setup-apply -compaction-assess-json for the JSON record of a write, or drop -compaction-assess-json.")
	}
	if f.setup && f.assessJSON {
		problems = append(problems, "-compaction-setup asks you questions and prints its own text while -compaction-assess-json asks for one machine-readable document: pass one of them (-compaction-setup for the menu, -compaction-setup-apply -compaction-assess-json for the unattended run that prints only JSON).")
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

	// The diagnostic conflicts. Both names must appear in the message: a user
	// who typed eight flags has to be able to find the two this sentence is
	// about, and the advice has to be the literal pair of commands that works.
	// It stays one line and opens with a flag name, like every other problem.
	if f.requested() {
		for _, s := range compactionSetupFamily {
			if !s.set(f) {
				continue
			}
			for _, d := range compactionEarlyDiagnostics {
				if !d.set(f) {
					continue
				}
				problems = append(problems, fmt.Sprintf(
					"%s (%s) never runs: %s %s and exits before the compaction setup flow is reached, so this command line did only the diagnostic — run %s on its own, then %s on its own.",
					s.flag, s.want, d.flag, d.did, d.flag, s.flag))
			}
		}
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
	// A mean is a ratio like any other: over zero samples it has no numerator
	// and no denominator, and "mean 0.00" reads as a scorer that measured zero.
	// With at least one sample this line renders exactly as it always did.
	if a.Spread.Samples == 0 {
		fmt.Fprintf(&b, "score spread: 0 samples, min %s, max %s, mean %s\n",
			compaction.RateNotApplicable, compaction.RateNotApplicable, compaction.RateNotApplicable)
	} else {
		fmt.Fprintf(&b, "score spread: %d samples, min %s, max %s, mean %s\n",
			a.Spread.Samples,
			assessScore(a.Spread.Min), assessScore(a.Spread.Max), assessScore(a.Spread.Mean))
	}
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
		unreplayed := 0
		for _, c := range a.Candidates {
			if c.Kept+c.Relocated == 0 {
				unreplayed++
			}
			rows = append(rows, []string{
				fmt.Sprintf("%.2f", c.Threshold),
				strconv.Itoa(c.Kept),
				strconv.Itoa(c.Relocated),
				assessShare(c),
				strconv.Itoa(c.StillMissed),
				assessBand(c),
			})
		}
		assessTable(&b, rows)
		b.WriteString("share saved = relocated / (kept + relocated); in band = that share sits inside the band documented for the resolved backend.\n")
		if unreplayed > 0 {
			// Only a report that actually has an unmeasured row says so, so a
			// healthy table stays byte for byte what it was. The distinction is
			// the whole point: 0/0 is the absence of a measurement, 0 of 400 is a
			// measurement, and only one of them is a 0.0% the reader may act on.
			fmt.Fprintf(&b, "n/a in share saved / in band = that row replayed no decision at all (kept + relocated = 0, %d of the %d rows here), so it measured nothing: read it as \"untested\" — there is no measurement there to tune a threshold on.\n", unreplayed, len(a.Candidates))
		}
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
	// The population the fit actually ran on, printed beside the number it
	// produced. An adjudicated shadow log can be mostly non-candidates —
	// below-floor `skipped` retrieval decisions carry score fields yet were never
	// relocation prospects, and the fitter drops them — so a threshold with no
	// stated sample size is a number nobody can judge, and a recommendation that
	// looks like it came from 110k records while resting on a few thousand does
	// not become honest by being rounded. Rendered whenever the engine measured a
	// population: an Assessment handed over without one (a hand-built fixture, a
	// payload from an older engine) makes no claim that needs qualifying, and the
	// report prints as it always did.
	if a.Population.Adjudicated > 0 || a.Population.Fitted > 0 {
		rec = append(rec, []string{"fitted on", a.Population.PopulationLine()})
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

	// 8. WARNINGS — the shared block, so this report and the one the applying
	// path prints cannot be two different renderings of one assessment.
	b.WriteString("\n")
	assessWarningsBlock(&b, a)

	_, err := io.WriteString(w, b.String())
	return err
}

// assessWarningsBlock writes the WARNINGS section — the heading and then one
// line per warning, or the literal "none" — and is the ONLY place that section
// is spelled. It takes an io.Writer rather than a *strings.Builder because it has
// two callers that are not the same surface: renderAssessReport appends it to the
// report it is assembling, and `-compaction-setup-apply` prints it directly after
// the plan it is about to write.
//
// THE APPLY PATH NEEDS IT, and that is not decoration: the caveats are the
// assessment's, the write is made from the assessment, and until now the applying
// run printed the plan and the write line and never repeated the WARNINGS block —
// so on exactly the run where a threshold gets committed, the reader saw none of
// "the gateway is answering with a constant", "this log is thin", or "the offline
// scorer is hashing content, not judging relevance". A refusal without its
// warnings says "blocked" and not why.
//
// The warnings are copied out verbatim, one per line and never re-flowed: the
// engine already deduplicated them in first-seen order and normalised them to
// single lines (internal/compaction/assess.go), and each one cites the doc step
// that justifies it — a wrapped citation is a citation nobody follows.
func assessWarningsBlock(w io.Writer, a compaction.Assessment) {
	fmt.Fprintln(w, "WARNINGS")
	if len(a.Warnings) == 0 {
		fmt.Fprintln(w, "none")
		return
	}
	for _, msg := range a.Warnings {
		fmt.Fprintln(w, msg)
	}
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

// assessShare renders one candidate's relocated share, keeping the one-decimal
// form formatReplayTable's rate line uses so the two read as the same kind of
// number, and delegating the zero-denominator decision to
// compaction.FormatShare: a row that replayed no decision has no share to
// report, and a 0.0% there would say "tested, relocated nothing". The
// denominator is the row's own Kept+Relocated — the two columns printed to its
// left — so the cell can never disagree with the table it sits in.
func assessShare(c compaction.Candidate) string {
	return compaction.FormatShare(c.RelocatedShare, c.Kept+c.Relocated, compaction.NARreasonNothingReplayed)
}

// assessBand is the band marker for one candidate row. A row with no decision
// population has no share at all, so it is neither inside nor outside a band:
// printing "no" there would report a measured mismatch, so the cell prints n/a
// and the footnote under the table says what it means.
func assessBand(c compaction.Candidate) string {
	if c.Kept+c.Relocated == 0 {
		return compaction.RateNotApplicable
	}
	return assessInBand(c.InBand)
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

// --- the machine-readable compaction report ---------------------------------
//
// The JSON half of the flow (`-compaction-assess -compaction-assess-json` for
// the read-only report, `-compaction-setup-apply -compaction-assess-json` for
// the record of a write) is a different product from the text report above, and
// the difference is WHO reads it: a CI job or a cron entry that runs the
// assessment nightly — or the apply — and diffs the answer. So this document is
// a contract where the text report is a layout — a numbered schema, a fixed set
// of top-level keys, a list that is always a list. Re-wording a WARNINGS line is
// invisible to a consumer here; renaming `plan.changes` breaks one. That is why
// no key name below is derived from prose, why every name is asserted in
// compaction_cli_test.go, and why adding a field is fine while removing or
// renaming one is a schema bump.
//
// THE SAME DOCUMENT FOR BOTH COMMANDS is the other half of the contract: an
// apply does not emit a second, write-shaped schema, it fills in the `apply`
// block of this one. A consumer that pinned `-compaction-assess
// -compaction-assess-json` therefore keeps working when the same job adds
// `-compaction-setup-apply`, and one document describing both runs is one
// document that cannot describe them differently.
//
// Determinism is the second promise, and it is the property a machine actually
// tests: the same Assessment and plan must encode to the same bytes twice, or a
// night-over-night diff reports a change that never happened. So this level of
// the document carries no map fields and no timestamps — field order comes from
// the declarations below (encoding/json marshals struct fields in declaration
// order), and the only map anywhere inside it is
// compaction.Assessment.Recommendation.Overrides, whose keys encoding/json
// sorts. buildAssessJSON inherits the plan's ordering guarantees for the same
// reason: it never re-sorts, never re-words, and reads nothing but its
// arguments. The apply route adds nothing clock-shaped either: what it fills in
// after the write is the destination's own path, whether the write succeeded,
// and the backup path it was handed — all facts about the run, none of them a
// timestamp.

// assessJSONSchemaVersion is the schema this emitter writes, and the only one
// it has ever written. It travels IN the document because a consumer pinned to
// version 1 must be able to notice version 2 in the artefact it was handed
// rather than by reading this file: `jq -e '.schema_version == 1'` is the check
// a cron job can make, and it is the check this constant and a test agree on.
//
// It STAYS 1 for the apply facts (`applied`, `path`, `scope`, `backup`) added to
// the `apply` block: every one is a new key, no existing key changed meaning or
// type, and a consumer that ignores unknown keys reads the old document
// correctly. That is what "additions only" buys — a version bump would make
// every pinned job re-audit a report that got strictly more informative.
const assessJSONSchemaVersion = 1

// assessJSONTarget is the write destination this run would use — which file,
// in which layer, and what a write there would actually be worth. It is present
// on a read-only assess on purpose: "where WOULD this land" is the question a
// CI operator asks before allowing an apply anywhere, and inside a container
// the answer includes the fact that the file would not survive the run.
type assessJSONTarget struct {
	// Path is the file a write would touch, "" when no config directory or
	// workspace could be resolved (there is then nothing to write to).
	Path string `json:"path"`
	// Layer is the configenv layer word that names that file: "user" or
	// "project".
	Layer string `json:"layer"`
	// Durability is configenv's answer for THIS destination — "durable",
	// "read-only" or "container-copy" — and it is deliberately not spelled as
	// a boolean: a "container-copy" write succeeds, reports success, and is
	// gone when the run exits, which is the one thing a boolean cannot say.
	Durability string `json:"durability"`
	// Writable says whether a write to Path could succeed at the filesystem
	// level. Pair it with durability: `writable: true` plus
	// `durability: "container-copy"` means the bytes land and evaporate.
	Writable bool `json:"writable"`
}

// assessJSONApply states what this run DID — or would have — about the plan. An
// assess run never writes, so `requested` is the flag's answer and `would_write`
// is the plan's; the two are reported separately so a consumer can tell "no
// write was asked for" from "a write was asked for and the plan has nothing to
// say". An apply run answers the same four questions plus three facts about the
// write itself, which withApplyResult fills in once applySetupPlan has returned.
//
// THE FOUR INVARIANTS a consumer may rely on, each asserted in
// compaction_cli_test.go:
//
//   - `applied` implies `requested`: only the applying route calls
//     withApplyResult, and that route builds the envelope with `requested`
//     true, so a document can never report a write nobody asked for;
//   - `applied` and `refused` are never both true — one write either landed
//     or was stopped, and a document claiming both would make a green CI run
//     ambiguous;
//   - `would_write` and `refused` are never both true: a plan the planner
//     blocked is a plan an apply refuses outright (applySetupPlan rule 2), and
//     a run stopped by its destination is reported as refusing, with
//     `would_write` cleared rather than left asserting a disk hit that never
//     happened;
//   - on a refused apply `applied` is false AND `backup` is "", because every
//     refusal in applySetupPlan happens before a backup is taken — an empty
//     `backup` there is the artefact matching the claim.
//
// `backup` is "" in one more case, and it is not a refusal: a fresh install has
// no file to copy, which backupConfigFile reports as "" rather than as a backup
// of nothing. So `applied` true with `backup` "" means "wrote a file that did
// not exist before", not "wrote it and lost the old bytes".
type assessJSONApply struct {
	// Requested is true only for a run that came through the applying path;
	// -compaction-assess always says false.
	Requested bool `json:"requested"`
	// Applied is true when the write happened: the bytes are on disk and the
	// plan is committed. False for an assess run, for an apply that had
	// nothing to write, and for every refusal.
	Applied bool `json:"applied"`
	// WouldWrite is true when the plan has at least one change AND nothing
	// refused — i.e. an apply would reach the disk (still subject to the
	// write-boundary refusals applySetupPlan owns, which are about the
	// destination and the config in hand, not about the plan). On an apply
	// that DID refuse, withApplyResult clears it: the run did not reach the
	// disk, and a flag kept true would contradict `refused`.
	WouldWrite bool `json:"would_write"`
	// Refused is true when this run stopped without writing: the planner
	// blocked part of the recommendation, or (on an apply run, set by
	// withApplyResult) the destination or the config in hand did.
	Refused bool `json:"refused"`
	// Refusals are the PLANNER's own single-line reasons, verbatim: they name
	// the key and the rule, and a consumer alerting on `refused` needs to
	// print the same sentence the terminal prints, not a paraphrase. A
	// write-boundary refusal is not in here — its multi-line guidance (which
	// file, which durability, the host command to retype) is what stderr
	// carries, and `refused` is the boolean a script branches on.
	Refusals []string `json:"refusals,omitempty"`
	// Path is the destination this run touched, or meant to: the same string
	// `target.path` carries, because both are read off the one
	// compactionDestination answer. It is duplicated deliberately so a script
	// that only ever reads `.apply` can tell WHICH file it is talking about
	// (the project layer and the user layer want different follow-ups) — and
	// it can never disagree with `target`, because one assignment in
	// buildAssessJSON feeds both.
	Path string `json:"path"`
	// Scope is how far a write to Path reaches, in the package's own scope
	// wording: the user layer is every project on this machine, the project
	// layer is this workspace. Durability says whether the bytes survive;
	// scope says whose settings they change next.
	Scope string `json:"scope"`
	// Backup is the .bak the apply took, "" when it took none — either because
	// there was no file to copy (fresh install) or because the run never got
	// that far (refusal, or nothing to do).
	Backup string `json:"backup"`
}

// assessJSONPlanChange is one row of the plan — the same row renderChanges
// prints, in the same vocabulary, plus the value as JSON.
type assessJSONPlanChange struct {
	Key string `json:"key"`
	// Old and New are the display cells, masked by the same helper the text
	// surfaces use (see assessMaskDisplay). They stay strings rather than
	// typed values because they are what the table shows: `compaction-gate-on`
	// displays bare `keep` where the file holds `"keep"`, and a per-group map
	// displays `tool:bash=0.2` where the file holds an object.
	Old    string `json:"old"`
	New    string `json:"new"`
	Action string `json:"action"`
	// NewValue is the plan's NewRaw: the real JSON config.json would hold, so
	// an object stays an object and a bool stays a bool instead of arriving as
	// a quoted rendering of one. It is copied VERBATIM, which is why it is
	// unmasked, and that is safe only because of what it can contain: NewRaw is
	// set by the planner and nothing else (config_diff.go documents it as a
	// write-side fact), so the keys it carries are the compaction keys the
	// planner itself proposed, and none of those is a credential. A row whose
	// raw text is not valid JSON makes the whole document unencodable and is
	// reported by renderAssessJSON as an error — a planner that cannot spell a
	// value is a bug, and a report that quietly dropped the row would hide it.
	// One exception fails closed: a row whose OWN key name looks like a
	// credential carries no new_value at all (see assessJSONChanges), because
	// raw bytes under such a name are the secret, not a rendering of it.
	NewValue json.RawMessage `json:"new_value,omitempty"`
	// Rationale is the planner's one-line reason, omitted when the row has
	// none (a diff-shaped row carries no opinion).
	Rationale string `json:"rationale,omitempty"`
}

// assessJSONPlan is the plan as a consumer sees it.
type assessJSONPlan struct {
	// Changes is ALWAYS an array, never null: assessJSONChanges builds it and
	// assessJSONEnvelope.normalised guarantees it again at the encode
	// boundary, so `len(.plan.changes)` and `for row in .plan.changes[]` are
	// both safe without a nil check in every consumer script.
	Changes []assessJSONPlanChange `json:"changes"`
	// Advisories are notes about state the plan left alone. Omitted when there
	// are none, because unlike Changes nobody iterates them arithmetically and
	// an empty list there would be a finding that says nothing.
	Advisories []string `json:"advisories,omitempty"`
	// Summary is the planner's own one-line answer ("no changes — config
	// already matches the recommendation", or "N change(s): key1, key2") —
	// copied verbatim so the string scripts grep is the string the terminal
	// prints. buildPlan always fills it; an empty value here means a caller
	// handed over a plan nobody summarised.
	Summary string `json:"summary"`
}

// assessJSONEnvelope is the whole machine-readable compaction document —
// `-compaction-assess -compaction-assess-json` and `-compaction-setup-apply
// -compaction-assess-json` print this one, and nothing else: the measurement,
// the plan it justifies, the file a write would touch, and what this run did
// about any of it.
//
// THERE IS NO SEPARATE `shadow` BLOCK, deliberately: `assessment` is
// compaction.Assessment reused verbatim and already carries shadow_path,
// log_present, decisions, distinct_segments, expands, hits, used_outcomes and
// malformed, so a second block naming the same ledger would put two numbers for
// one fact inside one document — exactly the drift this package keeps
// eliminating. Five top-level keys is the contract; the schema version stays 1
// because every addition below is a new key, never a re-spelled old one.
type assessJSONEnvelope struct {
	// SchemaVersion is always assessJSONSchemaVersion. It is first in
	// declaration order so it is the first line of the rendered document.
	SchemaVersion int `json:"schema_version"`
	// Assessment is the engine's own type, reused rather than re-declared: the
	// JSON report and the text report cannot then disagree about a number,
	// because there is exactly one struct holding them.
	Assessment compaction.Assessment `json:"assessment"`
	Plan       assessJSONPlan        `json:"plan"`
	Target     assessJSONTarget      `json:"target"`
	Apply      assessJSONApply       `json:"apply"`
}

// buildAssessJSON assembles the document from what the run already resolved.
//
// It is PURE: no disk, no configenv.Detect, no config load, no flag access.
// The caller owns the three things this function must not decide — the
// assessment it read, the plan it built, and the environment/destination it
// resolved — and hands them over, which is what lets a test pin the contract
// with fixtures instead of a home directory.
//
// THE ONE DERIVED PAIR, and the invariant that governs it:
//
//	WouldWrite = len(Changes) > 0 && len(Refusals) == 0
//	Refused    = len(Refusals) > 0
//
// so WouldWrite and Refused are NEVER both true: a plan that refused part of
// the recommendation is a plan an apply refuses outright (applySetupPlan rule
// 2), and a consumer that read both flags would be told the run would both
// write and stop. TestBuildAssessJSONEnvelopeShape asserts it across every
// combination of the two plan lists. (withApplyResult keeps it true after the
// write is attempted too: refusing then clears WouldWrite rather than leaving
// the two flags asserting opposite things.)
//
// `applyRequested` is the COMMAND's answer, not a guess: runCompactionAssess
// passes false because it has no write path at all, and runCompactionSetupApply
// passes true. `Applied`, `Backup` and a refusal raised by the write itself are
// not knowable here — the pure half of this file cannot see the disk — so
// withApplyResult completes the block once the write has happened.
func buildAssessJSON(a compaction.Assessment, p setupPlan, env configenv.Environment, layer, destPath string, applyRequested bool) assessJSONEnvelope {
	return assessJSONEnvelope{
		SchemaVersion: assessJSONSchemaVersion,
		Assessment:    a,
		Plan: assessJSONPlan{
			Changes: assessJSONChanges(p.Changes),
			// The string lists are snapshots rather than aliases: the
			// envelope is what gets encoded later, and a plan mutated in
			// between must not be able to change a report already produced.
			// append(nil, nil…) stays nil, which is what omitempty wants.
			Advisories: append([]string(nil), p.Advisories...),
			Summary:    p.Summary,
		},
		Target: assessJSONTargetFor(env, layer, destPath),
		Apply: assessJSONApply{
			Requested:  applyRequested,
			WouldWrite: len(p.Changes) > 0 && len(p.Refusals) == 0,
			Refused:    len(p.Refusals) > 0,
			Refusals:   append([]string(nil), p.Refusals...),
			// The destination and its reach are known before the write and
			// after it, so both are filled here rather than by the runner:
			// a refusal still says which file it refused and how far that
			// file reaches, and `path` is the SAME string `target.path`
			// carries because both read the one `destPath` argument.
			Path:  destPath,
			Scope: assessJSONScope(layer),
		},
	}.normalised()
}

// withApplyResult completes the `apply` block with what only the write can
// answer, and returns the envelope the applying route renders. It is a method
// rather than extra parameters on buildAssessJSON so the pure half of this file
// stays pure: the runner hands over facts it measured on the disk, and nothing
// here reads anything.
//
// Two shapes, and the invariants in the type's doc are what make them safe:
//
//   - the write succeeded: `applied` true, `refused` false, `backup` the path
//     backupConfigFile returned ("" for a fresh install, which is the truth
//     rather than a blank the reader has to interpret), and `would_write` left
//     as the plan said — a run that wrote did have something to write;
//   - the write was refused: `refused` true, `applied` false, `backup` "" and
//     `would_write` cleared. Clearing the last one is the part worth stating:
//     a plan full of rows on a destination that could not take them is a run
//     that reached no disk, and leaving `would_write` true would have the
//     document both writing and refusing — the pair the type forbids. The
//     refusal SENTENCE (multi-line, with the host command to retype) stays on
//     stderr, so `refusals` remains exactly the planner's own rows.
func (e assessJSONEnvelope) withApplyResult(writtenPath, backup string, writeErr error) assessJSONEnvelope {
	if writeErr != nil {
		e.Apply.Refused = true
		e.Apply.Applied = false
		e.Apply.WouldWrite = false
		e.Apply.Backup = ""
		return e
	}
	e.Apply.Applied = true
	e.Apply.Refused = false
	e.Apply.Backup = backup
	if writtenPath != "" {
		// applySetupPlan resolves its destination through the same
		// compactionDestination this document was built with, so this is an
		// assignment that cannot change anything today — and if the two ever
		// did disagree, the document would report the file the bytes went to.
		e.Apply.Path = writtenPath
	}
	return e
}

// assessJSONScope answers, for one layer word, the question a path cannot
// answer on its own: how far does a write here reach? The wording is the
// package's existing one, reused rather than re-spelled — configScopeLine is
// what `late config where` prints for the user layer, and the project answer
// mirrors its shape with the reach configenv documents for that layer
// (late-podman stages it, and only for this workspace).
//
// It is a function of the LAYER and nothing else, so the same destination is
// described identically in the text report and in the document, and a change to
// one scope sentence has exactly one place to happen.
func assessJSONScope(layer string) string {
	if layer == string(configenv.LayerProject) {
		return string(configenv.LayerProject) + " — this workspace only"
	}
	return configScopeLine
}

// assessJSONChanges converts the plan's rows and is the ONLY place a
// configChange reaches this document. The result is non-nil even for an empty
// plan — `make(…, 0, …)`, not a nil slice — because `plan.changes` is
// iterated by consumers, and a null there is a crash in the scripts that
// assumed the contract.
//
// Each row's NewRaw is copied into NewValue verbatim (see the field's doc);
// Old and New go through assessMaskDisplay, so the values this document can
// carry are masked exactly as the terminal's are.
func assessJSONChanges(changes []configChange) []assessJSONPlanChange {
	out := make([]assessJSONPlanChange, 0, len(changes))
	for _, c := range changes {
		newValue := c.NewRaw
		if configIsSecretName(c.Key) {
			// new_value is copied verbatim and therefore NOT masked, so a row
			// under a credential-shaped name carries no raw value at all: a
			// masked cell is still a sentence about a value, while the JSON
			// bytes under a key like "…api-key" are the value. No planner rule
			// proposes such a key today — this is the floor for the one that
			// someday will, and it costs nothing the apply path needs (that
			// reads setupPlan.Changes, never this envelope).
			newValue = nil
		}
		out = append(out, assessJSONPlanChange{
			Key:       c.Key,
			Old:       assessMaskDisplay(c.Key, c.Old),
			New:       assessMaskDisplay(c.Key, c.New),
			Action:    c.Action,
			NewValue:  newValue,
			Rationale: c.Rationale,
		})
	}
	return out
}

// assessMaskDisplay applies the shared masking discipline (configMaskedValue,
// the same helper `config diff` builds its cells with and the plan runs its
// "kept …" advisories through) to one already-rendered Old/New cell.
//
// The cell is text, not raw JSON, so it is re-spelled the way the planner
// spells a value for the file (planRawDisplay: valid JSON stays JSON, a bare
// word becomes a JSON string) and then masked with the row's own key name. Two
// consequences, both wanted:
//
//   - it is the IDENTITY for everything the planner proposes — "shadow", "0.42",
//     `["change_site","evidence"]` and "tool:bash=0.2" all come back exactly as
//     they went in, so the JSON report and the text table cannot show two
//     different values for one row;
//   - it FAILS CLOSED on a key that looks like a credential, or on a structured
//     value with one nested inside it, so a plan row about such a key can never
//     print the secret here any more than it can on the terminal.
//
// The unset marker is passed through untouched: "-" is not a value, and
// masking it would turn "the key is absent" into a redacted secret.
func assessMaskDisplay(key, display string) string {
	if display == "" || display == configValueUnset {
		return display
	}
	return configMaskedValue(key, planRawDisplay(display))
}

// fateLayerOf translates a compaction surface's layer word into configenv's.
// "effective" is config_diff.go's word for the file this run loaded, and the
// file it names IS the user file, so its fate is the user layer's; every other
// word is already configenv's own and passes through unchanged. The translation
// lives here rather than at each question so the two questions below — "how
// durable is a write here" and "can this file be written at all" — can never be
// answered about two different layers.
func fateLayerOf(layer string) string {
	if layer == configLayerEffective {
		return string(configenv.LayerUser)
	}
	return layer
}

// destinationDurability answers, for one layer word, what a write to THAT
// layer's file would be worth. It is asked of syncDestinationFate rather than
// read off env.Durability because durability is a property of the destination:
// inside a throwaway run the loaded path evaporates while the workspace file in
// the same run is perfectly durable.
//
// The ONE place this question is asked. The JSON `target.durability` and the
// human `writes to:` line both call it, so the word a script reads and the word
// a user reads before deciding to apply are the same configenv string by
// construction, and neither surface has its own vocabulary for the fate of a
// file. It reads no filesystem state — syncDestinationFate reads the
// measurements configenv.Detect already gathered — which is what keeps
// buildAssessJSON pure.
func destinationDurability(env configenv.Environment, layer string) configenv.Durability {
	durability, _ := syncDestinationFate(env, fateLayerOf(layer))
	return durability
}

// assessJSONTargetFor reports the destination's fate. It asks the question
// applySetupPlan asks — syncDestinationFate, per LAYER rather than
// env.Durability, because inside a throwaway run the loaded path evaporates
// while the workspace file in the same run is perfectly durable — so the
// document cannot claim a write would persist in a place the writer refuses
// to write. None of this touches the filesystem: syncDestinationFate and
// Environment.Layer read the measurements configenv.Detect already gathered,
// which is what keeps buildAssessJSON pure.
func assessJSONTargetFor(env configenv.Environment, layer, destPath string) assessJSONTarget {
	fateLayer := fateLayerOf(layer)
	durability := destinationDurability(env, layer)

	writable := env.Writable // the config directory, the honest default
	if info, ok := env.Layer(configenv.Layer(fateLayer)); ok {
		writable = info.Writable
	}
	return assessJSONTarget{
		Path:       destPath,
		Layer:      layer,
		Durability: string(durability),
		Writable:   writable,
	}
}

// normalised returns a copy of the envelope in which every list a consumer
// indexes is non-nil, so `plan.changes` encodes as `[]` and never as `null` —
// even for an envelope assembled by hand instead of by buildAssessJSON. It is
// the single place that rule lives: buildAssessJSON calls it on the way out and
// renderAssessJSON calls it on the way in, so the guarantee holds at both
// boundaries without an `if x == nil` at any call site. Lists that omitempty
// suppresses (advisories, refusals) are left alone: nil is the correct answer
// for "there was nothing to report".
func (e assessJSONEnvelope) normalised() assessJSONEnvelope {
	if e.Plan.Changes == nil {
		e.Plan.Changes = []assessJSONPlanChange{}
	}
	return e
}

// renderAssessJSON writes the document: two-space indent for whoever cats it
// into a pager, no HTML escaping (a rationale full of "<", ">" and "&" — the
// shape the threshold rules are written in — must read as itself, and a `\u003c`
// in a log a human also reads helps nobody), and the trailing newline
// json.Encoder adds so the artefact ends on a line boundary instead of gluing
// onto the next shell prompt.
//
// Same input, byte-identical output: no map field, no clock and no per-run
// state enters here, and encoding/json's own map handling (sorted keys) covers
// the one map nested inside the assessment.
//
// The error result is the encode or write error and nothing else — including an
// invalid json.RawMessage in a row's new_value, which fails the whole document
// rather than emitting a report missing a row.
func renderAssessJSON(w io.Writer, e assessJSONEnvelope) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(e.normalised())
}

// --- running the two non-interactive modes ----------------------------------
//
// Everything above this line is a decision or a renderer; this is where the CLI
// meets the disk. The two runners share three rules, and those rules are why
// they are functions taking their whole world as arguments instead of branches
// written inline in main():
//
//   - THE SHADOW LOG IS NOT THEIRS TO READ. The caller reads it and hands over
//     the compaction.Assessment, so the only filesystem access left inside a
//     runner is the destination file it is about to print or write. "assess
//     wrote nothing" is then a property of the code rather than of a fixture,
//     and a test can drive both modes without a log, a home directory or a
//     gateway.
//   - THE DESTINATION IS READ BY HAND (readCompactionDestination), never
//     through appconfig.LoadConfig — which CREATES a default config.json when
//     the file is missing. That side effect is unacceptable twice over: a
//     read-only assess must not materialise the file it came to inspect, and an
//     apply that is about to refuse must not have created anything either.
//   - RETURN CODES, NEVER os.Exit. main() turns the int into the process exit.
//     A runner that called os.Exit could not be called from a test, and a test
//     is the only proof that a refusal really refuses.

// compactionChangesFromLabel names the left side of a setup plan's change
// table. A plan is not a diff between two files — it is the difference between
// what this run RECOMMENDS and what the destination file would hold after the
// write — so it borrows neither layer word, and the header line
// `changes: recommended -> user (/path/config.json)` says what the rows are
// without pretending the recommended knobs are a config layer.
//
// It used to read "resolved", which was true of the mechanism and misleading on
// the screen: `user`, `project` and `container` ARE layer names, so a reader
// scanning `changes: resolved -> user (…)` looked for a fourth layer in the
// precedence chain instead of reading the left side as this run's recommendation
// — and the one place that mattered was a container, where the right-hand path
// is a file that will not keep the write. renderChanges is shared with
// `late config diff` and `late config sync`, which pass real layer words and
// therefore print exactly what they printed before: only what the compaction
// surfaces pass moved here.
//
// It is a constant because assess and apply print through the same call: the
// preview is the promise, and a promise re-worded between the preview and the
// write is a different promise.
const compactionChangesFromLabel = "recommended"

// readCompactionDestination reads the file a setup run targets and returns the
// two views buildPlan and applySetupPlan need, neither of which a decoded
// Config alone can supply:
//
//   - raw is the destination's OWN top-level keys, the only answer to "is this
//     key already set?" (buildPlan documents why presence is never inferred
//     from a struct). A missing file is an EMPTY set rather than nil — the
//     check ran and the file simply has nothing to say. nil is reserved for "no
//     file was read at all", which is the case that earns buildPlan's
//     "the unknown-key check was unavailable" advisory.
//   - cfg is the decoded destination, via loadSyncDestinationDocument:
//     os.ReadFile plus json.Unmarshal, so nothing is created and no defaults
//     are invented. A missing file yields a nil cfg — "nothing was loaded",
//     which is what buildPlan's cfg-reading advisories expect (a nil and an
//     empty Config answer them identically) and what applySetupPlan stages as
//     the fresh-install file.
//   - err is any other failure to read the file: garbage JSON, a directory in
//     its place, a path the process cannot open. It is a LOAD error rather than
//     a crash — the apply runner passes it to applySetupPlan, whose first
//     refusal rule is precisely "never write over a file this run could not
//     read", and the assess runner reports it and exits 1. A missing file is
//     NOT an error here: it is the normal state of a fresh install.
func readCompactionDestination(path string) (*appconfig.Config, map[string]json.RawMessage, error) {
	raw, err := configenv.RawLayerValues(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, map[string]json.RawMessage{}, nil
		}
		return nil, nil, err
	}
	cfg, err := loadSyncDestinationDocument(path)
	if err != nil {
		// Reachable and specific: RawLayerValues only asks the file to be a
		// JSON object, so a file whose values have the wrong SHAPE for the
		// Config struct (`"compaction-threshold":"plausible but not a number"`)
		// passes the first read and fails the second. The keys are still known,
		// so raw is returned exactly as read; cfg is nil because there is no
		// decoded config for anyone to hold.
		return nil, raw, err
	}
	return cfg, raw, nil
}

// durabilityNameSep is the separator configDurabilityWords puts between a
// durability's NAME and the clause saying what a write under it does:
// "durable — a write here survives to the next run". durabilityPhrase reads the
// sentence apart at it, which is the only reason it is a constant: the rule
// "that sentence opens with the durability's name, and the rest is the
// consequence" is then stated once instead of being re-typed as punctuation
// wherever a surface wants one half or the other.
const durabilityNameSep = " — "

// durabilityPhrase states one durability as "<name>: <what a write here does>" —
// `durable: a write here survives to the next run` — out of words that already
// exist, and it is the ONE place the two halves are joined:
//
//   - the name is configenv's own token, the same string the JSON
//     `target.durability` carries and `late config where` prints, so
//     "container-copy" still greps identically in the document and on the
//     terminal;
//   - the consequence is configDurabilityWords' — the sentence the `/config`
//     overview prints — which is what makes the fate unmistakable rather than a
//     word to guess at. The two answers that are not "yes/no" are the ones that
//     need it: `container-copy` is where a write SUCCEEDS, reports success and
//     is gone when the container exits, and `read-only` is where it cannot be
//     written at all.
//
// Joining them here rather than printing the token and then the sentence in
// parentheses is what stops the stutter: that sentence OPENS with the
// durability's name, so token-plus-sentence read "durable (durable — …)" — the
// same fact twice in one breath, on the one line the user reads before deciding
// to write. The name slot is filled once, from configenv, and the consequence
// keeps every word of its own.
//
// The slot is cut at the separator rather than by stripping the token, because
// the slot holds the durability's NAME and that prose does not always spell it
// the way the package does (`throwaway` where configenv says `container-copy`).
// Cutting the slot works for either spelling, needs no hard-coded copy of another
// file's wording, and can never quietly drop configenv's token from a line that
// exists to carry it.
//
// Two answers come back whole, because this function may remove a duplication but
// never the only explanation on offer: a durability with no token to print in
// front of it (the "unknown" answers), and a sentence with no name slot to cut.
func durabilityPhrase(durability configenv.Durability) string {
	token := string(durability)
	words := configDurabilityWords(durability)
	if token == "" {
		return words
	}
	_, consequence, cut := strings.Cut(words, durabilityNameSep)
	if !cut || consequence == "" {
		return words
	}
	return token + ": " + consequence
}

// compactionWritesToLine is the one line a human reads BEFORE deciding to write:
// which file this plan would land in, what a write there would actually be
// worth, and how far the settings would reach. Plan Step 12 specifies it as
// `writes to: <path> — <durability, scope>`, and every piece of it is REUSED
// rather than re-spelled here, because this is the surface a user trusts with a
// decision and it must not invent vocabulary for it:
//
//   - durabilityPhrase carries the durability and what a write under it is
//     worth, in the same two sources every other surface uses: configenv's own
//     token, which the JSON `target.durability` carries too so one grep finds
//     one fact, and configDurabilityWords' sentence, which is what makes the
//     consequence unmistakable rather than a word to guess at. That matters most
//     for the two answers that are not "yes/no": `container-copy` is where a
//     write SUCCEEDS, reports success, and is gone when the container exits, and
//     `read-only` is where it cannot be written at all. Neither is guessable from
//     a path, and the reader is one command away from
//     `-compaction-setup-apply`.
//   - the scope tail is assessJSONScope, the wording the JSON `apply.scope`
//     carries and the footer's subject: which file reaches which runs.
//
// A destination that could not be resolved is said to have no destination at
// all: compactionDestination legitimately returns "" when there is no config
// directory and no workspace, and the durability of a file that does not exist
// would be a fact about nothing.
func compactionWritesToLine(env configenv.Environment, layer, dest string) string {
	if dest == "" {
		return "writes to: nowhere — no config directory or workspace could be resolved, so this plan has no file to write"
	}
	durability := destinationDurability(env, layer)
	return fmt.Sprintf("writes to: %s — %s; %s",
		dest, durabilityPhrase(durability), assessJSONScope(layer))
}

// renderSetupPlanBlockWithDestination prints the whole block a human surface
// shows for one plan: the `writes to:` line and then the plan itself through
// renderSetupPlanBlock. `-compaction-assess` and `-compaction-setup-apply` call
// THIS and nothing else, so the preview a user reads while deciding and the
// preview printed immediately above the write are byte-identical — destination
// line included, which is the point: the line that says where the plan lands is
// the line that must not differ between the two runs.
//
// The destination line sits here rather than inside renderSetupPlanBlock because
// that renderer is shared with `late config diff`, `late config sync` and the
// menu, none of which may gain a line they did not ask for (and the menu's
// Compaction step calls it without an Environment). One function composes the
// line, one function prints it, so a surface that wants it adds this call
// instead of writing the sentence again.
func renderSetupPlanBlockWithDestination(out io.Writer, env configenv.Environment, p setupPlan, layer, dest string) {
	fmt.Fprintln(out, compactionWritesToLine(env, layer, dest))
	renderSetupPlanBlock(out, p, layer, dest)
}

// renderSetupPlanBlock prints one plan: its rows through the shared
// renderChanges, then the notes the planner collected. Every surface that prints
// a plan prints it HERE — the two runners through
// renderSetupPlanBlockWithDestination, the menu directly — which is what makes
// the `-compaction-assess` preview and the `-compaction-setup-apply` that
// follows it print the same table byte for byte — config_diff.go's rule that no
// third surface may "know what would change" is satisfied by there being exactly
// one way to print a plan, and one way to print a plan's destination above it.
//
// Advisories and refusals are printed, not dropped, and prefixed rather than
// re-worded: they are already single-line sentences written by the planner
// (planAddAdvisory owns that rule), the JSON envelope reports both lists, and a
// text surface that quietly omitted one would leave the two outputs disagreeing
// about whether this plan was blocked.
func renderSetupPlanBlock(out io.Writer, p setupPlan, layer, dest string) {
	renderChanges(out, p.Changes, compactionChangesFromLabel, layer, dest)
	for _, note := range p.Advisories {
		fmt.Fprintf(out, "advisory: %s\n", note)
	}
	for _, note := range p.Refusals {
		fmt.Fprintf(out, "refusal: %s\n", note)
	}
}

// runCompactionAssess is `-compaction-assess`: the diagnosis, plus the
// consequence of acting on it, with nothing written.
//
// The plan is part of the report on purpose. renderAssessReport says what the
// shadow log measured and what the engine recommends; a reader who stops there
// still does not know what would change about their config, and the gap between
// "the data says 0.42" and "so config.json would gain thirteen keys" is exactly
// where a rollout stalls. So the human path prints the report and then a WOULD
// CHANGE block built from the same plan the applying path prints — and that
// block opens with compactionWritesToLine, the destination, its durability and
// its scope, because "which file would this land in, and would it still be
// there next run" is the question a reader in a container has to answer BEFORE
// typing -compaction-setup-apply, and a path alone cannot answer it.
//
// The header carries Backend and CurrentMode because both are fields of the
// Assessment and neither appears in its body: the report describes the log, and
// a log read while a different backend is configured is a different finding —
// the "band" the candidate table judges against is a backend fact, and the
// current mode is the very thing NEXT MODE proposes to change. assessText
// covers the caller leaving either one unset.
//
// THE DESTINATION comes from compactionDestination, and for a plain
// `-compaction-assess` that is always the user layer:
// validateCompactionSetupFlags refuses -compaction-setup-project-config unless a
// write is in the run, so a read-only run has no destination to select and must
// not advertise one (the caller passes that rule through as a literal false). The
// one route that reaches here with useProject set is `-compaction-setup` WITHOUT
// a terminal, whose fallback is this report — and a report that described the
// user layer while the command line had asked for the project file would be the
// same tool saying one thing and doing another. The file is read by hand, for the
// raw keys and the decoded config the plan's advisories ask about; a destination
// that cannot be read is reported on errOut with exit 1 rather than answered
// with a plan built from nothing.
//
// The return is 0 for every run that produced its report: this path never
// writes, so it has no failure of consequence to report. Only a destination
// read that failed, a JSON encode that failed (a planner that cannot spell a
// value), or a failed write to `out` returns 1.
func runCompactionAssess(out, errOut io.Writer, env configenv.Environment, a compaction.Assessment, resolved resolvedCompactionKnobs, asJSON, useProject bool) int {
	layer, dest := compactionDestination(env, useProject)

	cfg, raw, err := readCompactionDestination(dest)
	if err != nil {
		fmt.Fprintf(errOut, "Error: the compaction setup destination %s could not be read: %v\n", dest, err)
		return 1
	}
	plan := buildPlan(cfg, raw, a, resolved)

	if asJSON {
		// The document ALONE: a consumer pipes this into jq, so a banner or a
		// trailing "read-only" note would make the artefact unparseable. apply
		// says not requested — this runner has no write path at all, which is
		// why applyRequested is a literal false rather than a flag.
		if err := renderAssessJSON(out, buildAssessJSON(a, plan, env, layer, dest, false)); err != nil {
			fmt.Fprintf(errOut, "Error: the JSON assessment could not be encoded: %v\n", err)
			return 1
		}
		return 0
	}

	fmt.Fprintf(out, "COMPACTION ASSESSMENT\nbackend: %s\ncurrent mode: %s\n", assessText(a.Backend), assessText(a.CurrentMode))
	if err := renderAssessReport(out, a); err != nil {
		fmt.Fprintf(errOut, "Error: the assessment report could not be written: %v\n", err)
		return 1
	}
	fmt.Fprint(out, "\nWOULD CHANGE\n")
	renderSetupPlanBlockWithDestination(out, env, plan, layer, dest)
	fmt.Fprintln(out, "read-only: nothing was written — -compaction-setup-apply is what commits this plan, and it refuses when the destination cannot persist the write.")
	return 0
}

// compactionDestination answers, for any run that may plan or write a compaction
// setup change, the one question nothing downstream can recover: WHICH layer does
// this plan describe, and therefore which file does it touch?
//
// The pairs are fixed and there is no third state: `useProject` means the project
// layer at env.ProjectPath (the file late-podman stages for this workspace), and
// its absence means the user layer at env.LoadedPath (the file a plain host run
// loads). The layer is returned WITH the path because every surface that resolves
// one also prints the other — the plan block names both, the scope footer names
// both, and the menu puts the layer in the step header — so they are decided
// together or they can drift apart.
//
// It is a function rather than an inline `if useProject` because FOUR callers
// need the identical answer: this file's assess report (runCompactionAssess) and
// apply runner (runCompactionSetupApply), config_menu.go's Compaction plan and
// apply Cmds (which plan, print and write from one resolution), and
// applySetupPlan in compaction_plan.go, which writes the file the plan named.
// The menu's step title reads the layer back off the same helper, so it inherits
// the answer rather than restating it. A second copy is a second chance to get it
// wrong, and the way it gets wrong is precisely the failure this feature exists
// to prevent — a plan that names one file and writes another.
func compactionDestination(env configenv.Environment, useProject bool) (layer, dest string) {
	if useProject {
		return string(configenv.LayerProject), env.ProjectPath
	}
	return string(configenv.LayerUser), env.LoadedPath
}

// runCompactionSetupApply is `-compaction-setup-apply`: build the plan, print
// it, then write it — in that order, and with no prompt.
//
// THE DESTINATION is chosen first because nothing downstream can recover it:
// buildPlan is pure and never picked a file, so `useProject` decides between the
// project layer (the file late-podman stages for this workspace) and the user
// layer (the file a plain host run loads). It is the same choice applySetupPlan
// makes, and the runner resolves the identical pair rather than asking twice, so
// the path printed above the write is the path that gets written to.
//
// THE PLAN IS PRINTED BEFORE THE WRITE IS ATTEMPTED, and that ordering is the
// point rather than a nicety: a user reading a log afterwards — the common way
// an unattended run gets reviewed — has to see what was INTENDED even when the
// write then failed. Printing the table after the call would mean a refusal
// explaining itself with no plan on screen, which is the case where the reader
// most needs to know what was almost changed. (`asJSON` keeps the same promise
// in a different medium: the rows are in the document, which is rendered after
// the write precisely so it can also say whether they landed.)
//
// The plan is printed through renderSetupPlanBlockWithDestination, so the FIRST
// line of an applying run's output is the `writes to:` line the assess preview
// printed: the same bytes, naming the same file, with the same durability and
// scope — the sentence a user reads while deciding is the sentence they read
// again above the write, not a summary of it.
//
// A DESTINATION THAT CANNOT BE READ is a loadErr handed to applySetupPlan, not
// an error message here: its first refusal rule is "never write over a file
// this run never understood", so the plan is printed, the refusal names the read
// failure verbatim, and the file is left alone. An EMPTY PLAN is not a failure
// at all and is answered here rather than by applySetupPlan, which refuses it as
// rule 3 of its matrix: "your config already says what the assessment
// recommends" is a successful read, not a rejected command — so the runner stops
// before any write is attempted and says so with planNoChangesSummary, the
// constant scripts grep. The two conditions that outrank it in that matrix — a
// load error and a planner refusal — are checked first here too, so stopping
// early never hides a real refusal behind a "no changes" line, and an
// unresolvable destination (no config directory and no workspace) still falls
// through to rule 0's refusal instead of reporting success about a file that
// exists nowhere.
//
// On success the text route prints the file it wrote, the backup taken before it
// (or the truth that there was nothing to back up), and applyScopeFooter — the
// same tail the interactive menu prints, so neither surface can describe the
// reach of a write better than the other. A refusal or a write failure is
// reported on errOut prefixed "refused:" and returns 1; applySetupPlan has
// already made sure in that case that nothing was written or backed up.
//
// THE ASSESSMENT is handed in, and it is the same measurement the assess route
// would have printed: -compaction-setup-apply -compaction-assess-json is one
// command, not an assess followed by an apply, so the numbers in the document
// are the numbers the plan was built from.
//
// `asJSON` swaps the prose for the document, and then stdout carries EXACTLY ONE
// JSON DOCUMENT AND NOTHING ELSE — no plan table, no "wrote N change(s)" line,
// no scope footer — because the whole reason the pairing exists is that a CI job
// pipes this command into jq, and one sentence of prose around it breaks the
// pipe. The document is printed on the refusal path too (with `applied` false
// and `refused` true): the run a script most needs to read about is the one that
// stopped, and exit 1 alone does not say which half of the plan it stopped or
// where. stderr keeps the human refusal sentence verbatim, exactly as the text
// route prints it. The exit codes do not move with the format: 0 wrote or had
// nothing to write, 1 refused, 2 never reaches here (the validator answered that
// before the dispatch).
//
// One asymmetry is worth stating, because it is the only way this runner can
// return 0 while reporting a failure: if the document cannot be encoded AFTER a
// successful write, the write is the fact the exit code describes, so the run
// says so on stderr and still exits 0. Turning a write that happened into exit
// 1 would be the exact lie this flow was built to prevent — a script reading "1"
// as "nothing was written" while thirteen keys are live. (It is also very close
// to unreachable: applySetupPlan refuses a row whose raw JSON it could not
// stage, so every row that reaches the disk is encodable by construction.)
func runCompactionSetupApply(out, errOut io.Writer, env configenv.Environment, resolved resolvedCompactionKnobs, a compaction.Assessment, useProject, asJSON bool) int {
	layer, dest := compactionDestination(env, useProject)

	cfg, raw, loadErr := readCompactionDestination(dest)
	plan := buildPlan(cfg, raw, a, resolved)

	// Built BEFORE the write, so the same document describes the run whether it
	// wrote, refused, or had nothing to do: `applyRequested` is a literal true
	// because this IS the applying path, and withApplyResult completes it with
	// the facts only the write can supply.
	doc := buildAssessJSON(a, plan, env, layer, dest, true)

	if loadErr == nil && dest != "" && len(plan.Refusals) == 0 && len(plan.Changes) == 0 {
		// Nothing to do, and provably nothing done: this returns before
		// applySetupPlan is called, so no backup is taken, no directory is
		// created and no file is touched. The advisories still print — an empty
		// change set is exactly the state in which "kept X (already set)" is
		// the whole answer to "what did the plan do with my keys?". In JSON
		// they are already inside the document, and `applied` false with
		// `refused` false IS the "nothing to do" answer.
		if asJSON {
			if err := renderAssessJSON(out, doc); err != nil {
				fmt.Fprintf(errOut, "Error: the compaction apply report could not be encoded: %v\n", err)
				return 1
			}
			return 0
		}
		fmt.Fprintf(out, "%s: nothing to write to %s, so no file, directory or backup was created\n", planNoChangesSummary, dest)
		for _, note := range plan.Advisories {
			fmt.Fprintf(out, "advisory: %s\n", note)
		}
		// And the warnings, through the renderer the assess report uses: "your
		// config already says what the log recommends" is the answer MOST worth
		// reading next to "there is no shadow log yet" or "compaction-backend
		// offline scores content hashes", because it is the state a user reaches
		// by leaving the config alone while the scorer was never measuring.
		fmt.Fprintln(out)
		assessWarningsBlock(out, a)
		return 0
	}

	// The prose route prints the plan before attempting the write; the JSON
	// route's plan IS inside the document, and printing the table as well would
	// put two descriptions of one plan on stdout with only one of them
	// parseable.
	if !asJSON {
		renderSetupPlanBlockWithDestination(out, env, plan, layer, dest)
		// THE WARNINGS TRAVEL WITH THE WRITE. Everything the assessment had to
		// say about its own evidence used to stop at the assess report, so the run
		// that actually committed a threshold — the one a user runs after reading
		// nothing, and the one a CI job runs — printed a plan and a success line
		// with no caveat in sight. The block goes here rather than at the end
		// because it is part of the promise, not of the receipt: it has to be on
		// screen BEFORE the write, and it is still on screen when the write is
		// refused. In JSON there is nothing to do: `assessment.warnings` is
		// already in the document, which is the whole reason the text surfaces
		// read the assessment rather than remembering it.
		fmt.Fprintln(out)
		assessWarningsBlock(out, a)
		fmt.Fprintln(out)
	}

	written, backup, err := applySetupPlan(cfg, plan, loadErr, env, useProject)
	if err != nil {
		fmt.Fprintf(errOut, "refused: %v\n", err)
		// The document still goes to stdout: a refusal is the answer, and the
		// exit code plus one boolean is not enough for a job to tell "the
		// destination could not take it" apart from "the planner refused a row".
		if asJSON {
			if jsonErr := renderAssessJSON(out, doc.withApplyResult("", "", err)); jsonErr != nil {
				fmt.Fprintf(errOut, "Error: the compaction apply report could not be encoded: %v\n", jsonErr)
			}
		}
		return 1
	}
	if asJSON {
		if jsonErr := renderAssessJSON(out, doc.withApplyResult(written, backup, nil)); jsonErr != nil {
			fmt.Fprintf(errOut, "Error: the plan was written to %s but the JSON report could not be encoded: %v\n", written, jsonErr)
			return 0
		}
		return 0
	}
	fmt.Fprintf(out, "wrote %d change(s) to %s\n", len(plan.Changes), written)
	if backup != "" {
		fmt.Fprintf(out, "backup: %s\n", backup)
	} else {
		// A fresh install: backupConfigFile returns "" only when there was no
		// file to copy, and saying so beats a silent blank where the reader
		// expects a path — the absence IS the information.
		fmt.Fprintln(out, "no backup: the file did not exist")
	}
	fmt.Fprintln(out, applyScopeFooter(env, written, layer))
	return 0
}

// --- the dispatch -----------------------------------------------------------
//
// main.go parses the five flags, resolves the knobs, and then calls exactly ONE
// function: runCompactionSetupCLI. Everything that decides what a compaction
// setup run does lives behind that call, so the whole surface is exercisable
// from a test — including the two properties nobody can check by reading a
// branch in main(): that an invalid combination is answered WITHOUT reading the
// shadow log, and that a valid one reads it AT MOST once — zero times for a menu
// run, which measures inside its own command, and one for every route that
// prints or writes what the measurement says.
//
// Three seams make that testable:
//
//   - compactionAssess is a package var holding the single call site of
//     compaction.Assess, swappable for a counting wrapper
//     (internal/compaction/assess.go uses the same trick for its own
//     single-read rule).
//   - the terminal probe is the shared interactiveTerminalAvailable
//     (config_menu.go), overridable by a test so both the piped run and the
//     interactive one are reachable without inventing a pty. It is shared
//     rather than a second private copy of `term.IsTerminal(stdin) &&
//     term.IsTerminal(stdout)`: `late config` and `-compaction-setup` ask the
//     same question about the same two file descriptors, and two definitions is
//     two answers — the drift between them would be invisible to any test that
//     overrode only one.
//   - configMenuLauncher (config_menu.go) is the only thing that starts an
//     interactive program, so "`-compaction-setup` opens the menu at the
//     Compaction step, with the knobs THIS run resolved, against the layer THIS
//     command line selected" is asserted against a recorded call rather than
//     against a pty `go test` cannot give it. Recording the destination is the
//     point of the third argument: the flag is validated at this seam and
//     consumed on the other side of it, so a call that dropped it would still
//     exit 0 and would write the user's file. The fallback branch is asserted
//     from the other side: no launcher call at all.

// compactionAssess is compaction.Assess itself, held in a variable so the
// "at most one assessment per command" claim is countable rather than argued —
// it is the ONLY call site of compaction.Assess in this file, and it is reached
// through onceCompactionAssess alone. Nothing here wraps or re-interprets it: the
// shadow path is "" (the documented default log, which is the only log this flow
// judges), the candidates are nil (the engine's own DefaultCandidateThresholds
// sweep), and the resolved backend and mode are the ones main.go already resolved
// — the engine reads no config, so passing anything else would have the report
// disagree with the session it describes.
var compactionAssess = compaction.Assess

// compactionAssessment is a LAZY assessment: calling it measures the shadow log,
// and a run hands around the MEASUREMENT RATHER THAN ITS RESULT so that a route
// which never needed one does not pay for it.
//
// It exists because the three routes do not all read the log. assess and apply
// cannot print anything without it; `-compaction-setup` with a terminal hands the
// whole run to the menu, whose Compaction step measures inside its own tea.Cmd
// (and re-measures on `r`, which is the only reason the menu reads at all). The
// dispatch computing a value up front for that route therefore read the same
// hundreds-of-megabytes file TWICE per command and threw the first answer away —
// and a discarded result is a disagreement waiting to happen, because the two
// reads can straddle a write.
type compactionAssessment func() (compaction.Assessment, error)

// onceCompactionAssess wraps the ONE compactionAssess call a command may make in
// a memoising closure: the first call reads the log through the seam, and every
// later call returns what that read produced — the same Assessment AND the same
// error, so a route that failed to measure keeps failing with the same sentence
// instead of reading a second time and printing a second verdict.
//
// The arguments are the dispatch's, unchanged: shadow path "" is the documented
// default log (the only log this flow judges), candidates nil is the engine's own
// DefaultCandidateThresholds sweep, and the backend and mode are the ones main.go
// resolved — the engine reads no config, so passing anything else would have the
// report describe a session other than this one.
//
// Memoising HERE rather than at each call site is what turns "at most one
// assessment per command" from a promise into a property of the code: the closure
// is created once, in runCompactionSetupCLI, and every route reaches the log only
// through it.
func onceCompactionAssess(resolved resolvedCompactionKnobs, maxLoss float64, minUsed int) compactionAssessment {
	var (
		cached   compaction.Assessment
		failed   error
		measured bool
	)
	return func() (compaction.Assessment, error) {
		if !measured {
			cached, failed = compactionAssess("", resolved.backend, resolved.mode, nil, maxLoss, minUsed)
			measured = true
		}
		return cached, failed
	}
}

// compactionAssessFailure is the sentence every surface prints when the log could
// not be measured — the dispatch, the setup fallback, and the menu's Compaction
// step all quote the error verbatim, because every section of the report would
// otherwise print zeros that read like findings.
const compactionAssessFailure = "Error: the compaction assessment could not be computed: %v\n"

// runCompactionSetup is `-compaction-setup`.
//
// WITH A TERMINAL it IS the menu: the run hands the whole thing to
// configMenuLauncher, opening config_menu.go at the Compaction step, and returns
// that program's exit code — the menu is the run, so its verdict is the run's.
// Three things travel with the call, and the second is the reason the seam takes
// knobs at all:
//
//   - which step to open, so `-compaction-setup` lands on Compaction instead of
//     making the user find it in a five-row chooser;
//   - the knobs THIS run resolved, verbatim: main.go layered the
//     -compaction-* flag overrides and the backend error on top of
//     resolveCompactionKnobsFrom before calling the dispatch, and the plan the
//     menu shows must describe THAT command line. Passed by value from here they
//     would still be a copy of the right snapshot; passed as nil they would be
//     re-derived from config.json alone, which would print "compaction-mode ->
//     enabled" while hiding that a -compaction-mode flag on this same command
//     line overrides it again next run. A menu that invents or drops an advisory
//     is a menu that disagrees with the report printed beside it.
//   - which LAYER to plan against, from -compaction-setup-project-config: the
//     menu is what writes, so the destination is the one thing here that cannot
//     stop at the dispatch. A selector that passes validation and is then not
//     forwarded makes the tool plan and write the user file anyway — the exact
//     class of disagreement this flow was built to remove.
//
// WITHOUT ONE nothing is asked and NOTHING is written, and the run says so
// before printing the part of -compaction-setup it can honestly deliver: the
// read-only assess report, with the two commands that really do write named so a
// reader who wants the effect is not left hunting. That fallback is
// runCompactionAssess, which reads the destination by hand and has no write path
// at all, and its exit code is this one's — 0 whenever the report was produced,
// 1 only when the destination could not be read or the output could not be
// written — because the report is what the run actually did.
//
// THE ASSESSMENT IS LAZY, and that is the whole shape of this function: with a
// terminal the menu measures the log inside its own command (and re-measures on
// `r`, because a clipped 24-line window and a stdout report are different
// products and only the menu knows which it drew), so this route reads nothing
// here — computing the assessment before the launch would read one file twice per
// command and throw the first answer away. Without a terminal, the fallback below
// IS the report, so it calls the closure — once, and through the same memoising
// closure the dispatch made, which is what keeps "at most one measurement per
// command" true in both branches.
//
// `useProject` is the destination the user selected with
// -compaction-setup-project-config. It travels to the launcher, because the menu
// is what writes and the write must land where the command line said it would;
// the fallback gets it too, so the plan it prints is aimed at the same file the
// menu would have written. Dropping it on the way is the bug this thread exists
// to fix: a selector that passes validation and is then ignored makes the tool
// say one thing and do another.
func runCompactionSetup(out, errOut io.Writer, env configenv.Environment, resolved resolvedCompactionKnobs, assess compactionAssessment, useProject bool) int {
	if interactiveTerminalAvailable() {
		return configMenuLauncher(out, errOut, env, configStepCompaction, &resolved, useProject)
	}

	a, err := assess()
	if err != nil {
		fmt.Fprintf(errOut, compactionAssessFailure, err)
		return 1
	}

	// The fallback names the command that WOULD have done the work, spelled with
	// the selector this run passed: recommending bare `-compaction-setup-apply`
	// under a plan aimed at the project file would send the reader to a command
	// that writes a different file.
	applyCommand := "-compaction-setup-apply"
	if useProject {
		applyCommand = "-compaction-setup-apply -compaction-setup-project-config"
	}

	fmt.Fprintln(out, "COMPACTION SETUP")
	fmt.Fprintln(out, "the interactive compaction setup menu needs a terminal on stdin AND stdout, and this run does not have both, so it cannot ask what you want and writes nothing.")
	fmt.Fprintf(out, "the read-only assessment follows; %s is the command that writes this plan today, and -compaction-assess prints it without the note above.\n", applyCommand)
	fmt.Fprintln(out)
	return runCompactionAssess(out, errOut, env, a, resolved, false, useProject)
}

// runCompactionSetupCLI is the one dispatch for the whole compaction setup
// flow: main.go's block hands over the parsed flags, the knobs it already
// resolved and the two calibration inputs, and this decides what runs.
//
// THE ORDER IS THE CONTRACT:
//
//  1. validateCompactionSetupFlags FIRST, always. An ambiguous combination is
//     answered by printing every problem to errOut and returning 2 (usage)
//     WITHOUT reading the shadow log or the destination: a run whose command
//     line has no single meaning must not go and measure things, because the
//     report it prints would be about a question nobody asked. 2 is the code
//     the flag package itself uses for a bad command line, and it is what a
//     script sees. main.go already asked this same question before its
//     diagnostic branches could run (it must, or -compaction-setup-apply
//     -check-compaction would exit with the preflight's status), so on every
//     path from main() this call sees a command line the early call already
//     accepted and prints nothing: it is here for the direct callers — the
//     tests, and any future entry point — and it can never print twice.
//  2. ONE door to compaction.Assess (onceCompactionAssess), on the resolved
//     backend and mode, with the caller's maxLoss/minUsed passed verbatim
//     (compaction.Assess reads NaN/out-of-range maxLoss and any minUsed below 1
//     as "unset" — main.go passes math.NaN()/0 for exactly that, because a
//     maxLoss of 0 is a REAL budget, not an absent one). Making it ONE CALLER is
//     what makes "the modes describe one measurement" structural: assess and
//     apply cannot disagree about a number, and one run never reads one log file
//     twice. Making it LAZY is what stops the third route paying for a
//     measurement it discards: the menu measures for itself, so the setup route
//     reads the log at most once per command rather than twice. At most one, not
//     always one — the invariant is one read, not a read guaranteed on a route
//     that prints nothing.
//  3. Route: assess -> runCompactionAssess and apply -> runCompactionSetupApply
//     (flags.assessJSON picks the FORMAT for both of them — the read-only report
//     and the record of a write are the same document, and the validator only
//     lets the format ride on one of these two or on neither), and setup ->
//     runCompactionSetup (both of which flags.projectConfig picks the destination
//     for — apply writes that layer, setup hands it to the menu, which is the
//     thing that writes). The validator guarantees at most one of those three is
//     reachable, so this switch has no precedence rule of its own — it never has
//     to, and it never will while both live here.
//
// An assessment that fails to compute at all is an error, not an empty report:
// it goes to errOut with exit 1, because every section of the report would
// otherwise print zeros that read like findings.
//
// THIS FUNCTION NEVER CALLS os.Exit. main() turns the returned int into the
// process exit code; a dispatch that exited could not be driven from a test,
// and a test is the only proof that a refused write refused.
func runCompactionSetupCLI(out, errOut io.Writer, env configenv.Environment, flags compactionSetupFlags, resolved resolvedCompactionKnobs, maxLoss float64, minUsed int) int {
	if problems := validateCompactionSetupFlags(flags); len(problems) > 0 {
		for _, problem := range problems {
			fmt.Fprintf(errOut, "Error: %s\n", problem)
		}
		return 2
	}
	if !flags.requested() {
		// Nothing was asked for, so nothing is read: main.go's dispatch does not
		// even reach this function in that state, and reading a shadow log to
		// answer a command line that named no command would be a side effect
		// with no owner. Diagnostics alone (replayShadow, calibrateCompaction,
		// checkCompaction) land here too and still return 0: they are main.go's
		// branches to run, never this dispatch's, and their own runs print and
		// exit long before this point.
		return 0
	}

	// THE one read, made LAZY: this closure is the only door to the shadow log for
	// the whole command, and it opens at most once (see onceCompactionAssess). The
	// assess and apply routes go through it below and always measure; the setup
	// route hands it to runCompactionSetup, which needs it only for its
	// no-terminal fallback — with a terminal the menu's own command measures, so
	// this command reads the log zero times here rather than twice.
	assess := onceCompactionAssess(resolved, maxLoss, minUsed)

	// The failure wording is the dispatch's own and one route's worth of code: a
	// run that could not measure has no report to print and no plan to write, so
	// both callers stop with 1 rather than describing zeros.
	measure := func() (compaction.Assessment, bool) {
		a, err := assess()
		if err != nil {
			fmt.Fprintf(errOut, compactionAssessFailure, err)
			return compaction.Assessment{}, false
		}
		return a, true
	}

	switch {
	case flags.assess:
		a, ok := measure()
		if !ok {
			return 1
		}
		// The destination is the literal false: -compaction-setup-project-config
		// with a read-only assess is refused by the validator above, so this route
		// has no destination to select and must not advertise one.
		return runCompactionAssess(out, errOut, env, a, resolved, flags.assessJSON, false)
	case flags.apply:
		a, ok := measure()
		if !ok {
			return 1
		}
		return runCompactionSetupApply(out, errOut, env, resolved, a, flags.projectConfig, flags.assessJSON)
	case flags.setup:
		// The lazy assessment and the destination both travel with the call: the
		// menu measures and writes, and it must write to the layer this command
		// line picked.
		return runCompactionSetup(out, errOut, env, resolved, assess, flags.projectConfig)
	}

	// Reachable only with the two modifiers alone, and those are refused by the
	// validator above: a format with no report and a destination with no write
	// are exactly the combinations validateCompactionSetupFlags exists to turn
	// away. Landing here means that function grew a hole, so this says which
	// flag is missing rather than exiting 0 about a run that did nothing.
	fmt.Fprintln(errOut, "Error: no compaction setup mode was selected: pass -compaction-assess, -compaction-setup or -compaction-setup-apply.")
	return 2
}
