package main

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"late/internal/compaction"
	"late/internal/helptext"
	"late/internal/pathutil"
)

// runExpand drives handleExpandCommand the way main() does and hands back the
// exit code plus both streams separately — the split is the contract under
// test (stdout is pipeable, stderr is the commentary), so a helper that merged
// them would hide exactly the bugs this file looks for.
func runExpand(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = handleExpandCommand(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

// expandSeed writes records into the real archive path so the CLI reads them
// back through OpenStore, exactly as a resumed session would. HOME is already
// sandboxed by the caller, so "the archive" is a per-test file.
func expandSeed(t *testing.T, recs ...compaction.Record) {
	t.Helper()
	path, err := compaction.DefaultStorePath()
	if err != nil {
		t.Fatalf("DefaultStorePath: %v", err)
	}
	store, err := compaction.OpenStore(path)
	if err != nil {
		t.Fatalf("OpenStore(%s): %v", path, err)
	}
	for _, rec := range recs {
		store.PutRecord(rec)
	}
}

// expandSandbox points HOME at a fresh temp dir; every case needs it because
// DefaultStorePath/LateDataDir resolve under $HOME.
func expandSandbox(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
}

// expandListRows drops the header row (and the "nothing archived" lines) so a
// test can count actual listing rows.
func expandListRows(stdout string) []string {
	var rows []string
	for _, line := range strings.Split(strings.TrimRight(stdout, "\n"), "\n") {
		if line == "" || strings.Contains(line, "SUMMARY") || strings.HasPrefix(line, "no archived") {
			continue
		}
		rows = append(rows, line)
	}
	return rows
}

// expandSpilledPath pulls the path out of the "restored <id> · <path>" line.
// Parsing the line rather than reconstructing the file name keeps the test
// honest about what the user is told, which is the only handle they get.
func expandSpilledPath(t *testing.T, stdout, id string) string {
	t.Helper()
	marker := "restored " + id + " · "
	for _, line := range strings.Split(stdout, "\n") {
		if !strings.Contains(line, marker) {
			continue
		}
		path := strings.TrimSuffix(strings.SplitN(line, marker, 2)[1], " (temp dir)")
		return strings.TrimSpace(path)
	}
	t.Fatalf("stdout has no %q line:\n%s", marker, stdout)
	return ""
}

// expandANSI matches any CSI escape sequence; the CLI must never emit one.
var expandANSI = regexp.MustCompile("\x1b\\[[0-9;?]*[A-Za-z]")

// TestExpandCLIRestoresSmallRecordInline pins the redirect contract: stdout of
// `late expand <id>` is the archived bytes and nothing else, so
// `late expand <id> > out.txt` is a faithful restore that diffs clean.
func TestExpandCLIRestoresSmallRecordInline(t *testing.T) {
	expandSandbox(t)
	const id = "r:aaaabbbb"
	const text = "line one\nline two\n"
	expandSeed(t, compaction.Record{
		ID:      id,
		Text:    text,
		Kind:    "tool_output",
		Purpose: "test_output",
		Bytes:   len(text),
		Origin:  compaction.Origin{Source: "tool:bash", Ref: "command: go test ./...", Turn: 1},
	})

	code, stdout, stderr := runExpand(t, id)
	if code != 0 {
		t.Fatalf("exit=%d, want 0 (stderr=%q)", code, stderr)
	}
	if stdout != text {
		t.Errorf("stdout=%q, want the stored text byte-for-byte %q", stdout, text)
	}
	// The digest is what makes the restore verifiable, but it must not land in
	// the pipe: it belongs on stderr.
	if !strings.Contains(stderr, "expand id="+id) {
		t.Errorf("stderr=%q, want the restore hint %q", stderr, "expand id="+id)
	}
	if strings.Contains(stdout, "\x1b") {
		t.Errorf("stdout contains an escape sequence: %q", stdout)
	}

	// Small means inline: no artifact may be left in the data directory, or
	// every cheap restore would litter the user's disk.
	dataDir, err := pathutil.LateDataDir()
	if err != nil {
		t.Fatalf("LateDataDir: %v", err)
	}
	if _, err := os.Stat(dataDir); err == nil {
		if err := filepath.WalkDir(dataDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() && strings.HasPrefix(d.Name(), "late-expand-") {
				return fmt.Errorf("unexpected spill file %s for an inline restore", p)
			}
			return nil
		}); err != nil {
			t.Error(err)
		}
	}
}

// TestExpandCLISpillsOversizedAndHonoursFileFlag pins the other half of the
// restore contract: an oversized payload is never half-printed (a truncated
// pipe is indistinguishable from a complete one), and -file asks for the same
// shape for a small record.
func TestExpandCLISpillsOversizedAndHonoursFileFlag(t *testing.T) {
	cases := []struct {
		name string
		id   string
		text string
		args func(id string) []string
	}{
		{
			// > the 64 KiB inline limit: the spill is the only honest answer.
			name: "oversized default",
			id:   "r:ccccdddd",
			text: strings.Repeat("x", 70*1024),
			args: func(id string) []string { return []string{id} },
		},
		{
			name: "small with -file",
			id:   "r:aaaabbbb",
			text: "tiny payload\n",
			args: func(id string) []string { return []string{"-file", id} },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expandSandbox(t)
			expandSeed(t, compaction.Record{
				ID:     tc.id,
				Text:   tc.text,
				Kind:   "tool_output",
				Bytes:  len(tc.text),
				Origin: compaction.Origin{Source: "tool:bash", Turn: 1},
			})

			code, stdout, stderr := runExpand(t, tc.args(tc.id)...)
			if code != 0 {
				t.Fatalf("exit=%d, want 0 (stderr=%q)", code, stderr)
			}
			if !strings.Contains(stdout, "restored "+tc.id) {
				t.Errorf("stdout=%q, want a %q line naming the id", stdout, "restored "+tc.id)
			}
			path := expandSpilledPath(t, stdout, tc.id)
			if path == "" {
				t.Fatalf("no spill path in stdout")
			}

			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("spill file unreadable: %v", err)
			}
			// Byte-exact: the file is the original, not a summary of it.
			if string(got) != tc.text {
				t.Errorf("spill bytes len=%d, want len=%d", len(got), len(tc.text))
			}

			// 0600 because an archived original can hold secrets the model was
			// never meant to share; 0700 on the directory for the same reason.
			fi, err := os.Stat(path)
			if err != nil {
				t.Fatalf("Stat: %v", err)
			}
			if perm := fi.Mode().Perm(); perm != 0o600 {
				t.Errorf("spill mode=%o, want 600", perm)
			}
			dfi, err := os.Stat(filepath.Dir(path))
			if err != nil {
				t.Fatalf("Stat dir: %v", err)
			}
			if perm := dfi.Mode().Perm(); perm != 0o700 {
				t.Errorf("spill dir mode=%o, want 700", perm)
			}

			// The default destination is <data dir>/expanded, which is where a
			// user looks for it; -out is the only override.
			dataDir, err := pathutil.LateDataDir()
			if err != nil {
				t.Fatalf("LateDataDir: %v", err)
			}
			if base := filepath.Base(filepath.Dir(path)); base != "expanded" {
				t.Errorf("spill dir=%q, want the default %q", base, filepath.Base(filepath.Join(dataDir, "expanded")))
			}
		})
	}
}

