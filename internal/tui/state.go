package tui

import (
	"context"
	"fmt"
	"late/internal/client"
	"late/internal/common"
	"late/internal/compaction"
	"late/internal/config"
	"late/internal/configenv"
	"late/internal/git"
	"late/internal/session"
	"strings"
	"time"

	"charm.land/bubbles/v2/filepicker"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/glamour/v2"
)

// ValidationState represents the current state of the TUI interaction.
type ValidationState int

const (
	StateIdle ValidationState = iota
	StateThinking
	StateStreaming
	StateConfirmTool
	StateConfirmSubagent
	StateStopping
	StateContextWarning
)

type ViewState int

const (
	ViewChat ViewState = iota
	ViewHelp
	ViewDump
	ViewSubagent
	ViewFilePicker
	ViewCommitLog
	ViewRewind
	ViewThemes
	ViewModelPicker
	// ViewConfig is the read-only /config report: which config file is in
	// force, which layer won, and what a write there would be worth. Appended
	// last so no existing ViewState value moves.
	ViewConfig
	// ViewCompactionEdit is the interactive /compaction editor. It is the only
	// surface in this TUI that EDITS live state rather than reporting it: the
	// one place a user can change a compaction setting and have it take effect
	// in the RUNNING process (every other route — `late config edit`,
	// -compaction-setup-apply, the config menu's Compaction step — writes a
	// file for the NEXT start). That is why it gets a mode of its own instead
	// of being another read-only report beside /config, and why it owns its
	// whole keystroke set: a key that reached the chat input or the enter
	// chain from here could submit a prompt while the user was stepping a
	// threshold.
	//
	// Appended after ViewConfig for the same reason as that one: this iota's
	// values are positional and existing ones must not move.
	ViewCompactionEdit
	// ViewExpand is the read-only /expand report: what compaction archived
	// this session, and how to get any of it back. It is a report in the
	// /config sense, not an editor in the /compaction sense — restoring an
	// original WRITES a file and never mutates the store — so it owns its
	// whole key set like the other full-screen reports do. A key that leaked
	// out of here could submit a prompt or answer a pending tool approval
	// while the user was paging rows.
	//
	// Appended last for the same reason as the two above: this iota's values
	// are positional and existing ones must not move.
	ViewExpand
	// ViewStatus is the read-only /status report: what every segment of the
	// three footer rows means and how the segments relate to each other. It is
	// a report in the /config sense, not an editor in the /compaction sense —
	// it reads nothing and changes nothing, so a keypress on this page cannot
	// reach the record store, the config file or the compaction pipeline — and
	// it owns its whole key set like the other full-screen reports do, because
	// a keystroke that leaked out of here could submit a prompt or answer a
	// pending tool approval while the user was reading.
	//
	// Appended after the three above for the same reason: this iota's values
	// are positional and existing ones must not move.
	ViewStatus
	// ViewSubagents is upstream's read-only /subagents catalog. It is appended
	// after the fork's four reports for the reason every block above states:
	// this iota's values are positional, so a new surface joins at the end and
	// never moves a value an existing switch statement or test already relies
	// on.
	ViewSubagents
	// ViewCache is the read-only /cache report: prompt-cache reuse per
	// orchestrator request, read off the numbers the endpoint itself sent. It
	// is a report in the /status sense rather than an editor in the /compaction
	// sense — it reads the client's request ring and changes nothing, so a
	// keypress on this page cannot touch the record store, the config file or
	// the compaction pipeline — and it owns its whole key set like the other
	// full-screen reports do, because a keystroke that leaked out of here could
	// submit a prompt or answer a pending tool approval while the user was
	// reading a table.
	//
	// Unlike those it is DYNAMIC: its content is painted by the /cache dispatch
	// arm (SetContent(renderCacheView(m))) rather than by an updateViewport
	// branch, so this mode has no render branch in view.go on purpose.
	//
	// Appended last for the same reason as every block above: this iota's
	// values are positional and existing ones must not move.
	ViewCache
)

// Fixed layout heights
const (
	StatusBarHeight = 2
	AppPadding      = 0
	// InfoBarHeight is the extra footer row reserved when the info bar is
	// shown (toggled via /infobar). The info bar is a borderless single
	// line rendered below the status bar.
	InfoBarHeight = 1
	// CompactionBarHeight is the third footer row reserved for JEV/compaction
	// telemetry when the info bar is shown.
	CompactionBarHeight = 1
)

// CommandDef defines a slash command and its description.
type CommandDef struct {
	Name        string
	Description string
}

// AvailableCommands lists all slash commands available in the TUI.
//
// The slice is sorted by Name and pinned as such (plugin_test.go), so a new
// command goes exactly where its name sorts. /compaction sits DIRECTLY BEFORE
// /compose because that is where "compa" sorts before "compo" — and both
// neighbours are asserted: plugin_test.go requires the whole slice to stay
// alphabetical, config_view_test.go requires /config to sit directly after
// /compose. Inserting anywhere else breaks one of the two.
var AvailableCommands = []CommandDef{
	{Name: "/cache", Description: "Show prompt-cache reuse per request"},
	{Name: "/compaction", Description: "Edit JEV compaction settings and apply them live"},
	{Name: "/compose", Description: "Compose a message with an editor"},
	{Name: "/config", Description: "Show which config file is in force"},
	{Name: "/expand", Description: "List archived compaction output and restore it"},
	{Name: "/help", Description: "Show help and shortcuts"},
	{Name: "/infobar", Description: "Toggle the info bar"},
	{Name: "/jev-compact-context", Description: "Compact the conversation context with Jev"},
	{Name: "/log", Description: "View git commit log"},
	{Name: "/model", Description: "Select AI model for agents"},
	{Name: "/new", Description: "Start fresh conversation"},
	{Name: "/quit", Description: "Exit the application"},
	{Name: "/rewind", Description: "Rewind conversation history"},
	{Name: "/rewind-compose", Description: "Rewind to a prompt and edit it in $EDITOR"},
	{Name: "/status", Description: "Explain the status bar and compaction row"},
	{Name: "/subagents", Description: "Inspect loaded subagents"},
	{Name: "/themes", Description: "List and switch themes"},
	{Name: "/timestamps", Description: "Toggle message timestamps"},
	{Name: "/todos", Description: "Toggle live todo progress pane"},
}

