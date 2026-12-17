package stall_test

// The whole point of internal/stall is that the destructive decision — "cancel
// a running subagent and hand its work back" — is a pure function of a
// snapshot, so it can be pinned as a table instead of reproduced with a hung
// provider and a stopwatch. These tests are therefore written against literal
// durations and literal phase strings, with no clock, no child and no sleep:
// nothing here could pass by being lucky about timing.
//
// Three invariants are pinned harder than the rest, because each one is a
// decision that was argued for rather than derived:
//
//   - an approval wait is never stopped at any duration (killing a child for
//     waiting on the user destroys work over a prompt that went unnoticed);
//   - a tool-in-flight phase is never stopped while ToolStop is 0, even though
//     ModelStop is armed — a silent 10-minute build is normal, and the tool
//     class must not inherit the model's ceiling;
//   - the ORDER of the rules is what makes both of those true, so the
//     classification cases sit in the same table as the duration cases, and a
//     refactor that reorders them fails a named case.

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"late/internal/liveness"
	"late/internal/stall"
)

// The phase literals this package's rules turn on, plus the two tool-shaped
// values the executor actually writes: before a call and after it.
const (
	approval     = "awaiting approval"
	toolBash     = "tool bash"
	toolDoneBash = "tool done bash"
)

// Durations used across the table and the sweeps. twelveHours is the one that
// matters most: it is how long a real user can leave an approval prompt or a
// long build unanswered, so every "must never stop" rule is asserted against it
// rather than against a token 2x the threshold.
const (
	second   = time.Second
	minute   = time.Minute
	nine     = 9 * time.Minute
	ten      = 10 * time.Minute
	fifteen  = 15 * time.Minute
	twenty   = 20 * time.Minute
	thirty   = 30 * time.Minute
	anHour   = time.Hour
	twelveH  = 12 * time.Hour
	plenty   = 1000 * time.Hour
	aNanosec = time.Nanosecond
)

// pol is shorthand for the three thresholds, so a case reads as its policy
// rather than as a struct literal.
func pol(notice, modelStop, toolStop time.Duration) stall.Policy {
	return stall.Policy{Notice: notice, ModelStop: modelStop, ToolStop: toolStop}
}

type decideCase struct {
	name  string
	phase string
	quiet time.Duration
	p     stall.Policy
	want  stall.Action
	// wantReason pins the exact reason text when non-empty. Every case whose
	// want is not ActionNone is additionally required to return a non-empty
	// reason, pinned or not.
	wantReason string
}

