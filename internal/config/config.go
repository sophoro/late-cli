package config

import (
	"encoding/json"
	"fmt"
	"late/internal/common"
	"late/internal/compaction"
	"late/internal/pathutil"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"unicode"
)

const DefaultOpenAIBaseURL = "http://localhost:9931"

// Permission modes for supervising potentially dangerous commands.
// The effective mode is resolved by ResolvePermissionMode:
// explicitly set CLI flag > config.json permission-mode entry >
// PermissionModeAskForUserApproval.
const (
	PermissionModeAskForUserApproval = "ask-for-user-approval"
	PermissionModeUnsupervised       = "i-promise-i-have-backups-and-will-not-file-issues"
)

type EnvLookup func(string) (string, bool)

type OpenAISettings struct {
	BaseURL string
	APIKey  string
	Model   string
}

type SubagentSettings struct {
	BaseURL string
	APIKey  string
	Model   string
}

type ModelSetting struct {
	ID    string `json:"id,omitempty"`
	URL   string `json:"url"`
	Key   string `json:"key"`
	Model string `json:"model"`

	// JevAutocompactPercent is the per-model override of the global
	// autocompact trigger: different models have different context sizes, so
	// the same "compact at N% of the window" level is not right for every
	// model. It reuses the top-level jev-autocompact-percent key name inside
	// the entry. 0/unset = use the global; values 1-100 are honored and win
	// over the global for every agent whose agent_models entry routes to
	// this model (see Config.AutocompactPercentForAgent); out-of-range
	// values warn at startup and are ignored (see Config.AutocompactWarnings).
	JevAutocompactPercent int `json:"jev-autocompact-percent,omitempty"`

	// ContextSizeTokens declares the model's context window in tokens for
	// backends that never advertise it. llama.cpp is auto-discovered (the
	// /props + /v1/models probes read n_ctx), but generic OpenAI-compatible
	// providers and truncating local gateways return nothing, leaving the
	// client's context size unknown (-1): the predictive compaction
	// heuristic and the finish_reason=length context discriminator then
	// stay dark and oversized requests fail opaquely. Set this to the
	// model's real window (e.g. 32768) and late behaves as if the backend
	// had advertised it — the declared value OVERRIDES discovery (a probe
	// result never clobbers it) and also back-fills when discovery finds
	// nothing. 0/unset = unknown (auto-discovery only).
	ContextSizeTokens int `json:"context-size-tokens,omitempty"`
}

// ContextSizeOverride reports the entry's declared context window. The
// second return is true only for a usable value (> 0): 0/unset means
// "unknown — discovery only", and a negative value is ignored (it cannot
// describe a real window) without a warning, mirroring how the client's
// SetContextSize treats non-positive input.
func (m ModelSetting) ContextSizeOverride() (int, bool) {
	if m.ContextSizeTokens > 0 {
		return m.ContextSizeTokens, true
	}
	return 0, false
}

// Reference returns the stable value stored in agent_models. Model is retained
// as a fallback for configurations created before model IDs were introduced.
func (m ModelSetting) Reference() string {
	if m.ID != "" {
		return m.ID
	}
	return m.Model
}

// AutocompactPercentOverride reports the entry's per-model autocompact
// trigger override. The second return is true only for a valid percentage
// (1-100): 0/unset means "no override — use the global", and an out-of-range
// value is ignored with a startup warning (Config.AutocompactWarnings), so
// both resolve to the global threshold.
func (m ModelSetting) AutocompactPercentOverride() (int, bool) {
	if m.JevAutocompactPercent >= 1 && m.JevAutocompactPercent <= 100 {
		return m.JevAutocompactPercent, true
	}
	return 0, false
}

const (
	configDirPerm  os.FileMode = 0o700
	configFilePerm os.FileMode = 0o600
)

// DefaultCompactionThresholdPercent is the fallback for
// compaction-threshold-percent when config.json does not set it (or sets an
// invalid value). Note that the key is currently parsed and validated but
// not consumed at runtime — see the CompactionThresholdPercent field.
const DefaultCompactionThresholdPercent = 80

// Compaction modes (staged rollout of the jev-compaction port). The
// effective mode is resolved by ResolveCompactionMode: an explicitly set
// --compaction-mode flag (validated in main) > config.json compaction-mode >
// DefaultCompactionMode.
const (
	// CompactionModeOff disables compaction entirely: no scoring, no shadow
	// log, no relocation.
	CompactionModeOff = "off"
	// CompactionModeShadow scores tool outputs and appends to the shadow log
	// without changing any tool result (the stage-1 behavior).
	CompactionModeShadow = "shadow"
	// CompactionModeEnabled additionally relocates low-scoring segments out
	// of tool results (with [[elided …]] pointers plus the expand tool to
	// retrieve the originals).
	CompactionModeEnabled = "enabled"
)

// DefaultCompactionMode is the compaction-mode default: score and shadow-log
// only, never change agent behavior.
const DefaultCompactionMode = CompactionModeShadow

// DefaultJevAutocompactPercent is the context-usage percentage at which the
// JEV auto-compaction trigger fires when config.json does not set
// jev-autocompact-percent (or sets an invalid value).
const DefaultJevAutocompactPercent = 99

// DefaultCompactionHandoffPercent is the context-usage percentage at which the
// executor triggers pre-flight compaction and, if a subagent still cannot fit
// below it, runs a single no-tools handoff summarization turn before exiting.
const (
	DefaultCompactionHandoffPercent = 80
	MinCompactionHandoffPercent     = 50
	MaxCompactionHandoffPercent     = 90
)

// DefaultSubagentSummaryPercent is the context-usage percentage at which a
// subagent condenses its own history and keeps working. It sits BELOW
// DefaultCompactionHandoffPercent on purpose: the summariser request has to
// fit in the window it is summarising, so condensing has to start before the
// termination threshold, not at it. The band is wide (40..90) rather than
// capped at 80 because the handoff threshold itself is configurable up to 90,
// and a user who raised it must still have a legal level under it; below 40 a
// subagent would throw away reasoning its current turn still needs while it
// has ample room left.
const (
	DefaultSubagentSummaryPercent = 70
	MinSubagentSummaryPercent     = 40
	MaxSubagentSummaryPercent     = 90
)

// DefaultCompactionMinFreedPercent is the share of the model's context window
// (as a percentage) that one compaction pass must reclaim for another pass —
// or a retried request — to be worth paying for. A pass that mutates history
// breaks the frozen prompt-cache prefix, so the NEXT request is a full,
// cache-write-priced re-prefill; below this floor the re-prefill the pass
// caused can never be paid back out of what it saved, and another pass or
// retry pays it again for the same marginal gain. 1 restores "any savings
// earns a retry"; 15 escalates sooner. Applied when config.json does not set
// compaction-min-freed-percent (or sets an invalid value).
const (
	DefaultCompactionMinFreedPercent = 12
	MinCompactionMinFreedPercent     = 1
	MaxCompactionMinFreedPercent     = 50
)

// DefaultCompactionMaxElidePercent is the elide-fraction tripwire: when the
// compaction scorer wants to elide more than this percentage of a tool
// output's tokens, it is distrusted and nothing is elided (reference:
// jev-compaction pipeline.py max_elide_fraction=0.7). Applied when
// config.json does not set compaction-max-elide-percent (or sets an
// invalid value).
const DefaultCompactionMaxElidePercent = 70

// DefaultCompactionThreshold mirrors compaction.DefaultRelocationThreshold —
// the score strictly below which segments are elided (re-declared here so
// the config package stays free of a compaction import). It is the fallback
// when neither the -compaction-threshold flag nor config.json
// compaction-threshold provides a valid value.
const DefaultCompactionThreshold = 0.35

// DefaultCompactionProtectedFloorPercent is the score floor (as a
// percentage) under which protected segment kinds (stacktrace, diff) may be
// elided: at any higher score they are kept even below the normal
// threshold (reference: pipeline.py protected_floor=0.05). Applied when
// config.json does not set compaction-protected-floor (or sets an invalid
// value).
const DefaultCompactionProtectedFloorPercent = 5

// CompactionBackendOffline is the compaction-backend value that selects the
// deterministic offline scripted scorer (compaction.ScriptedScorer): the
// whole compaction flow runs locally with no API key and no network. It
// exists for demos and tests — the scripted scores are a content hash, not a
// judgment of essentialness — and must never become a production default.
// It mirrors compaction.OfflineBackendName (re-declared here so the config
// package stays free of a compaction import).
const CompactionBackendOffline = "offline"

// CompactionBackendStale is the compaction-backend value that selects
// judge-free supersession and stale-after-edit compaction (no JEV scoring
// backend, no API key, no network requests). Tool outputs pass through
// un-scored while superseded/stale outputs, prior reasoning, and old write
// args compact losslessly into Store and remain recoverable via expand/recall.
const CompactionBackendStale = "stale"

// Compaction degrade modes (what compaction does when the scoring backend is
// unreachable). The effective value is resolved by ResolveCompactionDegrade:
// config.json compaction-degrade > DefaultCompactionDegrade.
const (
	// CompactionDegradeLossy keeps relocating on the built-in rules scorer:
	// less accurate about what is safe to move, but it still frees space, so
	// the agent keeps working.
	CompactionDegradeLossy = "lossy"
	// CompactionDegradeOff reproduces the original behaviour — downgrade to
	// report-only and continue, which frees nothing and usually ends in
	// context exhaustion far from the cause.
	CompactionDegradeOff = "off"
)

// DefaultCompactionDegrade is the compaction-degrade default: keep working on
// the built-in rules scorer rather than stop freeing space.
const DefaultCompactionDegrade = CompactionDegradeLossy

// DefaultCompactionInjectionThresholdPercent is the injection-probability
// quarantine threshold (as a percentage) when config.json does not set
// compaction-injection-threshold-percent: the reference's tuned 0.8.
const DefaultCompactionInjectionThresholdPercent = 80

// CompactionRoleNames lists the profile role names (mirrors
// compaction.RoleOptions — the same no-import duplication convention as
// CompactionBackendOffline; the config test pins the exact list). Used to
// validate compaction-gate-on "role:<name>" and
// compaction-protected-roles entries.
var CompactionRoleNames = []string{"change_site", "evidence", "reference",
	"verification", "navigation", "background", "noise"}

// IsCompactionRole reports whether name is one of CompactionRoleNames.
func IsCompactionRole(name string) bool {
	for _, r := range CompactionRoleNames {
		if r == name {
			return true
		}
	}
	return false
}

