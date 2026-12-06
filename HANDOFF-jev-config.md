# Handoff — JEV config provenance + compaction automation

Plan of record: `implementation_plan.md` (gitignored; its checkboxes are NEVER ticked and mean nothing — section 6 "Resumption addendum" is the only part that is current). Progress of record = git log on `main` + this file.

## Done and verified (all committed; `go build ./...` clean, `go test -count=1 ./...` green at every commit)

**Slices 1-3** (commit `5204164`): `internal/configenv` provenance (durable / read-only / container-copy — copy check BEFORE the writable probe); `UnknownTopLevelKeys`/`KnownConfigKeys`; `late config where|path|layers|show` dispatched BEFORE `LoadConfig` (it creates a default config.json); no-false-warning startup; `SaveConfigTo`; `Degraded` on the models-entry-keys path; `late config diff|sync|edit`; shadow `Snapshot()` + `…FromEntries`; `compaction.Assess`; long-value truncation in `renderChanges`.

**Phase 4 — compaction automation** (commits `2b48674`→`5b45ca2`, one per step, each message a decision record):
- `resolvedCompactionKnobs` mirrors main.go's resolutions; `compactionProtectedRoles` deliberately absent (the plan never writes it). (SUPERSEDED in session 4: the struct now CARRIES `protectedRoles` + `quarantineRejected` — runtime-only carriers, because `compactionGateFrom` takes the struct as its whole input; `buildPlan` still proposes neither key, and must not start.)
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

---
## Session 4 — /compaction live editor

**Shipped** (working tree on top of `6ce0ed6` — UNCOMMITTED when this was written): TUI `internal/tui/compaction_edit.go` (draft type, row table, steppers, parsers, dirty check, the `(!live)`/`[flag]` markers), `compaction_edit_view.go` (the screen), `ViewCompactionEdit` + `/compaction` in `AvailableCommands` — sorts DIRECTLY BEFORE `/compose`, `/config` stays directly after it — plus the hand-written `/help` literal; adapter `cmd/late/compaction_live.go` (`liveCompaction`, `snapshot`/`knobState`/`set`/`setKnobs`, `compactionGateFrom`, `compactionKnobWarnings`, `startupCompactionKnobs`) and `compaction_live_tui.go` (`draft()` / `commit()`). Tests: `compaction_live_test.go`, `internal/tui/compaction_edit_test.go`, `…_rows_test.go`. No new root flag and no config-menu step (D1), so `help_test.go`'s flag mirror and the menu tests are out of scope.

**THE MECHANISM.** `liveCompaction` (mutex-guarded) is the single runtime source of truth after startup: `newHistoryCompactionRunner` and `newExecutorContextCompactor` read `s := live.snapshot()` PER INVOCATION (mode + derived `shadow` + `copyGateConfig`, nil-ness preserved) instead of capturing shadow/threshold/gate by value; a commit updates the holder FIRST, then `pipeline.ApplyGateConfig(gate)`, then `EnableRelocation` so the last threshold applier wins, as startup arranges. Subagents need no separate step — they own no compaction state, they share the process-global executor hooks (`executor.SetToolResultCompactor`, `executor.SetContextCompactor`), the pipeline and the store, so one mutation here plus one `ApplyGateConfig` is the whole propagation. Deleting the shared mutable `historyGate` also removed a PRE-EXISTING data race: `session.CompactContext` read that `*GateConfig` unguarded from executor goroutines. `internal/compaction` untouched (D6).

