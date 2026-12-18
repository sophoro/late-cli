<p align="center"><img src="assets/late-icon.svg" width="64" alt="Late"></p>
<h1 align="center">Late</h1>

<h3 align="center">250k+ tokens of work. 54k in the context window.</h3>

<p align="center">
  Standard coding agents drown in their own output until reasoning degrades.<br>
  Late strips write tools from the planner and blocks bash workarounds.<br>
  Edits are forced into disposable parallel subagents. Exploration goes there by design.<br>
  Your model stays sharp across long-horizon tasks.<br><br>
  <b>&lt;10ms Go binary · Zero dependencies · Local or Cloud · Rootless Podman</b>
</p>

<p align="center">
  <a href="https://github.com/mlhher/late-cli/releases"><img src="https://img.shields.io/github/v/release/mlhher/late-cli?style=flat&color=3fb950" alt="Release"></a>
  <a href="https://github.com/mlhher/homebrew-late"><img src="https://img.shields.io/badge/Homebrew-tap-blue.svg?style=flat" alt="Homebrew"></a>
  <a href="https://github.com/mlhher/late-cli/"><img alt="GitHub Repo stars" src="https://img.shields.io/github/stars/mlhher/late-cli?style=flat&color=8a5cf5"></a>
  <a href="https://deepwiki.com/mlhher/late-cli"><img src="https://img.shields.io/badge/DeepWiki-docs-blue.svg?style=flat" alt="DeepWiki"></a>
</p>

<div align="center">
  <img src="assets/late-subagent-handoff.png" alt="Late 23 minutes into a single autonomous turn inside late-podman: 254k worker tokens across 13+ parallel subagents while the orchestrator holds at 54k">
  <br>
  <sub><b>23m16s into one autonomous turn inside <code>late-podman</code>:</b> 254k tokens across 13+ parallel subagents<br/>while the orchestrator stays at 54k, implementing a 13-unit feature + tests inside Late's own Go codebase.</sub>
</div>

<br/>

