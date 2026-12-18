#!/usr/bin/env bash
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
TEST_ROOT=$(mktemp -d)
trap 'rm -rf "$TEST_ROOT"' EXIT

mkdir -p "$TEST_ROOT/bin" "$TEST_ROOT/project/.late" "$TEST_ROOT/config/late"
cp "$ROOT/late-podman" "$TEST_ROOT/bin/late-podman"
printf '#!/usr/bin/env bash\nexit 0\n' > "$TEST_ROOT/bin/late"
chmod +x "$TEST_ROOT/bin/late" "$TEST_ROOT/bin/late-podman"

cat > "$TEST_ROOT/bin/podman" <<'EOF'
#!/usr/bin/env bash
if [[ "${1:-}" == "image" && "${2:-}" == "exists" ]]; then
    if [[ -f "$TEST_ROOT/mock-image-exists" ]]; then
        exit 0
    fi
    exit 1
fi
if [[ "${1:-}" == "build" ]]; then
    printf '%s\0' "$@" > "$PODMAN_BUILD_CAPTURE"
    touch "$TEST_ROOT/mock-image-exists"
    exit 0
fi
if [[ -n "${PODMAN_SYNC_CONFIG_CAPTURE:-}" ]] && printf '%s\n' "$*" | grep -Fq 'source=late-podman-config-' && printf '%s\n' "$*" | grep -Fq 'dst=/late-sync'; then
    cat > "$PODMAN_SYNC_CONFIG_CAPTURE"
fi
if [[ -n "${PODMAN_RUN_CAPTURE:-}" && "${1:-}" == "run" ]] && printf '%s\n' "$*" | grep -Fq '/workspace'; then
    printf '%s\0' "$@" > "$PODMAN_RUN_CAPTURE"
fi
if [[ -n "${PODMAN_WS_TAR_DIR:-}" && "${1:-}" == "run" ]] && printf '%s\n' "$*" | grep -Fq 'source=late-podman-ws-' && printf '%s\n' "$*" | grep -Fq -- '--entrypoint tar'; then
    tar -cf - -C "$PODMAN_WS_TAR_DIR" .
    exit 0
fi
if [[ -n "${PODMAN_WS_INVENTORY_BEFORE:-}" && "${1:-}" == "run" ]] && printf '%s\n' "$*" | grep -Fq 'source=late-podman-ws-' && printf '%s\n' "$*" | grep -Fq -- '--entrypoint find'; then
    [[ -z "${PODMAN_WS_INVENTORY_LOG:-}" ]] || printf '%s\n' "$*" >> "$PODMAN_WS_INVENTORY_LOG"
    if [[ "${PODMAN_WS_INVENTORY_FAIL:-}" == 1 ]]; then
        exit 1
    fi
    if [[ -e "$TEST_ROOT/inventory-second" ]]; then
        cat "$PODMAN_WS_INVENTORY_AFTER"
    else
        touch "$TEST_ROOT/inventory-second"
        cat "$PODMAN_WS_INVENTORY_BEFORE"
    fi
    exit 0
fi
printf '%s\0' "$@" > "$PODMAN_CAPTURE"
EOF
chmod +x "$TEST_ROOT/bin/podman"

assert_arg() {
    local expected=$1
    local file="${2:-$TEST_ROOT/args}"
    grep -Fx -- "$expected" "$file" >/dev/null || {
        printf 'missing Podman argument: %s in %s\n' "$expected" "$file" >&2
        exit 1
    }
}

refute_arg() {
    local unexpected=$1
    local file="${2:-$TEST_ROOT/args}"
    if grep -Fx -- "$unexpected" "$file" >/dev/null; then
        printf 'unexpected Podman argument found: %s in %s\n' "$unexpected" "$file" >&2
        exit 1
    fi
}

# Test 1: Basic project with .late/podman-image and --exec
printf '%s\n' 'registry.example/dev:1' > "$TEST_ROOT/project/.late/podman-image"
(
    cd "$TEST_ROOT/project"
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/config" \
        PODMAN_CAPTURE="$TEST_ROOT/capture" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        OPENAI_BASE_URL='http://localhost:9931' \
        late-podman --exec 'dnf install -y golang' --exec 'npm ci' -- --continue 'two words'
)

tr '\0' '\n' < "$TEST_ROOT/capture" > "$TEST_ROOT/args"
assert_arg run
assert_arg --rm
assert_arg '--network=host'
assert_arg 'label=disable'
assert_arg "type=bind,src=$TEST_ROOT/project,target=/workspace"
assert_arg "late-podman-cache-project:/root/.cache"
assert_arg 'registry.example/dev:1'
assert_arg 'OPENAI_BASE_URL=http://localhost:9931'
assert_arg $'dnf install -y golang\nnpm ci'
assert_arg --continue
assert_arg 'two words'
grep -F -- '--i-promise-i-have-backups-and-will-not-file-issues' "$TEST_ROOT/args" >/dev/null && {
    echo "container script must not force the permission mode: config.json (or its default) decides approval" >&2
    exit 1
}

# Settings persistence depends on the /workspace mount staying writable: the
# in-container config dir is a throwaway copy (--rm, and finish() syncs out
# only the workspace volume), so saved settings land in
# <workspace>/.late/podman-config.json. If ro=true is ever added to the
# workspace mount (bind form: src=, volume form: source=), saving silently
# breaks. Guard every captured argument that mounts /workspace against it.
workspace_mounts=$(grep -F -- 'target=/workspace' "$TEST_ROOT/args" || true)
[[ -n "$workspace_mounts" ]] || {
    echo "expected a /workspace mount in Podman run args" >&2
    exit 1
}
if grep -Fq -- 'ro=true' <<< "$workspace_mounts"; then
    echo "unexpected ro=true on the /workspace mount: settings persistence writes into the workspace" >&2
    exit 1
fi

# Test 2: devcontainer.json image, containerEnv, postCreateCommand on first run
mkdir -p "$TEST_ROOT/dc-project/.devcontainer"
cat > "$TEST_ROOT/dc-project/.devcontainer/devcontainer.json" <<'EOF'
{
  "name": "Node Dev Container",
  // Image with comment
  "image": "ghcr.io/devcontainers/javascript-node:20",
  "containerEnv": {
    "NODE_ENV": "development",
    "CUSTOM_PORT": "4000",
  },
  "postCreateCommand": [
    "npm",
    "install"
  ],
  "postStartCommand": "echo started"
}
EOF

(
    cd "$TEST_ROOT/dc-project"
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/config" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-dc-1" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman --exec 'npm run build' -- --prompt 'hello'
)

tr '\0' '\n' < "$TEST_ROOT/capture-dc-1" > "$TEST_ROOT/args-dc-1"
assert_arg 'ghcr.io/devcontainers/javascript-node:20' "$TEST_ROOT/args-dc-1"
assert_arg 'NODE_ENV=development' "$TEST_ROOT/args-dc-1"
assert_arg 'CUSTOM_PORT=4000' "$TEST_ROOT/args-dc-1"
assert_arg 'npm install' "$TEST_ROOT/args-dc-1"
assert_arg $'echo started\nnpm run build' "$TEST_ROOT/args-dc-1"
assert_arg --prompt "$TEST_ROOT/args-dc-1"
assert_arg 'hello' "$TEST_ROOT/args-dc-1"

# Test 3: Second run with post-create-hash already present -> skips postCreateCommand
mkdir -p "$TEST_ROOT/dc-project/.late"
# Calculate hash of "npm install"
hash_val=$(printf 'npm install' | sha256sum | awk '{print $1}')
printf '%s\n' "$hash_val" > "$TEST_ROOT/dc-project/.late/post-create-hash"

(
    cd "$TEST_ROOT/dc-project"
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/config" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-dc-2" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman --exec 'npm run build' -- --prompt 'hello'
)

tr '\0' '\n' < "$TEST_ROOT/capture-dc-2" > "$TEST_ROOT/args-dc-2"
refute_arg 'npm install' "$TEST_ROOT/args-dc-2"
assert_arg $'echo started\nnpm run build' "$TEST_ROOT/args-dc-2"

# Test 4: Third run with --rebuild -> forces postCreateCommand to run again
(
    cd "$TEST_ROOT/dc-project"
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/config" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-dc-3" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman --rebuild --exec 'npm run build' -- --prompt 'hello'
)

tr '\0' '\n' < "$TEST_ROOT/capture-dc-3" > "$TEST_ROOT/args-dc-3"
assert_arg 'npm install' "$TEST_ROOT/args-dc-3"

# Test 5: Dockerfile devcontainer build and caching
mkdir -p "$TEST_ROOT/build-project/.devcontainer"
cat > "$TEST_ROOT/build-project/.devcontainer/devcontainer.json" <<'EOF'
{
  "name": "Build Dev Container",
  "build": {
    "dockerfile": "Dockerfile",
    "context": ".."
  }
}
EOF
cat > "$TEST_ROOT/build-project/.devcontainer/Dockerfile" <<'EOF'
FROM alpine:latest
RUN apk add --no-cache bash
EOF

# 5a: First run: image doesn't exist -> builds image
rm -f "$TEST_ROOT/mock-image-exists"
rm -f "$TEST_ROOT/capture-build"
(
    cd "$TEST_ROOT/build-project"
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/config" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-build-run-1" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build-1" \
        late-podman
)

[[ -f "$TEST_ROOT/capture-build-1" ]] || {
    echo "expected podman build to be called on first run" >&2
    exit 1
}
tr '\0' '\n' < "$TEST_ROOT/capture-build-1" > "$TEST_ROOT/args-build-1"
assert_arg build "$TEST_ROOT/args-build-1"
assert_arg 'localhost/late-devcontainer-build-project:latest' "$TEST_ROOT/args-build-1"

# 5b: Second run: image exists & hash matches -> skips build
rm -f "$TEST_ROOT/capture-build-2"
(
    cd "$TEST_ROOT/build-project"
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/config" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-build-run-2" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build-2" \
        late-podman
)
if [[ -f "$TEST_ROOT/capture-build-2" ]]; then
    echo "podman build should have been skipped on second run" >&2
    exit 1
fi

# 5c: Third run with --rebuild -> forces build with --no-cache
(
    cd "$TEST_ROOT/build-project"
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/config" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-build-run-3" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build-3" \
        late-podman --rebuild
)
[[ -f "$TEST_ROOT/capture-build-3" ]] || {
    echo "expected podman build to be called on --rebuild" >&2
    exit 1
}
tr '\0' '\n' < "$TEST_ROOT/capture-build-3" > "$TEST_ROOT/args-build-3"
assert_arg --no-cache "$TEST_ROOT/args-build-3"

# Test 6: Precedence: .late/podman-image over devcontainer.json
mkdir -p "$TEST_ROOT/dc-project/.late"
printf '%s\n' 'override.example/app:latest' > "$TEST_ROOT/dc-project/.late/podman-image"
(
    cd "$TEST_ROOT/dc-project"
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/config" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-override" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman
)
tr '\0' '\n' < "$TEST_ROOT/capture-override" > "$TEST_ROOT/args"
assert_arg 'override.example/app:latest'

# Test 7: Precedence: CLI --image over everything
(
    cd "$TEST_ROOT/dc-project"
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/config" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-cli" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman --image 'cli.example/app:1'
)
tr '\0' '\n' < "$TEST_ROOT/capture-cli" > "$TEST_ROOT/args"
assert_arg 'cli.example/app:1'