// ThemeEntry is a TUI-side view of a plugin-provided theme. It contains
// only the fields needed to render the picker and rebuild a glamour
// renderer at runtime. We keep this struct local to the TUI (rather than
// importing plugin.ThemeInfo directly) to preserve the package layering.
type ThemeEntry struct {
	ID         string         // "<pluginname>:<themename>"
	PluginName string         // plugin that owns the theme
	ThemeName  string         // bare theme name (matches the JSON "name" field)
	Glamour    map[string]any // glamour style overrides, merged into base LateTheme
}

// SubagentEntry is a TUI-side view of a loaded subagent definition used by
// /subagents, /model, and info-bar model resolution without coupling tui to subagent.
type SubagentEntry struct {
	Name            string
	Description     string
	Source          string
	SourcePath      string
	Async           bool
	MaxTurns        int
	Model           string
	Tools           []string
	ToolsSpecified  bool
	DisallowedTools []string
	SystemPrompt    string
	BuiltIn         bool
}

// RenderBlock represents the line bounds of a rendered block in the viewport.
type RenderBlock struct {
	MessageIndex int    // -1 if active/streaming content
	Content      string // raw copyable content
	StartLine    int
	EndLine      int
}

// Retry failure-class verbs, stored in AppState.RetryVerb by the
// common.RetryEvent branch (the same verb the retry status line computes) so
// the recovery toast can match the class of the failure that was retried.
const (
	retryVerbConnectionLost   = "connection lost"
	retryVerbRejectedByAPI    = "request rejected by the API"
	retryVerbContextCompacted = "context limit hit — history auto-compacted, retrying"
)

// RewindEntry represents a user message that can be rewound to.
type RewindEntry struct {
	Index   int
	Content string
}

// AppState tracks the interactive state of a single orchestrator.
type AppState struct {
	Transcript           transcriptState
	State                ValidationState
	StreamingState       common.ContentEvent
	PendingConfirm       *ConfirmRequestMsg
	StatusText           string
	RenderedHistory      []string // Cache for rendered messages
	Closed               bool     // Whether the agent has finished its task
	PendingStop          bool     // Whether a stop has been requested
	TokenCount           int      // Estimated token count for current streaming content
	CumulativeTokenCount int      // Total tokens accumulated across entire session (all messages)
	Usage                client.Usage
	Perf                 perfState // inference speed of the current or last model call
	LastRenderTime       int64     // Unix milliseconds of the last render during streaming

	// Streaming render cache: paragraph-chunked incremental rendering
	StreamingStyledCache string // Fully assembled + styled output of all completed paragraphs
	StreamingChunkCount  int    // Number of complete source paragraphs already rendered

	// History token cache
	CachedHistoryTokens int // Cached total token count for completed history
	CachedHistoryLen    int // History length when tokens were last computed
	LastRealTokenCount  int // Last ground-truth token count from the API usage data

	// Performance caches
	LastStreamingContent string   // To avoid re-splitting if content hasn't changed
	LastChunks           []string // Cached result of splitMarkdownChunks
	LastTail             string   // Cached result of splitMarkdownChunks
	LastTotalContent     string   // To avoid redundant Viewport.SetContent calls
	CachedHistoryLines   []string // Completed history, split once for windowed streaming
	CachedHistoryBlocks  []RenderBlock
	CachedHistoryHashes  []uint64 // Content identity for same-length history mutations
	CachedWidth          int      // Viewport width at which history was rendered
	StreamingWindow      bool     // Viewport currently contains only the recent history window
	StreamingWindowStart int      // Full-history line represented by viewport line zero

	RenderBlocks []RenderBlock // Line ranges of rendered blocks

	ContextWarningShown bool // Whether the preflight context warning has been shown for the current input
	Error               error

	// RetryVerb records the failure class of the retry an agent is in:
	// retryVerbConnectionLost ("connection lost") for infra failures or
	// retryVerbRejectedByAPI ("request rejected by the API") for HTTP 400s.
	// It is set by common.RetryEvent and cleared by the next "thinking"
	// status as a silent safety net; recovery is announced separately by
	// the dedicated RecoveryEvent. Empty means the agent is not retrying.
	RetryVerb string

	// Stalled marks a child the liveness watchdog had to intervene on: it
	// showed no sign of life — no token, no tool call, no approval prompt — for
	// longer than the configured notice window, and the watchdog either said so
	// out loud or cancelled it so the parent's turn could continue.
	//
	// It is deliberately NOT a ValidationState. A quiet child is still a live
	// child: it holds its slot, its tab and its spinner, and pretending
	// otherwise would tell the footer the turn ended. Only these three fields
	// and the agent's status text change, which is what lets row 2 count
	// "N stalled" and row 1 name the agent without disturbing the busy
	// animation. StalledQuiet and StalledPhase are the numbers read at the
	// deciding moment — how long the silence was and what the agent was stuck
	// on — and they are what separates "quiet" from "waiting on your approval"
	// (the latter is StateConfirmTool/StateConfirmSubagent, and is never
	// auto-stopped). Set by common.StallEvent; cleared by the next real content
	// from this agent or by a terminal status (idle / closed / error), so a
	// recovered child stops advertising a stall it already grew out of.
	Stalled      bool
	StalledQuiet time.Duration
	StalledPhase string

	// AutocompactDisarmed records that the JEV auto-compaction trigger
	// already fired for the root agent's current crossing of the threshold
	// (the trigger watches the ROOT agent's state only — the compaction it
	// fires always rewrites the root session's history). It re-arms (clears)
	// once root usage falls below (percent-9)% of the context window —
	// typically right after a compaction shrank the history — or when /new
	// starts a fresh conversation. The footer badge, though, is read PER AGENT
	// (the focused agent), so a disarmed root never advertises
	// "jev ⚠ disarmed" on another agent's tab.
	AutocompactDisarmed bool

	// PayloadRecoveryUsed records that the one-shot 413 payload-recovery
	// compaction already ran for this agent's conversation: when the root
	// agent's request fails with the payload-too-large sentinel, the TUI
	// triggers exactly one compaction pass, then waits for the user (or the
	// next turn) rather than spinning a compact→retry→413 loop. /new clears
	// it together with AutocompactDisarmed.
	PayloadRecoveryUsed bool

	// ExpandHint is this agent's one-line footer row-3 affordance —
	// "archived <id>, /expand" for a single pointer, "<N> archived, /expand"
	// for more — shown on the compaction bar while its tab is focused.
	// It is per-agent because the pointers it advertises live in THIS agent's
	// history: a hint derived from the root's transcript would offer /expand on
	// a subagent tab that has nothing elided in view. Refreshed on the Update
	// goroutine when a compaction notice lands for this agent, cleared by /new;
	// never computed on the render path (this package's law: View does no IO and
	// no history scans).
	ExpandHint string

	// ToggledTools holds the tool calls whose expansion differs from the
	// global ShowToolOutput setting; a click on a call's row flips its entry.
	ToggledTools map[string]bool

	// CompactionNotices holds the transcript lines for the compactions that
	// have no marker in history — every mechanism except the lossy eviction
	// EvictOldestTurns already records (see the eviction-marker branch of the
	// transcript's "user" renderer). It is the EPHEMERAL half of "every
	// compaction shows up in the transcript": written only on the Update
	// goroutine, read by the render worker as immutable strings, never
	// persisted, and NEVER written into session.History — a history write
	// invalidates the frozen prompt-cache prefix (the very cost a compaction is
	// judged against) and taxes every later request with the marker's tokens.
	//
	// The last 6 survive; older ones drop off the front. The window is small on
	// purpose: a notice answers "what just happened to my context", and a line
	// about a pass from an hour ago — with numbers the following turns already
	// made stale — is noise rather than an answer.
	CompactionNotices []CompactionNoticeEntry
}

