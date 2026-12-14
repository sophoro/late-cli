package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"late/internal/common"
	"late/internal/compaction"
	appconfig "late/internal/config"
	"late/internal/configenv"
)

// compactionSetupFlagNames are the five setup/assess flags in the spelling a
// user types. They are the contract every other copy is checked against here:
// help.go's group table (test 2) and main.go's registrations (test 3) are both
// asserted against these strings, so a typo in a name fails a test instead of
// a user typing it.
var compactionSetupFlagNames = []string{
	"compaction-setup",
	"compaction-assess",
	"compaction-assess-json",
	"compaction-setup-apply",
	"compaction-setup-project-config",
}

// setupFlagsFor decodes bit i of bits into the i-th field of the struct, in
// the order setup, assess, assessJSON, apply, projectConfig — so bits 0..31
// enumerate every combination exactly once.
func setupFlagsFor(bits int) compactionSetupFlags {
	return compactionSetupFlags{
		setup:         bits&(1<<0) != 0,
		assess:        bits&(1<<1) != 0,
		assessJSON:    bits&(1<<2) != 0,
		apply:         bits&(1<<3) != 0,
		projectConfig: bits&(1<<4) != 0,
	}
}

// setupFlagsLabel is the subtest name for one combination: the short flag
// names that are set, joined with "+" ("empty" for the no-op set).
func setupFlagsLabel(bits int) string {
	var on []string
	for i, short := range []string{"setup", "assess", "assess-json", "apply", "project-config"} {
		if bits&(1<<i) != 0 {
			on = append(on, short)
		}
	}
	if len(on) == 0 {
		return "empty"
	}
	return strings.Join(on, "+")
}

// setupFlagsDesc is the failure-message form of the same thing: the full flag
// names, with the dash the user would type.
func setupFlagsDesc(f compactionSetupFlags) string {
	var on []string
	for _, c := range []struct {
		name string
		set  bool
	}{
		{"compaction-setup", f.setup},
		{"compaction-assess", f.assess},
		{"compaction-assess-json", f.assessJSON},
		{"compaction-setup-apply", f.apply},
		{"compaction-setup-project-config", f.projectConfig},
		{"replay-shadow", f.replayShadow != ""},
		{"calibrate-compaction", f.calibrateCompaction},
		{"check-compaction", f.checkCompaction},
	} {
		if c.set {
			on = append(on, "-"+c.name)
		}
	}
	if len(on) == 0 {
		return "(no compaction setup or diagnostic flags)"
	}
	return strings.Join(on, " ")
}

// compactionSetupRules restates the five exclusions independently of
// validateCompactionSetupFlags: the combination each one fires on, and the
// flag names its message must call out. The test asserts the function and this
// table agree on all 32 combinations — including that exactly the combinations
// no rule fires on are the ones accepted.
var compactionSetupRules = []struct {
	name     string
	fires    func(compactionSetupFlags) bool
	mustName []string
}{
	{"assess-json-needs-a-command",
		// The format rides on EITHER command that produces output: the
		// read-only report or the write's record. It is the bare format,
		// with neither of them, that has nothing to format.
		func(f compactionSetupFlags) bool { return f.assessJSON && !f.assess && !f.apply },
		[]string{"-compaction-assess-json", "-compaction-assess", "-compaction-setup-apply"}},
	{"menu-and-machine-output",
		func(f compactionSetupFlags) bool { return f.setup && f.assessJSON },
		[]string{"-compaction-setup", "-compaction-assess-json"}},
	{"setup-and-apply-are-one-write",
		func(f compactionSetupFlags) bool { return f.setup && f.apply },
		[]string{"-compaction-setup", "-compaction-setup-apply"}},
	{"assess-reads-apply-writes",
		func(f compactionSetupFlags) bool { return f.apply && f.assess },
		[]string{"-compaction-assess", "-compaction-setup-apply"}},
	{"project-config-needs-a-write",
		func(f compactionSetupFlags) bool { return f.projectConfig && !f.apply && !f.setup },
		[]string{"-compaction-setup-project-config", "-compaction-setup-apply", "-compaction-setup"}},
}

// wantValidCompactionSetupCombos enumerates the accepted combinations by hand
// rather than deriving them, so the test would notice a rule silently
// loosened: JSON rides on assess OR on the write, the destination selector rides
// on a write, and the menu never appears together with the unattended apply,
// with the read-only assess, or with a format it cannot honour.
//
// The two `apply+assess-json` rows are the point of this list for CI: "apply,
// and tell me what happened in JSON" is one command, and before it was a usage
// error the only machine-readable answer came from the command that writes
// nothing.
var wantValidCompactionSetupCombos = map[string]bool{
	"empty":                            true,
	"assess":                           true,
	"assess+assess-json":               true,
	"setup":                            true,
	"setup+project-config":             true,
	"setup+assess":                     true,
	"setup+assess+project-config":      true,
	"apply":                            true,
	"assess-json+apply":                true,
	"apply+project-config":             true,
	"assess-json+apply+project-config": true,
}

func TestValidateCompactionSetupFlags(t *testing.T) {
	if len(wantValidCompactionSetupCombos) != 11 {
		t.Fatalf("the accepted-combination list should enumerate 11 of the 32 combinations, got %d", len(wantValidCompactionSetupCombos))
	}

	for bits := 0; bits < 32; bits++ {
		f := setupFlagsFor(bits)
		label := setupFlagsLabel(bits)

		t.Run(label, func(t *testing.T) {
			problems := validateCompactionSetupFlags(f)

			var fired [][]string
			for _, r := range compactionSetupRules {
				if r.fires(f) {
					fired = append(fired, r.mustName)
				}
			}

			if len(fired) == 0 {
				if !wantValidCompactionSetupCombos[label] {
					t.Errorf("combination %s is accepted by the rules but is not in the enumerated valid list", label)
				}
				if len(problems) != 0 {
					t.Fatalf("combination %s is valid, got problems: %q", setupFlagsDesc(f), problems)
				}
				return
			}
			if wantValidCompactionSetupCombos[label] {
				t.Errorf("combination %s fires %d rule(s) but is listed as valid", label, len(fired))
			}
			if len(problems) != len(fired) {
				t.Fatalf("combination %s fires %d rule(s), got %d problem(s): %q", setupFlagsDesc(f), len(fired), len(problems), problems)
			}

			for _, mustName := range fired {
				named := false
				for _, msg := range problems {
					if namesAll(msg, mustName) {
						named = true
						break
					}
				}
				if !named {
					t.Errorf("combination %s: no problem names %v:\n%q", setupFlagsDesc(f), mustName, problems)
				}
			}

			// Every problem is one line and opens by naming the offending
			// flag: these strings are printed verbatim at the terminal, and
			// the flag must be the first thing the user reads.
			for _, msg := range problems {
				if strings.ContainsAny(msg, "\n\r") {
					t.Errorf("problem must be a single line, got %q", msg)
				}
				if !strings.HasPrefix(msg, "-compaction-") {
					t.Errorf("problem must open by naming a flag, got %q", msg)
				}
			}
		})
	}

	t.Run("empty combination requests nothing", func(t *testing.T) {
		if problems := validateCompactionSetupFlags(compactionSetupFlags{}); problems != nil {
			t.Errorf("the empty combination must return nil (nothing requested), got %q", problems)
		}
	})

	// Invariant: a VALID combination returns no problem at all, so it can
	// never mention a flag that is false; and for the combinations that ARE
	// rejected, no problem may be blamed on a flag nobody passed. (The advice
	// half of a message does name flags that are false — that is how it says
	// what to run instead — so the claim is about the complaint: at least one
	// flag named by each problem must be one the user actually set.)
	t.Run("no problem is ever about a flag the user did not pass", func(t *testing.T) {
		for bits := 0; bits < 32; bits++ {
			f := setupFlagsFor(bits)
			problems := validateCompactionSetupFlags(f)
			if len(problems) == 0 {
				if !wantValidCompactionSetupCombos[setupFlagsLabel(bits)] {
					t.Errorf("combination %s accepted but not enumerated as valid", setupFlagsDesc(f))
				}
				continue
			}
			for _, msg := range problems {
				if !namesAnySetFlag(msg, f) {
					t.Errorf("combination %s: problem %q names no flag that is set", setupFlagsDesc(f), msg)
				}
			}
		}
	})
}

// namesAll reports whether msg contains every one of names.
func namesAll(msg string, names []string) bool {
	for _, n := range names {
		if !strings.Contains(msg, n) {
			return false
		}
	}
	return true
}

// namesAnySetFlag reports whether msg names at least one of the flags that is
// true in f. The three diagnostics are in the list because a problem may now be
// about one of them — but a problem that named ONLY a diagnostic would still
// fail this, because every message opens with the setup flag it is refusing.
func namesAnySetFlag(msg string, f compactionSetupFlags) bool {
	for _, c := range []struct {
		label string
		set   bool
	}{
		{"-compaction-setup-project-config", f.projectConfig},
		{"-compaction-setup-apply", f.apply},
		{"-compaction-assess-json", f.assessJSON},
		{"-compaction-setup", f.setup},
		{"-compaction-assess", f.assess},
		{"-replay-shadow", f.replayShadow != ""},
		{"-calibrate-compaction", f.calibrateCompaction},
		{"-check-compaction", f.checkCompaction},
	} {
		if c.set && strings.Contains(msg, c.label) {
			return true
		}
	}
	return false
}

// --- the JSON format × each command -----------------------------------------
//
// TestValidateCompactionSetupFlags already walks all 32 combinations against
// compactionSetupRules, so this table is not new coverage of the bits — it is
// the readable statement of the ones a CI author actually types, and the reason
// each answer is what it is. It is written by hand for the same reason the rule
// table is: a test derived from the production rules could not notice a rule
// quietly dropped, and `-compaction-assess-json` is the one flag whose meaning
// changed here (it used to ride on assess alone).
func TestValidateCompactionSetupFlagsJSONMatrix(t *testing.T) {
	for _, tc := range []struct {
		name    string
		flags   compactionSetupFlags
		wantOK  bool
		mustSay string // a fragment of the advice, when the pair is refused
	}{
		{"apply+json is the automated run CI wants",
			compactionSetupFlags{apply: true, assessJSON: true}, true, ""},
		{"apply+json+project-config selects the layer it writes",
			compactionSetupFlags{apply: true, assessJSON: true, projectConfig: true}, true, ""},
		{"assess+json is the read-only report",
			compactionSetupFlags{assess: true, assessJSON: true}, true, ""},
		{"json alone has no output to format",
			compactionSetupFlags{assessJSON: true}, false, "-compaction-setup-apply -compaction-assess-json"},
		{"setup+json is a question and a pipe at once",
			compactionSetupFlags{setup: true, assessJSON: true}, false, "-compaction-setup-apply -compaction-assess-json"},
		{"assess+apply is check-and-commit in one run",
			compactionSetupFlags{assess: true, apply: true}, false, "pass one of them"},
		{"assess+apply+json is refused for the same reason, once per rule",
			compactionSetupFlags{assess: true, apply: true, assessJSON: true}, false, "pass one of them"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			problems := validateCompactionSetupFlags(tc.flags)
			if tc.wantOK {
				if len(problems) != 0 {
					t.Fatalf("%s must be accepted, got %q", setupFlagsDesc(tc.flags), problems)
				}
				return
			}
			if len(problems) == 0 {
				t.Fatalf("%s must be refused, got no problem at all", setupFlagsDesc(tc.flags))
			}
			if !strings.Contains(strings.Join(problems, "\n"), tc.mustSay) {
				t.Errorf("%s: the advice must name %q, got:\n%q", tc.name, tc.mustSay, problems)
			}
			// Every refusal is a usage error, so it is the dispatch's exit 2 —
			// and it stays one line per problem, printed before anything is
			// measured (the 32-way walk in
			// TestRunCompactionSetupCLIUsageErrorsIsExit2 pins the "before").
			var out, errOut bytes.Buffer
			if code := runCompactionSetupCLI(&out, &errOut, configenv.Environment{}, tc.flags, shadowResolved(), math.NaN(), 0); code != 2 {
				t.Errorf("%s: exit code = %d, want 2 (usage); stdout:\n%s\nstderr:\n%s", tc.name, code, out.String(), errOut.String())
			}
		})
	}

	// The diagnostics axis, restated for the pairing that changed: a diagnostic
	// still conflicts with an apply exactly as it always did, and it now
	// conflicts with the JSON format riding on that apply too — ONE PROBLEM PER
	// PAIR, which is the rule this file has always had ("a user who passed three
	// flags deserves to learn which of them cost which"). The full 5 × 3 table
	// lives in TestValidateCompactionSetupFlagsConflictsWithDiagnostics; this is
	// the regression guard for the new combination specifically, and it is what
	// says the previous step's exclusivity rules did not regress when apply
	// became a command the format may accompany.
	for _, d := range compactionDiagnosticSelections {
		t.Run("apply+json+"+d.name, func(t *testing.T) {
			var f compactionSetupFlags
			f.apply = true
			f.assessJSON = true
			d.set(&f)
			problems := validateCompactionSetupFlags(f)
			if len(problems) != 2 {
				t.Fatalf("apply+json %s must produce one problem per conflicting pair (2), got %q", d.flag, problems)
			}
			for _, setupFlag := range []string{"-compaction-setup-apply", "-compaction-assess-json"} {
				pair := 0
				for _, p := range problems {
					if strings.Contains(p, setupFlag) && strings.Contains(p, d.flag) {
						pair++
					}
				}
				if pair != 1 {
					t.Errorf("exactly one problem must name %s together with %s, got %d of %q", setupFlag, d.flag, pair, problems)
				}
			}
		})
	}
}

// --- setup flag × diagnostic -------------------------------------------------
//
// compactionSetupSelections and compactionDiagnosticSelections restate by hand
// the two sides of the diagnostic-exclusion rule: the five flags that ask a run
// to DO something with the compaction setup flow, and the three read-only
// diagnostics that print their own report and leave the process before that flow
// is ever reached. They are written here rather than derived from
// compaction_cli.go's own lists for the same reason compactionSetupRules restates
// the older four exclusions: a table generated FROM the production list cannot
// notice the day that list quietly drops an entry, and the whole value of this
// rule is that 5 × 3 = 15 combinations are all refused.
var compactionSetupSelections = []struct {
	name string
	flag string
	set  func(*compactionSetupFlags)
}{
	{"setup", "-compaction-setup", func(f *compactionSetupFlags) { f.setup = true }},
	{"assess", "-compaction-assess", func(f *compactionSetupFlags) { f.assess = true }},
	{"assess-json", "-compaction-assess-json", func(f *compactionSetupFlags) { f.assessJSON = true }},
	{"apply", "-compaction-setup-apply", func(f *compactionSetupFlags) { f.apply = true }},
	{"project-config", "-compaction-setup-project-config", func(f *compactionSetupFlags) { f.projectConfig = true }},
}

var compactionDiagnosticSelections = []struct {
	name string
	flag string
	set  func(*compactionSetupFlags)
}{
	{"replay-shadow", "-replay-shadow", func(f *compactionSetupFlags) { f.replayShadow = "0.10,0.35" }},
	{"calibrate-compaction", "-calibrate-compaction", func(f *compactionSetupFlags) { f.calibrateCompaction = true }},
	{"check-compaction", "-check-compaction", func(f *compactionSetupFlags) { f.checkCompaction = true }},
}

// TestValidateCompactionSetupFlagsConflictsWithDiagnostics is the table of those
// 15 pairs. Each must be refused with ONE message that names BOTH flags, is one
// line, says the true reason (the diagnostic prints and exits first, so the setup
// half of the command line never happens) and says what to run instead; each must
// be exit-worthy (runCompactionSetupCLI returns 2, prints one Error line per
// problem, prints no report and reads no shadow log); and each must ADD exactly
// that one problem to whatever the setup flag alone already produced — which is
// how the four pre-existing rules are covered against regression on this axis.
//
// The silent half of the bug is the reason this test exists: before the rule,
// `late -compaction-setup-apply -check-compaction` ran the preflight, exited with
// the preflight's status, and wrote no plan. A script read that 0 as success.
func TestValidateCompactionSetupFlagsConflictsWithDiagnostics(t *testing.T) {
	// Non-vacuity of the tables: five setup flags and three diagnostics, so the
	// loop below really does enumerate the 15 pairs and not a shrunk set.
	if len(compactionSetupSelections) != 5 || len(compactionDiagnosticSelections) != 3 {
		t.Fatalf("want 5 setup selections × 3 diagnostics, got %d × %d", len(compactionSetupSelections), len(compactionDiagnosticSelections))
	}

	forceCompactionSetupTTY(t, false)
	counter := stubCompactionAssess(t, noChangeAssessment(), nil)
	f := newPlanWriteFixture(t, setupApplyOriginal)
	env := f.environment(configenv.ReadOnlyMount, true)

	for _, s := range compactionSetupSelections {
		for _, d := range compactionDiagnosticSelections {
			t.Run(s.name+"+"+d.name, func(t *testing.T) {
				var bare compactionSetupFlags
				s.set(&bare)
				combined := bare
				d.set(&combined)

				// What the SAME setup flag produced with no diagnostic on the
				// command line, so "exactly one problem added, nothing changed" is
				// measured against the old rules instead of asserted from prose.
				before := validateCompactionSetupFlags(bare)
				problems := validateCompactionSetupFlags(combined)

				var pair []string
				var rest []string
				for _, p := range problems {
					if strings.Contains(p, s.flag) && strings.Contains(p, d.flag) {
						pair = append(pair, p)
						continue
					}
					rest = append(rest, p)
				}
				if len(pair) != 1 {
					t.Fatalf("the %s + %s pair must produce exactly one problem naming both flags, got %d of %q", s.flag, d.flag, len(pair), problems)
				}
				if !slices.Equal(rest, before) {
					t.Errorf("adding %s to %s must add exactly the conflict problem and leave the existing rules' output alone: before %q, after %q", d.flag, s.flag, before, problems)
				}

				msg := pair[0]
				if strings.ContainsAny(msg, "\n\r") {
					t.Errorf("problem must be one line, got %q", msg)
				}
				if !strings.HasPrefix(msg, s.flag) {
					t.Errorf("problem must open by naming the setup flag the run passed (%s), got %q", s.flag, msg)
				}
				// Each flag named at least twice: once in the complaint, once in the
				// advice. A message that blames both but tells the user to run only
				// one of them is not yet a fix.
				if n := strings.Count(msg, s.flag); n < 2 {
					t.Errorf("%s must appear in the complaint AND the advice (found %d): %q", s.flag, n, msg)
				}
				if n := strings.Count(msg, d.flag); n < 2 {
					t.Errorf("%s must appear in the complaint AND the advice (found %d): %q", d.flag, n, msg)
				}
				if !strings.Contains(msg, "exits") {
					t.Errorf("problem must say WHY the pair is refused (the diagnostic prints and exits first): %q", msg)
				}
				if !strings.Contains(msg, "run "+d.flag) || !strings.Contains(msg, "on its own") {
					t.Errorf("problem must say what to run instead, as runnable flags: %q", msg)
				}

				// Exit-worthy, through the one dispatch: 2, one line per problem, no
				// report, and not one measurement taken for a command line that has
				// no single meaning.
				var out, errOut bytes.Buffer
				calls := counter.calls
				code := runCompactionSetupCLI(&out, &errOut, env, combined, shadowResolved(), math.NaN(), 0)
				if code != 2 {
					t.Errorf("%s %s: exit code = %d, want 2 (usage)", s.flag, d.flag, code)
				}
				if out.String() != "" {
					t.Errorf("%s %s: an ambiguous command line must print no report, got:\n%s", s.flag, d.flag, out.String())
				}
				lines := setupProblemLines(t, errOut.String())
				if len(lines) != len(problems) {
					t.Errorf("%s %s: printed %d problem line(s), want %d:\n%s", s.flag, d.flag, len(lines), len(problems), errOut.String())
				}
				for _, line := range lines {
					if !namesAnySetFlag(line, combined) {
						t.Errorf("%s %s: problem %q names no flag that was passed", s.flag, d.flag, line)
					}
				}
				if counter.calls != calls {
					t.Fatalf("%s %s: the assessment ran %d time(s); a refused command line must be answered before anything is measured", s.flag, d.flag, counter.calls-calls)
				}
			})
		}
	}

	// The other half: NO other combination produces a message. Every subset of the
	// three diagnostics, with no setup flag on the command line, is the plain
	// read-only run it always was — and must not even count as a compaction-setup
	// request, or main.go's dispatch would wake up for a bare -replay-shadow.
	//
	// Diagnostics against EACH OTHER are deliberately absent: which of
	// -replay-shadow, -calibrate-compaction and -check-compaction wins is the
	// pre-existing precedence of main.go's own branches, and this rule set never
	// owned it.
	t.Run("diagnostics alone stay silent", func(t *testing.T) {
		for mask := 0; mask < 1<<len(compactionDiagnosticSelections); mask++ {
			var f2 compactionSetupFlags
			var names []string
			for i, d := range compactionDiagnosticSelections {
				if mask&(1<<i) != 0 {
					d.set(&f2)
					names = append(names, d.flag)
				}
			}
			label := "no flags at all"
			if len(names) > 0 {
				label = strings.Join(names, " ")
			}
			t.Run(label, func(t *testing.T) {
				if problems := validateCompactionSetupFlags(f2); problems != nil {
					t.Errorf("%s: a run that asks for no compaction setup command must produce no problem, got %q", label, problems)
				}
				if f2.requested() {
					t.Errorf("%s: requested() = true, so main.go would enter the compaction setup dispatch for a diagnostic-only command line", label)
				}
				var out, errOut bytes.Buffer
				calls := counter.calls
				if code := runCompactionSetupCLI(&out, &errOut, env, f2, shadowResolved(), math.NaN(), 0); code != 0 || out.String() != "" || errOut.String() != "" {
					t.Errorf("%s: the dispatch must be a silent no-op for a diagnostic-only command line, got code %d, stdout %q, stderr %q", label, code, out.String(), errOut.String())
				}
				if counter.calls != calls {
					t.Errorf("%s: the dispatch read the shadow log %d time(s) for a command line that named no setup command", label, counter.calls-calls)
				}
			})
		}
	})

	f.assertNothingTouchedDisk(t)
}

// TestCompactionSetupDiagnosticCheckOrderInMain pins the position of the early
// validateCompactionSetupFlags call, and on its own it is the whole fix: the
// validator has ALWAYS said what to do about these combinations, and main() never
// asked it before -replay-shadow / -calibrate-compaction could print and exit, so
// the rule existed only in prose. The check placed where the compaction setup
// DISPATCH block lives — the natural place, and the other call site — would still
// lose every time, because both diagnostics (and -check-compaction further down)
// leave the process before that block runs.
//
// main() never runs under `go test`, so the position can only be pinned from the
// source, the way TestCompactionSetupDispatchOrderInMain pins the dispatch block's
// position for the opposite reason (that one must come AFTER the knobs are
// resolved; this one must come BEFORE anything exits).
func TestCompactionSetupDiagnosticCheckOrderInMain(t *testing.T) {
	src := mustReadFile(t, "main.go")

	// The early call, located by the shape it is written in: a guard on
	// validateCompactionSetupFlags that exits 2.
	if n := strings.Count(src, "validateCompactionSetupFlags("); n != 1 {
		t.Errorf("main.go must judge the command line with validateCompactionSetupFlags exactly once (found %d): a second, hand-written rule is what this file exists to prevent", n)
	}
	check := strings.Index(src, "if problems := validateCompactionSetupFlags(compactionSetupFlags{")
	if check < 0 {
		t.Fatal(`main.go must validate the compaction setup command line early as ` + "`if problems := validateCompactionSetupFlags(compactionSetupFlags{…}); len(problems) > 0 {…}`")
	}

	// AFTER flag.Parse (nothing is known before it). main() may parse through
	// flag.CommandLine directly — that is the same parse, just with the
	// package's exit-on-error shortcut for an undefined -h taken back so the
	// early rules are still heard — so either spelling is the anchor.
	parse := strings.Index(src, "flag.Parse()")
	if parse < 0 {
		parse = strings.Index(src, "flag.CommandLine.Parse(")
	}
	if parse < 0 {
		t.Fatal("main.go's flag.Parse() is gone — update this test's anchor")
	}
	if parse > check {
		t.Errorf("the command-line check (offset %d) must come after flag.Parse() (offset %d)", check, parse)
	}

	// … and BEFORE every branch that can print and leave. Losing any one of these
	// re-opens the silent-skip bug for that flag.
	for _, tc := range []struct{ what, anchor string }{
		{"the -replay-shadow branch", `if *replayShadowReq != "" {`},
		{"the -calibrate-compaction branch", "if *calibrateReq {"},
		{"the -check-compaction branch", "if *checkCompactionReq {"},
		{"the compaction setup dispatch", "os.Exit(runCompactionSetupCLI("},
		{"the compaction pipeline block", "if compactionMode != appconfig.CompactionModeOff {"},
	} {
		idx := strings.Index(src, tc.anchor)
		if idx < 0 {
			t.Fatalf("main.go's %s (%s) is gone — update this test's anchor", tc.what, tc.anchor)
		}
		if check > idx {
			t.Errorf("the command-line check (offset %d) must come BEFORE %s (offset %d): that branch prints its own report and exits, so a rule asked after it is a rule nobody hears", check, tc.what, idx)
		}
	}

	// The block itself: it exits 2, prints to stderr, prints ONLY when there is a
	// problem, and takes no input from a disk or a config — the plain
	// -replay-shadow / -calibrate-compaction / -check-compaction runs stay exactly
	// as they were, byte for byte (verified against the pre-change binary as well:
	// identical stdout, stderr and exit status for each of the three alone).
	end := strings.Index(src[check:], "\n\t}\n")
	if end < 0 {
		t.Fatal("could not isolate the early command-line check to inspect it")
	}
	block := src[check : check+end]
	var code strings.Builder
	for _, line := range strings.Split(block, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "//") {
			continue
		}
		code.WriteString(line)
		code.WriteString("\n")
	}
	body := code.String()
	for _, want := range []string{"os.Exit(2)", "os.Stderr", "len(problems) > 0"} {
		if !strings.Contains(body, want) {
			t.Errorf("the early check must contain %s:\n%s", want, body)
		}
	}
	for _, banned := range []string{"appconfig.LoadConfig", "runReplayShadow", "runCalibrate(", "runCompactionCheck", "compactionAssess(", "onceCompactionAssess", "configenv.Detect"} {
		if strings.Contains(body, banned) {
			t.Errorf("the early check must not %s — it answers a command line, and must not load config or read a shadow log to do it:\n%s", banned, body)
		}
	}

	// Both call sites must see the SAME command line: every field of
	// compactionSetupFlags is wired into both literals, so a fourth diagnostic or a
	// sixth setup flag cannot be registered in main.go and go unnoticed by the
	// guard. The field list comes from the struct itself by reflection — the one
	// list that cannot drift from itself.
	typ := reflect.TypeOf(compactionSetupFlags{})
	for _, tc := range []struct{ where, anchor string }{
		{"the early command-line check", "if problems := validateCompactionSetupFlags(compactionSetupFlags{"},
		{"the setup dispatch block", "setupFlags := compactionSetupFlags{"},
	} {
		lit := setupFlagsLiteralIn(t, src, tc.anchor)
		for i := 0; i < typ.NumField(); i++ {
			field := typ.Field(i)
			if !strings.Contains(lit, field.Name+":") {
				t.Errorf("%s does not pass %s to validateCompactionSetupFlags, so it is blind to it", tc.where, field.Name)
			}
		}
	}

	// The guard's own wiring, spelled out: the diagnostics must come from the
	// parsed flags, not from a literal true or a leftover variable.
	guard := setupFlagsLiteralIn(t, src, "if problems := validateCompactionSetupFlags(compactionSetupFlags{")
	for _, want := range []struct{ field, expr string }{
		{"replayShadow", "*replayShadowReq"},
		{"calibrateCompaction", "*calibrateReq"},
		{"checkCompaction", "*checkCompactionReq"},
	} {
		if !strings.Contains(compactSpace(guard), want.field+":"+want.expr) {
			t.Errorf("the early check must wire %s to %s, got:\n%s", want.field, want.expr, guard)
		}
	}
}

