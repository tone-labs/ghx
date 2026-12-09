# ghx flock: tending many PRs at once

`ghx comments`, `ghx checks` and `ghx gate` each look at one pull request.
`ghx flock` looks at all of your open ones and answers a single question per PR:
**what does this one need next?** It is built so that a person, or an agent
driving a batch of PRs, can loop on it without interpreting raw GitHub state.

```
ghx flock [PR...] [flags]        one row per open PR, each with its next step
ghx flock watch [PR...] [flags]  one line per transition, as it happens
ghx queue [PR] [flags]       send a PR to merge, only if it is queueable
```

## `ghx flock`

```
ghx flock                          # my open PRs in the current repo
ghx flock --author alice           # someone else's
ghx flock --author ""              # everyone's
ghx flock 42 57                    # only these PRs
ghx flock -R acme/widgets --json   # rows for a script or an agent
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `PR...` | none | PR numbers (`42` or `#42`): the set is these PRs instead of an author's open ones. A named PR that is merged or closed gets no row and is named on stderr. Giving numbers and `--author` together is a usage error |
| `--author` | `@me` | A login, `@me`, or `""` for every author. Anything else is a usage error |
| `-R, --repo` | current repo | `owner/repo` |
| `--json` | off | Print a JSON array of rows |
| `--flat` | off | One listing in the order fetched (newest first) with a `NEXT` column, instead of groups |
| `--color` | `auto` | `auto`, `always` or `never` |
| `--no-progress` | off | Do not show the fetch progress line |
| `--stats` | off | Report on stderr how many GraphQL queries the fetch sent and how many PRs it fetched |

```text
flock  acme/widgets  ·  11 open · 1 ready · 1 in queue · 3 need you · 4 waiting · 2 draft

READY
  #42   Add xpath support                                             approved, checks green

IN QUEUE
  #107  Bump the gear ratio                                           in the merge queue at position 1 (queued)

NEEDS YOU
  #120  Rework the sprocket cache                           1✗ 2○ 5✓  failing: lint
  #118  Rename widget to gadget                                       changes requested
  #115  Cut the 2.0 release                                           release freeze · held (computed: queueable)

WAITING
  #126  Add a gear planner                                  32○ 92✓   required checks pending: build, test
  #127  └ Split the gear planner out of the sprocket pack…            review required from alice
  #128    └ Teach the gear planner about reverse                      waiting on #127 below it in the stack
  #99   Wire the flux coupling                                        GitHub reports the merge blocked; a required chec…

DRAFT
  #131  Sketch a plugin loader                                        marked draft
  #9    Docs                                                          marked draft
```

The table groups the PRs by what you should do about them, most actionable
group first. A group with no PR is left out. The first line counts the open
PRs and each group.

| Group | `next` values in it | What it asks of you |
| --- | --- | --- |
| `READY` | `queueable` | Merge it: `ghx queue` |
| `IN QUEUE` | `in-queue` | Nothing; GitHub is merging it |
| `NEEDS YOU` | `fix-ci`, `needs-rebase`, `answer-threads`, `held`, and `needs-review` when the review requested changes | Nothing moves until you act |
| `WAITING` | `wait-ci`, `wait-stack`, and every other `needs-review` | Wait for CI, a reviewer, or the PR below |
| `DRAFT` | `draft` | Not offered for merge yet |

`needs-review` is the one `next` split across two groups, by who has to move.
When the review decision is `CHANGES_REQUESTED` the PR is under `NEEDS YOU`,
because the author has to act; a PR still waiting for a review is under
`WAITING`, because a reviewer does.

Each PR is one line: its number, its title, and on the right the reason for
its `next` (`nextReason`). The `next` value itself is the group, and the
reason tells the values of one group apart. Between title and reason sits a
checks summary (failed `✗`, pending `○`, passed `✓`), shown only for a PR with
failed or pending checks; when every check passed, or there are none, the
reason already says so. A `next` the annotate command overrode is named after
the reason with what ghx computed, as in
`release freeze · held (computed: queueable)`.