# Test 8: Error handling on missing argument
if PATH="$TEST_ROOT/bin:$PATH" HOME="$TEST_ROOT" TEST_ROOT="$TEST_ROOT" \
    PODMAN_CAPTURE="$TEST_ROOT/capture" PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
    "$TEST_ROOT/bin/late-podman" --image 2> "$TEST_ROOT/error"; then
    echo 'expected a missing --image value to fail' >&2
    exit 1
fi
grep -F -- '--image requires an argument' "$TEST_ROOT/error" >/dev/null

# Test 9: CLI -e, --env, remoteEnv, and TZ pass-through
mkdir -p "$TEST_ROOT/env-project/.devcontainer"
cat > "$TEST_ROOT/env-project/.devcontainer/devcontainer.json" <<'EOF'
{
  "name": "Env Dev Container",
  "image": "registry.example/env:1",
  "remoteEnv": {
    "DEVCONTAINER_REMOTE_VAR": "remote_value"
  }
}
EOF

(
    cd "$TEST_ROOT/env-project"
    MY_HOST_VAR="host_value" \
    TZ="Europe/Berlin" \
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/config" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-env" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman -e CUSTOM_EXPLICIT=explicit_val -e MY_HOST_VAR --env=ANOTHER_VAR=another_val
)

tr '\0' '\n' < "$TEST_ROOT/capture-env" > "$TEST_ROOT/args-env"
assert_arg 'DEVCONTAINER_REMOTE_VAR=remote_value' "$TEST_ROOT/args-env"
assert_arg 'CUSTOM_EXPLICIT=explicit_val' "$TEST_ROOT/args-env"
assert_arg 'MY_HOST_VAR=host_value' "$TEST_ROOT/args-env"
assert_arg 'ANOTHER_VAR=another_val' "$TEST_ROOT/args-env"
assert_arg 'TZ=Europe/Berlin' "$TEST_ROOT/args-env"

# Test 10: Git identity, safe.directory, and SSH agent socket pass-through
python3 -c "import socket; s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM); s.bind('$TEST_ROOT/ssh-mock.sock')"
cat > "$TEST_ROOT/mock-gitconfig" <<'EOF'
[user]
	name = Test Committer
	email = committer@example.com
	signingkey = ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGitKey
[gpg]
	format = ssh
[commit]
	gpgsign = true
EOF

(
    cd "$TEST_ROOT/env-project"
    SSH_AUTH_SOCK="$TEST_ROOT/ssh-mock.sock" \
    GIT_CONFIG_GLOBAL="$TEST_ROOT/mock-gitconfig" \
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/config" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-git-ssh" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman
)

tr '\0' '\n' < "$TEST_ROOT/capture-git-ssh" > "$TEST_ROOT/args-git-ssh"
assert_arg 'GIT_AUTHOR_NAME=Test Committer' "$TEST_ROOT/args-git-ssh"
assert_arg 'GIT_AUTHOR_EMAIL=committer@example.com' "$TEST_ROOT/args-git-ssh"
assert_arg "type=bind,src=$TEST_ROOT/ssh-mock.sock,target=/tmp/ssh-agent.sock" "$TEST_ROOT/args-git-ssh"
assert_arg 'SSH_AUTH_SOCK=/tmp/ssh-agent.sock' "$TEST_ROOT/args-git-ssh"

grep -F -- 'git config --global user.name' "$TEST_ROOT/args-git-ssh" >/dev/null || {
    echo "expected git config --global user.name in container args" >&2
    exit 1
}
grep -F -- 'command -v git' "$TEST_ROOT/args-git-ssh" >/dev/null || {
    echo "expected the container git setup to be guarded by command -v git (images without git must not die on it)" >&2
    exit 1
}
grep -F -- 'late-podman] git is missing from the container image' "$TEST_ROOT/args-git-ssh" >/dev/null || {
    echo "expected the container script to ensure git via the image package manager" >&2
    exit 1
}
grep -F -- 'git config --global gpg.format ssh' "$TEST_ROOT/args-git-ssh" >/dev/null || {
    echo "expected git config --global gpg.format ssh in container args" >&2
    exit 1
}
grep -F -- 'git config --global --add safe.directory /workspace' "$TEST_ROOT/args-git-ssh" >/dev/null || {
    echo "expected safe.directory in container args" >&2
    exit 1
}

# Test 11: devcontainer.json mounts with string and object formats and variable substitution
mkdir -p "$TEST_ROOT/mounts-project/.devcontainer"
cat > "$TEST_ROOT/mounts-project/.devcontainer/devcontainer.json" <<'EOF'
{
  "name": "Mounts Dev Container",
  "image": "registry.example/mounts:1",
  "mounts": [
    "source=${localWorkspaceFolder}/../path-to-your-mcp-server,target=/mcp-server,type=bind,consistency=cached",
    {
      "source": "${localWorkspaceFolder}/tools",
      "target": "/tools",
      "type": "bind",
      "readonly": true
    },
    {
      "source": "my-volume-${localWorkspaceFolderBasename}",
      "target": "/data",
      "type": "volume"
    }
  ],
  "containerEnv": {
    "PROJECT_NAME": "${localWorkspaceFolderBasename}",
    "HOST_HOME": "${localEnv:MY_TEST_HOME:/default/home}"
  },
  "postCreateCommand": "go mod tidy && cd /mcp-server && npm install"
}
EOF

(
    cd "$TEST_ROOT/mounts-project"
    MY_TEST_HOME="/custom/home" \
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/config" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-mounts" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman
)

tr '\0' '\n' < "$TEST_ROOT/capture-mounts" > "$TEST_ROOT/args-mounts"
assert_arg "source=$TEST_ROOT/mounts-project/../path-to-your-mcp-server,target=/mcp-server,type=bind,consistency=cached" "$TEST_ROOT/args-mounts"
assert_arg "type=bind,source=$TEST_ROOT/mounts-project/tools,target=/tools,ro=true" "$TEST_ROOT/args-mounts"
assert_arg "type=volume,source=my-volume-mounts-project,target=/data" "$TEST_ROOT/args-mounts"
assert_arg 'PROJECT_NAME=mounts-project' "$TEST_ROOT/args-mounts"
assert_arg 'HOST_HOME=/custom/home' "$TEST_ROOT/args-mounts"
assert_arg 'go mod tidy && cd /mcp-server && npm install' "$TEST_ROOT/args-mounts"

# Test 12: Devcontainer Dockerfile rebuild when .late/podman-image and build-hash exist
mkdir -p "$TEST_ROOT/rebuild-project/.devcontainer" "$TEST_ROOT/rebuild-project/.late"
cat > "$TEST_ROOT/rebuild-project/.devcontainer/devcontainer.json" <<'EOF'
{
  "name": "Rebuild Dev Container",
  "build": {
    "dockerfile": "Dockerfile"
  }
}
EOF
cat > "$TEST_ROOT/rebuild-project/.devcontainer/Dockerfile" <<'EOF'
FROM alpine:latest
RUN echo "original"
EOF

# Simulate a project where .late/podman-image and .late/build-hash were created
printf '%s\n' 'localhost/late-devcontainer-rebuild-project:latest' > "$TEST_ROOT/rebuild-project/.late/podman-image"
initial_hash=$(sha256sum "$TEST_ROOT/rebuild-project/.devcontainer/Dockerfile" "$TEST_ROOT/rebuild-project/.devcontainer/devcontainer.json" | awk '{print $1}')
printf '%s\n' "$initial_hash" > "$TEST_ROOT/rebuild-project/.late/build-hash"
touch "$TEST_ROOT/mock-image-exists"

# Modify the Dockerfile
cat > "$TEST_ROOT/rebuild-project/.devcontainer/Dockerfile" <<'EOF'
FROM alpine:latest
RUN echo "modified"
EOF

rm -f "$TEST_ROOT/capture-rebuild-build"
(
    cd "$TEST_ROOT/rebuild-project"
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/config" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-rebuild-run" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-rebuild-build" \
        late-podman --rebuild
)

[[ -f "$TEST_ROOT/capture-rebuild-build" ]] || {
    echo "expected podman build to be called on --rebuild even when .late/podman-image exists" >&2
    exit 1
}
tr '\0' '\n' < "$TEST_ROOT/capture-rebuild-build" > "$TEST_ROOT/args-rebuild-build"
assert_arg build "$TEST_ROOT/args-rebuild-build"
assert_arg --no-cache "$TEST_ROOT/args-rebuild-build"

# Test 13: Local devcontainer overrides (.devcontainer/devcontainer.local.json and .late/devcontainer.json)
mkdir -p "$TEST_ROOT/local-project/.devcontainer" "$TEST_ROOT/local-project/.late"
cat > "$TEST_ROOT/local-project/.devcontainer/devcontainer.json" <<'EOF'
{
  "name": "Local Override Base Container",
  "image": "registry.example/base:1",
  "mounts": [
    "source=${localWorkspaceFolder}/base-dir,target=/base-dir,type=bind"
  ],
  "containerEnv": {
    "BASE_VAR": "base_val",
    "SHARED_VAR": "from_base"
  }
}
EOF

cat > "$TEST_ROOT/local-project/.devcontainer/devcontainer.local.json" <<'EOF'
{
  "mounts": [
    "source=${localWorkspaceFolder}/devcontainer-local-dir,target=/local-dir,type=bind"
  ],
  "containerEnv": {
    "SHARED_VAR": "from_local",
    "LOCAL_VAR": "local_val"
  }
}
EOF

cat > "$TEST_ROOT/local-project/.late/devcontainer.json" <<'EOF'
{
  "mounts": [
    "source=${localWorkspaceFolder}/late-dir,target=/late-dir,type=bind"
  ],
  "containerEnv": {
    "LATE_VAR": "late_val"
  }
}
EOF

(
    cd "$TEST_ROOT/local-project"
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/config" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-local-override" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman
)

tr '\0' '\n' < "$TEST_ROOT/capture-local-override" > "$TEST_ROOT/args-local-override"
assert_arg "source=$TEST_ROOT/local-project/base-dir,target=/base-dir,type=bind" "$TEST_ROOT/args-local-override"
assert_arg "source=$TEST_ROOT/local-project/devcontainer-local-dir,target=/local-dir,type=bind" "$TEST_ROOT/args-local-override"
assert_arg "source=$TEST_ROOT/local-project/late-dir,target=/late-dir,type=bind" "$TEST_ROOT/args-local-override"
assert_arg 'BASE_VAR=base_val' "$TEST_ROOT/args-local-override"
assert_arg 'SHARED_VAR=from_local' "$TEST_ROOT/args-local-override"
assert_arg 'LOCAL_VAR=local_val' "$TEST_ROOT/args-local-override"
assert_arg 'LATE_VAR=late_val' "$TEST_ROOT/args-local-override"

# Test 14: Compaction-gateway env pass-through (the jev-gateway shim trio,
# plus the JEV_MODEL decisions-model pin that travels with it).
# Local mode keeps the capture clean (podman run is the only call).
(
    cd "$TEST_ROOT/env-project"
    JEV_API=gateway \
    JEV_GATEWAY_URL='http://127.0.0.1:8788/v1/systemone' \
    JEV_GATEWAY_API_KEY='shim-key' \
    JEV_MODEL='~typesafe/jev-lts' \
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/config" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-gateway" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman
)

