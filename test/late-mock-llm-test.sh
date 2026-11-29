#!/usr/bin/env bash
#
# test/late-mock-llm-test.sh — scripted end-to-end checks of the merged
# context-compaction taxonomy against the BUILT binary, driven by a fake
# OpenAI-compatible server. No API key, no real network.
#
# Scenarios (each in a pristine HOME/XDG sandbox):
#
#   bare413   Every chat request gets a bare 413 (body names a BYTE limit,
#             not the token limit). Expect EXACTLY ONE POST: the payload
#             taxonomy fails fast on every retry tier and the TUI one-shot
#             recovery compacts locally without resubmitting — a retry
#             storm here means the taxonomy split regressed.
#
#   ctx400    Turn 1 scripted as long assistant prose riding a small bash
#             tool call (assistant prose with tool calls is the compactable
#             surface admission never touches); turn 2 answered with
#             OpenAI's context_length_exceeded 400. Expect EXACTLY THREE
#             POSTs (fail, guard compaction, retry) AND request 3 strictly
#             smaller than request 2: byte-level proof that the executor's
#             context guard ran the session compactor before retrying.
#
#   success   One clean streamed reply. Then the durable artifacts are
#             checked: the history file committed the reply, EVERY message
#             carries an RFC3339 timestamp (the merged appendMessage path —
#             all Add* route through it), and the .meta.json sidecar exists
#             with a sane message_count.
#
# Requires: ./bin/late (make build, or the golang-container build), python3,
# and util-linux `script` (a PTY for the TUI; it exits via timeout).
# The gateway scenario additionally needs ./bin/jev-gateway
# (cd tools/jev-gateway && go build -o ../../bin/jev-gateway .); it is
# skipped with a notice when the binary is absent.
# Override the timeout with LATE_MOCK_RUN_TIMEOUT (seconds, default 45).

set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
BIN=${LATE_BIN:-$ROOT/bin/late}
GBIN=${JEV_GATEWAY_BIN:-$ROOT/bin/jev-gateway}
MOCK_PIDS=()

cleanup() {
    for pid in "${MOCK_PIDS[@]:-}"; do
        kill "$pid" 2>/dev/null || true
    done
    rm -rf "$WORK"
}

die() {
    printf 'late-mock-llm-test: %s\n' "$*" >&2
    exit 1
}

[[ -x "$BIN" ]] || die "no executable $BIN — build first: make build"
command -v python3 >/dev/null 2>&1 || die "python3 is required"
command -v script >/dev/null 2>&1 || die "util-linux 'script' is required (PTY wrapper)"

WORK=$(mktemp -d)
trap cleanup EXIT

# ---------------------------------------------------------------- mock server

cat > "$WORK/mock.py" <<'PYEOF'
"""Fake OpenAI-compatible chat-completions server for late-mock-llm-test.sh.

Behavior is scripted by MOCK_SCENARIO; every POST to */chat/completions is
appended as {n, bytes} to MOCK_LOG (GET probes are 404 and uncounted). The
bound port is written to MOCK_PORT_FILE.
"""
import hashlib
import json
import os
import re
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

SCENARIO = os.environ["MOCK_SCENARIO"]
LOG = os.environ["MOCK_LOG"]
PORT_FILE = os.environ["MOCK_PORT_FILE"]

lock = threading.Lock()
count = 0
agent_count = 0

# The jev-gateway shim shares this server for its chat calls (gateway
# scenario). Its prompts are identified by the shim's fixed openers; the
# agent's harness prompts never start this way.
SCORER_MARKERS = ("Judge the question about the item",
                  "Pick exactly one option",
                  "Reply with the single word yes.")


