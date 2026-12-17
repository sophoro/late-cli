package tui

import (
	"strings"

	"charm.land/lipgloss/v2"
)

// statusGlossaryLines is the whole page as plain text: every footer segment,
// row by row, and how the segments relate. The view renders it row by row, and
// a test asserts against it without a viewport, a filesystem, or a terminal.
// It is the in-app counterpart of docs/jev-compaction.md 'Compaction Status in
// the Footer' — same segments, same order, same drop priority, written for the
// person reading the footer rather than the code drawing it.
func statusGlossaryLines() []string {
	return []string{
		"── ROW 1 · STATUS BAR (the focused agent) ──",
		"  ✦                       working",
		"  [     ]                 idle — a subagent is waiting on you (tab to it)",
		"  orchestrator › coder #0 which agent you are looking at; tab switches,",
		"                          shift+tab cycles",
		"  ⎇ branch / folder name  the repository you are in",
		"  centre text             the current action, or a warning or toast",
		"  ⚠ coder #0 needs approval · tab to switch",
		"                          a child is blocked on a tool decision",
		"  ⚠ coder #0 quiet for 4m (streaming) · tab to switch",
		"                          a child showed no sign of life for that long —",
		"                          no token, no tool, no prompt — and the liveness",
		"                          watchdog stepped in. Quiet is NOT 'needs",
		"                          approval' above: nothing here waits on you",
		"  quiet 4m (streaming)    the focused agent's own version of that notice;",
		"                          it clears as soon as that agent produces output",
		"  prompt 64% · 5.2k t/s   speed chip — needs a 90-column terminal, hidden",
		"                          narrower than that",
		"  context bar             used/max tokens for the focused agent, plus the",
		"                          percentage; turns coral at 85% and above",
		"  📎 2 files              attached files",
		"  workers 12k             tokens spent by subagents; the first thing dropped",
		"                          when the row runs out of room",
		"",
		"── ROW 2 · INFO BAR (/infobar toggles this row and the one below it) ──",
		"  api.example.com · gpt-4o  which endpoint won and which model is answering;",
		"                          the host is clipped to 24 columns, the model to 40",
		"  approval ask            tools wait for you. approval off means",
		"                          unsupervised — the autonomous / podman mode, where",
		"                          nothing asks",
		"  todos –                 no plan yet. todos 3/7 is done/total, and it turns",
		"                          green when everything is done",
		"  subagents 2 running     only while children are live, with",
		"                          ', 1 awaiting approval' when one is blocked",
		"                          on you and ', 1 stalled' when the watchdog had",
		"                          to intervene; neither part prints at zero",
		"  turn 1m42s              elapsed time for the focused agent",
		"  too narrow              segments go in this order: host, then turn, then",
		"                          todos, then subagents",
		"",
		"── ROW 3 · COMPACTION (one line, exactly terminal width, never reflows) ──",
		"The row prints only cells every terminal font measures as one column, so it",
		"always fits the window it was measured for. Every mark on it is ASCII.",
		"Punctuation is the boundary: ' | ' starts the NEXT entry, ', ' adds more",
		"about the entry just before it.",
		"The badge is the state compaction is in. Exactly one shows, first match wins:",
		"  jev compacting...       a full-history run is in flight on this agent's tab",
		"  jev ! no backend        the mode asks for compaction but no scorer resolved:",
		"                          nothing is scored, nothing is relocated — fix the",
		"                          wiring",
		"  jev ! fail-open         a 401 or a dead backend switched scoring OFF for the",
		"                          rest of the session; every segment is kept verbatim",
		"  jev ! error             the last run failed; the pipeline itself still works",
		"  jev ! disarmed          the auto-trigger already fired and has not re-armed",
		"  jev shadow              scoring and logging only, relocating nothing",
		"  jev enabled             armed and idle — the healthy default",
		"  jev off                 compaction was never asked for; the row still prints",
		"If root and subagents resolved different modes the badge names both, as",
		"ONE entry — a comma, because on this row a pipe means NEXT entry:",
		"  jev shadow (main), enabled (subagents)",
		"Then, in order. A zero or empty part never prints at all:",
		"  ! <reason>              why the pipeline is degraded or the last run failed;",
		"                          clipped to 36 columns and the LAST thing dropped,",
		"                          so a narrow terminal can never hide 'compaction is",
		"                          off'",
		"  tripped <N>             gate safety stops that fired this session",
		"  tsafe / router / gw / offline / stale",
		"                          the scorer in use: tsafe = typesafe, router =",
		"                          openrouter, gw = gateway; offline and stale print",
		"                          in full",
		"  -4k/12                  tokens freed since launch and segments elided;",
		"                          the sign is a plain ASCII hyphen and the segment",
		"                          count is separated by an ASCII slash. Prints as",
		"                          <N> elided when a run moved segments but freed",
		"                          nothing",
		"  store <N>               retrievable originals held in compaction-store.jsonl",
		"  retained <size>         the bytes behind them —",
		"                          what /expand can still return",
		"  runs <N>                completed full-history runs",
		"  archived <id>, /expand",
		"                          the FOCUSED agent's own archived output, or",
		"                          <N> archived, /expand",
		"  frozen <N>              frozen-prefix high-water mark: what a run was never",
		"                          allowed to touch — this explains a run that saved",
		"                          nothing",
		"  cand <N> (<P>%)         shadow decisions scored since launch, and the share",
		"                          of them that would have been elided at their own",
		"                          floor",
		"  , exp <N>               the tail of the cand entry, once you fetched any",
		"                          back: the false-positive count",
		"  auto <P>%               the context-usage percent the auto-trigger waits",
		"                          for; no auto segment means compaction runs only",
		"                          when asked",
		"  handoff <P>%            a subagent's own budget before a graceful handoff",
		"  handoffs <N>            subagent runs that handed their history to a summary",
		"  thr <floor>, /compaction",
		"                          the score floor in force (0.35 prints as thr 0.35)",
		"                          and the live editor; right-aligned, and the FIRST",
		"                          thing deleted when space is tight",
		"",
		"── HOW THEY RELATE ──",
		"  - The context bar on row 1 is the number auto <P>% fires on. Cross it and",
		"    the trigger runs: jev compacting... appears on that agent's tab.",
		"  - Firing once DISARMS the trigger (jev ! disarmed) until usage falls 9",
		"    points below the percent, or until /new. A tall context bar next to",
		"    disarmed is expected, not a fault.",
		"  - thr gates how much one pass may remove. cand <N> (<P>%) is what that floor",
		"    would have removed in shadow mode, and exp <N> counts what you asked back.",
		"    A high (P%) with exp rising means the floor is too aggressive for this",
		"    workload — raise it in /compaction.",
		"  - A pass that removes something moves the originals into the record store:",
		"    store and retained grow, -Nk/M and runs count up, and the archived hint",
		"    says which of your turns can be restored. Nothing is lost — /expand",
		"    returns the original bytes byte for byte.",
		"  - handoff <P>% and handoffs <N> are subagent-side and unrelated to the row-1",
		"    context bar: a child summarised its own history instead of being cut off.",
		"  - Scope: compacting..., disarmed and the /expand hint follow the",
		"    FOCUSED agent, because they describe one conversation. Everything else",
		"    describes the process — one pipeline, one store, one config — so tabbing",
		"    never changes them. The one exception is the mode word, which can name",
		"    both halves.",
		"  - The ! fail-open badge overrides every number: scoring is off for the rest",
		"    of the session and the savings simply stop moving. A 401 cannot heal",
		"    mid-session — re-key and restart.",
		"  - Narrow window: the thr hint goes first and whole, then the /expand hint,",
		"    cand, frozen / auto / handoff %, the savings cluster, the backend name,",
		"    tripped, handoffs, and ! <reason> last of all. The badge is never",
		"    dropped, so even at 24 columns the row still says compaction is in.",
		"  - Rows 2 and 3 vanish together when /infobar is off or the file picker is",
		"    open, and the height they reserved is released at the same moment, so the",
		"    transcript never jumps.",
		"",
		"── WHERE TO GO DEEPER ──",
		"  Deep reference: docs/jev-compaction.md",
		"    section 'Compaction Status in the Footer'",
		"  Edit settings while running: /compaction",
		"  Archived output and restore: /expand",
		"  Keybindings and commands: /help (or ctrl+h)",
	}
}

