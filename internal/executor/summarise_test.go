package executor

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

// fakeChat is the provider seam for these tests: it counts calls so a skip path
// can be proven to have made none.
type fakeChat struct {
	calls     int
	reply     string
	err       error
	gotSystem string
	gotUser   string
}

func (f *fakeChat) fn(_ context.Context, system, user string) (string, error) {
	f.calls++
	f.gotSystem, f.gotUser = system, user
	if f.err != nil {
		return "", f.err
	}
	return f.reply, nil
}

const (
	cleanGoPath = "/workspace/internal/executor/summarise.go"
	testGoPath  = "/workspace/internal/executor/summarise_test.go"
	junkTokens  = `literal id=%s and id=…)" plus expand id= and elided id=…", nothing wrapped`
	realPointer = `see [[elided id=r:1a2b3c4d lines=12-40 tokens=310 "x"]] for the run`
)

func sampleItems() []SummarisableItem {
	return []SummarisableItem{
		{Role: "user", Content: "Add a storage-agnostic summariser."},
		{Role: "assistant", ToolName: "read_file", Content: "package executor\n\nfunc RunLoop() {}"},
		{Role: "assistant", ToolName: "target_edit", Content: `{"file":"` + cleanGoPath + `","search":"x","replace":"y"}`},
		{Role: "user", ToolName: "target_edit", Content: "Successfully edited " + cleanGoPath},
		{Role: "assistant", ToolName: "write_file", Content: "Successfully wrote to " + testGoPath},
		{Role: "assistant", ToolName: "search_content", Content: "summarise.go:12: func ExtractFacts"},
		{Role: "assistant", Content: "Found the seam. " + realPointer},
		{Role: "user", ToolName: "bash", Content: junkTokens},
	}
}

// wantFacts pins the Go-computed truth these tests compare against.
func wantFacts(t *testing.T, items []SummarisableItem) SummaryFacts {
	t.Helper()
	f := ExtractFacts(items)
	if want := []string{cleanGoPath, testGoPath}; !reflect.DeepEqual(f.FilesModified, want) {
		t.Fatalf("FilesModified = %q, want %q", f.FilesModified, want)
	}
	if want := []string{"r:1a2b3c4d"}; !reflect.DeepEqual(f.ArchivedIDs, want) {
		t.Fatalf("ArchivedIDs = %q, want %q", f.ArchivedIDs, want)
	}
	return f
}

// 1. THE POINT OF THE FILE: a hostile model cannot move a fact.
func TestFactsSurviveHostileModel(t *testing.T) {
	items := sampleItems()
	baseline := wantFacts(t, items)

	garbage := strings.Repeat("zzz ??? !!! \x00\x01 nonsense ", 200)
	hostile := []struct {
		name  string
		reply string
		err   error
	}{
		{"garbage", garbage, nil},
		{"empty", "", nil},
		{"invalid-utf8", "## Completed Work\n\xff\xfe not utf8 \xc3\x28 at all", nil},
		{"provider-error", "", errors.New("429 rate limited")},
	}

	for _, tc := range hostile {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeChat{reply: tc.reply, err: tc.err}
			got, skip, err := Summarise(context.Background(), fake.fn, items, SummaryContinuation, 4000, SkipNone)
			if fake.calls != 1 {
				t.Fatalf("calls = %d, want 1", fake.calls)
			}
			if tc.err != nil {
				// Contract: attempted-and-failed returns the zero Summary plus the
				// error and no SkipReason, so the caller can fall back locally.
				if err == nil || !errors.Is(err, tc.err) {
					t.Fatalf("err = %v, want %v", err, tc.err)
				}
				if skip != SkipNone {
					t.Fatalf("skip = %q with an error; both must never be set", skip)
				}
				if !reflect.DeepEqual(got, Summary{}) {
					t.Fatalf("zero-Summary contract broken: %+v", got)
				}
				// The facts the caller would use after falling back are unchanged.
				if fb := LocalDigest(items, SummaryContinuation); !reflect.DeepEqual(fb.Facts, baseline) {
					t.Fatalf("fallback facts drifted: %+v vs %+v", fb.Facts, baseline)
				}
				return
			}
			if err != nil || skip != SkipNone {
				t.Fatalf("unexpected err/skip: %v / %q", err, skip)
			}
			// Byte-identical to the no-model result.
			if !reflect.DeepEqual(got.Facts, baseline) {
				t.Fatalf("facts moved under a hostile model:\n got %+v\nwant %+v", got.Facts, baseline)
			}
			for _, s := range []string{got.CompletedWork, got.KeyFindings, got.RemainingWork} {
				if !utf8.ValidString(s) {
					t.Fatal("invalid UTF-8 from the model reached the summary narrative")
				}
			}
		})
	}
}

