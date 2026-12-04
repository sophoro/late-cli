package main

// Tests for how `late config edit` turns $VISUAL/$EDITOR into a process.
//
// The contract is a CALL, so it is asserted at the exec seam: a test cannot run
// VS Code from `go test`, and must not need to. What these cases pin is that
// the value is split the way a shell splits a command line — which is the whole
// reason `EDITOR="code -w"` reaches `code` with `-w` (and why `-w`, the flag
// that makes a VS Code-family editor WAIT, is what makes the edit usable at
// all) — and that a quoted path with spaces stays ONE program while a missing
// program is reported as itself and not as the whole setting.
//
// One real subprocess is included (TestConfigEditRealEditorGetsItsFlagFirst):
// the stub proves what the verb ASKED for, and that one proves the argument
// order survives the exec.

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// editorCall is one recorded runEditorCommand invocation — everything the verb
// decided about launching the editor, including the file it was handed.
type editorCall struct {
	program string
	args    []string
	path    string
}

// stubEditorCommand swaps the exec seam for a recorder and puts the real one
// back afterwards, so a leaked stub cannot make a later case "edit" a file that
// nothing opened.
func stubEditorCommand(t *testing.T) *[]editorCall {
	t.Helper()
	calls := &[]editorCall{}
	original := runEditorCommand
	runEditorCommand = func(program string, args []string, path string) error {
		*calls = append(*calls, editorCall{program: program, args: slices.Clone(args), path: path})
		return nil
	}
	t.Cleanup(func() { runEditorCommand = original })
	return calls
}

// writeFakeProgram lands an executable file so exec.LookPath can find a name
// that has nothing to do with a real editor, and returns its path.
func writeFakeProgram(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll(%s): %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
	return path
}

// TestConfigEditorCommandSplitsLikeAShell is the resolution table: program,
// flags, and which variable said so.
func TestConfigEditorCommandSplitsLikeAShell(t *testing.T) {
	for _, tc := range []struct {
		name        string
		visual      string
		editor      string
		wantProgram string
		wantArgs    []string
		wantSource  string
	}{
		{
			name:        "flag after the program",
			editor:      "code -w",
			wantProgram: "code",
			wantArgs:    []string{"-w"},
			wantSource:  "EDITOR",
		},
		{
			name:        "several flags",
			editor:      "code --wait --disable-gpu",
			wantProgram: "code",
			wantArgs:    []string{"--wait", "--disable-gpu"},
			wantSource:  "EDITOR",
		},
		{
			name:        "quoted path with spaces",
			editor:      `"/Applications/My Editor.app/Contents/MacOS/code" -w`,
			wantProgram: "/Applications/My Editor.app/Contents/MacOS/code",
			wantArgs:    []string{"-w"},
			wantSource:  "EDITOR",
		},
		{
			name:        "single-quoted path with spaces",
			editor:      `'/Applications/My Editor.app/Contents/MacOS/code' -w`,
			wantProgram: "/Applications/My Editor.app/Contents/MacOS/code",
			wantArgs:    []string{"-w"},
			wantSource:  "EDITOR",
		},
		{
			name:        "an unquoted space splits, as it would in a shell",
			editor:      `/opt/My Editor/code --wait`,
			wantProgram: "/opt/My", // the value must be quoted or escaped to survive at all
			wantArgs:    []string{"Editor/code", "--wait"},
			wantSource:  "EDITOR",
		},
		{
			name:        "escaped space inside the path",
			editor:      `/opt/My\ Editor/code --wait`,
			wantProgram: "/opt/My Editor/code",
			wantArgs:    []string{"--wait"},
			wantSource:  "EDITOR",
		},
		{
			name:        "no flags at all",
			editor:      "vim",
			wantProgram: "vim",
			wantSource:  "EDITOR",
		},
		{
			name:        "VISUAL wins over EDITOR",
			visual:      "nvim -d",
			editor:      "code -w",
			wantProgram: "nvim",
			wantArgs:    []string{"-d"},
			wantSource:  "VISUAL",
		},
		{
			name:        "set-but-blank VISUAL falls through to EDITOR",
			visual:      "",
			editor:      "code -w",
			wantProgram: "code",
			wantArgs:    []string{"-w"},
			wantSource:  "EDITOR",
		},
		{
			name:        "whitespace-only EDITOR falls back to the default",
			visual:      "",
			editor:      "   ",
			wantProgram: "vi",
			wantSource:  "",
		},
		{
			name:        "an EDITOR that expands to nothing falls back too",
			visual:      "",
			editor:      `$LATE_TEST_NO_SUCH_EDITOR`,
			wantProgram: "vi",
			wantSource:  "",
		},
		{
			name:        "neither variable set",
			visual:      "",
			editor:      "",
			wantProgram: "vi",
			wantSource:  "",
		},
		{
			name:        "a value no shell can parse is used verbatim",
			visual:      "",
			editor:      "vi -c 'unterminated",
			wantProgram: "vi -c 'unterminated",
			wantSource:  "EDITOR",
		},
		{
			name:        "a command substitution is never run, and is used verbatim",
			visual:      "",
			editor:      "$(whoami) -w",
			wantProgram: "$(whoami) -w",
			wantSource:  "EDITOR",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("VISUAL", tc.visual)
			t.Setenv("EDITOR", tc.editor)

			got := configEditorCommand()
			if got.program != tc.wantProgram {
				t.Errorf("program = %q, want %q", got.program, tc.wantProgram)
			}
			if !slices.Equal(got.args, tc.wantArgs) {
				t.Errorf("args = %q, want %q", got.args, tc.wantArgs)
			}
			if got.source != tc.wantSource {
				t.Errorf("source = %q, want %q", got.source, tc.wantSource)
			}
		})
	}
}

