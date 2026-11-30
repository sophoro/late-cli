# Plan: Local scorer model for jev-gateway (Strix Halo, memory-constrained)

Target location once approved: `docs/plans/jev-gateway-local-scorer.md`

## Context

jev-gateway (the local System One stand-in, `tools/jev-gateway`) currently scores
against the resident chat model: gufo serving **Qwen3.8 Flash Next** on a
**128 GB Strix Halo** (Windows host + WSL2 for the dev shell).

Measured memory topology (Windows Task Manager + gufo telemetry, 2026-11-29):

```
physical 128 GB = 64 GB dedicated GPU (BIOS split, fully claimed)
                + 64 GB CPU-side
CPU-side 64 GB  = gufo shared pool ~47.6 GB + WSL2 VM + OS  →  ~9 GB free
```

- The model's real footprint is **~111 GB** (dedicated 64 + shared ~47.6).
  Given a model of that size the pool must be treated as **pinned**: gufo's
  telemetry shows ~38 GB of `idle` component-cache, but eviction cannot be
  relied on under live-session pressure. **The "shrink gufo's cache" route is
  therefore ruled out as a design assumption** (kept below as a footnote only).
- The shim path against the resident model is proven working: the thinking-off
  fix (`thinking {"type":"disabled"}` + `chat_template_kwargs
  {"enable_thinking":false}`, commit in `tools/jev-gateway/chat.go`) took
  `late -check-compaction` to PASS 4/4, scoring batches at ~2.7 s,
  `answered=4 omitted=0`.
- The resident model's two scoring gaps: no grammar pinning (the gufo server
  silently ignores `grammar`), and calibration independence (scorer = the same
  brain being judged).

## Decision

1. **Keep resident-model scoring (A) as the default** — zero incremental RAM,
   already wired (`JEV_GATEWAY_URL` → shim → `:8080`).
2. **Add an independent CPU-only scorer (B)**: **Qwen3-1.7B-Instruct**
   (Q4_K_M) under llama.cpp with `-ngl 0` on port **8081**. Rationale: fits in
   the free ~9 GB (~2.5 GB total) without touching GPU allocation; gives real
   GBNF grammar pinning and prompt-compliant one-word answers; scoring is
   one-token classification where 1.7B is adequate and prefix-KV reuse
   (`--parallel 4`, shim's byte-stable task+item prefix) keeps latency inside
   the shim's 25 s deadline. Zen 5 AVX-512 prefill on the AI Max is sufficient
   for this prefill-dominated workload.
3. **Not now:** larger GPU-resident scorer (4B/8B) contingent on uncapping
   gufo's cache — deferred; treat as pinned. Revisit only if gufo ships an
   explicit cache-budget config **and** shadow logs show 1.7B calibration is
   the limiting factor.

## Steps

### 1. Install the scorer (Windows side, or WSL — see note)

- Download `Qwen3-1.7B-Instruct` Q4_K_M GGUF (llama.cpp builds ≥ b5220 for
  Qwen3 support) into a models dir, e.g. `D:\models\`.
- Serve it CPU-only:
  ```
  llama-server -model D:\models\Qwen3-1.7B-Instruct-Q4_K_M.gguf \
    --host 127.0.0.1 --port 8081 -ngl 0 -c 4096 --parallel 4 --threads 8
  ```
  - `-ngl 0`: pure CPU — consumes regular system RAM (the ~9 GB free pool),
    zero GPU/shared-pool interaction with gufo.
  - `-c 4096 --parallel 4`: fixed KV footprint (~1 GB), matches the shim's
    `--max-concurrency 4`, enables prefix reuse across an item's 5 dimensions.
  - Run as a scheduled task / autostart alongside gufo if the shim should
    always find it.

### 2. Point the shim at the scorer

```
bin/jev-gateway --chat-url http://127.0.0.1:8081/v1 \
  --chat-model Qwen3-1.7B-Instruct --log-prompts
```

- Late-side env is unchanged (`JEV_API=gateway JEV_GATEWAY_URL=…:8788/v1/systemone
  JEV_GATEWAY_API_KEY=…`).
- Check the startup line: `chat server supports logprobs` must print
  (llama.cpp will).
- Reachability note: the shim runs inside WSL2; if llama-server runs on
  Windows, WSL→Windows `localhost:8081` works with mirrored networking, else
  use the host vEthernet IP, or simply run llama-server inside WSL (same
  `-ngl 0`, RAM accounting identical).

### 3. Validate

- `late -check-compaction` → expect PASS 4/4; record elapsed per stage.
- Shim log: `omitted=0` on the preflight batches; any nonzero omission rate
  after a day of use means the 1.7B fails prompt compliance often → still safe
  (fail-open keeps segments) but consider the 4B (see Contingency).
- Shadow run for ≥ a day with `compaction-mode: "shadow"`; inspect the score
  spread in the shadow log:
  - varied intermediate values → grammar + logprobs working (the signature
    difference vs. the resident model's clamped/binary-ish scores);
  - pileups at extremes → check llama.cpp logprobs settings, not thresholds.
- `test/late-mock-llm-test.sh gateway` stays green (scripted; unaffected).

### 4. Operate

- Shadow → `-calibrate-compaction` once expands/recall outcomes accumulate →
  `enabled` at the calibrated thresholds (quickstart's loop; thresholds now
  fit to the 1.7B's distribution, which is exactly why scorer identity is
  recorded nowhere except operator memory — note it in this file's history).
- Keep the resident-model invocation (`--chat-url …:8080`) documented as the
  one-flag fallback; switch back whenever the CPU scorer is down (shim also
  degrades gracefully on its own: 503 → late retries → fail-open keep).

### 5. Docs

- Add a row to `tools/jev-gateway/README.md` §Server support tiers for
  "llama.cpp CPU-only small-instruct scorer" (logprob: yes, grammar: yes,
  notes: this plan's configuration).
- Quickstart §Local-model scoring: mention the two-profile pattern
  (resident-model profile vs. dedicated small CPU scorer profile) with the
  env/flag deltas.

## Success criteria

- `late -check-compaction` PASS through the 8081 scorer.
- Shadow log shows a varied score distribution; omission rate < ~2 %.
- Main-model experience unchanged: Windows free RAM never below ~4 GB in
  steady state, no pagefile growth attributable to the scorer, gufo untouched.

## Risks / rollback

| Risk | Mitigation |
| --- | --- |
| CPU prefill too slow on a worst-case 30-call batch | shim answers partial within 25 s (fail-open); lower `--max-concurrency` to 2 or shorten items; measure `-check-compaction` elapsed |
| 1.7B prompt-compliance misses → omissions | safe by design (keeps segments); upgrade path = 4B Q4 CPU (~4 GB) — fits the free pool but leaves ~5 GB slack |
| Windows free-RAM estimate drifts (WSL balloon growth) | cap `.wslconfig memory=`, monitor Task Manager for a week before enabling `compaction-mode: enabled` |
| Scorer host dies mid-session | shim 503 → late retries ×4 → fail-open keep; swap `--chat-url` back to :8080 |

Footnote (deferred, do not plan around it): if a future gufo build exposes a
component-cache budget knob, capping it (telemetry showed ~38 GB idle) would
unlock a 4B/8B GPU scorer; given the ~111 GB footprint assume the pool is
pinned until proven otherwise.

## History

- 2026-11-29: drafted. Resident-model path proven (thinking-off fix, preflight
  PASS 4/4). Memory topology measured; cache-cap route rejected as pinned.