// decideCases is the rules table. The first block is the ordering: it passes
// only if the approval rule and the tool-vs-model classification are applied
// BEFORE any threshold comparison, which is exactly the behaviour a later
// refactor is most likely to break.
func decideCases() []decideCase {
	return []decideCase{
		// ---- rule order and phase classification --------------------------
		{
			name:       "approval outranks every armed threshold, at 12h",
			phase:      approval,
			quiet:      twelveH,
			p:          pol(minute, second, second),
			want:       stall.ActionNotice,
			wantReason: "waiting on user approval for 12h0m0s; not stopping",
		},
		{
			name:  "approval outranks an armed stop with the notice off",
			phase: approval,
			quiet: twelveH,
			p:     pol(0, second, second),
			want:  stall.ActionNone,
		},
		{
			name:  "a tool phase does not inherit the model ceiling",
			phase: toolBash,
			quiet: ten,
			p:     pol(minute, minute, anHour),
			want:  stall.ActionNotice,
		},
		{
			name:  "a done tool phase is still tool-class",
			phase: toolDoneBash,
			quiet: ten,
			p:     pol(minute, minute, anHour),
			want:  stall.ActionNotice,
		},
		{
			name:  "a done tool phase stops on the tool ceiling",
			phase: toolDoneBash,
			quiet: ten,
			p:     pol(minute, second, ten),
			want:  stall.ActionStop,
		},
		{
			name:       "a model phase stops on the model ceiling",
			phase:      "streaming",
			quiet:      fifteen,
			p:          pol(minute, fifteen, 0),
			want:       stall.ActionStop,
			wantReason: "no sign of life for 15m0s (phase: streaming); stopping",
		},

		// ---- rule 1: approval is noticed, never stopped --------------------
		{
			name:  "approval below the notice threshold is silent",
			phase: approval,
			quiet: 59 * second,
			p:     pol(minute, minute, minute),
			want:  stall.ActionNone,
		},
		{
			name:       "approval at the notice threshold is noticed",
			phase:      approval,
			quiet:      minute,
			p:          pol(minute, minute, minute),
			want:       stall.ActionNotice,
			wantReason: "waiting on user approval for 1m0s; not stopping",
		},
		{
			name:  "approval past the model ceiling is only noticed",
			phase: approval,
			quiet: ten,
			p:     pol(minute, ten, 0),
			want:  stall.ActionNotice,
		},

		// ---- rule 2: tool-in-flight ---------------------------------------
		{
			name:  "tool bash below ToolStop is noticed",
			phase: toolBash,
			quiet: nine,
			p:     pol(minute, second, ten),
			want:  stall.ActionNotice,
		},
		{
			name:  "tool bash at 12h with ToolStop off is never stopped",
			phase: toolBash,
			quiet: twelveH,
			p:     pol(2*minute, ten, 0),
			want:  stall.ActionNotice,
		},
		{
			name:  "tool bash at 12h with ToolStop and Notice off does nothing",
			phase: toolBash,
			quiet: twelveH,
			p:     pol(0, ten, 0),
			want:  stall.ActionNone,
		},
		{
			name:       "tool bash at ToolStop stops",
			phase:      toolBash,
			quiet:      ten,
			p:          pol(minute, 0, ten),
			want:       stall.ActionStop,
			wantReason: "no sign of life for 10m0s (phase: tool bash); stopping",
		},

		// ---- rule 3: model-silence phases ----------------------------------
		{
			name:  "thinking below ModelStop is noticed",
			phase: "thinking",
			quiet: ten,
			p:     pol(minute, anHour, 0),
			want:  stall.ActionNotice,
		},
		{
			name:  "compacting is a model-class phase",
			phase: "compacting",
			quiet: fifteen,
			p:     pol(minute, ten, 0),
			want:  stall.ActionStop,
		},
		{
			name:  "retrieving is a model-class phase",
			phase: "retrieving",
			quiet: fifteen,
			p:     pol(minute, ten, 0),
			want:  stall.ActionStop,
		},
		{
			name:  "an unknown phase is monitored, not ignored",
			phase: "vectorising index",
			quiet: fifteen,
			p:     pol(minute, ten, 0),
			want:  stall.ActionStop,
		},
		{
			name:  "an unknown phase below ModelStop is noticed",
			phase: "vectorising index",
			quiet: nine,
			p:     pol(minute, ten, 0),
			want:  stall.ActionNotice,
		},
		{
			name:  "a model phase with ModelStop off is only noticed",
			phase: "streaming",
			quiet: twelveH,
			p:     pol(2*minute, 0, ten),
			want:  stall.ActionNotice,
		},

		// ---- rule 4: idle, unknown state, and a disarmed policy ------------
		{
			name:  "idle never acts, however long",
			phase: "idle",
			quiet: plenty,
			p:     pol(aNanosec, aNanosec, aNanosec),
			want:  stall.ActionNone,
		},
		{
			name:  "an empty phase never acts, however long",
			phase: "",
			quiet: plenty,
			p:     pol(aNanosec, aNanosec, aNanosec),
			want:  stall.ActionNone,
		},
		{
			name:  "an empty phase never stops even with stops armed and no notice",
			phase: "",
			quiet: twelveH,
			p:     pol(0, aNanosec, aNanosec),
			want:  stall.ActionNone,
		},
		{
			name:  "the zero snapshot never acts",
			phase: "",
			quiet: 0,
			p:     pol(second, second, second),
			want:  stall.ActionNone,
		},
		{
			name:  "a policy with every threshold zero never acts",
			phase: "streaming",
			quiet: twelveH,
			p:     pol(0, 0, 0),
			want:  stall.ActionNone,
		},
		{
			name:  "negative thresholds are off, not always-on",
			phase: "streaming",
			quiet: twelveH,
			p:     pol(-minute, -minute, -minute),
			want:  stall.ActionNone,
		},

		// ---- rule 5: inclusivity, and stop beating notice ------------------
		{
			name:  "notice fires on exact equality",
			phase: "streaming",
			quiet: 2 * minute,
			p:     pol(2*minute, anHour, 0),
			want:  stall.ActionNotice,
		},
		{
			name:  "one nanosecond below the notice does nothing",
			phase: "streaming",
			quiet: 2*minute - aNanosec,
			p:     pol(2*minute, anHour, 0),
			want:  stall.ActionNone,
		},
		{
			name:  "model stop fires on exact equality",
			phase: "thinking",
			quiet: ten,
			p:     pol(minute, ten, 0),
			want:  stall.ActionStop,
		},
		{
			name:  "tool stop fires on exact equality",
			phase: toolBash,
			quiet: ten,
			p:     pol(minute, 0, ten),
			want:  stall.ActionStop,
		},
		{
			name:  "approval notices on exact equality",
			phase: approval,
			quiet: 2 * minute,
			p:     pol(2*minute, second, second),
			want:  stall.ActionNotice,
		},
		{
			name:  "one nanosecond below the tool stop notices instead",
			phase: toolBash,
			quiet: ten - aNanosec,
			p:     pol(minute, 0, ten),
			want:  stall.ActionNotice,
		},
		{
			name:  "stop beats notice on a model phase",
			phase: "streaming",
			quiet: anHour,
			p:     pol(minute, ten, 0),
			want:  stall.ActionStop,
		},
		{
			name:  "stop beats notice on a tool phase",
			phase: toolBash,
			quiet: anHour,
			p:     pol(minute, second, ten),
			want:  stall.ActionStop,
		},
		{
			name:  "a zero notice does not disable the model stop",
			phase: "thinking",
			quiet: twenty,
			p:     pol(0, ten, 0),
			want:  stall.ActionStop,
		},
		{
			name:  "a zero notice does not disable the tool stop",
			phase: toolBash,
			quiet: thirty,
			p:     pol(0, 0, ten),
			want:  stall.ActionStop,
		},
		{
			name:  "a zero notice below the model stop does nothing",
			phase: "thinking",
			quiet: nine,
			p:     pol(0, ten, 0),
			want:  stall.ActionNone,
		},
		{
			name:  "a negative quiet is not a stall",
			phase: "streaming",
			quiet: -anHour,
			p:     pol(second, second, second),
			want:  stall.ActionNone,
		},
	}
}