// clearStall drops the watchdog's stall markers once the agent shows a sign of
// life again or its turn ends. It also drops the status text, but only the
// stall's own wording — status text written by anything else (a retry line, a
// pinned error) is not this call's business.
//
// Called on the Update goroutine only, from the event branches that observe the
// agent doing something again or finishing.
func (s *AppState) clearStall() {
	if !s.Stalled {
		return
	}
	s.Stalled = false
	s.StalledQuiet = 0
	s.StalledPhase = ""
	if strings.HasPrefix(s.StatusText, "quiet ") {
		s.StatusText = ""
	}
}

// maxCompactionNotices is how many compaction lines one agent's transcript
// remembers. Six is "the last few things that happened to my context", which is
// the question the line answers; older passes have already reshaped every number
// below them, and a transcript that kept reporting them would advertise stale
// savings as if they were still on the table.
const maxCompactionNotices = 6

// appendCompactionNotice stores one notice with its instant and drops the oldest
// beyond the cap. It belongs on the Update goroutine only: the transcript reads
// the slice when it builds entries, and this is the single place that writes it.
//
// The trim COPIES ([:0:0]) rather than reslicing in place, so the array a render
// worker may still be walking is never rewritten — the notices cross into the
// worker as already-built strings, and keeping the old backing store immutable is
// what lets that stay true without a lock.
func appendCompactionNotice(s *AppState, notice common.CompactionNotice, at string) {
	s.CompactionNotices = append(s.CompactionNotices, CompactionNoticeEntry{CompactionNotice: notice, At: at})
	if over := len(s.CompactionNotices) - maxCompactionNotices; over > 0 {
		s.CompactionNotices = append(s.CompactionNotices[:0:0], s.CompactionNotices[over:]...)
	}
	// The entry list grew, so the rows must be rebuilt. The row cache is keyed on
	// entry content, so every existing row is reused; only the notice's rows are
	// new work.
	s.Transcript.dirty = true
}

// CompactionNoticeEntry is one compaction notice plus the instant it happened.
//
// The instant is not in common.CompactionNotice — deliberately: the notice is
// the executor's report of a PASS, and the executor has no business deciding
// when the view should file it. But the transcript places a notice BY TIME among
// the messages (see insertNoticesInOrder), and "when" arrives on
// CompactionNoticeMsg.At, so it is kept beside the value instead of stuffed into
// it. The notice itself is embedded rather than named, so every field reads
// through unchanged (n.Kind, n.TokensSaved) and one slice — not two in lockstep
// that can drift apart — holds the pair.
type CompactionNoticeEntry struct {
	common.CompactionNotice
	At string // RFC3339, the same shape a history message's timestamp uses; "" = unknown
}

// CompactionRunner runs one full-history context-compaction pass on the
// session behind the TUI: session.CompactContext with the compaction
// pipeline's scoring client and the shared elide store, persisting the
// mutated history when the run mutates (shadow runs only report).
// cmd/late/main.go wires the live session; tests inject stubs. A nil
// Model.Compactor means compaction is unavailable.
type CompactionRunner func(ctx context.Context) (session.CompactionReport, error)

// quitArmWindow is how long an exit keypress stays armed for its second
// press. Ctrl+C and Ctrl+D share it deliberately: the arm records that the
// user expressed an INTENT to exit, not which key carried it, and two exit
// keys inside the window are no accident. Sharing one constant is also what
// keeps the two gestures from drifting into different windows — and 2s is the
// value ctrl_d_test pins (the arm must land within [before+1900, before+2500]).
const quitArmWindow = 2 * time.Second

// quitArmWindowMS is quitArmWindow in the UnixMilli units QuitArmedUntil and
// its comparisons are kept in.
const quitArmWindowMS = int64(quitArmWindow / time.Millisecond)