// setupFlagsLiteralIn returns the text of the compactionSetupFlags{…} literal
// opened at anchor, up to the line that closes it. It is how the two call sites
// in main.go are inspected without running main().
func setupFlagsLiteralIn(t *testing.T, src, anchor string) string {
	t.Helper()
	start := strings.Index(src, anchor)
	if start < 0 {
		t.Fatalf("main.go no longer contains %q — update this test's anchor", anchor)
	}
	open := start + strings.Index(src[start:], "compactionSetupFlags{")
	rest := src[open:]
	end := strings.Index(rest, "\n\t}")
	if end < 0 {
		t.Fatalf("could not find the end of the literal opened by %q", anchor)
	}
	return rest[:end]
}

// compactSpace removes every run of whitespace, so a field assignment can be
// matched without depending on how gofmt happened to align the literal.
func compactSpace(s string) string {
	return strings.Join(strings.Fields(s), "")
}

// names are in help.go's "Context compaction" group table, the render path
// places each of them inside that group's block, and the whole mirror still
// renders with no "Other:" section — the assertion that fails the moment a
// name is dropped from the group table but left in help_test.go's mirror.
func TestCompactionSetupFlagsGroupedUnderCompaction(t *testing.T) {
	// The compaction surface is spread over THREE groups — "Context compaction",
	// "Compaction calibration" and "Compaction setup & assessment" — so
	// membership is the UNION of every group whose heading says compaction,
	// matched on the substring all three share rather than on one exact heading.
	var group []string
	for _, g := range flagGroups {
		if strings.Contains(g.heading, "ompaction") {
			group = append(group, g.flags...)
		}
	}
	if group == nil {
		t.Fatal(`no group whose heading contains "ompaction" in flagGroups`)
	}
	for _, name := range compactionSetupFlagNames {
		found := false
		for _, g := range group {
			if g == name {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("flag -%s is missing from the Context compaction group table in help.go", name)
		}
	}

	var buf bytes.Buffer
	writeHelp(&buf, newHelpTestFlagSet(t))
	out := buf.String()

	start := strings.Index(out, "Context compaction:")
	end := strings.Index(out, "Supervision & safety:")
	if start < 0 || end <= start {
		t.Fatalf("could not locate the Context compaction block in:\n%s", out)
	}
	for _, name := range compactionSetupFlagNames {
		if n := countRenderedFlagLines(out, name); n != 1 {
			t.Errorf("flag -%s rendered %d times, want exactly 1", name, n)
		}
		// A flag row is "  -name" padded with SPACES out to the description
		// column, so the name cell ends in the renderer's >=2-space gap and not
		// in a newline: a boolean no longer owns its whole line. The gap is still
		// a token boundary — a sibling like -compaction-assess-json has a "-"
		// after "-compaction-assess", never a space — so this cannot be matched
		// by a longer name.
		idx := strings.Index(out, "  -"+name+"  ")
		if idx < start || idx > end {
			t.Errorf("flag -%s must render inside the Context compaction block, got index %d (block %d..%d)", name, idx, start, end)
		}
	}
	if strings.Contains(out, "Other:") {
		t.Errorf("every flag in the mirror must be grouped; the five setup flags are not:\n%s", out)
	}
	// The group's note is where the refusal story lives for the reader of -h.
	for _, want := range []string{"REFUSED", "read-only mount"} {
		if !strings.Contains(out[start:end], want) {
			t.Errorf("Context compaction note must mention %q", want)
		}
	}
}

// newCompactionSetupTestFlagSet registers the five flags on an isolated
// FlagSet exactly as main() registers them (same names, same false defaults)
// and returns the FlagSet plus the struct they parse into.
func newCompactionSetupTestFlagSet(t *testing.T) (*flag.FlagSet, *compactionSetupFlags) {
	t.Helper()
	fs := flag.NewFlagSet("compaction-cli-test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	f := &compactionSetupFlags{}
	fs.BoolVar(&f.setup, "compaction-setup", false, "usage of compaction-setup")
	fs.BoolVar(&f.assess, "compaction-assess", false, "usage of compaction-assess")
	fs.BoolVar(&f.assessJSON, "compaction-assess-json", false, "usage of compaction-assess-json")
	fs.BoolVar(&f.apply, "compaction-setup-apply", false, "usage of compaction-setup-apply")
	fs.BoolVar(&f.projectConfig, "compaction-setup-project-config", false, "usage of compaction-setup-project-config")
	return fs, f
}

// TestCompactionSetupFlagsDeclaredInMain pins the declarations themselves.
// main() never runs under `go test`, so the flag package gives a test no view
// of flag.CommandLine; the registrations are therefore pinned where they are
// written (main.go is gofmt-clean and declares one flag per line), and the
// same names/kinds are then exercised through a fresh FlagSet parsed the way
// main parses. A typo in either half fails here rather than at a user's
// terminal.
func TestCompactionSetupFlagsDeclaredInMain(t *testing.T) {
	raw, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	src := string(raw)

	// The two flags that write are the two that owe the reader the refusal
	// story: a destination that cannot persist must be refused, not silently
	// written into a container that discards it.
	writing := map[string]bool{
		"compaction-setup-apply":          true,
		"compaction-setup-project-config": true,
	}

	for _, name := range compactionSetupFlagNames {
		line := ""
		for _, l := range strings.Split(src, "\n") {
			if strings.Contains(l, `flag.Bool("`+name+`", false, `) {
				line = l
				break
			}
		}
		if line == "" {
			t.Errorf(`main.go must declare -%s as flag.Bool("%s", false, …)`, name, name)
			continue
		}
		// A back-quoted word in a boolean's usage becomes its rendered value
		// name (flag.UnquoteUsage), implying the flag takes an argument.
		if strings.ContainsRune(line, '`') {
			t.Errorf("-%s usage contains a backquote; help would render it as taking a value: %s", name, line)
		}
		// None of the five starts the TUI: each is a command-mode flag.
		if !strings.Contains(line, "TUI does not start") {
			t.Errorf("-%s must say the TUI does not start: %s", name, line)
		}
		if writing[name] && !strings.Contains(line, "REFUSED") {
			t.Errorf("-%s writes, so its usage must say the write is REFUSED when the destination cannot persist it: %s", name, line)
		}
	}

	// Shape: booleans with no value name and a false default, parsed the way
	// main parses them.
	fs, f := newCompactionSetupTestFlagSet(t)
	if err := fs.Parse(nil); err != nil {
		t.Fatalf("Parse(nil): %v", err)
	}
	if *f != (compactionSetupFlags{}) {
		t.Errorf("all five default to false, got %+v", *f)
	}
	for _, name := range compactionSetupFlagNames {
		if name == "" {
			t.Fatal("empty flag name in the list")
		}
		if n := strings.Count(name, " "); n != 0 {
			t.Errorf("flag name %q contains a space", name)
		}
		if u := fs.Lookup(name); u == nil {
			t.Fatalf("test FlagSet does not register %s", name)
		} else if valueName, _ := flag.UnquoteUsage(u); valueName != "" {
			t.Errorf("-%s renders value name %q; it must be a plain boolean", name, valueName)
		}

		fs, f = newCompactionSetupTestFlagSet(t)
		if err := fs.Parse([]string{"-" + name}); err != nil {
			t.Fatalf("Parse(-%s): %v", name, err)
		}
		if *f == (compactionSetupFlags{}) {
			t.Errorf("-%s parsed as false", name)
		}
	}

	// End to end: a name typed on its own reaches the validator with the
	// combination the user meant, so the JSON-format-alone case is answered by
	// the validator and not by a surprise at runtime.
	fs, f = newCompactionSetupTestFlagSet(t)
	if err := fs.Parse([]string{"-compaction-assess-json"}); err != nil {
		t.Fatalf("Parse(-compaction-assess-json): %v", err)
	}
	problems := validateCompactionSetupFlags(*f)
	if len(problems) != 1 || !strings.Contains(problems[0], "-compaction-assess") {
		t.Errorf("-compaction-assess-json alone must be answered by naming -compaction-assess, got %q", problems)
	}
}

// --- the human-readable -compaction-assess report ---------------------------

// assessReportHeadings is the section contract in reading order: what was read,
// whether there is anything in it, whether the scorer measured, what each
// threshold would have done, what the log says overall, what to write, what to
// run next, and everything that must not be missed. A section renamed or
// reordered here fails the report layout test instead of silently moving text
// around under a user who is following the rollout docs.
var assessReportHeadings = []string{
	"WHAT WAS READ",
	"POPULATION",
	"SCORER HEALTH",
	"CANDIDATES",
	"VERDICTS",
	"RECOMMENDATION",
	"NEXT MODE",
	"WARNINGS",
}

// assessFullReportFixture is a fully populated Assessment, hand-built rather
// than produced by compaction.Assess(): the renderer is being pinned, so the
// data must include the awkward shapes a run happens to avoid — a blocked
// sufficiency, a fit that refused, overrides whose map order is not the print
// order, and a recommendation threshold that is not exactly representable in
// binary (0.1+0.2), which is what the shortest 'g' rendering exists for.
func assessFullReportFixture() compaction.Assessment {
	return compaction.Assessment{
		ShadowPath:       "/home/u/.config/late/compaction-shadow.jsonl",
		LogPresent:       true,
		Decisions:        128,
		DistinctSegments: 41,
		Expands:          5,
		Hits:             3,
		UsedOutcomes:     8,
		Malformed:        1,
		Backend:          "gateway",
		CurrentMode:      "shadow",
		Spread: compaction.ScoreSpread{
			Samples: 128, Min: 0.02, Max: 0.91, Mean: 0.44,
			FlatHalf: true, Clamped: false, Degenerate: true,
		},
		Candidates: []compaction.Candidate{
			{Threshold: 0.10, Kept: 40, Relocated: 88, RelocatedShare: 0.6875, TokensSaved: 1200, StillMissed: 0},
			{Threshold: 0.20, Kept: 60, Relocated: 68, RelocatedShare: 0.5312, StillMissed: 0},
			{Threshold: 0.35, Kept: 90, Relocated: 38, RelocatedShare: 0.2968, TokensSaved: 900, StillMissed: 1, InBand: true},
			{Threshold: 0.50, Kept: 100, Relocated: 28, RelocatedShare: 0.2187, StillMissed: 1, InBand: true},
			{Threshold: 0.65, Kept: 120, Relocated: 8, RelocatedShare: 0.0625, StillMissed: 0},
		},
		Sufficiency:     compaction.VerdictBlocked,
		Calibratability: compaction.VerdictThin,
		FitReason:       "not enough used samples: 8 used, 10 needed (Step 4.4)",
		Recommendation: compaction.Recommendation{
			Threshold: 0.1 + 0.2,
			Source:    "relocated-share",
			Rationale: "0.3 is the highest candidate whose relocated share stays inside the 20-35% band documented for a local jev-gateway row (Step 3.4)",
			// Deliberately out of order: a report that echoed map iteration
			// order would differ between two runs of the same log.
			Overrides:        map[string]float64{"tools:read": 0.55, "bash": 0.3},
			OverridesDropped: []string{`tool:bash=0 (a fitted 0 means "never elide"; config reads 0 as unset and rejects it in compaction-thresholds)`},
		},
		SuggestedMode: "shadow",
		Warnings: []string{
			"score spread is flat at 0.5 — the gateway is running --mode static, which answers with a constant: this is a wiring check only and says nothing about relevance (Step 3.3)",
			"in shadow mode `still missed` and `false-negative rate` are always 0 because NOTHING was relocated — 0.0% is not evidence that a high threshold like 0.65 is lossless (Step 3.4)",
		},
	}
}

// assessSection returns one section's body. renderAssessReport separates its
// sections with exactly one blank line and never puts one inside a section, so
// the split is exact rather than heuristic.
func assessSection(t *testing.T, out, heading string) string {
	t.Helper()
	start := strings.Index(out, heading+"\n")
	if start < 0 {
		t.Fatalf("no %q section in:\n%s", heading, out)
	}
	body := out[start+len(heading)+1:]
	if end := strings.Index(body, "\n\n"); end >= 0 {
		return body[:end]
	}
	return body
}

// TestRenderAssessReport pins the full human report: the headings in order, the
// candidate table byte-identical to the column style -replay-shadow prints, the
// recommendation threshold in its short form, the overrides in sorted order,
// the warnings passed through verbatim, and not one literal tab left behind by
// the tabwriter.
func TestRenderAssessReport(t *testing.T) {
	a := assessFullReportFixture()
	var buf bytes.Buffer
	if err := renderAssessReport(&buf, a); err != nil {
		t.Fatalf("renderAssessReport() error = %v, want nil for a renderable assessment", err)
	}
	out := buf.String()

	t.Run("every section heading appears, in order, exactly once", func(t *testing.T) {
		prev := -1
		for _, heading := range assessReportHeadings {
			idx := strings.Index(out, heading+"\n")
			if idx < 0 {
				t.Errorf("missing section %q in:\n%s", heading, out)
				continue
			}
			if n := strings.Count(out, heading+"\n"); n != 1 {
				t.Errorf("section %q appears %d times, want exactly 1", heading, n)
			}
			if idx <= prev {
				t.Errorf("section %q is out of order (index %d, previous %d)", heading, idx, prev)
			}
			prev = idx
		}
	})

	t.Run("what was read names the log that was read", func(t *testing.T) {
		if body := assessSection(t, out, "WHAT WAS READ"); !strings.Contains(body, a.ShadowPath) {
			t.Errorf("WHAT WAS READ must name %s, got %q", a.ShadowPath, body)
		}
	})

	// The column widths below are formatReplayTable's (see TestFormatReplayTable:
	// threshold 11, kept 6, relocated 11, then max cell width + 2), so the two
	// tables line up when read side by side; share saved and still missed add
	// 13 and 14 the same way.
	t.Run("the candidate table keeps the replay table's column style", func(t *testing.T) {
		wantLines := []string{
			pad("threshold", 11) + pad("kept", 6) + pad("relocated", 11) + pad("share saved", 13) + pad("still missed", 14) + "in band",
			pad("0.10", 11) + pad("40", 6) + pad("88", 11) + pad("68.8%", 13) + pad("0", 14) + "no",
			pad("0.20", 11) + pad("60", 6) + pad("68", 11) + pad("53.1%", 13) + pad("0", 14) + "no",
			pad("0.35", 11) + pad("90", 6) + pad("38", 11) + pad("29.7%", 13) + pad("1", 14) + "yes",
			pad("0.50", 11) + pad("100", 6) + pad("28", 11) + pad("21.9%", 13) + pad("1", 14) + "yes",
			pad("0.65", 11) + pad("120", 6) + pad("8", 11) + pad("6.2%", 13) + pad("0", 14) + "no",
		}
		lines := strings.Split(assessSection(t, out, "CANDIDATES"), "\n")
		if len(lines) < len(wantLines) {
			t.Fatalf("candidate table has %d lines, want at least %d:\n%s", len(lines), len(wantLines), strings.Join(lines, "\n"))
		}
		for i, want := range wantLines {
			if lines[i] != want {
				t.Errorf("candidate line %d =\n%q\nwant\n%q", i, lines[i], want)
			}
		}

		// Rows stay in ascending threshold order — the order they arrive in and
		// the order the engine judged them.
		prev := 0.0
		for _, line := range lines[1:len(wantLines)] {
			cell := strings.Fields(line)[0]
			th, err := strconv.ParseFloat(cell, 64)
			if err != nil {
				t.Fatalf("candidate row %q has a non-numeric threshold cell %q", line, cell)
			}
			if th <= prev {
				t.Errorf("candidate rows are not ascending: %v after %v", th, prev)
			}
			prev = th
		}
	})

	t.Run("the scorer signals are said as meanings, not bools", func(t *testing.T) {
		body := assessSection(t, out, "SCORER HEALTH")
		for _, want := range []string{"flat-half", "clamped", "degenerate"} {
			if !strings.Contains(body, want) {
				t.Errorf("SCORER HEALTH must state the %s signal, got %q", want, body)
			}
		}
		// A bare bool is the failure mode: the reader needs what it does to the
		// recommendation.
		for _, banned := range []string{"true", "false"} {
			if strings.Contains(body, banned) {
				t.Errorf("SCORER HEALTH must not print raw %s values, got %q", banned, body)
			}
		}
		if !strings.Contains(body, "--mode static") || !strings.Contains(body, "0.05/0.95") {
			t.Errorf("SCORER HEALTH must name what each signature means for the recommendation, got %q", body)
		}
	})

	t.Run("the recommendation threshold prints in its short form", func(t *testing.T) {
		body := assessSection(t, out, "RECOMMENDATION")
		if !strings.Contains(body, "relocated-share") {
			t.Errorf("RECOMMENDATION must name the source tier, got %q", body)
		}
		if !strings.Contains(body, a.Recommendation.Rationale) {
			t.Errorf("RECOMMENDATION must carry the rationale verbatim, got %q", body)
		}
		// 0.1+0.2 is 0.30000000000000004 in binary: the report is the one place
		// a user reads the number they are about to write into config.json.
		thresholdLine := ""
		for _, line := range strings.Split(body, "\n") {
			if f := strings.Fields(line); len(f) > 0 && f[0] == "threshold" {
				thresholdLine = strings.Join(f, " ")
			}
		}
		if thresholdLine != "threshold 0.3" {
			t.Errorf("the threshold row must read exactly %q (strconv 'g', never the long form), got %q", "threshold 0.3", thresholdLine)
		}
		if strings.Contains(out, "0.30000000000000004") {
			t.Errorf("threshold leaked its long binary form into:\n%s", out)
		}

		// Overrides sorted, and every dropped name shown with its reason.
		bash := strings.Index(body, "bash")
		read := strings.Index(body, "tools:read")
		if bash < 0 || read < 0 || bash > read {
			t.Errorf("overrides must be printed in sorted key order (bash before tools:read), got %q", body)
		}
		for _, dropped := range a.Recommendation.OverridesDropped {
			if !strings.Contains(body, dropped) {
				t.Errorf("every dropped override must be named with its reason, missing %q in %q", dropped, body)
			}
		}
	})

	t.Run("warnings are passed through verbatim, one per line", func(t *testing.T) {
		body := assessSection(t, out, "WARNINGS")
		if got := strings.Split(strings.TrimRight(body, "\n"), "\n"); len(got) != len(a.Warnings) {
			t.Fatalf("WARNINGS must print one line per warning (%d), got %d:\n%s", len(a.Warnings), len(got), body)
		}
		for i, want := range a.Warnings {
			if !strings.Contains(body, want) {
				t.Errorf("warning %d must appear verbatim (never re-flowed):\n%s\nin\n%s", i, want, body)
			}
		}
	})

	t.Run("next mode says the suggestion, or says there is none", func(t *testing.T) {
		if body := assessSection(t, out, "NEXT MODE"); !strings.Contains(body, a.SuggestedMode) {
			t.Errorf("NEXT MODE must print %q, got %q", a.SuggestedMode, body)
		}

		a := assessFullReportFixture()
		a.SuggestedMode = ""
		var buf bytes.Buffer
		if err := renderAssessReport(&buf, a); err != nil {
			t.Fatalf("renderAssessReport() error = %v", err)
		}
		if body := assessSection(t, buf.String(), "NEXT MODE"); !strings.Contains(body, "no mode change suggested") {
			t.Errorf(`an empty SuggestedMode must be said out loud as "no mode change suggested", got %q`, body)
		}
	})

	t.Run("a possible fit is not reported as a refusal", func(t *testing.T) {
		a := assessFullReportFixture()
		a.FitPossible = true
		a.FitReason = ""
		var buf bytes.Buffer
		if err := renderAssessReport(&buf, a); err != nil {
			t.Fatalf("renderAssessReport() error = %v", err)
		}
		if body := assessSection(t, buf.String(), "VERDICTS"); strings.Contains(body, "not possible") {
			t.Errorf("VERDICTS must only report a fit refusal when fitting was impossible, got %q", body)
		}
	})

	// The tabwriter must have been flushed: a report whose last block went
	// unflushed reaches the terminal as a column of raw tabs.
	t.Run("no literal tab survives into the output", func(t *testing.T) {
		if strings.Contains(out, "\t") {
			t.Errorf("report contains a literal tab (unflushed tabwriter):\n%q", out)
		}
	})
}

// TestRenderAssessReportNoShadowLog: an absent shadow log is the normal state of
// a fresh install, not an error — the report says so, gives the next command,
// and prints NO table and NO verdict, because a table of zeros reads like a
// measurement of nothing.
func TestRenderAssessReportNoShadowLog(t *testing.T) {
	a := compaction.Assessment{
		ShadowPath:  "/home/u/.config/late/compaction-shadow.jsonl",
		LogPresent:  false,
		CurrentMode: "shadow",
	}
	var buf bytes.Buffer
	err := renderAssessReport(&buf, a)
	if err != nil {
		t.Fatalf("renderAssessReport() error = %v; an absent shadow log is not an error", err)
	}
	out := buf.String()

	if !strings.Contains(out, a.ShadowPath) {
		t.Errorf("the report must still name the log it looked for (%s), got:\n%s", a.ShadowPath, out)
	}
	if !strings.Contains(out, "no shadow log") || !strings.Contains(out, "fresh install") {
		t.Errorf("the report must say there is no shadow log yet and that this is normal for a fresh install, got:\n%s", out)
	}

	// The actionable line: what to set, what to run, where to come back.
	var nextStep string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "next step:") {
			nextStep = line
		}
	}
	if nextStep == "" {
		t.Fatalf("the report must give an actionable next step on a line starting \"next step:\", got:\n%s", out)
	}
	for _, want := range []string{`compaction-mode: "shadow"`, "run a session", "-compaction-assess"} {
		if !strings.Contains(nextStep, want) {
			t.Errorf("next step must contain %q, got %q", want, nextStep)
		}
	}

	// WHAT WAS READ is the ONLY section: no candidate table, no verdicts, no
	// recommendation, and nothing else the Assessment does not carry.
	for _, heading := range assessReportHeadings[1:] {
		if strings.Contains(out, heading+"\n") {
			t.Errorf("with no shadow log the %q section must not be printed, got:\n%s", heading, out)
		}
	}
	if strings.Contains(out, "\t") {
		t.Errorf("report contains a literal tab:\n%q", out)
	}
}

// --- honest ratios: no percentage without a denominator ---------------------
//
// assessHealthyReportGolden is the COMPLETE human report for
// assessFullReportFixture(), every byte of it including the tabwriter's padding,
// captured from a healthy assessment: 128 measured samples, five candidate rows
// that each replayed decisions, an outcome ledger that filled. It is the pin that
// the n/a work cannot perturb a report whose numbers are real — the fix adds a
// branch for a zero denominator, so a healthy report must come out of it
// unchanged, down to the last space.
var assessHealthyReportGolden = []string{
	"WHAT WAS READ",
	"shadow log: /home/u/.config/late/compaction-shadow.jsonl",
	"",
	"POPULATION",
	"admit decisions (scored samples)          128",
	"distinct segments behind those decisions  41",
	"expand outcomes (distinct item ids)       5",
	"hit outcomes (distinct item ids)          3",
	"used outcomes (expands + hits)            8",
	"malformed lines (would not decode)        1",
	"",
	"SCORER HEALTH",
	"score spread: 128 samples, min 0.02, max 0.91, mean 0.44",
	"flat-half   the scorer returned ~0.5 for everything: the gateway is answering with a constant (--mode static), so the candidate table measures nothing and no threshold read from it is a measurement — fix the wiring first",
	"clamped     clear: no score is pinned to the 0.05/0.95 no-logprobs clamp, so the scores came from real logprobs",
	"degenerate  max-min is under 0.01 across the samples: the scorer returns one number, so no threshold can separate essential from noise and the candidate table cannot be used to pick one (Step 3.3)",
	"",
	"CANDIDATES",
	"threshold  kept  relocated  share saved  still missed  in band",
	"0.10       40    88         68.8%        0             no",
	"0.20       60    68         53.1%        0             no",
	"0.35       90    38         29.7%        1             yes",
	"0.50       100   28         21.9%        1             yes",
	"0.65       120   8          6.2%         0             no",
	"share saved = relocated / (kept + relocated); in band = that share sits inside the band documented for the resolved backend.",
	"still missed counts segments a threshold would have removed that an expand later asked back; the false-negative RATE is not carried by an assessment — late -replay-shadow prints it.",
	"",
	"VERDICTS",
	"sufficiency      blocked",
	"calibratability  thin",
	"fit              not possible: not enough used samples: 8 used, 10 needed (Step 4.4)",
	"",
	"RECOMMENDATION",
	"threshold            0.3",
	"source               relocated-share",
	"rationale            0.3 is the highest candidate whose relocated share stays inside the 20-35% band documented for a local jev-gateway row (Step 3.4)",
	"override bash        0.3",
	"override tools:read  0.55",
	"dropped              tool:bash=0 (a fitted 0 means \"never elide\"; config reads 0 as unset and rejects it in compaction-thresholds)",
	"",
	"NEXT MODE",
	"shadow",
	"a suggestion only — an assessment never writes; -compaction-setup-apply is what commits a mode.",
	"",
	"WARNINGS",
	"score spread is flat at 0.5 — the gateway is running --mode static, which answers with a constant: this is a wiring check only and says nothing about relevance (Step 3.3)",
	"in shadow mode `still missed` and `false-negative rate` are always 0 because NOTHING was relocated — 0.0% is not evidence that a high threshold like 0.65 is lossless (Step 3.4)",
	"",
}

