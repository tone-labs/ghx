package model

import "sort"

// OpenPR is one open pull request as the flock views need it: the review-state
// snapshot the per-PR commands already use (threads carry only their starter
// comment here), plus the merge-path facts a multi-PR view adds.
type OpenPR struct {
	PR
	Labels             []string
	HeadSHA            string
	HeadCommittedAt    string // the head commit's committer date, RFC 3339
	BaseRef            string
	RequestedReviewers []string // user/bot logins, and teams as "org/slug"
	UpdatedAt          string
	AutoMerge          *AutoMerge  // nil when auto-merge is not enabled
	MergeQueue         *QueueEntry // nil when the PR is not in a merge queue
	Stack              *StackEntry // nil when the PR is not part of a stack
	Checks             []CheckRun  // every check on the head commit, deduplicated
}

// AutoMerge is GitHub's pending auto-merge request on a PR.
type AutoMerge struct {
	Method    string // MERGE | SQUASH | REBASE
	EnabledAt string
}

// QueueEntry is a PR's entry in its base branch's merge queue.
type QueueEntry struct {
	Position int
	State    string // QUEUED | AWAITING_CHECKS | MERGEABLE | UNMERGEABLE | LOCKED
}

// StackEntry is a PR's membership in a GitHub pull-request stack.
type StackEntry struct {
	Number   int // the stack's number within the repository
	Position int // 1 is closest to the base branch
	Size     int
	// UnmergedBelow is the PRs below this one in the stack that have not
	// merged, nearest first.
	UnmergedBelow []int
}

// CheckRun is a status check plus whether branch protection requires it for
// the PR it was fetched for.
type CheckRun struct {
	Check
	Required bool
}

// Rollup aggregates individual checks into the bucket counts and failing-check
// detail every checks view shares. Failing is the fail and cancel buckets,
// sorted by name.
func Rollup(checks []Check) *Checks {
	out := &Checks{Counts: map[string]int{}, Total: len(checks)}
	for _, c := range checks {
		out.Counts[c.Bucket]++
		if c.Bucket == "fail" || c.Bucket == "cancel" {
			out.Failing = append(out.Failing, c)
		}
	}
	sort.Slice(out.Failing, func(i, j int) bool {
		return out.Failing[i].Name < out.Failing[j].Name
	})
	return out
}