// Config represents the application configuration.
type Config struct {
	EnabledTools         map[string]bool                `json:"enabled_tools,omitempty"`
	EnabledExternalTools map[string]common.ExternalTool `json:"enabled_external_tools,omitempty"`
	OpenAIBaseURL        string                         `json:"openai_base_url,omitempty"`
	OpenAIAPIKey         string                         `json:"openai_api_key,omitempty"`
	OpenAIModel          string                         `json:"openai_model,omitempty"`
	LateSubagentBaseURL  string                         `json:"late_subagent_base_url,omitempty"`
	LateSubagentAPIKey   string                         `json:"late_subagent_api_key,omitempty"`
	LateSubagentModel    string                         `json:"late_subagent_model,omitempty"`

	// SaveSubagentHistories opts in to persisting subagent conversation
	// histories under <sessions>/<session-id>/subagents/. Default false.
	// Enable via config file or the --save-subagent-histories CLI flag.
	SaveSubagentHistories bool `json:"save_subagent_histories,omitempty"`

	// AutoSwitchViewOnSpawn makes the TUI focus the view of a newly
	// spawned subagent, so the user does not have to press TAB to switch
	// manually. Default false: the spawn toast keeps its "tab to view"
	// hint. Enable via config file or the --auto-switch-view-on-spawn CLI
	// flag (an explicitly passed flag wins over the config entry).
	AutoSwitchViewOnSpawn bool `json:"auto_switch_view_on_spawn,omitempty"`

	// MaxAsyncSubagents caps how many subagents run at the same time.
	// 0/unset = DefaultMaxAsyncSubagents. The LATE_MAX_ASYNC_SUBAGENTS env
	// var overrides it and the --max-async-subagents CLI flag wins over both.
	MaxAsyncSubagents int `json:"max_async_subagents,omitempty"`

	// InferenceSlots is how many concurrent slots the inference server
	// exposes — the slot pool children and the orchestrator share (e.g.
	// `llama-server --parallel N`). No `/props` field publishes it, so only
	// the operator can state it. cmd/late prints one startup notice when
	// MaxAsyncSubagents leaves the orchestrator no slot of its own; that
	// notice is the whole behavior. 0 or absent = unknown, and then nothing
	// is checked and nothing changes — which is also why there is no
	// Default* constant here: 0 is the zero value and the intended default.
	// No env var and no CLI flag: one surface only.
	InferenceSlots int `json:"inference-slots,omitempty"`

	// SubagentStallNoticeSeconds is how long a subagent may go with no sign
	// of life before Late reports it as quiet. It is a *int for the
	// SubagentSummary reason: a plain int could not tell "the operator turned
	// this off" from "the file never said anything", so an explicit 0 means
	// OFF and only an ABSENT key falls back to
	// DefaultSubagentStallNoticeSeconds. omitempty on a pointer omits nil
	// only, so a pointer to 0 is written back out and the decision survives a
	// SaveConfig round-trip. A negative value is a typo, not off, and falls
	// back to the default. Read it through
	// ResolveSubagentStallNoticeWithEnv, which states the nil case once; the
	// LATE_SUBAGENT_STALL_NOTICE_SECONDS env var overrides the entry. There is
	// deliberately no CLI flag.
	SubagentStallNoticeSeconds *int `json:"subagent_stall_notice_seconds,omitempty"`

	// SubagentStallTimeoutSeconds is how long a subagent may stay silent
	// while it is waiting on the model before it is stopped and its partial
	// work is returned to the parent. A *int, so that a 0 typed into
	// config.json is a decision late can read (see
	// SubagentStallNoticeSeconds for why the pointer is required): absent
	// means DefaultSubagentStallTimeoutSeconds, explicit 0 means never stop,
	// negative is a typo and falls back to the default. A control that stops
	// a running agent on its own must be switchable off permanently, not only
	// from the environment. Read it through
	// ResolveSubagentStallTimeoutWithEnv; the
	// LATE_SUBAGENT_STALL_TIMEOUT_SECONDS env var overrides the entry. There
	// is deliberately no CLI flag.
	SubagentStallTimeoutSeconds *int `json:"subagent_stall_timeout_seconds,omitempty"`

	// SubagentToolStallTimeoutSeconds is the same ceiling for a subagent whose
	// tool call is in flight and producing no output. Absent means
	// DefaultSubagentToolStallTimeoutSeconds, which is 0 = off, because a
	// silent long build (e.g. `make test`) is legitimate — so this knob is off
	// both ways by default, and a positive value is an opt-in. The pointer is
	// what lets an operator who opted in and then changed their mind write the
	// 0 into config.json for good instead of exporting an env var on every
	// launch (see SubagentStallNoticeSeconds). Negative is a typo and falls
	// back to the default. Read it through
	// ResolveSubagentToolStallTimeoutWithEnv; the
	// LATE_SUBAGENT_TOOL_STALL_TIMEOUT_SECONDS env var overrides it. There is
	// deliberately no CLI flag.
	SubagentToolStallTimeoutSeconds *int `json:"subagent_tool_stall_timeout_seconds,omitempty"`

	// PermissionMode selects how potentially dangerous commands are
	// supervised. One of the PermissionMode* constants; empty means the
	// default (ask-for-user-approval). Set via config file; the CLI flags
	// of the same names override it.
	PermissionMode string `json:"permission-mode,omitempty"`

	// Legacy subagent fields for backward compatibility
	SubagentBaseURL string `json:"subagent_base_url,omitempty"`
	SubagentAPIKey  string `json:"subagent_api_key,omitempty"`
	SubagentModel   string `json:"subagent_model,omitempty"`

	// ContextSizeTokens is the single-model fallback for the per-model
	// models[].context-size-tokens declaration (see ModelSetting): setups
	// without an agent_models entry (plain openai_* / env-var configs)
	// declare the window here and it applies to both the orchestrator and
	// the subagent client. 0/unset = unknown (auto-discovery only).
	ContextSizeTokens int `json:"context-size-tokens,omitempty"`

	SkillsDir string `json:"skills_dir,omitempty"`

	// ShowTodoPane controls the todos side pane. Absent (the default): the
	// pane starts closed and opens by itself the first time todos are
	// created. true: it starts open. false: it starts closed and never opens
	// by itself. Terminals narrower than 85 columns keep it closed; /todos
	// toggles it either way.
	ShowTodoPane *bool `json:"show-todo-pane,omitempty"`

	Theme       string            `json:"theme,omitempty"`
	Models      []ModelSetting    `json:"models,omitempty"`
	AgentModels map[string]string `json:"agent_models,omitempty"`

	// CompactionThresholdPercent is a context-usage percentage that is
	// parsed and validated at startup but not yet consumed by any runtime
	// behavior (the info bar reports headroom from real context usage);
	// reserved for a future headroom display. 0 means
	// DefaultCompactionThresholdPercent; values outside 1-100 are invalid
	// and resolve back to the default with a warning (see
	// ResolveCompactionThreshold).
	CompactionThresholdPercent int `json:"compaction-threshold-percent,omitempty"`

	// CompactionMode selects the staged rollout stage of the tool-output
	// compaction port: CompactionModeOff, CompactionModeShadow (default:
	// score + shadow log only), or CompactionModeEnabled (also relocate
	// low-scoring segments and register the expand tool). Set via config
	// file; the --compaction-mode CLI flag overrides it. Invalid values
	// warn and fall back to DefaultCompactionMode (see
	// ResolveCompactionMode).
	CompactionMode string `json:"compaction-mode,omitempty"`

	// SubagentCompactionMode is the compaction mode subagents are told to
	// use when it differs from the root's: the documented default is
	// CompactionModeEnabled, so a coding subagent gets real relocation
	// (pointers + expand) while the root conversation stays on
	// CompactionModeShadow's report-only behaviour. Empty (unset) means "no
	// split": every agent follows the resolved global mode, so nothing
	// changes for existing configs. Resolved per agent by CompactionModeFor;
	// the --compaction-mode CLI flag does not write this key.
	SubagentCompactionMode string `json:"subagent-compaction-mode,omitempty"`

	// SubagentSummary decides what a subagent does when it is close to its
	// context ceiling: condense its own history and KEEP WORKING (true), or
	// run the terminating no-tools handoff turn and exit (false). It is a
	// *bool because the default is true and a plain bool could not tell "the
	// user turned it off" from "the file never said anything" — omitempty
	// would drop a false and the user's explicit choice would vanish on the
	// next SaveConfig. nil (unset) means true: keeping work moving is the
	// behaviour a subagent gets out of the box, so it must not need
	// configuring. Read it through SubagentSummaryEnabled, which states the
	// nil case once.
	SubagentSummary *bool `json:"subagent-summary,omitempty"`

	// SubagentSummaryPercent is the context-usage percentage at which that
	// self-condensing pass runs. It is deliberately BELOW the 80%
	// CompactionHandoffPercent termination threshold rather than at it: the
	// summariser call that produces the digest has to fit inside the very
	// window being summarised, so a pass started at the termination level
	// has no room left for its own request and fails at the moment it was
	// meant to help. 0 (unset) means DefaultSubagentSummaryPercent (70);
	// values outside MinSubagentSummaryPercent..MaxSubagentSummaryPercent are
	// clamped, not discarded (see ResolveSubagentSummaryPercent).
	SubagentSummaryPercent int `json:"subagent-summary-percent,omitempty"`

	// SummaryModel names the model the condensing turns are sent to. Empty
	// reuses the agent's own model. THIS is the field where a cheap model
	// belongs: condensing runs inside a turn that is already the expensive
	// one (it re-reads the whole history it is summarising) and its output
	// only has to be a faithful digest, not the next correct edit — paying
	// frontier prices for it doubles the cost of the turn that was already
	// straining the window. It changes nothing about which model does the
	// actual coding.
	SummaryModel string `json:"summary-model,omitempty"`

	// CompactionDegrade decides what compaction does when the scoring backend is
	// unreachable. "lossy" (default) keeps relocating on the built-in rules scorer:
	// less accurate about what is safe to move, but it still frees space, so the
	// agent keeps working. "off" reproduces today's behaviour — downgrade to
	// report-only and continue, which frees nothing and usually ends in context
	// exhaustion far from the cause.
	CompactionDegrade string `json:"compaction-degrade,omitempty"`

	// JevAutocompact enables the automatic full-history context compaction
	// (the /jev-compact-context flow): when the focused agent's context
	// usage crosses JevAutocompactPercent of the context window, the TUI
	// runs one compaction pass. Default false.
	JevAutocompact bool `json:"jev-autocompact,omitempty"`

	// JevAutocompactPercent is that threshold percentage. 0 (unset) means
	// DefaultJevAutocompactPercent; values outside 1-100 are invalid and
	// resolve back to the default with a warning (see ResolveAutocompact).
	JevAutocompactPercent int `json:"jev-autocompact-percent,omitempty"`

	// CompactionHandoffPercent is the context-usage percentage (50..90, default 80)
	// at which the executor triggers pre-flight compaction and, if a subagent
	// still cannot fit below it, runs a no-tools handoff summarization turn and
	// exits cleanly. 0 (unset) means DefaultCompactionHandoffPercent.
	CompactionHandoffPercent int `json:"compaction-handoff-percent,omitempty"`

	// CompactionMinFreedPercent is the smallest share of the context window
	// (1..50, default 12) one compaction pass must reclaim for another pass or
	// a retried request to be worth its prompt-cache break. It is the
	// after-the-fact mirror of CompactionCacheGuard: that guard refuses a pass
	// BEFORE it mutates history, this rule refuses to pay for the pass AFTER
	// the fact, once a completed pass has proved it freed too little to buy
	// back the re-prefill its own cache break charges. 0 (unset) means
	// DefaultCompactionMinFreedPercent; values outside 1..50 are invalid and
	// resolve back to the default with a warning (see
	// ResolveCompactionMinFreedPercent).
	CompactionMinFreedPercent int `json:"compaction-min-freed-percent,omitempty"`

	// CompactionMaxElidePercent is the compaction gate's elide-fraction
	// tripwire as a percentage: when the scorer wants to elide more than
	// this share of a tool output's tokens, the scorer is distrusted and
	// NOTHING is elided (the tripwire is recorded in the result and the
	// shadow log). 0 (unset) means DefaultCompactionMaxElidePercent;
	// values outside 1-100 are invalid and resolve back to the default with
	// a warning (see ResolveCompactionMaxElidePercent). The tripwire cannot
	// be disabled from config.json (100 still trips on an over-100% claim,
	// i.e. never — set it to 100 for the closest thing to off).
	CompactionMaxElidePercent int `json:"compaction-max-elide-percent,omitempty"`

	// CompactionThreshold is the elision score threshold: the score
	// strictly below which tool-output segments (and full-history
	// segments, for /jev-compact-context) are elided when compaction-mode
	// is "enabled". 0 (unset) means the -compaction-threshold flag, or the
	// DefaultCompactionThreshold (0.35) when the flag is not passed; values
	// outside (0,1] are invalid and resolve back to the default with a
	// warning (see ResolveCompactionScoreThreshold). NOTE: this is the
	// per-segment SCORE cutoff — compaction-threshold-percent above is a
	// different knob (the context-usage level the info bar reports
	// headroom for), and jev-autocompact-percent is a third one (the
	// context-usage level that fires the auto-trigger).
	CompactionThreshold float64 `json:"compaction-threshold,omitempty"`

	// CompactionProtectedFloor is the score floor, as a percentage, under
	// which protected segment kinds (stacktrace, diff) may be elided: at
	// any higher score they are kept even below the normal threshold.
	// 0 (unset) means DefaultCompactionProtectedFloorPercent; values
	// outside 1-100 are invalid and resolve back to the default with a
	// warning (see ResolveCompactionProtectedFloor).
	CompactionProtectedFloor int `json:"compaction-protected-floor,omitempty"`

	// CompactionBackend selects where compaction scores come from. Supported
	// explicit values are CompactionBackendOffline ("offline", deterministic
	// scripted scorer for demos/tests) and CompactionBackendStale ("stale",
	// judge-free supersession + stale-after-edit compaction with zero scorer
	// calls). Empty (unset) keeps the env-based backend resolution
	// (JEV_API / auto-detection) that compaction.ResolveBackendEnv performs.
	// A set value WINS over the env — JEV_API is only consulted when this entry
	// is absent. Invalid values warn and fall back to the env-based resolution
	// (see ResolveCompactionBackend).
	CompactionBackend string `json:"compaction-backend,omitempty"`

	// CompactionModel pins the JEV decisions model id. It is a free-form id
	// sent VERBATIM to whichever backend resolves: this repo cannot know
	// upstream's naming, so no grammar is invented, no prefix is composed
	// and nothing is lowercased. Empty (unset) sends that backend's
	// compiled-in id ("jev-latest" for typesafe/gateway,
	// "~typesafe/jev-latest" for openrouter). A set value WINS over the
	// JEV_MODEL env var — this entry is the explicit statement, the env var
	// the transient one. The value is baked in at startup next to the
	// backend and needs a restart: the scorer is chosen once for the life
	// of the process. A wrong id is caught by the fail-open contract rather
	// than mis-scoring: the provider rejects it, nothing is elided and the
	// footer reports the reason, so vet a pin with -check-compaction before
	// relying on it (see ResolveCompactionModel).
	CompactionModel string `json:"compaction-model,omitempty"`

	// CompactionRetrieval enables the retrieve() read side of the compaction
	// record store (Step 17): before every stream request the store's digest
	// summaries are scored against the current task and the top-k relevant
	// records are appended to the outgoing request's work area (never the
	// frozen prefix, never persisted to history). Default false. It needs a
	// record store to read, which only fills when compaction-mode is
	// "enabled" — ResolveCompactionRetrieval warns about the inert
	// combinations.
	CompactionRetrieval bool `json:"compaction-retrieval,omitempty"`

	// CompactionProfile turns on profile-at-admission (reference
	// GateConfig.profile): every scored tool-output segment also answers
	// the injection/type/role/lifetime questions on the SAME request,
	// stored records carry the aggregated profile plus the literal names
	// extracted from their text, pointers say what they hide, and content
	// the scorer flags as instructing the agent (or refuses to read) is
	// quarantined behind a warning pointer. Default false. Requires
	// scoring to run, so compaction-mode "off" disables it —
	// ResolveCompactionProfile warns about that combination.
	CompactionProfile bool `json:"compaction-profile,omitempty"`

	// CompactionInjectionThresholdPercent is the injection probability
	// (as a percentage) at/above which a profiled segment is quarantined
	// regardless of its keep score. 0 (unset) means
	// DefaultCompactionInjectionThresholdPercent (80, the reference's
	// tuned value: 17/18 planted injections caught, 0 false positives);
	// values outside 1-100 fall back with a warning.
	CompactionInjectionThresholdPercent int `json:"compaction-injection-threshold-percent,omitempty"`

	// CompactionQuarantineRejected decides whether segments the scoring
	// service REFUSED TO READ (the firewall's 403 verdict) are also
	// quarantined. nil (unset) means quarantine them (the reference
	// default); an explicit false keeps refused content in place (its
	// profile still fails open to keep).
	CompactionQuarantineRejected *bool `json:"compaction-quarantine-rejected,omitempty"`

	// CompactionGateOn selects what the elide threshold compares against
	// when compaction-profile is on: "keep" (or unset) gates on the keep
	// question; "role:<name>" gates on that role's probability — e.g.
	// "role:change_site" keeps whatever the scorer probably considers the
	// code to edit (the reference's measured biggest loss reduction).
	// Invalid values fall back to "keep" with a warning; the mode needs
	// compaction-profile, otherwise it is ignored silently.
	CompactionGateOn string `json:"compaction-gate-on,omitempty"`

	// CompactionProtectedRoles lists profile role names whose segments
	// are never elided (their floor is pinned to 0). Quarantine still
	// applies — protection is about scoring, quarantine about safety.
	// Unknown names are dropped with a warning. Default empty.
	CompactionProtectedRoles []string `json:"compaction-protected-roles,omitempty"`

	// CompactionThresholds overrides compaction-threshold per tool source:
	// keys "tool:<name>" (all of that tool's results) or
	// "tool:<name>/<kind>" (one segment kind; kinds: text, json, log,
	// stacktrace, table, code, diff), the most specific key winning.
	// Values in (0,1]; malformed keys or out-of-range values are dropped
	// with a warning. Admission path only, matching the reference (whose
	// per-source thresholds apply to tool outputs, not the history walk).
	CompactionThresholds map[string]float64 `json:"compaction-thresholds,omitempty"`

	// CompactionCacheGuard enables the cache break-even guard for proactive
	// auto-compaction (off by default; manual /jev-compact-context and emergency
	// recovery always compact unconditionally). Enable on cloud-billed APIs to
	// avoid rewriting a large tail when remaining-turn savings don't pay back
	// the cache-write cost, while still compacting at CompactionPressurePercent.
	CompactionCacheGuard      bool    `json:"compaction-cache-guard,omitempty"`
	CompactionCachePriceInput float64 `json:"compaction-cache-price-input,omitempty"`
	CompactionCachePriceRead  float64 `json:"compaction-cache-price-read,omitempty"`
	CompactionCachePriceWrite float64 `json:"compaction-cache-price-write,omitempty"`
	CompactionPressurePercent int     `json:"compaction-pressure-percent,omitempty"`

	// ShowInfoBar toggles the single-line info row rendered below the
	// TUI status bar (model, approval mode, todos, subagents, turn time). Toggled
	// at runtime with the /infobar slash command, which persists the new
	// value back to config.json. nil (unset) means shown; use InfoBarEnabled.
	ShowInfoBar *bool `json:"show-info-bar,omitempty"`

	// ShowTimestamps toggles the HH:MM:SS stamp rendered at the foot
	// of each transcript message block. Toggled at runtime with the
	// /timestamps slash command, which persists the new value back to
	// config.json.
	ShowTimestamps bool `json:"show-timestamps,omitempty"`

	// VTECompat controls the screen workaround for VTE terminals (GNOME
	// Terminal, Ptyxis, Tilix, Terminator), which otherwise paint their own
	// profile background into cells after a style reset. One of
	// VTECompatAuto (unset; on only when $VTE_VERSION is set), VTECompatOn
	// or VTECompatOff. Resolved by ResolveVTECompat.
	VTECompat string `json:"vte-compat,omitempty"`

	// Degraded is set by LoadConfig when config.json exists but could not
	// be used: the returned config is a fallback default, not the user's
	// real settings. That covers an unreadable file, an unparsable one, AND
	// a file whose models[] entries carry unknown keys (the
	// models_entry_keys.go walk) — the typed decode succeeds there but the
	// user's model settings were rejected, so what this config describes is
	// still defaults, not their file. SaveConfig refuses to persist a
	// degraded config so that runtime toggles (/infobar, /timestamps,
	// /model) cannot overwrite the user's hand-edited config.json with
	// defaults; the TUI surfaces that refusal as status text. It is never
	// serialized (json:"-") and is NOT set when the file is merely missing
	// — that is a normal fresh install.
	Degraded bool `json:"-"`
}

