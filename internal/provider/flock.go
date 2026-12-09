package provider

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/tone-labs/ghx/internal/ghclient"
	"github.com/tone-labs/ghx/internal/model"
)

// The flock read path is two steps, because GitHub's `isRequired` field on a
// check takes the pull request as an argument and so cannot be asked for a
// whole search result at once:
//
//  1. A listing: one query per lightPage PRs (a search, or the PRs named by
//     number) that carries each PR's signature fields and no check or thread
//     detail.
//  2. One detail query per PR whose signature is new, several PRs at a time
//     (flock_fetch.go). A PR whose signature is the one it was last fetched
//     under is not fetched again.

// lightPage is how many PRs one listing query asks about.
const lightPage = 50

const searchQuery = `
query($q:String!, $cursor:String) {
  search(query:$q, type:ISSUE, first:%d, after:$cursor) {
    issueCount
    pageInfo { hasNextPage endCursor }
    nodes { ...flockLight }
  }
}`

// connectionPage is the page size of the per-PR checks and threads
// connections: the most GitHub's GraphQL API returns in one page.
const connectionPage = 100

// signalFields are the fields of a PR that its signature is computed from.
// The listing and the detail query both select them, so the two agree on the
// signature of an unchanged PR. The check counts are an alias beside the
// checks themselves, which only the detail query asks for.
const signalFields = `
  number
  state
  isDraft
  reviewDecision
  mergeable
  mergeStateStatus
  headRefOid
  baseRefName
  updatedAt
  labels(first:50) { nodes { name } }
  reviewRequests(first:50) {
    nodes {
      requestedReviewer {
        __typename
        ... on User { login }
        ... on Bot { login }
        ... on Mannequin { login }
        ... on Team { slug organization { login } }
      }
    }
  }
  autoMergeRequest { mergeMethod enabledAt }
  mergeQueueEntry { position state }
  stack {
    number
    size
    entries(first:100) { nodes { position pullRequest { number state } } }
  }
  stackEntry { position }
  statusCheckRollup {
    state
    counts: contexts {
      totalCount
      checkRunCountsByState { state count }
      statusContextCountsByState { state count }
    }
  }`

const lightFragment = `
fragment flockLight on PullRequest {` + signalFields + `
  reviewThreads(first:100) { totalCount nodes { isResolved } }
}`

const flockFragment = `
fragment flockPR on PullRequest {` + signalFields + `
  id
  title
  url
  author { login }
  commits(last:1) { nodes { commit { oid committedDate } } }
  reviewThreads(first:100) {
    totalCount
    pageInfo { hasNextPage endCursor }
    nodes { ...flockThread }
  }
}` + flockThreadFragment

const flockThreadFragment = `
fragment flockThread on PullRequestReviewThread {
  id
  isResolved
  isOutdated
  path
  line
  comments(first:1) { nodes { author { login __typename } createdAt url } }
}`

// contextsSelection is the checks connection for one PR. isRequired needs the
// PR number inline, so the selection is built per PR.
func contextsSelection(pr int, after string) string {
	return fmt.Sprintf(`statusCheckRollup {
    contexts(first:%d%s) {
      pageInfo { hasNextPage endCursor }
      nodes {
        __typename
        ... on CheckRun {
          name status conclusion startedAt detailsUrl
          isRequired(pullRequestNumber:%d)
          checkSuite { workflowRun { event workflow { name } } }
        }
        ... on StatusContext {
          context state targetUrl createdAt
          isRequired(pullRequestNumber:%d)
        }
      }
    }
  }`, connectionPage, after, pr, pr)
}

