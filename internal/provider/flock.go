package provider

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/tone-labs/ghx/internal/ghclient"
	"github.com/tone-labs/ghx/internal/model"
)

// The flock read path is two steps, because GitHub's `isRequired` field on a
// check takes the pull request as an argument and so cannot be asked for a
// whole search result at once:
//
//  1. listQuery: a paginated search for the open PR numbers.
//  2. detailQuery: every PR's full state in one aliased query per chunk.

const listQuery = `
query($q:String!, $cursor:String) {
  search(query:$q, type:ISSUE, first:100, after:$cursor) {
    issueCount
    pageInfo { hasNextPage endCursor }
    nodes { ... on PullRequest { number } }
  }
}`

// detailChunk caps how many PRs one aliased detail query asks for, which keeps
// each query well inside GitHub's node limit and timeout.
const detailChunk = 15

// connectionPage is the page size of the per-PR checks and threads connections.
const connectionPage = 100

const flockFragment = `
fragment flockPR on PullRequest {
  id
  number
  title
  url
  state
  isDraft
  author { login }
  reviewDecision
  mergeable
  mergeStateStatus
  headRefOid
  commits(last:1) { nodes { commit { oid committedDate } } }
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
  reviewThreads(first:100) {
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
	PageInfo ghPageInfo `json:"pageInfo"`
	Nodes    []ghThread `json:"nodes"`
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
		Contexts ghContexts `json:"contexts"`
	} `json:"statusCheckRollup"`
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

// ListOpenPRs returns the numbers of the open PRs in the client's repo, newest
// first, and how many PRs the search matched. GitHub returns at most the first
// 1000 results of a search, so matched can exceed the numbers returned. author
// is a login or "@me"; empty means every author.
func ListOpenPRs(c *ghclient.Client, author string) (nums []int, matched int, err error) {
	q, err := openPRSearch(c.Slug(), author)
	if err != nil {
		return nil, 0, err
	}
	var cursor *string
	for {
		var resp struct {
			Search struct {
				IssueCount int        `json:"issueCount"`
				PageInfo   ghPageInfo `json:"pageInfo"`
				Nodes      []struct {
					Number int `json:"number"`
				} `json:"nodes"`
			} `json:"search"`
		}
		if err := c.GraphQL().Do(listQuery, map[string]any{"q": q, "cursor": cursor}, &resp); err != nil {
			return nil, 0, fmt.Errorf("list open PRs in %s: %w", c.Slug(), err)
		}
		matched = resp.Search.IssueCount
		for _, n := range resp.Search.Nodes {
			if n.Number > 0 {
				nums = append(nums, n.Number)
			}
		}
		if !resp.Search.PageInfo.HasNextPage {
			return nums, matched, nil
		}
		end := resp.Search.PageInfo.EndCursor
		cursor = &end
	}
}

// FetchOpenPRs lists the open PRs for author and fetches each one's state. It
// also returns how many PRs the listing matched, which is more than it fetched
// when the search hit GitHub's result cap.
func FetchOpenPRs(c *ghclient.Client, author string) (prs []model.OpenPR, matched int, err error) {
	nums, matched, err := ListOpenPRs(c, author)
	if err != nil {
		return nil, 0, err
	}
	prs, err = FetchPRsByNumber(c, nums)
	return prs, matched, err
}

// FetchPRsByNumber fetches the flock state of the given PRs, in the order
// given. A number that is not a pull request in the repo is an error.
func FetchPRsByNumber(c *ghclient.Client, nums []int) ([]model.OpenPR, error) {
	out := make([]model.OpenPR, 0, len(nums))
	for start := 0; start < len(nums); start += detailChunk {
		chunk := nums[start:min(start+detailChunk, len(nums))]

		var b strings.Builder
		b.WriteString("query($owner:String!, $repo:String!) {\n  repository(owner:$owner, name:$repo) {\n")
		for _, n := range chunk {
			fmt.Fprintf(&b, "  p%d: pullRequest(number:%d) { ...flockPR %s }\n", n, n, contextsSelection(n, ""))
		}
		b.WriteString("  }\n}\n")
		b.WriteString(flockFragment)

		var resp struct {
			Repository map[string]ghFlockPR `json:"repository"`
		}
		if err := c.GraphQL().Do(b.String(), repoVars(c), &resp); err != nil {
			return nil, fmt.Errorf("fetch PRs in %s: %w", c.Slug(), err)
		}
		for _, n := range chunk {
			raw, ok := resp.Repository[fmt.Sprintf("p%d", n)]
			if !ok {
				return nil, fmt.Errorf("fetch PRs in %s: no data for #%d", c.Slug(), n)
			}
			pr, err := finishFlockPR(c, raw)
			if err != nil {
				return nil, err
			}
			out = append(out, pr)
		}
	}
	refreshFlockMergeState(c, out)
	return out, nil
}

func repoVars(c *ghclient.Client) map[string]any {
	return map[string]any{"owner": c.Owner, "repo": c.Repo}
}

// finishFlockPR maps one PR and follows its checks and threads connections past
// their first page.
func finishFlockPR(c *ghclient.Client, raw ghFlockPR) (model.OpenPR, error) {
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

	threads := raw.ReviewThreads
	for {
		for _, t := range threads.Nodes {
			pr.Threads = append(pr.Threads, t.toModel())
		}
		if !threads.PageInfo.HasNextPage {
			break
		}
		next, err := moreThreads(c, raw.Number, threads.PageInfo.EndCursor)
		if err != nil {
			return pr, err
		}
		threads = next
	}

	var contexts []ghContext
	if raw.StatusCheckRollup != nil {
		page := raw.StatusCheckRollup.Contexts
		for {
			contexts = append(contexts, page.Nodes...)
			if !page.PageInfo.HasNextPage {
				break
			}
			next, err := moreContexts(c, raw.Number, page.PageInfo.EndCursor)
			if err != nil {
				return pr, err
			}
			page = next
		}
	}
	pr.Checks = checkRuns(contexts)
	return pr, nil
}

const moreThreadsQuery = `
query($owner:String!, $repo:String!, $pr:Int!, $cursor:String!) {
  repository(owner:$owner, name:$repo) {
    pullRequest(number:$pr) {
      reviewThreads(first:100, after:$cursor) {
        pageInfo { hasNextPage endCursor }
        nodes { ...flockThread }
      }
    }
  }
}`

func moreThreads(c *ghclient.Client, pr int, cursor string) (ghThreads, error) {
	vars := repoVars(c)
	vars["pr"], vars["cursor"] = pr, cursor
	var resp struct {
		Repository struct {
			PullRequest struct {
				ReviewThreads ghThreads `json:"reviewThreads"`
			} `json:"pullRequest"`
		} `json:"repository"`
	}
	if err := c.GraphQL().Do(moreThreadsQuery+flockThreadFragment, vars, &resp); err != nil {
		return ghThreads{}, fmt.Errorf("fetch review threads of #%d in %s: %w", pr, c.Slug(), err)
	}
	return resp.Repository.PullRequest.ReviewThreads, nil
}

func moreContexts(c *ghclient.Client, pr int, cursor string) (ghContexts, error) {
	after, err := json.Marshal(cursor)
	if err != nil {
		return ghContexts{}, err
	}
	q := fmt.Sprintf("query($owner:String!, $repo:String!) {\n  repository(owner:$owner, name:$repo) {\n  pullRequest(number:%d) { %s }\n  }\n}",
		pr, contextsSelection(pr, ", after:"+string(after)))
	var resp struct {
		Repository struct {
			PullRequest struct {
				StatusCheckRollup *struct {
					Contexts ghContexts `json:"contexts"`
				} `json:"statusCheckRollup"`
			} `json:"pullRequest"`
		} `json:"repository"`
	}
	if err := c.GraphQL().Do(q, repoVars(c), &resp); err != nil {
		return ghContexts{}, fmt.Errorf("fetch checks of #%d in %s: %w", pr, c.Slug(), err)
	}
	if resp.Repository.PullRequest.StatusCheckRollup == nil {
		return ghContexts{}, nil
	}
	return resp.Repository.PullRequest.StatusCheckRollup.Contexts, nil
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

// refreshFlockMergeState re-queries the PRs whose merge state GitHub had not
// computed yet (it computes mergeable / mergeStateStatus lazily), all in one
// aliased query per attempt. Best-effort, like refreshMergeState.
func refreshFlockMergeState(c *ghclient.Client, prs []model.OpenPR) {
	for attempt := range mergeStateRetries {
		var b strings.Builder
		pending := 0
		b.WriteString("query($owner:String!, $repo:String!) {\n  repository(owner:$owner, name:$repo) {\n")
		for _, pr := range prs {
			if pr.State == "OPEN" && mergeStateUnknown(pr.MergeStateStatus) {
				fmt.Fprintf(&b, "  p%d: pullRequest(number:%d) { mergeable mergeStateStatus }\n", pr.Number, pr.Number)
				pending++
			}
		}
		b.WriteString("  }\n}")
		if pending == 0 {
			return
		}
		if attempt > 0 {
			time.Sleep(mergeStateBackoff)
		}
		var resp struct {
			Repository map[string]struct {
				Mergeable        string `json:"mergeable"`
				MergeStateStatus string `json:"mergeStateStatus"`
			} `json:"repository"`
		}
		if err := c.GraphQL().Do(b.String(), repoVars(c), &resp); err != nil {
			return
		}
		for i := range prs {
			got, ok := resp.Repository[fmt.Sprintf("p%d", prs[i].Number)]
			if ok && !mergeStateUnknown(got.MergeStateStatus) {
				prs[i].Mergeable = got.Mergeable
				prs[i].MergeStateStatus = got.MergeStateStatus
			}
		}
	}
}

// FetchPRStates returns the state (OPEN | CLOSED | MERGED) of each given PR.
func FetchPRStates(c *ghclient.Client, nums []int) (map[int]string, error) {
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
		if err := c.GraphQL().Do(b.String(), repoVars(c), &resp); err != nil {
			return nil, fmt.Errorf("fetch PR states in %s: %w", c.Slug(), err)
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