// 2. Junk ids must never be harvested; a real pointer must be.
func TestExtractFactsNoJunkIDs(t *testing.T) {
	junk := ExtractFacts([]SummarisableItem{{Role: "user", ToolName: "bash", Content: junkTokens}})
	if len(junk.ArchivedIDs) != 0 {
		t.Fatalf("junk ids harvested: %q", junk.ArchivedIDs)
	}
	// Same junk inside a write-shaped result must not invent a file either.
	if len(junk.FilesModified) != 0 {
		t.Fatalf("junk paths harvested: %q", junk.FilesModified)
	}

	real := ExtractFacts([]SummarisableItem{{Role: "user", ToolName: "bash", Content: "prefix " + realPointer + " suffix"}})
	if want := []string{"r:1a2b3c4d"}; !reflect.DeepEqual(real.ArchivedIDs, want) {
		t.Fatalf("ArchivedIDs = %q, want %q", real.ArchivedIDs, want)
	}

	// Reads are not edits.
	reads := ExtractFacts([]SummarisableItem{{Role: "user", ToolName: "read_file", Content: "contents of " + cleanGoPath}})
	if len(reads.FilesModified) != 0 {
		t.Fatalf("read_file recorded as a modification: %q", reads.FilesModified)
	}

	// A name we have never seen but that is write-shaped still counts (documented
	// as deliberate) — and duplicates collapse, activity keeps the tail.
	unknown := ExtractFacts([]SummarisableItem{
		{Role: "assistant", ToolName: "notebook_write", Content: `{"path":"/tmp/nb.ipynb"}`},
		{Role: "assistant", ToolName: "notebook_write", Content: `{"path":"/tmp/nb.ipynb"}`},
		{Role: "assistant", ToolName: "bash", Content: "ok"},
	})
	if want := []string{"/tmp/nb.ipynb"}; !reflect.DeepEqual(unknown.FilesModified, want) {
		t.Fatalf("write-shaped detection: %q, want %q", unknown.FilesModified, want)
	}
	if len(unknown.RecentToolActivity) != 3 || unknown.RecentToolActivity[2] != "bash" {
		t.Fatalf("RecentToolActivity = %q", unknown.RecentToolActivity)
	}
}

// 3. The authored narrative is capped regardless of what the model returns.
func TestNarrativeCapped(t *testing.T) {
	items := sampleItems()
	huge := "## Completed Work\n" + strings.Repeat("word ", 10000) +
		"\n## Key Findings\n" + strings.Repeat("more ", 10000) +
		"\n## Remaining Work & Next Steps\n" + strings.Repeat("tail ", 10000)
	if len(huge) < 50*1024 {
		t.Fatalf("fixture is only %d bytes", len(huge))
	}
	fake := &fakeChat{reply: huge}
	got, skip, err := Summarise(context.Background(), fake.fn, items, SummaryTerminal, 8000, SkipNone)
	if err != nil || skip != SkipNone {
		t.Fatalf("err/skip = %v / %q", err, skip)
	}
	total := len(got.CompletedWork) + len(got.KeyFindings) + len(got.RemainingWork)
	if total > maxSummaryChars {
		t.Fatalf("narrative %d chars exceeds cap %d", total, maxSummaryChars)
	}
	for name, s := range map[string]string{"completed": got.CompletedWork, "findings": got.KeyFindings, "remaining": got.RemainingWork} {
		if len(s) > maxSummaryChars/3 {
			t.Fatalf("%s = %d chars, exceeds per-section share", name, len(s))
		}
	}
	if !utf8.ValidString(got.CompletedWork) {
		t.Fatal("truncation split a rune")
	}
	// LocalDigest is capped too.
	loc := LocalDigest(items, SummaryTerminal)
	if n := len(loc.CompletedWork) + len(loc.KeyFindings) + len(loc.RemainingWork); n > maxSummaryChars {
		t.Fatalf("local digest narrative %d chars exceeds cap", n)
	}
}

