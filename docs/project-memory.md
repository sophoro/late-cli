# Project Memory (`.late/`)

Project memory is the layer that lets a project remember things across runs. It is a directory of plain files inside the repository, an append-only log of one-line learnings, a curated notes file, and a lexical index that decides which of those bytes are worth spending prompt tokens on. It runs with zero model calls and zero network calls, and it degrades to "unranked, and saying so" rather than pretending to be relevant.

This guide covers what the files are and how they are written, the record model and its read-time supersession, the two retrieval tiers and the budgets that bound them, why ranking is offline and once per session, the exact wording the surfaces use when ranking is not available, and where every constant lives.

> **Companion references:** [../README.md](../README.md) (Surviving a Dead Run — the overview this document expands), [jev-compaction.md](jev-compaction.md) (the separate compaction/retrieval subsystem, which shares the BM25 ranking idiom but not a line of storage), and [architecture.md](architecture.md) (the orchestrator/subagent split that decides where memory is injected and at what budget).

## Contents

- [Part 1: What Memory Is](#part-1-what-memory-is)
  - [What It Is](#what-it-is)
  - [The Record Model](#the-record-model)
  - [Two Retrieval Tiers](#two-retrieval-tiers)
- [Part 2: Why It Is Built This Way](#part-2-why-it-is-built-this-way)
  - [Why Once Per Session, Not Per Turn](#why-once-per-session-not-per-turn)
  - [Ranking Is Offline](#ranking-is-offline)
  - [Honest Degradation](#honest-degradation)
- [Part 3: Mechanics, Surfaces, and Limits](#part-3-mechanics-surfaces-and-limits)
  - [The Index Is Derived and Disposable](#the-index-is-derived-and-disposable)
  - [Paths Are Repo-Relative](#paths-are-repo-relative)
  - [Surfaces](#surfaces)
  - [Budget Table](#budget-table)
  - [Git and Podman](#git-and-podman)
  - [What Is Deliberately Not Here](#what-is-deliberately-not-here)
  - [Package and File Map](#package-and-file-map)

---

## Part 1: What Memory Is

### What It Is

Project memory is four files under the git root:

```text
<git-root>/.late/NOTES.md             curated notes, injected verbatim, rewritten whole
<git-root>/.late/learnings.jsonl      append-only log of one-line learnings
<git-root>/.late/state.json           which session wrote last, and the journal sequence it reached
<git-root>/.late/memory-index.json    derived lexical index (disposable, see Part 3)
```

The directory is created `0700` and every file in it is written `0600`. The write that creates or replaces a file is atomic in the full sense: write a temp file, `chmod` it, `Sync` it, `Close` it, `Rename` it into place, then `fsync` the containing directory. A crash mid-write therefore leaves either the previous bytes or the new bytes, never a half-written notes file.

The **root** is `git rev-parse --show-toplevel`, falling back to the cleaned current working directory when you are not inside a repository. That is why a bare `git init` in a scratch directory is enough to keep that project's notes from landing somewhere else, and why a run started in a subdirectory shares its repository's memory rather than getting a directory of its own.

Two of the four files have very different write disciplines, and the difference is load-bearing:

- **`learnings.jsonl` is append-only.** Every record is ONE whole JSON line issued as a single `Write` on an `O_APPEND` file descriptor, followed by a sync. The file is never rewritten, never compacted, and never edited in place. This is what makes concurrent writers safe without a lock (Part 3).
- **`NOTES.md` is rewritten whole.** `note` replaces the entire file. There is no merge, no diff, no partial update.

The feature is on unless you turn it off: `LATE_PROJECT_MEMORY` disables it only when it equals `off`, `false`, `0`, `no`, `none`, or `disabled`, and the `-project-memory` flag defaults to true.

### The Record Model

A learning is one record:

```go
type Learning struct {
    TS     string    // RFC3339Nano timestamp, written at append time
    Source string    // which agent wrote it: "main", "coder-subagent-21", …
    Text   string    // the fact itself
    Key    string    // optional slug (≤ 64 bytes) — the supersession handle
    Kind   string    // constraint | gotcha | decision | verification | other
    Paths  []string  // repo-relative facets, max 8, each ≤ 200 bytes
    Tags   []string  // max 16, each ≤ 40 runes
}
```

The optional facets exist so retrieval has something to match against beyond the prose, and each is bounded on the way in:

| Facet | Bound | Behaviour on violation |
| --- | --- | --- |
| `text` | capped at 1000 bytes, and always ONE physical line | Truncated; a newline never reaches disk, because one record must be one `Write` |
| `key` | ≤ 64 bytes, slugified | Normalised, not refused |
| `kind` | `constraint` \| `gotcha` \| `decision` \| `verification` \| `other` | An unknown kind is DROPPED to empty, never a failed write |
| `paths` | max 8, each ≤ 200 bytes | Absolute paths and any path containing `..` are REJECTED on write |
| `tags` | max 16, each ≤ 40 runes | Counted in runes, not bytes, so a non-ASCII tag is not silently shortened |

The `paths` rejection is a privacy boundary, not a tidiness rule. Memory is shareable memory — it is committed and read by every clone of the repository — so storing `/home/you/work/repos/app/internal/tui/state.go` would leak one person's home layout into a file everyone else inherits. The stored form is therefore repo-relative, and the query side does the relativising instead (Part 3).

#### Supersession: read-time, never a rewrite

`key` is how a fact gets updated without the log ever being edited. Two appends under the same `key` both stay on disk forever; the reader shows the newest one and suppresses the older.

Write these two:

```json
{"ts":"2026-12-11T08:01:53.722Z","source":"coder-subagent-21","text":"The derived index caches the slice you hand it, so pass the widest window on the call that fills the cache.","key":"index-cache-window","kind":"gotcha","paths":["internal/projectmem/index.go"],"tags":["index"]}
{"ts":"2026-12-11T09:39:25.419Z","source":"coder-subagent-28","text":"The derived index caches the slice you hand it — pass maxScanEntries, and note the cached answer is as shallow as the shallowest read that missed.","key":"index-cache-window","kind":"gotcha","paths":["internal/projectmem/index.go"],"tags":["index","caching"]}
```

A reader sees ONE line — the `09:39:25` record — and the `08:01:53` record is reported as superseded, not deleted. The log on disk keeps both, byte for byte, in the order they were written. Nothing was rewritten, nothing was compacted, and the audit trail is intact: you can still read the older wording, see who wrote it and when, and see that a later run disagreed with it. Supersede is a property of the read, and a `key`-less record is never shadowed at all, because it made no claim to be *the* answer to anything.

#### Dedup: best-effort, explicitly not a constraint

Re-recording identical text is skipped, but this is a courtesy, not a uniqueness constraint. Identity is a sha256 of the normalised text (trimmed, whitespace-collapsed, lowercased) compared against the **recent window** only — the newest `MaxLearnings` entries inside the trailing `256 KiB`. The same sentence recorded once the window has moved on is a fresh record, and that is fine: the window bounds what the check costs, not what is true.

On a hit, nothing is written and the surface says so rather than inventing a second sentence about it:

- tool: `Already recorded at [<ts>] — nothing was written`
- CLI: `already recorded (<ts>) — nothing written`, exit `0`

So "it did not write" is always a reported outcome, never a silent one — and an exit code of `0` on the CLI means the fact is in the log, not that this call put it there.

### Two Retrieval Tiers

#### Ambient: ranked once, at session start

At session start a `FocusSet` is derived and memory is ranked **ONCE**:

| Agent | Focus set contents |
| --- | --- |
| Orchestrator | The plan-file path plus the prompt text |
| Child | The child's own goal plus its `ctx_files`, falling back to the session focus when empty |

The result is injected as a `## Learnings relevant to this task` block under its **own sub-budget**, `min(RelevanceBudget = 2048, budget/4)`:

| Render | Block budget | Relevance sub-budget |
| --- | --- | --- |
| Orchestrator | `NotesBudget = 8192` | `2048` |
| Child | `NotesBudget / 2 = 4096` | `1024` |

The relevance section has a sub-budget rather than first claim on the block because **it can never evict the curated notes**. The notes are the part a human wrote; a relevance ranking that outranks them is not entitled to delete them. When the ranking has nothing good to say, the section is simply omitted and the notes keep the whole block.

#### Pull: asked for, mid-session

- Tool: `project_memory action:"search"`
- CLI: `late project search`

The ambient tier is a guess made once with the little evidence available at startup. The pull tier is a question asked by an agent that now knows what it is actually looking for, and it is the one that gets the full search window.

---

## Part 2: Why It Is Built This Way

### Why Once Per Session, Not Per Turn

The ambient block lives inside the **cached system prompt**. Re-ranking it per turn would mean rewriting those bytes on every keystroke, which invalidates the prompt cache and charges a full re-prefill to buy a slightly fresher ordering — the exact trade the rest of Late exists to refuse.

So the render path carries **no clock** and is deterministic: same files, same focus, byte-identical block. This is not a convention upheld by care; a test pins it, so a future edit that reaches for `time.Now()` on the render path fails CI rather than quietly costing every session its cache.

The consequence to know: memory learned mid-session does not appear in the ambient block of that session. It appears in the next session's block, and it is available right now through the pull tier.

### Ranking Is Offline

Ranking is BM25 over the derived index, with `indexK1 = 1.2` and the standard inverse-document-frequency term:

```text
idf = log(1 + (N - df + 0.5) / (df + 0.5))
```

`df` is counted once per index build, never inside the scoring loop.

Two token streams feed the index, and the second is the reason a note about a symbol is findable by half its name:

1. Lowercase word tokens.
2. **Identifier sub-parts** — `AutocompactDisarmed` is also indexed as `autocompact` and `disarmed` (camel-case and separator splits, minimum 3 runes). A query for `disarmed` therefore matches a note that only ever spelled `AutocompactDisarmed`.

On top of the lexical score:

| Boost | Value | Applies to |
| --- | --- | --- |
| Facet field boost | `3.0` | `key`, `paths`, `tags` — path overlap capped at 3 |
| Kind boost | `0.5` | `constraint` and `verification` ONLY |
| Recency step | `0.0016` | capped at `0.4` |

The kind boost is deliberately restricted. A `constraint` or a `verification` is something an agent should be told even when it matches weakly; a `gotcha` or a `note` is not, and boosting every kind equally would just be recency with extra steps.

The recency bonus is small and capped so that **one old-but-exact hit is not buried** under a pile of recent-but-vague ones. Recency is a tie-breaker with a ceiling, not a ranking.

Total order is `score` descending, then `ordinal` descending. The ordinal tie-break is not cosmetic: timestamps are **never string-compared**, because RFC3339Nano trims trailing zeros, so a textual comparison of two timestamps is not a chronological one. The ordinal — the record's position in the index — is the only trustworthy "which came later".

Because all of this is lexical, **memory search works with no backend**: no model, no API key, no network. A machine that cannot reach a scorer can still answer `late project search`.

### Honest Degradation

When ranking is not available, the surfaces say so, in these exact words, rather than presenting an unranked list in a ranked-looking shape:

```text
NOT ranked by relevance — recency fallback. Do not read this order as relevance.
no candidate cleared the score floor (%g; best %g): newest first, not ranked by relevance
nothing cleared the score floor (%g; best %g): recent tail only, not relevance
no focus set: recent tail, not ranked by relevance
searched the most recent %d of the log (%s)
the index was truncated at %d entries
%d superseded
%d duplicate facts dropped
```

And when the files could not be read at all, every surface prefixes the failure rather than reporting an empty result as a fact about the memory:

```text
project memory could not be read
```

The important number here is the **score floor, `1.0`**. The two soft bonuses together — kind `0.5` plus recency `0.4` — max out at `0.9`, below the floor. So a result reported as `Ranked` always has real lexical evidence behind it: it cannot be there merely because it was recent and happened to be a `constraint`. A recently-written `constraint` that matches nothing scores `0.9`, misses the floor, and the surface says "nothing cleared the score floor" instead of handing it over as an answer.

The ambient tier takes the same position quietly: when nothing clears the floor, the `## Learnings relevant to this task` section is **omitted entirely**. An absent section is honest and costs no tokens; a confidently-worded irrelevant one is neither.

---

## Part 3: Mechanics, Surfaces, and Limits

### The Index Is Derived and Disposable

`.late/memory-index.json` is a cache of facts derivable from `learnings.jsonl`. It is not a source of truth, and losing it loses nothing.

Its **fingerprint** is a sha256 over:

- file size
- mtime as UTC UnixNano
- the first ≤ 8 KiB of the log
- the last ≤ 8 KiB of the log

Any of the following means **rebuild, never error**: the file is absent, truncated, carries the wrong `indexVersion`, has a fingerprint mismatch, or reports `Total != len(Entries)`. Index saves are best-effort and skipped entirely when the fingerprint already matches.

**There is no file lock anywhere in this repository** — no `flock`, no lock file; the only mutex in the index path is a process-wide build mutex. Concurrent writers are safe without one, for two reasons:

1. Each record is ONE `Write` under `O_APPEND`, so appends cannot interleave into a broken line.
2. Racing index rebuilds derive **identical content** from the same log, so two processes rebuilding at once converge instead of corrupting each other.

Deleting `memory-index.json` is safe. It costs one rebuild and **changes no answer** — that is the test of whether something is really derived.

### Paths Are Repo-Relative

Two sides, two rules, and the split is what keeps both usable:

- **Stored** facets reject absolute paths and any `..` (`NormalizePaths`, the sole owner of the stored form).
- **Query-time** paths are relativised against the project root by `RelativizePath`, so pasting what is actually on your screen works:

```bash
late project search --path /workspace/internal/tui/state.go "render budget"
```

A path **outside** the root is refused with wording that names the root — the answer tells you where the boundary is rather than blaming the caller for crossing it. Focus paths outside the project are simply ignored: a plan file elsewhere is not evidence about this repository, and there is no user-facing failure to report about a path the agent never chose.

Note the asymmetry, which is deliberate: for `append`, a path outside the root is **dropped** (exactly as `NormalizePaths` would), because a facet is decoration on a fact being written. For `search`, it is **refused**, because silently dropping a filter would widen the answer while claiming to narrow it.

### Surfaces

#### Tool: `project_memory`

| Action | Default? | What it does | Params |
| --- | --- | --- | --- |
| `read` | **yes** | Curated notes plus recent learnings | `limit` (default `30`, max `200`) |
| `append` | | ONE dated one-line learning; a repeat of the same `key` supersedes at read time | `text`, `key`, `kind`, `paths`, `tags` |
| `note` | | **REPLACES** `NOTES.md` wholesale; **main-agent only** | `text` |
| `status` | | Read-only: where the memory lives, what exists, how large | — |
| `search` | | Ranked retrieval (the pull tier) | `query`, `path`, `key`, `kind`, `limit` (default `8`, max `50`) |

Subagents **inherit** this tool and may `read`, `append`, and `search`. Only `note` is restricted to the main agent, because replacing a shared file that every other worker is reading is not a worker's call. Reply size is capped at `64 KiB`.

#### CLI: `late project`

| Verb | What it does |
| --- | --- |
| `late project status` | Root, files, sizes, counts |
| `late project notes` | Print `NOTES.md` |
| `late project note` | Replace `NOTES.md` |
| `late project learn [flags] "<text>"` | Append ONE learning — **flags must come BEFORE the text** |
| `late project learnings [--limit N]` | Newest first |
| `late project search [flags] "<text>"` | Ranked retrieval — **flags work anywhere, `--` supported** |
| `late project help` | Usage |

Flag placement is asymmetric on purpose. `learn` uses a native `flag.FlagSet`, which stops at the first non-flag argument — so everything after the first word is the fact, dashes included. `search` cannot afford that: `late project search podman --json` must work, so its flags are pre-split from the query words, which is also why `--` is honoured there.

**Exit codes:**

| Code | Meaning |
| --- | --- |
| `0` | Success — **including** "no memory yet" and "already recorded" |
| `1` | Memory unreadable, refused, or blank text |
| `2` | Bad arguments, unknown `kind`, or a query with no filter |

`--json` emits exactly ONE document on stdout, with the root and the human `Note` on stderr — so `jq` never has to strip prose. And `late project` dispatches **before** config loading: it needs no backend, no key, and no session, and must not create a default `config.json` on a machine that has none.

#### Where memory is injected

| Surface | When | Budget |
| --- | --- | --- |
| Orchestrator **system prompt** | Once per session | `NotesBudget = 8192`, relevance sub-budget `2048` |
| Each child's **first user message** | Per child spawn | `NotesBudget / 2 = 4096`, relevance sub-budget `1024` |

### Budget Table

| Constant | Value | What it bounds |
| --- | --- | --- |
| `NotesBudget` | `8192` | Read guard AND orchestrator render budget |
| `MaxLearnings` | `30` | Entries read from the tail; the dedup comparison window |
| tail window | `256 KiB` | Trailing bytes of the log read for ambient memory |
| `LearningBudget` | `1000` | Bytes of one learning's text |
| `RelevanceBudget` | `2048`, applied as `min(2048, budget/4)` | The relevance section's own sub-budget |
| child render | `NotesBudget / 2 = 4096` | A subagent's whole memory block |
| `DefaultBudget` | `6144` | Fallback only — unreachable in production |
| search window | `4 MiB` / `20 000` entries | The pull tier's scan, far wider than ambient's |
| `KeyBudget` | `64` | Bytes of a `key` |
| `PathBudget` | `200` | Bytes of one stored `path` |
| `MaxPaths` | `8` | Stored path facets per record |
| `MaxTags` | `16` | Tags per record |
| tag length | `40` runes | Length of one tag |
| fingerprint window | `8 KiB` | Head and tail each hashed into the index fingerprint |
| index cache cap | `64 MiB` | Largest index held in memory |
| focus caps | `64` terms / `32` paths | Size of a `FocusSet` |
| score floor | `1.0` | Below this, a result is not reported as relevant |
| read reply cap | `64 KiB` | Largest `project_memory` tool reply |

### Git and Podman

Both of these are true, and stating only one would be misleading:

- **In Late's own repository, `.late/` is gitignored** (`.gitignore:26`), so dogfooding the CLI does not dirty its `git status`.
- **The general rule elsewhere is that project memory is shareable.** In an ordinary repository the directory shows up as untracked and lands in your next commit — which is intended, and which is why the path facets refuse absolute paths.

If you commit, commit selectively: **`learnings.jsonl` is append-only and therefore merge-hostile** (two branches appending lines collide on the same tail), while **`NOTES.md` is rewritten whole and merges far better**. So the sensible share is:

```bash
git add -f .late/NOTES.md
```

Under `late-podman`, `./.late/podman` is the **only** path excluded from sync. Memory and its index are therefore copied into the container and copied back out — which is what makes an overnight container run able to leave learnings behind.

Two consequences:

- Memory must **not** live under `~/.local/share/late`. That is one named volume shared by *every* workspace, and it is never copied back. Memory there would mix every project's facts into one file and then vanish.
- The in-container config directory is **read-only** — a fact about the container, not about project memory, and the reason other features that need to persist write the workspace layer instead.

### What Is Deliberately Not Here

| Absent | Why |
| --- | --- |
| Embeddings / vectors | They would make recall require a network call, and offline memory search is the point |
| SQLite | The release matrix has no cgo toolchain |
| Cross-project / global memory | A fact about one repository in another repository's prompt is noise at best |
| Rewriting or compacting the log | Append-only is what buys lock-free writers and an intact audit trail |
| Per-turn re-ranking | It would invalidate the prompt cache on every keystroke |

Each of these would make memory better at one thing and worse at being present. The ordering here is the one the design made.

### Package and File Map

| File | Responsibility |
| --- | --- |
| `internal/projectmem/projectmem.go` | Storage: root resolution, `0700`/`0600`, atomic write, append-only log, `Learning`, facet normalisation, dedup. |
| `internal/projectmem/index.go` | Derived lexical index: fingerprint, rebuild-not-error, BM25 build, no file lock. |
| `internal/projectmem/retrieve.go` | `FocusSet`, ranking (boosts, floor, total order), and both retrieval tiers. |
| `internal/projectmem/inject.go` | Budgeted render of the injected block; clock-free and deterministic. |
| `internal/tool/project_memory.go` | The agent surface: five actions, `note` gating, reply cap. |
| `cmd/late/project.go` | The human surface: verbs, flag placement, exit codes, `--json` contract. |