type Model struct {
	cachedScreen   tea.View
	screenReady    bool
	screenDirty    bool
	framePending   bool
	lastFrame      time.Time
	Mode           ViewState
	Input          textarea.Model
	Viewport       viewport.Model
	Err            error
	Width          int
	Height         int
	Renderer       *glamour.TermRenderer
	InspectingTool bool
	LazyHistory    bool // When true, startup renders only the visible tail of history and defers older messages

	// Unified Orchestration
	Root    common.Orchestrator
	Focused common.Orchestrator

	// PluginToolRegistries receives the MCP/inline tool diff carried by
	// PluginChangeMsg: the subagent tool registry always, plus the root
	// session registry unless the orchestrator is planner-limited.
	PluginToolRegistries []*common.ToolRegistry

	// Per-Orchestrator states
	AgentStates map[string]*AppState

	// AutoSwitchViewOnSpawn focuses a newly spawned subagent's view on
	// ChildAddedEvent, so the user does not press TAB to switch manually.
	// The reverse direction is always on regardless of this flag: when the
	// focused agent closes, focus returns to its parent (or the root).
	// Set once from cmd/late/main.go after NewModel.
	AutoSwitchViewOnSpawn bool

	// Messenger for async tasks
	Messenger Messenger

	// Active spinner animation
	Spinner spinner.Model

	// File Picker
	FilePicker       filepicker.Model
	AttachedFiles    []string
	ShowFilePicker   bool
	ShowTodoPane     bool
	TodoPaneAuto     bool // opens the pane once todos exist; any manual /todos toggle disarms it
	TodoPaneFocused  bool
	TodoScrollOffset int

	// JEV history compaction (the /jev-compact-context command and the
	// auto-trigger). Compactor is nil when compaction is unavailable —
	// compaction-mode off, or no System One backend resolved — and the
	// command then reports the unavailable status instead of running.
	Compactor CompactionRunner

	// JevAutocompact enables the auto-trigger; JevAutocompactPercent is the
	// context-usage percentage that fires it (config jev-autocompact +
	// jev-autocompact-percent, resolved via config.ResolveAutocompact in
	// NewModel).
	JevAutocompact        bool
	JevAutocompactPercent int

	// CompactionHandoffPercent is the context-usage percentage (50..90,
	// default 80) at which pre-flight compaction runs and subagents initiate a
	// clean handoff summarization turn if they cannot shrink below it.
	CompactionHandoffPercent int

	// CompactionRunning is the shared in-flight guard: exactly one
	// CompactContext run (manual command or auto-trigger) may execute at a
	// time. Set when the run is dispatched, cleared by compactionResultMsg.
	CompactionRunning bool

	// compactionOwnerID names the agent a TUI-dispatched compaction run belongs
	// to for DISPLAY: it is the tab that shows "jev compacting…", and it is
	// always the agent whose StatusText says so (the focused agent for
	// /jev-compact-context, root for the auto-trigger and the 413 recovery).
	// It is NOT a second in-flight guard — CompactionRunning above stays the
	// single guard every gate reads. Set via beginCompactionRun, cleared via
	// endCompactionRun (update.go).
	compactionOwnerID     string
	compactionCancel      context.CancelFunc
	compactionEpoch       uint64
	activeCompactionEpoch uint64

	// CompactionApplies reports that the session's compaction mode is
	// "enabled" — the mode whose runs actually rewrite (shrink) history.
	// The 413 payload-recovery trigger only fires behind it: a shadow-mode
	// run would only report what a compaction would save, which cannot
	// recover a request the provider already rejected for size. Wired from
	// cmd/late/main.go (the resolved mode after its shadow fallback);
	// tests set it directly.
	CompactionApplies bool

	// Compaction is the display-only snapshot of compaction state the footer
	// renders (see CompactionFacts): mode and backend, whether scoring is
	// degraded, and the since-launch counters. It is written only by the
	// Update goroutine, on the CompactionStatusMsg case, so the render path
	// reads it without a lock.
	//
	// It does NOT drive behaviour: CompactionApplies above stays authoritative
	// for the 413 payload-recovery gate. The two cannot drift — main.go
	// derives both from the same resolved-mode local.
	Compaction CompactionFacts

	// /expand report state (see expand.go). These are written ONLY by the
	// keypress handlers in expand.go, so the render path reads them without
	// touching the store — the repo law that View/updateViewport do no file IO
	// and no store reads. Listing the archive at render time would run a disk
	// walk on every repaint.
	//
	// ExpandStore is the SAME *compaction.Store handle the expand tool reads,
	// wired once from cmd/late/main.go; sharing it is what keeps the view and
	// the tool agreeing about what is still recoverable. nil is a NORMAL
	// configuration — compaction off, or the store failed to open at start —
	// not an error, and every entry point here must tolerate it.
	ExpandStore       *compaction.Store
	ExpandPointerRefs []string // pointer LINES, not ids (see openExpandView)
	ExpandEntries     []ExpandEntry
	ExpandSelected    int
	ExpandStatus      string

	// Info bar (toggled via /infobar, persisted as config show-info-bar).
	// A view-level setting, not per-agent. PermissionMode is the resolved
	// config.PermissionMode* value, set once from cmd/late/main.go. turn
	// times the current or last user turn across all agents.
	ShowInfoBar    bool
	PermissionMode string
	turn           *turnTimer

	// Timestamps (toggled via /timestamps, persisted as config
	// show-timestamps). A view-level setting, not per-agent: when set,
	// every rendered transcript block that carries a message timestamp is
	// prefixed with its [HH:MM:SS] render of the recorded receive time.
	ShowTimestamps bool

	// VTECompat applies sanitizeVTE to every frame: the workaround for VTE
	// terminals painting their profile background after style resets.
	// Resolved from --vte-compat / LATE_VTE_COMPAT / config vte-compat in
	// cmd/late; NewModel defaults it on.
	VTECompat bool

	// graphemeWidth mirrors the renderer's width method: true once the
	// terminal confirmed Unicode mode 2027 (bubbletea then measures by
	// grapheme cluster, like lipgloss), false while it measures by wcwidth,
	// its default. See cellwidth.go.
	graphemeWidth bool

	// Message popup (double-click a transcript message) & Toast tracking
	MessageMenu     *messageMenu
	lastClickX      int
	lastClickY      int
	lastClickAt     int64 // unix ms of the last left click, 0 after a double click
	ToastMessage    string
	ToastExpireTime int64
	ToastWarning    bool
	// QuitArmedUntil is the UnixMilli deadline the NEXT exit keypress quits
	// before — 0 means disarmed. One field serves Ctrl+C and Ctrl+D: see
	// quitArmWindow for why the intent, not the key, is what is recorded.
	QuitArmedUntil  int64
	BootstrapStatus string

	// Model and config info (set from main.go after creation)
	ModelName            string // Active model name
	SubagentInfo         string // Subagent model/config description, empty if same as main
	DefaultSubagentModel string // Resolved default subagent model (from late_subagent_model / main fallback)
	CWD                  string // Current working directory, shown in status bar
	ShowCWD              bool   // Whether to show current working directory in status bar
	GitBranch            string // Current git branch name, if in a git repo

	// Subagent inspector & catalog
	SubagentEntries []SubagentEntry
	SubagentIndex   int
	SubagentDetail  bool

	// SafeMode is true when this run ignores every project-local `.late`
	// source: no project plugins, no project skills, no project MCP
	// servers, and no project-local approval allowlists. The status bar
	// advertises this for the whole session so the user always knows that
	// code from the current folder is not being executed.
	SafeMode bool

	// settingsWarnedKeys records which save destinations have already had the
	// unknown-top-level-key loss warning appended to their save report this
	// session, so a repeated save to the same path stays quiet after the
	// first note. Lazily initialized by persistSettings; touched only there
	// (Update runs on the bubbletea goroutine, like the rest of Model).
	settingsWarnedKeys map[string]bool

	// ConfigEnvironment is this run's config provenance, assigned by
	// cmd/late/main.go from its ONE configenv.Detect() call before the program
	// starts. /config renders from this value and nothing else: Detect
	// measures writability by creating and unlinking a probe file, so it must
	// never run inside Update/View (the rule CompactionFacts documents). A
	// fact this value does not carry is reported as "not probed", never
	// measured on the spot.
	ConfigEnvironment configenv.Environment

	// ShowToolOutput expands the detail of every finished tool call (ctrl+r).
	ShowToolOutput bool
	// reportCache holds Markdown-rendered subagent reports, which are costly to
	// rebuild on every transcript frame. It is keyed by theme, width and call.
	reportCache map[string]string

	// Configuration
	AppConfig              *config.Config
	ApplyOrchestratorModel func(config.ModelSetting) tea.Cmd

	// ListEndpointModels fetches the endpoint's advertised model ids. Injected by
	// cmd/late like ApplyOrchestratorModel: internal/tui owns no HTTP client, and
	// the picker has deadlocked once when network work ran on the Update goroutine
	// (see the comment above). A nil fetcher is a REFUSAL the picker reports as
	// "config only", never a crash: /model is reachable in a run that never wired
	// one (tests, and any future surface that has no endpoint to ask).
	ListEndpointModels func(ctx context.Context, setting config.ModelSetting) ([]string, error)

	// The /compaction editor's two callbacks into the running process, both
	// installed by cmd/late. Either one being nil is a REFUSAL the editor
	// prints, never a panic: /compaction is reachable in a run that never
	// wired a holder (compaction off, no backend), and "this session cannot
	// change compaction" is an answer rather than a crash.
	//
	// CompactionLiveSnapshot reads what the process is APPLYING RIGHT NOW into
	// a draft. It is called EXACTLY ONCE, from the /compaction dispatch when
	// the editor opens, and never from View (nor from any other key): the rule
	// CompactionFacts documents for the footer — the view does not go and
	// fetch state — plus a second reason specific to this screen. One read is
	// what makes the (!live) markers and the PENDING CHANGES list compare
	// against a single frozen moment; re-reading per frame would let the
	// baseline drift under the user's keys and a "no changes" line appear next
	// to an edit that is plainly on screen.
	//
	// CommitCompaction applies a draft, and with persist=true saves it. It runs
	// on a COMMAND goroutine, never on Update, and it must stay that way: the
	// adapter reaches the pipeline (ApplyGateConfig publishes a status) and the
	// holder's facts push, both of which deliver into the program with
	// p.Send — an unbuffered send whose only reader IS the Update goroutine.
	// Calling it from Update therefore self-deadlocks the whole app (the
	// model picker already learned this: ApplyOrchestratorModel returns a
	// tea.Cmd for exactly the reason). The /compaction key handler hands it to
	// a tea.Cmd and takes the outcome back as a compactionEditResultMsg, which
	// is also what makes Model.CEditBusy exist. Its outcome is a value, not an
	// error, because a refusal here is a normal answer.
	CommitCompaction       func(CompactionDraft, bool) CompactionEditOutcome
	CompactionLiveSnapshot func() CompactionDraft

	// Model picker fields
	ModelPickerAgents          []string
	ModelPickerModels          []string
	ModelPickerAgentIndex      int
	ModelPickerAgentSelections map[string]int

	// Live endpoint discovery for the /model picker (ListEndpointModels above).
	//
	// ModelPickerDiscovered holds the ids the endpoint advertised that NO
	// models[] entry describes; ModelPickerModels is always the merged candidate
	// list, so ←/→ walk configured and discovered candidates alike. A selection
	// is stored as an INDEX into that merged list, which means the index is only
	// ever valid against the list it was taken from: every list change re-anchors
	// each agent on its REFERENCE string (applyDiscoveredModels), because an
	// index that survives a reorder silently selects a different model.
	//
	// ModelPickerStatus is the picker's own status line, and the ONLY place a
	// failed discovery is reported: the configured list stays usable, so a
	// refusal that killed the picker would be a worse answer than a sentence.
	// ModelPickerWindow is the first candidate of the view's window; paging is
	// the view's concern, this field is the shared cursor.
	ModelPickerDiscovered []string
	ModelPickerLoading    bool
	ModelPickerStatus     string
	ModelPickerWindow     int

	// pendingModelPickerCommit is the Enter commit that is waiting on the D7
	// `y` confirm: a save that would move a model key into the PROJECT layer
	// (<workspace>/.late/podman-config.json, i.e. inside a working tree) is not
	// made until the user says so. It holds the fully staged Config — including
	// any models[] entry the commit creates — so `y` performs exactly the write
	// that was described, and any other key drops it with nothing written. The
	// staged config is never m.AppConfig, so a dropped commit cannot leak.
	pendingModelPickerCommit *stagedModelPickerCommit

	// modelListCancel / modelListEpoch guard the in-flight endpoint fetch,
	// copying compactionCancel / compactionEpoch above: the Cmd is the only
	// thing that may touch the network, and a result whose epoch is no longer
	// current belongs to a request the user already replaced or left.
	//
	// modelListCache remembers each endpoint's ids for the life of the session,
	// keyed by base URL, so reopening /model does not re-hit the network. It
	// holds MODEL IDS ONLY — never a key, never a header — because it is
	// reachable from everything a View/Debug dump can print.
	modelListCancel context.CancelFunc
	modelListEpoch  uint64
	modelListCache  map[string][]string

	// /compaction editor state (ViewCompactionEdit). Screen state only — the
	// values live in CompactionDraft, which is the editor's private copy of
	// what the live holder said when the screen opened, and every key mutates
	// THAT rather than the process, so esc can discard with no undo logic.
	//
	// CompactionDraft   the edited draft.
	// CEditCursor       the row cursor, an index into compactionEditRows.
	// CEditRowCursor    the cursor inside the row's own sub-list (the override
	//                   entries, or the role list), -1 meaning "the row list,
	//                   not the sub-list". Screen state, deliberately not in
	//                   the draft — see compactionEditRows' row-level steps,
	//                   which cannot see it and so drive the alphabetically
	//                   first override instead.
	// CEditTyping       true while a row's value is being typed into the
	//                   shared m.Input textarea (this repo has no second
	//                   textinput; the approval prompt's typed deny is the
	//                   precedent for a value typed inside a modal).
	// CEditTypeHint     what the open entry expects, e.g. "0.40".
	// CEditErr          the last rejected entry, kept until the next one so
	//                   the user can see what the parser refused.
	// CEditBusy       true while a commit runs on its command goroutine (see
	//                 applyCommit): the apply is off the Update goroutine, so
	//                 the screen has to say so and must refuse a second `a`/`y`
	//                 rather than run the same draft — and the same file write —
	//                 twice.
	// CEditOutcome      the last commit's result, printed under the table.
	// CEditApplied      the pristine snapshot the editor opened with: the
	//                   dirty check compares against THIS, not against
	//                   CompactionDraft's own Applied* pair, so "unapplied
	//                   changes discarded" cannot be spoiled by edits —
	//                   Applied* is refreshed by a commit, and the snapshot
	//                   must say what the screen was opened with.
	CompactionDraft CompactionDraft
	CEditCursor     int
	CEditRowCursor  int
	CEditTyping     bool
	CEditTypeHint   string
	CEditErr        string
	CEditBusy       bool
	CEditOutcome    *CompactionEditOutcome
	CEditApplied    CompactionDraft

	// Esc confirmation
	EscConfirmPending bool   // Show "are you sure?" when Esc pressed at main view
	escBgContent      string // Saved viewport content to show underneath the dialog

	// Paste detection
	lastInputLen int // Length of input after previous update, to detect pastes
	Pastes       map[string]string

	// Input history (ring buffer via slice)
	InputHistory   []string // Previously submitted prompts, oldest first
	HistoryIndex   int      // Current position: -1 = new input, 0 = oldest, len-1 = newest
	HistoryWorking string   // Temp save of current input when browsing history

	// Commit log view
	CommitEntries []git.CommitEntry
	CommitIndex   int
	CommitDetail  string // Full commit detail when viewing a single commit

	// Rewind view
	RewindEntries []RewindEntry
	RewindIndex   int
	// RewindCompose is true when ViewRewind was opened via /rewind-compose, so
	// Enter hands the selected prompt to $EDITOR instead of only rewinding.
	RewindCompose bool
	// RewindHistoryGen/RewindHasHistoryGen record the focused orchestrator's
	// history generation when the rewind list was built, so a list built from a
	// stale history is detected and rebuilt instead of rewinding to an index
	// that no longer names the message on screen.
	RewindHistoryGen    uint64
	RewindHasHistoryGen bool

	// Slash-command autocomplete
	ShowAutocomplete   bool
	AutocompleteItems  []CommandDef
	AutocompleteIndex  int
	AutocompleteOffset int
	AutocompleteKind   autocompleteKind

	// @file completion state (see filecomplete.go).
	autocompleteQuery     string     // file query the open dropdown was ranked for
	autocompleteSig       string     // query + index generation, to skip redundant re-ranking
	autocompleteDismissed string     // trigger the user closed with esc; stays closed until it changes
	fileIdx               *fileIndex // project files for @ completion; nil until the first scan lands
	fileIdxLoading        bool

	// Plugin-provided slash commands (registered at startup from plugins)
	PluginCommands []string // each entry should include leading slash, e.g. "/query"

	// RunningPluginAction describes an asynchronous plugin action currently
	// executing, or is empty when none is running. While set, the input box
	// is locked. RunningPluginActionVisibleAfter can defer its animated status
	// text so short actions do not flash an indicator.
	RunningPluginAction             string
	RunningPluginActionVisibleAfter time.Time

	// Plugin-provided message hook. Set at startup from
	// (*PluginManager).HookedMessage. When nil, outgoing user messages are
	// sent through unchanged; otherwise submitMessage runs it
	// asynchronously (see messageHookResultMsg in update.go).
	MessageHook func(string) string

	// Plugin-provided slash-command handler. Set at startup from
	// (*PluginManager).HandleCommand. When nil, plugin commands fall
	// through to plain-prompt dispatch (legacy behavior).
	//
	// signature: (ctx, name, args) -> (output, handled, err)
	//   - handled=false → caller should submit the original input as a
	//     plain user prompt.
	//   - handled=true && err==nil → handler ran; output may be empty
	//     (silent command) or non-empty (display as toast preview).
	//   - handled=true && err!=nil → surface the error as a toast.
	CommandHandler func(ctx context.Context, name string, args []string) (string, bool, error)

	// SelectedTheme records the namespaced theme id currently in use
	// ("<pluginname>:<themename>"). Empty means the bundled LateTheme.
	SelectedTheme string

	// Theme selector view (Set /themes to enter)
	ThemeEntries []ThemeEntry // populated from plugins at startup
	ThemeIndex   int          // cursor in the theme list when ViewThemes is active

	// Performance caches
	cachedRenderer      *glamour.TermRenderer
	cachedRendererWidth int
	LastFocusedID       string // To detect context switches and force viewport refresh

	// activeThemeStyles is the glamour style JSON GetRenderer builds new
	// per-width renderers from. Set by ApplyTheme; nil means "use the
	// bundled LateTheme" (the default before any theme is applied).
	activeThemeStyles []byte
}

