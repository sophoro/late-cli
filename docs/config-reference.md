# config.json Reference

The complete reference for Late's `config.json`: every accepted key, its type,
its default, the CLI flag it mirrors where one exists, and what it does. Every
key below is kept honest against the `Config` and `ModelSetting` structs in
`internal/config/config.go` by a reflection test
(`internal/config/docs_test.go`).

For a guided setup read the [Quickstart](quickstart.md) first; this page is the
exhaustive key reference.

## File location

| Platform | Path |
| --- | --- |
| macOS | `~/Library/Application Support/late/config.json` |
| Linux | `~/.config/late/config.json` (honors `XDG_CONFIG_HOME`) |
| Windows | `%APPDATA%\late\config.json` |

A missing file is not an error: on first run Late writes a default config that
enables every built-in tool. The file and its directory are permission-hardened
to `0600` / `0700` on every load. Config entries use snake_case for the
provider/tool names and kebab-case for the newer per-model, supervision, and
compaction entries — both spellings are exactly as listed below.

## Precedence

For every CLI-equivalent entry the resolution is:

> **explicitly passed flag > config.json > built-in default**

A flag that was not passed never wins: Late records which flags were
explicitly passed (`flag.Visit`) and defers to the config entry otherwise.

Layered exceptions to that order:

* Provider settings — the environment overrides config when set:
  `OPENAI_BASE_URL`, `OPENAI_API_KEY`, `OPENAI_MODEL`,
  `LATE_SUBAGENT_BASE_URL`, `LATE_SUBAGENT_API_KEY`, `LATE_SUBAGENT_MODEL`.
  Within config, `late_subagent_*` wins over the legacy `subagent_*` entries,
  which win over the main `openai_*` values.
* `theme` — `--theme` flag > `LATE_THEME` env > config > bundled base theme.
* `max_async_subagents` — `--max-async-subagents` flag > `LATE_MAX_ASYNC_SUBAGENTS` env > config > default.
* The three subagent stall controls — `LATE_SUBAGENT_STALL_NOTICE_SECONDS` / `LATE_SUBAGENT_STALL_TIMEOUT_SECONDS` / `LATE_SUBAGENT_TOOL_STALL_TIMEOUT_SECONDS` env > config > default. There is no CLI flag for these. `0` turns a control off from either source: `0` in config.json means off permanently, `0` in the env var means off for that run and re-arms whatever the file says when it is unset. An env value that is not a number or is negative is ignored and the config value wins (never a silent `0`); a negative config value falls back to the default.
* The three `permission-mode` flags are mutually exclusive: pass at most one.
* `compaction-backend` — a set config value WINS over the `JEV_API` env-based
  backend resolution; env is only consulted when the entry is absent. That
  env path (`JEV_API` plus the per-backend key vars `TYPESAFE_API_KEY`,
  `OPENROUTER_API_KEY`, `JEV_GATEWAY_API_KEY` — each also readable from
  `~/.config/late/compaction-<backend>.key`) is how the hosted Jev backends
  and the local jev-gateway shim are selected and keyed; see the quickstart's
  "Scoring backends and API keys".
* `compaction-model` — the same shape one key over: a set config value WINS
  over the `JEV_MODEL` env var, which is only consulted when the entry is
  absent. An invalid pin warns and is ignored, so the resolved backend's
  compiled-in id is sent (never a model nobody chose). Like the backend, it is
  read once at startup, so changing it needs a restart.
* Booleans are plain JSON booleans here: `true`, `false`, or absent.

## Strict parsing

Late prefers a located error over silently accepting a typo'd config:

* **Syntax errors** abort startup with the decoder's message.
* **Wrong-typed values are fatal** — a string where a number is required
  aborts startup with the decoder's error, and no TUI is launched. When
  `config.json` exists but cannot be read or parsed, the run proceeds on
  degraded defaults and refuses to persist them over your file.
* **Unknown top-level keys are ignored** — the decoder skips them, so a typo
  at the top level silently does nothing; it also takes no effect, which is
  why this reference exists.
