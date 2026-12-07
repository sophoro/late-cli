#!/usr/bin/env bash
#
# build.sh — containerized build of late (and optionally the jev-gateway
# shim) for machines without a Go toolchain. Compiles inside the pinned
# golang image with persistent cache volumes, stamps the binary with the
# same version metadata the Makefile uses, and leaves the result in ./bin:
#
#   ./build.sh              # bin/late
#   ./build.sh --gateway    # bin/jev-gateway (tools/jev-gateway, nested module)
#   ./build.sh --all        # both
#   ./build.sh --test       # run tests before building (combinable with --gateway / --all)
#   ./build.sh --test -- ./cmd/late/...   # pass custom args to go test -race
#
# Knobs (environment): CONTAINER_RUNTIME (docker|podman, auto-detected),
# LATE_BUILD_IMAGE (default golang:1.27.4-bookworm), GOMOD_CACHE_VOLUME
# (default late-gomod-cache), GOCACHE_VOLUME (default late-gocache),
# VERSION (default matches the Makefile).

set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)

VERSION=${VERSION:-$(tr -d '[:space:]' < "$ROOT/VERSION" 2>/dev/null)}
VERSION=${VERSION:-dev}
FORK_VERSION=${FORK_VERSION:-$(tr -d '[:space:]' < "$ROOT/FORK_VERSION" 2>/dev/null)}
FORK_LABEL=${FORK_LABEL:-sophoro}
LATE_BUILD_IMAGE=${LATE_BUILD_IMAGE:-golang:1.27.4-bookworm}
GOMOD_CACHE_VOLUME=${GOMOD_CACHE_VOLUME:-late-gomod-cache}
GOCACHE_VOLUME=${GOCACHE_VOLUME:-late-gocache}

TARGET_LATE=true
TARGET_GATEWAY=false
RUN_TESTS=false
TEST_ARGS=()
while (($#)); do
    case "$1" in
        --gateway) TARGET_LATE=false; TARGET_GATEWAY=true ;;
        --all)     TARGET_LATE=true; TARGET_GATEWAY=true ;;
        --test)    RUN_TESTS=true ;;
        --)
            shift
            TEST_ARGS=("$@")
            break
            ;;
        -h|--help)
            awk 'NR > 2 { if (!/^#/) exit; sub(/^# ?/, ""); print }' "${BASH_SOURCE[0]}"
            exit 0 ;;
        *) printf 'build.sh: unknown argument %s (see --help)\n' "$1" >&2; exit 2 ;;
    esac
    shift
done

