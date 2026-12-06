# `AUDIT_PLAN.md` — Adversarial Audit Runbook: Experimental Context Compaction Pipeline (Go + Bubble Tea)

> **Document Purpose:** Self-contained execution plan and operational runbook for an automated, multi-phase adversarial code review of an experimental **context compaction pipeline** inside a **Go + Bubble Tea (`charmbracelet/bubbletea`) TUI agent**.  
> **Execution Model:** Orchestrator-driven subagent loop with strict context isolation, structured artifact handoffs, deterministic exit criteria, and zero-trust verification.

---

## 0. Adversarial Mandate & Zero-Trust Epistemic Rules

Every agent participating in this audit operates under the following non-negotiable rules:

1. **Zero Trust in Prose:** Treat all code comments, docstrings, commit messages, PR descriptions, TODOs, and design docs as *untrusted claims*—never as evidence. Verify every claim directly against AST/source code, call graphs, serialized payloads, and runtime test output.
2. **Assume Active Corruption:** Start from the hypothesis that the compaction subsystem:
   - Silently breaks LLM wire-protocol invariants (orphaning `tool_use` / `tool_result` pairs or corrupting role alternation).
   - Races against Bubble Tea's `Update(tea.Msg)` loop, active LLM streaming, or `View()` rendering.
   - Deadlocks, leaks goroutines, or wedges UI state on cancellation (`Ctrl+C` / `Esc` / `tea.Quit`).
   - Triggers infinite compaction loops (livelock) under pathological inputs or summarizer failures.
   - Corrupts on-disk session state on mid-compaction crash or rewind.
3. **Strict Falsifiability:** No theoretical or speculative findings are permitted in final output. Every reported bug MUST include:
   - Exact `file.go:line` and symbol citations.
   - A concrete state/concurrency interleaving trace.
   - Either a deterministic failing test/reproduction (Phase 3) or a step-by-step code proof paired with explicit **Falsification Criteria**.
4. **Coverage Transparency:** An unchecked invariant is an audit failure, not a pass. Every invariant must terminate in one of three explicit states: `VIOLATED` (linked to a Finding ID), `VERIFIED_SAFE` (logged in the Verified Safe Ledger with file:line + test proof), or `UNVERIFIED_GAP` (triggers Gatekeeper hold).

---

## 1. Subagent Orchestration & Context Isolation Topology

### 1.1 Workspace & Artifact Layout

The Orchestrator initializes an isolated audit run directory at `.audit/<run_id>/` (git-ignored or in scratch storage) and routes all inter-agent communication strictly through immutable artifacts:

```text
.audit/<run_id>/
├── 00_run_config.json            # Target commit SHA, branch/diff range, go version, budgets
├── 01_recon_manifest.json        # Phase 1 output: call graph, file slices, invariant map
├── 01_recon_report.md            # Human-readable dataflow diagram & attack surface map
├── 02_pass_a_protocol.json       # Phase 2A output: boundary & LLM protocol findings
├── 02_pass_b_livelock.json       # Phase 2B output: thrashing & summarizer failure findings
├── 02_pass_c_tea_races.json      # Phase 2C output: Bubble Tea async/race/UI findings
├── 02_pass_d_persistence.json    # Phase 2D output: disk/SQLite/rollback/logging findings
├── 03_stress_report.json         # Phase 3 output: fuzz/race/bench results & repros
├── 03_repro_tests/               # Generated *_adversarial_test.go + fuzz corpora
└── 04_final_gate_report.md       # Phase 4 output: triaged findings, Verified Safe Ledger, Go/No-Go
```

### 1.2 Subagent Roster, Tool Permissions & Context Budgets

| Role | Phase | Allowed Tools | Forbidden Tools | Context Budget (Hard Cap) | Parallelism |
| :--- | :---: | :--- | :--- | :--- | :--- |
| **Orchestrator** | All | Artifact read/write, subagent dispatch, `git rev-parse`, schema validator | Direct deep source reading (>200 lines), editing repo code | 16k tokens working state (artifact paths + summaries only) | Singleton |
| **Recon Subagent** | 1 | Read-only: `read_file`, `grep`/`rg`, `find`, `git diff --stat`, `go list`, `go doc`, AST/callgraph queries | File writes to repo, `go test`, network | Max 40k tokens input; read files in ≤400-line slices; emit manifest ≤12k tokens | Singleton |
| **Audit Subagents A, B, C, D** | 2 | Read-only: `read_file`, `grep`/`rg`, `go vet` (read-only analysis) | File writes to repo, running arbitrary binaries, editing tests | Max 32k tokens input per pass; strictly scoped to `file_slices` assigned by Recon | 4-way parallel (isolated contexts) |
| **Stress-Test / Repro Subagent** | 3 | Read/Write **only** in `*_adversarial_test.go` / scratch test packages; `go test -race`, `go test -fuzz`, `go test -bench`, `go vet` | Modifying production `.go` files, `git commit`, external network calls (use mock LLM servers only) | Max 48k tokens input; reads only candidate findings + target package APIs | Singleton (or sharded by test suite) |
| **Synthesis / Gatekeeper Subagent** | 4 | Read-only: all `.audit/<run_id>/*` artifacts + targeted `read_file` verification of cited `file.go:line` spans | Running new tests, modifying repo files | Max 48k tokens input; verifies cited lines directly (≤100 lines per citation check) | Singleton |

> **Context Hygiene Rule (Anti-Self-Compaction):** Never dump a full `git diff` or entire codebase into any subagent prompt. The Recon Subagent slices the codebase into bounded `(file, symbol, start_line, end_line)` spans per audit domain. Each Pass A–D subagent loads *only* its assigned slice plus shared type definitions (≤15 files / ≤2,500 LOC per pass).

### 1.3 Execution Topology

```mermaid
flowchart TD
    O["Orchestrator (Control Plane)"] --> P1["Phase 1: Recon Subagent (Read-Only)"]
    P1 -->|"01_recon_manifest.json"| G1{"Schema & Baseline Gate"}
    G1 -->|"Pass"| P2A["Pass A: Boundary & Protocol"]
    G1 -->|"Pass"| P2B["Pass B: Livelock & Failure"]
    G1 -->|"Pass"| P2C["Pass C: Bubble Tea & Races"]
    G1 -->|"Pass"| P2D["Pass D: Persistence & Rollback"]
    P2A & P2B & P2C & P2D -->|"02_pass_*.json"| P3["Phase 3: Stress-Test & Repro Subagent"]
    P3 -->|"03_stress_report.json + tests"| P4["Phase 4: Gatekeeper & Synthesis Subagent"]
    P4 -->|"04_final_gate_report.md"| END["Final Verdict: PASS / FAIL_BLOCKED"]
```

### 1.4 Structured Handoff Schemas