tr '\0' '\n' < "$TEST_ROOT/capture-gateway" > "$TEST_ROOT/args-gateway"
assert_arg 'JEV_API=gateway' "$TEST_ROOT/args-gateway"
assert_arg 'JEV_GATEWAY_URL=http://127.0.0.1:8788/v1/systemone' "$TEST_ROOT/args-gateway"
assert_arg 'JEV_GATEWAY_API_KEY=shim-key' "$TEST_ROOT/args-gateway"
assert_arg 'JEV_MODEL=~typesafe/jev-lts' "$TEST_ROOT/args-gateway"

# Remote mode: the shim lives on THIS machine, but 127.0.0.1 inside the
# container is the Podman service host — the gateway URL must earn the same
# localhost warning OPENAI_BASE_URL gets. (The remote flow calls podman
# repeatedly and the mock capture holds only the last call, so this run
# asserts the warning, not the arguments.)
(
    cd "$TEST_ROOT/env-project"
    JEV_API=gateway \
    JEV_GATEWAY_URL='http://127.0.0.1:8788/v1/systemone' \
    JEV_GATEWAY_API_KEY='shim-key' \
    LATE_PODMAN_REMOTE=force \
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/config" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-gateway-remote" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build-remote" \
        late-podman
) 2> "$TEST_ROOT/gateway-stderr"

grep -F -- 'JEV_GATEWAY_URL points at localhost' "$TEST_ROOT/gateway-stderr" >/dev/null || {
    echo "expected the remote-mode localhost warning for JEV_GATEWAY_URL" >&2
    cat "$TEST_ROOT/gateway-stderr" >&2
    exit 1
}

# And unset stays unset: nothing JEV_* leaks into the container when the
# host never configured a gateway.
(
    cd "$TEST_ROOT/env-project"
    env -u JEV_API -u JEV_GATEWAY_URL -u JEV_GATEWAY_API_KEY -u JEV_MODEL \
        PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/config" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-gateway-off" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman
)
tr '\0' '\n' < "$TEST_ROOT/capture-gateway-off" > "$TEST_ROOT/args-gateway-off"
if grep -F -- 'JEV_' "$TEST_ROOT/args-gateway-off" >/dev/null; then
    echo "JEV_* forwarded although unset on the host" >&2
    exit 1
fi

# Test 15: Separate podman config file resolution, mounts, and staging
mkdir -p "$TEST_ROOT/cfg-default-project/.late" \
    "$TEST_ROOT/cfg-xdg/late/skills/demo" \
    "$TEST_ROOT/cfg-project/.late" \
    "$TEST_ROOT/cfg-explicit"
printf '%s\n' 'registry.example/cfg:1' > "$TEST_ROOT/cfg-default-project/.late/podman-image"
printf '%s\n' 'registry.example/cfg:1' > "$TEST_ROOT/cfg-project/.late/podman-image"
printf '{"openai_model":"host-model"}\n' > "$TEST_ROOT/cfg-xdg/late/config.json"
printf '{"mcpServers":{"demo":{"command":"echo"}}}\n' > "$TEST_ROOT/cfg-xdg/late/mcp_config.json"
printf 'skill-file\n' > "$TEST_ROOT/cfg-xdg/late/skills/demo/SKILL.md"
printf 'secret-dotfile\n' > "$TEST_ROOT/cfg-xdg/late/.hidden-marker"

# 15a: Default behavior when no podman-config.json exists
(
    cd "$TEST_ROOT/cfg-default-project"
    env -u LATE_PODMAN_CONFIG \
        PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/cfg-xdg" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-cfg-default" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman
)
tr '\0' '\n' < "$TEST_ROOT/capture-cfg-default" > "$TEST_ROOT/args-cfg-default"
assert_arg "type=bind,src=$TEST_ROOT/cfg-xdg/late,target=/root/.config/late,ro=true" "$TEST_ROOT/args-cfg-default"
refute_arg "type=bind,src=$TEST_ROOT/cfg-xdg/late,target=/late-podman/host-config,ro=true" "$TEST_ROOT/args-cfg-default"

# 15b: Auto-discovery of $XDG_CONFIG_HOME/late/podman-config.json
printf '{"openai_model":"user-podman-model"}\n' > "$TEST_ROOT/cfg-xdg/late/podman-config.json"
(
    cd "$TEST_ROOT/cfg-default-project"
    env -u LATE_PODMAN_CONFIG \
        PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/cfg-xdg" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-cfg-user" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman
) 2> "$TEST_ROOT/cfg-user-stderr"
tr '\0' '\n' < "$TEST_ROOT/capture-cfg-user" > "$TEST_ROOT/args-cfg-user"
assert_arg "type=bind,src=$TEST_ROOT/cfg-xdg/late,target=/late-podman/host-config,ro=true" "$TEST_ROOT/args-cfg-user"
assert_arg "type=bind,src=$TEST_ROOT/cfg-xdg/late/podman-config.json,target=/late-podman/config.json,ro=true" "$TEST_ROOT/args-cfg-user"
refute_arg "type=bind,src=$TEST_ROOT/cfg-xdg/late,target=/root/.config/late,ro=true" "$TEST_ROOT/args-cfg-user"
grep -F -- "note: using Late config $TEST_ROOT/cfg-xdg/late/podman-config.json" "$TEST_ROOT/cfg-user-stderr" >/dev/null || {
    echo "expected notice naming user podman-config.json" >&2
    exit 1
}
grep -F -- 'cp /late-podman/config.json /root/.config/late/config.json' "$TEST_ROOT/args-cfg-user" >/dev/null || {
    echo "expected container script to stage /late-podman/config.json" >&2
    exit 1
}

# 15c: Precedence: .late/podman-config.json > $XDG_CONFIG_HOME/late/podman-config.json
printf '{"openai_model":"project-podman-model"}\n' > "$TEST_ROOT/cfg-project/.late/podman-config.json"
(
    cd "$TEST_ROOT/cfg-project"
    env -u LATE_PODMAN_CONFIG \
        PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/cfg-xdg" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-cfg-project" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman
)
tr '\0' '\n' < "$TEST_ROOT/capture-cfg-project" > "$TEST_ROOT/args-cfg-project"
assert_arg "type=bind,src=$TEST_ROOT/cfg-project/.late/podman-config.json,target=/late-podman/config.json,ro=true" "$TEST_ROOT/args-cfg-project"

# 15d: Precedence: LATE_PODMAN_CONFIG > .late/podman-config.json
printf '{"openai_model":"env-podman-model"}\n' > "$TEST_ROOT/cfg-explicit/env-config.json"
(
    cd "$TEST_ROOT/cfg-project"
    LATE_PODMAN_CONFIG="$TEST_ROOT/cfg-explicit/env-config.json" \
        PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/cfg-xdg" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-cfg-env" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman
)
tr '\0' '\n' < "$TEST_ROOT/capture-cfg-env" > "$TEST_ROOT/args-cfg-env"
assert_arg "type=bind,src=$TEST_ROOT/cfg-explicit/env-config.json,target=/late-podman/config.json,ro=true" "$TEST_ROOT/args-cfg-env"

# 15e: Precedence: --config FILE and --config=FILE (relative path) > LATE_PODMAN_CONFIG
printf '{"openai_model":"cli-podman-model"}\n' > "$TEST_ROOT/cfg-project/custom-podman.json"
(
    cd "$TEST_ROOT/cfg-project"
    LATE_PODMAN_CONFIG="$TEST_ROOT/cfg-explicit/env-config.json" \
        PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/cfg-xdg" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-cfg-cli" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman --config ./custom-podman.json
)
tr '\0' '\n' < "$TEST_ROOT/capture-cfg-cli" > "$TEST_ROOT/args-cfg-cli"
assert_arg "type=bind,src=$TEST_ROOT/cfg-project/custom-podman.json,target=/late-podman/config.json,ro=true" "$TEST_ROOT/args-cfg-cli"

(
    cd "$TEST_ROOT/cfg-project"
    LATE_PODMAN_CONFIG="$TEST_ROOT/cfg-explicit/env-config.json" \
        PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/cfg-xdg" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-cfg-cli-eq" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman --config=./custom-podman.json
)
tr '\0' '\n' < "$TEST_ROOT/capture-cfg-cli-eq" > "$TEST_ROOT/args-cfg-cli-eq"
assert_arg "type=bind,src=$TEST_ROOT/cfg-project/custom-podman.json,target=/late-podman/config.json,ro=true" "$TEST_ROOT/args-cfg-cli-eq"

# 15f: Works when $XDG_CONFIG_HOME/late does not exist at all
(
    cd "$TEST_ROOT/cfg-project"
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/no-such-xdg" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-cfg-no-dir" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman --config "$TEST_ROOT/cfg-explicit/env-config.json"
)
tr '\0' '\n' < "$TEST_ROOT/capture-cfg-no-dir" > "$TEST_ROOT/args-cfg-no-dir"
assert_arg "type=bind,src=$TEST_ROOT/cfg-explicit/env-config.json,target=/late-podman/config.json,ro=true" "$TEST_ROOT/args-cfg-no-dir"
if grep -F -- 'target=/late-podman/host-config' "$TEST_ROOT/args-cfg-no-dir" >/dev/null; then
    echo "unexpected /late-podman/host-config mount when host config dir does not exist" >&2
    exit 1
fi

# 15g: Error handling for --config and LATE_PODMAN_CONFIG
if (cd "$TEST_ROOT/cfg-project" && PATH="$TEST_ROOT/bin:$PATH" TEST_ROOT="$TEST_ROOT" \
    XDG_CONFIG_HOME="$TEST_ROOT/cfg-xdg" PODMAN_CAPTURE="$TEST_ROOT/capture" \
    PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
    late-podman --config 2> "$TEST_ROOT/cfg-err-1"); then
    echo "expected missing --config argument to fail" >&2
    exit 1
fi
grep -F -- '--config requires an argument' "$TEST_ROOT/cfg-err-1" >/dev/null

if (cd "$TEST_ROOT/cfg-project" && PATH="$TEST_ROOT/bin:$PATH" TEST_ROOT="$TEST_ROOT" \
    XDG_CONFIG_HOME="$TEST_ROOT/cfg-xdg" PODMAN_CAPTURE="$TEST_ROOT/capture" \
    PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
    late-podman --config= 2> "$TEST_ROOT/cfg-err-2"); then
    echo "expected empty --config= to fail" >&2
    exit 1
fi
grep -F -- '--config requires an argument' "$TEST_ROOT/cfg-err-2" >/dev/null

if (cd "$TEST_ROOT/cfg-project" && PATH="$TEST_ROOT/bin:$PATH" TEST_ROOT="$TEST_ROOT" \
    XDG_CONFIG_HOME="$TEST_ROOT/cfg-xdg" PODMAN_CAPTURE="$TEST_ROOT/capture" \
    PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
    late-podman --config "$TEST_ROOT/does-not-exist.json" 2> "$TEST_ROOT/cfg-err-3"); then
    echo "expected nonexistent --config file to fail" >&2
    exit 1
fi
grep -F -- '--config file not found' "$TEST_ROOT/cfg-err-3" >/dev/null

if (cd "$TEST_ROOT/cfg-project" && LATE_PODMAN_CONFIG="$TEST_ROOT/does-not-exist.json" \
    PATH="$TEST_ROOT/bin:$PATH" TEST_ROOT="$TEST_ROOT" \
    XDG_CONFIG_HOME="$TEST_ROOT/cfg-xdg" PODMAN_CAPTURE="$TEST_ROOT/capture" \
    PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
    late-podman 2> "$TEST_ROOT/cfg-err-4"); then
    echo "expected nonexistent LATE_PODMAN_CONFIG file to fail" >&2
    exit 1
