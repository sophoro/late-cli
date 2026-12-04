package main

import (
	"bytes"
	"flag"
	"io"
	"os"
	"strings"
	"testing"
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
