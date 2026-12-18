package compaction

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"late/internal/common"
)

// Scorer is the batch-scoring interface the Pipeline consumes: score one
// batch of items against one ongoing task. *DecisionClient (the System One
// backend client) is the production implementation; compaction.ScriptedScorer
// is the deterministic offline one (compaction-backend "offline" — demos and
// tests only). The same method set is session.HistoryScorer's, so a pipeline
// scores both the tool-output path and full-history compaction.
type Scorer interface {
	ScoreBatch(ctx context.Context, task string, items map[string]Item) (map[string]float64, error)
}

// The production scoring client is the reference Scorer.
var _ Scorer = (*DecisionClient)(nil)

// Pipeline ties segmentation, scoring, and the shadow log together for the
// tool layer. Stage 1 (shadow-only) is ScoreToolOutput: it records decisions
// and returns scores without ever mutating agent behavior. Stage 2
// (relocation, armed with EnableRelocation) additionally elides low-scoring
// segments from tool results and stores their originals for the expand tool.
type Pipeline struct {
	// client scores every segment batch. Held as the Scorer interface, not
	// the concrete *DecisionClient, so the deterministic offline scorer
	// (NewOfflinePipeline) can drive the same pipeline without HTTP.
	client      Scorer
	shadow      *ShadowLog
	maxSegChars int
	// now is the clock for shadow-log timestamps; a var solely for tests.
	now func() time.Time
	// backendName is the resolved backend's stable name ("typesafe",
	// "openrouter", "gateway") or OfflineBackendName, set by the two named
	// constructors. Written once at construction and read only by Status, so
	// it needs no lock; pipelines built straight from a scorer (tests, the
	// preflight) have no name and report "".
	backendName string
	// backendModel is the resolved backend's decisions model id — the exact
	// string the request bytes carry — set by NewPipeline only.
	// NewOfflinePipeline and NewStalePipeline leave it "" because neither has
	// a scorer model to report. Like backendName it is written once at
	// construction and read only by Status, so it needs no lock.
	backendModel string

	// Relocation state (stage 2). relocMu guards the armed store, the
	// elision threshold, and the gate configuration: one pipeline is shared
	// by the root agent and every subagent, whose tool calls run
	// concurrently. The elide-id counter lives in the Store itself so the
	// session's history compaction shares the same id space (Store.NextID).
	//
	// gate/gateSet hold the GateConfig applied via ApplyGateConfig; unset,
	// the pipeline runs on DefaultGateConfig (see gate.go).
	relocMu   sync.Mutex
	reloc     *Store
	threshold float64
	gate      GateConfig
	gateSet   bool

	// Auth-poison state (the reference's JevAuthError policy): the moment
	// scoring sees an auth-class error (401/403) the pipeline disables
	// scoring for the rest of the session — a bad key will not heal — and
	// emits ONE clear warning no matter how many tool calls trip over it
	// (the sync.Once-style guard: authMu guards dead/reason/warned, so
	// concurrent first failures produce exactly one note). warnTo is where
	// that note goes; os.Stderr in production, swappable in tests.
	authMu     sync.Mutex
	authDead   bool
	authReason string
	authWarned bool
	warnTo     io.Writer

	// warnFn, when installed, receives the same one-time auth warning
	// INSTEAD of warnTo: the TUI wiring installs it (SetWarningSink) so a
	// mid-session poisoning surfaces as a toast instead of a raw stderr
	// write painting over the alt-screen. nil (the default, and every
	// headless/CLI flow) keeps the warnTo behavior.
	warnFn func(msg string)

	// Status sink: statusFn receives an immutable PipelineStatus snapshot
	// whenever live compaction state changes (auth-poison, relocation
	// armed, gate applied) so the TUI can render it without ever calling
	// into the scoring path. statusMu guards ONLY statusFn — the snapshot
	// itself is read through the existing accessors — so there is no lock
	// ordering between the sink and authMu/relocMu to get wrong. The
	// invariant (see publishStatus): statusFn is copied under statusMu and
	// always invoked with NO lock held.
	statusMu sync.Mutex
	statusFn func(PipelineStatus)
	admitFn  func(AdmissionEvent)

	// profileWarned guards the one-time warning for "the gate asked for
	// profiling but this scorer cannot profile" (a keep-only fallback).
	profileWarned atomic.Bool

	// supMu guards supIndex, the per-session supersession index (P3).
	// Lazily built on the first observed call; the executor feeds every
	// tool call of every agent through ObserveToolCall.
	supMu    sync.Mutex
	supIndex *SupersessionIndex
}