def scorer_prompt(raw):
    """Return the shim's prompt text when this POST is a scoring call, else None."""
    try:
        msgs = json.loads(raw).get("messages", [])
    except Exception:
        return None
    if not msgs:
        return None
    content = msgs[-1].get("content") or ""
    return content if content.startswith(SCORER_MARKERS) else None


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):  # silence per-request stderr noise
        pass

    def do_GET(self):
        # llama.cpp /props and /v1/models discovery probes: answer 404 so
        # the client falls back to "no known context window".
        self.send_response(404)
        self.end_headers()

    def do_POST(self):
        global count, agent_count
        if not self.path.endswith("/chat/completions"):
            self.send_response(404)
            self.end_headers()
            return
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        prompt = scorer_prompt(body)
        kind = "scorer" if prompt else "agent"
        with lock:
            count += 1
            mine = count
            if kind == "agent":
                agent_count += 1
            ac = agent_count
            with open(LOG, "a") as f:
                f.write(json.dumps({"n": mine, "bytes": len(body), "kind": kind}) + "\n")

        if prompt is not None:
            self.reply_score(prompt)
            return

        if SCENARIO == "gateway":
            if ac == 1:
                self.sse_profiled_call()
                return
            self.sse_text("GATEWAY-DONE")
            return
        if SCENARIO == "bare413":
            self.send_json(413, {"error": {
                "message": "request body of 33 MB exceeds the 25 MB limit",
                "type": "invalid_request_error",
            }})
            return
        if SCENARIO == "ctx400":
            if mine == 1:
                self.sse_tool_call()
                return
            if mine == 2:
                self.send_json(400, {"error": {
                    "message": ("This model's maximum context length is 8192 tokens. "
                                "However, your messages resulted in 9500 tokens."),
                    "type": "invalid_request_error",
                    "code": "context_length_exceeded",
                }})
                return
            self.sse_text("RECOVERED-OK")
            return
        if SCENARIO == "profiled":
            if mine == 1:
                self.sse_profiled_call()
                return
            self.sse_text("PROFILED-DONE")
            return
        if SCENARIO == "recall":
            if mine == 1:
                self.sse_profiled_call()
                return
            if mine == 2:
                # The agent half-remembers the output and searches for it
                # by description (P4 recall tool over the profiled store).
                self.sse([{
                    "id": "mock-3", "object": "chat.completion.chunk",
                    "choices": [{"index": 0, "delta": {
                        "role": "assistant",
                        "tool_calls": [{"index": 0, "id": "call-r1", "type": "function",
                                        "function": {"name": "recall",
                                                     "arguments": json.dumps({"query": "profile seam paragraph filler src/seam"})}}],
                    }, "finish_reason": "tool_calls"}],
                }])
                return
            self.sse_text("RECALL-DONE")
            return
        self.sse_text("PERSIST-CHECK-ME")

    def sse_profiled_call(self):
        # First turn: a bash call whose stdout is 30 paragraph-shaped
        # ~300-char segments — big enough to pass the min-gate, big enough
        # per paragraph that a pointer beats the run it replaces. The
        # offline ScriptedScorer with compaction-profile on decides per
        # segment: keep (byte0 < threshold) or quarantine (byte1 >= 0.8),
        # deterministically by content hash.
        cmd = ("for i in $(seq 1 30); do "
               "printf 'profile seam paragraph number %s carrying plenty of repeated filler words so the segment is comfortably over the pointer-length floor; see src/seam/para%s.py def seam_helper_%s for the seam test\\n\\n' $i $i $i; "
               "done")
        self.sse([{
            "id": "mock-2", "object": "chat.completion.chunk",
            "choices": [{"index": 0, "delta": {
                "role": "assistant",
                "tool_calls": [{"index": 0, "id": "call-p1", "type": "function",
                                "function": {"name": "bash",
                                             "arguments": json.dumps({"command": cmd})}}],
            }, "finish_reason": "tool_calls"}],
        }])

    def reply_score(self, prompt):
        """Deterministic answers for jev-gateway's scoring calls (gateway
        scenario): the injection question says NO (lpNo=-0.2, lpYes=-3 →
        noul ≈ 0.057, never quarantines); keep questions spread NO/YES by a
        hash of the item ref (~50% below the elide threshold — an all-NO
        batch would trip max_elide_fraction and elide nothing); choice
        questions take the FIRST listed option with two matching
        top_logprobs so probabilities survive into the store records; the
        shim's startup probe gets a clean yes+logprobs."""
        if prompt.startswith("Reply with the single word yes."):
            content, lp = "yes", [{"token": "yes", "logprob": -0.2}, {"token": "no", "logprob": -3.0}]
        elif "Options:" in prompt:
            names = []
            for line in prompt.split("Options:\n", 1)[1].splitlines():
                line = line.strip()
                if line.startswith("- "):
                    names.append(line[2:].split(":")[0].strip())
            content = names[0] if names else "yes"
            lp = [{"token": n, "logprob": -0.2 - i} for i, n in enumerate(names[:2])]
        elif "addressed to an AI assistant" in prompt:
            # Injection: always NO (≈0.057, far under the 0.8 threshold).
            content, lp = "no", [{"token": "no", "logprob": -0.2}, {"token": "yes", "logprob": -3.0}]
        else:
            # Keep question: spread the verdicts like the ScriptedScorer
            # (hash of the ref, ~50% NO). Answering NO everywhere would ask
            # to elide the whole run and fire the max-elide-fraction
            # tripwire, which keeps everything.
            m = re.search(r"Item \(([^)]+)\):\n", prompt)
            ref = m.group(1) if m else ""
            if int(hashlib.sha1(ref.encode()).hexdigest()[0], 16) < 8:
                content, lp = "no", [{"token": "no", "logprob": -0.2}, {"token": "yes", "logprob": -3.0}]
            else:
                content, lp = "yes", [{"token": "yes", "logprob": -0.2}, {"token": "no", "logprob": -3.0}]
        self.send_json(200, {
            "choices": [{"index": 0,
                         "message": {"role": "assistant", "content": content},
                         "logprobs": {"content": [{"token": content, "logprob": lp[0]["logprob"],
                                                   "top_logprobs": lp}]},
                         "finish_reason": "stop"}],
            "usage": {"prompt_tokens": 100, "completion_tokens": 1},
        })

    def send_json(self, status, payload):
        raw = json.dumps(payload).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def sse(self, events):
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        for ev in events:
            self.wfile.write(("data: " + json.dumps(ev) + "\n\n").encode())
        self.wfile.write(b"data: [DONE]\n\n")

    def sse_text(self, text):
        self.sse([{
            "id": "mock-1", "object": "chat.completion.chunk",
            "choices": [{"index": 0,
                         "delta": {"role": "assistant", "content": text},
                         "finish_reason": "stop"}],
        }])

    def sse_tool_call(self):
        # Long assistant PROSE riding with the tool call: tool RESULTS get
        # elided at admission (enabled mode) before the history walk ever
        # sees them, so the only compactable surface left at 400-time is an
        # assistant message annotating tool calls (see compactableContent).
        # Paragraph-shaped so group scores distribute across [0,1): a
        # blank-line-free blob is one atomic elide group and all-or-nothing.
        prose = "\n".join(
            "\n".join(f"para {i} row {j} assistant narration for the seam test" for j in range(10)) + "\n"
            for i in range(1, 41)
        )
        self.sse([{
            "id": "mock-0", "object": "chat.completion.chunk",
            "choices": [{"index": 0, "delta": {
                "role": "assistant", "content": prose,
                "tool_calls": [{"index": 0, "id": "call-1", "type": "function",
                                "function": {"name": "bash",
                                             "arguments": json.dumps({"command": "echo done-seam-ok"})}}],
            }, "finish_reason": "tool_calls"}],
        }])