// Clone returns a deep copy of c sharing no mutable slices, maps, or pointer
// fields. A nil receiver yields a zero-valued Config.
func (c *Config) Clone() *Config {
	if c == nil {
		return &Config{}
	}
	out := *c
	out.EnabledTools = maps.Clone(c.EnabledTools)
	out.EnabledExternalTools = maps.Clone(c.EnabledExternalTools)
	out.Models = slices.Clone(c.Models)
	out.AgentModels = maps.Clone(c.AgentModels)
	out.CompactionProtectedRoles = slices.Clone(c.CompactionProtectedRoles)
	out.CompactionThresholds = maps.Clone(c.CompactionThresholds)
	if c.ShowTodoPane != nil {
		v := *c.ShowTodoPane
		out.ShowTodoPane = &v
	}
	if c.CompactionQuarantineRejected != nil {
		v := *c.CompactionQuarantineRejected
		out.CompactionQuarantineRejected = &v
	}
	if c.SubagentSummary != nil {
		v := *c.SubagentSummary
		out.SubagentSummary = &v
	}
	if c.ShowInfoBar != nil {
		v := *c.ShowInfoBar
		out.ShowInfoBar = &v
	}
	if c.SubagentStallNoticeSeconds != nil {
		v := *c.SubagentStallNoticeSeconds
		out.SubagentStallNoticeSeconds = &v
	}
	if c.SubagentStallTimeoutSeconds != nil {
		v := *c.SubagentStallTimeoutSeconds
		out.SubagentStallTimeoutSeconds = &v
	}
	if c.SubagentToolStallTimeoutSeconds != nil {
		v := *c.SubagentToolStallTimeoutSeconds
		out.SubagentToolStallTimeoutSeconds = &v
	}
	return &out
}

const DefaultMaxAsyncSubagents = 1

// Subagent stall-control defaults. Each one is the value used when the env var
// is unset or unusable AND the config key is absent or holds a negative value;
// an explicit 0 in config.json is NOT the default, it means "off" (never act),
// so DefaultSubagentToolStallTimeoutSeconds == 0 leaves a silent long-running
// tool call alone unless the operator opts in — while a pointer to a positive
// number opts in, and a pointer to 0 opts back out.
const (
	DefaultSubagentStallNoticeSeconds      = 120
	DefaultSubagentStallTimeoutSeconds     = 900
	DefaultSubagentToolStallTimeoutSeconds = 0
)

