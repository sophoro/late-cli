package projectmem

import (
	"fmt"
	"strings"
	"testing"
)

// sampleLearnings is a deterministic fixture: RenderBlock must never call
// time.Now(), so tests too pass explicit timestamps.
func sampleLearnings() []Learning {
	return []Learning{
		{TS: "2026-01-01T00:00:00Z", Source: "main", Text: "go vet before commit"},
		{TS: "", Source: "child-1", Text: "no timestamp for this one"},
		{TS: "", Source: "", Text: "bare text, no prefixes"},
	}
}

func TestAssembleShape(t *testing.T) {
	got := assemble("/repo", "Use Go 1.22.", sampleLearnings(), true)

	want := strings.Join([]string{
		"# Project memory (.late/)",
		"Project root: /repo",
		"Use Go 1.22.",
		"",
		"## Recent learnings",
		"- [2026-01-01T00:00:00Z] main: go vet before commit",
		"- child-1: no timestamp for this one",
		"- bare text, no prefixes",
		`(older learnings omitted — call project_memory with action "read")`,
	}, "\n")

	if got != want {
		t.Errorf("assemble() =\n%q\nwant\n%q", got, want)
	}
	if strings.HasSuffix(got, "\n") {
		t.Error("block must not end with a newline (callers append \"\\n\\n\")")
	}
	if got != strings.TrimRight(got, " \t\n\r") {
		t.Error("block carries trailing whitespace")
	}
}

func TestAssembleVariants(t *testing.T) {
	tests := []struct {
		name      string
		notes     string
		learnings []Learning
		dropped   bool
		want      string
	}{
		{
			name:      "notes only, no learnings header at all",
			notes:     "Use Go 1.22.",
			learnings: nil,
			want: "# Project memory (.late/)\n" +
				"Project root: /repo\n" +
				"Use Go 1.22.",
		},
		{
			name:      "placeholder notes slot",
			notes:     noNotesText,
			learnings: []Learning{{TS: "T", Source: "s", Text: "x"}},
			want: "# Project memory (.late/)\n" +
				"Project root: /repo\n" +
				noNotesText + "\n\n" +
				"## Recent learnings\n" +
				"- [T] s: x",
		},
		{
			name:      "learning text is flattened to one line",
			notes:     "n",
			learnings: []Learning{{Source: "s", Text: "two\nlines"}},
			want: "# Project memory (.late/)\n" +
				"Project root: /repo\nn\n\n" +
				"## Recent learnings\n" +
				"- s: two lines",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := assemble("/repo", tc.notes, tc.learnings, tc.dropped); got != tc.want {
				t.Errorf("assemble() =\n%q\nwant\n%q", got, tc.want)
			}
		})
	}
}