// 4. Every skip path is proven call-free.
func TestSkipPathsMakeNoCall(t *testing.T) {
	items := sampleItems()
	cases := []struct {
		name    string
		chat    ChatFn
		budget  int
		preSkip SkipReason
		want    SkipReason
	}{
		{"pre-offline", nil, 4000, SkipOffline, SkipOffline},
		{"pre-auth-disabled", nil, 4000, SkipAuthDisabled, SkipAuthDisabled},
		{"pre-no-provider", nil, 4000, SkipNoProvider, SkipNoProvider},
		{"pre-caller-coinage", nil, 4000, SkipReason("subagent-denied"), SkipReason("subagent-denied")},
		{"nil-chat", nil, 4000, SkipNone, SkipNoProvider},
		{"budget-too-small", nil, minSummaryTokens - 1, SkipNone, SkipBudgetTooSmall},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeChat{reply: "## Completed Work\nshould never be used"}
			chat := tc.chat
			if chat == nil {
				chat = fake.fn
			}
			if tc.name == "nil-chat" {
				chat = nil
			}
			got, skip, err := Summarise(context.Background(), chat, items, SummaryContinuation, tc.budget, tc.preSkip)
			if fake.calls != 0 {
				t.Fatalf("%s: %d provider calls on a skip path", tc.name, fake.calls)
			}
			if skip != tc.want {
				t.Fatalf("skip = %q, want %q", skip, tc.want)
			}
			if err != nil {
				t.Fatalf("skip path returned an error: %v", err)
			}
			if got.Authored != AuthoredLocal {
				t.Fatalf("skipped summary claims author %q", got.Authored)
			}
			if want := LocalDigest(items, SummaryContinuation); !reflect.DeepEqual(got, want) {
				t.Fatalf("skip path did not return the local digest")
			}
		})
	}
	// Empty transcript: nothing to condense, still call-free.
	fake := &fakeChat{reply: "x"}
	if _, skip, err := Summarise(context.Background(), fake.fn, nil, SummaryTerminal, 4000, SkipNone); err != nil || skip != SkipNone {
		t.Fatalf("empty items: err/skip = %v / %q", err, skip)
	}
	if fake.calls != 0 {
		t.Fatalf("empty items made %d calls", fake.calls)
	}
}

// 5. LocalDigest is deterministic and agrees with the facts.
func TestLocalDigestDeterministicAndAgrees(t *testing.T) {
	items := sampleItems()
	for _, kind := range []SummaryKind{SummaryContinuation, SummaryTerminal} {
		a := LocalDigest(items, kind)
		b := LocalDigest(items, kind)
		if !reflect.DeepEqual(a, b) {
			t.Fatalf("LocalDigest(%v) not deterministic:\n%+v\n%+v", kind, a, b)
		}
		if a.Authored != AuthoredLocal {
			t.Fatalf("Authored = %q, want %q", a.Authored, AuthoredLocal)
		}
		if !reflect.DeepEqual(a.Facts, ExtractFacts(items)) {
			t.Fatalf("LocalDigest facts diverge: %+v", a.Facts)
		}
		fake := &fakeChat{reply: "## Completed Work\nmodel text\n## Key Findings\nmore\n## Remaining Work & Next Steps\nnext"}
		got, _, err := Summarise(context.Background(), fake.fn, items, kind, 4000, SkipNone)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Facts, a.Facts) {
			t.Fatalf("Summarise facts differ from LocalDigest: %+v vs %+v", got.Facts, a.Facts)
		}
		if got.TokensBefore <= got.TokensAfter {
			t.Fatalf("digest did not shrink the estimate: before=%d after=%d", got.TokensBefore, got.TokensAfter)
		}
	}
}

// 6. "model" is claimed only for a completion that actually produced text.
func TestAuthoredOnlyOnRealCompletion(t *testing.T) {
	items := sampleItems()

	failing := &fakeChat{err: errors.New("boom")}
	if got, _, err := Summarise(context.Background(), failing.fn, items, SummaryContinuation, 4000, SkipNone); err == nil || got.Authored != "" {
		t.Fatalf("failed completion: Authored=%q err=%v", got.Authored, err)
	}
	skipped := &fakeChat{reply: "text"}
	if got, _, _ := Summarise(context.Background(), skipped.fn, items, SummaryContinuation, 4000, SkipOffline); got.Authored != AuthoredLocal || skipped.calls != 0 {
		t.Fatalf("skipped digest: Authored=%q calls=%d", got.Authored, skipped.calls)
	}
	// A completion that yields no usable narrative degrades and says "local".
	empty := &fakeChat{reply: "   \n\n "}
	got, skip, err := Summarise(context.Background(), empty.fn, items, SummaryContinuation, 4000, SkipNone)
	if err != nil || skip != SkipNone {
		t.Fatalf("empty reply: err/skip = %v / %q", err, skip)
	}
	if got.Authored != AuthoredLocal {
		t.Fatalf("empty completion claimed %q", got.Authored)
	}
	if !reflect.DeepEqual(got, LocalDigest(items, SummaryContinuation)) {
		t.Fatal("empty completion did not fall back to the local digest")
	}
	// A real completion says "model".
	ok := &fakeChat{reply: "## Completed Work\ndid it\n## Key Findings\nnote\n## Remaining Work & Next Steps\nmore"}
	model, _, err := Summarise(context.Background(), ok.fn, items, SummaryContinuation, 4000, SkipNone)
	if err != nil || model.Authored != AuthoredModel {
		t.Fatalf("Authored = %q (err %v), want %q", model.Authored, err, AuthoredModel)
	}
}

