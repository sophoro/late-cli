package main

import (
	"bytes"
	"flag"
	"io"
	"reflect"
	"strings"
	"testing"

	"late/internal/compaction"
)

// TestCheckCompactionFlagParses pins the -check-compaction flag's CLI shape:
// it is a boolean (no value name in help), it defaults to false, it pairs
// with -compaction-mode, and it renders in the grouped help under Context
// compaction.
func TestCheckCompactionFlagParses(t *testing.T) {
	newFlagSet := func() (*flag.FlagSet, *bool) {
		fs := flag.NewFlagSet("check-test", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		check := fs.Bool("check-compaction", false, "usage of check-compaction")
		fs.String("compaction-mode", "", "usage of compaction-mode")
		return fs, check
	}

	// Default: off.
	fs, check := newFlagSet()
	if err := fs.Parse(nil); err != nil {
		t.Fatalf("Parse(nil): %v", err)
	}
	if *check {
		t.Error("-check-compaction defaults to true, want false")
	}

	// Set, alone.
	fs, check = newFlagSet()
	if err := fs.Parse([]string{"-check-compaction"}); err != nil {
		t.Fatalf("Parse(-check-compaction): %v", err)
	}
	if !*check {
		t.Error("-check-compaction did not parse as true")
	}

	// Set, paired with -compaction-mode (the documented pairing: the check
	// resolves the backend the same way a run with that mode would).
	fs, check = newFlagSet()
	if err := fs.Parse([]string{"-check-compaction", "-compaction-mode=enabled"}); err != nil {
		t.Fatalf("Parse(-check-compaction -compaction-mode=enabled): %v", err)
	}
	if !*check {
		t.Error("-check-compaction did not parse as true when paired with -compaction-mode")
	}
	if got := fs.Lookup("compaction-mode").Value.String(); got != "enabled" {
		t.Errorf("-compaction-mode = %q, want enabled", got)
	}

	// Help rendering: the flag shows up exactly once in the grouped output.
	var buf bytes.Buffer
	writeHelp(&buf, newHelpTestFlagSet(t))
	if n := countRenderedFlagLines(buf.String(), "check-compaction"); n != 1 {
		t.Errorf("-check-compaction rendered %d times in help, want exactly 1:\n%s", n, buf.String())
	}
}

// TestNoBackendCheckReport pins the stage-0 failure report: the guidance
// sentence, the FAIL verdict naming the backend stage, and no question/gate/
// expand rows — the real stages cannot run without a backend.
func TestNoBackendCheckReport(t *testing.T) {
	results := noBackendCheckResults(errNoBackendForTest())
	if len(results) != 1 {
		t.Fatalf("got %d results, want exactly the stage-0 backend failure", len(results))
	}
	if results[0].Stage != compaction.CheckStageBackend || results[0].OK {
		t.Fatalf("results[0] = %+v, want a failing %q stage", results[0], compaction.CheckStageBackend)
	}

	out := compaction.FormatCheckReport(results, false)
	for _, want := range []string{
		"late compaction preflight",
		"[FAIL] " + compaction.CheckStageBackend,
		"no compaction backend configured (set the provider key or run with -compaction-mode pointing at a gateway)",
		"no System One backend available", // the resolver's typed reason
		`result: FAIL (stage "backend" failed)`,
		"cost: n/a (the decisions client does not track token usage)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("report missing %q:\n%s", want, out)
		}
	}
	for _, banned := range []string{"[ok  ] " + compaction.CheckStageQuestions, "[FAIL] " + compaction.CheckStageGate, "[FAIL] " + compaction.CheckStageExpand} {
		if strings.Contains(out, banned) {
			t.Errorf("report must not run the %q stage without a backend:\n%s", banned, out)
		}
	}
}

// errNoBackendForTest builds the resolver's no-backend error without touching
// the process environment (a test machine may carry real provider keys, and
// runCompactionCheck must never be exercised against them).
func errNoBackendForTest() error {
	return &compaction.NoBackendError{
		Detail: "typesafe: no API key for backend \"typesafe\": set TYPESAFE_API_KEY=<key> in the environment, or write the key to /keys/compaction-typesafe.key",
	}
}

