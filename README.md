# ghx

[![ci](https://github.com/tone-labs/ghx/actions/workflows/ci.yml/badge.svg)](https://github.com/tone-labs/ghx/actions/workflows/ci.yml)
[![release](https://img.shields.io/github/v/release/tone-labs/ghx)](https://github.com/tone-labs/ghx/releases/latest)
[![Go Report Card](https://goreportcard.com/badge/github.com/tone-labs/ghx)](https://goreportcard.com/report/github.com/tone-labs/ghx)
[![license](https://img.shields.io/github/license/tone-labs/ghx)](LICENSE)

`gh` extras — the pull-request review views the GitHub CLI leaves out.

`gh pr checks` is great for CI state at a glance, but `gh` has no first-class
way to see **inline review threads with their resolution state**, the **review
decision gate**, and **PR-level conversation** together. You end up digging
through `gh api` JSON. `ghx` fills that gap with a readable terminal view and a
stable `--json` contract for tooling.

> **Why ghx?** The terminal-native "never open the PR page again" pitch (who
> it's for, and the bet behind it) lives in [the vision](docs/vision.md).

_Status: pre-1.0 and actively developed. The `--json` structure and exit codes
are a deliberate stable contract; the human-readable views may still evolve._

## What it looks like

`ghx comments` — inline threads with resolution state, reviews, and the review
decision in one view, threads numbered so you drill in by index:

![ghx comments, colored terminal view: a red CHANGES REQUESTED header with unresolved/review counts, a REVIEWS list with green/red approval glyphs, numbered inline threads grouped by file with cyan file:line, a resolved+outdated badge, and a collapsed conversation count](docs/img/ghx-comments.svg)

`ghx gate` — one merge-readiness verdict with blockers called out (exits `8` when
blocked, so it gates a merge or a CI step):

```text
#42  Add xpath support
https://github.com/o/r/pull/42
✗ BLOCKED  ·  2 blockers
merge state: blocked

  ✗ review   changes requested
  ○ threads  2 threads unresolved
  ✗ checks   1 check failing

  ○ = advisory: related to the merge, but not blocking it
```

`ghx checks` — the CI rollup as colored bucket counts (failures first) with
workflow links:

```text
checks  PR #42  ·  6 checks

  ✗ 1 fail
  ○ 2 pending
  ✓ 3 pass

FAILING
  ✗ lint  CI
    https://x/runs/1
```

> The `comments` shot above is real terminal color; `gate` and `checks` are
> shown as plain text here. Color is on in a terminal (green pass / red fail /
> yellow pending) and off when piped; `--color auto|always|never` overrides.

## Install

```sh
brew install tone-labs/tap/ghx                # Homebrew (macOS / Linux)
# or
go install github.com/tone-labs/ghx@latest    # needs the Go toolchain; lands in $GOBIN / $HOME/go/bin
# or
go build -o ghx . && mv ghx ~/.local/bin/
```

Prefer a binary? Prebuilt archives for macOS and Linux (amd64/arm64), with
checksums, are attached to every
[release](https://github.com/tone-labs/ghx/releases/latest).

The [Homebrew tap](https://github.com/tone-labs/homebrew-tap) builds from source
(no macOS notarization prompt) and pulls in `gh` automatically; `brew install
--HEAD tone-labs/tap/ghx` tracks `main`. The `go` paths need the Go toolchain.

Requires the [`gh`](https://cli.github.com) CLI installed and authenticated
(`gh auth status`); `ghx` inherits gh's auth, host, and config via
[`go-gh`](https://github.com/cli/go-gh). It is **not** a `gh` extension: it's a
standalone binary that reuses gh's auth, so there's nothing to `gh extension
install`.

## Commands

```
ghx comments  [PR] [flags]   inline threads (+ resolution state), reviews + decision, conversation
ghx checks    [PR] [flags]   CI status-check rollup: bucket counts + failing detail
ghx gate      [PR] [flags]   mergeability verdict: decision + threads + checks (exit 8 if blocked)
ghx resolve   [PR] [flags]   mark a review thread resolved (by listing number)
ghx unresolve [PR] [flags]   reopen a resolved review thread
ghx flock  [PR...] [flags]   every open PR at once (or the PRs named), each with its next step
ghx flock watch [PR...] [flags]   one line per PR transition (poll; --until-change to block)
ghx queue     [PR] [flags]   send a PR to merge, only if its next step is queueable
ghx version                  print the version
```

With no `PR` argument, `ghx` operates on the open PR for the current branch
(resolved via `gh`). Pass `-R, --repo owner/repo` to target another repository.
Commands accept short aliases (`ghx c`, `ghx ck`, `ghx g`, `ghx f`, `ghx q`), and `-h`/`--help`
works on every command (`ghx comments -h` lists flags and examples).

### `ghx comments`

```
ghx comments                 # current branch's PR, unresolved threads
ghx comments 1667 --all      # include resolved threads
ghx comments --bots          # only bot-authored items (Copilot, linters, …)
ghx comments --humans        # only human-authored items
ghx comments --author alice  # only a specific login (overrides --bots/--humans)
ghx comments --thread 2      # drill into thread #2 from the listing, full text
ghx comments --conversation  # expand the PR-level conversation
ghx comments --full          # expand everything: full bodies + conversation
ghx comments --lines 4       # cap each body at 4 wrapped lines (0 = unlimited)
ghx comments --width 100     # wrap at 100 cols (0 / default = full terminal width)
ghx comments --color never   # disable color (--color always forces it when piped)
ghx comments --json          # machine-readable (full bodies)
```

The default view leads with the **decision** and unresolved count, lists
**reviews** (✓/✗ glyphs), then **numbered inline threads** grouped by file
(basename and line in front, directory elided behind). Bodies wrap to the full
terminal width (measured at run time, like `gh pr checks`; `--width N` to
override) and are capped at 2 lines (`--lines N`). Threads are numbered so you
drill in by index (`--thread N`) rather than copying a node id. Only
**unresolved** threads show by default (`--all` adds resolved, badged) while
**outdated** threads show until you `--hide-outdated`. The asymmetry is
deliberate: resolved means *done*, outdated means *the code moved but the note
may still matter*. The **conversation** collapses to a one-line count
(`--conversation` to expand). That's where bot noise lives. Color is on for a
terminal and off when piped; `--color auto|always|never` overrides that, and
`NO_COLOR` is honored.

### `ghx checks`

```
ghx checks                # current branch's PR
ghx checks 1667 --json
ghx checks --exit-code    # exit 8 if any check is failing (for CI/scripts)
```

Reuses `gh`'s own status-check rollup (no reimplementation), reshaped into
**colored bucket counts** (failures first: green pass / red fail / yellow
pending) and failing-check detail with workflow links. Color follows the same
rules as `comments` (`--color auto|always|never`, `NO_COLOR` honored).

### `ghx gate`

```
ghx gate                  # is the current branch's PR ready to merge?
ghx gate 1667 --json      # structured verdict
ghx gate && gh pr merge   # gate before merging
```

Anchors on GitHub's own merge-button state (`mergeStateStatus`), which already
accounts for **branch protection**, **required reviews**, and **required** checks,
then explains it with the finer signals (review decision, unresolved threads,
CI checks) as a `MERGEABLE` / `BLOCKED` verdict with blockers listed. Because the
anchor is the merge button itself, the verdict agrees with it: a red *non-required*
check (GitHub's `UNSTABLE`) doesn't block, a merge conflict or out-of-date branch
does. When GitHub hasn't computed a state yet it falls back to a best-effort union
of the finer signals. Exits `8` when blocked (no flag needed, since the verdict
is the command's purpose), so it gates a merge or a CI step.

### `ghx resolve` / `ghx unresolve`

```
ghx resolve                  # list unresolved threads, numbered
ghx resolve --thread 2       # resolve thread #2
ghx unresolve                # list resolved threads, numbered
ghx unresolve --thread 1     # reopen thread #1
```

Toggle a review thread's resolution state by its **listing number** (the same
`N` that `ghx comments` shows by default), so you never copy a node id. Each verb acts on the
threads it can: `resolve` numbers the *unresolved* threads, `unresolve` the
*resolved* ones. With no `--thread`, it lists those targets (a one-line preview
each) so you can pick; with `--thread N` it toggles the Nth. These are the first
*write* verbs in ghx: explicit, single-thread, no bulk flag.

### `ghx flock` / `ghx queue`

```
ghx flock                         # my open PRs in this repo, one row each
ghx flock --author alice --json   # someone else's, as JSON rows
ghx flock watch --until-change    # block until any PR changes, then exit 0
ghx flock watch 42 57 --stats     # watch only these PRs; print each poll's cost
ghx queue 42                      # merge / enqueue #42, only if it is queueable
ghx queue 42 --dry-run            # show the gh command instead
```

The many-PRs view. Each row (in `--json`, all of it) carries the checks summary, review decision,
unresolved threads, auto-merge and merge-queue state, and one **`next`** step
with a reason. When several apply, the first of these wins: `in-queue` (in the
merge queue; `needs-rebase` if the queue cannot merge it), `draft`, `fix-ci`,
`needs-rebase`, `wait-ci`, `answer-threads`, `needs-review`, `held`,
`wait-stack`, `in-queue` (auto-merge on), `queueable`. A PR with nothing in
its way that GitHub still reports as blocked is `wait-ci`, not `queueable`: a
required check has probably not reported yet. Only required checks
decide `fix-ci` and `wait-ci` when the PR has any. A PR with no checks at all
is `wait-ci` until its head commit is 5 minutes old (configurable), so a PR is
not `queueable` in the moment before its CI registers.

```text
flock  acme/widgets  ·  5 open · 1 ready · 2 need you · 1 waiting · 1 draft

READY
  #42   Add xpath support                     approved, checks green

NEEDS YOU
  #120  Rework the sprocket cache   1✗ 2○ 5✓  failing: lint
  #118  Rename widget to gadget               changes requested

WAITING
  #126  Add a gear planner          32○ 92✓   required checks pending: build, test

DRAFT
  #131  Sketch a plugin loader                marked draft
```

The table groups the PRs by what to do (`READY`, `IN QUEUE`, `NEEDS YOU`,
`WAITING`, `DRAFT`), one line per PR fitted to the terminal's width, with the
reason for its `next` on the right. `--flat` prints one listing with a `NEXT`
column instead; `--json` is the same rows either way.

On a terminal, `ghx flock` shows a single progress line on stderr while it
fetches (`fetching 10 open PRs… 6/10`) and erases it before the table. Nothing
is written to stderr when it is not a terminal or the output is `--json`;
`--no-progress` turns the line off everywhere.

`ghx flock watch` polls (`--interval`, default 1m, minimum 15s) and prints one
line per transition, as text or `--jsonl`; with `--until-change` it exits `0`
at the first change and `1` after 5 failed polls in a row. A poll sends a
short listing and fetches only the PRs it shows changed, plus each PR once per
`--max-age` (10m); a rate limit is waited out, not counted as a failure. Each
start reads every PR in full, so one long-lived watch is cheaper than
`--until-change` in a loop. `ghx queue` acts
only on an open, `queueable` PR, through `gh pr merge --auto` pinned to the
evaluated head commit, saying first whether that adds it to the merge queue or
enables auto-merge. Otherwise it exits `8` with the `next` and its reason.

What a repository's hold labels, blocking thread authors and review checks are,
and an optional `annotate` command that adds your own fields or overrides
`next`, come from a per-user config file (`~/.config/ghx/config.yaml`, or the
file `$GHX_CONFIG` names, which must then exist). The annotate command can hold
a PR back but cannot make one queueable: `ghx queue` refuses a PR the command
raised to `queueable`, and the views show both values (`queueable (computed:
held)`). The groups, the row
schema, the precedence, the config and the annotate contract are in
[docs/flock.md](docs/flock.md).

## Scripting

`--json` is a boolean toggle that emits the full normalized structure (unlike
`gh`'s `--json <fields>` form), a stable contract you pipe to `jq`:

```
ghx comments --json | jq -r '.threads[] | select(.isResolved | not) | .path'
ghx checks  --json | jq -r '.failing[] | "\(.name)\t\(.link)"'
```

Exit codes: `0` success, `1` runtime error (no PR found, `gh` failure), `2`
usage/flag error. With `--exit-code`, `ghx checks` additionally returns `8` (the
`gh pr checks` convention, distinct from `1`/`2`) when any check is failing, so
CI gates and automation can branch on status without parsing JSON. `ghx
gate` returns `8` when the PR is blocked; no flag needed, since the verdict is
the whole point of the command. `ghx queue` returns `8` when the PR is not
queueable, is not open, or was made queueable only by the annotate command.

## Design

Data flows through a normalized model (`internal/model`) that data sources fill
via a provider seam (`internal/provider`). Today a single GraphQL query owns
the read path; swapping or augmenting sources is contained to that package.
Rendering (`internal/render`) offers a human view and a JSON view; the JSON
schema is the stable contract for downstream tooling.

The `gate` subcommand unions the review decision, unresolved threads, and CI
checks into one "what's holding up this PR" verdict (`internal/gate`, a pure
evaluation over the same normalized model the other views fill). The `flock`
views (`internal/flock`) are the same idea across many PRs: a pure `next` per
row (the time is an argument) and a pure diff between two snapshots, over rows
the provider fills.
