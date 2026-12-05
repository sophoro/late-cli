# jev-gateway

A local stand-in for the hosted System One decisions endpoint. late
points its compaction scoring at this shim and the whole Jev flow —
shadow scoring, the profiled gate, pointers, `expand`, recall — runs on a
local chat model (llama.cpp, vLLM, or any OpenAI-compatible server), or
on no model at all (`--mode static`).

```
late (JEV_API=gateway, JEV_GATEWAY_URL=http://127.0.0.1:8788/v1/systemone,
          JEV_GATEWAY_API_KEY=<anything the shim accepts>)
  └─ DecisionClient ──POST decisions──▶ shim ──chat/completions──▶ local Qwen
```

Zero late-side code changes: the `gateway` backend this speaks is already
late's. It is a nested module (`go.mod` here) — stdlib only, invisible to
late's `./...` build, test, and lint.

## Building and running

```sh
go build -o bin/jev-gateway .
./bin/jev-gateway --mode logprob --chat-model qwen3-coder   # primary
```

late-side wiring (environment only; config.json `compaction-backend`
knows just `"offline"`, and a set config value would WIN over the env):

```sh
export JEV_API=gateway
export JEV_GATEWAY_URL=http://127.0.0.1:8788/v1/systemone
export JEV_GATEWAY_API_KEY=local            # must match --api-key if set
late -check-compaction
```

### Flags

| Flag | Default | Meaning |
| --- | --- | --- |
| `--listen` | `127.0.0.1:8788` | bind address (loopback default; exposing it needs a real `--api-key`) |
| `--mode` | `logprob` | `logprob` (yes/no token softmax), `json` (self-reported 0–100), `static` (no model) |
| `--chat-url` | `http://127.0.0.1:8080/v1` | OpenAI-compatible base of the chat server |
| `--chat-model` | — | served model name (required for chat modes) |
| `--chat-api-key` | `$CHAT_API_KEY` | optional bearer token sent to `--chat-url` (redacted from error output) |
| `--batch-json` | `false` | when `--mode json`, batch each request into a cache-aware `TEMPLATES` catalog call (`--mode json` only) |
| `--max-concurrency` | `4` | simultaneous chat calls per decisions request |
| `--max-requests` | `16` | in-flight requests before answering 429 + Retry-After |
| `--deadline` | `25s` | per-request budget; clamped below late's 30s attempt timeout; unanswered keys are dropped on expiry |
| `--api-key` | — | required bearer token (empty accepts any) |
| `--max-item-tokens` | `24000` | crude 4-chars/token gate; oversized items get their answers omitted (0 disables) |
| `--log-prompts` | `false` | per-unit logging of refs and question instructions — **item text is never logged** |

## Usage walkthrough

1. **Start a chat server** — any OpenAI-compatible one (llama.cpp, vLLM,
   Ollama, a custom proxy) reachable from the shim; `--chat-url` defaults
   to `http://127.0.0.1:8080/v1`. Confirm the served name with
   `GET <base>/models` — `--chat-model` must match it exactly (quote it if
   it contains spaces).
2. **Start the shim** and read its two startup lines — the bind line and
   the logprobs probe verdict (`static` sends no chat calls, so no probe):
   ```sh
   bin/jev-gateway --mode logprob --chat-model qwen3-coder  # primary
   bin/jev-gateway --mode json --chat-model qwen3-coder     # probe warned: no usable logprobs
   bin/jev-gateway --mode static                            # wiring test, no model
   ```
3. **Wire late** with the env trio (above) and run `late -check-compaction`
   — backend, questions, gate, and expand must all pass through the shim.
   This is the smoke test: it scores real probe items end to end.
4. **Pick the mode honestly**: `logprob` on llama.cpp/vLLM gives the
   measured softmax; `json` on servers whose logprobs are missing or fake
   gives self-reports that MUST go through the calibration loop before any
   threshold is trusted; `static` proves plumbing and measures nothing.
5. **Operate before trusting**: shadow → inspect the score spread →
   `enabled` at a conservative threshold → `-calibrate-compaction`
   (§Calibration loop).
6. **Inside `late-podman`** the trio is forwarded automatically and the run
   shares host networking, so a loopback shim on the same machine is
   reachable; with a remote Podman service `127.0.0.1` means the service
   host, where the shim (or the chat server) then has to live — the
   quickstart covers this.
7. **Verify changes** with §Testing — `go test ./...` here needs no GPU;
   `internal/compaction/gateway_shim_test.go` drives the built binary with
   late's real `DecisionClient`.

## How it answers

- **noul / `logprob` mode**: the reply is grammar-constrained to
  `yes|no` at temperature 0, and the probability is
  `sigmoid(lpYes − lpNo)` from the first position's `top_logprobs` — a
  measured number, not a self-report. Degradation ladder: emitted-token
  logprob only → the missing side gets a soft floor (near-0/1, never
  exact); no logprobs at all → clamped 0.95/0.05 (the startup probe logs
  this loudly and suggests `--mode json`); unparseable reply → the key
  is OMITTED, so late keeps the segment — a confused answer must never
  read as "false" on a keep question.