// Phases and durations for the exhaustive sweeps. Kept small on purpose: the
// point is the shape of the decision space, not its volume. "tool" and
// "toolbox" probe the prefix match, "awaiting approval " (trailing space) is
// NOT the special literal and must therefore fall through to the model class,
// and "some new phase" is the forward-compatibility case.
var (
	sweepPhases = []string{
		"", "idle", "thinking", "streaming", "compacting", "retrieving",
		toolBash, toolDoneBash, "tool", "toolbox", approval, "awaiting approval ",
		"some new phase",
	}
	sweepThresholds = []time.Duration{0, -minute, minute}
	sweepQuiets     = []time.Duration{0, 59 * second, minute, 2 * minute, anHour, twelveH}
)

// TestDecideTable is the rules table: one case per row of the policy, with the
// classification cases sitting next to the duration cases so a change in rule
// order shows up as a named failure rather than as a subtly wrong stop.
func TestDecideTable(t *testing.T) {
	for _, tc := range decideCases() {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := tc.p.Decide(liveness.Snapshot{Quiet: tc.quiet, Phase: tc.phase})

			if got != tc.want {
				t.Fatalf("Decide(%q, %v) with %+v = %v, want %v (reason %q)",
					tc.phase, tc.quiet, tc.p, got, tc.want, reason)
			}
			if tc.wantReason != "" && reason != tc.wantReason {
				t.Errorf("reason = %q, want %q", reason, tc.wantReason)
			}
			if tc.want == stall.ActionNone && reason != "" {
				t.Errorf("reason = %q, want empty for ActionNone", reason)
			}
			if tc.want != stall.ActionNone && reason == "" {
				t.Error("reason is empty for a non-None action; the caller has nothing to show")
			}
		})
	}
}