// TestExpandCLIOutFlagRedirectsSpill pins that -out is honoured verbatim: a
// user who points the restore at their worktree must get the file there, not
// in the data dir (and not a silently substituted temp dir).
func TestExpandCLIOutFlagRedirectsSpill(t *testing.T) {
	expandSandbox(t)
	const id = "r:aaaabbbb"
	expandSeed(t, compaction.Record{ID: id, Text: "payload\n", Kind: "tool_output", Bytes: 8})

	dir := filepath.Join(t.TempDir(), "picked")
	code, stdout, stderr := runExpand(t, "-out", dir, "-file", id)
	if code != 0 {
		t.Fatalf("exit=%d, want 0 (stderr=%q)", code, stderr)
	}
	path := expandSpilledPath(t, stdout, id)
	if !strings.Contains(path, "picked") {
		t.Errorf("printed path=%q, want it inside %q", path, dir)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("no file at the -out path: %v", err)
	}
	inside, err := filepath.Rel(dir, path)
	if err != nil || strings.HasPrefix(inside, "..") {
		t.Errorf("spill %q escaped -out %q", path, dir)
	}
}

// TestExpandCLIListIsNewestFirstAndClamped pins that the CLI listing agrees
// with the TUI's expand view (newest first) and that -limit is a clamp rather
// than an error — a typo must not read as "the archive is empty".
func TestExpandCLIListIsNewestFirstAndClamped(t *testing.T) {
	expandSandbox(t)
	ids := []string{"r:00000001", "r:00000002", "r:00000003"}
	recs := make([]compaction.Record, 0, len(ids))
	for i, id := range ids {
		recs = append(recs, compaction.Record{
			ID:      id,
			Text:    fmt.Sprintf("body %d\n", i+1),
			Kind:    "tool_output",
			Purpose: "seed",
			Bytes:   100 * (i + 1),
			Tokens:  10 * (i + 1),
			Origin:  compaction.Origin{Source: "tool:bash", Turn: i + 1},
		})
	}
	expandSeed(t, recs...)

	code, stdout, stderr := runExpand(t, "-list")
	if code != 0 {
		t.Fatalf("exit=%d, want 0 (stderr=%q)", code, stderr)
	}
	rows := expandListRows(stdout)
	if len(rows) != len(ids) {
		t.Fatalf("rows=%d, want %d:\n%s", len(rows), len(ids), stdout)
	}
	for _, id := range ids {
		if !strings.Contains(stdout, id) {
			t.Errorf("listing omits %s:\n%s", id, stdout)
		}
	}
	// Seeded last = archived last, so it must print first.
	if first := strings.Fields(rows[0])[0]; first != ids[len(ids)-1] {
		t.Errorf("first row id=%q, want %q (newest first)", first, ids[len(ids)-1])
	}
	if strings.Contains(stdout, "\x1b") {
		t.Errorf("listing contains an escape sequence: %q", stdout)
	}

	code, stdout, stderr = runExpand(t, "-list", "-limit", "2")
	if code != 0 {
		t.Fatalf("-limit 2: exit=%d, want 0 (stderr=%q)", code, stderr)
	}
	rows = expandListRows(stdout)
	if len(rows) != 2 {
		t.Fatalf("-limit 2 rows=%d, want 2:\n%s", len(rows), stdout)
	}
	// WHICH two rows, not merely how many: -limit beside a newest-first
	// listing means "the N newest". Truncating in store order instead prints
	// the two OLDEST runs, and a user pruning their archive from those rows
	// would act on the wrong ones while the row count looked exactly right.
	newest, secondNewest := ids[len(ids)-1], ids[len(ids)-2]
	if got := []string{strings.Fields(rows[0])[0], strings.Fields(rows[1])[0]}; got[0] != newest || got[1] != secondNewest {
		t.Errorf("-limit 2 rows=%v, want the two newest in order [%s %s]:\n%s", got, newest, secondNewest, stdout)
	}
	if strings.Contains(stdout, ids[0]) {
		t.Errorf("-limit 2 printed the oldest id %s, which must be cut:\n%s", ids[0], stdout)
	}

	// A non-positive -limit is treated as "use the default", never as zero rows.
	for _, bad := range []string{"0", "-5"} {
		code, stdout, stderr = runExpand(t, "-list", "-limit", bad)
		if code != 0 {
			t.Fatalf("-limit %s: exit=%d, want 0 (stderr=%q)", bad, code, stderr)
		}
		if rows := expandListRows(stdout); len(rows) != len(ids) {
			t.Errorf("-limit %s rows=%d, want the default set (%d):\n%s", bad, len(rows), len(ids), stdout)
		}
	}
}