* **Unknown keys inside `models[]` entries are fatal and located** — every
  entry's keys are validated against the known set (`id`, `url`, `key`,
  `model`, `context-size-tokens`, `jev-autocompact-percent`), reporting an
  unknown key with its 1-based line and column, the entry's name (its `id`,
  else its `model`), and a did-you-mean suggestion when a known key is within
  edit distance 3:

  ```
  error in /Users/u/Library/Application Support/late/config.json at line 6, column 7: models[local] entry "urll" is not a valid entry key. Did you mean "url"?
  ```

  ```
  error in /Users/u/Library/Application Support/late/config.json at line 12, column 7: models[frontier] entry "jev-autocompact_percent" is not a valid entry key. Did you mean "jev-autocompact-percent"?
  ```

* **Permission problems** on the config file or its directory are surfaced at
  startup.
* **Value-range problems only warn** — a value that parses but is out of range
  (e.g. `compaction-threshold-percent: 400`, a `jev-autocompact-percent` of
  `0.5`, an invalid `permission-mode` or `compaction-mode`) prints one
  `Warning:` line at startup and falls back to that setting's default; it
  never aborts startup.

Boolean entries are plain JSON `true`/`false` — no other spellings are
accepted.

## Examples

### Minimal starter

```json
{
  "models": [
    {
      "id": "local",
      "url": "http://localhost:9931",
      "key": "",
      "model": "qwen3.6-35b-a3b"
    }
  ]
}
```

### Fuller example

The compaction block (score cutoff, context percentages, gate knobs, offline
backend, auto-compaction, retrieval) plus the provider block. Note that
`"compaction-backend": "offline"` selects the deterministic scripted scorer for
demos and tests — no API key, no network — and must never become a production
default. The `frontier` model entry carries a per-model
`jev-autocompact-percent` override: the agents routed to it auto-compact at
70% of their window while every other agent uses the global 99%; the `local`
entry declares its context window for a gateway that never advertises one.

```json
{
  "enabled_tools": {
    "read_file": true,
    "write_file": true,
    "target_edit": true,
    "bash": true
  },
  "permission-mode": "ask-for-user-approval",
  "models": [
    {
      "id": "frontier",
      "url": "https://api.deepseek.com",
      "key": "sk-your-key",
      "model": "deepseek-flash",
      "jev-autocompact-percent": 70
    },
    {
      "id": "local",
      "url": "http://localhost:9931",
      "key": "",
      "model": "qwen3.6-35b-a3b",
      "context-size-tokens": 32768
    }
  ],
  "agent_models": {
    "orchestrator": "frontier",
    "coder": "local"
  },
  "save_subagent_histories": true,

  "compaction-mode": "enabled",
  "compaction-threshold": 0.65,
  "compaction-threshold-percent": 80,
  "compaction-max-elide-percent": 70,
  "compaction-protected-floor": 5,
  "compaction-backend": "offline",
  "compaction-profile": true,
  "compaction-injection-threshold-percent": 80,
  "compaction-gate-on": "keep",
  "compaction-thresholds": { "tool:bash": 0.5, "tool:search_content/code": 0.2 },
  "jev-autocompact": true,
  "jev-autocompact-percent": 99,
  "compaction-retrieval": true
}
```

## Key reference

Types: `string`, `number`, `boolean`, `array`, `object`. "CLI flag" is the
equivalent flag where one exists; Go's flag package accepts one or two dashes
(`-flag` / `--flag`).

### Models and providers