// assessReportText renders a report or fails the test.
func assessReportText(t *testing.T, a compaction.Assessment) string {
	t.Helper()
	var buf bytes.Buffer
	if err := renderAssessReport(&buf, a); err != nil {
		t.Fatalf("renderAssessReport() error = %v", err)
	}
	return buf.String()
}

// numericPercents lists every "N%" reading in s — each one a number a reader can
// take for a measurement. compaction.FormatShare's not-measured branch carries no
// '%' sign at all, so a ratio surface that admitted it measured nothing yields
// nothing here.
func numericPercents(s string) []string {
	var out []string
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			continue
		}
		j := i - 1
		for j >= 0 && (s[j] >= '0' && s[j] <= '9' || s[j] == '.') {
			j--
		}
		if j+1 < i {
			out = append(out, s[j+1:i+1])
		}
	}
	return out
}

// TestRenderAssessReportHealthyBytesUnchanged is the byte-identical rule: the
// n/a work is a branch on a zero denominator, so a healthy log must come out of
// it unchanged. The second half states the same claim in the shape that survives
// an intentional layout change: nothing in a measured report is n/a.
func TestRenderAssessReportHealthyBytesUnchanged(t *testing.T) {
	got := assessReportText(t, assessFullReportFixture())
	if want := strings.Join(assessHealthyReportGolden, "\n"); got != want {
		t.Errorf("the healthy report changed byte-for-byte:\n got %q\nwant %q", got, want)
	}
	if strings.Contains(got, compaction.RateNotApplicable) {
		t.Errorf("a healthy report printed %q — the not-measured path fired on measured data:\n%s",
			compaction.RateNotApplicable, got)
	}
}

// TestRenderAssessReportFittedPopulationIsAdditiveOnly: the fitted-population
// disclosure is the ONE thing a healthy report gains, and it gains it as exactly
// one line beside the recommendation — every other byte stays where it was.
func TestRenderAssessReportFittedPopulationIsAdditiveOnly(t *testing.T) {
	a := assessFullReportFixture()
	a.Population = compaction.FitPopulation{
		Adjudicated: 110646, Fitted: 3906, Skipped: 80000, Injected: 1000, Other: 25740,
		Share: 3906.0 / 110646.0,
	}
	got := assessReportText(t, a)

	var fitted, kept []string
	for _, line := range strings.Split(got, "\n") {
		if strings.HasPrefix(line, "fitted on") {
			fitted = append(fitted, line)
			continue
		}
		kept = append(kept, line)
	}
	if len(fitted) != 1 {
		t.Fatalf("the report must state its fitted population on exactly one line, got %d:\n%s", len(fitted), got)
	}
	if rest := strings.Join(kept, "\n"); rest != strings.Join(assessHealthyReportGolden, "\n") {
		t.Errorf("the fitted-population line is not additive — every other byte must be untouched:\n got %q\nwant %q", rest, assessHealthyReportGolden)
	}
	for _, want := range []string{
		"3906 admit decisions of 110646 adjudicated records (3.5%)",
		"80000 below-floor `skipped`",
		"fit a threshold to the admission floor",
	} {
		if !strings.Contains(fitted[0], want) {
			t.Errorf("the fitted-population line must say %q, got:\n%s", want, fitted[0])
		}
	}
}

// writeAssessRatioLog writes entries as the shadow log JSONL and returns the path.
func writeAssessRatioLog(t *testing.T, entries ...compaction.ShadowEntry) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "compaction-shadow.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
	enc := json.NewEncoder(f)
	for _, e := range entries {
		if err := enc.Encode(e); err != nil {
			f.Close()
			t.Fatalf("encode shadow entry: %v", err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close %s: %v", path, err)
	}
	return path
}

// assessSkippedLine is one below-floor `skipped` retrieval decision: a scored
// record the read side never injected, so it is adjudicated but never a
// relocation prospect.
func assessSkippedLine(i int) compaction.ShadowEntry {
	return compaction.ShadowEntry{
		SegmentID: fmt.Sprintf("r:s%02d", i), Source: "tool:bash",
		Score: 0.05, Tokens: 900, Type: compaction.EntryTypeDecision,
		Kind: compaction.DecisionKindRetrieve, Action: compaction.RetrieveActionSkipped,
	}
}

// TestAssessReportAllSkippedLogYieldsNAAndRecommendsNothing is both defects on
// the corpus they were found on, end to end: a log of nothing but `skipped`
// retrieval decisions. Nothing in it was ever relocatable, so every ratio is
// 0/0, the fit has no population, and no threshold may be recommended from it.
func TestAssessReportAllSkippedLogYieldsNAAndRecommendsNothing(t *testing.T) {
	const skippedRecords = 60
	entries := make([]compaction.ShadowEntry, 0, skippedRecords)
	for i := 0; i < skippedRecords; i++ {
		entries = append(entries, assessSkippedLine(i))
	}
	path := writeAssessRatioLog(t, entries...)

	a, err := compaction.Assess(path, "gateway", "shadow", []float64{0.10, 0.35, 0.65}, -1, 0)
	if err != nil {
		t.Fatalf("Assess() error = %v", err)
	}
	if a.Sufficiency != compaction.VerdictEmpty || a.Decisions != 0 || a.FitPossible {
		t.Errorf("an all-skipped log must be empty for the fitter, got sufficiency %q decisions %d fit %v",
			a.Sufficiency, a.Decisions, a.FitPossible)
	}
	// The population is stated, and `skipped` is outside the fit: adjudicated,
	// counted, and excluded.
	if a.Population.Adjudicated != skippedRecords || a.Population.Fitted != 0 || a.Population.Skipped != skippedRecords {
		t.Errorf("population = %+v, want %d adjudicated, 0 fitted, %d skipped excluded",
			a.Population, skippedRecords, skippedRecords)
	}
	// "Recommends nothing" in the operative sense: the documented nothing-to-judge
	// tier, whose rationale says no candidate had a single scored decision, with
	// no per-group overrides, and a sufficiency verdict the plan refuses to write
	// (planNothingScoredRefusal).
	if a.Recommendation.Source != "reference-default" || a.Recommendation.Overrides != nil {
		t.Errorf("nothing may be recommended from an all-skipped log, got %+v", a.Recommendation)
	}

	out := assessReportText(t, a)

	// (1) every candidate row: n/a in share saved AND in band, no number.
	rows := 0
	for _, line := range strings.Split(assessSection(t, out, "CANDIDATES"), "\n") {
		if !strings.HasPrefix(line, "0.") {
			continue
		}
		rows++
		if !strings.Contains(line, compaction.NARreasonNothingReplayed) {
			t.Errorf("candidate row %q must print %q", line, compaction.NARreasonNothingReplayed)
		}
		if n := strings.Count(line, compaction.RateNotApplicable); n != 2 {
			t.Errorf("candidate row %q must be n/a in share saved and in band, found %d", line, n)
		}
		if got := numericPercents(line); len(got) != 0 {
			t.Errorf("candidate row %q prints a numeric percentage %v for a 0/0 share", line, got)
		}
	}
	if rows != 3 {
		t.Fatalf("expected the 3 replayed thresholds as rows, found %d in:\n%s", rows, out)
	}

	// (2) the score spread over zero samples, and (3) the fitted population: both
	// n/a rather than the zeros their accumulators start at.
	if health := assessSection(t, out, "SCORER HEALTH"); !strings.Contains(health, "mean "+compaction.RateNotApplicable) || strings.Contains(health, "mean 0.00") {
		t.Errorf("the spread mean over 0 samples must be n/a, got:\n%s", health)
	}
	popLine := ""
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "fitted on") {
			popLine = line
		}
	}
	if popLine == "" || !strings.Contains(popLine, compaction.NARreasonNothingFitted) {
		t.Errorf("the fitted population must report n/a (0 admit decisions to fit on), got %q", popLine)
	}
	if got := numericPercents(popLine); len(got) != 0 {
		t.Errorf("the fitted-population line prints %v for a fit with no population:\n%s", got, popLine)
	}

	// (4) Across the whole report, the only numeric percentage left is the one the
	// shadow-mode warning QUOTES to explain why it is not evidence — no ratio line
	// prints a number anywhere.
	before, warnBody, found := strings.Cut(out, "\nWARNINGS\n")
	if !found {
		t.Fatalf("the report must have a WARNINGS section:\n%s", out)
	}
	if got := numericPercents(before); len(got) != 0 {
		t.Errorf("a ratio printed %v where nothing was measured:\n%s", got, out)
	}
	if !strings.Contains(warnBody, "0.0% is not evidence") {
		t.Errorf("WARNINGS must still quote the shadow-mode 0.0%% trap it explains, got:\n%s", warnBody)
	}
}

// --- the machine-readable -compaction-assess report -------------------------

// assessJSONTopLevelKeys is the document contract in declaration order. A CI
// consumer reads this envelope for months after the release that shipped it, so
// a key added here without being named there — or one renamed out of existence —
// fails this test instead of a nightly job.
var assessJSONTopLevelKeys = []string{"schema_version", "assessment", "plan", "target", "apply"}

// assessJSONEnvFixture is a plain host assembled by hand. buildAssessJSON must
// NOT call configenv.Detect (that probes the filesystem), so the test hands it
// what Detect would have returned: a writable user layer that persists, and a
// writable workspace.
func assessJSONEnvFixture() configenv.Environment {
	return configenv.Environment{
		ConfigDir:     "/home/u/.config/late",
		LoadedPath:    "/home/u/.config/late/config.json",
		Durability:    configenv.DurableHome,
		Writable:      true,
		Workspace:     "/repo",
		ProjectPath:   "/repo/.late/podman-config.json",
		ProjectExists: true,
		Layers: []configenv.LayerInfo{
			{Layer: configenv.LayerUser, Path: "/home/u/.config/late/config.json", Exists: true, Writable: true, InForce: true},
			{Layer: configenv.LayerProject, Path: "/repo/.late/podman-config.json", Exists: true, Writable: true},
		},
	}
}

// assessJSONEnv returns a fresh fixture with one thing adjusted. It rebuilds
// from assessJSONEnvFixture() rather than copying an Environment, because
// Environment.Layers is a SLICE: a copied struct shares the backing array, so a
// case that flipped one layer's Writable would silently flip every other case's
// too — and the failure would show up in an unrelated subtest.
func assessJSONEnv(mutate func(*configenv.Environment)) configenv.Environment {
	e := assessJSONEnvFixture()
	if mutate != nil {
		mutate(&e)
	}
	return e
}

// assessJSONPlanFixture is the row shape buildPlan emits, built through the same
// raw helpers so new_value is the bytes config.json would hold rather than a
// re-guess of them: a quoted string for the mode, a bare number for the
// threshold, an OBJECT for the per-group map, and a bare bool for a starter key.
func assessJSONPlanFixture() setupPlan {
	changes := []configChange{
		{
			Key: planKeyMode, Old: "shadow", New: "enabled", Action: configActionChange,
			NewRaw: planRawString("enabled"), Rationale: "sufficiency is ready and the score spread carries no scorer signature, so relocation can start (Step 3.3/3.4)",
		},
		{
			Key: planKeyThreshold, Old: "0.35", New: "0.42", Action: configActionChange,
			NewRaw: planRawFloat(0.42), Rationale: "0.42 is the highest candidate whose relocated share stays inside the band (Step 3.4)",
		},
		{
			Key: planKeyThresholds, Old: configValueUnset, New: "tool:bash=0.2, tool:read=0.35", Action: configActionSet,
			NewRaw: planRawFloatMap(map[string]float64{"tool:read": 0.35, "tool:bash": 0.2}), Rationale: "per-group thresholds [source: calibrated]",
		},
		{
			Key: "compaction-retrieval", Old: configValueUnset, New: "true", Action: configActionSet,
			NewRaw: planRawDisplay("true"),
		},
		// A row with no raw value at all (diff-shaped, nothing to write): its
		// new_value must be ABSENT rather than null or "".
		{Key: "compaction-gate-on", Old: "keep", New: configValueUnset, Action: configActionRemove},
	}
	return setupPlan{
		Changes:    changes,
		Advisories: []string{"flag -compaction-threshold was passed on the command line, so it overrides config.json for this run"},
		Summary:    planSummary(changes),
	}
}

// assessJSONRender renders one envelope and fails the test on any encode error.
func assessJSONRender(t *testing.T, e assessJSONEnvelope) string {
	t.Helper()
	var buf bytes.Buffer
	if err := renderAssessJSON(&buf, e); err != nil {
		t.Fatalf("renderAssessJSON() error = %v", err)
	}
	return buf.String()
}

// assessJSONTop decodes the top-level object, keeping every value raw so a
// subtest can look at the bytes a consumer would look at.
func assessJSONTop(t *testing.T, out string) map[string]json.RawMessage {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &top); err != nil {
		t.Fatalf("the report is not valid JSON: %v\n%s", err, out)
	}
	return top
}

// assessJSONObj decodes one raw value as an object.
func assessJSONObj(t *testing.T, raw json.RawMessage, what string) map[string]json.RawMessage {
	t.Helper()
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("%s is not a JSON object: %v\n%s", what, err, raw)
	}
	return obj
}

// TestBuildAssessJSONEnvelopeShape pins the machine-readable contract: the exact
// top-level key set in declaration order, schema_version 1, `plan.changes` an
// array even for an empty plan, new_value carrying REAL JSON (an object stays an
// object, a bool stays a bool), the target's per-destination durability, the
// shared masking discipline on Old/New, and the WouldWrite/Refused invariant
// across every shape a plan can have.
func TestBuildAssessJSONEnvelopeShape(t *testing.T) {
	a := assessFullReportFixture()
	env := assessJSONEnvFixture()
	const dest = "/home/u/.config/late/config.json"

	out := assessJSONRender(t, buildAssessJSON(a, assessJSONPlanFixture(), env, "user", dest, false))
	top := assessJSONTop(t, out)

	t.Run("the top-level keys are exactly the contract, in declaration order", func(t *testing.T) {
		for _, want := range assessJSONTopLevelKeys {
			if _, ok := top[want]; !ok {
				t.Errorf("missing top-level key %q in:\n%s", want, out)
			}
		}
		for got := range top {
			known := false
			for _, want := range assessJSONTopLevelKeys {
				if got == want {
					known = true
					break
				}
			}
			if !known {
				t.Errorf("unexpected top-level key %q: adding a field is a schema change, and renaming one breaks every consumer pinned to it", got)
			}
		}
		if len(top) != len(assessJSONTopLevelKeys) {
			t.Errorf("got %d top-level keys, want %d: %v", len(top), len(assessJSONTopLevelKeys), out)
		}
		// Declaration order, because it is what makes two releases diffable.
		prev := -1
		for _, want := range assessJSONTopLevelKeys {
			idx := strings.Index(out, "\n  \""+want+"\": ")
			if idx < 0 {
				t.Errorf("top-level key %q is not rendered at the top-level indent in:\n%s", want, out)
				continue
			}
			if idx <= prev {
				t.Errorf("top-level key %q is out of declaration order (index %d, previous %d)", want, idx, prev)
			}
			prev = idx
		}
	})

	t.Run("schema_version is 1", func(t *testing.T) {
		var v int
		if err := json.Unmarshal(top["schema_version"], &v); err != nil {
			t.Fatalf("schema_version is not a JSON number: %v (%s)", err, top["schema_version"])
		}
		if v != 1 {
			t.Errorf("schema_version = %d, want 1: CI pins this number and must not move without a release", v)
		}
		if v != assessJSONSchemaVersion {
			t.Errorf("schema_version %d disagrees with assessJSONSchemaVersion %d", v, assessJSONSchemaVersion)
		}
	})

	t.Run("plan.changes is always an array, never null", func(t *testing.T) {
		// An empty plan is the common nightly answer, and `null` there is the
		// one thing a consumer script must not have to nil-check.
		raw := assessJSONObj(t, assessJSONTop(t, assessJSONRender(t, buildAssessJSON(a, setupPlan{}, env, "user", dest, false)))["plan"], "plan")["changes"]
		if string(raw) != "[]" {
			t.Errorf("an empty plan must render plan.changes as [], got %s", raw)
		}
		// And an envelope assembled by hand, not by buildAssessJSON, gets the
		// same guarantee from the encode boundary.
		raw = assessJSONObj(t, assessJSONTop(t, assessJSONRender(t, assessJSONEnvelope{}))["plan"], "plan")["changes"]
		if string(raw) != "[]" {
			t.Errorf("renderAssessJSON must normalise a nil Changes to [], got %s", raw)
		}
	})

	t.Run("new_value is real JSON, not a rendering of it", func(t *testing.T) {
		var rows []map[string]json.RawMessage
		if err := json.Unmarshal(assessJSONObj(t, top["plan"], "plan")["changes"], &rows); err != nil {
			t.Fatalf("plan.changes is not an array of objects: %v", err)
		}
		byKey := make(map[string]map[string]json.RawMessage, len(rows))
		for _, row := range rows {
			var key string
			if err := json.Unmarshal(row["key"], &key); err != nil {
				t.Fatalf("a change row has no string key: %v (%s)", err, row["key"])
			}
			byKey[key] = row
		}

		kindOf := func(t *testing.T, key string) (any, json.RawMessage) {
			t.Helper()
			row, ok := byKey[key]
			if !ok {
				t.Fatalf("no change row for %q in the fixture", key)
			}
			var v any
			if err := json.Unmarshal(row["new_value"], &v); err != nil {
				t.Fatalf("%s new_value is not valid JSON: %v (%s)", key, err, row["new_value"])
			}
			return v, row["new_value"]
		}

		if v, raw := kindOf(t, planKeyThresholds); v == nil || reflect.TypeOf(v).Kind() != reflect.Map {
			t.Errorf("%s new_value must unmarshal as a JSON OBJECT, got %T (%s)", planKeyThresholds, v, raw)
		} else if obj, ok := v.(map[string]any); !ok || obj["tool:bash"] != 0.2 {
			t.Errorf("%s new_value lost its keys: %s", planKeyThresholds, raw)
		}
		if v, raw := kindOf(t, planKeyMode); v == nil || reflect.TypeOf(v).Kind() != reflect.String {
			t.Errorf("%s new_value must unmarshal as a JSON STRING, got %T (%s)", planKeyMode, v, raw)
		}
		if v, raw := kindOf(t, planKeyThreshold); v == nil || reflect.TypeOf(v).Kind() != reflect.Float64 {
			t.Errorf("%s new_value must unmarshal as a JSON number, got %T (%s)", planKeyThreshold, v, raw)
		}
		if v, raw := kindOf(t, "compaction-retrieval"); v != true {
			t.Errorf("a bool plan value must stay a bool true in new_value, got %#v (%s)", v, raw)
		}
		// A row with no raw value omits new_value entirely.
		if row, ok := byKey["compaction-gate-on"]; !ok {
			t.Fatalf(`the "remove" row is missing from the fixture`)
		} else if _, present := row["new_value"]; present {
			t.Errorf("a row with no NewRaw must omit new_value, not send null: %s", row["new_value"])
		}
	})

	t.Run("old and new are the masked display cells", func(t *testing.T) {
		var rows []assessJSONPlanChange
		if err := json.Unmarshal(assessJSONObj(t, top["plan"], "plan")["changes"], &rows); err != nil {
			t.Fatalf("plan.changes does not decode into the row type: %v", err)
		}
		// Identity for the planner's own vocabulary: the JSON report and the
		// text table must not show two different values for one row.
		want := map[string][2]string{
			planKeyMode:          {"shadow", "enabled"},
			planKeyThreshold:     {"0.35", "0.42"},
			planKeyThresholds:    {configValueUnset, "tool:bash=0.2, tool:read=0.35"},
			"compaction-gate-on": {"keep", "-"},
		}
		for _, row := range rows {
			w, ok := want[row.Key]
			if !ok {
				continue
			}
			if row.Old != w[0] || row.New != w[1] {
				t.Errorf("%s: masking must leave the display cell alone, got %q -> %q, want %q -> %q", row.Key, row.Old, row.New, w[0], w[1])
			}
		}

		// And it fails closed: a row about a credential-shaped key carries the
		// same redaction `config show` and `config diff` print, and no raw
		// value either — the JSON bytes under such a name WOULD be the secret.
		const oldSecret = "sk-live-abcdefghijklmnop"
		const newSecret = "sk-live-zyxwvutsrqponmlk"
		masked := buildAssessJSON(a, setupPlan{Changes: []configChange{{
			Key: "openai-api-key", Old: oldSecret, New: newSecret,
			Action: configActionChange, NewRaw: planRawString(newSecret),
		}}}, env, "user", dest, false)
		maskedOut := assessJSONRender(t, masked)
		for _, secret := range []string{oldSecret, newSecret} {
			if strings.Contains(maskedOut, secret) {
				t.Errorf("a credential in a plan row must never reach the JSON report (%q leaked):\n%s", secret, maskedOut)
			}
		}
		if !strings.Contains(maskedOut, "…") {
			t.Errorf("a masked credential must say it was masked (the same … the text surfaces print), got:\n%s", maskedOut)
		}
		var maskedRows []map[string]json.RawMessage
		if err := json.Unmarshal(assessJSONObj(t, assessJSONTop(t, maskedOut)["plan"], "plan")["changes"], &maskedRows); err != nil {
			t.Fatalf("the masked report's plan.changes does not decode: %v", err)
		}
		if len(maskedRows) != 1 {
			t.Fatalf("want the one masked row, got %d", len(maskedRows))
		}
		if _, present := maskedRows[0]["new_value"]; present {
			t.Errorf("a credential-shaped key must carry no raw new_value, got %s", maskedRows[0]["new_value"])
		}
	})

	t.Run("no credential-shaped key is ever emitted", func(t *testing.T) {
		// new_value is raw JSON and is deliberately NOT masked, so it may only
		// ever carry keys the planner itself proposed — and none of those is a
		// credential. That is checked here against real plans rather than
		// against this document's own schema names: `key` is a field name,
		// `openai_api_key` is what a leak looks like.
		assertNoCredentialConfigKey(t, assessJSONPlanFixture())

		// Including every key a real buildPlan proposes, not just this
		// fixture's four rows: the whole Step 4.1 starter set plus the two
		// knobs the assessment argues for.
		assertNoCredentialConfigKey(t, buildPlan(&appconfig.Config{}, map[string]json.RawMessage{}, compaction.Assessment{
			SuggestedMode: appconfig.CompactionModeEnabled,
			Recommendation: compaction.Recommendation{
				Threshold: 0.42, Source: "calibrated",
				Overrides: map[string]float64{"tool:bash": 0.2},
			},
		}, resolvedCompactionKnobs{mode: appconfig.CompactionModeShadow, threshold: 0.35}))
	})

	t.Run("would_write and refused are never both true", func(t *testing.T) {
		refusal := "refusing to write compaction-threshold=0: config reads 0 as UNSET and valid thresholds are (0,1] (Step 5 rule 2), so no global threshold change is proposed"
		row := configChange{Key: planKeyMode, Old: "shadow", New: "enabled", Action: configActionChange, NewRaw: planRawString("enabled")}

		for _, shape := range []struct {
			name     string
			changes  int
			refusals int
		}{
			{"empty plan", 0, 0},
			{"changes only", 2, 0},
			{"refusals only", 0, 1},
			{"changes AND refusals", 2, 1},
		} {
			for _, requested := range []bool{false, true} {
				var p setupPlan
				for i := 0; i < shape.changes; i++ {
					p.Changes = append(p.Changes, row)
				}
				for i := 0; i < shape.refusals; i++ {
					p.Refusals = append(p.Refusals, refusal)
				}
				e := buildAssessJSON(a, p, env, "user", dest, requested)

				// THE INVARIANT: a plan that refused part of the recommendation
				// is a plan an apply refuses outright, so the two flags are
				// mutually exclusive by construction.
				if e.Apply.WouldWrite && e.Apply.Refused {
					t.Errorf("%s requested=%v: would_write and refused are both true", shape.name, requested)
				}
				if e.Apply.WouldWrite != (shape.changes > 0 && shape.refusals == 0) {
					t.Errorf("%s requested=%v: would_write = %v, want changes>0 && no refusals", shape.name, requested, e.Apply.WouldWrite)
				}
				if e.Apply.Refused != (shape.refusals > 0) {
					t.Errorf("%s requested=%v: refused = %v, want refusals>0", shape.name, requested, e.Apply.Refused)
				}
				if e.Apply.Requested != requested {
					t.Errorf("%s: requested = %v, want %v", shape.name, e.Apply.Requested, requested)
				}

				// The consumer reads the document, not the struct.
				applyObj := assessJSONObj(t, assessJSONTop(t, assessJSONRender(t, e))["apply"], "apply")
				if got := string(applyObj["would_write"]); got != fmt.Sprintf("%t", e.Apply.WouldWrite) {
					t.Errorf("%s: would_write rendered %s, struct says %t", shape.name, got, e.Apply.WouldWrite)
				}
				if got := string(applyObj["refused"]); got != fmt.Sprintf("%t", e.Apply.Refused) {
					t.Errorf("%s: refused rendered %s, struct says %t", shape.name, got, e.Apply.Refused)
				}
				if shape.refusals == 0 {
					if _, present := applyObj["refusals"]; present {
						t.Errorf("with nothing refused, apply.refusals must be omitted, got %s", applyObj["refusals"])
					}
					continue
				}
				var lines []string
				if err := json.Unmarshal(applyObj["refusals"], &lines); err != nil {
					t.Fatalf("apply.refusals is not an array of strings: %v (%s)", err, applyObj["refusals"])
				}
				if len(lines) != 1 || lines[0] != refusal {
					t.Errorf("apply.refusals must carry the planner's own lines verbatim, got %q", lines)
				}
			}
		}
	})

	t.Run("target names the file a write would touch and what it would keep", func(t *testing.T) {
		cases := []struct {
			name     string
			env      configenv.Environment
			layer    string
			dest     string
			wantDur  string
			wantWrit bool
		}{
			{"host user layer", assessJSONEnv(nil), "user", "/home/u/.config/late/config.json", "durable", true},
			{"host project layer", assessJSONEnv(nil), "project", "/repo/.late/podman-config.json", "durable", true},
			{"read-only mount", assessJSONEnv(func(e *configenv.Environment) {
				e.Durability = configenv.ReadOnlyMount
				e.Writable = false
				e.Layers[0].Writable = false
				e.Layers[1].Writable = false
			}), "user", "/home/u/.config/late/config.json", "read-only", false},
			// The case only a per-layer question gets right: in a throwaway run
			// the loaded path evaporates (writable, and lost on exit) while the
			// workspace file in the same run is perfectly durable.
			{"container-copy, project destination", assessJSONEnv(func(e *configenv.Environment) {
				e.Durability = configenv.EphemeralCopy
				e.InContainer = true
			}), "project", "/repo/.late/podman-config.json", "durable", true},
			{"container-copy, loaded destination", assessJSONEnv(func(e *configenv.Environment) {
				e.Durability = configenv.EphemeralCopy
				e.InContainer = true
			}), "user", "/root/.config/late/config.json", "container-copy", true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rendered := assessJSONRender(t, buildAssessJSON(a, assessJSONPlanFixture(), tc.env, tc.layer, tc.dest, false))
				targetRaw := assessJSONObj(t, assessJSONTop(t, rendered)["target"], "target")
				for _, key := range []string{"path", "layer", "durability", "writable"} {
					if _, ok := targetRaw[key]; !ok {
						t.Errorf("target must always carry %q (a false writable is an answer, not an absence): %s", key, rendered)
					}
				}
				var doc struct {
					Target assessJSONTarget `json:"target"`
				}
				if err := json.Unmarshal([]byte(rendered), &doc); err != nil {
					t.Fatalf("target does not decode: %v", err)
				}
				got := doc.Target
				if got.Path != tc.dest {
					t.Errorf("path = %q, want %q", got.Path, tc.dest)
				}
				if got.Layer != tc.layer {
					t.Errorf("layer = %q, want %q", got.Layer, tc.layer)
				}
				if got.Durability != tc.wantDur {
					t.Errorf("durability = %q, want %q", got.Durability, tc.wantDur)
				}
				if got.Writable != tc.wantWrit {
					t.Errorf("writable = %v, want %v", got.Writable, tc.wantWrit)
				}
			})
		}
	})
}