// TestCheckCompactionPrintsTheFactoredReport pins the factoring: the flag is a
// wrapper and nothing more. Its stdout is EXACTLY what compactionPreflightReport
// returned, byte for byte, and its exit code is that function's verdict mapped 0
// pass / 1 fail — so the menu's Preflight step and `-check-compaction` cannot be
// two checks that disagree, and a report change happens in one place.
func TestCheckCompactionPrintsTheFactoredReport(t *testing.T) {
	// The seam the flag prints through IS the factored function. Func values are
	// not comparable in Go, so the comparison is by code pointer: without this, the
	// stubbed halves below would only prove the wrapper prints what some function
	// returned.
	if got, want := reflect.ValueOf(compactionPreflight).Pointer(), reflect.ValueOf(compactionPreflightReport).Pointer(); got != want {
		t.Error("-check-compaction no longer prints compactionPreflightReport: the seam points at something else")
	}

	// --- (a) the pass half, through the real report function ----------------
	// Forwarding stub: ONE real run of the offline scripted preflight (no key, no
	// network), so the bytes printed can be compared with the bytes that single
	// call returned. Comparing two runs would not do: the stage latencies in a real
	// report differ between them.
	forwarding := stubCompactionPreflight(t)
	var code int
	out := captureStdout(t, func() { code = runCompactionCheck(true, "") })
	if forwarding.calls != 1 {
		t.Fatalf("the flag ran the preflight %d time(s), want 1", forwarding.calls)
	}
	if !forwarding.offline[0] {
		t.Error(`runCompactionCheck(true) must ask for the offline scripted scorer`)
	}
	if forwarding.models[0] != "" {
		t.Errorf(`runCompactionCheck(true, "") asked the seam for model %q, want "": no pin was passed, so the backend's built-in id must be left to the backend`, forwarding.models[0])
	}
	if forwarding.timeouts[0] != compactionCheckTimeout {
		t.Errorf("the flag bounded the run by %v, want compactionCheckTimeout (%v)", forwarding.timeouts[0], compactionCheckTimeout)
	}
	if out != forwarding.reports[0] {
		t.Errorf("-check-compaction did not print the factored report verbatim:\n printed: %q\nreturned: %q", out, forwarding.reports[0])
	}
	if code != 0 {
		t.Errorf("runCompactionCheck on a passing preflight = %d, want 0", code)
	}
	// Non-vacuity, in the wording the pre-existing tests already pin: this really is
	// the stage report and not an empty string printed twice.
	for _, want := range []string{
		"late compaction preflight",
		"[ok  ] " + compaction.CheckStageQuestions,
		"[ok  ] " + compaction.CheckStageGate,
		"[ok  ] " + compaction.CheckStageExpand,
		"result: PASS",
		"cost: n/a (the decisions client does not track token usage)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the factored output lost %q:\n%s", want, out)
		}
	}

	// --- (b) the fail half, which no offline run can produce ----------------
	const failReport = "late compaction preflight\n  [FAIL] backend     0.00ms  no compaction backend configured\nresult: FAIL (stage \"backend\" failed)\n"
	stub := stubCompactionPreflight(t, preflightReply{report: failReport, ok: false})
	out = captureStdout(t, func() { code = runCompactionCheck(false, "") })
	if out != failReport {
		t.Errorf("a failing preflight must be printed unedited, got %q", out)
	}
	if code != 1 {
		t.Errorf("runCompactionCheck on a failing preflight = %d, want 1", code)
	}
	if stub.offline[0] {
		t.Error(`runCompactionCheck(false) must run the backend preflight, not the offline one`)
	}
	if stub.models[0] != "" {
		t.Errorf(`runCompactionCheck(false, "") asked the seam for model %q, want "": with no pin the backend's built-in id is what gets vetted`, stub.models[0])
	}

	// --- (c) the pin is forwarded, not the compiled-in default --------------
	// -check-compaction exists to vet a pinned model before trusting it, so the id
	// the caller resolved has to reach the seam verbatim: a wrapper that dropped it
	// would report PASS about a model the run would never send.
	const pinnedModel = "~typesafe/jev-lts"
	pinned := stubCompactionPreflight(t, preflightReply{report: "late compaction preflight\nresult: PASS (4/4 stages ok)\n", ok: true})
	out = captureStdout(t, func() { code = runCompactionCheck(false, pinnedModel) })
	if pinned.calls != 1 {
		t.Fatalf("the flag ran the preflight %d time(s), want 1", pinned.calls)
	}
	if pinned.models[0] != pinnedModel {
		t.Errorf("runCompactionCheck(false, %q) asked the seam for model %q, want the pinned id verbatim", pinnedModel, pinned.models[0])
	}
	if pinned.offline[0] {
		t.Error(`runCompactionCheck(false, pinnedModel) asked for the offline scripted scorer, so the pin was never vetted against the backend`)
	}
	if code != 0 {
		t.Errorf("runCompactionCheck on a passing preflight = %d, want 0", code)
	}
}
