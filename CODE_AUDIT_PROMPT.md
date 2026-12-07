Create an exhaustive, multi-phase execution plan and audit runbook for a comprehensive, adversarial code review of an experimental **context compaction pipeline** inside a **Go-based TUI agent built with Bubble Tea (`charmbracelet/bubbletea`)**.

### Architectural & Operational Context
- **Execution Model:** This plan will be executed by a **subagent loop** (e.g., an Orchestrator agent dispatching isolated read-only/test-runner Review Subagents, a Stress-Test/Reproduction Subagent, and a Synthesis/Gatekeeper Subagent). Design the plan so each phase maps cleanly to discrete subagent prompts with strict context boundaries, handoff artifacts, and deterministic exit criteria.
- **Target System:** Go (concurrency via goroutines/channels/`context.Context`, memory/slice lifecycle, serialization) + Bubble Tea (Elm architecture: `Model`, `Init()`, `Update(tea.Msg)`, `View()`, async `tea.Cmd` workers, viewport/renderer state).
- **Primary Attack Surface:** An experimental context compaction subsystem (token/byte accounting, message history truncation/summarization, tool-call/tool-result pairing preservation, system prompt/pinned context retention, and mid-stream/mid-turn compaction triggers).
- **Adversarial Stance:** Assume the compaction algorithm silently corrupts conversation invariants, orphans tool-call pairs, races against Bubble Tea's `Update` loop or streaming LLM responses, deadlocks under cancellation, or triggers infinite compaction loops. Trust zero comments, commit messages, or author summaries—verify everything directly against raw diffs, AST/call graphs, and adversarial test execution.

### Required Plan Architecture (Produce as a Heavy Audit Artifact)

#### 1. Subagent Orchestration & Context Isolation Topology
- Define the exact subagent roles, allowed tools (read-only code inspection vs. `go test -race` / fuzz execution), context budgets (so review subagents don't drown in diffs or trigger their own compaction bugs), and structured JSON/Markdown handoff schemas between passes.
- Define anti-looping and termination rules (e.g., max iteration caps, falsifiability requirements so subagents cannot invent theoretical bugs without code citations or failing tests).

#### 2. Phase 1: Codebase Recon & Invariant Extraction
- Step-by-step instructions to map the exact data flow from raw user/assistant/tool messages -> token estimation -> compaction trigger -> compaction worker (`tea.Cmd` or background goroutine) -> state replacement in `tea.Model` -> next LLM API payload serialization.
- Explicit checklist of **Non-Negotiable System Invariants** to extract and verify:
  - *LLM Protocol Invariants:* Strict alternation/role ordering, never severing `assistant(tool_use)` from its corresponding `tool_result` block(s), preserving system instructions and pinned anchor messages.
  - *Bubble Tea / Elm Loop Invariants:* No direct mutation of `tea.Model` slices/maps inside async `tea.Cmd` goroutines; proper generation/sequence IDs so stale compaction results don't overwrite newer messages arriving while compaction was in flight; clean UI viewport/scroll-offset/spinner state reconciliation after history shrinks.
  - *Go Concurrency & Resource Invariants:* Proper `context.Context` propagation on user interrupt (`Ctrl+C` / `tea.Quit`), bounded goroutine lifetimes, zero channel leaks, safe slice capacity reuse (no aliasing bugs corrupting retained messages).

#### 3. Phase 2: Adversarial Attack & Failure Matrix (Domain-Specific Passes)
Organize into dedicated, single-focus subagent audit passes with concrete falsification hypotheses for each:
- **Pass A — Compaction Boundary & Protocol Corruption:** Mid-tool-call compaction, multi-tool parallel calls, oversized single tool outputs exceeding the entire post-compaction budget, empty/degenerate histories, unicode/multi-byte boundary slicing, and token estimator drift vs. actual provider tokenizer counts.
- **Pass B — Infinite Compaction & Thrashing Loops:** Scenarios where compacted output + system prompt + next tool output immediately re-triggers compaction on every turn (livelock), or where summarization LLM calls fail/timeout/return oversized summaries.
- **Pass C — Bubble Tea Async Race Conditions & Stale State:** User submits a new prompt or cancels streaming (`tea.KeyMsg`) *while* an async compaction `tea.Cmd` is running; out-of-order `tea.Msg` delivery; UI viewport panics (out-of-bounds cursor/scroll offset when message count drops); `go test -race` verification targets.
- **Pass D — Persistence, Rollback & Crash Consistency:** Session serialization/deserialization (SQLite/JSONL/disk) mid-compaction, partial writes, undo/rewind behavior after compaction, and observability/audit logging of dropped context.

#### 4. Phase 3: Automated Stress-Testing & Adversarial Harness Specification
- Specify concrete Go test suites the Testing Subagent must write and execute:
  - **Property-Based / Fuzz Tests (`testing.F`):** Random sequences of user prompts, streaming chunks, parallel tool calls, malformed UTF-8, and arbitrary compaction thresholds asserting protocol invariants after every step.
  - **Concurrency & Race Stress Tests (`go test -race -count=100`):** Simulated rapid `tea.Msg` bursts (window resizes, keystrokes, stream deltas, compaction completions, cancellations) hammering the `Update` loop.
  - **Pathological Input Benchmarks:** 10MB single tool output, 500 rapid micro-turns, zero-budget edge cases, and flaky/failing summarizer responses.

#### 5. Phase 4: Evidence-Backed Triage & Gatekeeper Rubric
- Define severity tiers (**S0 Blocker / Data or Protocol Corruption** down to **S3 Minor / Observability Gap**).
- Enforce a mandatory finding template for every reported issue:
  1. **Severity & Invariant Violated**
  2. **Exact Location (`file.go:line`, symbol)**
  3. **Concurrency / State Interleaving Trace** (step-by-step message/goroutine sequence)
  4. **Deterministic Reproduction (`go test` snippet or fuzz seed)**
  5. **Smallest Safe Fix**
  6. **Falsification Criteria (What evidence in the code would disprove this finding)**
- Require a **Verified Safe Ledger** documenting every invariant explicitly checked and cleared with file/line citations so coverage gaps are immediately visible.

Output the entire response as a complete, self-contained **Adversarial Audit Runbook** ready to be dropped into a repo (`AUDIT_PLAN.md`) and executed by an orchestrator agent.

