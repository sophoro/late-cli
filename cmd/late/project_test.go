package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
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