#### A. Phase 1 Output: `01_recon_manifest.json`
```json
{
  "run_id": "string",
  "commit_sha": "string",
  "go_version": "string",
  "bubbletea_version": "string",
  "baseline_build_ok": true,
  "packages": [
    {
      "import_path": "string",
      "dir": "string",
      "role": "compaction | tui_model | llm_client | session_store | tokenizer"
    }
  ],
  "dataflow_stages": [
    {
      "stage": "ingest | token_count | trigger | worker_cmd | model_replace | persist | api_serialize",
      "entry_symbols": ["pkg.FuncName"],
      "files": [{"path": "string", "lines": "L10-L120"}],
      "shared_mutable_types": ["*Message", "[]ContentBlock"]
    }
  ],
  "pass_slices": {
    "pass_a": [{"path": "string", "lines": "L1-L250", "reason": "string"}],
    "pass_b": [{"path": "string", "lines": "L1-L250", "reason": "string"}],
    "pass_c": [{"path": "string", "lines": "L1-L250", "reason": "string"}],
    "pass_d": [{"path": "string", "lines": "L1-L250", "reason": "string"}]
  },
  "invariants_discovered": [
    {
      "id": "INV-LLM-01",
      "status": "NEEDS_AUDIT | NOT_APPLICABLE",
      "enforcement_sites": ["file.go:L42"],
      "notes": "string"
    }
  ],
  "unresolved_recon_gaps": ["string"]
}
```

#### B. Phase 2 Output: `02_pass_<a|b|c|d>_*.json`
```json
{
  "pass_id": "pass_a | pass_b | pass_c | pass_d",
  "hypotheses_evaluated": [
    {
      "hypothesis_id": "H-A1",
      "verdict": "CONFIRMED_BUG | VERIFIED_SAFE | NEEDS_DYNAMIC_TEST | UNVERIFIED_GAP",
      "invariant_ids": ["INV-LLM-02"],
      "evidence_citations": [{"file": "string", "lines": "L10-L35", "symbol": "string"}],
      "summary": "string"
    }
  ],
  "candidate_findings": [
    {
      "temp_id": "PA-01",
      "proposed_severity": "S0 | S1 | S2 | S3",
      "invariant_violated": "INV-LLM-02",
      "location": {"file": "string", "lines": "L88-L114", "symbol": "string"},
      "interleaving_or_state_trace": ["Step 1: ...", "Step 2: ..."],
      "repro_spec_for_phase3": "Concrete input/sequence for Stress-Test Subagent",
      "smallest_safe_fix": "string",
      "falsification_criteria": "Exact code condition that would disprove this finding"
    }
  ]
}
```

#### C. Phase 3 Output: `03_stress_report.json`
```json
{
  "baseline_existing_tests": {"passed": true, "race_clean": true, "command": "string"},
  "reproduction_results": [
    {
      "candidate_temp_id": "PA-01",
      "status": "REPRODUCED | FALSIFIED | BLOCKED_BY_HARNESS",
      "test_file": "string",
      "test_name": "string",
      "command": "go test -race -run TestAdversarial_PA01 ./...",
      "seed_or_corpus_path": "string",
      "failure_excerpt": "string (<= 40 lines)",
      "falsification_proof": "If FALSIFIED, exact runtime/code reason"
    }
  ],
  "new_findings_from_fuzz_and_stress": [
    {
      "temp_id": "P3-01",
      "suite": "fuzz | race_stress | pathology | persistence_crash",
      "invariant_violated": "string",
      "command": "string",
      "failure_excerpt": "string",
      "location": {"file": "string", "lines": "string", "symbol": "string"}
    }
  ],
  "suite_metrics": {
    "fuzz_execs": 0,
    "fuzz_duration_sec": 0,
    "race_iterations": 100,
    "goroutine_leaks_detected": 0,
    "memory_retention_mb_after_gc": 0.0
  }
}
```

### 1.5 Anti-Looping, Falsifiability & Termination Rules

1. **Hard Iteration Caps:**
   - **Phase 1 (Recon):** Max **1** execution + **1** schema-repair retry. If baseline code does not compile (`go build ./...` fails), HALT immediately and emit `BLOCKED_BASELINE`.
   - **Phase 2 (Passes A–D):** Max **1** execution per pass + **1** retry *only* on invalid JSON schema or missing mandatory hypotheses. Max **25** tool calls per pass.
   - **Phase 3 (Stress-Test):** Max **2** fix-compile cycles per generated adversarial test file. If a candidate finding fails to reproduce after 2 distinct harness attempts, mark `FALSIFIED` (if code proof contradicts it) or `BLOCKED_BY_HARNESS` (if untestable without production refactoring—escalated to Gatekeeper). Hard wall-clock cap: **10 minutes** total test execution (`-fuzztime=60s`, `-timeout=5m`).
   - **Phase 4 (Gatekeeper):** Max **1** pass. Cannot spawn new audit passes; must record any uncovered area as `UNVERIFIED_GAP`.
2. **Falsifiability Enforcement Gate (Orchestrator Check):**
   - Before routing Phase 2 outputs to Phase 3, the Orchestrator programmatically rejects any `candidate_finding` missing: (a) a valid `file:lines` citation existing in the repo, (b) a non-empty `invariant_violated`, (c) a concrete `falsification_criteria`, or (d) a `repro_spec_for_phase3`.
3. **Zero-Infinite-Replan Rule:** The Orchestrator NEVER loops back from Phase 4 to Phase 1 automatically. A single audit run is strictly a DAG (`Phase 1 -> Phase 2 -> Phase 3 -> Phase 4 -> Terminate`). Re-auditing after fixes is a new `<run_id>`.

---

## 2. Phase 1: Codebase Recon & Invariant Extraction

### 2.1 Recon Subagent Execution Protocol

**Goal:** Build the exact ground-truth map of the compaction pipeline and slice the codebase cleanly for Phase 2 without interpreting or trusting author prose.

**Step-by-Step Recon Procedure:**
1. **Environment & Baseline Fingerprint:**
   - Run `git rev-parse HEAD`, `go version`, `go list -m all | grep -E 'bubbletea|bubbles|lipgloss|anthropic|openai|tiktoken|sqlite'` to record exact dependency versions.
   - Run `go list ./...` and `go build ./...` (read-only build check) to confirm baseline compilation.
2. **Entry-Point Discovery:**
   - Search across all `.go` files (excluding `vendor/`) for:
     - Compaction keywords: `compact`, `summarize`, `truncat`, `prune`, `budget`, `token`, `window`, `context_length`, `maxToken`.
     - Bubble Tea primitives: `tea.Model`, `Update(`, `tea.Cmd`, `tea.Batch`, `tea.Sequence`, `viewport.Model`, `tea.Quit`, `tea.KeyMsg`, `tea.WindowSizeMsg`.
     - Concurrency primitives: `go func`, `context.WithCancel`, `context.WithTimeout`, `sync.Mutex`, `atomic.`, `chan `.
     - Wire/tool schemas: `tool_use`, `tool_result`, `tool_calls`, `ToolCallID`, `Role`, `system`, `pinned`.
     - Persistence hooks: `sqlite`, `jsonl`, `os.WriteFile`, `os.Rename`, `fsync`, `Sync()`, `Save`, `Load`, `Undo`, `Rewind`, `Checkpoint`.
