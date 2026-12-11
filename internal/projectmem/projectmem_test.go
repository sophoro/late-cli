package projectmem

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

// --- test helpers -----------------------------------------------------------

// insideGitWorkTree reports whether dir resolves to a path that git considers
// inside a work tree. Root() deliberately prefers the git root, so a plain-dir
// subcase is only meaningful when the temp dir is NOT already inside a repo
// (TMPDIR can itself be checked out somewhere).
func insideGitWorkTree(t *testing.T, dir string) bool {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		return false
	}
	cmd := exec.Command("git", "rev-parse", "--is-inside-work-tree")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) == "true"
}

// sameDir compares two path spellings by inode, tolerating symlink-resolved
// aliases (macOS /tmp -> /private/tmp means `git rev-parse --show-toplevel`
// reports a different spelling than t.TempDir()).
func sameDir(t *testing.T, a, b string) bool {
	t.Helper()
	ai, err := os.Stat(a)
	if err != nil {
		t.Fatalf("Stat(%s): %v", a, err)
	}
	bi, err := os.Stat(b)
	if err != nil {
		t.Fatalf("Stat(%s): %v", b, err)
	}
	return os.SameFile(ai, bi)
}

// writeLearningsFile installs raw bytes as learnings.jsonl. Large fixtures go
// in through this rather than AppendLearning: the point of those cases is the
// read path, and 32 fsyncs per test would only measure the disk.
func writeLearningsFile(t *testing.T, root, content string) {
	t.Helper()
	if err := os.MkdirAll(Dir(root), 0700); err != nil {
		t.Fatalf("MkdirAll(%s): %v", Dir(root), err)
	}
	if err := os.WriteFile(LearningsPath(root), []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile(%s): %v", LearningsPath(root), err)
	}
}

func learningLine(t *testing.T, l Learning) string {
	t.Helper()
	data, err := json.Marshal(l)
	if err != nil {
		t.Fatalf("Marshal(%+v): %v", l, err)
	}
	return string(data) + "\n"
}

// jsonlFixture builds n complete records, oldest first, each carrying a
// sortable text and ts and optional extra padding.
func jsonlFixture(t *testing.T, n int, pad int) []Learning {
	t.Helper()
	out := make([]Learning, 0, n)
	var b strings.Builder
	for i := 0; i < n; i++ {
		l := Learning{
			// Whole seconds keep the RFC3339Nano rendering fixed-width, so the
			// textual order of ts matches the chronological order of the log.
			TS:     time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano),
			Source: fmt.Sprintf("src-%04d", i),
			Text:   fmt.Sprintf("learning-%04d %s", i, strings.Repeat("p", pad)),
		}
		out = append(out, l)
		b.WriteString(learningLine(t, l))
	}
	return out
}

func learningFileOf(t *testing.T, entries []Learning) string {
	t.Helper()
	var b strings.Builder
	for _, l := range entries {
		b.WriteString(learningLine(t, l))
	}
	return b.String()
}

// tmpResidue returns the names of any *.tmp left in dir — a crashed atomic
// write is allowed to leave at most that, and a successful one must leave none.
func tmpResidue(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			out = append(out, e.Name())
		}
	}
	return out
}

// --- Root -------------------------------------------------------------------