// TestExpandCLISearchIsLexicalAndSaysSo pins the honest limitation: a CLI run
// has no ranking backend, so the header must tell the user the order is lexical
// — and no match is a normal answer, not a failure.
func TestExpandCLISearchIsLexicalAndSaysSo(t *testing.T) {
	expandSandbox(t)
	expandSeed(t,
		compaction.Record{
			ID:      "r:11111111",
			Text:    "FAIL: TestAPI timed out\n",
			Kind:    "tool_output",
			Purpose: "test_output",
			Summary: "go test failure in api",
			Bytes:   24,
			Origin:  compaction.Origin{Source: "tool:bash", Ref: "command: go test ./...", Turn: 1},
		},
		compaction.Record{
			ID:      "r:22222222",
			Text:    "nothing to commit, working tree clean\n",
			Kind:    "tool_output",
			Purpose: "git status",
			Summary: "clean tree",
			Bytes:   36,
			Origin:  compaction.Origin{Source: "tool:bash", Ref: "command: git status", Turn: 2},
		},
	)

	// Upper-case query pins case-insensitivity: the archive stores "test_output",
	// so a case-sensitive filter would find nothing and look like a broken search.
	code, stdout, stderr := runExpand(t, "-search", "TEST")
	if code != 0 {
		t.Fatalf("exit=%d, want 0 (stderr=%q)", code, stderr)
	}
	if !strings.Contains(stdout, "no compaction pipeline") {
		t.Errorf("stdout lacks the lexical-order disclaimer:\n%s", stdout)
	}
	if !strings.Contains(stdout, "r:11111111") {
		t.Errorf("search missed the matching id:\n%s", stdout)
	}
	if strings.Contains(stdout, "r:22222222") {
		t.Errorf("search matched an unrelated record:\n%s", stdout)
	}

	code, stdout, stderr = runExpand(t, "-search", "zzz-no-such-run")
	if code != 0 {
		t.Fatalf("no-match exit=%d, want 0 (stderr=%q)", code, stderr)
	}
	if !strings.Contains(stdout, "no archived runs match") {
		t.Errorf("stdout=%q, want the no-match line", stdout)
	}
}

