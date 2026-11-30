# JEV Compaction — Configuration & Operations (fork hub)

This file is the single home for everything about configuring and operating
jev-compaction **on this fork**: backend selection and keys, the local
jev-gateway shim and the quirks learned running it, the shadow-log workflow,
and the fork-local gotchas. Protocol internals stay in
[architecture.md](architecture.md); flag and config surfaces in
[config-reference.md](config-reference.md) and `late -h`; the shim's own
detail in [../tools/jev-gateway/README.md](../tools/jev-gateway/README.md).
If a compaction decision is operational rather than design, it lives here.

## Backend resolution

Scores come from one "System One" backend. Resolution order
(`internal/compaction/providers.go`, pinned by `providers_test.go`):
config.json `compaction-backend: "offline"` wins outright; otherwise
`JEV_API` names a backend explicitly; otherwise auto-detection takes the
first **fully configured** of `typesafe → openrouter → gateway`.

| | `typesafe` | `openrouter` | `gateway` | `offline` |
| --- | --- | --- | --- | --- |
| URL | `https://api.typesafe.ai/v1/systemone` | `https://openrouter.ai/api/alpha/decisions` | `JEV_GATEWAY_URL` (any path) | local scripted scorer |
| Model sent | `jev-latest` | `~typesafe/jev-latest` | `jev-latest` | — |
| Key (env wins) | `TYPESAFE_API_KEY` / `~/.config/late/compaction-typesafe.key` | `OPENROUTER_API_KEY` / `compaction-openrouter.key` | `JEV_GATEWAY_API_KEY` / `compaction-gateway.key` | none |
| Role here | unused | **default** | local fallback | demos/tests only |

Key files are one-line files (whitespace trimmed):

```sh
printf '%s' 'sk-or-v1-…' > ~/.config/late/compaction-openrouter.key && chmod 600 ~/.config/late/compaction-openrouter.key
```

Nothing else needs configuring: with no `compaction-backend` in config.json
and `JEV_API` unset, the key file above resolves `openrouter` for every
session. Note the precedence: because `openrouter` outranks `gateway`, a
running shim is NOT used while an OpenRouter key exists.

### This fork's state (validated 2026-11-29)

- **Default: `openrouter`** (alpha endpoint). `late -check-compaction` →
  PASS 4/4: questions 3/3 in 397 ms, gate in 151 ms, expand byte-exact;
  ~$0.00015 per preflight run (billable to the OpenRouter account).
- **Fallback: the `gateway` shim** against the local model — one env trio
  per session, e.g.:
  ```sh
  JEV_API=gateway JEV_GATEWAY_URL=http://127.0.0.1:8788/v1/systemone \
  JEV_GATEWAY_API_KEY=local late …
  ```
  Measured on the same box: questions 1.8 s, gate 2.7 s (a chat model is an
  order of magnitude slower as a scorer — it is a brain, not a classifier).
- `compaction-mode` stays `shadow` + `compaction-profile: true` in
  config.json until thresholds are fit (see Rollout below).

### Per-session / per-config dials

| Dial | Effect |
| --- | --- |
| `JEV_API=openrouter\|typesafe\|gateway` | force a backend for the session |
| `-compaction-mode=off\|shadow\|enabled` | stage override (flag > config > default `shadow`) |
| `-compaction-threshold` / `config compaction-threshold` | elision floor (default 0.35; `-calibrate-compaction` output is the paste-ready form) |
| `compaction-backend: "offline"` (config) | deterministic scripted scorer, no key/network — demos only; it WINS over all env |
| shim-side `--api-key` mismatch → 401 | disables scoring for the whole late session — a deliberate kill lever |

## Local scoring: the jev-gateway shim

Build (containerized — no host Go needed): `./build.sh --gateway`.
Run/flags/modes: [../tools/jev-gateway/README.md](../tools/jev-gateway/README.md).
Two operational lessons learned on this machine, neither of which any
generic doc would tell you:

1. **Reasoning-model servers returned empty answers.** The local gufo
   server silently IGNORES `grammar`/`response_format` (accepts them, never
   applies them, never 400s — so the shim's reject-and-latch ladder never
   fires) and its thinking model spent the few-token budget on
   `reasoning_content`, returning `content: ""` → unparseable → every key
   omitted → preflight FAIL. Fixed 2026-11-29 (`chat.go`): every scoring
   call ships both thinking-off idioms — `thinking {"type":"disabled"}` and
   `chat_template_kwargs {"enable_thinking":false}` — shed through the same
   latch if a server rejects them. Symptom to recognize: shim log lines
   `unparseable noul answer ""`; check `tail` of the shim log FIRST for any
   gateway weirdness — `--log-prompts` plus the per-batch
   `answered/omitted/unavailable/oversized` summary line is the diagnostic.
2. **The box is memory-saturated; scorer sizing is a hardware topic.**
   128 GB Strix Halo, BIOS 64/64 CPU/GPU split; the resident model holds
   ~111 GB (64 dedicated + ~47.6 shared), leaving ~9 GB free on the
   Windows side (dev shell runs in WSL2, capped at 32 GB). Treat the pool
   as pinned: "shrink gufo's cache to fit a scorer" (its telemetry shows
   ~38 GB idle spill) is explicitly NOT a design assumption. Consequences
   kept in [plans/jev-gateway-local-scorer.md](plans/jev-gateway-local-scorer.md):
   resident-model scoring as the zero-footprint shim brain, a Qwen3-1.7B
   CPU-only llama.cpp scorer as the independent-brain upgrade.

Serving-tier reality check for any shim brain: startup line must say
`chat server supports logprobs`; grammar support varies (gufo: none,
llama.cpp/vLLM: yes); pileups at the clamped 0.95/0.05 verdicts mean the
server sends no usable logprobs → `--mode json` or fix the server.

## Shadow log

### What it is and why it exists

The port follows the upstream staged rollout: `shadow` mode SCORES every
oversized tool output and logs the verdicts but changes NOTHING — history
passes through untouched. The log is the evidence base for the two
judgment calls of the rollout — **what threshold to elide at** and **whether
the scorer matches how you actually work** — so you never tune blind and
never trust a score you haven't watched in your own sessions. `-check-compaction`
writes nothing; only live sessions (and `/jev-compact-context`) append.

Location: `~/.local/share/late/compaction-shadow.jsonl` on Linux/WSL;
Windows keeps everything under the config dir
(`%APPDATA%\late\compaction-shadow.jsonl` — same dir as config.json).
Privacy note: only a SHA-256 `task_hash` is stored, never raw task or item
text.

### What gets written

- one `decision` line (Type may be empty — legacy spelling) per segment,
  `kind: "admit"`, whenever a **tool result ≥ 4000 chars** enters history
  (`MinCompactToolResultChars` in `internal/executor/executor.go`) — under
  shadow every decision is `keep`; under `enabled` decisions are
  `keep`/`relocate`;
- `kind: "retrieve"` lines for store read-side decisions (`injected`/`skipped`);
- `tripwire` lines when the gate refused a mass-elide (`max-elide-percent`);
- `expand` / `hit` outcome lines — a `hit` after an elision is a recorded
  FALSE NEGATIVE, which is what calibration and replay measure;
- `history-run` summaries from `/jev-compact-context`.

Key fields per decision line: `segment_id`, `tokens`, `score` (the noul),
`decision`, `threshold` (floor in force — stats replay decisions from
score vs threshold without re-scoring), `source` (`tool:bash` etc.) and
`seg_kind` (the grouping keys `-calibrate-compaction` fits per), `profile`
(with profiling on: `injection`/`keep` probabilities + `type`/`role`/
`lifetime` picks and their probability maps), `quarantined` (relocated for
safety, not score). Full shape: `ShadowEntry` in
`internal/compaction/shadow.go`.

### The workflow, end to end

1. **Generate traffic**: just work in `shadow` mode; only ≥4000-char tool
   results score, so a quiet log usually means sessions with small outputs,
   not a broken pipeline. (`late -check-compaction` is the wiring test.)
2. **Inspect the spread** — the question is "does the score discriminate?":
   ```sh
   python3 - <<'EOF'
   import json, collections, os
   path = os.path.expanduser('~/.local/share/late/compaction-shadow.jsonl')
   scores = [e['score'] for e in map(json.loads, open(path))
             if e.get('type') in (None, 'decision')]
   print('n =', len(scores))
   print(sorted(collections.Counter(round(s, 2) for s in scores).items()))
   EOF
   ```
   Reading it honestly — a *pileup* means one of two very different things:
   - **verdict, not artifact**: all 0.02 on a wall of `yes … | head -120`
     filler is the hosted Jev being RIGHT (real capture below), not broken;
   - **artifact**: pileups exactly at **0.95/0.05** are the shim's clamped
     no-logprobs ladder (a local-shim failure mode, never produced by the
     hosted backends), and `--mode static` is flat 0.5 by construction.
   Also watch the shim log's `omitted` counter and the `injection` scores
   (should sit near 0 on clean output; a `quarantined` line is the gate
   agreeing something looked injected).