| Key | Type | Default | CLI flag | Description |
| --- | --- | --- | --- | --- |
| `models` | array | `[]` | — | Model registry for `/model` and `agent_models`; each entry is `{id, url, key, model, context-size-tokens, jev-autocompact-percent}` (see the nested schema below). Create an entry with `late config add-model` and delete one with `late config remove-model` (both dry runs unless `--apply`) instead of editing the array by hand. |
| `agent_models` | object | `{}` | — | Maps agent roles (`orchestrator`, `researcher`, `coder`, …) to a `models` entry `id` (or, legacy, its model name); persisted by `/model`, and by `late config add-model --default` / `--for ROLE`. A value with no matching entry resolves to nothing and the role silently falls back to the global endpoint, so `late config remove-model` refuses such a route unless `--cascade` deletes it too. |
| `openai_base_url` | string | `http://localhost:9931` | — | Base URL of the main OpenAI-compatible API; `OPENAI_BASE_URL` env overrides when set. |
| `openai_api_key` | string | `""` | — | API key for the main provider; `OPENAI_API_KEY` env overrides when set. |
| `openai_model` | string | `""` | — | Main model id used when no `models`/`agent_models` routing applies; `OPENAI_MODEL` env overrides when set. |
| `context-size-tokens` | number | `0` | — | Single-model fallback for the per-entry `models[].context-size-tokens`: declares the model's context window for setups without `agent_models` routing (the orchestrator and the subagent share it). `0`/unset = unknown (auto-discovery only). |
| `late_subagent_base_url` | string | `""` (inherits main) | — | Dedicated subagent base URL; wins over the legacy `subagent_base_url`; `LATE_SUBAGENT_BASE_URL` env overrides when set. |
| `late_subagent_api_key` | string | `""` (inherits main) | — | Dedicated subagent API key; wins over the legacy `subagent_api_key`; `LATE_SUBAGENT_API_KEY` env overrides when set. |
| `late_subagent_model` | string | `""` (inherits main) | — | Dedicated subagent model; wins over the legacy `subagent_model`; `LATE_SUBAGENT_MODEL` env overrides when set. |

### Subagents

| Key | Type | Default | CLI flag | Description |
| --- | --- | --- | --- | --- |
| `save_subagent_histories` | boolean | `false` | `--save-subagent-histories` | Persist subagent conversation histories under `<sessions>/<session-id>/subagents/`. |
| `max_async_subagents` | number | `1` | `--max-async-subagents` | Maximum number of subagents running at the same time. `LATE_MAX_ASYNC_SUBAGENTS` env overrides the config value; the CLI flag wins over both. Values ≤ 0 fall back to the default. Above 1, `spawn_subagents` replaces `spawn_subagent` (unless disabled via `enabled_tools`). |
| `inference-slots` | number | `0` | — | How many concurrent slots the inference server exposes (e.g. `llama-server --parallel N`); no server endpoint reports it, so only you can state it. `0`/unset = unknown: nothing is checked and nothing else changes. When it is known and `max_async_subagents >= inference-slots`, startup prints one notice — children and the orchestrator share that server's KV-cache pool, so filling every slot raises the chance the orchestrator's cached prompt prefix is evicted and its next request re-prefills; leave one slot free (`max_async_subagents <= inference-slots-1`). `/cache` reports the measured reuse per request. |
| `auto_switch_view_on_spawn` | boolean | `false` | `--auto-switch-view-on-spawn` | Focus a newly spawned subagent's view automatically, no TAB press needed. When that subagent closes, the view returns to its parent. |
| `subagent_stall_notice_seconds` | number | `120` | — | How long a subagent may go with no sign of life before Late reports it as quiet. In config.json, `0` = off (never report) and the key being absent = the default `120`; a negative value falls back to the default. `LATE_SUBAGENT_STALL_NOTICE_SECONDS` overrides the config value, and `0` there turns it off for that run; an unparseable or negative env value is ignored so the config value wins. |
| `subagent_stall_timeout_seconds` | number | `900` | — | Silence while the subagent is waiting on the model before it is stopped automatically and the work it had already produced is returned to the parent. In config.json, `0` = off (never stop) and the key being absent = the default `900`; a negative value falls back to the default. `LATE_SUBAGENT_STALL_TIMEOUT_SECONDS` overrides the config value, and `0` there turns it off for that run; an unparseable or negative env value is ignored so the config value wins. A subagent waiting on your approval is never stopped, whatever this says. |
| `subagent_tool_stall_timeout_seconds` | number | `0` | — | The same ceiling for a subagent whose tool call is in flight and producing no output. Default `0` = off, because a silent long build (`make test`) is legitimate, so a positive value is an opt-in and `0` in config.json is how you opt back out for good. `LATE_SUBAGENT_TOOL_STALL_TIMEOUT_SECONDS` overrides the config value, `0` there included, for that run only; an unparseable or negative env value is ignored so the config value wins, and a negative config value falls back to the default. |