// InfoBarEnabled reports whether the info bar is shown. It is on unless the
// user explicitly turned it off; a nil config also means on.
func (c *Config) InfoBarEnabled() bool {
	return c == nil || c.ShowInfoBar == nil || *c.ShowInfoBar
}

// BatchSubagentsEnabled reports whether concurrent subagent spawning via
// spawn_subagents is enabled in config. An explicit "batch_spawn_subagents": false
// from older config files is still honored for backward compatibility.
func (c *Config) BatchSubagentsEnabled() bool {
	if c == nil || c.EnabledTools == nil {
		return false
	}
	if v, ok := c.EnabledTools["spawn_subagents"]; ok && !v {
		return false
	}
	if v, ok := c.EnabledTools["batch_spawn_subagents"]; ok && !v {
		return false
	}
	return c.EnabledTools["spawn_subagents"] || c.EnabledTools["batch_spawn_subagents"]
}

func defaultConfig() Config {
	return Config{
		MaxAsyncSubagents: DefaultMaxAsyncSubagents,
		EnabledTools: map[string]bool{
			"read_file":       true,
			"write_file":      true,
			"target_edit":     true,
			"spawn_subagent":  true,
			"spawn_subagents": true,
			"bash":            true,
			"search_content":  true,
			"find_files":      true,
			"create_todos":    true,
			"list_todos":      true,
			"finish_todo":     true,
		},
		EnabledExternalTools: map[string]common.ExternalTool{},
	}
}

func LoadConfig() (*Config, error) {
	lateConfigDir, err := pathutil.LateConfigDir()
	if err != nil {
		return nil, err
	}
	configPath := filepath.Join(lateConfigDir, "config.json")

	content, err := os.ReadFile(configPath)
	if err != nil {
		if os.IsNotExist(err) {
			// Pre-populate with a default config that enables everything
			fallback := defaultConfig()
			defaultData, _ := json.MarshalIndent(fallback, "", "  ")

			// Ensure directory exists
			if err := os.MkdirAll(lateConfigDir, configDirPerm); err != nil {
				return &fallback, fmt.Errorf("failed to create config directory: %w", err)
			}

			if err := os.WriteFile(configPath, defaultData, configFilePerm); err != nil {
				return &fallback, fmt.Errorf("failed to write default config: %w", err)
			}

			if err := ensureSecureConfigPermissions(lateConfigDir, configPath); err != nil {
				return &fallback, err
			}

			return &fallback, nil
		}

		fallback := defaultConfig()
		fallback.Degraded = true
		return &fallback, fmt.Errorf("failed to read %s: %w", configPath, err)
	}

	permErr := ensureSecureConfigPermissions(lateConfigDir, configPath)

	var cfg Config
	if err := json.Unmarshal(content, &cfg); err != nil {
		fallback := defaultConfig()
		fallback.Degraded = true
		return &fallback, fmt.Errorf("failed to parse %s: %w", configPath, err)
	}

	// Unknown keys inside models[] entries are fatal, located errors: the
	// typed decode would silently drop a hand-edited typo there, and the
	// per-model settings (including the per-model jev-autocompact-percent
	// override) are exactly where hand edits go wrong. See
	// models_entry_keys.go; value-range problems keep the warn-and-fall-back
	// path (AutocompactWarnings).
	if err := checkModelsEntryKeys(configPath, content); err != nil {
		fallback := defaultConfig()
		// Same degradation as an unreadable or unparsable file above: the
		// user's models[] settings were NOT loaded, so the fallback default
		// must never be persisted over their file. Without this the next
		// runtime toggle (/infobar, /model, a theme apply) would silently
		// replace a hand-edited config.json with defaults.
		fallback.Degraded = true
		return &fallback, err
	}

	if cfg.EnabledTools == nil {
		cfg.EnabledTools = defaultConfig().EnabledTools
	} else {
		// Merge missing defaults for backward compatibility
		// so existing config files get new tools automatically.
		defaults := defaultConfig().EnabledTools
		for k, v := range defaults {
			if _, exists := cfg.EnabledTools[k]; !exists {
				cfg.EnabledTools[k] = v
			}
		}
	}

	if cfg.EnabledExternalTools == nil {
		cfg.EnabledExternalTools = map[string]common.ExternalTool{}
	}

	if permErr != nil {
		return &cfg, permErr
	}

	return &cfg, nil
}

func ResolveOpenAISettings(cfg *Config) OpenAISettings {
	return ResolveOpenAISettingsWithEnv(cfg, os.LookupEnv)
}

func ResolveOpenAISettingsWithEnv(cfg *Config, lookup EnvLookup) OpenAISettings {
	resolved := OpenAISettings{BaseURL: DefaultOpenAIBaseURL}

	if cfg != nil {
		if cfg.OpenAIBaseURL != "" {
			resolved.BaseURL = cfg.OpenAIBaseURL
		}
		resolved.APIKey = cfg.OpenAIAPIKey
		resolved.Model = cfg.OpenAIModel
	}

	if value, ok := nonEmptyEnv(lookup, "OPENAI_BASE_URL"); ok {
		resolved.BaseURL = value
	}
	if value, ok := nonEmptyEnv(lookup, "OPENAI_API_KEY"); ok {
		resolved.APIKey = value
	}
	if value, ok := nonEmptyEnv(lookup, "OPENAI_MODEL"); ok {
		resolved.Model = value
	}

	return resolved
}

func ResolveSubagentSettings(cfg *Config, openAI OpenAISettings) SubagentSettings {
	return ResolveSubagentSettingsWithEnv(cfg, openAI, os.LookupEnv)
}

func ResolveSubagentSettingsWithEnv(cfg *Config, openAI OpenAISettings, lookup EnvLookup) SubagentSettings {
	resolved := SubagentSettings(openAI)

	if cfg != nil {
		// Check legacy fields first
		if cfg.SubagentBaseURL != "" {
			resolved.BaseURL = cfg.SubagentBaseURL
		}
		if cfg.SubagentAPIKey != "" {
			resolved.APIKey = cfg.SubagentAPIKey
		}
		if cfg.SubagentModel != "" {
			resolved.Model = cfg.SubagentModel
		}

		// New fields override legacy fields
		if cfg.LateSubagentBaseURL != "" {
			resolved.BaseURL = cfg.LateSubagentBaseURL
		}
		if cfg.LateSubagentAPIKey != "" {
			resolved.APIKey = cfg.LateSubagentAPIKey
		}
		if cfg.LateSubagentModel != "" {
			resolved.Model = cfg.LateSubagentModel
		}
	}

	if value, ok := nonEmptyEnv(lookup, "LATE_SUBAGENT_BASE_URL"); ok {
		resolved.BaseURL = value
	}
	if value, ok := nonEmptyEnv(lookup, "LATE_SUBAGENT_API_KEY"); ok {
		resolved.APIKey = value
	}
	if value, ok := nonEmptyEnv(lookup, "LATE_SUBAGENT_MODEL"); ok {
		resolved.Model = value
	}

	return resolved
}

func ResolveMaxAsyncSubagents(cfg *Config, flagVal int) int {
	return ResolveMaxAsyncSubagentsWithEnv(cfg, flagVal, os.LookupEnv)
}

func ResolveMaxAsyncSubagentsWithEnv(cfg *Config, flagVal int, lookup EnvLookup) int {
	if flagVal > 0 {
		return flagVal
	}
	if value, ok := nonEmptyEnv(lookup, "LATE_MAX_ASYNC_SUBAGENTS"); ok {
		var parsed int
		if _, err := fmt.Sscanf(value, "%d", &parsed); err == nil && parsed > 0 {
			return parsed
		}
	}
	if cfg != nil && cfg.MaxAsyncSubagents > 0 {
		return cfg.MaxAsyncSubagents
	}
	return DefaultMaxAsyncSubagents
}

// ResolveSubagentStallNotice returns how long a subagent may go with no sign of
// life before Late reports it as quiet (a resolved 0 = never report). See
// ResolveSubagentStallNoticeWithEnv for the precedence.
func ResolveSubagentStallNotice(cfg *Config) int {
	return ResolveSubagentStallNoticeWithEnv(cfg, os.LookupEnv)
}

// ResolveSubagentStallNoticeWithEnv resolves the stall notice threshold:
// LATE_SUBAGENT_STALL_NOTICE_SECONDS > config > DefaultSubagentStallNoticeSeconds.
// There is deliberately no CLI flag. A resolved 0 means "never report", and
// BOTH sources can say so: the env var with "0", or config.json with
// "subagent_stall_notice_seconds": 0 — the field is a *int precisely so an
// explicit 0 is distinguishable from an absent key. The full table:
//
//   - env set, parseable and >= 0: the env value (env "0" = off).
//   - env unset, empty, unparseable or negative: fall through to the config
//     entry. A typo in an env var must not silently disable a guard the
//     operator configured, and it must not silently turn one on either, so an
//     unusable env value is ignored rather than read as 0.
//   - config pointer nil (key absent): DefaultSubagentStallNoticeSeconds.
//   - config pointer to 0: 0, honored = off.
//   - config pointer to a negative value: DefaultSubagentStallNoticeSeconds.
//     A negative wait is not "off", it is a hand-edit that went the wrong way
//     past zero, so it lands on the default rather than on either extreme.
func ResolveSubagentStallNoticeWithEnv(cfg *Config, lookup EnvLookup) int {
	if value, ok := nonEmptyEnv(lookup, "LATE_SUBAGENT_STALL_NOTICE_SECONDS"); ok {
		var parsed int
		if _, err := fmt.Sscanf(value, "%d", &parsed); err == nil && parsed >= 0 {
			return parsed
		}
	}
	if cfg != nil && cfg.SubagentStallNoticeSeconds != nil && *cfg.SubagentStallNoticeSeconds >= 0 {
		return *cfg.SubagentStallNoticeSeconds
	}
	return DefaultSubagentStallNoticeSeconds
}

// ResolveSubagentStallTimeout returns how long a subagent may stay silent while
// it is waiting on the model before it is stopped and its partial work is
// returned to the parent (0 = never stop). See
// ResolveSubagentStallTimeoutWithEnv for the precedence.
func ResolveSubagentStallTimeout(cfg *Config) int {
	return ResolveSubagentStallTimeoutWithEnv(cfg, os.LookupEnv)
}

// ResolveSubagentStallTimeoutWithEnv resolves the model-silence ceiling:
// LATE_SUBAGENT_STALL_TIMEOUT_SECONDS > config > DefaultSubagentStallTimeoutSeconds.
// There is deliberately no CLI flag. A resolved 0 means "never stop", and this
// is the control where that must be settable from the file: an automatic stop
// that can only be disabled by exporting an env var is a control an operator
// cannot actually decline. So the table is the one documented on
// ResolveSubagentStallNoticeWithEnv — env set, parseable and >= 0 wins (env "0"
// = off); env unset, empty, unparseable or negative falls through to the config
// entry, never silently to 0; config pointer nil (key absent) means the default;
// config pointer to 0 means off; config pointer to a negative value means the
// default, because a negative wait is a typo rather than an instruction.
func ResolveSubagentStallTimeoutWithEnv(cfg *Config, lookup EnvLookup) int {
	if value, ok := nonEmptyEnv(lookup, "LATE_SUBAGENT_STALL_TIMEOUT_SECONDS"); ok {
		var parsed int
		if _, err := fmt.Sscanf(value, "%d", &parsed); err == nil && parsed >= 0 {
			return parsed
		}
	}
	if cfg != nil && cfg.SubagentStallTimeoutSeconds != nil && *cfg.SubagentStallTimeoutSeconds >= 0 {
		return *cfg.SubagentStallTimeoutSeconds
	}
	return DefaultSubagentStallTimeoutSeconds
}

