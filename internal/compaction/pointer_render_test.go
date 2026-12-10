package compaction

import (
	"strings"
	"testing"
)

// The literals below are the pre-self-description pointer shapes pinned in
// pointer_test.go (L64, L87, L100, L113, L123). They are repeated here so the
// compatibility rule is checked against the bytes an older build actually
// wrote, never against something this file invents. If one of these literals
// and PointerLine ever disagree, PointerLine is wrong: transcripts, shadow
// logs and JSONL archives already on disk carry these bytes.
const (
	legacyLineReference = `[[elided id=r:1a2b3c4d lines=3-9 tokens=364 "he said \"ok\" \\ now"]]`
	legacyLineElideID   = `[[elided id=elide-3 lines=12-31 tokens=310 "first sixty chars"]]`
	legacyLineNoLines   = `[[elided id=elide-7 tokens=12 "plain summary"]]`
	legacyLineEscapedBS = `[[elided id=r:abcdef01 lines=1-1 tokens=0 "trailing backslash \\\\"]]`
	legacyLineEmbedded  = `noise before [[elided id=r:ffeeddcc tokens=5 "s"]] noise after`
)

// TestPointerLineLegacyBytesIdentical pins the compatibility rule: with
// Bytes == 0 && Kind == "" && Purpose == "", PointerLine emits exactly the
// old bytes — including "tokens=0" rendering and quotes/backslashes escaped
// the old way — and agrees with FormatPointer input for input.
func TestPointerLineLegacyBytesIdentical(t *testing.T) {
	for _, tc := range []struct {
		name   string
		info   PointerInfo
		legacy Pointer
		want   string
	}{
		{
			name:   "lines and tokens, escaped quotes and backslash",
			info:   PointerInfo{ID: "r:1a2b3c4d", StartLine: 3, EndLine: 9, Tokens: 364, Description: `he said "ok" \ now`},
			legacy: Pointer{ID: "r:1a2b3c4d", Lines: &[2]int{3, 9}, Tokens: 364, Summary: `he said "ok" \ now`},
			want:   legacyLineReference,
		},
		{
			name:   "legacy counter id with a range",
			info:   PointerInfo{ID: "elide-3", StartLine: 12, EndLine: 31, Tokens: 310, Description: "first sixty chars"},
			legacy: Pointer{ID: "elide-3", Lines: &[2]int{12, 31}, Tokens: 310, Summary: "first sixty chars"},
			want:   legacyLineElideID,
		},
		{
			name:   "no lines clause at all",
			info:   PointerInfo{ID: "elide-7", Tokens: 12, Description: "plain summary"},
			legacy: Pointer{ID: "elide-7", Tokens: 12, Summary: "plain summary"},
			want:   legacyLineNoLines,
		},
		{
			name:   "tokens renders at 0, trailing escaped backslashes",
			info:   PointerInfo{ID: "r:abcdef01", StartLine: 1, EndLine: 1, Tokens: 0, Description: `trailing backslash \\`},
			legacy: Pointer{ID: "r:abcdef01", Lines: &[2]int{1, 1}, Tokens: 0, Summary: `trailing backslash \\`},
			want:   legacyLineEscapedBS,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := PointerLine(tc.info)
			if got != tc.want {
				t.Errorf("PointerLine() mismatch:\n got %q\nwant %q", got, tc.want)
			}
			if made := FormatPointer(tc.legacy); made != tc.want {
				t.Errorf("FormatPointer() mismatch:\n got %q\nwant %q", made, tc.want)
			}
			if strings.ContainsAny(got, "\r\n") {
				t.Errorf("PointerLine() = %q, want exactly one line", got)
			}
		})
	}

	t.Run("same bytes inside a longer line", func(t *testing.T) {
		line := PointerLine(PointerInfo{ID: "r:ffeeddcc", Tokens: 5, Description: "s"})
		if !strings.Contains(legacyLineEmbedded, line) {
			t.Errorf("PointerLine() = %q, want the pointer embedded in %q", line, legacyLineEmbedded)
		}
		if p, ok := ParsePointer(legacyLineEmbedded); !ok || p.ID != "r:ffeeddcc" || p.Tokens != 5 {
			t.Errorf("ParsePointer(pinned embedded) = (%+v, %v), want r:ffeeddcc/5", p, ok)
		}
	})

	t.Run("optional clauses do not widen the grammar", func(t *testing.T) {
		// pointer_test.go's negative list, each variant re-cut with the new
		// optional clauses present: optionality must not make a single
		// malformed shape parse. Empty id, count-form lines, an unterminated
		// quote and a missing tokens= stay rejects.
		for _, tc := range []struct{ name, line string }{
			{name: "no id", line: `[[elided id= tokens=5 "no id"]]`},
			{name: "no id, enriched", line: `[[elided id= bytes=10 kind=diff for=patch_applied tokens=5 "no id, enriched"]]`},
			{name: "old count-form lines", line: `[[elided id=elide-3 lines=12 tokens=310 "old count-form lines"]]`},
			{name: "count form, enriched", line: `[[elided id=elide-3 lines=12 bytes=2048 kind=log tokens=310 "count form, enriched"]]`},
			{name: "unterminated quote", line: `[[elided id=r:1a2b3c4d tokens=5 "unterminated`},
			{name: "unterminated quote, enriched", line: `[[elided id=r:1a2b3c4d bytes=99 kind=code for=fenced_source tokens=5 "unterminated`},
			{name: "no tokens clause", line: `[[elided id=r:1a2b3c4d lines=1-2 bytes=7 "no tokens clause"]]`},
			{name: "no tokens clause, enriched", line: `[[elided id=r:1a2b3c4d lines=1-2 kind=json for=json_document "no tokens clause"]]`},
			{
				// Order, not presence, is what the grammar pins: every clause
				// is independently optional, so "kind with no bytes" is legal
				// (see TestPointerRoundTripMixed) while any transposition of
				// the fixed order is not.
				name: "kind before bytes",
				line: `[[elided id=r:1a2b3c4d kind=json bytes=7 tokens=5 "kind before bytes"]]`,
			},
			{
				name: "for before bytes",
				line: `[[elided id=r:1a2b3c4d for=patch_applied bytes=8 tokens=5 "for before bytes"]]`,
			},
			{
				name: "lines after bytes",
				line: `[[elided id=r:1a2b3c4d bytes=7 lines=1-2 tokens=5 "lines after bytes"]]`,
			},
			{
				// The open range PointerLine used to mint for a known start
				// and an unknown end is not a pointer anything reads.
				name: "open range lines",
				line: `[[elided id=r:1a2b3c4d lines=12- tokens=5 "open range"]]`,
			},
		} {
			if p, ok := ParsePointer(tc.line); ok {
				t.Errorf("ParsePointer(%q) = (%+v, true), want false", tc.line, p)
			}
		}

		// And the corresponding positive: a sparse, in-order pointer must
		// parse, which is what keeps old bytes readable.
		if p, ok := ParsePointer(`[[elided id=r:1a2b3c4d kind=json tokens=5 "kind alone, in order"]]`); !ok || p.Kind != KindJSON {
			t.Errorf("ParsePointer(sparse in-order) = (%+v, %v), want a parse with kind=json", p, ok)
		}
	})
}

