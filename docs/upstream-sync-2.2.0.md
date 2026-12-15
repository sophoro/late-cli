# Upstream Sync: v2.2.0

Review record of merging upstream [`mlhher/late-cli`](https://github.com/mlhher/late-cli)
`main` at `fd72b71` (release `v2.2.0`) into `sophoro/late-cli`. It states what
landed, every place the merge deliberately diverges from upstream, what the
user will notice, and what is still owed.

## Scope and method

| | |
| --- | --- |
| Merge base | `7cc08b6` |
| Upstream head | `fd72b71` — 23 commits, 83 files since the merge base |
| Fork position before merge | 119 commits ahead |
| Conflicted paths | 20 content conflicts plus 2 modify/delete (`README.zh-CN.md`, `docs/quickstart.zh-CN.md`), all resolved by hand |
| Shape | one merge commit on branch `sync/upstream-2.2.0`, created with `git merge --no-ff --no-commit upstream/main`; local `main` then fast-forwarded to it |
| Pushed | nothing — the merge is local only |

### Version result

| Knob | Before | After |
| --- | --- | --- |
| `VERSION` | `2.1.1` | `2.2.0` |
| `FORK_VERSION` | `13` | `13` (deliberately unchanged, see deviation 2) |
| `late --version` | `2.1.1+sophoro.13` | `2.2.0+sophoro.13` |

## Upstream work accepted

Everything below is in the tree and adapted to the fork's structure, not
grafted in blindly.

| Change | Lands as | Fork adaptation |
| --- | --- | --- |
| Dynamic subagents (#165) | `internal/subagent` (spec / loader / registry), `late subagent list\|show\|init\|validate`, Markdown agent files under `<config>/late/subagents` and `.late/subagents`, built-ins at `internal/assets/subagents/{coder,researcher}.md` | Upstream deleted `assets.SubagentConfig` / `assets.GetSubagents()`. The fork's spawn-argument validator was retyped onto `subagent.Spec`; `cmd/late/config_models.go` was rebuilt over `subagent.BuiltInSpecs()`; `internal/agent/agent.go` now funnels four constructors through one body so no path can lose the fork's `SubagentOptions{Store, Notes, Recall}`; the fork spawn path calls `NewSubagentOrchestratorWithRegistryAndOptions` |
| Folder trust gate (#169) | `internal/trust`, `cmd/late/project_trust.go`, `internal/tui/trustgate.go`, `--trust-folder`, env `LATE_TRUST_EPHEMERAL` | Untrusted folders stop reading project-local `.late` state (plugins, skills, `mcp_config.json`, allowlists) |
| Message menu | menu with copy / copy code block / rewind, double-click guard, VTE and layout width sync, `internal/tui/cellwidth.go` | See deviation 4 |
| `/rewind-compose` (#171) | new slash command | See post-merge fork changes |
| Queued messages preempt pending tool calls (#172) | orchestrator queue behaviour | Rewritten to keep the fork's queue invariant, see deviation 6 |
| Auto-switch view on spawn (#163) | TUI view switch | — |
| MCP bootstrap gate (#164) | startup gate | — |
| `--limit-orchestrator-as-planner` (#166) | new flag with `<!-- planner -->` / `<!-- default -->` prompt blocks | Flags registered in the fork's help tables, see invariants |
| `--yolo` alias, suppress-thinking registry fix | flag + registry | — |
| `late-podman` updates | `--nvidia`, `-e LATE_TRUST_EPHEMERAL=1`, trust-by-default with `--safe-mode` suppression, `VTE_VERSION` passthrough | Re-landed by hand on the fork's much larger script; the fork's exec line keeps no `--i-promise…` flag |
| Misc | `SECURITY.md`, `assets/late-icon.svg`, README/docs refresh, Go 1.27.5 bumps in CI and devcontainer | Docs are English-only, see deviation 3 |

## Deviations from upstream

Each of these is a deliberate non-adoption of upstream's resolution, with the
reason.

1. **`go.mod` keeps `go 1.27.4`.** CI, `.devcontainer/Dockerfile` and
   `build.sh`'s `LATE_BUILD_IMAGE` moved to `golang:1.27.5-bookworm`, but the
   local toolchain is go1.27.4 with `GOTOOLCHAIN=local`, so a `1.27.5`
   directive fails every local build; a newer Go still satisfies a lower
   directive. The new direct dep `github.com/charmbracelet/ultraviolet` is
   accepted.
2. **Fork file-based versioning wins.** Upstream's `Makefile VERSION?=2.2.0`
   line was rejected in favour of the `VERSION` / `FORK_VERSION` /
   `FORK_LABEL` files. `make bump-upstream U=2.2.0` was deliberately *not*
   used — it resets `FORK_VERSION` to `1`. The mandatory `make bump-fork` was
   waived for this change at the operator's instruction.
3. **English-only docs.** Upstream's updated `README.zh-CN.md` and
   `docs/quickstart.zh-CN.md` were deleted (the fork went English-only
   earlier); upstream's new `README.ja.md` and `docs/quickstart.ja.md` were
   not adopted.
4. **One double-click owner.** Transcript double-click is owned by the message
   menu (copy / copy code block / rewind), with the fork's block-copy as
   fallback — one click-bookkeeping field set instead of two competing ones.
5. **Model-picker commit path kept.** The fork's off-`Update` commit path
   stays, avoiding a documented `p.Send` self-deadlock, instead of upstream's
   inline `config.SaveConfig`.
6. **Bootstrap-gate queue preserved.** Upstream's stop branch cleared
   `pendingMsgs`; it was rewritten to preserve the queue, per the fork's
   `internal/orchestrator/base_execute_guard_test.go` invariant.
7. **`cmd/late/main.go` parses under `ContinueOnError` and decides itself.**
   The stdlib `-h` handling exited before the new trust validation could run.
   Contradictory `--trust-folder --safe-mode` now exits 1 with an error, an
   unknown flag exits 2, `-h` exits 0.
8. **Fork surfaces survive.** `/status`, `/config`, `/expand`, `/todos`,
   `/timestamps`, the compaction bar and `late expand|recover|project` all
   survive; `ViewState` keeps fork ordering with upstream's `ViewSubagents`
   appended last.

## Two invariants that drove whole-file resolutions

- **Every CLI help surface renders through `internal/helptext`.** Descriptions
  at column 38, each registered flag listed exactly once, no `Other:` section,
  no hand-padded literals. Upstream's raw `Fprintln` command blocks and its
  padded `subagent` usage therefore became row tables.
- **`internal/config/docs_test.go` machine-checks `docs/config-reference.md`.**
  Both sides' key rows had to be carried, not just upstream's.

## User-visible consequences

- **Approval grants are re-prompted once.** Grants are keyed to the upstream
  base version, so entries saved under `2.1.1` in
  `.late/allowed_commands.json` / `.late/allowed_tools.json` and the global
  equivalents stop matching after this bump
  (`internal/tool/permissions.go`, `isEntryValid`). Nothing is deleted and
  there is no migration — the user is simply re-prompted once per rule.
- **Folder trust.** A one-time folder-trust prompt per project, with
  `--trust-folder` / `--safe-mode`; `late-podman` trusts the mounted folder
  for the run without persisting it.
- **Subagent definitions change format.** Old JSON definitions are replaced by
  Markdown files; a built-in name cannot be overridden.

## Known gaps / follow-ups

- **`/rewind-compose` stale-index protection — closed.** The compose path now
  shares `buildRewindEntries` with `/rewind`, so the synthetic eviction-marker
  rows are never offered, and it refuses while a context compaction is
  running. It pins the history generation when the picker opens and re-checks
  it both when the picker confirms and after `$EDITOR` closes, and applies the
  same post-rewind resets: pinned generation cleared, `compactionEpoch`
  raised, the one-shot 413 payload-recovery compaction re-armed, token count
  refreshed. If the history moved while the editor was open, the composed text
  is kept in the input and nothing is truncated, with a warning toast.
  Upstream's `rewindEntriesFromHistory` helper was deleted as dead code.
  Implementation: `internal/tui/update.go`; see post-merge fork changes.
- **Working-tree leftovers from upstream renames — closed.** `fd72b71`'s
  subagent rename and `5fe402a`'s image deletion recorded the removals but left
  five pre-rename copies on disk untracked, two of them still embedded by
  `//go:embed prompts/*.md` at `internal/assets/assets.go:5`. All five were
  byte-identical to the blobs git had already deleted, so they are gone from
  disk with no commit and no `FORK_VERSION` bump, and `docs/architecture.md`'s
  stale image reference went with them. See post-merge fork changes.
- **`test/late-mock-llm-test.sh` fails 3 scenarios — pre-existing.** `ctx400`
  expects a >10% request shrink while the guard gives ~8.9% (assertion at
  `test/late-mock-llm-test.sh:472`); `profiled` and `gateway` expect an
  elided-pointer in output. Verified pre-existing by building the pre-merge
  tree read-only via `git archive`, which reproduces all three. Not
  merge-caused; not fixed here.
- **`GOOS=windows go vet ./...` fails** on fork-only
  `internal/recovery/journal_test.go:874` (`syscall.Stat_t`) — pre-existing.
- **`gofmt -l` lists 7 files**, including upstream's
  `internal/tui/messagemenu.go`, which is already misformatted upstream.

## Verification record

All of this was run on the resolved merge.

| Check | Result |
| --- | --- |
| `go build ./...` | clean |
| `go vet ./...` | clean |
| `go test ./... -count=1` | all 25 packages ok |
| Upstream's new suites confirmed running | cellwidth 7, messagemenu 11, trustgate 13, vtecompat 3, rewind_compose 8, subagents 3, base_queue 1, skills_gate 3, `internal/subagent` 8, `internal/trust` 11 |
| `go test -race` | clean on tui / orchestrator / tool / agent / config / cmd-late |
| `./test/late-podman-test.sh` | 76 pass / 0 fail |
| Help surfaces (`-h`, `config help`, `subagent -h`, `expand -h`, `recover -h`, `project -h`, `session -h`, `worktree -h`, `plugin -h`) | no tabs, no trailing whitespace, descriptions at column 38, no `Other:` section, every new flag listed once |
| `late subagent list\|validate\|show coder` | OK |
| `make build` + `./bin/late --version` | stamps the composed fork version |
| **Post-merge fork change** — `/rewind-compose` protections only: `go test ./internal/tui/ -count=1 -run 'Rewind\|PC03\|PC04'` (`TestRewindCompose_*`, `TestAdversarial_PC03_TUI`, `TestAdversarial_PC04`, `TestAdversarial_PC03Compose`, `TestAdversarial_PC04Compose`, `TestRewindCompose_FinishedMessageAfterHistoryShiftRefuses`, `TestRewindCompose_FinishedMessageAppliesForkResets`), full `go test ./internal/tui/ -count=1`, `go test -race ./internal/tui/` | pass — 20 rewind/compaction-race tests, full internal/tui 4.284s, -race 16.362s; dependent packages cmd/late, internal/agent, internal/tool, internal/orchestrator ok; make build + ./bin/late --version = 2.2.0+sophoro.13 (commit 6038d92) |

## Post-merge fork changes

Fork-side work on top of the merge commit `6038d92`, not covered by the merge
review above.

### `/rewind-compose` rewind protections

`internal/tui/update.go` only: `/rewind-compose` shares `buildRewindEntries`
with `/rewind`, refuses while a context compaction is running, pins the history
generation and re-checks it at picker-confirm and after `$EDITOR`, applies the
fork's post-rewind resets, and upstream's `rewindEntriesFromHistory` is deleted
as dead code. Covered by two adversarial tests in
`internal/tui/tui_compaction_race_adversarial_test.go`
(`TestAdversarial_PC03Compose`, `TestAdversarial_PC04Compose`) and two
finish-handler tests in `internal/tui/rewind_compose_test.go`
(`TestRewindCompose_FinishedMessageAfterHistoryShiftRefuses`,
`TestRewindCompose_FinishedMessageAppliesForkResets`); results in the
verification table above. `internal/tui/rewind_compose_test.go` also gained a
`HistoryGen()` method on its shared rewind mock, without which the re-check
could not be exercised at all.

**Committed locally as part of `1519e439958f8c18bd0827614a00410bc87d70fd`,
which carries `FORK_VERSION` 13 → 14, so stamped binaries report
`2.2.0+sophoro.14`. Nothing was pushed.** The repo convention is to
record the commit as `fork: <commit> <summary>` after the push; the local
SHA is used here so the change is traceable now, and that line becomes the
push-time ledger entry:

`fork: 1519e439958f8c18bd0827614a00410bc87d70fd /rewind-compose: share buildRewindEntries, pin the history generation, refuse during compaction`

This docs-only commit does not bump again — the hook skips
`docs/` and `*.md`.

### Working-tree leftovers from upstream renames

`fd72b71 feat: dynamic subagents (#165)` renamed
`internal/assets/prompts/instruction-coding.md` to
`internal/assets/subagents/coder.md` and `instruction-researcher.md` to
`subagents/researcher.md`, and deleted
`internal/assets/subagents/subagent-coder.json` and
`subagent-researcher.json`. The renames and deletions were recorded, but the
four pre-rename copies survived on disk as untracked files. Each was confirmed
byte-identical to the blob git deleted, so nothing was lost.

The stranded prompt files were not inert.
`//go:embed prompts/*.md subagents/*.md` (`internal/assets/assets.go:5`) takes
every `prompts/*.md` on disk, so both were embedded into every stamped binary
although no code reads them — `cmd/late/main.go:840` reads only
`prompts/instruction-orchestrator.md`. The `.json` files never entered the
embed: the pattern takes `*.md`, and `subagent.BuiltInSpecs`
(`internal/subagent/loader.go`) filters `.md` as well, so they were inert.
After the removal, `go list -f '{{.EmbedFiles}}' ./internal/assets` lists
exactly `prompts/instruction-orchestrator.md`,
`prompts/section-plain-language.md`, `subagents/coder.md` and
`subagents/researcher.md`. An out-of-tree A/B build of the same tree, with and
without the four files restored, measured 4,136 bytes coming out of the binary.

**No commit was possible for these removals.** The files were untracked, so
their removal stages nothing, and there was no commit to attach a bump to.
`AGENTS.md`'s mandatory `make bump-fork` therefore did not apply: it covers
tracked code changes, and the hook skips `docs/` and `*.md` regardless.
`FORK_VERSION` stays `14`.

`assets/workflow.jpg` was the same kind of leftover — the byte-identical copy
of the blob `5fe402a docs: align readme with updates` deleted (md5
`addd4bc80192d138a3bf0a077794b783`, 2,001,182 bytes, still recoverable at
`5fe402a^:assets/workflow.jpg`). The tracked doc `docs/architecture.md` still
had an `<img src="../assets/workflow.jpg">` block at line 13, so the
architecture page rendered a broken image upstream; that block is now deleted
from the doc (6 lines removed, 0 added) and the JPEG is deleted from disk.
`git grep workflow.jpg` now matches no tracked file.

The consequence is stated honestly: the two untracked Chinese pages still on
disk (`README.zh-CN.md`, `docs/architecture.zh-CN.md` — duplicates of the
archived copies in `.sync-backup/`, retired by `3ec9e5c`) also reference that
JPEG, so they show a broken image locally, exactly as their `.sync-backup`
twins already did. They are deliberately out of scope.

Verification: `go build ./...`, `go vet ./...` and `make build` clean;
`./bin/late --version` still `2.2.0+sophoro.14`; `./bin/late subagent list`
still lists both built-ins; `./bin/late subagent show coder` resolves
`embedded:subagents/coder.md`; `./bin/late subagent validate` reports 2 active
subagents, 0 warnings; `go test ./internal/subagent/ -count=1` and
`go test ./cmd/late/ -count=1` pass.

## How to redo this sync

1. Fetch upstream and branch from `main`.
2. `git merge --no-ff --no-commit upstream/main`.
3. Resolve with these rules: keep the `Makefile` ours; keep docs English-only;
   re-land the `late-podman` deltas by hand; append new `ViewState` values
   last; add flags to `flagGroups` / `commandRows` rather than printing them.
4. Check for stranded working-tree copies — an upstream rename or deletion
   records the removal but can leave the file on disk untracked:

   ```bash
   git ls-files -o --exclude-standard | while read -r f; do
     d=$(git log --diff-filter=D --oneline -1 -- "$f" 2>/dev/null | head -1)
     [ -n "$d" ] && echo "LEFTOVER: $f  <= $d"
   done
   ```

   The check also flags files that are deliberately kept out of git — the
   retired `*.zh-CN.md` trio — so those are read, not deleted.
5. `go build ./... && go test ./... -count=1`.
6. Bump `VERSION` only — leave `FORK_VERSION` alone.
7. Commit with `--no-verify`: the `.githooks` pre-commit hook would otherwise
   bump `FORK_VERSION`.
8. Fast-forward `main`.