// ResolveSubagentToolStallTimeout returns how long a subagent may stay silent
// while a tool call is in flight before it is stopped (0 = never stop, the
// default: a silent long build such as `make test` is legitimate). See
// ResolveSubagentToolStallTimeoutWithEnv for the precedence.
func ResolveSubagentToolStallTimeout(cfg *Config) int {
	return ResolveSubagentToolStallTimeoutWithEnv(cfg, os.LookupEnv)
}

// ResolveSubagentToolStallTimeoutWithEnv resolves the tool-in-flight ceiling:
// LATE_SUBAGENT_TOOL_STALL_TIMEOUT_SECONDS > config >
// DefaultSubagentToolStallTimeoutSeconds (0 = off). There is deliberately no CLI
// flag, and the table is the one documented on
// ResolveSubagentStallNoticeWithEnv: env set, parseable and >= 0 wins (env "0" =
// off); env unset, empty, unparseable or negative falls through to the config
// entry, never silently to 0; config pointer nil (key absent) means the default,
// which here is 0 = off, because a silent long build is normal; config pointer to
// 0 means off; config pointer to a negative value means the default. The pointer
// matters for the way back: an operator who opted this in can undo it in
// config.json for good, not just for the life of one exported env var.
func ResolveSubagentToolStallTimeoutWithEnv(cfg *Config, lookup EnvLookup) int {
	if value, ok := nonEmptyEnv(lookup, "LATE_SUBAGENT_TOOL_STALL_TIMEOUT_SECONDS"); ok {
		var parsed int
		if _, err := fmt.Sscanf(value, "%d", &parsed); err == nil && parsed >= 0 {
			return parsed
		}
	}
	if cfg != nil && cfg.SubagentToolStallTimeoutSeconds != nil && *cfg.SubagentToolStallTimeoutSeconds >= 0 {
		return *cfg.SubagentToolStallTimeoutSeconds
	}
	return DefaultSubagentToolStallTimeoutSeconds
}

// ResolveSaveSubagentHistories determines whether subagent history
// persistence is enabled. Precedence: explicit CLI flag > saved session
// preference > config file. There is intentionally no environment-variable
// override.
func ResolveSaveSubagentHistories(cfg *Config, cliExplicit bool, cliValue bool, savedPreference *bool) bool {
	if cliExplicit {
		return cliValue
	}
	if savedPreference != nil {
		return *savedPreference
	}
	if cfg != nil {
		return cfg.SaveSubagentHistories
	}
	return false
}

// ResolveAutoSwitchViewOnSpawn determines whether the TUI automatically
// focuses a newly spawned subagent's view. Precedence: explicitly passed
// CLI flag > config file > false (the default). There is intentionally no
// environment-variable override.
func ResolveAutoSwitchViewOnSpawn(cfg *Config, cliExplicit bool, cliValue bool) bool {
	if cliExplicit {
		return cliValue
	}
	return cfg != nil && cfg.AutoSwitchViewOnSpawn
}

// VTECompat values.
const (
	VTECompatAuto = "auto"
	VTECompatOn   = "on"
	VTECompatOff  = "off"
)

// ResolveVTECompat reports whether the VTE screen workaround is enabled.
// Precedence: CLI flag (non-empty) > LATE_VTE_COMPAT env > config vte-compat
// > auto. Auto enables it only when VTE_VERSION is set, which every VTE-based
// terminal exports. An invalid value is reported as an error and resolution
// falls back to auto, so a typo never stops Late from starting.
func ResolveVTECompat(cfg *Config, cliValue string, lookup EnvLookup) (bool, error) {
	mode, source := VTECompatAuto, ""
	switch {
	case cliValue != "":
		mode, source = cliValue, "--vte-compat"
	default:
		if v, ok := nonEmptyEnv(lookup, "LATE_VTE_COMPAT"); ok {
			mode, source = v, "LATE_VTE_COMPAT"
		} else if cfg != nil && cfg.VTECompat != "" {
			mode, source = cfg.VTECompat, "config vte-compat"
		}
	}

	var err error
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case VTECompatOn:
		return true, nil
	case VTECompatOff:
		return false, nil
	case VTECompatAuto:
	default:
		err = fmt.Errorf("invalid %s value %q (want auto, on or off); using auto", source, mode)
	}
	_, vte := nonEmptyEnv(lookup, "VTE_VERSION")
	return vte, err
}

// ResolvePermissionMode returns the effective permission mode.
// Precedence: exactly one explicitly-set CLI flag > config.json
// permission-mode entry > PermissionModeAskForUserApproval. The flags
// are mutually exclusive: setting more than one is an error. An
// unrecognized config.json value yields a warning and falls back to
// the safe default.
func ResolvePermissionMode(cfg *Config, askFlag, unsupervisedFlag bool) (mode string, warning string, err error) {
	set := 0
	for _, v := range []bool{askFlag, unsupervisedFlag} {
		if v {
			set++
		}
	}
	if set > 1 {
		return "", "", fmt.Errorf("permission flags are mutually exclusive; pass at most one of -%s, -%s",
			PermissionModeAskForUserApproval, PermissionModeUnsupervised)
	}
	switch {
	case askFlag:
		return PermissionModeAskForUserApproval, "", nil
	case unsupervisedFlag:
		return PermissionModeUnsupervised, "", nil
	}
	if cfg != nil && cfg.PermissionMode != "" {
		switch cfg.PermissionMode {
		case PermissionModeAskForUserApproval, PermissionModeUnsupervised:
			return cfg.PermissionMode, "", nil
		default:
			return PermissionModeAskForUserApproval,
				fmt.Sprintf("ignoring invalid config.json permission-mode %q; using %q", cfg.PermissionMode, PermissionModeAskForUserApproval),
				nil
		}
	}
	return PermissionModeAskForUserApproval, "", nil
}

// ResolveCompactionThreshold returns the effective compaction threshold
// percentage and a warning string, mirroring ResolvePermissionMode's
// invalid-value pattern: 0 (unset) means DefaultCompactionThresholdPercent,
// values in 1-100 are honored as-is, and anything else falls back to the
// default with a warning.
func ResolveCompactionThreshold(cfg *Config) (threshold int, warning string) {
	if cfg == nil {
		return DefaultCompactionThresholdPercent, ""
	}
	if cfg.CompactionThresholdPercent >= 1 && cfg.CompactionThresholdPercent <= 100 {
		return cfg.CompactionThresholdPercent, ""
	}
	if cfg.CompactionThresholdPercent == 0 {
		return DefaultCompactionThresholdPercent, ""
	}
	return DefaultCompactionThresholdPercent,
		fmt.Sprintf("ignoring invalid config.json compaction-threshold-percent %d; using %d",
			cfg.CompactionThresholdPercent, DefaultCompactionThresholdPercent)
}

// IsValidCompactionMode reports whether mode is one of the accepted
// compaction-mode values (off, shadow, enabled).
func IsValidCompactionMode(mode string) bool {
	switch mode {
	case CompactionModeOff, CompactionModeShadow, CompactionModeEnabled:
		return true
	}
	return false
}

// ResolveCompactionMode returns the effective compaction mode from
// config.json and a warning string, mirroring ResolveCompactionThreshold's
// invalid-value pattern: empty (unset) means DefaultCompactionMode, valid
// values are honored as-is, and anything else falls back to the default with
// a warning. The --compaction-mode CLI flag overrides the resolved value and
// is validated with IsValidCompactionMode by the caller (main).
func ResolveCompactionMode(cfg *Config) (mode string, warning string) {
	if cfg == nil || cfg.CompactionMode == "" {
		return DefaultCompactionMode, ""
	}
	if IsValidCompactionMode(cfg.CompactionMode) {
		return cfg.CompactionMode, ""
	}
	return DefaultCompactionMode,
		fmt.Sprintf("ignoring invalid config.json compaction-mode %q; using %q",
			cfg.CompactionMode, DefaultCompactionMode)
}

// CompactionModeFor returns the compaction mode one agent should be told to
// use, given the per-agent subagent-compaction-mode value and the already
// resolved global mode. The split exists because subagents share one process
// and one compaction pipeline with the root: the decision is made per call
// downstream, so this function only resolves what each agent should be told.
//
// Precedence mirrors the documented flag > config > default rule: a set and
// valid subagentMode wins, an unset one (the default) returns globalMode
// verbatim so children follow the root exactly as today, and a set but invalid
// one returns globalMode with a warning naming the bad value, the accepted
// vocabulary and the key to fix — the ResolveCompactionMode pattern. cfg is
// accepted for the resolver shape and is not consulted: both inputs the
// decision needs are passed explicitly.
func CompactionModeFor(cfg *Config, subagentMode string, globalMode string) (mode string, warning string) {
	if subagentMode == "" {
		return globalMode, ""
	}
	if IsValidCompactionMode(subagentMode) {
		return subagentMode, ""
	}
	return globalMode, fmt.Sprintf("ignoring invalid config.json subagent-compaction-mode %q (known values: %q, %q, %q); using %q",
		subagentMode, CompactionModeOff, CompactionModeShadow, CompactionModeEnabled, globalMode)
}

// ResolveAutocompact returns the effective JEV auto-compaction switch and
// threshold percentage, mirroring ResolveCompactionThreshold's invalid-value
// pattern: percent 0 (unset) means DefaultJevAutocompactPercent, values in
// 1-100 are honored as-is, and anything else falls back to the default with
// a warning. The switch is a plain boolean: absent (false) means the
// auto-trigger never fires.
func ResolveAutocompact(cfg *Config) (enabled bool, percent int, warning string) {
	if cfg == nil {
		return false, DefaultJevAutocompactPercent, ""
	}
	percent = DefaultJevAutocompactPercent
	switch {
	case cfg.JevAutocompactPercent >= 1 && cfg.JevAutocompactPercent <= 100:
		percent = cfg.JevAutocompactPercent
	case cfg.JevAutocompactPercent == 0:
		// Unset: keep the default.
	default:
		warning = fmt.Sprintf("ignoring invalid config.json jev-autocompact-percent %d; using %d",
			cfg.JevAutocompactPercent, DefaultJevAutocompactPercent)
	}
	return cfg.JevAutocompact, percent, warning
}

// ResolveCompactionHandoffPercent returns the effective pre-flight compaction
// and subagent graceful-handoff percentage threshold. 0 (unset) means
// DefaultCompactionHandoffPercent (80), values in 50..90 are honored as-is, and
// anything else falls back to DefaultCompactionHandoffPercent with a warning.
func ResolveCompactionHandoffPercent(cfg *Config) (int, string) {
	if cfg == nil || cfg.CompactionHandoffPercent == 0 {
		return DefaultCompactionHandoffPercent, ""
	}
	if cfg.CompactionHandoffPercent >= MinCompactionHandoffPercent &&
		cfg.CompactionHandoffPercent <= MaxCompactionHandoffPercent {
		return cfg.CompactionHandoffPercent, ""
	}
	return DefaultCompactionHandoffPercent,
		fmt.Sprintf("compaction-handoff-percent %d is out of range (%d..%d); using default %d",
			cfg.CompactionHandoffPercent, MinCompactionHandoffPercent, MaxCompactionHandoffPercent, DefaultCompactionHandoffPercent)
}

