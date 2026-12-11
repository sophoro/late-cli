package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"late/internal/projectmem"
	"late/internal/recovery"
)

// runProject drives handleProjectCommand the way main() will and hands back the
// exit code plus the two streams separately — the split is part of the contract
// under test (`notes` puts the file on stdout and its commentary on stderr, so a
// helper that merged them would hide exactly the bugs this file looks for).
//
// root is injected through the projectCmdRoot var rather than os.Chdir: the
// handler resolves the root itself, tests would otherwise write into whatever
// repository `go test` happens to run inside, and t.TempDir is the only root
// that can be asserted empty afterwards.
func runProject(t *testing.T, root string, stdin string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	savedRoot, savedStdin := projectCmdRoot, projectCmdStdin
	projectCmdRoot = func() (string, error) { return root, nil }
	projectCmdStdin = strings.NewReader(stdin)
	t.Cleanup(func() { projectCmdRoot, projectCmdStdin = savedRoot, savedStdin })

	var out, errOut bytes.Buffer
	code = handleProjectCommand(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

// projectSandboxLearning seeds learnings.jsonl directly (not through
// AppendLearning) so a 40-entry fixture costs one write instead of forty
// fsyncs; the records are byte-identical to what the package would append.
func projectSandboxLearning(t *testing.T, root string, n int) {
	t.Helper()
	var body strings.Builder
	for i := 0; i < n; i++ {
		line, err := json.Marshal(projectmem.Learning{
			TS:     "2026-01-01T00:00:00Z",
			Source: "main",
			Text:   "seeded learning",
		})
		if err != nil {
			t.Fatalf("marshalling seed learning: %v", err)
		}
		body.Write(line)
		body.WriteByte('\n')
	}
	if err := os.MkdirAll(projectmem.Dir(root), 0o700); err != nil {
		t.Fatalf("creating .late: %v", err)
	}
	if err := os.WriteFile(projectmem.LearningsPath(root), []byte(body.String()), 0o600); err != nil {
		t.Fatalf("writing seed learnings: %v", err)
	}
}

// projectEntryLines returns the rendered learning rows (the "[ts] source: text"
// lines), so a test can count what the listing actually printed rather than the
// root line and the count header that come with them.
func projectEntryLines(stdout string) []string {
	var rows []string
	for _, line := range strings.Split(strings.TrimRight(stdout, "\n"), "\n") {
		if strings.HasPrefix(line, "[") {
			rows = append(rows, line)
		}
	}
	return rows
}

// TestProjectStatusUninitialisedCreatesNothing pins the read-only rule: a
// status report that materialised <root>/.late would make "has anything been
// written here?" unanswerable the second time it was asked, and would dirty a
// checkout whose only action was a diagnostic.
func TestProjectStatusUninitialisedCreatesNothing(t *testing.T) {
	root := t.TempDir()

	code, stdout, stderr := runProject(t, root, "", "status")
	if code != 0 {
		t.Fatalf("status exit code = %d, want 0 (nothing written is not a failure): stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "not initialised") {
		t.Errorf("status output does not say the memory is uninitialised:\n%s", stdout)
	}
	if !strings.Contains(stdout, root) {
		t.Errorf("status output does not name the resolved root %q:\n%s", root, stdout)
	}
	if _, err := os.Stat(projectmem.Dir(root)); !os.IsNotExist(err) {
		t.Errorf("status created %s: stat err = %v, want os.ErrNotExist", projectmem.Dir(root), err)
	}
}

// TestProjectStatusOnInitialisedMemory checks the report names all three files
// and counts learnings, once something exists.
func TestProjectStatusOnInitialisedMemory(t *testing.T) {
	root := t.TempDir()
	projectSandboxLearning(t, root, 2)
	if err := projectmem.SaveNotes(root, "# notes\n"); err != nil {
		t.Fatalf("SaveNotes: %v", err)
	}

	code, stdout, stderr := runProject(t, root, "")
	if code != 0 {
		t.Fatalf("status exit code = %d, want 0: stderr=%q", code, stderr)
	}
	for _, want := range []string{"NOTES.md", "learnings.jsonl", "state.json", "absent", "learnings: 2"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("status output is missing %q:\n%s", want, stdout)
		}
	}
}

// TestProjectNotesMissingSaysSo: an empty memory is the normal state of a young
// project, so the verb exits 0 and says where the file would be — on stderr,
// because stdout carries only the file's bytes.
func TestProjectNotesMissingSaysSo(t *testing.T) {
	root := t.TempDir()

	code, stdout, stderr := runProject(t, root, "", "notes")
	if code != 0 {
		t.Fatalf("notes exit code = %d, want 0: stderr=%q", code, stderr)
	}
	if stdout != "" {
		t.Errorf("notes printed %q on stdout for a missing file, want stdout empty", stdout)
	}
	if !strings.Contains(stderr, "does not exist") || !strings.Contains(stderr, projectmem.NotesPath(root)) {
		t.Errorf("notes stderr does not report the missing file:\n%s", stderr)
	}
	if _, err := os.Stat(projectmem.Dir(root)); !os.IsNotExist(err) {
		t.Errorf("reading notes created %s: stat err = %v", projectmem.Dir(root), err)
	}
}

// TestProjectNoteReplacesContentAndReportsBytes: `note` is the scripted curation
// path, and the byte count is what tells a caller the payload arrived whole.
func TestProjectNoteReplacesContentAndReportsBytes(t *testing.T) {
	root := t.TempDir()
	if err := projectmem.SaveNotes(root, "stale curated content\n"); err != nil {
		t.Fatalf("SaveNotes: %v", err)
	}

	payload := "# Project notes\n\none rule, learned the hard way\n"
	code, stdout, stderr := runProject(t, root, payload, "note")
	if code != 0 {
		t.Fatalf("note exit code = %d, want 0: stderr=%q", code, stderr)
	}
	data, err := os.ReadFile(projectmem.NotesPath(root))
	if err != nil {
		t.Fatalf("reading NOTES.md: %v", err)
	}
	if string(data) != payload {
		t.Errorf("NOTES.md = %q, want the whole payload %q", data, payload)
	}
	if !strings.Contains(stdout, fmt.Sprintf("%d bytes", len(payload))) {
		t.Errorf("note did not report the %d bytes written:\n%s", len(payload), stdout)
	}
	if !strings.Contains(stdout, root) {
		t.Errorf("note did not print the resolved root:\n%s", stdout)
	}
}

// TestProjectNoteEmptyStdinRefuses is the destructive-verb guard: `late project
// note < /dev/null` (or an upstream command that printed nothing) reaches this
// path as zero bytes, and the only honest reading of zero bytes is "the send
// failed" — never "delete the curated memory".
func TestProjectNoteEmptyStdinRefuses(t *testing.T) {
	root := t.TempDir()
	const prior = "hard-won curated memory\n"
	if err := projectmem.SaveNotes(root, prior); err != nil {
		t.Fatalf("SaveNotes: %v", err)
	}

	for name, in := range map[string]string{"empty": "", "whitespace only": "  \n\t\n"} {
		code, stdout, stderr := runProject(t, root, in, "note")
		if code == 0 {
			t.Errorf("%s stdin: exit code = 0, want non-zero", name)
		}
		if !strings.Contains(stderr, "nothing was written") {
			t.Errorf("%s stdin: stderr does not say nothing was written:\n%s", name, stderr)
		}
		if strings.Contains(stdout, "wrote") {
			t.Errorf("%s stdin: stdout claims a write happened:\n%s", name, stdout)
		}
		data, err := os.ReadFile(projectmem.NotesPath(root))
		if err != nil {
			t.Fatalf("reading NOTES.md: %v", err)
		}
		if string(data) != prior {
			t.Errorf("%s stdin: NOTES.md was overwritten with %q, want %q", name, data, prior)
		}
	}
}

// TestProjectLearnAppendsOneCLISourceLearning pins the append contract from the
// CLI side: exactly one whole JSONL record, unmarshalling into the package's
// Learning, carrying the source a human at a shell is identified by.
func TestProjectLearnAppendsOneCLISourceLearning(t *testing.T) {
	root := t.TempDir()

	code, stdout, stderr := runProject(t, root, "", "learn", "always", "fsync", "the", "dir")
	if code != 0 {
		t.Fatalf("learn exit code = %d, want 0: stderr=%q", code, stderr)
	}
	data, err := os.ReadFile(projectmem.LearningsPath(root))
	if err != nil {
		t.Fatalf("reading learnings.jsonl: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("learnings.jsonl holds %d records, want 1:\n%s", len(lines), data)
	}
	var entry projectmem.Learning
	if err := json.Unmarshal([]byte(lines[0]), &entry); err != nil {
		t.Fatalf("record is not a valid projectmem.Learning: %v\n%s", err, lines[0])
	}
	if entry.Source != "cli" {
		t.Errorf("learning Source = %q, want %q", entry.Source, "cli")
	}
	if entry.Text != "always fsync the dir" {
		t.Errorf("learning Text = %q, want the joined positional words", entry.Text)
	}
	if entry.TS == "" {
		t.Errorf("learning TS is empty; the record would be undateable")
	}
	if !strings.Contains(stdout, root) {
		t.Errorf("learn did not print the resolved root:\n%s", stdout)
	}
}

// TestProjectLearnBlankTextRefuses: a blank learning is noise in a file that is
// never compacted, so it is refused before the root is even resolved — and
// before anything is created.
func TestProjectLearnBlankTextRefuses(t *testing.T) {
	root := t.TempDir()

	code, stdout, stderr := runProject(t, root, "", "learn", "   ", "\n")
	if code == 0 {
		t.Errorf("learn with blank text exited 0, want non-zero")
	}
	if !strings.Contains(stderr, "nothing was written") {
		t.Errorf("stderr does not say nothing was written:\n%s", stderr)
	}
	if stdout != "" {
		t.Errorf("blank learn printed on stdout:\n%s", stdout)
	}
	if _, err := os.Stat(projectmem.Dir(root)); !os.IsNotExist(err) {
		t.Errorf("a refused learn still created %s: stat err = %v", projectmem.Dir(root), err)
	}
}

// TestProjectLearningsHonoursLimit: --limit is the only bound on a listing of an
// append-only, never-compacted file, so it has to be the number a caller asked
// for, not the package default.
func TestProjectLearningsHonoursLimit(t *testing.T) {
	root := t.TempDir()
	projectSandboxLearning(t, root, 40)

	code, stdout, stderr := runProject(t, root, "", "learnings", "--limit", "3")
	if code != 0 {
		t.Fatalf("learnings exit code = %d, want 0: stderr=%q", code, stderr)
	}
	rows := projectEntryLines(stdout)
	if len(rows) != 3 {
		t.Fatalf("learnings printed %d rows, want 3:\n%s", len(rows), stdout)
	}
	for _, row := range rows {
		if !strings.Contains(row, "main: seeded learning") {
			t.Errorf("row is not rendered as \"[ts] source: text\": %q", row)
		}
	}
	if !strings.Contains(stdout, root) {
		t.Errorf("learnings did not print the resolved root:\n%s", stdout)
	}
}

// TestProjectLearningsClampsNonPositiveLimit: `--limit 0` is a typo, and the
// answer to a typo must not be an empty listing that reads as an empty memory.
func TestProjectLearningsClampsNonPositiveLimit(t *testing.T) {
	root := t.TempDir()
	projectSandboxLearning(t, root, 5)

	code, stdout, stderr := runProject(t, root, "", "learnings", "--limit", "0")
	if code != 0 {
		t.Fatalf("learnings exit code = %d, want 0: stderr=%q", code, stderr)
	}
	if got := len(projectEntryLines(stdout)); got != 5 {
		t.Errorf("--limit 0 printed %d rows, want the default listing (all 5 seeded):\n%s", got, stdout)
	}
}

// TestProjectLearningsMissingFileIsNotAnError: the empty case exits 0 so
// `late project learnings && next-step` keeps going on a fresh project.
func TestProjectLearningsMissingFileIsNotAnError(t *testing.T) {
	root := t.TempDir()

	code, stdout, stderr := runProject(t, root, "", "learnings")
	if code != 0 {
		t.Fatalf("learnings exit code = %d, want 0: stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "no learnings yet") {
		t.Errorf("learnings did not report an empty memory:\n%s", stdout)
	}
	if _, err := os.Stat(projectmem.Dir(root)); !os.IsNotExist(err) {
		t.Errorf("listing learnings created %s: stat err = %v", projectmem.Dir(root), err)
	}
}

// TestProjectUnknownSubcommandExitsTwo: usage on stderr with exit 2, matching
// handleExpandCommand — a mistake is explained where mistakes are read, and the
// exit code is the one a script branches on for "you typed it wrong".
func TestProjectUnknownSubcommandExitsTwo(t *testing.T) {
	root := t.TempDir()

	code, stdout, stderr := runProject(t, root, "", "nope")
	if code != 2 {
		t.Fatalf("unknown subcommand exit code = %d, want 2: stderr=%q", code, stderr)
	}
	if !strings.Contains(stderr, "unknown late project subcommand") || !strings.Contains(stderr, "usage: late project") {
		t.Errorf("usage was not printed on stderr:\n%s", stderr)
	}
	if stdout != "" {
		t.Errorf("a usage error printed on stdout:\n%s", stdout)
	}
	if _, err := os.Stat(projectmem.Dir(root)); !os.IsNotExist(err) {
		t.Errorf("a usage error created %s: stat err = %v", projectmem.Dir(root), err)
	}
}

// TestProjectHelpExitsZeroOnStdout: help was asked for and help was given, so
// it is stdout and 0 — the mirror of the error path above.
func TestProjectHelpExitsZeroOnStdout(t *testing.T) {
	root := t.TempDir()

	for _, verb := range []string{"-h", "--help", "help"} {
		code, stdout, stderr := runProject(t, root, "", verb)
		if code != 0 {
			t.Errorf("%s exit code = %d, want 0: stderr=%q", verb, code, stderr)
		}
		if !strings.Contains(stdout, "usage: late project") || !strings.Contains(stdout, "learnings") {
			t.Errorf("%s did not print the usage on stdout:\n%s", verb, stdout)
		}
		if stderr != "" {
			t.Errorf("%s wrote to stderr: %q", verb, stderr)
		}
	}
}

// TestProjectVerbRejectsExtraArguments keeps `notes extra` from rendering a
// file nobody asked about.
func TestProjectVerbRejectsExtraArguments(t *testing.T) {
	root := t.TempDir()

	code, stdout, stderr := runProject(t, root, "", "notes", "extra")
	if code != 2 {
		t.Fatalf("exit code = %d, want 2: stderr=%q", code, stderr)
	}
	if stdout != "" || !strings.Contains(stderr, "takes no arguments") {
		t.Errorf("unexpected output: stdout=%q stderr=%q", stdout, stderr)
	}
}

// TestSaveProjectMemoryStateRecordsSessionAndSeq pins the only production writer
// of state.json. Two facts matter here and neither is visible from the package
// that owns the file: the sidecar must say which session wrote last AND how far
// the crash journal had advanced, because a resume that sees a seq of 0 cannot
// tell "this project never journalled" from "we wrote the sidecar before the
// journal's terminal record existed" — the latter is the ordering bug this test
// exists to catch, and it is silent everywhere else.
//
// The modes are asserted in the same test rather than left to projectmem: the
// writer here is the one a real run reaches for, and project memory holds prose
// about a private repository, so a 0644 sidecar committed by default is a leak,
// not a cosmetic slip.
func TestSaveProjectMemoryStateRecordsSessionAndSeq(t *testing.T) {
	root := t.TempDir()
	isolateJournalDir(t)

	const journalID = "projectmem-state-journal"
	j, err := recovery.Open(journalID)
	if err != nil {
		t.Fatalf("Open(%q): %v", journalID, err)
	}
	cp := recovery.NewCheckpointer(j)
	cp.RunStarted(journalID, root, "/tmp/history.json", 1)

	before := time.Now().UTC().Add(-time.Minute)
	saveProjectMemoryState(root, "sess-alpha", cp)
	after := time.Now().UTC().Add(time.Minute)

	fi, err := os.Stat(projectmem.StatePath(root))
	if err != nil {
		t.Fatalf("state.json was not written: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("state.json mode = %o, want 600", perm)
	}
	di, err := os.Stat(projectmem.Dir(root))
	if err != nil {
		t.Fatalf("stat %s: %v", projectmem.Dir(root), err)
	}
	if perm := di.Mode().Perm(); perm != 0o700 {
		t.Errorf("%s mode = %o, want 700", projectmem.Dir(root), perm)
	}

	st, err := projectmem.LoadState(root)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if st.LastSessionID != "sess-alpha" {
		t.Errorf("LastSessionID = %q, want %q", st.LastSessionID, "sess-alpha")
	}
	seq := cp.LastSeq()
	if seq <= 0 {
		t.Fatalf("cp.LastSeq() = %d; the fixture journalled nothing, so the seq assertion below would prove nothing", seq)
	}
	if st.LastJournalSeq != seq {
		t.Errorf("LastJournalSeq = %d, want the journal's %d", st.LastJournalSeq, seq)
	}
	if st.SchemaVersion != projectmem.StateSchemaVersion {
		t.Errorf("SchemaVersion = %d, want %d", st.SchemaVersion, projectmem.StateSchemaVersion)
	}
	if st.UpdatedAt.IsZero() {
		t.Errorf("UpdatedAt is zero; status would render %q", "never")
	}
	if st.UpdatedAt.Before(before) || st.UpdatedAt.After(after) {
		t.Errorf("UpdatedAt = %v, want a wall-clock time within [%v, %v]", st.UpdatedAt, before, after)
	}
	if st.InjectedLearnings != 0 {
		t.Errorf("InjectedLearnings = %d, want 0 (nothing in this path counts injections)", st.InjectedLearnings)
	}

	// Seed a field this writer does not own, then write again: a
	// read-modify-write that rebuilt the struct from scratch would blank the
	// project root, and nothing else in the pipeline would notice until a
	// successor run resolved the wrong project.
	st.ProjectRoot = root
	if err := projectmem.SaveState(root, st); err != nil {
		t.Fatalf("seeding ProjectRoot: %v", err)
	}
	cp.TurnCommitted([]string{"call_a"}, 2)
	advanced := cp.LastSeq()
	saveProjectMemoryState(root, "sess-beta", cp)

	got, err := projectmem.LoadState(root)
	if err != nil {
		t.Fatalf("LoadState after the second save: %v", err)
	}
	if got.LastSessionID != "sess-beta" {
		t.Errorf("LastSessionID = %q after the second save, want %q", got.LastSessionID, "sess-beta")
	}
	if got.LastJournalSeq < seq {
		t.Errorf("LastJournalSeq went backwards: %d, want at least %d", got.LastJournalSeq, seq)
	}
	if got.LastJournalSeq != advanced {
		t.Errorf("LastJournalSeq = %d, want the journal's current %d", got.LastJournalSeq, advanced)
	}
	if got.ProjectRoot != root {
		t.Errorf("ProjectRoot = %q, want it carried forward as %q", got.ProjectRoot, root)
	}
	if got.InjectedLearnings != 0 {
		t.Errorf("InjectedLearnings = %d, want 0", got.InjectedLearnings)
	}

	// The whole file must still be exactly one object with the six keys the
	// struct declares: LoadState swallows a corrupt file into the zero State
	// with a nil error, so a writer that emitted two concatenated objects or
	// renamed a key would pass every field assertion above unnoticed.
	data, err := os.ReadFile(projectmem.StatePath(root))
	if err != nil {
		t.Fatalf("reading state.json: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("state.json is not one JSON object: %v\n%s", err, data)
	}
	if len(raw) != 6 {
		t.Errorf("state.json has %d keys, want the 6 declared fields:\n%s", len(raw), data)
	}
}

// TestSaveProjectMemoryStateSkipsWithoutRootOrSession pins the two early
// returns. Project memory off must not litter a repository with a `.late/`
// directory, because that directory is committed by default: a sidecar written
// by a run the user explicitly disabled shows up in someone's diff and then in
// history, where deleting it costs a second commit.
//
// The empty-root case stats the relative ".late" that projectmem.Dir("")
// yields, i.e. the test's own working directory — asserting "no absolute path
// was created" is impossible for an empty root, so the absence of the directory
// under the cwd is the strongest available statement.
func TestSaveProjectMemoryStateSkipsWithoutRootOrSession(t *testing.T) {
	for _, tc := range []struct {
		name    string
		root    string
		session string
	}{
		{"project memory disabled", "", "sess-present"},
		{"anonymous session", t.TempDir(), ""},
	} {
		saveProjectMemoryState(tc.root, tc.session, nil)
		if _, err := os.Stat(projectmem.Dir(tc.root)); !os.IsNotExist(err) {
			t.Errorf("%s: wrote %s (stat err = %v, want os.ErrNotExist)", tc.name, projectmem.Dir(tc.root), err)
		}
	}

	// The mirror case: a lost journal must not lose the sidecar. LastSeq is
	// nil-receiver safe precisely so a run whose journal could not be opened
	// still records that it was here; dropping the write instead would leave
	// status claiming "never" about a run that completed.
	root := t.TempDir()
	saveProjectMemoryState(root, "sess-no-journal", nil)

	st, err := projectmem.LoadState(root)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if st.LastSessionID != "sess-no-journal" {
		t.Errorf("LastSessionID = %q, want %q (a nil checkpointer must not skip the write)", st.LastSessionID, "sess-no-journal")
	}
	if st.LastJournalSeq != 0 {
		t.Errorf("LastJournalSeq = %d, want 0 for a nil checkpointer", st.LastJournalSeq)
	}
	if st.UpdatedAt.IsZero() {
		t.Errorf("UpdatedAt is zero; the sidecar was not stamped")
	}
}

// TestProjectStatusShowsSavedStateSession is the user-visible half of the fix.
// state.json had no production caller, so `late project status` printed
// "last session -, updated never" for every repository forever — a diagnostic
// that can only ever report nothing is worse than no diagnostic, because it
// teaches the reader to ignore the line. One save through the real writer has
// to move both fields.
func TestProjectStatusShowsSavedStateSession(t *testing.T) {
	root := t.TempDir()
	projectSandboxLearning(t, root, 1)
	saveProjectMemoryState(root, "sess-visible", nil)

	code, stdout, stderr := runProject(t, root, "", "status")
	if code != 0 {
		t.Fatalf("status exit code = %d, want 0: stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "last session sess-visible") {
		t.Errorf("status does not report the session the run saved:\n%s", stdout)
	}
	if strings.Contains(stdout, "never") {
		t.Errorf("status still renders the timestamp as never after a save:\n%s", stdout)
	}

	var line string
	for _, l := range strings.Split(stdout, "\n") {
		if strings.HasPrefix(l, "state:") {
			line = l
			break
		}
	}
	if line == "" {
		t.Fatalf("status printed no \"state:\" line:\n%s", stdout)
	}
	// A bare "20" anywhere would pass a substring check while printing e.g.
	// "updated 0", so the rendered timestamp is matched in the layout
	// projectTSLayout actually uses.
	if !regexp.MustCompile(`\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}`).MatchString(line) {
		t.Errorf("state line does not carry a %q timestamp: %q", "2006-01-02 15:04:05", line)
	}
}

// projectLearnSeed builds a fixture by driving the REAL `learn` verb and fails
// the test if the seed itself did not exit 0: a fixture that silently wrote
// nothing would turn every later `search` assertion into a pass about nothing.
//
// Flags go BEFORE the text because `learn` parses with a native flag.FlagSet, so
// everything after the first non-flag word IS the fact, dashes included. That
// asymmetry with `search` (whose flags may appear on either side of the query,
// thanks to splitProjectSearchArgs) is part of the contract, and a fixture
// written as `learn "<text>" -key K` would document the opposite.
func projectLearnSeed(t *testing.T, root string, args ...string) string {
	t.Helper()
	code, stdout, stderr := runProject(t, root, "", append([]string{"learn"}, args...)...)
	if code != 0 {
		t.Fatalf("seed `learn %v` exit code = %d, want 0: stdout=%q stderr=%q", args, code, stdout, stderr)
	}
	return stdout
}

// projectLogRecords decodes learnings.jsonl so a test can assert what reached
// disk rather than what was printed. `already recorded` and `recorded 1
// learning` are competing claims about a write, and only the file's line count
// can adjudicate them.
func projectLogRecords(t *testing.T, root string) []projectmem.Learning {
	t.Helper()
	data, err := os.ReadFile(projectmem.LearningsPath(root))
	if err != nil {
		t.Fatalf("reading learnings.jsonl: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	out := make([]projectmem.Learning, 0, len(lines))
	for i, line := range lines {
		var rec projectmem.Learning
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("learnings.jsonl line %d is not a projectmem.Learning: %v\n%s", i+1, err, line)
		}
		out = append(out, rec)
	}
	return out
}

// The two honesty headers `search` may print, pinned as the exact strings
// production writes: the whole point of the pair is that a reader cannot
// mistake one for the other.
const (
	projectRankedHeader  = "Ranked by relevance, best first."
	projectRecencyHeader = "NOT ranked by relevance"

	// projectSupersedeFacet is the -key used by the fixtures that need a slot
	// with two records in it.
	projectSupersedeFacet = "podman-sync"
)

// TestProjectSearchPopulatedRootPrintsHonestyNoteAndHit covers the positive text
// path. Three claims must be on the screen together: WHICH project was
// searched, whether the order means relevance, and what the scorer caveated.
//
// The fixture writes one keyed pair through the real write path, so the older
// record is superseded at read time and Query's Note reports "1 superseded" on
// EVERY branch, ranked or not. That keeps the `note:` assertion non-vacuous: it
// cannot be satisfied by an empty Note the renderer skipped, and it is exactly
// the number a reader needs in order to know the list is not showing both
// halves of one slot.
func TestProjectSearchPopulatedRootPrintsHonestyNoteAndHit(t *testing.T) {
	root := t.TempDir()
	projectLearnSeed(t, root, "-key", projectSupersedeFacet, "-kind", "gotcha",
		"-path", "cmd/late/project.go", "podman test copies the .late dir back out of the container")
	projectLearnSeed(t, root, "-key", projectSupersedeFacet, "podman test now bind-mounts .late read-only")

	code, stdout, stderr := runProject(t, root, "", "search", "podman")
	if code != 0 {
		t.Fatalf("search exit code = %d, want 0: stderr=%q", code, stderr)
	}
	if stderr != "" {
		t.Errorf("text mode wrote to stderr (the root line belongs on stdout): %q", stderr)
	}
	if !strings.Contains(stdout, root) {
		t.Errorf("search did not name the resolved root:\n%s", stdout)
	}
	if !strings.Contains(stdout, "search: text=podman") {
		t.Errorf("search did not echo the query it ran:\n%s", stdout)
	}

	// Exactly one honesty header: both would contradict each other, and neither
	// would leave the reader to infer a ranking from a bare list.
	hasRanked := strings.Contains(stdout, projectRankedHeader)
	hasRecency := strings.Contains(stdout, projectRecencyHeader)
	if hasRanked == hasRecency {
		t.Errorf("expected exactly one honesty header (ranked=%v, recency=%v):\n%s", hasRanked, hasRecency, stdout)
	}

	// The Note is ALWAYS printed, and here it must be the supersede count.
	if !strings.Contains(stdout, "note:") || !strings.Contains(stdout, "superseded") {
		t.Errorf("search did not print Query's supersede caveat:\n%s", stdout)
	}

	// The survivor is listed and the record it shadows is not: that is the
	// read-time collapse reaching the terminal, and it holds on both branches.
	if !strings.Contains(stdout, "bind-mounts .late read-only") {
		t.Errorf("search did not print the newest record for the key:\n%s", stdout)
	}
	if strings.Contains(stdout, "copies the .late dir back") {
		t.Errorf("search printed a superseded record as if it were current:\n%s", stdout)
	}
}

// TestProjectSearchEmptyRootIsFriendlyAndCreatesNothing is the read-only rule for
// the newest verb. "Nothing recorded yet" is exit 0 so `search && next-step`
// keeps going on a young project, and it must not initialise `.late`: the
// directory is committed, so a diagnostic that dirties a checkout makes
// "has anything been written here?" unanswerable the second time it is asked.
func TestProjectSearchEmptyRootIsFriendlyAndCreatesNothing(t *testing.T) {
	root := t.TempDir()

	code, stdout, stderr := runProject(t, root, "", "search", "podman")
	if code != 0 {
		t.Fatalf("search on an empty memory exit code = %d, want 0: stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "no learnings recorded yet") {
		t.Errorf("search did not give the friendly empty-memory message:\n%s", stdout)
	}
	if !strings.Contains(stdout, "late project learn") {
		t.Errorf("the empty-memory message does not say how to record one:\n%s", stdout)
	}
	if strings.Contains(stdout, "could not be read") {
		t.Errorf("an absent memory was reported as unreadable:\n%s", stdout)
	}
	if stderr != "" {
		t.Errorf("an empty memory wrote to stderr:\n%s", stderr)
	}
	if _, err := os.Stat(projectmem.Dir(root)); !os.IsNotExist(err) {
		t.Errorf("search created %s: stat err = %v, want os.ErrNotExist", projectmem.Dir(root), err)
	}
}

// TestProjectSearchJSONCarriesExactlyOneDocumentOnStdout pins the pipe contract,
// which is the entire reason --json exists: `search --json | jq` requires stdout
// to hold ONE parseable document and nothing else — no root line, no prose, no
// second value. The root and the Note are still said, on stderr, because a
// caveat nobody sees silently upgrades a fallback into an answer.
func TestProjectSearchJSONCarriesExactlyOneDocumentOnStdout(t *testing.T) {
	root := t.TempDir()
	projectLearnSeed(t, root, "-key", projectSupersedeFacet, "-kind", "gotcha",
		"-path", "cmd/late/project.go", "podman test copies the .late dir back out of the container")
	projectLearnSeed(t, root, "-key", projectSupersedeFacet, "podman test now bind-mounts .late read-only")
	projectLearnSeed(t, root, "unrelated fact about the release checklist")

	// Decoded into a LOCAL struct rather than production's, so the wire names are
	// pinned from the consumer's side: renaming `ranked` to `Ranked` or dropping
	// `superseded` breaks the caller this document exists for.
	type hitDoc struct {
		TS     string   `json:"ts"`
		Source string   `json:"source"`
		Text   string   `json:"text"`
		Score  float64  `json:"score"`
		Why    string   `json:"why"`
		Key    string   `json:"key"`
		Kind   string   `json:"kind"`
		Paths  []string `json:"paths"`
		Tags   []string `json:"tags"`
	}
	type searchDoc struct {
		Ranked     bool     `json:"ranked"`
		Note       string   `json:"note"`
		Scanned    int      `json:"scanned"`
		Total      int      `json:"total"`
		Superseded int      `json:"superseded"`
		Limit      int      `json:"limit"`
		Hits       []hitDoc `json:"hits"`
	}

	decode := func(stdout string) searchDoc {
		t.Helper()
		dec := json.NewDecoder(strings.NewReader(stdout))
		var doc searchDoc
		if err := dec.Decode(&doc); err != nil {
			t.Fatalf("stdout is not one JSON document: %v\n%s", err, stdout)
		}
		if dec.More() {
			t.Fatalf("stdout carries more than one JSON document:\n%s", stdout)
		}
		if rest := strings.TrimSpace(stdout[dec.InputOffset():]); rest != "" {
			t.Errorf("trailing junk after the JSON document: %q", rest)
		}
		return doc
	}

	var first []string
	for run := 1; run <= 2; run++ {
		code, stdout, stderr := runProject(t, root, "", "search", "podman", "--json")
		if code != 0 {
			t.Fatalf("run %d: exit code = %d, want 0: stderr=%q", run, code, stderr)
		}
		doc := decode(stdout)

		// stdout carries the document and NOTHING else. "note: " is the human
		// rendering and cannot occur inside the document, where the key is
		// quoted as `"note":`.
		for _, leak := range []string{"project: " + root, "note: ", "search: text="} {
			if strings.Contains(stdout, leak) {
				t.Errorf("run %d: stdout leaked %q; the root and the note belong on stderr:\n%s", run, leak, stdout)
			}
		}
		if !strings.Contains(stderr, root) {
			t.Errorf("run %d: stderr does not name the searched root:\n%s", run, stderr)
		}
		if !strings.Contains(stderr, "note: ") {
			t.Errorf("run %d: stderr does not carry the Note:\n%s", run, stderr)
		}

		if doc.Scanned != 3 {
			t.Errorf("run %d: scanned = %d, want all 3 records read", run, doc.Scanned)
		}
		if doc.Superseded != 1 {
			t.Errorf("run %d: superseded = %d, want the shadowed record reported, not merely implied by a smaller total", run, doc.Superseded)
		}
		if doc.Total != 2 {
			t.Errorf("run %d: total = %d, want the 2 survivors of the supersede collapse", run, doc.Total)
		}
		if doc.Limit != 8 {
			t.Errorf("run %d: limit = %d, want the search default (8)", run, doc.Limit)
		}
		if doc.Note == "" {
			t.Errorf("run %d: note is empty inside the document; the caveats ride with the hits", run)
		}
		if len(doc.Hits) == 0 {
			t.Fatalf("run %d: hits is empty, but the fixture recorded podman twice:\n%s", run, stdout)
		}
		for _, h := range doc.Hits {
			if h.Text == "" || h.Source != projectCLISource {
				t.Errorf("run %d: hit %+v must carry its text and the cli source", run, h)
			}
		}
		if doc.Ranked {
			for i := 1; i < len(doc.Hits); i++ {
				if doc.Hits[i-1].Score < doc.Hits[i].Score {
					t.Errorf("run %d: a ranked document is not best-first at %d: %+v", run, i, doc.Hits)
				}
			}
		}

		texts := make([]string, 0, len(doc.Hits))
		for _, h := range doc.Hits {
			texts = append(texts, h.Text)
		}
		if run == 1 {
			first = texts
			continue
		}
		// Run two is served from the index cache run one wrote. Same log, same
		// query, same order — or the determinism this package keeps promising
		// (and the diffs a `--json | diff` consumer relies on) are a lie.
		if len(texts) != len(first) {
			t.Fatalf("hit count changed between runs: %d then %d", len(first), len(texts))
		}
		for i := range texts {
			if texts[i] != first[i] {
				t.Errorf("hit order is not stable across invocations at %d: %q then %q", i, first[i], texts[i])
			}
		}
	}
}

// TestProjectSearchJSONEncodesNoHitsAsAnArray: "no hits" and "no such field" are
// different statements to a consumer. Hits is built as an empty slice precisely
// so an empty answer encodes as [] and not as null — and unlike the text
// rendering, a `null` here would parse happily into a nil slice and be invisible
// to every other assertion in this file.
func TestProjectSearchJSONEncodesNoHitsAsAnArray(t *testing.T) {
	root := t.TempDir()

	code, stdout, stderr := runProject(t, root, "", "search", "podman", "--json")
	if code != 0 {
		t.Fatalf("searching an empty memory exit code = %d, want 0: stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, `"hits": []`) {
		t.Errorf("an empty hit list is not encoded as []:\n%s", stdout)
	}
	if strings.Contains(stdout, `"hits": null`) {
		t.Errorf("an empty hit list is encoded as null:\n%s", stdout)
	}
}

// TestProjectSearchWithNoQueryAndNoFilterExitsTwo: an empty query is a legitimate
// search only when a filter gives it a subject. With neither there is nothing to
// rank and nothing to narrow, and printing the tail would look like a search
// result while being `learnings` by another name — so it is refused (exit 2,
// usage on stderr) rather than answered, and refused before the root is resolved
// so nothing can be created on the way out.
func TestProjectSearchWithNoQueryAndNoFilterExitsTwo(t *testing.T) {
	root := t.TempDir()

	code, stdout, stderr := runProject(t, root, "", "search")
	if code != 2 {
		t.Fatalf("bare `search` exit code = %d, want 2: stderr=%q", code, stderr)
	}
	if stdout != "" {
		t.Errorf("a usage error printed on stdout:\n%s", stdout)
	}
	if !strings.Contains(stderr, "needs something to look for") || !strings.Contains(stderr, "usage: late project") {
		t.Errorf("bare `search` did not explain itself on stderr:\n%s", stderr)
	}
	if _, err := os.Stat(projectmem.Dir(root)); !os.IsNotExist(err) {
		t.Errorf("a usage error created %s: stat err = %v", projectmem.Dir(root), err)
	}
}

// TestProjectSearchUnknownKindExitsTwoAndPrintsTheVocabulary: a bad --kind is a
// command-line mistake, and an unknown kind would ALSO match nothing — printing
// an empty result would blame the memory for the typo. The vocabulary is printed
// because "constraint | gotcha | decision | verification | other" is the thing
// the reader has to choose from, and it is refused before any filesystem access.
func TestProjectSearchUnknownKindExitsTwoAndPrintsTheVocabulary(t *testing.T) {
	root := t.TempDir()
	projectLearnSeed(t, root, "-kind", "gotcha", "a fact with a real kind on it")

	for _, args := range [][]string{
		{"search", "fact", "--kind", "contrain"},
		{"search", "--kind", "contrain", "fact"},
	} {
		code, stdout, stderr := runProject(t, root, "", args...)
		if code != 2 {
			t.Fatalf("`%v` exit code = %d, want 2: stderr=%q", args, code, stderr)
		}
		if stdout != "" {
			t.Errorf("`%v` printed on stdout:\n%s", args, stdout)
		}
		for _, kind := range []string{"constraint", "gotcha", "decision", "verification", "other"} {
			if !strings.Contains(stderr, kind) {
				t.Errorf("`%v` stderr omits the kind %q:\n%s", args, kind, stderr)
			}
		}
	}
}

// TestProjectSearchClampsAHugeLimit: --limit is a ceiling that protects the
// reader, and a request above it is an enthusiastic caller rather than a
// mistake — 100000 is served as the ceiling, not refused. What MUST change is
// the number the command reports, in both the header and the JSON document:
// printing the requested limit would claim a search that did not run.
func TestProjectSearchClampsAHugeLimit(t *testing.T) {
	root := t.TempDir()
	projectLearnSeed(t, root, "podman test bind-mounts .late read-only")

	code, stdout, stderr := runProject(t, root, "", "search", "podman", "--limit", "100000")
	if code != 0 {
		t.Fatalf("an over-large --limit exit code = %d, want 0 (clamped, not rejected): stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "limit=50") {
		t.Errorf("the header does not report the clamped limit:\n%s", stdout)
	}
	if strings.Contains(stdout, "limit=100000") {
		t.Errorf("the header echoes the requested limit instead of the honoured one:\n%s", stdout)
	}

	// The same number through the JSON field, so `search --json` cannot report a
	// limit the caller's terminal said something different from.
	code, stdout, stderr = runProject(t, root, "", "search", "podman", "--limit", "100000", "--json")
	if code != 0 {
		t.Fatalf("--json exit code = %d, want 0: stderr=%q", code, stderr)
	}
	var doc struct {
		Limit int `json:"limit"`
	}
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
		t.Fatalf("decoding the search document: %v\n%s", err, stdout)
	}
	if doc.Limit != 50 {
		t.Errorf("JSON limit = %d, want the clamped 50:\n%s", doc.Limit, stdout)
	}
}

// TestProjectSearchAbsolutePathInsideRootMatchesRelativeFacets pins the
// relativisation fix. Stored paths are ALWAYS repo-relative (NormalizePaths
// refuses to store an absolute one, because a shared memory file must not leak a
// home layout), while the path a human actually holds is the absolute one the
// terminal just printed. Without the query-side translation the exact path
// `late project` itself printed would find nothing — so this asserts the match
// AND that the record was stored relatively.
func TestProjectSearchAbsolutePathInsideRootMatchesRelativeFacets(t *testing.T) {
	root := t.TempDir()
	const storedRel = "cmd/late/project.go"
	projectLearnSeed(t, root, "-key", "root-resolution", "-path", storedRel,
		"the CLI resolves its own project root and prints it on every verb")

	// The stored form, independently: an absolute path must never reach disk.
	records := projectLogRecords(t, root)
	if len(records) != 1 || strings.Join(records[0].Paths, ",") != storedRel {
		t.Fatalf("the record was not stored with the repo-relative path %q: %+v", storedRel, records)
	}

	code, stdout, stderr := runProject(t, root, "", "search", "-path", filepath.Join(root, storedRel))
	if code != 0 {
		t.Fatalf("search -path <absolute inside the root> exit code = %d, want 0: stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "resolves its own project root") {
		t.Errorf("the absolute -path did not match the relatively-stored facet:\n%s", stdout)
	}
	// The filter is echoed in the form Query matched ON, not the caller's
	// spelling: the header documents the search that actually ran.
	if !strings.Contains(stdout, "path="+storedRel) {
		t.Errorf("the header does not echo the repo-relative filter:\n%s", stdout)
	}
	if strings.Contains(stdout, "path="+filepath.Join(root, storedRel)) {
		t.Errorf("the header echoes the absolute path it rewrote:\n%s", stdout)
	}
	// A filter with no query text is a listing, and a listing says recency.
	if !strings.Contains(stdout, projectRecencyHeader) {
		t.Errorf("a filtered listing was not labelled as recency:\n%s", stdout)
	}
}

// TestProjectSearchPathOutsideRootNamesTheRoot: a path that maps to nothing is
// OUTSIDE this project, and that is a different fact from Query's
// "rejected: not repo-relative" — true of the string, wrong about the cause, and
// a message that sends the user off to rewrite a path that was already right.
// Nor may the filter be dropped silently, which would answer a wider question
// than the one asked. So: exit 2, naming the root it is outside.
func TestProjectSearchPathOutsideRootNamesTheRoot(t *testing.T) {
	root := t.TempDir()
	projectLearnSeed(t, root, "-path", "cmd/late/project.go", "a fact about the CLI's own root")

	code, stdout, stderr := runProject(t, root, "", "search", "-path", "/etc/passwd")
	if code != 2 {
		t.Fatalf("search -path /etc/passwd exit code = %d, want 2: stderr=%q", code, stderr)
	}
	if stdout != "" {
		t.Errorf("a refused -path printed on stdout (an unfiltered listing would be the silent-wider bug):\n%s", stdout)
	}
	if !strings.Contains(stderr, "outside the project root") || !strings.Contains(stderr, root) {
		t.Errorf("the refusal does not name the project root it is outside:\n%s", stderr)
	}
	if strings.Contains(stderr, "not repo-relative") {
		t.Errorf("the refusal blames the caller's spelling instead of the root:\n%s", stderr)
	}
}

// TestProjectLearnRecordsFacetsAndTheyReachTheListing pins the write side of the
// facets: -key is the logical slot that lets a later record supersede this one
// without rewriting the log, -kind says how the fact is to be used, and
// -path/-tag are the addresses a search and the injected prompt block match
// against.
//
// Asserted on disk AND through `learnings`, because a facet that is stored but
// never rendered (the `[key]` column) is a facet nobody can see and therefore a
// facet nobody will use. Both flag spellings are exercised (-path/--tag) since
// Go's FlagSet accepts either and only one test would catch a regression in the
// repeatable path.
func TestProjectLearnRecordsFacetsAndTheyReachTheListing(t *testing.T) {
	root := t.TempDir()

	out := projectLearnSeed(t, root,
		"-key", "Build Order", "-kind", "GOTCHA",
		"-path", "cmd/late/project.go", "-path", "Makefile",
		"--tag", "CI", "--tag", "podman",
		"make test must run inside the container or .late is written as root")

	// The write line reports the facets the record SURVIVED with — normalised
	// ("Build Order" → build-order, "GOTCHA" → gotcha, "CI" → ci) — because
	// AppendFact owns normalisation and reporting what was merely asked for
	// would claim facets the record does not have.
	for _, want := range []string{"key=build-order", "kind=gotcha",
		"paths=cmd/late/project.go,Makefile", "tags=ci,podman"} {
		if !strings.Contains(out, want) {
			t.Errorf("the write line does not report %s:\n%s", want, out)
		}
	}

	records := projectLogRecords(t, root)
	if len(records) != 1 {
		t.Fatalf("learn recorded %d records, want 1", len(records))
	}
	rec := records[0]
	if rec.Key != "build-order" {
		t.Errorf("stored Key = %q, want the slugified build-order", rec.Key)
	}
	if rec.Kind != projectmem.KindGotcha {
		t.Errorf("stored Kind = %q, want %q", rec.Kind, projectmem.KindGotcha)
	}
	if got := strings.Join(rec.Paths, ","); got != "cmd/late/project.go,Makefile" {
		t.Errorf("stored Paths = %q; a repeated -path must ACCUMULATE, not overwrite", got)
	}
	if got := strings.Join(rec.Tags, ","); got != "ci,podman" {
		t.Errorf("stored Tags = %q; a repeated --tag must ACCUMULATE, not overwrite", got)
	}
	if rec.Source != projectCLISource {
		t.Errorf("stored Source = %q, want %q", rec.Source, projectCLISource)
	}

	code, stdout, stderr := runProject(t, root, "", "learnings")
	if code != 0 {
		t.Fatalf("learnings exit code = %d, want 0: stderr=%q", code, stderr)
	}
	rows := projectEntryLines(stdout)
	if len(rows) != 1 {
		t.Fatalf("learnings printed %d rows, want 1:\n%s", len(rows), stdout)
	}
	if !strings.Contains(rows[0], "[build-order]") {
		t.Errorf("the listing does not render the key — the only hint in a listing that two lines describe the SAME slot: %q", rows[0])
	}
	// "[ts] source [key]: text" — the key is inserted BEFORE the colon, so a
	// test matching "cli:" would fail on every keyed row while a test matching
	// neither would pass on a row that lost the source.
	if !strings.Contains(rows[0], "cli [build-order]:") {
		t.Errorf("the row is not rendered as \"[ts] source [key]: text\": %q", rows[0])
	}
}

// TestProjectLearnInvalidKindExitsTwoAndWritesNothing: AppendFact DISCARDS an
// unknown kind silently, so a human typing "--kind contrain" would otherwise be
// told the fact was recorded while its facet quietly vanished. The refusal costs
// exit 2, the vocabulary, and NOTHING on disk — not even the `.late` directory,
// which is committed by default.
func TestProjectLearnInvalidKindExitsTwoAndWritesNothing(t *testing.T) {
	root := t.TempDir()

	code, stdout, stderr := runProject(t, root, "", "learn", "-kind", "contrain", "a gotcha about fsync ordering")
	if code != 2 {
		t.Fatalf("an invalid --kind exit code = %d, want 2: stderr=%q", code, stderr)
	}
	if stdout != "" {
		t.Errorf("a refused learn printed on stdout:\n%s", stdout)
	}
	for _, kind := range []string{"constraint", "gotcha", "decision", "verification", "other"} {
		if !strings.Contains(stderr, kind) {
			t.Errorf("the kind refusal omits %q from the vocabulary:\n%s", kind, stderr)
		}
	}
	if _, err := os.Stat(projectmem.Dir(root)); !os.IsNotExist(err) {
		t.Errorf("a refused learn still created %s: stat err = %v", projectmem.Dir(root), err)
	}
}

// TestProjectLearnSameTextIsDedupedWhileSameKeyUpdates pins both halves of the
// update-vs-duplicate distinction, which is the difference between a log that
// re-derives one fact forever and a log that records a decision changing:
//
//   - The SAME TEXT again is a duplicate: exit 0 (the fact IS recorded, the
//     caller is not wrong) saying `already recorded`, and the log's line count
//     must NOT move. A second identical line would make one fact look more
//     authoritative than it is.
//   - The SAME KEY with DIFFERENT TEXT is an update, and it MUST append. The log
//     is never rewritten, so an append is the only way a logical slot can change
//     at all; declining this one would make the memory un-updatable and is the
//     bug the pair of assertions exists to catch.
func TestProjectLearnSameTextIsDedupedWhileSameKeyUpdates(t *testing.T) {
	root := t.TempDir()
	const slot = "podman-sync"
	const text = "podman test bind-mounts .late read-only"

	first := projectLearnSeed(t, root, "-key", slot, text)
	if !strings.Contains(first, "recorded 1 learning") {
		t.Errorf("the first learn did not report a write:\n%s", first)
	}
	records := projectLogRecords(t, root)
	if len(records) != 1 {
		t.Fatalf("the first learn wrote %d records, want 1", len(records))
	}
	firstTS := records[0].TS

	// Half one: the identical text again, one more time.
	code, stdout, stderr := runProject(t, root, "", "learn", "-key", slot, text)
	if code != 0 {
		t.Fatalf("a duplicate learn exit code = %d, want 0 (the fact IS recorded): stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "already recorded") {
		t.Errorf("a duplicate learn did not say `already recorded`:\n%s", stdout)
	}
	if strings.Contains(stdout, "recorded 1 learning") {
		t.Errorf("a duplicate learn claimed a write it did not perform:\n%s", stdout)
	}
	// The date printed is the EXISTING record's — the only honest date for a
	// fact that was recorded earlier.
	if !strings.Contains(stdout, firstTS) {
		t.Errorf("`already recorded` does not quote the existing record's ts %q:\n%s", firstTS, stdout)
	}
	if again := projectLogRecords(t, root); len(again) != 1 {
		t.Fatalf("the duplicate learn appended: the log holds %d records, want 1\n%+v", len(again), again)
	}

	// Half two: same slot, different sentence. This one MUST write.
	updated := projectLearnSeed(t, root, "-key", slot,
		"podman test bind-mounts .late read-only because the copy raced the fsync")
	if !strings.Contains(updated, "recorded 1 learning") {
		t.Errorf("a same-key different-text learn did not report a write:\n%s", updated)
	}
	if strings.Contains(updated, "already recorded") {
		t.Errorf("an update was declined as a duplicate:\n%s", updated)
	}

	after := projectLogRecords(t, root)
	if len(after) != 2 {
		t.Fatalf("after an update the log holds %d records, want 2 (append-only, never rewritten)", len(after))
	}
	if after[0].Key != slot || after[1].Key != slot {
		t.Errorf("both records must carry the slot they share: %q then %q", after[0].Key, after[1].Key)
	}
	if after[0].Text == after[1].Text {
		t.Errorf("the update appended the same text twice: %q", after[1].Text)
	}

	// And the update is what search reports, so the pair is visible as one slot
	// with one current answer rather than two facts of equal standing.
	code, stdout, stderr = runProject(t, root, "", "search", "fsync")
	if code != 0 {
		t.Fatalf("search after the update exit code = %d, want 0: stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "raced the fsync") {
		t.Errorf("search did not print the updating record:\n%s", stdout)
	}
	if !strings.Contains(stdout, "superseded") {
		t.Errorf("search did not report that the older record for the slot is shadowed:\n%s", stdout)
	}
}

// projectInsideRoot is the stored facet used by the absolute-path pair below: a
// real-looking repo-relative address that survives NormalizePaths untouched, so
// the only variable under test is the coordinate system the caller passed in.
const projectInsideRoot = "cmd/late/project.go"

// TestProjectLearnAbsolutePathInsideRootStoresRelativeAndSearchFindsIt is the
// asymmetry closed: `project_memory action:"append"` already relativised its
// paths, but the CLI — where a human pastes the absolute path the terminal just
// printed — handed it straight to NormalizePaths, which refuses absolutes, so
// the facet vanished and no later `-path` search could ever surface the fact.
//
// Asserted as a PAIR because each half alone proves little: the write must store
// the repo-relative form (an absolute path must never reach a committed memory
// file, and a store that kept the absolute one would "pass" a search only by
// breaking the other rule), and `search -path <the same absolute path>` must then
// match the relatively-stored record. The write is asserted on the decoded JSONL,
// not on the printed line, because the printed line is a claim about the write
// and the file is the write.
func TestProjectLearnAbsolutePathInsideRootStoresRelativeAndSearchFindsIt(t *testing.T) {
	root := t.TempDir()
	abs := filepath.Join(root, projectInsideRoot)

	out := projectLearnSeed(t, root, "-path", abs,
		"the CLI accepts the absolute path the terminal printed and stores it relatively")

	// The success line reports the facets the record SURVIVED with, so it must
	// name the relativised address — and must not echo the absolute one back as
	// if it had been stored.
	if !strings.Contains(out, "paths="+projectInsideRoot) {
		t.Errorf("the write line does not report the repo-relative facet %q:\n%s", projectInsideRoot, out)
	}
	if strings.Contains(out, "paths="+abs) {
		t.Errorf("the write line claims the absolute path was stored:\n%s", out)
	}

	records := projectLogRecords(t, root)
	if len(records) != 1 {
		t.Fatalf("learn wrote %d records, want 1", len(records))
	}
	if got := strings.Join(records[0].Paths, ","); got != projectInsideRoot {
		t.Errorf("stored Paths = %q, want the repo-relative %q", got, projectInsideRoot)
	}
	// Belt and braces on the storage rule: no absolute form of any kind may
	// appear anywhere in the log file.
	data, err := os.ReadFile(projectmem.LearningsPath(root))
	if err != nil {
		t.Fatalf("reading learnings.jsonl: %v", err)
	}
	if strings.Contains(string(data), abs) {
		t.Errorf("learnings.jsonl leaked the absolute path %s:\n%s", abs, data)
	}

	// The other half of the pair: the same absolute path the caller typed is now
	// a filter that matches what was stored.
	code, stdout, stderr := runProject(t, root, "", "search", "-path", abs)
	if code != 0 {
		t.Fatalf("search -path <absolute inside the root> exit code = %d, want 0: stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "stores it relatively") {
		t.Errorf("the absolute -path did not match the record learn just stored — the whole point of relativising on write:\n%s", stdout)
	}
	if !strings.Contains(stdout, "path="+projectInsideRoot) {
		t.Errorf("the search header does not echo the repo-relative filter it matched on:\n%s", stdout)
	}

	// And relativising must not have been mistaken for an error: the fact was
	// written, so there is nothing to warn about on a clean inside-the-root path.
	if strings.Contains(stderr, "outside the project root") {
		t.Errorf("an inside-the-root -path was reported as dropped:\n%s", stderr)
	}
}

// TestProjectLearnMixedPathsWriteTheFactAndNameTheDroppedOne is the case that has
// to be honest rather than silent: one address inside the project and one
// outside. The fact IS a fact about the project, so it is recorded (exit 0) with
// the mappable address, and the unmappable one is named on stderr together with
// the root it is outside — a facet that quietly disappeared would leave the
// caller believing the learning would surface on /etc/passwd's file tab.
func TestProjectLearnMixedPathsWriteTheFactAndNameTheDroppedOne(t *testing.T) {
	root := t.TempDir()

	code, stdout, stderr := runProject(t, root, "", "learn",
		"-path", "Makefile", "-path", "/etc/passwd",
		"make test must run inside the container or .late is written as root")
	if code != 0 {
		t.Fatalf("a partially unmappable --path exit code = %d, want 0 (the fact is about this project): stdout=%q stderr=%q", code, stdout, stderr)
	}

	// The learning is written, and with only the mappable address on it.
	records := projectLogRecords(t, root)
	if len(records) != 1 {
		t.Fatalf("the mixed-path learn wrote %d records, want 1", len(records))
	}
	if got := strings.Join(records[0].Paths, ","); got != "Makefile" {
		t.Errorf("stored Paths = %q, want only the mappable %q", got, "Makefile")
	}
	if !strings.Contains(stdout, "recorded 1 learning") || !strings.Contains(stdout, "paths=Makefile") {
		t.Errorf("the write line does not report the surviving facet:\n%s", stdout)
	}
	if strings.Contains(stdout, "/etc/passwd") {
		t.Errorf("stdout claims the outside-the-root path was recorded:\n%s", stdout)
	}

	// The dropped value is said, on stderr, and said with the root so the caller
	// can see WHICH project it is outside.
	if !strings.Contains(stderr, "/etc/passwd") {
		t.Errorf("stderr does not name the dropped -path value:\n%s", stderr)
	}
	if !strings.Contains(stderr, root) {
		t.Errorf("stderr does not name the project root the path is outside:\n%s", stderr)
	}
	if !strings.Contains(stderr, "outside the project root") {
		t.Errorf("stderr does not use the outside-the-root wording:\n%s", stderr)
	}
}

// TestProjectLearnAllPathsOutsideRootExitsTwoAndWritesNothing: every address the
// caller named lies outside this project, which is a typo rather than a fact
// about the repository. Recording it would append a facet-free learning the
// caller believes is file-scoped, so the verb refuses with the same wording (and
// exit code 2) `search -path /etc/passwd` uses, and creates NOTHING — not even
// `.late`, which is committed by default and would show up in a diff for a
// command line that wrote no memory.
func TestProjectLearnAllPathsOutsideRootExitsTwoAndWritesNothing(t *testing.T) {
	root := t.TempDir()

	code, stdout, stderr := runProject(t, root, "", "learn", "-path", "/etc/passwd",
		"a fact about something that is not in this repository at all")
	if code != 2 {
		t.Fatalf("an all-outside-the-root --path exit code = %d, want 2: stdout=%q stderr=%q", code, stdout, stderr)
	}
	if stdout != "" {
		t.Errorf("a refused learn printed on stdout (a %q line there would claim a write):\n%s", "recorded 1 learning", stdout)
	}
	for _, want := range []string{"/etc/passwd", "outside the project root", root, "nothing was written"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("the refusal omits %q:\n%s", want, stderr)
		}
	}
	if _, err := os.Stat(projectmem.Dir(root)); !os.IsNotExist(err) {
		t.Errorf("a refused learn still created %s: stat err = %v", projectmem.Dir(root), err)
	}
}