type ghPageInfo struct {
	HasNextPage bool   `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

type ghContext struct {
	Typename   string `json:"__typename"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	StartedAt  string `json:"startedAt"`
	DetailsURL string `json:"detailsUrl"`
	Context    string `json:"context"`
	State      string `json:"state"`
	TargetURL  string `json:"targetUrl"`
	IsRequired bool   `json:"isRequired"`
	CheckSuite struct {
		WorkflowRun struct {
			Event    string `json:"event"`
			Workflow struct {
				Name string `json:"name"`
			} `json:"workflow"`
		} `json:"workflowRun"`
	} `json:"checkSuite"`
}

type ghThread struct {
	ID         string `json:"id"`
	IsResolved bool   `json:"isResolved"`
	IsOutdated bool   `json:"isOutdated"`
	Path       string `json:"path"`
	Line       int    `json:"line"`
	Comments   struct {
		Nodes []ghComment `json:"nodes"`
	} `json:"comments"`
}

func (t ghThread) toModel() model.Thread {
	out := model.Thread{ID: t.ID, Path: t.Path, Line: t.Line, IsResolved: t.IsResolved, IsOutdated: t.IsOutdated}
	for _, c := range t.Comments.Nodes {
		out.Comments = append(out.Comments, c.toModel())
	}
	return out
}

type ghStackEntry struct {
	Position    int `json:"position"`
	PullRequest struct {
		Number int    `json:"number"`
		State  string `json:"state"`
	} `json:"pullRequest"`
}

// unmergedBelow returns the PRs under position in a stack that have not
// merged, nearest first.
func unmergedBelow(entries []ghStackEntry, position int) []int {
	var below []ghStackEntry
	for _, e := range entries {
		if e.Position < position && e.PullRequest.Number > 0 && e.PullRequest.State != "MERGED" {
			below = append(below, e)
		}
	}
	sort.Slice(below, func(i, j int) bool { return below[i].Position > below[j].Position })
	out := make([]int, 0, len(below))
	for _, e := range below {
		out = append(out, e.PullRequest.Number)
	}
	return out
}

type ghContexts struct {
	PageInfo ghPageInfo  `json:"pageInfo"`
	Nodes    []ghContext `json:"nodes"`
}

type ghThreads struct {
	TotalCount int        `json:"totalCount"`
	PageInfo   ghPageInfo `json:"pageInfo"`
	Nodes      []ghThread `json:"nodes"`
}

// ghStateCount is how many of a PR's checks are in one state.
type ghStateCount struct {
	State string `json:"state"`
	Count int    `json:"count"`
}