func TestRoot(t *testing.T) {
	t.Run("plain dir returns a non-empty cleaned path", func(t *testing.T) {
		dir := t.TempDir()
		if insideGitWorkTree(t, dir) {
			t.Skip("TMPDIR is itself inside a git work tree; Root must resolve to that repo")
		}
		nested := filepath.Join(dir, "sub", "dir")
		if err := os.MkdirAll(nested, 0700); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		got := Root(nested)
		if got == "" {
			t.Fatal("Root returned the empty string")
		}
		if got != filepath.Clean(nested) {
			t.Errorf("Root(%q) = %q, want %q", nested, got, filepath.Clean(nested))
		}
	})

	t.Run("nested dir inside a repo returns the repo root", func(t *testing.T) {
		if _, err := exec.LookPath("git"); err != nil {
			t.Skip("git not installed")
		}
		repo := t.TempDir()
		if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
			t.Fatalf("git init %s: %v: %s", repo, err, out)
		}
		nested := filepath.Join(repo, "internal", "deep")
		if err := os.MkdirAll(nested, 0700); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		got := Root(nested)
		if got == "" {
			t.Fatal("Root returned the empty string inside a repo")
		}
		if !sameDir(t, got, repo) {
			t.Errorf("Root(%q) = %q, want the repo root %q", nested, got, repo)
		}
	})

	t.Run("never fails, never empty", func(t *testing.T) {
		// Root's contract is that project identity cannot abort a run, so even
		// nonsensical input must yield a usable path.
		for _, cwd := range []string{"", "does-not-exist", "a/../b"} {
			if got := Root(cwd); got == "" {
				t.Errorf("Root(%q) = \"\", want a usable path", cwd)
			}
		}
	})
}

// --- Enabled ----------------------------------------------------------------

