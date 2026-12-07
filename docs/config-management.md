# Config Management

One question, three parts: **which config file is in force right now, can a write to it survive, and where do I open it?** Before `late config` existed, `late` answered none of the three, and the paths alone cannot: three different files can all honestly be called "the config" — `~/.config/late/config.json`, the `<workspace>/.late/podman-config.json` that `late-podman` stages *as* that same filename, and the container's own copy that `podman run --rm` throws away. This guide answers each part in the order a user asks it, and names the failure each rule prevents.

> **Companion references:** [config-reference.md](config-reference.md) (the exhaustive `config.json` schema, precedence, and strict parsing), [jev-compaction.md](jev-compaction.md) (the compaction setup automation and the live `/compaction` editor, both of which write config keys), [quickstart.md](quickstart.md) (general setup and `late-podman` usage), and [architecture.md](architecture.md) (the broader runtime).

## Contents

- [The layers, and which one is in force](#the-layers-and-which-one-is-in-force)
  - [The precedence chain](#the-precedence-chain)
  - [The words `late` uses for them](#the-words-late-uses-for-them)
- [Durability: will a write survive?](#durability-will-a-write-survive)
  - [What each state means for `sync`, `edit`, `-compaction-setup-apply`, and `/compaction`](#what-each-state-means-for-sync-edit--compaction-setup-apply-and-compaction)
  - [What each state means for a TUI settings save](#what-each-state-means-for-a-tui-settings-save)
- [Scope: writing one layer does not change the other](#scope-writing-one-layer-does-not-change-the-other)
- [The verbs](#the-verbs)
  - [`late config where` — which file, and where to edit](#late-config-where--which-file-and-where-to-edit)
  - [`late config path` — the path, and nothing else](#late-config-path--the-path-and-nothing-else)
  - [`late config layers` — the whole stack](#late-config-layers--the-whole-stack)
  - [`late config show` — effective value and source layer](#late-config-show--effective-value-and-source-layer)
  - [`late config diff` — the two files side by side](#late-config-diff--the-two-files-side-by-side)
  - [`late config sync` — copy settings between layers](#late-config-sync--copy-settings-between-layers)
  - [Adding a model without an editor — `list-models`, `add-model`, `remove-model`](#adding-a-model-without-an-editor--list-models-add-model-remove-model)
  - [`late config edit` — open the file you can actually persist](#late-config-edit--open-the-file-you-can-actually-persist)
  - [`late config` with no verb — the interactive menu](#late-config-with-no-verb--the-interactive-menu)
  - [`/config` in the TUI](#config-in-the-tui)
  - [`/compaction` in the TUI — the write route that also applies](#compaction-in-the-tui--the-write-route-that-also-applies)
- [Two footguns](#two-footguns)
  - [Unknown top-level keys are dropped when anything saves](#unknown-top-level-keys-are-dropped-when-anything-saves)
  - [`late config` never creates a config file](#late-config-never-creates-a-config-file)

---

## The layers, and which one is in force

`late` loads exactly one file: `<config dir>/config.json`, where the config directory is `$XDG_CONFIG_HOME/late`, falling back to `$HOME/.config/late` (Windows: `%APPDATA%\late`). Everything else is a file that *reaches* that path by some mechanism, and the mechanism is what you actually need to know.

### The precedence chain

`late-podman` resolves which host file to present as the container's `config.json` in this order (the same order stated in [quickstart.md](quickstart.md)):

1. `--config FILE` (launcher option)
2. `LATE_PODMAN_CONFIG` (environment variable)
3. `<workspace>/.late/podman-config.json` (project layer)
4. `~/.config/late/podman-config.json` (user-scoped podman override)
5. `~/.config/late/config.json` (fallback: the host's own config)

The winner is bind-mounted or copied into the container **as `/root/.config/late/config.json`**. That staging is the reason an inspector is necessary at all: inside the run the loaded path is identical whichever layer won, so `cat`-ing the path tells you nothing about whose settings you are reading, and a plain host `late` never consults the project file at all.

### The words `late` uses for them

| Word | File | Who reads it | Scope |
| --- | --- | --- | --- |
| `user` | `~/.config/late/config.json` | `late`, always | every project on this machine |
| `project` | `<workspace>/.late/podman-config.json` | the `late-podman` launcher — never `late` itself | this workspace's container runs |
| `effective` | not a file: whichever layer *this run* actually loaded | — | this run |
| `container` | the in-run copy at `/root/.config/late/config.json` | inspection only — never a write destination | this run, then `--rm` discards it |

`effective` exists because the interesting comparison is usually "what my host file says" vs. "what this container is actually using", and inside a run those are different files behind one path. `container` is deliberately **not** a `--from`/`--to` value for `diff` and `sync`: copying *from* it is redundant (its settings are already in force) and copying *to* it is a write `--rm` deletes. `late config diff --to container` says exactly that rather than failing quietly.

---

## Durability: will a write survive?

`durability` answers "what happens to a write that returns no error". It is not a writable/not-writable boolean because of the third state below.

> **The expensive lesson, stated first:** inside `late-podman`, a write to the config **can succeed, report success, and be gone when the container exits**. The config directory is writable, `Save` returns `nil`, your editor says `Wrote …` — and the next run re-stages the file from the host and your edit never happened. Every write path in `late` checks durability *before* it touches disk, which is why some of them refuse instead of succeeding.

| `durability` | Meaning | Typical cause |
| --- | --- | --- |
| `durable` | a successful write is there next run | an ordinary host run |
| `read-only` | every write fails before it can mislead you | the launcher mounted the config directory `ro=true`, or the file/directory permissions do |
| `container-copy` | **a write succeeds and is LOST when the container exits**; the next run re-stages it | `late-podman` copied the resolved host file into the container's own filesystem |

`read-only` is the *safe* failure; `container-copy` is the dangerous one, so the container marker is checked before the writability probe. Container-ness is decided on container evidence (`/.dockerenv`, `/run/.containerenv`, or a forwarded `LATE_PODMAN_WORKSPACE`), never on durability — telling a user with a permission problem that they are "in a container" sends them hunting for one that does not exist.

### What each state means for `sync`, `edit`, `-compaction-setup-apply`, `/compaction`, and a TUI settings save

| State | `late config sync --apply` | `late config edit` | `late -compaction-setup-apply` | `/compaction` (press `y`) | TUI settings save (`/theme`, model picker, `/infobar`, `/timestamps`) |
| --- | --- | --- | --- | --- | --- |
| `durable` | writes the destination, backing it up to `<destination>.bak` | opens the loaded file | writes the plan, backing the file up to `<file>.bak` | writes the layer its `write to` row names, backing that file up to `<file>.bak` | writes the user file, as it always has — **no `.bak`** |
| `read-only` | **refused for the `user` layer** (exit 1, nothing written); `--to project` still works when the workspace is writable | opens the workspace project file when one is writable; when **nothing** is durable it warns before handing over the editor | **refused for the `user` layer** (exit 1) — the plan is printed, no file, no directory, no backup | **refused for the `user` layer** (nothing written, no directory, no backup), and the refusal names the row as the fix — *"switch the `write to` row to the project layer"* — rather than a command to go run elsewhere, because the screen can move it | **refused**, and the refusal carries the reason on the status line while the change stays applied for this session — nothing written, so no backup either |
| `container-copy` | **refused for the `user` layer**; the `project` layer (the workspace file) is durable in the same run and is offered instead | opens the **workspace project file**, never the throwaway copy | **refused for the `user` layer**; `-compaction-setup-project-config` targets the workspace file, which does persist | **refused for the `user` layer**; with a writable workspace the row opens on `project` already, because `EditThis()` says the loaded path is a copy | writes `<workspace>/.late/podman-config.json` instead, with **no `.bak`**, and the message says the project layer and "this workspace only" |

Durability is a property of the **destination**, not of the run: inside a throwaway container the loaded path evaporates on exit while `<workspace>/.late/podman-config.json` in the very same run is perfectly durable. That is why "write the workspace layer from in here" is a real fix and not a consolation prize.

### What each state means for a TUI settings save

Changing a setting in the chat TUI — the theme picker, `/theme <name>`, the model picker, `/infobar`, `/timestamps` — no longer writes `~/.config/late/config.json` unconditionally. The destination is resolved from the same environment facts `/config` renders, before any byte is written (guard, then resolve, then write), so a nil or Degraded config and a destination that cannot persist both fail with nothing created.

- **`durable`** — the user file, exactly as before.
- **`container-copy` or `read-only`** — the in-container `~/.config/late/config.json` is a throwaway copy: the launcher runs the container with `--rm` and `sync_out` copies back only the workspace volume, so a config write is never copied out of the run. The destination therefore moves to the **project layer**, `<workspace>/.late/podman-config.json`, which is inside the mounted workspace, comes home on exit, and is re-resolved by the launcher's precedence chain on the next run.
- **The scope is stated in the message, always.** Naming the layer is the point: a project save says *"this workspace only"* so nobody reads it as a global change.

```text
saved to project config — this workspace only: /home/you/repos/app/.late/podman-config.json
saved to user config: /home/you/.config/late/config.json
```

- **Under an explicit override** (`late-podman --config FILE` or `$LATE_PODMAN_CONFIG`) the write still lands in the project layer, and the message gains a second sentence: the override ignores project- and user-level config, so this change will not affect the run that is already using it. That is correct *and* durable, not a defect — the precedence chain puts `--config`/`$LATE_PODMAN_CONFIG` above `<workspace>/.late/podman-config.json`, and `configenv` computes `projectLeads := launcherRun && project.Exists && !override`, so the project file is simply not consulted while an override is in force. The edit is worth keeping for the runs that do **not** pass the override.
- **When nowhere durable exists** — no writable project layer — the save is refused and the status line says so, while the change stays applied for this session. A setting that silently evaporates with the container is worse than a stated refusal: it leaves no way to learn of the loss short of noticing the setting reverted.
- **Before the first save to a non-default path in a session**, the destination is probed for top-level keys the `Config` struct does not declare — the writer is a whole-struct rewrite and does not preserve them — and the report names them (`note: this write does not preserve the unrecognized top-level key(s): …`). The warning fires at most once per path per session, and the default user-layer path is exempt, so host saves are unchanged. See [the footgun below](#unknown-top-level-keys-are-dropped-when-anything-saves).
- **The project file lives in your repository.** If it is not ignored, add it to `.git/info/exclude` (`echo '.late/podman-config.json' >> .git/info/exclude`) — the same hint `sync` prints via its git guard.
- **This route takes no backup — no `<file>.bak` — and that is deliberate.** The four routes that share the write contract above all back the file up first; a settings save does not. Runtime toggles are high-frequency and best-effort, and a backup per toggle would litter the working tree. It is also the behaviour this route replaced: `SaveConfig` never took a backup on the user layer, so nothing regressed. And in the `container-copy` case the destination is a file in your repository, where a sibling `.bak` would double the ignore burden described above — the reason no backup was added. The discovery problem the backup would have solved is covered by the two things that do happen: the destination path is always named in the message, and the unknown-key probe above warns before the write.

One consequence is intended rather than incidental: on subsequent runs a project config outranks a host `~/.config/late/podman-config.json`, because of the precedence order above. The first in-container save can therefore change which config is in force later, which is why the path is always named — it is never silent.

---

## Scope: writing one layer does not change the other

Both directions bite, so both are printed after every successful write:

- **A project-layer write is not copied back to `~/.config/late/config.json`, and nothing does it for you.** `late-podman` syncs the *workspace* out and never the config directory, so the file comes home while your edit to the user config has no route to the host at all. A project config applies only to `late-podman` runs of this workspace; a plain host `late` still loads its own file.
- **A user-layer write does not outrank a project file inside containers.** While `<workspace>/.late/podman-config.json` exists, it is staged in place of the user file, so the change you just saved is shadowed exactly where you were working.

To promote a project config to the user layer, run it on the host:

```bash
late config sync --from project --to user --apply
```

To demote (push your host settings into the repo's pinned config), the mirror command, dry run first:

```bash
late config sync --from user --to project          # preview only
late config sync --from user --to project --apply  # writes <workspace>/.late/podman-config.json
```

The same scope sentence is printed by `late config sync --apply`, the interactive menu, `late -compaction-setup-apply`, and the TUI's `/compaction` save — four surfaces, one builder, so none of them can describe the reach of a write better than the others.

---

## The verbs

`late config help` prints the list; every verb runs without a terminal, which is what makes them usable from scripts and CI (only `edit` needs an editor, and even it degrades to printing the path and telling you to set `$EDITOR`). Exit codes are uniform: `0` success (including "these two files differ" for `diff`, and a dry run for `sync`), `1` for anything you have to act on.

### `late config where` — which file, and where to edit

```bash
late config where
```

```text
loaded:  /home/you/.config/late/config.json (user, durable)
scope:   user — every project on this machine
edit:    /home/you/.config/late/config.json (durable)
workspace: /home/you/repos/app   project config: /home/you/repos/app/.late/podman-config.json
note:    late reads only the loaded file; /home/you/repos/app/.late/podman-config.json takes effect only when late-podman stages it into a container
```

The `note:` line is chosen for the situation and is the whole point of the verb: a throwaway run gets *"the config here is a copy late-podman re-stages each run; write the workspace file instead"*, a read-only mount gets *"this config rejects writes, so saving from late or by hand fails until the mount or its permissions change"*, and a container whose project file won gets the explanation that the loaded path is the *project* file wearing the user file's name.

When the loaded path does not exist yet — a fresh home — one more line appears, because a path on its own reads as "this file is in force":

```text
exists:  no — nothing at that path yet, so late runs on its built-in defaults; create one with: late config edit
```

It is printed only when the file is missing, and it is the same measurement `layers` reports in that row's `EXISTS` column. `late config where --json` emits the same facts as a `schema_version: 1` document (`loaded_path`, `layer`, `durability`, `edit_path`, `project_path`, `launcher_origin`, `launcher_source`, `data_shared`, `loaded_exists`, …).

### `late config path` — the path, and nothing else

```bash
vi "$(late config path)"
```

One bare line, no header, no warnings on stdout — the `go env GOROOT` convention, so command substitution works. It prints the file this run **loads**, which inside a container may be a copy; when you want the file you can *persist*, use `where`'s `edit:` line or `late config edit`.

### `late config layers` — the whole stack

```bash
late config layers
```

```text
LAYER      IN FORCE  WRITABLE  EXISTS  MODE        MTIME                 SIZE  SHA           PATH
user       yes       yes       yes     -rw-r--r--  2026-12-04T10:07+00:00  192   d99632007cb9  /home/you/.config/late/config.json
project    no        yes       yes     -rw-r--r--  2026-12-04T10:07+00:00  189   0a19a1f892cb  /home/you/repos/app/.late/podman-config.json
drift: 5 top-level keys differ between user and project
run: late config diff
unknown keys: my-custom-key (saving config.json drops them)
```

Inside a `late-podman` run a third row appears, and its `Explain` line is the sentence that tells you how the run got its config — e.g. `container  yes  …  /root/.config/late/config.json` with *"how this run got its config: the config in this container is a copy that late-podman re-stages on every run and --rm discards; a write here is lost"*, plus *"shadowed: … is not consulted while <workspace>/.late/podman-config.json exists"* when the project layer won.

`WRITABLE` is a statement about the filesystem; read it together with the `durability` from `where`, because "cannot write" and "writing is pointless" are different problems with different fixes. `drift:` counts the keys the two files disagree on and names the command that lists them (the count *is* that command's row count). `SHA` is a content-hash prefix, so "these two files are byte-identical" is a glance rather than a `diff`.

### `late config show` — effective value and source layer

```bash
late config show compaction-mode compaction-threshold openai_model
```

```text
KEY                   VALUE        SOURCE
compaction-mode       shadow       user /home/you/.config/late/config.json
compaction-threshold  0.35         default (key absent)
openai_model          qwen3-coder  user /home/you/.config/late/config.json
```

`SOURCE` distinguishes "the file says this" from "no file said anything, this is the built-in default" — the difference that turns a 20-minute debug into one line. Values under credential-shaped key names are masked in both the table and `--json`. An unknown key name is an error rather than an empty row, because a typo'd `--key compaction-threshhold` selecting nothing would read as "nothing to show".

### `late config diff` — the two files side by side

```bash
late config diff                      # defaults: --from user --to project
late config diff --from project --to user --key permission-mode
```

```text
changes: user -> project (/home/you/repos/app/.late/podman-config.json)
  compaction-mode       enabled                                            ->  shadow                 # change
  compaction-threshold  0.2                                                ->  -                      # remove
  my-custom-key         -                                                  ->  …                      # set
  openai_model          -                                                  ->  qwen3-coder            # set
  permission-mode       i-promise-i-have-backups-and-will-not-file-issues  ->  ask-for-user-approval  # change
5 change(s)
```

Each row reads *current value of the destination → value it would receive* (`-` means absent), because the destination is the file a `sync` would write. Comparison is decode-and-re-encode, so re-indented or re-ordered nested objects are not reported as changes. `--key K` restricts the rows (repeatable) and `--only-unset` restricts them to keys the destination lacks — never overwrite. `--json` gives the same rows as data.

### `late config sync` — copy settings between layers

```bash
late config sync --from user --to project          # DRY RUN — the default writes nothing
late config sync --from user --to project --apply
```

`sync` prints the exact table `late config diff --from <same> --to <same>` prints, and then — only with `--apply` — makes it true. Beyond the preview it adds what only a writer knows:

```text
destination: /home/you/repos/app/.late/podman-config.json (durable)
warning: saving drops keys late does not know: my-custom-key
git: NOT ignored — add it to .git/info/exclude: echo '.late/podman-config.json' >> .git/info/exclude
re-run with --apply to write
```

- **`--apply` is the opt-in**; a dry run is the normal invocation. `--json` carries `applied: true|false` and the `backup` path once written.
- **The backup comes first.** A `--apply` that cannot create `<destination>.bak` aborts before writing a byte; a fresh file yields "no existing file to back up" rather than an empty backup.
- **The git verdict is printed, never fixed.** Writing to your repository's `.git/info/exclude` is your decision; when git could not be asked at all, the conservative answer is "NOT ignored".
- **`--to` accepts `user | project` only.** `--to effective` is refused with an explanation: it names where you are standing, not a file.

### Adding a model without an editor — `list-models`, `add-model`, `remove-model`

`sync` moves settings that already exist somewhere; these three verbs create and delete the one thing it cannot invent — a `models[]` entry. They share its contract: **dry run unless `--apply`**, exit `0` for a dry run or a completed write and `1` for anything you have to act on, injected output so the same bytes are testable, and a `--json` document carrying exactly what the terminal was shown.

```bash
late config list-models [--url U] [--key|--key-env NAME] [--model-id ID] [--filter SUBSTR]
                        [--sort id|created] [--all] [--timeout D] [--json]
late config add-model   --url U [--model M | --discover [--pick N]] [--id ID]
                        [--key|--key-stdin|--key-env NAME] [--model-id ID] [--filter SUBSTR]
                        [--context-size-tokens N] [--jev-autocompact-percent P] [--timeout D]
                        [--default] [--for ROLE[,ROLE]] [--replace] [--layer L] [--apply] [--json]
late config remove-model REFERENCE [--cascade] [--layer L] [--apply] [--json]
```

- **`list-models` reads; it never writes, not even when it succeeds.** No file is created — it reads the in-force config by hand, the same reason as [the footgun below](#late-config-never-creates-a-config-file), so it answers on a machine with no `config.json` at all. Human output is a numbered `id  owned_by  ctx` table capped at 200 rows (`…and N more (use --all)`), where `ctx` is the window the endpoint advertises (llama.cpp's `meta.n_ctx`) or `-`; the closing line names the endpoint, how many of how many rows are shown, and **where the credential came from** (`--url`-style provenance, not the key — a key appears on neither stream). `--json` gives `{schema_version, url, count, truncated, key_source, models:[{id, owned_by, created, context_size_tokens}]}`, and `context_size_tokens: 0` means *not advertised*, never "a zero-token model". An unreachable endpoint or a refused key is exit `1` carrying the typed error (`API error (401): …` says the key, a dial error says the URL). The write flags — `--apply`, `--model`, `--layer`, `--key-stdin`, … — are **refused by name** rather than ignored: a user who typed `list-models --apply` meant to change something.
- **The endpoint and its key resolve in one order, and every step is reported.** `--url`/`--key*` flags win; then `--model-id ID`, which borrows the URL **and** the key from an existing entry (borrow both or neither, so one provider's credential never travels to another's host); then the in-force config and its environment. Exactly one of `--key`, `--key-stdin` and `--key-env NAME` may supply a credential, and `--key-stdin` on empty stdin is an error rather than an empty key — "no credential" and "I meant to pipe one" must stay distinguishable. Each request is bounded by `--timeout` (default `10s`) via a context, never by a client timeout the streaming path needs unbounded.
- **Prefer `--key-stdin` or `--key-env NAME` to `--key`.** `--key` is visible in `ps` and in your shell history, and `add-model` says so on every run: `warning: --key is visible in \`ps\` and in your shell history; prefer --key-stdin or --key-env NAME`. Say the consequence too: a `models[]` entry stores its `key`, so **when the credential came from the environment, the write puts it on disk** (`warning: the credential came from $OPENAI_API_KEY, so this write puts it in … (it is on disk now, not only in the environment)`). An entry created with no key says that as well — `late` will send no `Authorization` header.
- **`add-model`'s order of operations *is* the safety story:** validate → refuse a destination that cannot persist the write (before touching any file) → read the destination → refuse a typo'd key inside a `models[]` entry with the loader's own located message → ask the endpoint → preview → *(dry run: print, `re-run with --apply to write`, exit `0`)* → back up to `<destination>.bak` → write → the `what did NOT change:` footer. The nested-key refusal exists because this verb is otherwise the one tool that would happily rewrite a file the program itself refuses to read ([Strict parsing](config-reference.md#strict-parsing)).
- **The endpoint is best effort; the entry is not.** An unreachable endpoint with an explicit `--model` warns (`could not be checked … the entry is written as given`) and writes, because "add this model" is a statement about `config.json`, not about the network. `--discover` is the opposite case: it needs the list, so a failure is exit `1` with nothing written. With `--discover` and no `--model` on a terminal you are shown the numbered list and asked once; `--pick N` answers it non-interactively (1-based). A `--model` that a *successful* list does not contain warns by name and still writes — gateways paginate.
- **A free name gets no `id`; a collision is refused, not guessed.** An entry is referenced by its `id`, else its model name, so the common case stays as clean as a hand-written config. When the name you are adding already answers for a **different URL**, `agent_models` would silently pick whichever entry came first, so the verb refuses and names the incumbent; `--replace` consents, and the new entry is stored under a distinct id (`name-2`). A re-run that changes nothing prints `no change: … already has this entry` and takes **no backup** — rewriting the file would replace the `.bak` that made the re-run safe. `--default` routes the `orchestrator` role; `--for ROLE[,ROLE]` names roles explicitly (an unknown role warns, because `agent_models` is an open map).

```bash
late config add-model --url https://api.example.com/v1 --model qwen3-coder:latest \
                      --key-env OPENAI_API_KEY --default           # DRY RUN — nothing is written
```

```text
action: add
model:  qwen3-coder:latest
url:    https://api.example.com/v1 (--url)
key:    sk-a… ($OPENAI_API_KEY)
entry:  {"url":"https://api.example.com/v1","key":"sk-a…","model":"qwen3-coder:latest"}
route:  orchestrator -> qwen3-coder:latest
destination: /home/you/.config/late/config.json (user, durable)
warning: the credential came from $OPENAI_API_KEY, so this write puts it in /home/you/.config/late/config.json (it is on disk now, not only in the environment)
re-run with --apply to write
```

- **The layer rules are inherited whole.** With no `--layer` the destination is the environment's own verdict — the user file on a durable host, the workspace file inside a `late-podman` run — and `--layer user | project` overrides it; `--layer effective` is refused with `sync`'s wording because it names where you are standing, not a file. Remember what the project layer *is*: `<workspace>/.late/podman-config.json` is staged as the container's **entire** `config.json`, so a project write is not an addition to the user file — it replaces it for this workspace's runs. For that layer both writers print the credential count (`this file will contain 1 model key(s)`) and the git verdict, and on a **terminal** writing a non-empty key there waits for a typed `y`; a script has nobody to answer a prompt, so it gets those two lines and proceeds, which is why the destination is always named.
- **Saving drops keys `late` does not declare, and these verbs say so before they write.** The probe runs ahead of every `--apply` and prints `warning: saving drops keys late does not know: …` (or the `unknown-key check was unavailable` line, never an empty list); `--json` carries the same list as `dropped_unknown_keys`. See [Unknown top-level keys are dropped when anything saves](#unknown-top-level-keys-are-dropped-when-anything-saves) — for the default user path this probe is often the only notice you get.
- **`remove-model` refuses an entry that is still routed to.** Deleting something `agent_models` points at leaves a reference resolving to nothing, and the agent falls back to the global endpoint quietly; so the refusal names the roles (`the roles still route to it (coder, researcher -> m1)`) and `--cascade` drops those routes with the entry. Dry run first, `--apply` backs up and writes.

The `/model` picker creates entries under the same policy (`internal/config.UpsertModel`), so a model added from either surface lands in `models[]` the same way.

### `late config edit` — open the file you can actually persist

```bash
late config edit
```

Opens `Environment.EditThis()`: the loaded file on a durable host, and the **workspace project file** whenever the loaded file cannot keep what it is given — because editing the throwaway copy is the exact mistake this verb exists to prevent. The editor is `$VISUAL`, then `$EDITOR`, then `vi`, and the value is split into a program and its flags the way a shell splits a command line — so `EDITOR="code -w"` runs `code` with `-w` (the flag that makes a VS Code-family editor *wait*), while a quoted `EDITOR="'/Applications/My Editor.app/Contents/MacOS/code' -w"` stays one program. Command substitution is not run, and a `*` is not expanded. On exit the file is re-parsed and late's own resolvers run over it:

```text
compaction-mode  shadow
openai_model     qwen3-coder
ok: /home/you/.config/late/config.json parses, 0 warning(s)
```

That re-validation is why the verb exists: before it, a typo was discovered at the *next* start, by which time `LoadConfig` had already fallen back to defaults (`Degraded`) and you had forgotten what you changed. Quitting without saving leaves the machine exactly as it was found — the command may create a missing **parent directory** (`0700`) so a first config is saveable, but it never writes a `config.json` itself.

### `late config` with no verb — the interactive menu

```bash
late config
```

With a terminal on stdin *and* stdout this opens a menu over the same code paths: **Overview** (which file is loaded, which layer is in force, where to edit), **Keys** (every key's effective value and source layer, secrets masked), **Diff**, **Sync**, and **Compaction** (assess the shadow log, confirm, write the recommended plan — see [jev-compaction.md](jev-compaction.md#part-1-quick-start)).

- Keys: `up`/`down` choose, `enter` opens, `esc` back to the menu, `q` quits (menu only), `r` re-runs a step, `?` toggles the key help.
- **The two keys that write are explicit and named on screen:** `a` applies the sync preview (it is the only place `--apply` is ever added) and `y` applies the compaction plan. Nothing writes on entry, on a timeout, or by default.
- Every refusal is printed verbatim — the menu does not paraphrase a "this destination cannot persist a write" refusal.
- **Without a terminal nothing changes for a caller:** `late config` prints the `where` report and the verb list and exits `0`. A script asking "which file is in force?" must never be answered with "this needs a terminal".

### `/config` in the TUI

Inside a session, `/config` renders the same facts — loaded path, in-force layer, durability in plain words, workspace, project layer state, and *the file to edit* — from the single environment the process measured at startup. It is display only:

```text
/config never writes config.json — it saves nothing, syncs nothing, and opens no editor
```

Anything it could not know without reading a file on the render path is shown as `not probed`, and points at the verb that does read it (`late config show [key]`).

### `/compaction` in the TUI — the write route that also applies

`/compaction` joins `late config edit`, `late config sync --apply`, and `late -compaction-setup-apply` as a route that rewrites `config.json`, and it is the only one of the four that edits the **running** process as well as the file (the keys, the rows, and what each row is worth are in [jev-compaction.md](jev-compaction.md#editing-compaction-settings-in-a-running-session-compaction)). The other three write a file for the next start; `/compaction` applies first and then, on `y` only, writes. `a` applies and writes nothing.

It shares their write contract rather than restating it, because all four go through the same helpers:

- **Whole-document rewrite.** `SaveConfigTo` marshals the `Config` struct and replaces the file; it does not edit it in place.
- **Atomic, and `0600`.** A temp file is created with mode `0600`, written, `fsync`'ed, and renamed over the destination — the bytes are never half-there.
- **A `config.json.bak` is taken first.** The backup is made before any byte of the rewrite lands, and a backup that cannot be made **aborts the save**: a write that could not protect the previous file does not get to replace it. A fresh install has no previous file, so it prints no backup line rather than an empty backup. This covers the four routes listed above — the [TUI settings save](#what-each-state-means-for-a-tui-settings-save) takes no backup at all.
- **Durability is asked of the destination.** A `read-only` mount and a `container-copy` are both refused with `notDurableRefusal`'s own sentence — the one `sync` prints — because a write that succeeds and is discarded on exit is the failure no later run can warn you about.
- **A Degraded config is refused.** If `late` could not use the file on disk and is holding its own defaults, saving would clobber a hand-edited `config.json` with defaults, so it refuses and says to fix or remove the offending file.
- **Unknown top-level keys are dropped, and that is said out loud.** A whole-document rewrite drops every key `late` does not declare (see the footgun below); the save measures them *before* the rename — the rename is what deletes the evidence — and prints `warning: saving drops keys late does not know: …`, or the `unknown-key check was unavailable` line when the probe could not run, never an empty list.
- **After a successful write** the scope footer and, for the project layer, the `git: NOT ignored …` verdict appear, in the same words `sync` uses.

The route writes the layer its **`write to`** row names — `user` (the loaded `config.json`) or `project` (`<workspace>/.late/podman-config.json`) — **and refuses, with the reason, when that layer cannot persist**. Inside a `late-podman` run the row opens on `project` whenever the workspace can hold one, because `EditThis()` says the loaded path is a copy; moving it back to `user` is allowed and answers with the refusal above, not with a green write that `--rm` deletes. Nothing is touched on a refusal: no file, no parent directory, no backup — and, since the apply half has already run, the refusal itself says the values are live for this session only.

Unlike every `late config` verb, this one *is* reached through normal startup, so it can create a `config.json` on a machine that had none (see [the second footgun](#late-config-never-creates-a-config-file)).

---

## Two footguns

### Unknown top-level keys are dropped when anything saves

`config.json` is rewritten from the `Config` struct, not edited in place (`SaveConfig`/`SaveConfigTo`). Any top-level key the struct does not declare therefore **vanishes from your file the next time any caller saves** — a `/model` switch, `/infobar` toggle, `late config sync --apply`, `late -compaction-setup-apply`, or `/compaction`'s `y`. This is the same trap as pasting the calibrator's `"keep_threshold"` / `"thresholds"` straight into `config.json` instead of renaming them to `"compaction-threshold"` / `"compaction-thresholds"` (Step 5, rule 1 in [jev-compaction.md](jev-compaction.md#step-5-calibrate-empirical-thresholds)).

See them *before* that happens:

```bash
late config layers          # unknown keys: my-custom-key (saving config.json drops them)
late config layers --json   # "unknown_keys": ["my-custom-key"] — [] when there are none
```

and every writer warns too: `sync` prints `warning: saving drops keys late does not know: …` in the dry run (so `--apply` is never your first notice), `-compaction-assess` prints the same fact as an advisory, and `/compaction` measures the doomed keys and prints the same line as an advisory **before** its rename — because the rename is what deletes the evidence, and a probe run afterwards could only ever answer "nothing was dropped". The fix is to rename the key to a declared one ([config-reference.md](config-reference.md) lists every accepted key) or keep it out of `config.json`. When the probe cannot run — a file that will not parse, or no destination file read at all — the tools say *"unknown keys: unavailable"* rather than reporting an empty list, because a config that cannot be read is exactly the file most likely to be holding a doomed key.

### `late config` never creates a config file

Deliberately. The obvious implementation — "just call `LoadConfig` and report what it loaded" — **creates a default `config.json` when the file is missing**. An inspector that "only wanted to know" would then materialise the very file it is reporting on, and `late config path` could not work on a machine that has no config yet. So none of the verbs load the config: they read files by hand and use the nil-safe resolvers, and the only filesystem writes `late config` ever performs are a real `sync --apply`, `add-model --apply` / `remove-model --apply`, or compaction-plan write, after their refusal checks. Of those, the model writers are the ones that may create the file: `add-model --apply` on a machine with no config writes a fresh `config.json` (creating its `0700` parent directory first, which `SaveConfigTo`'s writer assumes exists), and it does so only past the durability gate — an inspector never does.

The consequence worth knowing: an ordinary `late` session, and any flag that starts the normal startup path, **does** create that default file, because the config is loaded early in startup — see the container gotchas in [jev-compaction.md](jev-compaction.md#operational-diagnostics-and-common-gotchas). Use `late config` when you want the answer without the side effect. `/compaction` is on that ordinary path, and it is a writer rather than an inspector: on a machine with no `config.json`, its `y` creates the file, holding the resolved values the screen was showing ([jev-compaction.md](jev-compaction.md#editing-compaction-settings-in-a-running-session-compaction)). The verbs above stay the only route that answers "which file?" and leaves nothing behind.