fi
grep -F -- 'LATE_PODMAN_CONFIG file not found' "$TEST_ROOT/cfg-err-4" >/dev/null

# 15h: Remote mode stages podman config + host siblings into config volume,
# skips re-sync when unchanged, re-syncs on edit, and handles missing host dir
mkdir -p "$TEST_ROOT/cfg-remote-project/.late"
printf '%s\n' 'registry.example/cfg:1' > "$TEST_ROOT/cfg-remote-project/.late/podman-image"
printf '{"openai_model":"remote-podman-v1"}\n' > "$TEST_ROOT/cfg-remote-project/.late/podman-config.json"
chmod 0644 "$TEST_ROOT/cfg-remote-project/.late/podman-config.json"

rm -f "$TEST_ROOT/sync-cfg-tar-1"
(
    cd "$TEST_ROOT/cfg-remote-project"
    LATE_PODMAN_REMOTE=force \
    LATE_PODMAN_SKIP_BIND_PROBE=1 \
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/cfg-xdg" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-cfg-remote-1-last" \
        PODMAN_RUN_CAPTURE="$TEST_ROOT/capture-cfg-remote-1" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        PODMAN_SYNC_CONFIG_CAPTURE="$TEST_ROOT/sync-cfg-tar-1" \
        late-podman
)
[[ -s "$TEST_ROOT/sync-cfg-tar-1" ]] || {
    echo "expected remote config sync tar archive" >&2
    exit 1
}
mkdir -p "$TEST_ROOT/sync-extract-1"
tar -xf "$TEST_ROOT/sync-cfg-tar-1" -C "$TEST_ROOT/sync-extract-1"
grep -Fx -- '{"openai_model":"remote-podman-v1"}' "$TEST_ROOT/sync-extract-1/config.json" >/dev/null || {
    echo "expected podman-config.json staged as config.json in remote volume" >&2
    exit 1
}
[[ "$(stat -c '%a' "$TEST_ROOT/sync-extract-1/config.json")" == "600" ]] || {
    echo "expected staged config.json mode 600 in remote volume" >&2
    exit 1
}
grep -Fx -- '{"mcpServers":{"demo":{"command":"echo"}}}' "$TEST_ROOT/sync-extract-1/mcp_config.json" >/dev/null || {
    echo "expected sibling mcp_config.json preserved in remote volume" >&2
    exit 1
}
[[ -f "$TEST_ROOT/sync-extract-1/skills/demo/SKILL.md" ]] || {
    echo "expected sibling skills preserved in remote volume" >&2
    exit 1
}
tr '\0' '\n' < "$TEST_ROOT/capture-cfg-remote-1" > "$TEST_ROOT/args-cfg-remote-1"
assert_arg 'type=volume,source=late-podman-config-cfg-remote-project,target=/root/.config/late,ro=true' "$TEST_ROOT/args-cfg-remote-1"

# Second run with unchanged config skips config sync
rm -f "$TEST_ROOT/sync-cfg-tar-2"
(
    cd "$TEST_ROOT/cfg-remote-project"
    LATE_PODMAN_REMOTE=force \
    LATE_PODMAN_SKIP_BIND_PROBE=1 \
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/cfg-xdg" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-cfg-remote-2" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        PODMAN_SYNC_CONFIG_CAPTURE="$TEST_ROOT/sync-cfg-tar-2" \
        late-podman
)
if [[ -e "$TEST_ROOT/sync-cfg-tar-2" ]]; then
    echo "expected unchanged config not to re-sync in remote mode" >&2
    exit 1
fi

# Editing podman-config.json triggers re-sync
printf '{"openai_model":"remote-podman-v2"}\n' > "$TEST_ROOT/cfg-remote-project/.late/podman-config.json"
rm -f "$TEST_ROOT/sync-cfg-tar-3"
(
    cd "$TEST_ROOT/cfg-remote-project"
    LATE_PODMAN_REMOTE=force \
    LATE_PODMAN_SKIP_BIND_PROBE=1 \
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/cfg-xdg" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-cfg-remote-3" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        PODMAN_SYNC_CONFIG_CAPTURE="$TEST_ROOT/sync-cfg-tar-3" \
        late-podman
)
mkdir -p "$TEST_ROOT/sync-extract-3"
tar -xf "$TEST_ROOT/sync-cfg-tar-3" -C "$TEST_ROOT/sync-extract-3"
grep -Fx -- '{"openai_model":"remote-podman-v2"}' "$TEST_ROOT/sync-extract-3/config.json" >/dev/null || {
    echo "expected updated podman-config.json after edit in remote mode" >&2
    exit 1
}

# Remote mode without host $XDG_CONFIG_HOME/late still syncs podman-config.json
rm -f "$TEST_ROOT/sync-cfg-tar-4"
(
    cd "$TEST_ROOT/cfg-remote-project"
    LATE_PODMAN_REMOTE=force \
    LATE_PODMAN_SKIP_BIND_PROBE=1 \
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/no-such-xdg" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-cfg-remote-4" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        PODMAN_SYNC_CONFIG_CAPTURE="$TEST_ROOT/sync-cfg-tar-4" \
        late-podman
)
mkdir -p "$TEST_ROOT/sync-extract-4"
tar -xf "$TEST_ROOT/sync-cfg-tar-4" -C "$TEST_ROOT/sync-extract-4"
grep -Fx -- '{"openai_model":"remote-podman-v2"}' "$TEST_ROOT/sync-extract-4/config.json" >/dev/null || {
    echo "expected podman-config.json synced even without host config dir" >&2
    exit 1
}

# Remote mode with LATE_PODMAN_SYNC=none warns about config not copied
(
    cd "$TEST_ROOT/cfg-remote-project"
    LATE_PODMAN_REMOTE=force \
    LATE_PODMAN_SKIP_BIND_PROBE=1 \
    LATE_PODMAN_SYNC=none \
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/cfg-xdg" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-cfg-remote-none" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman
) 2> "$TEST_ROOT/cfg-remote-none-stderr"
grep -F -- 'not copied to the service host (LATE_PODMAN_SYNC=none)' "$TEST_ROOT/cfg-remote-none-stderr" >/dev/null || {
    echo "expected warning when LATE_PODMAN_SYNC=none skips config sync" >&2
    exit 1
}

# 15i: Verify container staging snippet behavior directly (symlinks siblings + dotfiles,
# skips host config.json, copies podman config as 0600, sets dir 0700)
stage_test="$TEST_ROOT/stage-test"
mkdir -p "$stage_test/late-podman/host-config/skills/demo" "$stage_test/root/.config"
printf '{"host":true}\n' > "$stage_test/late-podman/host-config/config.json"
printf '{"mcp":true}\n' > "$stage_test/late-podman/host-config/mcp_config.json"
printf 'dot\n' > "$stage_test/late-podman/host-config/.hidden"
printf '{"podman":true}\n' > "$stage_test/late-podman/config.json"
chmod 0644 "$stage_test/late-podman/config.json"