func TestEnabled(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		// Unset means ON: the flag is how a user turns the feature off.
		{"", true},
		// Only an explicit negative turns it off.
		{"off", false},
		{"OFF", false},
		{" Off ", false},
		{"false", false},
		{"0", false},
		{"no", false},
		{"none", false},
		{"disabled", false},
		// Anything else — including junk — stays ON.
		{"1", true},
		{"on", true},
		{"true", true},
		{"yes", true},
		{"garbage", true},
	} {
		if got := Enabled(tc.raw); got != tc.want {
			t.Errorf("Enabled(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

// --- paths ------------------------------------------------------------------

func TestPaths(t *testing.T) {
	root := filepath.Join(string(filepath.Separator), "repo")
	for _, tc := range []struct {
		name string
		got  string
		want string
	}{
		{"Dir", Dir(root), "/repo/.late"},
		{"NotesPath", NotesPath(root), "/repo/.late/NOTES.md"},
		{"LearningsPath", LearningsPath(root), "/repo/.late/learnings.jsonl"},
		{"StatePath", StatePath(root), "/repo/.late/state.json"},
		{"HandoffPath", HandoffPath(root), "/repo/.late/HANDOFF.md"},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, tc.got, tc.want)
		}
	}
}

// --- notes ------------------------------------------------------------------

func TestSaveNotesModesRewriteAndResidue(t *testing.T) {
	root := t.TempDir()

	if err := SaveNotes(root, "Use Go 1.22.\n"); err != nil {
		t.Fatalf("SaveNotes: %v", err)
	}

	info, err := os.Stat(Dir(root))
	if err != nil {
		t.Fatalf("Stat(%s): %v", Dir(root), err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Errorf("%s mode = %o, want 700", Dir(root), perm)
	}
	fi, err := os.Stat(NotesPath(root))
	if err != nil {
		t.Fatalf("Stat(%s): %v", NotesPath(root), err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("%s mode = %o, want 600", NotesPath(root), perm)
	}
	if r := tmpResidue(t, Dir(root)); len(r) != 0 {
		t.Errorf("temp residue after SaveNotes: %v", r)
	}

	// Full rewrite, not an append: NOTES.md is a curated document.
	if err := SaveNotes(root, "second pass"); err != nil {
		t.Fatalf("SaveNotes(rewrite): %v", err)
	}
	got, err := LoadNotes(root, 0)
	if err != nil {
		t.Fatalf("LoadNotes: %v", err)
	}
	if got != "second pass" {
		t.Errorf("notes after rewrite = %q, want %q", got, "second pass")
	}
	if r := tmpResidue(t, Dir(root)); len(r) != 0 {
		t.Errorf("temp residue after rewrite: %v", r)
	}

	// The only files that must ever exist are ours.
	entries, err := os.ReadDir(Dir(root))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "NOTES.md" {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf(".late/ contains %v, want only NOTES.md", names)
	}
}

func TestLoadNotes(t *testing.T) {
	tests := []struct {
		name    string
		content string
		write   bool
		budget  int
		want    string
	}{
		{name: "missing file is empty memory", write: false, budget: 0, want: ""},
		{name: "empty file", write: true, content: "", budget: 0, want: ""},
		{name: "whole file under budget", write: true, content: "Use Go 1.22.\n", budget: 4096, want: "Use Go 1.22.\n"},
		{name: "budget caps the read", write: true, content: strings.Repeat("x", 500), budget: 10, want: strings.Repeat("x", 10)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.write {
				if err := SaveNotes(root, tc.content); err != nil {
					t.Fatalf("SaveNotes: %v", err)
				}
			}
			got, err := LoadNotes(root, tc.budget)
			if err != nil {
				t.Fatalf("LoadNotes: %v", err)
			}
			if got != tc.want {
				t.Errorf("LoadNotes(budget=%d) = %q (len %d), want %q (len %d)",
					tc.budget, got, len(got), tc.want, len(tc.want))
			}
			if tc.budget > 0 && len(got) > tc.budget {
				t.Errorf("LoadNotes returned %d bytes, over budget %d", len(got), tc.budget)
			}
		})
	}
}

// --- learnings --------------------------------------------------------------

func TestAppendLearningText(t *testing.T) {
	long := strings.Repeat("é", 2000) // 2 bytes per rune: forces a rune-boundary cut

	tests := []struct {
		name       string
		source     string
		text       string
		wantText   string
		wantCut    bool
		maxTextLen int
	}{
		{name: "plain", source: "main", text: "go vet before commit", wantText: "go vet before commit"},
		{name: "CRLF collapsed", source: "main", text: "a\r\nb", wantText: "a b"},
		{name: "bare CR and LF collapsed", source: "c-1", text: "a\rb\nc\r\nd", wantText: "a b c d"},
		{name: "over-budget text truncated on a rune boundary", source: "main", text: long, wantCut: true, maxTextLen: LearningBudget},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if err := AppendLearning(root, tc.source, tc.text); err != nil {
				t.Fatalf("AppendLearning: %v", err)
			}

			// One call must be exactly one physical line, whatever the text held.
			raw, err := os.ReadFile(LearningsPath(root))
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			if !strings.HasSuffix(string(raw), "\n") {
				t.Errorf("learnings file does not end with a newline: %q", string(raw))
			}
			if n := strings.Count(string(raw), "\n"); n != 1 {
				t.Fatalf("file holds %d lines, want exactly 1: %q", n, string(raw))
			}

			fi, err := os.Stat(LearningsPath(root))
			if err != nil {
				t.Fatalf("Stat: %v", err)
			}
			if perm := fi.Mode().Perm(); perm != 0o600 {
				t.Errorf("learnings.jsonl mode = %o, want 600", perm)
			}

			got, err := TailLearnings(root, 0, 0)
			if err != nil {
				t.Fatalf("TailLearnings: %v", err)
			}
			if len(got) != 1 {
				t.Fatalf("len = %d, want 1", len(got))
			}
			if got[0].Source != tc.source {
				t.Errorf("Source = %q, want %q", got[0].Source, tc.source)
			}
			if tc.wantCut {
				if len(got[0].Text) > LearningBudget {
					t.Errorf("Text len = %d, want <= %d", len(got[0].Text), LearningBudget)
				}
				if !utf8.ValidString(got[0].Text) {
					t.Errorf("Text is not valid UTF-8 after truncation: %q", got[0].Text)
				}
				if !strings.HasSuffix(got[0].Text, "...") {
					t.Errorf("Text %q does not carry the truncation ellipsis", got[0].Text)
				}
			} else if got[0].Text != tc.wantText {
				t.Errorf("Text = %q, want %q", got[0].Text, tc.wantText)
			}
			if tc.maxTextLen > 0 && len(got[0].Text) > tc.maxTextLen {
				t.Errorf("Text len = %d, want <= %d", len(got[0].Text), tc.maxTextLen)
			}
		})
	}
}

