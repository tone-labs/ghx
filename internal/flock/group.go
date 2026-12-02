package flock

// The groups the table view sorts rows into, by what the reader should do.
const (
	GroupReady    = "ready"     // merge it
	GroupInQueue  = "in-queue"  // GitHub is merging it
	GroupNeedsYou = "needs-you" // nothing moves until its author acts
	GroupWaiting  = "waiting"   // waiting on CI, a reviewer or a lower stack entry
	GroupDraft    = "draft"     // not offered for merge yet
)

// Groups lists every group, most actionable first.
var Groups = []string{GroupReady, GroupInQueue, GroupNeedsYou, GroupWaiting, GroupDraft}

// Group returns the group a row belongs to. It follows the row's Next, with
// one refinement: a needs-review row is the author's to act on when the review
// asked for changes, and a reviewer's otherwise.
func Group(r Row) string {
	switch r.Next {
	case NextQueueable:
		return GroupReady
	case NextInQueue:
		return GroupInQueue
	case NextFixCI, NextNeedsRebase, NextAnswerThreads, NextHeld:
		return GroupNeedsYou
	case NextNeedsReview:
		if r.ReviewDecision == "CHANGES_REQUESTED" {
			return GroupNeedsYou
		}
		return GroupWaiting
	case NextDraft:
		return GroupDraft
	default: // wait-ci, wait-stack
		return GroupWaiting
	}
}

// WaitsOn is the PR a stacked row sits directly on top of: the nearest PR
// below it in its stack that has not merged. Zero when there is none.
func (r Row) WaitsOn() int {
	if r.Stack == nil || len(r.Stack.UnmergedBelow) == 0 {
		return 0
	}
	return r.Stack.UnmergedBelow[0]
}
