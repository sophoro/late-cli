// Package stall decides what to do about a child that has gone quiet. It is the
// judgement half of the liveness watchdog: internal/liveness answers "how long
// has this agent been silent, and about what", and Decide answers "so what" —
// nothing, a report, or a cancellation.
//
// The whole package is pure. No I/O, no globals, no goroutines, no clock read:
// Decide takes a liveness.Snapshot whose Quiet is already computed against the
// caller's clock, so a test can state a stall as a literal duration
// (12 * time.Hour) instead of orchestrating wall time or faking a scheduler.
// Policy.Now exists for the watchdog around it, which does need a clock to read
// snapshots and to arm its grace window; keeping it on the Policy means the
// config layer builds one object and hands it down. Decide never consults it,
// and a Policy with a nil Now decides correctly. That separation is what lets
// the destructive branch — "cancel a running subagent" — be reviewed and
// regression-tested as a table of inputs and outputs.
//
// The phase matters as much as the duration, which is why this is not a single
// threshold comparison. A child sitting in a provider stream that stopped
// sending bytes is stuck, and killing it is a recovery; a child parked on a tool
// approval prompt is not stuck at all; a child running `make test` with the
// output buffered is behaving normally. Only the first is a stall. So the phase
// picks WHICH ceiling applies, and one phase — "awaiting approval" — is capped
// at reporting and can never be stopped at any threshold, because killing a
// child for waiting on the user's consent would destroy work over a prompt that
// merely went unnoticed; the fix for that class is visibility, not cancellation.
//
// Thresholds are inclusive (Quiet >= threshold fires) and a threshold <= 0
// disables its own rule. The two properties are independent on purpose:
// switching the notice off must not switch the stop off with it.
package stall

import (
	"fmt"
	"strings"
	"time"

	"late/internal/liveness"
)

// Action is the watchdog's response to one snapshot. The values are ordered
// from least to most intrusive, which is also the order Decide considers them:
// a snapshot that qualifies for both is reported as ActionStop, because a
// notice about a stall we are able to end would be the same message twice, one
// tick earlier.
type Action int

const (
	// ActionNone: nothing to report and nothing to cancel. It is the answer
	// for a live agent, for an idle one, for an agent whose state is unknown,
	// and for a Policy with every threshold off — the last two because a
	// monitor that cannot tell what the child is doing has no business taking
	// a destructive action on it.
	ActionNone Action = iota

	// ActionNotice: say out loud that the child has been quiet for this long,
	// and leave it running. This is the only action an approval wait can ever
	// get, and it is the default ceiling until a stop threshold is crossed.
	ActionNotice

	// ActionStop: cancel the child and hand its partial output back to the
	// parent so the parent's turn can continue.
	ActionStop
)

// String names the action for log lines, terminal output and test failures.
// Without it, every one of those prints a bare 0, 1 or 2, which is exactly the
// kind of detail that makes an incident transcript unreadable.
func (a Action) String() string {
	switch a {
	case ActionNone:
		return "none"
	case ActionNotice:
		return "notice"
	case ActionStop:
		return "stop"
	default:
		return fmt.Sprintf("Action(%d)", int(a))
	}
}

// Phase vocabulary, as written by the tick sites in internal/orchestrator,
// internal/executor and the TUI approval middleware. They are unexported
// because they are this package's reading rules, not a shared type: call sites
// write plain strings where they know them (one of them carries a tool name),
// and liveness deliberately keeps phases as strings so a new phase needs no
// edit here. A phase this file has never heard of is still a phase with a
// timestamp on it, and falls into the model-silence class.
const (
	// phaseAwaitingApproval is the child parked in a confirmation prompt — the
	// only phase with a rule of its own.
	phaseAwaitingApproval = "awaiting approval"

	// phaseIdle is an agent between turns: quiet by definition, so silence in
	// this phase carries no information about a hang.
	phaseIdle = "idle"

	// phaseToolPrefix marks a tool call. It is matched as the bare prefix
	// "tool", not "tool ", on purpose: the executor writes "tool <name>"
	// before a call and "tool done <name>" after it, and both are the same
	// situation from the watchdog's side — the child's time is going into a
	// tool rather than into the model, so neither may be stopped on the
	// model's clock. The cost of the shorter prefix is that a hypothetical
	// phase such as "toolbox" would also read as tool-class; no such phase is
	// emitted, and misreading an unknown phase as tool-class would only ever
	// make Decide less eager to stop, never more.
	phaseToolPrefix = "tool"
)

