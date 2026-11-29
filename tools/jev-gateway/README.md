# jev-gateway

A local stand-in for the System One decisions endpoint: late points
compaction at this shim and its Jev-scoring flow runs on a local chat model
(or on no model at all, `--mode static`).

Status: phase G1 (protocol plumbing + static mode). Chat-backed modes land
in the next phase. See the repo plan for the full contract.

## Wire contract

This module implements the decisions protocol late's
`internal/compaction/client.go` speaks. Compatibility is pinned by golden
fixtures generated FROM late's real client:

```sh
# from the repo root, inside the build container:
RUN_JEV_GOLDEN=/src/tools/jev-gateway/testdata \
  go test -count=1 -run TestGoldenGenerateForGateway ./internal/compaction/
```

Regenerate whenever late's wire structs or question constants change; the
tests in `wire_test.go` then fail loudly on drift in either direction.

## Running

```sh
go build -o bin/jev-gateway .
./bin/jev-gateway --mode static                     # no model, wiring checks
./bin/jev-gateway --mode logprob --chat-model qwen  # local llama.cpp/vLLM (next phase)
```

late-side wiring (env, no config needed):

```sh
export JEV_API=gateway
export JEV_GATEWAY_URL=http://127.0.0.1:8788/v1/systemone
export JEV_GATEWAY_API_KEY=local                    # must match --api-key if set
late -check-compaction                              # passes through static mode
```