A row never wraps. On a terminal the table uses its width; elsewhere (a pipe,
a file, an agent's shell) it is laid out for 120 columns. The title column
keeps 50 columns before the reason takes any of them, and gets more when the
reasons are short; the reason gets the rest. In a row too narrow for that, the
reason keeps 30 columns, or half when even that does not fit. A title or
reason that does not fit ends in `…`. When the repo name and the summary do
not fit on one line, the summary takes the second.

Within a group the PRs are in the order fetched, newest first, except that a
PR stacked directly on another PR of the same group is listed under it, marked
`└`. When the PR it sits on is in another group, its reason names it
(`waiting on #127 below it in the stack`).

Color marks the group and adds nothing the text lacks: green on `READY`,
purple on `IN QUEUE`, red on the number and reason of `NEEDS YOU`, and
`WAITING` and `DRAFT` dimmed. `--color never` and `NO_COLOR` turn it off.

`--flat` prints the earlier layout: every PR in one listing, with `NEXT`,
`CHECKS`, `REVIEW` and `THREADS` columns and the reason on a second line.
There `THREADS` is the unresolved review threads, shown as
`blocking/unresolved` when the two differ.

```text
flock  acme/widgets  ·  3 PRs open

  PR    NEXT       CHECKS    REVIEW    THREADS  TITLE
  #42   queueable  8✓        approved  -        Add xpath support
        approved, checks green
  #107  fix-ci     1✗ 2○ 5✓  required  1/3      Rework the sprocket cache
        failing: lint
  #9    draft      -         -         -        Docs
        marked draft
```

`--author` takes a login (`alice`, `some-bot[bot]`, `app/some-bot`), not a
search expression: a value with a space, a colon or a quote is rejected with
exit `2`, so it cannot widen the search to another repository.

While it fetches, ghx shows one updating line on stderr, such as
`fetching 10 open PRs… 6/10`, and erases it before the table prints. The line
appears only when stderr is a terminal and the output is not `--json` (or
`--jsonl` for `watch`), so a pipe, a redirect or an agent sees nothing on
stderr. `--no-progress` turns it off on a terminal too. It carries no color.
`ghx flock watch` shows it for the first poll only.

The PRs are fetched 3 at a time, one query per PR and one more for each
further page of 100 checks or review threads. A rate-limit response from
GitHub ends the command with an error that says so (`GitHub rate limit
reached, not retrying`, with the wait GitHub asks for when it names one);
ghx does not retry it.

The PRs come from a GitHub search, which returns at most its first 1000
results. When more PRs match than that, ghx shows the newest and says so on
stderr; it does not truncate silently.

### The row

`--json` prints an array with one object per PR, newest PR first. Keys are
camelCase, as in the other commands' `--json`:

| Field | Type | Meaning |
| --- | --- | --- |
| `repo` | string | `owner/repo` |
| `number`, `title`, `url`, `author` | | The PR |
| `draft` | bool | |
| `labels` | string[] | |
| `headSha` | string | Head commit |
| `headCommittedAt` | string | The head commit's committer date, RFC 3339. `""` when GitHub did not report it |
| `baseRef` | string | Base branch name |
| `mergeable` | string | GitHub's `MERGEABLE`, `CONFLICTING` or `UNKNOWN` |
| `mergeState` | string | GitHub's merge-button state: `CLEAN`, `HAS_HOOKS`, `UNSTABLE`, `BLOCKED`, `BEHIND`, `DIRTY`, `UNKNOWN` |
| `conflict` | bool | `mergeable` is `CONFLICTING` or `mergeState` is `DIRTY` |
| `checks.pass`, `.fail`, `.pending`, `.skipping`, `.total` | int | Check counts. `fail` includes cancelled checks |
| `checks.failing` | string[] | Names of failed or cancelled checks |
| `checks.pendingRequired` | string[] | Names of pending checks that branch protection requires |
| `checks.reviewWaiting` | string[] | Names of configured review checks that have not passed |
| `reviewDecision` | string | `APPROVED`, `CHANGES_REQUESTED`, `REVIEW_REQUIRED`, or `""` when the repo requires no review |
| `requestedReviewers` | string[] | Logins, and teams as `org/team` |
| `threads.unresolved` | int | Unresolved review threads |
| `threads.blocking` | int | The unresolved threads that count as blocking (see config) |
| `autoMerge` | bool | Auto-merge is enabled |
| `mergeQueue` | object or null | `{position, state}` while the PR is in a merge queue. `state` is GitHub's `QUEUED`, `AWAITING_CHECKS`, `MERGEABLE`, `UNMERGEABLE` or `LOCKED` |
| `stack` | object or null | `{number, position, size}` when the PR is part of a GitHub stack. Position 1 is closest to the base branch |
| `gate`, `gateBlockers` | string, string[] | The `ghx gate` verdict (`MERGEABLE` or `BLOCKED`) and its blockers, for comparison. It ignores the config |
| `updatedAt` | string | RFC 3339 |
| `next`, `nextReason` | string | The next step and a one-line reason |
| `nextComputed` | string | Present only when the annotate command changed `next`: what ghx computed |
| `extra` | object | Present only when the annotate command added fields |

Checks are counted the way `gh pr checks` counts them (a re-run check counts
once, by its latest run), minus any the config ignores. Configured review checks
are left out of the counts and appear only in `checks.reviewWaiting`.

### `next`

Every row has exactly one `next`. When several apply, the first in this list
wins:

| # | `next` | When |
| --- | --- | --- |
| 1 | `needs-rebase` | It is in the merge queue, but as an entry GitHub reports `UNMERGEABLE` |
| 2 | `in-queue` | It is in the merge queue |
| 3 | `draft` | It is a draft |
| 4 | `fix-ci` | A required check failed or was cancelled |
| 5 | `needs-rebase` | It conflicts with its base |
| 6 | `wait-ci` | Required checks are pending, none failed; or no check has reported yet on a fresh head commit |
| 7 | `answer-threads` | It has unresolved blocking threads |
| 8 | `needs-review` | The review decision is `REVIEW_REQUIRED` or `CHANGES_REQUESTED`, or a configured review check has not passed |
| 9 | `held` | It carries a configured hold label |
| 10 | `wait-stack` | A PR below it in its stack has not merged |
| 11 | `in-queue` | Auto-merge is enabled and nothing above applies |
| 12 | `wait-ci` | Nothing above applies, but GitHub reports the merge `BLOCKED`, or has not computed the merge state (`UNKNOWN`) |
| 13 | `queueable` | Nothing above applies |

There are ten values; `needs-rebase`, `in-queue` and `wait-ci` each appear
twice.

**A merge GitHub blocks.** A PR can be approved with every check it shows
green and still not be mergeable: `mergeState` is `BLOCKED`. The usual cause is
a required check that has not reported yet. Such a check is not in the PR's
check list at all, so ghx cannot count it as pending. That PR is `wait-ci`, not
`queueable`, with the reason `GitHub reports the merge blocked; a required
check may not have reported yet`, and `ghx queue` refuses it. A rule ghx cannot
see (a required deployment, a restricted branch) gives the same answer. With
auto-merge on, the PR stays `in-queue` and the reason carries the note, because
GitHub is already waiting on the same thing.

**A merge state GitHub has not computed.** GitHub computes whether a PR can
merge lazily, so `mergeState` can be `UNKNOWN` (or empty) when ghx reads it.
ghx asks again while the rest of the fetch runs and for at most 1.5 seconds
after it, then stops waiting. A PR that is otherwise clear and still `UNKNOWN`
is `wait-ci`, not `queueable`, with the reason `GitHub has not computed
mergeability yet; try again`, and `ghx queue` refuses it: ghx does not call a
PR ready on a state it could not read. Running the command again usually gets
the answer. With auto-merge on, the PR stays `in-queue` and the reason ends
with `(GitHub has not computed the merge state yet)`. An unknown state is not
read as a conflict, so it never makes a PR `needs-rebase`.

**Required and optional checks.** When the PR has any check that branch
protection requires (`checks.required` is above zero), only required checks
decide `fix-ci` and `wait-ci`. A failed optional check does not change `next`;
it stays in `checks.failing` and `nextReason` ends with a note such as
`1 optional check failing`. When the PR reports no required checks at all, as in
a repository without branch protection, every check counts.

**No checks yet.** A PR with no checks at all might run no CI, or its CI
might not have registered yet. Right after a push the two look the same, and
on a repository without required checks nothing else would stop the merge. So
a PR with no checks is `wait-ci`, with the reason `no checks reported yet`,
until its head commit is older than a grace window: 5 minutes by default,
`no_checks_grace` in the config, `0s` to turn the wait off. "No checks" is
counted after the config's `ignore_checks` and `review_checks` are taken out.
A head commit whose time GitHub did not report counts as fresh. The window
runs from the commit's committer date, which is when it was committed, not
when it was pushed.

The order puts work you can do now ahead of waiting, and waiting ahead of
merging. A PR in the merge queue is `in-queue` whatever else is true, because
GitHub owns it until it merges or drops out. The one exception is an entry the
queue cannot merge, which needs you: `needs-rebase`, with the reason
`in the merge queue but unmergeable`. A PR with only auto-merge enabled
still reports `fix-ci`, `needs-rebase` and the rest, because auto-merge will not
fix those; it becomes `in-queue` once everything else is clear. `held` sits last
among the blockers so that a held PR still gets its CI fixed and its review
done, and only the merge waits. `wait-stack` names the nearest unmerged PR
below (`waiting on #41 below it in the stack`); the bottom PR of a stack is
never `wait-stack`.

One thing `next` does not look at is a branch that is behind its base. It does
not change `next`; a `queueable` or auto-merge row says so in `nextReason` and
carries the raw `mergeState`.

`next` is a pure function of the row, the config and the time it is evaluated
at, so the same row at the same time always gives the same answer. The time
matters only to the no-checks grace window.

A PR that is merged or closed has no `next` and gets no row, even if GitHub's
search still lists it as open for a moment.

## `ghx flock watch`

```
ghx flock watch                         # follow my PRs in this repo
ghx flock watch --interval 30s --jsonl  # one JSON object per transition
ghx flock watch --until-change          # exit 0 after the first change
ghx flock watch 42 57 --stats           # only these PRs, with each poll's cost on stderr
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--interval` | `1m0s` | Time between polls. Below `15s` is a usage error |
| `--jsonl` | off | One JSON object per line instead of text |
| `--until-change` | off | Exit 0 after the first poll that finds any transition; exit 1 after 5 failed polls in a row |
| `PR...`, `--author`, `-R`, `--no-progress` | as `ghx flock` | The PR set to watch; the progress line shows for the first poll only |
| `--stats` | off | One line on stderr per poll: the GraphQL queries it sent and the PRs it fetched |
| `--max-age` | `10m0s` | Fetch a PR in full once its last full fetch is this old, even when the listing shows no change. `0` never does. Negative is a usage error |

The first poll is the baseline and prints nothing. Each later poll prints one
line per transition:

```text
15:04:05  #42  next wait-ci → queueable  (approved, checks green)  Add xpath support
15:04:05  #42  checks pass  Add xpath support
15:09:05  #107  review review_required → approved  Rework the sprocket cache
15:14:05  #42  merged  Add xpath support
```

| `event` | Meaning | `from` / `to` |
| --- | --- | --- |
| `opened` | A PR joined the set | `to`: its `next` |
| `next` | Its `next` changed | old and new `next` |
| `checks` | The checks it was waiting on finished (the required ones, when it has any) | `to`: `pass` or `fail` |
| `review` | Its review decision changed | old and new `reviewDecision` |
| `unmergeable` | Its merge-queue entry became one GitHub cannot merge | |
| `dequeued` | It left the merge queue without merging | |
| `merged` | It merged | `from`: its last `next` |
| `closed` | It closed without merging | `from`: its last `next` |

With `--jsonl` each line is:

```json
{"time":"2026-01-03T15:04:05Z","repo":"acme/widgets","number":42,"title":"Add xpath support","url":"https://github.com/acme/widgets/pull/42","event":"next","from":"wait-ci","to":"queueable","next":"queueable","nextReason":"approved, checks green"}
```

`from`, `to`, `next` and `nextReason` are omitted when empty; `next` is the
PR's step after the transition, absent once it has merged or closed. One poll
can print several lines for one PR (checks finishing usually also changes
`next`).

A harness can block on the next thing worth looking at:

```sh
while ghx flock watch --until-change --jsonl > events.jsonl; do
  # react to events.jsonl, then loop
done
```

Every start of a watch reads every PR in full, so this loop pays that read
again after each change. One long-lived `ghx flock watch --jsonl`, read line
by line, pays it once and is the cheap form.

PRs named by number that are already merged or closed get their `merged` or
`closed` line when the watch starts, with no `from`. When none of the named
PRs is open there is nothing to wait for: with `--until-change` the watch
exits `0` on those lines, and without it exits `1` saying so. When some are
still open the watch goes on with those.

A poll that fails (a network blip) is reported on stderr and retried at the
next interval. With `--until-change`, 5 failed polls in a row end the watch
with exit `1` and the last error, so a harness blocked on it is not left
waiting on a watch that can no longer see a change; a successful poll resets
the count. Without `--until-change` the watch keeps retrying. Ctrl-C (SIGINT)
and SIGTERM both exit 0.

A poll GitHub refuses with a rate limit is not a failed poll and never ends the
watch, the first poll included. The watch prints one line on stderr
(`ghx: GitHub rate limit reached; waiting 1m0s before polling again`), waits,
and polls again. The wait is the `Retry-After` GitHub sends; without one it
starts at the interval or one minute, whichever is longer, and doubles with
each refusal in a row, up to 10 minutes.

**What a poll costs.** Each poll sends one listing query per 50 PRs. The
listing carries, for every PR, the fields a row is built from or a summary that
moves when they do: state, draft, head commit, base, `updatedAt`, review
decision, merge state, merge-queue entry, auto-merge, labels, requested
reviewers, stack, how many review threads are unresolved, and how many checks
are in each state. A PR whose listing is the same as at the last poll is not
asked about again. A PR that is new or changed is fetched in full with one
more query, plus one for each further page of 100 checks or threads; its
checks are skipped when neither their counts nor the head moved. A change of
merge state alone costs nothing, since the listing carries it.

So a poll in which nothing moved sends the listing alone, one query per 50
PRs, and a PR whose CI is running costs its own fetch at each poll in which a
check changed state. `--stats` prints the numbers:

```text
ghx: baseline: 41 GraphQL queries, 20 PRs fetched
ghx: poll 1: 1 GraphQL query, 0 PRs fetched
ghx: poll 2: 3 GraphQL queries, 1 PR fetched
```

**What the listing cannot show, and `--max-age`.** Three changes leave a PR's
listing exactly as it was:

- two checks swap states between two polls, such as a required check going
  from failed to passed while an optional one goes from passed to failed, so
  the counts per state are the same;
- branch protection starts or stops requiring a check, which changes no check;
- one review thread is resolved while another is reopened, or a thread past
  the first 100 of a PR is resolved or reopened.

The row is then stale: it can say `fix-ci` when a fresh read says `queueable`.
To bound that, a PR whose last full fetch (checks included) is `--max-age` old
is fetched in full at the next poll whatever its listing says. The worst case
is therefore a transition printed `--max-age` plus one interval late, 11
minutes at the defaults; `--max-age 0` turns the bound off and such a change
is then seen only when something else about the PR changes.

The bound has a price. The first read spreads the PRs' ages evenly over
`--max-age`, so they come due a few at a time rather than all at once: at
steady state a poll fetches the flock's size times the interval divided by
`--max-age`, which is a tenth of the PRs at the defaults. For 20 quiet PRs
with 115 checks each that is 2 PRs and 4 queries a poll on top of the listing:
5 queries a poll. A longer `--max-age` costs less and can be later.

## `ghx queue`

```
ghx queue 42                  # queue #42 if it is queueable
ghx queue                     # the current branch's PR
ghx queue 42 --dry-run        # print the gh command instead of running it
ghx queue 42 --method squash
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--method` | see below | `squash`, `merge` or `rebase` |
| `--dry-run` | off | Print what would run and exit 0 |
| `-R, --repo` | current repo | `owner/repo` |

`ghx queue` computes the PR's row exactly as `ghx flock` does (config and
annotate command included) and acts only when `next` is `queueable`. Otherwise
it prints the `next` and its reason and exits `8`:

```text
#107 not queued: next is fix-ci (failing: lint)
```

It checks, in this order, and refuses with exit `8` at the first that fails:

1. **The PR is open.** A merged or closed PR is refused before anything else:
   `#107 not queued: it is merged, not open`.
2. **`next` is `queueable`.** When the annotate command changed `next`, the
   message carries both values:
   `#107 not queued: next is held (computed: queueable) (release freeze)`.
3. **The annotate command did not put it there.** The command may restrict a
   merge, never allow one. If it set `next` to `queueable` on a PR that ghx
   computed as anything else, the PR is refused:
   `#107 not queued: the annotate command set next to queueable, but ghx computed held; the command may restrict a merge, not allow one`.
4. **It is not part of a stack** (see below).

When it acts, it first says which of two things is about to happen, then runs
`gh`:

```text
#42 is queueable (approved, required checks green)
#42: adding to the merge queue for main
```

or, on a base branch with no merge queue:

```text
#42 is queueable (approved, checks green)
#42: enabling auto-merge; this merges now if requirements are met
```

`--dry-run` prints the same two lines, then `dry run; would run: gh ...`. The
command is

```
gh pr merge <PR> --auto --match-head-commit <headSha> -R <owner/repo> [--squash|--merge|--rebase]
```

`--auto` lets `gh` pick the right path: on a branch with a merge queue the PR
joins the queue; elsewhere auto-merge is enabled, and GitHub merges at once if
the requirements are already met. `--match-head-commit` makes the merge
fail if someone pushed after the row was evaluated.

