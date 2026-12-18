# Architecture

## Design Goal

Late treats **central context as the scarce resource**.

Standard coding agents accumulate codebase scans, compiler traces, file dumps, and failed diffs into a single expanding trajectory. As execution noise pollutes the context window, model reasoning degrades significantly.

Late splits planning from execution: the **Lead Orchestrator** retains only high-level plans, architectural decisions, and verified results. All intermediate execution noise is absorbed and discarded inside isolated, disposable worker contexts.

---

## Core Components

### Lead Orchestrator
- **Role:** High-level system architect, planner, and verifier.
- **Capabilities:** Explores high-level project structure, writes implementation plans, tracks progress via todos, and coordinates execution.
- **Hard Constraints:**
  - Cannot directly edit files (`write_file` and `target_edit` are physically unregistered).
  - Destructive shell operations are blocked (including output redirection `>`).
  - Instructed not to perform broad direct codebase scans; delegates discovery to the Researcher.
- **Subagent Spawning:** Dispatches atomic implementation steps to specialized workers sequentially via `spawn_subagent`, or via `spawn_subagents` (which replaces `spawn_subagent` when `max_async_subagents` is above 1 and accepts one or multiple concurrent tasks).

### Researcher
- **Role:** Read-only codebase explorer and contextual investigator.
- **Capabilities:** Uses native search tools (`read_file`, `search_content`, `find_files`) and safe shell commands to trace logic, inspect dependencies, and map repository geography.
- **Context:** Operates in a fresh, isolated context per invocation.
- **Output:** Returns structured, high-signal findings directly to the orchestrator.
- **Restrictions:** Cannot edit files, orchestrate, create implementation plans, manage session todos, or spawn further agents.

### Coder
- **Role:** Focused implementation worker for atomic code modifications.
- **Capabilities:** Uses precise edit tools (`target_edit`, `write_file`) and shell execution (`bash`) to apply diffs, run builds, and execute test suites.
- **Context:** Operates in a fresh, isolated scratchpad for a single assigned task.
- **Output:** Returns concise diagnostics (exact changes made, test outcomes, or encountered ambiguities).
- **Restrictions:** Cannot orchestrate, create implementation plans, manage session todos, or spawn further agents.

---

## Execution Flow

1. **User Request:** User submits a feature request, refactor, or bugfix.
2. **Context Discovery (Optional):** For non-trivial tasks, the Orchestrator invokes `spawn_subagent` (or `spawn_subagents` when `max_async_subagents > 1`, type: `researcher`) to inspect the codebase and report constraints, relevant files, and patterns.
3. **Plan Formulation:** The Orchestrator synthesizes findings and writes a formal plan to `./implementation_plan.md` via `write_implementation_plan`.
4. **Milestone Tracking:** The Orchestrator registers atomic phases using `create_todos`.
5. **Worker Delegation:** (If approved:) The Orchestrator invokes `spawn_subagent` (type: `coder`) for an individual atomic step, or `spawn_subagents` (when `max_async_subagents > 1`) with 1 entry for a sequential step or multiple entries for concurrent execution of independent steps.
6. **Isolated Execution:** The Coder inspects designated files, applies modifications, and runs validation commands within its private context.
7. **Structured Handoff:** The Coder returns a structured summary of applied changes, test results, or blocking issues. Its ephemeral scratchpad is terminated.
8. **Verification & Advancement:** The Orchestrator evaluates the result, marks the task complete via `finish_todo`, and proceeds to the next step.

---

## Why Context Isolation Matters

- **Execution Noise Accumulation:** Full file reads, compiler diagnostics, linters, and failed patch attempts rapidly saturate context windows.
- **Cognitive Degradation:** Empirical benchmarks show long-context models suffer up to a ~45% drop in reasoning accuracy once context utilization crosses 40–50% (arXiv:2601.15300).
- **Disposable Scratchpads:** Failed attempts, test logs, and intermediate grep queries are useful only during execution. Discarding them after task completion prevents low-value execution history from tainting the model's reasoning ability.
- **Focused Central Context:** The Orchestrator's context window contains only architectural intent, milestone status, and verified outcomes.
- **Exceeding Single-Window Limits:** In local testing, models with a 64k context budget have completed 200k+ tokens of aggregate engineering work because execution was distributed across fresh, disposable contexts.