// Policy holds the three silence ceilings, as durations, exactly as the config
// layer resolves them (see config.ResolveSubagentStall*WithEnv). Keeping them
// durations rather than seconds means the decision does no unit conversion and
// a test writes time.Minute without arithmetic.
//
// Each threshold disables its own rule when it is <= 0, and the three are
// independent: Notice == 0 silences the report while leaving both stops armed,
// which is a legitimate configuration for an operator who wants the recovery
// without the chatter.
type Policy struct {
	// Notice is how long a child may be quiet before it is reported. 0
	// disables noticing.
	Notice time.Duration

	// ModelStop is how long a child may be quiet while waiting on the model
	// (thinking, streaming, compacting, retrieving, or any phase not
	// recognised) before it is stopped. 0 disables stopping a model-silence
	// stall.
	ModelStop time.Duration

	// ToolStop is how long a child may be quiet with a tool call in flight
	// before it is stopped. 0 disables stopping a tool-in-flight stall, and 0
	// is the default: a tool with nothing to print for ten minutes is a build,
	// not a hang.
	ToolStop time.Duration

	// Now is the caller's clock, carried for the watchdog that reads snapshots
	// and arms its grace window. Decide does not read it — Quiet arrives
	// precomputed in the snapshot — so it may be nil wherever only the
	// decision is needed. A watchdog using it must fall back to time.Now when
	// it is nil, so a hand-built Policy is never a nil dereference.
	Now func() time.Time
}

// Enabled reports whether any threshold is armed. It lets a caller skip the
// whole watchdog cheaply — no tracker to attach, no ticker to start, no child
// to run behind a channel — so an operator who turns all three ceilings off
// pays nothing on the spawn path instead of paying for an idle poller that can
// only ever return ActionNone.
func (p Policy) Enabled() bool {
	return p.Notice > 0 || p.ModelStop > 0 || p.ToolStop > 0
}

// Decide turns one snapshot into an Action plus a human-readable reason. It is
// pure: no I/O, no globals, no clock read, and the same inputs always give the
// same outputs — which is what makes the whole rules table testable without a
// network, a TUI or a running child.
//
// The reason is empty exactly when the action is ActionNone; otherwise it is a
// short plain-printable-ASCII sentence naming the silence and the phase, safe
// to render in a terminal and to embed verbatim in a tool result.
//
// Rules, in this order:
//
//  1. "awaiting approval" is never stopped, whatever the thresholds and however
//     long the wait — the child is blocked on the user, so at most it is
//     noticed.
//  2. A "tool"-prefixed phase takes its stop ceiling from ToolStop, and that
//     rule is skipped entirely when ToolStop is 0 — it does NOT fall back to
//     ModelStop, because a tool's silence is not the model's silence.
//  3. Any other non-empty, non-idle phase takes its stop ceiling from
//     ModelStop, likewise skipped when ModelStop is 0.
//  4. Phase "idle" or "", or a Policy with all thresholds <= 0, acts never.
//  5. Comparisons are inclusive, and a stop is taken before a notice.
func (p Policy) Decide(snap liveness.Snapshot) (Action, string) {
	// A Snapshot from liveness never has a negative Quiet (the tracker clamps
	// a clock that ran backwards), but Snapshot is a plain struct any caller
	// can build, and a negative duration must not become a stall of enormous
	// length in a reason string.
	quiet := snap.Quiet
	if quiet < 0 {
		quiet = 0
	}

	// Rule 4, thresholds: nothing is armed, so nothing can fire. Checked
	// before the phase so a disabled policy reads as "not monitoring" rather
	// than as a decision about this particular child.
	if !p.Enabled() {
		return ActionNone, ""
	}

	// Rule 4, plus the unknown-state rule: "idle" is quiet by definition, and
	// an empty phase means we do not know what the child is doing. Neither is
	// evidence of a hang, and an unrecognised state is never a reason to kill
	// someone else's work.
	phase := snap.Phase
	if phase == "" || phase == phaseIdle {
		return ActionNone, ""
	}

	// Rule 1: approval is the one phase with a ceiling instead of a threshold.
	// There is deliberately no stop branch below it. A child in this phase is
	// waiting for a person to answer, and cancelling it would throw away a
	// turn because a prompt was not noticed — the right response to an
	// unnoticed prompt is to make it impossible to miss.
	if phase == phaseAwaitingApproval {
		if p.Notice > 0 && quiet >= p.Notice {
			return ActionNotice, fmt.Sprintf("waiting on user approval for %s; not stopping", quiet)
		}
		return ActionNone, ""
	}

	// Rules 2 and 3 differ only in which ceiling applies, so the class picks
	// the ceiling and the rest is shared. A disabled ceiling yields no stop,
	// never a fallback to the other class's ceiling.
	stop := p.ModelStop
	if isToolPhase(phase) {
		stop = p.ToolStop
	}

	// Rule 5: stop is considered first, so a snapshot past both thresholds
	// escalates instead of reporting and waiting a tick for the next one.
	if stop > 0 && quiet >= stop {
		return ActionStop, fmt.Sprintf("no sign of life for %s (phase: %s); stopping", quiet, phase)
	}

	// Rule 5: Notice == 0 disables reporting only. It is evaluated after the
	// stop above precisely so that turning the chatter off cannot turn the
	// recovery off.
	if p.Notice > 0 && quiet >= p.Notice {
		return ActionNotice, fmt.Sprintf("no sign of life for %s (phase: %s)", quiet, phase)
	}

	return ActionNone, ""
}

// isToolPhase reports whether the phase names a tool call rather than model
// work. See phaseToolPrefix for why the prefix is "tool" and not "tool ".
func isToolPhase(phase string) bool {
	return strings.HasPrefix(phase, phaseToolPrefix)
}