The merge method is `--method`, else nothing when the base branch has a merge
queue (the queue sets its own), else the config's `merge_method`, else the
repository's default method for you.

**Stacks.** A PR that is part of a GitHub stack of more than one PR is refused
with exit `8`, naming the stack: merge it with your stack tool. ghx reports
stack membership in the row (`stack`) and waits on lower entries (`wait-stack`),
but does not merge stacks.

```text
#42 not queued: it is entry 1 of 3 in stack 7; merge the stack with your stack tool
```

## Configuration

Everything above works with no configuration. A config file says what one
repository's labels, threads and checks mean. It lives with you, not in the
target repository:

1. `$GHX_CONFIG`, when set
2. `$XDG_CONFIG_HOME/ghx/config.yaml`, when `XDG_CONFIG_HOME` is set
3. `~/.config/ghx/config.yaml`

No file at a default location (2 or 3) means no configuration. When
`$GHX_CONFIG` is set, the file it names must exist: a missing one is an error
that names the path, because running without the hold labels you meant to load
would be a silent wrong answer.

```yaml
repos:
  acme/widgets:
    # Labels that mean "do not merge yet" (next: held).
    hold_labels: [do-not-merge, needs-design]

    # Only unresolved threads started by these logins count as blocking.
    # Leave it out and every unresolved thread blocks.
    blocking_thread_authors: [alice, "some-bot[bot]"]

    # Checks that stand for "waiting on a review", not CI. While one has not
    # passed, next is needs-review rather than wait-ci or fix-ci.
    review_checks: [review-gate]

    # Checks to leave out entirely, required or not.
    ignore_checks: [preview-deploy]

    # How long a PR with no checks at all waits after its head commit before
    # it can be queueable (next: wait-ci until then). Default 5m; 0s turns
    # the wait off.
    no_checks_grace: 5m

    # Default for `ghx queue`: squash, merge or rebase.
    merge_method: squash

    # A command that adds to the rows (see below).
    annotate:
      command: [widgets-annotate, --fast]
      timeout: 10s
```

