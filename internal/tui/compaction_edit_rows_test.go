package tui

import (
	"slices"
	"strings"
	"testing"

	appconfig "late/internal/config"
)

// This file tests the /compaction editor's DATA layer only — the row table, its
// steppers, its parsers, the deep-copy rule the whole undo story rests on, the
// dirty check and the two honesty markers. The keys, the viewport and the
// callbacks are compaction_edit_test.go's.
//
// The assertions here are deliberately exact rather than "in range": every
// claim in compaction_edit.go is stated as a concrete value ("clamps at 1",
// "steps by 0.01", "never renders 0"), and a test that only checked
// `0 < v && v <= 1` would pass on an implementation that clamped at 0.5.

// compactionFixtureDraft is the draft the value-column tables below render:
// every field set to a value a resolved config could actually produce, and
// with AppliedMode/AppliedThreshold agreeing with the draft so the (!live)
// marker stays out of the way of the value assertions.
func compactionFixtureDraft() CompactionDraft {
	yes := true
	return CompactionDraft{
		Mode:               appconfig.CompactionModeShadow,
		GateOn:             "role:evidence",
		Layer:              compactionLayerUser,
		Threshold:          0.35,
		MaxElidePercent:    25,
		ProtectedFloor:     30,
		InjectionPercent:   80,
		Profile:            true,
		QuarantineRejected: &yes,
		ProtectedRoles:     []string{"change_site", "evidence"},
		Thresholds:         map[string]float64{"tool:bash/stacktrace": 0.2, "tool:read": 0.4},
		Retrieval:          false,
		Autocompact:        true,
		AutocompactPercent: 99,
		HandoffPercent:     80,
		AppliedMode:        appconfig.CompactionModeShadow,
		AppliedThreshold:   0.35,
		Backend:            "openai",
		Model:              "~typesafe/jev-lts",
	}
}

// compactionRowFor fetches one row by its config.json key: tests address rows
// by the key they edit rather than by index, so a re-ordering fails the order
// test (which is where a re-ordering belongs) instead of turning every other
// test into a mysterious value mismatch.
func compactionRowFor(t *testing.T, d *CompactionDraft, key string) compactionEditRow {
	t.Helper()
	for _, row := range compactionEditRows(d) {
		if row.key == key {
			return row
		}
	}
	t.Fatalf("compactionEditRows returned no row for key %q", key)
	return compactionEditRow{}
}

// TestCompactionEditRowTable pins the row table itself: 18 rows, in the exact
// order compaction_edit.go documents, each with the kind and scope that decide
// what a keypress on it is worth.
func TestCompactionEditRowTable(t *testing.T) {
	// The order is the reading order the file's doc commits to: mode first,
	// the score knobs in the order the admission path consults them, the
	// profile group, the history-side switches, the write destination, and the
	// two read-only rows LAST so the bottom of the screen is the list of things
	// this run cannot change.
	wants := []struct {
		key       string
		label     string
		kind      compactionEditKind
		scope     string
		steppable bool
	}{
		{"compaction-mode", "mode", editEnum, compactionScopeLive, true},
		{"compaction-threshold", "score threshold", editRatio, compactionScopeLive, true},
		{"compaction-max-elide-percent", "max elide", editPercent, compactionScopeLive, true},
		{"compaction-protected-floor", "protected floor", editPercent, compactionScopeLive, true},
		{"compaction-injection-threshold-percent", "quarantine at", editPercent, compactionScopeLive, true},
		{"compaction-gate-on", "gate on", editEnum, compactionScopeLive, true},
		{"compaction-profile", "profile", editBool, compactionScopeLive, true},
		{"compaction-quarantine-rejected", "quarantine refused", editTri, compactionScopeLive, true},
		{"compaction-protected-roles", "protected roles", editRoles, compactionScopeLive, true},
		{"compaction-thresholds", "per-tool overrides", editOverrides, compactionScopeLive, true},
		{"compaction-retrieval", "retrieval", editBool, compactionScopeLive, true},
		{"jev-autocompact", "auto-compact", editBool, compactionScopeLive, true},
		{"jev-autocompact-percent", "auto-compact at", editPercent, compactionScopeLive, true},
		{"compaction-handoff-percent", "handoff at", editPercent, compactionScopeLive, true},
		{"", "write to", editEnum, compactionScopeSave, true},
		{"compaction-backend", "scorer backend", editReadOnly, compactionScopeRestart, false},
		{"compaction-model", "scorer model", editReadOnly, compactionScopeRestart, false},
		{"compaction-threshold-percent", "context-usage level", editReadOnly, compactionScopeRestart, false},
	}

	d := compactionFixtureDraft()
	rows := compactionEditRows(&d)
	if len(rows) != len(wants) {
		t.Fatalf("compactionEditRows returned %d rows, want %d", len(rows), len(wants))
	}
	for i, want := range wants {
		row := rows[i]
		if row.key != want.key {
			t.Errorf("row %d key = %q, want %q", i, row.key, want.key)
		}
		if row.label != want.label {
			t.Errorf("row %d (%s) label = %q, want %q", i, want.key, row.label, want.label)
		}
		if row.kind != want.kind {
			t.Errorf("row %d (%s) kind = %d, want %d", i, want.key, row.kind, want.kind)
		}
		if row.scope != want.scope {
			t.Errorf("row %d (%s) scope = %q, want %q", i, want.key, row.scope, want.scope)
		}
		if got := row.steppable(); got != want.steppable {
			t.Errorf("row %d (%s) steppable() = %v, want %v", i, want.key, got, want.steppable)
		}
	}

	// The two read-only rows are read-only IN THE ONLY WAY the handler can see:
	// a nil step. A row that merely printed "restart" while carrying a step
	// would still mutate the draft on a stray keypress.
	t.Run("the restart rows are the unsteppable ones", func(t *testing.T) {
		var restart, unsteppable []string
		for _, row := range rows {
			if row.scope == compactionScopeRestart {
				restart = append(restart, row.key)
			}
			if !row.steppable() {
				unsteppable = append(unsteppable, row.key)
			}
		}
		if !slices.Equal(restart, []string{"compaction-backend", "compaction-model", "compaction-threshold-percent"}) {
			t.Errorf(`scope "restart" rows = %v, want the backend + model + context-usage trio`, restart)
		}
		if !slices.Equal(unsteppable, []string{"compaction-backend", "compaction-model", "compaction-threshold-percent"}) {
			t.Errorf("unsteppable rows = %v, want exactly the restart trio (scope and step must agree)", unsteppable)
		}
		// And each says WHY, because "read-only" without a reason reads as an
		// unfinished screen.
		for _, key := range []string{"compaction-backend", "compaction-model", "compaction-threshold-percent"} {
			note := compactionRowFor(t, &d, key).note
			if strings.TrimSpace(note) == "" {
				t.Errorf("%s is read-only with no note explaining why", key)
			}
		}
	})

	// The write-destination row is the only row that edits no key, and the only
	// "save" row: it chooses a file, it changes no behaviour.
	t.Run("exactly one row edits no key and it is the save-scoped one", func(t *testing.T) {
		keyless, saves := 0, 0
		for _, row := range rows {
			if row.key == "" {
				keyless++
				if row.scope != compactionScopeSave {
					t.Errorf("the keyless row's scope = %q, want %q", row.scope, compactionScopeSave)
				}
			}
			if row.scope == compactionScopeSave {
				saves++
			}
		}
		if keyless != 1 || saves != 1 {
			t.Errorf("keyless rows = %d, save-scoped rows = %d, want 1 and 1", keyless, saves)
		}
		if got := rowDisplayName(rows[14]); got != "write to" {
			t.Errorf("rowDisplayName of the keyless row = %q, want its label as the fallback", got)
		}
	})

	t.Run("nil draft produces no rows", func(t *testing.T) {
		if got := compactionEditRows(nil); got != nil {
			t.Errorf("compactionEditRows(nil) = %v, want nil", got)
		}
	})
}