// SubagentSummaryEnabled reports whether a subagent running out of context may
// condense its own history and keep working instead of terminating. nil
// (unset) means true — this is the behaviour the user gets out of the box, so
// the nil case is stated once here instead of at every call site — and a nil
// config means the same. An explicit false is the user's choice to keep the
// old summarise-then-exit handoff and is honored exactly.
func (c *Config) SubagentSummaryEnabled() bool {
	return c == nil || c.SubagentSummary == nil || *c.SubagentSummary
}

// ResolveSubagentSummaryPercent returns the context-usage percentage at which
// a subagent condenses its own history: 0 (unset) means
// DefaultSubagentSummaryPercent (70), values inside
// MinSubagentSummaryPercent..MaxSubagentSummaryPercent (40..90) are honored
// as-is, and anything else is CLAMPED to the nearest end of that band rather
// than falling back to the default. Clamping is deliberate: an out-of-range
// value here states a direction ("sooner" / "later") and a hand edit one key
// away from compaction-handoff-percent is easy to overshoot, so restoring 70
// would quietly undo what the user asked for while the clamped value still
// keeps the pass inside the window that has to hold both the digest request
// and the work that follows it.
func (c *Config) ResolveSubagentSummaryPercent() int {
	if c == nil || c.SubagentSummaryPercent == 0 {
		return DefaultSubagentSummaryPercent
	}
	if c.SubagentSummaryPercent < MinSubagentSummaryPercent {
		return MinSubagentSummaryPercent
	}
	if c.SubagentSummaryPercent > MaxSubagentSummaryPercent {
		return MaxSubagentSummaryPercent
	}
	return c.SubagentSummaryPercent
}

// ResolveCompactionMinFreedPercent returns the effective minimum-freed floor:
// the smallest percentage of the model's context window one compaction pass
// must reclaim for another pass or a retried request to be worth the
// prompt-cache break it causes. 0 (unset) means
// DefaultCompactionMinFreedPercent (12), values in 1..50 are honored as-is,
// and anything else falls back to DefaultCompactionMinFreedPercent with a
// warning.
func ResolveCompactionMinFreedPercent(cfg *Config) (int, string) {
	if cfg == nil || cfg.CompactionMinFreedPercent == 0 {
		return DefaultCompactionMinFreedPercent, ""
	}
	if cfg.CompactionMinFreedPercent >= MinCompactionMinFreedPercent &&
		cfg.CompactionMinFreedPercent <= MaxCompactionMinFreedPercent {
		return cfg.CompactionMinFreedPercent, ""
	}
	return DefaultCompactionMinFreedPercent,
		fmt.Sprintf("compaction-min-freed-percent %d is out of range (%d..%d); using default %d",
			cfg.CompactionMinFreedPercent, MinCompactionMinFreedPercent, MaxCompactionMinFreedPercent, DefaultCompactionMinFreedPercent)
}

// ResolveCompactionScoreThreshold resolves the elision score threshold: the
// score strictly below which segments are elided when compaction-mode is
// "enabled" (also the /jev-compact-context walk's keep threshold). It is a
// DIFFERENT knob from compaction-threshold-percent (the context-usage level
// the info bar reports headroom for) and from jev-autocompact-percent (the
// context-usage level that fires the auto-trigger).
//
// Precedence: an explicitly passed -compaction-threshold flag > config.json
// compaction-threshold > DefaultCompactionThreshold (0.35). The caller
// passes flagValue = 0 when the flag was NOT on the command line (the
// flag.Visit detection in main) — flag values are indistinguishable from
// defaults through the flag package alone, and 0 is itself invalid, so it
// doubles cleanly as the "not set" sentinel. Valid range is (0,1] for both
// sources: an explicitly passed but out-of-range flag warns and falls
// through to the config entry (or the default), and an out-of-range config
// value warns and falls back to the default.
func ResolveCompactionScoreThreshold(cfg *Config, flagValue float64) (threshold float64, warning string) {
	if flagValue > 0 && flagValue <= 1 {
		// Explicit, valid flag wins over everything.
		return flagValue, ""
	}
	if cfg != nil && cfg.CompactionThreshold > 0 && cfg.CompactionThreshold <= 1 {
		threshold = cfg.CompactionThreshold
	} else {
		threshold = DefaultCompactionThreshold
	}
	switch {
	case flagValue != 0:
		// Explicit but out of range: the caller meant to set it, so say so.
		warning = fmt.Sprintf("ignoring invalid -compaction-threshold %v; using %v", flagValue, threshold)
	case cfg != nil && (cfg.CompactionThreshold < 0 || cfg.CompactionThreshold > 1):
		// Present but invalid. 0 is the silent unset (see the Config doc);
		// anything else outside (0,1] warns.
		warning = fmt.Sprintf("ignoring invalid config.json compaction-threshold %v; using %v", cfg.CompactionThreshold, threshold)
	}
	return threshold, warning
}

// ResolveCompactionMaxElidePercent returns the effective compaction
// elide-fraction tripwire percentage and a warning string, mirroring
// ResolveCompactionThreshold's invalid-value pattern: 0 (unset) means
// DefaultCompactionMaxElidePercent, values in 1-100 are honored as-is, and
// anything else falls back to the default with a warning.
func ResolveCompactionMaxElidePercent(cfg *Config) (percent int, warning string) {
	if cfg == nil {
		return DefaultCompactionMaxElidePercent, ""
	}
	if cfg.CompactionMaxElidePercent >= 1 && cfg.CompactionMaxElidePercent <= 100 {
		return cfg.CompactionMaxElidePercent, ""
	}
	if cfg.CompactionMaxElidePercent == 0 {
		return DefaultCompactionMaxElidePercent, ""
	}
	return DefaultCompactionMaxElidePercent,
		fmt.Sprintf("ignoring invalid config.json compaction-max-elide-percent %d; using %d",
			cfg.CompactionMaxElidePercent, DefaultCompactionMaxElidePercent)
}

// ResolveCompactionProtectedFloor returns the effective score floor (as a
// percentage) under which protected segment kinds may be elided, mirroring
// ResolveCompactionThreshold's invalid-value pattern: 0 (unset) means
// DefaultCompactionProtectedFloorPercent, values in 1-100 are honored
// as-is, and anything else falls back to the default with a warning.
func ResolveCompactionProtectedFloor(cfg *Config) (percent int, warning string) {
	if cfg == nil {
		return DefaultCompactionProtectedFloorPercent, ""
	}
	if cfg.CompactionProtectedFloor >= 1 && cfg.CompactionProtectedFloor <= 100 {
		return cfg.CompactionProtectedFloor, ""
	}
	if cfg.CompactionProtectedFloor == 0 {
		return DefaultCompactionProtectedFloorPercent, ""
	}
	return DefaultCompactionProtectedFloorPercent,
		fmt.Sprintf("ignoring invalid config.json compaction-protected-floor %d; using %d",
			cfg.CompactionProtectedFloor, DefaultCompactionProtectedFloorPercent)
}

// IsValidCompactionBackend reports whether backend is one of the accepted
// compaction-backend values (offline, stale).
func IsValidCompactionBackend(backend string) bool {
	return backend == CompactionBackendOffline || backend == CompactionBackendStale
}

// IsValidCompactionModel reports whether id is usable as a compaction-model
// pin. WHY the check is this shallow: the id goes on the wire untouched, so
// only structural junk is refused here and the provider keeps the authority
// over real names. Rejected: an empty or whitespace-only value, more than 128
// characters (no provider names a model that long — an over-long value is a
// paste accident), any rune that is a space or a control character, and a
// value carrying no letter or digit at all. The space/control scan runs over
// the RAW string, before any trimming, because a model id is one token: the
// space in the middle of "a b" is invalid even though surrounding whitespace
// is trimmed by the resolver. Deliberately accepted: "/", "~", ".", "-" and
// "_" plus upper case — all legal in real model ids ("~typesafe/jev-latest",
// "jev-2.5", "MyModel-1") — and the value is never lowercased, because
// rewriting an id would send the request to a model nobody named. Anything a
// check this shallow cannot see is the provider's call, and the resolver
// warns rather than guessing.
func IsValidCompactionModel(id string) bool {
	if strings.TrimSpace(id) == "" {
		return false
	}
	if len(id) > 128 {
		return false
	}
	hasAlnum := false
	for _, r := range id {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			hasAlnum = true
		}
	}
	return hasAlnum
}

// ResolveCompactionBackend returns the effective compaction-backend value
// from config.json plus a warning, mirroring ResolveCompactionMode's
// invalid-value pattern. Precedence: a set config value WINS — scoring goes
// exactly where the user pointed it, and the env-based backend resolution
// (JEV_API / auto-detection inside compaction.ResolveBackendEnv) is only
// consulted when this entry is ABSENT. So:
//
//   - ("", "") — unset (or a nil config): the caller resolves a backend
//     from the environment as before.
//   - ("offline", "") — the offline scripted scorer; the caller builds the
//     offline pipeline and never resolves a backend or needs a key.
//   - ("stale", "") — judge-free supersession/staleness compaction; the
//     caller builds the stale-only pipeline and never resolves a backend.
//   - ("", warning) — an unrecognized value: the config entry is ignored
//     with the warning, and the caller falls back to the env-based
//     resolution.
//
// The warning names the config key so the user can fix the typo in
// config.json rather than guess which entry was rejected.
func ResolveCompactionBackend(cfg *Config) (backend string, warning string) {
	if cfg == nil || cfg.CompactionBackend == "" {
		return "", ""
	}
	if IsValidCompactionBackend(cfg.CompactionBackend) {
		return cfg.CompactionBackend, ""
	}
	return "", fmt.Sprintf("ignoring invalid config.json compaction-backend %q (known values: %s, %s); resolving the backend from the environment",
		cfg.CompactionBackend, CompactionBackendOffline, CompactionBackendStale)
}

// ResolveCompactionModel returns the effective compaction-model value from
// config.json plus a warning, mirroring ResolveCompactionBackend's shape.
// Precedence: a set config value WINS over the JEV_MODEL env var, which the
// caller layers over the registry default only when this entry is ABSENT. So:
//
//   - ("", "") — unset (or a nil config): the caller sends the resolved
//     backend's compiled-in id, and JEV_MODEL still applies if it is set.
//   - ("~typesafe/jev-lts", "") — a valid pin, TRIMMED of surrounding
//     whitespace and otherwise sent verbatim to whatever backend resolves.
//   - ("", warning) — a value that is not one whitespace-free token of at
//     most 128 characters: the config entry is ignored with the warning.
//
// The invalid value falls back to the EMPTY return rather than to a default
// string: empty already means "send the resolved backend's built-in id", so
// there is no DefaultCompactionModel const to invent and no chance of pinning
// every run to a model the user never chose.
func ResolveCompactionModel(cfg *Config) (model string, warning string) {
	if cfg == nil {
		return "", ""
	}
	trimmed := strings.TrimSpace(cfg.CompactionModel)
	if trimmed == "" {
		return "", ""
	}
	if IsValidCompactionModel(trimmed) {
		return trimmed, ""
	}
	return "", fmt.Sprintf("ignoring invalid config.json compaction-model %q (a model id is one whitespace-free token of at most 128 characters); sending the resolved backend's built-in id",
		cfg.CompactionModel)
}