// 7. A model-authored Files Modified section is dropped, and the prompt says the
// truth is recorded elsewhere.
func TestModelFileListDroppedAndPromptHonest(t *testing.T) {
	items := sampleItems()
	fake := &fakeChat{reply: strings.Join([]string{
		"## Completed Work",
		"Wrote the summariser.",
		"## Files Modified",
		"- /totally/made/up/path.go",
		"- id=…)\"",
		"## Key Findings",
		"Facts are computed in Go.",
		"## Remaining Work & Next Steps",
		"Wire it into the context guard.",
	}, "\n")}
	got, _, err := Summarise(context.Background(), fake.fn, items, SummaryTerminal, 4000, SkipNone)
	if err != nil {
		t.Fatal(err)
	}
	joined := got.CompletedWork + "\n" + got.KeyFindings + "\n" + got.RemainingWork
	if strings.Contains(joined, "/totally/made/up/path.go") {
		t.Fatalf("model-invented path survived into the narrative: %q", joined)
	}
	if !strings.Contains(got.CompletedWork, "Wrote the summariser.") ||
		!strings.Contains(got.KeyFindings, "computed in Go") ||
		!strings.Contains(got.RemainingWork, "context guard") {
		t.Fatalf("sections mis-bucketed: %+v", got)
	}
	if !strings.Contains(fake.gotSystem, "report only what the transcript shows; do not invent files, commands, or outcomes") {
		t.Fatal("system prompt is missing the anti-invention line")
	}
	if n := strings.Count(fake.gotSystem, "\n"); n > 35 {
		t.Fatalf("system prompt is %d lines, keep it under ~35", n)
	}
	if !strings.Contains(fake.gotUser, cleanGoPath) {
		t.Fatal("transcript did not reach the model")
	}
	// Continuation vs terminal prompts differ in what they emphasise.
	cont := &fakeChat{reply: "## Completed Work\nx"}
	if _, _, err := Summarise(context.Background(), cont.fn, items, SummaryContinuation, 4000, SkipNone); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cont.gotSystem, "KEEPS WORKING") || !strings.Contains(cont.gotSystem, "check next") {
		t.Fatal("continuation prompt lost its in-flight / next-check emphasis")
	}
	if !strings.Contains(fake.gotSystem, "hand-off") {
		t.Fatal("terminal prompt lost its hand-off framing")
	}
}

// 8. The model input stays inside the caller's budget and keeps the newest items.
func TestTranscriptHonoursBudgetAndKeepsTail(t *testing.T) {
	items := make([]SummarisableItem, 0, 60)
	for i := 0; i < 60; i++ {
		items = append(items, SummarisableItem{Role: "assistant", Content: strings.Repeat("old ", 200)})
	}
	items = append(items, SummarisableItem{Role: "assistant", Content: "THE NEWEST THING"})

	fake := &fakeChat{reply: "## Completed Work\nok"}
	budget := 300
	if _, _, err := Summarise(context.Background(), fake.fn, items, SummaryContinuation, budget, SkipNone); err != nil {
		t.Fatal(err)
	}
	if len(fake.gotUser) > budget*transcriptCharPerToken+len("END OF TRANSCRIPT\nWrite the digest now, narrative sections only.")+len("TRANSCRIPT (continuation):\n") {
		t.Fatalf("model input %d chars blew a %d token budget", len(fake.gotUser), budget)
	}
	if !strings.Contains(fake.gotUser, "THE NEWEST THING") {
		t.Fatal("budget pressure dropped the newest item")
	}
	// Deterministic for the same input.
	other := &fakeChat{reply: "## Completed Work\nok"}
	if _, _, err := Summarise(context.Background(), other.fn, items, SummaryContinuation, budget, SkipNone); err != nil {
		t.Fatal(err)
	}
	if other.gotUser != fake.gotUser {
		t.Fatal("transcript rendering is not deterministic")
	}
}
