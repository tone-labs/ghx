// Package flock is the many-PRs-at-once view: one Row per open pull request,
// the single next step each one needs, and the transitions between two
// snapshots of the same set. Everything here is pure except Annotate, which
// runs the user's configured command.
package flock

import (
	"slices"
	"strings"
	"time"

	"github.com/tone-labs/ghx/internal/config"
	"github.com/tone-labs/ghx/internal/gate"
	"github.com/tone-labs/ghx/internal/model"
)

// Row is one open PR in the flock. Its JSON form is the `ghx flock --json`
// contract and what the annotate command reads on stdin.
type Row struct {
	Repo               string   `json:"repo"`
	Number             int      `json:"number"`
	Title              string   `json:"title"`
	URL                string   `json:"url"`
	Author             string   `json:"author"`
	Draft              bool     `json:"draft"`
	Labels             []string `json:"labels"`
	HeadSHA            string   `json:"headSha"`
	HeadCommittedAt    string   `json:"headCommittedAt"` // the head commit's committer date, RFC 3339
	BaseRef            string   `json:"baseRef"`
	Mergeable          string   `json:"mergeable"`  // MERGEABLE | CONFLICTING | UNKNOWN
	MergeState         string   `json:"mergeState"` // GitHub's mergeStateStatus
	Conflict           bool     `json:"conflict"`
	Checks             Checks   `json:"checks"`
	ReviewDecision     string   `json:"reviewDecision"` // APPROVED | CHANGES_REQUESTED | REVIEW_REQUIRED | ""
	RequestedReviewers []string `json:"requestedReviewers"`
	Threads            Threads  `json:"threads"`
	AutoMerge          bool     `json:"autoMerge"`
	MergeQueue         *Queue   `json:"mergeQueue"` // null when not in a merge queue
	Stack              *Stack   `json:"stack"`      // null when not part of a stack
	Gate               string   `json:"gate"`       // `ghx gate` verdict: MERGEABLE | BLOCKED
	GateBlockers       []string `json:"gateBlockers"`
	UpdatedAt          string   `json:"updatedAt"`
	Next               string   `json:"next"`
	NextReason         string   `json:"nextReason"`
	// NextComputed is ghx's own next, present only while Next differs from it
	// because annotate overrode it.
	NextComputed string `json:"nextComputed,omitempty"`
	// Extra holds the fields the annotate command added for this PR.
	Extra map[string]any `json:"extra,omitempty"`
}

// Checks summarizes a PR's CI checks. Checks the config ignores are absent, and
// review-gate checks are counted only in ReviewWaiting.
type Checks struct {
	Pass     int `json:"pass"`
	Fail     int `json:"fail"` // failed or cancelled
	Pending  int `json:"pending"`
	Skipping int `json:"skipping"`
	Total    int `json:"total"`
	// Required is how many of the PR's checks branch protection requires,
	// counted before the config drops any. Zero means the PR reports no
	// required checks, and then every check counts toward Next.
	Required        int      `json:"required"`
	Failing         []string `json:"failing"`         // names of failed or cancelled checks
	FailingRequired []string `json:"failingRequired"` // the failing checks that are required
	PendingRequired []string `json:"pendingRequired"` // names of pending checks that are required
	ReviewWaiting   []string `json:"reviewWaiting"`   // names of configured review checks that have not passed
}

// Blocking is how many failed checks stand in the way of a merge: the required
// ones, or all of them when the PR reports no required checks.
func (c Checks) Blocking() int {
	if c.Required > 0 {
		return len(c.FailingRequired)
	}
	return c.Fail
}

// Awaited is how many pending checks a merge waits for, by the same rule.
func (c Checks) Awaited() int {
	if c.Required > 0 {
		return len(c.PendingRequired)
	}
	return c.Pending
}

// Threads counts a PR's unresolved review threads.
type Threads struct {
	Unresolved int `json:"unresolved"`
	Blocking   int `json:"blocking"` // unresolved and started by a configured blocking author
}

// Queue is a PR's merge-queue entry.
type Queue struct {
	Position int    `json:"position"`
	State    string `json:"state"` // QUEUED | AWAITING_CHECKS | MERGEABLE | UNMERGEABLE | LOCKED
}

// Stack is a PR's place in a GitHub pull-request stack.
type Stack struct {
	Number   int `json:"number"`
	Position int `json:"position"` // 1 is closest to the base branch
	Size     int `json:"size"`
	// UnmergedBelow is the PRs below this one that have not merged, nearest first.
	UnmergedBelow []int `json:"unmergedBelow"`
}