// TestAppendLearningConcurrent is the multi-subagent safety contract: any number
// of children finishing at once must interleave whole records, never halves of
// two records. Run under -race.
func TestAppendLearningConcurrent(t *testing.T) {
	const writers = 32
	root := t.TempDir()

	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := AppendLearning(root, fmt.Sprintf("child-%02d", i), fmt.Sprintf("learning %02d", i)); err != nil {
				t.Errorf("AppendLearning(%d): %v", i, err)
			}
		}(i)
	}
	wg.Wait()

	raw, err := os.ReadFile(LearningsPath(root))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !strings.HasSuffix(string(raw), "\n") {
		t.Error("file does not end with a newline")
	}
	lines := strings.Split(string(raw), "\n")
	if lines[len(lines)-1] != "" {
		t.Errorf("last line is not newline-terminated: %q", lines[len(lines)-1])
	}
	if got := len(lines) - 1; got != writers {
		t.Fatalf("raw line count = %d, want exactly %d", got, writers)
	}
	for _, line := range lines[:len(lines)-1] {
		if strings.TrimSpace(line) == "" {
			t.Fatal("empty line in the middle of the log")
		}
		if !json.Valid([]byte(line)) {
			t.Errorf("line is not a complete JSON record: %q", line)
		}
	}

	got, err := TailLearnings(root, 1000, 0)
	if err != nil {
		t.Fatalf("TailLearnings: %v", err)
	}
	if len(got) != writers {
		t.Fatalf("parsed %d records, want exactly %d", len(got), writers)
	}
	seen := make(map[string]bool, writers)
	for _, l := range got {
		seen[l.Text] = true
	}
	if len(seen) != writers {
		t.Errorf("distinct texts = %d, want %d (a record was overwritten)", len(seen), writers)
	}
}