---

## Architectural Enforcement

Unlike systems where subagent delegation is merely prompt-recommended or optional, Late enforces separation at runtime:

- **Physical Tool Namespace Pruning:**
  - Write tools (`write_file`, `target_edit`) are not registered in the Orchestrator's tool registry.
  - Planning and delegation tools (`spawn_subagent`, `spawn_subagents`, `batch_spawn_subagents`, `write_implementation_plan`, `create_todos`, `list_todos`, `finish_todo`) are omitted when constructing subagent registries.
- **Shell-Level Enforcement:**
  - Shell commands pass through an AST and policy engine. Shell output redirection (`>`) is blocked, preventing orchestrator workarounds to write files via shell scripts.
  - Search commands (`grep`, `find`, `rg`) are gated with directions to use native `.gitignore`-aware search tools.
- **Non-Recursive Leaf Workers:** Subagents cannot spawn other subagents. Orchestration hierarchy is strictly flat (Depth = 1).
- **Mandatory Delegation Pipeline:** Because the orchestrator lacks modification primitives, all codebase mutations must pass through worker delegation.

---

## Context & Cache Strategy

- **Deterministic & Cache-Stable Prefixes:** Late avoids toggling between global "Plan" and "Build" modes, preserving KV-cache prompt prefixes across interaction turns. In Late the orchestrator is always planning.
- **Disposable Compute vs. Central Context:** Late intentionally expends more aggregate inference across ephemeral workers to protect the central orchestrator's decision-making context.
- **Optimization Metric:** Late optimizes for **maximum useful work per unit of central context**, rather than minimizing raw aggregate token counts. Cheap, disposable compute is traded for high-fidelity architectural reasoning.

### Late's Half and the Server's Half

"Did the orchestrator keep its prompt cache?" has two owners, and Late controls only one of them.

- **What Late guarantees: a byte-stable, append-only request prefix.** While a child runs, the orchestrator's own turns stop — it is parked inside the tool call (`internal/tool/subagent.go:345-348` for a single child, `:370-388` for a batch that `wg.Wait()`s on the parent). Its next request is the previous one plus exactly two messages: the `assistant` turn carrying `tool_calls`, committed before any tool executes (`internal/executor/executor.go:888`), and the `tool` result once the child returns (`internal/executor/executor.go:361`). Nothing above them shuffles: tool definitions are emitted from the registry in name order (`internal/common/tools.go:62-73`), and the volatile `<retrieved_context>` block is appended last in the outgoing copy only, never in stored history (`internal/session/session.go:871-883`). Rewinding or rewriting history is the operation that does invalidate the prefix.
- **What the server decides: how much of that prefix it still holds.** Which slot answers, how long a prefix is retained, and what gets evicted are the server's choices — and Late deliberately sends it no identity to route on. No slot id, no cache key, no session field: `Tag` is `json:"-"` like `OnConnect` (`internal/client/types.go:160-179`), and the headers are `Content-Type`, `Accept`, a conditional `Authorization`, and User-Agent/attribution (`internal/client/client.go:86-95, :133-138, :219-225`). The shared HTTP client also sets `DisableKeepAlives: true` (`internal/client/client.go:77-82`), so there is not even connection affinity. By default the orchestrator and every child share that one client instance (`cmd/late/main.go:1191-1217`) — same endpoint, same model, same KV-cache pool.

