package compaction

// GateConfig carries the elide-decision safety semantics of the reference
// pipeline (jev-compaction pipeline.py GateConfig): the score under which a
// segment may be elided, the token floor under which gating is skipped
// entirely, the elide-fraction tripwire, and per-kind score floors.
//
// Apply it to a pipeline with ApplyGateConfig; a pipeline that never had a
// gate config applied runs on DefaultGateConfig.
type GateConfig struct {
	// KeepThreshold is the score strictly below which a segment is elided.
	// Applying a config with a value in (0, 1] makes it the relocation
	// threshold exactly as EnableRelocation would (whichever was set last
	// stays in force); 0 or an out-of-range value leaves the current
	// threshold untouched. Reference: keep_threshold=0.35.
	KeepThreshold float64
	// MinGateTokens is the estimated-token floor under which
	// CompactToolOutput skips scoring entirely and returns the input
	// unchanged: below it the scoring round trip costs more than any
	// possible elision saves. 0 disables the token gate. Reference:
	// min_gate_tokens=400.
	MinGateTokens int
	// MaxElideFraction is the tripwire: when the scorer wants to elide more
	// than this share of the output's tokens, the scorer is distrusted and
	// NOTHING is elided (the tripwire is recorded in the result and the
	// shadow log). Values outside (0, 1] fall back to the default; 1
	// effectively disables the tripwire. Reference: max_elide_fraction=0.7.
	MaxElideFraction float64
	// ProtectedKinds maps segment kinds to their own elision floor: a
	// segment of that kind is only elided below the floor, no matter its
	// score relative to KeepThreshold. nil means the reference defaults
	// (stacktrace and diff at 0.05); pass an empty non-nil map for no
	// protected kinds. Reference: protected_kinds={stacktrace,diff} at
	// protected_floor=0.05.
	ProtectedKinds map[SegmentKind]float64
	// Profile turns on profile-at-admission (reference GateConfig.profile):
	// every scored segment also gets the injection/type/role/lifetime
	// dimensions asked in the same request, records are stored with the
	// aggregated profile and extracted names, and pointers say what they
	// hide. Requires a scorer implementing Profiler (both
	// *DecisionClient and ScriptedScorer do); a scorer without one falls
	// back to keep-only scoring with a logged warning.
	Profile bool
	// InjectionThreshold is the injection probability at/above which a
	// profiled segment is relocated behind a quarantine pointer WHATEVER
	// its keep score (and whatever the tripwire decided — quarantine is a
	// different judgement). Values outside (0, 1] fall back to
	// DefaultInjectionThreshold. Reference: injection_threshold=0.8.
	InjectionThreshold float64
	// QuarantineRejected quarantines profiled segments the scoring service
	// refused to READ (the firewall verdict): content a scorer will not
	// read is where an injection hides. nil means the reference default
	// (true); point it at false to disable.
	QuarantineRejected *bool
	// ProtectedRoles lists role names whose segments are never elided
	// (floor pinned to 0 — never strictly below). A quarantine still
	// applies: protection is about scoring, quarantine is about safety.
	// Reference: protected_roles=∅.
	ProtectedRoles []string
	// GateOn selects what the elide threshold compares against when
	// profiling: "keep" (or "") for the keep question, or
	// "role:<name>" for that role's probability — the reference's measured
	// biggest loss reduction (gating on change_site probability cut
	// later-edited-code loss 14%→9% at equal savings). Any other value
	// clamps to "keep"; "role:<name>" additionally requires Profile.
	GateOn string
	// Thresholds overrides KeepThreshold per source: keys are
	// "tool:<name>" (all segments of that tool's results) or
	// "tool:<name>/<kind>" (one segment kind of that tool); the most
	// specific key wins, unlisted sources keep the global threshold.
	// Reference: GateConfig.thresholds, fit by jevctx.calibrate (P5).
	// Values clamped to [0,1]. Admission path only — the history walk
	// keeps the flat resolved threshold, matching the reference, whose
	// threshold_for is consulted only by admit().
	Thresholds map[string]float64
}

