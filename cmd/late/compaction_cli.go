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
// The file is deliberately pure: it imports nothing, touches no global, and
// never names the flag package. main.go owns flag.CommandLine and the order of
// the dispatch branches, so it parses the flags and hands the five booleans
// over; that is what makes the rules testable without running main(), and what
// keeps -h rendering single-sourced with the registrations themselves.
package main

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
