# Late Quickstart Guide

Get from install to your first autonomous coding task in a couple of minutes.

## Install

### Homebrew — Linux / macOS

```bash
brew tap mlhher/late && brew install late
```

### Universal installer — Linux / macOS / Windows WSL

```bash
curl -sfL https://raw.githubusercontent.com/mlhher/late-cli/main/install.sh | bash
```

Manual binaries for Linux, macOS, and native Windows are available from the [GitHub Releases](https://github.com/mlhher/late-cli/releases).

---

## Local Models: Zero Configuration

Late automatically looks for an OpenAI-compatible `llama-server` on `localhost:9931`.

Start `llama-server` with your GGUF model as usual, then launch Late from your project:

```bash
cd your-project
late
```

That's it. If `llama-server` is already running on `:9931` (its default port) Late will connect with no configuration required.

### Giving subagents room on the server

By default the orchestrator and every subagent share one HTTP client, so they share the same endpoint, the same model, and the same KV-cache pool. Size the server's slots for the workers you actually run: **one slot per concurrent subagent, plus one left over for the orchestrator.**

```bash
llama-server -m your-model.gguf --parallel 3   # 2 slots for workers, 1 left for the orchestrator
late --max-async-subagents 2
```

Filling every slot is what can cost the orchestrator its cached prompt prefix. With two slots and two concurrent children, a full batch occupies both, so the orchestrator's next request — the same prefix plus the child's result — has to land on a slot a child just used, and the server may have evicted that prefix by then. Late keeps the request bytes append-only, but it is the server that decides how much of the prefix it still holds, and Late sends it no slot or cache identity that could influence that choice.

Tell Late how many slots the server has and it will warn you at startup:

```json
{
  "inference-slots": 3,
  "max_async_subagents": 2
}
```

When `inference-slots` is known and `max_async_subagents >= inference-slots`, Late prints one `Note:` line at startup saying children and the orchestrator share that server's cache pool and suggesting you leave one slot free (`max_async_subagents <= inference-slots - 1`). `0` or absent means unknown: nothing is checked and nothing is printed. The setting changes nothing else.

Run `/cache` to see the measured result rather than a guess. It prints the traffic mix on the endpoint per tag, then one row per orchestrator request — `reused`, `evaluated`, `reuse`, `idle`, `others`, `prefill` — with a `warm` / `thin` / `COLD` verdict. `idle` is the gap since the orchestrator's previous request and `others` counts how many other requests completed in that gap: a `COLD` row beside `others 0` is a timing problem on the server side, a `COLD` row beside `others 3` is your children. The status bar also shows the last finished call as `reuse <NN>%`, or `re-prefill <duration>` when a large prompt came back nearly cold. A server that reports no cache numbers shows nothing there instead of a fake `0%` (llama.cpp does report them).

**Deterministic isolation, no server change needed:** give the workers their own endpoint or model, and Late builds them a separate client, so the orchestrator's cached prefix is nobody else's business:

```bash
export LATE_SUBAGENT_BASE_URL="http://localhost:9932"   # a second llama-server, or a cheap API
export LATE_SUBAGENT_MODEL="qwen3.5-4b"
export LATE_SUBAGENT_API_KEY="sk-..."                   # only needed for a keyed provider
```

The same values live in `config.json` as `late_subagent_base_url`, `late_subagent_model` and `late_subagent_api_key`; the environment overrides them, and any difference from the orchestrator's endpoint, model or key is enough to split the client. Routing children through their own `agent_models` entry (or a spec's `model:` ref) does the same thing per agent type. `/cache` then reports the orchestrator as the only traffic on its endpoint. Neither lever promises the cache is kept — they change what the server has to hold, and `/cache` tells you whether it worked.

---

## Cloud Models

Late works with any OpenAI-compatible APIs including DeepSeek, Claude, GPT, Kimi, GLM, OpenRouter, and others.

Set:

```bash
# DeepSeek
export OPENAI_BASE_URL="https://api.deepseek.com" # your-api-url
export OPENAI_API_KEY="sk-123" # your-api-key
export OPENAI_MODEL="deepseek-flash" # your-model-name
```

Then run:

```bash
cd your-project
late
```

You can later persist model settings in Late's `config.json` instead of exporting environment variables every time.

---

## Configuration

Persistent configuration lives at:

* **Linux:** `~/.config/late/config.json`
* **macOS:** `~/Library/Application Support/late/config.json`
* **Windows:** `%APPDATA%\late\config.json`

Configuration precedence is:

1. Environment variables
2. `config.json`
3. Late defaults

For the standard local `llama-server` setup on `localhost:9931`, you do not need to create a configuration file.

### Tool Approval Mode (`permission-mode`)

You can choose how much supervision Late applies to dangerous commands by adding a `permission-mode` entry to the `config.json` file for your platform (see the locations above):

```json
{
  "permission-mode": "ask-for-user-approval"
}
```

The two allowed values are:

* `ask-for-user-approval` — the default. Potentially dangerous commands require your approval.
* `i-promise-i-have-backups-and-will-not-file-issues` — run every tool without user confirmation.