// IsValidCompactionDegrade reports whether degrade is one of the accepted
// compaction-degrade values (lossy, off).
func IsValidCompactionDegrade(degrade string) bool {
	return degrade == CompactionDegradeLossy || degrade == CompactionDegradeOff
}

// ResolveCompactionDegrade returns the effective compaction-degrade value and
// a warning string, mirroring ResolveCompactionMode's shape and warning voice:
// unset (or a nil config) means DefaultCompactionDegrade with no warning, a
// valid value is honored as-is, and anything else falls back to the default
// with a warning naming the bad value, the accepted vocabulary and the key to
// fix.
func ResolveCompactionDegrade(cfg *Config) (mode string, warning string) {
	if cfg == nil || cfg.CompactionDegrade == "" {
		return DefaultCompactionDegrade, ""
	}
	if IsValidCompactionDegrade(cfg.CompactionDegrade) {
		return cfg.CompactionDegrade, ""
	}
	return DefaultCompactionDegrade,
		fmt.Sprintf("ignoring invalid config.json compaction-degrade %q (known values: %q, %q); using %q",
			cfg.CompactionDegrade, CompactionDegradeLossy, CompactionDegradeOff, DefaultCompactionDegrade)
}

// ResolveCompactionCacheEconomics resolves the optional cache break-even guard
// configuration. When CompactionCacheGuard is false (default) or cfg is nil,
// it returns (nil, ""). Invalid price or pressure fields warn and fall back to
// compaction package defaults.
func ResolveCompactionCacheEconomics(cfg *Config) (*compaction.CacheEconomics, string) {
	if cfg == nil || !cfg.CompactionCacheGuard {
		return nil, ""
	}
	var warnings []string
	econ := compaction.CacheEconomics{
		PriceInput:      compaction.DefaultCachePriceInput,
		PriceCacheRead:  compaction.DefaultCachePriceRead,
		PressurePercent: compaction.DefaultPressurePercent,
	}
	if cfg.CompactionCachePriceInput > 0 {
		econ.PriceInput = cfg.CompactionCachePriceInput
	} else if cfg.CompactionCachePriceInput < 0 {
		warnings = append(warnings, fmt.Sprintf("ignoring invalid config.json compaction-cache-price-input %v; using %v", cfg.CompactionCachePriceInput, econ.PriceInput))
	}
	if cfg.CompactionCachePriceRead > 0 {
		econ.PriceCacheRead = cfg.CompactionCachePriceRead
	} else if cfg.CompactionCachePriceRead < 0 {
		warnings = append(warnings, fmt.Sprintf("ignoring invalid config.json compaction-cache-price-read %v; using %v", cfg.CompactionCachePriceRead, econ.PriceCacheRead))
	}
	if cfg.CompactionCachePriceWrite > 0 {
		econ.PriceCacheWrite = cfg.CompactionCachePriceWrite
	} else if cfg.CompactionCachePriceWrite < 0 {
		warnings = append(warnings, fmt.Sprintf("ignoring invalid config.json compaction-cache-price-write %v; using %gx input", cfg.CompactionCachePriceWrite, compaction.DefaultCacheWriteMult))
	}
	if cfg.CompactionPressurePercent >= 1 && cfg.CompactionPressurePercent <= 100 {
		econ.PressurePercent = cfg.CompactionPressurePercent
	} else if cfg.CompactionPressurePercent != 0 {
		warnings = append(warnings, fmt.Sprintf("ignoring invalid config.json compaction-pressure-percent %d; using %d", cfg.CompactionPressurePercent, econ.PressurePercent))
	}
	return &econ, strings.Join(warnings, "; ")
}

// ResolveCompactionRetrieval returns whether the compaction store's
// retrieve() read side is enabled, mirroring ResolveAutocompact's resolver
// shape (value plus warning). The switch is a plain boolean defaulting to
// false: absent means retrieval never runs. A bool config entry has no
// invalid VALUE — a wrong-typed config.json value fails the whole parse —
// so the warning return carries
// the one invalid COMBINATION instead: retrieval enabled while
// compaction-mode is not "enabled". The record store only fills when
// relocation runs (mode "enabled"), so in shadow or off mode retrieval
// would score an eternally empty store and inject nothing; the resolver
// still honors the switch (harmless no-op) and lets the warning explain.
func ResolveCompactionRetrieval(cfg *Config) (enabled bool, warning string) {
	if cfg == nil || !cfg.CompactionRetrieval {
		return false, ""
	}
	mode, _ := ResolveCompactionMode(cfg)
	if mode != CompactionModeEnabled {
		return true, fmt.Sprintf("config.json compaction-retrieval has no effect while compaction-mode is %q: the record store only fills in %q mode",
			mode, CompactionModeEnabled)
	}
	return true, ""
}

// ResolveCompactionProfile returns whether profile-at-admission is on.
// Like ResolveCompactionRetrieval the value is a plain boolean, so the
// warning return carries the one inert COMBINATION: profiling while
// compaction-mode is "off" (scoring never runs, so no profile is ever
// asked). In "shadow" mode profiling is meaningful — the shadow entries
// carry the profiles even though nothing is relocated.
func ResolveCompactionProfile(cfg *Config) (on bool, warning string) {
	if cfg == nil || !cfg.CompactionProfile {
		return false, ""
	}
	if mode, _ := ResolveCompactionMode(cfg); mode == CompactionModeOff {
		return true, fmt.Sprintf("config.json compaction-profile has no effect while compaction-mode is %q: nothing is scored",
			mode)
	}
	return true, ""
}

// ResolveCompactionInjectionThresholdPercent returns the effective
// quarantine threshold as a percentage: 0 (unset) means
// DefaultCompactionInjectionThresholdPercent, 1-100 are honored, anything
// else falls back with a warning (the ResolveCompactionMaxElidePercent
// pattern).
func ResolveCompactionInjectionThresholdPercent(cfg *Config) (percent int, warning string) {
	if cfg == nil {
		return DefaultCompactionInjectionThresholdPercent, ""
	}
	if cfg.CompactionInjectionThresholdPercent >= 1 && cfg.CompactionInjectionThresholdPercent <= 100 {
		return cfg.CompactionInjectionThresholdPercent, ""
	}
	if cfg.CompactionInjectionThresholdPercent == 0 {
		return DefaultCompactionInjectionThresholdPercent, ""
	}
	return DefaultCompactionInjectionThresholdPercent,
		fmt.Sprintf("ignoring invalid config.json compaction-injection-threshold-percent %d; using %d",
			cfg.CompactionInjectionThresholdPercent, DefaultCompactionInjectionThresholdPercent)
}

// ResolveCompactionGateOn returns the effective gate_on value: unset or
// "keep" gates on the keep question; "role:<name>" with a known role gates
// on that role's probability. Anything else falls back to "keep" with a
// warning.
func ResolveCompactionGateOn(cfg *Config) (gateOn string, warning string) {
	if cfg == nil || cfg.CompactionGateOn == "" || cfg.CompactionGateOn == "keep" {
		return "keep", ""
	}
	if role, ok := strings.CutPrefix(cfg.CompactionGateOn, "role:"); ok && IsCompactionRole(role) {
		return cfg.CompactionGateOn, ""
	}
	return "keep", fmt.Sprintf("ignoring invalid config.json compaction-gate-on %q (known values: \"keep\" or \"role:<%s>\"); using \"keep\"",
		cfg.CompactionGateOn, strings.Join(CompactionRoleNames, "|"))
}

// ResolveCompactionProtectedRoles returns the protected role names,
// dropping unknown entries (each dropped one joins the warning; the rest
// still protect). Order is preserved, duplicates collapse to one.
func ResolveCompactionProtectedRoles(cfg *Config) (roles []string, warning string) {
	if cfg == nil || len(cfg.CompactionProtectedRoles) == 0 {
		return nil, ""
	}
	seen := map[string]bool{}
	var dropped []string
	for _, r := range cfg.CompactionProtectedRoles {
		if !IsCompactionRole(r) {
			dropped = append(dropped, r)
			continue
		}
		if seen[r] {
			continue
		}
		seen[r] = true
		roles = append(roles, r)
	}
	if len(dropped) > 0 {
		warning = fmt.Sprintf("ignoring unknown config.json compaction-protected-roles %s (known roles: %s)",
			strings.Join(dropped, ", "), strings.Join(CompactionRoleNames, ", "))
	}
	return roles, warning
}

// ResolveCompactionQuarantineRejected returns the configured
// quarantine-rejected switch, nil (unset) meaning the reference default of
// true (the pipeline applies it).
func ResolveCompactionQuarantineRejected(cfg *Config) *bool {
	if cfg == nil {
		return nil
	}
	return cfg.CompactionQuarantineRejected
}

// CompactionSegmentKinds lists the segment kinds (mirrors
// compaction.SegmentKind values — same no-import duplication convention)
// accepted as the "/<kind>" part of a compaction-thresholds key.
var CompactionSegmentKinds = []string{"text", "json", "log", "stacktrace",
	"table", "code", "diff"}

// IsCompactionSegmentKind reports whether kind is a known segment kind.
func IsCompactionSegmentKind(kind string) bool {
	for _, k := range CompactionSegmentKinds {
		if k == kind {
			return true
		}
	}
	return false
}

// ResolveCompactionThresholds returns the per-source elision cutoff
// overrides: keys must be "tool:<name>" or "tool:<name>/<kind>" (known
// kind), values must be in (0,1]. Malformed entries are dropped and joined
// into the warning; valid ones still apply.
func ResolveCompactionThresholds(cfg *Config) (thresholds map[string]float64, warning string) {
	if cfg == nil || len(cfg.CompactionThresholds) == 0 {
		return nil, ""
	}
	var dropped []string
	thresholds = map[string]float64{}
	for key, value := range cfg.CompactionThresholds {
		if err := validThresholdKey(key); err != nil {
			dropped = append(dropped, fmt.Sprintf("%q (%s)", key, err))
			continue
		}
		if value <= 0 || value > 1 {
			dropped = append(dropped, fmt.Sprintf("%q (value %v outside (0,1])", key, value))
			continue
		}
		thresholds[key] = value
	}
	if len(dropped) > 0 {
		// Deterministic warning order for the map iteration.
		sort.Strings(dropped)
		warning = fmt.Sprintf("ignoring invalid config.json compaction-thresholds %s (keys: \"tool:<name>\" or \"tool:<name>/<kind>\", values (0,1])",
			strings.Join(dropped, ", "))
	}
	if len(thresholds) == 0 {
		return nil, warning
	}
	return thresholds, warning
}

// validThresholdKey checks one compaction-thresholds key shape.
func validThresholdKey(key string) error {
	base, kind, hasKind := strings.Cut(key, "/")
	if hasKind && !IsCompactionSegmentKind(kind) {
		return fmt.Errorf("unknown segment kind %q", kind)
	}
	name, ok := strings.CutPrefix(base, "tool:")
	if !ok || name == "" {
		return fmt.Errorf(`expected "tool:<name>" or "tool:<name>/<kind>"`)
	}
	for _, r := range name {
		if r == '_' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			continue
		}
		return fmt.Errorf("tool name %q must be [A-Za-z0-9_]+", name)
	}
	return nil
}