// TestExpandCLIExplainPrintsRestoreHint pins that -explain is a digest: it must
// carry the exact verb to type back, and must not dump the body it exists to
// avoid printing.
func TestExpandCLIExplainPrintsRestoreHint(t *testing.T) {
	expandSandbox(t)
	const id = "r:aaaabbbb"
	const body = "BODY TEXT that must not reach -explain\nsecond line\n"
	expandSeed(t, compaction.Record{
		ID:      id,
		Text:    body,
		Summary: "bash output digest",
		Kind:    "tool_output",
		Purpose: "test_output",
		Bytes:   len(body),
		Origin:  compaction.Origin{Source: "tool:bash", Ref: "command: go test ./...", Turn: 1},
	})

	code, stdout, stderr := runExpand(t, "-explain", id)
	if code != 0 {
		t.Fatalf("exit=%d, want 0 (stderr=%q)", code, stderr)
	}
	if !strings.Contains(stdout, compaction.ExpandRestoreLine(id)) {
		t.Errorf("stdout=%q, want the restore hint %q", stdout, compaction.ExpandRestoreLine(id))
	}
	if strings.Contains(stdout, "BODY TEXT") {
		t.Errorf("-explain leaked the record body:\n%s", stdout)
	}

	// An unknown id is a data problem, not a usage problem: exit 1, and say so.
	code, stdout, stderr = runExpand(t, "-explain", "r:deadbeef")
	if code != 1 {
		t.Fatalf("unknown id: exit=%d, want 1 (stdout=%q)", code, stdout)
	}
	if !strings.Contains(stderr, "unknown") {
		t.Errorf("stderr=%q, want it to say the id is unknown", stderr)
	}
}