func (m *Model) GetAgentState(id string) *AppState {
	if m.AgentStates == nil {
		m.AgentStates = make(map[string]*AppState)
	}
	if s, ok := m.AgentStates[id]; ok {
		return s
	}
	s := &AppState{
		State:       StateIdle,
		StatusText:  "Ready",
		PendingStop: false,
	}
	m.AgentStates[id] = s
	return s
}

// infoBarHeight returns the number of extra footer rows the info bar
// occupies right now. It mirrors the status bar's own visibility rule: the
// bar is hidden while the file picker is open, so no row is reserved.
func (m *Model) infoBarHeight() int {
	if m.ShowInfoBar && !m.ShowFilePicker {
		return InfoBarHeight
	}
	return 0
}

// compactionBarHeight returns the number of footer rows reserved for the third
// (JEV & compaction) sub-nav bar. Matches infoBarHeight's visibility rule.
func (m *Model) compactionBarHeight() int {
	if m.ShowInfoBar && !m.ShowFilePicker {
		return CompactionBarHeight
	}
	return 0
}

func (m *Model) hasActiveAgent() bool {
	for _, state := range m.AgentStates {
		if state.State != StateIdle && state.State != StateContextWarning {
			return true
		}
	}
	return false
}

// Messenger is an interface for sending messages to the TUI (implemented by tea.Program)
type Messenger interface {
	Send(msg tea.Msg)
}