// PipelineOptions tunes the pipeline; zero values are production defaults.
type PipelineOptions struct {
	// MaxSegChars caps one segment's size in bytes (DefaultMaxSegChars when
	// 0 or negative).
	MaxSegChars int
	// HTTPClient overrides the decision client's transport (tests inject
	// fast/recorded transports here). Nil uses the stdlib default with a
	// 30s per-attempt timeout. Only read by NewPipeline (the offline
	// pipeline never sends requests).
	HTTPClient *http.Client
	// Shadow is the shadow log for NewOfflinePipeline, which has no backend
	// parameter to hang one on. NewPipeline takes its shadow as its own
	// third argument and ignores this field; nil (the zero value) disables
	// logging exactly as online.
	Shadow *ShadowLog
}

// NewPipeline builds a shadow-only scoring pipeline. backend must be ready
// to call (ResolveBackend fills in the gateway's URL); apiKey overrides
// backend.APIKey when non-empty. shadow may be nil, which disables logging
// (scores still flow — useful for dry runs).
func NewPipeline(backend ResolvedBackend, apiKey string, shadow *ShadowLog, opts PipelineOptions) *Pipeline {
	c := NewDecisionClient(backend, apiKey)
	if opts.HTTPClient != nil {
		c.http = opts.HTTPClient
	}
	p := newPipelineWithScorer(c, shadow, opts.MaxSegChars)
	// The resolved name is what the status bar shows ("typesafe",
	// "openrouter", "gateway"); ResolveBackend always fills it in, and the
	// chip treats "" as "no named backend" rather than guessing.
	p.backendName = backend.Backend.Name
	// The model id is retained alongside the name so the footer and the
	// editor can show WHICH model is live; ResolveBackend already applied any
	// compaction-model / JEV_MODEL pin here, so this is the pinned value.
	p.backendModel = backend.Backend.Model
	return p
}

// newPipelineWithScorer is the shared constructor: one Scorer behind a
// pipeline with the default segment cap and clock. maxSegChars <= 0 means
// DefaultMaxSegChars.
func newPipelineWithScorer(scorer Scorer, shadow *ShadowLog, maxSegChars int) *Pipeline {
	max := maxSegChars
	if max <= 0 {
		max = DefaultMaxSegChars
	}
	return &Pipeline{client: scorer, shadow: shadow, maxSegChars: max, now: time.Now, warnTo: os.Stderr}
}

// StaleBackendName is the compaction-backend value that selects judge-free
// supersession and stale-after-edit compaction without any scoring backend.
const StaleBackendName = "stale"

// NewStalePipeline builds a Pipeline configured for judge-free ("stale")
// compaction: tool-output admission passes through untouched, ObserveToolCall
// builds supersession + stale relations and Action Memory records, and
// history compaction elides only outdated outputs (plus prior reasoning and
// old write args) without consulting any scorer.
func NewStalePipeline(opts PipelineOptions) *Pipeline {
	p := newPipelineWithScorer(nil, opts.Shadow, opts.MaxSegChars)
	p.backendName = StaleBackendName
	return p
}

// IsStaleOnly reports whether p runs in judge-free ("stale") mode without a
// scoring client.
func (p *Pipeline) IsStaleOnly() bool {
	return p != nil && p.backendName == StaleBackendName && p.client == nil
}

// noteAuthFailure records an auth rejection: compaction scoring is disabled
// for the rest of the session (the reference's JevAuthError policy — a bad
// or missing key will not heal within the session), and one clear warning is
// emitted, exactly once. The decision client poisons itself the same way;
// this is the pipeline-side half so the tool path stops calling entirely.
func (p *Pipeline) noteAuthFailure(reason string) {
	if p == nil {
		return
	}
	p.authMu.Lock()
	if p.authDead {
		// Already poisoned: no second warning, no second status push.
		p.authMu.Unlock()
		return
	}
	p.authDead = true
	p.authReason = reason
	if !p.authWarned {
		p.authWarned = true
		// Live-console surface: the installed warning sink (TUI toast) when
		// present, the warnTo writer (os.Stderr) otherwise — the exact
		// pre-sink behavior for headless flows and tests.
		if p.warnFn != nil {
			p.warnFn(fmt.Sprintf("Warning: compaction scoring disabled for this session (%v)\n", reason))
		} else {
			fmt.Fprintf(p.warnTo, "Warning: compaction scoring disabled for this session (%v)\n", reason)
		}
		// Durable record of the poisoning (the warning is ephemeral):
		// best-effort, never fails the pipeline.
		common.LogErrorf("compaction", "scoring disabled for this session (auth): %v", reason)
	}
	p.authMu.Unlock()
	// The warning is one-shot; the STATE is permanent. Push it after the
	// transition into poison so a status bar can show "fail-open" for the
	// rest of the session instead of letting the toast expire unnoticed
	// (publishStatus calls with NO lock held — see its contract).
	p.publishStatus()
}