**Decisions.** `y` is the ONLY key that writes (save+apply); `a` applies to this session and writes NOTHING — the outcome prints `nothing was written` (D10). Those two plus `enter`/`d`/space are swallowed by `updateCompactionEditor` on purpose: un-owned they would answer a tool approval, submit the prompt, or scroll the viewport. Mode change refused while `m.hasActiveAgent()`, ANY apply refused while `m.CompactionRunning` (D5), both synchronously in `applyCommit` before the Cmd exists. `expand`/`recall` are NEVER unregistered on enabled→shadow (D7) — the history already holds `[[elided id=…]]` pointers; re-arm is an idempotent `Register`. Mode `off` is not live-enterable: `wired()` false ⇒ refuse by naming the pipeline-dependent rows, change and write nothing, save + restart is the route (D2) — but `jev-autocompact`/`-percent` are Model fields, not gate state, so they still apply AND save on such a run. The retrieval hook is now installed whenever there is a pipeline and checks `live.retrievalEnabled()` PER TURN (there is no re-registration path, so gating installation on the knob made a live flip inert for root and every child).

**Facts worth not re-deriving.**
- `commit()` MUST run on a `tea.Cmd`, never inline on the Update goroutine: `ApplyGateConfig` → `publishStatus` → sink → `p.Send` is an unbuffered send whose only reader is that blocked Update goroutine — permanent self-deadlock (SIGQUIT: tea.go ← main.go ← pipeline.go ← gate.go ← commit ← applyCommit). No unit test catches it because NO test runs a `tea.Program` (`tea.NewProgram` appears only in `main.go` and `config_menu.go`).
- `compactionGateFrom` is the ONLY `GateConfig` assembler in package main; `TestGateAssemblyLivesOnlyInTheBuilder` greps `main.go` for every `gate.X` assignment (0 allowed) and counts package-wide call sites (≥2). Startup's 7 locals reach it through `startupCompactionKnobs` BY NAME — Go's unused-local rule plus a source-order test that indexes `compactionProtectedFloorPercent` mean they can be neither deleted nor `_ =`-blanked.
- `newLiveCompaction(cfg, environment, mode, threshold)` takes configEnv + appConfig at CONSTRUCTION, not at `attach`: attach runs only inside main()'s pipeline block, so an unwired run held a zero Environment and SAVE answered the FALSE "no config directory or workspace could be resolved". `hasEnvironment()` is what separates "never measured" from "measured, no path". Hard invariant: nothing reachable from `draft()`/`commit()` may call `configenv.Detect()` (creates + unlinks a probe file) or `appconfig.LoadConfig()` (creates a default config.json) — they run on a per-keypress path.
- `CompactionFacts.Threshold` has NO renderer (the footer chip prints mode / backend / counters only), so prove a threshold change with the `/jev-compact-context` report ("N segments elided"), not the bar.
- `&s.gate` from a nil holder's snapshot is a pointer to a ZERO `GateConfig`, not the old nil — reads the same today only because `CompactContext` normalises an unset `KeepThreshold` to the walk threshold and treats a 0 `MaxElideFraction` as a closed tripwire (flagged in-line at both call sites).
- The "subagents share everything" line is about the POLICY, never the context: a child owns its own session (`agent.go:92` — `session.NewSubagentSession(…, []client.ChatMessage{}, …)`, first message `Goal: …`) and `newExecutorContextCompactor` compacts `req.Session`, so nothing is shared but the settings. CARVE-OUT: children inherit the tool registry BY SNAPSHOT at spawn (`agent.go:96`, `parent.Registry().All()`), so a running child NEVER gains `expand`/`recall` on a shadow→enabled flip — only children spawned after it do. That is the second reason mode flips need idle agents (the first is the tool list on an in-flight request); gate/threshold/retrieval have no such effect because they change no tool list.

**Gate at this commit**: `go build ./...`, `go vet ./...`, `go test -count=1 ./...` clean; `go test -race` green on `cmd/late` + `internal/tui`; `gofmt -l .` delta 0 vs the 10-file baseline. The baseline is 10 now because `cmd/late/main.go` is gofmt-dirty AT HEAD too (the `historyCompactionParams` block, pre-existing from the merged `fix/compaction_failures` branch — never reformat it, same rule as `internal/config/config.go`). Manual matrix 9/10 PASS, including the central hot-apply proof (same session, no restart: elided segments 61 → 9 when the threshold went 0.35 → 0.05) and idempotence with a byte-identical `config.json.bak`. **NOT RUN (no podman in this build container):** every container/remote case.