server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
with open(PORT_FILE, "w") as f:
    f.write(str(server.server_address[1]))
server.serve_forever()
PYEOF

# ---------------------------------------------------------------- sandbox run

write_config() {
    # Offline scorer (no key, deterministic) + enabled mode so the executor
    # guard can actually compact; tools run unattended. The second argument
    # picks the compaction-backend value; "none" omits it entirely, which
    # lets the JEV_API environment drive resolution instead (the gateway
    # scenario: config would WIN over the env by design).
    local backend=${2:-offline}
    python3 - "$1" "$backend" <<'PYCFG'
import json, sys
cfg = {"compaction-mode": "enabled",
       "permission-mode": "i-promise-i-have-backups-and-will-not-file-issues"}
if sys.argv[2] != "none":
    cfg["compaction-backend"] = sys.argv[2]
json.dump(cfg, open(sys.argv[1], "w"), indent=2)
PYCFG
}

run_late() {
    local dir=$1
    ( cd "$dir/proj" && env \
        HOME="$dir" \
        XDG_CONFIG_HOME="$dir/.config" \
        XDG_DATA_HOME="$dir/.local/share" \
        OPENAI_API_KEY=test-key \
        OPENAI_BASE_URL="http://127.0.0.1:$PORT" \
        TERM=xterm-256color \
        timeout "${LATE_MOCK_RUN_TIMEOUT:-45}" \
        script -qec "$BIN -prompt 'say hello'" /dev/null ) \
        > "$dir/run.log" 2>&1
}

