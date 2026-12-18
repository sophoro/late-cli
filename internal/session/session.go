package session

import (
	"context"
	"encoding/json"
	"fmt"
	"late/internal/client"
	"late/internal/common"
	"late/internal/tool"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// RecoverySink receives durable hints about work that has just been
// committed, so a crashed process can be resumed. It is implemented by
// *recovery.Checkpointer. session declares the interface rather than
// importing internal/recovery so the dependency arrow stays one-way;
// every method must be safe to call on the zero/noop implementation.
type RecoverySink interface {
	// TurnCommitted records an assistant message with tool_calls that has
	// reached the history while none of its results have — the exact window a
	// crash between the two executor commit sites opens.
	TurnCommitted(toolCallIDs []string, historyLen int)
	// ToolResult records one tool call's outcome (failure included).
	ToolResult(toolCallID, toolName, result string, toolErr error)
	// SubagentStarted records a spawned child: ID, agent type and goal.
	SubagentStarted(childID, agentType, goal string)
	// SubagentFinished records a child's death and its final output.
	SubagentFinished(childID, agentType, output string, runErr error)
	// SubagentStalled records that a child was stopped as stalled (it went
	// quiet for too long and was cancelled so its parent could continue). The
	// reason is free text and is journalled as the record's error.
	SubagentStalled(childID, agentType, reason string)
	// Todos snapshots the whole todo list; the last record wins.
	Todos(items []common.TodoItem)
}

// noopRecoverySink is the package-level no-op implementation stored at
// construction and returned by RecoverySink when no real sink has been set.
// Its existence is what lets the executor/agent call sites invoke sink methods
// without a nil check: a session started without a journal behaves exactly as
// it did before journals existed. Every body is deliberately empty.
type noopRecoverySink struct{}

func (noopRecoverySink) TurnCommitted([]string, int)                    {}
func (noopRecoverySink) ToolResult(string, string, string, error)       {}
func (noopRecoverySink) SubagentStarted(string, string, string)         {}
func (noopRecoverySink) SubagentFinished(string, string, string, error) {}
func (noopRecoverySink) SubagentStalled(string, string, string)         {}
func (noopRecoverySink) Todos([]common.TodoItem)                        {}

// Session manages the chat state and interacts with the LLM client.
type Session struct {
	clientMu              sync.RWMutex
	client                *client.Client
	HistoryPath           string
	History               []client.ChatMessage
	systemPrompt          string
	useTools              bool
	skipMetadata          bool   // when true, no top-level .meta.json sidecar is written (subagents)
	workingDir            string // absolute path of the directory where the session was started (project folder)
	subagentSeq           int
	saveSubagentHistories *bool
	Registry              *tool.Registry

	// historyMu guards the History slice header: appends and other slice
	// writes hold it for the duration of the write only — persistence in
	// saveAndNotify copies under it and stays outside the lock for marshal
	// and disk I/O — so concurrent readers (StartStream, PersistHistory)
	// copy the history without racing a live writer and without blocking
	// the writer on marshal or disk I/O.
	historyMu sync.Mutex

	// historyGen counts history mutations (appends, truncations, pops,
	// append-to-last, conversation resets). Every writer that persists the
	// history — a commit-path saveAndNotify, the mid-turn snapshot, an
	// out-of-package PersistHistory — captures the generation together with
	// its history copy (both under historyMu) and, immediately before the
	// rename, skips the write when the generation has moved on. This closes
	// the stale-write race the lock alone cannot: marshal and disk I/O run
	// outside historyMu, so a slow snapshot taken before a commit could
	// otherwise finish writing AFTER the commit's save and revert the file
	// to the pre-commit bytes — dropping a committed message from disk, or
	// resurrecting a popped/rolled-back turn for --continue to reload.
	historyGen atomic.Uint64

	// persistMu serializes the final write of every history writer — the
	// generation check and the atomic rename happen inside it — so two
	// writers can never interleave their writes to the same history file.
	// Marshaling stays outside (marshal cost must not serialize writers);
	// the lock is held only for the short rename-atomic write.
	persistMu sync.Mutex

	// compactionRunMu coordinates per-session compaction execution so TUI and
	// executor compactions never run redundant overlapping walks on the same Session.
	compactionRunMu sync.Mutex

	// compactionHighWater is the history compaction high-water mark: the
	// monotonic message index below which the frozen prefix ends. The
	// compactor (compact.go) never re-scores or rewrites a message with a
	// smaller index, so previously frozen bytes — the prompt-cache anchor —
	// never change between runs. It is guarded by compactionMu the same way
	// client guards clientMu; it round-trips through SessionMeta
	// (GenerateSessionMeta) so it survives save/reload.
	compactionHighWater int
	compactionMu        sync.Mutex

	// retrievedBlock holds the ephemeral retrieved-context block staged by
	// InjectRetrieved (retrieve.go) for the NEXT stream request: StartStream
	// appends it as the LAST outgoing message — the tail of the message list
	// is the work area; the frozen prefix (the head) is never touched. It is
	// request-scoped by contract: it exists only in the outgoing request
	// copy, never in History and never on disk, and every InjectRetrieved
	// call overwrites it (an empty result clears it). Guarded by
	// retrievedMu, so a staged block is also safe against the TUI's
	// cross-goroutine paths.
	retrievedMu          sync.Mutex
	retrievedBlock       string
	lastProactiveUserKey string

	// Subagent identity, graceful handoff flag, and empirical prompt-token
	// calibration factor (observed PromptTokens / local EstimatedTokens).
	isSubagent       bool
	contextHandedOff atomic.Bool
	tokenCalMu       sync.Mutex
	tokenCalRatio    float64

	// recovery is the crash-journal sink (nil-safe by accessor contract: the
	// getter never returns nil, so call sites need no guard). It gets its own
	// recoveryMu rather than reusing clientMu (which guards unrelated state)
	// or historyMu (held across saveAndNotify — a sink call must never
	// serialize behind history disk I/O, nor run under historyMu at all).
	recoveryMu sync.RWMutex
	recovery   RecoverySink

	// requestTag labels every stream request this session issues so the
	// client's inference-sample ring can attribute a completed request to the
	// role that made it (client.Sample.Tag). It never reaches the wire —
	// ChatCompletionRequest.Tag is json:"-" — so setting it cannot change a
	// request body. It has its own requestTagMu rather than reusing clientMu
	// (which guards the client pointer and is taken on every request) or
	// historyMu (held across history disk I/O).
	requestTagMu sync.RWMutex
	requestTag   string
}

// Request tags stamped by the constructors. They are exported because
// call sites outside this package build a ChatCompletionRequest directly (the
// continuation-summary request in cmd/late) and want the same vocabulary.
const (
	// RequestTagOrchestrator is the default tag of a root session's requests.
	RequestTagOrchestrator = "orchestrator"
	// RequestTagSubagent is the tag of a child session's requests, before the
	// agent type is appended to it (see SetRequestTag).
	RequestTagSubagent = "subagent"
)

func New(c *client.Client, historyPath string, history []client.ChatMessage, systemPrompt string, useTools bool) *Session {
	s := &Session{
		client:       c,
		HistoryPath:  historyPath,
		History:      history,
		systemPrompt: systemPrompt,
		useTools:     useTools,
		Registry:     tool.NewRegistry(),
		requestTag:   RequestTagOrchestrator,
	}
	// Best-effort capture of the project folder; never fail construction.
	if wd, err := os.Getwd(); err == nil {
		s.workingDir = wd
	}
	return s
}

// NewSubagentSession creates a session for a subagent. History is persisted
// to historyPath when non-empty (in-memory otherwise), but the session never
// writes a top-level .meta.json sidecar, keeping the shared sessions
// directory free of subagent entries.
func NewSubagentSession(c *client.Client, historyPath string, history []client.ChatMessage, systemPrompt string) *Session {
	s := New(c, historyPath, history, systemPrompt, true)
	s.skipMetadata = true
	s.isSubagent = true
	// A child's requests must be distinguishable from the orchestrator's on a
	// shared client; internal/agent refines this to "subagent:<agentType>"
	// once the agent type is known.
	s.requestTag = RequestTagSubagent
	return s
}

// IsSubagent reports whether this Session was constructed as a child subagent.
func (s *Session) IsSubagent() bool {
	return s != nil && s.isSubagent
}

// SetRequestTag relabels the stream requests this session issues, so the
// client's inference-sample ring can tell the orchestrator's traffic from a
// child's. It is a local label only: ChatCompletionRequest.Tag is json:"-",
// so no server ever sees it. Passing "" clears the tag (the request then
// carries no label); it does not restore the constructor default.
//
// Safe on a nil receiver, because callers reach it from optional-interface
// paths where a missing session must degrade to "unlabelled", never panic.
func (s *Session) SetRequestTag(tag string) {
	if s == nil {
		return
	}
	s.requestTagMu.Lock()
	defer s.requestTagMu.Unlock()
	s.requestTag = tag
}

// RequestTag returns the label stamped on this session's requests —
// "orchestrator" for a root session, "subagent" or "subagent:<agentType>" for
// a child. It returns "" for a nil session or one explicitly cleared.
func (s *Session) RequestTag() string {
	if s == nil {
		return ""
	}
	s.requestTagMu.RLock()
	defer s.requestTagMu.RUnlock()
	return s.requestTag
}

// MarkContextHandedOff records that this subagent terminated early via a
// graceful context-window handoff summarization turn so the orchestrator can
// wrap its output accordingly.
func (s *Session) MarkContextHandedOff() {
	if s != nil {
		s.contextHandedOff.Store(true)
	}
}

// ContextHandedOff reports whether this session ended via graceful handoff.
func (s *Session) ContextHandedOff() bool {
	return s != nil && s.contextHandedOff.Load()
}

// SetSubagentMetadata initializes root-session state that must survive resume.
func (s *Session) SetSubagentMetadata(seq int, saveHistories *bool) {
	s.subagentSeq = seq
	if saveHistories == nil {
		s.saveSubagentHistories = nil
		return
	}
	value := *saveHistories
	s.saveSubagentHistories = &value
}

// SetWorkingDir overrides the project directory recorded in session
// metadata. Used on resume so a session keeps the directory where it
// was originally started.
func (s *Session) SetWorkingDir(dir string) {
	s.workingDir = dir
}

// SubagentSeq returns the next sequence number reserved for a child session.
func (s *Session) SubagentSeq() int {
	return s.subagentSeq
}

// UpdateSubagentSeq durably advances the next child sequence before a child
// history path is created. In-memory and subagent sessions retain their
// existing behavior because neither writes root session metadata.
func (s *Session) UpdateSubagentSeq(seq int) error {
	previous := s.subagentSeq
	s.subagentSeq = seq
	if s.skipMetadata || s.HistoryPath == "" {
		return nil
	}
	if err := s.UpdateSessionMetadata(); err != nil {
		s.subagentSeq = previous
		return err
	}
	return nil
}

// CompactionHighWater returns the history compaction high-water mark: the
// monotonic message index below which the frozen prefix ends (compact.go).
func (s *Session) CompactionHighWater() int {
	s.compactionMu.Lock()
	defer s.compactionMu.Unlock()
	return s.compactionHighWater
}

// SetCompactionHighWater sets the in-memory high-water mark without
// persisting. The resume path (cmd/late) restores the persisted mark into a
// freshly constructed session with it, the reset paths (StartNewConversation)
// zero it with it, and tests use it to pin frozen-prefix behavior.
// Negative values clamp to zero.
func (s *Session) SetCompactionHighWater(n int) {
	if n < 0 {
		n = 0
	}
	s.compactionMu.Lock()
	defer s.compactionMu.Unlock()
	s.compactionHighWater = n
}

// UpdateCompactionHighWater durably advances the high-water mark to n —
// monotonic: a value at or below the current mark is a no-op — and persists
// it through the session meta sidecar, mirroring UpdateSubagentSeq:
// in-memory sessions (no history path) and subagent sessions (no sidecar)
// keep the mark in memory only, and a failed metadata write rolls the
// in-memory advance back so memory and disk never disagree.
func (s *Session) UpdateCompactionHighWater(n int) error {
	s.historyMu.Lock()
	history := cloneChatMessages(s.History)
	s.historyMu.Unlock()
	s.persistMu.Lock()
	histPath := s.HistoryPath
	s.persistMu.Unlock()
	return s.updateCompactionHighWaterLocked(n, history, histPath)
}

func (s *Session) updateCompactionHighWaterLocked(n int, history []client.ChatMessage, histPath string) error {
	s.compactionMu.Lock()
	if n <= s.compactionHighWater {
		s.compactionMu.Unlock()
		return nil
	}
	previous := s.compactionHighWater
	s.compactionHighWater = n
	s.compactionMu.Unlock()

	if s.skipMetadata || histPath == "" {
		return nil
	}
	if err := SaveSessionMeta(s.generateSessionMetaLocked(history, histPath)); err != nil {
		s.compactionMu.Lock()
		s.compactionHighWater = previous
		s.compactionMu.Unlock()
		return err
	}
	return nil
}

// ClampCompactionHighWater lowers the in-memory high-water mark to at most
// maxIndex — the reset-path hook (rewind, pop, new conversation): the frozen
// prefix never outlives the history it froze, or a stale mark would freeze
// messages that no longer exist. The caller's own metadata write
// (UpdateSessionMetadata) persists the clamp; in-memory sessions need no
// persistence at all.
func (s *Session) ClampCompactionHighWater(maxIndex int) {
	if maxIndex < 0 {
		maxIndex = 0
	}
	s.compactionMu.Lock()
	defer s.compactionMu.Unlock()
	if s.compactionHighWater > maxIndex {
		s.compactionHighWater = maxIndex
	}
}

// ExecuteTool executes a tool call and returns the response as a string.
func (s *Session) ExecuteTool(ctx context.Context, tc client.ToolCall) (string, error) {
	// First check registry
	t := s.Registry.Get(tc.Function.Name)
	if t == nil {
		return "", fmt.Errorf("tool not found: %s", tc.Function.Name)
	}
	return t.Execute(ctx, json.RawMessage(tc.Function.Arguments))
}

// TryBeginCompaction acquires the per-session compaction exclusivity gate.
// Non-emergency compactions fail fast (returning nil, false) when another
// compaction is already running on s; emergency compactions serialize behind it.
func (s *Session) TryBeginCompaction(emergency bool) (func(), bool) {
	if s == nil {
		return func() {}, true
	}
	if emergency {
		s.compactionRunMu.Lock()
		return s.compactionRunMu.Unlock, true
	}
	if !s.compactionRunMu.TryLock() {
		return nil, false
	}
	return s.compactionRunMu.Unlock, true
}

func cloneChatMessage(m client.ChatMessage) client.ChatMessage {
	c := m
	if len(m.Content.Parts) > 0 {
		parts := make([]client.ContentPart, len(m.Content.Parts))
		for i, p := range m.Content.Parts {
			if p.ImageURL != nil {
				img := *p.ImageURL
				p.ImageURL = &img
			}
			parts[i] = p
		}
		c.Content.Parts = parts
	}
	if len(m.ToolCalls) > 0 {
		c.ToolCalls = append([]client.ToolCall(nil), m.ToolCalls...)
	}
	if len(m.AttachedFiles) > 0 {
		c.AttachedFiles = append([]string(nil), m.AttachedFiles...)
	}
	return c
}

func cloneChatMessages(src []client.ChatMessage) []client.ChatMessage {
	if len(src) == 0 {
		if src == nil {
			return nil
		}
		return []client.ChatMessage{}
	}
	out := make([]client.ChatMessage, len(src))
	for i, m := range src {
		out[i] = cloneChatMessage(m)
	}
	return out
}

func chatMessageEqual(a, b client.ChatMessage) bool {
	if a.Role != b.Role ||
		a.Content.Text != b.Content.Text ||
		a.ReasoningContent != b.ReasoningContent ||
		a.ToolCallID != b.ToolCallID ||
		a.Timestamp != b.Timestamp ||
		len(a.Content.Parts) != len(b.Content.Parts) ||
		len(a.ToolCalls) != len(b.ToolCalls) {
		return false
	}
	for i := range a.Content.Parts {
		pa, pb := a.Content.Parts[i], b.Content.Parts[i]
		if pa.Type != pb.Type || pa.Text != pb.Text || pa.IsAttachment != pb.IsAttachment {
			return false
		}
		if (pa.ImageURL == nil) != (pb.ImageURL == nil) {
			return false
		}
		if pa.ImageURL != nil && *pa.ImageURL != *pb.ImageURL {
			return false
		}
	}
	for i := range a.ToolCalls {
		if a.ToolCalls[i] != b.ToolCalls[i] {
			return false
		}
	}
	return true
}

func chatMessagesPrefixEqual(a, b []client.ChatMessage) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !chatMessageEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

// HistorySnapshot returns a deep-cloned, concurrency-safe copy of s.History.
func (s *Session) HistorySnapshot() []client.ChatMessage {
	s.historyMu.Lock()
	defer s.historyMu.Unlock()
	return cloneChatMessages(s.History)
}

// HistoryGen returns the current monotonic history mutation generation.
func (s *Session) HistoryGen() uint64 {
	return s.historyGen.Load()
}

// persistHistorySnapshot is the shared persistence tail of every history
// writer (commit saves, out-of-package PersistHistory). The write is
// generation-checked: under persistMu, immediately before the write, the
// current historyGen must still equal capturedGen. If a concurrent mutation
// moved the generation, this writer's bytes are stale — a newer writer
// either already wrote or is about to write the newer state (both writers
// go through persistMu, so their writes cannot interleave and the newest
// state always lands last) — and the write is skipped. (On this branch the
// bytes go through SaveHistory, which marshals internally; unlike the
// upstream writeAtomic form, that marshal therefore runs under persistMu —
// a deliberate, documented deviation: correctness first, writes are rare.)
func (s *Session) persistHistorySnapshot(snapshot []client.ChatMessage, capturedGen uint64) error {
	if len(snapshot) == 0 {
		return nil
	}
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	if s.HistoryPath == "" {
		return nil // in-memory session: nothing to persist
	}
	if s.historyGen.Load() != capturedGen {
		// Stale: the history changed between the copy and this write; the
		// mutation's own save persists the newer state.
		return nil
	}
	return saveHistoryFn(s.HistoryPath, snapshot)
}

// PersistHistory saves the session's current history to its history path —
// the concurrency-safe persistence entry point for out-of-package writers
// (rewind, the compaction runner) that used to read sess.History directly.
// The history is copied under historyMu and written generation-checked like
// every other writer; the .meta.json sidecar is NOT refreshed (callers that
// move the metadata — rewind's clamp, the compaction high-water — write it
// explicitly).
func (s *Session) PersistHistory() error {
	s.historyMu.Lock()
	snapshot := cloneChatMessages(s.History)
	gen := s.historyGen.Load()
	s.historyMu.Unlock()
	return s.persistHistorySnapshot(snapshot, gen)
}

// EstimatedTokens returns the BPE-estimated token count for the current
// history, system prompt, tool definitions, and staged retrieval block using a
// locked snapshot of History.
func (s *Session) EstimatedTokens() int {
	s.historyMu.Lock()
	snapshot := cloneChatMessages(s.History)
	systemPrompt := s.systemPrompt
	s.historyMu.Unlock()
	total := common.CalculateHistoryTokens(snapshot, systemPrompt, s.GetToolDefinitions())
	if block := s.retrievedBlockForRequest(); block != "" {
		total += common.EstimateTokenCount(block) + 4
	}
	return total
}

const (
	defaultTokenCalRatio = 1.05
	maxTokenCalRatio     = 2.50
)

// TokenCalibrationRatio returns the multiplicative calibration factor applied
// to local BPE token estimates so non-OpenAI tokenizers that run denser than
// cl100k do not silently overshoot the backend context window. Defaults to 1.05.
func (s *Session) TokenCalibrationRatio() float64 {
	if s == nil {
		return defaultTokenCalRatio
	}
	s.tokenCalMu.Lock()
	defer s.tokenCalMu.Unlock()
	if s.tokenCalRatio < defaultTokenCalRatio {
		return defaultTokenCalRatio
	}
	return s.tokenCalRatio
}

// RecordPromptUsage updates the empirical tokenizer calibration factor using a
// ground-truth prompt_tokens count reported by the backend for a request whose
// pre-send local estimate was estimatedBeforeSend.
func (s *Session) RecordPromptUsage(actualPromptTokens, estimatedBeforeSend int) {
	if s == nil || actualPromptTokens <= 0 || estimatedBeforeSend < 100 {
		return
	}
	sample := float64(actualPromptTokens) / float64(estimatedBeforeSend)
	if sample < defaultTokenCalRatio {
		sample = defaultTokenCalRatio
	} else if sample > maxTokenCalRatio {
		sample = maxTokenCalRatio
	}

	s.tokenCalMu.Lock()
	defer s.tokenCalMu.Unlock()
	prev := s.tokenCalRatio
	if prev < defaultTokenCalRatio {
		prev = defaultTokenCalRatio
	}
	var next float64
	if sample > prev {
		// Adapt upward quickly when a tokenizer underestimates.
		next = 0.6*sample + 0.4*prev
	} else {
		// Decay slowly so transient drops don't erode safety margin.
		next = 0.2*sample + 0.8*prev
	}
	if next < defaultTokenCalRatio {
		next = defaultTokenCalRatio
	} else if next > maxTokenCalRatio {
		next = maxTokenCalRatio
	}
	s.tokenCalRatio = next
}

// CalibratedEstimatedTokens returns EstimatedTokens scaled by the observed
// tokenizer drift factor (minimum 1.05x) and rounded up.
func (s *Session) CalibratedEstimatedTokens() int {
	est := s.EstimatedTokens()
	if est <= 0 {
		return 0
	}
	return int(math.Ceil(float64(est) * s.TokenCalibrationRatio()))
}

// appendMessage is the single path every Add* helper uses to record a
// message: it stamps the message's receive time (RFC3339) unless the caller
// supplied one, appends to history under historyMu, bumps the persistence
// generation, and persists. The timestamp drives the optional [HH:MM:SS]
// prefix in the TUI transcript; legacy history entries that predate the
// field keep an empty Timestamp.
func (s *Session) appendMessage(msg client.ChatMessage) error {
	if msg.Timestamp == "" {
		msg.Timestamp = time.Now().Format(time.RFC3339)
	}
	s.historyMu.Lock()
	s.History = append(s.History, msg)
	s.historyGen.Add(1) // invalidates stale in-flight snapshots (see persistHistorySnapshot)
	s.historyMu.Unlock()
	return s.saveAndNotify()
}

// AddToolResultMessage adds a tool response message to history.
func (s *Session) AddToolResultMessage(toolCallID, content string) error {
	return s.appendMessage(client.ChatMessage{
		Role:       "tool",
		ToolCallID: toolCallID,
		Content:    client.TextContent(content),
	})
}

// AddAssistantMessageWithTools adds an assistant message with tool calls.
func (s *Session) AddAssistantMessageWithTools(content string, reasoning string, toolCalls []client.ToolCall) error {
	return s.appendMessage(client.ChatMessage{
		Role:             "assistant",
		Content:          client.TextContent(content),
		ReasoningContent: reasoning,
		ToolCalls:        toolCalls,
	})
}

// GetToolDefinitions returns the tools advertised to the model for the next
// request: every registered tool.
func (s *Session) GetToolDefinitions() []client.ToolDefinition {
	var defs []client.ToolDefinition
	for _, t := range s.Registry.All() {
		defs = append(defs, client.ToolDefinition{
			Type: "function",
			Function: client.FunctionDefinition{
				Name:        t.Name(),
				Description: t.Description(),
				Parameters:  t.Parameters(),
			},
		})
	}
	return defs
}

// AddUserMessage adds a user message to history and persists it.
func (s *Session) AddUserMessage(content string) error {
	return s.appendMessage(client.ChatMessage{Role: "user", Content: client.TextContent(content)})
}

// AddMessage adds an arbitrary message to history and persists it. A caller
// supplied Timestamp is preserved; otherwise the message is stamped like any
// other add.
func (s *Session) AddMessage(msg client.ChatMessage) error {
	return s.appendMessage(msg)
}

// AddAssistantMessage adds an assistant message to history and persists it.
func (s *Session) AddAssistantMessage(content, reasoning string) error {
	return s.appendMessage(client.ChatMessage{
		Role:             "assistant",
		Content:          client.TextContent(content),
		ReasoningContent: reasoning,
	})
}

// Rewind truncates s.History to index, clears dropped backing-array references,
// clamps CompactionHighWater, bumps historyGen, and persists metadata before
// the shrunk history file.
func (s *Session) Rewind(index int) error {
	s.historyMu.Lock()
	defer s.historyMu.Unlock()

	if index < 0 || index >= len(s.History) {
		return fmt.Errorf("invalid history index")
	}

	prevHistory := cloneChatMessages(s.History)
	prevMark := s.CompactionHighWater()

	clear(s.History[index:len(s.History)])
	s.History = s.History[:index:index]
	s.ClampCompactionHighWater(index)
	s.historyGen.Add(1)

	if s.HistoryPath != "" {
		s.persistMu.Lock()
		histPath := s.HistoryPath
		var metaErr error
		if !s.skipMetadata {
			metaErr = SaveSessionMeta(s.generateSessionMetaLocked(s.History, histPath))
		}
		if metaErr != nil {
			s.persistMu.Unlock()
			s.History = prevHistory
			s.SetCompactionHighWater(prevMark)
			s.historyGen.Add(1)
			return metaErr
		}
		var histErr error
		if len(s.History) == 0 {
			if err := os.Remove(histPath); err != nil && !os.IsNotExist(err) {
				histErr = err
			}
		} else {
			histErr = saveHistoryFn(histPath, s.History)
		}
		s.persistMu.Unlock()
		if histErr != nil {
			s.History = prevHistory
			s.SetCompactionHighWater(prevMark)
			s.historyGen.Add(1)
			if !s.skipMetadata {
				_ = SaveSessionMeta(s.generateSessionMetaLocked(prevHistory, histPath))
			}
			return histErr
		}
	}
	return nil
}

// PopLastUserMessage removes the trailing user message from history and
// persists the change atomically. The bool reports whether a message was
// removed (false = no-op: empty history or non-user tail). The error is a
// persistence error, returned only when a change was made.
func (s *Session) PopLastUserMessage() (bool, error) {
	s.historyMu.Lock()
	if len(s.History) == 0 || s.History[len(s.History)-1].Role != "user" {
		s.historyMu.Unlock()
		return false, nil
	}
	prevHistory := cloneChatMessages(s.History)
	prevMark := s.CompactionHighWater()
	last := len(s.History) - 1
	clear(s.History[last:])
	s.History = s.History[:last:last]
	s.historyGen.Add(1) // invalidates stale in-flight snapshots (see persistHistorySnapshot)
	// The frozen prefix never outlives the history it froze: the high-water
	// mark clamps to the truncated length, and the metadata write below
	// persists the clamp.
	s.ClampCompactionHighWater(len(s.History))
	snapshot := cloneChatMessages(s.History)
	gen := s.historyGen.Load()
	s.historyMu.Unlock()

	s.persistMu.Lock()
	histPath := s.HistoryPath
	s.persistMu.Unlock()
	if histPath == "" {
		return true, nil
	}

	if !s.skipMetadata {
		meta := s.generateSessionMetaLocked(snapshot, histPath)
		if err := SaveSessionMeta(meta); err != nil {
			s.historyMu.Lock()
			if s.historyGen.Load() == gen {
				s.History = prevHistory
				s.SetCompactionHighWater(prevMark)
				s.historyGen.Add(1)
			}
			s.historyMu.Unlock()
			return true, err
		}
	}

	if len(snapshot) == 0 {
		s.persistMu.Lock()
		var rmErr error
		if s.historyGen.Load() == gen && s.HistoryPath == histPath {
			if err := os.Remove(histPath); err != nil && !os.IsNotExist(err) {
				rmErr = fmt.Errorf("failed to remove emptied history file %s: %w", histPath, err)
			}
		}
		s.persistMu.Unlock()
		if rmErr != nil {
			return true, rmErr
		}
		return true, nil
	}

	return true, s.persistHistorySnapshot(snapshot, gen)
}

// AppendToLastMessage appends content to the last message (continuation).
func (s *Session) AppendToLastMessage(content, reasoning string) error {
	s.historyMu.Lock()
	if len(s.History) == 0 {
		s.historyMu.Unlock()
		return fmt.Errorf("no history to append to")
	}
	lastIdx := len(s.History) - 1
	if len(s.History[lastIdx].Content.Parts) > 0 {
		// Clone the parts slice before mutating: History[lastIdx].Content.Parts
		// shares its backing array with the struct copy a concurrent reader
		// holds (the locked copies take the slice of structs under historyMu,
		// but slice FIELDS still alias the same array), so an in-place
		// Parts[i].Text write here would race that reader's marshal, which
		// runs outside the lock. Rebinding the header leaves the reader's
		// array untouched; Text and ReasoningContent are strings (immutable,
		// rebind-only) and need no clone.
		// If it's multimodal, we append to the last text part if it exists, or add a new one
		// For now, let's just append to the simple text field if it's used, or the last part.
		// Actually, let's keep it simple: if Parts is not empty, append to the last part if it's text.
		parts := make([]client.ContentPart, len(s.History[lastIdx].Content.Parts))
		copy(parts, s.History[lastIdx].Content.Parts)
		found := false
		for i := len(parts) - 1; i >= 0; i-- {
			if parts[i].Type == client.ContentPartText {
				parts[i].Text += content
				found = true
				break
			}
		}
		if !found {
			parts = append(parts, client.ContentPart{
				Type: client.ContentPartText,
				Text: content,
			})
		}
		s.History[lastIdx].Content.Parts = parts
	} else {
		s.History[lastIdx].Content.Text += content
	}
	if reasoning != "" {
		if s.History[lastIdx].ReasoningContent != "" {
			s.History[lastIdx].ReasoningContent += "\n" + reasoning
		} else {
			s.History[lastIdx].ReasoningContent = reasoning
		}
	}
	s.historyGen.Add(1) // invalidates stale in-flight snapshots (see persistHistorySnapshot)
	// Persistence runs with the lock released.
	s.historyMu.Unlock()
	return s.saveAndNotify()
}

// StartStream initiates a streaming response.
// It returns a standard Go channel for results and error.
// An optional onConnect callback is called once HTTP 200 headers are received.
func (s *Session) StartStream(ctx context.Context, extraBody map[string]any, onConnect ...func()) (<-chan common.StreamResult, <-chan error) {
	return s.startStreamWithTools(ctx, extraBody, s.useTools, onConnect...)
}

// StartStreamNoTools initiates a streaming response with tool definitions
// omitted from the request. Used for a subagent's final graceful-handoff
// summarization turn so no further tool calls are solicited and tool schemas
// do not eat remaining context headroom.
func (s *Session) StartStreamNoTools(ctx context.Context, extraBody map[string]any, onConnect ...func()) (<-chan common.StreamResult, <-chan error) {
	return s.startStreamWithTools(ctx, extraBody, false, onConnect...)
}

func (s *Session) startStreamWithTools(ctx context.Context, extraBody map[string]any, includeTools bool, onConnect ...func()) (<-chan common.StreamResult, <-chan error) {
	outCh := make(chan common.StreamResult)
	errCh := make(chan error, 1)

	// Copy the history under historyMu — StartStream can be invoked while a
	// concurrent mutator (append, truncate, pop) holds historyMu for its
	// slice write; SanitizeForRequest then works on the pinned copy.
	s.historyMu.Lock()
	currentHistory := cloneChatMessages(s.History)
	s.historyMu.Unlock()

	// Retrieved context (Step 17, compaction-retrieval): the block staged by
	// InjectRetrieved is appended LAST, so it lands in the work area — after
	// the frozen prefix by construction — and is ephemeral: it lives only in
	// this request copy, never in s.History, never on disk, and the TUI
	// transcript (which renders History) never shows it. Appending before
	// SanitizeForRequest ensures consecutive user turns are coalesced cleanly
	// without emitting a trailing role="system" message.
	if block := s.retrievedBlockForRequest(); block != "" {
		currentHistory = append(currentHistory, client.ChatMessage{
			Role:    retrievedContextRole,
			Content: client.TextContent("<retrieved_context>\n" + block + "\n</retrieved_context>"),
		})
	}

	// Prepare messages with system prompt
	messages := make([]client.ChatMessage, 0, len(currentHistory)+1)
	if s.systemPrompt != "" {
		messages = append(messages, client.ChatMessage{Role: "system", Content: client.TextContent(s.systemPrompt)})
	}
	// Sanitize per request: a history interrupted mid-tool-run (crash, fatal
	// stream error) can end with assistant tool_calls that never got results,
	// which strict OpenAI-compatible endpoints reject with HTTP 400. The
	// sanitizer repairs the copy sent to the API (and coalesces consecutive
	// user turns); the saved history is intentionally left untouched.
	messages = append(messages, SanitizeForRequest(currentHistory)...)

	var onConn func()
	if len(onConnect) > 0 && onConnect[0] != nil {
		onConn = onConnect[0]
	}

	req := client.ChatCompletionRequest{
		Messages:  messages,
		ExtraBody: extraBody,
		OnConnect: onConn,
		// Local attribution only (json:"-"): see Session.RequestTag.
		Tag: s.RequestTag(),
	}

	if includeTools {
		req.Tools = s.GetToolDefinitions()
	}

	streamOut, streamErr := s.Client().ChatCompletionStream(ctx, req)

	go func() {
		defer close(outCh)
		defer close(errCh)

		for {
			select {
			case chunk, ok := <-streamOut:
				if !ok {
					// The client closes errCh before out (LIFO defers). A
					// random select win here must not swallow a mid-stream
					// failure: drain the terminal error before returning,
					// or ConsumeStream would treat the attempt as a clean,
					// partial success and commit a truncated turn.
					if err, ok := <-streamErr; ok && err != nil {
						select {
						case errCh <- err:
						case <-ctx.Done():
						}
					}
					return
				}
				var content, reasoning, finishReason string
				var toolCalls []client.ToolCall
				if len(chunk.Choices) > 0 {
					content = chunk.Choices[0].Delta.Content.String()
					reasoning = chunk.Choices[0].Delta.ReasoningContent
					toolCalls = chunk.Choices[0].Delta.ToolCalls
					finishReason = chunk.Choices[0].FinishReason
				}

				res := common.StreamResult{
					Content:          content,
					ReasoningContent: reasoning,
					ToolCalls:        toolCalls,
					Usage:            chunk.Usage,
					FinishReason:     finishReason,
					Timings:          chunk.Timings,
					Progress:         chunk.PromptProgress,
				}

				select {
				case outCh <- res:
				case <-ctx.Done():
					return
				}

			case err, ok := <-streamErr:
				if !ok {
					return
				}
				select {
				case errCh <- err:
				case <-ctx.Done():
					return
				}
				return
			case <-ctx.Done():
				return
			}
		}
	}()

	return outCh, errCh
}

// Impersonate returns a raw completion suggestion using the legacy format.
func (s *Session) Impersonate(ctx context.Context) (string, error) {
	var sb strings.Builder
	for _, msg := range s.History {
		sb.WriteString(fmt.Sprintf("%s\n%s\n", msg.Role, msg.Content.String()))
	}
	prompt := sb.String() + "user\n"

	req := client.CompletionRequest{
		Prompt:    prompt,
		Stop:      []string{"\n", ""},
		N_Predict: 50,
	}

	resp, err := s.Client().Completion(ctx, req)
	if err != nil {
		return "", err
	}
	return resp.Content, nil
}

// GenerateSessionMeta creates metadata from session state safely under locks.
func (s *Session) GenerateSessionMeta() SessionMeta {
	s.historyMu.Lock()
	history := cloneChatMessages(s.History)
	s.historyMu.Unlock()
	s.persistMu.Lock()
	historyPath := s.HistoryPath
	s.persistMu.Unlock()
	return s.generateSessionMetaLocked(history, historyPath)
}

func (s *Session) generateSessionMetaLocked(history []client.ChatMessage, historyPath string) SessionMeta {
	title := "Untitled Session"
	lastPrompt := ""

	if len(history) > 0 {
		// Find first real user message for title (skip synthetic eviction markers)
		for _, msg := range history {
			if msg.Role == "user" && title == "Untitled Session" {
				txt := msg.Content.String()
				if strings.HasPrefix(txt, evictionMarkerPrefix) {
					continue
				}
				truncated := txt
				if len(truncated) > 100 {
					truncated = truncateUTF8(truncated, 100)
				}
				title = truncated
				break
			}
		}
		// Last real user message for last prompt (skip synthetic eviction markers)
		for i := len(history) - 1; i >= 0; i-- {
			if history[i].Role == "user" {
				txt := history[i].Content.String()
				if strings.HasPrefix(txt, evictionMarkerPrefix) {
					continue
				}
				lastPrompt = txt
				if len(lastPrompt) > 50 {
					lastPrompt = truncateUTF8(lastPrompt, 50)
				}
				break
			}
		}
	}

	id := filepath.Base(historyPath)
	id = strings.TrimSuffix(id, ".json")

	return SessionMeta{
		ID:                    id,
		Title:                 title,
		CreatedAt:             time.Now(),
		LastUpdated:           time.Now(),
		HistoryPath:           historyPath,
		LastUserPrompt:        lastPrompt,
		MessageCount:          len(history),
		SubagentSeq:           s.subagentSeq,
		SaveSubagentHistories: s.saveSubagentHistories,
		WorkingDir:            s.workingDir,
		CompactionHighWater:   s.CompactionHighWater(),
	}
}

// UpdateSessionMetadata updates the session metadata file
func (s *Session) UpdateSessionMetadata() error {
	if s.skipMetadata {
		return nil
	}
	meta := s.GenerateSessionMeta()
	return SaveSessionMeta(meta)
}

// StartNewConversation preserves the current conversation and switches this
// session to a fresh history file. The new file is created when the first
// message is saved, matching startup behavior for an empty session.
func (s *Session) StartNewConversation() error {
	// Copy the preserved conversation under historyMu (concurrent appends and
	// snapshots hold the same lock).
	s.historyMu.Lock()
	preserved := cloneChatMessages(s.History)
	s.historyMu.Unlock()

	s.persistMu.Lock()
	oldPath := s.HistoryPath
	if oldPath != "" && len(preserved) > 0 {
		if err := saveHistoryFn(oldPath, preserved); err != nil {
			s.persistMu.Unlock()
			return err
		}
	}
	s.persistMu.Unlock()
	if oldPath != "" && len(preserved) > 0 && !s.skipMetadata {
		if err := SaveSessionMeta(s.generateSessionMetaLocked(preserved, oldPath)); err != nil {
			return err
		}
	}

	dir := filepath.Dir(oldPath)
	if oldPath == "" || dir == "." {
		var err error
		dir, err = SessionDir()
		if err != nil {
			return err
		}
	}

	now := time.Now()
	sessionID := fmt.Sprintf("session-%s-%09d", now.Format("20060102-150405"), now.Nanosecond())
	newPath := filepath.Join(dir, sessionID+".json")

	// Hold historyMu -> persistMu while resetting History, bumping historyGen,
	// and switching HistoryPath so no concurrent persistHistorySnapshot can
	// observe the new HistoryPath with an old snapshot.
	s.historyMu.Lock()
	s.persistMu.Lock()
	s.HistoryPath = newPath
	s.History = []client.ChatMessage{}
	s.historyGen.Add(1)
	s.SetCompactionHighWater(0)
	s.contextHandedOff.Store(false)
	s.tokenCalMu.Lock()
	s.tokenCalRatio = 0
	s.tokenCalMu.Unlock()
	s.persistMu.Unlock()
	s.historyMu.Unlock()
	return nil
}

// SystemPrompt returns the system prompt for this session
func (s *Session) SystemPrompt() string {
	return s.systemPrompt
}

func (s *Session) saveAndNotify() error {
	// Copy under historyMu: saveAndNotify runs on whatever goroutine mutated
	// the history, but other goroutines may truncate/append concurrently —
	// reading s.History unlocked here was a data race (and the copy pins the
	// exact state the captured generation belongs to).
	s.historyMu.Lock()
	if len(s.History) == 0 {
		s.historyMu.Unlock()
		return nil
	}
	snapshot := cloneChatMessages(s.History)
	gen := s.historyGen.Load()
	s.historyMu.Unlock()

	s.persistMu.Lock()
	histPath := s.HistoryPath
	s.persistMu.Unlock()
	if histPath == "" {
		return nil // Skip saving if no path provided (e.g., in-memory sessions, subagents without history opt-in)
	}

	if err := s.persistHistorySnapshot(snapshot, gen); err != nil {
		return err
	}
	return s.UpdateSessionMetadata()
}

func (s *Session) Client() *client.Client {
	s.clientMu.RLock()
	defer s.clientMu.RUnlock()
	return s.client
}

// SetClient replaces the client used for subsequent model requests.
// In-flight requests continue using the client they started with.
func (s *Session) SetClient(c *client.Client) {
	s.clientMu.Lock()
	defer s.clientMu.Unlock()
	s.client = c
}

// RecoverySink returns the crash-journal sink for this session.
//
// It NEVER returns nil: when no sink has been installed (the default, and the
// case whenever a journal could not be opened) it returns the package-level
// noopRecoverySink, whose methods do nothing. That is deliberate — it lets the
// ~5 executor/agent call sites write `sess.RecoverySink().ToolResult(...)` with
// no nil check and no per-call error path. The nil-receiver guards inside
// *recovery.Checkpointer are a second layer of defence, not the mechanism.
func (s *Session) RecoverySink() RecoverySink {
	s.recoveryMu.RLock()
	defer s.recoveryMu.RUnlock()
	if s.recovery == nil {
		return noopRecoverySink{}
	}
	return s.recovery
}

// SetRecoverySink installs (or, with nil, removes) the crash-journal sink.
// Passing nil stores the noop implementation rather than a nil interface, so
// RecoverySink keeps its never-nil contract. Callers pass
// recovery.NewCheckpointer(j), which may itself be nil when the journal failed
// to open — a nil *recovery.Checkpointer is a valid no-op sink.
func (s *Session) SetRecoverySink(sink RecoverySink) {
	if sink == nil {
		sink = noopRecoverySink{}
	}
	s.recoveryMu.Lock()
	defer s.recoveryMu.Unlock()
	s.recovery = sink
}

func (s *Session) IsLlamaCPP() bool {
	return s.Client().IsLlamaCPP()
}