// TestExpandCLIArgumentErrors pins exit 2 for "you asked wrong", so a script can
// tell a bad command line apart from missing data (exit 1) — and that the usage
// explanation goes to stderr, leaving stdout clean for a pipe.
func TestExpandCLIArgumentErrors(t *testing.T) {
	const id = "r:aaaabbbb"
	const id2 = "r:ccccdddd"
	cases := []struct {
		name      string
		args      []string
		wantInErr string
	}{
		{name: "no args", args: nil, wantInErr: "nothing to do"},
		{name: "id with -list is ambiguous", args: []string{id, "-list"}},
		{name: "two ids", args: []string{id, id2}},
		{name: "unknown flag", args: []string{"-bogus"}, wantInErr: "flag provided but not defined"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expandSandbox(t)
			code, stdout, stderr := runExpand(t, tc.args...)
			if code != 2 {
				t.Fatalf("exit=%d, want 2 (stderr=%q)", code, stderr)
			}
			if stdout != "" {
				t.Errorf("stdout=%q, want empty on a usage error", stdout)
			}
			if tc.wantInErr != "" && !strings.Contains(stderr, tc.wantInErr) {
				t.Errorf("stderr=%q, want it to mention %q", stderr, tc.wantInErr)
			}
			if tc.name == "no args" && !strings.HasPrefix(stderr, "Error: nothing to do") {
				t.Errorf("stderr=%q, want the error line first", stderr)
			}
			if tc.name == "no args" && !strings.Contains(stderr, "\nUsage: late expand") {
				// The leading "\n" is the assertion: the synopsis is the first line
				// of the hint block and must sit at column 0, and it now says
				// `Usage:` with a capital U like every other subcommand in the binary.
				t.Errorf("stderr=%q, want the subcommand usage at column 0 after the error", stderr)
			}
		})
	}
}

// expandRenderedFlagNames returns the flags a rendered usage block advertises. A
// row is a line opening with two spaces and a dash, and its name is the token up
// to the first space, so the short form's "-search <q>" and the long form's
// "-search string" both yield "search". Wrapped continuation lines cannot match
// (they begin at helptext.DescColumn, so their third character is a space), and
// the "<id>" positional row opens with "<" — a positional is not a flag, so it is
// excluded by the same rule instead of needing a special case.
func expandRenderedFlagNames(out string) []string {
	var names []string
	for _, line := range strings.Split(out, "\n") {
		rest, ok := strings.CutPrefix(line, "  -")
		if !ok {
			continue
		}
		if i := strings.IndexByte(rest, ' '); i >= 0 {
			rest = rest[:i]
		}
		names = append(names, rest)
	}
	return names
}

// expandRowFlagNames applies that same name-cell rule to the static short table
// itself, so the drift pin compares the data behind the hint against the live
// registrations rather than one render against another render of the same data.
func expandRowFlagNames(rows []helptext.Row) []string {
	names := make([]string, 0, len(rows))
	for _, r := range rows {
		rest, ok := strings.CutPrefix(r.Name, "-")
		if !ok {
			continue
		}
		names = append(names, strings.Fields(rest)[0])
	}
	return names
}

// expandSameNames reports whether two name sets hold exactly the same entries,
// ignoring order (VisitAll is alphabetical, the hint table is mnemonic).
func expandSameNames(a, b []string) bool {
	x := append([]string(nil), a...)
	y := append([]string(nil), b...)
	sort.Strings(x)
	sort.Strings(y)
	if len(x) != len(y) {
		return false
	}
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}