// TestPointerLineNewShape pins the full self-describing line byte for byte,
// then shows each optional clause is omitted on its own without disturbing
// the neighbours.
func TestPointerLineNewShape(t *testing.T) {
	full := PointerInfo{
		ID:          "r:1a2b3c4d",
		StartLine:   3,
		EndLine:     9,
		Bytes:       2048,
		Kind:        KindStacktrace,
		Purpose:     "panic_runtime_error",
		Tokens:      364,
		Description: "goroutine 1 [running]",
	}
	const (
		tail       = ` tokens=364 "goroutine 1 [running]"]]`
		head       = `[[elided id=r:1a2b3c4d`
		clauseAll  = ` lines=3-9 bytes=2048 kind=stacktrace for=panic_runtime_error`
		clauseNoBS = ` lines=3-9 kind=stacktrace for=panic_runtime_error`
		clauseNoKd = ` lines=3-9 bytes=2048 for=panic_runtime_error`
		clauseNoPr = ` lines=3-9 bytes=2048 kind=stacktrace`
		clauseNoLn = ` bytes=2048 kind=stacktrace for=panic_runtime_error`
	)
	if got := PointerLine(full); got != head+clauseAll+tail {
		t.Errorf("PointerLine(full) =\n got %q\nwant %q", got, head+clauseAll+tail)
	}

	for _, tc := range []struct {
		name string
		mut  func(*PointerInfo)
		want string
	}{
		{name: "bytes omitted", mut: func(i *PointerInfo) { i.Bytes = 0 }, want: head + clauseNoBS + tail},
		{name: "kind omitted", mut: func(i *PointerInfo) { i.Kind = "" }, want: head + clauseNoKd + tail},
		{name: "purpose omitted", mut: func(i *PointerInfo) { i.Purpose = "" }, want: head + clauseNoPr + tail},
		{
			// A purpose with nothing sanitisable left is no clause at all,
			// not "for=" — the sanitizer is the funnel.
			name: "purpose sanitises to empty",
			mut:  func(i *PointerInfo) { i.Purpose = `"[],"` },
			want: head + clauseNoPr + tail,
		},
		{name: "lines omitted", mut: func(i *PointerInfo) { i.StartLine = 0 }, want: head + clauseNoLn + tail},
		{
			// The grammar needs both endpoints ("lines=\d+-\d+"), so a
			// known start with an unknown end emits NO lines clause
			// rather than the unparseable open range "lines=12-".
			name: "unknown end omits the lines clause",
			mut:  func(i *PointerInfo) { i.StartLine, i.EndLine = 12, 0 },
			want: head + clauseNoLn + tail,
		},
		{
			// Symmetrically: an end with no start is just as unusable.
			name: "unknown start omits the lines clause too",
			mut:  func(i *PointerInfo) { i.StartLine, i.EndLine = 0, 12 },
			want: head + clauseNoLn + tail,
		},
		{
			name: "all optional off is the legacy shape",
			mut: func(i *PointerInfo) {
				i.StartLine, i.EndLine, i.Bytes, i.Kind, i.Purpose = 0, 0, 0, "", ""
			},
			want: `[[elided id=r:1a2b3c4d tokens=364 "goroutine 1 [running]"]]`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := full
			tc.mut(&info)
			if got := PointerLine(info); got != tc.want {
				t.Errorf("PointerLine() mismatch:\n got %q\nwant %q", got, tc.want)
			}
		})
	}

	// An omitted clause is not merely prettier than "lines=12-": it is the
	// difference between a pointer the expand tool can read and one nothing
	// can parse. Both halves of that are pinned.
	halfKnown := full
	halfKnown.StartLine, halfKnown.EndLine = 12, 0
	line := PointerLine(halfKnown)
	if p, ok := ParsePointer(line); !ok || p.Lines != nil {
		t.Errorf("ParsePointer(%q) = (%+v, %v), want a parse with no span", line, p, ok)
	}
	if _, ok := ParsePointer(`[[elided id=r:1a2b3c4d lines=12- tokens=364 "open range"]]`); ok {
		t.Error("ParsePointer accepted an open range, want the bare-dash form rejected")
	}
}