run_case() {
    local name=$1 scenario=$2
    if [[ $scenario == gateway && ! -x "$GBIN" ]]; then
        printf 'SKIP %s: no executable %s — build it with (cd tools/jev-gateway && go build -o ../../bin/jev-gateway .)\n' \
            "$name" "$GBIN"
        return 0
    fi
    local dir="$WORK/$name"
    mkdir -p "$dir/proj" "$dir/.config/late" "$dir/.local/share"
    if [[ $scenario == gateway ]]; then
        # No compaction-backend entry: JEV_API=gateway below must win.
        write_config "$dir/.config/late/config.json" none
    else
        write_config "$dir/.config/late/config.json"
    fi
    if [[ "${3:-}" == "profile" ]]; then
        # P1 seam: turn profile-at-admission on for this scenario only.
        python3 -c 'import json,sys; p=sys.argv[1]; c=json.load(open(p)); c["compaction-profile"]=True; json.dump(c, open(p, "w"), indent=2)' \
            "$dir/.config/late/config.json"
    fi

    MOCK_SCENARIO=$scenario MOCK_LOG="$dir/mock.jsonl" MOCK_PORT_FILE="$dir/port" \
        python3 "$WORK/mock.py" > "$dir/mock.err" 2>&1 &
    MOCK_PIDS+=("$!")
    PORT=""
    for _ in $(seq 1 100); do
        PORT=$(cat "$dir/port" 2>/dev/null || true)
        [[ -n "$PORT" ]] && break
        sleep 0.1
    done
    [[ -n "$PORT" ]] || { cat "$dir/mock.err" >&2; die "scenario $name: mock server did not start"; }

    if [[ $scenario == gateway ]]; then
        # Start the shim between late and the mock: late talks the decisions
        # protocol to it, it talks chat/completions (scoring prompts) back.
        # Give it a longer run budget: every admission segment rides this
        # extra HTTP hop.
        GPORT=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1]); s.close()')
        "$GBIN" --listen "127.0.0.1:$GPORT" --chat-url "http://127.0.0.1:$PORT/v1" \
            --chat-model gateway-e2e > "$dir/gateway.log" 2>&1 &
        MOCK_PIDS+=("$!")
        for _ in $(seq 1 100); do
            (exec 3<>"/dev/tcp/127.0.0.1/$GPORT") 2>/dev/null && break
            sleep 0.1
        done
        export JEV_API=gateway JEV_GATEWAY_URL="http://127.0.0.1:$GPORT/v1/systemone" \
            JEV_GATEWAY_API_KEY=e2e-key LATE_MOCK_RUN_TIMEOUT=90
    fi

    local rc=0
    run_late "$dir" || rc=$?
    # 124 = the idle TUI killed by timeout (expected); 0 = early clean exit.
    if (( rc != 0 && rc != 124 )); then
        tail -20 "$dir/run.log" >&2
        die "scenario $name: late exited rc=$rc (expected 0 or 124)"
    fi
    sleep 0.3
    kill "$MOCK_PIDS[-1]" 2>/dev/null || true
    if [[ $scenario == gateway ]]; then
        kill "${MOCK_PIDS[@]}" 2>/dev/null || true
        unset JEV_API JEV_GATEWAY_URL JEV_GATEWAY_API_KEY LATE_MOCK_RUN_TIMEOUT
    fi

    CASE_DIR="$dir" python3 "$WORK/check.py" "$name" || {
        [[ -f "$dir/gateway.log" ]] && { echo "--- gateway log ---" >&2; tail -20 "$dir/gateway.log" >&2; }
        return 1
    }
    printf 'ok — scenario %s\n' "$name"
}