// Reference-parity gate defaults (jev-compaction pipeline.py).
const (
	// DefaultMinGateTokens is the token floor under which gating is skipped:
	// the round trip costs more than elision could save.
	DefaultMinGateTokens = 400
	// DefaultMaxElideFraction is the tripwire fraction: past it the scorer
	// is distrusted and nothing is elided.
	DefaultMaxElideFraction = 0.7
	// DefaultProtectedFloor is the score floor for protected kinds:
	// stacktrace and diff segments are elided only below it.
	DefaultProtectedFloor = 0.05
	// DefaultInjectionThreshold is the injection probability at/above
	// which a profiled segment is quarantined (profile.py
	// injection_threshold=0.8: their eval caught 17/18 planted injections
	// with 0 false positives across 2,499 real segments).
	DefaultInjectionThreshold = 0.8
)

// TripwireMaxElideFraction is the CompactResult.Tripwire value recorded when
// the max-elide-fraction tripwire fired (everything kept).
const TripwireMaxElideFraction = "max_elide_fraction"

// TripwireAction is the shadow-log action recorded on a tripwire entry.
const TripwireAction = "tripwire"

// unelidableScore is the score ceiling that marks an item unelidable: the
// protected origins' minimum effective score (protectedScore clamps their
// items' scores up to it) and the scorer's fail-open keep score are both
// exactly it. Scores live in [0, 1], so an item at the ceiling can never sit
// strictly below an elide floor in [0, 1] — no gate setting can elide it.
// AtomicDecisionScores extends that guarantee to cut paragraphs: a group
// with one sibling at the ceiling is pinned to keep.
const unelidableScore = 1.0

// OriginSourceSkillTool is the Origin.Source of records relocated from
// activate_skill tool results ("tool:activate_skill") — and the origin whose
// tool results are protected from elision altogether: activate_skill's
// output IS the skill's instructions, the guidance the agent was told to
// follow. Eliding it would silently strip what the agent believes it must
// do, with nothing left in context to say so. See protectedScore.
const OriginSourceSkillTool = OriginSourceToolPrefix + "activate_skill"

// SkillToolName is the registry name of the skill-activation tool whose
// results are protected from elision.
const SkillToolName = "activate_skill"

// protectedOrigins maps the Origin.Source values whose content must never be
// elided to the minimum effective score their items may carry. The floor is
// unelidableScore (1.0): a score clamped up to it can never sit strictly
// below any keep threshold in (0, 1], so the item is unelidable at any gate
// setting — and AtomicDecisionScores pins a cut paragraph containing such a
// sibling to keep as well.
var protectedOrigins = map[string]float64{
	OriginSourceSkillTool: unelidableScore,
}

// originScoreFloor returns the minimum effective score for items originating
// from source, and whether such a floor applies at all. Only protected
// origins carry one.
func originScoreFloor(source string) (float64, bool) {
	f, ok := protectedOrigins[source]
	return f, ok
}

// protectedScore raises score to the origin's score floor when one applies:
// a tool result produced by an activate_skill call is reported as fully
// essential no matter what the scorer answered, so no gate setting can elide
// it. Sources without a floor pass the score through unchanged.
func protectedScore(source string, score float64) float64 {
	if f, ok := originScoreFloor(source); ok && score < f {
		return f
	}
	return score
}

// ProtectedTool reports whether toolName's results must never be elided:
// the gate clamps their scores up to the origin's floor (1.0 for
// activate_skill), making them unelidable at any threshold. The history walk
// uses it to skip a tool message whose originating call was activate_skill
// before it is ever segmented or scored.
func ProtectedTool(toolName string) bool {
	_, ok := originScoreFloor(OriginSourceToolPrefix + toolName)
	return ok
}

// GateFloorFor returns the score under which a segment of kind may be
// elided given a GateConfig: the protected floor when the kind has one,
// else the config's KeepThreshold. It is the floor resolution the history
// walk (session.CompactContext with a non-nil gate) applies per segment,
// the package-level form of resolvedGate.floor for callers that hold the
// config directly. A pipeline's effective keep threshold can differ from
// the applied config's when EnableRelocation ran last, so pass a config
// whose KeepThreshold is already the resolved threshold — main.go builds
// the walk gate with exactly the resolved compaction threshold.
func GateFloorFor(gate GateConfig, kind SegmentKind) float64 {
	if f, ok := gate.ProtectedKinds[kind]; ok {
		return f
	}
	return gate.KeepThreshold
}