3. **End-to-End Dataflow Tracing (Mandatory 7-Stage Pipeline):**
   Trace and record exact symbols + line spans for every hop:
   ```text
   [1] Raw Msg Ingestion (User tea.KeyMsg / Assistant Stream Delta / Tool Result)
         │
         ▼
   [2] Token / Byte / Rune Accounting (Estimator, Cache, Overhead Calculation)
         │
         ▼
   [3] Compaction Trigger Evaluation (Threshold Check, Hysteresis, Mid-Stream vs Pre-Turn, Manual /compact)
         │
         ▼
   [4] Compaction Worker Execution (tea.Cmd Closure, Snapshot/Copy, Summarizer LLM Call or Deterministic Pruner, ctx Propagation)
         │
         ▼
   [5] Model State Replacement (Update() Handler for CompactionDoneMsg/ErrMsg, Epoch/Gen Check, Slice Splice, Viewport/Cursor/Spinner Reconciliation)
         │
         ▼
   [6] Persistence & Audit Write Path (Session Store Save/Checkpoint, Transcript Archive, Undo/Rewind Stack)
         │
         ▼
   [7] Next LLM API Payload Serialization (Provider Wire Structs, Role Mapping, Tool Block Assembly, System/Cache-Control Injection)
   ```
4. **Shared Mutable Reference Audit:**
   - Identify every pointer, slice, or map field on `tea.Model` (and nested session/history structs) that crosses into a `tea.Cmd` closure or background goroutine. Record these in `shared_mutable_types`.
5. **Pass Slice Assignment:**
   - Partition relevant files/line-ranges into `pass_slices.{pass_a, pass_b, pass_c, pass_d}` keeping each pass strictly under 2,500 LOC.

### 2.2 Non-Negotiable System Invariants Checklist

The Recon Subagent maps every invariant below to its concrete enforcement sites (or marks `enforcement_sites: []` as an immediate red flag for Phase 2).

#### Group A: LLM Protocol & Semantic Invariants (`INV-LLM-*`)
- **`INV-LLM-01` — Role Ordering & Alternation Validity:** After compaction, the message sequence satisfies the target provider's strict role grammar (e.g., valid initial non-system role, no illegal consecutive roles unless provider-permitted and properly merged, no empty/zero-content turns that cause HTTP 400).
- **`INV-LLM-02` — Atomic `tool_use` / `tool_result` Pairing (Bijection):** Compaction NEVER severs an `assistant` message containing one or more tool calls (`tool_use` / `tool_calls`) from its matching `tool_result` / `tool` message(s). Every `tool_use.ID` in the retained history has its exact matching `tool_result.ToolUseID`, and vice versa. For parallel multi-tool calls (`1 assistant -> N tool_results`), the entire group is atomic (all retained or all compacted together).
- **`INV-LLM-03` — System Prompt & Pinned Anchor Retention:** System/developer instructions, tool definitions, and explicitly pinned/anchored messages are NEVER dropped, reordered below conversation turns, or duplicated across repeated compactions.
- **`INV-LLM-04` — Valid UTF-8 & Structural Block Integrity:** Truncation or slicing NEVER splits multi-byte UTF-8 runes, surrogate pairs, JSON tool-call argument strings, or structured content blocks (e.g., Anthropic `thinking`/`redacted_thinking` signature blocks, image blocks). Serialized API payload is always valid UTF-8 and valid JSON.
- **`INV-LLM-05` — Post-Compaction Budget Compliance:** Total serialized context after compaction (including system prompt + tool schemas + message framing overhead + summary + kept tail) fits strictly within `ModelContextLimit - ReservedOutputTokens`, OR returns a structured hard error without entering an infinite retry loop.
- **`INV-LLM-06` — Non-Degenerate Progress & Summary Framing:** Compaction summary uses valid role/wrapper semantics (never spoofing tool execution or fabricating tool IDs) and strictly reduces token count (or triggers deterministic fallback truncation + circuit breaker).

#### Group B: Bubble Tea / Elm Loop Invariants (`INV-TEA-*`)
- **`INV-TEA-01` — Strict Elm State Ownership (No Async Model Mutation):** Async `tea.Cmd` functions and background goroutines NEVER read or mutate `tea.Model`'s live slices, maps, or mutable pointer fields directly. Inputs passed to `tea.Cmd` are deep-copied snapshots or immutable values.
- **`INV-TEA-02` — Generation / Epoch / CAS Ordering:** Every compaction job carries a monotonic `generation`/`epoch` ID (or content hash / message-ID span anchor). When `CompactionDoneMsg` arrives in `Update()`, if state has mutated incompatibly (new user prompt, tool result, session switch, undo, or reset), stale compaction results are safely discarded or rebased without losing newer messages or splicing at stale indices.
- **`INV-TEA-03` — Compaction Exclusivity & Non-Wedging State Machine:** At most one compaction worker runs per active session at a time (no thundering herd on rapid ticks/stream deltas). Every exit path (success, error, timeout, user cancel, stale-epoch discard) resets `isCompacting` / spinner / input lock state cleanly—UI can never permanently wedge in a "Compacting..." state.
- **`INV-TEA-04` — UI Viewport & Cursor Reconciliation:** When message count or rendered line height shrinks abruptly after compaction, `viewport.Model` (`YOffset`, `SetContent`), message selection cursor, scroll-lock flags, and rendered line caches are clamped/rebuilt safely—zero out-of-bounds panics or blank-screen scroll offsets under any terminal dimensions (`0x0` to `400x120`).
- **`INV-TEA-05` — Non-Blocking `Update()` and `View()`:** Expensive tokenization, summarization LLM I/O, and disk fsyncs NEVER execute synchronously inside `Update()` or `View()`, preserving responsive `Ctrl+C` / resize / render ticks.
- **`INV-TEA-06` — Terminal Stream Integrity:** Compaction logging/diagnostics NEVER write directly to `os.Stdout` or raw `os.Stderr` while Bubble Tea owns the terminal (preventing corrupted ANSI frames).

#### Group C: Go Concurrency & Memory Lifecycle Invariants (`INV-GO-*`)
- **`INV-GO-01` — Prompt `context.Context` Cancellation:** User interrupt (`Ctrl+C`, `Esc`, `tea.Quit`, session close) cancels the `context.Context` governing in-flight compaction HTTP requests and workers; canceled compaction terminates promptly and leaves conversation state atomically unchanged.
- **`INV-GO-02` — Bounded Goroutine Lifetimes & Zero Channel Leaks:** Every goroutine spawned by compaction or streaming exits deterministically on completion, error, or cancellation. No goroutine blocks indefinitely on an unbuffered channel send/receive when Bubble Tea exits or discards a stale job.
- **`INV-GO-03` — Slice Capacity Isolation & GC Reclamation:** Splicing/replacing message history NEVER mutates a shared backing array referenced by snapshots, undo stacks, or in-flight serializers (enforced via fresh allocations or full-slice expressions `s[:k:k]` / `slices.Clip`). Dropped pointer elements in truncated backing arrays are zeroed (`clear(...)`) or released to a fresh slice so multi-MB tool outputs are reclaimed by GC.
- **`INV-GO-04` — Race-Free Synchronization:** Any shared state outside `tea.Model` (session store, token cache, metrics) obeys strict lock ordering, holds no mutex across network/disk I/O, and passes `go test -race` cleanly.