// renderStatusView paints /status into the viewport, mirroring renderConfigView:
// a header rule, text rows, a footer hint, and nothing else. Each glossary row
// is one styled run, so a row's text survives the terminal as a contiguous
// string. The renderer lives beside its own data for the reason view.go's
// render branch states for the compaction editor: a full-screen surface belongs
// beside its own data, not in the file that renders the transcript. And this
// page reads nothing — the glossary is static text, so no keypress here can
// touch the record store, the filesystem, or the compaction pipeline.
func (m *Model) renderStatusView() {
	s := m.GetAgentState(m.Focused.ID())
	s.LastTotalContent = ""

	// One style for the whole page: every glossary row is one styled run, so a
	// row survives the terminal as a contiguous string. config_view.go also
	// builds a dimmed hintStyle because its report has a second, advice-shaped
	// half; this page has no advice half, so it would be an unused local.
	rowStyle := lipgloss.NewStyle().
		Foreground(textColor).
		Background(appBgColor).
		PaddingLeft(2)

	lines := []string{viewHeaderStyle.Render("── Status bar · what the footer means ─────────────"), ""}
	for _, line := range statusGlossaryLines() {
		lines = append(lines, rowStyle.Render(line))
	}
	lines = append(lines, "", viewFooterStyle.Render("pgup/pgdn scroll · esc / q back — this page never changes anything"))

	m.Viewport.SetContent(strings.Join(lines, "\n"))
}
