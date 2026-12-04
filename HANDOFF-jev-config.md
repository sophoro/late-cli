# Handoff — JEV config provenance + compaction automation

Plan of record: `implementation_plan.md` (gitignored). Todos 1-13 of 20 done. Everything below is committed to the working tree, green under `go build ./...` and `go test -count=1 ./...`.

## Done and verified

**Slice 1 — config provenance.**
- `internal/configenv` (new): `Detect`/`DetectAt`, `Environment`, `Layer`, `Durability`, `LayerInfo`, `EditThis`, `Summary`, `RawLayerValues`. Detects three states — `durable`, `read-only` (late-podman `ro=true` mounts), `container-copy` (`/late-podman/config.json` present ⇒ a write succeeds and `--rm` discards it). Copy check runs BEFORE the writable probe; that ordering is the whole point.
- `internal/config`: `UnknownTopLevelKeys()` + `KnownConfigKeys()` (derived by reflect from the struct tags, never hand-maintained).
- `late config where|path|layers|show|help` (`cmd/late/config_cmd.go`), dispatched in `main.go` BEFORE `LoadConfig` because LoadConfig creates a default config.json as a side effect.
- Startup warning: `initialBootstrapStatus(loadErr, env)` returns "" when healthy. It feeds BOTH the initial status bar and `finalBootstrapStatus`, which raises a 10s warning toast for ANY non-empty text — so "Starting..." must stay at the call site. `TestHealthyConfigProducesNoWarningToast` pins this.

**Slice 2 — cross-layer management.**
- `appconfig.SaveConfigTo(cfg, path)` extracted; `SaveConfig` is a wrapper. Default path keeps the existing hardening; a non-default path creates a missing parent 0700, NEVER chmods an existing directory, and still forces the file to 0600.
- `Degraded=true` now set on the `checkModelsEntryKeys` path too (previously a typo inside `models[]` let the next `/infobar` press flush defaults over a hand-edited config).
- `late config diff` (`config_diff.go`) and `late config sync`/`edit` (`config_sync.go`, `config_edit.go`). Shared primitives other steps must reuse: `layerValues`, `configChange`, `buildLayerChanges`, `renderChanges`, `parseConfigLayer`, `setConfigField`, `configDeepCopyValue`, `backupSyncDestination`, `syncGitGuard`, `configDocumentValues`, `syncRefusal` (the "run it on the host" text — factor, do not copy).
- One definition of "different": `layers` drift count is now literally `buildLayerChanges`' row count.

**Slice 3 (partially).**
- `internal/compaction/shadow.go`: `ShadowSnapshot`, `Snapshot()`, and pure `StatsFromEntries`, `SamplesFromEntries`, `ReplayRowsFromEntries`, `FalseNegativeRateFromEntries`, `DistinctDecisionSegments`; `Stats`/`FalseNegativeRate`/`ReplayTable`/`UsageSamples` are now wrappers. One read instead of five. No existing test assertion was edited.
- `internal/compaction/assess.go`: `Assess(shadowPath, backendName, currentMode, candidates, maxLoss, minUsed)` returning `Assessment` with `ScoreSpread` (flat-half = `--mode static`; clamped = no `top_logprobs`; degenerate), `Candidate`, `Recommendation` (precedence calibrated > relocated-share > reference default, never <= 0), `Sufficiency`/`Calibratability` verdicts, `SuggestedMode`, single-line deduped `Warnings`. Band choice: hosted 25-45%, local/offline 20-35%, tie => lower share. 60+ subtests.

## Not done (in order)

1. `cmd/late/compaction_plan.go` — `resolvedCompactionKnobs` (built from the variables main.go resolves around lines 690-820), `setupPlan{Changes,Advisories,Refusals,Summary}`, `buildPlan`, `applySetupPlan`. Docs Step 4.1 starter set written ONLY where unset; already-set keys become advisories; never emit a threshold <= 0; staged-copy-then-swap mutation of a COPY (`internal/tui/update.go:952-971` is the precedent); refuse before touching disk on `loadErr`, non-empty `Refusals`, empty plan, or a non-durable destination; backup before write; reuse the shared refusal/scope/git-guard text from `config_sync.go`.
2. Compaction CLI: 5 flags (`-compaction-setup`, `-compaction-assess`, `-compaction-assess-json`, `-compaction-setup-apply`, `-compaction-setup-project-config`), `validateCompactionSetupFlags`, dispatched immediately before `-check-compaction` (main.go ~776, i.e. after knob resolution and before the pipeline block at ~816), text + `schema_version:1` JSON renderers. Register in `help.go`'s `Context compaction` group AND `help_test.go`'s manual flag mirror, or the `Other:` assertion fails.
3. `cmd/late/config_menu.go` — the single interactive menu, with `-compaction-setup` deep-linking into it.
4. TUI `/config` read-only view (insert into `AvailableCommands` alphabetically: after `/compose`; update the hand-written `/help` literal; compute the environment ONCE at startup and pass it in — never probe in `Update`/`View`).
5. `late-podman` additive env (`LATE_PODMAN_WORKSPACE`, `_CONFIG_ORIGIN`, `_CONFIG_SOURCE`) + `test/late-podman-test.sh` assertions.
6. Docs: new `docs/config-management.md`; `docs/jev-compaction.md` automated-path subsection, flag table, and the container durability/scope gotchas; README + README.zh-CN bullets.
7. Final verification. NOTE: podman is unavailable in this build container, so the in-container and remote matrix must be run elsewhere and reported as NOT RUN rather than skipped silently.

## Facts worth not re-deriving