// assertNoCredentialConfigKey checks the precondition that lets this document
// emit raw, unmasked JSON at all: every key a plan proposes is a compaction
// knob, and no raw value hides a credential-shaped name anywhere inside it.
func assertNoCredentialConfigKey(t *testing.T, p setupPlan) {
	t.Helper()
	if len(p.Changes) == 0 {
		t.Fatal("an empty plan says nothing about the keys a plan can propose")
	}
	var walk func(node any, where string)
	walk = func(node any, where string) {
		switch n := node.(type) {
		case map[string]any:
			for name, child := range n {
				if configIsSecretName(name) {
					t.Errorf("%s carries credential-shaped key %q: new_value is unmasked, so only planner-owned keys may appear", where, name)
				}
				walk(child, where+"."+name)
			}
		case []any:
			for i, child := range n {
				walk(child, where+"["+strconv.Itoa(i)+"]")
			}
		}
	}
	for _, c := range p.Changes {
		if configIsSecretName(c.Key) {
			t.Errorf("the plan proposes credential-shaped config key %q, which this document must not publish raw", c.Key)
		}
		if len(c.NewRaw) == 0 {
			continue
		}
		var value any
		if err := json.Unmarshal(c.NewRaw, &value); err != nil {
			t.Fatalf("%s: new_value is not valid JSON: %v (%s)", c.Key, err, c.NewRaw)
		}
		walk(value, c.Key+" new_value")
	}
}

// TestRenderAssessJSONEncoding pins HOW the document is written rather than
// what it holds: no HTML escaping of the characters the threshold rules are
// spelled with, two-space indent, a trailing newline, and byte-identical output
// for identical input.
func TestRenderAssessJSONEncoding(t *testing.T) {
	env := assessJSONEnvFixture()
	const dest = "/home/u/.config/late/config.json"
	a := assessFullReportFixture()
	// The calibrator's overrides are the one MAP inside the document; several
	// keys make "encoding/json sorts map keys" an assertion rather than luck.
	a.Recommendation.Overrides = map[string]float64{
		"tool:bash": 0.2, "tools:read": 0.55, "zeta": 0.1, "alpha": 0.9, "mcp:late": 0.3,
	}

	// The awkward characters are the ones the rollout docs write thresholds
	// with — an escaped report would turn them into \u003c noise, in a document
	// a human also greps.
	plan := assessJSONPlanFixture()
	plan.Changes[0].Rationale = "keep <0.42 & >0.35 — the band is (0.25, 0.45)"
	plan.Advisories = []string{`the docs write "do not elide < 0.05" & call it the protected floor`}
	plan.Summary = "1 change(s): compaction-mode <beta> & tagged"

	first := assessJSONRender(t, buildAssessJSON(a, plan, env, "user", "/home/u/.config/late/config.json", false))

	t.Run("< > & are not html-escaped", func(t *testing.T) {
		// The last one is the tell: JSON still escapes the QUOTE, but the `<`
		// and `&` next to it stay themselves.
		for _, want := range []string{"keep <0.42 & >0.35", "& >0.35", "<beta>", "& tagged", `do not elide < 0.05\" & call it`} {
			if !strings.Contains(first, want) {
				t.Errorf("the document must carry %q literally, got:\n%s", want, first)
			}
		}
		for _, forbidden := range []string{`\u003c`, `\u003e`, `\u0026`} {
			if strings.Contains(first, forbidden) {
				t.Errorf("the document must not html-escape (%s found):\n%s", forbidden, first)
			}
		}
	})

	t.Run("two-space indent, one trailing newline", func(t *testing.T) {
		if !strings.HasPrefix(first, "{\n") {
			t.Errorf("the document must open with an object on its own line, got %q", first[:min(8, len(first))])
		}
		if !strings.Contains(first, "\n  \"schema_version\": 1,") {
			t.Errorf("top-level keys must be indented two spaces, got:\n%s", first)
		}
		if !strings.Contains(first, "\n    \"shadow_path\":") {
			t.Errorf("assessment fields must be indented four spaces, got:\n%s", first)
		}
		if !strings.HasSuffix(first, "\n") {
			t.Error("the document must end with a newline so it does not glue onto the next shell prompt")
		}
		if strings.HasSuffix(first, "\n\n") {
			t.Errorf("the document must end with exactly one newline, got %q", first[len(first)-4:])
		}
	})

	t.Run("the same envelope encodes to the same bytes every time", func(t *testing.T) {
		// A nightly job diffs artefacts: a re-ordered map or a per-run field
		// would show up as a change that never happened.
		for i := 0; i < 8; i++ {
			if got := assessJSONRender(t, buildAssessJSON(a, plan, env, "user", dest, false)); got != first {
				t.Fatalf("render %d differs from the first render:\n--- want ---\n%s\n--- got ---\n%s", i, first, got)
			}
		}
		// Same facts, fresh values — a fresh Environment, none of them the ones
		// `first` came from: still identical, because nothing outside the
		// arguments reaches the encoder.
		if got := assessJSONRender(t, buildAssessJSON(a, plan, assessJSONEnvFixture(), "user", dest, false)); got != first {
			t.Errorf("an envelope rebuilt from equal values must encode identically:\n--- want ---\n%s\n--- got ---\n%s", first, got)
		}
	})
}

// assessJSONApplyKeys is the `apply` block's contract, in declaration order:
// the four answers the plan and the flags give, plus the three facts about the
// write itself. `refusals` is the one key that may be ABSENT (omitempty), which
// is why it is not in this list — every other key is always rendered, because a
// consumer that has to distinguish "false" from "not reported" is a consumer
// with a nil check in every script.
var assessJSONApplyKeys = []string{"requested", "applied", "would_write", "refused", "path", "scope", "backup"}

// assessJSONApplyFacts is the `apply` block as a CI script reads it. `refusals`
// is deliberately NOT a field: it is the planner's list rather than a flag, it
// is omitempty so it cannot be compared, and the tests that care about it look
// at the raw key.
type assessJSONApplyFacts struct {
	Requested  bool   `json:"requested"`
	Applied    bool   `json:"applied"`
	WouldWrite bool   `json:"would_write"`
	Refused    bool   `json:"refused"`
	Path       string `json:"path"`
	Scope      string `json:"scope"`
	Backup     string `json:"backup"`
}

// assessJSONSoleDocument asserts that `out` is EXACTLY ONE JSON document with
// nothing around it, the way `jq` asserts it: decode a value, then require the
// stream to be finished. A banner or a trailing sentence fails the first decode;
// a second document — the failure a "print the document and nothing else" path
// can produce by forgetting one Fprintln — fails the second.
func assessJSONSoleDocument(t *testing.T, out string) map[string]json.RawMessage {
	t.Helper()
	if !json.Valid([]byte(out)) {
		t.Fatalf("stdout is not valid JSON:\n%s", out)
	}
	dec := json.NewDecoder(strings.NewReader(out))
	if err := dec.Decode(new(json.RawMessage)); err != nil {
		t.Fatalf("stdout does not decode as one JSON document: %v\n%s", err, out)
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		t.Errorf("stdout carries more than one JSON value (the second decode got %v, want EOF):\n%s", err, out)
	}
	top := assessJSONTop(t, out)
	if len(top) != len(assessJSONTopLevelKeys) {
		t.Errorf("the envelope has %d top-level keys, want exactly the %d documented ones (%v):\n%s",
			len(top), len(assessJSONTopLevelKeys), assessJSONTopLevelKeys, out)
	}
	for _, want := range assessJSONTopLevelKeys {
		if _, ok := top[want]; !ok {
			t.Errorf("missing top-level key %q", want)
		}
	}
	return top
}

// assessJSONReadApply decodes the `apply` block from a rendered document and
// checks the four invariants the type promises, so every test that looks at a
// run's answer checks them once here rather than re-listing them at each call.
func assessJSONReadApply(t *testing.T, top map[string]json.RawMessage) assessJSONApplyFacts {
	t.Helper()
	obj := assessJSONObj(t, top["apply"], "apply")
	for _, want := range assessJSONApplyKeys {
		if _, ok := obj[want]; !ok {
			t.Errorf("apply.%s is missing; the key is always rendered: %s", want, top["apply"])
		}
	}
	var facts assessJSONApplyFacts
	if err := json.Unmarshal(top["apply"], &facts); err != nil {
		t.Fatalf("the apply block is not what the schema says: %v\n%s", err, top["apply"])
	}
	// THE INVARIANTS. Each is a state of the world that cannot happen, and each
	// is a different lie to a CI job: a write nobody asked for, a write that
	// both landed and did not, and a run that both reached the disk and stopped.
	if facts.Applied && !facts.Requested {
		t.Errorf("applied=true with requested=false: the document reports a write nobody asked for")
	}
	if facts.Applied && facts.Refused {
		t.Errorf("applied=true and refused=true: one run cannot both write and refuse (%s)", top["apply"])
	}
	if facts.WouldWrite && facts.Refused {
		t.Errorf("would_write=true and refused=true: the run cannot both reach the disk and stop (%s)", top["apply"])
	}
	if facts.Refused && facts.Applied {
		t.Errorf("a refused apply must report applied=false (%s)", top["apply"])
	}
	return facts
}

// TestAssessJSONApplyBlock pins the write-shaped half of the document: the key
// set and order, the three outcomes an apply can end in, what withApplyResult
// does to each flag, the scope wording for both layers, and the two things this
// document must NOT grow — a second copy of the shadow-log numbers, and a schema
// version that moved.
func TestAssessJSONApplyBlock(t *testing.T) {
	a := assessFullReportFixture()
	env := assessJSONEnvFixture()
	const dest = "/home/u/.config/late/config.json"
	plan := assessJSONPlanFixture()

	// The three outcomes, in the order a run can reach them. `refused` here is
	// the destination refusing a plan that had rows — the case that makes
	// would_write have to be cleared, and the one a read-only container hits.
	outcomes := []struct {
		name string
		// run completes the envelope the way runCompactionSetupApply does.
		run       func(assessJSONEnvelope) assessJSONEnvelope
		wantFacts assessJSONApplyFacts
	}{
		{
			name: "wrote the plan (a file existed, so it was backed up)",
			run: func(e assessJSONEnvelope) assessJSONEnvelope {
				return e.withApplyResult(dest, dest+".bak", nil)
			},
			wantFacts: assessJSONApplyFacts{
				Requested: true, Applied: true, WouldWrite: true, Refused: false,
				Path: dest, Scope: assessJSONScope("user"), Backup: dest + ".bak",
			},
		},
		{
			name: "wrote a fresh install (nothing to back up)",
			run: func(e assessJSONEnvelope) assessJSONEnvelope {
				return e.withApplyResult(dest, "", nil)
			},
			wantFacts: assessJSONApplyFacts{
				Requested: true, Applied: true, WouldWrite: true, Refused: false,
				Path: dest, Scope: assessJSONScope("user"), Backup: "",
			},
		},
		{
			name: "refused by the destination",
			run: func(e assessJSONEnvelope) assessJSONEnvelope {
				return e.withApplyResult("", "", errors.New("refusing to write the compaction setup plan to the user layer: it is not writable here (read-only)"))
			},
			wantFacts: assessJSONApplyFacts{
				Requested: true, Applied: false, WouldWrite: false, Refused: true,
				Path: dest, Scope: assessJSONScope("user"), Backup: "",
			},
		},
	}

	for _, oc := range outcomes {
		t.Run(oc.name, func(t *testing.T) {
			out := assessJSONRender(t, oc.run(buildAssessJSON(a, plan, env, "user", dest, true)))
			top := assessJSONSoleDocument(t, out)
			facts := assessJSONReadApply(t, top)

			if facts != oc.wantFacts {
				t.Errorf("the apply block says %+v, want %+v:\n%s", facts, oc.wantFacts, out)
			}
			// The refusal sentence stays on stderr: `refusals` is the PLANNER's
			// list, and a write-boundary refusal is not a planner row — so for
			// this fixture (a plan with rows and no planner refusals) the key is
			// absent in every outcome, including the refused one.
			if raw := assessJSONObj(t, top["apply"], "apply"); raw["refusals"] != nil {
				t.Errorf("refusals must carry only the planner's own rows, got %s", raw["refusals"])
			}
			// apply.path is target.path: both come off the one destination the
			// run resolved, so the block can name its file without a second
			// answer for one fact.
			target := assessJSONObj(t, top["target"], "target")
			var targetPath string
			if err := json.Unmarshal(target["path"], &targetPath); err != nil {
				t.Fatalf("target.path is not a string: %v", err)
			}
			if facts.Path != targetPath {
				t.Errorf("apply.path %q disagrees with target.path %q", facts.Path, targetPath)
			}
		})
	}

	t.Run("the apply block is exactly the documented keys, in declaration order", func(t *testing.T) {
		out := assessJSONRender(t, buildAssessJSON(a, plan, env, "user", dest, true).withApplyResult(dest, dest+".bak", nil))
		obj := assessJSONObj(t, assessJSONTop(t, out)["apply"], "apply")
		for _, want := range assessJSONApplyKeys {
			if _, ok := obj[want]; !ok {
				t.Errorf("missing apply key %q in:\n%s", want, out)
			}
		}
		for got := range obj {
			if got == "refusals" {
				continue // omitempty: absent for a plan with nothing to report
			}
			known := false
			for _, want := range assessJSONApplyKeys {
				if got == want {
					known = true
					break
				}
			}
			if !known {
				t.Errorf("unexpected apply key %q: adding a field is fine, renaming one breaks every consumer pinned to it", got)
			}
		}
		prev := -1
		// Search inside the block's own bytes: `target` renders the same key
		// names (`path`) a few lines earlier in the document, and a whole-
		// document scan would find that one instead.
		applyRaw := string(assessJSONTop(t, out)["apply"])
		for _, want := range assessJSONApplyKeys {
			idx := strings.Index(applyRaw, "\""+want+"\": ")
			if idx < 0 {
				t.Errorf("apply key %q is not rendered in:\n%s", want, applyRaw)
				continue
			}
			if idx <= prev {
				t.Errorf("apply key %q is out of declaration order (index %d, previous %d)", want, idx, prev)
			}
			prev = idx
		}
	})

	t.Run("scope names the reach of the layer in the package's own words", func(t *testing.T) {
		// The user layer is every project on this machine, and the phrase is
		// `late config where`'s, reused rather than re-spelled — one scope
		// sentence per layer, everywhere.
		if got, want := assessJSONScope(string(configenv.LayerUser)), configScopeLine; got != want {
			t.Errorf("user scope = %q, want the shared config scope line %q", got, want)
		}
		if !strings.Contains(assessJSONScope(string(configenv.LayerUser)), "every project on this machine") {
			t.Errorf("the user scope must say the write reaches every project: %q", assessJSONScope(string(configenv.LayerUser)))
		}
		project := assessJSONScope(string(configenv.LayerProject))
		if !strings.HasPrefix(project, string(configenv.LayerProject)+" — ") {
			t.Errorf("the project scope must open with the layer word, like the user one: %q", project)
		}
		if !strings.Contains(project, "workspace") {
			t.Errorf("the project scope must say the write reaches this workspace: %q", project)
		}
		if project == assessJSONScope(string(configenv.LayerUser)) {
			t.Error("the two layers cannot have the same scope: a project write does not reach the host")
		}
		// A project-layer run carries it into the document too.
		out := assessJSONRender(t, buildAssessJSON(a, plan, env, string(configenv.LayerProject), "/repo/.late/podman-config.json", true))
		facts := assessJSONReadApply(t, assessJSONTop(t, out))
		if facts.Scope != project {
			t.Errorf("a project run's scope = %q, want %q", facts.Scope, project)
		}
	})

	t.Run("there is no shadow block, and the assessment carries every number", func(t *testing.T) {
		// THE ONE-LINE WHY, in code: `assessment` IS compaction.Assessment
		// reused verbatim, so a top-level `shadow` block would restate numbers
		// that already have one home in this document — two answers for one
		// fact, and the drift this package keeps eliminating. docs/jev-compaction
		// .md says the same next to the key list; if either changes, so does the
		// other.
		out := assessJSONRender(t, buildAssessJSON(a, plan, env, "user", dest, true))
		top := assessJSONTop(t, out)
		for _, forbidden := range []string{"shadow", "shadow_log", "log", "population"} {
			if _, ok := top[forbidden]; ok {
				t.Errorf("top-level key %q duplicates what `assessment` already carries (see the envelope's doc comment):\n%s", forbidden, out)
			}
		}
		// And the numbers a `shadow` block would have carried are in
		// `assessment`, so nothing was lost by not adding one.
		measurement := assessJSONObj(t, top["assessment"], "assessment")
		for _, want := range []string{
			"shadow_path", "log_present", "decisions", "distinct_segments",
			"expands", "hits", "used_outcomes", "malformed",
		} {
			if _, ok := measurement[want]; !ok {
				t.Errorf("assessment.%s is missing — the reason there is no shadow block is that these are already here", want)
			}
		}
	})

	t.Run("schema_version stays 1 for an apply document", func(t *testing.T) {
		// Additions only: no existing key changed meaning, so the number a CI
		// job pins must not move.
		out := assessJSONRender(t, buildAssessJSON(a, plan, env, "user", dest, true).withApplyResult(dest, "", nil))
		var v int
		if err := json.Unmarshal(assessJSONTop(t, out)["schema_version"], &v); err != nil {
			t.Fatalf("schema_version is not a JSON number: %v", err)
		}
		if v != 1 {
			t.Errorf("schema_version = %d, want 1: the apply facts are new keys, not a new schema", v)
		}
		if v != assessJSONSchemaVersion {
			t.Errorf("schema_version %d disagrees with assessJSONSchemaVersion %d", v, assessJSONSchemaVersion)
		}
	})

	t.Run("the same apply envelope encodes to the same bytes twice", func(t *testing.T) {
		// The determinism promise now covers the write-shaped half too: an apply
		// artefact diffed against last night's must differ only where the run
		// differed, so nothing clock-shaped may enter withApplyResult.
		build := func() string {
			return assessJSONRender(t, buildAssessJSON(a, plan, assessJSONEnvFixture(), "user", dest, true).
				withApplyResult(dest, dest+".bak", nil))
		}
		first := build()
		for i := 0; i < 8; i++ {
			if got := build(); got != first {
				t.Fatalf("render %d differs from the first render:\n--- want ---\n%s\n--- got ---\n%s", i, first, got)
			}
		}
		// A refusal renders identically twice as well — the other half of the
		// artefact a CI job keeps.
		refused := func() string {
			return assessJSONRender(t, buildAssessJSON(a, plan, env, "user", dest, true).
				withApplyResult("", "", errors.New("not writable here")))
		}
		if firstRefused, second := refused(), refused(); firstRefused != second {
			t.Errorf("two renders of one refusal differ:\n--- want ---\n%s\n--- got ---\n%s", firstRefused, second)
		}
	})
}

// --- running the two modes ---------------------------------------------------
//
// Everything above pins pure functions against fixtures. The tests here
// pin the runners, which are the only code in this file that touches a disk, so
// they use the opposite apparatus: a REAL temp config home and workspace
// (compaction_plan_test.go's planWriteFixture) plus an Environment VALUE built by
// hand instead of a detected one. The hand-built environment is the point, not a
// shortcut: the suite runs as root, so a chmod fixture does not fail a write, and
// a case that "refused because the run was read-only" while pointing at a
// directory root can write to would pass for entirely the wrong reason. Each case
// therefore (a) proves the temp dir really accepts writes and (b) hands the
// runner the durability it is supposed to honour, so the only possible source of
// a refusal is the reported environment — and each one finishes with the
// fixture's tree walk, which is the difference between a message claiming nothing
// was written and nothing having been written.

// setupApplyOriginal is the on-disk config the runner tests start from: a
// shadow-mode file carrying one key no plan row mentions, so a write assembled
// from a blank Config instead of the destination is caught by the theme alone.
const setupApplyOriginal = `{"theme":"gruvbox","compaction-mode":"shadow","compaction-threshold":0.35}`

// setupApplyAssessment is the hand-built Assessment both runners are driven
// with: sufficiency ready, the calibrated tier won, and the exact numbers
// compaction_plan_test.go's fullSetupPlan uses. That identity is what lets the
// happy path re-check its output with that file's own
// assertWrittenPlanConfigReadsBack — mode, global threshold, per-group
// thresholds and the ten Step 4.1 starter keys, every one resolving with an
// EMPTY warning.
func setupApplyAssessment() compaction.Assessment {
	return compaction.Assessment{
		ShadowPath:       "/home/u/.config/late/compaction-shadow.jsonl",
		LogPresent:       true,
		Decisions:        140,
		DistinctSegments: 52,
		Expands:          6,
		Hits:             4,
		UsedOutcomes:     10,
		Backend:          "gateway",
		CurrentMode:      appconfig.CompactionModeShadow,
		Sufficiency:      compaction.VerdictReady,
		Calibratability:  compaction.VerdictReady,
		FitPossible:      true,
		SuggestedMode:    appconfig.CompactionModeEnabled,
		Recommendation: compaction.Recommendation{
			Threshold: 0.42,
			Source:    "calibrated",
			Rationale: "calibrated at 1% max loss",
			Overrides: map[string]float64{"tool:read": 0.2, "tool:write": 0.35},
		},
	}
}

// noChangeAssessment is the other edge: a log that argues for exactly what the
// run already resolves to, so buildPlan emits no row at all. It is the state an
// apply must treat as success rather than as a refusal to do something.
func noChangeAssessment() compaction.Assessment {
	return compaction.Assessment{
		ShadowPath:  "/home/u/.config/late/compaction-shadow.jsonl",
		LogPresent:  false,
		CurrentMode: appconfig.CompactionModeShadow,
		Sufficiency: compaction.VerdictEmpty,
		Recommendation: compaction.Recommendation{
			Threshold: 0.35, // the reference default the run already uses
			Source:    "reference-default",
			Rationale: "nothing to judge yet, so the documented default stands",
		},
	}
}

// shadowResolved is what a shadow-mode run with no compaction flags and no
// compaction-threshold in config.json resolves to: the reference default, 0.35.
func shadowResolved() resolvedCompactionKnobs {
	return resolvedCompactionKnobs{mode: appconfig.CompactionModeShadow, threshold: 0.35}
}

// TestRunCompactionSetupApplyWritesThePlan is the happy path end to end: a real
// shadow-mode config on disk, an assessment arguing for enabled at 0.42, and one
// call. Three properties are pinned together, and the order of them is the
// order a reviewer reads a log in: the rows BEFORE any write message, the paths
// the write produced, and a destination that reloads to what the plan promised
// with a byte-identical backup behind it.
func TestRunCompactionSetupApplyWritesThePlan(t *testing.T) {
	f := newPlanWriteFixture(t, setupApplyOriginal)
	env := f.durableHost()
	var out, errOut bytes.Buffer

	code := runCompactionSetupApply(&out, &errOut, env, shadowResolved(), setupApplyAssessment(), false, false)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (a durable host and a writable plan have nothing to refuse)\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
	}
	if errOut.String() != "" {
		t.Errorf("a successful apply wrote %q to stderr, want nothing", errOut.String())
	}
	stdout := out.String()

	// ORDER. Every change row must already be on stdout by the time anything
	// says the file was written: the table is the promise, and a log that
	// printed "wrote" first would have a success with nothing behind it.
	rows := strings.Index(stdout, "  "+planKeyMode)
	wrote := strings.Index(stdout, "wrote 13 change(s) to ")
	if rows < 0 {
		t.Fatalf("no compaction-mode row in:\n%s", stdout)
	}
	if wrote < 0 {
		t.Fatalf("no write line in:\n%s", stdout)
	}
	if rows > wrote {
		t.Errorf("the change rows (offset %d) must precede the write message (offset %d):\n%s", rows, wrote, stdout)
	}
	if !strings.Contains(stdout, "changes: "+compactionChangesFromLabel+" -> "+string(configenv.LayerUser)+" ("+f.configPath+")") {
		t.Errorf("the table header must name the destination it is a plan for:\n%s", stdout)
	}

	// The three things a successful apply owes the reader: the file, the
	// backup, and the scope sentence saying what the write did NOT reach.
	if !strings.Contains(stdout, "wrote 13 change(s) to "+f.configPath) {
		t.Errorf("stdout must name the file written:\n%s", stdout)
	}
	if !strings.Contains(stdout, "backup: "+f.configPath+".bak") {
		t.Errorf("stdout must name the backup taken:\n%s", stdout)
	}
	if strings.Contains(stdout, "no backup") {
		t.Errorf("a file that existed WAS backed up; stdout must not claim otherwise:\n%s", stdout)
	}
	if footer := applyScopeFooter(env, f.configPath, string(configenv.LayerUser)); !strings.Contains(stdout, footer) {
		t.Errorf("stdout must end with the shared apply footer %q, got:\n%s", footer, stdout)
	}

	// The reload is the assertion that matters: 13 keys written are worth
	// nothing if config rejects every one of them and the next run behaves as
	// though the apply had never happened.
	reloaded := readWrittenPlanConfig(t, f.configPath)
	assertWrittenPlanConfigReadsBack(t, reloaded)
	if reloaded.Theme != "gruvbox" {
		t.Errorf("theme = %q, want gruvbox: the plan writes its rows onto the destination, not onto a blank config", reloaded.Theme)
	}

	// And the backup is the file as it was, byte for byte — not a re-render of
	// it, which is the only property that makes a restore worth doing.
	backed, err := os.ReadFile(f.configPath + ".bak")
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", f.configPath+".bak", err)
	}
	if string(backed) != setupApplyOriginal {
		t.Errorf("backup = %q, want the original bytes %q", backed, setupApplyOriginal)
	}
}