// expandAssertHelpLayout checks the shape every expand help surface must have:
// no tabs, no line over the text budget, no trailing space, and every flag row's
// description beginning at the binary's ONE description column. The layout used
// to fail this twice over — the hand-padded hint aligned at column 18 and the
// flag.PrintDefaults dump behind a TAB, so the same flags appeared twice in two
// styles.
func expandAssertHelpLayout(t *testing.T, what, out string) {
	t.Helper()
	if strings.Contains(out, "\t") {
		t.Errorf("%s: output contains a TAB:\n%s", what, out)
	}
	seen := make(map[string]int)
	for _, line := range strings.Split(out, "\n") {
		if len(line) > helptext.TextWidth && !strings.Contains(line, "[[elided") {
			t.Errorf("%s: line is %d chars, over the %d budget: %q", what, len(line), helptext.TextWidth, line)
		}
		if strings.HasSuffix(line, " ") {
			t.Errorf("%s: line ends with a space: %q", what, line)
		}
		if !strings.HasPrefix(line, "  -") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, "  -"))
		if len(fields) == 0 {
			t.Errorf("%s: rendered flag row with no name cell: %q", what, line)
			continue
		}
		seen[fields[0]]++
		if len(line) <= helptext.DescColumn {
			t.Errorf("%s: flag row carries no description: %q", what, line)
			continue
		}
		if line[helptext.DescColumn-1] != ' ' || line[helptext.DescColumn] == ' ' {
			t.Errorf("%s: description does not start at column %d: %q", what, helptext.DescColumn, line)
		}
	}
	for name, count := range seen {
		if count != 1 {
			t.Errorf("%s: flag %q is listed %d times, want exactly once", what, name, count)
		}
	}
}

// TestExpandUsageListsEveryRegisteredFlagOnce pins what the old two-block layout
// broke. (a) `-h` must list each flag exactly ONCE, in one aligned table — it used
// to print the short rows and then a flag.PrintDefaults dump of the same seven
// flags, worded differently, at a second column. (b) The cheap hint printed on an
// error path must cover exactly the flags the live FlagSet registers, so the two
// surfaces can never drift when a flag is added or removed. (c) The facts that
// used to exist only in the short block survive in the long form, which is now
// rendered from the registrations.
func TestExpandUsageListsEveryRegisteredFlagOnce(t *testing.T) {
	expandSandbox(t)

	code, longOut, longErr := runExpand(t, "-h")
	if code != 0 {
		t.Fatalf("-h: exit=%d, want 0 (stderr=%q)", code, longErr)
	}
	if longErr != "" {
		t.Errorf("-h: stderr=%q, want empty — help is not an error", longErr)
	}
	if !strings.HasPrefix(longOut, "Usage: late expand ") {
		t.Errorf("-h: stdout=%q, want the synopsis first and at column 0", longOut)
	}
	expandAssertHelpLayout(t, "-h", longOut)

	// The two closing rules must survive the renderer: they answer the two
	// mistakes this command actually gets, and the pointer-line example must stay
	// byte-exact rather than be re-wrapped.
	for _, want := range []string{
		"Flags must come before the id.",
		`[[elided id=r:1a2b3c4d lines=12-40 tokens=310 ...]]`,
		"<id>",                          // the positional operand is documented in the long form too
		"(ceiling 500)",                 // -limit's ceiling: registration prose, not the short block
		"(default <data dir>/expanded)", // -out's real default, stated where DefValue is empty
	} {
		if !strings.Contains(longOut, want) {
			t.Errorf("-h: stdout missing %q:\n%s", want, longOut)
		}
	}
	// The renderer prints -limit's default; the registration must not also say it.
	if got := strings.Count(longOut, "(default 50)"); got != 1 {
		t.Errorf("-h: %q appears %d times, want exactly once (no prose duplicate):\n%s", "(default 50)", got, longOut)
	}

	// The cheap hint: no args, exit 2, nothing on stdout, "Error:" first.
	code, hintStdout, hintStderr := runExpand(t)
	if code != 2 {
		t.Fatalf("no args: exit=%d, want 2 (stderr=%q)", code, hintStderr)
	}
	if hintStdout != "" {
		t.Errorf("no args: stdout=%q, want empty", hintStdout)
	}
	if !strings.HasPrefix(hintStderr, "Error: ") {
		t.Errorf("no args: stderr=%q, want the error line before the hint", hintStderr)
	}
	expandAssertHelpLayout(t, "usage hint", hintStderr)

	// The drift pin, in both directions: a registered flag missing from the short
	// table (undocumented but usable) and a short-table row for a flag that is no
	// longer registered (advertised but unusable) both fail this.
	if names := expandRowFlagNames(expandShortRows); !expandSameNames(names, expandRenderedFlagNames(longOut)) {
		t.Errorf("short table flags %v, want the flags the live FlagSet registers %v",
			names, expandRenderedFlagNames(longOut))
	}
	if names := expandRenderedFlagNames(hintStderr); !expandSameNames(names, expandRenderedFlagNames(longOut)) {
		t.Errorf("rendered hint flags %v, want the flags the long form lists %v",
			names, expandRenderedFlagNames(longOut))
	}
}