#### Group D: Persistence, Rollback & Observability Invariants (`INV-PERSIST-*`)
- **`INV-PERSIST-01` — Crash-Atomic Persistence:** Persisting a compacted session to disk (SQLite transaction or temp-file + `Sync()` + atomic `os.Rename()`) is all-or-nothing. A crash or `SIGKILL` mid-write never produces half-compacted, truncated, or unparseable session files.
- **`INV-PERSIST-02` — Round-Trip Serialization Fidelity:** Saving and reloading a compacted session preserves exact message order, tool call IDs, pinned flags, compaction metadata, and token accounting invariants (`INV-LLM-01..04`).
- **`INV-PERSIST-03` — Rewind / Undo Consistency:** Undo/rewind/branching across a compaction boundary either restores the exact pre-compaction snapshot cleanly or explicitly disallows cross-compaction rewind with a clear error—never leaving dangling indices or orphaned tool pairs.
- **`INV-PERSIST-04` — Non-Destructive Auditability:** Compaction emits structured observability (trigger reason, pre/post token counts, dropped message range/IDs, latency, outcome) to a safe sink (file/ring-buffer/logger) and preserves or clearly demarcates dropped history according to retention policy without leaking credentials.

### 2.3 Phase 1 Exit Criteria
- `01_recon_manifest.json` validates against schema.
- All 7 dataflow stages are mapped to real `file:line` spans (or explicitly noted in `unresolved_recon_gaps`).
- All 20 `INV-*` IDs are accounted for.
- Each of `pass_slices.{pass_a, pass_b, pass_c, pass_d}` stays within its ≤2,500 LOC budget.

---

## 3. Phase 2: Adversarial Attack & Failure Matrix

The Orchestrator dispatches **four isolated subagents in parallel**. Each subagent receives **only**:
1. Its dedicated pass prompt below.
2. Its assigned `pass_slices` from `01_recon_manifest.json` + shared type definitions.
3. The relevant subset of `INV-*` definitions.

Subagents MUST evaluate **every** hypothesis ID in their pass and output `CONFIRMED_BUG`, `VERIFIED_SAFE`, `NEEDS_DYNAMIC_TEST`, or `UNVERIFIED_GAP` with exact code citations.

---

### Pass A — Compaction Boundary & Protocol Corruption
**Focus Invariants:** `INV-LLM-01`, `INV-LLM-02`, `INV-LLM-03`, `INV-LLM-04`, `INV-LLM-05`, `INV-GO-03`

| Hypothesis ID | Adversarial Failure Scenario | What to Hunt in Raw Go Code |
| :--- | :--- | :--- |
| **`H-A1`** | **Mid-Tool-Call Compaction** | Compaction triggers *after* `assistant(tool_use)` is appended to history but *before* the tool finishes executing and appends `tool_result`. Does compaction summarize/drop the `assistant(tool_use)` while the tool is still running, so when `tool_result` arrives it becomes an orphan? Or does it keep `assistant(tool_use)` at the end and inject a summary message between it and `tool_result`? |
| **`H-A2`** | **Parallel Multi-Tool Split at Cut Boundary** | An assistant message emits `K` parallel tool calls (`tool_use_1..K`), followed by either 1 user message containing `K` `tool_result` blocks (Anthropic) or `K` separate `role="tool"` messages (OpenAI). If the cut index `cutIdx` lands inside this group (e.g., keeping `tool_result_2..K` while dropping `assistant` + `tool_result_1`, or keeping `assistant` while dropping `tool_result_K`), the next LLM call fails with HTTP 400. Check boundary-adjustment loops for off-by-one errors (`<` vs `<=`, backward vs forward walk, infinite walk when entire history is one tool chain). |
| **`H-A3`** | **Oversized Single Tool Output (> Entire Budget)** | A single `tool_result` (e.g., 5MB stack trace or file dump) exceeds the *entire* post-compaction target budget. Does the boundary algorithm: (a) drop the `tool_result` while keeping its parent `tool_use` (violating `INV-LLM-02`), (b) drop the entire conversation leaving 0 messages (violating `INV-LLM-01`), (c) keep it un-truncated leaving history still over budget (`INV-LLM-05`), or (d) truncate raw bytes inside a JSON payload? |
| **`H-A4`** | **Empty & Degenerate Histories** | Inspect slice arithmetic on: `len(msgs) == 0`, `len(msgs) == 1` (system only or 1 giant user prompt), `keepLastN >= len(msgs)` (check for negative slice index `msgs[:len(msgs)-keepLastN]` panic!), all messages marked `pinned`, or `targetBudget <= 0`. |
| **`H-A5`** | **UTF-8 / Multi-Byte / Structured Block Slicing** | Search for byte-indexed string truncation (`s[:maxLen]`, `buf[:n]`) rather than rune-safe (`utf8.ValidString` / walking backward from `utf8.RuneStart`) truncation. Check whether truncating a `tool_use` JSON input or Anthropic `thinking` block invalidates JSON or breaks cryptographic `signature` fields. |
| **`H-A6`** | **Token Estimator Drift vs. Actual Wire Payload** | Compare the token estimator against what `api_serialize` actually sends. Hunt for: (a) naive `len(text)/4` failing on dense JSON, code, CJK (1 char ≈ 1–3 tokens), or base64 images; (b) omitting system prompt, tool definitions (`tools` JSON schema can easily be 5k–20k tokens!), message framing overhead, or thinking blocks from the count; (c) estimating on pre-serialized Go structs that omit fields added during wire marshaling. |
| **`H-A7`** | **Role Alternation & Summary Injection Bugs** | Check what role the generated compaction summary gets (`user`, `assistant`, `system`). If summary is `user` and the first retained tail message is also `user`, does the provider reject consecutive `user` messages? If summary is `assistant`, is it followed by another `assistant` or illegal as the first message? Does repeated compaction nest summaries cleanly or duplicate system/pinned headers? |
| **`H-A8`** | **Slice Backing-Array Aliasing on Splice** | Look for `append(msgs[:head], append([]Msg{summary}, msgs[tail:]...)...)` overwriting `msgs`'s original backing array in place—silently corrupting undo snapshots, in-flight serializers, or pinned slices! |

---

### Pass B — Infinite Compaction & Thrashing Loops
**Focus Invariants:** `INV-LLM-05`, `INV-LLM-06`, `INV-TEA-03`, `INV-GO-01`