type ghFlockPR struct {
	ID               string  `json:"id"`
	Number           int     `json:"number"`
	Title            string  `json:"title"`
	URL              string  `json:"url"`
	State            string  `json:"state"`
	IsDraft          bool    `json:"isDraft"`
	Author           ghActor `json:"author"`
	ReviewDecision   string  `json:"reviewDecision"`
	Mergeable        string  `json:"mergeable"`
	MergeStateStatus string  `json:"mergeStateStatus"`
	HeadRefOid       string  `json:"headRefOid"`
	Commits          struct {
		Nodes []struct {
			Commit struct {
				OID           string `json:"oid"`
				CommittedDate string `json:"committedDate"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"commits"`
	BaseRefName string `json:"baseRefName"`
	UpdatedAt   string `json:"updatedAt"`
	Labels      struct {
		Nodes []struct {
			Name string `json:"name"`
		} `json:"nodes"`
	} `json:"labels"`
	ReviewRequests struct {
		Nodes []struct {
			RequestedReviewer *struct {
				Typename     string `json:"__typename"`
				Login        string `json:"login"`
				Slug         string `json:"slug"`
				Organization struct {
					Login string `json:"login"`
				} `json:"organization"`
			} `json:"requestedReviewer"`
		} `json:"nodes"`
	} `json:"reviewRequests"`
	AutoMergeRequest *struct {
		MergeMethod string `json:"mergeMethod"`
		EnabledAt   string `json:"enabledAt"`
	} `json:"autoMergeRequest"`
	MergeQueueEntry *struct {
		Position int    `json:"position"`
		State    string `json:"state"`
	} `json:"mergeQueueEntry"`
	Stack *struct {
		Number  int `json:"number"`
		Size    int `json:"size"`
		Entries struct {
			Nodes []ghStackEntry `json:"nodes"`
		} `json:"entries"`
	} `json:"stack"`
	StackEntry *struct {
		Position int `json:"position"`
	} `json:"stackEntry"`
	ReviewThreads     ghThreads `json:"reviewThreads"`
	StatusCheckRollup *struct {
		State  string `json:"state"`
		Counts struct {
			TotalCount    int            `json:"totalCount"`
			CheckRuns     []ghStateCount `json:"checkRunCountsByState"`
			StatusContext []ghStateCount `json:"statusContextCountsByState"`
		} `json:"counts"`
		Contexts ghContexts `json:"contexts"`
	} `json:"statusCheckRollup"`
}

// signature is what the listing knows about a PR. Two listings that give a PR
// the same signature mean nothing a flock row is built from has changed, apart
// from the merge state, which the listing carries whole and is therefore left
// out. Every field is one a row reads directly or one that moves when detail
// the listing does not carry (check runs, review threads, the title) moves.
type signature struct {
	state     string
	draft     bool
	head      string
	base      string
	updatedAt string
	review    string
	labels    string
	reviewers string
	autoMerge bool
	queue     string
	stack     string
	threads   string // unresolved among the first page, and the total
	checks    string // the rollup state and how many checks are in each state
}

// checksKey is the part of a signature a PR's checks depend on: checks fetched
// under one key are still the PR's checks while the key holds.
type checksKey struct{ checks, head, base string }

func (s signature) checksKey() checksKey { return checksKey{s.checks, s.head, s.base} }

// signature computes the PR's signature from a listing or a detail response.
func (p ghFlockPR) signature() signature {
	pr := mapFlockPR(p)
	s := signature{
		state:     pr.State,
		draft:     pr.IsDraft,
		head:      pr.HeadSHA,
		base:      pr.BaseRef,
		updatedAt: pr.UpdatedAt,
		review:    pr.ReviewDecision,
		labels:    strings.Join(pr.Labels, "\x00"),
		reviewers: strings.Join(pr.RequestedReviewers, "\x00"),
		autoMerge: pr.AutoMerge != nil,
	}
	if q := pr.MergeQueue; q != nil {
		s.queue = fmt.Sprintf("%d %s", q.Position, q.State)
	}
	if st := pr.Stack; st != nil {
		s.stack = fmt.Sprintf("%d %d/%d %v", st.Number, st.Position, st.Size, st.UnmergedBelow)
	}
	unresolved := 0
	for _, t := range p.ReviewThreads.Nodes {
		if !t.IsResolved {
			unresolved++
		}
	}
	s.threads = fmt.Sprintf("%d/%d", unresolved, p.ReviewThreads.TotalCount)
	if roll := p.StatusCheckRollup; roll != nil {
		var b strings.Builder
		fmt.Fprintf(&b, "%s %d", roll.State, roll.Counts.TotalCount)
		for _, counts := range [][]ghStateCount{roll.Counts.CheckRuns, roll.Counts.StatusContext} {
			b.WriteString(" |")
			sorted := slices.Clone(counts)
			sort.Slice(sorted, func(i, j int) bool { return sorted[i].State < sorted[j].State })
			for _, c := range sorted {
				if c.Count > 0 {
					fmt.Fprintf(&b, " %s=%d", c.State, c.Count)
				}
			}
		}
		s.checks = b.String()
	}
	return s
}

// authorPattern is what an --author value may be besides "@me": a login,
// optionally an app's ("app/name" or "name[bot]"). It admits no space, colon or
// quote, so a value cannot add a qualifier to the search it is placed in.
var authorPattern = regexp.MustCompile(`^(app/)?[A-Za-z0-9][A-Za-z0-9_-]*(\[bot\])?$`)

// ValidateAuthor rejects an author that is not empty, "@me" or a login.
func ValidateAuthor(author string) error {
	if author == "" || author == "@me" || authorPattern.MatchString(author) {
		return nil
	}
	return fmt.Errorf(`author %q is not a login, "@me" or ""`, author)
}

// openPRSearch builds the search for the open PRs of slug by author.
func openPRSearch(slug, author string) (string, error) {
	if err := ValidateAuthor(author); err != nil {
		return "", err
	}
	q := fmt.Sprintf("repo:%s is:pr is:open sort:created-desc", slug)
	if author != "" {
		q += " author:" + author
	}
	return q, nil
}

// headCommittedAt is the committer date of the PR's head commit, or "" when the
// last commit GitHub lists for the PR is not the head it reports.
func (p ghFlockPR) headCommittedAt() string {
	for _, n := range p.Commits.Nodes {
		if n.Commit.OID == p.HeadRefOid {
			return n.Commit.CommittedDate
		}
	}
	return ""
}

func repoVars(c *ghclient.Client) map[string]any {
	return map[string]any{"owner": c.Owner, "repo": c.Repo}
}

// mapFlockPR maps the fields of one PR that need no further requests; its
// threads and checks are filled in by the fetcher.
func mapFlockPR(raw ghFlockPR) model.OpenPR {
	pr := model.OpenPR{
		PR: model.PR{
			Number:           raw.Number,
			Title:            raw.Title,
			URL:              raw.URL,
			State:            raw.State,
			IsDraft:          raw.IsDraft,
			Author:           raw.Author.login(),
			ReviewDecision:   raw.ReviewDecision,
			Mergeable:        raw.Mergeable,
			MergeStateStatus: raw.MergeStateStatus,
		},
		HeadSHA:         raw.HeadRefOid,
		HeadCommittedAt: raw.headCommittedAt(),
		BaseRef:         raw.BaseRefName,
		UpdatedAt:       raw.UpdatedAt,
	}
	for _, l := range raw.Labels.Nodes {
		pr.Labels = append(pr.Labels, l.Name)
	}
	for _, rr := range raw.ReviewRequests.Nodes {
		r := rr.RequestedReviewer
		switch {
		case r == nil: // a reviewer the viewer cannot see
		case r.Typename == "Team":
			pr.RequestedReviewers = append(pr.RequestedReviewers, r.Organization.Login+"/"+r.Slug)
		case r.Login != "":
			pr.RequestedReviewers = append(pr.RequestedReviewers, r.Login)
		}
	}
	if a := raw.AutoMergeRequest; a != nil {
		pr.AutoMerge = &model.AutoMerge{Method: a.MergeMethod, EnabledAt: a.EnabledAt}
	}
	if q := raw.MergeQueueEntry; q != nil {
		pr.MergeQueue = &model.QueueEntry{Position: q.Position, State: q.State}
	}
	if raw.Stack != nil && raw.StackEntry != nil {
		pr.Stack = &model.StackEntry{
			Number:        raw.Stack.Number,
			Position:      raw.StackEntry.Position,
			Size:          raw.Stack.Size,
			UnmergedBelow: unmergedBelow(raw.Stack.Entries.Nodes, raw.StackEntry.Position),
		}
	}

	return pr
}

// checkRuns reshapes raw check contexts the way `gh pr checks` does, so the
// flock's buckets agree with `ghx checks`: a re-run check counts once (its most
// recent run), and each state lands in gh's pass / fail / pending / skipping /
// cancel bucket. The one departure is STARTUP_FAILURE, which gh leaves in
// pending and which can never finish; here it is a failure.
func checkRuns(contexts []ghContext) []model.CheckRun {
	sort.SliceStable(contexts, func(i, j int) bool { return contexts[i].StartedAt > contexts[j].StartedAt })

	seen := map[string]bool{}
	out := make([]model.CheckRun, 0, len(contexts))
	for _, c := range contexts {
		var key string
		ck := model.Check{}
		switch c.Typename {
		case "StatusContext":
			key = "status/" + c.Context
			ck.Name, ck.State, ck.Link = c.Context, c.State, c.TargetURL
		case "CheckRun":
			run := c.CheckSuite.WorkflowRun
			key = fmt.Sprintf("check/%s/%s/%s", c.Name, run.Workflow.Name, run.Event)
			ck.Name, ck.Workflow, ck.Link = c.Name, run.Workflow.Name, c.DetailsURL
			ck.State = c.Status
			if c.Status == "COMPLETED" {
				ck.State = c.Conclusion
			}
		default:
			continue
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		ck.Bucket = checkBucket(ck.State)
		out = append(out, model.CheckRun{Check: ck, Required: c.IsRequired})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func checkBucket(state string) string {
	switch state {
	case "SUCCESS":
		return "pass"
	case "SKIPPED", "NEUTRAL":
		return "skipping"
	case "ERROR", "FAILURE", "TIMED_OUT", "ACTION_REQUIRED", "STARTUP_FAILURE":
		return "fail"
	case "CANCELLED":
		return "cancel"
	default: // EXPECTED, REQUESTED, WAITING, QUEUED, PENDING, IN_PROGRESS, STALE
		return "pending"
	}
}

// states returns the state (OPEN | CLOSED | MERGED) of each given PR.
func (f *flockFetcher) states(ctx context.Context, nums []int) (map[int]string, error) {
	out := make(map[int]string, len(nums))
	for start := 0; start < len(nums); start += connectionPage {
		chunk := nums[start:min(start+connectionPage, len(nums))]
		var b strings.Builder
		b.WriteString("query($owner:String!, $repo:String!) {\n  repository(owner:$owner, name:$repo) {\n")
		for _, n := range chunk {
			fmt.Fprintf(&b, "  p%d: pullRequest(number:%d) { state }\n", n, n)
		}
		b.WriteString("  }\n}")
		var resp struct {
			Repository map[string]struct {
				State string `json:"state"`
			} `json:"repository"`
		}
		if err := f.do(ctx, b.String(), f.vars(), &resp); err != nil {
			return nil, fmt.Errorf("fetch PR states in %s: %w", f.slug(), err)
		}
		for _, n := range chunk {
			out[n] = resp.Repository[fmt.Sprintf("p%d", n)].State
		}
	}
	return out, nil
}

// MergeSetup is what a repository says about how a PR into one of its branches
// gets merged.
type MergeSetup struct {
	HasMergeQueue bool   // the branch merges through a merge queue
	DefaultMethod string // the viewer's default merge method: MERGE | SQUASH | REBASE
}

const mergeSetupQuery = `
query($owner:String!, $repo:String!, $branch:String!) {
  repository(owner:$owner, name:$repo) {
    viewerDefaultMergeMethod
    mergeQueue(branch:$branch) { id }
  }
}`

// FetchMergeSetup reads the merge setup of the given base branch.
func FetchMergeSetup(c *ghclient.Client, branch string) (MergeSetup, error) {
	vars := repoVars(c)
	vars["branch"] = branch
	var resp struct {
		Repository struct {
			ViewerDefaultMergeMethod string `json:"viewerDefaultMergeMethod"`
			MergeQueue               *struct {
				ID string `json:"id"`
			} `json:"mergeQueue"`
		} `json:"repository"`
	}
	if err := c.GraphQL().Do(mergeSetupQuery, vars, &resp); err != nil {
		return MergeSetup{}, fmt.Errorf("fetch merge setup of %s: %w", c.Slug(), err)
	}
	return MergeSetup{
		HasMergeQueue: resp.Repository.MergeQueue != nil,
		DefaultMethod: resp.Repository.ViewerDefaultMergeMethod,
	}, nil
}
