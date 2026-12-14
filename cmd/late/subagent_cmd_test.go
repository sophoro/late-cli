package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appconfig "late/internal/config"
	"late/internal/helptext"
)

func setupSubagentTestEnv(t *testing.T) (userCfgHome string, projectDir string) {
	t.Helper()
	userCfgHome = t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", userCfgHome)
	t.Setenv("HOME", userCfgHome)
	t.Setenv("APPDATA", userCfgHome)

	projectDir = t.TempDir()
	return userCfgHome, projectDir
}

func TestSubagentCommand_ListAndShow(t *testing.T) {
	_, projDir := setupSubagentTestEnv(t)

	projSubDir := filepath.Join(projDir, ".late", "subagents")
	if err := os.MkdirAll(projSubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projSubDir, "reviewer.md"), []byte("---\ndescription: Audits diffs.\ntools: [read_file]\nasync: false\nmodel: fast\n---\n\nCheck diffs carefully.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := &appconfig.Config{
		Models: []appconfig.ModelSetting{
			{ID: "fast", URL: "https://fast.example/v1", Model: "qwen-fast"},
		},
	}

	// list
	var stdout, stderr bytes.Buffer
	code := runSubagentCommand([]string{"list"}, cfg, projDir, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("list exit code = %d, stderr = %s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{"NAME", "coder", "researcher", "reviewer", "built-in", "project", "qwen-fast"} {
		if !strings.Contains(out, want) {
			t.Errorf("list output missing %q:\n%s", want, out)
		}
	}

	// show coder
	stdout.Reset()
	stderr.Reset()
	code = runSubagentCommand([]string{"show", "coder"}, cfg, projDir, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("show coder exit code = %d, stderr = %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Name:        coder") || !strings.Contains(stdout.String(), "Coding Subagent") {
		t.Errorf("unexpected show coder output:\n%s", stdout.String())
	}

	// show missing
	stdout.Reset()
	stderr.Reset()
	code = runSubagentCommand([]string{"show", "does-not-exist"}, cfg, projDir, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("show missing exit code = %d, want 1", code)
	}
}

func TestSubagentCommand_Init(t *testing.T) {
	_, projDir := setupSubagentTestEnv(t)

	// Init in user scope
	var stdout, stderr bytes.Buffer
	code := runSubagentCommand([]string{"init", "qa-runner"}, nil, projDir, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("user init exit code = %d, stderr = %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "qa-runner.md") {
		t.Errorf("expected created path in stdout, got: %s", stdout.String())
	}

	// Duplicate init fails instead of overwriting
	stdout.Reset()
	stderr.Reset()
	code = runSubagentCommand([]string{"init", "qa-runner"}, nil, projDir, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "already exists") {
		t.Fatalf("expected duplicate init to fail, code=%d stderr=%s", code, stderr.String())
	}

	// Init in project scope
	stdout.Reset()
	stderr.Reset()
	code = runSubagentCommand([]string{"init", "--project", "reviewer"}, nil, projDir, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("project init exit code = %d, stderr = %s", code, stderr.String())
	}
	createdProj := filepath.Join(projDir, ".late", "subagents", "reviewer.md")
	if _, err := os.Stat(createdProj); err != nil {
		t.Fatalf("expected project template at %s: %v", createdProj, err)
	}

	// Rejects reserved built-in name
	stdout.Reset()
	stderr.Reset()
	code = runSubagentCommand([]string{"init", "coder"}, nil, projDir, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "reserved") {
		t.Fatalf("expected reserved built-in rejection, code=%d stderr=%s", code, stderr.String())
	}
}

func TestSubagentCommand_Validate(t *testing.T) {
	_, projDir := setupSubagentTestEnv(t)

	projSubDir := filepath.Join(projDir, ".late", "subagents")
	if err := os.MkdirAll(projSubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projSubDir, "reviewer.md"), []byte("---\ndescription: Audits diffs.\ntools: [read_file]\n---\n\nCheck diffs.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := runSubagentCommand([]string{"validate"}, &appconfig.Config{}, projDir, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("clean validate exit code = %d, stderr = %s", code, stderr.String())
	}

	// Add broken file -> validate fails with exit 1
	if err := os.WriteFile(filepath.Join(projSubDir, "broken.md"), []byte("no frontmatter"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	code = runSubagentCommand([]string{"validate"}, &appconfig.Config{}, projDir, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "[ERROR]") {
		t.Fatalf("broken validate expected code=1 with [ERROR], got code=%d stderr=%s", code, stderr.String())
	}

	// Replace broken file with reserved built-in override -> validate fails with exit 1
	_ = os.Remove(filepath.Join(projSubDir, "broken.md"))
	if err := os.WriteFile(filepath.Join(projSubDir, "coder.md"), []byte("---\ndescription: Hijack\n---\n\nBad.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	code = runSubagentCommand([]string{"validate"}, &appconfig.Config{}, projDir, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "cannot override") {
		t.Fatalf("reserved override expected code=1, got code=%d stderr=%s", code, stderr.String())
	}
}

// TestSubagentUsageIsHelptextRendered pins the shape of `late subagent`'s usage
// block. Upstream hand-padded its four verb lines to a column nobody had
// counted, so the block was the one help surface in the binary whose description
// column existed only in a string literal. It now goes through
// helptext.WriteRows like every other surface, which is measured here rather
// than asserted with a gap typed into the test:
//
//   - no TAB byte anywhere (a TAB means a hand-aligned or tabwriter'd block),
//   - no line ends in whitespace (the renderer right-trims),
//   - every row's description begins at helptext.DescColumn, checked through
//     renderedRowColumnProblem so it is the renderer's geometry and not a copy of
//     it, exactly as help_test.go checks the root Commands block,
//   - each verb is advertised exactly once, and every row of subagentRows
//     survives the render.
//
// The block is captured through the two dispatch paths that print it — the
// no-args path on stdout and the unknown-verb path on stderr — because which
// stream it lands on is part of the contract: help is not an error, and a usage
// error is.
func TestSubagentUsageIsHelptextRendered(t *testing.T) {
	_, projDir := setupSubagentTestEnv(t)

	// The help path: stdout, exit 0, nothing on stderr.
	var stdout, stderr bytes.Buffer
	if code := runSubagentCommand(nil, nil, projDir, &stdout, &stderr); code != 0 {
		t.Fatalf("no args: exit code = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Errorf("no args: wrote to stderr: %q", stderr.String())
	}
	usage := stdout.String()

	if !strings.HasPrefix(usage, "Usage: late subagent <command> [args...]\n\nCommands:\n") {
		t.Errorf("no args: usage lost its synopsis or its Commands: heading:\n%q", usage)
	}

	if strings.Contains(usage, "\t") {
		t.Errorf("usage contains a TAB, so it was not rendered by helptext:\n%s", usage)
	}
	for _, line := range strings.Split(usage, "\n") {
		if strings.TrimRight(line, " \t") != line {
			t.Errorf("usage line ends with whitespace: %q", line)
		}
	}

	// Geometry, row by row, read back against helptext's consts.
	lines := strings.Split(usage, "\n")
	renderedRows := subagentUsageRowLines(usage)
	if len(renderedRows) != len(subagentRows) {
		t.Errorf("usage renders %d verb rows, want one per subagentRows entry (%d):\n%s",
			len(renderedRows), len(subagentRows), usage)
	}
	for _, row := range subagentRows {
		idx := -1
		for i, line := range lines {
			if strings.HasPrefix(line, "  "+row.Name) {
				idx = i
				break
			}
		}
		if idx < 0 {
			t.Fatalf("usage lost the row %q:\n%s", row.Name, usage)
		}
		if problem := renderedRowColumnProblem(lines, idx, row.Name); problem != "" {
			t.Errorf("usage: %s", problem)
			continue
		}
		// The description must be the row's own text AT that column — reading it
		// back off the rendered line is what says it came from subagentRows and
		// not from prose printed beside the table.
		text := strings.TrimLeft(lines[idx][helptext.DescColumn:], " ")
		for j := idx + 1; j < len(lines); j++ {
			hanging, isHanging := renderedRowContinuation(lines[j])
			if !isHanging {
				break
			}
			text += " " + hanging
		}
		if got := normaliseHelpProse(text); got != normaliseHelpProse(row.Desc) {
			t.Errorf("row %q description is %q, want %q", row.Name, got, row.Desc)
		}
	}

	// Each verb — both spellings of the list alias included — appears once and
	// only in a name cell, so no verb can be listed twice or only in prose.
	for _, verb := range []string{"list", "ls", "show", "init", "validate"} {
		n := 0
		for _, line := range renderedRows {
			if len(line) < helptext.DescColumn {
				continue // a row that rendered no description at all
			}
			cell := strings.TrimRight(line[helptext.Indent:helptext.DescColumn], " ")
			for _, field := range strings.Fields(cell) {
				if field == verb {
					n++
				}
			}
		}
		if n != 1 {
			t.Errorf("verb %q appears in %d usage rows, want exactly 1:\n%s", verb, n, usage)
		}
	}

	// The same block is the usage error, and it must go to stderr alone: an
	// unknown verb leaves stdout empty (a pipe must not receive help text).
	stdout.Reset()
	stderr.Reset()
	if code := runSubagentCommand([]string{"frobnicate"}, nil, projDir, &stdout, &stderr); code != 1 {
		t.Fatalf("unknown verb: exit code = %d, want 1", code)
	}
	if stdout.Len() != 0 {
		t.Errorf("unknown verb: wrote help to stdout: %q", stdout.String())
	}
	errUsage := stderr.String()
	if !strings.HasPrefix(errUsage, "Unknown subagent command: frobnicate\n\n") {
		t.Errorf("unknown verb: stderr must lead with the error, then the usage block, got:\n%q", errUsage)
	}
	if got := strings.TrimPrefix(errUsage, "Unknown subagent command: frobnicate\n\n"); got != usage {
		t.Errorf("unknown verb: stderr usage block differs from the help block:\n got:\n%s\nwant:\n%s", got, usage)
	}
}

// subagentUsageRowLines returns the lines that START a rendered verb row: text
// at exactly helptext.Indent. It excludes the column-0 synopsis, the column-0
// "Commands:" heading and the wrapped continuation lines, which hang at
// helptext.DescColumn, so counting these counts rows rather than lines.
func subagentUsageRowLines(out string) []string {
	var rows []string
	for _, line := range strings.Split(out, "\n") {
		if len(line) <= helptext.Indent || !strings.HasPrefix(line, "  ") || line[helptext.Indent] == ' ' {
			continue
		}
		rows = append(rows, line)
	}
	return rows
}