func TestTailLearnings(t *testing.T) {
	t.Run("missing file is not an error", func(t *testing.T) {
		got, err := TailLearnings(t.TempDir(), 0, 0)
		if err != nil {
			t.Fatalf("TailLearnings: %v", err)
		}
		if got != nil {
			t.Errorf("got %+v, want nil", got)
		}
	})

	t.Run("returns the newest maxEntries oldest-first", func(t *testing.T) {
		root := t.TempDir()
		entries := jsonlFixture(t, 500, 0)
		writeLearningsFile(t, root, learningFileOf(t, entries))

		got, err := TailLearnings(root, 10, 0)
		if err != nil {
			t.Fatalf("TailLearnings: %v", err)
		}
		if len(got) != 10 {
			t.Fatalf("len = %d, want 10", len(got))
		}
		for i, l := range got {
			want := entries[490+i]
			if !reflect.DeepEqual(l, want) {
				t.Errorf("entry %d = %+v, want %+v (order must be oldest→newest)", i, l, want)
			}
		}
	})

	t.Run("torn trailing half-line is skipped, not fatal", func(t *testing.T) {
		root := t.TempDir()
		entries := jsonlFixture(t, 3, 0)
		writeLearningsFile(t, root, learningFileOf(t, entries)+`{"ts":"2026-01-01T00:00:00Z","source":"src","text":"cut off mid re`)

		got, err := TailLearnings(root, 0, 0)
		if err != nil {
			t.Fatalf("TailLearnings with torn tail: %v", err)
		}
		if len(got) != 3 {
			t.Fatalf("len = %d, want the 3 complete records", len(got))
		}
		if !reflect.DeepEqual(got[2], entries[2]) {
			t.Errorf("last = %+v, want %+v", got[2], entries[2])
		}
	})

	t.Run("file larger than the read window is served from the tail", func(t *testing.T) {
		root := t.TempDir()
		entries := jsonlFixture(t, 6000, 200) // > 1 MiB of records
		file := learningFileOf(t, entries)
		if len(file) <= 1<<20 {
			t.Fatalf("fixture is only %d bytes, want > 1 MiB", len(file))
		}
		writeLearningsFile(t, root, file)

		got, err := TailLearnings(root, 10, 0)
		if err != nil {
			t.Fatalf("TailLearnings: %v", err)
		}
		if len(got) != 10 {
			t.Fatalf("len = %d, want 10", len(got))
		}
		if !reflect.DeepEqual(got[len(got)-1], entries[len(entries)-1]) {
			t.Errorf("last entry = %+v, want the newest %+v", got[len(got)-1], entries[len(entries)-1])
		}
		for i := 1; i < len(got); i++ {
			if got[i-1].TS >= got[i].TS {
				t.Errorf("entries %d/%d are out of order: %q then %q", i-1, i, got[i-1].TS, got[i].TS)
			}
		}
	})

	t.Run("maxEntries larger than the file returns everything", func(t *testing.T) {
		root := t.TempDir()
		entries := jsonlFixture(t, 2, 0)
		writeLearningsFile(t, root, learningFileOf(t, entries))

		got, err := TailLearnings(root, MaxLearnings, 0)
		if err != nil {
			t.Fatalf("TailLearnings: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("len = %d, want 2", len(got))
		}
	})
}

// --- state ------------------------------------------------------------------

func TestLoadStateMissingOrGarbage(t *testing.T) {
	tests := []struct {
		name    string
		content string
		write   bool
	}{
		{name: "missing file", write: false},
		{name: "empty file", write: true, content: ""},
		{name: "garbage bytes", write: true, content: "\x00\x01\xff not json \x7b"},
		{name: "truncated object", write: true, content: `{"schema_version":1,"project_roo`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.write {
				if err := os.MkdirAll(Dir(root), 0700); err != nil {
					t.Fatalf("MkdirAll: %v", err)
				}
				if err := os.WriteFile(StatePath(root), []byte(tc.content), 0o600); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
			}
			got, err := LoadState(root)
			if err != nil {
				t.Fatalf("LoadState must not fail on unusable state: %v", err)
			}
			if got != (State{}) {
				t.Errorf("got %+v, want the zero State", got)
			}
		})
	}
}

func TestSaveStateRoundTrip(t *testing.T) {
	root := t.TempDir()
	want := State{
		ProjectRoot:       root,
		LastSessionID:     "abc123",
		LastJournalSeq:    42,
		InjectedLearnings: 7,
		UpdatedAt:         time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}
	if err := SaveState(root, want); err != nil {
		t.Fatalf("SaveState: %v", err)
	}

	data, err := os.ReadFile(StatePath(root))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	for _, key := range []string{
		"schema_version", "project_root", "last_session_id",
		"last_journal_seq", "injected_learnings", "updated_at",
	} {
		if !strings.Contains(string(data), `"`+key+`"`) {
			t.Errorf("state.json is missing the snake_case key %q:\n%s", key, data)
		}
	}
	if r := tmpResidue(t, Dir(root)); len(r) != 0 {
		t.Errorf("temp residue after SaveState: %v", r)
	}

	got, err := LoadState(root)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if got.SchemaVersion != StateSchemaVersion {
		t.Errorf("SchemaVersion = %d, want %d (SaveState must stamp it)", got.SchemaVersion, StateSchemaVersion)
	}
	if got.ProjectRoot != want.ProjectRoot || got.LastSessionID != want.LastSessionID ||
		got.LastJournalSeq != want.LastJournalSeq || got.InjectedLearnings != want.InjectedLearnings {
		t.Errorf("round trip = %+v, want %+v", got, want)
	}
	if !got.UpdatedAt.Equal(want.UpdatedAt) {
		t.Errorf("UpdatedAt = %v, want %v", got.UpdatedAt, want.UpdatedAt)
	}
}