// TestApprovalIsNeverStoppedAtAnyDuration is the invariant behind the plan's
// decision 5: whatever the thresholds and however long the wait, an approval
// prompt must not cost the child its work. 12h and beyond is the case an
// operator left over a weekend actually hits, so it is asserted for every
// combination of thresholds, not just the plausible ones.
func TestApprovalIsNeverStoppedAtAnyDuration(t *testing.T) {
	waits := []time.Duration{0, second, minute, anHour, twelveH, 100 * anHour, plenty}
	for _, notice := range sweepThresholds {
		for _, modelStop := range sweepThresholds {
			for _, toolStop := range sweepThresholds {
				p := pol(notice, modelStop, toolStop)
				for _, quiet := range waits {
					got, reason := p.Decide(liveness.Snapshot{Quiet: quiet, Phase: approval})
					if got == stall.ActionStop {
						t.Errorf("approval wait of %v with %+v was STOPPED (reason %q)", quiet, p, reason)
					}
					if got == stall.ActionNotice && reason == "" {
						t.Errorf("approval wait of %v with %+v noticed with no reason", quiet, p)
					}
				}
			}
		}
	}
}

// TestToolStopZeroNeverStopsAToolPhase is decision 6: with the tool ceiling off
// (the default), a silent tool call is noticed at most — even at 12h, and even
// with the model ceiling armed, because the tool class must not fall back to
// it. "tool done <name>" is swept alongside, since the executor writes that
// value after a call returns and it names the same class of wait.
func TestToolStopZeroNeverStopsAToolPhase(t *testing.T) {
	phases := []string{toolBash, toolDoneBash, "tool make", "tool"}
	for _, phase := range phases {
		for _, quiet := range []time.Duration{minute, anHour, twelveH, 500 * anHour} {
			p := pol(2*minute, ten, 0)
			got, reason := p.Decide(liveness.Snapshot{Quiet: quiet, Phase: phase})
			if got == stall.ActionStop {
				t.Errorf("phase %q quiet %v with ToolStop=0 was STOPPED (reason %q)", phase, quiet, reason)
			}
			// Past the notice threshold the same snapshot must still be
			// reported — "not stopped" must not silently become "ignored".
			want := stall.ActionNone
			if quiet >= p.Notice {
				want = stall.ActionNotice
			}
			if got != want {
				t.Errorf("Decide(%q, %v) with %+v = %v, want %v (reason %q)", phase, quiet, p, got, want, reason)
			}
		}
	}
}

// TestZeroNoticeKeepsStopping pins that the three thresholds are independent:
// the report is a courtesy, the stop is the recovery, and muting one must not
// mute the other.
func TestZeroNoticeKeepsStopping(t *testing.T) {
	cases := []struct {
		phase string
		stop  time.Duration
		p     stall.Policy
	}{
		{"thinking", minute, pol(0, minute, 0)},
		{"streaming", minute, pol(0, minute, 0)},
		{toolBash, minute, pol(0, 0, minute)},
	}
	for _, tc := range cases {
		for _, quiet := range []time.Duration{tc.stop, tc.stop + second, twelveH} {
			got, reason := tc.p.Decide(liveness.Snapshot{Quiet: quiet, Phase: tc.phase})
			if got != stall.ActionStop {
				t.Errorf("Decide(%q, %v) with Notice=0 and %+v = %v, want %v (reason %q)",
					tc.phase, quiet, tc.p, got, stall.ActionStop, reason)
			}
		}
	}
}

