# AGENTS.md — Repository Instructions for AI Agents

## Project identity

`late-cli` in this repo is a **fork**: [`sophoro/late-cli`](https://github.com/sophoro/late-cli),
based on upstream [`mlhher/late-cli`](https://github.com/mlhher/late-cli).

Versioning uses the scheme `X.Y.Z+sophoro.N`, where `X.Y.Z` is the upstream
version (`VERSION` file) and `N` is the fork revision (`FORK_VERSION` file).
Full details: [`docs/fork-versioning.md`](docs/fork-versioning.md).

## MANDATORY RULE: bump the fork version on every change

> **When you execute an implementation plan or make any code change in this
> repo, you MUST run `make bump-fork` after the change and include the
> resulting `FORK_VERSION` modification in the same commit as the change.
> Never hand-edit `FORK_VERSION`. Do not bump for docs-only or
> version-file-only changes.**

## Build/test quick reference

- `make build` — build the `late` binary (stamps the full version).
- `make test` — run the full test suite.
- `make vet` — run `go vet ./...`.
- `make version` — print the composed version string (e.g. `2.1.1+sophoro.1`).

## Git hooks

Run `make hooks` once per clone to enable the auto-bump pre-commit hook
(`.githooks/pre-commit`), which increments `FORK_VERSION` on commits that
touch code.