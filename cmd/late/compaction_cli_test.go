package main

import (
	"bytes"
	"flag"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"

	"late/internal/compaction"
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
	} {
		if c.set {
			on = append(on, "-"+c.name)
		}
	}
	if len(on) == 0 {
		return "(no compaction setup flags)"
	}
	return strings.Join(on, " ")
}

// compactionSetupRules restates the four exclusions independently of
// validateCompactionSetupFlags: the combination each one fires on, and the
// flag names its message must call out. The test asserts the function and this
// table agree on all 32 combinations — including that exactly the combinations
// no rule fires on are the ones accepted.
var compactionSetupRules = []struct {
	name     string
	fires    func(compactionSetupFlags) bool
	mustName []string
}{
	{"assess-json-needs-assess",
		func(f compactionSetupFlags) bool { return f.assessJSON && !f.assess },
		[]string{"-compaction-assess-json", "-compaction-assess"}},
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
// loosened: JSON rides on assess, the destination selector rides on a write,
// and the menu and the unattended apply never appear together with each other
// or with the read-only assess.
var wantValidCompactionSetupCombos = map[string]bool{
	"empty":                       true,
	"assess":                      true,
	"assess+assess-json":          true,
	"setup":                       true,
	"setup+project-config":        true,
	"setup+assess":                true,
	"setup+assess+project-config": true,
	"setup+assess+assess-json":    true,
	"setup+assess+assess-json+project-config": true,
	"apply":                true,
	"apply+project-config": true,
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
// true in f.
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
	} {
		if c.set && strings.Contains(msg, c.label) {
			return true
		}
	}
	return false
}

// TestCompactionSetupFlagsGroupedUnderCompaction pins the help side: all five
// names are in help.go's "Context compaction" group table, the render path
// places each of them inside that group's block, and the whole mirror still
// renders with no "Other:" section — the assertion that fails the moment a
// name is dropped from the group table but left in help_test.go's mirror.
func TestCompactionSetupFlagsGroupedUnderCompaction(t *testing.T) {
	var group []string
	for _, g := range flagGroups {
		if g.heading == "Context compaction" {
			group = g.flags
		}
	}
	if group == nil {
		t.Fatal(`no "Context compaction" group in flagGroups`)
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
		// Boolean flags render as "  -name\n" (no value name), so this is an
		// exact line match and cannot be satisfied by a longer name.
		idx := strings.Index(out, "  -"+name+"\n")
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