// TestIdleAndEmptyPhasesNeverAct pins rule 4 and the unknown-state rule: idle
// is quiet by definition, and an empty phase means the tracker has nothing to
// say. Neither may escalate, and neither may even be reported — "no
// information" rendered as "quiet forever" trains the user to ignore the
// warning, and as an action it would stop a child whose state nobody knows.
func TestIdleAndEmptyPhasesNeverAct(t *testing.T) {
	for _, phase := range []string{"", "idle"} {
		for _, quiet := range []time.Duration{0, second, minute, anHour, twelveH, plenty} {
			p := pol(aNanosec, aNanosec, aNanosec)
			got, reason := p.Decide(liveness.Snapshot{Quiet: quiet, Phase: phase})
			if got != stall.ActionNone || reason != "" {
				t.Errorf("Decide(%q, %v) with %+v = (%v, %q), want (none, \"\")", phase, quiet, p, got, reason)
			}
		}
	}
}

// TestDisarmedPolicyNeverActs is the Enabled() contract from the other side: a
// policy nobody configured cannot intervene, whatever it is handed.
func TestDisarmedPolicyNeverActs(t *testing.T) {
	for _, p := range []stall.Policy{
		{},
		pol(0, 0, 0),
		pol(-anHour, -anHour, -anHour),
	} {
		if p.Enabled() {
			t.Errorf("Enabled() = true for %+v, want false", p)
		}
		for _, phase := range sweepPhases {
			for _, quiet := range sweepQuiets {
				if got, reason := p.Decide(liveness.Snapshot{Quiet: quiet, Phase: phase}); got != stall.ActionNone || reason != "" {
					t.Fatalf("Decide(%q, %v) with disarmed %+v = (%v, %q), want (none, \"\")",
						phase, quiet, p, got, reason)
				}
			}
		}
	}
}

// TestDecideSweepInvariants walks the whole phases x thresholds x durations
// grid and asserts the structural rules that must hold everywhere, so a rule
// added at the wrong place fails here even when no named case covers it.
func TestDecideSweepInvariants(t *testing.T) {
	for _, phase := range sweepPhases {
		for _, notice := range sweepThresholds {
			for _, modelStop := range sweepThresholds {
				for _, toolStop := range sweepThresholds {
					p := pol(notice, modelStop, toolStop)
					for _, quiet := range sweepQuiets {
						got, reason := p.Decide(liveness.Snapshot{Quiet: quiet, Phase: phase})
						label := fmt.Sprintf("phase %q quiet %v policy %+v", phase, quiet, p)

						if (reason != "") == (got == stall.ActionNone) {
							t.Errorf("%s: action %v with reason %q; a non-None action needs a reason, None needs none",
								label, got, reason)
						}
						assertPrintableASCII(t, label, reason)

						switch {
						case phase == approval:
							if got == stall.ActionStop {
								t.Errorf("%s: approval was stopped", label)
							}
						case phase == "" || phase == "idle":
							if got != stall.ActionNone {
								t.Errorf("%s: stateless/idle phase acted with %v", label, got)
							}
						case strings.HasPrefix(phase, "tool"):
							// The tool class never borrows ModelStop, so only
							// ToolStop can escalate it, and once it is reached
							// the escalation is mandatory.
							if toolStop <= 0 && got == stall.ActionStop {
								t.Errorf("%s: tool phase stopped with ToolStop disabled", label)
							}
							if toolStop > 0 && quiet >= toolStop && got != stall.ActionStop {
								t.Errorf("%s: quiet %v >= ToolStop %v but action was %v", label, quiet, toolStop, got)
							}
						default:
							if modelStop <= 0 && got == stall.ActionStop {
								t.Errorf("%s: model phase stopped with ModelStop disabled", label)
							}
							if modelStop > 0 && quiet >= modelStop && got != stall.ActionStop {
								t.Errorf("%s: quiet %v >= ModelStop %v but action was %v", label, quiet, modelStop, got)
							}
						}

						// Noticing is gated on the Notice threshold alone, for
						// every class including approval (whose reason wording
						// differs but whose gate does not).
						if got == stall.ActionNotice && notice <= 0 {
							t.Errorf("%s: noticed with Notice disabled", label)
						}
						if got == stall.ActionNotice && quiet < notice {
							t.Errorf("%s: noticed at %v, below the Notice threshold %v", label, quiet, notice)
						}
					}
				}
			}
		}
	}
}