// SetMessengerMsg is sent to initialize the messenger in the model
type SetMessengerMsg struct {
	Messenger Messenger
}

// SetThemes replaces the plugin-provided theme catalog used by the
// /themes picker. Pass nil/empty to clear. The list is copied so the caller
// may reuse its own slice safely.
func (m *Model) SetThemes(themes []ThemeEntry) {
	if len(themes) == 0 {
		m.ThemeEntries = nil
		m.ThemeIndex = 0
		return
	}
	m.ThemeEntries = make([]ThemeEntry, len(themes))
	copy(m.ThemeEntries, themes)
	// Reset cursor; pickers start at the top.
	m.ThemeIndex = 0
}

// SetSubagents replaces the active subagent catalog surfaced by /subagents and /model.
func (m *Model) SetSubagents(entries []SubagentEntry) {
	if len(entries) == 0 {
		m.SubagentEntries = nil
		m.SubagentIndex = 0
		m.SubagentDetail = false
		return
	}
	copied := make([]SubagentEntry, len(entries))
	for i, e := range entries {
		if e.Tools != nil {
			t := make([]string, len(e.Tools))
			copy(t, e.Tools)
			e.Tools = t
		}
		if e.DisallowedTools != nil {
			d := make([]string, len(e.DisallowedTools))
			copy(d, e.DisallowedTools)
			e.DisallowedTools = d
		}
		copied[i] = e
	}
	m.SubagentEntries = copied
	m.SubagentIndex = 0
	m.SubagentDetail = false
}