// SetWarningSink installs fn as the live-console surface for the pipeline's
// one-time auth-poison warning: noteAuthFailure routes its note to fn instead
// of warnTo (os.Stderr), so a TUI session can surface the warning as a toast
// without raw text painting over the alt-screen. Passing nil removes the sink
// and restores the stderr fallback. The main() wiring installs it together
// with the retrieval-skip warning's diagSink; the -check-compaction
// preflight and every headless flow run with no sink installed and keep the
// stderr behavior.
func (p *Pipeline) SetWarningSink(fn func(msg string)) {
	p.authMu.Lock()
	defer p.authMu.Unlock()
	p.warnFn = fn
}

// DisableAuth is noteAuthFailure's exported form, for the Step 16 startup
// probe: the probe scores on its own throwaway client, so a typed auth
// rejection there would otherwise reach the live pipeline's client only on
// its first real scoring call. Calling this with the probe's reason applies
// the exact same session-disable + one-warning policy a live rejection takes
// (the reference's JevAuthError policy), before the first tool call can burn
// a doomed request. A nil pipeline is a no-op.
func (p *Pipeline) DisableAuth(reason string) {
	p.noteAuthFailure(reason)
}

// authDisabled reports whether scoring was disabled by an auth rejection,
// together with the reason recorded when it happened.
func (p *Pipeline) authDisabled() (bool, string) {
	if p == nil {
		return false, ""
	}
	p.authMu.Lock()
	defer p.authMu.Unlock()
	return p.authDead, p.authReason
}

// noteProfileUnavailable warns exactly once that the gate asked for
// profiling but the installed scorer cannot answer the extra dimensions:
// scoring falls back to the keep-only question (everything still works —
// profiles, quarantine, and profile-tagged pointers stay dark).
func (p *Pipeline) noteProfileUnavailable() {
	if p == nil || p.profileWarned.Swap(true) {
		return
	}
	msg := "Warning: compaction profiling requested, but the scoring backend does not implement the profile questions; scoring continues keep-only\n"
	p.authMu.Lock()
	warnFn := p.warnFn
	warnTo := p.warnTo
	p.authMu.Unlock()
	if warnFn != nil {
		warnFn(msg)
	} else if warnTo != nil {
		fmt.Fprint(warnTo, msg)
	}
	common.LogErrorf("compaction", "profile gate on but scorer implements no Profiler; keep-only fallback")
}

// PipelineStatus is an immutable snapshot of the pipeline's live compaction
// state, built for the TUI status bar. It carries no locks and no pointers.
//
// Like the shadow log's SessionTally it is O(1) and safe from a render path
// in the sense of doing no I/O — but it DOES take the pipeline's short-lived
// state mutexes, so a 60 fps view should render a copy pushed to it (via
// SetStatusSink), not call this every frame.
type PipelineStatus struct {
	// Backend is the resolved backend name; "" when the scorer has no name
	// (a pipeline built straight from a scorer, e.g. in tests).
	Backend string
	// RelocationArmed is stage 2's armed state (EnableRelocation with a
	// non-nil store): true means elision is live, false means shadow-only.
	RelocationArmed bool
	// Threshold is the score floor in force — the relocation threshold,
	// 0 while relocation was never armed.
	Threshold float64
	// AuthDisabled is the auth-poison verdict: scoring is off for the rest
	// of the session, so compaction silently fails open.
	AuthDisabled bool
	// AuthReason is the rejection recorded with the poison, "" unless
	// AuthDisabled.
	AuthReason string
	// BackendDown reports that the decision client tripped its unavailable
	// flag (an auth rejection seen on a direct scoring call). A scorer that
	// is not a *DecisionClient — the offline ScriptedScorer — cannot go
	// down and reports false.
	BackendDown bool
	// ShadowPath is the shadow log's path; "" when shadow logging is
	// disabled.
	ShadowPath string
	// Model is the decisions model id in force for this pipeline; "" when
	// the pipeline has no scorer model (offline or stale mode, or a pipeline
	// built straight from a scorer, e.g. in tests). It exists so the footer
	// and the editor report the id the request bytes actually send instead
	// of disagreeing with them.
	Model string
}