// TestRunCompactionSetupApplyRefusesADestinationThatCannotPersist is the
// container case, and it is only meaningful because of what surrounds the call:
// the temp config directory is proven writable (by writing and unlinking a probe
// file) before every case, so a refusal cannot be a filesystem accident. The
// read-only and container-copy verdicts are handed to the runner as the
// environment it detected; honouring them when the bytes would in fact land is
// the whole safety argument, because the copy reports success and then evaporates.
func TestRunCompactionSetupApplyRefusesADestinationThatCannotPersist(t *testing.T) {
	for _, tc := range []struct {
		name       string
		durability configenv.Durability
	}{
		{"read-only mount", configenv.ReadOnlyMount},
		{"container copy", configenv.EphemeralCopy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlanWriteFixture(t, setupApplyOriginal)

			// Prove the disk would have taken it. If this fails the case below
			// proves nothing, so it fails the test rather than skipping.
			probe := filepath.Join(f.configDir, "probe-is-writable")
			if err := os.WriteFile(probe, []byte("writable"), 0o600); err != nil {
				t.Fatalf("the fixture's config dir is not writable, so this case cannot prove the refusal came from the environment: %v", err)
			}
			if err := os.Remove(probe); err != nil {
				t.Fatalf("Remove(%s): %v", probe, err)
			}

			// Durability says the user layer cannot keep a write; the workspace
			// layer is marked writable on purpose, so the refusal is about the
			// layer this run chose and not about a dead filesystem.
			env := f.environment(tc.durability, true)
			var out, errOut bytes.Buffer

			code := runCompactionSetupApply(&out, &errOut, env, shadowResolved(), setupApplyAssessment(), false, false)
			if code != 1 {
				t.Fatalf("exit code = %d, want 1 (the destination cannot keep the bytes)\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
			}
			stderr := errOut.String()
			if !strings.Contains(stderr, "refused:") {
				t.Errorf("stderr must say the run was refused, got %q", stderr)
			}
			// The guidance is the one `late config sync` gives, not a paraphrase
			// invented here: one container must not be told two stories about
			// how its settings get onto the host.
			for _, want := range []string{"not writable here", planSetupApplyHostCommand, "ON THE HOST"} {
				if !strings.Contains(stderr, want) {
					t.Errorf("the refusal must carry the shared host guidance (%q), got:\n%s", want, stderr)
				}
			}
			// The plan is still printed: a refusal that explains itself with no
			// plan on screen leaves the reader guessing what was almost written.
			if !strings.Contains(out.String(), "13 change(s)") {
				t.Errorf("the plan must be printed before the refusal, got:\n%s", out.String())
			}
			f.assertNothingTouchedDisk(t)
		})
	}
}

// TestRunCompactionSetupApplyEmptyPlanIsSuccess covers the two ways an apply can
// end without writing: the plan has nothing to do (which is a success, not a
// refusal, and must not create the file it was told to write), and the
// destination cannot be parsed (which is a refusal, and must not replace it).
func TestRunCompactionSetupApplyEmptyPlanIsSuccess(t *testing.T) {
	t.Run("nothing to change exits 0 and creates no file", func(t *testing.T) {
		// No config.json at all: the state a first install is in, and the one
		// an empty plan must leave exactly as it found it.
		f := newPlanWriteFixture(t, "")
		env := f.durableHost()
		var out, errOut bytes.Buffer

		code := runCompactionSetupApply(&out, &errOut, env, shadowResolved(), noChangeAssessment(), false, false)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (a config that already matches the recommendation is a success)\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
		}
		if errOut.String() != "" {
			t.Errorf("stderr = %q, want nothing: an empty plan is not a failure", errOut.String())
		}
		stdout := out.String()
		if !strings.Contains(stdout, planNoChangesSummary) {
			t.Errorf("stdout must carry the no-changes line %q, got:\n%s", planNoChangesSummary, stdout)
		}
		for _, forbidden := range []string{"wrote ", "backup:"} {
			if strings.Contains(stdout, forbidden) {
				t.Errorf("stdout claims a write happened (%q) when the plan had no rows:\n%s", forbidden, stdout)
			}
		}
		// The strongest claim available: not one path appeared anywhere under
		// the root — no config.json, no .bak, no .late directory.
		f.assertNothingTouchedDisk(t)
	})

	t.Run("an unparseable destination is refused and left untouched", func(t *testing.T) {
		f := newPlanWriteFixture(t, `{not json`)
		env := f.durableHost()
		var out, errOut bytes.Buffer

		code := runCompactionSetupApply(&out, &errOut, env, shadowResolved(), setupApplyAssessment(), false, false)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1 (a file this run could not parse must never be written over)\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
		}
		stderr := errOut.String()
		if !strings.Contains(stderr, "refused:") || !strings.Contains(stderr, "could not be read") {
			t.Errorf("stderr must refuse and name the read failure, got %q", stderr)
		}
		// The intended plan is printed anyway — this is exactly the case where
		// the reviewer needs to know what nearly happened.
		if !strings.Contains(out.String(), "13 change(s)") {
			t.Errorf("the plan must be printed even when the write is then refused, got:\n%s", out.String())
		}
		f.assertNothingTouchedDisk(t)
	})
}

// TestRunCompactionSetupApplyAsJSON is the CI half of the applying route:
// `-compaction-setup-apply -compaction-assess-json` writes the plan and answers
// about it in one machine-readable document. Every case asserts the same three
// things together, because each is a different way the pairing could be broken
// while still exiting correctly:
//
//   - stdout is EXACTLY ONE document (no plan table, no "wrote N change(s)", no
//     scope footer, no trailing sentence) — asserted by decoding all of it and
//     then requiring the stream to be finished, which is what `jq` does;
//   - the `apply` block tells the truth about the write, including the
//     destination and the layer's reach, so a script needs no second source;
//   - the disk agrees: the happy path reloads to what the plan promised and the
//     refusal leaves every path under the root exactly as it found it.
//
// The refusal case is the one that justifies the whole feature: exit 1 says
// something went wrong and nothing else says what, and the run that stopped is
// precisely the run a pipeline has to be able to read.
func TestRunCompactionSetupApplyAsJSON(t *testing.T) {
	t.Run("a write prints the document alone and nothing else", func(t *testing.T) {
		f := newPlanWriteFixture(t, setupApplyOriginal)
		env := f.durableHost()
		var out, errOut bytes.Buffer

		code := runCompactionSetupApply(&out, &errOut, env, shadowResolved(), setupApplyAssessment(), false, true)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (a durable host and a writable plan have nothing to refuse)\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
		}
		if errOut.String() != "" {
			t.Errorf("a successful apply wrote %q to stderr, want nothing", errOut.String())
		}

		// ONE document, from the first byte to the last.
		top := assessJSONSoleDocument(t, out.String())
		if !strings.HasPrefix(out.String(), "{\n") {
			t.Errorf("stdout must open on the document itself, got:\n%s", out.String())
		}

		// No prose survived the format switch — the three lines the text route
		// prints are the three that would break a pipe.
		stdout := out.String()
		for _, forbidden := range []string{
			"wrote 13 change(s)", "backup: ", "applied the compaction setup plan",
			"what did NOT change", "changes: " + compactionChangesFromLabel, "advisory: ",
		} {
			if strings.Contains(stdout, forbidden) {
				t.Errorf("the JSON route must print no prose (%q found) — the document carries it:\n%s", forbidden, stdout)
			}
		}

		facts := assessJSONReadApply(t, top)
		if !facts.Requested {
			t.Error("apply.requested = false; this run came through the applying path")
		}
		if !facts.Applied {
			t.Error("apply.applied = false after a write that succeeded")
		}
		if facts.Refused {
			t.Error("apply.refused = true after a write that succeeded")
		}
		if !facts.WouldWrite {
			t.Error("apply.would_write = false for a plan with 13 rows and no planner refusal")
		}
		if facts.Path != f.configPath {
			t.Errorf("apply.path = %q, want the destination that was written (%q)", facts.Path, f.configPath)
		}
		// The scope names the user layer in the package's own words: a write
		// here is every project on this machine, and a CI job posting this
		// artefact to a channel owes a reader which one it changed.
		if facts.Scope != configScopeLine {
			t.Errorf("apply.scope = %q, want the shared user-layer scope line %q", facts.Scope, configScopeLine)
		}
		if !strings.Contains(facts.Scope, string(configenv.LayerUser)) {
			t.Errorf("apply.scope = %q, must name the user layer", facts.Scope)
		}
		if facts.Backup != f.configPath+".bak" {
			t.Errorf("apply.backup = %q, want %q", facts.Backup, f.configPath+".bak")
		}

		// The document's claim about the backup is checked against the file
		// system, not against itself: the .bak exists and holds the original
		// bytes, which is what makes `backup` a fact a restore can use.
		backed, err := os.ReadFile(facts.Backup)
		if err != nil {
			t.Fatalf("the backup the document names does not exist: %v", err)
		}
		if string(backed) != setupApplyOriginal {
			t.Errorf("backup = %q, want the original bytes %q", backed, setupApplyOriginal)
		}

		// And the file really changed: 13 keys written are worth nothing if the
		// next run cannot read them.
		reloaded := readWrittenPlanConfig(t, f.configPath)
		assertWrittenPlanConfigReadsBack(t, reloaded)
		if reloaded.Theme != "gruvbox" {
			t.Errorf("theme = %q, want gruvbox: the write goes onto the destination, not onto a blank config", reloaded.Theme)
		}
		current, err := os.ReadFile(f.configPath)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", f.configPath, err)
		}
		if string(current) == setupApplyOriginal {
			t.Error("config.json still holds its original bytes, so nothing was written")
		}
	})

	t.Run("a refused write prints the document, exits 1, and touches nothing", func(t *testing.T) {
		f := newPlanWriteFixture(t, setupApplyOriginal)

		// Prove the disk would have taken it, so the refusal is the
		// environment's answer and not a filesystem accident.
		probe := filepath.Join(f.configDir, "probe-is-writable")
		if err := os.WriteFile(probe, []byte("writable"), 0o600); err != nil {
			t.Fatalf("the fixture's config dir is not writable, so this case cannot prove the refusal came from the environment: %v", err)
		}
		if err := os.Remove(probe); err != nil {
			t.Fatalf("Remove(%s): %v", probe, err)
		}

		env := f.environment(configenv.ReadOnlyMount, true)
		var out, errOut bytes.Buffer

		code := runCompactionSetupApply(&out, &errOut, env, shadowResolved(), setupApplyAssessment(), false, true)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1 (the destination cannot keep the bytes)\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
		}

		// The artefact is still exactly one document: a refusal is the answer a
		// CI job most needs to parse, so the format does not degrade into prose
		// when the run stops.
		top := assessJSONSoleDocument(t, out.String())
		facts := assessJSONReadApply(t, top)
		if facts.Applied {
			t.Error("apply.applied = true on a run that refused")
		}
		if !facts.Refused {
			t.Error("apply.refused = false on a run that refused; the document must say so")
		}
		if facts.Backup != "" {
			t.Errorf("apply.backup = %q, want \"\": every refusal happens before a backup is taken", facts.Backup)
		}
		if facts.WouldWrite {
			t.Error("apply.would_write = true alongside refused: the run reached no disk")
		}
		if !facts.Requested {
			t.Error("apply.requested = false on the applying path")
		}
		// A refusal still names the file it refused and how far a write there
		// would have reached — that is the pair that says "run this on the host".
		if facts.Path != f.configPath {
			t.Errorf("apply.path = %q, want the destination that was refused (%q)", facts.Path, f.configPath)
		}
		if facts.Scope != configScopeLine {
			t.Errorf("apply.scope = %q, want %q", facts.Scope, configScopeLine)
		}
		// The plan the run refused is still inside the document, so the reader
		// knows what was almost written.
		planObj := assessJSONObj(t, top["plan"], "plan")
		if !json.Valid(planObj["changes"]) {
			t.Errorf("plan.changes must be an array even on a refusal, got %s", planObj["changes"])
		}
		if summary := string(planObj["summary"]); !strings.Contains(summary, "13 change(s)") {
			t.Errorf("the document must carry the refused plan (summary %s)", summary)
		}

		// stderr keeps the human refusal, verbatim and unchanged by the format:
		// the shared guidance the text route prints, host command included.
		stderr := errOut.String()
		for _, want := range []string{"refused:", "not writable here", planSetupApplyHostCommand, "ON THE HOST"} {
			if !strings.Contains(stderr, want) {
				t.Errorf("stderr must carry the shared refusal guidance (%q), got:\n%s", want, stderr)
			}
		}
		if strings.Contains(stderr, "{") {
			t.Errorf("stderr must stay prose, with no document fragment in it:\n%s", stderr)
		}

		// The file is untouched — no config.json rewrite, no .bak, no directory.
		f.assertNothingTouchedDisk(t)
		untouched, err := os.ReadFile(f.configPath)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", f.configPath, err)
		}
		if string(untouched) != setupApplyOriginal {
			t.Errorf("a refused apply changed config.json to %q, want the original %q", untouched, setupApplyOriginal)
		}
	})

	t.Run("nothing to write is exit 0, one document, and no file", func(t *testing.T) {
		// The fresh-install case: the plan has no rows, so the run must not
		// create the file it was told to write — and must still answer in the
		// same shape, with applied=false and refused=false telling the whole
		// story ("nothing to do" is not "refused").
		f := newPlanWriteFixture(t, "")
		env := f.durableHost()
		var out, errOut bytes.Buffer

		code := runCompactionSetupApply(&out, &errOut, env, shadowResolved(), noChangeAssessment(), false, true)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (a config that already matches the recommendation is a success)\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
		}
		if errOut.String() != "" {
			t.Errorf("stderr = %q, want nothing: an empty plan is not a failure", errOut.String())
		}
		top := assessJSONSoleDocument(t, out.String())
		facts := assessJSONReadApply(t, top)
		if !facts.Requested {
			t.Error("apply.requested = false on the applying path")
		}
		if facts.Applied || facts.Refused || facts.WouldWrite {
			t.Errorf("a run with nothing to do must answer applied=false refused=false would_write=false, got %+v", facts)
		}
		if facts.Backup != "" {
			t.Errorf("apply.backup = %q, want \"\" (no write, so no backup)", facts.Backup)
		}
		f.assertNothingTouchedDisk(t)
	})

	t.Run("the document is the same one assess prints, with the write filled in", func(t *testing.T) {
		// One schema, two commands: a consumer pinned to the assess document must
		// keep working when the job adds -compaction-setup-apply. Same fixture,
		// same assessment, and the ONLY differences are inside `apply`.
		f := newPlanWriteFixture(t, setupApplyOriginal)
		env := f.durableHost()
		var assessed, applied, errOut bytes.Buffer

		if code := runCompactionAssess(&assessed, &errOut, env, setupApplyAssessment(), shadowResolved(), true, false); code != 0 {
			t.Fatalf("assess exit code = %d, stderr:\n%s", code, errOut.String())
		}
		if code := runCompactionSetupApply(&applied, &errOut, env, shadowResolved(), setupApplyAssessment(), false, true); code != 0 {
			t.Fatalf("apply exit code = %d, stderr:\n%s", code, errOut.String())
		}

		assessTop := assessJSONSoleDocument(t, assessed.String())
		applyTop := assessJSONSoleDocument(t, applied.String())
		for _, key := range []string{"schema_version", "assessment", "plan", "target"} {
			if string(assessTop[key]) != string(applyTop[key]) {
				t.Errorf("the two commands disagree about %q:\nassess: %s\napply:  %s", key, assessTop[key], applyTop[key])
			}
		}
		// `apply` is the half that differs, and it differs by exactly the facts
		// the write supplies.
		if string(assessTop["apply"]) == string(applyTop["apply"]) {
			t.Error("an apply document identical to an assess document reports no write")
		}
		if assessJSONReadApply(t, assessTop).Applied {
			t.Error("the assess document reports a write")
		}
		if !assessJSONReadApply(t, applyTop).Applied {
			t.Error("the apply document does not report its write")
		}
	})
}

// TestRunCompactionAssessWritesNothing pins the read-only half of the flow.
// assess is the command a user runs while still deciding, so the two properties
// that matter are that it tells the whole story (the diagnosis AND the plan it
// justifies) and that it leaves the disk exactly as it found it — including not
// creating the config.json that appconfig.LoadConfig would materialise.
func TestRunCompactionAssessWritesNothing(t *testing.T) {
	// A destination that already carries ONE starter key, so rule (e) fills the
	// other nine: 3 core rows + 9 = 12 changes. Twelve rows is the point — a
	// runner that leaked a write would leave a trace, and a table that short
	// could pass by accident.
	const assessDestination = `{"compaction-mode":"shadow","compaction-threshold":0.35,"compaction-retrieval":true}`

	t.Run("text mode prints the report and the plan it would write", func(t *testing.T) {
		f := newPlanWriteFixture(t, assessDestination)
		env := f.durableHost()
		var out, errOut bytes.Buffer

		code := runCompactionAssess(&out, &errOut, env, setupApplyAssessment(), shadowResolved(), false, false)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (assess never writes, so it has nothing to fail on)\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
		}
		if errOut.String() != "" {
			t.Errorf("stderr = %q, want nothing", errOut.String())
		}
		stdout := out.String()

		// Backend and current mode are Assessment fields the report body omits;
		// the header owes them to the reader, because the band the candidate
		// table is judged against is a backend fact.
		if !strings.HasPrefix(stdout, "COMPACTION ASSESSMENT\nbackend: gateway\ncurrent mode: shadow\n") {
			t.Errorf("the header must name the backend and the current mode, got:\n%s", stdout)
		}
		for _, heading := range assessReportHeadings {
			if !strings.Contains(stdout, heading+"\n") {
				t.Errorf("missing report section %q in:\n%s", heading, stdout)
			}
		}
		// The consequence comes after the diagnosis, under its own heading.
		changeIdx := strings.Index(stdout, "\nWOULD CHANGE\n")
		if changeIdx < 0 {
			t.Fatalf("no WOULD CHANGE block in:\n%s", stdout)
		}
		if readIdx := strings.Index(stdout, "WHAT WAS READ"); readIdx < 0 || readIdx > changeIdx {
			t.Errorf("the plan must follow the report it is justified by (report at %d, plan at %d):\n%s", readIdx, changeIdx, stdout)
		}
		if !strings.Contains(stdout, "12 change(s)") {
			t.Errorf("the plan must be rendered with its 12 rows, got:\n%s", stdout)
		}
		if !strings.Contains(stdout, "advisory: kept compaction-retrieval") {
			t.Errorf("the key the destination already carries must be reported as kept, got:\n%s", stdout)
		}
		if !strings.Contains(stdout, "read-only: nothing was written") {
			t.Errorf("assess must say out loud that it wrote nothing:\n%s", stdout)
		}
		f.assertNothingTouchedDisk(t)
	})

	t.Run("json mode prints the document and nothing else", func(t *testing.T) {
		f := newPlanWriteFixture(t, assessDestination)
		env := f.durableHost()
		var out, errOut bytes.Buffer

		code := runCompactionAssess(&out, &errOut, env, setupApplyAssessment(), shadowResolved(), true, false)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
		}
		if errOut.String() != "" {
			t.Errorf("stderr = %q, want nothing", errOut.String())
		}
		// Parsing ALL of stdout is itself the assertion that nothing else was
		// printed: a banner, a heading or a trailing note makes the artefact
		// unparseable, and a CI job's `jq` is the thing that would notice first.
		top := assessJSONTop(t, out.String())

		if len(top) != len(assessJSONTopLevelKeys) {
			t.Errorf("the envelope has %d top-level keys, want exactly %d: %v", len(top), len(assessJSONTopLevelKeys), assessJSONTopLevelKeys)
		}
		for _, want := range assessJSONTopLevelKeys {
			if _, ok := top[want]; !ok {
				t.Errorf("missing top-level key %q", want)
			}
		}
		for got := range top {
			known := false
			for _, want := range assessJSONTopLevelKeys {
				if got == want {
					known = true
					break
				}
			}
			if !known {
				t.Errorf("unexpected top-level key %q in the assess document", got)
			}
		}

		// apply.requested is the field that separates this document from an
		// apply's: assess has no write path, so it is always false.
		applyObj := assessJSONObj(t, top["apply"], "apply")
		var requested bool
		if err := json.Unmarshal(applyObj["requested"], &requested); err != nil {
			t.Fatalf("apply.requested is not a boolean: %v\n%s", err, applyObj["requested"])
		}
		if requested {
			t.Error("apply.requested = true; -compaction-assess never requests a write")
		}

		// The target is the destination the runner resolved, named as the user
		// layer at the file it read.
		target := assessJSONObj(t, top["target"], "target")
		var path, layer string
		if err := json.Unmarshal(target["path"], &path); err != nil {
			t.Fatalf("target.path is not a string: %v", err)
		}
		if err := json.Unmarshal(target["layer"], &layer); err != nil {
			t.Fatalf("target.layer is not a string: %v", err)
		}
		if path != f.configPath {
			t.Errorf("target.path = %q, want %q", path, f.configPath)
		}
		if layer != string(configenv.LayerUser) {
			t.Errorf("target.layer = %q, want %q", layer, string(configenv.LayerUser))
		}
		f.assertNothingTouchedDisk(t)
	})

	t.Run("a missing destination is assessed, not created", func(t *testing.T) {
		// The LoadConfig trap, proven: assessing a fresh install (no
		// config.json anywhere) reports the 13-row plan a first apply would
		// write, and the tree walk then proves the file is still absent.
		f := newPlanWriteFixture(t, "")
		env := f.durableHost()
		var out, errOut bytes.Buffer

		code := runCompactionAssess(&out, &errOut, env, setupApplyAssessment(), shadowResolved(), false, false)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (a missing destination is a normal assessment, not an error)\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
		}
		if errOut.String() != "" {
			t.Errorf("stderr = %q, want nothing: a missing destination is not a failure", errOut.String())
		}
		if !strings.Contains(out.String(), "13 change(s)") {
			t.Errorf("a fresh destination must produce the full 13-row plan, got:\n%s", out.String())
		}
		f.assertNothingTouchedDisk(t)
	})
}

// --- the `writes to:` destination line ---------------------------------------
//
// A plan table says WHAT would change and never said WHERE the change lands,
// which is the question a user in a `late-podman` run actually needs answered:
// the path they see is a copy that `run --rm` discards. These tests pin the line
// that answers it — for every durability configenv can report, for both
// destinations, in configenv's own words (asserted against the package's
// strings, never against a paraphrase typed into this file) — plus the two
// properties the line exists to protect: a throwaway destination says out loud
// that the write is lost, and the assess preview and the apply run print the
// same block byte for byte.
//
// Everything here drives the runners directly with a CONSTRUCTED
// configenv.Environment (the planWriteFixture's own convention): the suite runs
// as root in a container that is neither of the two cases, so handing over the
// durability is the only way ReadOnlyMount and EphemeralCopy exist at all.

// writesToLineOf returns the single `writes to:` line of a text report, failing
// the test if there is not exactly one: zero means the line was dropped, and two
// means a surface printed a plan twice.
func writesToLineOf(t *testing.T, out string) string {
	t.Helper()
	var found []string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "writes to: ") {
			found = append(found, line)
		}
	}
	if len(found) != 1 {
		t.Fatalf("want exactly one `writes to:` line, got %d in:\n%s", len(found), out)
	}
	return found[0]
}

// writesToClauseOf returns everything on the `writes to:` line AFTER the
// destination path — the durability and its scope — and fails when the path is not
// the prefix it should be. Counting a durability word in the WHOLE line counts the
// path too, and a temp directory is named after the test that made it: a subtest
// called "read-only" puts "read-only" in the path it is checking. The clause is
// also the half whose wording this line exists to get right.
func writesToClauseOf(t *testing.T, line, destPath string) string {
	t.Helper()
	prefix := "writes to: " + destPath + " — "
	if !strings.HasPrefix(line, prefix) {
		t.Fatalf("the line must open with `writes to: %s — `:\n%s", destPath, line)
	}
	return strings.TrimPrefix(line, prefix)
}

// durabilityConsequenceForTest returns what a write under `d` is worth, in
// `/config`'s own words, cut out of the sentence `configDurabilityWords` returns
// rather than typed into this file — so the assertion cannot pass against a
// paraphrase someone added here.
//
// The consequence is the HALF after the sentence's name slot: that slot holds the
// durability's name, which the `writes to:` line fills from configenv itself, and
// printing both is the stutter this wording fixes. The cut is made at
// durabilityNameSep, the constant the production line cuts at, and it FAILS LOUDLY
// when the sentence has no such slot: a re-worded sentence would otherwise make
// "the consequence is on the line" true of the whole sentence, and the whole
// sentence is exactly what puts the durability name on the line twice.
func durabilityConsequenceForTest(t *testing.T, d configenv.Durability) string {
	t.Helper()
	words := configDurabilityWords(d)
	_, consequence, cut := strings.Cut(words, durabilityNameSep)
	if !cut || consequence == "" {
		t.Fatalf("configDurabilityWords(%q) = %q has no %q name slot to cut; this file's model of the sentence is stale",
			d, words, durabilityNameSep)
	}
	return consequence
}

// writesToCase is one environment plus the durability a write to the destination
// under test would ACTUALLY have — which is not always the durability the
// environment reports for itself, and that difference is the reason the line
// asks syncDestinationFate instead of printing env.Durability.
type writesToCase struct {
	name            string
	envDurability   configenv.Durability
	projectWritable bool
	want            configenv.Durability
}

// writesToCasesFor returns the cases for one destination, and the scope sentence
// that destination's footer uses. The list is written out rather than derived so
// that each `want` is a decision the reader can check against
// syncDestinationFate's rule, and so every configenv.Durability value appears for
// both destinations (asserted by the caller, because a table that quietly covered
// two of the three would still print green).
func writesToCasesFor(project bool) (cases []writesToCase, scope string) {
	if project {
		// The project file's fate is the WORKSPACE's, so the same run can be a
		// throwaway copy for the user layer and durable for this one — and when
		// the workspace cannot take a write either, the reason it cannot is the
		// run's own (a copy) or the mount's.
		return []writesToCase{
			{"durable host", configenv.DurableHome, true, configenv.DurableHome},
			{"read-only config mount, writable workspace", configenv.ReadOnlyMount, true, configenv.DurableHome},
			{"read-only config mount, read-only workspace", configenv.ReadOnlyMount, false, configenv.ReadOnlyMount},
			{"throwaway copy, writable workspace", configenv.EphemeralCopy, true, configenv.DurableHome},
			{"throwaway copy, read-only workspace", configenv.EphemeralCopy, false, configenv.EphemeralCopy},
		}, string(configenv.LayerProject) + " — this workspace only"
	}
	return []writesToCase{
		{"durable host", configenv.DurableHome, true, configenv.DurableHome},
		{"read-only config mount", configenv.ReadOnlyMount, true, configenv.ReadOnlyMount},
		{"throwaway container copy", configenv.EphemeralCopy, true, configenv.EphemeralCopy},
	}, configScopeLine
}