// TestExpandCLIStoreFailureIsNotAnEmptyArchive pins the distinction the CLI
// exists to make: an unreadable archive must never be reported as "nothing
// archived" (or as "unknown id"), because that tells the user the archive lost
// their run when the real problem is the file.
func TestExpandCLIStoreFailureIsNotAnEmptyArchive(t *testing.T) {
	expandSandbox(t)
	path, err := compaction.DefaultStorePath()
	if err != nil {
		t.Fatalf("DefaultStorePath: %v", err)
	}
	// A directory where the store FILE belongs: OpenStore cannot read it.
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatalf("MkdirAll(%s): %v", path, err)
	}

	code, stdout, stderr := runExpand(t, "-list")
	if code != 1 {
		t.Fatalf("exit=%d, want 1 (stdout=%q stderr=%q)", code, stdout, stderr)
	}
	if !strings.Contains(stderr, path) && !strings.Contains(stderr, "unreadable") {
		t.Errorf("stderr=%q, want it to name %q or say unreadable", stderr, path)
	}
	if strings.Contains(stdout, "no archived runs yet") {
		t.Errorf("stdout reports an empty archive for an unreadable store:\n%s", stdout)
	}
}

// TestExpandCLIListOnEmptyArchiveIsSuccess is the fresh-install case: exit 0,
// because having archived nothing is not a failure a script should trip on.
func TestExpandCLIListOnEmptyArchiveIsSuccess(t *testing.T) {
	expandSandbox(t)
	code, stdout, stderr := runExpand(t, "-list")
	if code != 0 {
		t.Fatalf("exit=%d, want 0 (stderr=%q)", code, stderr)
	}
	if !strings.Contains(stdout, "no archived runs yet") {
		t.Errorf("stdout=%q, want the empty-archive line", stdout)
	}
}

// TestExpandCLINoANSI pins plain text on every listing path: this output is
// redirected, grepped and pasted into issues, where an escape sequence corrupts
// the captured bytes.
func TestExpandCLINoANSI(t *testing.T) {
	expandSandbox(t)
	expandSeed(t, compaction.Record{
		ID:      "r:aaaabbbb",
		Text:    "payload\n",
		Kind:    "tool_output",
		Purpose: "test_output",
		Summary: "seeded payload",
		Bytes:   8,
		Origin:  compaction.Origin{Source: "tool:bash", Ref: "command: go test ./...", Turn: 1},
	})

	for _, args := range [][]string{{"-list"}, {"-search", "payload"}} {
		code, stdout, stderr := runExpand(t, args...)
		if code != 0 {
			t.Fatalf("%v: exit=%d, want 0 (stderr=%q)", args, code, stderr)
		}
		for name, s := range map[string]string{"stdout": stdout, "stderr": stderr} {
			if strings.Contains(s, "\x1b") || strings.Contains(s, "[2J") || expandANSI.MatchString(s) {
				t.Errorf("%v: %s contains an escape/SGR sequence: %q", args, name, s)
			}
		}
	}
}