bash -c '
set -e
root=$1
if [[ -f "$root/late-podman/config.json" ]]; then
    mkdir -p "$root/root/.config/late"
    chmod 0700 "$root/root/.config/late"
    if [[ -d "$root/late-podman/host-config" ]]; then
        for entry in "$root/late-podman/host-config"/* "$root/late-podman/host-config"/.[!.]* "$root/late-podman/host-config"/..?*; do
            [[ -e "$entry" || -L "$entry" ]] || continue
            name=$(basename "$entry")
            [[ "$name" == "config.json" ]] && continue
            ln -sfn "$entry" "$root/root/.config/late/$name"
        done
    fi
    cp "$root/late-podman/config.json" "$root/root/.config/late/config.json"
    chmod 0600 "$root/root/.config/late/config.json"
fi
' _ "$stage_test"

[[ "$(stat -c '%a' "$stage_test/root/.config/late")" == "700" ]] || {
    echo "expected staged config dir mode 700" >&2
    exit 1
}
[[ "$(stat -c '%a' "$stage_test/root/.config/late/config.json")" == "600" ]] || {
    echo "expected staged config.json mode 600" >&2
    exit 1
}
[[ ! -L "$stage_test/root/.config/late/config.json" ]] || {
    echo "expected staged config.json to be a regular file copy, not symlink" >&2
    exit 1
}
grep -Fx -- '{"podman":true}' "$stage_test/root/.config/late/config.json" >/dev/null || {
    echo "expected staged config.json to contain podman config" >&2
    exit 1
}
[[ -L "$stage_test/root/.config/late/mcp_config.json" ]] || {
    echo "expected mcp_config.json to be symlinked" >&2
    exit 1
}
[[ -L "$stage_test/root/.config/late/.hidden" ]] || {
    echo "expected dotfile .hidden to be symlinked" >&2
    exit 1
}
[[ -L "$stage_test/root/.config/late/skills" ]] || {
    echo "expected skills dir to be symlinked" >&2
    exit 1
}

# Test 16: Launcher provenance env (LATE_PODMAN_WORKSPACE,
# LATE_PODMAN_CONFIG_ORIGIN, LATE_PODMAN_CONFIG_SOURCE). These are debugging
# output only, so every case below also re-asserts the config mount it runs
# under: adding the variables must not have weakened ro=true or the precedence.
mkdir -p "$TEST_ROOT/dbg-xdg/late" "$TEST_ROOT/dbg-project/.late" "$TEST_ROOT/dbg-explicit"
printf '%s\n' 'registry.example/dbg:1' > "$TEST_ROOT/dbg-project/.late/podman-image"
printf '{"openai_model":"dbg-host-model"}\n' > "$TEST_ROOT/dbg-xdg/late/config.json"
printf '{"openai_model":"dbg-override-model"}\n' > "$TEST_ROOT/dbg-explicit/other.json"

# 16a: No config file resolved: all three variables are still forwarded, SOURCE
# set-but-empty, and the origin is the host config directory the container sees.
(
    cd "$TEST_ROOT/dbg-project"
    env -u LATE_PODMAN_CONFIG \
        PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/dbg-xdg" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-dbg-dir" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman
)
tr '\0' '\n' < "$TEST_ROOT/capture-dbg-dir" > "$TEST_ROOT/args-dbg-dir"
assert_arg "LATE_PODMAN_WORKSPACE=$TEST_ROOT/dbg-project" "$TEST_ROOT/args-dbg-dir"
assert_arg 'LATE_PODMAN_CONFIG_ORIGIN=host-config-dir' "$TEST_ROOT/args-dbg-dir"
assert_arg 'LATE_PODMAN_CONFIG_SOURCE=' "$TEST_ROOT/args-dbg-dir"
assert_arg "type=bind,src=$TEST_ROOT/dbg-xdg/late,target=/root/.config/late,ro=true" "$TEST_ROOT/args-dbg-dir"

# 16b: A workspace project file is the more specific origin: workspace-project,
# and SOURCE is that file, which is still bind-mounted ro=true.
printf '{"openai_model":"dbg-project-model"}\n' > "$TEST_ROOT/dbg-project/.late/podman-config.json"
(
    cd "$TEST_ROOT/dbg-project"
    env -u LATE_PODMAN_CONFIG \
        PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/dbg-xdg" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-dbg-project" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman
)
tr '\0' '\n' < "$TEST_ROOT/capture-dbg-project" > "$TEST_ROOT/args-dbg-project"
assert_arg "LATE_PODMAN_WORKSPACE=$TEST_ROOT/dbg-project" "$TEST_ROOT/args-dbg-project"
assert_arg 'LATE_PODMAN_CONFIG_ORIGIN=workspace-project' "$TEST_ROOT/args-dbg-project"
assert_arg "LATE_PODMAN_CONFIG_SOURCE=$TEST_ROOT/dbg-project/.late/podman-config.json" "$TEST_ROOT/args-dbg-project"
assert_arg "type=bind,src=$TEST_ROOT/dbg-project/.late/podman-config.json,target=/late-podman/config.json,ro=true" "$TEST_ROOT/args-dbg-project"

# 16c: LATE_PODMAN_CONFIG wins precedence, so the label is override and the
# project file is neither named nor mounted (it exists in this workspace).
(
    cd "$TEST_ROOT/dbg-project"
    LATE_PODMAN_CONFIG="$TEST_ROOT/dbg-explicit/other.json" \
        PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/dbg-xdg" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-dbg-env" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman
)
tr '\0' '\n' < "$TEST_ROOT/capture-dbg-env" > "$TEST_ROOT/args-dbg-env"
assert_arg "LATE_PODMAN_WORKSPACE=$TEST_ROOT/dbg-project" "$TEST_ROOT/args-dbg-env"
assert_arg 'LATE_PODMAN_CONFIG_ORIGIN=override' "$TEST_ROOT/args-dbg-env"
assert_arg "LATE_PODMAN_CONFIG_SOURCE=$TEST_ROOT/dbg-explicit/other.json" "$TEST_ROOT/args-dbg-env"
refute_arg "LATE_PODMAN_CONFIG_SOURCE=$TEST_ROOT/dbg-project/.late/podman-config.json" "$TEST_ROOT/args-dbg-env"
refute_arg "type=bind,src=$TEST_ROOT/dbg-project/.late/podman-config.json,target=/late-podman/config.json,ro=true" "$TEST_ROOT/args-dbg-env"
assert_arg "type=bind,src=$TEST_ROOT/dbg-explicit/other.json,target=/late-podman/config.json,ro=true" "$TEST_ROOT/args-dbg-env"

# 16d: --config outranks LATE_PODMAN_CONFIG and is also override; the label
# follows the branch that decided the file, not the variable that was set.
printf '{"openai_model":"dbg-cli-model"}\n' > "$TEST_ROOT/dbg-project/cli-podman.json"
(
    cd "$TEST_ROOT/dbg-project"
    LATE_PODMAN_CONFIG="$TEST_ROOT/dbg-explicit/other.json" \
        PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/dbg-xdg" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-dbg-cli" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman --config ./cli-podman.json
)
tr '\0' '\n' < "$TEST_ROOT/capture-dbg-cli" > "$TEST_ROOT/args-dbg-cli"
assert_arg "LATE_PODMAN_WORKSPACE=$TEST_ROOT/dbg-project" "$TEST_ROOT/args-dbg-cli"
assert_arg 'LATE_PODMAN_CONFIG_ORIGIN=override' "$TEST_ROOT/args-dbg-cli"
assert_arg "LATE_PODMAN_CONFIG_SOURCE=$TEST_ROOT/dbg-project/cli-podman.json" "$TEST_ROOT/args-dbg-cli"
assert_arg "type=bind,src=$TEST_ROOT/dbg-project/cli-podman.json,target=/late-podman/config.json,ro=true" "$TEST_ROOT/args-dbg-cli"

# 16e: The host config directory's own podman-config.json has no name of its
# own, so the more specific staged-copy label applies: it is bind-staged under
# /late-podman/ for the container script to copy. Both mounts stay ro=true.
printf '{"openai_model":"dbg-user-podman-model"}\n' > "$TEST_ROOT/dbg-xdg/late/podman-config.json"
mkdir -p "$TEST_ROOT/dbg-plain-project/.late"
printf '%s\n' 'registry.example/dbg:1' > "$TEST_ROOT/dbg-plain-project/.late/podman-image"
(
    cd "$TEST_ROOT/dbg-plain-project"
    env -u LATE_PODMAN_CONFIG \
        PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/dbg-xdg" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-dbg-staged" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman
)
tr '\0' '\n' < "$TEST_ROOT/capture-dbg-staged" > "$TEST_ROOT/args-dbg-staged"
assert_arg "LATE_PODMAN_WORKSPACE=$TEST_ROOT/dbg-plain-project" "$TEST_ROOT/args-dbg-staged"
assert_arg 'LATE_PODMAN_CONFIG_ORIGIN=staged-copy' "$TEST_ROOT/args-dbg-staged"
assert_arg "LATE_PODMAN_CONFIG_SOURCE=$TEST_ROOT/dbg-xdg/late/podman-config.json" "$TEST_ROOT/args-dbg-staged"
assert_arg "type=bind,src=$TEST_ROOT/dbg-xdg/late,target=/late-podman/host-config,ro=true" "$TEST_ROOT/args-dbg-staged"
assert_arg "type=bind,src=$TEST_ROOT/dbg-xdg/late/podman-config.json,target=/late-podman/config.json,ro=true" "$TEST_ROOT/args-dbg-staged"

# 16f: Remote mode stages into the config volume at /root/.config/late, which
# is not a copy under /late-podman/, so the branch label still says
# workspace-project. The volume mount stays ro=true.
mkdir -p "$TEST_ROOT/dbg-remote-project/.late"
printf '%s\n' 'registry.example/dbg:1' > "$TEST_ROOT/dbg-remote-project/.late/podman-image"
printf '{"openai_model":"dbg-remote-model"}\n' > "$TEST_ROOT/dbg-remote-project/.late/podman-config.json"
(
    cd "$TEST_ROOT/dbg-remote-project"
    LATE_PODMAN_REMOTE=force \
    LATE_PODMAN_SKIP_BIND_PROBE=1 \
    env -u LATE_PODMAN_CONFIG \
        PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/dbg-xdg" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-dbg-remote-last" \
        PODMAN_RUN_CAPTURE="$TEST_ROOT/capture-dbg-remote" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman
)
tr '\0' '\n' < "$TEST_ROOT/capture-dbg-remote" > "$TEST_ROOT/args-dbg-remote"
assert_arg "LATE_PODMAN_WORKSPACE=$TEST_ROOT/dbg-remote-project" "$TEST_ROOT/args-dbg-remote"
assert_arg 'LATE_PODMAN_CONFIG_ORIGIN=workspace-project' "$TEST_ROOT/args-dbg-remote"
assert_arg "LATE_PODMAN_CONFIG_SOURCE=$TEST_ROOT/dbg-remote-project/.late/podman-config.json" "$TEST_ROOT/args-dbg-remote"
assert_arg 'type=volume,source=late-podman-config-dbg-remote-project,target=/root/.config/late,ro=true' "$TEST_ROOT/args-dbg-remote"

# 16g: Quoting: a workspace and a config path containing spaces must arrive as
# one argument each, and must still mount.
mkdir -p "$TEST_ROOT/dbg space/.late"
printf '%s\n' 'registry.example/dbg:1' > "$TEST_ROOT/dbg space/.late/podman-image"
printf '{"openai_model":"dbg-space-model"}\n' > "$TEST_ROOT/dbg space/.late/podman-config.json"
(
    cd "$TEST_ROOT/dbg space"
    env -u LATE_PODMAN_CONFIG \
        PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/dbg-space-xdg" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-dbg-space" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman
)
tr '\0' '\n' < "$TEST_ROOT/capture-dbg-space" > "$TEST_ROOT/args-dbg-space"
assert_arg "LATE_PODMAN_WORKSPACE=$TEST_ROOT/dbg space" "$TEST_ROOT/args-dbg-space"
assert_arg 'LATE_PODMAN_CONFIG_ORIGIN=workspace-project' "$TEST_ROOT/args-dbg-space"
assert_arg "LATE_PODMAN_CONFIG_SOURCE=$TEST_ROOT/dbg space/.late/podman-config.json" "$TEST_ROOT/args-dbg-space"
assert_arg "type=bind,src=$TEST_ROOT/dbg space,target=/workspace" "$TEST_ROOT/args-dbg-space"
assert_arg "type=bind,src=$TEST_ROOT/dbg space/.late/podman-config.json,target=/late-podman/config.json,ro=true" "$TEST_ROOT/args-dbg-space"

# Test 17: The 2.2.0 deltas re-landed on the fork's launcher: --nvidia, the
# per-run folder trust (LATE_TRUST_EPHEMERAL + --trust-folder, dropped for a
# safe-mode request), and VTE_VERSION forwarding.

# container_trust_argv CAPTURE OUT: pull the inner container script out of a
# captured 'podman run', swap /usr/local/bin/late for a stub that prints the
# argv it receives, and run the trust/exec tail with the late args the launcher
# handed to the container. OUT holds the argument list Late would start with,
# one per line, so assert_arg/refute_arg work on it.
container_trust_argv() {
    local capture=$1 out=$2
    local driver="$TEST_ROOT/trust-driver.sh"
    python3 - "$capture" "$driver" "$TEST_ROOT/bin/late-stub" <<'PY'
import shlex, sys

capture, driver, stub = sys.argv[1], sys.argv[2], sys.argv[3]
args = open(capture, 'rb').read().split(b'\0')
index = args.index(b'-c')
script = args[index + 1].decode()
# '-c' SCRIPT late-podman git_setup post_create post_create_hash per_run <LATE_ARGS...>
late_args = [a.decode() for a in args[index + 7:] if a]
start = script.index('trust_arg=')
tail = script[start:].replace('/usr/local/bin/late', stub)
if '/usr/local/bin/late' in tail:
    sys.exit('expected the container tail to exec the late path')
with open(driver, 'w') as handle:
    handle.write('set -- ' + ' '.join(shlex.quote(a) for a in late_args) + '\n')
    handle.write(tail)
    handle.write('\n')
PY
    bash "$driver" > "$out"
    rm -f "$driver"
}

printf '#!/usr/bin/env bash\nfor a in "$@"; do echo "$a"; done\n' > "$TEST_ROOT/bin/late-stub"
chmod +x "$TEST_ROOT/bin/late-stub"

# 17a: A plain run requests ephemeral folder trust (the container trusts the
# mounted workspace for this run only, without persisting it), exposes no GPU,
# and still never passes the promise flag.
(
    cd "$TEST_ROOT/env-project"
    env -u VTE_VERSION \
        PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/config" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-trust-default" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman -- --prompt 'hello'
)
tr '\0' '\n' < "$TEST_ROOT/capture-trust-default" > "$TEST_ROOT/args-trust-default"
assert_arg 'LATE_TRUST_EPHEMERAL=1' "$TEST_ROOT/args-trust-default"
refute_arg '--device' "$TEST_ROOT/args-trust-default"
refute_arg 'nvidia.com/gpu=all' "$TEST_ROOT/args-trust-default"
if grep -F -- 'VTE_VERSION' "$TEST_ROOT/args-trust-default" >/dev/null; then
    echo "VTE_VERSION forwarded although unset on the host" >&2
    exit 1
fi
if grep -F -- '--i-promise-i-have-backups-and-will-not-file-issues' "$TEST_ROOT/args-trust-default" >/dev/null; then
    echo "the trust plumbing must not bring the promise flag back" >&2
    exit 1
fi

container_trust_argv "$TEST_ROOT/capture-trust-default" "$TEST_ROOT/trust-default"
assert_arg '--trust-folder' "$TEST_ROOT/trust-default"
assert_arg '--prompt' "$TEST_ROOT/trust-default"
assert_arg 'hello' "$TEST_ROOT/trust-default"

# 17b: A safe-mode request wins: the folder stays untrusted in the container.
(
    cd "$TEST_ROOT/env-project"
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/config" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-trust-safe" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman -- --safe-mode
)
tr '\0' '\n' < "$TEST_ROOT/capture-trust-safe" > "$TEST_ROOT/args-trust-safe"
assert_arg '--safe-mode' "$TEST_ROOT/args-trust-safe"
container_trust_argv "$TEST_ROOT/capture-trust-safe" "$TEST_ROOT/trust-safe"
refute_arg '--trust-folder' "$TEST_ROOT/trust-safe"
assert_arg '--safe-mode' "$TEST_ROOT/trust-safe"

(
    cd "$TEST_ROOT/env-project"
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/config" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-trust-short" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman -- -safe-mode=plan
)
container_trust_argv "$TEST_ROOT/capture-trust-short" "$TEST_ROOT/trust-short"
refute_arg '--trust-folder' "$TEST_ROOT/trust-short"
assert_arg '-safe-mode=plan' "$TEST_ROOT/trust-short"

# 17c: --nvidia adds the CDI device the NVIDIA Container Toolkit provides, and
# the fork's --nvidia= form behaves like the flag (false leaves it out, anything
# else is refused rather than silently enabling a GPU).
(
    cd "$TEST_ROOT/env-project"
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/config" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-nvidia" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman --nvidia -- --prompt 'hello'
)
tr '\0' '\n' < "$TEST_ROOT/capture-nvidia" > "$TEST_ROOT/args-nvidia"
assert_arg '--device' "$TEST_ROOT/args-nvidia"
assert_arg 'nvidia.com/gpu=all' "$TEST_ROOT/args-nvidia"
assert_arg 'hello' "$TEST_ROOT/args-nvidia"

(
    cd "$TEST_ROOT/env-project"
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/config" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-nvidia-false" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman --nvidia=false
)
tr '\0' '\n' < "$TEST_ROOT/capture-nvidia-false" > "$TEST_ROOT/args-nvidia-false"
refute_arg 'nvidia.com/gpu=all' "$TEST_ROOT/args-nvidia-false"

if (cd "$TEST_ROOT/env-project" && PATH="$TEST_ROOT/bin:$PATH" TEST_ROOT="$TEST_ROOT" \
    XDG_CONFIG_HOME="$TEST_ROOT/config" PODMAN_CAPTURE="$TEST_ROOT/capture" \
    PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
    late-podman --nvidia=maybe 2> "$TEST_ROOT/nvidia-err"); then
    echo "expected --nvidia=maybe to fail" >&2
    exit 1
fi
grep -F -- '--nvidia takes no argument' "$TEST_ROOT/nvidia-err" >/dev/null

# 17d: --nvidia is documented in the usage output.
PATH="$TEST_ROOT/bin:$PATH" PODMAN_CAPTURE="$TEST_ROOT/capture-help" \
    "$TEST_ROOT/bin/late-podman" --help > "$TEST_ROOT/help"
grep -F -- '[--nvidia]' "$TEST_ROOT/help" >/dev/null || {
    echo "expected [--nvidia] in the usage line" >&2
    exit 1
}
grep -Fx -- '  --nvidia         Expose NVIDIA GPUs (requires the NVIDIA Container Toolkit with CDI)' "$TEST_ROOT/help" >/dev/null || {
    echo "expected the --nvidia option to be documented" >&2
    exit 1
}

# 17e: VTE_VERSION is forwarded when the host terminal exports it, so the
# container's VTE extensions match the terminal Late is talking to.
(
    cd "$TEST_ROOT/env-project"
    VTE_VERSION='0.78.0' \
        PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/config" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-vte" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman
)
tr '\0' '\n' < "$TEST_ROOT/capture-vte" > "$TEST_ROOT/args-vte"
assert_arg 'VTE_VERSION=0.78.0' "$TEST_ROOT/args-vte"

# 17f: JEV_MODEL is forwarded on its own, without the gateway trio: it pins the
# JEV decisions model id, and config.json (which outranks it) already reaches
# the container through the config mount, so only the env knob needs shipping.
(
    cd "$TEST_ROOT/env-project"
    JEV_MODEL='~typesafe/jev-lts' \
        PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/config" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-jev-model" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman
)
tr '\0' '\n' < "$TEST_ROOT/capture-jev-model" > "$TEST_ROOT/args-jev-model"
assert_arg 'JEV_MODEL=~typesafe/jev-lts' "$TEST_ROOT/args-jev-model"

(
    cd "$TEST_ROOT/env-project"
    env -u JEV_MODEL \
        PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/config" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-jev-model-off" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-build" \
        late-podman
)
tr '\0' '\n' < "$TEST_ROOT/capture-jev-model-off" > "$TEST_ROOT/args-jev-model-off"
if grep -F -- 'JEV_MODEL' "$TEST_ROOT/args-jev-model-off" >/dev/null; then
    echo "JEV_MODEL forwarded although unset on the host" >&2
    exit 1
fi

# Test 18: Report of paths the run deleted inside the container but left here.

# 18a: A file 'rm'ed inside the container survives on this machine because the
# copy back only adds and overwrites, so the run has to name it. The two volume
# inventories come from fixture files written deliberately unordered, which also
# proves the lists are sorted before they are diffed.
mkdir -p "$TEST_ROOT/delreport-project/.late" "$TEST_ROOT/delreport-volume" "$TEST_ROOT/del-xdg"
printf '%s\n' 'registry.example/del:1' > "$TEST_ROOT/delreport-project/.late/podman-image"
printf 'gone\n' > "$TEST_ROOT/delreport-project/gone.txt"
printf 'keep\n' > "$TEST_ROOT/delreport-project/keep.txt"
printf 'new\n' > "$TEST_ROOT/delreport-project/new.txt"
# What the volume holds once the run is over: gone.txt is not among it.
printf 'keep\n' > "$TEST_ROOT/delreport-volume/keep.txt"
printf 'new\n' > "$TEST_ROOT/delreport-volume/new.txt"
# Exactly what 'find /late-sync -mindepth 1' prints. The .late/podman entry of
# the pre-run list must never be reported: it is private state, not workspace.
cat > "$TEST_ROOT/inventory-before" <<'EOF'
/late-sync/keep.txt
/late-sync/.late/podman/sync-hash
/late-sync/gone.txt
EOF
cat > "$TEST_ROOT/inventory-after" <<'EOF'
/late-sync/new.txt
/late-sync/keep.txt
EOF

rm -f "$TEST_ROOT/inventory-second" "$TEST_ROOT/delreport-inventory-log"
(
    cd "$TEST_ROOT/delreport-project"
    LATE_PODMAN_REMOTE=force \
    LATE_PODMAN_SKIP_BIND_PROBE=1 \
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/del-xdg" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-delreport-last" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-delreport-build" \
        PODMAN_WS_TAR_DIR="$TEST_ROOT/delreport-volume" \
        PODMAN_WS_INVENTORY_BEFORE="$TEST_ROOT/inventory-before" \
        PODMAN_WS_INVENTORY_AFTER="$TEST_ROOT/inventory-after" \
        PODMAN_WS_INVENTORY_LOG="$TEST_ROOT/delreport-inventory-log" \
        late-podman
) 2> "$TEST_ROOT/delreport-stderr" || {
    echo "expected the run to exit 0 even while reporting a deletion" >&2
    cat "$TEST_ROOT/delreport-stderr" >&2
    exit 1
}

grep -F -- 'note: the run deleted 1 path inside the container that is still on this machine' "$TEST_ROOT/delreport-stderr" >/dev/null || {
    echo "expected the notice naming the 1 path the run deleted" >&2
    cat "$TEST_ROOT/delreport-stderr" >&2
    exit 1
}
grep -Fx -- 'late-podman:   gone.txt' "$TEST_ROOT/delreport-stderr" >/dev/null || {
    echo "expected gone.txt in the indented deletion list" >&2
    cat "$TEST_ROOT/delreport-stderr" >&2
    exit 1
}
if grep -F -- 'keep.txt' "$TEST_ROOT/delreport-stderr" >/dev/null ||
    grep -F -- 'new.txt' "$TEST_ROOT/delreport-stderr" >/dev/null; then
    echo "the deletion report must name only the path the run deleted" >&2
    exit 1
fi
if grep -F -- 'sync-hash' "$TEST_ROOT/delreport-stderr" >/dev/null ||
    grep -F -- 'late-podman:   .' "$TEST_ROOT/delreport-stderr" >/dev/null; then
    echo "the private state directory must never be reported as deleted" >&2
    exit 1
fi

delreport_list="$TEST_ROOT/delreport-project/.late/podman/deleted-in-session.txt"
[[ $(wc -l < "$delreport_list") -eq 1 ]] || {
    echo "expected deleted-in-session.txt to hold exactly one line" >&2
    cat "$delreport_list" >&2
    exit 1
}
grep -Fx -- 'gone.txt' "$delreport_list" >/dev/null || {
    echo "expected deleted-in-session.txt to name gone.txt" >&2
    exit 1
}

grep -F -- 'to apply the same deletions here' "$TEST_ROOT/delreport-stderr" >/dev/null || {
    echo "expected the hint that applies the deletions on this machine" >&2
    exit 1
}
grep -F -- '-a ".late/podman/deleted-in-session.txt"' "$TEST_ROOT/delreport-stderr" >/dev/null || {
    echo "expected the xargs hint to name the saved list relative to the workspace" >&2
    exit 1
}

# One inventory before the run and one after it; no more container starts.
[[ $(wc -l < "$TEST_ROOT/delreport-inventory-log") -eq 2 ]] || {
    echo "expected exactly 2 volume inventories, one before the run and one after" >&2
    cat "$TEST_ROOT/delreport-inventory-log" >&2
    exit 1
}

# 18b: A deleted directory is reported once, as the directory: the whole tree
# under it is implied, so listing the contents too would bury the one decision
# the user has to make. The trailing '/' belongs to the printed line only — the
# saved list is fed straight to 'rm -rf' by the xargs hint and must stay plain.
mkdir -p "$TEST_ROOT/deldir-project/.late" "$TEST_ROOT/deldir-project/old" \
    "$TEST_ROOT/deldir-volume" "$TEST_ROOT/deldir-xdg"
printf '%s\n' 'registry.example/del:1' > "$TEST_ROOT/deldir-project/.late/podman-image"
printf 'a\n' > "$TEST_ROOT/deldir-project/old/a.c"
printf 'b\n' > "$TEST_ROOT/deldir-project/old/b.c"
printf 'keep\n' > "$TEST_ROOT/deldir-project/keep.txt"
# The volume lost the whole directory; keep.txt is all it still holds.
printf 'keep\n' > "$TEST_ROOT/deldir-volume/keep.txt"
cat > "$TEST_ROOT/deldir-inventory-before" <<'EOF'
/late-sync/old
/late-sync/old/a.c
/late-sync/old/b.c
/late-sync/keep.txt
EOF
cat > "$TEST_ROOT/deldir-inventory-after" <<'EOF'
/late-sync/keep.txt
EOF

rm -f "$TEST_ROOT/inventory-second" "$TEST_ROOT/deldir-inventory-log"
(
    cd "$TEST_ROOT/deldir-project"
    LATE_PODMAN_REMOTE=force \
    LATE_PODMAN_SKIP_BIND_PROBE=1 \
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/deldir-xdg" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-deldir-last" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-deldir-build" \
        PODMAN_WS_TAR_DIR="$TEST_ROOT/deldir-volume" \
        PODMAN_WS_INVENTORY_BEFORE="$TEST_ROOT/deldir-inventory-before" \
        PODMAN_WS_INVENTORY_AFTER="$TEST_ROOT/deldir-inventory-after" \
        PODMAN_WS_INVENTORY_LOG="$TEST_ROOT/deldir-inventory-log" \
        late-podman
) 2> "$TEST_ROOT/deldir-stderr" || {
    echo "expected the deleted-directory run to exit 0 while reporting it" >&2
    cat "$TEST_ROOT/deldir-stderr" >&2
    exit 1
}

grep -F -- 'the run deleted 1 path inside the container' "$TEST_ROOT/deldir-stderr" >/dev/null || {
    echo "expected the collapsed directory to be counted as the 1 path it is" >&2
    cat "$TEST_ROOT/deldir-stderr" >&2
    exit 1
}
grep -Fx -- 'late-podman:   old/' "$TEST_ROOT/deldir-stderr" >/dev/null || {
    echo "expected the deleted directory itself, decorated with a trailing slash" >&2
    cat "$TEST_ROOT/deldir-stderr" >&2
    exit 1
}
if grep -F -- 'old/a.c' "$TEST_ROOT/deldir-stderr" >/dev/null ||
    grep -F -- 'old/b.c' "$TEST_ROOT/deldir-stderr" >/dev/null; then
    echo "the contents of a deleted directory must be implied by the directory, not listed" >&2
    cat "$TEST_ROOT/deldir-stderr" >&2
    exit 1
fi

deldir_list="$TEST_ROOT/deldir-project/.late/podman/deleted-in-session.txt"
[[ $(wc -l < "$deldir_list") -eq 1 ]] || {
    echo "expected deleted-in-session.txt to hold the directory alone" >&2
    cat "$deldir_list" >&2
    exit 1
}
grep -Fx -- 'old' "$deldir_list" >/dev/null || {
    echo "expected deleted-in-session.txt to name old" >&2
    cat "$deldir_list" >&2
    exit 1
}
if grep -Fq -- 'old/' "$deldir_list"; then
    echo "the saved list must stay xargs-safe: no trailing slash on the directory" >&2
    cat "$deldir_list" >&2
    exit 1
fi

[[ $(wc -l < "$TEST_ROOT/deldir-inventory-log") -eq 2 ]] || {
    echo "expected exactly 2 volume inventories for the deleted-directory run" >&2
    cat "$TEST_ROOT/deldir-inventory-log" >&2
    exit 1
}

# 18c: The list is complete past any plausible cap. The report is deliberately
# uncapped, so a dozen deletions must arrive as a dozen lines: a truncated list
# would read as though the rest of the tree came back intact. The count of
# indented lines is the real guard; the wording checks pin that no ellipsis or
# "and N more" ever stands in for paths.
mkdir -p "$TEST_ROOT/manydel-project/.late" "$TEST_ROOT/manydel-volume" "$TEST_ROOT/manydel-xdg"
printf '%s\n' 'registry.example/del:1' > "$TEST_ROOT/manydel-project/.late/podman-image"
printf 'keep\n' > "$TEST_ROOT/manydel-project/keep.txt"
printf 'keep\n' > "$TEST_ROOT/manydel-volume/keep.txt"
# The pre-run list is written deliberately out of order: the twelve deleted
# files first, the survivor last.
: > "$TEST_ROOT/manydel-inventory-before"
for i in $(seq 1 12); do
    printf 'd%s\n' "$i" > "$TEST_ROOT/manydel-project/d$i.txt"
    printf '/late-sync/d%s.txt\n' "$i" >> "$TEST_ROOT/manydel-inventory-before"
done
printf '/late-sync/keep.txt\n' >> "$TEST_ROOT/manydel-inventory-before"
printf '/late-sync/keep.txt\n' > "$TEST_ROOT/manydel-inventory-after"

rm -f "$TEST_ROOT/inventory-second" "$TEST_ROOT/manydel-inventory-log"
(
    cd "$TEST_ROOT/manydel-project"
    LATE_PODMAN_REMOTE=force \
    LATE_PODMAN_SKIP_BIND_PROBE=1 \
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/manydel-xdg" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-manydel-last" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-manydel-build" \
        PODMAN_WS_TAR_DIR="$TEST_ROOT/manydel-volume" \
        PODMAN_WS_INVENTORY_BEFORE="$TEST_ROOT/manydel-inventory-before" \
        PODMAN_WS_INVENTORY_AFTER="$TEST_ROOT/manydel-inventory-after" \
        PODMAN_WS_INVENTORY_LOG="$TEST_ROOT/manydel-inventory-log" \
        late-podman
) 2> "$TEST_ROOT/manydel-stderr" || {
    echo "expected the run to exit 0 while reporting 12 deletions" >&2
    cat "$TEST_ROOT/manydel-stderr" >&2
    exit 1
}

grep -F -- 'the run deleted 12 paths inside the container' "$TEST_ROOT/manydel-stderr" >/dev/null || {
    echo "expected the notice to count all 12 deleted paths" >&2
    cat "$TEST_ROOT/manydel-stderr" >&2
    exit 1
}
for i in $(seq 1 12); do
    grep -Fx -- "late-podman:   d$i.txt" "$TEST_ROOT/manydel-stderr" >/dev/null || {
        printf 'expected d%s.txt in the indented deletion list\n' "$i" >&2
        cat "$TEST_ROOT/manydel-stderr" >&2
        exit 1
    }
done

# Twelve named paths and nothing else in the list region: a missing path or a
# placeholder line both land here, even when the count line above is right.
manydel_shown=$(grep -c '^late-podman:   ' "$TEST_ROOT/manydel-stderr" || true)
[[ "$manydel_shown" == 12 ]] || {
    printf 'expected exactly 12 indented deletion lines, found %s\n' "$manydel_shown" >&2
    cat "$TEST_ROOT/manydel-stderr" >&2
    exit 1
}
for wording in 'more, listed in' 'truncated'; do
    if grep -Fq -- "$wording" "$TEST_ROOT/manydel-stderr"; then
        printf 'the deletion list must never be truncated: found %s\n' "$wording" >&2
        cat "$TEST_ROOT/manydel-stderr" >&2
        exit 1
    fi
done
for ellipsis in '…' '...'; do
    if grep -Fxq -- "$ellipsis" "$TEST_ROOT/manydel-stderr" ||
        grep -Fxq -- "late-podman:   $ellipsis" "$TEST_ROOT/manydel-stderr"; then
        printf 'no deleted path may be replaced by an ellipsis: found %s\n' "$ellipsis" >&2
        cat "$TEST_ROOT/manydel-stderr" >&2
        exit 1
    fi
done
# An ellipsis may not trail off the end of a list entry either. Compared with
# case patterns so the three dots stay literal instead of becoming a regex.
while IFS= read -r shown; do
    case "$shown" in
        *'…'* | *'...'*)
            echo "a deleted path may not be elided: $shown" >&2
            cat "$TEST_ROOT/manydel-stderr" >&2
            exit 1
            ;;
    esac
done < <(grep '^late-podman:   ' "$TEST_ROOT/manydel-stderr")

manydel_saved="$TEST_ROOT/manydel-project/.late/podman/deleted-in-session.txt"
[[ $(wc -l < "$manydel_saved") -eq 12 ]] || {
    echo "expected deleted-in-session.txt to hold all 12 paths, not a shortened copy" >&2
    cat "$manydel_saved" >&2
    exit 1
}

# 18d: The escape hatch works, and a local run pays nothing for the feature:
# LATE_PODMAN_NO_DELETE_REPORT has to remove the cost of the inventories as well
# as their output, because a user reaches for it precisely when a container
# start per run is the thing they object to.
# (i) The 18a fixture with the hatch set: same fixture, so only the variable can
# account for the difference.
rm -rf "$TEST_ROOT/delreport-project/.late/podman"
rm -f "$TEST_ROOT/inventory-second" "$TEST_ROOT/delreport-hatch-inventory-log"
(
    cd "$TEST_ROOT/delreport-project"
    LATE_PODMAN_REMOTE=force \
    LATE_PODMAN_SKIP_BIND_PROBE=1 \
    LATE_PODMAN_NO_DELETE_REPORT=1 \
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/del-xdg" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-delreport-hatch-last" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-delreport-hatch-build" \
        PODMAN_WS_TAR_DIR="$TEST_ROOT/delreport-volume" \
        PODMAN_WS_INVENTORY_BEFORE="$TEST_ROOT/inventory-before" \
        PODMAN_WS_INVENTORY_AFTER="$TEST_ROOT/inventory-after" \
        PODMAN_WS_INVENTORY_LOG="$TEST_ROOT/delreport-hatch-inventory-log" \
        late-podman
) 2> "$TEST_ROOT/delreport-hatch-stderr" || {
    echo "expected the run to exit 0 with the deletion report switched off" >&2
    cat "$TEST_ROOT/delreport-hatch-stderr" >&2
    exit 1
}
if grep -Fq -- 'note: the run deleted' "$TEST_ROOT/delreport-hatch-stderr"; then
    echo "expected LATE_PODMAN_NO_DELETE_REPORT to suppress the deletion notice" >&2
    cat "$TEST_ROOT/delreport-hatch-stderr" >&2
    exit 1
fi
if [[ -e "$TEST_ROOT/delreport-project/.late/podman/deleted-in-session.txt" ]]; then
    echo "expected LATE_PODMAN_NO_DELETE_REPORT not to save a deletion list either" >&2
    cat "$TEST_ROOT/delreport-project/.late/podman/deleted-in-session.txt" >&2
    exit 1
fi
# The stronger half of the hatch: the mock appends to this log on every
# inventory call, so a log that was never written proves the two container
# starts did not happen — a merely muted message would still leave it here.
if [[ -e "$TEST_ROOT/delreport-hatch-inventory-log" ]]; then
    echo "expected LATE_PODMAN_NO_DELETE_REPORT to skip the volume inventories, not only their report" >&2
    cat "$TEST_ROOT/delreport-hatch-inventory-log" >&2
    exit 1
fi

# (ii) A local run: no LATE_PODMAN_REMOTE here, so the workspace is bind-mounted
# and a deletion inside the container applies to this machine directly — there is
# nothing to report and no probe to pay for.
mkdir -p "$TEST_ROOT/localdel-project/.late"
printf '%s\n' 'registry.example/del:1' > "$TEST_ROOT/localdel-project/.late/podman-image"
printf 'gone\n' > "$TEST_ROOT/localdel-project/gone.txt"
printf 'keep\n' > "$TEST_ROOT/localdel-project/keep.txt"
rm -f "$TEST_ROOT/inventory-second" "$TEST_ROOT/localdel-inventory-log"
(
    cd "$TEST_ROOT/localdel-project"
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/localdel-xdg" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-localdel" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-localdel-build" \
        PODMAN_WS_INVENTORY_BEFORE="$TEST_ROOT/inventory-before" \
        PODMAN_WS_INVENTORY_AFTER="$TEST_ROOT/inventory-after" \
        PODMAN_WS_INVENTORY_LOG="$TEST_ROOT/localdel-inventory-log" \
        late-podman
) 2> "$TEST_ROOT/localdel-stderr" || {
    echo "expected the local run to exit 0" >&2
    cat "$TEST_ROOT/localdel-stderr" >&2
    exit 1
}
# Local really means bind-mounted: without this the untouched inventory log
# would only show that the run never reached a volume at all.
tr '\0' '\n' < "$TEST_ROOT/capture-localdel" > "$TEST_ROOT/args-localdel"
assert_arg "type=bind,src=$TEST_ROOT/localdel-project,target=/workspace" "$TEST_ROOT/args-localdel"
if [[ -e "$TEST_ROOT/localdel-inventory-log" ]]; then
    echo "expected a local bind-mounted run to take no volume inventory" >&2
    cat "$TEST_ROOT/localdel-inventory-log" >&2
    exit 1
fi

# 18e: An inventory that cannot be taken degrades silently and never changes the
# exit status: the user cannot fix a Podman hiccup from a warning, and the run
# itself succeeded, so a missing snapshot may not turn a green run red nor add
# noise about machinery that quietly gave up.
rm -rf "$TEST_ROOT/delreport-project/.late/podman"
rm -f "$TEST_ROOT/inventory-second" "$TEST_ROOT/delreport-fail-inventory-log"
(
    cd "$TEST_ROOT/delreport-project"
    LATE_PODMAN_REMOTE=force \
    LATE_PODMAN_SKIP_BIND_PROBE=1 \
    PATH="$TEST_ROOT/bin:$PATH" \
        TEST_ROOT="$TEST_ROOT" \
        XDG_CONFIG_HOME="$TEST_ROOT/del-xdg" \
        PODMAN_CAPTURE="$TEST_ROOT/capture-delreport-fail-last" \
        PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-delreport-fail-build" \
        PODMAN_WS_TAR_DIR="$TEST_ROOT/delreport-volume" \
        PODMAN_WS_INVENTORY_BEFORE="$TEST_ROOT/inventory-before" \
        PODMAN_WS_INVENTORY_AFTER="$TEST_ROOT/inventory-after" \
        PODMAN_WS_INVENTORY_FAIL=1 \
        PODMAN_WS_INVENTORY_LOG="$TEST_ROOT/delreport-fail-inventory-log" \
        late-podman
) 2> "$TEST_ROOT/delreport-fail-stderr" || {
    echo "expected the run to exit 0 although the volume inventory fails" >&2
    cat "$TEST_ROOT/delreport-fail-stderr" >&2
    exit 1
}
if grep -Fq -- 'note: the run deleted' "$TEST_ROOT/delreport-fail-stderr"; then
    echo "expected no deletion report when the inventory is unavailable" >&2
    cat "$TEST_ROOT/delreport-fail-stderr" >&2
    exit 1
fi
if grep -E '^late-podman: warning:' "$TEST_ROOT/delreport-fail-stderr" |
    grep -Eiq 'inventor|snapshot|session|deletion|deleted'; then
    echo "expected a failing inventory to stay silent; a warning would blame the user for a Podman hiccup" >&2
    cat "$TEST_ROOT/delreport-fail-stderr" >&2
    exit 1
fi
delreport_fail_state="$TEST_ROOT/delreport-project/.late/podman"
for delreport_leftover in deleted-in-session.txt session-before session-before.tmp; do
    if [[ -e "$delreport_fail_state/$delreport_leftover" ]]; then
        printf 'expected %s not to be left behind when the inventory fails\n' "$delreport_leftover" >&2
        ls -l "$delreport_fail_state" >&2
        exit 1
    fi
done
# The pre-run snapshot is the call that failed, so the script must not have gone
# on to take the post-run one: one start, not two.
[[ $(wc -l < "$TEST_ROOT/delreport-fail-inventory-log") -eq 1 ]] || {
    echo "expected exactly 1 volume inventory once the pre-run snapshot fails" >&2
    cat "$TEST_ROOT/delreport-fail-inventory-log" >&2
    exit 1
}

# 18f: Paths git already ignores are not reported, and the git-specific hint is
# printed only in a repository: 'rm -rf dist' after a build is the common case,
# and with an uncapped list build output would drown the paths that need a
# decision. Skipped cleanly where git is not installed.
if ! command -v git >/dev/null 2>&1; then
    echo '# 18f skipped: git is not available' >&2
else
    mkdir -p "$TEST_ROOT/gitdel-project/.late" "$TEST_ROOT/gitdel-project/dist" \
        "$TEST_ROOT/gitdel-project/src" "$TEST_ROOT/gitdel-volume" "$TEST_ROOT/gitdel-xdg"
    printf '%s\n' 'registry.example/del:1' > "$TEST_ROOT/gitdel-project/.late/podman-image"
    printf 'dist/\n' > "$TEST_ROOT/gitdel-project/.gitignore"
    printf 'app\n' > "$TEST_ROOT/gitdel-project/dist/app.js"
    printf 'gone\n' > "$TEST_ROOT/gitdel-project/src/gone.c"
    printf 'keep\n' > "$TEST_ROOT/gitdel-project/keep.txt"
    printf 'keep\n' > "$TEST_ROOT/gitdel-volume/keep.txt"
    # Deliberately unordered: the ignored build output first, the survivor last,
    # so the sort and the git filter are both exercised by one run.
    cat > "$TEST_ROOT/gitdel-inventory-before" <<'EOF'
/late-sync/dist/app.js
/late-sync/src/gone.c
/late-sync/keep.txt
EOF
    printf '/late-sync/keep.txt\n' > "$TEST_ROOT/gitdel-inventory-after"
    git -C "$TEST_ROOT/gitdel-project" init -q 2>/dev/null || {
        echo "could not create a git repository for the ignored-paths test" >&2
        exit 1
    }

    rm -f "$TEST_ROOT/inventory-second" "$TEST_ROOT/gitdel-inventory-log"
    (
        cd "$TEST_ROOT/gitdel-project"
        LATE_PODMAN_REMOTE=force \
        LATE_PODMAN_SKIP_BIND_PROBE=1 \
        PATH="$TEST_ROOT/bin:$PATH" \
            TEST_ROOT="$TEST_ROOT" \
            XDG_CONFIG_HOME="$TEST_ROOT/gitdel-xdg" \
            PODMAN_CAPTURE="$TEST_ROOT/capture-gitdel-last" \
            PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-gitdel-build" \
            PODMAN_WS_TAR_DIR="$TEST_ROOT/gitdel-volume" \
            PODMAN_WS_INVENTORY_BEFORE="$TEST_ROOT/gitdel-inventory-before" \
            PODMAN_WS_INVENTORY_AFTER="$TEST_ROOT/gitdel-inventory-after" \
            PODMAN_WS_INVENTORY_LOG="$TEST_ROOT/gitdel-inventory-log" \
            late-podman
    ) 2> "$TEST_ROOT/gitdel-stderr" || {
        echo "expected the run to exit 0 while reporting the ignored-paths case" >&2
        cat "$TEST_ROOT/gitdel-stderr" >&2
        exit 1
    }

    grep -F -- 'the run deleted 1 path inside the container' "$TEST_ROOT/gitdel-stderr" >/dev/null || {
        echo "expected only src/gone.c to be counted, not the gitignored build output" >&2
        cat "$TEST_ROOT/gitdel-stderr" >&2
        exit 1
    }
    grep -Fx -- 'late-podman:   src/gone.c' "$TEST_ROOT/gitdel-stderr" >/dev/null || {
        echo "expected src/gone.c in the indented deletion list" >&2
        cat "$TEST_ROOT/gitdel-stderr" >&2
        exit 1
    }
    if grep -Fq -- 'dist/app.js' "$TEST_ROOT/gitdel-stderr"; then
        echo "a path git already ignores must not be reported as deleted" >&2
        cat "$TEST_ROOT/gitdel-stderr" >&2
        exit 1
    fi
    gitdel_shown=$(grep -c '^late-podman:   ' "$TEST_ROOT/gitdel-stderr" || true)
    [[ "$gitdel_shown" == 1 ]] || {
        printf 'expected exactly 1 indented deletion line, found %s\n' "$gitdel_shown" >&2
        cat "$TEST_ROOT/gitdel-stderr" >&2
        exit 1
    }
    gitdel_saved="$TEST_ROOT/gitdel-project/.late/podman/deleted-in-session.txt"
    [[ $(wc -l < "$gitdel_saved") -eq 1 ]] || {
        echo "expected deleted-in-session.txt to hold the one reported path" >&2
        cat "$gitdel_saved" >&2
        exit 1
    }
    grep -Fx -- 'src/gone.c' "$gitdel_saved" >/dev/null || {
        echo "expected deleted-in-session.txt to name src/gone.c" >&2
        cat "$gitdel_saved" >&2
        exit 1
    }
    if grep -Fq -- 'dist/app.js' "$gitdel_saved"; then
        echo "the saved list must not offer to delete gitignored build output" >&2
        cat "$gitdel_saved" >&2
        exit 1
    fi

    # The git half of the report: a 'git rm' inside the container records the
    # deletion in the repository that came back, so 'git status' can look clean
    # while the file sits on disk. Only a repository can be in that state.
    git_hint='late-podman: hint: a git command in the container records the deletion in the repository you copied back, so git status may not list these files'
    grep -Fx -- "$git_hint" "$TEST_ROOT/gitdel-stderr" >/dev/null || {
        echo "expected the git hint in a repository workspace" >&2
        cat "$TEST_ROOT/gitdel-stderr" >&2
        exit 1
    }

    # ... and not in a plain directory. The 18a fixture is reused unchanged, so
    # the only difference between the two captures is whether .git exists; the
    # report itself is re-asserted here so the absence below cannot be vacuous.
    rm -rf "$TEST_ROOT/delreport-project/.late/podman"
    rm -f "$TEST_ROOT/inventory-second" "$TEST_ROOT/delreport-norepo-inventory-log"
    (
        cd "$TEST_ROOT/delreport-project"
        LATE_PODMAN_REMOTE=force \
        LATE_PODMAN_SKIP_BIND_PROBE=1 \
        PATH="$TEST_ROOT/bin:$PATH" \
            TEST_ROOT="$TEST_ROOT" \
            XDG_CONFIG_HOME="$TEST_ROOT/del-xdg" \
            PODMAN_CAPTURE="$TEST_ROOT/capture-delreport-norepo-last" \
            PODMAN_BUILD_CAPTURE="$TEST_ROOT/capture-delreport-norepo-build" \
            PODMAN_WS_TAR_DIR="$TEST_ROOT/delreport-volume" \
            PODMAN_WS_INVENTORY_BEFORE="$TEST_ROOT/inventory-before" \
            PODMAN_WS_INVENTORY_AFTER="$TEST_ROOT/inventory-after" \
            PODMAN_WS_INVENTORY_LOG="$TEST_ROOT/delreport-norepo-inventory-log" \
            late-podman
    ) 2> "$TEST_ROOT/delreport-norepo-stderr" || {
        echo "expected the non-repository run to exit 0 while reporting the deletion" >&2
        cat "$TEST_ROOT/delreport-norepo-stderr" >&2
        exit 1
    }
    grep -F -- 'note: the run deleted 1 path inside the container' "$TEST_ROOT/delreport-norepo-stderr" >/dev/null || {
        echo "expected the non-repository run to report its deletion, so the hint check below is not vacuous" >&2
        cat "$TEST_ROOT/delreport-norepo-stderr" >&2
        exit 1
    }
    if grep -Fq -- 'a git command in the container records the deletion' "$TEST_ROOT/delreport-norepo-stderr"; then
        echo "the git hint must stay out of a workspace that is not a repository" >&2
        cat "$TEST_ROOT/delreport-norepo-stderr" >&2
        exit 1
    fi
fi

echo 'late-podman tests passed'