// Status snapshots the pipeline's live compaction state. It reads only
// through the accessors that already own the state's locks (authDisabled,
// relocationArmed), plus the immutable backendName and backendModel, the
// shadow log's path, and the decision client's atomic unavailable flag — so
// it is safe to call concurrently with scoring, and never blocks on the
// network. A nil pipeline reports the zero status.
func (p *Pipeline) Status() PipelineStatus {
	if p == nil {
		return PipelineStatus{}
	}
	dead, reason := p.authDisabled()
	store, threshold := p.relocationArmed()
	st := PipelineStatus{
		Backend:         p.backendName,
		RelocationArmed: store != nil,
		Threshold:       threshold,
		AuthDisabled:    dead,
		AuthReason:      reason,
		Model:           p.backendModel,
	}
	if dc, ok := p.client.(*DecisionClient); ok {
		st.BackendDown = dc.Unavailable()
	}
	if p.shadow != nil {
		st.ShadowPath = p.shadow.Path()
	}
	return st
}

// SetStatusSink installs fn to receive a PipelineStatus snapshot whenever
// live compaction state changes, and nil removes it. The sink is called on
// the goroutine that changed the state (a scoring call, an EnableRelocation,
// a gate apply), always with no pipeline lock held — see publishStatus — so
// a sink may call back into Status or Send a UI message freely.
//
// Installing a sink does NOT emit: a poison applied before the sink existed
// (the startup auth probe) would otherwise be missed exactly as the
// one-time warning is, so callers push the current Status() themselves right
// after wiring.
func (p *Pipeline) SetStatusSink(fn func(PipelineStatus)) {
	if p == nil {
		return
	}
	p.statusMu.Lock()
	defer p.statusMu.Unlock()
	p.statusFn = fn
}

// publishStatus pushes a fresh snapshot to the installed status sink, if any.
//
// LOCK DISCIPLINE (the noteProfileUnavailable precedent, and load-bearing):
// the snapshot is built first, fn is copied under statusMu, and fn is called
// AFTER unlocking. Never call a sink while holding statusMu, authMu or
// relocMu — the real sink (main.go's TUI push) calls back into Status and
// into p.Send, so emitting under a lock self-deadlocks. Emission is
// best-effort: it cannot change a caller's error path or return values.
func (p *Pipeline) publishStatus() {
	if p == nil {
		return
	}
	st := p.Status()
	p.statusMu.Lock()
	fn := p.statusFn
	p.statusMu.Unlock()
	if fn != nil {
		fn(st)
	}
}

// AdmissionEvent summarizes one completed tool-result admission pass
// (CompactToolOutput) when relocation was armed and something changed
// (segments elided, a whole-output record stored, or the max-elide tripwire
// fired). It carries only O(1) counts so a UI sink can update live footer
// stats for both the root agent and every subagent without touching disk.
type AdmissionEvent struct {
	ToolName       string
	TokensSaved    int  // net tokens saved (before - after), clamped at >= 0
	SegmentsElided int  // source segments relocated into pointers
	StoreSize      int  // live Store.Len() after admission
	Tripwire       bool // true when MaxElideFraction vetoed score-based elisions
}

// SetAdmissionSink installs fn to receive an AdmissionEvent after an armed
// CompactToolOutput pass changes store/savings/tripwire state, and nil
// removes it. The sink is always called with no pipeline lock held.
func (p *Pipeline) SetAdmissionSink(fn func(AdmissionEvent)) {
	if p == nil {
		return
	}
	p.statusMu.Lock()
	defer p.statusMu.Unlock()
	p.admitFn = fn
}

