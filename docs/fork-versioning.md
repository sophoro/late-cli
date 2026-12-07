# Fork Versioning

Late is a fork of [mlhher/late-cli](https://github.com/mlhher/late-cli). The
dual-version scheme keeps the upstream version visible while tracking fork-
specific revisions.

## Version format

Stamped binaries report a version like:

```
2.1.1+sophoro.1
```

- `2.1.1` — the upstream semantic version the fork is based on.
- `+` — semver build metadata. Using `+` keeps `X.Y.Z` a valid, sortable
  semver string; everything after the `+` is metadata per the spec.
- `sophoro.N` — the fork label (`sophoro` is the fork owner's GitHub
  username) plus the fork revision number `N`.

## Source of truth

| File / knob | Meaning |
| --- | --- |
| `VERSION` (repo root) | Upstream version (e.g. `2.1.1`) |
| `FORK_VERSION` (repo root) | Fork revision integer (e.g. `1`) |
| `FORK_LABEL` (Makefile, `build.sh`, `release.yml`) | Fork label, default `sophoro` |

**Keep-in-sync convention:** the `FORK_LABEL` default is defined in three
places — the `Makefile`, `build.sh`, and `.github/workflows/release.yml`.
Renaming the label requires updating all three.

## Build paths that stamp the version

- `make build` / `make install` — composes `VERSION` + `FORK_LABEL` +
  `FORK_VERSION` and injects it via LDFLAGS in the `Makefile`.
- `./build.sh` — containerized build that mirrors the Makefile stamping.
- `.github/workflows/release.yml` — tag-based release builds; appends
  `+sophoro.N` automatically when the tag has no `+`.

Environment overrides `VERSION=` / `FORK_VERSION=` still win over the file
contents in all paths.

## Workflows

- `make bump-fork` — increments the fork revision (`FORK_VERSION`), yielding
  e.g. `2.1.1+sophoro.2`.
- `make bump-upstream U=2.2.0` — re-bases the fork onto a new upstream
  release: sets `VERSION` to `2.2.0` and resets `FORK_VERSION` to `1`.
- `make version` — prints the composed version without building.

## Automatic increment

Fork revisions can be bumped automatically so code changes never land
without a version increment.

### Mandatory rule for AI agents (`AGENTS.md`)

`AGENTS.md` at the repo root states a mandatory rule: when an agent executes
an implementation plan or makes any code change, it MUST run
`make bump-fork` afterwards and include the resulting `FORK_VERSION` change
in the same commit. Hand-editing `FORK_VERSION` is forbidden, and docs-only
or version-file-only changes must not trigger a bump.

### Git pre-commit hook (`.githooks/pre-commit`)

Run `make hooks` once per clone to point git at the repo's hooks:

```sh
make hooks   # git config core.hooksPath .githooks
```

The `.githooks/pre-commit` hook then behaves as follows:

- **Trigger rule:** if the staged files include anything *other than*
  `docs/`, `*.md` (any depth), `VERSION`, or `FORK_VERSION` (i.e. real code),
  `FORK_VERSION` is incremented `n -> n+1`, staged into the same commit, and
  a notice is printed (e.g. `pre-commit: FORK_VERSION bumped 1 -> 2
  (version will be 2.1.1+sophoro.2)`).
- **Already-staged guard:** if `FORK_VERSION` is already part of the commit
  (e.g. bumped via `make bump-fork` or an agent following the mandatory
  rule), the hook does nothing — no double-bump.
- **Docs-only commits** (only `docs/`, `*.md`, `VERSION`, `FORK_VERSION`)
  never bump.
- **Bypass:** `git commit --no-verify` skips the hook.
- **`git commit --amend` caveat:** amending re-runs the hook and may bump
  `FORK_VERSION` again if the amended commit still contains code files.
  Use `git commit --amend --no-verify` when the version should stay as-is.

### Build/release stamping is unchanged

The hook bumps at **commit time** only. `make build`, `build.sh`, and the
release workflow keep stamping whatever `VERSION` + `FORK_VERSION` currently
are — nothing in `make build` ever bumps the counter.

Release tagging:

```sh
git tag v2.1.1+sophoro.2 && git push origin --tags
```

Plain upstream tags (e.g. `v2.2.0`) also work — CI appends `+sophoro.N`
automatically when the tag has no `+`.

## Notes

- `install.sh` and the Homebrew `update-homebrew` job still point at upstream
  `mlhher/late-cli`; they do not stamp fork metadata yet.
- Persisted permission grants (`.late/allowed_*.json`) are keyed on the
  **base** version (`common.BaseVersion()`), so bumping the fork revision
  does not invalidate existing grants — only an upstream version change does.
- A plain `go build` without ldflags still reports `dev` with no suffix.