// TestConfigEditPassesTheFlagsThenTheFile is the finding, end to end through
// the seam: `EDITOR="code -w"` must look up `code` (found here, in a directory
// added to PATH) and hand it `-w` with the file LAST.
func TestConfigEditPassesTheFlagsThenTheFile(t *testing.T) {
	_, loadedPath := configSandbox(t)
	configSandboxWorkspace(t, t.TempDir())

	fake := writeFakeProgram(t, filepath.Join(t.TempDir(), "code"))
	t.Setenv("PATH", filepath.Dir(fake)+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "code -w")

	calls := stubEditorCommand(t)
	// The stub writes nothing, so the verb reports "no file was saved" and
	// exits 0 — the assertion here is the call it made to get there.
	runConfigOK(t, "edit")

	if len(*calls) != 1 {
		t.Fatalf("the editor was launched %d times, want exactly 1", len(*calls))
	}
	call := (*calls)[0]
	if call.program != fake {
		t.Errorf("program = %q, want the resolved %q — the whole value must not be looked up as one name", call.program, fake)
	}
	// The seam takes the flags and the file separately (that IS the split the
	// finding asked for), and the real implementation appends the file last —
	// TestConfigEditRealEditorGetsItsFlagFirst pins the exec of that order.
	if !slices.Equal(call.args, []string{"-w"}) {
		t.Errorf("args = %q, want the one flag [-w]", call.args)
	}
	if call.path != loadedPath {
		t.Errorf("path = %q, want the file to edit %q", call.path, loadedPath)
	}
}

// TestConfigEditQuotedPathWithSpacesReachesOneProgram is the other half of the
// splitting promise at the seam: a path containing a space, quoted, is ONE
// lookup and not three.
func TestConfigEditQuotedPathWithSpacesReachesOneProgram(t *testing.T) {
	_, loadedPath := configSandbox(t)
	configSandboxWorkspace(t, t.TempDir())

	fake := writeFakeProgram(t, filepath.Join(t.TempDir(), "My Editor", "code"))
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", `"`+fake+`" --wait`)

	calls := stubEditorCommand(t)
	runConfigOK(t, "edit")

	if len(*calls) != 1 {
		t.Fatalf("the editor was launched %d times, want exactly 1", len(*calls))
	}
	call := (*calls)[0]
	if call.program != fake {
		t.Errorf("program = %q, want the one path %q", call.program, fake)
	}
	if !slices.Equal(call.args, []string{"--wait"}) {
		t.Errorf("args = %q, want the one flag [--wait]", call.args)
	}
	if call.path != loadedPath {
		t.Errorf("path = %q, want the file to edit %q", call.path, loadedPath)
	}
}

// TestConfigEditMissingProgramNamesOnlyTheProgram: the failure must name the
// thing to install, not a program called `something -w`, and it must still name
// the file the user can open by hand.
func TestConfigEditMissingProgramNamesOnlyTheProgram(t *testing.T) {
	_, loadedPath := configSandbox(t)
	configSandboxWorkspace(t, t.TempDir())
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "late-no-such-editor --wait")

	result := runConfigCommand(t, "edit")
	if result.code != 1 {
		t.Fatalf("exit code = %d, want 1\nstdout:\n%s", result.code, result.stdout)
	}
	combined := result.combined()
	if !strings.Contains(combined, `"late-no-such-editor"`) {
		t.Errorf("the failure must name the program alone:\n%s", combined)
	}
	if strings.Contains(combined, "late-no-such-editor --wait") {
		t.Errorf("the failure must not report the whole setting as a program name:\n%s", combined)
	}
	if !strings.Contains(combined, loadedPath) {
		t.Errorf("the failure must still print the file to edit:\n%s", combined)
	}
	if !strings.Contains(combined, "$EDITOR") {
		t.Errorf("the failure must name the variable to change:\n%s", combined)
	}
}

// TestConfigEditRealEditorGetsItsFlagFirst is the one case run through a real
// process: a stub can record an argument order, and only an exec can prove it
// survives. The script refuses to write unless its first argument is the flag,
// so an editor that was handed the file first leaves the verb reporting that
// nothing was saved.
func TestConfigEditRealEditorGetsItsFlagFirst(t *testing.T) {
	_, loadedPath := configSandbox(t)
	configSandboxWorkspace(t, t.TempDir())

	script := filepath.Join(t.TempDir(), "flagged-editor.sh")
	body := "#!/bin/sh\n" +
		`if [ "$1" != "--wait" ]; then exit 7; fi` + "\n" +
		"printf '%s' '{\"theme\":\"gruvbox\"}' > \"$2\"\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("WriteFile(fake editor): %v", err)
	}
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", script+" --wait")

	result := runConfigOK(t, "edit")
	if !strings.Contains(result.stdout, "gruvbox") {
		t.Errorf("the editor ran without its flag, or the file it wrote was not re-read:\n%s", result.stdout)
	}
	if _, err := os.Stat(loadedPath); err != nil {
		t.Fatalf("the editor did not write %s: %v", loadedPath, err)
	}
}