// TestCompactionWritesToLineNamesTheDestinationAndItsDurability is the line a
// user reads before deciding to apply: the destination path, configenv's own
// durability word for THAT layer, that word's consequence, and the scope.
func TestCompactionWritesToLineNamesTheDestinationAndItsDurability(t *testing.T) {
	for _, dest := range []struct {
		name       string
		useProject bool
		layer      string
	}{
		{"user destination", false, string(configenv.LayerUser)},
		{"project destination", true, string(configenv.LayerProject)},
	} {
		cases, scope := writesToCasesFor(dest.useProject)

		// Non-vacuity, stated as the requirement itself: each durability
		// configenv can report has to be the answer at least once for EACH
		// destination, or the table below proves less than it claims.
		for _, want := range []configenv.Durability{configenv.DurableHome, configenv.ReadOnlyMount, configenv.EphemeralCopy} {
			covered := false
			for _, tc := range cases {
				if tc.want == want {
					covered = true
					break
				}
			}
			if !covered {
				t.Errorf("%s: no case answers %s, so that durability is untested", dest.name, want)
			}
		}

		for _, tc := range cases {
			t.Run(dest.name+" in a "+tc.name, func(t *testing.T) {
				f := newPlanWriteFixture(t, setupApplyOriginal)
				env := f.environment(tc.envDurability, tc.projectWritable)
				wantPath := f.configPath
				if dest.useProject {
					wantPath = f.projectPath
				}

				var out, errOut bytes.Buffer
				if code := runCompactionAssess(&out, &errOut, env, setupApplyAssessment(), shadowResolved(), false, dest.useProject); code != 0 {
					t.Fatalf("exit code = %d, want 0 (assess writes nothing, so it has nothing to refuse)\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
				}
				line := writesToLineOf(t, out.String())

				// The path: the file the plan would write, named in full.
				if !strings.HasPrefix(line, "writes to: "+wantPath) {
					t.Errorf("the line must open with the destination it means (%s):\n%s", wantPath, line)
				}
				// configenv's OWN word for this layer — the same string the JSON
				// `target.durability` carries, so one grep finds one fact — and
				// found exactly once in the half of the line that says it, because
				// the line is a sentence and a durability named twice in it is a
				// stutter, not emphasis.
				clause := writesToClauseOf(t, line, wantPath)
				if n := strings.Count(clause, string(tc.want)); n != 1 {
					t.Errorf("the line must carry configenv's durability word %q exactly once, found %d:\n%s", tc.want, n, line)
				}
				// The consequence, in the words `/config` uses for it — not a
				// compaction-side restatement of them. `/config`'s sentence opens
				// with the durability's name, which the line has already printed
				// from configenv, so what must appear here is the sentence's
				// consequence half (see durabilityConsequenceForTest).
				if got := durabilityConsequenceForTest(t, tc.want); !strings.Contains(line, got) {
					t.Errorf("the line must carry /config's own consequence %q for %s:\n%s", got, tc.want, line)
				}
				// The scope, which is the footer's subject: whose settings change.
				if !strings.Contains(line, scope) {
					t.Errorf("the line must carry the scope %q:\n%s", scope, line)
				}
				// And it sits where the user reads it: the last thing before the
				// rows, under WOULD CHANGE.
				lines := strings.Split(out.String(), "\n")
				for i, l := range lines {
					if !strings.HasPrefix(l, "writes to: ") {
						continue
					}
					if i == 0 || !strings.HasPrefix(lines[i-1], "WOULD CHANGE") {
						t.Errorf("`writes to:` must come under WOULD CHANGE, got %q above it:\n%s", lines[i-1], out.String())
					}
					if i+1 >= len(lines) || !strings.HasPrefix(lines[i+1], "changes: ") {
						t.Errorf("`writes to:` must come immediately before the plan table, got %q below it:\n%s", nextLineForTest(lines, i), out.String())
					}
				}

				// Text and document, one fact: the word on the line a human reads
				// is the word in the `target` a script reads. Both ask
				// destinationDurability, so this cannot drift — and this is the
				// test that would notice if one of them started asking something
				// else.
				var jsonOut, jsonErr bytes.Buffer
				if code := runCompactionAssess(&jsonOut, &jsonErr, env, setupApplyAssessment(), shadowResolved(), true, dest.useProject); code != 0 {
					t.Fatalf("exit code = %d, want 0\nstderr:\n%s", code, jsonErr.String())
				}
				target := assessJSONObj(t, assessJSONTop(t, jsonOut.String())["target"], "target")
				var jsonDurability string
				if err := json.Unmarshal(target["durability"], &jsonDurability); err != nil {
					t.Fatalf("target.durability is not a string: %v\n%s", err, target["durability"])
				}
				if jsonDurability != string(tc.want) {
					t.Errorf("target.durability = %q, want %q (the same word the text line carries)", jsonDurability, tc.want)
				}

				f.assertNothingTouchedDisk(t)
			})
		}
	}
}

// nextLineForTest renders the line after index i for a failure message, so a
// mis-ordered block is reported with the line that actually followed.
func nextLineForTest(lines []string, i int) string {
	if i+1 >= len(lines) {
		return "<end of output>"
	}
	return lines[i+1]
}

// TestCompactionWritesToLineSpellsOutWhatAWriteIsWorth is the requirement the
// machine word alone cannot meet: a reader deciding whether to run
// `-compaction-setup-apply` must not have to know that "container-copy" means
// "this write will be thrown away", or that "read-only" means "this write will
// not happen at all". Each consequence is asserted in the words the line carries,
// and the durable case is asserted too — scaring a user whose write DOES persist
// is the same failure pointed the other way.
func TestCompactionWritesToLineSpellsOutWhatAWriteIsWorth(t *testing.T) {
	for _, tc := range []struct {
		name       string
		durability configenv.Durability
		mustSay    []string
		mustNotSay []string
	}{
		{
			// The expensive case: the write succeeds, reports success, and the
			// container takes the file with it.
			name:       "a container copy says the write is lost with the container",
			durability: configenv.EphemeralCopy,
			mustSay:    []string{"lost", "container", "exit"},
			mustNotSay: []string{"survives", "persists"},
		},
		{
			// The other case: nothing lands, so nothing can be lost — but the
			// user has to know the command will not do what they typed.
			name:       "a read-only destination says it cannot be written",
			durability: configenv.ReadOnlyMount,
			mustSay:    []string{"fail"},
			mustNotSay: []string{"survives", "persists"},
		},
		{
			name:       "a durable destination says the write persists",
			durability: configenv.DurableHome,
			mustSay:    []string{"survives"},
			mustNotSay: []string{"lost", "fails"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlanWriteFixture(t, setupApplyOriginal)
			env := f.environment(tc.durability, true)
			var out, errOut bytes.Buffer
			if code := runCompactionAssess(&out, &errOut, env, setupApplyAssessment(), shadowResolved(), false, false); code != 0 {
				t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
			}
			line := writesToLineOf(t, out.String())
			got := strings.ToLower(line)
			for _, want := range tc.mustSay {
				if !strings.Contains(got, want) {
					t.Errorf("the %s line must say %q — a durability word is not a consequence:\n%s", tc.durability, want, line)
				}
			}
			for _, notWant := range tc.mustNotSay {
				if strings.Contains(got, notWant) {
					t.Errorf("the %s line must not say %q:\n%s", tc.durability, notWant, line)
				}
			}
			f.assertNothingTouchedDisk(t)
		})
	}
}

// TestCompactionWritesToLineNamesEachDurabilityOnce is the stutter fix, pinned one
// case per durability configenv can report. `/config`'s sentence about a
// durability OPENS with the durability's name, so printing the machine word and
// then that whole sentence put the same fact on the line twice — "durable
// (durable — a write here survives to the next run)" — which reads as a bug rather
// than as emphasis on the one line the user reads before deciding to write. Now
// each durability is named exactly once: configenv's token, then `/config`'s
// consequence for it. The consequence is asserted whole rather than summarised,
// because the container copy's is the sentence that must never be trimmed to make
// a line fit — a write there succeeds, reports success, and is lost.
func TestCompactionWritesToLineNamesEachDurabilityOnce(t *testing.T) {
	for _, durability := range []configenv.Durability{
		configenv.DurableHome,
		configenv.ReadOnlyMount,
		configenv.EphemeralCopy,
	} {
		t.Run(string(durability), func(t *testing.T) {
			f := newPlanWriteFixture(t, setupApplyOriginal)
			env := f.environment(durability, true)

			var out, errOut bytes.Buffer
			if code := runCompactionAssess(&out, &errOut, env, setupApplyAssessment(), shadowResolved(), false, false); code != 0 {
				t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
			}
			line := writesToLineOf(t, out.String())

			// Exactly once: no more, which was the stutter, and no less, because
			// this is the word a user greps for and the word the JSON
			// `target.durability` carries for the same destination. Counted on the
			// clause, not the whole line — this subtest is NAMED after the
			// durability, and its temp path therefore contains the word.
			clause := writesToClauseOf(t, line, f.configPath)
			if n := strings.Count(clause, string(durability)); n != 1 {
				t.Errorf("%s must appear exactly once on the line, found %d:\n%s", durability, n, line)
			}

			// The consequence, still configenv's own words, still hanging off the
			// token it explains. This also pins out the old shape: a sentence put
			// back in parentheses would put the name slot next to the token again.
			want := string(durability) + ": " + durabilityConsequenceForTest(t, durability)
			if !strings.Contains(clause, want) {
				t.Errorf("the line must read %q — configenv's word, then /config's consequence for it:\n%s", want, line)
			}

			// One line, undecorated: the fix re-worded the line rather than
			// splitting it or bracketing half of it.
			if strings.ContainsAny(line, "()") {
				t.Errorf("the %s line must not keep the old parenthetical shape:\n%s", durability, line)
			}

			f.assertNothingTouchedDisk(t)
		})
	}
}

// TestCompactionPlanHeaderSaysRecommendedAndLeavesDiffAndSyncAlone pins both
// halves of the label fix. renderChanges is shared with `late config diff` and
// `late config sync`, so the fix had to be to what the COMPACTION surfaces pass
// it — and the proof of that is two-sided: the compaction output no longer reads
// like a layer named "resolved", and the two config verbs still print the bytes
// they printed before, including their own layer words on the same header line.
func TestCompactionPlanHeaderSaysRecommendedAndLeavesDiffAndSyncAlone(t *testing.T) {
	t.Run("assess and apply no longer print `resolved ->`", func(t *testing.T) {
		f := newPlanWriteFixture(t, setupApplyOriginal)
		env := f.durableHost()

		var assessOut, assessErr bytes.Buffer
		if code := runCompactionAssess(&assessOut, &assessErr, env, setupApplyAssessment(), shadowResolved(), false, false); code != 0 {
			t.Fatalf("assess exit code = %d\nstdout:\n%s\nstderr:\n%s", code, assessOut.String(), assessErr.String())
		}
		f.assertNothingTouchedDisk(t)

		var applyOut, applyErr bytes.Buffer
		if code := runCompactionSetupApply(&applyOut, &applyErr, env, shadowResolved(), setupApplyAssessment(), false, false); code != 0 {
			t.Fatalf("apply exit code = %d\nstdout:\n%s\nstderr:\n%s", code, applyOut.String(), applyErr.String())
		}

		for name, out := range map[string]string{"assess": assessOut.String(), "apply": applyOut.String()} {
			if strings.Contains(out, "resolved ->") {
				t.Errorf("%s still prints the fake layer name:\n%s", name, out)
			}
			// The literal, not the constant: pinning `recommended` here is what
			// makes re-naming the label back to a layer-shaped word a test
			// failure instead of a silent re-read of the header.
			want := "changes: recommended -> " + string(configenv.LayerUser) + " (" + f.configPath + ")"
			if !strings.Contains(out, want) {
				t.Errorf("%s must print the header %q:\n%s", name, want, out)
			}
		}
	})

	t.Run("`late config diff` prints exactly what it printed before", func(t *testing.T) {
		_, projectPath := syncFixture(t,
			`{"enabled_tools":{"bash":true},"compaction-mode":"enabled","theme":"gruvbox"}`,
			`{"enabled_tools":{"bash":true},"compaction-mode":"shadow","theme":"gruvbox"}`)

		// Pinned whole, with the layer words spelled out here rather than read
		// from any constant: diff's own header names TWO REAL LAYERS and gains
		// neither the compaction label nor the destination line.
		const wantFormat = "changes: user -> project (%[1]s)\n" +
			"  compaction-mode  shadow  ->  enabled  # change\n" +
			"1 change(s)\n"
		want := fmt.Sprintf(wantFormat, projectPath)
		result := runConfigOK(t, "diff")
		if result.stdout != want {
			t.Errorf("`config diff` output changed.\n got:\n%s\nwant:\n%s", result.stdout, fmt.Sprintf(want, projectPath))
		}
		if strings.Contains(result.stdout, "recommended") || strings.Contains(result.stdout, "writes to:") {
			t.Errorf("the compaction surface's vocabulary leaked into `config diff`:\n%s", result.stdout)
		}
	})

	t.Run("`late config sync` prints exactly what it printed before", func(t *testing.T) {
		_, projectPath := syncFixture(t,
			`{"enabled_tools":{"bash":true},"compaction-mode":"enabled","theme":"gruvbox"}`,
			`{"enabled_tools":{"bash":true},"compaction-mode":"shadow","theme":"gruvbox"}`)

		// sync's preview IS diff's table plus sync's own two lines, and it keeps
		// its OWN destination line — `destination:`, which the compaction
		// `writes to:` line is modelled on and must not replace.
		const wantFormat = "changes: user -> project (%[1]s)\n" +
			"  compaction-mode  shadow  ->  enabled  # change\n" +
			"1 change(s)\n" +
			"destination: %[1]s (durable)\n" +
			"git: NOT ignored — add it to .git/info/exclude: echo '.late/podman-config.json' >> .git/info/exclude\n" +
			"re-run with --apply to write\n"
		want := fmt.Sprintf(wantFormat, projectPath)
		result := runConfigOK(t, "sync")
		if result.stdout != want {
			t.Errorf("`config sync` output changed.\n got:\n%s\nwant:\n%s", result.stdout, fmt.Sprintf(want, projectPath))
		}
		if strings.Contains(result.stdout, "recommended") {
			t.Errorf("the compaction surface's vocabulary leaked into `config sync`:\n%s", result.stdout)
		}
	})
}

// TestCompactionAssessAndApplyPrintIdenticalPlanBlocks is the no-drift rule,
// asserted as bytes rather than as a shared-call claim: the block assess prints
// while the user is still deciding is the block apply prints above the write,
// destination line included. They run against ONE fixture — assess first, which
// is then proven to have left the tree alone, so the plan apply prints and writes
// is provably the plan assess described.
func TestCompactionAssessAndApplyPrintIdenticalPlanBlocks(t *testing.T) {
	f := newPlanWriteFixture(t, setupApplyOriginal)
	env := f.durableHost()

	var assessOut, assessErr bytes.Buffer
	if code := runCompactionAssess(&assessOut, &assessErr, env, setupApplyAssessment(), shadowResolved(), false, false); code != 0 {
		t.Fatalf("assess exit code = %d\nstdout:\n%s\nstderr:\n%s", code, assessOut.String(), assessErr.String())
	}
	f.assertNothingTouchedDisk(t)

	var applyOut, applyErr bytes.Buffer
	if code := runCompactionSetupApply(&applyOut, &applyErr, env, shadowResolved(), setupApplyAssessment(), false, false); code != 0 {
		t.Fatalf("apply exit code = %d\nstdout:\n%s\nstderr:\n%s", code, applyOut.String(), applyErr.String())
	}

	assessBlock := planBlockOfAssess(t, assessOut.String())
	applyBlock := planBlockOfApply(t, applyOut.String())

	if !strings.HasPrefix(assessBlock, "writes to: ") || !strings.HasPrefix(applyBlock, "writes to: ") {
		t.Errorf("both blocks must OPEN with the destination line:\nassess:\n%s\napply:\n%s", assessBlock, applyBlock)
	}
	if assessBlock != applyBlock {
		t.Errorf("the assess preview and the apply preview must be byte-identical.\nassess:\n%s\napply:\n%s", assessBlock, applyBlock)
	}
}

// planBlockOfAssess cuts the plan block out of an assess report: from the
// destination line to the "read-only:" sentence that closes the report.
func planBlockOfAssess(t *testing.T, out string) string {
	t.Helper()
	start := strings.Index(out, "writes to: ")
	if start < 0 {
		t.Fatalf("no `writes to:` line in:\n%s", out)
	}
	end := strings.Index(out, "read-only: nothing was written")
	if end < start {
		t.Fatalf("the report does not end with its read-only sentence:\n%s", out)
	}
	return out[start:end]
}

// planBlockOfApply cuts the same block out of an apply run. The block ENDS where
// the assessment's WARNINGS block begins: apply repeats the warnings under the
// plan (assess prints them inside its report), so the two surfaces are only
// comparable up to the plan's own last line — advisories and refusals included.
// Cutting on the blank line that introduces WARNINGS rather than on the "wrote"
// sentence is what keeps this test about the PLAN; the warnings have their own
// byte-identity assertion in
// TestRunCompactionSetupApplyEchoesTheAssessmentWarnings.
func planBlockOfApply(t *testing.T, out string) string {
	t.Helper()
	if !strings.HasPrefix(out, "writes to: ") {
		t.Fatalf("an apply must open with the destination line:\n%s", out)
	}
	end := strings.Index(out, "\nWARNINGS\n")
	if end < 0 {
		t.Fatalf("an apply must echo the assessment's WARNINGS block after the plan:\n%s", out)
	}
	return out[:end]
}

// TestRunCompactionSetupApplyRefusesEvidenceItCannotCarry is defect #F1 and
// defect #F2 at the runner: the plan preview prints, and the write does not
// happen — exit 1, the destination byte-identical, no `.bak`, and (in JSON) the
// `refused`/`applied` pair a CI job branches on. Before this gate all three
// assessments below exited 0 with keys on disk, because every refusal the matrix
// knew about was about the DESTINATION and none about the evidence.
func TestRunCompactionSetupApplyRefusesEvidenceItCannotCarry(t *testing.T) {
	tests := []struct {
		name string
		// mutate is the ONE thing that makes this run's evidence unusable.
		mutate func(*compaction.Assessment)
		// knobs defaults to shadowResolved(); offline overrides the backend.
		knobs func() resolvedCompactionKnobs
		// want is a phrase the refusal must carry, on both stdout (as the
		// planner's line) and stderr (as the sentence that stopped the write).
		want string
	}{
		{
			name: "flat-half scorer",
			mutate: func(a *compaction.Assessment) {
				a.Spread = compaction.ScoreSpread{Samples: 140, Min: 0.5, Max: 0.5, Mean: 0.5, FlatHalf: true}
			},
			knobs: shadowResolved,
			want:  "--mode static",
		},
		{
			name: "clamped scorer",
			mutate: func(a *compaction.Assessment) {
				a.Spread = compaction.ScoreSpread{Samples: 140, Min: 0.05, Max: 0.95, Mean: 0.5, Clamped: true}
			},
			knobs: shadowResolved,
			want:  "top_logprobs",
		},
		{
			name: "degenerate scorer",
			mutate: func(a *compaction.Assessment) {
				a.Spread = compaction.ScoreSpread{Samples: 140, Min: 0.44, Max: 0.445, Mean: 0.44, Degenerate: true}
			},
			knobs: shadowResolved,
			want:  "degenerate",
		},
		{
			name:   "sufficiency blocked",
			mutate: func(a *compaction.Assessment) { a.Sufficiency = compaction.VerdictBlocked },
			knobs:  shadowResolved,
			want:   "blocked",
		},
		{
			name:   "the scripted offline scorer",
			mutate: func(*compaction.Assessment) {},
			knobs: func() resolvedCompactionKnobs {
				k := shadowResolved()
				k.backend = appconfig.CompactionBackendOffline
				return k
			},
			want: "offline",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := setupApplyAssessment()
			tc.mutate(&a)
			// The engine's own caveats, so this is the shape a real refusing run
			// has: verdict, warnings, and a threshold the warnings undercut.
			a.Warnings = []string{
				"score spread is flat at 0.5 — the gateway is running --mode static, which answers with a constant: this is a wiring check only and says nothing about relevance (Step 3.3)",
				"calibration needs expand/hit outcomes, which only exist in enabled mode (or in a -calibrate-samples file): a shadow-only log can never calibrate (Step 4.4)",
			}

			t.Run("text mode exits 1 and leaves the tree alone", func(t *testing.T) {
				f := newPlanWriteFixture(t, setupApplyOriginal)
				var out, errOut bytes.Buffer

				if code := runCompactionSetupApply(&out, &errOut, f.durableHost(), tc.knobs(), a, false, false); code != 1 {
					t.Fatalf("exit code = %d, want 1: an assessment that disowns its own numbers must not be able to exit 0\nstdout:\n%s\nstderr:\n%s",
						code, out.String(), errOut.String())
				}
				stdout, stderr := out.String(), errOut.String()

				// THE PREVIEW IS NOT SUPPRESSED. What WOULD have been written is on
				// screen above the refusal — the reader has to see the 13 rows to
				// understand what was stopped.
				if !strings.Contains(stdout, "13 change(s)") {
					t.Errorf("the plan must still be printed before the refusal, got:\n%s", stdout)
				}
				if !strings.Contains(stdout, "refusal: refusing to write ") || !strings.Contains(stdout, planKeyThreshold) {
					t.Errorf("stdout must carry the planner's own refusal line naming %s, got:\n%s", planKeyThreshold, stdout)
				}
				// And the refusal is what the run reports, with the planner's reason
				// quoted rather than a generic "refused".
				if !strings.Contains(stderr, "refused:") || !strings.Contains(stderr, tc.want) {
					t.Errorf("stderr must say refused: and carry %q, got:\n%s", tc.want, stderr)
				}
				// Nothing was written, nothing was backed up, nothing appeared.
				f.assertNothingTouchedDisk(t)
			})

			t.Run("json mode says refused and not applied", func(t *testing.T) {
				f := newPlanWriteFixture(t, setupApplyOriginal)
				var out, errOut bytes.Buffer

				if code := runCompactionSetupApply(&out, &errOut, f.durableHost(), tc.knobs(), a, false, true); code != 1 {
					t.Fatalf("exit code = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
				}
				top := assessJSONSoleDocument(t, out.String())
				facts := assessJSONReadApply(t, top)
				if !facts.Refused {
					t.Errorf("refused = false; a CI job reading this document sees a run that wrote nothing as one that merely had nothing to write: %+v", facts)
				}
				if facts.Applied {
					t.Errorf("applied = true while nothing was written: %+v", facts)
				}
				if facts.Backup != "" {
					t.Errorf("apply.backup = %q, want \"\" (a refusal takes no backup)", facts.Backup)
				}
				// The refusal sentence is in the document, not just on stderr: the
				// job that gets exit 1 needs to log WHY without scraping a pipe.
				applyObj := assessJSONObj(t, top["apply"], "apply")
				var lines []string
				if err := json.Unmarshal(applyObj["refusals"], &lines); err != nil || len(lines) == 0 {
					t.Errorf("apply.refusals must carry the planner's evidence refusal, got %s (err %v)", applyObj["refusals"], err)
				}
				// `assessment.warnings` is the SAME evidence in the engine's own
				// words — it is part of compaction.Assessment verbatim, which is why
				// the text path prints it instead of re-stating it, and why the JSON
				// path needs no new key.
				assessmentObj := assessJSONObj(t, top["assessment"], "assessment")
				if _, ok := assessmentObj["warnings"]; !ok {
					t.Errorf("assessment.warnings must be in the document (the engine's caveats are the other half of this refusal): %s", top["assessment"])
				}
				f.assertNothingTouchedDisk(t)
			})
		})
	}
}

// TestRunCompactionSetupApplyEchoesTheAssessmentWarnings is the second half of
// defect #F1's fix: the caveats used to live only in the assess report, so the
// run that actually committed a threshold printed a plan, a success line and no
// warning — the one moment the warnings were load-bearing was the one moment
// nothing said them. The block must be the SAME bytes the assess path prints
// (single-sourced renderer, not a paraphrase), and the reworded offline advisory
// must claim only what this run can know.
func TestRunCompactionSetupApplyEchoesTheAssessmentWarnings(t *testing.T) {
	// Warnings an assessment carries while still being perfectly writable: a thin
	// ledger and a shadow-mode honesty note. Neither is a refusal (see
	// TestBuildPlanThinEvidenceStillAppliesItsFallback), which is exactly why they
	// have to reach the applying run's output.
	warnings := []string{
		"shadow log has only 14 admit decisions — below the 25 needed to pick a threshold (Step 3.4 asks for at least a few dozen admit lines, ideally across multiple tools): keep working in shadow mode and re-assess",
		"in shadow mode `still missed` and `false-negative rate` are always 0 because NOTHING was relocated — 0.0% is not evidence that a high threshold like 0.65 is lossless (Step 3.4)",
	}
	warned := func() compaction.Assessment {
		a := setupApplyAssessment()
		a.Warnings = warnings
		return a
	}

	t.Run("apply prints the warnings and still writes", func(t *testing.T) {
		f := newPlanWriteFixture(t, setupApplyOriginal)
		var out, errOut bytes.Buffer

		if code := runCompactionSetupApply(&out, &errOut, f.durableHost(), shadowResolved(), warned(), false, false); code != 0 {
			t.Fatalf("exit code = %d, want 0 (a warning is not a refusal)\nstdout:\n%s\nstderr:\n%s",
				code, out.String(), errOut.String())
		}
		stdout := out.String()
		body := assessSection(t, stdout, "WARNINGS")
		for i, want := range warnings {
			if !strings.Contains(body, want) {
				t.Errorf("warning %d must be printed verbatim on the apply path:\n%s\nin:\n%s", i, want, stdout)
			}
		}
		// Ordering: the warnings belong to the plan, so they land between the plan
		// and the receipt — visible before the write and in the log afterwards.
		if strings.Index(stdout, "13 change(s)") > strings.Index(stdout, "WARNINGS\n") {
			t.Errorf("WARNINGS must come after the plan table:\n%s", stdout)
		}
		if strings.Index(stdout, "WARNINGS\n") > strings.Index(stdout, "wrote 13 change(s) to ") {
			t.Errorf("WARNINGS must come BEFORE the write line, not buried under the footer:\n%s", stdout)
		}
	})

	t.Run("assess and apply print byte-identical warning blocks", func(t *testing.T) {
		var assessOut, applyOut, errOut bytes.Buffer
		f := newPlanWriteFixture(t, setupApplyOriginal)
		if code := runCompactionAssess(&assessOut, &errOut, f.durableHost(), warned(), shadowResolved(), false, false); code != 0 {
			t.Fatalf("assess exit code = %d:\n%s", code, errOut.String())
		}
		if code := runCompactionSetupApply(&applyOut, &errOut, f.durableHost(), shadowResolved(), warned(), false, false); code != 0 {
			t.Fatalf("apply exit code = %d:\n%s", code, errOut.String())
		}
		assessBlock := assessSection(t, assessOut.String(), "WARNINGS")
		applyBlock := assessSection(t, applyOut.String(), "WARNINGS")
		if assessBlock != applyBlock {
			t.Errorf("the two surfaces word the same warnings differently — one renderer, not two.\nassess:\n%q\napply:\n%q", assessBlock, applyBlock)
		}

		// "none" is a block too: an assessment with nothing to warn about must not
		// make the applying run look like it skipped a section.
		var quiet, quietErr bytes.Buffer
		if code := runCompactionSetupApply(&quiet, &quietErr, f.durableHost(), shadowResolved(), setupApplyAssessment(), false, false); code != 0 {
			t.Fatalf("apply exit code = %d:\n%s", code, quietErr.String())
		}
		if body := assessSection(t, quiet.String(), "WARNINGS"); body != "none" {
			t.Errorf("an assessment with no warnings must print %q, got %q", "none", body)
		}
	})

	t.Run("the offline advisory says what is known, not who wrote the log", func(t *testing.T) {
		knobs := shadowResolved()
		knobs.backend = appconfig.CompactionBackendOffline

		f := newPlanWriteFixture(t, setupApplyOriginal)
		var out, errOut bytes.Buffer
		// Refused (the gate), and the advisories print anyway: this is the run
		// whose output has to explain the refusal in the plan's own notes.
		if code := runCompactionSetupApply(&out, &errOut, f.durableHost(), knobs, setupApplyAssessment(), false, false); code != 1 {
			t.Fatalf("exit code = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
		}
		stdout := out.String()
		if !strings.Contains(stdout, "advisory: the scorer in force for THIS run is the scripted offline scorer") {
			t.Errorf("the offline advisory must name the scorer IN FORCE, got:\n%s", stdout)
		}
		// FINDING #F2's over-claim, verbatim from the wording this replaced: the
		// log may predate the config that selects the scripted scorer, so no run
		// may assert whose scores are in the file.
		for _, banned := range []string{"was produced by the scripted", "the shadow log was produced by"} {
			if strings.Contains(stdout, banned) {
				t.Errorf("the advisory must not claim the LOG was written by the scripted scorer (%q found):\n%s", banned, stdout)
			}
		}
	})
}

// --- the dispatch: runCompactionSetupCLI + runCompactionSetup ---------------
//
// main() never runs under `go test`, so everything the compaction setup flags
// mean is decided behind runCompactionSetupCLI and pinned here: that an invalid
// combination is answered before anything is read, that the three modes print
// what they promise, that the log is read ONCE per run, and — in
// TestCompactionSetupDispatchOrderInMain, which reads main.go the way
// TestCompactionSetupFlagsDeclaredInMain reads its registrations — that main's
// ONE dispatch block sits where the behaviour depends on it sitting.

// stubCompactionAssess swaps the compactionAssess seam for a counting wrapper
// that returns `a` and never touches a disk or a home directory. Tests restore
// the seam through t.Cleanup, so a leaked counter cannot poison a later case.
func stubCompactionAssess(t *testing.T, a compaction.Assessment, err error) *struct{ calls int } {
	t.Helper()
	counter := &struct{ calls int }{}
	original := compactionAssess
	compactionAssess = func(shadowPath, backendName, currentMode string, candidates []float64, maxLoss float64, minUsed int) (compaction.Assessment, error) {
		counter.calls++
		return a, err
	}
	t.Cleanup(func() { compactionAssess = original })
	return counter
}

// forceCompactionSetupTTY pins the ONE terminal probe (interactiveTerminal-
// Available, config_menu.go) for one test, since `go test` runs with pipes on
// both ends and the suite must cover both answers. It overrides the shared
// predicate rather than a compaction-local copy — the whole point of sharing it
// is that a test of the menu and a test of -compaction-setup cannot then
// disagree about whether a run can be asked a question. The seam lives in
// config_menu_test.go, next to the predicate itself.
func forceCompactionSetupTTY(t *testing.T, tty bool) {
	t.Helper()
	forceInteractiveTerminal(t, tty)
}

// settledAssessment is a compactionAssessment that already holds its answer: what
// the dispatch would hand runCompactionSetup for a route that measured. Tests that
// call a runner directly use it instead of onceCompactionAssess because the seam
// they are counting is the stub above — a closure that went through it would make
// "the runner read the log behind its back" and "the closure measured" the same
// indistinguishable number.
func settledAssessment(a compaction.Assessment, err error) compactionAssessment {
	return func() (compaction.Assessment, error) { return a, err }
}

// menuLaunch is one recorded call of the configMenuLauncher seam: everything the
// caller handed the menu, so "which step", "which knobs" and "which layer" are
// asserted facts rather than guesses.
type menuLaunch struct {
	out   io.Writer
	errIO io.Writer
	env   configenv.Environment
	start configMenuStep
	knobs *resolvedCompactionKnobs
	// useProject is the destination the caller handed the menu. It is recorded
	// because the flag that sets it is validated on this side of the seam and
	// consumed on the other: a launcher call that dropped it would exit 0 and
	// write the user's file, and nothing else here could see that.
	useProject bool
}

// menuLauncherStub is a recorder with a fixed exit code.
type menuLauncherStub struct{ calls []menuLaunch }

// stubConfigMenuLauncher swaps the ONE interactive-program seam (config_menu.go)
// for a recorder and restores it afterwards. Nothing here starts a program:
// under `go test` both stdio ends are pipes, so the real launcher could not draw
// even with the terminal probe pinned true, and what the setup route owes is the
// CALL — the step it opens, the knobs it passes and the layer it plans against —
// while what the menu does once it is running is config_menu_test.go's business.
func stubConfigMenuLauncher(t *testing.T, code int) *menuLauncherStub {
	t.Helper()
	stub := &menuLauncherStub{}
	original := configMenuLauncher
	configMenuLauncher = func(out, errOut io.Writer, env configenv.Environment, start configMenuStep, knobs *resolvedCompactionKnobs, useProject bool) int {
		stub.calls = append(stub.calls, menuLaunch{out: out, errIO: errOut, env: env, start: start, knobs: knobs, useProject: useProject})
		return code
	}
	t.Cleanup(func() { configMenuLauncher = original })
	return stub
}

// setupProblemLines returns the "Error: " lines a usage refusal printed.
func setupProblemLines(t *testing.T, stderr string) []string {
	t.Helper()
	var lines []string
	for _, line := range strings.Split(stderr, "\n") {
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "Error: ") {
			t.Errorf("a usage problem must be printed as one \"Error: …\" line, got %q", line)
			continue
		}
		lines = append(lines, line)
	}
	return lines
}

// TestRunCompactionSetupCLIUsageErrorsIsExit2 walks all 32 combinations of the
// five flags: every one the validator rejects returns 2 with one Error line per
// problem (each naming a flag the run actually passed), prints no report, and
// never reads the shadow log — an ambiguous command line has no measurement to
// make. Every combination the validator accepts returns something other than 2.
func TestRunCompactionSetupCLIUsageErrorsIsExit2(t *testing.T) {
	forceCompactionSetupTTY(t, false)
	counter := stubCompactionAssess(t, noChangeAssessment(), nil)

	f := newPlanWriteFixture(t, setupApplyOriginal)
	env := f.environment(configenv.ReadOnlyMount, true)

	for bits := 0; bits < 32; bits++ {
		flags := setupFlagsFor(bits)
		label := setupFlagsLabel(bits)
		if !flags.requested() {
			continue // the empty set is main.go's cue not to call at all
		}

		var out, errOut bytes.Buffer
		before := counter.calls
		code := runCompactionSetupCLI(&out, &errOut, env, flags, shadowResolved(), math.NaN(), 0)
		problems := validateCompactionSetupFlags(flags)

		if len(problems) > 0 {
			if code != 2 {
				t.Errorf("%s: exit code = %d, want 2 (usage)", label, code)
			}
			if out.String() != "" {
				t.Errorf("%s: an invalid command line must print no report, got:\n%s", label, out.String())
			}
			lines := setupProblemLines(t, errOut.String())
			if len(lines) != len(problems) {
				t.Errorf("%s: printed %d problem line(s), want %d:\n%s", label, len(lines), len(problems), errOut.String())
			}
			for _, line := range lines {
				if !namesAnySetFlag(line, flags) {
					t.Errorf("%s: problem %q names no flag that was passed", label, line)
				}
			}
			if counter.calls != before {
				t.Fatalf("%s: the assessment ran %d time(s) for this combination; an ambiguous command line must be answered BEFORE anything is measured", label, counter.calls-before)
			}
			continue
		}

		if code == 2 {
			t.Errorf("%s: a valid combination returned 2 (usage); stderr:\n%s", label, errOut.String())
		}
	}
	f.assertNothingTouchedDisk(t)
}

// TestRunCompactionSetupCLIRoutesTheThreeModes pins each route against a REAL
// destination fixture: the report, the refusal, and the terminal note are the
// three things a user of these flags can observe, and each one is checked
// together with "and the disk is exactly as it was" wherever the mode owes
// nothing to it.
func TestRunCompactionSetupCLIRoutesTheThreeModes(t *testing.T) {
	stub := func(t *testing.T) {
		t.Helper()
		stubCompactionAssess(t, setupApplyAssessment(), nil)
	}

	t.Run("assess prints the report and the plan, exits 0, writes nothing", func(t *testing.T) {
		stub(t)
		f := newPlanWriteFixture(t, `{"compaction-mode":"shadow","compaction-threshold":0.35,"compaction-retrieval":true}`)
		env := f.durableHost()
		var out, errOut bytes.Buffer

		code := runCompactionSetupCLI(&out, &errOut, env, compactionSetupFlags{assess: true}, shadowResolved(), math.NaN(), 0)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
		}
		if errOut.String() != "" {
			t.Errorf("stderr = %q, want nothing", errOut.String())
		}
		if !strings.HasPrefix(out.String(), "COMPACTION ASSESSMENT\nbackend: gateway\ncurrent mode: shadow\n") {
			t.Errorf("assess must print the assess header, got:\n%s", out.String())
		}
		for _, heading := range assessReportHeadings {
			if !strings.Contains(out.String(), heading+"\n") {
				t.Errorf("missing report section %q in:\n%s", heading, out.String())
			}
		}
		if !strings.Contains(out.String(), "WOULD CHANGE") || !strings.Contains(out.String(), "read-only: nothing was written") {
			t.Errorf("assess must print the plan it would write and say it wrote nothing:\n%s", out.String())
		}
		f.assertNothingTouchedDisk(t)
	})

	t.Run("assess-json prints the document alone", func(t *testing.T) {
		stub(t)
		f := newPlanWriteFixture(t, `{"compaction-mode":"shadow","compaction-threshold":0.35}`)
		env := f.durableHost()
		var out, errOut bytes.Buffer

		code := runCompactionSetupCLI(&out, &errOut, env, compactionSetupFlags{assess: true, assessJSON: true}, shadowResolved(), math.NaN(), 0)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
		}
		// Parsing ALL of stdout proves the JSON flag rode along: the report
		// alone is the artefact, so a stray banner would make it unparseable.
		if top := assessJSONTop(t, out.String()); top["schema_version"] == nil {
			t.Errorf("no schema_version in:\n%s", out.String())
		}
		f.assertNothingTouchedDisk(t)
	})

	t.Run("apply-json writes AND prints the document alone", func(t *testing.T) {
		stub(t)
		f := newPlanWriteFixture(t, setupApplyOriginal)
		env := f.durableHost()
		var out, errOut bytes.Buffer

		code := runCompactionSetupCLI(&out, &errOut, env, compactionSetupFlags{apply: true, assessJSON: true}, shadowResolved(), math.NaN(), 0)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
		}
		// The validator let the pairing through AND the dispatch forwarded the
		// format to the applying route: one document, and the write behind it.
		top := assessJSONSoleDocument(t, out.String())
		if facts := assessJSONReadApply(t, top); !facts.Applied || facts.Path != f.configPath {
			t.Errorf("apply.report = %+v, want applied=true at %q", facts, f.configPath)
		}
		reloaded := readWrittenPlanConfig(t, f.configPath)
		assertWrittenPlanConfigReadsBack(t, reloaded)
	})

	t.Run("apply-json against a destination that cannot persist exits 1 with the document", func(t *testing.T) {
		stub(t)
		f := newPlanWriteFixture(t, setupApplyOriginal)
		env := f.environment(configenv.ReadOnlyMount, true)
		var out, errOut bytes.Buffer

		code := runCompactionSetupCLI(&out, &errOut, env, compactionSetupFlags{apply: true, assessJSON: true}, shadowResolved(), math.NaN(), 0)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1 (the destination cannot keep the bytes)\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
		}
		top := assessJSONSoleDocument(t, out.String())
		if facts := assessJSONReadApply(t, top); facts.Applied || !facts.Refused {
			t.Errorf("apply.report = %+v, want applied=false refused=true", facts)
		}
		if !strings.Contains(errOut.String(), "refused:") {
			t.Errorf("stderr must say the write was refused, got %q", errOut.String())
		}
		f.assertNothingTouchedDisk(t)
	})

	t.Run("apply against a destination that cannot persist exits 1 and touches nothing", func(t *testing.T) {
		stub(t)
		f := newPlanWriteFixture(t, setupApplyOriginal)
		probe := filepath.Join(f.configDir, "probe-is-writable")
		if err := os.WriteFile(probe, []byte("writable"), 0o600); err != nil {
			t.Fatalf("the fixture's config dir is not writable, so the refusal below would prove nothing: %v", err)
		}
		if err := os.Remove(probe); err != nil {
			t.Fatalf("Remove(%s): %v", probe, err)
		}

		env := f.environment(configenv.ReadOnlyMount, true)
		var out, errOut bytes.Buffer

		code := runCompactionSetupCLI(&out, &errOut, env, compactionSetupFlags{apply: true}, shadowResolved(), math.NaN(), 0)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1 (the destination cannot keep the bytes)\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
		}
		if !strings.Contains(errOut.String(), "refused:") {
			t.Errorf("stderr must say the write was refused, got %q", errOut.String())
		}
		// The apply route, not the assess route: the plan is printed and the
		// run says nothing about being read-only.
		if !strings.Contains(out.String(), "13 change(s)") {
			t.Errorf("the plan must be printed before the refusal, got:\n%s", out.String())
		}
		f.assertNothingTouchedDisk(t)
	})

	t.Run("setup without a terminal says so and prints the assess report", func(t *testing.T) {
		stub(t)
		forceCompactionSetupTTY(t, false)
		f := newPlanWriteFixture(t, setupApplyOriginal)
		env := f.durableHost()
		var out, errOut bytes.Buffer

		code := runCompactionSetupCLI(&out, &errOut, env, compactionSetupFlags{setup: true}, shadowResolved(), math.NaN(), 0)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (nothing was asked for and nothing could fail)\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
		}
		stdout := out.String()
		if !strings.Contains(stdout, "terminal") {
			t.Errorf("the run must say plainly that the menu needs a terminal, got:\n%s", stdout)
		}
		for _, command := range []string{"-compaction-assess", "-compaction-setup-apply"} {
			if !strings.Contains(stdout, command) {
				t.Errorf("the note must name the command that does the work today (%s), got:\n%s", command, stdout)
			}
		}
		// And it still delivers the half of -compaction-setup that exists.
		if !strings.Contains(stdout, "COMPACTION ASSESSMENT") || !strings.Contains(stdout, "WOULD CHANGE") {
			t.Errorf("setup must fall back to the read-only assess report, got:\n%s", stdout)
		}
		if strings.Contains(stdout, "wrote ") || strings.Contains(stdout, "backup:") {
			t.Errorf("setup must not claim a write, got:\n%s", stdout)
		}
		f.assertNothingTouchedDisk(t)
	})

	t.Run("setup with a terminal runs the menu and prints no report itself", func(t *testing.T) {
		stub(t)
		forceCompactionSetupTTY(t, true)
		// The real launcher would start a Bubble Tea program against two pipes.
		// Recorded instead, because with a terminal the menu IS the run: what
		// this function owes is the call and nothing on stdout.
		launcher := stubConfigMenuLauncher(t, 0)
		f := newPlanWriteFixture(t, setupApplyOriginal)
		env := f.durableHost()
		var out, errOut bytes.Buffer

		code := runCompactionSetupCLI(&out, &errOut, env, compactionSetupFlags{setup: true}, shadowResolved(), math.NaN(), 0)
		if code != 0 {
			t.Fatalf("exit code = %d, want 0 (the menu ran and quit cleanly)\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
		}
		if len(launcher.calls) != 1 {
			t.Fatalf("configMenuLauncher called %d time(s), want exactly 1", len(launcher.calls))
		}
		stdout := out.String()
		// ONE interactive surface means one report on screen. The menu draws its
		// own, clipped to its frame, so a second copy printed to stdout behind it
		// would be the same measurement twice with nobody to tell them apart.
		if stdout != "" {
			t.Errorf("with a terminal the menu owns the screen; setup printed:\n%s", stdout)
		}
		if errOut.String() != "" {
			t.Errorf("stderr = %q, want nothing", errOut.String())
		}
		for _, forbidden := range []string{"wrote ", "backup:", "confirmed"} {
			if strings.Contains(stdout, forbidden) {
				t.Errorf("setup must claim no write and no confirmation (%q):\n%s", forbidden, stdout)
			}
		}
		f.assertNothingTouchedDisk(t)
	})

	t.Run("an assessment that cannot be computed exits 1 and prints no report", func(t *testing.T) {
		stubCompactionAssess(t, compaction.Assessment{}, errors.New("stat /tmp/x: permission denied"))
		forceCompactionSetupTTY(t, false)
		f := newPlanWriteFixture(t, setupApplyOriginal)
		env := f.durableHost()
		var out, errOut bytes.Buffer

		code := runCompactionSetupCLI(&out, &errOut, env, compactionSetupFlags{assess: true}, shadowResolved(), math.NaN(), 0)
		if code != 1 {
			t.Fatalf("exit code = %d, want 1 (every section would otherwise print zeros that read like findings)", code)
		}
		if out.String() != "" {
			t.Errorf("no report may be printed without an assessment, got:\n%s", out.String())
		}
		if !strings.Contains(errOut.String(), "assessment") || !strings.Contains(errOut.String(), "permission denied") {
			t.Errorf("stderr must name the failure verbatim, got %q", errOut.String())
		}
		f.assertNothingTouchedDisk(t)
	})
}

