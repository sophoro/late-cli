package tui

import (
	"encoding/json"
	"errors"
	"fmt"
	"late/internal/client"
	"late/internal/common"
	"late/internal/session"
	"path/filepath"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/glamour/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// FrameRate controls Bubble Tea's terminal refresh rate and transcript
// presentation. At 60 FPS, a fast local model can display each token without
// the visible coalescing caused by a lower presentation cadence.
const FrameRate = 60

const transcriptFrameInterval = time.Second / FrameRate

type transcriptFrameMsg struct{}

// toolCallLabel returns the display label for a tool call. While the call is
// still streaming, its arguments are usually incomplete JSON, which tools
// cannot parse; show a neutral placeholder instead of their "invalid args"
// fallback until the arguments are complete.
//
// preparing reports that the placeholder was returned: the call is still being
// generated, not yet running.
func (m *Model) toolCallLabel(tc client.ToolCall, streaming bool) (label string, preparing bool) {
	name := tc.Function.Name
	args := tc.Function.Arguments
	if len(args) == 0 {
		return name, false
	}
	if streaming && !json.Valid([]byte(args)) {
		return "Preparing " + name + "…", true
	}
	if registry := m.Focused.Registry(); registry != nil {
		if t := registry.Get(name); t != nil {
			return t.CallString([]byte(args)), false
		}
	}
	return name, false
}

// toolActivityText is the animated badge text for an in-flight tool call.
// Only a call whose arguments are complete is "running".
func toolActivityText(name, label string, preparing bool) string {
	if preparing {
		return toolBadgeText(name, label)
	}
	return toolBadgeText(name, label) + " · running"
}

type transcriptState struct {
	activities   map[int]string
	thinkingLine int
	thinking     bool
	welcome      bool
	rows         []string
	blocks       []RenderBlock
	toolRows     map[int]string // first row of an expandable tool call -> its call id
	cache        map[string][]string
	fragments    map[string][]string
	offset       int
	detached     bool
	dirty        bool
	busy         bool
	generation   uint64
	width        int
	theme        string
	timestamps   bool
	narrow       bool // rows were laid out from narrowClusters text
}

type transcriptRenderedMsg struct {
	activities   map[int]string
	thinkingLine int
	thinking     bool
	partial      bool
	welcome      bool
	id           string
	generation   uint64
	width        int
	theme        string
	timestamps   bool
	narrow       bool
	rows         []string
	blocks       []RenderBlock
	toolRows     map[int]string
	cache        map[string][]string
	fragments    map[string][]string
}

type transcriptLabel struct {
	// rendered is the label's rows joined by newlines: one badge row, plus the
	// detail rows when the call is expanded.
	rendered string
	activity string
	// id is the tool call this label belongs to when a click on its first row
	// should expand or collapse it; empty for labels that cannot expand.
	id string
}

// height is the number of rows the label occupies.
func (l transcriptLabel) height() int { return strings.Count(l.rendered, "\n") + 1 }

// toolExpanded reports whether the detail of a finished tool call is shown:
// the global setting, flipped for calls the user toggled individually.
func (m *Model) toolExpanded(s *AppState, id string) bool {
	return m.ShowToolOutput != s.ToggledTools[id]
}

// toolResultsAfter collects the results of the tool calls made by history[i]:
// tool messages follow their assistant message directly.
func toolResultsAfter(history []client.ChatMessage, i int) map[string]string {
	var results map[string]string
	for _, h := range history[i+1:] {
		if h.Role != "tool" {
			break
		}
		if results == nil {
			results = make(map[string]string)
		}
		results[h.ToolCallID] = h.Content.String()
	}
	return results
}

// toolDetail returns the rows shown under an expanded tool call.
func (m *Model) toolDetail(tc client.ToolCall, result string, width int) []string {
	if tc.Function.Name != "spawn_subagent" && tc.Function.Name != "spawn_subagents" && tc.Function.Name != "batch_spawn_subagents" {
		return toolDetailRows(tc.Function.Name, tc.Function.Arguments, result, width)
	}
	// A subagent's report is Markdown; render it once per theme and width.
	inner := max(10, width-toolDetailLead)
	key := fmt.Sprintf("%s|%d|%s", m.SelectedTheme, inner, tc.ID)
	rendered, ok := m.reportCache[key]
	if !ok {
		rendered = m.renderMarkdownBlock(result, inner)
		if len(m.reportCache) >= 64 {
			clear(m.reportCache)
		}
		if m.reportCache != nil {
			m.reportCache[key] = rendered
		}
	}
	return reportDetailRows(rendered, width)
}

type transcriptEntry struct {
	active    bool
	index     int
	role      string
	content   string
	reasoning string
	labels    []transcriptLabel
	// raw is a block that is already styled and wrapped for the box it is
	// drawn in. It follows the Markdown rendering of content in "approval"
	// entries.
	raw       string
	timestamp string // RFC3339 receive time from the history message; empty for ephemeral/legacy entries
}

const (
	assistantReplyPadding = 6
)

func transcriptInnerWidth(width int, style lipgloss.Style) int {
	return max(1, width-style.GetHorizontalFrameSize())
}

func assistantReplyStyle(width int) lipgloss.Style {
	return aiMsgStyle.Padding(0, assistantReplyPadding).Width(width)
}

func assistantReplyContentWidth(width int) int {
	return max(1, width-assistantReplyPadding*2)
}

// noticeBoxStyle is the bordered box notices and approval prompts are drawn in.
func noticeBoxStyle() lipgloss.Style {
	return aiMsgStyle.MarginLeft(1).Border(boxBorderStyle).BorderForeground(warningColor)
}

// approvalBoxStyle is the notice box with a one-column inset, so a diff or a
// command does not sit hard against the border.
func approvalBoxStyle() lipgloss.Style {
	return noticeBoxStyle().Padding(0, 1)
}

// approvalInnerWidth is the number of columns of text that fit inside the
// approval box when the transcript is width columns wide. The box is sized to
// width minus its frame, and that size already includes the border and padding.
func approvalInnerWidth(width int) int {
	style := approvalBoxStyle()
	return max(1, width-style.GetHorizontalFrameSize()-style.GetHorizontalBorderSize()-style.GetHorizontalPadding())
}

func thoughtBodyStyle(width int) lipgloss.Style {
	return thinkingStyle.Width(transcriptInnerWidth(width, thinkingStyle))
}

func toolCallWidth(width int) int {
	return max(1, width-assistantReplyPadding)
}

func userPromptContentWidth(width int) int {
	return max(1, width-userMsgStyle.GetHorizontalFrameSize()-userMsgStyle.GetHorizontalMargins())
}

func userPromptStyle(width int) lipgloss.Style {
	return userMsgStyle.Width(max(1, width-userMsgStyle.GetHorizontalMargins()))
}

// Invalidate content independently of viewport position. Rendering is started
// by the presentation clock, never by a wheel or paging event.
func (m *Model) refreshTranscript() {
	s := m.GetAgentState(m.Focused.ID())
	s.Transcript.dirty = true
	s.LastRenderTime = time.Now().UnixMilli()
}

func (m *Model) present(cmd tea.Cmd) (tea.Model, tea.Cmd) {
	m.screenDirty = true
	if !m.framePending {
		m.framePending = true
		delay := max(time.Duration(0), transcriptFrameInterval-time.Since(m.lastFrame))
		cmd = tea.Batch(cmd, tea.Tick(delay, func(time.Time) tea.Msg { return transcriptFrameMsg{} }))
	}
	return *m, cmd
}

func (m *Model) transcriptFrame() (tea.Model, tea.Cmd) {
	m.framePending = false
	var render tea.Cmd
	if m.Focused != nil && m.Mode == ViewChat && !m.EscConfirmPending && !m.ShowFilePicker {
		render = m.renderTranscriptCmd()
	}
	if m.screenDirty || !m.screenReady {
		m.cachedScreen = m.buildScreen()
		m.screenReady = true
		m.screenDirty = false
		m.lastFrame = time.Now()
	}
	return *m, render
}

func (m *Model) transcriptView() string {
	if m.Focused == nil {
		return ""
	}
	t := &m.GetAgentState(m.Focused.ID()).Transcript
	h := max(m.Viewport.Height(), 1)
	if !t.detached {
		t.offset = max(0, len(t.rows)-h)
	}
	t.offset = min(max(0, t.offset), max(0, len(t.rows)-h))
	end := min(len(t.rows), t.offset+h)
	now := time.Now()
	var b strings.Builder
	for i := 0; i < h; i++ {
		if i > 0 {
			b.WriteByte('\n')
		}
		if t.offset+i < end {
			row := t.rows[t.offset+i]
			if activity, ok := t.activities[t.offset+i]; ok {
				row = m.renderActivityAt(activity, toolCallWidth(m.Viewport.Width()), now)
			}
			b.WriteString(row)
		}
	}
	return b.String()
}

func (m *Model) scrollTranscript(amount int, edge int) {
	t := &m.GetAgentState(m.Focused.ID()).Transcript
	bottom := max(0, len(t.rows)-m.Viewport.Height())
	if !t.detached {
		t.offset = bottom
	}
	switch edge {
	case -1:
		t.offset = 0
		t.detached = true
	case 1:
		t.offset = bottom
		t.detached = false
	default:
		t.offset = min(bottom, max(0, t.offset+amount))
		if amount < 0 {
			t.detached = true
		} else if amount > 0 && t.offset == bottom {
			t.detached = false
		}
	}
}

func (m *Model) applyTranscript(result transcriptRenderedMsg) {
	s := m.GetAgentState(result.id)
	t := &s.Transcript
	if result.generation != t.generation {
		return
	}
	t.busy = false
	styles := m.activeThemeStyles
	if styles == nil {
		styles = LateTheme
	}
	if result.width != m.Viewport.Width() || result.theme != string(styles) {
		t.dirty = true
		return
	}
	// Preserve the first visible passage inside its message when preceding
	// blocks grow or Markdown wrapping changes. The active response keeps its
	// history index when it becomes a completed message.
	if t.detached && len(t.rows) > 0 {
		oldOffset := min(t.offset, len(t.rows)-1)
		for _, old := range t.blocks {
			if oldOffset < old.StartLine || oldOffset > old.EndLine {
				continue
			}
			for _, next := range result.blocks {
				if old.MessageIndex != next.MessageIndex {
					continue
				}
				relative := oldOffset - old.StartLine
				position := min(next.EndLine, next.StartLine+relative)
				needle := strings.TrimSpace(ansi.Strip(t.rows[oldOffset]))
				if needle != "" {
					bestDistance := len(result.rows) + 1
					for i := next.StartLine; i <= next.EndLine && i < len(result.rows); i++ {
						line := strings.TrimSpace(ansi.Strip(result.rows[i]))
						if line == needle {
							distance := i - (next.StartLine + relative)
							if distance < 0 {
								distance = -distance
							}
							if distance < bestDistance {
								position = i
								bestDistance = distance
							}
						}
					}
				}
				t.offset = position
				break
			}
			break
		}
	}
	if t.welcome && !result.welcome {
		t.detached = false
	}
	t.welcome = result.welcome
	t.rows, t.blocks, t.cache = result.rows, result.blocks, result.cache
	t.fragments = result.fragments
	t.thinking, t.thinkingLine = result.thinking, result.thinkingLine
	t.activities = result.activities
	t.toolRows = result.toolRows
	t.width, t.theme = result.width, result.theme
	t.timestamps = result.timestamps
	t.narrow = result.narrow
	t.offset = min(t.offset, max(0, len(t.rows)-m.Viewport.Height()))
	s.RenderBlocks = result.blocks
	if result.partial {
		t.dirty = true
	}
	if result.welcome {
		t.offset = 0
		t.detached = true
	}
}

func (m *Model) renderTranscriptCmd() tea.Cmd {
	s := m.GetAgentState(m.Focused.ID())
	t := &s.Transcript
	styles := m.activeThemeStyles
	if styles == nil {
		styles = LateTheme
	}
	width := max(1, m.Viewport.Width())
	// The timestamps flag participates in the render-invalidation checks:
	// toggling /timestamps must discard cached block rows so prefixes are
	// added or removed on the next pass.
	timestampsChanged := t.timestamps != m.ShowTimestamps
	// Likewise the width method: rows laid out for one renderer mode are
	// wrong for the other (see cellwidth.go).
	narrow := m.narrowText()
	narrowChanged := t.narrow != narrow
	// The ruler the rows get measured with, captured here (on the Update
	// goroutine) rather than read off the Model inside the render worker: the
	// worker must not touch m. The timestamp stamp below right-aligns with it,
	// so a row lipgloss measures short is never handed to the terminal too long
	// (cellwidth.go).
	cw := m.cellWidth()
	if t.width != width || t.theme != string(styles) || timestampsChanged || narrowChanged {
		t.dirty = true
	}
	if t.busy || !t.dirty {
		return nil
	}
	t.busy = true
	t.dirty = false
	id, generation := m.Focused.ID(), t.generation
	oldCache := t.cache
	oldFragments := t.fragments
	if t.width != width || t.theme != string(styles) || timestampsChanged || narrowChanged {
		oldCache = nil
		oldFragments = nil
	}
	theme := string(styles)
	showTimestamps := m.ShowTimestamps
	entries := make([]transcriptEntry, 0, len(m.Focused.History())+3)
	toolWidth := toolCallWidth(width)
	toolLabels := func(calls []client.ToolCall, active bool) []transcriptLabel {
		labels := make([]transcriptLabel, 0, len(calls))
		for _, tc := range calls {
			label, preparing := m.toolCallLabel(tc, active)
			item := transcriptLabel{rendered: m.renderToolBadge(tc.Function.Name, label, false, toolWidth)}
			if active {
				item.activity = toolActivityText(tc.Function.Name, label, preparing)
				item.rendered = m.renderActivityAt(item.activity, toolWidth, time.Unix(0, 0))
			}
			labels = append(labels, item)
		}
		return labels
	}
	history := m.Focused.History()
	start := 0
	if m.LazyHistory && t.rows == nil && t.cache == nil {
		start = max(0, len(history)-4)
	}
	partial := start > 0
	hasActiveTool := false
	for i := start; i < len(history); i++ {
		msg := history[i]
		content := msg.Content.String()
		if msg.Role == "user" {
			content = msg.Content.UIString()
		}
		isLatestAssistant := (i == len(history)-1) || (i == len(history)-2 && history[len(history)-1].Role == "tool")
		calls := msg.ToolCalls
		labels := make([]transcriptLabel, 0, len(calls))
		var results map[string]string
		if len(calls) > 0 {
			results = toolResultsAfter(history, i)
		}
		for _, tc := range calls {
			result, hasResult := results[tc.ID]
			isActive := false
			if isLatestAssistant && (s.State == StateThinking || s.State == StateStreaming) && !hasResult {
				isActive = true
				hasActiveTool = true
			}
			label, preparing := m.toolCallLabel(tc, isActive)
			item := transcriptLabel{rendered: m.renderToolBadge(tc.Function.Name, label, false, toolWidth)}
			switch {
			case isActive:
				item.activity = toolActivityText(tc.Function.Name, label, preparing)
				item.rendered = m.renderActivityAt(item.activity, toolWidth, time.Unix(0, 0))
			case hasResult:
				outcome := summarizeToolOutcome(tc.Function.Name, tc.Function.Arguments, result)
				expanded := m.toolExpanded(s, tc.ID)
				item.id = tc.ID
				item.rendered = toolBadgeWithOutcome(label, outcome, expanded, toolWidth)
				if expanded {
					item.rendered += "\n" + strings.Join(m.toolDetail(tc, result, toolWidth), "\n")
				}
			}
			labels = append(labels, item)
		}
		entry := transcriptEntry{index: i, role: msg.Role, content: content, reasoning: msg.ReasoningContent, labels: labels, timestamp: msg.Timestamp}
		if len(msg.AttachedFiles) > 0 {
			names := make([]string, len(msg.AttachedFiles))
			for j, f := range msg.AttachedFiles {
				names[j] = filepath.Base(f)
			}
			entry.labels = append(entry.labels, transcriptLabel{rendered: attachmentStyle.Render("  ↳ attached: " + strings.Join(names, ", "))})
		}
		entries = append(entries, entry)
	}
	// Every compaction that left no marker in history gets a line of its own,
	// FILED WHERE IT HAPPENED rather than stacked under the transcript (see
	// insertNoticesInOrder for why appending is the wrong shape). The wording is
	// computed here, on the Update goroutine, because it reads
	// m.formatTokenCount — the footer's own helper — so the line and the context
	// bar cannot disagree about what the same number means. With no history there
	// is nothing to interleave with, and the welcome card owns the surface.
	if len(entries) > 0 {
		if notices := m.compactionNoticeViews(s.CompactionNotices); len(notices) > 0 {
			entries = insertNoticesInOrder(entries, notices)
		}
	}
	if (s.State == StateStreaming || s.State == StateThinking) && !s.StreamingState.Completed {
		active := s.StreamingState
		if active.Content != "" || active.ReasoningContent != "" || len(active.ToolCalls) > 0 {
			labels := toolLabels(active.ToolCalls, true)
			if s.RetryVerb != "" {
				labels = append(labels, transcriptLabel{
					rendered: statusWarningStyle.Render("  ↳ interrupted · retrying..."),
					activity: "interrupted · retrying...",
				})
			}
			entries = append(entries, transcriptEntry{active: true, index: len(history), role: "assistant", content: active.Content, reasoning: active.ReasoningContent, labels: labels})
		} else if !hasActiveTool {
			entries = append(entries, transcriptEntry{index: len(history), role: "thinking", content: "thinking..."})
		}
	}
	if s.State == StateConfirmTool && s.PendingConfirm != nil {
		preview := s.PendingConfirm.preview
		if preview == nil {
			preview = buildApprovalPreview(s.PendingConfirm.ToolCall)
		}
		maxRows := min(60, max(8, m.Viewport.Height()-14))
		entries = append(entries, transcriptEntry{index: -1, role: "approval", content: preview.heading, raw: preview.render(approvalInnerWidth(width), maxRows)})
	}
	if s.State == StateContextWarning {
		entries = append(entries, transcriptEntry{index: -1, role: "notice", content: "**Context Limit Warning**\n\nOver 90% of the context is used. Press Enter again to proceed, or start a new session."})
	}
	if s.Error != nil {
		if s.StreamingState.Content != "" {
			entries = append(entries, transcriptEntry{index: len(history), role: "assistant", content: s.StreamingState.Content})
		}
		entries = append(entries, transcriptEntry{index: -1, role: "error", content: transcriptError(s.Error)})
	} else if m.Err != nil {
		entries = append(entries, transcriptEntry{index: -1, role: "error", content: transcriptError(m.Err)})
	}
	for _, q := range m.Focused.QueuedMessages() {
		entries = append(entries, transcriptEntry{index: -1, role: "queued", content: q})
	}
	welcome := len(entries) == 0
	if welcome {
		entries = append(entries, transcriptEntry{index: -1, role: "raw", content: m.renderWelcomeMessage()})
	}
	// Capture styles by value. No worker accesses the live model or a shared
	// Glamour renderer; only immutable strings and cached rows cross threads.
	headerStyle := thoughtHeaderStyle
	queueStyle := queuedMsgStyle
	noticeStyle := noticeBoxStyle()
	errorStyle := noticeStyle.BorderForeground(errorBorderColor)
	bg := appBgColor
	activityHeader := m.renderActivityAt("thinking...", toolWidth, time.Unix(0, 0))
	answerStyle := assistantReplyStyle(width)
	reasoningStyle := thoughtBodyStyle(width)
	plainTheme := theme == string(LateTheme)
	return func() tea.Msg {
		var renderer *glamour.TermRenderer
		var rendererErr error
		initialized := false
		result := transcriptRenderedMsg{activities: make(map[int]string), toolRows: make(map[int]string), partial: partial, welcome: welcome, id: id, generation: generation, width: width, theme: theme, timestamps: showTimestamps, narrow: narrow, cache: make(map[string][]string, len(entries))}
		markdown := func(source string) string {
			if !initialized {
				renderer, rendererErr = glamour.NewTermRenderer(glamour.WithStylesFromJSONBytes([]byte(theme)), glamour.WithWordWrap(assistantReplyContentWidth(width)), glamour.WithPreservedNewLines())
				initialized = true
			}
			if rendererErr != nil {
				return source
			}
			out, e := renderer.Render(source)
			if e != nil {
				return source
			}
			return out
		}
		r := transcriptRowRenderer{width: width, background: bg, answer: answerStyle, thought: reasoningStyle, markdown: markdown, plainTheme: plainTheme, old: oldFragments, next: make(map[string][]string)}
		for _, entry := range entries {
			// Copy and the code-block lookup use the text as written; only
			// the displayed copy is narrowed.
			source := entry.content
			if narrow {
				entry = narrowEntry(entry)
			}
			key := fmt.Sprintf("%t:%d:%s:%d:%s:%d:%s:%v:%s:%s", entry.active, len(entry.role), entry.role, len(entry.content), entry.content, len(entry.reasoning), entry.reasoning, entry.labels, entry.raw, entry.timestamp)
			rows, ok := oldCache[key]
			if ok && entry.active {
				// An unchanged entry still owns its reusable rows. The maps are
				// immutable once published to the model.
				result.fragments = oldFragments
			}
			if !ok {
				parts := make([]string, 0, 4)
				// The receive time (HH:MM:SS) renders as a quiet footer inside
				// the message surface, never as a row of its own on user
				// cards and never ahead of the text: bottom-right of the
				// prompt card, right-aligned under the reply. Legacy messages
				// without a timestamp stay unstamped.
				stamp := ""
				if showTimestamps && entry.timestamp != "" {
					if ts, err := time.Parse(time.RFC3339, entry.timestamp); err == nil {
						stamp = ts.Format("15:04:05")
					}
				}
				switch entry.role {
				case "user":
					text := strings.TrimRight(entry.content, "\r\n")
					if notice, ok := common.NoticeText(text); ok {
						lines := strings.Split(ansi.Wordwrap(notice, max(1, width-6), ""), "\n")
						for i, l := range lines {
							prefix := "    "
							if i == 0 {
								prefix = "  ↳ "
							}
							lines[i] = attachmentStyle.Render(prefix + l)
						}
						parts = append(parts, "\n"+strings.Join(lines, "\n")+"\n")
						break
					}
					// The eviction marker a lossy pass ALREADY wrote into history
					// (EvictOldestTurns inserts it as a user message). It is
					// addressed to the model but it reads for a human — the counts,
					// the tokens, the `expand id=` that gets the turns back — so it
					// is re-drawn, never rewritten and never re-worded: the bytes in
					// history are the durable record of what was lost, and this is
					// the only surface that shows them. A prompt card here would put
					// words in the user's mouth (they never typed it), and writing a
					// prettier marker into history instead would break the frozen
					// prompt-cache prefix — the very cost the pass is judged against
					// — and tax every later request with its tokens.
					if strings.HasPrefix(text, session.EvictionMarkerPrefix) {
						parts = append(parts, "\n"+renderCompactionNotice(compactionGlyphPass+" "+text, width)+"\n")
						break
					}
					if strings.TrimSpace(text) != "" || len(entry.labels) > 0 {
						// Prompt cards use the full transcript width, with a tighter
						// outer gap than assistant output. The right inset remains the
						// comfortable one-column surface gap.
						innerWidth := userPromptContentWidth(width)
						block := ansi.Wordwrap(text, innerWidth, "")
						if len(entry.labels) > 0 {
							for _, label := range entry.labels {
								block += "\n" + label.rendered
							}
						}
						card := userPromptStyle(width)
						if stamp != "" {
							// The stamp takes the card's bottom padding row, so
							// toggling timestamps never changes the card height.
							pad := max(0, innerWidth-cw.of(stamp))
							block += "\n" + strings.Repeat(" ", pad) + userStampStyle.Render(stamp)
							card = card.PaddingBottom(0)
						}
						parts = append(parts, "\n"+card.Render(block)+"\n")
					}
				case "assistant":
					appendPart := func(text string) { rows = append(rows, r.normalize(text)...) }
					if entry.reasoning != "" {
						header := headerStyle.Render("· thinking")
						if entry.active && entry.content == "" && len(entry.labels) == 0 {
							header = activityHeader
						}
						appendPart(header)
						if entry.active {
							rows = append(rows, r.reasoning(entry.reasoning)...)
						} else {
							appendPart(reasoningStyle.Render(entry.reasoning))
						}
					}
					if entry.content != "" {
						if entry.reasoning != "" {
							appendPart("")
						}
						if entry.active {
							rows = append(rows, r.prose(entry.content)...)
						} else {
							rendered := markdown(entry.content)
							appendPart(answerStyle.Render(strings.Trim(rendered, "\r\n")))
							if stamp != "" {
								appendPart(answerStyle.Align(lipgloss.Right).Render(replyStampStyle.Render(stamp)))
							}
						}
					}
					if len(entry.labels) > 0 {
						if len(rows) > 0 && strings.TrimSpace(ansi.Strip(rows[len(rows)-1])) != "" {
							appendPart("")
						}
						for _, label := range entry.labels {
							appendPart(label.rendered)
						}
						appendPart("")
					}
					if entry.active {
						result.fragments = r.next
					}
				case "notice", "error":
					style := noticeStyle
					if entry.role == "error" {
						style = errorStyle
					}
					parts = append(parts, style.Width(max(1, width-style.GetHorizontalFrameSize())).Render(markdown(entry.content)))
				case "approval":
					body := strings.Trim(markdown(entry.content), "\r\n")
					if entry.raw != "" {
						body += "\n\n" + entry.raw
					}
					box := approvalBoxStyle()
					parts = append(parts, box.Width(max(1, width-box.GetHorizontalFrameSize())).Render(body))
				case "queued":
					parts = append(parts, queueStyle.Width(max(1, width-queueStyle.GetHorizontalMargins())).Render(entry.content))
				case "raw":
					parts = append(parts, entry.content)
				case "thinking":
					// Reserve the same header and gutter rows used by streamed reasoning.
					parts = append(parts, activityHeader, reasoningStyle.Render(""))
				case "compaction":
					// A completed compaction pass, in the transcript, in the one
					// colour every compaction is told in. No box: a box means
					// warning or error, and this is neither — it is a system fact
					// about the context, and boxing it would compete with the
					// cards the user is actually being asked about.
					parts = append(parts, "\n"+renderCompactionNotice(entry.content, width)+"\n")
				}
				if len(parts) == 0 && len(rows) == 0 {
					continue
				}
				if rows == nil {
					rows = r.normalize(strings.Join(parts, "\n"))
				}
			}
			result.cache[key] = rows
			start := len(result.rows)
			if entry.role == "thinking" {
				result.thinking = true
				result.thinkingLine = start
				result.activities[start] = "thinking..."
			}
			if entry.active && entry.reasoning != "" && entry.content == "" && len(entry.labels) == 0 {
				result.activities[start] = "thinking..."
			}
			if len(entry.labels) > 0 {
				// The labels are the last rows of the entry, followed by one
				// spacer row. Walk back from there: expanded labels span several
				// rows, so each label's first row is found by subtracting the
				// heights of the labels after it.
				row := start + len(rows) - 1
				for j := len(entry.labels) - 1; j >= 0; j-- {
					row -= entry.labels[j].height()
					if entry.labels[j].activity != "" {
						result.activities[row] = entry.labels[j].activity
					}
					if entry.labels[j].id != "" {
						result.toolRows[row] = entry.labels[j].id
					}
				}
			}
			result.rows = append(result.rows, rows...)
			result.blocks = append(result.blocks, RenderBlock{MessageIndex: entry.index, Content: source, StartLine: start, EndLine: len(result.rows) - 1})
		}
		if !welcome && len(result.rows) > 0 {
			spacer := lipgloss.NewStyle().Background(bg).Render(strings.Repeat(" ", width))
			trailingEmpty := 0
			for i := len(result.rows) - 1; i >= 0; i-- {
				if strings.TrimSpace(result.rows[i]) == "" {
					trailingEmpty++
				} else {
					break
				}
			}
			for trailingEmpty < 2 {
				result.rows = append(result.rows, spacer)
				trailingEmpty++
			}
		}
		return result
	}
}

// renderCompactionNotice draws one compaction line: the glyph on the first row,
// the text word-wrapped to the transcript width, every row in the notice style.
// NO BOX — a box in this transcript means warning or error, and a completed pass
// is neither; it is a system fact about the context.
//
// The text arrives ALREADY worded (compactionNoticeText builds it, and the
// eviction-marker branch passes history's own bytes) and already carries its
// glyph. Wrapping is ansi.Wordwrap rather than Markdown for the same reason the
// ↳ notice rows above use it: a notice is one line of plain fact, and running
// history's marker through a Markdown renderer would let an `id=` that happens to
// bracket-wrap turn into markup. Rows go through transcriptRowRenderer.normalize
// like every other entry, so the padded tail carries the app background — that is
// what keeps the holistic VTE-leak guard clean rather than leaking italic into
// the next surface.
func renderCompactionNotice(text string, width int) string {
	lines := strings.Split(ansi.Wordwrap(text, max(1, width-6), ""), "\n")
	for i, l := range lines {
		prefix := "    " // continuation rows align under the glyph's text, not under it
		if i == 0 {
			prefix = "  "
		}
		lines[i] = compactionNoticeStyle.Render(prefix + l)
	}
	return strings.Join(lines, "\n")
}

// compactionNoticeView is one notice reduced to exactly what the transcript
// needs: the instant it happened and the line that says so.
type compactionNoticeView struct {
	at    time.Time // zero when the notice carries no instant
	stamp string    // that instant in the shape a history message's timestamp uses
	text  string
}

// compactionNoticeViews words every notice stored on the agent, newest wording
// unchanged and in arrival order. It runs on the Update goroutine (before the
// render worker starts) because the wording reads m.formatTokenCount — one
// number source for the bar and the transcript.
func (m *Model) compactionNoticeViews(notices []CompactionNoticeEntry) []compactionNoticeView {
	if len(notices) == 0 {
		return nil
	}
	views := make([]compactionNoticeView, 0, len(notices))
	for _, entry := range notices {
		if entry.Kind == "" {
			continue
		}
		stamp := entry.At
		at, _ := time.Parse(time.RFC3339, stamp) // zero time = "no idea"; goes at the bottom
		views = append(views, compactionNoticeView{at: at, stamp: stamp, text: m.compactionNoticeText(entry.CompactionNotice)})
	}
	return views
}

// insertNoticesInOrder files each notice AFTER the last entry whose own recorded
// time is at or before the notice's, i.e. exactly where it happened relative to
// the conversation. An unparseable time on EITHER side sends the notice to the
// end: a legacy session whose messages carry no timestamps genuinely has no
// comparable order, and "sometime, and here it is last" is the honest rendering
// of that.
//
// WHY NOT JUST APPEND (D12): these notices outlive the moment they describe.
// Pinned below every entry, one line would sit under all future messages for the
// rest of the session — a report about a pass at 14:03 claiming to be the last
// thing that happened at 16:00. Ordering is safe because the row cache is keyed
// on entry CONTENT, never on position (see the key built in renderTranscriptCmd),
// and rows/blocks/toolRows are recomputed sequentially per render; a notice owns
// index -1, exactly like the ephemeral entries the approval and error paths
// already insert, so double-click copy and the tool-badge row map are unaffected.
func insertNoticesInOrder(entries []transcriptEntry, notices []compactionNoticeView) []transcriptEntry {
	for _, n := range notices {
		// The notice's own instant rides along as the entry's timestamp: it is the
		// only honest stamp there (the row reports when the PASS ran, not when it
		// was drawn), and it lets the NEXT notice anchor on it — without it two
		// notices newer than all history would each land after the last message
		// and arrive in reverse.
		entry := transcriptEntry{index: -1, role: "compaction", content: n.text, timestamp: n.stamp}
		pos := len(entries) // the honest default: the bottom
		if !n.at.IsZero() {
			first, lastBefore := -1, -1
			for i, e := range entries {
				ts, err := time.Parse(time.RFC3339, e.timestamp)
				if err != nil {
					continue // an undated entry can be neither boundary
				}
				if first < 0 {
					first = i
				}
				if !ts.After(n.at) {
					lastBefore = i
				}
			}
			// lastBefore wins: that is the entry the pass followed. With none, the
			// notice predates every dated entry, so it sits above them — appending
			// would be the same lie as always, just bigger. An entry with no time
			// at all is no boundary either way, which is why `first` skips past it.
			switch {
			case lastBefore >= 0:
				pos = lastBefore + 1
			case first >= 0:
				pos = first
			}
		}
		entries = append(entries, transcriptEntry{})
		copy(entries[pos+1:], entries[pos:])
		entries[pos] = entry
	}
	return entries
}

// compactionNoticeText words one notice — one line, always naming the mechanism,
// the tokens, and what expand can restore. It lives in the TUI (not in common)
// because wording is presentation: producers report facts. Token counts go
// through m.formatTokenCount, the SAME helper the footer's context bar uses
// (D14), so the transcript and the bar can never disagree about what 8128 tokens
// is called.
//
// Every clause is conditional on the producer having actually reported it: no
// window ⇒ no percentage, no archive id ⇒ no `expand id=`, no archived turns ⇒
// no archived clause. A line that invented either would be worse than a shorter
// one — the reader acts on it. So a pass that reported no segment count says
// `nothing relocated` rather than `0 segments`, which is the honest zero.
//
// The clauses on offer are: the mechanism, the token delta, the window
// percentage, the archived-turns + `expand id=` clause, the reasoning-stripped
// clause, and the write-args-archived clause — the last two naming what the pass
// actually removed rather than only what it recovered.
func (m *Model) compactionNoticeText(n common.CompactionNotice) string {
	switch n.Kind {
	case common.CompactionNoticeShadow:
		// Report-only mode rewrote NOTHING, so the line is about what a run
		// WOULD have done and must not read as one that did.
		return fmt.Sprintf("%s compaction report-only · would save ~%s tokens · nothing rewritten (compaction-mode: shadow)",
			compactionGlyphPass, m.formatTokenCount(n.TokensSaved))
	case common.CompactionNoticeDeclined:
		return compactionGlyphPass + " compaction declined · cache break-even guard · nothing rewritten"
	case common.CompactionNoticeFailed:
		return fmt.Sprintf("%s compaction failed · %s", compactionGlyphPass, m.compactionFailureReason(n))
	case common.CompactionNoticeEscalated:
		// The ending is n.HandedOff, NOT "AgentID != \"\"". The root has an
		// orchestrator id too (common.MainAgentID) and the reactive escalation fires
		// for root and subagent alike, so routing data cannot tell the two apart —
		// and it must not be "fixed" by blanking AgentID, which the TUI routes on.
		// Both wordings keep the freed count, the window and the percent floor: the
		// reader needs the number that was refused, not just the verdict.
		target := "request not retried"
		if n.HandedOff {
			target = "remainder handed off to the orchestrator"
		}
		if n.ContextWindow <= 0 {
			return fmt.Sprintf("%s compaction stopped · freed %s tokens · below the %d%% floor, so the pass would not pay for the cache it broke · %s",
				compactionGlyphStop, m.formatTokenCount(n.TokensSaved), n.MinFreedPercent, target)
		}
		return fmt.Sprintf("%s compaction stopped · freed %s of %s (<%d%% floor, the pass would not pay for the cache it broke) · %s",
			compactionGlyphStop, m.formatTokenCount(n.TokensSaved), m.formatTokenCount(n.ContextWindow), n.MinFreedPercent, target)
	}

	// The mutating mechanisms: one shape, three mechanisms. Totals and segment
	// counts appear only when the producer reports them.
	recovered := fmt.Sprintf("· −%s tokens", m.formatTokenCount(n.TokensSaved))
	if n.ContextWindow > 0 {
		pct := float64(n.TokensSaved) * 100 / float64(n.ContextWindow)
		if n.TokensBefore > 0 {
			recovered = fmt.Sprintf("· −%s tokens (%s → %s · %.1f%% of %s window)",
				m.formatTokenCount(n.TokensSaved), m.formatTokenCount(n.TokensBefore), m.formatTokenCount(n.TokensAfter), pct, m.formatTokenCount(n.ContextWindow))
		} else {
			// No totals is not an empty context: a producer that reported no
			// before/after sum has no totals to show, and "0 → 0" would read as a
			// history that was empty and then stayed empty. The share of the
			// window is still fully supported by TokensSaved/ContextWindow, so the
			// parenthetical keeps exactly that.
			recovered = fmt.Sprintf("· −%s tokens (%.1f%% of %s window)", m.formatTokenCount(n.TokensSaved), pct, m.formatTokenCount(n.ContextWindow))
		}
	}
	archived := ""
	if n.EvictedTurns > 0 {
		if n.ArchiveID != "" {
			archived = fmt.Sprintf(" + %d turns archived (expand id=%s)", n.EvictedTurns, n.ArchiveID)
		} else {
			archived = fmt.Sprintf(" + %d turns archived", n.EvictedTurns)
		}
	}
	// Provenance clauses, each conditional on the producer reporting it: a
	// pass that stripped no reasoning says nothing about reasoning. Appended
	// to the elide line only — reasoning stripping and write-argument
	// relocation are elide-pass mechanisms, so the emergency and oversized
	// lines keep their existing wording.
	provenance := ""
	if n.ReasoningBytes > 0 {
		provenance += fmt.Sprintf(" · %s tok reasoning stripped", m.formatTokenCount(n.ReasoningBytes))
		if n.ReasoningStripped > 0 {
			provenance += fmt.Sprintf(" (%d turns)", n.ReasoningStripped)
		}
	}
	if n.WriteArgsElided > 0 {
		provenance += fmt.Sprintf(" · %d write args archived", n.WriteArgsElided)
		if n.WriteArgsBytes > 0 {
			provenance += fmt.Sprintf(" (%s)", humanBytes(n.WriteArgsBytes))
		}
	}
	switch n.Kind {
	case common.CompactionNoticeTruncate:
		if n.ArchiveID != "" {
			return fmt.Sprintf("%s context compacted · oversized tool results archived (expand id=%s) %s",
				compactionGlyphPass, n.ArchiveID, recovered)
		}
		return fmt.Sprintf("%s context compacted · oversized tool results archived %s", compactionGlyphPass, recovered)
	case common.CompactionNoticeEvict:
		if n.ArchiveID != "" {
			return fmt.Sprintf("%s context compacted · emergency eviction · %d turns archived (expand id=%s) %s",
				compactionGlyphPass, n.EvictedTurns, n.ArchiveID, recovered)
		}
		return fmt.Sprintf("%s context compacted · emergency eviction · %d turns archived %s",
			compactionGlyphPass, n.EvictedTurns, recovered)
	default: // CompactionNoticeElide — the lossless mechanism.
		parts := []string{compactionGlyphPass + " context compacted", "lossless elision"}
		switch {
		case n.SegmentsElided > 0:
			parts = append(parts, fmt.Sprintf("%d segments → store (expand to restore)", n.SegmentsElided))
		case n.ReasoningBytes > 0 || n.WriteArgsElided > 0 || n.EvictedTurns > 0:
			// Some other lever did the work and says so in its own clause below;
			// staying silent about segments is honest, "0 segments" is noise — and
			// "(expand to restore)" over zero relocated segments is a promise about
			// material that was never relocated.
		default:
			parts = append(parts, "nothing relocated")
		}
		return strings.Join(parts, " · ") + archived + provenance + " " + recovered
	}
}

// compactionFailureReason names the failure the way the notice can support: it
// carries no error value (the executor's diagnostics own the detail), so the
// transcript says WHICH lever stopped working and, honestly, what state history
// is in as a result.
func (m *Model) compactionFailureReason(n common.CompactionNotice) string {
	switch {
	case n.SegmentsElided > 0 || n.MessagesCompacted > 0:
		return fmt.Sprintf("the walk stopped partway (%d segments relocated, %d messages rewritten) · nothing further was recovered",
			n.SegmentsElided, n.MessagesCompacted)
	default:
		return "nothing was relocated · history left as it is"
	}
}

func transcriptError(err error) string {
	text := err.Error()
	// Typed context exhaustion (the executor guard's terminal error, the
	// finish_reason=length wrap, or the provider classification) renders the
	// dedicated card: the error text itself carries the compaction outcome
	// ("context limit hit — auto-compacted (saved ~N tokens), …") and the
	// manual recovery steps, so the card shows what late already tried.
	if errors.Is(err, client.ErrContextExceeded) {
		return fmt.Sprintf("**Context Limit Exceeded**\n\n%s", text)
	}
	// Legacy text matching: pre-dating the typed sentinel, some surfaces
	// (saved transcripts, replayed errors) only carry the raw strings.
	if strings.Contains(text, "exceeds the available context size") || strings.Contains(text, "context_length_exceeded") {
		return "**Context Limit Exceeded**\n\nThis session has hit the model's absolute context limit. Please **start a new session** to continue your work."
	}
	return fmt.Sprintf("Error: %v", err)
}