func (m *Model) subagentNames() []string {
	if len(m.SubagentEntries) == 0 {
		return []string{"coder", "researcher"}
	}
	names := make([]string, len(m.SubagentEntries))
	for i, e := range m.SubagentEntries {
		names[i] = e.Name
	}
	return names
}

func (m *Model) findSubagentEntry(name string) (SubagentEntry, bool) {
	for _, e := range m.SubagentEntries {
		if e.Name == name {
			return e, true
		}
	}
	return SubagentEntry{}, false
}

func (m *Model) effectiveSubagentModel(name string) (modelName string, sourceNote string) {
	if m.AppConfig != nil {
		if setting, ok := m.AppConfig.GetModelForAgent(name); ok {
			return setting.Model, "agent_models"
		}
	}
	if entry, ok := m.findSubagentEntry(name); ok && entry.Model != "" {
		if m.AppConfig != nil {
			if setting, ok := m.AppConfig.GetModelByRef(entry.Model); ok {
				return setting.Model, "frontmatter"
			}
		}
		return entry.Model, "frontmatter"
	}
	if m.DefaultSubagentModel != "" {
		return m.DefaultSubagentModel, "default"
	}
	if m.AppConfig != nil {
		resolved := config.ResolveSubagentSettings(m.AppConfig, config.ResolveOpenAISettings(m.AppConfig))
		if resolved.Model != "" {
			return resolved.Model, "default"
		}
	}
	return "default", "default"
}

// FormatSubagentInfo produces the concise SubagentInfo display string from
// configured per-agent models, frontmatter models, or the default subagent model.
func (m *Model) FormatSubagentInfo() string {
	var routed []string
	for _, name := range m.subagentNames() {
		if m.AppConfig != nil {
			if setting, ok := m.AppConfig.GetModelForAgent(name); ok {
				routed = append(routed, fmt.Sprintf("%s:%s", name, setting.Model))
				continue
			}
		}
		if entry, ok := m.findSubagentEntry(name); ok && entry.Model != "" {
			modelLabel := entry.Model
			if m.AppConfig != nil {
				if setting, ok := m.AppConfig.GetModelByRef(entry.Model); ok {
					modelLabel = setting.Model
				}
			}
			routed = append(routed, fmt.Sprintf("%s:%s", name, modelLabel))
		}
	}
	if len(routed) > 0 {
		const maxListed = 3
		if len(routed) <= maxListed {
			return strings.Join(routed, ", ")
		}
		return fmt.Sprintf("%s (+%d more)", strings.Join(routed[:maxListed], ", "), len(routed)-maxListed)
	}
	if m.DefaultSubagentModel != "" {
		return m.DefaultSubagentModel
	}
	if m.AppConfig != nil {
		resolved := config.ResolveSubagentSettings(m.AppConfig, config.ResolveOpenAISettings(m.AppConfig))
		return resolved.Model
	}
	return ""
}