// TestReasonsArePrintableASCII is a rendering constraint, not a style one: the
// reason is shown in the terminal and embedded verbatim in a tool result the
// model reads back, so an ellipsis, a middot or an em dash in it is mojibake
// waiting on some terminal somewhere.
func TestReasonsArePrintableASCII(t *testing.T) {
	for _, tc := range decideCases() {
		_, reason := tc.p.Decide(liveness.Snapshot{Quiet: tc.quiet, Phase: tc.phase})
		assertPrintableASCII(t, tc.name, reason)
	}
	for _, phase := range sweepPhases {
		for _, quiet := range sweepQuiets {
			for _, p := range []stall.Policy{
				pol(minute, minute, minute),
				pol(minute, 0, minute),
				pol(0, minute, 0),
			} {
				_, reason := p.Decide(liveness.Snapshot{Quiet: quiet, Phase: phase})
				assertPrintableASCII(t, fmt.Sprintf("phase %q quiet %v policy %+v", phase, quiet, p), reason)
			}
		}
	}
}

// TestReasonNamesTheSilenceAndThePhase keeps the reason informative rather than
// decorative: whoever reads it must be able to tell what the child was doing
// and for how long — the two things needed to decide whether to re-spawn it.
// Approval is exempt because its reason deliberately describes the user rather
// than repeating the phase name.
func TestReasonNamesTheSilenceAndThePhase(t *testing.T) {
	for _, tc := range decideCases() {
		if tc.want == stall.ActionNone || tc.phase == approval {
			continue
		}
		_, reason := tc.p.Decide(liveness.Snapshot{Quiet: tc.quiet, Phase: tc.phase})
		if want := tc.quiet.String(); !strings.Contains(reason, want) {
			t.Errorf("reason %q does not name the silence %v", reason, want)
		}
		if !strings.Contains(reason, tc.phase) {
			t.Errorf("reason %q does not name the phase %q", reason, tc.phase)
		}
	}
}

// TestDecideIgnoresThePolicyClock pins the purity claim: Decide reads nothing
// but the snapshot, so a nil Now must not panic and a Now pointing at 1970 must
// not change an answer. This is what lets the watchdog own the clock while the
// decision stays reproducible without one.
func TestDecideIgnoresThePolicyClock(t *testing.T) {
	base := pol(minute, ten, anHour)
	snap := liveness.Snapshot{Quiet: thirty, Phase: "streaming"}

	wantAction, wantReason := base.Decide(snap)
	if wantAction != stall.ActionStop {
		t.Fatalf("precondition: expected the armed ModelStop to fire, got %v", wantAction)
	}

	nilClock := base
	nilClock.Now = nil
	if gotAction, gotReason := nilClock.Decide(snap); gotAction != wantAction || gotReason != wantReason {
		t.Errorf("with Now=nil: (%v, %q), want (%v, %q)", gotAction, gotReason, wantAction, wantReason)
	}

	epoch := base
	epoch.Now = func() time.Time { return time.Unix(0, 0) }
	if gotAction, gotReason := epoch.Decide(snap); gotAction != wantAction || gotReason != wantReason {
		t.Errorf("with Now=epoch: (%v, %q), want (%v, %q)", gotAction, gotReason, wantAction, wantReason)
	}

	// And the answer must not drift between calls: no memo, no episode flag,
	// no notion of "already noticed" living on the Policy.
	for i := 0; i < 5; i++ {
		if gotAction, gotReason := base.Decide(snap); gotAction != wantAction || gotReason != wantReason {
			t.Fatalf("call %d returned (%v, %q), want (%v, %q)", i, gotAction, gotReason, wantAction, wantReason)
		}
	}
}