if ! $RUN_TESTS && ((${#TEST_ARGS[@]} > 0)); then
    printf 'build.sh: extra arguments after -- require --test\n' >&2
    exit 2
fi

# Container runtime: explicit choice wins, else docker, else podman.
RUNTIME=${CONTAINER_RUNTIME:-}
if [[ -n "$RUNTIME" ]]; then
    command -v "$RUNTIME" >/dev/null 2>&1 || { printf 'build.sh: CONTAINER_RUNTIME=%s not found\n' "$RUNTIME" >&2; exit 1; }
else
    for candidate in docker podman; do
        if command -v "$candidate" >/dev/null 2>&1; then RUNTIME=$candidate; break; fi
    done
    [[ -n "$RUNTIME" ]] || { echo "build.sh: no docker or podman on PATH — install one or set CONTAINER_RUNTIME" >&2; exit 1; }
fi

# Version stamping mirrors the Makefile: the root VERSION / FORK_VERSION
# files compose a "<upstream>+sophoro.N" suffix (see docs/fork-versioning.md);
# no suffix when VERSION is empty/"dev" or FORK_VERSION is empty/"0".
# git unavailable (tarball checkout) degrades to "unknown" instead of
# failing. Computed HERE so the container needs no git access to the repo
# (which buildvcs=false already skips).
GIT_COMMIT=$(git -C "$ROOT" rev-parse --short HEAD 2>/dev/null || echo unknown)
BUILD_NUMBER=$(git -C "$ROOT" rev-list --count HEAD 2>/dev/null || echo unknown)
BUILD_DATE=$(date -u +%Y-%m-%dT%H:%M:%SZ)

# FORK_VERSION, when non-empty, must be a positive integer ("0" is the
# disable sentinel accepted alongside the suffix rules).
if [[ -n "$FORK_VERSION" ]] && [[ "$FORK_VERSION" != "0" ]] && ! [[ "$FORK_VERSION" =~ ^[1-9][0-9]*$ ]]; then
    printf 'build.sh: FORK_VERSION must be a positive integer, got "%s"\n' "$FORK_VERSION" >&2
    exit 1
fi

if [[ -z "$VERSION" || "$VERSION" == "dev" || -z "$FORK_VERSION" || "$FORK_VERSION" == "0" ]]; then
    VERSION_FULL=$VERSION
else
    VERSION_FULL="${VERSION}+${FORK_LABEL}.${FORK_VERSION}"
fi

mkdir -p "$ROOT/bin"

# build_in_container <package dir> <out path under /src>
# go build lands on a .new path and the mv swaps it in atomically, so a
# failed compile can never replace a working binary. The mv creates a
# ROOT-owned file through the bind mount, so the container chowns it —
# AND the artifacts directory, which a first containerized build once
# created root-owned; a root-owned dir then blocks the host user (and
# late-podman's remote copy-back) from replacing anything inside it.
# The ldflags string must stay on one line: backslash-newline
# continuations inside the double quotes become literal backslashes in
# the -X list.
build_in_container() {
    local pkg_dir=$1 out=$2
    "$RUNTIME" run --rm \
        -v "$ROOT:/src" \
        -v "$GOMOD_CACHE_VOLUME:/go/pkg/mod" \
        -v "$GOCACHE_VOLUME:/root/.cache/go-build" \
        -w "/src/$pkg_dir" \
        -e GOFLAGS=-buildvcs=false \
        -e VERSION="$VERSION_FULL" -e BUILD_NUMBER="$BUILD_NUMBER" \
        -e GIT_COMMIT="$GIT_COMMIT" -e BUILD_DATE="$BUILD_DATE" \
        -e HOST_UID="$(id -u)" -e HOST_GID="$(id -g)" \
        "$LATE_BUILD_IMAGE" bash -c '
            set -euo pipefail
            go build -ldflags "-X late/internal/common.Version=${VERSION} -X late/internal/common.BuildNumber=${BUILD_NUMBER} -X late/internal/common.Commit=${GIT_COMMIT} -X late/internal/common.BuildDate=${BUILD_DATE}" -o "'"$out"'.new" .
            mv "'"$out"'.new" "'"$out"'"
            chown "${HOST_UID}:${HOST_GID}" "'"$out"'" "'"${out%/*}"'"
        '
}

test_in_container() {
    local mod_dir=$1
    shift
    local args=("$@")
    if ((${#args[@]} == 0)); then
        args=(./...)
    fi
    "$RUNTIME" run --rm \
        -v "$ROOT:/src" \
        -v "$GOMOD_CACHE_VOLUME:/go/pkg/mod" \
        -v "$GOCACHE_VOLUME:/root/.cache/go-build" \
        -w "/src/$mod_dir" \
        -e GOFLAGS=-buildvcs=false \
        "$LATE_BUILD_IMAGE" \
        go test -race "${args[@]}"
}

if $RUN_TESTS; then
    if $TARGET_LATE; then
        echo "=> Testing late in ${LATE_BUILD_IMAGE} via ${RUNTIME}..."
        test_in_container "." ${TEST_ARGS[@]+"${TEST_ARGS[@]}"}
        if ((${#TEST_ARGS[@]} == 0)) && [[ -x "$ROOT/test/late-podman-test.sh" ]]; then
            echo "=> Testing late-podman..."
            "$ROOT/test/late-podman-test.sh"
        fi
    fi
    if $TARGET_GATEWAY; then
        echo "=> Testing jev-gateway in ${LATE_BUILD_IMAGE} via ${RUNTIME}..."
        test_in_container "tools/jev-gateway" ${TEST_ARGS[@]+"${TEST_ARGS[@]}"}
    fi
fi

artifacts=()
if $TARGET_LATE; then
    echo "=> Building late ${VERSION_FULL} (${GIT_COMMIT}) in ${LATE_BUILD_IMAGE} via ${RUNTIME}..."
    build_in_container "cmd/late" "/src/bin/late"
    artifacts+=("$ROOT/bin/late")
fi
if $TARGET_GATEWAY; then
    # The shim is a nested module without late/internal packages: the stamp
    # -X flags are inert there (the linker ignores unmatched symbols), so
    # the same command serves.
    echo "=> Building jev-gateway in ${LATE_BUILD_IMAGE} via ${RUNTIME}..."
    build_in_container "tools/jev-gateway" "/src/bin/jev-gateway"
    artifacts+=("$ROOT/bin/jev-gateway")
fi

for artifact in "${artifacts[@]}"; do
    chmod +x "$artifact"
    ls -l "$artifact"
done
echo "=> Done."