So Late reports instead of promising. `/cache` prints the server's own numbers per request — `timings.cache_n` / `prompt_n` / `prompt_ms`, recorded on the client as `client.Sample` (a ring of the last 64 per client, tagged `orchestrator` / `subagent:<name>`, `internal/client/inference_stats.go`): the traffic mix on the endpoint per tag, then one row per orchestrator request — `reused`, `evaluated`, `reuse`, `idle`, `others`, `prefill` (dropped when no request reported a cost) — and a verdict of `warm` at reuse ≥ 50%, `thin` at 5–50%, or `COLD` under 5% when the server had to evaluate more than 1000 tokens (`internal/tui/cache_report.go`). The two columns that explain a cold request are `idle` (time since the orchestrator's previous request — the prefix aged out) and `others` (how many other requests completed on that endpoint inside that gap — a child overwrote it). A backend that reports no timings prints dashes plus the line saying reuse cannot be measured; it is never rendered as 0%. Slot sizing and the isolation option are in the [Quickstart](quickstart.md#giving-subagents-room-on-the-server).

---

## Context Compaction

Oversized tool outputs are segmented, scored, and low-scoring runs replaced by `[[elided …]]` pointers into an append-only JSONL store (`expand`/`recall` read it back). The pipeline — segmentation into paragraph runs behind a 400-token min-gate, per-segment question building (the noul keep question with its `Considering item <ref> only:` prefix; profiled mode's five dimensions keep/injection/type/role/lifetime), batch packing, the gate (keep threshold, max-elide-fraction tripwire, protected floors for stacktrace/diff segments, injection quarantine), elision, store, read side — is backend-agnostic. Backends hide behind two interfaces, `Scorer.ScoreBatch` and `Profiler.ProfileBatch`, implemented by `*DecisionClient` (all three network backends: one wire protocol, different endpoints) and by `ScriptedScorer` (offline, in-process).

Selection order: a set `compaction-backend: "offline"` in `config.json` wins outright; otherwise `JEV_API` names a backend explicitly; otherwise auto-detection takes the first fully configured of `typesafe → openrouter → gateway`. Nothing resolving degrades `enabled` to `shadow` with a warning — compaction never blocks a turn. This fork's live configuration (default backend, keys, fallbacks, shadow-log operations) is documented in [jev-compaction.md](jev-compaction.md).

The model id is a knob as well: `compaction-model` in `config.json` overrides `JEV_MODEL`, and the pin is applied inside backend resolution rather than at each caller, so all four resolution sites — the pipeline, the setup probe, the preflight, and `-check-compaction` — send and report one and the same id.

### typesafe and openrouter — hosted decisions service

Both speak the identical protocol and differ only in endpoint, model id, and where the key lives:

| | `typesafe` | `openrouter` |
| --- | --- | --- |
| URL | `https://api.typesafe.ai/v1/systemone` | `https://openrouter.ai/api/alpha/decisions` |
| `model` sent | `jev-latest` (overridable: `compaction-model` / `JEV_MODEL`) | `~typesafe/jev-latest` (overridable: `compaction-model` / `JEV_MODEL`) |
| Key (env wins) | `TYPESAFE_API_KEY` / `~/.config/late/compaction-typesafe.key` | `OPENROUTER_API_KEY` / `compaction-openrouter.key` |

**The wire contract.** `POST {"model", "state":{"task","items":[{ref,text},…]}, "questions":{key:{"type","instructions","criteria"}}}` → `200 {"answers":{key:…},"usage":{…}}` with bearer auth and an `X-Title: jev-compaction` header. One tool output fans out into several requests under the protocol ceilings: at most 32 questions per request; token estimates keep state + questions under 64k; a profiled run packs ≤6 items per request (30 questions) with 90% headroom on both the 64k state+all-questions and 32k state+longest-question budgets; items ride in lexicographic ref order so the split is deterministic. A single item that cannot fit a budget alone is skipped per-item (kept). A process-local rate limiter paces requests at 16/s with burst 16.

**Answers.** Response bodies are capped at 8 MiB, and a `200` that does not speak the protocol is treated as a backend outage (retryable), not a bad request. A noul answer may be `{"type":"noul","noul":f}` — and, for local gateways, a bare JSON number or numeric string — clamped into `[0,1]`; a choice answer is `{"type":"choice","choice":o,"probabilities":{…}}` or a bare string. A **missing answer key is a per-item failure**: that segment keeps, the batch stays fine. Unusable answers likewise land in a per-item error map, never failing the batch.

**Status taxonomy** (`DecisionStatusError` kinds — the contract every backend, including a self-hosted one, is written against):

- `400` → validation: the request is broken; retrying cannot help, so none happens.
- `401` → auth: nothing sent after can succeed. Retries stop and the client is **poisoned** — `Unavailable()` short-circuits all further scoring for the session (fail-open, no request storms).
- `403` → rejected: the firewall refused to *read* the content, which must never poison a session whose credentials work. A refused profiled batch is re-asked **item by item**; an item still refused alone comes back `Rejected`, the gate's quarantine trigger.
- `408`/`429`/`5xx`/transport/timeout → unavailable: up to 4 attempts total, full-jitter backoff (500 ms base, 30 s cap, server `Retry-After` honored under a ceiling), each attempt bounded by a 30 s per-attempt timeout.
- Exhaustion is a batch failure, and a batch failure is **fail-open**: the tool output enters context untouched.

The decoded `usage` envelope feeds the decisions-call tally reported by `-check-compaction`.

### gateway — a self-hosted endpoint (the bundled shim)

The same client and the same bytes against an operator-provided URL: `JEV_GATEWAY_URL` is POSTed verbatim (any path), keyed by `JEV_GATEWAY_API_KEY` / `compaction-gateway.key`, still sending `model: "jev-latest"`. This is the door `tools/jev-gateway` is built for: a small Go server that answers the envelope from a local chat model via constrained decoding — yes/no grammar-pinned with the noul taken as a softmax of the two token logprobs (`sigmoid(lpYes − lpNo)`), choice questions pinned to the request's own criteria keys, and request-level accommodations for reasoning servers (operational details: `tools/jev-gateway/README.md` and [jev-compaction.md](jev-compaction.md)). Its degradation paths are designed around exactly the contract above: internal deadline (25 s, clamped below the client's 30 s) answers `200` with **partial** answers; model down answers `503`; over capacity answers `429` (both with `Retry-After`); per-key confusion simply omits that answer (late keeps the segment); bearer mismatch is the only 401 — a deliberate session-disable lever; it **never sends 403**, because the injection question does the quarantine job in score space. `late-podman` forwards the `JEV_API`/`JEV_GATEWAY_URL`/`JEV_GATEWAY_API_KEY` trio into containers, whose host networking reaches a loopback shim.

### offline — the scripted scorer (demos and tests only)

`compaction-backend: "offline"` swaps `*DecisionClient` for the in-process `ScriptedScorer`: `ScoreBatch` maps the first byte of `sha256(task + "\x00" + text)` into `[0,1)`, and `ProfileBatch` takes injection from byte 1, type/role/lifetime from the following digest bytes, with one-hot option distributions. The entire flow — segmentation, gate, pointers, store, `expand`, even `-check-compaction` (which runs against the scripted scorer in this mode and passes by construction) — works with no key and no network, identically in every process. Two honesty notes the code carries too: the scorer can never fail, so the fail-open path stays cold offline, and the scores measure nothing about essentialness — anything elided is elided by hash luck, quarantine included. The config entry's win over the environment is deliberate: an explicit statement about where scoring happens must not be hijacked by an ambient `JEV_API`.

---

## Planning and Todos

- **Plan Initialization:** Plans are committed to disk (`implementation_plan.md`) through `write_implementation_plan` before code modifications begin.
- **Todo Lifecycle:**
  1. `create_todos`: Called by the Orchestrator immediately after the plan is saved to initialize sequential milestones in session memory.
  2. `list_todos`: Consulted by the Orchestrator to monitor overall progress across turns.
  3. `finish_todo`: Invoked by the Orchestrator as each worker successfully delivers and verifies an atomic step.
- **Subagent Protection:** Todo management is restricted to the main orchestrator agent (`id == common.MainAgentID`). Subagents are blocked from modifying session milestones.
- **Resilience Across Turns:** The todo state lives in root orchestrator memory and survives subagent termination, providing a stable backbone throughout multi-step refactors.

---

## Model Routing

- **Default Configuration:** The Lead Orchestrator and all worker subagents share the same configured model by default.
- **Hybrid / Heterogeneous Routing:** Independent models and endpoints can be assigned per agent type (e.g., routing planning to a high-capacity frontier reasoning model, while routing atomic code edits and search to fast, cost-effective models).
- **Model-Agnostic Backend:** Interacts with any standard OpenAI-compatible API endpoint (local or remote).

---

## llama.cpp Integration

- **Automatic Discovery:** Defaults to `http://localhost:9931`. When connected to `llama-server`, Late automatically queries `/props` or `/models` to configure context lengths without manual user setup. The `/models` list feeds more than the context-size probe: the `/model` picker shows the ids the endpoint advertises alongside the configured entries (selecting one creates its `models[]` entry), and `late config list-models` prints the same list on demand.
- **Live Inference Stats:** For llama.cpp backends the request also asks for `timings_per_token` and `return_progress`, so the status bar can show prompt evaluation progress (`prompt 64% · 5.2k t/s`), the live generation speed and the time to first token (`42.3 t/s · ttft 0.8s`). Other backends still get the time to first token, plus an average speed once the call completes (from the token count the server reports). Once a call is final, the chip also reports measured prompt-cache reuse from `cache_n` / `prompt_n` (`reuse 99%`), and names the cost instead when the prompt came back nearly cold — `re-prefill 14s` for reuse under 5% with more than 1000 tokens re-evaluated (`internal/tui/perf.go`, `reuseParts`). A server that reports no timings adds nothing to the chip; it is never shown as `reuse 0%`. The chip is hidden on terminals narrower than 90 columns.
- **Empirical Logit Biasing:** Late implements model-dependent logit suppression inspired by EMNLP 2025 research showing 27%–51% reductions in redundant reasoning tokens without accuracy loss in the evaluated settings. It penalizes repetitive self-reflection tokens ("Wait...", "Hmm") at the sampling layer.
- **Model-Dependent Tuning:** Logit bias maps adapt based on detected model architecture and tokenizers.

---

## Stream Retry Policy

Late wraps each LLM stream call in two independent retry tiers, each with its own budget and counter:

- **Infrastructure tier:** Covers transport errors (connection refused/reset, timeouts, mid-body disconnects) and HTTP 408/429/5xx. Budgeted via `-max-stream-retries` / `LATE_MAX_STREAM_RETRIES` (default: 10; `0` or a negative value disables stream retrying). Precedence is CLI flag > environment variable > built-in default.
- **Mid-stream interruptions:** Mid-body transport failures arrive after the server has already accepted the request (HTTP 200) — HTTP/2 RST_STREAM / INTERNAL_ERROR (classic error text: `stream error: stream ID N; INTERNAL_ERROR; received from peer`), GOAWAY, connection resets, and truncated bodies — so the client wraps them in a typed `StreamInterruptedError`, which is retried from the infrastructure budget. The single exception is an SSE line exceeding the 1 MB scanner cap (`bufio.ErrTooLong`), which fails fast because retrying cannot shrink the line.
- **Bad-body tier:** Covers HTTP 400 only, with a dedicated small budget (3 attempts, `DefaultMaxBadBodyRetries`; not yet flag-configurable). Strict OpenAI-compatible gateways (e.g. z.ai/GLM) frequently fail transiently while reading the request body ("read body failed"), which a few quick retries resolve; genuinely malformed requests still terminate after this small bounded budget. A global disable (`-max-stream-retries 0` or negative) silences both tiers — including this one — so a globally disabled run never retries HTTP 400s either.
- **Backoff:** Exponential — 500 ms base doubling per attempt, capped at 30 s, with full jitter (uniform over `[0, cap]`). A server `Retry-After` header is honored as a backoff floor — the combined wait is never shorter than the server requested — capped at 5 minutes so a hostile or buggy server cannot hang an interactive session; the wait remains cancelable throughout.
- **Fail-fast errors:** Errors that retrying cannot help are never retried: TLS certificate/trust failures (untrusted authority, hostname mismatch, invalid or expired chains), non-TLS bytes on a TLS connection, unsupported URL schemes, HTTP-on-HTTPS, context cancellation, and permanent client errors (401/403/404). Unknown errors also fail fast, exactly like the pre-retry behavior.
- **Independent counters:** 400 retries never consume the infrastructure budget, and vice versa.
- **Retry status and recovery:** While an attempt is being retried, the status line reads `retry N/M after Xs backoff` — a statement of the backoff applied before the next attempt, rendered once and never updated, so it does not imply a live countdown. A dedicated `RecoveryEvent` announces recovery the moment a retried attempt succeeds — exactly once per retried turn — instead of waiting for the next turn's "thinking" status.

When retries are exhausted, two guarantees keep the session usable:

- **History sanitization:** Per request, histories interrupted mid-tool-run are repaired — dangling assistant `tool_calls` receive synthesized tool results. Only the outgoing request copy is repaired; the saved history is untouched.
- **Terminal 400 rollback:** If the API still rejects the request body after bad-body retries, the last user message is rolled back, with the rollback persisted in all cases — including when the rollback empties the history (the stale history file is removed from disk; the `.meta.json` sidecar is kept so `--continue` scoping still finds the session) — returning the session to its pre-submit state instead of leaving it blocked.

---

## Loop Detection

`executor.RunLoop` guards against a model repeating itself. After each turn that issues tool calls, it computes a signature: a SHA-256 over every call's tool name, canonicalized arguments (JSON re-marshaled, so key order and whitespace do not matter) and its result. Folding the result in means the same command with different output counts as progress.

A small window of the last `2 × N` signatures (`N` = `-loop-threshold` / `LATE_LOOP_THRESHOLD`, default 5) is checked for period-1 (`A,A,…`) or period-2 (`A,B,A,B,…`) repetition over the last `N` or `2N` turns. On the first detection a one-time `[Loop detected …]` user message is appended to the history; if the very next turn repeats again, `RunLoop` returns `ErrRepeatedToolCalls`, which surfaces as a normal error status in the TUI. Any deviation resets the detector. Only tool-call turns are tracked: repeated text or reasoning without tool calls is not detected. A threshold of `0` disables the feature.

---

## Persistence

- **Root Session History:** Orchestrator conversation history is persisted to disk under `<sessionsDir>/<sessionID>.json` alongside a `.meta.json` sidecar for state resumption. The sidecar records the project directory where the session was started (`working_dir`), which `--continue-project` uses to scope resume to the current project — the git repository root of the working directory, falling back to the working directory itself outside a repository — with a same-file identity check so symlinked paths still match.
- **Optional Subagent Histories:** Active subagent contexts are ephemeral in memory during execution. When enabled, subagent transcripts are persisted to `<sessionsDir>/<sessionID>/subagents/<childID>.json` for auditing and debugging.
- **Ephemeral Context vs. Disk Audit:** Workers do not leak their raw context into the orchestrator; debugging and post-mortem analysis rely on on-disk transcripts rather than an overloaded central KV cache.

---

## Design Tradeoffs

- **Higher Aggregate Inference:** Multi-agent decomposition consumes more total tokens than single-context execution due to separate system prompts, context loading, and handoffs.
- **Wall-Clock Overhead:** Multi-stage research, delegation, and verification can materially increase wall-clock time compared with direct execution. Late intentionally trades additional time and inference for stronger isolation and sustained decision quality on complex tasks.
- **Handoff Compression:** Summarizing worker execution carries a risk of omitting fine-grained details if a worker returns an incomplete report.
- **Target Workloads:** The architecture is specifically optimized for complex, multi-file, or long-horizon tasks. For trivial single-line changes, the orchestration overhead is unnecessary.