Notes:

* The two CLI flags of the same names (`--ask-for-user-approval`, `--i-promise-i-have-backups-and-will-not-file-issues`) are mutually exclusive and override the `config.json` value.
* Omitting the entry (and any flag) defaults to `ask-for-user-approval`.
* An invalid value is ignored with a warning and the safe default applies.

### Advanced Model Configuration (`models` and `agent_models`)

By default, Late uses the same model for the orchestrator and its subagents. However, you can map different models to specific agent roles (e.g., using a massive frontier model for planning, and a faster local model for execution).

You can change models interactively using `/model` inside the TUI, or persist your hybrid routing in `config.json` via the `models` registry:

```json
{
  "models": [
    {
      "id": "deepseek",
      "url": "https://api.deepseek.com",
      "key": "sk-your-key",
      "model": "deepseek-flash"
    },
    {
      "id": "local-qwen",
      "url": "http://localhost:9931",
      "key": "",
      "model": "qwen3.6-35b-a3b"
    },
    {
      "id": "local-gemma",
      "url": "http://localhost:9931",
      "key": "",
      "model": "gemma-4-e4b"
    }
  ],
  "agent_models": {
    "orchestrator": "deepseek",
    "researcher": "local-qwen",
    "coder": "local-gemma"
  }
}
```

> Note: For backward compatibility, the older flat format using `openai_base_url`, `late_subagent_model`, etc., is also still supported.

---

## The TUI

Late keeps the orchestrator and active subagents visible inside the same terminal interface.

The essentials:

| Key / Command          | Action                                                      |
| ---------------------- | ----------------------------------------------------------- |
| `Tab`                  | Switch between the orchestrator and active subagents        |
| `Ctrl+O`               | Attach a file                                               |
| `Ctrl+R` / click       | Expand or collapse tool output (all / one call)             |
| double-click a message | Open its actions: copy, copy code block, rewind             |
| `Esc` / `Ctrl+G`       | Stop the currently running agent                            |
| `/model`               | Change orchestrator or worker models                        |
| `/rewind`              | Rewind to an earlier point in the conversation              |
| `/rewind-compose`      | Rewind to an earlier prompt and edit it in your `$EDITOR`   |
| `/themes`              | Change the TUI theme                                        |
| `/compose`             | Draft a longer instruction in your `$EDITOR`                |
| `/status`              | Explain every segment of the footer, and how they relate    |
| `Ctrl+C`               | Quit — press twice within ~2 seconds                        |
| `Ctrl+D`               | Quit — press twice; with a draft, deletes forward           |

The first press only arms the exit and shows `Press Ctrl+C again to exit`; on `Ctrl+C` it also stops an in-flight compaction, which leaves the conversation unchanged. `Ctrl+C` arms in every view, even with a draft in the box — only `Ctrl+D` stands down for a draft.

Sending a message while an agent is still working does not interrupt it. Late queues your message, and any tool call still pending is skipped rather than executed: the model receives a result saying that a new message arrived and takes priority, so it addresses yours first and then decides whether that tool call is still needed. This defers every pending tool call, not just subagent spawns. Your message is delivered at the next turn boundary, once the current response has finished, so the model's thinking always completes normally. To stop the agent outright instead, press `Esc` / `Ctrl+G`: that cancels the run and puts the queued text back in the input so you can resend it immediately.

Type `/` at any time to open the command picker (`Tab` fills in the highlighted command so you can add arguments, `Enter` runs it), and `@` anywhere in your prompt to pick a project file by name (fuzzy, `Tab`/`Enter` to insert; files ignored by `.gitignore`/`.llmignore` are not offered).

When Late creates subagents, each appears in its own tab while it works and disappears after completing its task.

Every finished tool call shows its outcome on the same row: `✓ +3 -1` for an edit, `✗ exit 1 · FAIL` for a failing command, `⊘ denied` for a call you refused. Click a row (or press `Ctrl+R` for all of them) to see the detail behind it: the diff of an edit, the output of a command, or a subagent's full report. Subagent tabs close when the subagent finishes, but its report stays reachable this way in the orchestrator's transcript.

Double-click any message to open its actions over a dimmed screen. **Copy** puts the full message on the clipboard as Markdown. **Copy code block** appears when you clicked inside a code block and copies just that block. **Rewind to here** (on your own prompts) removes that prompt and everything after it, and puts the prompt back in the input so you can edit and resend it, just like `/rewind`. Hover or use `↑`/`↓` to choose, click or `Enter` to run, `Esc` or a click outside to close.

---

## Message Timestamps

* `/timestamps` toggles quiet `HH:MM:SS` timestamps on transcript messages (bottom-right of your prompt card, right-aligned under each reply).
* The toggle persists to `config.json` (`show-timestamps`).

---

## Info Bar