3. **Replay to pick a threshold** — re-decides every logged segment at
   candidate floors, no scorer round trips:
   ```sh
   late -replay-shadow=0.2,0.35,0.5,0.65
   ```
   (`threshold · kept · relocated · tokens saved · still missed` table +
   false-negative rate.)
4. **Work, then calibrate on outcomes**: once `expand`/`hit` lines
   accumulate (a hit for elided content = you elided something you needed),
   `late -calibrate-compaction` fits a default + per-`source` overrides to
   observed use and prints paste-ready `compaction-threshold(-s)` JSON
   (`-calibrate-curve` for the curves, `-calibrate-max-loss`/`-calibrate-min-used`
   as guardrails).
5. **Enable**: `compaction-mode: "enabled"` at the fitted threshold; the
   `expand` tool comes with it. Degradation is fail-open throughout — any
   backend failure path ends in "keep the segment".

### First capture on this fork (2026-11-29, openrouter backend)

Deliberately useless `yes … | head -120` padding (~13.8k chars, bash):
12 segments, every one scored **0.02** with `role: noise` at p ≈ 0.98–1.0,
`type: log`, injection 0.01–0.02 — i.e. exactly what a calibrated scorer
should say about filler. `-replay-shadow=0.2,0.35,0.65`: 12/12 relocated,
2880 tokens saved, false-negative rate 0.0% at every candidate floor. That
uniformity is discrimination working (the content is uniformly worthless),
not a stuck scorer — contrast with the 0.95/0.05 clamp signature above.

## Fork-local gotchas

- **`config.json` MUST carry `openai_model`** (added 2026-11-29:
  `"Qwen3.8 Flash Next"`). Without it the TUI sends `model: null`, the
  gufo server answers 400, and late retries with escalating backoff while
  the TUI appears to hang at a blank screen — no tool call ever runs, so
  the shadow log silently stays empty. If compaction "isn't logging",
  check for `POST /v1/chat/completions … ERROR 400` before blaming the
  pipeline.
- Driving the TUI from scripts/CI needs a real PTY AND a stdin that stays
  open: `sleep 300 | timeout 60 script -qec 'late -prompt "…"' /dev/null`
  (bare `script` with closed stdin hangs before first render; without a
  TTY at all it exits with the bubbletea `/dev/tty` error).
- **Approval policy is config-driven, and bypassed on purpose here** (the
  separate late-podman config, see quickstart "Running Late in a Container"
  and the resolver chain `--config` > `LATE_PODMAN_CONFIG` >
  `.late/podman-config.json` > `~/.config/late/podman-config.json` >
  `config.json`): BOTH `~/.config/late/config.json` (host) and
  `~/.config/late/podman-config.json` (containers) set `permission-mode:
  "i-promise-i-have-backups-and-will-not-file-issues"` — unattended tool
  execution everywhere on this box, by choice, on backups. Beware the TUI
  indicator wording: "approval off" means commands are auto-approved, not
  that something is watching them. Historically the container launcher
  hard-coded `--i-promise-i-have-backups-and-will-not-file-issues` on
  late's command line (upstream's "yolo" default), which beat any config;
  the flag is gone — the mounted config decides now (with no config at
  all, late defaults to `ask-for-user-approval`), so the podman file sets
  the same bypass mode explicitly instead. The podman file is presented as
  `/root/.config/late/config.json` with the rest of `~/.config/late`
  (keys, skills, plugins) still available, so compaction backend
  resolution is identical inside and outside the container; runs use
  `--network=host`, so the loopback model URL carries over verbatim.
- Both the main agent and the shim's scoring brain share one gufo server
  here; heavy parallel sessions slow scoring (still far inside the 25 s
  shim deadline). The independent-scorer option is in
  [plans/jev-gateway-local-scorer.md](plans/jev-gateway-local-scorer.md).