// DefaultGateConfig returns the reference-parity gate configuration.
func DefaultGateConfig() GateConfig {
	return GateConfig{
		KeepThreshold:    DefaultRelocationThreshold,
		MinGateTokens:    DefaultMinGateTokens,
		MaxElideFraction: DefaultMaxElideFraction,
		ProtectedKinds: map[SegmentKind]float64{
			KindStacktrace: DefaultProtectedFloor,
			KindDiff:       DefaultProtectedFloor,
		},
		// Profile defaults OFF (the reference's staged rollout: profile=False
		// until explicitly turned on); the injection threshold is still
		// populated so an enabled Profile reads sane defaults without
		// re-checking zero values everywhere.
		Profile:            false,
		InjectionThreshold: DefaultInjectionThreshold,
		QuarantineRejected: nil, // nil = the reference default (true)
		GateOn:             "keep",
	}
}

// clamped normalizes cfg the way the config resolvers do: out-of-range
// values fall back to safe behavior instead of eliding everything or
// nothing by accident. KeepThreshold outside (0, 1] becomes 0 — "unset", the
// armed relocation threshold stays in force. MaxElideFraction outside (0, 1]
// falls back to DefaultMaxElideFraction. A negative MinGateTokens becomes 0
// (the token gate is a floor, never a mandate). A nil ProtectedKinds map
// means the reference defaults; per-kind floors are clamped into [0, 1].
func (g GateConfig) clamped() GateConfig {
	out := g
	if out.KeepThreshold <= 0 || out.KeepThreshold > 1 {
		out.KeepThreshold = 0
	}
	if out.MaxElideFraction <= 0 || out.MaxElideFraction > 1 {
		out.MaxElideFraction = DefaultMaxElideFraction
	}
	if out.MinGateTokens < 0 {
		out.MinGateTokens = 0
	}
	if out.ProtectedKinds == nil {
		out.ProtectedKinds = DefaultGateConfig().ProtectedKinds
	} else {
		floors := make(map[SegmentKind]float64, len(out.ProtectedKinds))
		for kind, floor := range out.ProtectedKinds {
			if floor < 0 {
				floor = 0
			}
			if floor > 1 {
				floor = 1
			}
			floors[kind] = floor
		}
		out.ProtectedKinds = floors
	}
	// Profiling knobs. An out-of-range injection threshold falls back to
	// the reference default; GateOn only honors "keep" or a valid
	// "role:<known role>" WITH Profile on (the reference raises otherwise —
	// clamping matches this port's warn-and-continue convention).
	if out.InjectionThreshold <= 0 || out.InjectionThreshold > 1 {
		out.InjectionThreshold = DefaultInjectionThreshold
	}
	if !out.Profile || out.GateOn == "" || !IsValidGateOn(out.GateOn) {
		out.GateOn = "keep"
	}
	roles := make([]string, len(out.ProtectedRoles))
	copy(roles, out.ProtectedRoles)
	out.ProtectedRoles = roles
	if out.Thresholds != nil {
		thr := make(map[string]float64, len(out.Thresholds))
		for k, v := range out.Thresholds {
			if v < 0 {
				v = 0
			}
			if v > 1 {
				v = 1
			}
			thr[k] = v
		}
		out.Thresholds = thr
	}
	return out
}

// resolvedGate is the gate as it applies at decision time: the stored (or
// default) config plus the keep threshold actually in force — the relocation
// threshold set by ApplyGateConfig or EnableRelocation, whichever last.
type resolvedGate struct {
	cfg  GateConfig
	keep float64
}

// floor returns the score under which a segment of kind from origin source
// may be elided: the protected-kind floor when the kind has one (the
// reference checks protected kinds FIRST), else the most specific entry of
// the per-source Thresholds map ("source/kind" wins over "source"), else
// the resolved keep threshold.
func (g resolvedGate) floor(source string, kind SegmentKind) float64 {
	if f, ok := g.cfg.ProtectedKinds[kind]; ok {
		return f
	}
	if len(g.cfg.Thresholds) > 0 {
		if t, ok := g.cfg.Thresholds[source+"/"+string(kind)]; ok {
			return t
		}
		if t, ok := g.cfg.Thresholds[source]; ok {
			return t
		}
	}
	return g.keep
}

// roleProtectedFloor returns 0 (never elided) when the profiled role is on
// the protected list, and ok=false when it is not (caller keeps the kind/
// keep floor).
func (g resolvedGate) roleProtectedFloor(role string) (float64, bool) {
	for _, r := range g.cfg.ProtectedRoles {
		if r == role {
			return 0, true
		}
	}
	return 0, false
}