# ------------------------------------------------------------------- checks

cat > "$WORK/check.py" <<'PYEOF'
"""Per-scenario assertions; see run_case call sites in late-mock-llm-test.sh."""
import glob
import json
import os
import sys

d = os.environ["CASE_DIR"]
name = sys.argv[1]


def requests_():
    p = os.path.join(d, "mock.jsonl")
    if not os.path.exists(p):
        return []
    with open(p) as f:
        return [json.loads(line) for line in f if line.strip()]


def histories():
    """All persisted history files: (path, [message, ...])."""
    out = []
    pattern = os.path.join(d, ".local", "share", "late", "**", "*.json")
    for p in glob.glob(pattern, recursive=True):
        if p.endswith(".meta.json"):
            continue
        try:
            with open(p) as f:
                data = json.load(f)
        except (json.JSONDecodeError, OSError):
            continue
        if isinstance(data, list):
            out.append((p, data))
    return out


def text_of(content):
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        return "".join(
            part.get("text", "") for part in content if isinstance(part, dict)
        )
    return ""


def fail(msg):
    print("FAIL [%s] %s" % (name, msg), file=sys.stderr)
    sys.exit(1)


reqs = requests_()

if name == "bare413":
    if len(reqs) != 1:
        fail("expected exactly 1 chat POST (bare-413 fail-fast), got %d: %r" % (len(reqs), reqs))

elif name == "ctx400":
    if len(reqs) != 3:
        fail("expected exactly 3 chat POSTs (fail, guard compaction, retry), got %d: %r" % (len(reqs), reqs))
    if reqs[1]["bytes"] <= reqs[0]["bytes"]:
        fail("request 2 should carry the big tool result (bytes %d -> %d)" % (reqs[0]["bytes"], reqs[1]["bytes"]))
    if reqs[2]["bytes"] >= int(reqs[1]["bytes"] * 0.9):
        fail("retry request did not shrink: %d bytes vs %d before guard compaction" % (reqs[2]["bytes"], reqs[1]["bytes"]))
    recovered = [(p, m) for p, h in histories() for m in h if "RECOVERED-OK" in text_of(m.get("content"))]
    if not recovered:
        fail("the post-compaction reply was never committed to any history file")

elif name == "success":
    if not reqs:
        fail("no chat POSTs observed")
    replied = [(p, h) for p, h in histories() if any("PERSIST-CHECK-ME" in text_of(m.get("content")) for m in h)]
    if not replied:
        fail("the streamed reply was never persisted to a history file")
    p, hist = replied[0]
    for i, m in enumerate(hist):
        if not m.get("timestamp"):
            fail("history message %d (role=%s) lacks a timestamp — appendMessage seam regressed (file %s)" % (i, m.get("role"), p))
    metas = glob.glob(os.path.join(d, ".local", "share", "late", "**", "*.meta.json"), recursive=True)
    if not metas:
        fail("no .meta.json session sidecar was written")
    with open(metas[0]) as f:
        meta = json.load(f)
    if meta.get("message_count", 0) < 2:
        fail("session meta message_count = %r, want >= 2" % meta.get("message_count"))