| Hypothesis ID | Adversarial Failure Scenario | What to Hunt in Raw Go Code |
| :--- | :--- | :--- |
| **`H-B1`** | **Post-Compaction Overshoot Livelock** | Suppose `triggerThreshold = 80k`, `system + tools + pinned = 50k`, `keptTail = 25k`, `summary = 6k` -> post-compaction size is `81k >= 80k`. Does the loop immediately re-trigger compaction on the same turn or next tick forever? Verify strict hysteresis (e.g., `targetBudget << triggerThreshold`) AND a hard per-turn compaction cap (`maxCompactionsPerTurn`). |
| **`H-B2`** | **Summarizer Context-Overflow Death Spiral** | Compaction is triggered because history is *already* 250k tokens (exceeding the 200k model window). The compaction worker sends all 250k tokens to the *same* LLM to summarize -> summarizer returns HTTP 400 `context_length_exceeded` -> error handler retries compaction or triggers reactive compaction again -> infinite loop or permanent session bricking! Check whether summarizer inputs are pre-chunked/pre-truncated before calling the LLM. |
| **`H-B3`** | **Oversized / Empty / Malformed Summarizer Output** | What if the summarizer LLM ignores instructions and returns: (a) a summary *larger* than the compacted span (negative token reduction -> thrashing), (b) an empty/whitespace-only string, (c) a refusal ("I cannot summarize..."), or (d) truncated/corrupt output due to `max_tokens` hit? Verify output size capping, non-empty validation, and deterministic fallback pruning. |
| **`H-B4`** | **Summarizer Transient Failure / Timeout Wedge** | Summarizer HTTP call returns 429/500/503, EOF, or times out. Does `Update()` retry infinitely without backoff/cap? Does failure leave `m.compacting = true` permanently wedging the TUI? Or worse, does it silently drop the old messages *before* confirming the summary succeeded? |
| **`H-B5`** | **Estimator-vs-API Reactive Retry Loop** | Provider API returns `400 context_length_exceeded` -> client catches error and invokes compaction -> compaction runs local heuristic estimator which estimates 160k < 180k threshold -> compaction returns no-op ("nothing to compact") -> client retries exact same API request -> infinite loop! |
| **`H-B6`** | **Unbounded Pinned/Tool-Overhead Starvation** | User or system pins enough messages (or registers enough MCP tools) that irreducible context exceeds `triggerThreshold`. Does compaction recognize non-compactable floor and surface a clear, non-looping error, or spin forever trying to compact 0 compactable messages? |

---

### Pass C — Bubble Tea Async Race Conditions & Stale State
**Focus Invariants:** `INV-TEA-01`, `INV-TEA-02`, `INV-TEA-03`, `INV-TEA-04`, `INV-TEA-05`, `INV-TEA-06`, `INV-GO-01`, `INV-GO-02`, `INV-GO-03`, `INV-GO-04`

| Hypothesis ID | Adversarial Failure Scenario | What to Hunt in Raw Go Code |
| :--- | :--- | :--- |
| **`H-C1`** | **Async `tea.Cmd` Closure Capturing Live `tea.Model` Mutable State** | Bubble Tea copies the `Model` struct value when returning a `tea.Cmd`, **but slice headers, maps, and pointers inside `Model` are shallow-copied!** Inspect every `tea.Cmd` closure for reads/writes to `m.messages`, `m.session`, `*Message`, `ContentBlocks`, or `m.viewport`. Any concurrent `append` or field write in `Update()` while the `Cmd` reads/iterates is a Go data race (`INV-TEA-01`). |
| **`H-C2`** | **Missing or Broken Generation / Epoch Guard (Stale Overwrite)** | User submits a new message, cancels a stream, or switches sessions *while* an async compaction `tea.Cmd` is in flight. When `CompactionDoneMsg` arrives later, does `Update()` blindly execute `m.messages = msg.CompactedMessages`—silently **erasing** the user's new prompt and any tool outputs produced while compaction ran? |
| **`H-C3`** | **Stale Index Splice Panic or Duplication** | Compaction computes `(startIdx, endIdx, summary)` against snapshot `T0`. Meanwhile, history is modified (cleared, rewound, or auto-truncated) at `T1`. At `T2`, `Update()` splices `m.messages[startIdx:endIdx]` -> panics with `slice bounds out of range` or corrupts unrelated turns. |
| **`H-C4`** | **Out-of-Order Streaming & Tool `tea.Msg` Interleaving** | Trace all permutations of `{StreamDeltaMsg, StreamDoneMsg, ToolResultMsg, CompactionStartedMsg, CompactionDoneMsg, CompactionErrMsg}`. Specifically: what if `StreamDeltaMsg` appends tokens to `m.messages[len(m.messages)-1]` (expecting the streaming assistant message), while `CompactionDoneMsg` just replaced `m.messages` so the last message is now the summary or a different turn? |
| **`H-C5`** | **Thundering Herd / Concurrent Double-Compaction** | Rapid `StreamDeltaMsg` or `tickMsg` arrivals each check `tokens > threshold` before a `compacting` boolean is set synchronously in `Update()`. Two compaction `tea.Cmd` goroutines launch concurrently and race to replace state. |
| **`H-C6`** | **Viewport, Cursor & Layout Panics on History Shrink** | History drops from 400 messages (2,000 rendered lines, `viewport.YOffset = 1950`, `selectedMsgIdx = 398`) to 4 messages (20 lines). Check: (a) does `selectedMsgIdx` panic on next keystroke/render, (b) does `viewport.YOffset` remain stuck at 1950 rendering a blank screen, (c) does `tea.WindowSizeMsg{Width: 0, Height: 0}` during compaction cause divide-by-zero or negative width panic in Lip Gloss / viewport? |
| **`H-C7`** | **Cancellation (`Ctrl+C`/`Esc`/`tea.Quit`) Deadlock & Goroutine Leak** | Trace what happens when the user presses `Esc` or `Ctrl+C` mid-compaction. Is a `context.CancelFunc` stored on `Model` and invoked? Is the compaction HTTP client wired to that `ctx`? Are any unbuffered result channels blocked forever if the consumer exits (`INV-GO-02`)? |
| **`H-C8`** | **Synchronous Blocking in `Update()` / `View()` or Stdout Pollution** | Check if token counting over 10MB history, summarizer I/O, or disk writes run directly inside `Update()`/`View()` (freezing TUI). Check for `fmt.Print*` / `log.Print*` writing to stdout/stderr during compaction (`INV-TEA-06`). |

---

### Pass D — Persistence, Rollback & Crash Consistency
**Focus Invariants:** `INV-PERSIST-01`, `INV-PERSIST-02`, `INV-PERSIST-03`, `INV-PERSIST-04`, `INV-GO-03`

| Hypothesis ID | Adversarial Failure Scenario | What to Hunt in Raw Go Code |
| :--- | :--- | :--- |
| **`H-D1`** | **Non-Atomic Disk/SQLite Write Mid-Compaction** | Inspect session persistence after compaction. For JSON/JSONL files: does it use `os.WriteFile` directly (truncating existing file before write completes -> total session loss on crash/OOM/SIGKILL) instead of write-temp + `f.Sync()` + atomic `os.Rename()` + dir sync? For SQLite: are deleting old rows and inserting summary row wrapped in a single `BEGIN IMMEDIATE ... COMMIT` transaction with foreign keys/WAL integrity? |
| **`H-D2`** | **In-Memory vs. Disk Divergence on Save Failure** | Compaction updates `m.messages` in memory, then async save fails (disk full, SQLite `SQLITE_BUSY` lock contention, permissions). Does in-memory state diverge permanently from disk so subsequent appends corrupt the on-disk session log? |
| **`H-D3`** | **Reload Deserialization Corruption** | After persisting a compacted session, trace `Load()` / `Resume()`. Are compaction summary markers, `tool_use`/`tool_result` IDs, pinned flags, token counts, and `epoch` counters faithfully reconstructed? Does reload accidentally re-trigger immediate compaction? |
| **`H-D4`** | **Undo / Rewind / Checkpoint Breakage Across Compaction** | If the agent supports `/undo`, `/rewind`, `/branch`, or checkpoint restore: check whether undo stores raw integer indices into `m.messages` (invalidated by compaction!), retains aliased slice references mutated during compaction, or restores a pre-compaction state without updating persisted storage / epoch ID. |
| **`H-D5`** | **Memory Leak via Dropped Message Retention** | After compacting away a 50MB tool output, check whether the dropped `*Message` / `[]byte` remains reachable via: (a) un-zeroed slice tail capacity (`msgs = msgs[k:]` without copying or `clear()`), (b) unbounded in-memory undo/archive slice, or (c) token-count cache keyed by full message string without eviction. |
| **`H-D6`** | **Audit Trail, Observability & Secret Leakage** | Verify whether compacted/dropped context is either archived cleanly or explicitly logged (pre/post tokens, dropped count, trigger, latency, error). Check that compaction debug logs do not dump raw API keys/env secrets or write to stdout while Bubble Tea is active. |