// FindTheme resolves a theme by ID ("plugin:theme") or bare name
// (case-insensitive). Returns nil if nothing matches. The active theme is
// preferred when its bare name is supplied.
func (m *Model) FindTheme(query string) *ThemeEntry {
	if query == "" {
		return nil
	}
	// 1. Exact ID match wins.
	for i := range m.ThemeEntries {
		if m.ThemeEntries[i].ID == query {
			return &m.ThemeEntries[i]
		}
	}
	// 2. "default" matches DefaultThemeEntry even if ThemeEntries is unpopulated.
	if strings.EqualFold(query, "default") {
		return &DefaultThemeEntry
	}
	if len(m.ThemeEntries) == 0 {
		return nil
	}
	// 3. Case-insensitive bare-name match.
	lc := strings.ToLower(query)
	var firstBareMatch *ThemeEntry
	for i := range m.ThemeEntries {
		if strings.EqualFold(m.ThemeEntries[i].ThemeName, query) {
			// Prefer the currently active theme if the user typed its name.
			if m.ThemeEntries[i].ID == m.SelectedTheme {
				return &m.ThemeEntries[i]
			}
			if firstBareMatch == nil {
				firstBareMatch = &m.ThemeEntries[i]
			}
		}
	}
	if firstBareMatch != nil {
		return firstBareMatch
	}
	// 3. Last-ditch: case-insensitive ID match.
	for i := range m.ThemeEntries {
		if strings.EqualFold(m.ThemeEntries[i].ID, query) || strings.EqualFold(m.ThemeEntries[i].ID, lc) {
			return &m.ThemeEntries[i]
		}
	}
	return nil
}

// FindThemeByID returns the theme at the given list index, or nil if the
// index is out of range. Convenience accessor for the picker view.
func (m *Model) FindThemeByIndex(i int) *ThemeEntry {
	if i < 0 || i >= len(m.ThemeEntries) {
		return nil
	}
	return &m.ThemeEntries[i]
}

// PluginChangeMsg is sent when plugin tools, commands, or themes change.
// Commands carries the updated list of plugin-provided slash commands.
// Themes carries the updated list of plugin-provided themes for the /themes
// picker so the TUI can refresh without restarting Late.
//
// RemovedTools lists every tool name the previous refresh registered
// (MCP adapters + inline plugin tools); AddedTools is the current set.
// The TUI update loop unregisters the former and registers the latter so
// a removed or disabled plugin stops advertising its tools immediately,
// and a newly installed plugin's tools become callable.
type PluginChangeMsg struct {
	Commands     []string
	Themes       []ThemeEntry
	RemovedTools []string
	AddedTools   []common.Tool
}

// OrchestratorEventMsg is the bridge between Orchestrator goroutines and the TUI loop.
type OrchestratorEventMsg struct {
	Event common.Event
}

// McpStatusMsg carries background bootstrap status (MCP server connect and LLM
// backend discovery) into the TUI update loop. An empty Text clears the status;
// a non-empty Text sets the root agent's status text and shows a toast.
// Warning selects a warning-style toast (⚠); otherwise a success-style toast (✓).
type McpStatusMsg struct {
	Text    string
	Warning bool
}

// ToastMsg carries a temporary toast notification into the TUI update loop.
type ToastMsg struct {
	Text     string
	Warning  bool
	Duration time.Duration
}

// BootstrapStatusMsg carries startup progress into the TUI update loop.
type BootstrapStatusMsg struct {
	Text        string
	Warning     bool
	Active      bool
	RefreshView bool
	NextToast   *ToastMsg
}

// DiagnosticMsg carries a mid-session diagnostic line (hook timeouts/errors,
// hook stderr, dropped-progress-event notices, the compaction pipeline's
// one-time warnings) into the TUI update loop as a warning toast. It replaces
// the raw fmt.Fprintf(os.Stderr, ...) writes that used to paint text over the
// alt-screen: without this sink those lines garbled the footer status line and
// visually replaced the agent-name row. The orchestrators and the plugin
// manager route their diagnostics here via SetDiagnostics when the program is
// live; without a sink installed they fall back to os.Stderr (CLI flows,
// tests).
type DiagnosticMsg struct {
	Text string
}

// CompactionStatusMsg pushes an immutable snapshot of live JEV compaction
// state into the TUI update loop. It is sent by cmd/late/main.go — the sole
// owner of the counters — after every history run (all three triggers, the
// manual command, the auto-trigger and the executor's context guard, pass
// through the one shared runner), when the pipeline's auth/backend state
// changes, and on the shadow-tally tick.
//
// The direction is deliberate: the view never calls into the compaction
// package and never reads disk (its log and store accessors decode whole
// files under their own mutexes), it renders m.Compaction verbatim. State the
// TUI cannot afford to compute is state someone has to hand it.
type CompactionStatusMsg struct{ Facts CompactionFacts }

// CompactionNoticeMsg announces one completed compaction pass so it can be
// drawn in the transcript. cmd/late is its sole producer: the executor's
// context guard reports every pass it mediates (pre-flight, reactive, handoff
// truncation, root and subagent alike) through one hook, and main.go forwards
// it here next to the footer's CompactionStatusMsg — so the transient bar and
// the durable transcript describe the same run instead of one of them.
//
// As with CompactionStatusMsg the direction is deliberate: the view never
// reaches into the executor (it may not even import it) and never computes
// whether a compaction happened; it renders the notice verbatim, words it with
// compactionNoticeText, and files it at the moment `At` names. The notice is a
// UI signal, not a record: it is never persisted and never written into
// session history, which is why a producer that must be visible FOREVER (the
// lossy eviction) writes its marker into history instead, and this message
// carries the passes that have no such marker.
type CompactionNoticeMsg struct {
	Notice common.CompactionNotice
	// At is the pass's instant in RFC3339 — the same shape history messages
	// stamp with — and it is what places the line among the messages rather
	// than pinned under all of them. Empty means "unknown", which renders at
	// the bottom.
	At string
}

// FindOrchestrator recursively searches for an orchestrator by ID. It is a
// NON-CREATING lookup and returns nil when there is no root or no id — callers
// must handle nil, exactly like compactionNoticeTarget does.
func (m *Model) FindOrchestrator(id string) common.Orchestrator {
	if m.Root == nil || id == "" {
		return nil
	}
	var search func(curr common.Orchestrator) common.Orchestrator
	search = func(curr common.Orchestrator) common.Orchestrator {
		if curr.ID() == id {
			return curr
		}
		for _, child := range curr.Children() {
			if res := search(child); res != nil {
				return res
			}
		}
		return nil
	}
	return search(m.Root)
}