### Supervision and retries

| Key | Type | Default | CLI flag | Description |
| --- | --- | --- | --- | --- |
| `permission-mode` | string | `"ask-for-user-approval"` | `--ask-for-user-approval` / `--i-promise-i-have-backups-and-will-not-file-issues` (alias `--yolo`) | How dangerous commands are supervised: one of the two mode values, each also a CLI flag; the flags override config and are mutually exclusive. |

### Tools and output

| Key | Type | Default | CLI flag | Description |
| --- | --- | --- | --- | --- |
| `enabled_tools` | object | all built-in tools `true` | — | Per-tool switches (see the nested schema below); missing entries are filled from the defaults. |
| `enabled_external_tools` | object | `{}` | — | External binaries exposed as tools to the agent. Keys are tool names; values are a path (executable file or PATH-resolved binary) or an object `{"path": "...", "description": "..."}` (see the nested schema below). |
| `skills_dir` | string | `""` | — | Legacy entry, currently unused: skill discovery reads the platform skills directory (`~/.config/late/skills/` etc.) and project-local `.late/skills/`, not this value. |
| `theme` | string | `""` | `--theme` | Plugin theme id (`plugin:name` or bare name); precedence `--theme` > `LATE_THEME` env > this entry > bundled base; persisted by `/themes`. |
| `show-timestamps` | boolean | `false` | — | Show an `HH:MM:SS` timestamp on each transcript message (bottom-right of your prompt card, right-aligned under each reply); toggled and persisted by `/timestamps`. |
| `show-info-bar` | boolean | `true` | — | Show the single-line info bar below the status bar (model, approval mode, todo progress, running subagents, turn time); toggled and persisted by `/infobar`. Set to `false` to hide it. |
| `vte-compat` | string | `"auto"` | `--vte-compat` | Background fix for VTE terminals; `"auto"` detects them, `"on"`/`"off"` force it. Env: `LATE_VTE_COMPAT`. |
| `show-todo-pane` | boolean | unset | — | Unset: the todos side pane starts closed and opens by itself the first time todos are created. `true`: it starts open. `false`: it stays closed and never opens by itself. It stays closed on terminals narrower than 85 columns; `/todos` toggles it during a session. |

### Context compaction

`compaction-threshold`, `compaction-threshold-percent`, and
`jev-autocompact-percent` are three different knobs: a per-segment SCORE
cutoff, the context-usage level the info bar reports headroom for, and the
context-usage level that fires the auto-trigger.