func TestRenderBlock(t *testing.T) {
	tests := []struct {
		name   string
		setup  func(t *testing.T, root string)
		budget int
		check  func(t *testing.T, root string, got string)
	}{
		{
			name:   "empty project renders nothing",
			setup:  func(t *testing.T, root string) {},
			budget: DefaultBudget,
			check: func(t *testing.T, root string, got string) {
				if got != "" {
					t.Errorf("RenderBlock on an empty project = %q, want \"\"", got)
				}
			},
		},
		{
			name:   "notes only",
			setup:  func(t *testing.T, root string) { saveNotesOrFail(t, root, "Use Go 1.22.\n") },
			budget: DefaultBudget,
			check: func(t *testing.T, root string, got string) {
				want := "# Project memory (.late/)\nProject root: " + root + "\nUse Go 1.22."
				if got != want {
					t.Errorf("got\n%q\nwant\n%q", got, want)
				}
				if strings.Contains(got, learningsHeader) {
					t.Error("notes-only block must not carry the learnings header")
				}
				if strings.Contains(got, noNotesText) {
					t.Error("notes-only block must not carry the placeholder")
				}
				if strings.Contains(got, omittedText) {
					t.Error("nothing was dropped, so the omission marker must be absent")
				}
			},
		},
		{
			name: "learnings only shows the placeholder",
			setup: func(t *testing.T, root string) {
				appendLearningOrFail(t, root, "child-1", "shared helper lives in internal/common")
			},
			budget: DefaultBudget,
			check: func(t *testing.T, root string, got string) {
				mustContain(t, got, noNotesText, learningsHeader, "child-1: shared helper lives in internal/common")
				if strings.HasPrefix(got, "\n") {
					t.Error("block must not start with a newline")
				}
			},
		},
		{
			name: "both over budget drops the oldest learnings first",
			setup: func(t *testing.T, root string) {
				saveNotesOrFail(t, root, "Use Go 1.22.")
				for i := 0; i < MaxLearnings; i++ {
					appendLearningOrFail(t, root, fmt.Sprintf("child-%02d", i),
						fmt.Sprintf("learning-%02d explains something useful", i))
				}
			},
			budget: 800,
			check: func(t *testing.T, root string, got string) {
				if len(got) > 800 {
					t.Errorf("len = %d, want <= 800", len(got))
				}
				if strings.Contains(got, "learning-00") {
					t.Error("the oldest learning survived the budget")
				}
				if !strings.Contains(got, "learning-29") {
					t.Error("the newest learning must always be present")
				}
				if !strings.Contains(got, omittedText) {
					t.Error("dropped learnings must be disclosed")
				}
				mustContain(t, got, blockHeader, learningsHeader, "Use Go 1.22.")
			},
		},
		{
			name: "notes are truncated when they alone overflow",
			setup: func(t *testing.T, root string) {
				saveNotesOrFail(t, root, strings.Repeat("decision ", 2000))
			},
			budget: 400,
			check: func(t *testing.T, root string, got string) {
				if len(got) > 400 {
					t.Errorf("len = %d, want <= 400", len(got))
				}
				mustContain(t, got, blockHeader, "...")
				if strings.Contains(got, learningsHeader) {
					t.Error("no learnings exist, so the header must be absent")
				}
				if strings.Contains(got, omittedText) {
					t.Error("no learnings were dropped, so the marker must be absent")
				}
			},
		},
		{
			name: "tiny budget still cannot exceed it",
			setup: func(t *testing.T, root string) {
				saveNotesOrFail(t, root, "Use Go 1.22.")
				appendLearningOrFail(t, root, "main", "a learning")
			},
			budget: 24,
			check: func(t *testing.T, root string, got string) {
				if len(got) > 24 {
					t.Errorf("len = %d, want <= 24", len(got))
				}
				if got == "" {
					t.Error("there is content to render, so the block must not be empty")
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			tc.setup(t, root)
			got := RenderBlock(root, tc.budget)
			tc.check(t, root, got)
			if got != strings.TrimRight(got, " \t\n\r") {
				t.Error("trailing whitespace not trimmed")
			}
		})
	}
}

// TestRenderBlockDeterministic is the prompt-cache contract: identical inputs
// must produce byte-identical output, so nothing in the block may read the clock.
func TestRenderBlockDeterministic(t *testing.T) {
	root := t.TempDir()
	saveNotesOrFail(t, root, "Use Go 1.22.")
	for i := 0; i < 5; i++ {
		appendLearningOrFail(t, root, fmt.Sprintf("child-%d", i), fmt.Sprintf("learning %d", i))
	}

	first := RenderBlock(root, DefaultBudget)
	second := RenderBlock(root, DefaultBudget)
	if first != second {
		t.Errorf("two consecutive RenderBlock calls differ:\n%q\n%q", first, second)
	}
	if !strings.Contains(first, "## Recent learnings") {
		t.Fatalf("fixture did not produce a learnings section: %q", first)
	}
}

func saveNotesOrFail(t *testing.T, root, text string) {
	t.Helper()
	if err := SaveNotes(root, text); err != nil {
		t.Fatalf("SaveNotes: %v", err)
	}
}

func appendLearningOrFail(t *testing.T, root, source, text string) {
	t.Helper()
	if err := AppendLearning(root, source, text); err != nil {
		t.Fatalf("AppendLearning: %v", err)
	}
}

func mustContain(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Errorf("block does not contain %q:\n%s", w, got)
		}
	}
}