// --- N17: `-compaction-setup` opens the interactive menu -------------------
//
// With a terminal the menu IS the run, so what this function owes is the CALL it
// makes: the Compaction step, the knobs THIS run resolved, the caller's own
// writers, the menu's exit code — and nothing printed to stdout behind the
// program, because a report printed there is the same measurement the menu is
// about to draw, twice, with nothing to tell the two apart.
// Without a terminal it owes the fallback it has always owed, and it must not
// start a program nobody is in a position to answer.

// setupKnobsFromAFlaggedRun is what main.go hands the dispatch when the command
// line named a compaction knob and the environment cannot score: BOTH fields a
// plain `late config` session leaves nil are set, which is what makes the
// pass-through assertions below non-vacuous — a launcher that re-derived the
// knobs from config.json alone could not produce either of them.
func setupKnobsFromAFlaggedRun() resolvedCompactionKnobs {
	knobs := shadowResolved()
	knobs.flagOverrides = []string{"compaction-mode"}
	knobs.backendErr = errors.New("no logprob server reachable at JEV_GATEWAY_URL")
	return knobs
}

func TestRunCompactionSetupWithATerminalLaunchesTheMenuAtTheCompactionStep(t *testing.T) {
	const menuExitCode = 3 // deliberately non-zero: a swallowed exit code must not pass
	forceCompactionSetupTTY(t, true)
	stubCompactionAssess(t, setupApplyAssessment(), nil)
	launcher := stubConfigMenuLauncher(t, menuExitCode)

	f := newPlanWriteFixture(t, setupApplyOriginal)
	env := f.durableHost()
	knobs := setupKnobsFromAFlaggedRun()

	var out, errOut bytes.Buffer
	code := runCompactionSetup(&out, &errOut, env, knobs, settledAssessment(setupApplyAssessment(), nil), false)

	// main() exits with what the dispatch returns, so the menu's verdict is the
	// run's: a menu that died must not be reported as a setup that finished.
	if code != menuExitCode {
		t.Errorf("exit code = %d, want the launcher's %d", code, menuExitCode)
	}
	if len(launcher.calls) != 1 {
		t.Fatalf("configMenuLauncher called %d time(s), want exactly 1", len(launcher.calls))
	}
	got := launcher.calls[0]

	if got.start != configStepCompaction {
		t.Errorf("the menu was opened at step %d, want configStepCompaction (%d)", got.start, configStepCompaction)
	}
	if !reflect.DeepEqual(got.env, env) {
		t.Errorf("the menu was handed environment %+v, want the one this run resolved: %+v", got.env, env)
	}
	if got.out != io.Writer(&out) || got.errIO != io.Writer(&errOut) {
		t.Error("the menu must draw on the writers this run was given, not on os.Stdout")
	}

	// THE PASS-THROUGH, which is the whole reason the seam carries knobs at all.
	if got.knobs == nil {
		t.Fatal("knobs = nil: the menu would re-derive them from the destination and drop this run's -compaction-mode override and backend failure")
	}
	if !reflect.DeepEqual(*got.knobs, knobs) {
		t.Errorf("knobs given to the menu = %+v, want this run's snapshot verbatim: %+v", *got.knobs, knobs)
	}
	if !reflect.DeepEqual(got.knobs.flagOverrides, []string{"compaction-mode"}) {
		t.Errorf("flagOverrides arrived as %#v, want the flag the command line actually passed", got.knobs.flagOverrides)
	}
	if got.knobs.backendErr == nil || !strings.Contains(got.knobs.backendErr.Error(), "JEV_GATEWAY_URL") {
		t.Errorf("backendErr arrived as %v; the menu must report the backend this run really got", got.knobs.backendErr)
	}

	// One interactive surface: setup itself prints nothing once the menu runs.
	if out.String() != "" {
		t.Errorf("with a terminal the menu owns the screen, but setup printed:\n%s", out.String())
	}
	if errOut.String() != "" {
		t.Errorf("stderr = %q, want nothing", errOut.String())
	}
	for _, marker := range []string{"COMPACTION ASSESSMENT", "SCORER HEALTH", "WOULD CHANGE"} {
		if n := strings.Count(out.String(), marker); n != 0 {
			t.Errorf("the assess report appeared %d time(s) in stdout (marker %q); the menu draws its own report, so printing it here would put it on screen twice", n, marker)
		}
	}
	f.assertNothingTouchedDisk(t)
}

// TestRunCompactionSetupPassesTheProjectSelectorToTheMenu is the destination
// thread, pinned from the dispatch rather than from the runner:
// -compaction-setup-project-config is VALIDATED here and CONSUMED inside the menu,
// so the one thing that can honour it is the launcher call. Dropping it there
// exits 0, opens the right step, prints a plausible plan — and writes
// ~/.config/late/config.json for a user who asked for their workspace file, which
// is the failure this whole flow exists to make impossible.
//
// It goes through runCompactionSetupCLI (not runCompactionSetup directly) so the
// flag has to survive every hop: parsed flags -> validator -> route -> runner ->
// launcher. Both states are pinned so the fix cannot arrive by making the selector
// mean nothing in either direction: the model opened WITHOUT it must still be a
// user-layer session.
func TestRunCompactionSetupPassesTheProjectSelectorToTheMenu(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags compactionSetupFlags
		// want is useProject; wantLayer and wantPath are what that has to resolve
		// to, spelled through compactionDestination and the fixture rather than
		// re-typed, so this asserts the SAME pair the apply runner resolves.
		want      bool
		wantLayer string
		wantPath  func(f *planWriteFixture) string
	}{
		{
			name:      "-compaction-setup -compaction-setup-project-config hands the project layer over",
			flags:     compactionSetupFlags{setup: true, projectConfig: true},
			want:      true,
			wantLayer: string(configenv.LayerProject),
			wantPath:  func(f *planWriteFixture) string { return f.projectPath },
		},
		{
			name:      "-compaction-setup alone still hands over the user layer",
			flags:     compactionSetupFlags{setup: true},
			want:      false,
			wantLayer: string(configenv.LayerUser),
			wantPath:  func(f *planWriteFixture) string { return f.configPath },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forceCompactionSetupTTY(t, true)
			stubCompactionAssess(t, setupApplyAssessment(), nil)
			launcher := stubConfigMenuLauncher(t, 0)
			f := newPlanWriteFixture(t, setupApplyOriginal)
			env := f.durableHost()

			var out, errOut bytes.Buffer
			code := runCompactionSetupCLI(&out, &errOut, env, tc.flags, setupKnobsFromAFlaggedRun(), math.NaN(), 0)
			if code != 0 {
				t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
			}
			if len(launcher.calls) != 1 {
				t.Fatalf("configMenuLauncher called %d time(s), want exactly 1", len(launcher.calls))
			}
			got := launcher.calls[0]

			if got.useProject != tc.want {
				t.Errorf("the menu was handed useProject=%v, want %v: the destination the command line selected is the destination the menu must plan against and write", got.useProject, tc.want)
			}
			if got.start != configStepCompaction {
				t.Errorf("the menu was opened at step %d, want configStepCompaction (%d)", got.start, configStepCompaction)
			}

			// The destination is one decision made in one place: the value the
			// launcher received resolves, through the shared helper, to the file
			// THIS run's environment says that layer is.
			layer, dest := compactionDestination(env, got.useProject)
			if layer != tc.wantLayer {
				t.Errorf("the launcher's destination resolves to the %q layer, want %q", layer, tc.wantLayer)
			}
			if dest != tc.wantPath(f) {
				t.Errorf("the launcher's destination is %q, want %q", dest, tc.wantPath(f))
			}

			// And the model the launcher would have run carries it into its header,
			// where the user reads it before deciding to press `y`.
			menu := newConfigMenuModel(got.env, got.start, got.knobs, got.useProject)
			if menu.useProject != tc.want {
				t.Errorf("the menu model carries useProject=%v, want %v", menu.useProject, tc.want)
			}
			if header := strings.SplitN(menu.View().Content, "\n", 2)[0]; !strings.Contains(header, tc.wantLayer+" layer") {
				t.Errorf("the step header must name the layer it plans against, got %q", header)
			}
			f.assertNothingTouchedDisk(t)
		})
	}
}