- `late-podman` mounts `/root/.config/late` `ro=true` (bind :1055, volume :1099); with a separate config it COPIES it into the container layer (:1122-1134) where `--rm` loses it. `sync_out` has exactly one call site (:1205) and only ever restores the WORKSPACE; nothing copies a project config back to `~/.config/late`. `.late/` is gitignored in this repo (`.gitignore:25`).
- `internal/config/config.go` is gofmt-dirty on main (one 32-line hunk). Never reformat it; measure before and after.
- The suite runs as root, so chmod-based "unwritable" fixtures don't bite — put a regular FILE where the config dir's parent should be instead.
- `internal/config` must not import `internal/compaction`, and vice versa.

## Execution protocol (context safety)

The previous session died from orchestrator context exhaustion: every coder returned a 400-1500 word inline report. Two rules fix it.

1. Subagent replies MUST be at most 15 lines: what changed (paths), the test command run, pass/fail, and any blocker. No file contents, no pasted test output, no prose about decisions unless they change the spec.
2. One todo per spawn. Specs live in `implementation_plan.md` and this file, so a spawn prompt can be three lines: "Do todo NN below; read the named files; report <=15 lines."

## Remaining work, decomposed (N1 first)

- N1 `cmd/late/config_diff.go`: truncate long rendered values in `renderChanges` to ~60 runes + ` (+N chars)`; comparison stays full-value; extend one diff test (long value truncates, action still correct).
- N2 `cmd/late/compaction_plan.go`: `resolvedCompactionKnobs` struct ONLY, fields matching what main.go resolves around lines 690-820 (read them, do not invent names). No logic.
- N3: `buildPlan` core — mode change only when `SuggestedMode != "" && != resolved.mode`; `compaction-threshold`/`-thresholds` only when they differ; NEVER emit `<= 0` (push to `Refusals`). 4 tests.
- N4: Step 4.1 starter set, written ONLY where unset; already-set keys become `kept X = v (already set)` advisories; one-line rationale per key. 3 tests.
- N5: advisories — flag overrides, `backendErr` (quote the typed error, point at `-check-compaction`), missing `models[].context-size-tokens`, `UnknownTopLevelKeys` drop warning (or "check unavailable"), offline backend. 4 tests.
- N6: `applySetupPlan` refusal matrix ONLY — `loadErr`, non-empty `Refusals`, empty plan, non-durable destination via configenv, `Degraded` cfg; each refuses before touching disk, writes nothing, creates no backup. 5 tests.
- N7: `applySetupPlan` write path — backup first, staged-copy-then-swap on a COPY (fresh map/slice/`*bool`, precedent `internal/tui/update.go:952-971`), `SaveConfigTo`, commit fields back only on success, cfg unchanged on failure, scope footer reusing `config_sync.go` text (factor it out, do not copy). 4 tests.
- N8: 5 new flags + `validateCompactionSetupFlags` + `help.go` "Context compaction" group AND the `help_test.go` manual flag mirror (otherwise the no-`Other:` assertion fails). Parse/exclusions only. 3 tests.
- N9: `-compaction-assess` text report, `text/tabwriter` shaped like `formatReplayTable` — do NOT modify `formatReplayTable` (`replay_shadow_test.go` pins it). 2 tests.
- N10: `-compaction-assess-json`, `schema_version: 1` envelope `{shadow, assessment, plan, target, apply}`. 2 tests.
- N11: `-compaction-setup-apply` (+ `-project-config`) wired to `buildPlan` + `applySetupPlan`, exit 1 on refusal. 3 tests.
- N12: `-compaction-setup` TTY guard (`term.IsTerminal`); until the menu exists print the assess report so the flag is never a lie. 2 tests.
- N13: dispatch block immediately BEFORE `-check-compaction` (main.go ~776) — after knob resolution, before the pipeline block (~816); reuse `-calibrate-max-loss`/`-calibrate-min-used` via `flag.Visit`; keep `-replay-shadow`/`-calibrate-compaction` pre-`LoadConfig` and silent. 2 tests.
- N14: `cmd/late/config_menu.go` skeleton — Overview + Keys steps, `tea.View`, up/down/enter/esc/q/?, TTY guard. 4 tests.
- N15: menu Diff and Sync steps calling the EXISTING runners. 3 tests.
- N16: menu Compaction step — assess -> plan -> confirm -> `applySetupPlan`. 4 tests.
- N17: `-compaction-setup` opens the menu at the Compaction step (one interactive surface only). 2 tests.
- N18: TUI `/config` read-only view — `AvailableCommands` after `/compose` (an alphabetical test pins order), enter-chain dispatch, the hand-written `/help` literal, environment computed ONCE in main.go and passed in.
- N19: `late-podman` additive `-e LATE_PODMAN_WORKSPACE/_CONFIG_ORIGIN/_CONFIG_SOURCE` + `test/late-podman-test.sh` assertions. No mount/`ro`/sync/exclusion changes.
- N20: new `docs/config-management.md`.
- N21: `docs/jev-compaction.md` automated-path subsection, flag table rows, container durability/scope/shared-volume gotchas.
- N22: README + README.zh-CN bullets, `compactionUnavailableStatus` hint (check for pinned test strings first).
- N23: final gate (gofmt on touched files only — `internal/config/config.go` is already dirty on main, measure before and after).
- N24: manual matrix; report in-container and podman-remote cases as NOT RUN (no podman here).

Completed: todos 1-13 of the previous list (configenv, UnknownTopLevelKeys, `late config where/path/layers/show`, startup warning, `SaveConfigTo`, `Degraded` hardening, `config diff`/`sync`/`edit`, shadow `Snapshot` + `…FromEntries`, `compaction.Assess`). `assess.go` was finished but never marked done.
