<h1 align="center">Late</h1>

<p align="center">
  <b>The AI agent that always stays sharp.</b><br><br>
  <b>64k context window. 200k+ tokens of work.</b><br>
  Late isolates execution steps to keep your model's context clean during long workflows.<br>
  Drop it into any project. Works with any cloud provider or local model.<br>
</p>

<p align="center">
  <a href="https://github.com/mlhher/late-cli/releases"><img src="https://img.shields.io/github/v/release/mlhher/late-cli?style=flat&color=3fb950" alt="Release"></a>
  <a href="https://github.com/mlhher/homebrew-late"><img src="https://img.shields.io/badge/Homebrew-tap-blue.svg?style=flat" alt="Homebrew"></a>
  <a href="https://github.com/mlhher/late-cli/"><img alt="GitHub Repo stars" src="https://img.shields.io/github/stars/mlhher/late-cli?style=flat&color=8a5cf5"></a>
  <a href="https://deepwiki.com/mlhher/late-cli"><img src="https://img.shields.io/badge/DeepWiki-docs-blue.svg?style=flat" alt="DeepWiki"></a>
</p>

> [Outperforming Claude Code and Codex for Local LLM Workflows](https://agentnativedev.medium.com/outperforming-claude-code-and-codex-for-local-llm-workflows-5de0e2b1add5) — Agent Native
>
> *"You solved local AI coding for me."* — Reddit
>
> *"Late-CLI is mindblowing... it's a true hidden gem."* — GitHub Discussions
>
> *"The same model feels smarter with Late."* — Reddit
>
> **Built with Late:** Late is primarily developed inside Late itself.

<div align="center">
  <br/>
  <img src="assets/late-subagent-handoff.png" alt="Late Orchestrator planning a multi-phase implementation and spawning the first subagent">
  <br/>
    <i>Late autonomously planning, delegating, and resolving a complex multi-step merge conflict.</i>
  <br/><br/>
</div>

## 10-Second Quickstart

A single, statically compiled binary. Zero dependencies. No Python venvs, no Node.js.

```bash
# Linux / macOS (Homebrew)
brew tap mlhher/late && brew install late
```

```bash
# Universal Fallback (Linux / macOS / Windows WSL)
curl -sfL https://raw.githubusercontent.com/mlhher/late-cli/main/install.sh | bash
```

```bash
# Launch interactively in any project
cd your-project
late
```
*Manual Binaries: [Linux, macOS, native Windows](https://github.com/mlhher/late-cli/releases)*

One binary. Zero configuration. If `llama-server` is already running, Late finds it automatically.

📖 [**Read the Quickstart Guide**](./docs/quickstart.md) for setup details on persistent settings, fully autonomous containerized workflows, MCP and Skills setup, Git worktrees, keybindings, and more.

📖 [**Read the JEV Compaction Quick Start**](./docs/jev-compaction.md#part-1-quick-start) to configure a scoring backend, calibrate thresholds from shadow traffic, and enable context compaction (including `late-podman` workflows).


## JEV Compaction (Deviation from Upstream)

This repository forks upstream [`mlhher/late-cli`](https://github.com/mlhher/late-cli) and diverges from it by integrating **JEV Compaction**—initially inspired by [`Emasoft/late-cli` `feat/jev-compaction`](https://github.com/Emasoft/late-cli/tree/feat/jev-compaction) and ported from [`jev-compaction`](https://github.com/Waxmell114514/jev-compaction) (MIT)—to complement Late's subagent isolation with cache-preserving, lossless context compaction:

* **Selective relocation without breaking prompt caches:** Segments and scores oversized tool results (`> 4000` bytes and `>= 400` estimated tokens) and post-prefix conversation history, relocating low-value runs into a persistent content-addressed store (`compaction-store.jsonl`) behind `[[elided id=r:...]]` pointers while keeping the frozen prefix byte-identical.
* **Lossless recovery & proactive retrieval:** Registers `expand` (byte-exact reconstruction) and `recall` (BM25 + scorer-reranked search) tools in `enabled` mode, tracks action-derived supersession (`superseded`/`stale` warnings), and supports optional ephemeral per-turn retrieval (`compaction-retrieval`).
* **Staged rollout & empirical calibration:** Defaults to observation-only `shadow` mode (no context mutation) until you opt into `enabled` mode, with offline `-replay-shadow` analysis, `-calibrate-compaction` empirical per-tool/per-kind threshold fitting, and 5-dimension profiling with prompt-injection quarantine (`compaction-profile`).
* **Flexible scoring backends & `late-podman` support:** Works with hosted System One (`typesafe` / `openrouter`), the bundled local OpenAI-compatible [`tools/jev-gateway`](./tools/jev-gateway/README.md) shim (`JEV_API=gateway`), or `"compaction-backend": "offline"` for non-production demos, and persists container shadow logs and record stores inside `late-podman`'s `late-podman-sessions` volume.
* **Persistent footer status:** Compaction gets its own row: a third footer line under the status bar and the info bar (both toggled by `/infobar`), whose leading badge is exactly one of `jev compacting…`, `jev ⚠ no backend`, `jev ⚠ fail-open`, `jev ⚠ error`, `jev ⚠ disarmed`, `jev shadow`, `jev enabled`, `jev off` — first match wins, so an in-flight run outranks a fault and a fault outranks a tally — and which names both modes at once as `jev shadow (main) · enabled (subagents)` when the orchestrator and its children resolved different ones. Beside the badge the same row carries the figures: `−Nk·M` tokens freed and segments elided, `store N` retrievable originals with `retained <size>` behind them, `runs N`, `frozen N`, `tripped N`, `cand N (P%)` with `· exp N` for what shadow scoring examined and what was fetched back, `handoffs N`, and the right-aligned `thr <floor> · /compaction`. So the live mode, backend health, auth-poison fail-open state, auto-trigger arm, tokens saved and shadow decision count no longer expire with a toast, and `/status` explains every entry from inside the app. Every completed compaction also prints one line in the chat transcript, in a colour of its own — `⤓` for a pass, `⇢` for the decision to stop compacting — naming the mechanism (lossless elision, archived turns with the `expand id=` that returns them, oversized-result archival, report-only, declined, or failed), the tokens recovered and, when the window is known, the before → after totals and the share of the window; the line is drawn from history or from ephemeral per-agent state and is never written into either, so it is not a durable log. The footer renders pushed snapshots only and never reads `compaction-shadow.jsonl` or the record store ([Compaction Status in the Footer](./docs/jev-compaction.md#compaction-status-in-the-footer)). The `compacting…` badge, `jev ⚠ disarmed` and the `archived … · /expand` affordance are scoped per agent and follow `tab` focus — a freshly spawned subagent reads `jev enabled`, not the orchestrator's `disarmed` or in-flight state — while the backend health, threshold and the savings counters stay session-wide — with one exception: when the orchestrator and its children resolved different modes, the badge reports both halves at once.

👉 **Start here:** Follow the step-by-step [**JEV Compaction Quick Start**](./docs/jev-compaction.md#part-1-quick-start) to wire a backend, collect shadow scores, switch to `enabled` mode, and calibrate empirical thresholds (or read the full theory and implementation guide in [docs/jev-compaction.md](./docs/jev-compaction.md)).


## Getting Elided Output Back (`expand`)

Compaction never throws away what it elides: the run is archived and the transcript keeps one pointer in its place. That pointer line is the human-readable record of what was taken, and the complete clause set a producer may emit is:

```
[[elided id=r:1a2b3c4d lines=12-40 tokens=310 "first 120 chars of the run"]]
```

The quoted text at the end is the preview — the first ~120 characters of the run that was removed, escaped so it stays inside the line — and the example above is the older shape, the one transcripts written before `bytes=`/`kind=`/`for=` existed still carry.

* `id=` the archive key every retrieval surface takes; `lines=` where the run sat in the transcript and `tokens=` what it cost.
* Emitted when known: `bytes=` (exact archived size), `kind=` (what the content was — `text` | `json` | `log` | `stacktrace` | `table` | `code` | `diff`), and `for=` (what the run was an output of, e.g. `test_output`).
* One writer emits the clauses in a fixed order — `id`, `lines`, `bytes`, `kind`, `for`, `tokens`, then the quoted preview — and `id=`, `tokens=` and the preview are never missing; `lines=`/`bytes=`/`kind=`/`for=` appear only when the eliding path knew them.
* Pointers written before `bytes=`/`kind=`/`for=` existed carry only `id`/`lines`/`tokens` and the preview, which is why the example above looks sparser than a fresh one — the reader treats the older shape as normal, not as damage.

Three surfaces read the archive back:

* **The `expand` tool (model-facing):** retrieves an archived original by `id`. Each call also appends one `expand` outcome line to the shadow log, so a retrieval that kept failing becomes visible in the audit instead of staying silent.
* **`/expand` in the TUI:** with no argument it opens a full-screen, read-only listing of the archive — id, size, kind, purpose, stored/purged state, hit/expand counters and a one-line preview; `enter` or `e` writes the archived original to a file, `esc` or `q` returns to the chat. `/expand <id>` restores immediately without opening the listing. With no archive the listing says so rather than showing you an empty header, and a run whose original has since been purged is still listed and labelled `purged` — its `kind`/`for`/`bytes` come from the pointer line, so the transcript keeps saying what was lost.
* **`late expand` on the CLI:**

```text
late expand [-list] [-search <q>] [-explain <id>] [-limit N] [-file] [-out <dir>] [<id>]
```

  * `late expand <id>` restores one archived original. Small ones (≤ 64 KiB) go to stdout byte-exact **with nothing else on stdout**, so `late expand <id> > out.txt` is a faithful restore; the human digest goes to stderr. Larger ones — or any `-file` — are written to a file (`0600`, under `<data dir>/expanded`, or `-out <dir>`) and the path is printed.
  * `-list` prints the archive **newest first**; `-limit N` chooses how many rows (default 50, ceiling 500) and is applied after ordering, so `-limit` always means "the N newest".
  * `-search <q>` is a lexical filter over id/summary/purpose/tool/kind. A plain CLI run has no scoring backend, so results come back in lexical order and it says so (`no compaction pipeline — lexical order`); do not read ranking into it.
  * `-explain <id>` prints the one-line digest only, no body.
  * Exit codes: `0` on success or when nothing is archived yet (a fresh install legitimately has no archive), `1` for an unknown id or an unreadable store, `2` for bad arguments.

`late expand` dispatches before config loading because it never needs a backend, a key or a session — and must not create a default `config.json` on a machine that has none.

## Surviving a Dead Run (Crash Journals & Project Memory)

Two independent mechanisms keep a killed run from becoming a dead end: a **crash journal** that records what a run actually did, and **[project memory](./docs/project-memory.md)** that carries what a project learned across runs.

### Crash Journals (`late recover`, `late -recover`)

Every interactive run appends to a journal at `~/.local/share/late/recovery/<session id>.journal.jsonl`: turn commits, tool results, subagent outcomes, and one terminal record (`run_finished`, `interrupted`, or `crashed`). The journal outlives the session it describes — deleting a session does not delete its journal — and `late recover` never edits a history file or needs an API key.

```text
late recover                      # one row per journal, newest first (the default)
late recover list --project       # only journals whose run last ran in THIS repo
late recover show <session id>    # what the journal can prove about one run
late recover show <session id> --json
late recover clear <session id>   # delete that journal
late recover prune                # delete journals older than the retention window (30 days)
```

A run killed mid-turn left tool calls committed with no matching results, which most backends reject outright. `late -recover` picks a journaled session, synthesises a result for every unanswered tool call, and restores the todo list the journal recorded — so the resumed run does not re-plan work it had already finished.

`--project` matches the **git repository root** a journal last ran in, so a run started in a subdirectory still counts as this project's. A journal whose records carry no working directory is listed and marked `(not attributable)` instead of being filtered out: a journal you cannot attribute is still evidence, and hiding it would conceal exactly the run you came looking for.

### Project Memory (`<repo>/.late/`, `-project-memory`)

```text
<repo>/.late/NOTES.md          curated, human-readable notes (injected verbatim, capped per agent)
<repo>/.late/learnings.jsonl   append-only log of one-line learnings, timestamped, source-tagged
<repo>/.late/state.json        which session wrote last, and the journal sequence it reached
```

Notes and the most recent learnings are injected into the orchestrator prompt — the newest `30` entries inside a trailing `256 KiB` read window, rendered under an `8 KiB` block budget (`NotesBudget = 8192`) that carves out its own `min(2048, budget/4)` sub-budget for the relevance section — and into every subagent prompt at half the notes budget (`NotesBudget/2 = 4096`), because a subagent does not need your entire project history to edit one file. The block is introduced to the model as *project knowledge curated by previous runs*. The `project_memory` tool writes to the same two files and has five actions — `read` (default), `append`, `note`, `status`, `search` — where `note` REPLACES the entire `NOTES.md` with the text you pass, and `append` adds one dated one-line learning with optional `key`/`kind`/`paths`/`tags`. Re-recording identical learning text is skipped best-effort, not by a uniqueness constraint: a normalized-text hash is compared against the recent window, and on a hit nothing is written and the surface answers `already recorded` — to update a fact, append the new wording under the same `key`, which supersedes the older record at read time. Subagents inherit the tool and may `read`, `append`, and `search`; only `note` is restricted to the main agent, because replacing the shared notes is not a worker's call. ([Project Memory](./docs/project-memory.md))

Project identity is the **git repository root**, falling back to the working directory when you are not inside a repository, so a bare `git init` in a scratch directory is enough to keep its notes from landing in your home directory's memory. The directory is created `0700` and every file it holds is written `0600`.

> **`.late/` is not gitignored, and that is deliberate.** In an ordinary repository the directory shows up as untracked and lands in your next commit, because project memory is meant to be shared memory: diffed and reviewed like any other source file. Which makes it a supply-chain decision — those bytes go into every prompt that run sends, and every clone inherits them, so review them the way you review a dependency. (Late's own repository is the exception: `.late/` is gitignored there, so dogfooding the CLI does not dirty its `git status`; reach for `git add -f` if you ever do want it committed.) Turn the feature off with `-project-memory=false` or `LATE_PROJECT_MEMORY=off`.

## The Architectural Bottleneck

**The Problem:** Standard coding agents still let the primary agent directly absorb codebase scans, compiler errors, file reads, failed diffs, and retries into one growing trajectory. As that execution noise accumulates in the KV cache, model reasoning quality degrades severely. You blame the model, but it's an architectural failure.

> **1. The 40% Collapse:** Long-context LLMs suffer up to a **~45% collapse in reasoning accuracy** once context utilization crosses 40–50%, even when all tokens are technically relevant ([Weiwei Wang et al., arXiv 2026: Intelligence Degradation in Long-Context LLMs](https://arxiv.org/abs/2601.15300)).
>
> **2. The Overthinking Tax:** Reasoning models waste **27%–51% of their trajectory** on redundant self-reflection loops ("Wait...", "Hmm") without accuracy gains ([Chenlong Wang et al., EMNLP 2025: Wait, We Don't Need to "Wait"! Removing Thinking Tokens Improves Reasoning Efficiency](https://arxiv.org/abs/2506.08343)).

<br/>

**The Late Solution:** Late splits the brain and treats **central context as the scarce resource**:
1. **Architecturally Enforced Isolation:** The Lead Orchestrator strictly plans and verifies. It spawns ephemeral Coder and Researcher subagents into isolated contexts. Once a subagent finishes its atomic task, its noisy scratchpad is wiped. Only structured, high-signal diagnostics return to the Lead Architect.
2. **Disposable Test-Time Compute:** Workers can spend far more aggregate inference than would ever fit cleanly into one useful reasoning trajectory. Late trades cheap compute for a bounded, high-signal orchestrator context.
3. **Empirical Logit Biasing:** Late implements real-time logit biasing for `llama.cpp`/`llama-server`. It suppresses redundant thinking tokens on the fly, reclaiming wasted CoT compute while leaving room for useful reasoning (varies by model).
4. **Physical Tool Registry Pruning:** The Orchestrator has no file-writing tools, has repo-mutating bash commands blocked, and cannot bypass delegation. Subagents have no orchestration tools and cannot recursively spawn agents.
5. **Parallel Subagents:** Independent plan steps run as concurrent, fully isolated Coder or Researcher subagents via `spawn_subagents` (which replaces `spawn_subagent` when `max_async_subagents` is above 1), and all results return to the orchestrator in a single turn. Off by default: enable it with --max-async-subagents <n> (or max_async_subagents in config.json), set to what your backend can serve in parallel:: locally e.g. `llama-server --parallel 2`, or with a hosted provider like [DeepSeek-Flash](https://api-docs.deepseek.com/quick_start/pricing), which allows up to 2,500 concurrent requests.

See the [Feature Matrix](#the-feature-matrix) and [FAQ](#faq) for a direct comparison and real world examples.

<div align="center">
  <br/>
  <img src="assets/workflow.jpg" alt="Late Architecture: Main Orchestrator routing to ephemeral subagents with automatic context destruction">
  <br/>
</div>

The orchestrator’s context grows primarily from what actually matters: your instructions, plans, and verifiable results—not every grep, compiler trace, failed edit, and discarded hypothesis used to get there.

**A model with a 64k context window is no longer limited to a 64k task.** The cumulative job can grow into hundreds of thousands of tokens while the orchestrator stays inside its useful context budget, delegating fresh work instead of carrying the entire execution history forward.

**The same model feels smarter in Late because the architecture protects the context in which its important decisions are made.**

---

## The Feature Matrix

|  | Late | Standard Monolithic Agents |
| :--- | :--- | :--- |
| **Workflow** | **Autonomous orchestration: Always Planning** | Manual Build / Plan mode switching |
| **Implementations** | **Strictly enforced ephemeral coder subagents (Wiped)** | Delegation optional or mixed with primary-context execution |
| **Explorations** | **Strictly enforced ephemeral researcher subagents (Wiped)** | Exploration may still accumulate in the primary trajectory |
| **Tool Enforcement** | **Physical tool namespace pruning (Hard boundaries)** | Commonly policy/prompt driven |
| **KV-Cache** | **Ruthless KV-cache preservation (Deterministic prefixes)** | Brute-force dumping & cache-busting mode switches |
| **Logit Biasing** | **Native EMNLP 2025 token suppression (Culls CoT bloat)** | None (Full overthinking tax paid on every turn) |
| **Startup Time** | **Instant (<10ms native Go, feels like `htop`)** | 1s–3s+ (Node.js / Python runtimes) |
| **System Prompt** | **~1,000 tokens (Lean & focused)** | 3,000–10,000+ tokens (From No-Workflow to Over-Constrained Bloat) |
| **Sandboxing** | **Native rootless devcontainers (`late-podman`)** | No equivalent built-in workflow |
| **Setup Required** | **None (Automatic `llama-server` on `:9931`)** | Requires provider/config setup |
| **Telemetry** | **None** | Telemetry by default |
| **Crash Recovery** | **Append-only journal per run, repairable after the fact (`late recover list --project`)** | A killed run leaves a transcript the next request rejects |

<p align="center"><b>If Late makes your model feel smarter, <a href="https://github.com/mlhher/late-cli">give it a ⭐ on GitHub</a></b></p>

---

## FAQ

**Why not conventional agents that can just edit the repository directly?**

Because optional delegation is not the same thing as an architectural boundary. If the primary agent can keep reading files, executing commands, editing code, retrying patches, and absorbing tool output directly, its central trajectory still grows with the work.

Late makes that impossible. The orchestrator plans and verifies; isolated workers execute. This structural discipline ensures the model doesn't get dragged down in execution noise and converge on a partial solution. Late keeps decomposing the task in clean environments until all objectives are closed.

**Don't other tools already have subagents?**

Many modern tools have subagents. The distinction is enforcement: in Late, workers are not an optional side-path that the primary agent may bypass. Late **architecturally enforces** isolation:
* **Forced Plan-First Decomposition:** Tasks are decomposed into atomic, verifiable steps before code is touched.
* **Actionable Diagnostic Reporting:** Subagents return structured, high-signal reports rather than lossy summaries, letting the orchestrator do what it's best at: **Planning** (and nothing else).
* **Tool Registry Pruning:** The Orchestrator literally has no file-writing tools and cannot make hasty edits. Subagents have no orchestration tools and cannot spawn recursive agents.

**Can this workflow not just be rebuilt with plugins?**

The underlying orchestration loop of agents not written with the specific architecture in mind isn't built to enforce isolation, even if you write plugins or extensions to try and add it. Instead of just offering subagents, Late architecturally enforces them. The orchestrator is physically incapable of making file edits (whether through tools or Bash), and workers are architecturally separated from orchestration. You can't replicate that structural discipline with a third-party plugin.

**Can small or quantized local models actually handle complex, real-world tasks?**

Yes. This is specifically what Late was made for.

Repeated local testing with **35B-A3B models at 3-bit quantization** running via `llama-server` has shown a consistent qualitative pattern: Late can spend far more aggregate inference than the orchestrator itself ever has to retain.

In one representative run, the agents collectively executed **200,000+ tokens** while the orchestrator stayed below **64k tokens**. The model autonomously resolved an interwoven 6-file merge conflict with cross-file refactors, duplicated logic, and subtle regressions, compiled cleanly, and passed all tests inside a disposable `late-podman` container. The same model repeatedly failed on the same task in monolithic harnesses as its working trajectory grew.

This is the practical reason Late targets local models: **it turns context capacity into a compute problem.** If inference is local or cheap, you can spend more worker compute instead of asking one increasingly polluted context to remember everything. In local testing, that has enabled smaller models to keep working on tasks far larger and longer-lived than their useful single-trajectory context would normally permit.

**Doesn't this create a "telephone game" where information gets lost between agents?**

No. In real-world tests, the exact opposite is true.

The subagents are explicitly instructed to return concise summaries of what they did, what worked, what changed from the original plan, and which architectural assumptions may have been wrong. This lets the orchestrator focus on the important failures and pivot quickly, instead of inheriting every file read, git operation, test result, lint error, and build log produced along the way.

In testing, models like Qwen3.6-35B-A3B and its finetunes return structured summaries that let the orchestrator immediately adjust its trajectory without inheriting the worker's entire reasoning history. This keeps the central context focused on the overall architecture and lets Late spend substantially more disposable worker compute without degrading the context making the important decisions.

The model didn't change. The architecture did.

**What else does Late do besides subagents?**

Late is engineered as an end-to-end harness:
* **Full Plugin System:** Install plugins from the default registry, npm, Git repositories, or local directories with full support for custom skills, slash commands, themes, and lifecycle hooks, in any language.
* **Sub-10ms Startup:** Native Go binary with zero runtime dependencies. It launches instantly like `htop` or `nvim`, avoiding the sluggish startup latency and RAM footprint of Node.js or Python.
* **Active Cognitive Anchoring:** Instead of leaving the model to blindly guess tool semantics, Late injects targeted contextual cues and sentinel feedback when relevant—freeing model compute from tool mechanics so it can focus purely on solving your code.
* **Zero Prompt-Reprocessing:** Unlike tools that manually toggle between "Plan" and "Build" modes (invalidating prompt caches and driving up latency/costs), Late maintains deterministic, cache-stable prompt prefixes.
* **Surgical Scoping Over AST Bloat:** Instead of dumping thousands of static AST tokens into the prompt on every turn, Late's orchestrator provides precise line ranges and instructions directly to the subagent.

**Does Late work with local models?**

Zero config. Point `llama-server` at any GGUF and Late connects on `:9931` automatically.

---

## Model Connectivity

Late is completely model-agnostic.

**Local Models (Zero Config):**
No configuration required. Late targets `llama.cpp` on port `:9931` (the default for `llama-server`).

**Cloud Providers (DeepSeek, Claude, GPT, Kimi, GLM, OpenRouter):**

```bash
export OPENAI_BASE_URL="your-api-url"
export OPENAI_API_KEY="your-api-key"
export OPENAI_MODEL="model-name"
```

---

## Features

* **Universal Plugin System:** Extend Late with custom slash commands, MCP servers, themes, and lifecycle hooks (`onSessionStart`, `onMessageSend`, `onToolCall`, `onToolResult`). Install via `late plugin install <package>` directly. Subagents automatically inherit active plugins.
* **Empirical Logit Biasing:** Built on [Chenlong Wang et al., Findings of EMNLP 2025](https://arxiv.org/abs/2506.08343), Late dynamically suppresses repetitive self-reflection tokens ("Wait...", "Hmm") in reasoning models via `llama-server`, reducing CoT token bloat by 27%–51% with zero loss in accuracy (may vary depending on the model).
* **Overnight Autopilot via Podman (`late-podman`):** Run the agent in an isolated, rootless container sandbox with devcontainer support and `yolo mode`. Turn Late loose on large-scale refactors overnight without risking your host machine.
* **Parallel Subagents:** Run independent plan steps as concurrent Coder/Researcher subagents (`--max-async-subagents 2`). Workers keep the same tool pruning and context isolation, all results return to the orchestrator in a single turn, and its cache-stable prompt prefix stays intact. Off by default; match it to your backend's parallel slots (e.g. `llama-server --parallel 2`).
* **Interactive Model Switching & Hybrid Routing:** Press `/model` to reconfigure orchestrator and worker models on the fly. Route planning to frontier reasoning models while delegating execution to fast, cost-efficient workers.
* **Developer Ergonomics:**
  * `/compose`: Pop open your preferred `$EDITOR` (Neovim, Vim, Helix, VS Code) to draft complex, multi-line instructions.
  * `/rewind`: Visual history scrubber to roll back turns and branch conversational states.
  * `/infobar`: Toggle the info row under the status bar (model, approval mode, todo progress, running subagents, turn time); the toggle persists to `config.json`.
  * `/timestamps`: Toggle quiet `HH:MM:SS` message timestamps; the toggle persists to `config.json`.
  * `/config`: Read-only view of where your settings actually live — which config file this run loaded, whether writes to it can persist, and which file to edit.
  * `/status`: Read-only reference for the footer — every segment of the status bar, the info bar and the compaction row, what each one means, and how they relate (what the context bar triggers, why firing once disarms it, which numbers a pass moves).
  * `late --prompt "..."`: Start a session with a pre-given prompt, useful for running it from other scripts.
* **Auditable Subagent History:** Full subagent conversation transcripts and metadata are persisted to disk for total transparency and debugging—without poisoning the orchestrator's active context window. Opt-in persistence protects your disk space while ensuring you can debug overnight autopilot runs.
* **Exact-Match Diffs & Autonomous Healing:** Strict `search`/`replace` editing with automatic self-healing on mismatch. Edits fail loud; files are never silently corrupted.
* **Pre-emptive Sentinel Feedback:** Built-in tool guards detect common agent failure patterns and inject immediate corrective context before the model stumbles into hallucinatory loops.
* **True cl100k BPE Offline Tokenizer:** Embedded tokenizer calculates real BPE token counts offline with zero heuristic guesswork.
* **Native Context-Aware Search:** High-performance codebase search with globster filtering that respects `.gitignore` and `.llmignore`.
* **Agent Skills & MCP Support:** Natively consume external Model Context Protocol (MCP) servers and third-party Agent Skills with zero configuration overhead.
* **Context Compaction with an Expand Tool (staged: shadow → enabled):** Oversized tool outputs are segmented and scored; low-scoring segments are elided into `[[elided id=r:…]]` content-addressed pointers backed by a persistent record store (`~/.local/share/late/compaction-store.jsonl`), with the originals retrievable via the `expand` tool. Gate safety knobs (`compaction-max-elide-percent` tripwire, `compaction-protected-floor` for stacktraces/diffs) and a three-stage `-check-compaction` preflight ship with it. The elision score cutoff resolves as explicit `-compaction-threshold` flag > `compaction-threshold` in `config.json` > the 0.35 default (see the Quickstart).
* **413 / Context-Too-Large Recovery:** When a provider rejects the request body outright (`413 Request Entity Too Large`), the error carries actionable recovery guidance, and — with `compaction-mode: enabled` — the TUI automatically runs one recovery compaction pass (once per conversation, never a loop). The Quickstart ships a short playbook: replay the shadow log at candidate thresholds (`-replay-shadow=0.35,0.5,0.65,0.8`), set `compaction-threshold` accordingly, restart. A pass that reclaims less than `compaction-min-freed-percent` of the context window ends the recovery ladder instead of earning another one: the TUI says the run was too small to pay back the prompt cache it broke and keeps `jev-autocompact` disarmed, and the executor stops issuing doomed requests — a subagent hands off, the root returns a verdict naming the fraction it refused to chase — because a further pass would charge a second cache-write-priced re-prefill for the same marginal gain.
* **Full-History Compaction (`/jev-compact-context` + autocompact):** One command — or an automatic trigger at a configurable context-usage percent (`jev-autocompact`, `jev-autocompact-percent`) — scores the whole conversation after an append-only frozen prefix (persisted high-water mark; never re-scores what an earlier run froze) and elides low-scoring segments into pointers, originals retrievable via the `expand` tool (see the Quickstart). The same floor decides whether a run is followed by another: below `compaction-min-freed-percent` of the context window the ladder stops — no second pass, no retried request — because the run already broke the prompt cache, and a marginal recovery cannot pay for a second re-prefill.
* **Retrieved Context (`compaction-retrieval`, default off):** The read side of the compaction store — before each request its summaries are scored against the current task and the top matches are appended to the request's work area (never the frozen prefix, never persisted), with `kind=retrieve` decisions logged for replay (see the Quickstart).
* **Offline Demo & Shadow Replay Tooling:** `-replay-shadow=0.10,0.35` re-decides the shadow log at your own thresholds (kept/relocated/tokens-saved table + false-negative rate, no scorer round trips), and `compaction-backend: "offline"` runs the whole compaction flow — including `-check-compaction` — against a deterministic local scripted scorer with no API key and no network. Demo/tests only, never a production default (see the Quickstart).
* **Git Worktree Support:** Run independent, parallel agent instances across multiple branches simultaneously with zero context bleeding.
* **Config Provenance (`late config`):** Which config file is actually in force this run, whether a write to it can survive, and where to edit it. `late config where|path|layers|show|diff|sync|list-models|add-model|remove-model|edit` names the layer (user or project), its durability (`durable`, `read-only`, or a `container-copy` that a `late-podman` run throws away on exit), and the file to open; `sync`, `add-model` and `remove-model` preview by default and write only with `--apply`, backing up first, and `list-models` answers what an endpoint serves (`GET /v1/models`) without touching a file. `late config` with no verb opens the interactive menu. Nothing is written as a side effect — the only new file any verb produces is the `config.json` an explicit `add-model --apply` creates on a machine that had none ([docs/config-management.md](./docs/config-management.md)).
* **Compaction Setup Automation:** `late -compaction-assess` reads your shadow log and the resolved backend and prints what it recommends, why, and the exact plan a write would apply; `-compaction-setup-apply` writes that plan after backing up the destination — refusing outright when that destination cannot persist it — and `-compaction-setup` runs the same assess → confirm → write flow in the interactive menu. `-compaction-setup-project-config` aims the write at the workspace layer, the one destination that survives a container run.
* **Live Compaction Editor (`/compaction`):** An interactive editor for the **hot-applicable** `compaction-*` / `jev-autocompact*` keys — the ones a running session can still act on — applying changes to the **running session**, the orchestrator and every subagent, which share the same process-global compaction hooks, without a restart and without clearing context. `y` saves and applies; `a` applies to this session only and writes nothing. Every row is labelled with its literal `config.json` key and tagged `live`, `save`, or `restart`, so a knob that needs a restart says so before you press it. The knobs resolved once at startup are not editable rows: the scorer backend (`compaction-backend`) is shown as a read-only `restart` row, the shadow-log/record-store paths stay frozen for the life of the process, and the cache-economics family — `compaction-cache-guard`, its `compaction-cache-price-input` / `compaction-cache-price-read` / `compaction-cache-price-write` prices, `compaction-pressure-percent`, and `compaction-min-freed-percent` — has no row at all, because each is resolved at startup and read through a provider; `late config show <key>` is where they answer ([Editing Compaction Settings in a Running Session](./docs/jev-compaction.md#editing-compaction-settings-in-a-running-session-compaction)).

The context-compaction feature set is a fork deviation ported from [jev-compaction](https://github.com/Waxmell114514/jev-compaction) (MIT); it follows a staged `shadow` → `enabled` → `calibrate` rollout, so scoring starts out as pure observation and only ever elides once you explicitly opt into `enabled` mode. **Follow the [JEV Compaction Quick Start](docs/jev-compaction.md#part-1-quick-start) to enable and calibrate it, or see [docs/jev-compaction.md](docs/jev-compaction.md) for the full theory, configuration, local `jev-gateway` shim, and `late-podman` workflow.**

---

## License

Built to create engineering leverage, not to supply free infrastructure for AI startups.

* **Free for Builders:** Use Late freely to write code for any project, including commercial ones. Your generated output is yours.
* **Commercial Infrastructure:** You may not monetize Late itself. Wrapping the orchestration engine into a paid service requires a commercial agreement. *(Converts to GPLv2 on Feb 21, 2030).*