// publishAdmission delivers ev to the installed admission sink, if any,
// always after releasing statusMu.
func (p *Pipeline) publishAdmission(ev AdmissionEvent) {
	if p == nil {
		return
	}
	p.statusMu.Lock()
	fn := p.admitFn
	p.statusMu.Unlock()
	if fn != nil {
		fn(ev)
	}
}

// HistoryScorer exposes the pipeline's scorer as the scorer for full-history
// compaction: session.CompactContext scores history segments against the
// ongoing task with the same scorer — and the same retry and fail-open
// contract — the tool-output path uses. A nil pipeline yields nil; callers
// treat that as "compaction unavailable". The concrete type behind the
// interface is the pipeline's decision client (the offline pipeline returns
// its ScriptedScorer); session.HistoryScorer is the same method set.
func (p *Pipeline) HistoryScorer() Scorer {
	if p == nil {
		return nil
	}
	return p.client
}

// SegmentScores is the result of scoring one tool output.
type SegmentScores struct {
	// Segments is the segmentation of the tool output.
	Segments []Segment
	// Scores maps segment ID → score in [0,1]; 1.0 also covers items that
	// failed to score (fail-open). Always populated for every segment.
	// With the profiling gate on, the score is the GATE score
	// (GateScore: the keep question, or the gate_on role's probability —
	// profile.go) so thresholds and replay stay consistent.
	Scores map[string]float64
	// Profiles carries the per-segment profiles when the profiling gate
	// ran (gate.Profile on and a Profiler scorer); nil for keep-only
	// scoring. The quarantine verdict and the record/profile tagging read
	// it (relocate.go), and the shadow entries carry it.
	Profiles map[string]Profile
	// Errors lists scoring and shadow-log failures (each scoring failure is
	// an *ItemScoreError keyed by segment ID). Non-fatal by contract.
	Errors []error
	// TaskHash is the digest logged alongside each decision.
	TaskHash string
}

// scoreTask derives the ongoing-task description for one tool output. Stage
// 1 has no ambient task to thread through (the tool layer is wired in the
// relocation stage), so the task is derived from the tool's name; the
// relocation stage can pass a richer task through then.
func scoreTask(toolName string) string {
	return fmt.Sprintf("Preserve what the %s tool output contributed toward the ongoing task.", toolName)
}

// ScoreToolOutput segments the tool output, scores every segment against the
// ongoing task, appends one shadow-log line per segment, and returns the
// per-segment scores.
//
// Nothing is elided or relocated here: in shadow mode every decision is
// recorded as "keep" so Replay() can quantify what a threshold would have
// elided; when relocation is armed (EnableRelocation) below-threshold scores
// are recorded as "elide" — the elision itself happens in CompactToolOutput.
//
// The error return is non-nil exactly when at least one segment failed to
// score (mirroring DecisionClient.ScoreBatch's joined item errors); the
// scores themselves are always usable thanks to fail-open. An auth-class
// error (the reference's JevAuthError, 401/403) additionally disables the
// pipeline's scoring for the rest of the session — one warning is logged,
// and CompactToolOutput stops calling the backend entirely.
func (p *Pipeline) ScoreToolOutput(ctx context.Context, toolName, output string) (SegmentScores, error) {
	return p.scoreToolOutput(ctx, toolName, output, "")
}