func TestRunCompactionSetupWithoutATerminalNeverLaunchesTheMenu(t *testing.T) {
	forceCompactionSetupTTY(t, false)
	counter := stubCompactionAssess(t, setupApplyAssessment(), nil)
	// A non-zero code would make an accidental launch obvious in the exit code;
	// the assertion below makes it obvious in the call log too.
	launcher := stubConfigMenuLauncher(t, 9)

	// An EMPTY fixture, so "gains no file" is the literal claim: the fallback
	// reads its destination by hand, and a fresh install must stay as empty as
	// it was found.
	f := newPlanWriteFixture(t, "")
	env := f.durableHost()
	knobs := setupKnobsFromAFlaggedRun()

	var out, errOut bytes.Buffer
	code := runCompactionSetup(&out, &errOut, env, knobs, settledAssessment(setupApplyAssessment(), nil), false)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0 (the report is what this run did, and it produced it)\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
	}
	if len(launcher.calls) != 0 {
		t.Fatalf("configMenuLauncher called %d time(s) with no terminal: a menu that cannot be answered must not be started", len(launcher.calls))
	}
	if errOut.String() != "" {
		t.Errorf("stderr = %q, want nothing", errOut.String())
	}
	// The measurement came from the closure the dispatch handed over, and this
	// test hands it a SETTLED one: so any call on the seam at all means the
	// fallback went to the log behind its own argument's back. The count is one
	// for the whole command either way — see
	// TestRunCompactionSetupCLIReadsTheLogAtMostOnce.
	if counter.calls != 0 {
		t.Errorf("the fallback read the shadow log %d time(s) instead of using the assessment it was handed", counter.calls)
	}

	stdout := out.String()
	if !strings.Contains(stdout, "terminal") {
		t.Errorf("the run must say plainly that the menu needs a terminal, got:\n%s", stdout)
	}
	for _, command := range []string{"-compaction-assess", "-compaction-setup-apply"} {
		if !strings.Contains(stdout, command) {
			t.Errorf("the note must name the command that does the work today (%s), got:\n%s", command, stdout)
		}
	}
	// And the fallback is the full read-only report, printed ONCE: nothing about
	// the menu being wired up now makes the honest report any less the point of
	// a run that cannot be asked a question.
	if !strings.HasPrefix(stdout, "COMPACTION SETUP\n") {
		t.Errorf("the fallback must open with its own heading, got:\n%s", stdout)
	}
	for _, heading := range assessReportHeadings {
		if n := strings.Count(stdout, heading+"\n"); n != 1 {
			t.Errorf("report section %q appeared %d time(s), want exactly 1:\n%s", heading, n, stdout)
		}
	}
	if n := strings.Count(stdout, "WOULD CHANGE"); n != 1 {
		t.Errorf("the plan block appeared %d time(s), want 1:\n%s", n, stdout)
	}
	if !strings.Contains(stdout, "read-only: nothing was written") {
		t.Errorf("the fallback must say it wrote nothing:\n%s", stdout)
	}
	for _, forbidden := range []string{"wrote ", "backup:", "confirmed"} {
		if strings.Contains(stdout, forbidden) {
			t.Errorf("the fallback must claim no write and no confirmation (%q):\n%s", forbidden, stdout)
		}
	}
	f.assertNothingTouchedDisk(t)
}

// TestRunCompactionSetupCLIReadsTheLogAtMostOnce is the single-measurement pin,
// stated as the invariant that is actually worth pinning: AT MOST ONE read of the
// shadow log per command, on every route.
//
// "Exactly once" was the old claim, and it was wrong in the interesting
// direction: it was satisfied by a dispatch that measured up front for a menu
// run, which read the same (potentially hundreds-of-megabytes) log twice — once
// here, once inside the menu's own command — and threw the first answer away.
// Laziness is what the setup route owes:
//
//   - assess, apply: one read, because the report or the write IS the measurement;
//   - setup WITH a terminal: ZERO reads at this seam. The menu measures for
//     itself, and the case drives exactly what that program does first
//     (newConfigMenuModel + its Init command) to show the whole command still
//     costs exactly one read — one for the command, and zero thrown away;
//   - setup WITHOUT a terminal: one read, because the fallback report IS the
//     measurement, and it is printed once.
//
// The marker assertions stay for the routes that print: a second assessment would
// print a second report, which is the same double-read seen from stdout.
func TestRunCompactionSetupCLIReadsTheLogAtMostOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		// marker is a string exactly ONE report carries: the text section in
		// the human format, the schema line in the JSON one. An assessment
		// computed twice would print either of them twice.
		marker string
		flags  compactionSetupFlags
		// tty is the terminal answer this route is taken with, and wantCLI is how
		// many times the CLI layer itself may read the log under it.
		tty     bool
		wantCLI int
	}{
		{"assess", "SCORER HEALTH", compactionSetupFlags{assess: true}, false, 1},
		{"assess-json", `"schema_version": 1`, compactionSetupFlags{assess: true, assessJSON: true}, false, 1},
		{"setup without a terminal (the fallback report)", "SCORER HEALTH", compactionSetupFlags{setup: true}, false, 1},
		{"setup with a terminal (the menu measures)", "", compactionSetupFlags{setup: true}, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forceCompactionSetupTTY(t, tc.tty)
			counter := stubCompactionAssess(t, setupApplyAssessment(), nil)
			launcher := stubConfigMenuLauncher(t, 0)
			f := newPlanWriteFixture(t, `{"compaction-mode":"shadow","compaction-threshold":0.35}`)
			env := f.durableHost()
			var out, errOut bytes.Buffer

			if code := runCompactionSetupCLI(&out, &errOut, env, tc.flags, shadowResolved(), math.NaN(), 0); code != 0 {
				t.Fatalf("exit code = %d, want 0\nstderr:\n%s", code, errOut.String())
			}
			if counter.calls != tc.wantCLI {
				t.Errorf("the CLI layer read the shadow log %d time(s), want %d", counter.calls, tc.wantCLI)
			}
			// An EMPTY marker means this route prints no report at all, so there is
			// nothing it could have printed twice — the terminal case asserts its
			// own emptiness below instead.
			if tc.marker != "" {
				if n := strings.Count(out.String(), tc.marker); n != 1 {
					t.Errorf("a second assessment would print the report twice (marker %q seen %d time(s)):\n%s", tc.marker, n, out.String())
				}
			}

			if tc.tty {
				// Zero reads at this seam are only honest if the menu the launcher
				// would have run reads the log EXACTLY once for itself: the
				// invariant is ONE read per command, not "the CLI read nothing while
				// the thing it launched read it twelve times". A step opened
				// directly starts its read from Init, which is what that program
				// does on its first frame, so this drives it and charges it to the
				// same counter.
				if out.String() != "" {
					t.Errorf("with a terminal the menu owns the screen, but the CLI printed:\n%s", out.String())
				}
				if len(launcher.calls) != 1 {
					t.Fatalf("configMenuLauncher called %d time(s), want exactly 1", len(launcher.calls))
				}
				menu := newConfigMenuModel(env, configStepCompaction, launcher.calls[0].knobs, launcher.calls[0].useProject)
				cmd := menu.Init()
				if cmd == nil {
					t.Fatal("a menu opened at Compaction with no first command would never measure the log at all")
				}
				runMenuCmd(t, cmd)
				if counter.calls != tc.wantCLI+1 {
					t.Errorf("the whole command read the shadow log %d time(s), want exactly 1 (the menu's own read)", counter.calls)
				}
			}
			f.assertNothingTouchedDisk(t)
		})
	}

	// apply is the route that WRITES, so it is its own case rather than a table
	// row: what it owes the disk is the opposite of the rows above (the file must
	// change), and what it owes the log is the same — ONE measurement for the plan
	// it prints and the file it writes, not one for each half.
	t.Run("apply (the route that writes)", func(t *testing.T) {
		forceCompactionSetupTTY(t, false)
		counter := stubCompactionAssess(t, setupApplyAssessment(), nil)
		f := newPlanWriteFixture(t, setupApplyOriginal)
		env := f.durableHost()
		var out, errOut bytes.Buffer

		if code := runCompactionSetupCLI(&out, &errOut, env, compactionSetupFlags{apply: true}, shadowResolved(), math.NaN(), 0); code != 0 {
			t.Fatalf("exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
		}
		if counter.calls != 1 {
			t.Errorf("the apply route read the shadow log %d time(s), want exactly 1", counter.calls)
		}
		// The write is the proof the measurement was usable, and it names the file.
		if n := strings.Count(out.String(), "wrote 13 change(s) to "+f.configPath); n != 1 {
			t.Errorf("the apply route must write the plan it measured (marker seen %d time(s)):\n%s", n, out.String())
		}
	})
}

// TestCompactionSetupDispatchOrderInMain is the ordering guard, and it is the
// reason it exists: main() never runs under `go test`, so NOTHING here would
// notice a future edit lifting the dispatch block above the knob resolutions —
// the one move that silently turns every plan row back into a default. It reads
// main.go's source the way TestCompactionSetupFlagsDeclaredInMain reads the
// registrations, and pins four things:
//
//  1. the block calls runCompactionSetupCLI once, from ONE block;
//  2. it sits AFTER the last compaction knob is resolved
//     (compactionProtectedFloorPercent) so the plan is built from resolved
//     values and not from re-resolved or re-defaulted ones;
//  3. it sits BEFORE `if compactionMode != appconfig.CompactionModeOff {`, so
//     -compaction-assess works when mode is "off" (a fresh install has nothing
//     scored and still needs the actionable report);
//  4. the five flags are named variables now, and the block reads no config
//     through appconfig.LoadConfig.
func TestCompactionSetupDispatchOrderInMain(t *testing.T) {
	raw, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	src := string(raw)

	// (4a) The five registrations are named variables: a `_ = flag.Bool(...)`
	// placeholder means nothing reads the flag, i.e. the dispatch went missing.
	for _, tc := range []struct{ variable, name string }{
		{"compactionSetupReq", "compaction-setup"},
		{"compactionAssessReq", "compaction-assess"},
		{"compactionAssessJSONReq", "compaction-assess-json"},
		{"compactionSetupApplyReq", "compaction-setup-apply"},
		{"compactionSetupProjectConfigReq", "compaction-setup-project-config"},
	} {
		if n := strings.Count(src, tc.variable+" := flag.Bool(\""+tc.name+"\", false, "); n != 1 {
			t.Errorf(`main.go must declare the flag -%s exactly once as %s := flag.Bool("%s", false, …) (found %d)`, tc.name, tc.variable, tc.name, n)
		}
		if n := strings.Count(src, "_ = flag.Bool(\""+tc.name+"\""); n != 0 {
			t.Errorf("main.go still assigns -%s to the blank identifier %d time(s): the dispatch that reads it is not wired up", tc.name, n)
		}
	}

	// (1) Exactly one dispatch call, and it is the one that exits the process.
	if n := strings.Count(src, "runCompactionSetupCLI("); n != 1 {
		t.Errorf("main.go must call runCompactionSetupCLI exactly once (found %d)", n)
	}
	callIdx := strings.Index(src, "os.Exit(runCompactionSetupCLI(")
	if callIdx < 0 {
		t.Fatal("main.go must os.Exit(runCompactionSetupCLI(…)): the dispatch's exit code is the process's")
	}

	// (2) After the last knob. The anchor is the LAST compaction resolution in
	// main(), so a block that crept upward is caught even if the other knobs
	// move around.
	lastKnob := strings.Index(src, "compactionProtectedFloorPercent, protectedFloorWarning := appconfig.ResolveCompactionProtectedFloor(appConfig)")
	if lastKnob < 0 {
		t.Fatal(`main.go no longer resolves compactionProtectedFloorPercent — update this test's anchor`)
	}
	if guard := strings.Index(src, "setupFlags := compactionSetupFlags{"); guard < 0 {
		t.Fatal("main.go must build the compactionSetupFlags struct for the dispatch")
	} else if guard < lastKnob {
		t.Errorf("the dispatch block (offset %d) must come AFTER the last compaction knob is resolved (offset %d): a plan built before the knobs are resolved is a plan of defaults", guard, lastKnob)
	}
	if callIdx < lastKnob {
		t.Errorf("the dispatch call (offset %d) must come after the knob resolutions (offset %d)", callIdx, lastKnob)
	}

	// (3) Before — and therefore outside — the pipeline block.
	pipeline := strings.Index(src, "if compactionMode != appconfig.CompactionModeOff {")
	if pipeline < 0 {
		t.Fatal("main.go's compaction pipeline block (`if compactionMode != appconfig.CompactionModeOff {`) is the dispatch's lower bound and is gone")
	}
	if callIdx > pipeline {
		t.Errorf("the dispatch call (offset %d) must come BEFORE `if compactionMode != appconfig.CompactionModeOff {` (offset %d): -compaction-assess has to work when mode is off", callIdx, pipeline)
	}

	// (4b) The block's CODE never loads config or re-resolves a knob. Its extent
	// is the comment that opens the block through the os.Exit call, and comment
	// lines are dropped first: the block's prose SAYS it must not call
	// LoadConfig, and a guard that tripped on that sentence would be a guard
	// nobody trusts (and that nobody would bother to keep).
	blockStart := strings.LastIndex(src[:callIdx], "\n\n\t// --- the compaction setup flow")
	if blockStart < 0 || callIdx-blockStart < 100 {
		t.Fatalf("could not isolate the dispatch block to inspect it (start %d, call %d)", blockStart, callIdx)
	}
	var codeLines []string
	for _, line := range strings.Split(src[blockStart:callIdx], "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "//") {
			continue
		}
		codeLines = append(codeLines, line)
	}
	code := strings.Join(codeLines, "\n")
	if strings.Contains(code, "appconfig.LoadConfig") {
		t.Errorf("the dispatch block must not call appconfig.LoadConfig: it CREATES a config.json a read-only assess must not materialise\n%s", code)
	}
	for _, knob := range []string{"appconfig.ResolveCompactionMode(", "appconfig.ResolveCompactionScoreThreshold(", "appconfig.ResolveCompactionBackend(", "appconfig.ResolveCompactionProtectedFloor("} {
		if strings.Contains(code, knob) {
			t.Errorf("the dispatch block must not re-resolve a knob (%s): the snapshot is the invariant\n%s", knob, code)
		}
	}

	// (5) The flagOverrides exclusion list still matches the flags that exist.
	// main.go's compactionFlagOverrides takes every explicitly-passed
	// "compaction-*" flag except the five setup flags, so a sixth setup flag
	// registered without updating isCompactionSetupFlagName would earn the
	// advisory "flag -X overrides config.json for this run" — a sentence about a
	// flag that overrides nothing. Every registered compaction flag must
	// therefore be in exactly one of the two lists.
	for _, kind := range []string{"flag.Bool(\"", "flag.String(\"", "flag.Float64(\"", "flag.Int(\""} {
		for _, line := range strings.Split(src, "\n") {
			at := strings.Index(line, kind+"compaction-")
			if at < 0 {
				continue
			}
			rest := line[at+len(kind):]
			name := rest[:strings.Index(rest, `"`)]
			if isCompactionSetupFlagName(name) != slices.Contains(compactionSetupFlagNames, name) {
				t.Errorf("flag -%s is registered in main.go but the setup/knob classification disagrees: isCompactionSetupFlagName says %t, compactionSetupFlagNames says %t",
					name, isCompactionSetupFlagName(name), slices.Contains(compactionSetupFlagNames, name))
			}
		}
	}
}

// TestCompactionApplyPolicyFor pins the per-agent "may this agent's oversized
// tool results be rewritten?" answer for every (root, child) mode pair a
// config.json can express. It is the pure-helper seam for
// executor.SetCompactionApplyPolicy: main() builds the policy once from the
// resolved modes, so the whole split-mode behaviour is checkable without a
// pipeline, a backend or a session.
func TestCompactionApplyPolicyFor(t *testing.T) {
	const sub = "sub-1"
	for _, tc := range []struct {
		name      string
		rootMode  string
		childMode string
		wantRoot  bool
		wantSub   bool
	}{
		// NO-REGRESSION PIN: a config that names no child knob resolves
		// subagent-compaction-mode to the root's own mode, so root == child has
		// to behave exactly as it did before the knob existed — one shared
		// answer, and for shadow (the default) that answer is "deny" for the
		// main agent AND for every child.
		{
			name:      "shadow/shadow denies both (a config naming no child knob)",
			rootMode:  appconfig.CompactionModeShadow,
			childMode: appconfig.CompactionModeShadow,
			wantRoot:  false,
			wantSub:   false,
		},
		{
			name:      "enabled/enabled allows both",
			rootMode:  appconfig.CompactionModeEnabled,
			childMode: appconfig.CompactionModeEnabled,
			wantRoot:  true,
			wantSub:   true,
		},
		{
			name:      "off/off denies both",
			rootMode:  appconfig.CompactionModeOff,
			childMode: appconfig.CompactionModeOff,
			wantRoot:  false,
			wantSub:   false,
		},
		{
			name:      "shadow root with enabled children",
			rootMode:  appconfig.CompactionModeShadow,
			childMode: appconfig.CompactionModeEnabled,
			wantRoot:  false,
			wantSub:   true,
		},
		{
			name:      "enabled root with shadow children",
			rootMode:  appconfig.CompactionModeEnabled,
			childMode: appconfig.CompactionModeShadow,
			wantRoot:  true,
			wantSub:   false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := compactionApplyPolicyFor(tc.rootMode, tc.childMode)
			if policy == nil {
				t.Fatalf("compactionApplyPolicyFor(%q, %q) returned a nil policy", tc.rootMode, tc.childMode)
			}
			if got := policy(common.MainAgentID); got != tc.wantRoot {
				t.Errorf("compactionApplyPolicyFor(%q, %q)(%q) = %t, want %t",
					tc.rootMode, tc.childMode, common.MainAgentID, got, tc.wantRoot)
			}
			if got := policy(sub); got != tc.wantSub {
				t.Errorf("compactionApplyPolicyFor(%q, %q)(%q) = %t, want %t",
					tc.rootMode, tc.childMode, sub, got, tc.wantSub)
			}
		})
	}
}

// TestCompactionTier pins the compaction degrade ladder over its FULL truth
// table: {lossy, off, invalid-falls-back-to-lossy} x {enabled, shadow, off} x
// {scorer resolved, scorer unreachable}. Two properties are checked in all 18
// cells: the tier is exactly what the ladder promises, and no cell emits a
// notice unless it is the rules-only one. Inside that, every `off` cell must
// reproduce today's tier with an EMPTY notice — the no-regression pin, because
// compaction-degrade "off" means "behave exactly as before this key existed".
func TestCompactionTier(t *testing.T) {
	invalidDegrade, _ := appconfig.ResolveCompactionDegrade(&appconfig.Config{CompactionDegrade: "aggressive"})
	if invalidDegrade != appconfig.CompactionDegradeLossy {
		t.Fatalf("an invalid compaction-degrade must resolve to %q, got %q",
			appconfig.CompactionDegradeLossy, invalidDegrade)
	}

	const backendFailure = "no System One backend: dial tcp 127.0.0.1:9931: connect: connection refused"

	cases := []struct {
		name    string
		degrade string
		// isLossy is true when the resolved value keeps freeing space on the
		// built-in rules scorer, which is the only route to rules-only.
		isLossy bool
	}{
		{"lossy", appconfig.CompactionDegradeLossy, true},
		{"off", appconfig.CompactionDegradeOff, false},
		{"invalid-resolves-to-lossy", invalidDegrade, true},
	}
	modes := []string{
		appconfig.CompactionModeEnabled,
		appconfig.CompactionModeShadow,
		appconfig.CompactionModeOff,
	}

	for _, tc := range cases {
		for _, mode := range modes {
			for _, scoringOK := range []bool{true, false} {
				name := tc.name + "/" + mode + "/scoringOK=" + strconv.FormatBool(scoringOK)
				t.Run(name, func(t *testing.T) {
					// The ladder spelled out, independently of the function:
					// off and shadow have nothing to degrade; a resolved
					// scorer is the full pipeline; without one, the config
					// key decides between the rules scorer and report-only.
					want := compactionTierFull
					switch {
					case mode == appconfig.CompactionModeOff:
						want = compactionTierDisabled
					case mode == appconfig.CompactionModeShadow:
						want = compactionTierReportOnly
					case !scoringOK && !tc.isLossy:
						want = compactionTierReportOnly
					case !scoringOK:
						want = compactionTierRulesOnly
					}

					tier, notice := compactionTier(tc.degrade, mode, scoringOK, backendFailure)
					if tier != want {
						t.Fatalf("compactionTier(%q, %q, %v) tier = %q, want %q",
							tc.degrade, mode, scoringOK, tier, want)
					}

					// rules-only is produced by exactly one combination:
					// (lossy, enabled, scorer unreachable).
					isRulesOnly := tier == compactionTierRulesOnly
					wantRulesOnly := tc.isLossy && mode == appconfig.CompactionModeEnabled && !scoringOK
					if isRulesOnly != wantRulesOnly {
						t.Fatalf("rules-only = %v, want %v (degrade %q, mode %q, scoringOK %v)",
							isRulesOnly, wantRulesOnly, tc.degrade, mode, scoringOK)
					}

					if !isRulesOnly {
						// Includes every degrade:"off" cell: no new words on
						// the pre-ladder path.
						if notice != "" {
							t.Fatalf("notice = %q, want empty for tier %q", notice, tier)
						}
						return
					}
					if !strings.HasPrefix(notice, "Warning: ") {
						t.Fatalf("notice must use the startup Warning style, got %q", notice)
					}
					for _, substring := range []string{
						backendFailure,          // the actual error
						"built-in rules scorer", // what is running instead
						"compaction may free",   // the cost it carries
						"compaction-degrade",    // the key that opts out
						"compaction-backend",    // how to fix the backend
					} {
						if !strings.Contains(notice, substring) {
							t.Fatalf("notice must mention %q, got:\n%s", substring, notice)
						}
					}
				})
			}
		}
	}
}

// TestCompactionTierKeepsRelocationArmed pins the crux the ladder exists for:
// the tier is a SEPARATE answer from compaction-mode, so the rules-only rung
// never downgrades the mode. Arming reads the mode
// (compactionRelocationArmed), so a "shadow" downgrade would not just cost
// relocation — it would skip registering the record store and the expand and
// recall tools, losing retrieval together with it.
func TestCompactionTierKeepsRelocationArmed(t *testing.T) {
	mode := appconfig.CompactionModeEnabled
	tier, _ := compactionTier(appconfig.CompactionDegradeLossy, mode, false, "backend down")
	if tier != compactionTierRulesOnly {
		t.Fatalf("tier = %q, want %q", tier, compactionTierRulesOnly)
	}
	// The wiring keeps the mode as configured, so the one pipeline stays armed
	// for both agents and the retrieval tools get registered.
	if !compactionRelocationArmed(mode, mode) {
		t.Fatal("rules-only must leave the mode armed: the store and expand/recall hang off it")
	}

	// degrade "off" answers report-only, which is the run that today downgrades
	// the mode — and that downgrade is precisely what disarms everything. That
	// is the behaviour the key preserves, so pin it too.
	offTier, offNotice := compactionTier(appconfig.CompactionDegradeOff, mode, false, "backend down")
	if offTier != compactionTierReportOnly || offNotice != "" {
		t.Fatalf("degrade off must reproduce today's report-only with no notice, got %q %q", offTier, offNotice)
	}
	if compactionRelocationArmed(appconfig.CompactionModeShadow, appconfig.CompactionModeShadow) {
		t.Fatal("the downgraded mode must stay disarmed — that is what degrade \"off\" keeps")
	}
}

// TestCompactionRelocationArmed pins when the ONE pipeline's relocation state
// is armed. There is one pipeline and therefore one armed state, so it is
// armed whenever EITHER agent may apply — disarming on the root alone would
// silently cost children the store, the expand tool and the recall tool they
// asked for.
func TestCompactionRelocationArmed(t *testing.T) {
	for _, tc := range []struct {
		name      string
		rootMode  string
		childMode string
		want      bool
	}{
		{"shadow root, enabled children arms for the children", appconfig.CompactionModeShadow, appconfig.CompactionModeEnabled, true},
		{"enabled root, shadow children arms for the root", appconfig.CompactionModeEnabled, appconfig.CompactionModeShadow, true},
		{"enabled both arms", appconfig.CompactionModeEnabled, appconfig.CompactionModeEnabled, true},
		{"shadow both arms nothing", appconfig.CompactionModeShadow, appconfig.CompactionModeShadow, false},
		{"off both arms nothing", appconfig.CompactionModeOff, appconfig.CompactionModeOff, false},
		{"off root, shadow children arm nothing", appconfig.CompactionModeOff, appconfig.CompactionModeShadow, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := compactionRelocationArmed(tc.rootMode, tc.childMode); got != tc.want {
				t.Errorf("compactionRelocationArmed(%q, %q) = %t, want %t", tc.rootMode, tc.childMode, got, tc.want)
			}
		})
	}
}

// TestCompactionApplyPolicyRootInvariant is the INVARIANT that keeps the split
// modes from breaking the context-exhaustion path: for EVERY (root, child)
// pair, the policy's answer for the main agent depends on the ROOT mode alone,
// and is exactly the value model.CompactionApplies is assigned from in main().
//
// Why it matters: CompactionApplies' only behavioural consumer is the TUI's
// one-shot 413 payload recovery, and that recovery compacts the ROOT agent's
// history. If a CHILD mode ever drove model.CompactionApplies, the gate could
// fire a history-compaction pass on the root that the apply policy refuses —
// an enabled-child/shadow-root run would start rewriting a history that was
// configured report-only.
func TestCompactionApplyPolicyRootInvariant(t *testing.T) {
	modes := []string{
		appconfig.CompactionModeOff,
		appconfig.CompactionModeShadow,
		appconfig.CompactionModeEnabled,
	}
	for _, rootMode := range modes {
		for _, childMode := range modes {
			policy := compactionApplyPolicyFor(rootMode, childMode)
			if policy == nil {
				t.Fatalf("compactionApplyPolicyFor(%q, %q) returned a nil policy", rootMode, childMode)
			}
			got := policy(common.MainAgentID)
			want := rootMode == appconfig.CompactionModeEnabled
			if got != want {
				t.Errorf("INVARIANT VIOLATED: compactionApplyPolicyFor(%q, %q)(%q) = %t, want %t (the root's answer is rootMode == %q and must never depend on the child mode). model.CompactionApplies is set to policy(common.MainAgentID), and its only behavioural consumer is the one-shot 413 recovery that compacts the ROOT agent's history — so if the child mode ever drove model.CompactionApplies, that gate could fire a compaction pass the apply policy refuses.",
					rootMode, childMode, common.MainAgentID, got, want, appconfig.CompactionModeEnabled)
			}
		}
	}
}
