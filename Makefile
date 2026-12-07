.PHONY: build test test-podman vet lint vulncheck check clean install run help version bump-fork bump-upstream hooks

# Project variables
BINARY_NAME=late

# Upstream + fork versioning: see docs/fork-versioning.md.
# Env overrides (VERSION=…, FORK_VERSION=…) still win; otherwise the
# root files are the source of truth. These MUST stay in sync with
# build.sh and .github/workflows/release.yml.
VERSION?=$(shell tr -d '[:space:]' < VERSION 2>/dev/null)
FORK_VERSION?=$(shell tr -d '[:space:]' < FORK_VERSION 2>/dev/null)
# Fork label in the version suffix (owner's GitHub username).
FORK_LABEL?=sophoro

# Validate FORK_VERSION: empty is allowed (no suffix); "0" is the
# disable sentinel; anything else must be a positive integer.
ifneq ($(strip $(FORK_VERSION)),)
ifneq ($(shell printf '%s' '$(strip $(FORK_VERSION))' | grep -Eq '^(0|[1-9][0-9]*)$$' && echo ok),ok)
$(error FORK_VERSION must be a positive integer, got "$(FORK_VERSION)")
endif
endif

# Compose the full version: no "+label.N" suffix when VERSION is empty
# or "dev", or when FORK_VERSION is empty or "0".
ifeq ($(strip $(VERSION)),)
VERSION_FULL:=$(VERSION)
else ifeq ($(VERSION),dev)
VERSION_FULL:=$(VERSION)
else ifeq ($(strip $(FORK_VERSION)),)
VERSION_FULL:=$(VERSION)
else ifeq ($(FORK_VERSION),0)
VERSION_FULL:=$(VERSION)
else
VERSION_FULL:=$(VERSION)+$(FORK_LABEL).$(FORK_VERSION)
endif

# Go compiler flags. Commit/build-number/build-date stamping: when git is
# unavailable (tarball checkout, no repo) the commit and build number
# degrade to "unknown" without failing the build.
GIT_COMMIT:=$(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
BUILD_NUMBER:=$(shell git rev-list --count HEAD 2>/dev/null || echo unknown)
BUILD_DATE:=$(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS=-ldflags "-X late/internal/common.Version=${VERSION_FULL} -X late/internal/common.BuildNumber=${BUILD_NUMBER} -X late/internal/common.Commit=${GIT_COMMIT} -X 'late/internal/common.BuildDate=${BUILD_DATE}'"

help: ## Show this help
	@awk 'BEGIN {FS = ":.*?## "} /^[a-zA-Z_-]+:.*?## / {printf "\033[36m%-15s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

build: ## Build the late binary
	@echo "Building ${BINARY_NAME}..."
	@go build ${LDFLAGS} -o bin/${BINARY_NAME} ./cmd/late

test: ## Run tests for the entire project
	@echo "Running tests..."
	@go test -v -race ./...
	@./test/late-podman-test.sh

test-podman: ## Test the Podman launcher without requiring Podman
	@./test/late-podman-test.sh

vet: ## Catch suspicious Go code
	@echo "Running go vet..."
	@go vet ./...

lint: ## Run linter (golangci-lint)
	@echo "Running golangci-lint..."
	@golangci-lint run ./...

vulncheck: ## Run vulnerability scanner (govulncheck)
	@echo "Running govulncheck..."
	@govulncheck ./...

check: test vet lint vulncheck ## Run all quality and security checks

clean: ## Remove build artifacts
	@echo "Cleaning..."
	@rm -rf bin/

install: build ## Build and install the binary to your Go bin path
	@echo "Installing to ~/.local/bin/late..."
	@go build ${LDFLAGS} -o bin/${BINARY_NAME} ./cmd/late
	@mv bin/${BINARY_NAME} ~/.local/bin/late
	@install -m 0755 late-podman ~/.local/bin/late-podman

run: build ## Build and run the project
	@./bin/${BINARY_NAME}

version: ## Print the full version string (upstream+fork suffix)
	@echo $(VERSION_FULL)

bump-fork: ## Bump the fork counter in FORK_VERSION (n -> n+1)
	@cur=$$(tr -d '[:space:]' < FORK_VERSION 2>/dev/null); \
	printf '%s' "$$cur" | grep -Eq '^[1-9][0-9]*$$' || { echo "bump-fork: FORK_VERSION must be a positive integer, got '$$cur'" >&2; exit 1; }; \
	printf '%s\n' $$((cur + 1)) > FORK_VERSION; \
	echo "FORK_VERSION: $$cur -> $$((cur + 1))"

bump-upstream: ## Set the upstream version and reset the fork counter (usage: make bump-upstream U=x.y.z)
	@[ -n "$(U)" ] || { echo "usage: make bump-upstream U=x.y.z" >&2; exit 1; }; \
	printf '%s\n' '$(U)' | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$$' || { echo "bump-upstream: U must match x.y.z, got '$(U)'" >&2; exit 1; }; \
	printf '%s\n' '$(U)' > VERSION; \
	printf '%s\n' 1 > FORK_VERSION; \
	echo "VERSION := $(U), FORK_VERSION := 1"

hooks: ## Install git hooks (auto-bump FORK_VERSION on code commits)
	git config core.hooksPath .githooks