// gateScoreFor resolves the score the threshold compares against for one
// profiled segment (GateScore against the configured gate_on).
func (g resolvedGate) gateScoreFor(p Profile) float64 {
	return GateScore(p, g.cfg.GateOn)
}

// quarantined reports the SAFETY relocation verdict for one profile
// (reference pipeline.admit quarantine[]): injection at/above the
// threshold, or the firewall refused to read the item while
// quarantine_rejected is on. Independent of the keep score and never
// undone by the tripwire.
func (g resolvedGate) quarantined(p Profile) bool {
	t := g.cfg.InjectionThreshold
	if t <= 0 || t > 1 {
		t = DefaultInjectionThreshold
	}
	if p.Injection >= t && t > 0 {
		return true
	}
	if p.Rejected && (g.cfg.QuarantineRejected == nil || *g.cfg.QuarantineRejected) {
		return true
	}
	return false
}

// resolveGate snapshots the effective gate configuration. Safe for
// concurrent use (one pipeline is shared by every agent's tool calls).
func (p *Pipeline) resolveGate() resolvedGate {
	if p == nil {
		return resolvedGate{cfg: DefaultGateConfig(), keep: DefaultRelocationThreshold}
	}
	p.relocMu.Lock()
	defer p.relocMu.Unlock()
	return p.resolveGateLocked()
}

// resolveGateLocked is resolveGate without the lock; callers hold relocMu.
func (p *Pipeline) resolveGateLocked() resolvedGate {
	cfg := DefaultGateConfig()
	if p.gateSet {
		cfg = p.gate
	}
	return resolvedGate{cfg: cfg, keep: p.threshold}
}

// minGateTokens returns the token floor under which CompactToolOutput skips
// scoring (0 disables the gate). A pipeline without an applied gate config
// runs on the reference default.
func (p *Pipeline) minGateTokens() int {
	if p == nil {
		return 0
	}
	p.relocMu.Lock()
	defer p.relocMu.Unlock()
	if p.gateSet {
		return p.gate.MinGateTokens
	}
	return DefaultGateConfig().MinGateTokens
}

// ApplyGateConfig stores cfg as the pipeline's gate configuration, replacing
// any previous one (a partial struct replaces the whole gate; base partial
// overrides on DefaultGateConfig). A positive KeepThreshold in (0, 1] also
// becomes the relocation threshold, exactly as EnableRelocation would set
// it — whichever of the two was applied last stays in force, so the
// -compaction-threshold flag keeps precedence by being applied after the
// gate. Out-of-range values are clamped (see GateConfig.clamped). Safe for
// concurrent use; a nil pipeline is a no-op.
func (p *Pipeline) ApplyGateConfig(cfg GateConfig) {
	if p == nil {
		return
	}
	g := cfg.clamped()
	p.relocMu.Lock()
	p.gate = g
	p.gateSet = true
	if g.KeepThreshold > 0 {
		p.threshold = g.KeepThreshold
	}
	p.relocMu.Unlock()
	// The threshold in force just changed (and possibly the mode's elision
	// behaviour): push the new snapshot so a status bar shows what is
	// actually applied. Unlocking first is required, not stylistic —
	// Status takes relocMu, and the sink may call back in
	// (publishStatus calls with no lock held).
	p.publishStatus()
}

// logTripwire records one tripwire entry in the shadow log: the scorer
// wanted to elide past MaxElideFraction, so nothing was elided. Append
// failures are ignored — logging must not be able to break compaction, and
// the tripwire has already done its job by the time this runs.
//
// declined carries the ShadowEntry.Declined reason (see MeasureToolResult): a
// declined pass logged the override it *would* have made. Empty means the
// tripwire actually fired. The record is otherwise identical either way, so
// -check-compaction sees one tripwire line per overriding pass no matter
// which mode produced it.
func (p *Pipeline) logTripwire(taskHash string, totalTokens int, declined string) {
	if p == nil || p.shadow == nil {
		return
	}
	_ = p.shadow.Append(ShadowEntry{
		TS:       p.now(),
		TaskHash: taskHash,
		Tokens:   totalTokens,
		Type:     EntryTypeTripwire,
		Action:   TripwireAction,
		Declined: declined,
	})
}