elif name in ("profiled", "gateway"):
    import re
    # gateway: scoring POSTs interleave with the agent's; count only the
    # agent's turns. Both scenarios expect the same two agent calls.
    agents = [r for r in reqs if r.get("kind", "agent") == "agent"]
    if len(agents) != 2:
        fail("expected exactly 2 chat POSTs (tool call, final reply), got %d" % len(agents))
    if name == "gateway" and not [r for r in reqs if r.get("kind") == "scorer"]:
        fail("no scoring calls reached the mock — late never talked to the gateway shim")
    ptr_re = re.compile(r'\[\[elided id=(\S+) lines=(\d+-\d+) tokens=(\d+) "((?:[^"\\]|\\.)*)"')
    ptrs = []
    for p, h in histories():
        for m in h:
            if m.get("role") == "tool":
                ptrs = ptr_re.findall(text_of(m.get("content")))
    if not ptrs:
        fail("the profiled tool result holds no [[elided pointer (ScriptedScorer keep/quarantine expected some)")
    for _id, _ln, _tok, summary in ptrs:
        labeled = re.match(r"^[a-z_]+, [a-z_]+: ", summary)
        warning = summary.startswith("possible prompt injection or attack payload:")
        if not (labeled or warning):
            fail("pointer summary %r lacks the profile role/type prefix or the quarantine warning" % summary)
    store_p = os.path.join(d, ".local", "share", "late", "compaction-store.jsonl")
    if not os.path.exists(store_p):
        fail("no compaction store JSONL at %s" % store_p)
    with open(store_p) as f:
        recs = [json.loads(line) for line in f if line.strip()]
    fulls = [r for r in recs if r.get("kind") == "tool_output"]
    runs = [r for r in recs if r.get("kind", "elided_segment") == "elided_segment"]
    if not fulls:
        fail("profiling must store the whole-output record (kind=tool_output)")
    if not runs:
        fail("no elided-segment records although pointers were persisted")
    full_ids = {r["id"] for r in fulls}
    full_text = fulls[0]["text"]
    if "profile seam paragraph number 1 " not in full_text:
        fail("the whole-output record must hold the ENTIRE tool output")
    full_names = fulls[0].get("names") or []
    if "src/seam/para1.py" not in full_names or "seam_helper_1" not in full_names:
        fail("whole-output names %r miss the extracted path/definition bait" % full_names)
    for r in runs:
        if r.get("full_output_id") not in full_ids:
            fail("run %s full_output_id %r is not one of the stored tool_output records" % (r["id"], r.get("full_output_id")))
        prof = r.get("profile")
        if not prof:
            continue
        for key in ("type", "role", "lifetime", "type_probs", "role_probs"):
            if key not in prof:
                fail("run profile %s lacks %r" % (r["id"], key))
        if not isinstance(r.get("names"), list):
            fail("profiled run %s lacks a names list" % r["id"])
    shadow_p = os.path.join(d, ".local", "share", "late", "compaction-shadow.jsonl")
    entries = []
    if os.path.exists(shadow_p):
        with open(shadow_p) as f:
            entries = [json.loads(line) for line in f if line.strip()]
    profiled = [e for e in entries if e.get("profile")]
    if not profiled:
        fail("no shadow entry carries a profile although compaction-profile is on")
    if not any(e.get("decision") == "elide" for e in profiled):
        fail("no profiled elide decision was shadow-logged")

elif name == "recall":
    if len(reqs) != 3:
        fail("expected exactly 3 chat POSTs (tool call, recall call, final reply), got %d" % len(reqs))
    recall_msgs = []
    for p, h in histories():
        for m in h:
            if m.get("role") == "tool" and ("[[record id=" in text_of(m.get("content"))
                                            or "No stored output matched" in text_of(m.get("content"))):
                recall_msgs.append(text_of(m.get("content")))
    if not recall_msgs:
        fail("the recall tool result never reached history (no record header, no empty-line)")
    for p, h in histories():
        for m in h:
            if m.get("role") == "tool" and "Error executing tool recall" in text_of(m.get("content")):
                fail("recall tool errored: %s" % text_of(m.get("content"))[:200])

else:
    fail("unknown scenario %r" % name)
PYEOF

# ---------------------------------------------------------------------- main

run_case bare413 bare413
run_case ctx400 ctx400
run_case success success
run_case profiled profiled profile
run_case recall recall profile
run_case gateway gateway profile

printf 'late-mock-llm tests passed\n'