| Key | Type | Default | CLI flag | Description |
| --- | --- | --- | --- | --- |
| `compaction-mode` | string | `"shadow"` | `--compaction-mode` | Staged rollout stage: `off` (no scoring), `shadow` (score + shadow log only, no behavior change), or `enabled` (also relocate low-scoring segments and register the `expand` tool); invalid values warn and fall back to `shadow`. |
| `subagent-compaction-mode` | string | unset (documented intent: `"enabled"`) | — | Compaction mode for subagents when it should differ from the root's: intended default `enabled` so a subagent gets real relocation while the root stays report-only. Unset means no split — every agent follows the resolved `compaction-mode`, so existing configs are unchanged; invalid values warn and fall back to the global mode. |
| `compaction-threshold` | number | `0.35` | `--compaction-threshold` | Elision score cutoff: segments scoring strictly below it are elided when `compaction-mode` is `enabled`; valid range (0,1]; out-of-range values warn and fall back. |
| `compaction-threshold-percent` | number | `80` | — | Context-usage percentage parsed and validated at startup (1-100 valid, `0` = default, anything else warns and falls back) but not yet consumed by any runtime behavior — the info bar reports headroom from real context usage; reserved for a future headroom display. |
| `compaction-max-elide-percent` | number | `70` | — | Elide-fraction tripwire: when the scorer wants to elide more than this share of an output's tokens it is distrusted and NOTHING is elided; 1-100 valid; cannot be fully disabled. |
| `compaction-protected-floor` | number | `5` | — | Score floor (as a percentage) under which protected segment kinds (stacktrace, diff) may be elided; at any higher score they are kept; 1-100 valid. |
| `compaction-backend` | string | `""` | — | Where scores come from; explicit values are `"offline"` (deterministic scripted scorer, demos/tests only) and `"stale"` (judge-free supersession + stale-after-edit compaction, zero scorer calls); a set value wins over `JEV_API`/auto-detection; an invalid value warns and falls back to env resolution. The local-model gateway is env-only by design (`JEV_API=gateway` + `JEV_GATEWAY_URL` + `JEV_GATEWAY_API_KEY`, see the quickstart's jev-gateway section) — there is no config value for it. |
| `compaction-model` | string | `""` | — | Pins the JEV decisions model id, sent VERBATIM to whichever backend resolves: no grammar is invented, no prefix is composed and nothing is lowercased, because this repo cannot know upstream's naming. `""` sends that backend's compiled-in id (`jev-latest` for typesafe/gateway, `~typesafe/jev-latest` for openrouter); a set value WINS over the `JEV_MODEL` env var. Restart to apply — the value is baked in at startup next to the backend, and the scorer is chosen once for the life of the process. A wrong id does not mis-compact: the provider rejects it, the fail-open contract keeps every segment, and the footer reports the reason — so vet a pin with `-check-compaction`, whose backend line then ends `(pinned by config.json compaction-model)`. It applies to the `gateway` backend too, where it is informational: the local shim answers from its own `--chat-model`. A value that is not one whitespace-free token of at most 128 characters warns and is ignored, sending the resolved backend's built-in id. |
| `compaction-degrade` | string | `"lossy"` | — | What compaction does when the scoring backend is unreachable: `"lossy"` keeps relocating on the built-in rules scorer (less accurate about what is safe to move, but it still frees space, so the agent keeps working, and the record store plus the `expand`/`recall` tools stay registered); `"off"` downgrades the run to `compaction-mode` `shadow` report-only, which frees nothing and usually ends in context exhaustion far from the cause. Invalid values warn and fall back to `"lossy"`. |
| `compaction-retrieval` | boolean | `false` | — | Read side of the record store: on each new user message, triggers a 2-stage proactive `recall` judged against that message and appends the verbatim `<recalled>` block to the request's work area (stable across inner tool turns); inert (warns) unless `compaction-mode` is `enabled`. |
| `compaction-profile` | boolean | `false` | — | Profile-at-admission: every scored segment also answers the injection/type/role/lifetime questions on the same request; stored records carry the aggregated profile plus extracted literal names, pointers say what they hide, and content flagged as instructing the agent (or refused by the scorer's firewall) is quarantined behind a warning pointer. Inert (warns) when `compaction-mode` is `off`. |
| `compaction-injection-threshold-percent` | number | `80` | — | Injection probability (percentage) at/above which a profiled segment is quarantined whatever its keep score; 1-100 valid, `0` = default, anything else warns and falls back. |
| `compaction-quarantine-rejected` | boolean | `true` | — | Also quarantine segments the scoring service refuses to READ (its 403 firewall verdict); `false` keeps refused content in place (its profile still fails open to keep). |
| `compaction-gate-on` | string | `"keep"` | — | What the elide threshold compares against while `compaction-profile` is on: `"keep"` or `"role:<name>"` (e.g. `"role:change_site"` keeps probable change sites); invalid values warn and fall back to `"keep"`. |
| `compaction-protected-roles` | array | `[]` | — | Profile role names whose segments are never elided (floor pinned to 0); quarantine still applies; unknown names are dropped with a warning. |
| `compaction-thresholds` | object | `{}` | — | Per-source elision cutoff overrides: keys `"tool:<name>"` or `"tool:<name>/<kind>"` (kinds: text, json, log, stacktrace, table, code, diff), values in (0,1]; the most specific key wins over `compaction-threshold`; malformed entries are dropped with a warning; applies to tool-output admission only, not the history walk. |
| `compaction-cache-guard` | boolean | `false` | — | Enable the cache break-even guard for proactive `jev-autocompact` runs (manual `/jev-compact-context` and emergency recovery bypass it): declines mid-session history mutations whose expected remaining-turn cache savings are smaller than the cache-write cost of re-caching the tail, unless `compaction-pressure-percent` is reached. |
| `compaction-cache-price-input` | number | `3.0` | — | Input token price (USD per million; only price ratios affect decisions) used when `compaction-cache-guard` is `true`. |
| `compaction-cache-price-read` | number | `0.3` | — | Cached-input read price (USD per million) used when `compaction-cache-guard` is `true`. |
| `compaction-cache-price-write` | number | `3.75` (`1.25×` input) | — | Cache-write price (USD per million) used when `compaction-cache-guard` is `true`; unset defaults to `1.25×` `compaction-cache-price-input` (set equal to input for `1.0×` providers or `2×` input for 1h TTL). |
| `compaction-pressure-percent` | number | `80` | — | Context-usage percentage (`1–100`) at or above which `compaction-cache-guard` is overridden and proactive auto-compaction proceeds unconditionally. |
| `jev-autocompact` | boolean | `false` | — | Run the full-history compaction (`/jev-compact-context` flow) automatically when context usage crosses `jev-autocompact-percent`. |
| `jev-autocompact-percent` | number | `99` | — | Context-usage percentage that fires the auto-trigger; 1-100 valid, `0` = default, anything else warns and falls back. Each `models[]` entry can override it for the agents routed to that model (see the `models` entries schema below). |
| `compaction-handoff-percent` | number | `80` | — | Context-usage percentage (`50–90`, `0` = default `80`) at which pre-flight compaction triggers and, if a subagent still cannot fit below it, initiates a no-tools handoff summarization turn before cleanly exiting to the orchestrator. Editable live in `/compaction`. |
| `compaction-min-freed-percent` | number | `12` | — | Smallest share of the context window (`1–50`, `0` = default `12`) a compaction pass must reclaim for another pass or a retried request to be worth its prompt-cache break. Below it the executor stops compacting: a subagent hands off at `compaction-handoff-percent` instead of running the aggressive stage, and the root stops issuing doomed requests (the TUI keeps `jev-autocompact` disarmed) rather than paying another re-prefill. `1` restores "any savings earns a retry". |
| `subagent-summary` | boolean | `true` | — | What a subagent close to its context ceiling does: unset or `true` lets it condense its own history and KEEP WORKING; `false` restores the terminating no-tools handoff turn (`compaction-handoff-percent`) that summarizes and exits. The default is on — it needs no configuration to work, so opt out rather than opt in. |
| `subagent-summary-percent` | number | `70` | — | Context-usage percentage (`40–90`, `0` = default `70`) at which that self-condensing pass runs; out-of-range values are clamped to the nearest end of the band instead of falling back. It sits under `compaction-handoff-percent` deliberately: the summariser request has to fit inside the window it is summarising, so condensing must start before the termination threshold, not at it. |
| `summary-model` | string | `""` | — | Model the condensing turns are sent to; `""` reuses the agent's own model. This is where a cheap model belongs — condensing re-reads the whole history inside a turn that is already the expensive one and only has to produce a faithful digest, not the next correct edit. It never changes which model does the actual work. |

### Legacy entries

| Key | Type | Default | CLI flag | Description |
| --- | --- | --- | --- | --- |
| `subagent_base_url` | string | `""` | — | Legacy subagent base URL; superseded by `late_subagent_base_url`, which wins when both are set. |
| `subagent_api_key` | string | `""` | — | Legacy subagent API key; superseded by `late_subagent_api_key`. |
| `subagent_model` | string | `""` | — | Legacy subagent model; superseded by `late_subagent_model`. |

## Nested schemas

### `models` entries

Each element of the `models` array is an object:

* `id` (string, optional) — stable identifier referenced by `agent_models` and
  the `/model` picker; omit it to fall back to the model name.
* `url` (string, required) — OpenAI-compatible base URL.
* `key` (string, required, may be `""`) — API key; local servers need none.
* `model` (string, required) — the model name the provider serves.
* `context-size-tokens` (number, optional, default `0` = unknown) — declares
  the model's context window in tokens for backends that never advertise it.
  llama.cpp is auto-discovered (the `/props` and `/v1/models` probes read
  `n_ctx`); generic OpenAI-compatible providers and truncating local gateways
  return nothing, which leaves the context size unknown and the predictive
  compaction heuristic dark. Set this to the model's real window (e.g.
  `32768`) and late behaves as if the backend had advertised it: the
  declared value OVERRIDES discovery (a probe result never clobbers it) and
  also back-fills when discovery finds nothing. Values `<= 0` are ignored.
* `jev-autocompact-percent` (number 1-100, optional, default = the global
  `jev-autocompact-percent`) — per-model override of the auto-compaction
  trigger: different models have different context sizes, so the percentage
  at which compaction should fire is a property of the model, not just of the
  installation. Resolution for any agent: its `agent_models`-routed model
  entry's value (when valid) > the global `jev-autocompact-percent` > `99`.
  Out-of-range values warn at startup and fall back to the global (the
  models[] key walk covers key names, not value ranges).

**What an endpoint serves.** `late config list-models --url URL` asks the
endpoint itself (`GET /v1/models`) and prints the ids it advertises, with
`owned_by` and the advertised context window when it publishes one; the picker
in `/model` fetches the same list next to the configured entries. A model the
endpoint serves needs no entry to be *listed*, but routing to it needs one —
`agent_models` resolves a value to a `models[]` entry by `id` first and by
`model` second, so a name with no entry resolves to nothing and the role
silently falls back to the global endpoint. Selecting such a model in `/model`,
or running `late config add-model`, creates the entry — and because the ids
come from a remote server, each one is sanitized first: control characters,
ANSI escape sequences and the quote/backslash set are dropped, and the result
is capped at 96 characters. Whitespace is KEPT — a run of it collapses to one
space and the ends are trimmed, so an advertised name keeps its spaces
(`Qwen3.8 Flash Next` stays `Qwen3.8 Flash Next`), because that exact string
is what goes back on the wire in the request's `model` field. An entry written
by an earlier build that stripped spaces keeps its mangled name (e.g.
`Qwen3.8FlashNext`) until the model is re-selected once in `/model`, which
writes the correct spaced name and re-points `agent_models`; late never
rewrites a config's model names on its own.

**The `id` a created entry gets.** When the name is free, the entry is written
with **no `id`**, so it is referenced by its `model` name — the same shape a
hand-written config uses. When another entry already answers that name and
describes the *same* `url` + `model`, that entry is updated in place and keeps
its position and id. When another entry answers the same name for a *different*
`url`, `late config add-model` refuses unless `--replace`, and the entry it
creates gets the first free `name-2`, `name-3`, … id so both stay reachable;
that suffixed id is what `agent_models` must then store, and it is what the
verb prints.

Unknown keys inside an entry are a fatal located error (see
[Strict parsing](#strict-parsing)) — the rule the decoder cannot apply at the
top level, enforced where the typed decode would silently drop a hand-edited
typo.

### `agent_models` values

Keys are agent roles (`orchestrator`, `researcher`, `coder`); values reference
a `models` entry by its `id` (preferred — providers exposing the same model
name stay distinguishable) or, for configs created before ids existed, by the
model name.

### `enabled_tools` entries

Keys are tool names, values booleans. Defaults (all `true`): `read_file`,
`write_file`, `target_edit`, `spawn_subagent`, `spawn_subagents` (legacy alias `batch_spawn_subagents` also disables it when `false`), `bash`, `search_content`,
`find_files`, `create_todos`, `list_todos`, `finish_todo`. Missing entries are
merged from the defaults on load. When `compaction-mode` is `enabled`, the
`expand` tool is additionally registered so elided originals stay retrievable.

### `enabled_external_tools` entries

Keys are tool names (sanitized to `[A-Za-z0-9_-]` at registration). Each value is one of two forms:

* `"gofmt"` (string) — the executable path, or a bare name resolved via `PATH`.
* `{"path": "./scripts/lint", "description": "Runs the project linter."}` (object) — `path` (string) as in the string form; `description` (string, optional) is shown to the model instead of the auto-generated `Execute the external binary ...` line, so the model knows what the tool does and which arguments it takes.

## Internal fields

The `Config` struct also carries fields with the `json:"-"` tag (e.g. the
degraded-load marker): they are never serialized and are **not** config.json
keys — using them as one is a no-op at load (unknown top-level keys are
ignored; unknown keys inside a `models[]` entry are fatal, see
[Strict parsing](#strict-parsing)).

## Project trust gate

This section is not a config.json reference: the trust gate is not a
`config.json` key. It is documented here because it changes what Late loads
at startup and lives in its own file in the same config directory.

### The problem

When Late is opened in a folder that contains a `.late` directory, that
directory holds project-local extensions — plugins, skills, subagents, MCP
servers, and approval allowlists. Loading them can execute arbitrary code
from that repository. Historically this happened automatically and without warning:
opening an untrusted checkout was enough to run whatever it shipped.

### The gate

On first opening a folder whose `.late` directory contains something
actionable (`plugins/`, `skills/`, `subagents/`, `mcp_config.json`,
`allowed_commands.json`, or `allowed_tools.json`), Late now shows a
full-screen security prompt **before** loading anything, offering:

* **Load and trust** — loads the project extensions and remembers the folder
  so it is never asked about again.
* **Safe mode** — ignores every `.late` source for this run: no project
  plugins, no project skills, no project subagents, no project MCP servers,
  no project-local approval allowlists. No project code is evaluated,
  injected, or applied.
* **Quit** — exits Late without loading anything.

Safe mode is the default selection. While safe mode is active the status bar
shows a `SAFE MODE` indicator for the whole session. Safe mode is
deliberately **not** remembered, so a safe-mode folder asks again next time;
use `--safe-mode` for repeatable or scripted use.

Trust is per folder. The one `.late` source read from outside the current
folder is the git repo root's `.late/subagents/`, so a repository's shared
subagents also work from its subfolders: those definitions load only when the
repo root itself is a trusted folder. Otherwise they are skipped with a
warning naming the root; open Late there once and trust it.

### The trust store file

Choosing "Load and trust" records the folder in
`trusted_folders.json` inside the config directory. The directory resolves
exactly as `config.json`'s does (the implementation reuses the same
resolution):

| Platform | Config directory |
| --- | --- |
| macOS | `~/Library/Application Support/late` |
| Linux | `~/.config/late` (honors `XDG_CONFIG_HOME`) |
| Windows | `%APPDATA%\late` |

The file looks like this:

```json
{
  "version": 1,
  "entries": [
    { "path": "/home/u/code/proj", "added_at": "2025-01-01T12:00:00Z" }
  ]
}
```

Notes:

* Paths are stored as canonical absolute paths with symlinks resolved, so
  aliased paths (for example `/tmp` resolving to `/private/tmp` on macOS) map
  to the same trusted folder.
* The file is written atomically with `0600` permissions, and its directory
  is `0700`.
* Trust is scoped to the directory Late was launched from, not to a git
  repository root, because all project-local lookups are working-directory
  relative.

### How to revoke

There is no in-app revocation yet. To stop trusting a folder, remove its
entry from `trusted_folders.json` (or delete the file).

### Flags

* `--safe-mode` — ignore every project-local `.late` source and never prompt.
  Mutually exclusive with `--trust-folder`.
* `--trust-folder` — mark the current folder as trusted, load `.late`
  normally, never prompt. Mutually exclusive with `--safe-mode`.

Non-interactive behaviour: when stdin is not a terminal and the folder is
untrusted, Late does not prompt; it defaults to safe mode and prints a
notice. This is a deliberate fail-closed default for CI and scripts.

### Caveat: `late-podman`

The `late-podman` shell launcher reads `.late/podman-image` and
`.late/devcontainer*.json` outside of the Go process, so this gate does not
cover it.