Every key is optional. Repo keys, labels and thread authors match
case-insensitively; check names match exactly. An unknown key is an error, so a
typo does not silently do nothing. Two repo keys that differ only by case
(`acme/widgets` and `Acme/Widgets`) are an error too, since both would match the
same repository. A repo with no entry gets the defaults: no hold labels, every
unresolved thread blocking, no review checks, nothing ignored, a 5 minute
no-checks grace.

## The annotate command

`annotate` lets you fold in what GitHub does not know: a ticket's status, a
release freeze, a team's own merge rule.

**Input.** ghx runs `command` directly (an argument list, no shell) once per
fetch, with the rows as a JSON array on stdin: the same array `ghx flock --json`
prints, before annotation. The environment adds `GHX_REPO=owner/repo`.

**Output.** The command prints a JSON array of objects on stdout. Each object
names a PR by `number` and may carry:

- `next`: replaces the row's `next`. It must be one of the ten values above.
- `nextReason`: replaces the row's `nextReason`.
- anything else: copied into the row's `extra` object.

A PR the command leaves out is unchanged. When the command changes `next`, the
row keeps ghx's own answer in `nextComputed`, and the table shows both
(`held (computed: queueable)`) after the reason.

**The command may restrict, not allow.** Moving a PR away from `queueable`
(to `held`, say) stops `ghx queue`. Moving a PR to `queueable` does not make
it mergeable: the row says `queueable (computed: held)`, and `ghx queue`
refuses it with exit `8`, naming both values. ghx merges only a PR that its
own computation, from GitHub's state and the config, calls `queueable`.

```sh
#!/bin/sh
# Hold every PR whose title starts with "WIP", and note the title length.
jq '[.[] | {number, title_length: (.title | length)}
     + (if (.title | startswith("WIP")) then {next: "held", nextReason: "title says WIP"} else {} end)]'
```

**Failure.** The command has `timeout` to finish (default `10s`). ghx fails,
printing nothing but the error, if the command cannot start, exits non-zero
(the last line of its stderr is included), runs past the timeout, prints
something that is not a JSON array of objects, names a PR it was not given, or
sets `next` to an unknown value. `ghx flock watch` reports the failed poll and
tries again at the next interval.

The timeout holds even when the command starts other processes. ghx kills the
command at the timeout and returns; it does not wait for a child that still
holds the command's output open, and it does not kill that child. A command
that exits zero and leaves such a child behind has its output used as printed.
