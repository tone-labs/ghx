// Package flock is the many-PRs-at-once view: one Row per open pull request,
// the single next step each one needs, and the transitions between two
// snapshots of the same set. Everything here is pure except Annotate, which
// runs the user's configured command.
package flock

import (
	"slices"
	"strings"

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
	HeadSHA            string   `json:"head_sha"`
	BaseRef            string   `json:"base_ref"`
	Mergeable          string   `json:"mergeable"`   // MERGEABLE | CONFLICTING | UNKNOWN
	MergeState         string   `json:"merge_state"` // GitHub's mergeStateStatus
	Conflict           bool     `json:"conflict"`
	Checks             Checks   `json:"checks"`
	ReviewDecision     string   `json:"review_decision"` // APPROVED | CHANGES_REQUESTED | REVIEW_REQUIRED | ""
	RequestedReviewers []string `json:"requested_reviewers"`
	Threads            Threads  `json:"threads"`
	AutoMerge          bool     `json:"auto_merge"`
	MergeQueue         *Queue   `json:"merge_queue"` // null when not in a merge queue
	Stack              *Stack   `json:"stack"`       // null when not part of a stack
	Gate               string   `json:"gate"`        // `ghx gate` verdict: MERGEABLE | BLOCKED
	GateBlockers       []string `json:"gate_blockers"`
	UpdatedAt          string   `json:"updated_at"`
	Next               string   `json:"next"`
	NextReason         string   `json:"next_reason"`
	// NextComputed is ghx's own next, present only when annotate overrode it.
	NextComputed string `json:"next_computed,omitempty"`
	// Extra holds the fields the annotate command added for this PR.
	Extra map[string]any `json:"extra,omitempty"`
}

// Checks summarizes a PR's CI checks. Checks the config ignores are absent, and
// review-gate checks are counted only in ReviewWaiting.
type Checks struct {
	Pass            int      `json:"pass"`
	Fail            int      `json:"fail"` // failed or cancelled
	Pending         int      `json:"pending"`
	Skipping        int      `json:"skipping"`
	Total           int      `json:"total"`
	Failing         []string `json:"failing"`          // names of failed or cancelled checks
	PendingRequired []string `json:"pending_required"` // names of pending checks branch protection requires
	ReviewWaiting   []string `json:"review_waiting"`   // names of configured review checks that have not passed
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
}

// Build turns fetched PRs into rows for repo ("owner/repo") under cfg.
func Build(repo string, prs []model.OpenPR, cfg config.Repo) []Row {
	rows := make([]Row, 0, len(prs))
	for _, pr := range prs {
		rows = append(rows, BuildRow(repo, pr, cfg))
	}
	return rows
}

// BuildRow turns one fetched PR into its row, next step included.
func BuildRow(repo string, pr model.OpenPR, cfg config.Repo) Row {
	r := Row{
		Repo:               repo,
		Number:             pr.Number,
		Title:              pr.Title,
		URL:                pr.URL,
		Author:             pr.Author,
		Draft:              pr.IsDraft,
		Labels:             orEmpty(pr.Labels),
		HeadSHA:            pr.HeadSHA,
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
		r.Stack = &Stack{Number: s.Number, Position: s.Position, Size: s.Size}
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
	r.Next, r.NextReason = Next(r, cfg)
	return r
}

func summarize(checks []model.CheckRun, cfg config.Repo) Checks {
	out := Checks{Failing: []string{}, PendingRequired: []string{}, ReviewWaiting: []string{}}
	var ci []model.Check
	for _, c := range checks {
		switch {
		case slices.Contains(cfg.IgnoreChecks, c.Name):
		case slices.Contains(cfg.ReviewChecks, c.Name):
			if c.Bucket != "pass" && c.Bucket != "skipping" {
				out.ReviewWaiting = append(out.ReviewWaiting, c.Name)
			}
		default:
			ci = append(ci, c.Check)
			if c.Bucket == "pending" && c.Required {
				out.PendingRequired = append(out.PendingRequired, c.Name)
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