---

## 4. Phase 3: Automated Stress-Testing & Adversarial Harness Specification

The **Stress-Test / Repro Subagent** operates in an isolated workspace with permission to add `*_adversarial_test.go` files (never modifying production code) and run `go test`.

### 4.1 Execution Order
1. **Baseline Run:** Execute existing test suite with race detector:
   ```bash
   go test -race -count=1 ./...
   ```
   Record baseline pass/fail in `03_stress_report.json`.
2. **Targeted Reproduction of Phase 2 Candidates:** For every `candidate_finding` from Passes A–D, write a minimal, deterministic Go test `TestAdversarial_<TempID>` that directly triggers the claimed invariant violation. Mark `REPRODUCED` (with exact command + failure output) or `FALSIFIED` (with proof).
3. **Mandatory Adversarial Suites (Run Regardless of Phase 2 Findings):** Implement and execute Suites 1–4 below against the repository's actual compaction, TUI `tea.Model`, and persistence types.

### 4.2 Suite 1: Property-Based State Machine Fuzzer (`testing.F`)

Create `<compaction_pkg>/compaction_fuzz_adversarial_test.go`. Use the fuzz byte stream as an opcode tape driving random conversation mutations and compaction triggers, asserting the **Universal Protocol Oracle** after *every* operation.

```go
// Skeleton for Stress-Test Subagent — adapt imports & types to target repo.
package compaction_test

import (
	"encoding/json"
	"testing"
	"unicode/utf8"
)

func FuzzCompactionProtocolInvariants(f *testing.F) {
	// Seed corpus targeting known boundary traps:
	// 1. Parallel tool call split, 2. Oversized tool result, 3. Degenerate 1-msg, 4. Invalid UTF-8
	f.Add([]byte{1, 2, 3, 4, 5, 0, 2, 5, 5})
	f.Add([]byte{1, 2, 2, 2, 5, 3, 3, 3, 5})
	f.Add([]byte{5, 5, 5})
	f.Add([]byte{1, 6, 5, 4, 5})

	f.Fuzz(func(t *testing.T, tape []byte) {
		ctx := newTestCompactorHarness(t) // deterministic mock summarizer + real compactor & serializer
		for i := 0; i < len(tape); i++ {
			op := tape[i] % 8
			arg := byte(0)
			if i+1 < len(tape) {
				arg = tape[i+1]
			}
			switch op {
			case 0: // Append User message (ASCII + CJK + Emoji)
				ctx.AppendUser(synthString(arg))
			case 1: // Append Assistant text
				ctx.AppendAssistant(synthString(arg))
			case 2: // Append Assistant with K parallel tool_use calls (K = 1..5)
				ctx.AppendParallelToolUse(int(arg%5) + 1)
			case 3: // Append matching tool_result(s) (possibly oversized or malformed UTF-8)
				ctx.AppendPendingToolResults(arg)
			case 4: // Pin / unpin a message
				ctx.TogglePin(int(arg))
			case 5: // Trigger compaction with arbitrary budget (including 0, tiny, normal)
				preSnapshot := ctx.DeepCloneHistory()
				budget := decodeAdversarialBudget(arg) // covers 0, 1, 64, 512, 4096, 32768
				err := ctx.RunCompaction(budget)
				assertNoSliceAliasing(t, preSnapshot, ctx.History())
				assertAllProtocolInvariants(t, ctx.History(), ctx.SerializeAPIPayload(), err)
			case 6: // Trigger compaction MID-TOOL-CALL (pending tool_use without tool_result)
				err := ctx.RunCompaction(decodeAdversarialBudget(arg))
				assertAllProtocolInvariants(t, ctx.History(), ctx.SerializeAPIPayload(), err)
			case 7: // Flaky/oversized summarizer mode toggle
				ctx.ToggleAdversarialSummarizer(arg)
			}
		}
	})
}

// Universal Oracle — MUST hold after EVERY compaction attempt.
func assertAllProtocolInvariants(t *testing.T, msgs []Message, payload []byte, compactErr error) {
	t.Helper()
	// INV-LLM-04: Valid UTF-8 & valid JSON wire payload
	if !utf8.Valid(payload) {
		t.Fatalf("INV-LLM-04 violated: serialized payload contains invalid UTF-8")
	}
	var raw any
	if err := json.Unmarshal(payload, &raw); err != nil {
		t.Fatalf("INV-LLM-04 violated: serialized payload is invalid JSON: %v", err)
	}
	// INV-LLM-03: System prompt & pinned anchors preserved
	assertSystemAndPinnedIntact(t, msgs)
	// INV-LLM-01: Valid role ordering & no empty illegal turns
	assertRoleGrammarValid(t, msgs)
	// INV-LLM-02: Strict 1:1 tool_use <-> tool_result bijection (including parallel calls)
	assertToolUseResultBijection(t, msgs)
}
```

**Execution Command:**
```bash
go test -fuzz=FuzzCompactionProtocolInvariants -fuzztime=60s -parallel=4 ./<compaction_pkg>
```

### 4.3 Suite 2: Bubble Tea Async Concurrency & Race Stress Tests (`-race -count=100`)

Create `<tui_pkg>/tui_compaction_race_adversarial_test.go`. Drive the real `tea.Model.Update(msg)` + `Model.View()` loop concurrently with real returned `tea.Cmd` closures using synchronized barrier gates to force worst-case interleavings.

**Mandatory Race & Interleaving Scenarios:**
1. **`TestAdversarial_Race_StaleCompactionAfterUserInput` (`INV-TEA-02`, `INV-TEA-01`):**
   - Start compaction via `Update()`, capture returned `tea.Cmd`, launch it in a goroutine paused on a barrier inside the mock summarizer.
   - While paused, pump 3 new user messages + 1 streaming response + 1 tool call through `Update()`.
   - Release the compaction barrier, feed the resulting `tea.Msg` back into `Update()`.
   - **Assert:** Zero `-race` detections; all 3 new user messages and tool call remain intact; `m.isCompacting == false`; `View()` renders without panic.
2. **`TestAdversarial_Race_MidStreamCompactionAndResizeStorm` (`INV-TEA-01`, `INV-TEA-04`, `INV-TEA-05`):**
   - Concurrently fire 50 `StreamDeltaMsg`, 20 `tea.WindowSizeMsg` (including `{0, 0}`, `{1, 1}`, `{200, 60}`), 20 scroll `tea.KeyMsg` (`pgup`, `pgdown`, `up`, `down`), and compaction start/complete messages.
   - Call `m.View()` after every `Update()` and verify no panic, no out-of-bounds viewport/cursor offset, and `Update()` latency stays `< 25ms` per message (proving `INV-TEA-05`).
