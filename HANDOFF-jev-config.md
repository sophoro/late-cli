# Handoff — JEV config provenance + compaction automation

Plan of record: `implementation_plan.md` (gitignored; its checkboxes are NEVER ticked and mean nothing — section 6 "Resumption addendum" is the only part that is current). Progress of record = git log on `main` + this file.

## Done and verified (all committed; `go build ./...` clean, `go test -count=1 ./...` green at every commit)

**Slices 1-3** (commit `5204164`): `internal/configenv` provenance (durable / read-only / container-copy — copy check BEFORE the writable probe); `UnknownTopLevelKeys`/`KnownConfigKeys`; `late config where|path|layers|show` dispatched BEFORE `LoadConfig` (it creates a default config.json); no-false-warning startup; `SaveConfigTo`; `Degraded` on the models-entry-keys path; `late config diff|sync|edit`; shadow `Snapshot()` + `…FromEntries`; `compaction.Assess`; long-value truncation in `renderChanges`.

**Phase 4 — compaction automation** (commits `2b48674`→`5b45ca2`, one per step, each message a decision record):
- `resolvedCompactionKnobs` mirrors main.go's resolutions; `compactionProtectedRoles` deliberately absent (the plan never writes it).
- `buildPlan(cfg, raw, a, resolved) setupPlan` — PURE. `raw` (destination's own top-level keys) is a parameter because a bool's zero value cannot tell "absent" from "explicitly false": presence must be answered by the FILE. Rules: mode / threshold / thresholds only when they differ (`strconv 'g'` both sides); NEVER a value <= 0 (Step 5 rule 2 → `Refusals`); Step 4.1 starter set (10 keys, docs/jev-compaction.md:296-319) written ONLY where unset, already-set keys become `kept X = v (already set)` advisories; 5 advisory families (flag overrides, backendErr quoted, missing `context-size-tokens`, unknown destination keys, offline scorer). A healthy input yields ZERO advisories.
- `applySetupPlan` — refuses BEFORE touching disk on: unresolvable destination, loadErr, plan Refusals, empty plan, `Degraded`, non-durable destination. Then backup → staged deep copy → `SaveConfigTo` → commit back to the caller's cfg only on success. `configChange.NewRaw json.RawMessage` carries the exact JSON to write, because writing from the display string is lossy.
- Factored so surfaces cannot drift: `notDurableRefusal` (shared with `syncRefusal`), `applyScopeFooter` (reuses sync's scope lines), `resolveCompactionKnobsFrom(cfg)` — main.go calls it and overwrites EXACTLY 4 fields (mode, threshold, flagOverrides, backendErr); a test forbids assigning anything else there.
- CLI: 5 flags (`-compaction-setup`, `-compaction-assess`, `-compaction-assess-json`, `-compaction-setup-apply`, `-compaction-setup-project-config`), `validateCompactionSetupFlags` (exit 2 = usage, 1 = refused write), `renderAssessReport` (tabwriter widths mirror `formatReplayTable`, untouched), `schema_version:1` envelope `{schema_version, assessment, plan, target, apply}`, `runCompactionSetupCLI`, dispatch block in main.go AFTER the last knob and BEFORE the pipeline block, OUTSIDE the mode check (mode=off must still assess). A source-order test pins that position.
- `late config` menu (`cmd/late/config_menu.go`): ordered step table; Overview/Keys/Diff/Sync/Compaction; all I/O in tea.Cmds; busy guard; clipped body with `lines a-b of n`; sync needs `a`, compaction needs `y`; no alt screen; one shared `interactiveTerminalAvailable`. `configShowEntries` is shared with `show` (verified byte-identical against a pre-change binary).

## Decisions taken (do not re-litigate without a reason)
- The Step 4.1 starter set INCLUDES `compaction-protected-roles` (the plan file's Step-10 list omitted it; docs win — the automated path must produce what the docs tell a human to write).
- Starter set applies whenever the RESULTING mode is `enabled`, not only on shadow→enabled.
- Empty calibrated `Overrides` never REMOVES a user's existing `compaction-thresholds`.
- The per-candidate false-negative rate is NOT in the assess report: `Assessment` does not carry it (different numerator/denominator). Text footnotes point at `-replay-shadow`.
- KNOWN, ACCEPTED: `-compaction-assess` still creates a default `config.json`, because `appconfig.LoadConfig()` runs ~530 lines above the mandated dispatch position. Fixing it would mean duplicating main.go's flag-aware knob resolution, which is the one thing this design forbids. Document it in `docs/jev-compaction.md` (N21), do not "fix" it silently.
- `pathutil.LateDataDir` ignores `XDG_DATA_HOME` (it is `$HOME/.local/share`) — temp-`HOME` fixtures must set `HOME`.

## Facts worth not re-deriving
- The suite runs as root: chmod-based "unwritable" fixtures never fail. Build `configenv.Environment` VALUES directly, or put a regular FILE where a parent directory must be.
- `internal/config/config.go` is gofmt-dirty on main; NEVER reformat it (measure `gofmt -l` before and after; baseline dirty list = client/logit_bias_test.go, config/config.go, mcp/client.go, mcp/config.go, plugin/command.go, plugin/installer.go, plugin/manifest.go, plugin/skills_cleanup_test.go, tui/bootstrap_test.go).
- `internal/config` must not import `internal/compaction`, or vice versa.
- `help_test.go` holds a manual mirror of every flag; a new flag missing from `help.go`'s group fails the no-`Other:` assertion.
- `formatReplayTable`, `AvailableCommands` alphabetical order (`plugin_test.go:92`), and the `/help` literal are all pinned by tests.
- podman is unavailable in this build container: the in-container and remote matrix must be reported NOT RUN, not skipped silently.

## Execution protocol (context safety)
1. Subagent replies ≤ 15 lines: paths changed, command run, pass/fail, blocker. No file contents, no pasted test output.
2. One todo per spawn. Specs live in `implementation_plan.md` + this file.

## Remaining work
- N18 TUI `/config` read-only view — `AvailableCommands` after `/compose`, enter-chain dispatch, the hand-written `/help` literal, environment computed ONCE in main.go and passed in (never probe in Update/View).
- N19 `late-podman` additive env `LATE_PODMAN_WORKSPACE` / `_CONFIG_ORIGIN` / `_CONFIG_SOURCE` in the env-forwarding region (:1108-1113) + `test/late-podman-test.sh` assertions. No mount/`ro`/sync/exclusion changes.
- N20 `docs/config-management.md`. N21 `docs/jev-compaction.md` automated-path subsection + flag table rows + container durability/scope gotchas (+ the LoadConfig note above). N22 README + README.zh-CN bullets, `compactionUnavailableStatus` hint (check pinned test strings first).
- N23 final gate (build, vet, `go test -race`, gofmt on Touched files only vs the baseline list). N24 manual matrix; report podman cases as NOT RUN.

---
## Session 2 — COMPLETE (all of N1–N24 committed on `main`)

Everything in "Remaining work" above is implemented and committed; read `git log --oneline` from `2b48674` to HEAD — each message is a decision record. Gate at the last commit: `go build ./...` and `go vet ./...` clean, `go test -count=1 ./...` green, `go test -race` green on `cmd/late internal/tui internal/configenv internal/config internal/compaction`, `gofmt -l .` delta 0 against the baseline list, `./test/late-podman-test.sh` passing.

### Manual matrix (host, against a built binary)
- `-compaction-assess` over the real 8671-decision shadow log: calibrated 0.15 + per-group overrides, `… (+168 chars)` truncation, the backend advisory quoting the typed error with its key paths, read-only footer.
- `-compaction-setup-apply`: wrote `compaction-threshold` + `compaction-thresholds`, `config.json` 0600, `config.json.bak` 0600 byte-identical to the original. Second run: "no changes … no file, directory or backup was created" — idempotent.
- `-compaction-assess -compaction-assess-json` on a fresh HOME: `schema_version: 1`, `log_present: false`.
- Exit codes verified: 2 for `-compaction-assess-json` alone and for assess+apply; 0 for assess, setup-piped, and an apply with nothing to write.
- `late config where` and no-verb `late config` piped: non-interactive path, no menu started, nothing written.
- **NOT RUN (no podman in this build container):** in-container assess/apply, the refusal against a real `ro=true` bind, the container-copy refusal against a real `/late-podman/config.json` staging marker, and a project-layer write into a real `.late/`. Each is covered by Go tests that construct the `configenv.Environment` or the staging marker, but none has been run through an actual container.

### Two nits left deliberately
1. The plan table header prints `changes: resolved -> user (…)`; "resolved" reads like a layer name. Cosmetic only.
2. A first invocation of `./test/late-podman-test.sh` exited 1 once with no assertion message (around the remote `sync_out`/tar path) in ~9 runs; 5 consecutive runs after that were clean. The suite is fail-fast without a message — reach for `bash -x` if it recurs.