// TestSanitizePointerToken covers the for= funnel: whitespace runs become one
// underscore, clause-breaking characters disappear, the cap is a RUNE cap,
// "" stays "", and running it twice changes nothing.
func TestSanitizePointerToken(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{name: "empty stays empty", in: "", want: ""},
		{name: "whitespace only", in: " \t\n ", want: ""},
		{name: "surrounding and inner runs", in: "  hello   world  ", want: "hello_world"},
		{name: "tabs and newlines collapse", in: "a\t\n b", want: "a_b"},
		{
			// Whitespace is folded FIRST ("a_b_c_d_e" style joining), so a
			// separator that stood as its own word leaves the underscores on
			// both sides of the hole its removal made.
			name: "quotes brackets equals comma",
			in:   `a "b" [c] = d , e`,
			want: "a_b_c__d__e",
		},
		{name: "backslashes removed", in: `C:\path\to\x00`, want: "C:pathtox00"},
		{name: "literal NUL removed", in: "a\x00b", want: "ab"},
		{name: "already a token", in: "patch_applied", want: "patch_applied"},
		{name: "rune cap, not byte cap", in: strings.Repeat("é", 80), want: strings.Repeat("é", 60)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizePointerToken(tc.in)
			if got != tc.want {
				t.Errorf("SanitizePointerToken(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if again := SanitizePointerToken(got); again != got {
				t.Errorf("not idempotent: %q → %q", got, again)
			}
			if strings.ContainsAny(got, " \t\n\"[]=,\\\x00") {
				t.Errorf("SanitizePointerToken(%q) = %q, must carry no space, quote, bracket, = , , backslash or NUL", tc.in, got)
			}
			if len([]rune(got)) > maxPurposeTokenChars {
				t.Errorf("SanitizePointerToken(%q) = %d runes, want at most %d", tc.in, len([]rune(got)), maxPurposeTokenChars)
			}
		})
	}

	// The cap counts runes: 60 accents are 120 bytes, so a byte cap (which
	// would land mid-rune at 60 bytes) is ruled out by the byte length too.
	got := SanitizePointerToken(strings.Repeat("é", 80))
	if n := len([]rune(got)); n != 60 {
		t.Errorf("cap = %d runes, want 60", n)
	}
	if n := len(got); n != 120 {
		t.Errorf("cap = %d bytes, want the 60-rune prefix (120 bytes)", n)
	}
}

