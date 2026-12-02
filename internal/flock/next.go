package flock

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tone-labs/ghx/internal/config"
)

// The values of Row.Next: the one thing a PR needs next.
const (
	NextInQueue       = "in-queue"       // GitHub has it: in the merge queue, or auto-merge is on and nothing else is open
	NextDraft         = "draft"          // still a draft
	NextFixCI         = "fix-ci"         // a check failed
	NextNeedsRebase   = "needs-rebase"   // conflicts with its base
	NextWaitCI        = "wait-ci"        // checks pending, none failed; none reported yet on a fresh head commit; or all clear but GitHub blocks the merge or has not computed whether it can merge
	NextAnswerThreads = "answer-threads" // unresolved blocking review threads
	NextNeedsReview   = "needs-review"   // not approved, or a review check has not passed
	NextHeld          = "held"           // carries a hold label
	NextWaitStack     = "wait-stack"     // a PR below it in its stack has not merged
	NextQueueable     = "queueable"      // ready to merge or enqueue
)

// NextValues lists every Next value in precedence order: when several apply to
// a PR, the earliest wins. Three values sit in two places. needs-rebase also
// comes before everything for a merge-queue entry GitHub reports unmergeable.
// in-queue is first for a PR that is in the merge queue; a PR with only
// auto-merge enabled is in-queue just before queueable, once nothing earlier
// applies. wait-ci is also the answer in queueable's place when GitHub reports
// the merge blocked or has not computed the merge state.
var NextValues = []string{
	NextInQueue, NextDraft, NextFixCI, NextNeedsRebase, NextWaitCI,
	NextAnswerThreads, NextNeedsReview, NextHeld, NextWaitStack, NextQueueable,
}

// queueUnmergeable is the merge-queue entry state for an entry that cannot merge.
const queueUnmergeable = "UNMERGEABLE"

// mergeBlocked is the merge state of a PR that a branch rule keeps from
// merging. When nothing ghx can see is in the way, the usual cause is a
// required check that has not reported, which is absent from the PR's checks.
const mergeBlocked = "BLOCKED"

// mergeStateUnknown reports whether GitHub has not said whether the PR can
// merge: the state it reports while it computes mergeability, or none at all.
func mergeStateUnknown(state string) bool { return state == "UNKNOWN" || state == "" }

// QueueUnmergeable reports whether the row is in the merge queue as an entry
// GitHub says cannot merge.
func (r Row) QueueUnmergeable() bool {
	return r.MergeQueue != nil && r.MergeQueue.State == queueUnmergeable
}

// ValidNext reports whether s is one of the Next values.
func ValidNext(s string) bool { return slices.Contains(NextValues, s) }

// Next computes a row's next step and a one-line reason from the row, the repo
// config and the time now. It reads no clock of its own.
func Next(r Row, cfg config.Repo, now time.Time) (next, reason string) {
	next, reason = decide(r, cfg, now)
	// A failed optional check never decides Next, but it should not go unseen.
	if optional := r.Checks.Fail - r.Checks.Blocking(); optional > 0 && next != NextFixCI {
		reason += "; " + plural(optional, "optional check") + " failing"
	}
	return next, reason
}