3. **`TestAdversarial_Race_CancelStormAndGoroutineLeak` (`INV-GO-01`, `INV-GO-02`, `INV-TEA-03`):**
   - Record baseline `runtime.NumGoroutine()` (or use `go.uber.org/goleak` if present in `go.mod`).
   - Spawn compaction with a blocking mock summarizer that respects `ctx.Done()`.
   - Immediately deliver `Ctrl+C` / `Esc` / `tea.Quit`.
   - **Assert:** Mock summarizer observes `ctx.Done()` within 200ms; model state is rolled back cleanly; `isCompacting` resets to `false`; goroutine count returns to baseline within 500ms.
4. **`TestAdversarial_Race_ThunderingHerdDoubleTrigger` (`INV-TEA-03`):**
   - Deliver 20 rapid messages exceeding token threshold before any compaction finishes.
   - **Assert:** Mock summarizer invocation counter `atomic.Int32 == 1` (never >1 concurrent compaction per session).

**Execution Command:**
```bash
go test -race -count=100 -timeout=5m -run TestAdversarial_Race ./<tui_pkg>
```

### 4.4 Suite 3: Pathological Input, Livelock & Memory Reclamation Tests

Create `<compaction_pkg>/compaction_pathology_adversarial_test.go`:

| Test Case | Input / Fault Profile | Hard Pass Assertion |
| :--- | :--- | :--- |
| **`TestPathology_10MBToolOutput`** | Single `tool_result` of 10MB (tested in 3 variants: ASCII logs, CJK UTF-8, dense nested JSON) with 32k token budget | Completes `< 2s`; valid UTF-8 & JSON; tool pair intact; post-compaction size within budget or clean error; no OOM. |
| **`TestPathology_500RapidMicroTurns`** | 500 alternating 1-token user/assistant turns + 50 tool pairs | Completes `< 3s` (catches O(N²) re-tokenization); strictly bounded compaction count (no thrashing). |
| **`TestPathology_ZeroAndImpossibleBudget`** | `budget = 0`, `budget = -100`, and `tokens(system + pinned) > budget` | Returns structured error or bounded fallback in ≤1 attempt; zero panics; zero infinite loop (guarded by `context.WithTimeout(ctx, 2*time.Second)`). |
| **`TestPathology_AdversarialSummarizerMatrix`** | Subtests for: (a) summary = 2x input size, (b) empty string `""`, (c) HTTP 429/500, (d) HTTP 400 `context_length_exceeded`, (e) hang until `ctx.Done()` | Every subtest terminates cleanly within bounded retries (`<= 3`), preserves valid protocol state, never leaves UI/state wedged, never silently wipes history. |
| **`TestPathology_GCReclamationOfDroppedPayload`** | Compact a 50MB tool output, nil external refs, call `runtime.GC()` twice, inspect `runtime.ReadMemStats` (`HeapAlloc`) | Retained heap drops by ≥40MB (proves no slice backing-array or cache pin leak per `INV-GO-03` / `H-D5`). |
| **`TestPathology_PersistenceCrashAndReload`** | Inject write failure mid-save + simulate truncated JSONL/corrupt tail + save-then-reload compacted session | Atomic write leaves prior valid session intact on fault; reloaded session passes `assertAllProtocolInvariants` and matches pre-save epoch/metadata (`INV-PERSIST-01..02`). |

**Execution Commands:**
```bash
go test -race -v -timeout=3m -run TestPathology ./<compaction_pkg>
go test -bench=BenchmarkCompactionPathology -benchmem -benchtime=5x ./<compaction_pkg>
```

---

## 5. Phase 4: Evidence-Backed Triage & Gatekeeper Rubric

The **Synthesis / Gatekeeper Subagent** ingests all Phase 1–3 artifacts, independently spot-checks cited `file.go:line` spans, deduplicates overlapping findings, discards any falsified or uncited claims, and emits `04_final_gate_report.md`.

### 5.1 Severity Classification Tiers

| Tier | Name | Criteria | Release Gate Impact |
| :---: | :--- | :--- | :--- |
| **`S0`** | **Blocker** | Silent message loss; orphaned `tool_use`/`tool_result` causing HTTP 400 bricking; invalid UTF-8/JSON wire corruption; unbounded compaction livelock; runtime panic (OOB slice/viewport); deadlock on `Ctrl+C`; on-disk session corruption on crash. | **HARD BLOCK (`FAIL_BLOCKED`)** — Must fix & re-verify before merge/release. |
| **`S1`** | **Critical** | `go test -race` data race; goroutine/channel leak on cancel; stale compaction overwriting newer state; permanently wedged `isCompacting` UI state; major token estimator drift causing repeated API overflows; non-atomic persistence failure divergence. | **HARD BLOCK (`FAIL_BLOCKED`)** — Blocks release unless fixed. |
| **`S2`** | **Major** | Viewport scroll/cursor desync (non-panicking); missing hysteresis causing frequent unnecessary compactions; slow `Update()` blocking >50ms on large history; rewind/undo edge-case mismatch; GC retention of dropped multi-MB tool outputs. | **CONDITIONAL** — Requires fix or tracked waiver before GA. |
| **`S3`** | **Minor** | Missing compaction telemetry/audit log fields; noisy non-fatal diagnostics; missing defensive assertions where invariant currently holds by accident of callers. | **ADVISORY** — Track in backlog; does not block. |

### 5.2 Mandatory Finding Template

Every finding included in `04_final_gate_report.md` MUST contain all 6 fields below. The Gatekeeper MUST reject any finding missing a required field.

```markdown
### [FINDING-001] <Concise Imperative Title>

1. **Severity & Invariant Violated:** `S0` | `INV-LLM-02` (Atomic tool_use/tool_result pairing)
2. **Exact Location:** `internal/agent/compact.go:L142-L168` (`(*Compactor).selectCutIndex`)
3. **Concurrency / State Interleaving Trace:**
   1. `T0 [UpdateLoop]`: Assistant emits parallel calls `[tool_use_A, tool_use_B]`; `m.messages` has len 12.
   2. `T1 [UpdateLoop]`: `tool_result_A` arrives (`m.messages[12]`); token estimator crosses threshold `80,000`.
   3. `T2 [CompactionCmd]`: `selectCutIndex` picks `cut = 12` to keep last 1 message (`tool_result_A`), dropping `m.messages[11]` (`assistant[tool_use_A, tool_use_B]`).
   4. `T3 [UpdateLoop]`: `CompactionDoneMsg` replaces `m.messages[:12]` with summary. Next API request sends orphan `tool_result_A` -> Provider returns HTTP `400 invalid_request_error: unexpected tool_use_id`.
4. **Deterministic Reproduction:**
   - **Command:** `go test -race -v -run TestAdversarial_PA01 ./internal/agent`
   - **Seed / File:** `internal/agent/compaction_adversarial_test.go:L45`
   - **Observed Failure:**
     ```text
     FAIL: TestAdversarial_PA01 (0.01s)
         compaction_adversarial_test.go:72: INV-LLM-02 violated: orphan tool_result id="call_A" without preceding tool_use
     ```
5. **Smallest Safe Fix:**
   - In `selectCutIndex`, treat any `assistant(tool_use)` plus all contiguous following `tool_result` messages (and any in-flight pending tool call) as an indivisible atomic group; advance/retreat `cut` strictly to group boundaries, and defer auto-compaction while `len(pendingToolCalls) > 0`. Add `TestAdversarial_PA01` as a permanent regression test.
6. **Falsification Criteria:**
   - This finding would be disproved if `selectCutIndex` walks backward across all matching `tool_use` blocks before finalizing `cut`, AND `shouldTriggerCompaction` returns `false` whenever `hasUnresolvedToolCalls(msgs)` is true. (Verified absent at `compact.go:L142-L168` and `trigger.go:L51-L64`.)
```