// TestPointerLineDescriptionEscaping covers escapePointerSummary as reached
// through the renderer: `\` escaped before `"`, the pointerSummaryCap cap
// applied after escaping, a dangling trailing backslash dropped, and the
// description's own spacing preserved verbatim (and thus round-tripped).
//
// The cap rows are written against pointerSummaryCap, NOT SummaryMaxChars:
// the pointer's description is not the summary, and capping it at the
// summary's 120 runes truncated the longer descriptions real producers build
// ("<role>, <type>: " + summary, the 200-rune "out of date (…)" reason). One
// row pins that regression shut.
func TestPointerLineDescriptionEscaping(t *testing.T) {
	line := func(desc string) string {
		return PointerLine(PointerInfo{ID: "r:cap00001", Tokens: 5, Description: desc})
	}
	const (
		prefix = `[[elided id=r:cap00001 tokens=5 "`
		suffix = `"]]`
	)
	want := func(summary string) string { return prefix + summary + suffix }

	for _, tc := range []struct {
		name string
		desc string
		want string
		// wantSummary is the description ParsePointer must hand back —
		// the UNESCAPED text, which is not a substring of the rendered
		// line whenever escaping or the cap touched it.
		wantSummary string
	}{
		{
			name:        "quotes and backslash",
			desc:        `he said "ok" \ now`,
			want:        want(`he said \"ok\" \\ now`),
			wantSummary: `he said "ok" \ now`,
		},
		{
			name:        "a lone quote alone",
			desc:        `"`,
			want:        want(`\"`),
			wantSummary: `"`,
		},
		{
			name:        "a lone backslash alone",
			desc:        `\`,
			want:        want(`\\`),
			wantSummary: `\`,
		},
		{
			name:        "no cap under the budget",
			desc:        strings.Repeat("x", pointerSummaryCap),
			want:        want(strings.Repeat("x", pointerSummaryCap)),
			wantSummary: strings.Repeat("x", pointerSummaryCap),
		},
		{
			// The regression this cap replaced SummaryMaxChars with
			// pointerSummaryCap exists to keep shut: flushRun's description
			// is "<role>, <type>: " + a SummaryMaxChars summary (~160
			// runes) and the session's "out of date (…)" reason runs to
			// 200 — both used to render whole, so they still must.
			name:        "producer descriptions past SummaryMaxChars survive",
			desc:        "info, stacktrace: " + strings.Repeat("s", SummaryMaxChars),
			want:        want("info, stacktrace: " + strings.Repeat("s", SummaryMaxChars)),
			wantSummary: "info, stacktrace: " + strings.Repeat("s", SummaryMaxChars),
		},
		{
			name:        "cap cuts at pointerSummaryCap",
			desc:        strings.Repeat("x", pointerSummaryCap+80),
			want:        want(strings.Repeat("x", pointerSummaryCap)),
			wantSummary: strings.Repeat("x", pointerSummaryCap),
		},
		{
			// Escaping inflates the text, so the cap has to be post-escape:
			// the leading quote becomes 2 chars, so only 238 of the 300
			// following runes fit the budget.
			name:        "cap applies after escaping",
			desc:        `"` + strings.Repeat("y", 300),
			want:        want(`\"` + strings.Repeat("y", pointerSummaryCap-2)),
			wantSummary: `"` + strings.Repeat("y", pointerSummaryCap-2),
		},
		{
			// The dangling-escape trim is a loop, not a single cut: 130
			// backslashes escape to 260 chars, the cut is nothing but
			// backslashes, and peeling them leaves an EMPTY preview. That
			// is the trade — a half escape would eat the closing quote and
			// make the whole pointer unparseable. (100 backslashes, 200
			// escaped chars, now fit under the cap and render whole.)
			name:        "all-backslash description trims to empty",
			desc:        strings.Repeat(`\`, 130),
			want:        want(""),
			wantSummary: "",
		},
		{
			// Cut lands inside an escaped pair: half an escape is not an
			// escape, so the tail is dropped rather than swallowing the
			// closing quote.
			name:        "dangling backslash tail dropped",
			desc:        strings.Repeat("x", pointerSummaryCap-1) + `\tail`,
			want:        want(strings.Repeat("x", pointerSummaryCap-1)),
			wantSummary: strings.Repeat("x", pointerSummaryCap-1),
		},
		{
			name:        "escaped pair at the cut boundary dropped whole",
			desc:        strings.Repeat("x", pointerSummaryCap-2) + `\\abc`,
			want:        want(strings.Repeat("x", pointerSummaryCap-2)),
			wantSummary: strings.Repeat("x", pointerSummaryCap-2),
		},
		{
			// Not normalised: the description's own bytes are user-visible
			// text, so the cap is a rune cap on multibyte previews too.
			name:        "multibyte cap counts runes",
			desc:        strings.Repeat("é", pointerSummaryCap+30),
			want:        want(strings.Repeat("é", pointerSummaryCap)),
			wantSummary: strings.Repeat("é", pointerSummaryCap),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := line(tc.desc); got != tc.want {
				t.Errorf("PointerLine() mismatch:\n got %q\nwant %q", got, tc.want)
			}
			p, ok := ParsePointer(line(tc.desc))
			if !ok {
				t.Fatalf("ParsePointer(%q) = false, want a parse", line(tc.desc))
			}
			if p.Summary != tc.wantSummary {
				t.Errorf("round trip Summary = %q, want the unescaped preview %q", p.Summary, tc.wantSummary)
			}
			if len([]rune(p.Summary)) > pointerSummaryCap {
				t.Errorf("Summary = %d runes, want at most %d", len([]rune(p.Summary)), pointerSummaryCap)
			}
		})
	}

	t.Run("tabs and double spaces survive verbatim", func(t *testing.T) {
		for _, desc := range []string{
			"cols\t\tvalue",
			"two  spaces  kept",
			"lead  \ttab\ttrail",
		} {
			got := line(desc)
			if !strings.Contains(got, desc) {
				t.Errorf("PointerLine() = %q, want the description's own spacing verbatim in it", got)
			}
			p, ok := ParsePointer(got)
			if !ok || p.Summary != desc {
				t.Errorf("round trip of %q gave (%+v, %v), want the description unchanged", desc, p, ok)
			}
		}
	})
}

// TestPointerRoundTripMixed runs ParsePointer(PointerLine(info)) across field
// combinations — legacy pointers must still yield the zero optional values —
// and checks Reconstruct restores a body that mixes old and new pointers, and
// FindPointers/ParsePointer find an enriched pointer mid-line.
func TestPointerRoundTripMixed(t *testing.T) {
	for _, tc := range []struct {
		name        string
		info        PointerInfo
		wantLines   *[2]int
		wantBytes   int
		wantKind    SegmentKind
		wantPurpose string
	}{
		{
			name:      "legacy, no lines",
			info:      PointerInfo{ID: "elide-7", Tokens: 12, Description: "plain summary"},
			wantLines: nil,
		},
		{
			name:        "legacy, lines and escapes",
			info:        PointerInfo{ID: "r:1a2b3c4d", StartLine: 3, EndLine: 9, Tokens: 364, Description: `he said "ok" \ now`},
			wantLines:   &[2]int{3, 9},
			wantBytes:   0,
			wantKind:    "",
			wantPurpose: "",
		},
		{
			name: "full self-description",
			info: PointerInfo{ID: "r:abcd1234", StartLine: 10, EndLine: 12, Bytes: 2048,
				Kind: KindDiff, Purpose: "patch_applied", Tokens: 88, Description: "+++ b/main.go"},
			wantLines:   &[2]int{10, 12},
			wantBytes:   2048,
			wantKind:    KindDiff,
			wantPurpose: "patch_applied",
		},
		{
			name:     "kind only, tokens at 0",
			info:     PointerInfo{ID: "r:0000ffff", Kind: KindJSON, Tokens: 0, Description: `{"a": 1}`},
			wantKind: KindJSON,
		},
		{
			name:        "purpose only",
			info:        PointerInfo{ID: "r:11112222", Purpose: "test_output", Tokens: 7, Description: "--- FAIL: TestX"},
			wantPurpose: "test_output",
		},
		{
			name:      "empty description round trips",
			info:      PointerInfo{ID: "r:empty001", Tokens: 3, Description: ""},
			wantBytes: 0,
		},
		{
			name:      "bytes without a range",
			info:      PointerInfo{ID: "r:bbb00001", Bytes: 42, Tokens: 2, Description: "size only"},
			wantBytes: 42,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line := PointerLine(tc.info)
			p, ok := ParsePointer(line)
			if !ok {
				t.Fatalf("ParsePointer(%q) = false, want a parse", line)
			}
			if p.ID != tc.info.ID || p.Tokens != tc.info.Tokens || p.Summary != tc.info.Description {
				t.Errorf("mandatory fields drifted: line %q → %+v", line, p)
			}
			if p.Bytes != tc.wantBytes {
				t.Errorf("Bytes = %d, want %d", p.Bytes, tc.wantBytes)
			}
			if p.Kind != tc.wantKind {
				t.Errorf("Kind = %q, want %q", p.Kind, tc.wantKind)
			}
			if p.Purpose != tc.wantPurpose {
				t.Errorf("Purpose = %q, want %q", p.Purpose, tc.wantPurpose)
			}
			if (p.Lines == nil) != (tc.wantLines == nil) {
				t.Errorf("Lines = %v, want nil-ness %v (line %q)", p.Lines, tc.wantLines == nil, line)
			}
			if p.Lines != nil && *p.Lines != *tc.wantLines {
				t.Errorf("Lines = %v, want %v", *p.Lines, *tc.wantLines)
			}
		})
	}

	t.Run("legacy pointer text yields zero optional fields", func(t *testing.T) {
		for _, line := range []string{legacyLineReference, legacyLineElideID, legacyLineNoLines, legacyLineEscapedBS} {
			p, ok := ParsePointer(line)
			if !ok {
				t.Fatalf("ParsePointer(%q) = false, want a parse", line)
			}
			if p.Bytes != 0 || p.Kind != "" || p.Purpose != "" {
				t.Errorf("legacy %q yielded optional fields %+v, want the zero values", line, p)
			}
		}
	})

	t.Run("Reconstruct restores old and new pointers alike", func(t *testing.T) {
		store := NewStore()
		store.Put("r:aaaa0001", "OLD ORIGINAL\n")
		store.Put("r:bbbb0002", "NEW ORIGINAL")

		oldLine := PointerLine(PointerInfo{ID: "r:aaaa0001", StartLine: 1, EndLine: 2, Tokens: 9, Description: "old"})
		newLine := PointerLine(PointerInfo{ID: "r:bbbb0002", StartLine: 5, EndLine: 7, Bytes: 512,
			Kind: KindLog, Purpose: "test_output", Tokens: 40, Description: "--- FAIL: TestX"})
		goneLine := PointerLine(PointerInfo{ID: "r:ffff0000", Tokens: 1, Description: "record gone"})

		text := "before\n" + oldLine + "\n" + newLine + "\n" + goneLine + "\n"
		// A match is the pointer PLUS its trailing newline, and the store
		// hands back the record's own bytes: "OLD ORIGINAL\n" keeps its line
		// break, "NEW ORIGINAL" (stored without one) does not — Reconstruct
		// restores what was removed and invents no bytes, which is why the
		// unknown pointer sits right after it. A missing record's line is
		// returned verbatim, newline and all.
		want := "before\n" + "OLD ORIGINAL\n" + "NEW ORIGINAL" + goneLine + "\n"
		if got := Reconstruct(text, store); got != want {
			t.Errorf("Reconstruct() mismatch:\n got %q\nwant %q", got, want)
		}
		// Both shapes are pointer lines for the span finder too.
		if got := FindPointerLineSpans(text); len(got) != 3 {
			t.Errorf("FindPointerLineSpans() = %d spans, want 3: %v", len(got), got)
		}
	})

	t.Run("enriched pointer mid-line is found and parsed", func(t *testing.T) {
		info := PointerInfo{ID: "r:c0ffee01", StartLine: 4, EndLine: 6, Bytes: 900,
			Kind: KindStacktrace, Purpose: "panic:_runtime_error", Tokens: 55, Description: "panic: runtime error"}
		body := "prose before " + PointerLine(info) + " prose after"

		got := FindPointers(body)
		if len(got) != 1 {
			t.Fatalf("FindPointers() = %d pointers, want 1: %+v", len(got), got)
		}
		if got[0].ID != info.ID || got[0].Bytes != info.Bytes || got[0].Kind != info.Kind ||
			got[0].Purpose != info.Purpose || got[0].Summary != info.Description {
			t.Errorf("FindPointers() parsed %+v, want the enriched fields", got[0])
		}
		if got[0].Lines == nil || *got[0].Lines != [2]int{4, 6} {
			t.Errorf("FindPointers() Lines = %v, want [4 6]", got[0].Lines)
		}
		if p, ok := ParsePointer(body); !ok || p.ID != info.ID {
			t.Errorf("ParsePointer(mid-line) = (%+v, %v), want the enriched pointer", p, ok)
		}
	})
}

// TestRunKind pins the "most specific kind present" rule (not majority) and
// the empty-input answer.
func TestRunKind(t *testing.T) {
	for _, tc := range []struct {
		name  string
		kinds []SegmentKind
		want  SegmentKind
	}{
		{name: "nil", kinds: nil, want: ""},
		{name: "empty slice", kinds: []SegmentKind{}, want: ""},
		{name: "one kind", kinds: []SegmentKind{KindText}, want: KindText},
		{name: "unknown only", kinds: []SegmentKind{SegmentKind("nonsense")}, want: ""},
		{name: "empty kind only", kinds: []SegmentKind{""}, want: ""},
		{name: "trace beats prose surround", kinds: []SegmentKind{KindText, KindStacktrace, KindText}, want: KindStacktrace},
		{name: "diff beats trace and log", kinds: []SegmentKind{KindText, KindDiff, KindLog}, want: KindDiff},
		{name: "code beats json", kinds: []SegmentKind{KindJSON, KindCode}, want: KindCode},
		{name: "json beats table", kinds: []SegmentKind{KindTable, KindJSON}, want: KindJSON},
		{name: "table beats log", kinds: []SegmentKind{KindLog, KindTable}, want: KindTable},
		{name: "log beats text", kinds: []SegmentKind{KindText, KindLog}, want: KindLog},
		{name: "text beats unknown", kinds: []SegmentKind{SegmentKind("nonsense"), KindText}, want: KindText},
		{name: "repetition is stable", kinds: []SegmentKind{KindLog, KindLog, KindLog}, want: KindLog},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := RunKind(tc.kinds); got != tc.want {
				t.Errorf("RunKind(%v) = %q, want %q", tc.kinds, got, tc.want)
			}
		})
	}

	// The ranking the rule turns on, end to end.
	order := []SegmentKind{KindDiff, KindStacktrace, KindCode, KindJSON, KindTable, KindLog, KindText, ""}
	for i := 1; i < len(order); i++ {
		if KindSpecificity(order[i-1]) <= KindSpecificity(order[i]) {
			t.Errorf("KindSpecificity(%q) = %d, want strictly above %q's %d",
				order[i-1], KindSpecificity(order[i-1]), order[i], KindSpecificity(order[i]))
		}
	}
	if got := RunKind(order); got != KindDiff {
		t.Errorf("RunKind(every kind) = %q, want diff", got)
	}
}

// TestPurposeFor pins the for= phrase table, that KindText and unknown kinds
// say nothing at all, and that whatever comes out is a legal token.
func TestPurposeFor(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind SegmentKind
		text string
		want string
	}{
		{name: "diff naming both sides", kind: KindDiff, text: "diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1 +1 @@", want: "patch_applied"},
		{name: "diff with no applied marker", kind: KindDiff, text: "diff --git a/x b/x\n@@ -1 +1 @@", want: "diff_output"},
		{name: "stacktrace first failure line", kind: KindStacktrace, text: "goroutine 1 [running]:\npanic: runtime error\n\tmain.go:12", want: "panic:_runtime_error"},
		{name: "stacktrace java frame", kind: KindStacktrace, text: "\tat com.example.Foo.bar(Foo.java:99)", want: "at_com.example.Foo.bar(Foo.java:99)"},
		{name: "stacktrace python header", kind: KindStacktrace, text: "Traceback (most recent call last):\n  File \"x.py\", line 3", want: "Traceback_(most_recent_call_last):"},
		{name: "stacktrace falls back to first non-blank", kind: KindStacktrace, text: "   \nnothing failing here\nsecond", want: "nothing_failing_here"},
		{name: "stacktrace capped at 48 source runes", kind: KindStacktrace, text: "panic: " + strings.Repeat("x", 60), want: "panic:_" + strings.Repeat("x", 41)},
		{name: "empty stacktrace", kind: KindStacktrace, text: "", want: ""},
		{name: "code", kind: KindCode, text: "```go\npackage main\n```", want: "fenced_source"},
		{name: "json", kind: KindJSON, text: `{"a": 1}`, want: "json_document"},
		{name: "table", kind: KindTable, text: "a | b\nc | d", want: "tabular_output"},
		{name: "log failing test", kind: KindLog, text: "--- FAIL: TestX (0.00s)\n    x_test.go:12: boom", want: "test_output"},
		{name: "log go test run marker", kind: KindLog, text: "=== RUN   TestX", want: "test_output"},
		{name: "log passing ok line", kind: KindLog, text: "ok  \tinternal/compaction\t0.01s", want: "test_output"},
		{name: "log test marker beats a build line", kind: KindLog, text: "go: downloading g/x v1\n--- FAIL: TestX", want: "test_output"},
		{name: "log go download build", kind: KindLog, text: "go: downloading github.com/x/y v1.0.0", want: "build_output"},
		{name: "log npm", kind: KindLog, text: "npm install express", want: "build_output"},
		{name: "log cargo", kind: KindLog, text: "cargo build --release", want: "build_output"},
		{name: "log make", kind: KindLog, text: "make: *** [all] Error 1", want: "build_output"},
		{name: "log Compiling", kind: KindLog, text: "Compiling 3 files", want: "build_output"},
		{name: "log plain command output", kind: KindLog, text: "2024-01-02T15:04:05Z doing things", want: "command_output"},
		{name: "text says nothing", kind: KindText, text: "just prose", want: ""},
		{name: "text says nothing even about a panic", kind: KindText, text: "panic: runtime error", want: ""},
		{name: "zero kind", kind: "", text: "panic: runtime error", want: ""},
		{name: "unknown kind", kind: SegmentKind("noise"), text: "panic: runtime error", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := PurposeFor(tc.kind, tc.text)
			if got != tc.want {
				t.Errorf("PurposeFor(%q, %q) = %q, want %q", tc.kind, tc.text, got, tc.want)
			}
			if strings.ContainsAny(got, " \t\n\"[]=,\\\x00") {
				t.Errorf("PurposeFor(%q, %q) = %q, must be a single clean token", tc.kind, tc.text, got)
			}
			if got != SanitizePointerToken(got) {
				t.Errorf("PurposeFor(%q, %q) = %q, want an already-sanitised phrase", tc.kind, tc.text, got)
			}
			// Whatever the source line looked like, the clause is short
			// enough to read and to render.
			if tc.kind == KindStacktrace && len([]rune(got)) > stackTracePurposeRunes+1 {
				t.Errorf("PurposeFor(stacktrace) = %q (%d runes), want the phrase cut near %d runes",
					got, len([]rune(got)), stackTracePurposeRunes)
			}
		})
	}
}