// StateOpen is the state of a pull request that is neither merged nor closed.
const StateOpen = "OPEN"

// Build turns fetched PRs into rows for repo ("owner/repo") under cfg, as of
// now. A PR whose state is anything but OPEN gets no row: a next step is
// defined only for an open PR.
func Build(repo string, prs []model.OpenPR, cfg config.Repo, now time.Time) []Row {
	rows := make([]Row, 0, len(prs))
	for _, pr := range prs {
		if pr.State != StateOpen {
			continue
		}
		rows = append(rows, BuildRow(repo, pr, cfg, now))
	}
	return rows
}

// BuildRow turns one fetched PR into its row, next step included.
func BuildRow(repo string, pr model.OpenPR, cfg config.Repo, now time.Time) Row {
	r := Row{
		Repo:               repo,
		Number:             pr.Number,
		Title:              pr.Title,
		URL:                pr.URL,
		Author:             pr.Author,
		Draft:              pr.IsDraft,
		Labels:             orEmpty(pr.Labels),
		HeadSHA:            pr.HeadSHA,
		HeadCommittedAt:    pr.HeadCommittedAt,
		BaseRef:            pr.BaseRef,
		Mergeable:          pr.Mergeable,
		MergeState:         pr.MergeStateStatus,
		Conflict:           pr.Mergeable == "CONFLICTING" || pr.MergeStateStatus == "DIRTY",
		ReviewDecision:     pr.ReviewDecision,
		RequestedReviewers: orEmpty(pr.RequestedReviewers),
		AutoMerge:          pr.AutoMerge != nil,
		UpdatedAt:          pr.UpdatedAt,
	}
	if q := pr.MergeQueue; q != nil {
		r.MergeQueue = &Queue{Position: q.Position, State: q.State}
	}
	if s := pr.Stack; s != nil {
		r.Stack = &Stack{Number: s.Number, Position: s.Position, Size: s.Size, UnmergedBelow: s.UnmergedBelow}
		if r.Stack.UnmergedBelow == nil {
			r.Stack.UnmergedBelow = []int{}
		}
	}

	for _, t := range pr.Threads {
		if t.IsResolved {
			continue
		}
		r.Threads.Unresolved++
		if blockingThread(t, cfg.BlockingThreadAuthors) {
			r.Threads.Blocking++
		}
	}

	// The gate verdict is config-independent, so it sees every check; the
	// summary below is the config's view of the same checks.
	all := make([]model.Check, 0, len(pr.Checks))
	for _, c := range pr.Checks {
		all = append(all, c.Check)
	}
	verdict := gate.Evaluate(&pr.PR, model.Rollup(all))
	r.Gate = verdict.Verdict
	r.GateBlockers = orEmpty(verdict.Blockers)

	r.Checks = summarize(pr.Checks, cfg)
	r.Next, r.NextReason = Next(r, cfg, now)
	return r
}

func summarize(checks []model.CheckRun, cfg config.Repo) Checks {
	out := Checks{Failing: []string{}, FailingRequired: []string{}, PendingRequired: []string{}, ReviewWaiting: []string{}}
	var ci []model.Check
	for _, c := range checks {
		if c.Required {
			out.Required++
		}
		switch {
		case slices.Contains(cfg.IgnoreChecks, c.Name):
		case slices.Contains(cfg.ReviewChecks, c.Name):
			if c.Bucket != "pass" && c.Bucket != "skipping" {
				out.ReviewWaiting = append(out.ReviewWaiting, c.Name)
			}
		default:
			ci = append(ci, c.Check)
			switch {
			case !c.Required:
			case c.Bucket == "pending":
				out.PendingRequired = append(out.PendingRequired, c.Name)
			case c.Bucket == "fail" || c.Bucket == "cancel":
				out.FailingRequired = append(out.FailingRequired, c.Name)
			}
		}
	}
	roll := model.Rollup(ci)
	out.Pass = roll.Counts["pass"]
	out.Fail = len(roll.Failing)
	out.Pending = roll.Counts["pending"]
	out.Skipping = roll.Counts["skipping"]
	out.Total = roll.Total
	for _, c := range roll.Failing {
		out.Failing = append(out.Failing, c.Name)
	}
	return out
}

// blockingThread reports whether an unresolved thread counts as blocking: any
// thread when no authors are configured, else one started by a listed login.
func blockingThread(t model.Thread, authors []string) bool {
	if len(authors) == 0 {
		return true
	}
	starter := t.Starter()
	if starter == nil {
		return false
	}
	return slices.ContainsFunc(authors, func(a string) bool { return strings.EqualFold(a, starter.Author) })
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