// scoreToolOutput is ScoreToolOutput's body with one extra piece of context:
// the decline reason stamped on every entry it logs ("" when the decisions
// actually apply). It exists because armedness cannot proxy "we only
// measured": once relocation is armed for subagents, a report-only agent
// still runs through this same armed pipeline, so "the rewrite was withheld"
// has to be carried explicitly rather than inferred from relocStore == nil.
// See MeasureToolResult.
func (p *Pipeline) scoreToolOutput(ctx context.Context, toolName, output string, decline string) (SegmentScores, error) {
	var out SegmentScores
	if p.IsStaleOnly() {
		return out, nil
	}
	if p == nil || p.client == nil {
		return out, fmt.Errorf("compaction: pipeline has no decision client")
	}

	task := scoreTask(toolName)
	out.TaskHash = HashTask(task)
	out.Segments = SegmentSegments(output, p.maxSegChars)
	if len(out.Segments) == 0 {
		return out, nil
	}

	items := make(map[string]Item, len(out.Segments))
	for _, s := range out.Segments {
		items[s.ID] = Item{Text: s.Text, Tokens: s.Tokens}
	}
	gate := p.resolveGate()
	var err error
	if pr, ok := p.client.(Profiler); ok && gate.cfg.Profile {
		// Profiling gate: the four extra dimensions ride along with the
		// keep question in the SAME requests (profile.py). The Scores map
		// carries the GATE score (keep or gate_on-role probability) so
		// thresholds, shadow replay and the elide path all compare against
		// the same number the reference compares against.
		var profiles map[string]Profile
		profiles, err = pr.ProfileBatch(ctx, task, items)
		out.Profiles = profiles
		scores := make(map[string]float64, len(items))
		for id, prof := range profiles {
			scores[id] = gate.gateScoreFor(prof)
		}
		out.Scores = scores
	} else {
		if gate.cfg.Profile {
			p.noteProfileUnavailable()
		}
		var scores map[string]float64
		scores, err = p.client.ScoreBatch(ctx, task, items)
		out.Scores = scores
	}
	if err != nil {
		out.Errors = append(out.Errors, err)
		var ce *Error
		if errors.As(err, &ce) && ce.Kind == KindAuth {
			// Auth is a session-level configuration failure: disable
			// scoring (one warning) instead of failing every future tool
			// call against a backend that will only say 401 again. The
			// client poisons itself too, so even direct ScoreBatch users
			// stop hitting the network.
			p.noteAuthFailure(ce.Error())
		}
	}

	// Shadow log: one line per segment. In shadow mode (stage 1) the decision
	// is always keep. When relocation is armed (stage 2), the recorded
	// decision reflects what CompactToolOutput does with this score: elide
	// strictly below the segment's floor (the protected-kind floor when the
	// kind has one, else the relocation threshold), with the same paragraph
	// atomicity (AtomicElideDecisions — minimum sibling score for cut
	// paragraphs) and protected-origin clamping (activate_skill at a 1.0
	// score floor) the elide path applies, so the log stays a faithful
	// replay of the real decisions. Append failures are recorded but never
	// fail the call — logging must not be able to break scoring.
	if p.shadow != nil {
		now := p.now()
		relocStore, _ := p.relocationArmed()
		source := OriginSourceToolPrefix + toolName
		scoresByID := make([]float64, len(out.Segments))
		floors := make([]float64, len(out.Segments))
		quarantined := make([]bool, len(out.Segments))
		for i, s := range out.Segments {
			score, ok := out.Scores[s.ID]
			if !ok {
				score = keepScore
			}
			scoresByID[i] = protectedScore(source, score)
			floors[i] = gate.floor(source, s.Kind)
			if prof, ok := out.Profiles[s.ID]; ok {
				// A protected ROLE pins the floor to 0 (never strictly
				// below); the quarantine verdict rides alongside the score
				// decision (it is a safety judgement, not a scoring one).
				if f, protected := gate.roleProtectedFloor(prof.Role); protected {
					floors[i] = f
				}
				quarantined[i] = gate.quarantined(prof)
			}
		}
		elided := make([]bool, len(out.Segments))
		decide, decFloors := AtomicDecisionScores(out.Segments, scoresByID, floors)
		for i := range out.Segments {
			elided[i] = decide[i] < decFloors[i] || quarantined[i]
		}
		if relocStore == nil {
			// Shadow mode (stage 1): relocation is not armed, so every
			// decision is keep — the log records what actually happens.
			// (Quarantine flags stay visible on the entries.)
			for i := range elided {
				elided[i] = false
			}
		}
		for i, s := range out.Segments {
			score := decide[i]
			floor := decFloors[i]
			decision := DecisionKeep
			if elided[i] {
				decision = DecisionElide
			}
			entry := ShadowEntry{
				TS:        now,
				TaskHash:  out.TaskHash,
				SegmentID: s.ID,
				Tokens:    s.Tokens,
				Score:     score,
				Decision:  decision,
				Threshold: floor,
				Kind:      DecisionKindAdmit,
				Source:    source,
				SegKind:   string(s.Kind),
				Declined:  decline,
			}
			if prof, ok := out.Profiles[s.ID]; ok {
				profCopy := prof
				entry.Profile = &profCopy
				entry.Quarantined = quarantined[i]
			}
			if aerr := p.shadow.Append(entry); aerr != nil {
				out.Errors = append(out.Errors, fmt.Errorf("shadow log append for %s: %w", s.ID, aerr))
			}
		}
	}
	return out, err
}