func decide(r Row, cfg config.Repo, now time.Time) (next, reason string) {
	switch {
	case r.QueueUnmergeable():
		return NextNeedsRebase, "in the merge queue but unmergeable"
	case r.MergeQueue != nil:
		return NextInQueue, fmt.Sprintf("in the merge queue at position %d (%s)", r.MergeQueue.Position, strings.ToLower(r.MergeQueue.State))
	case r.Draft:
		return NextDraft, "marked draft"
	case r.Checks.Blocking() > 0:
		if r.Checks.Required > 0 {
			return NextFixCI, "required checks failing: " + names(r.Checks.FailingRequired)
		}
		return NextFixCI, "failing: " + names(r.Checks.Failing)
	case r.Conflict:
		return NextNeedsRebase, "conflicts with " + r.BaseRef
	case r.Checks.Awaited() > 0:
		if r.Checks.Required > 0 {
			return NextWaitCI, "required checks pending: " + names(r.Checks.PendingRequired)
		}
		return NextWaitCI, plural(r.Checks.Pending, "check") + " pending"
	case awaitingFirstCheck(r, cfg.FirstCheckGrace(), now):
		return NextWaitCI, "no checks reported yet"
	case r.Threads.Blocking > 0:
		return NextAnswerThreads, plural(r.Threads.Blocking, "blocking thread") + " unresolved"
	case r.ReviewDecision == "CHANGES_REQUESTED":
		return NextNeedsReview, "changes requested"
	case r.ReviewDecision == "REVIEW_REQUIRED":
		if len(r.RequestedReviewers) > 0 {
			return NextNeedsReview, "review required from " + names(r.RequestedReviewers)
		}
		return NextNeedsReview, "review required"
	case len(r.Checks.ReviewWaiting) > 0:
		return NextNeedsReview, "review check not passed: " + names(r.Checks.ReviewWaiting)
	}
	for _, l := range r.Labels {
		if slices.ContainsFunc(cfg.HoldLabels, func(h string) bool { return strings.EqualFold(h, l) }) {
			return NextHeld, "hold label: " + l
		}
	}
	if r.Stack != nil && len(r.Stack.UnmergedBelow) > 0 {
		return NextWaitStack, fmt.Sprintf("waiting on #%d below it in the stack", r.Stack.UnmergedBelow[0])
	}
	if r.AutoMerge {
		return NextInQueue, "auto-merge enabled; GitHub merges it when its requirements are met" + mergeStateNote(r)
	}
	if r.MergeState == mergeBlocked {
		return NextWaitCI, "GitHub reports the merge blocked; a required check may not have reported yet"
	}
	if mergeStateUnknown(r.MergeState) {
		return NextWaitCI, "GitHub has not computed mergeability yet; try again"
	}
	return NextQueueable, queueableReason(r) + mergeStateNote(r)
}

// awaitingFirstCheck reports whether the row has no checks and a head commit
// too young to tell "CI has not registered yet" from "this PR runs no CI": one
// committed less than grace ago. A head commit whose time is missing or
// unreadable counts as young. A grace of zero turns the wait off.
func awaitingFirstCheck(r Row, grace time.Duration, now time.Time) bool {
	if grace <= 0 || r.Checks.Total > 0 {
		return false
	}
	committed, err := time.Parse(time.RFC3339, r.HeadCommittedAt)
	return err != nil || now.Sub(committed) < grace
}

// NextLabel is Next as the text views show it: alone, or with ghx's own answer
// beside it when the annotate command overrode it, as in
// "held (computed: queueable)".
func (r Row) NextLabel() string {
	if r.NextComputed == "" {
		return r.Next
	}
	return fmt.Sprintf("%s (computed: %s)", r.Next, r.NextComputed)
}

// RaisedToQueueable reports whether the annotate command set Next to queueable
// on a row ghx computed as something else. The command may restrict a merge,
// never grant one, so such a row must not be merged.
func (r Row) RaisedToQueueable() bool {
	return r.Next == NextQueueable && r.NextComputed != "" && r.NextComputed != NextQueueable
}

func queueableReason(r Row) string {
	review := "approved"
	if r.ReviewDecision == "" {
		review = "no review required"
	}
	checks := "checks green"
	switch {
	case r.Checks.Total == 0:
		checks = "no checks"
	case r.Checks.Required > 0:
		checks = "required checks green"
	}
	return review + ", " + checks
}

// mergeStateNote flags the merge-button states that do not change the Next it
// is appended to, so a queueable PR that is behind its base, or an auto-merge
// PR that GitHub still holds back, says why.
func mergeStateNote(r Row) string {
	switch r.MergeState {
	case "BEHIND":
		return " (branch is behind " + r.BaseRef + ")"
	case mergeBlocked:
		return " (GitHub reports the merge blocked)"
	}
	if mergeStateUnknown(r.MergeState) {
		return " (GitHub has not computed the merge state yet)"
	}
	return ""
}

func names(s []string) string {
	const show = 3
	if len(s) <= show {
		return strings.Join(s, ", ")
	}
	return fmt.Sprintf("%s, +%d more", strings.Join(s[:show], ", "), len(s)-show)
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}