// TestCompactionEditValueCells pins the value COLUMN, both for a fully-set
// draft and for the zero draft. The zero-draft half is the one that matters:
// every cell must be ANSWERED ("unset", "none", "keep", "none resolved")
// because a blank cell in this table reads as a render bug, and a bare "0"
// reads as a real threshold.
func TestCompactionEditValueCells(t *testing.T) {
	d := compactionFixtureDraft()
	for _, want := range []struct{ key, value string }{
		{"compaction-mode", "shadow"},
		{"compaction-threshold", "0.35"},
		{"compaction-max-elide-percent", "25%"},
		{"compaction-protected-floor", "30%"},
		{"compaction-injection-threshold-percent", "80%"},
		{"compaction-gate-on", "role:evidence"},
		{"compaction-profile", "true"},
		{"compaction-quarantine-rejected", "true"},
		{"compaction-protected-roles", "change_site, evidence"},
		{"compaction-thresholds", "2 overrides"},
		{"compaction-retrieval", "false"},
		{"jev-autocompact", "true"},
		{"jev-autocompact-percent", "99%"},
		{"compaction-handoff-percent", "80%"},
		{"", "user"},
		{"compaction-backend", "openai"},
		{"compaction-model", "~typesafe/jev-lts"},
		{"compaction-threshold-percent", "unchanged"},
	} {
		if got := compactionRowFor(t, &d, want.key).value; got != want.value {
			t.Errorf("value cell for %q = %q, want %q", want.key, got, want.value)
		}
	}

	empty := CompactionDraft{}
	for _, want := range []struct{ key, value string }{
		{"compaction-mode", compactionUnset},
		{"compaction-threshold", compactionUnset},
		{"compaction-max-elide-percent", compactionUnset},
		{"compaction-gate-on", compactionGateOnKeep}, // ResolveCompactionGateOn's own answer for an unset key
		{"compaction-quarantine-rejected", "unset (default: quarantine)"},
		{"compaction-protected-roles", compactionNone},
		{"compaction-thresholds", "0 overrides"},
		{"compaction-backend", compactionNoneResolved},
		{"compaction-model", "n/a"},
	} {
		got := compactionRowFor(t, &empty, want.key).value
		if got != want.value {
			t.Errorf("zero-draft value cell for %q = %q, want %q", want.key, got, want.value)
		}
		if got == "0" || got == "" {
			t.Errorf("zero-draft value cell for %q renders %q: a blank cell or a bare 0 is a lie in this column", want.key, got)
		}
	}

	// Singular/plural, because the count sits next to a list the user can open.
	if got := compactionOverridesValue(1); got != "1 override" {
		t.Errorf("compactionOverridesValue(1) = %q, want the singular", got)
	}
	if got := compactionOverridesValue(0); got != "0 overrides" {
		t.Errorf("compactionOverridesValue(0) = %q, want the plural", got)
	}
}

// TestCompactionEditPercentStepper pins the percentage rows to 1..100 with the
// coarse step of 5 — and, the part a clamp gets wrong most often, exactly at
// the bounds rather than through them.
func TestCompactionEditPercentStepper(t *testing.T) {
	for _, key := range []string{
		"compaction-max-elide-percent",
		"compaction-protected-floor",
		"compaction-injection-threshold-percent",
		"jev-autocompact-percent",
	} {
		t.Run(key, func(t *testing.T) {
			d := CompactionDraft{}
			row := compactionRowFor(t, &d, key)

			d.MaxElidePercent, d.ProtectedFloor, d.InjectionPercent, d.AutocompactPercent = 40, 40, 40, 40
			row.step(&d, 1)
			if got := percentField(d, key); got != 45 {
				t.Errorf("right from 40 = %d, want 45 (the step is 5)", got)
			}
			row.step(&d, -1)
			if got := percentField(d, key); got != 40 {
				t.Errorf("left from 45 = %d, want 40 back", got)
			}

			// The clamps: exact values at and past each bound, never 0 and
			// never 101. 0 in particular is the config package's "unset"
			// sentinel, so a stepper that reached it would write an absent key.
			for _, tc := range []struct {
				start, dir, want int
			}{
				{3, -1, 1},    // 3-5 would be -2
				{1, -1, 1},    // already at the floor
				{1, -5, 1},    // five presses left of the floor still sit ON it
				{98, 1, 100},  // 98+5 would be 103
				{100, 1, 100}, // already at the ceiling
				{0, 1, 5},     // an unset draft steps INTO the range
				{0, -1, 1},    // and one below the floor lands on the floor, never on 0
			} {
				setPercentField(&d, key, tc.start)
				word := "left"
				if tc.dir > 0 {
					word = "right"
				}
				for i := 0; i < abs(tc.dir); i++ {
					row.step(&d, sign(tc.dir))
				}
				if got := percentField(d, key); got != tc.want {
					t.Errorf("start %d, %d press(es) %s: got %d, want %d",
						tc.start, abs(tc.dir), word, got, tc.want)
				}
			}

			// A hammer test: 200 presses each way can never leave [1,100].
			setPercentField(&d, key, 50)
			for i := 0; i < 200; i++ {
				row.step(&d, 1)
				row.step(&d, 1)
			}
			if got := percentField(d, key); got != 100 {
				t.Errorf("400 right presses from 50 = %d, want the 100 clamp", got)
			}
			for i := 0; i < 400; i++ {
				row.step(&d, -1)
				if got := percentField(d, key); got < 1 {
					t.Fatalf("press %d went to %d: a percentage row must never reach 0 (0 is 'unset', not a level)", i, got)
				}
			}
			if got := percentField(d, key); got != 1 {
				t.Errorf("400 left presses = %d, want the 1 clamp", got)
			}
		})
	}

	t.Run("compaction-handoff-percent clamps to 50..90", func(t *testing.T) {
		d := CompactionDraft{HandoffPercent: 80}
		row := compactionRowFor(t, &d, "compaction-handoff-percent")
		row.step(&d, 1)
		if d.HandoffPercent != 85 {
			t.Fatalf("right from 80 = %d, want 85", d.HandoffPercent)
		}
		row.step(&d, 1)
		if d.HandoffPercent != 90 {
			t.Fatalf("right from 85 = %d, want 90", d.HandoffPercent)
		}
		row.step(&d, 1)
		if d.HandoffPercent != 90 {
			t.Fatalf("right from 90 = %d, want 90 clamp", d.HandoffPercent)
		}
		for i := 0; i < 20; i++ {
			row.step(&d, -1)
		}
		if d.HandoffPercent != 50 {
			t.Fatalf("left presses clamped at %d, want 50", d.HandoffPercent)
		}
	})
}