* A single-line info row sits under the status bar (shown by default; `/infobar` toggles it). Left to right: the focused agent's endpoint host and model (`localhost:9931 · qwen3.5-4b`), the approval mode (`approval ask`, or `approval off` when running unsupervised), todo progress (`todos 3/7`), and the subagents that are running or waiting for your approval (shown only while there are any).
* On the right, `turn 1m42s` times the current turn: it starts when you send a message, runs while any agent is working, and freezes when they are all idle, so it keeps showing how long the last turn took until you send the next message.
* On a narrow terminal whole segments are dropped (the host first, then turn time, todos, subagents, approval) rather than cut in half; very long hosts and model names are clipped with an ellipsis.
* A third row sits under this one whenever it is shown: the compaction row, whose leading badge is one of `jev compacting...`, `jev ! no backend`, `jev ! fail-open`, `jev ! error`, `jev ! disarmed`, `jev shadow`, `jev enabled`, `jev off`, followed by the figures, joined by ` | ` (`! <reason>` while a fault is live, the scorer as `tsafe` / `router` / `gw` — with `offline`, `stale` and any unrecognised name printed verbatim — `-Nk/M` freed, `store N` / `retained <size>`, `runs N`, `frozen N`, `tripped N`, `cand N (P%)` with `, exp N`, `handoffs N`) and the right-aligned `thr <floor>, /compaction`. `/status` explains every entry on all three rows from inside the app, including what the context bar triggers and why one firing disarms it; the deep reference is [docs/jev-compaction.md](jev-compaction.md#compaction-status-in-the-footer).
* The toggle persists to `config.json` (`show-info-bar`).

---

## Todos Pane

* The todos pane shows the orchestrator's todo list on the right side of the transcript. It stays closed until the first todos are created and then opens by itself, once; the transcript narrows to make room. `/todos` toggles it at any time, and once you have toggled it yourself it never moves on its own.
* Set `"show-todo-pane": true` in `config.json` to start with it open, or `false` to keep it closed and never open it by itself.
* Terminals narrower than 85 columns keep it closed; if you widen the window later, a pane still waiting to open does so.
* Click inside the pane (or press `Ctrl+T`) to focus it for scrolling; a focused pane is highlighted and marked `[focused · esc to unfocus]`. `Esc` or a click anywhere outside releases focus, and so does the first printable key you type, which still lands in the input, so the pane never swallows your typing.

---

## Context Compaction

Late can keep oversized tool outputs out of the orchestrator's context. The port follows [jev-compaction](https://github.com/Waxmell114514/jev-compaction) (MIT) and its staged shadow → enabled rollout. Pick a stage with `--compaction-mode` (or `compaction-mode` in `config.json`):

* `off` — no scoring, no logging.
* `shadow` (default) — tool outputs are segmented and Jev-scored, and what *would* be elided is recorded to the shadow log (`~/.local/share/late/compaction-shadow.jsonl`). No behavior change.
* `enabled` — tool outputs over 4000 characters are segmented and Jev-scored; low-scoring segments are elided into `[[elided …]]` pointers. The `expand` tool retrieves the original text on demand.

Scoring is fail-open: any backend error keeps the original tool output. Segments scoring strictly below the elision threshold are elided. That threshold resolves as: explicit `-compaction-threshold` flag > `compaction-threshold` in `config.json` (valid range (0,1]) > the default `0.35`. Don't confuse the three similarly named knobs: `compaction-threshold` is the per-segment SCORE cutoff, `compaction-threshold-percent` is a context-usage percentage the config parses and validates (default 80) but nothing currently consumes — the info bar derives headroom straight from real context usage, so setting it changes nothing yet — and `jev-autocompact-percent` sets the context level that fires the auto-trigger. A separate set of four percentage knobs all read that same context window and answer four different questions, so keep them straight: `jev-autocompact-percent` is **when to compact**, `compaction-handoff-percent` (default 80, valid 50–90) is **when to hand off** — above it pre-flight compaction runs, and a subagent that still cannot get below it stops compacting and hands its work back to the orchestrator, `compaction-pressure-percent` (default 80) is **when the cache guard stops refusing** — the optional `compaction-cache-guard` declines a proactive pass whose cache break would not break even, until usage reaches this level — and `compaction-min-freed-percent` (default 12, valid 1–50) is **when compacting stops being worth it**: a pass that rewrites history breaks the frozen prompt-cache prefix, so the next request is a full re-prefill at cache-write prices, and a pass that reclaimed less than that share of the window cannot pay back what it just cost. Below it nothing further is paid for — no second pass, no retried request: a subagent hands off, the root stops issuing doomed requests and says which fraction it refused to chase, and `1` restores the old "any savings earns a retry".

The scorer is keep-biased by design, so real scores on dense, code-heavy sessions cluster well above the default — 0.4–0.9 is normal for good content. If a compaction run "saved only a handful of tokens", that is usually the threshold, not a broken scorer: see the 413 playbook below for how to pick a better one from your own shadow log.

### Scoring backends and API keys

The scores come from the System One decisions service (Jev), reachable through one of three backends. Each backend finds its API key in the same two places, env var first, key file second:

| Backend (`JEV_API`) | Env var (wins) | Key file (fallback) | Endpoint |
| --- | --- | --- | --- |
| `typesafe` — hosted Jev | `TYPESAFE_API_KEY` | `~/.config/late/compaction-typesafe.key` | `https://api.typesafe.ai/v1/systemone` |
| `openrouter` — Jev via OpenRouter | `OPENROUTER_API_KEY` | `~/.config/late/compaction-openrouter.key` | `https://openrouter.ai/api/alpha/decisions` |
| `gateway` — local shim | `JEV_GATEWAY_API_KEY` | `~/.config/late/compaction-gateway.key` | your own URL from `JEV_GATEWAY_URL` (see the jev-gateway section below) |

Selection: `JEV_API=<name>` names the backend explicitly; with it unset, auto-detection tries `typesafe` → `openrouter` → `gateway` in that order and picks the first one that is fully configured (a key, and for the gateway also a URL). Key files are one-line files — surrounding whitespace is trimmed, so `printf '%s' "$KEY" > ~/.config/late/compaction-typesafe.key && chmod 600 ~/.config/late/compaction-typesafe.key` is the persistent setup; nothing else needs to be configured. If no backend resolves, the warning quotes the tailored error — the backend name, the env var, and the absolute key-file path that were consulted — and the staged rollout degrades safely: `enabled` warns and falls back to `shadow` (relocation without a scorer would fail open on every oversized output anyway), and `shadow` warns and simply logs nothing new.

A set `compaction-backend` in `config.json` (value `"offline"`, the deterministic demo scorer) **wins over this whole env path** — if your key is configured but nothing ever reaches the network, that entry is the usual culprit. Verify any backend wiring with `late -check-compaction`: it resolves the backend exactly like a real session and the first failing stage names what broke (missing key, bad key, unreachable endpoint).

**Pin a version.** Each backend sends its own compiled-in id (`jev-latest`, or `~typesafe/jev-latest` on OpenRouter), which tracks whatever upstream currently calls latest. `compaction-model` in `config.json` — or `JEV_MODEL` in the environment, with `config.json` winning — replaces it so you can hold the scorer to an LTS channel and keep a newer model from changing how it answers under a tuned threshold. The id is sent exactly as written (no prefix composed, nothing lowercased); leave it empty for the backend's own id. It is applied at startup next to the backend, so a change needs a restart — which is why `/compaction` shows the "scorer model" row read-only. A wrong id cannot mis-compact: the provider rejects it, fail-open keeps every segment, and the footer says why; `late -check-compaction` prints the id in force, ending `(pinned by config.json compaction-model)` or `(pinned by JEV_MODEL)`.

### If you hit 413 / context too large

A provider that caps the request body (many proxies reject bodies over ~2 MB) answers every turn with `API error (413)` — Late renders it as *"request body exceeds this provider's limit (413): compact the context with /jev-compact-context (consider raising compaction-threshold in config.json) or start a new session with /new"*. With `compaction-mode: enabled`, the TUI also automatically runs ONE recovery compaction pass (never a loop — at most once per conversation, until `/new`). Work through this playbook:

1. **Measure first**: `late -replay-shadow=0.35,0.5,0.65,0.8` re-decides your existing shadow log at each threshold (read-only, no scorer round trips) and prints the kept/relocated/tokens-saved/still-missed table per threshold, so you can see which cutoff would actually free the space you need.
2. **Set the threshold**: put the winning value in `config.json` as `"compaction-threshold": 0.65` (or pass `-compaction-threshold=0.65` for a single run) and restart `late`. If you have worked long enough to have expanded pointers or recall hits in your log, prefer `late -calibrate-compaction` for this step — it fits the threshold to what you actually went back for, per tool, instead of a single global guess.
3. **If nothing relocates even at a high threshold**, the session is genuinely dense: start a new session with `/new` and re-seed only the context that matters.

### Pointers and the record store

An elided run of segments is replaced by one pointer line standing exactly where the run stood:

```
[[elided id=r:1a2b3c4d lines=12-18 tokens=214 "first line of the elided run, cut at 120 chars…"]]
```

* `id` is content-addressed: the first 8 hex chars of a SHA-256 of the run text, so the same run always maps to the same id and the same record (re-compacting identical text never duplicates records).
* `lines` is the run's 1-based line range in the original output, `tokens` its token count, and the quoted summary is a 120-char preview so the agent can decide whether the `expand` tool is worth calling.

Under `compaction-mode: enabled` the originals are persisted to an append-only JSONL store at `~/.local/share/late/compaction-store.jsonl`, so pointers saved into a session history still resolve — and `expand` still works — after `late` exits. If the store cannot be opened, compaction degrades to in-memory (with a warning): the session keeps working, only cross-restart pointer resolution is lost. Profiling also labels every stored record with a lifetime (`turn`, `task`, `session`, `permanent`); the store's `Purge` evicts turn records behind the current turn and task records of a named task — session and permanent records are never touched, and each eviction appends a tombstone line so the purge replays on the next load.

Enabled mode also registers a second retrieval tool, `recall`: where `expand` needs the exact pointer id, `recall` finds stored output from a loose description ("the traceback from when the date tests failed"), optionally narrowed by a name it mentions, what kind of output it was (`type`) or what it was for (`role`). It shortlists lexically (BM25 over the store), reranks the candidates with the scorer against your query, and returns original text — whole records while they fit the budget, budgeted excerpts around the matching lines otherwise (each excerpt advertises the record id so `expand` can fetch the rest). Finally, the pipeline tracks supersession from what the agent *did*: when a later command reruns an earlier one, re-reads the same lines, or writes a file an earlier output showed, the affected originals are flagged — `expand` and `recall` prepend a "possibly out of date" note above the text so a current copy can win.

### Gate safety knobs

The elide decision runs through the reference pipeline's gate (defaults mirror `pipeline.py`):

* `compaction-max-elide-percent` (default `70`, range 1–100) — the tripwire: when the scorer wants to elide more than this share of a tool output's tokens, it is distrusted and NOTHING is elided for that output (recorded in the result and the shadow log).
* `compaction-protected-floor` (default `5`, range 1–100) — stacktrace and diff segments are only elided below this score, whatever the normal threshold: a dropped hunk or trace silently corrupts everything built on top of it.
* The token min-gate (fixed 400 tokens) skips scoring entirely for outputs below the floor — the round trip costs more than any possible elision saves.

### Preflight and replay (`-check-compaction`, `-replay-shadow`)

```bash
late -check-compaction            # three-stage preflight against the resolved backend
late -replay-shadow=0.10,0.35,0.50   # replay the shadow log at other thresholds
```

* `-check-compaction` runs the three stages the reference `check.py` runs — (1) decisions answers parse, (2) the gate actually relocates something from a real ~2KB tool output, (3) a pointer expands back byte for byte — prints a per-stage report with latencies, and exits 0/1 without starting the TUI. Run it after configuring a backend and before trusting the feature; the first failing stage names what broke (bad key, malformed request, unreachable server).
* `-replay-shadow=<thresholds>` is read-only offline replay: it re-decides every logged score at each comma-separated threshold (no scorer round trips) and prints the kept/relocated/tokens-saved/still-missed table plus the false-negative rate, so you can pick the elision threshold from your own traffic instead of the default (see the 413 playbook above).

### Calibrating thresholds to what you actually used (`-calibrate-compaction`)

```bash
late -calibrate-compaction              # fit from the default shadow log
late -calibrate-compaction -calibrate-curve   # also print the per-group curves
```

The gate score is a prior; whether the agent later *needed* an output is observable — you expanded its pointer, or a recall returned it. `-calibrate-compaction` rebuilds (score, used) samples from the shadow log's decision lines plus its expand/hit outcome lines and, for each group (a tool like `tool:bash`, or a tool and segment kind like `tool:read/code`), picks the highest grid threshold that still elides at most `-calibrate-max-loss` (default 10%) of the segments that turned out to be used. Groups with fewer than `-calibrate-min-used` (default 10) used samples inherit their parent's threshold, so thin groups never get a threshold fitted to noise. The output is paste-ready `config.json`: a global `"compaction-threshold"` plus per-group `"compaction-thresholds"` overrides (only where they differ from the inherited value — every entry is a real finding). Read-only, like `-replay-shadow`; `-calibrate-samples=<file.jsonl>` fits an explicit sample file instead of the log.

### Offline demo (`compaction-backend: "offline"`)

```json
{
  "compaction-mode": "enabled",
  "compaction-backend": "offline"
}
```

`compaction-backend: "offline"` swaps the System One scoring backend for a deterministic local scripted scorer: scores are a SHA-256 of the task and segment text mapped into [0,1), so the whole flow — shadow scoring, the gate, pointers, `expand`, `/jev-compact-context`, `-check-compaction` — runs with NO API key, NO network, and identical results every run. It exists for demos and tests only: the scores measure nothing about essentialness, so never ship it as a default (the value wins over `JEV_API`/auto-detection when set, and `-check-compaction` passes by construction on this backend).

### Local-model scoring (`JEV_API=gateway` + the jev-gateway shim)

The hosted System One endpoint is a closed model. To run the real scoring flow on open weights instead, the repo ships `tools/jev-gateway` — a small local server that speaks the decisions protocol and answers it with a local chat model (llama.cpp, vLLM, or any OpenAI-compatible server) via constrained yes/no decoding: the noul is a softmax over the two token logprobs, not a self-reported number. Reasoning-style servers are handled too (the shim asks every chat call to answer without thinking; details in [jev-compaction.md](jev-compaction.md)). Build it and wire it with environment only (no config value exists for `gateway` on purpose):

```bash
(cd tools/jev-gateway && go build -o bin/jev-gateway .)
bin/jev-gateway --chat-model qwen3-coder &          # loopback 127.0.0.1:8788
export JEV_API=gateway
export JEV_GATEWAY_URL=http://127.0.0.1:8788/v1/systemone
export JEV_GATEWAY_API_KEY=anything                  # must match --api-key if set
late -check-compaction                               # protocol health through the shim
```

Operating loop after wiring: run `compaction-mode: shadow` for a while and inspect the score spread in the shadow log (a pileup at one value means the server gives no usable logprobs — the shim logs that at startup; switch `--mode json` or fix the server), then `-check-compaction`, then `enabled` at a conservative threshold, and once expands/recall outcomes accumulate, `-calibrate-compaction` refits thresholds to observed use — the fitter is model-agnostic by construction, which is what makes a local brain viable. Degradation is fail-open throughout: the shim answers partial batches within its deadline, and every failure path ends in "keep the segment". See `tools/jev-gateway/README.md` for the step-by-step walkthrough, flags, the degraded-path matrix, and the calibration notes.

Inside a `late-podman` container the trio — plus `JEV_MODEL`, the scorer-model pin — is forwarded automatically (like `OPENAI_BASE_URL`), and the run shares the host network, so a loopback shim on the same machine is reachable; with a remote Podman service, `127.0.0.1` means the service host — `late-podman` warns, and the shim (or your chat server) has to live there.

### Full-History Compaction (`/jev-compact-context`)

`/jev-compact-context` in the TUI compacts the whole conversation, not just tool outputs: every message after a frozen prefix (the first quarter of the history, so the system prompt and earliest exchanges stay byte-identical for prompt caching) is segmented and Jev-scored against the ongoing task. Low-scoring segments are replaced in place with `[[elided …]]` pointer lines and their originals move to the store, where the `expand` tool retrieves them on demand; user messages are never compacted. The command requires `compaction-mode` ≠ `off`; under `shadow` it runs report-only, showing what a real run would save without touching history.

The frozen prefix is append-only across runs AND restarts: every completed run advances a persisted high-water mark (session meta `CompactionHighWater`), and messages below the mark are never re-scored or rewritten — resumed sessions never spend tokens re-compacting what an earlier run already froze. A run that would mutate a message below the mark fails loudly instead of corrupting the cache anchor. Pointer-bearing messages are final (never re-scored, never nested).

### Auto-Compaction (`jev-autocompact`)

```json
{
  "jev-autocompact": true,
  "jev-autocompact-percent": 99
}
```

* `jev-autocompact` (bool, default `false`) — when enabled and the context usage crosses the percent, the same compaction runs automatically.
* `jev-autocompact-percent` (default `99`, valid range 1–100) — the context-usage percentage that fires it. The trigger runs once per crossing and re-arms after compaction shrinks usage back down (or when `/new` starts a fresh conversation).
* A run that reclaimed less than `compaction-min-freed-percent` of the window does **not** earn another one: the status line names the saved tokens, the window and the floor, the transcript prints the pass, and the trigger is left disarmed — it re-arms only once usage falls back below (percent − 9)% or on `/new`, rather than immediately re-firing a walk that just proved it was not worth its prompt-cache break.

### Retrieved Context (`compaction-retrieval`)

```json
{
  "compaction-mode": "enabled",
  "compaction-retrieval": true
}
```

`compaction-retrieval` (bool, default `false`) turns on the read side of the compaction store: before every stream request, the store's per-record summaries are scored against the current task and the top matches (up to 5 records scoring ≥ 0.5, capped at a 24k-token digest budget) are appended to the END of the outgoing request as a "Retrieved context" block. That is the work area by construction — it never touches the frozen prefix, never lands in history, and never shows in the transcript, so it costs tokens only for the request that carries it and is re-scored fresh every turn. Each scored record is logged to the shadow log as a `kind=retrieve` decision (`injected`/`skipped`), so `-replay-shadow` tooling can audit what retrieval would have injected at other thresholds. The switch only does something under `compaction-mode: enabled` — that is the only mode whose record store ever fills (the resolver warns about the inert combinations) — and a scoring failure stages nothing for that turn rather than injecting unranked records.

> Credits: the scoring protocol, the gate, the pointer format, the shadow log, and the staged shadow → enabled rollout are a Go port of [jev-compaction](https://github.com/Waxmell114514/jev-compaction) (MIT). The offline scripted scorer mirrors that repo's testing.py demo, which drives the same flow against a scripted stand-in scorer with no backend.

---

## Terminal Display

**Windows:** If text looks garbled, overlaps, or leaves bits of old lines behind, update Windows Terminal. Versions older than 1.22 use an outdated console layer (ConPTY) that draws Late's screen incorrectly; updating to 1.22 or newer fixes it ([#162](https://github.com/mlhher/late-cli/issues/162)).

**VTE terminals (Ptyxis, GNOME Terminal, etc.):** These terminals can paint parts of Late's screen in their own background color instead of Late's. Late detects them and corrects this automatically. If detection fails, for example over SSH, start Late with `--vte-compat on`.

---

## Tool Approval

Potentially destructive commands and file changes require approval unless you have already granted permission for that scope.

When prompted, you can approve:

* once;
* for the current session;
* for the current project;
* globally.

The prompt shows what is about to happen: the command and its working directory for shell commands, and a line-by-line diff (with line numbers) for file edits and writes. It also lists exactly what `s`, `p` and `g` would trust beyond this one call, for example `go test (flags: -race)`.

To deny, press `n`. To deny *and tell the agent why*, type your reply and press `Enter`: the agent receives it together with the denial and can change course instead of guessing.

Read-only operations are generally handled automatically.

Approvals decay over time rather than becoming permanent trust forever.

---

## Run Fully Autonomously with Podman

For unattended work, large refactors, or overnight runs, use `late-podman`.

It runs Late inside an isolated rootless Podman container rather than giving the agent unrestricted access to your host.

From inside your project run:

```bash
late-podman
```

Late automatically looks for container configuration in the project, including `.devcontainer/devcontainer.json`. For an example check Late's own [devcontainer.json](../.devcontainer/devcontainer.json).

You can also specify an image explicitly:

```bash
late-podman --image your-development-image
```

Arguments after `--` are forwarded to Late:

```bash
late-podman -- --continue
```

Your current workspace is mounted read-write at `/workspace`. Late keeps its own session and cache volumes, forwards your SSH agent when available, and mounts your Late configuration read-only if present. Your host home directory and container socket are not exposed by default.

To customize Late's `config.json` inside Podman differently from your host setup (for example, different model URLs, `permission-mode`, `max_async_subagents`, or `compaction-mode`) while keeping other files in `~/.config/late` (skills, plugins, `mcp_config.json`, keys) available, `late-podman` resolves a container-specific config file in this order:

1. `--config FILE`
2. `LATE_PODMAN_CONFIG`
3. `.late/podman-config.json` (project-local)
4. `~/.config/late/podman-config.json` (user-level; honors `XDG_CONFIG_HOME`)
5. Fallback: `~/.config/late/config.json`

```bash
late-podman --config ~/.config/late/podman-config.json
```

> **Note:** `late-podman` requires Linux with Podman installed. Includes additional SELinux support. Works out of the box with Silverblue and Universal Blue images.

> **Note:** Devcontainer configurations may declare additional mounts. Late respects those when constructing the container.

When `late-podman` talks to a remote Podman service it copies your workspace instead of mounting it. The copy in is a mirror, so a file you delete here is deleted there too. The copy back only adds and overwrites, so a file the run deletes inside the container is still on your disk afterwards. `late-podman` prints every such path at the end of the run and also writes the list to `.late/podman/deleted-in-session.txt`; it applies nothing itself, so you read the list and either delete the paths or keep them. A directory the run removed is listed once, as the directory, and paths your `.gitignore` already covers are left out of the list. Set `LATE_PODMAN_NO_DELETE_REPORT` to skip the report entirely. A local `podman` installation needs none of this, because your workspace is bind-mounted and a deletion is applied immediately. Note that a `git` command inside the container records the deletion in the repository that comes back with the workspace, so `git status` can look clean while the files are still there.

---

## Start with a Prompt

For scripts or unattended workflows:

```bash
late --prompt "Run the test suite, diagnose the failures, and fix them."
```

If using `late-podman`:

```bash
late-podman -- --prompt "Refactor this package and verify all tests."
```

---

## Resume Previous Work

Late automatically saves sessions.

Resume the most recently updated session, no matter which project it belongs to:

```bash
late --continue
```

Resume the most recently updated session for the **current project**. The project is resolved as the git repository root containing your working directory (falling back to the working directory itself outside a repository), so this also works from inside a subdirectory:

```bash
late --continue-project
```

The two flags are mutually exclusive: pass at most one. Sessions from other projects — or ones created before the project directory was recorded — can be found with `late session list` (use `-v` to see each session's project folder) and resumed with `late session load <id>`:

```bash
late session list -v
late session load <id>
```

---

## MCP Integration

Late supports the Model Context Protocol (MCP) to let you bring your own external tools. Add your MCP servers to one of the following locations:

* **Linux:** `~/.config/late/mcp_config.json`
* **macOS:** `~/Library/Application Support/late/mcp_config.json`
* **Windows:** `%APPDATA%\late\mcp_config.json`
* **Project-local:** `.late/mcp_config.json`

```json
{
  "mcpServers": {
    "my-server": {
      "command": "npx",
      "args": ["-y", "my-mcp-server"]
    }
  }
}
```

---

## Agent Skills

[Skills](https://agentskills.io/) are reusable sets of markdown instructions. They are discovered automatically from:

* **Linux:** `~/.config/late/skills/`
* **macOS:** `~/Library/Application Support/late/skills/`
* **Windows:** `%APPDATA%\late\skills\`
* **Project-local:** `.late/skills/`

No setup required. Just drop your skills into the respective folders, and Late will automatically load them.

---

## Plugins

Plugins bundle **skills**, **slash commands**, **MCP servers**, **hooks**, **themes**, and **inline tools** into one installable unit.

You can find the default registry at https://github.com/mlhher/late-plugins.

```bash
# Install from the default registry or npm fallback
late plugin install notify-tool-approval

# Install from a Git repo
late plugin install https://github.com/you/late-plugin.git

# Install from a local path for development
late plugin install ./my-plugin
```

For plugin development and manifest formatting, see the [Plugin SDK](plugin-sdk.md).

---

## File Exclusions

Late's native search tool respects your project's `.gitignore` automatically, saving LLM context by excluding vendor and build directories. 

You can also create an `.llmignore` file alongside your `.gitignore` to specifically hide files from the agent (e.g., secrets, large binaries, test fixtures, or generated code) without affecting your git tracking.

---


## Stream Retries

Transient LLM API failures are retried automatically, so a flaky gateway rarely interrupts a run:

* Transport errors — connection refused/reset, timeouts, and mid-stream disconnects (the server accepted the request, then the body died) — are retried.
* HTTP 408, 429, and 5xx responses are retried; HTTP 400 gets a few quick retries.
* Each retry waits a jittered exponential backoff (500 ms base, capped at 30 s). A server `Retry-After` header is honored as a floor, capped at 5 minutes.
* Failures that retrying cannot fix fail fast: TLS/certificate errors, unsupported URL schemes, and plain HTTP on an HTTPS endpoint.

The retry budget is resolved as CLI flag > environment variable > built-in default:

* `--max-stream-retries <n>` — maximum retries per stream call (default: 10)
* `LATE_MAX_STREAM_RETRIES` — environment variable, used when the flag is not passed

Setting `0` (or a negative value) disables stream retrying entirely. Run `late -h` to see all flags.

## Loop Detection

Small or poorly-sampled models sometimes get stuck issuing the same tool call forever. Late watches each turn's tool calls **and their results**:

* If the last N turns are identical (same calls, same output), or alternate between two identical turns (A, B, A, B, …), Late injects a one-time warning telling the model to change approach or ask you.
* If the model keeps repeating after the warning, the run stops with an error saying the model kept repeating the same tool calls. Your session is intact; send a new message to continue.
* Any change in a call or its output counts as progress and resets the detector, so re-running a build after an edit is never flagged.

The threshold N is resolved as CLI flag > environment variable > built-in default:

* `--loop-threshold <n>` — identical turns in a row before warning (default: 5)
* `LATE_LOOP_THRESHOLD` — environment variable, used when the flag is not passed

Setting `0` (or a negative value) disables loop detection.

**If your local model loops often**, check the server settings first, since they are the usual cause:

* **Temperature too low.** Very low values (e.g. 0.1) make loops likely, especially on MoE models. Use the model's recommended sampling (e.g. Qwen: temp 0.6–1.0, top-p 0.95, top-k 20).
* **Context shifting / "Truncate Middle".** Silently dropping context confuses the model. Prefer "stop at limit" and a larger context.
* **No KV-cache quantization.** Q8 (or Q4) KV cache lets you fit a much larger context in the same VRAM.

For non-coding use (specifically with a custom system prompt), you may also want to look at [Minh Nhat Nguyen et al., ICLR 2025: Turning Up the Heat: Min-p Sampling for Creative and Coherent LLM Outputs](https://arxiv.org/abs/2407.01082) for guidance on sampling settings.

---

## Common Flags

| Flag | Description |
| --- | --- |
| `--help` | Show all flags and commands |
| `--version` | Show version information |
| `--continue` | Resume the latest session, regardless of project directory |
| `--continue-project` | Resume the latest session in the current project (git repo root of the working directory; falls back to the working directory outside a repo) |
| `--prompt "..."` | Start the agent immediately with the given prompt |
| `--suppress-thinking-words` | Apply a default Logit bias map of overthinking words (`llama.cpp` only) |
| `--logit-bias` and `--subagent-logit-bias` | Manually set the logit biases for specific models (`llama.cpp` only) |
| `--gemma-thinking` | Inject thinking tokens for Gemma 4 models |
| `--subagent-max-turns <n>` | Set max turns per subagent (default: 500) |
| `--append-system-prompt "..."` | Append text to the system prompt (e.g. further instructions) |
| `--enable-images` | Treat models as supporting images (for non llama.cpp servers) |
| `--save-subagent-histories` | Persist subagent conversation histories to disk |
| `--max-async-subagents <n>` | Max subagents running at the same time (default: 1). Env: `LATE_MAX_ASYNC_SUBAGENTS` |
| `--auto-switch-view-on-spawn` | Focus a newly spawned subagent's view automatically instead of pressing TAB (default: off; persist via `auto_switch_view_on_spawn` in `config.json`) |
| `--limit-orchestrator-as-planner` | Limit the root orchestrator to planner-only tools (plan, todo, skills, `spawn_subagent`); subagents keep the full toolset (default: off) |
| `--max-stream-retries <n>` | Max retries per LLM stream call with jittered exponential backoff (default: 10); `0` disables stream retrying. Env: `LATE_MAX_STREAM_RETRIES` |
| `--loop-threshold <n>` | Warn, then stop, after this many identical tool-call turns in a row (default: 5); `0` disables. Env: `LATE_LOOP_THRESHOLD` |
| `--ask-for-user-approval` | Require user approval for dangerous commands (default; overrides `config.json` `permission-mode`) |
| `--i-promise-i-have-backups-and-will-not-file-issues`, `--yolo` | Run every tool without user confirmation (overrides `config.json` `permission-mode`) |

The two permission flags above are mutually exclusive: pass at most one of `--ask-for-user-approval` or `--i-promise-i-have-backups-and-will-not-file-issues` (alias `--yolo`).