- **noul / `json` mode**: `response_format {"p": 0..100}`, with a prose
  fallback (`p = 42`). Self-reported confidences are poorly calibrated
  (they pile up at 90) — run the calibration loop below before trusting
  thresholds.
- **choice dimensions** (type/role/lifetime): grammar over the option
  names from the request's own criteria; `probabilities` is a
  renormalized softmax when ≥2 options appear in `top_logprobs`, omitted
  (a shape late supports) when the forced option spans tokens.
- **`static` mode**: noul 0.5, first option alphabetically, no model.
  Mid-scale by design — above late's 0.35 elision default, below the
  preflight's pinned 1.0 — so `late -check-compaction` passes with
  nothing but this binary.
- **Thinking off by default** (both chat modes): every scoring call ships
  `thinking {"type":"disabled"}` *and* `chat_template_kwargs
  {"enable_thinking":false}`, because a reasoning model otherwise spends
  the few-token budget entirely on its chain of thought and returns an
  empty `content` (the thinking lands in `reasoning_content`) — an empty
  answer is unparseable, so every key would be omitted. Servers honor one
  spelling and ignore the other, so both ship; a server that *rejects*
  them sheds them through the same latch as grammar. A model that cannot
  be stopped from thinking (thinking-mandatory) performs poorly here —
  answers stay empty and late keeps everything; run an instruct variant.
- A server that rejects grammar/`response_format`/the thinking pair
  (400/422) latches no-constraints mode once per process; prompts demand
  the shape anyway.

Prompt layout puts the task + item text as a shared prefix, byte-stable
across an item's five profiled dimensions, so llama.cpp/vLLM prefix-KV
caching reuses the prefill — scoring is prefill-dominated (generation is
one token), and the worst profile batch (6 items × 5 dims = 30 calls)
shares ≤6 prefills. Question and criterion wording is passed into the
prompt VERBATIM; option vocabularies are read from the request, never
hardcoded.

## Failure semantics (the contract late implements)

| Shim answer | late's reaction | When the shim does it |
| --- | --- | --- |
| 200 + answers | per-key scores | normal |
| 200 + PARTIAL answers | missing keys keep the segment | internal deadline hit, per-key model confusion, oversized items |
| 503 + Retry-After | retried ×4, then fail-open keep | chat server down from the start (nothing answered) |
| 429 + Retry-After | honored (≤5 min ceiling) | over `--max-requests` capacity |
| 400 | validation error, no retry | genuinely malformed request bodies |
| 401 | **disables scoring for the session** | only on `--api-key` mismatch — a deliberate lever |
| never 403 | (403 would quarantine per item) | the injection question does that job here |

## Calibration loop (read this before trusting thresholds)

Scores from a chat model are noisier than Jev's calibrated noul. After
wiring: (1) run `compaction-mode: shadow` for a while and inspect the
per-source score spread in the shadow log — an all-0.9 pileup means the
server gives no usable logprobs, fix the server or switch modes;
(2) `late -check-compaction` through the gateway; (3) `enabled` at a
conservative threshold; (4) once expands/recall outcomes accumulate,
`late -calibrate-compaction` refits per-tool thresholds to observed use.
The fitter is model-agnostic by construction — that is what makes a
local brain viable.

## Server support tiers

| Server | logprob mode | json mode | notes |
| --- | --- | --- | --- |
| llama.cpp server | yes (`logprobs` + `grammar`) | yes | primary target |
| vLLM | yes (logprobs, guided decoding) | yes | equally good |
| Ollama | partial (logprobs vary by version) | usable | startup probe says which; start in json if it warns |
| reasoning-style servers (thinking model behind any of the above) | yes — via the auto-sent thinking-off pair | usable | some such servers silently ignore `grammar` (no 400, so no latch) and lean on the prompt; the shadow score spread is the judge |
| anything OpenAI-ish | degrades via the ladder | yes | the floor |

## Wire contract & goldens

The protocol shapes (`state.items` as an ARRAY, task only in `state.task`,
per-ref noul questions, `<ref>:<dim>` profile keys, answers as
`{"type":"noul","noul":f}` / `{"type":"choice","choice":o,
"probabilities":{…}}`) are pinned by golden fixtures generated FROM
late's real `DecisionClient`:

```sh
# from the repo root, inside the build container:
RUN_JEV_GOLDEN=/src/tools/jev-gateway/testdata \
  go test -count=1 -run TestGoldenGenerateForGateway ./internal/compaction/
```

Regenerate whenever late's wire structs or question constants change;
`wire_test.go` fails loudly on drift in either direction.

## Testing

- `go test ./...` here — golden codec round-trips, softmax math, every
  degradation rung, the deadline/queue/size gates, the 429/503/400/401/
  405 matrix, all against scripted fake chat servers. No GPU.
- `internal/compaction/gateway_shim_test.go` (late's module) builds this
  binary and drives it with late's REAL DecisionClient against a scripted
  fake chat: exact ScoreBatch probabilities, full ProfileBatch, and the
  injection → real-gate quarantine verdict. Skipped under `-short`.
- `test/late-mock-llm-test.sh` scenario `gateway`: the full agent flow —
  built late + built shim + scripted mock — asserting elided pointers
  with profile summaries and store records. Skipped when
  `bin/jev-gateway` is absent.