### 5.3 Mandatory Verified Safe Ledger

Every invariant (`INV-LLM-01` through `INV-PERSIST-04`) and Pass A–D hypothesis that was **not** violated MUST appear in the Verified Safe Ledger so coverage gaps are immediately auditable:

```markdown
## Verified Safe Ledger

| Invariant / Hypothesis | Status | Enforcement Citation (`file:line`, symbol) | Verification Method | Residual Assumptions / Conditions |
| :--- | :---: | :--- | :--- | :--- |
| `INV-TEA-01` / `H-C1` | `VERIFIED_SAFE` | `internal/tui/model.go:L210-L228` (`cloneMessagesForCmd`) | Static review + `go test -race -count=100` (`TestAdversarial_Race_*`) | Assumes `ContentBlock.Metadata` map stays deep-copied if new fields are added. |
| `INV-GO-02` / `H-C7` | `VERIFIED_SAFE` | `internal/agent/worker.go:L88-L105` (`runCompaction`) | Static review + `TestAdversarial_Race_CancelStormAndGoroutineLeak` (0 leaks) | Tested with mock HTTP transport; real transport relies on stdlib `http.Request.WithContext`. |
| `INV-PERSIST-03` / `H-D4` | `UNVERIFIED_GAP` | N/A (rewind feature flag disabled in target branch) | Not executed | Re-audit required before enabling `/rewind`. |
```

### 5.4 Final Gatekeeper Verdict Rules

The Gatekeeper computes the final verdict deterministically from the triaged ledger:

| Gate Verdict | Deterministic Condition |
| :--- | :--- |
| **`FAIL_BLOCKED`** | `count(S0) > 0` **OR** `count(S1) > 0` **OR** baseline `go test -race ./...` fails. |
| **`INCOMPLETE_COVERAGE`** | `count(S0) == 0 && count(S1) == 0`, **BUT** any `INV-LLM-*`, `INV-TEA-*`, or `INV-GO-*` remains `UNVERIFIED_GAP`, OR Phase 3 fuzz/race suites failed to execute. |
| **`CONDITIONAL_PASS`** | `count(S0) == 0 && count(S1) == 0`, zero critical `UNVERIFIED_GAP`s, `count(S2) > 0` (must list explicit mitigation/waiver items). |
| **`PASS`** | `count(S0) == 0 && count(S1) == 0 && count(S2) == 0`, 100% of applicable `INV-*` entries in `VERIFIED_SAFE` with both static citations and passing Phase 3 dynamic verification. |

---

## 6. Copy-Pasteable Orchestrator Prompt Contracts

Use these exact prompt wrappers when spawning subagents so context boundaries and schemas are strictly enforced.

### 6.1 Recon Subagent Prompt (Phase 1)
> You are the **Recon Subagent** (read-only). Execute Section 2 of `AUDIT_PLAN.md` on the current repository. Do NOT trust comments, commit messages, or docs—read raw Go source and run only read-only inspection commands (`git rev-parse`, `go version`, `go list`, `go build ./...`, `rg`). Map all 7 dataflow stages of the context compaction pipeline, locate enforcement sites (or absences) for all 20 `INV-*` invariants, identify all `shared_mutable_types` crossing into `tea.Cmd`, and partition files into bounded `pass_slices` (≤2,500 LOC per pass). Write strictly valid JSON to `.audit/<run_id>/01_recon_manifest.json` matching Schema 1.4A and a concise dataflow map to `01_recon_report.md`. Stop immediately if `go build ./...` fails.

### 6.2 Domain Audit Subagent Prompt (Phase 2 — Instantiate for Pass A, B, C, D)
> You are **Audit Subagent [Pass X]** (read-only). Your scope is strictly limited to `.audit/<run_id>/01_recon_manifest.json` (`pass_slices.pass_x` + `shared_mutable_types`) and Section 3 [Pass X] of `AUDIT_PLAN.md`. Do NOT read files outside your assigned slice unless tracing a direct callee symbol (max 5 hops, max 25 tool calls). Adopt an adversarial stance: attempt to break every hypothesis `H-X1..H-Xn`. Every `CONFIRMED_BUG` MUST include exact `file:line`, symbol, step-by-step state/concurrency trace, concrete Phase 3 `repro_spec`, smallest safe fix, and falsification criteria. Never report speculative issues without code citations. Write strictly valid JSON to `.audit/<run_id>/02_pass_x_*.json` matching Schema 1.4B.

### 6.3 Stress-Test / Reproduction Subagent Prompt (Phase 3)
> You are the **Stress-Test & Reproduction Subagent**. Read `01_recon_manifest.json` and all `02_pass_*.json` files. Do NOT edit production `.go` files—only create `*_adversarial_test.go` files and fuzz corpora. Execute Section 4 of `AUDIT_PLAN.md`: (1) run baseline `go test -race ./...`; (2) write targeted `TestAdversarial_<TempID>` repros for every Phase 2 candidate finding (marking each `REPRODUCED` or `FALSIFIED`); (3) implement and run Suite 1 (`FuzzCompactionProtocolInvariants`, `-fuzztime=60s`), Suite 2 (`TestAdversarial_Race_*`, `-race -count=100`), and Suite 3 (`TestPathology_*` + GC reclamation + persistence crash fault injection). Enforce max 2 compile-fix retries per test file and 10-minute total wall-clock cap. Write strictly valid JSON to `.audit/<run_id>/03_stress_report.json` matching Schema 1.4C.

### 6.4 Synthesis / Gatekeeper Subagent Prompt (Phase 4)
> You are the **Synthesis & Gatekeeper Subagent** (read-only). Ingest all artifacts in `.audit/<run_id>/`. Independently verify every cited `file.go:line` span in the repo before accepting any finding. Deduplicate findings across Phase 2 and Phase 3, reject any claim lacking code citations or falsified by Phase 3, assign `S0..S3` severities per Section 5.1, format every accepted issue using the 6-part Mandatory Finding Template (Section 5.2), populate the complete Verified Safe Ledger covering all 20 `INV-*` invariants (Section 5.3), and issue the deterministic final gate verdict (`PASS` / `CONDITIONAL_PASS` / `INCOMPLETE_COVERAGE` / `FAIL_BLOCKED`) per Section 5.4. Write the final report to `.audit/<run_id>/04_final_gate_report.md`.
