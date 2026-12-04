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

---
## Session 3 — audit closure (plan Step 1–21 vs what shipped)

The "Slice 4/5/6" names died with the orchestrator's memory and are unrecoverable (git has nothing: the only dangling commit is Nov 27, unrelated). The work they covered was NOT lost — the handoff's 7 "Not done" items = plan Phases 4/6/7 = N1–N24, all executed. What HAD been lost was detail inside plan Steps 9/12/19/20, because the N-list was written from memory. All of it is now closed (commits after `c0eb67c`):

- Setup flags are rejected (exit 2) when combined with `-replay-shadow` / `-calibrate-compaction` / `-check-compaction`, checked right after `flag.Parse` — the diagnostics exit hundreds of lines above the setup dispatch, so the position is the fix. A source-order test says so.
- `-compaction-setup-apply -compaction-assess-json` prints exactly one document, with `apply{applied,path,scope,backup}`; `schema_version` stays 1 (additions only). No `shadow` block on purpose: `assessment` is `compaction.Assessment` verbatim and already carries every shadow count.
- Text reports print `writes to: <path> — <durability>: <consequence>; <scope>`; the plan table's left label stopped being a fake layer name (`resolved` -> `recommended`).
- Menu gained the Help step (`?` jumps to it; one help text) and `d` raw-JSON view (masked through the same walk `show`/`diff` use, fails closed on an undecodable file), and Overview now names shadowed layers as "not used here".
- Menu gained a **Preflight** row (`p` from the Compaction step): `compactionPreflightReport` returns text+verdict, main.go prints it unchanged.
- 19 `main.go:<line>` citations replaced with resolver+variable+block names; a note in the struct's doc says why.

Gate at the last commit: build/vet clean, `go test -count=1 ./...` green, `-race` green on cmd/late + tui + configenv + config + compaction, `gofmt -l .` delta 0 vs the 9-file baseline, `./test/late-podman-test.sh` passing.

### Manual matrices actually run in session 3 (isolated HOME + workspace under git-ignored `.late/`, deleted afterwards)
Step 20 host cases 1, 2 (dry + `--apply`), 3, 7, 8 all PASS — including the central scope claim: after a project-layer write the user config is byte-identical (`cmp`), and `sync --from project --to user --apply` promotes with a backup. Case 2's "project in force" expectation in the plan is container-only; on the host the project layer is correctly reported as not in force. Case 10 partial: no-op editor and missing-editor paths verified live; the typo path is covered by tests only (see nit 2). Step 19: replay/assess numbers cross-check identical at all 5 shared thresholds; flat-half and empty-log cases PASS.
**Still NOT RUN:** anything needing real podman (in-container assess/apply, `ro=true` refusal, `/late-podman/config.json` container copy, `podman-remote`).

### FINDINGS — all six fixed (commits after the session-3 handoff)
1. FIXED — **apply persists a threshold when the evidence says it cannot.** With the outcome ledger removed, assess reports calibratability `thin` ("fewer than 10 used samples") and sufficiency `blocked`, falls back relocated-share, and `-compaction-setup-apply` exits **0** and writes. `applySetupPlan`'s refusal matrix has no verdict gate, and apply's stdout never repeats the WARNINGS block, so a CI job sees 0 + "applied". Proposed: refuse when the spread is degenerate or sufficiency is `blocked`; always echo WARNINGS on the apply path.
2. FIXED — **`$EDITOR`/`$VISUAL` is exec'd without argument splitting**, so `EDITOR="code -w"` fails with "not on PATH". The error names the whole string and the target file, and never touches the file — but common editors that need a wait flag cannot be used.
3. FIXED — **Clamped-scorer detection matches only the literals 0.05/0.95** (`assess.go` `scoreClampLow/High` + `spreadSignatureShare >= 0.9`). A scorer saturating at exactly 0.0/1.0 reads "clear" on all three signatures and, if any backend resolves, yields `suggested_mode = "enabled"`. Control runs at 0.05/0.95 fire correctly.
4. FIXED — **Offline (scripted) evidence is flagged, not gated.** With `compaction-backend: "offline"` and a scripted-grid log, apply wrote 12 keys including `compaction-mode: enabled` while an advisory said the data is a plumbing check. The advisory also asserts the log "was produced by the scripted scorer" — inferred from current config, not evidenced by the log.
5. FIXED — `late config where` prints `loaded: <path>` even when that file does not exist (`layers` correctly says `exists: no`). Reads as "this file is in force" on a fresh install.
6. FIXED — Rewriting a config that never had `enabled_tools` materialises `"enabled_tools": null` (harmless: `config.go` maps nil -> defaults).
7. Deferred, not done: configDurabilityWords lives in cmd/late/config_menu.go and is also used by internal/tui; moving it to internal/configenv would let the writes-to phrase live beside its data instead of beside one caller. Deliberate, low value, no plan attached.