// percentField / setPercentField read and write the draft field one percentage
// row owns, so the clamp table above can drive every percentage row through
// the same cases.
func percentField(d CompactionDraft, key string) int {
	switch key {
	case "compaction-max-elide-percent":
		return d.MaxElidePercent
	case "compaction-protected-floor":
		return d.ProtectedFloor
	case "compaction-injection-threshold-percent":
		return d.InjectionPercent
	case "jev-autocompact-percent":
		return d.AutocompactPercent
	}
	return -1
}

func setPercentField(d *CompactionDraft, key string, v int) {
	switch key {
	case "compaction-max-elide-percent":
		d.MaxElidePercent = v
	case "compaction-protected-floor":
		d.ProtectedFloor = v
	case "compaction-injection-threshold-percent":
		d.InjectionPercent = v
	case "jev-autocompact-percent":
		d.AutocompactPercent = v
	}
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func sign(v int) int {
	if v < 0 {
		return -1
	}
	return 1
}

// TestCompactionEditRatioStepper pins the score rows to (0,1] with the 0.01
// step, the never-0 rule, and the quantisation that keeps binary drift out of
// the draft (a drifting draft makes dirty-comparison chase representation
// noise, and a draft that reaches 0 writes an ABSENT key).
func TestCompactionEditRatioStepper(t *testing.T) {
	d := CompactionDraft{}
	row := compactionRowFor(t, &d, "compaction-threshold")

	// Exact values, not "close to": 0.35 -> 0.36 must be 0.36.
	cases := []struct {
		start float64
		dir   int
		want  float64
		why   string
	}{
		{0.35, 1, 0.36, "one step up"},
		{0.35, -1, 0.34, "one step down"},
		{1.0, 1, 1.0, "clamped at the ceiling"},
		{0.99, 1, 1.0, "lands exactly on 1"},
		{0.01, -1, 0.01, "the floor is min(0.01, value): a decrement cannot push a small value UP"},
		{0.005, -1, 0.005, "a typed value below one step is left alone on the way down"},
		{0, 1, 0.01, "unset steps INTO the range"},
		{0, -1, 0.01, "unset steps INTO the range from below too"},
	}
	for _, tc := range cases {
		d.Threshold = tc.start
		row.step(&d, tc.dir)
		if d.Threshold != tc.want {
			t.Errorf("step(%v, %+d) = %v, want %v (%s)", tc.start, tc.dir, d.Threshold, tc.want, tc.why)
		}
	}

	// No drift across a run of steps, in either direction.
	d.Threshold = 0.35
	for i := 0; i < 3; i++ {
		row.step(&d, 1)
	}
	if d.Threshold != 0.38 {
		t.Errorf("3 steps up from 0.35 = %v, want exactly 0.38 (binary drift is not a threshold)", d.Threshold)
	}
	for i := 0; i < 3; i++ {
		row.step(&d, -1)
	}
	if d.Threshold != 0.35 {
		t.Errorf("3 steps down again = %v, want exactly 0.35 back", d.Threshold)
	}

	// Never 0, and never above 1, under hammering.
	d.Threshold = 1
	for i := 0; i < 300; i++ {
		row.step(&d, -1)
		if d.Threshold <= 0 {
			t.Fatalf("press %d reached %v: 0 is the config package's 'unset' sentinel, not a threshold", i, d.Threshold)
		}
	}
	if d.Threshold != 0.01 {
		t.Errorf("300 left presses from 1 = %v, want the 0.01 floor", d.Threshold)
	}
	for i := 0; i < 300; i++ {
		row.step(&d, 1)
		if d.Threshold > 1 {
			t.Fatalf("press %d reached %v: a score above 1 is not a score", i, d.Threshold)
		}
	}
	if d.Threshold != 1 {
		t.Errorf("300 right presses from 0.01 = %v, want the 1 clamp", d.Threshold)
	}

	// The per-tool override entry steps by the same rule, and a key that is not
	// present is refused rather than minted.
	overs := CompactionDraft{Thresholds: map[string]float64{"tool:read": 0.4}}
	if !stepCompactionOverride(&overs, "tool:read", 1) || overs.Thresholds["tool:read"] != 0.41 {
		t.Errorf("stepping tool:read gave %v, want 0.41", overs.Thresholds["tool:read"])
	}
	if stepCompactionOverride(&overs, "tool:ghost", 1) {
		t.Error("stepping an override that does not exist reported a change")
	}
	if _, created := overs.Thresholds["tool:ghost"]; created {
		t.Error("stepping an absent override invented a cutoff for a tool nobody named")
	}
	// The row-level fallback (cursor on the row list) drives the alphabetically
	// FIRST entry — the only deterministic target the draft can name.
	overs.Thresholds["tool:bash"] = 0.9
	oversRow := compactionRowFor(t, &overs, "compaction-thresholds")
	oversRow.step(&overs, -1)
	if overs.Thresholds["tool:bash"] != 0.89 {
		t.Errorf("the row-level override step moved %v, want tool:bash stepped to 0.89", overs.Thresholds)
	}
}

// TestCompactionEditSwitches pins the bool rows (both directions toggle) and
// the tri-state row (unset -> true -> false -> unset, wrapping, always through
// a FRESH pointer).
func TestCompactionEditSwitches(t *testing.T) {
	t.Run("bool toggles in both directions", func(t *testing.T) {
		for _, key := range []string{"compaction-profile", "compaction-retrieval", "jev-autocompact"} {
			d := CompactionDraft{}
			row := compactionRowFor(t, &d, key)
			row.step(&d, 1)
			if !boolField(d, key) {
				t.Errorf("%s: right from false stayed false", key)
			}
			row.step(&d, -1)
			if boolField(d, key) {
				t.Errorf("%s: left from true stayed true (a bool switch has no direction, only a toggle)", key)
			}
		}
	})

	t.Run("tri cycles unset -> true -> false -> unset", func(t *testing.T) {
		d := CompactionDraft{}
		row := compactionRowFor(t, &d, "compaction-quarantine-rejected")

		row.step(&d, 1) // unset -> true
		if d.QuarantineRejected == nil || !*d.QuarantineRejected {
			t.Fatalf("up from unset rendered %q, want true", compactionTriValue(d.QuarantineRejected))
		}
		first := d.QuarantineRejected
		row.step(&d, 1) // true -> false
		if d.QuarantineRejected == nil || *d.QuarantineRejected {
			t.Fatalf("up from true rendered %q, want false", compactionTriValue(d.QuarantineRejected))
		}
		row.step(&d, 1) // false -> unset
		if d.QuarantineRejected != nil {
			t.Fatalf("up from false rendered %q, want nil (unset is a THIRD state, not false)",
				compactionTriValue(d.QuarantineRejected))
		}

		// ... and the reverse, wrapping the other way.
		row.step(&d, -1) // unset -> false
		if d.QuarantineRejected == nil || *d.QuarantineRejected {
			t.Fatalf("down from unset rendered %q, want false (unset sits BEFORE true in the cycle)",
				compactionTriValue(d.QuarantineRejected))
		}
		row.step(&d, -1) // false -> true
		if d.QuarantineRejected == nil || !*d.QuarantineRejected {
			t.Fatalf("down from false rendered %q, want true", compactionTriValue(d.QuarantineRejected))
		}
		row.step(&d, -1) // true -> unset
		if d.QuarantineRejected != nil {
			t.Fatal("down from true must return to unset")
		}

		// Every result is a FRESH *bool: the draft must never hold the same
		// pointer as the snapshot it is compared against.
		yes := true
		d.QuarantineRejected = &yes
		row.step(&d, 1)
		if d.QuarantineRejected == &yes {
			t.Error("the tri step reused the caller's pointer: editing the draft would edit the snapshot")
		}
		if !yes {
			t.Error("the tri step mutated through the pointer it was handed")
		}
		if next := cycleCompactionTri(first, 1); next == first {
			t.Error("cycleCompactionTri returned the pointer it was given")
		}
	})

	t.Run("the tri row renders unset differently from false", func(t *testing.T) {
		no := false
		yes := true
		unset := compactionTriValue(nil)
		off := compactionTriValue(&no)
		on := compactionTriValue(&yes)
		if unset != "unset (default: quarantine)" {
			t.Errorf("unset renders %q, want the word unset WITH the default it inherits", unset)
		}
		if off != "false" || on != "true" {
			t.Errorf("explicit values render %q / %q, want \"false\" / \"true\"", off, on)
		}
		if unset == off {
			t.Error(`unset and false render identically: the distinction between "unset, so quarantine" ` +
				`and "false, so do not" is the entire content of the row`)
		}
	})
}

func boolField(d CompactionDraft, key string) bool {
	switch key {
	case "compaction-profile":
		return d.Profile
	case "compaction-retrieval":
		return d.Retrieval
	case "jev-autocompact":
		return d.Autocompact
	}
	return false
}

// TestCompactionEditEnumCycles pins the two enum vocabularies to internal/config
// (so this table cannot grow a value the resolvers would reject) and pins the
// wrap in BOTH directions.
func TestCompactionEditEnumCycles(t *testing.T) {
	t.Run("mode cycles off -> shadow -> enabled -> off, both ways", func(t *testing.T) {
		d := CompactionDraft{Mode: appconfig.CompactionModeOff}
		row := compactionRowFor(t, &d, "compaction-mode")

		for _, want := range []string{
			appconfig.CompactionModeShadow,
			appconfig.CompactionModeEnabled,
			appconfig.CompactionModeOff, // wrapped
		} {
			row.step(&d, 1)
			if d.Mode != want {
				t.Fatalf("right landed on %q, want %q", d.Mode, want)
			}
		}
		for _, want := range []string{
			appconfig.CompactionModeEnabled, // wrapped backwards
			appconfig.CompactionModeShadow,
			appconfig.CompactionModeOff,
		} {
			row.step(&d, -1)
			if d.Mode != want {
				t.Fatalf("left landed on %q, want %q", d.Mode, want)
			}
		}
	})

	t.Run("a value outside the vocabulary becomes legal on the first press", func(t *testing.T) {
		options := []string{appconfig.CompactionModeOff, appconfig.CompactionModeShadow, appconfig.CompactionModeEnabled}
		if got := cycleCompactionValue("sideways", options, 1); got != appconfig.CompactionModeOff {
			t.Errorf("right from an unknown mode = %q, want the first option", got)
		}
		if got := cycleCompactionValue("sideways", options, -1); got != appconfig.CompactionModeEnabled {
			t.Errorf("left from an unknown mode = %q, want the LAST option (neither direction may lose the user's entry silently)", got)
		}
		if got := cycleCompactionValue("anything", nil, 1); got != "anything" {
			t.Errorf("cycling with no options = %q, want the current value kept", got)
		}
	})

	t.Run("gate-on offers keep plus one role:<r> per vocabulary role", func(t *testing.T) {
		want := append([]string{compactionGateOnKeep}, prefixRoles("role:")...)
		got := compactionGateOnOptions()
		if !slices.Equal(got, want) {
			t.Errorf("compactionGateOnOptions() = %v,\n want %v", got, want)
		}

		// The row cycles that exact list: every role once, then the wrap back
		// to "keep".
		d := CompactionDraft{GateOn: compactionGateOnKeep}
		row := compactionRowFor(t, &d, "compaction-gate-on")
		visited := []string{}
		for i := 0; i < len(want)-1; i++ {
			row.step(&d, 1)
			visited = append(visited, d.GateOn)
		}
		if !slices.Equal(visited, want[1:]) {
			t.Errorf("a lap of the gate-on row visited %v, want each role option once in order %v", visited, want[1:])
		}
		row.step(&d, 1)
		if d.GateOn != compactionGateOnKeep {
			t.Errorf("one past the last role the gate-on row landed on %q, want the wrap to %q", d.GateOn, compactionGateOnKeep)
		}
		// And every value the row can produce is a value the config resolver
		// accepts, which is what makes the row safe to leave on screen.
		for _, option := range want {
			if got, err := parseCompactionGateOn(option); err != nil || got != option {
				t.Errorf("gate-on option %q does not round-trip the parser: (%q, %v)", option, got, err)
			}
		}
	})

	t.Run("the write-to row offers only user and project", func(t *testing.T) {
		// A layer that cannot outlive the run is never a write destination, so
		// "container" must not be reachable from this row.
		options := compactionLayerOptions()
		if !slices.Equal(options, []string{compactionLayerUser, compactionLayerProject}) {
			t.Fatalf("layer options = %v, want [user project]", options)
		}
		d := CompactionDraft{Layer: compactionLayerUser}
		row := compactionRowFor(t, &d, "")
		row.step(&d, 1)
		if d.Layer != compactionLayerProject {
			t.Errorf("right on write-to = %q, want project", d.Layer)
		}
		row.step(&d, 1)
		if d.Layer != compactionLayerUser {
			t.Errorf("wrapping on write-to = %q, want user (never the container layer)", d.Layer)
		}
	})
}

// prefixRoles is the "role:<name>" spelling over the config vocabulary, in
// config's own order.
func prefixRoles(prefix string) []string {
	out := make([]string, 0, len(appconfig.CompactionRoleNames))
	for _, role := range appconfig.CompactionRoleNames {
		out = append(out, prefix+role)
	}
	return out
}

// TestCompactionEditRoleToggling pins the multi-toggle's two invariants — sorted
// in config.CompactionRoleNames order, and free of duplicates — plus the
// row-level cycle's wrap at both ends.
func TestCompactionEditRoleToggling(t *testing.T) {
	t.Run("toggles stay sorted in vocabulary order and de-duplicated", func(t *testing.T) {
		d := CompactionDraft{}
		// Add out of vocabulary order: the slice must come back in vocabulary
		// order regardless (that is what makes dirty-comparison a comparison).
		added := []string{"navigation", "change_site", "verification"}
		for _, role := range added {
			if !toggleCompactionRole(&d, role) {
				t.Fatalf("toggling %s on reported no change", role)
			}
		}
		// Expected: the same three names, in config.CompactionRoleNames order
		// (which is NOT alphabetical — navigation sits after verification).
		var want []string
		for _, role := range appconfig.CompactionRoleNames {
			if slices.Contains(added, role) {
				want = append(want, role)
			}
		}
		if len(want) != len(added) {
			t.Fatalf("fixture bug: %v are not all in the role vocabulary (%v)", added, appconfig.CompactionRoleNames)
		}
		if !slices.Equal(d.ProtectedRoles, want) {
			t.Errorf("ProtectedRoles = %v, want vocabulary order %v", d.ProtectedRoles, want)
		}

		// A second toggle of a present role is the removal, and a third is a
		// no-op on a name that is not there any more.
		if !toggleCompactionRole(&d, "navigation") {
			t.Error("toggling a present role reported no change")
		}
		count := 0
		for _, role := range d.ProtectedRoles {
			if role == "navigation" {
				count++
			}
		}
		if count != 0 {
			t.Errorf("navigation survived its removal toggle: %v", d.ProtectedRoles)
		}

		// A slice that already holds a duplicate is rebuilt clean.
		messy := appendCompactionRole([]string{"noise", "noise", "evidence"}, "reference")
		if !slices.Equal(messy, []string{"evidence", "reference", "noise"}) {
			t.Errorf("appendCompactionRole kept %v; the vocabulary rebuild must sort AND de-duplicate", messy)
		}
		// Appending a role the slice already holds changes nothing at all.
		if got := appendCompactionRole([]string{"evidence"}, "evidence"); !slices.Equal(got, []string{"evidence"}) {
			t.Errorf("appendCompactionRole returned %v for a duplicate, want the slice unchanged", got)
		}
	})

	t.Run("toggling the same role twice restores", func(t *testing.T) {
		d := CompactionDraft{ProtectedRoles: []string{"evidence", "reference"}}
		before := slices.Clone(d.ProtectedRoles)
		if !toggleCompactionRole(&d, "reference") {
			t.Fatal("toggling reference off reported no change")
		}
		if !toggleCompactionRole(&d, "reference") {
			t.Fatal("toggling reference back on reported no change")
		}
		if !slices.Equal(d.ProtectedRoles, before) {
			t.Errorf("after two toggles ProtectedRoles = %v, want %v back", d.ProtectedRoles, before)
		}
	})

	t.Run("an unknown role is refused, not added", func(t *testing.T) {
		d := CompactionDraft{ProtectedRoles: []string{"evidence"}}
		before := slices.Clone(d.ProtectedRoles)
		if toggleCompactionRole(&d, "auditor") {
			t.Error("toggleCompactionRole accepted a role outside the vocabulary")
		}
		if !slices.Equal(d.ProtectedRoles, before) {
			t.Errorf("the draft changed to %v on a refused role", d.ProtectedRoles)
		}
	})

	t.Run("the row-level cycle adds, releases, and wraps", func(t *testing.T) {
		d := CompactionDraft{}
		row := compactionRowFor(t, &d, "compaction-protected-roles")
		row.step(&d, 1)
		if !slices.Equal(d.ProtectedRoles, appconfig.CompactionRoleNames[:1]) {
			t.Errorf("right from empty = %v, want the first vocabulary role", d.ProtectedRoles)
		}
		row.step(&d, -1)
		if len(d.ProtectedRoles) != 0 {
			t.Errorf("left after right = %v, want the addition removed (the two directions are inverses)", d.ProtectedRoles)
		}

		// Right to the end, then once more wraps to none — and left from none
		// wraps to protecting everything.
		for i := 0; i < len(appconfig.CompactionRoleNames); i++ {
			row.step(&d, 1)
		}
		if !slices.Equal(d.ProtectedRoles, appconfig.CompactionRoleNames) {
			t.Fatalf("protecting every role gave %v, want the whole vocabulary in order", d.ProtectedRoles)
		}
		row.step(&d, 1)
		if len(d.ProtectedRoles) != 0 {
			t.Errorf("right with everything protected = %v, want the wrap to none", d.ProtectedRoles)
		}
		row.step(&d, -1)
		if !slices.Equal(d.ProtectedRoles, appconfig.CompactionRoleNames) {
			t.Errorf("left with nothing protected = %v, want the wrap to everything", d.ProtectedRoles)
		}
		// Left releases the LAST protected role, keeping the rest in order.
		row.step(&d, -1)
		want := appconfig.CompactionRoleNames[:len(appconfig.CompactionRoleNames)-1]
		if !slices.Equal(d.ProtectedRoles, want) {
			t.Errorf("left released the wrong role: %v, want %v", d.ProtectedRoles, want)
		}
	})

	t.Run("the cursor-over-a-role step is direction aware", func(t *testing.T) {
		d := CompactionDraft{}
		row := compactionRowFor(t, &d, "compaction-protected-roles")
		compactionEditStep(&d, row, "noise", 1)
		if !slices.Contains(d.ProtectedRoles, "noise") {
			t.Fatalf("right over role noise did not protect it: %v", d.ProtectedRoles)
		}
		compactionEditStep(&d, row, "noise", 1)
		if !slices.Contains(d.ProtectedRoles, "noise") {
			t.Error("right over an already-protected role removed it")
		}
		compactionEditStep(&d, row, "noise", -1)
		if slices.Contains(d.ProtectedRoles, "noise") {
			t.Error("left over a protected role did not release it")
		}
		compactionEditStep(&d, row, "noise", -1)
		if len(d.ProtectedRoles) != 0 {
			t.Errorf("left over an unprotected role changed %v; it must change nothing", d.ProtectedRoles)
		}
	})
}

// TestCompactionEditParsers pins the typed-value validators, which are the only
// thing between a keystroke and a config.json the loader would refuse. They
// REJECT rather than clamp, so each rejection is asserted as an error.
func TestCompactionEditParsers(t *testing.T) {
	t.Run("parseCompactionRatio", func(t *testing.T) {
		for _, tc := range []struct {
			raw  string
			want float64
		}{
			{"0.4", 0.4},
			{".4", 0.4},
			{"40%", 0.4},
			{"  0.40  ", 0.4},
			{"1", 1},
			{"100%", 1},
		} {
			got, err := parseCompactionRatio(tc.raw)
			if err != nil || got != tc.want {
				t.Errorf("parseCompactionRatio(%q) = (%v, %v), want (%v, nil)", tc.raw, got, err, tc.want)
			}
		}
		for _, raw := range []string{"0", "-1", "1.5", "abc", "101%", "", "nan", "+Inf"} {
			got, err := parseCompactionRatio(raw)
			if err == nil {
				t.Errorf("parseCompactionRatio(%q) = %v with no error: 0 is the resolver's unset sentinel and anything above 1 is not a score", raw, got)
			} else if !strings.Contains(err.Error(), "(0,1]") {
				t.Errorf("parseCompactionRatio(%q) error %q must name the accepted range", raw, err)
			}
		}
	})

	t.Run("parseCompactionPercent", func(t *testing.T) {
		for _, tc := range []struct {
			raw  string
			want int
		}{
			{"1", 1},
			{"100", 100},
			{"42%", 42},
			{" 77 ", 77},
		} {
			got, err := parseCompactionPercent(tc.raw)
			if err != nil || got != tc.want {
				t.Errorf("parseCompactionPercent(%q) = (%v, %v), want (%v, nil)", tc.raw, got, err, tc.want)
			}
		}
		for _, raw := range []string{"0", "101", "-5", "12.5", "abc", ""} {
			got, err := parseCompactionPercent(raw)
			if err == nil {
				t.Errorf("parseCompactionPercent(%q) = %d with no error", raw, got)
			} else if !strings.Contains(err.Error(), "1 to 100") {
				t.Errorf("parseCompactionPercent(%q) error %q must name the accepted range", raw, err)
			}
		}
	})

	t.Run("parseCompactionHandoffPercent", func(t *testing.T) {
		for _, tc := range []struct {
			raw  string
			want int
		}{
			{"50", 50},
			{"80%", 80},
			{"90", 90},
		} {
			got, err := parseCompactionHandoffPercent(tc.raw)
			if err != nil || got != tc.want {
				t.Errorf("parseCompactionHandoffPercent(%q) = (%v, %v), want (%v, nil)", tc.raw, got, err, tc.want)
			}
		}
		for _, raw := range []string{"0", "49", "91", "-5", "abc", ""} {
			got, err := parseCompactionHandoffPercent(raw)
			if err == nil {
				t.Errorf("parseCompactionHandoffPercent(%q) = %d with no error", raw, got)
			} else if !strings.Contains(err.Error(), "50 to 90") {
				t.Errorf("parseCompactionHandoffPercent(%q) error %q must name the accepted range", raw, err)
			}
		}
	})

	t.Run("parseCompactionOverride", func(t *testing.T) {
		for _, tc := range []struct {
			key   string
			value string
			want  float64
		}{
			{"tool:read", "=0.4", 0.4},
			{"tool:bash/diff", "=0.25", 0.25},
		} {
			key, value, err := parseCompactionOverride(tc.key + tc.value)
			if err != nil || key != tc.key || value != tc.want {
				t.Errorf("parseCompactionOverride(%q) = (%q, %v, %v), want (%q, %v, nil)",
					tc.key+tc.value, key, value, err, tc.key, tc.want)
			}
		}
		for _, raw := range []string{
			"read=0.4",            // no "tool:" prefix
			"tool:=0.4",           // empty tool name
			"tool:read=9",         // value out of range
			"tool:read/ghost=0.4", // unknown segment kind
			"tool:re ad=0.4",      // tool name outside [A-Za-z0-9_]+
			"tool:read",           // not key=value at all
		} {
			key, value, err := parseCompactionOverride(raw)
			if err == nil {
				t.Errorf("parseCompactionOverride(%q) = (%q, %v) with no error", raw, key, value)
			}
		}
	})

	t.Run("parseCompactionMode and gate-on use the config vocabulary", func(t *testing.T) {
		for _, raw := range []string{"off", "SHADOW", " enabled "} {
			if _, err := parseCompactionMode(raw); err != nil {
				t.Errorf("parseCompactionMode(%q) = %v, want it accepted (config accepts it)", raw, err)
			}
		}
		if _, err := parseCompactionMode("sideways"); err == nil {
			t.Error("parseCompactionMode accepted a mode the loader would warn about")
		}
		if _, err := parseCompactionGateOn("role:auditor"); err == nil {
			t.Error("parseCompactionGateOn accepted a role outside the vocabulary")
		}
	})

	t.Run("formatCompactionRatio never renders 0", func(t *testing.T) {
		for _, tc := range []struct {
			in   float64
			want string
		}{
			{0, compactionUnset},
			{-0.2, compactionUnset},
			{0.0001, "<0.01"},
			{0.001, "<0.01"},
			{0.004, "<0.01"},
			{0.009, "0.01"}, // rounds at the row's two decimals; it still never says 0 or "unset"
			{0.01, "0.01"},
			{0.35, "0.35"},
			{0.5, "0.5"},
			{1, "1"},
		} {
			got := formatCompactionRatio(tc.in)
			if got != tc.want {
				t.Errorf("formatCompactionRatio(%v) = %q, want %q", tc.in, got, tc.want)
			}
			if got == "0" {
				t.Errorf("formatCompactionRatio(%v) rendered a bare 0", tc.in)
			}
		}
		// The positive-value rule stated on its own terms: a real, tiny
		// threshold must never print as the unset sentinel.
		for _, v := range []float64{0.0001, 0.004, 0.009} {
			if got := formatCompactionRatio(v); got == compactionUnset || got == "0" {
				t.Errorf("a positive threshold (%v) rendered as %q", v, got)
			}
		}
	})
}

// TestCompactionDraftCloneIsDeep pins the one operation the editor's undo story
// rests on. A shallow copy of Thresholds or ProtectedRoles would let a toggle
// reach back into the snapshot the caller kept: "no changes" would be reported
// next to an edit the screen can see, and esc would discard changes it just
// promised were there.
func TestCompactionDraftCloneIsDeep(t *testing.T) {
	yes := true
	original := CompactionDraft{
		Mode:               appconfig.CompactionModeShadow,
		ProtectedRoles:     []string{"change_site", "evidence"},
		Thresholds:         map[string]float64{"tool:read": 0.4},
		QuarantineRejected: &yes,
		FlagOverrides:      []string{"compaction-threshold"},
	}
	before := CompactionDraft{
		Mode:               original.Mode,
		ProtectedRoles:     slices.Clone(original.ProtectedRoles),
		Thresholds:         map[string]float64{"tool:read": 0.4},
		QuarantineRejected: &yes,
		FlagOverrides:      slices.Clone(original.FlagOverrides),
	}

	clone := original.Clone()

	// Mutate every mutable thing the clone owns.
	clone.Thresholds["tool:read"] = 0.9
	clone.Thresholds["tool:bash"] = 0.1
	clone.ProtectedRoles[0] = "noise"
	clone.ProtectedRoles = append(clone.ProtectedRoles, "verification")
	clone.FlagOverrides[0] = "compaction-mode"
	*clone.QuarantineRejected = false
	clone.Mode = appconfig.CompactionModeEnabled

	if original.Mode != before.Mode {
		t.Errorf("the clone changed the original's Mode to %q", original.Mode)
	}
	if !slices.Equal(original.ProtectedRoles, before.ProtectedRoles) {
		t.Errorf("the clone shares ProtectedRoles storage: original is now %v, want %v",
			original.ProtectedRoles, before.ProtectedRoles)
	}
	if len(original.Thresholds) != 1 || original.Thresholds["tool:read"] != 0.4 {
		t.Errorf("the clone shares the Thresholds map: original is now %v, want map[tool:read:0.4]", original.Thresholds)
	}
	if !slices.Equal(original.FlagOverrides, before.FlagOverrides) {
		t.Errorf("the clone shares FlagOverrides storage: original is now %v", original.FlagOverrides)
	}
	if original.QuarantineRejected == clone.QuarantineRejected || !*original.QuarantineRejected {
		t.Errorf("the clone shares the tri-state pointee: original reads %v, want true", *original.QuarantineRejected)
	}

	// And the copy is a copy in the other direction too: nothing about a
	// pristine clone reads as a change.
	if compactionDraftDirty(original, original.Clone()) {
		t.Error("a draft is dirty against its own clone")
	}
	// nil collections stay nil through Clone (an empty map is a DIFFERENT
	// statement to the writer, so minting one here would be an edit).
	empty := CompactionDraft{}.Clone()
	if empty.Thresholds != nil {
		t.Errorf("Clone minted an override map (%v) out of nothing", empty.Thresholds)
	}
	if empty.ProtectedRoles != nil {
		t.Errorf("Clone minted a role slice out of nothing")
	}
	if empty.QuarantineRejected != nil {
		t.Error("Clone turned an unset tri-state into a value")
	}
}

// TestCompactionDraftDirty checks the dirty predicate field by field: it is
// what makes "esc, changes discarded" honest in both directions, so a missed
// field silently throws an edit away and a false positive accuses a user who
// changed nothing.
func TestCompactionDraftDirty(t *testing.T) {
	base := compactionFixtureDraft()

	cases := []struct {
		name   string
		mutate func(d *CompactionDraft)
	}{
		{"mode", func(d *CompactionDraft) { d.Mode = appconfig.CompactionModeEnabled }},
		{"gate on", func(d *CompactionDraft) { d.GateOn = "keep" }},
		{"threshold", func(d *CompactionDraft) { d.Threshold = 0.4 }},
		{"max elide", func(d *CompactionDraft) { d.MaxElidePercent = 26 }},
		{"protected floor", func(d *CompactionDraft) { d.ProtectedFloor = 31 }},
		{"injection percent", func(d *CompactionDraft) { d.InjectionPercent = 81 }},
		{"autocompact percent", func(d *CompactionDraft) { d.AutocompactPercent = 90 }},
		{"handoff percent", func(d *CompactionDraft) { d.HandoffPercent = 75 }},
		{"profile", func(d *CompactionDraft) { d.Profile = false }},
		{"retrieval", func(d *CompactionDraft) { d.Retrieval = true }},
		{"autocompact", func(d *CompactionDraft) { d.Autocompact = false }},
		{"quarantine rejected true->false", func(d *CompactionDraft) { *d.QuarantineRejected = false }},
		{"quarantine rejected ->unset", func(d *CompactionDraft) { d.QuarantineRejected = nil }},
		{"protected roles added", func(d *CompactionDraft) { d.ProtectedRoles = append(d.ProtectedRoles, "noise") }},
		{"protected roles emptied", func(d *CompactionDraft) { d.ProtectedRoles = nil }},
		{"override value", func(d *CompactionDraft) { d.Thresholds["tool:read"] = 0.41 }},
		{"override added", func(d *CompactionDraft) { d.Thresholds["tool:bash"] = 0.2 }},
		{"override removed", func(d *CompactionDraft) { delete(d.Thresholds, "tool:read") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			draft := base.Clone()
			tc.mutate(&draft)
			if !compactionDraftDirty(draft, base) {
				t.Errorf("the dirty check missed a change to %s", tc.name)
			}
			lines := compactionDraftChanges(draft, base)
			if len(lines) == 0 {
				t.Errorf("compactionDraftChanges listed nothing for a change to %s (the PENDING CHANGES block would deny it)", tc.name)
			}
			// And the change list agrees with the predicate in the other
			// direction too: the clean draft lists nothing.
			if got := compactionDraftChanges(base, base); len(got) != 0 {
				t.Errorf("compactionDraftChanges on a clean draft says %v", got)
			}
		})
	}

	t.Run("nil vs empty thresholds IS a change", func(t *testing.T) {
		// The writer's rule is that an empty set never deletes a user's
		// recorded overrides, so "never recorded" and "cleared" are different
		// instructions and the screen must be able to tell them apart.
		from := CompactionDraft{}
		to := CompactionDraft{Thresholds: map[string]float64{}}
		if !compactionDraftDirty(to, from) {
			t.Error("an empty override map read as identical to no map at all")
		}
		if !compactionDraftDirty(from, to) {
			t.Error("and the other way round too")
		}
	})

	t.Run("nil vs empty roles is NOT a change", func(t *testing.T) {
		// Order is guaranteed by the row's own normalisation and no reader
		// consults it, so toggling a role on and back off must read as clean.
		from := CompactionDraft{}
		to := CompactionDraft{ProtectedRoles: []string{}}
		if compactionDraftDirty(to, from) {
			t.Error("an empty role slice reads as a pending change against nil")
		}
		if compactionDraftDirty(from, to) {
			t.Error("nil role slice reads as a pending change against empty")
		}
	})

	t.Run("roles are order sensitive", func(t *testing.T) {
		from := CompactionDraft{ProtectedRoles: []string{"change_site", "evidence"}}
		to := CompactionDraft{ProtectedRoles: []string{"evidence", "change_site"}}
		if !compactionDraftDirty(to, from) {
			t.Error("a re-ordered role list read as unchanged")
		}
	})

	t.Run("float noise is not a change, a real step is", func(t *testing.T) {
		base := CompactionDraft{Threshold: 0.4}
		noisy := CompactionDraft{Threshold: 0.4 + 1e-12}
		if compactionDraftDirty(noisy, base) {
			t.Error("representation noise between a resolver's answer and the draft copied out of it fired the dirty check")
		}
		real := CompactionDraft{Threshold: 0.39}
		if !compactionDraftDirty(real, base) {
			t.Error("a 0.01 change did not fire the dirty check")
		}
	})

	t.Run("the read-only context is not compared", func(t *testing.T) {
		// A draft built from a snapshot differs from it in Applied*, Backend and
		// FlagOverrides BY CONSTRUCTION; those are context, not edits.
		draft := base.Clone()
		draft.AppliedMode = appconfig.CompactionModeEnabled
		draft.AppliedThreshold = 0.9
		draft.Backend = "something else"
		draft.FlagOverrides = []string{"compaction-threshold"}
		if compactionDraftDirty(draft, base) {
			t.Error("the dirty check compared the read-only context and would claim a change the user never made")
		}
	})
}

// TestCompactionRowHonestyMarkers covers the two markers the table prints:
// "(!live)" — the run disagrees with this cell NOW — and "[flag]" — a startup
// flag will keep disagreeing however many times the user saves. Each must land
// on the row it describes and nowhere else, or the screen's whole promise
// ("which knob is the one that will not take") is false.
func TestCompactionRowHonestyMarkers(t *testing.T) {
	noteCarrier := func(d *CompactionDraft) map[string]string {
		notes := map[string]string{}
		for _, row := range compactionEditRows(d) {
			notes[row.key] = row.note
		}
		return notes
	}
	countMarked := func(notes map[string]string) []string {
		var marked []string
		for key, note := range notes {
			if strings.Contains(note, compactionNoteNotLive) {
				marked = append(marked, key)
			}
		}
		slices.Sort(marked)
		return marked
	}

	t.Run("a mode the run is not applying marks the mode row alone", func(t *testing.T) {
		d := compactionFixtureDraft()
		d.Mode = appconfig.CompactionModeEnabled // AppliedMode is still shadow
		marked := countMarked(noteCarrier(&d))
		if !slices.Equal(marked, []string{"compaction-mode"}) {
			t.Errorf("(!live) rows = %v, want exactly [compaction-mode]", marked)
		}
	})

	t.Run("a threshold the run is not applying marks the threshold row alone", func(t *testing.T) {
		d := compactionFixtureDraft()
		d.AppliedThreshold = 0.9
		marked := countMarked(noteCarrier(&d))
		if !slices.Equal(marked, []string{"compaction-threshold"}) {
			t.Errorf("(!live) rows = %v, want exactly [compaction-threshold]", marked)
		}
	})

	t.Run("both together mark exactly those two", func(t *testing.T) {
		d := compactionFixtureDraft()
		d.Mode = appconfig.CompactionModeEnabled
		d.Threshold = 0.05
		marked := countMarked(noteCarrier(&d))
		if !slices.Equal(marked, []string{"compaction-mode", "compaction-threshold"}) {
			t.Errorf("(!live) rows = %v, want the mode + threshold pair only", marked)
		}
	})

	t.Run("agreeing values mark nothing", func(t *testing.T) {
		d := compactionFixtureDraft()
		if marked := countMarked(noteCarrier(&d)); len(marked) != 0 {
			t.Errorf("a draft that agrees with the run still prints %v", marked)
		}
	})

	t.Run("float noise does not mark the threshold row", func(t *testing.T) {
		d := compactionFixtureDraft()
		d.AppliedThreshold = d.Threshold + 1e-12
		if marked := countMarked(noteCarrier(&d)); len(marked) != 0 {
			t.Errorf("the (!live) marker fired on representation noise: %v", marked)
		}
		if compactionRatiosDiffer(d.Threshold, d.AppliedThreshold) {
			t.Error("compactionRatiosDiffer has no epsilon")
		}
		if !compactionRatiosDiffer(0.4, 0.39) {
			t.Error("compactionRatiosDiffer cannot see a real 0.01 change")
		}
	})

	t.Run("flag overrides", func(t *testing.T) {
		d := compactionFixtureDraft()
		d.FlagOverrides = []string{"compaction-threshold", "compaction-mode"}
		if !compactionRowFlagged(d, "compaction-threshold") {
			t.Error("a flagged key is not reported as flagged")
		}
		if !compactionRowFlagged(d, "compaction-mode") {
			t.Error("the second flagged key is not reported as flagged")
		}
		if compactionRowFlagged(d, "compaction-profile") {
			t.Error("an unflagged key is reported as flagged")
		}
		// The write-to row edits no key, so it can never carry the marker:
		// matching an empty key against an empty FlagOverrides entry would
		// stripe "[flag]" across it.
		if compactionRowFlagged(d, "") {
			t.Error("the keyless row reported itself flagged")
		}
		noFlags := compactionFixtureDraft()
		if compactionRowFlagged(noFlags, "compaction-threshold") {
			t.Error("a run with no flag overrides reported a flag")
		}
	})
}