// TestDecideIsSafeFromManyGoroutines backs the "no globals" claim with the race
// detector: the watchdog calls Decide on a ticker while other goroutines tick
// the tracker, and one Policy is shared by every child.
func TestDecideIsSafeFromManyGoroutines(t *testing.T) {
	cases := decideCases()
	type verdict struct {
		action stall.Action
		reason string
	}
	want := make([]verdict, len(cases))
	for i, tc := range cases {
		want[i].action, want[i].reason = tc.p.Decide(liveness.Snapshot{Quiet: tc.quiet, Phase: tc.phase})
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i, tc := range cases {
				gotAction, gotReason := tc.p.Decide(liveness.Snapshot{Quiet: tc.quiet, Phase: tc.phase})
				if gotAction != want[i].action || gotReason != want[i].reason {
					t.Errorf("case %q gave (%v, %q), want (%v, %q)",
						tc.name, gotAction, gotReason, want[i].action, want[i].reason)
				}
			}
		}()
	}
	wg.Wait()
}

// TestEnabledIsAnyThresholdPositive pins the cheap skip a caller uses to avoid
// starting a watchdog at all. It is true when ANY threshold is armed, including
// the notice alone: a report-only configuration still needs the loop.
func TestEnabledIsAnyThresholdPositive(t *testing.T) {
	// A clock is not a threshold: a Policy that only knows how to tell the time
	// monitors nothing, and a caller must be able to skip the watchdog on that.
	clockOnly := stall.Policy{Now: time.Now}

	cases := []struct {
		p    stall.Policy
		want bool
	}{
		{pol(0, 0, 0), false},
		{pol(-minute, 0, 0), false},
		{pol(0, -minute, -minute), false},
		{clockOnly, false},
		{pol(minute, 0, 0), true},
		{pol(0, minute, 0), true},
		{pol(0, 0, minute), true},
		{pol(second, second, second), true},
	}
	for _, tc := range cases {
		if got := tc.p.Enabled(); got != tc.want {
			t.Errorf("Enabled() for %+v = %v, want %v", tc.p, got, tc.want)
		}
	}
}

// TestActionStringExistsForHumans keeps the diagnostic names stable: a log line
// reading "action 2" is worse than no reason at all.
func TestActionStringExistsForHumans(t *testing.T) {
	cases := []struct {
		a    stall.Action
		want string
	}{
		{stall.ActionNone, "none"},
		{stall.ActionNotice, "notice"},
		{stall.ActionStop, "stop"},
		{stall.Action(42), "Action(42)"},
	}
	for _, tc := range cases {
		if got := tc.a.String(); got != tc.want {
			t.Errorf("Action(%d).String() = %q, want %q", int(tc.a), got, tc.want)
		}
	}
}

// TestActionsAreOrderedByIntrusion pins the iota order, which is what lets
// Decide consider the escalation first and a caller compare actions at all.
func TestActionsAreOrderedByIntrusion(t *testing.T) {
	if !(stall.ActionNone < stall.ActionNotice && stall.ActionNotice < stall.ActionStop) {
		t.Error("Action constants must be ordered none < notice < stop; Decide and any caller comparing them relies on it")
	}
}

// assertPrintableASCII fails on any byte outside 0x20-0x7E. It checks BYTES,
// not runes, so a multi-byte typographic dash is caught by the same rule as a
// stray tab or control character.
func assertPrintableASCII(t *testing.T, label, s string) {
	t.Helper()
	for i := 0; i < len(s); i++ {
		if b := s[i]; b < 0x20 || b > 0x7E {
			t.Errorf("%s: reason byte %d is %#x, outside printable ASCII 0x20-0x7E (%q)", label, i, b, s)
		}
	}
}