// ResolveShowTodoPane returns whether the todos side pane should be open
// when the TUI starts: only an explicit "show-todo-pane": true opens it at
// startup. Absent, the pane starts closed and AutoOpenTodoPane opens it once
// todos exist. Terminal width is not considered here: the TUI keeps the pane
// closed below 85 columns.
func (cfg *Config) ResolveShowTodoPane() bool {
	return cfg != nil && cfg.ShowTodoPane != nil && *cfg.ShowTodoPane
}

// AutoOpenTodoPane returns whether the pane opens by itself the first time
// todos are created. That is the default (entry absent); an explicit
// "show-todo-pane" value, true or false, takes that decision away.
func (cfg *Config) AutoOpenTodoPane() bool {
	return cfg == nil || cfg.ShowTodoPane == nil
}

func nonEmptyEnv(lookup EnvLookup, key string) (string, bool) {
	if lookup == nil {
		return "", false
	}

	value, ok := lookup(key)
	if !ok || value == "" {
		return "", false
	}

	return value, true
}

func ensureSecureConfigPermissions(configDir, configPath string) error {
	if runtime.GOOS == "windows" {
		return nil
	}

	if err := tightenPermission(configDir, configDirPerm); err != nil {
		return fmt.Errorf("failed to set config directory permissions: %w", err)
	}

	if err := tightenPermission(configPath, configFilePerm); err != nil {
		return fmt.Errorf("failed to set config file permissions: %w", err)
	}

	return nil
}

func tightenPermission(path string, required os.FileMode) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}

	if info.Mode().Perm() == required {
		return nil
	}

	return os.Chmod(path, required)
}

// GetModelForAgent returns the ModelSetting for a given agent type.
// If not found, it returns false.
func (cfg *Config) GetModelForAgent(agentType string) (ModelSetting, bool) {
	if cfg == nil || cfg.AgentModels == nil || cfg.Models == nil {
		return ModelSetting{}, false
	}
	modelRef, exists := cfg.AgentModels[agentType]
	if !exists {
		return ModelSetting{}, false
	}
	return cfg.GetModelByRef(modelRef)
}

// GetModelByRef resolves a model reference (ModelSetting.ID or fallback
// ModelSetting.Model) against cfg.Models.
func (cfg *Config) GetModelByRef(modelRef string) (ModelSetting, bool) {
	if cfg == nil || cfg.Models == nil || modelRef == "" {
		return ModelSetting{}, false
	}
	// Prefer stable IDs so providers exposing the same model name remain
	// distinguishable.
	for _, m := range cfg.Models {
		if m.ID != "" && m.ID == modelRef {
			return m, true
		}
	}
	// Backward compatibility for existing name-based agent_models entries.
	for _, m := range cfg.Models {
		if m.Model == modelRef {
			return m, true
		}
	}
	return ModelSetting{}, false
}

// AutocompactWarnings returns one warning per models[] entry whose
// jev-autocompact-percent value parses (otherwise the strict parse aborts)
// but is outside the valid 1-100 range. The global threshold applies for that
// model until the entry is fixed, exactly like an out-of-range global
// jev-autocompact-percent warns and falls back to the default. The warnings
// name the model entry (its id, or its model name when no id is set) and the
// bad value so the user can locate the offending line. A nil config has no
// entries and returns nil.
func (cfg *Config) AutocompactWarnings() []string {
	if cfg == nil {
		return nil
	}
	var warnings []string
	for _, m := range cfg.Models {
		v := m.JevAutocompactPercent
		if v == 0 || (v >= 1 && v <= 100) {
			continue
		}
		name := m.ID
		if name == "" {
			name = m.Model
		}
		warnings = append(warnings, fmt.Sprintf(
			"ignoring invalid config.json models[%s] jev-autocompact-percent %d; using the global jev-autocompact-percent for this model",
			name, v))
	}
	return warnings
}

// AutocompactPercentForAgent resolves the effective JEV auto-compaction
// trigger percentage for one agent type. Resolution order: the
// agent_models-routed model entry's per-model override (when valid, 1-100) >
// the global jev-autocompact-percent (already validated and normalized by
// ResolveAutocompact) > DefaultJevAutocompactPercent, which the caller passes
// as the global. A nil config or an agent type with no model entry just uses
// the global. The percent keys off the agent's own model because that is
// whose context window fills.
func (cfg *Config) AutocompactPercentForAgent(agentType string, global int) int {
	if cfg == nil || agentType == "" {
		return global
	}
	setting, ok := cfg.GetModelForAgent(agentType)
	if !ok {
		return global
	}
	if override, ok := setting.AutocompactPercentOverride(); ok {
		return override
	}
	return global
}

// SaveConfig atomically writes the configuration back to the default
// config.json, LateConfigDir()/config.json. A degraded config (loaded from
// an invalid config.json) is never saved: the caller must fix or remove the
// file first, so a fallback default can never clobber the user's hand-edited
// config. Write another file with SaveConfigTo.
func SaveConfig(cfg *Config) error {
	// Guarded before the config directory is resolved, exactly as this
	// function always did, so the refusal is the error a caller sees even
	// when the directory lookup would fail too.
	if err := saveGuard(cfg); err != nil {
		return err
	}
	lateConfigDir, err := pathutil.LateConfigDir()
	if err != nil {
		return err
	}
	return SaveConfigTo(cfg, filepath.Join(lateConfigDir, "config.json"))
}

// saveGuard rejects the two configs that must never reach the writer. It is
// idempotent: the shared writer calls it, and SaveConfig calls it once more
// before resolving the config directory so the refusal wins over a directory
// lookup failure, exactly as it always did.
func saveGuard(cfg *Config) error {
	// A nil config is a caller bug, not an empty config: MarshalIndent(nil)
	// yields the literal "null", which would replace a real config.json with
	// a file LoadConfig refuses to parse.
	if cfg == nil {
		return fmt.Errorf("refusing to save config: nil config")
	}
	// A degraded config was never loaded from the file it would overwrite.
	if cfg.Degraded {
		return fmt.Errorf("refusing to save config: it was loaded from an invalid config.json; fix or remove the file first")
	}
	return nil
}

// SaveConfigTo atomically writes cfg to an explicit path, using the very same
// sequence SaveConfig uses for config.json: temp file in the target directory,
// 0600 before the first byte, fsync, then rename over the destination (so a
// crash leaves either the old file or the new one, never a half-written file).
//
// It exists because the hardcoded destination is not the only config file
// worth writing: a late-podman project config lives at
// <workspace>/.late/podman-config.json, is staged into the container as that
// container's config.json, and inside the container the mounted workspace is
// the only durable place to write.
//
// The permissions policy is deliberately different for a NON-default path.
// Late owns ~/.config/late, so for the default path it hardens the whole
// directory on every write (tightenConfigDirPermission before the write,
// ensureSecureConfigPermissions after it). Neither is right for a file that
// may live inside the user's repository:
//
//   - the parent directory is created with 0700 ONLY when it does not exist
//     yet, and an existing directory is NEVER chmod'ed — a repo's .late
//     directory must keep whatever mode the user chose, and silently rewriting
//     it on save would be an unrequested change to the working tree;
//   - neither tightenConfigDirPermission nor ensureSecureConfigPermissions is
//     applied: they exist to tighten ~/.config/late and would chmod above a
//     path the user picked;
//   - the FILE itself is still forced to 0600 (the temp file before any
//     content is written, the renamed file afterwards), because config files
//     carry model API keys — secrecy of the contents is not optional even
//     when the enclosing directory's mode is the user's business.
//
// Both refusals documented on SaveConfig apply here as well: a nil config and
// a degraded one are rejected before anything is created, chmod'ed or
// renamed.
func SaveConfigTo(cfg *Config, path string) error {
	return writeConfigAtomic(cfg, path, isDefaultConfigPath(path))
}

// isDefaultConfigPath reports whether path is the file SaveConfig writes by
// default, and therefore whether late's own hardening rules apply to it. When
// the config directory cannot be resolved there is nothing to compare
// against, and the path is treated as a project file: the conservative choice,
// because that policy never chmods a directory that might belong to a
// repository.
func isDefaultConfigPath(path string) bool {
	lateConfigDir, err := pathutil.LateConfigDir()
	if err != nil {
		return false
	}
	return filepath.Clean(path) == filepath.Join(lateConfigDir, "config.json")
}

// writeConfigAtomic is the shared body of SaveConfig and SaveConfigTo.
// isDefault selects the permissions policy described on SaveConfigTo: true
// hardens the config directory the way late always has, false creates a
// missing parent only and leaves any existing directory's mode alone.
func writeConfigAtomic(cfg *Config, path string, isDefault bool) error {
	if err := saveGuard(cfg); err != nil {
		return err
	}

	// The temp file must live on the destination's filesystem: os.Rename
	// across devices fails, which would leave the write non-atomic.
	dir := filepath.Dir(path)
	if isDefault {
		if err := tightenConfigDirPermission(dir); err != nil {
			return err
		}
	} else if err := ensureConfigParentDir(dir); err != nil {
		return err
	}

	// omitempty is the whole marshalling policy here, and it is why no field of
	// this struct can write JSON null: a nil map or slice means "the file never
	// said anything", and `"enabled_tools": null` is a sentence nobody typed
	// and a reader cannot tell apart from "no tools". The one distinction that
	// is NOT kept is nil versus an EMPTY map, because the loader already
	// refuses to make it — LoadConfig fills a nil EnabledTools and an empty one
	// with the same defaults — so omitting `{}` drops no information a
	// round-trip could have recovered. A user who means "these tools are off"
	// names them false, which is a non-empty map and lands in the file.
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}

	tmpFile, err := os.CreateTemp(dir, ".config-*.json.tmp")
	if err != nil {
		return fmt.Errorf("failed to create temporary config: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	if err := tmpFile.Chmod(configFilePerm); err != nil {
		tmpFile.Close()
		return fmt.Errorf("failed to secure temporary config: %w", err)
	}
	if _, err := tmpFile.Write(data); err != nil {
		tmpFile.Close()
		return fmt.Errorf("failed to write temporary config: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		tmpFile.Close()
		return fmt.Errorf("failed to sync temporary config: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("failed to close temporary config: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("failed to replace config: %w", err)
	}
	if isDefault {
		return ensureSecureConfigPermissions(dir, path)
	}
	// rename carries the temp file's 0600 over, but state the invariant
	// explicitly: this file may hold model API keys whatever pre-created it.
	if err := os.Chmod(path, configFilePerm); err != nil {
		return fmt.Errorf("failed to set config file permissions: %w", err)
	}
	return nil
}

// ensureConfigParentDir creates dir with 0700 when it does not exist yet and
// never chmods a directory that already exists: for a config inside a working
// tree (e.g. <workspace>/.late) the directory's mode belongs to the user's
// repository, and tightening it on every save would change files nobody asked
// late to touch.
func ensureConfigParentDir(dir string) error {
	_, err := os.Stat(dir)
	if err == nil {
		return nil
	}
	if !os.IsNotExist(err) {
		return fmt.Errorf("failed to inspect config directory: %w", err)
	}
	if err := os.MkdirAll(dir, configDirPerm); err != nil {
		return fmt.Errorf("failed to create config directory: %w", err)
	}
	return nil
}

func tightenConfigDirPermission(configDir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	if err := tightenPermission(configDir, configDirPerm); err != nil {
		return fmt.Errorf("failed to set config directory permissions: %w", err)
	}
	return nil
}