> **[Outperforming Claude Code and Codex for Local LLM Workflows](https://agentnativedev.medium.com/outperforming-claude-code-and-codex-for-local-llm-workflows-5de0e2b1add5)** — Agent Native<br>
> *"The same model feels smarter with Late."* — Reddit<br>
> *"You solved local AI coding for me."* — Reddit<br>
> *"Late-CLI is mindblowing... it's a true hidden gem."* — GitHub Discussions<br>
> **Built with Late:** Late is primarily developed inside Late itself.

## 10-Second Quickstart

One statically compiled Go binary. Zero dependencies. No Python venvs, no Node.js.

```bash
# Linux / macOS (Homebrew)
brew tap mlhher/late && brew install late
```

```bash
# Universal fallback (Linux / macOS / Windows WSL)
curl -sfL https://raw.githubusercontent.com/mlhher/late-cli/main/install.sh | bash
```

```bash
# Launch interactively in any project (auto-connects to llama-server on :9931)
cd your-project && late
```

*Manual Binaries: [Linux, macOS, native Windows](https://github.com/mlhher/late-cli/releases)*

📖 [**Read the Quickstart Guide**](./docs/quickstart.md) for persistent settings, autonomous Podman runs, MCP & Skills, Git worktrees, and keybindings.

---

📖 [**Read the JEV Compaction Quick Start**](./docs/jev-compaction.md#part-1-quick-start) to configure a scoring backend, calibrate thresholds from shadow traffic, and enable context compaction (including `late-podman` workflows).


## JEV Compaction (Deviation from Upstream)

This repository forks upstream [`mlhher/late-cli`](https://github.com/mlhher/late-cli) and diverges from it by integrating **JEV Compaction**—initially inspired by [`Emasoft/late-cli` `feat/jev-compaction`](https://github.com/Emasoft/late-cli/tree/feat/jev-compaction) and ported from [`jev-compaction`](https://github.com/Waxmell114514/jev-compaction) (MIT)—to complement Late's subagent isolation with cache-preserving, lossless context compaction:

* **Selective relocation without breaking prompt caches:** Segments and scores oversized tool results (`> 4000` bytes and `>= 400` estimated tokens) and post-prefix conversation history, relocating low-value runs into a persistent content-addressed store (`compaction-store.jsonl`) behind `[[elided id=r:...]]` pointers while keeping the frozen prefix byte-identical.
* **Lossless recovery & proactive retrieval:** Registers `expand` (byte-exact reconstruction) and `recall` (BM25 + scorer-reranked search) tools in `enabled` mode, tracks action-derived supersession (`superseded`/`stale` warnings), and supports optional ephemeral per-turn retrieval (`compaction-retrieval`).
* **Staged rollout & empirical calibration:** Defaults to observation-only `shadow` mode (no context mutation) until you opt into `enabled` mode, with offline `-replay-shadow` analysis, `-calibrate-compaction` empirical per-tool/per-kind threshold fitting, and 5-dimension profiling with prompt-injection quarantine (`compaction-profile`).
* **Flexible scoring backends & `late-podman` support:** Works with hosted System One (`typesafe` / `openrouter`), the bundled local OpenAI-compatible [`tools/jev-gateway`](./tools/jev-gateway/README.md) shim (`JEV_API=gateway`), or `"compaction-backend": "offline"` for non-production demos, and persists container shadow logs and record stores inside `late-podman`'s `late-podman-sessions` volume.
* **Persistent footer status:** Compaction gets its own row: a third footer line under the status bar and the info bar (both toggled by `/infobar`), whose leading badge is exactly one of `jev compacting...`, `jev ! no backend`, `jev ! fail-open`, `jev ! error`, `jev ! disarmed`, `jev shadow`, `jev enabled`, `jev off` — first match wins, so an in-flight run outranks a fault and a fault outranks a tally — and which names both modes at once as `jev shadow (main), enabled (subagents)` when the orchestrator and its children resolved different ones. Beside the badge the same row carries the figures, joined by ` | `: `! <reason>` while the pipeline is degraded or the last run errored, the scorer under its short name (`tsafe`, `router`, `gw` — with `offline`, `stale` and any unrecognised name printed verbatim), `-Nk/M` tokens freed and segments elided, `store N` retrievable originals with `retained <size>` behind them, `runs N`, `frozen N`, `tripped N`, `cand N (P%)` with `, exp N` for what shadow scoring examined and what was fetched back, `handoffs N`, and the right-aligned `thr <floor>, /compaction` — every cell ASCII, because the marks row 3 retired (`·` U+00B7, `−` U+2212, `…` U+2026, `⚠` U+26A0) are East-Asian-Ambiguous or emoji-capable, and a font or a CJK locale that draws one of them two cells wide overflows the row and makes the terminal wrap it; and its punctuation follows one rule — a pipe ` | ` separates ENTRIES, a comma `, ` adds detail about the entry before it — because entries are dropped individually and a reader must be able to tell them apart at any width. So the live mode, backend health, auth-poison fail-open state, auto-trigger arm, tokens saved and shadow decision count no longer expire with a toast, and `/status` explains every entry from inside the app. Every completed compaction also prints one line in the chat transcript, in a colour of its own — `⤓` for a pass, `⇢` for the decision to stop compacting — naming the mechanism (lossless elision, archived turns with the `expand id=` that returns them, oversized-result archival, report-only, declined, or failed), the tokens recovered and, when the window is known, the before → after totals and the share of the window; the line is drawn from history or from ephemeral per-agent state and is never written into either, so it is not a durable log. The footer renders pushed snapshots only and never reads `compaction-shadow.jsonl` or the record store ([Compaction Status in the Footer](./docs/jev-compaction.md#compaction-status-in-the-footer)). The `compacting...` badge, `jev ! disarmed` and the `archived <id>, /expand` / `<N> archived, /expand` affordance are scoped per agent and follow `tab` focus — a freshly spawned subagent reads `jev enabled`, not the orchestrator's `disarmed` or in-flight state — while the backend health, threshold and the savings counters stay session-wide — with one exception: when the orchestrator and its children resolved different modes, the badge reports both halves at once.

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

## Why Standard Agents Degrade (And How Late Stops It)

**The Problem:** Standard coding agents dump codebase scans, compiler traces, file reads, and failed diffs into one growing trajectory. As execution noise saturates the KV cache, model reasoning collapses—not because your model is weak, but because the harness poisoned its context.

> **1. The 40% Collapse:** Long-context LLMs suffer up to a **~45% collapse in reasoning accuracy** once context utilization crosses 40–50%, even when all tokens are technically relevant ([Weiwei Wang et al., arXiv 2026: Intelligence Degradation in Long-Context LLMs](https://arxiv.org/abs/2601.15300)).
>
> **2. The Overthinking Tax:** Reasoning models waste **27%–51% of their trajectory** on redundant self-reflection loops ("Wait...", "Hmm") without accuracy gains ([Chenlong Wang et al., EMNLP 2025: Wait, We Don't Need to "Wait"! Removing Thinking Tokens Improves Reasoning Efficiency](https://arxiv.org/abs/2506.08343)).

<br/>

**The Late Solution:** Late treats **central context as the scarce resource**:

1. **Hard-Enforced Tool Pruning (Not a Prompt Suggestion):** The Orchestrator literally has no file-writing tools and repo-mutating bash redirects are AST-blocked. Subagents have no orchestration tools and cannot recursively spawn agents.
2. **Disposable Worker Contexts:** Every edit and most codebase analysis execute in a fresh ephemeral Researcher or Coder scratchpad. Once done, greps, compiler logs, and failed diffs are wiped—only structured, high-signal diagnostics return to the Orchestrator.
3. **Parallel Subagents:** Independent plan steps run concurrently across isolated workers (`--max-async-subagents`), returning all results to the Orchestrator in a single turn without breaking its KV-cache prefix (the request prefix stays append-only on Late's side; how much of it the server still holds is the server's call — measure it with `/cache`). Scale locally (`llama-server --parallel`, one slot per worker plus one for the orchestrator) or in the cloud (e.g., [DeepSeek-Flash](https://api-docs.deepseek.com/quick_start/pricing)).
4. **Hybrid Model Routing (`/model`):** Put a frontier reasoning model in the tiny-context Orchestrator seat and offload bulk execution tokens to cheap API or local workers—or run 100% locally on a single GPU.
5. **Real-Time Logit Biasing (EMNLP 2025):** On `llama.cpp`/`llama-server`, Late suppresses redundant filler thinking tokens ("Wait...", "Hmm") on the fly, reclaiming wasted CoT compute without sacrificing accuracy (varies by model).

See the [Feature Matrix](#the-feature-matrix), [FAQ](#faq), and [Architecture Deep Dive](./docs/architecture.md).

```mermaid
flowchart TD
    U["User Prompt"] --> O["Lead Orchestrator (Plans & Verifies Only · No Write Tools)"]
    O -->|"Scoped research task"| R["Researcher Subagents (Fresh Context · 1..N parallel)"]
    O -->|"Scoped edit task"| C["Coder Subagents (Fresh Context · 1..N parallel)"]
    R --> W["Scratchpad Wiped (Greps, Logs, Diffs Discarded)"]
    C --> W
    R -->|"Structured diagnostics only"| O
    C -->|"Structured diagnostics only"| O
```

**A model with a 64k context budget is no longer limited to a 64k task.** The cumulative job can scale into hundreds of thousands of tokens while the orchestrator stays inside its sharp zone, making the same model feel smarter.

---

## The Feature Matrix

| | Late | Monolithic / Optional-Subagent Agents |
| :--- | :--- | :--- |
| **Orchestrator can edit files?** | **Physically blocked (AST + tool pruned)** | Allowed (central context degrades) |
| **Workflow** | **Always-planning orchestrator** | Manual Plan / Build mode toggles |
| **Workers** | **Mandatory for edits, default for research (wiped)** | Optional delegation; noise leaks into main context |
| **Tool Enforcement** | **Physical tool namespace pruning (Hard boundaries)** | Commonly policy/prompt driven |
| **KV-Cache** | **Deterministic, cache-stable prefix** | Cache-busting mode switches & prompt churn |
| **Model Routing** | **Hybrid (`/model`: frontier brain + cheap/local workers)** | Main model burns frontier tokens on execution noise |
| **Logit Biasing** | **Native EMNLP 2025 CoT suppression** | None (full overthinking tax every turn) |
| **Startup Time** | **<10ms native Go (zero deps)** | 1s–3s+ (Node.js / Python runtimes) |
| **System Prompt** | **~1,000 tokens** | 300–10,000+ tokens |
| **Overnight Autonomy** | **Built-in rootless Podman (`late-podman`)** | No equivalent workflow |
| **Local LLM Setup** | **Zero config (auto-connects to `llama-server` on `:9931`)** | Manual provider/endpoint config |
| **Telemetry** | **None** | Often enabled by default |
| **Crash Recovery** | **Append-only journal per run, repairable after the fact (`late recover list --project`)** | A killed run leaves a transcript the next request rejects |

<p align="center"><b>If Late makes your model feel smarter, <a href="https://github.com/mlhher/late-cli">give it a ⭐ on GitHub</a>.</b></p>

---

## Model Connectivity

Late is model-agnostic—run 100% locally, in the cloud, or split orchestrator and worker models on the fly.

**Local Models (Zero Config):**
Start `llama-server` on port `:9931` with any GGUF and launch `late`.

**Cloud Providers (DeepSeek, Claude, GPT, Kimi, GLM, OpenRouter):**

```bash
export OPENAI_BASE_URL="your-api-url"
export OPENAI_API_KEY="your-api-key"
export OPENAI_MODEL="model-name"
```

Press `/model` inside the TUI to switch models live, or see [Advanced Model Configuration](./docs/quickstart.md#advanced-model-configuration-models-and-agent_models) to persist hybrid orchestrator/worker routing in `config.json`.

---

## Additional Features

* **Overnight Autopilot (`late-podman`):** Run Late unattended in an isolated, rootless container with devcontainer support and `--yolo` mode (alias of `--i-promise-i-have-backups-and-will-not-file-issues`) for large-scale refactors without risking your host machine. A container-only config lets the sandbox differ from your host setup; it resolves as `--config FILE` > `LATE_PODMAN_CONFIG` > `.late/podman-config.json` (project) > `~/.config/late/podman-config.json` (user) > `~/.config/late/config.json`.
* **Folder Trust Gate:** Opening a folder whose `.late/` directory ships plugins, skills, subagents, MCP servers, or approval allowlists now prompts **before** anything loads: **Load and trust**, **Safe mode**, or **Quit**. Safe mode is the default selection and ignores every project-local `.late` source (the status bar shows `SAFE MODE` for the session); trust is per folder and recorded in `trusted_folders.json` next to `config.json`. `--trust-folder` and `--safe-mode` are mutually exclusive and skip the prompt; a non-terminal stdin fails closed to safe mode. See [Project trust gate](./docs/config-reference.md#project-trust-gate).
* **Dynamic Subagents (Markdown definitions):** Worker roles are no longer hard-coded. A subagent is a Markdown definition file discovered from the user directory (`<config dir>/late/subagents/`), the project's `.late/subagents/`, and the git repo root's `.late/subagents/`, layered over the built-in `coder` and `researcher` (which stay reserved). Manage it from the CLI with `late subagent list | show <name> | init [--project] <name> | validate`, inspect what a running session loaded with `/subagents`, and control the system-prompt side with `--inject-subagents` (adds the `## Available Subagents` list, on by default) and `--limit-orchestrator-as-planner` (the root keeps planning, todos, skills and `spawn_subagent` only — no direct file, shell, search, or external/MCP tools).
* **Universal Plugin System:** Extend Late in any language with custom slash commands, MCP servers, themes, and lifecycle hooks (`onSessionStart`, `onMessageSend`, `onToolCall`, `onToolResult`) via `late plugin install <package>`. Subagents inherit active plugins automatically.
* **Developer Ergonomics:**
  * `/compose`: Pop open your preferred `$EDITOR` (Neovim, Vim, Helix, VS Code) to draft complex, multi-line instructions.
  * `/rewind`: Visual history scrubber to roll back turns and branch conversational states.
  * `/rewind-compose`: Rewind to an earlier prompt and rewrite it in `$EDITOR`.
  * `/infobar`: Toggle the info row under the status bar (model, approval mode, todo progress, running subagents, turn time); the toggle persists to `config.json`.
  * `/timestamps`: Toggle quiet `HH:MM:SS` message timestamps; the toggle persists to `config.json`.
  * `/subagents`: Inspect the loaded subagent definitions and the model each one resolves to.
  * `/config`: Read-only view of where your settings actually live — which config file this run loaded, whether writes to it can persist, and which file to edit.
  * `/status`: Read-only reference for the footer — every segment of the status bar, the info bar and the compaction row, what each one means, and how they relate (what the context bar triggers, why firing once disarms it, which numbers a pass moves).
  * `late --prompt "..."`: Start a session with a pre-given prompt, useful for running it from other scripts.
* **Transcript Message Menu:** Double-click any message to open its actions — **Copy** the full message as Markdown, **Copy code block** when you clicked inside one, or **Rewind to here** on your own prompts, which puts the prompt back in the input to edit and resend.
* **Message Queue:** Sending a message while an agent is still working does not interrupt it. Your message is delivered at the next turn boundary and any pending tool call is skipped rather than executed, so the model answers yours first; `Esc` / `Ctrl+G` stops the run outright and puts the queued text back in the input.
* **Terminal Compatibility:** `--vte-compat auto|on|off` (env `LATE_VTE_COMPAT`) corrects VTE terminals (GNOME Terminal, Ptyxis, Tilix) that paint parts of Late's screen in their own background colour; `--auto-switch-view-on-spawn` focuses a newly spawned subagent's view and returns to its parent when it closes.
* **Exact-Match Diffs & Sentinel Guards:** Strict `search`/`replace` editing with automatic self-healing on mismatch (edits fail loud, never silent corruption) plus pre-emptive loop detection and corrective nudges.
* **Auditable Subagent Transcripts:** Opt-in on-disk transcripts and metadata for every worker run. Full transparency for debugging overnight jobs without poisoning the orchestrator's active context.
* **Native Tooling & Ecosystem:** Embedded offline `cl100k` BPE tokenizer, `.gitignore`/`.llmignore`-aware codebase search, zero-overhead **MCP** & **Agent Skills**, and **Git Worktrees** for parallel branch sessions.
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

## FAQ

<details>
<summary><b>Don't other coding agents already have subagents?</b></summary>

Many modern tools offer subagents as an optional side-path that the primary agent can ignore whenever convenient. Late **architecturally enforces** isolation:

* **Forced Plan-First Decomposition:** Tasks are broken into atomic, verifiable steps before code is touched.
* **Actionable Diagnostic Reporting:** Subagents return structured, high-signal reports rather than raw logs, keeping the Orchestrator focused strictly on planning and verification.
* **Physical Tool Registry Pruning:** The Orchestrator has no file-writing tools and cannot bypass delegation, while subagents have no orchestration tools and cannot spawn recursive agents.

</details>

<details>
<summary><b>Why not let the main agent edit files directly when it's simpler?</b></summary>

Because optional delegation is not an architectural boundary. The moment a primary agent can read files, run builds, edit diffs, and retry patches in its main trajectory, execution noise accumulates and reasoning degrades toward partial fixes. Late makes direct edits impossible—every codebase mutation flows through a disposable worker so the central planner stays clean until all objectives close.

</details>

<details>
<summary><b>Can't this workflow just be rebuilt with plugins on another agent?</b></summary>

No. Third-party plugins sit on top of an orchestration loop that was not designed around hard isolation. You cannot replicate physical tool namespace pruning, AST-blocked shell output redirection, and flat non-recursive worker separation (`Depth = 1`) with prompts or extension hooks inside a monolithic harness.

</details>

<details>
<summary><b>Can small or quantized local models actually ship complex, real-world tasks?</b></summary>

Yes—this is what Late was built for.

Repeated local testing with **35B-A3B models at 3-bit quantization** running via `llama-server` shows a consistent pattern: Late can spend far more aggregate worker compute than the orchestrator ever retains. In one representative run, agents collectively burned **200,000+ tokens** while the orchestrator stayed below **64k tokens**, autonomously resolving an interwoven 6-file merge conflict with cross-file refactors, duplicated logic, and subtle regressions—compiling cleanly and passing all tests inside a disposable `late-podman` container where the same model repeatedly failed in monolithic harnesses.

By turning context capacity into disposable worker compute, smaller local models can complete tasks far beyond a single-trajectory limit.

</details>

<details>
<summary><b>Doesn't this create a "telephone game" where context gets lost between agents?</b></summary>

In practice, the opposite happens. Subagents are instructed to return concise, structured reports covering exact changes, test outcomes, plan deviations, and challenged assumptions.

In testing, models like `Qwen3.6-35B-A3B` and its finetunes hand back enough signal for the orchestrator to pivot immediately on failures without inheriting thousands of lines of greps, git commands, lint errors, and build logs. The model didn't change—the architecture protecting its decision context did.

</details>

<details>
<summary><b>How do I stop Late from asking for tool approval?</b></summary>

Run `late --yolo` (alias of `--i-promise-i-have-backups-and-will-not-file-issues`), or set `"permission-mode"` in `config.json`. Unsupervised mode is unsupported; see [Tool Approval Mode](docs/quickstart.md#tool-approval-mode-permission-mode). For full autonomy in an isolated container, see [Run Fully Autonomously with Podman](docs/quickstart.md#run-fully-autonomously-with-podman).

</details>

<br>
<p align="center"><b>Questions answered? <a href="https://github.com/mlhher/late-cli">Give Late a ⭐ on GitHub</a> to help others find it.</b></p>

---

## Fork Versioning

This repository is a fork of [`mlhher/late-cli`](https://github.com/mlhher/late-cli), and stamped binaries report `X.Y.Z+sophoro.N`: `X.Y.Z` is the upstream release the fork is based on, `+sophoro.N` is the fork revision (`sophoro` is the fork owner's GitHub label). `VERSION` and `FORK_VERSION` at the repo root are the source of truth; `make bump-fork` increments the fork revision, `make bump-upstream U=X.Y.Z` re-bases onto a new upstream release, and `make version` prints the composed version without building ([docs/fork-versioning.md](./docs/fork-versioning.md)).

---

## License

Built to create engineering leverage, not to supply free infrastructure for AI startups.

* **Free for Builders:** Use Late freely to write code for any project, including commercial ones. Your generated output is yours.
* **Commercial Infrastructure:** You may not monetize Late itself. Wrapping the orchestration engine into a paid service requires a commercial agreement. *(Converts to GPLv2 on Feb 21, 2030).*
