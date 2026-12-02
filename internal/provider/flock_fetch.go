package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cli/go-gh/v2/pkg/api"

	"github.com/tone-labs/ghx/internal/ghclient"
	"github.com/tone-labs/ghx/internal/model"
)

const (
	// flockWorkers is how many PRs are fetched at once. It is kept small
	// because GitHub's secondary rate limits penalize bursts of concurrent
	// requests.
	flockWorkers = 6

	// mergeStateBudget is the most the merge-state refresh may add to a fetch
	// once everything else has arrived.
	mergeStateBudget = 1500 * time.Millisecond

	// mergeStatePerQuery caps how many PRs one refresh query asks about.
	mergeStatePerQuery = 100
)

// Progress is told how many of the total PRs have been fetched. The first call
// is (0, total), once the listing is known; calls never overlap.
type Progress func(done, total int)

// querier is the one call the flock read path makes on a GraphQL client.
type querier interface {
	DoWithContext(ctx context.Context, query string, variables map[string]any, response any) error
}

// flockFetcher reads the flock state of one repository's PRs.
type flockFetcher struct {
	gql          querier
	owner, repo  string
	workers      int
	mergeBackoff time.Duration // pause between two merge-state refresh queries
	mergeBudget  time.Duration
	progress     Progress // may be nil
}

func newFlockFetcher(c *ghclient.Client, progress Progress) *flockFetcher {
	return &flockFetcher{
		gql:          c.GraphQL(),
		owner:        c.Owner,
		repo:         c.Repo,
		workers:      flockWorkers,
		mergeBackoff: mergeStateBackoff,
		mergeBudget:  mergeStateBudget,
		progress:     progress,
	}
}

func (f *flockFetcher) slug() string { return f.owner + "/" + f.repo }

func (f *flockFetcher) vars() map[string]any {
	return map[string]any{"owner": f.owner, "repo": f.repo}
}

// do runs one query. A rate-limit response comes back as a *RateLimitError;
// nothing is retried.
func (f *flockFetcher) do(ctx context.Context, query string, vars map[string]any, resp any) error {
	return asRateLimit(f.gql.DoWithContext(ctx, query, vars, resp))
}

// RateLimitError is GitHub refusing a request because of a primary or
// secondary rate limit.
type RateLimitError struct {
	RetryAfter string // GitHub's Retry-After header in seconds, when it sent one
	Err        error
}

func (e *RateLimitError) Error() string {
	msg := "GitHub rate limit reached, not retrying"
	if e.RetryAfter != "" {
		msg += " (GitHub asks to wait " + e.RetryAfter + "s)"
	}
	return msg + ": " + e.Err.Error()
}

func (e *RateLimitError) Unwrap() error { return e.Err }

// asRateLimit wraps err as a *RateLimitError when it is GitHub's rate-limit
// response: HTTP 429, an HTTP 403 that names a rate limit or carries
// Retry-After, or a GraphQL RATE_LIMITED error.
func asRateLimit(err error) error {
	var httpErr *api.HTTPError
	if errors.As(err, &httpErr) {
		retry := httpErr.Headers.Get("Retry-After")
		limited := httpErr.StatusCode == 429 ||
			httpErr.StatusCode == 403 && (retry != "" || strings.Contains(strings.ToLower(httpErr.Message), "rate limit"))
		if limited {
			return &RateLimitError{RetryAfter: retry, Err: err}
		}
	}
	var gqlErr *api.GraphQLError
	if errors.As(err, &gqlErr) {
		for _, item := range gqlErr.Errors {
			if item.Type == "RATE_LIMITED" {
				return &RateLimitError{Err: err}
			}
		}
	}
	return err
}

// FetchOpenPRs lists the open PRs for author and fetches each one's state. It
// also returns how many PRs the listing matched, which is more than it fetched
// when the search hit GitHub's result cap. author is a login or "@me"; empty
// means every author. progress may be nil.
func FetchOpenPRs(ctx context.Context, c *ghclient.Client, author string, progress Progress) (prs []model.OpenPR, matched int, err error) {
	f := newFlockFetcher(c, progress)
	nums, matched, err := f.listOpenPRs(ctx, author)
	if err != nil {
		return nil, 0, err
	}
	prs, err = f.fetchPRs(ctx, nums)
	return prs, matched, err
}

// FetchPRsByNumber fetches the flock state of the given PRs, in the order
// given. A number that is not a pull request in the repo is an error.
func FetchPRsByNumber(ctx context.Context, c *ghclient.Client, nums []int) ([]model.OpenPR, error) {
	return newFlockFetcher(c, nil).fetchPRs(ctx, nums)
}

// listOpenPRs returns the numbers of the open PRs by author, newest first, and
// how many PRs the search matched. GitHub returns at most the first 1000
// results of a search, so matched can exceed the numbers returned.
func (f *flockFetcher) listOpenPRs(ctx context.Context, author string) (nums []int, matched int, err error) {
	q, err := openPRSearch(f.slug(), author)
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
		if err := f.do(ctx, listQuery, map[string]any{"q": q, "cursor": cursor}, &resp); err != nil {
			return nil, 0, fmt.Errorf("list open PRs in %s: %w", f.slug(), err)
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

// fetchPRs fetches the given PRs, f.workers at a time, and returns them in the
// order given. When fetches fail, the error is that of the earliest PR in nums
// that failed, whichever finished first; after a failure no further PR is
// started. The merge-state refresh runs beside the fetch.
func (f *flockFetcher) fetchPRs(ctx context.Context, nums []int) ([]model.OpenPR, error) {
	total := len(nums)
	if f.progress != nil {
		f.progress(0, total)
	}
	prs := make([]model.OpenPR, total)
	errs := make([]error, total)

	// Buffered for every PR, so a worker never waits on the refresher.
	unknown := make(chan int, total)
	refreshed := make(chan map[int]mergeState, 1)
	refreshCtx, stopRefresh := context.WithCancel(ctx)
	defer stopRefresh()
	go func() { refreshed <- f.refreshMergeStates(refreshCtx, unknown) }()

	var (
		next   atomic.Int64
		failed atomic.Bool
		mu     sync.Mutex // guards done and serializes progress calls
		done   int
		wg     sync.WaitGroup
	)
	for range min(max(f.workers, 1), total) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !failed.Load() {
				i := int(next.Add(1)) - 1
				if i >= total {
					return
				}
				prs[i], errs[i] = f.fetchPR(ctx, nums[i])
				if errs[i] != nil {
					failed.Store(true)
					return
				}
				if prs[i].State == "OPEN" && mergeStateUnknown(prs[i].MergeStateStatus) {
					unknown <- nums[i]
				}
				mu.Lock()
				done++
				if f.progress != nil {
					f.progress(done, total)
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	close(unknown)
	// Everything else has arrived: the refresh gets its budget and no more,
	// even with a query in flight.
	defer time.AfterFunc(f.mergeBudget, stopRefresh).Stop()
	states := <-refreshed

	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	for i := range prs {
		if st, ok := states[prs[i].Number]; ok {
			prs[i].Mergeable, prs[i].MergeStateStatus = st.Mergeable, st.MergeStateStatus
		}
	}
	return prs, nil
}

// fetchPR fetches one PR and follows its checks and threads connections past
// their first page.
func (f *flockFetcher) fetchPR(ctx context.Context, num int) (model.OpenPR, error) {
	q := fmt.Sprintf("query($owner:String!, $repo:String!) {\n  repository(owner:$owner, name:$repo) {\n  pullRequest(number:%d) { ...flockPR %s }\n  }\n}\n",
		num, contextsSelection(num, "")) + flockFragment
	var resp struct {
		Repository struct {
			PullRequest *ghFlockPR `json:"pullRequest"`
		} `json:"repository"`
	}
	if err := f.do(ctx, q, f.vars(), &resp); err != nil {
		return model.OpenPR{}, fmt.Errorf("fetch PRs in %s: %w", f.slug(), err)
	}
	raw := resp.Repository.PullRequest
	if raw == nil {
		return model.OpenPR{}, fmt.Errorf("fetch PRs in %s: no data for #%d", f.slug(), num)
	}
	pr := mapFlockPR(*raw)

	threads := raw.ReviewThreads
	for {
		for _, t := range threads.Nodes {
			pr.Threads = append(pr.Threads, t.toModel())
		}
		if !threads.PageInfo.HasNextPage {
			break
		}
		next, err := f.moreThreads(ctx, num, threads.PageInfo.EndCursor)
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
			next, err := f.moreContexts(ctx, num, page.PageInfo.EndCursor)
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

func (f *flockFetcher) moreThreads(ctx context.Context, pr int, cursor string) (ghThreads, error) {
	vars := f.vars()
	vars["pr"], vars["cursor"] = pr, cursor
	var resp struct {
		Repository struct {
			PullRequest struct {
				ReviewThreads ghThreads `json:"reviewThreads"`
			} `json:"pullRequest"`
		} `json:"repository"`
	}
	if err := f.do(ctx, moreThreadsQuery+flockThreadFragment, vars, &resp); err != nil {
		return ghThreads{}, fmt.Errorf("fetch review threads of #%d in %s: %w", pr, f.slug(), err)
	}
	return resp.Repository.PullRequest.ReviewThreads, nil
}

func (f *flockFetcher) moreContexts(ctx context.Context, pr int, cursor string) (ghContexts, error) {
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
	if err := f.do(ctx, q, f.vars(), &resp); err != nil {
		return ghContexts{}, fmt.Errorf("fetch checks of #%d in %s: %w", pr, f.slug(), err)
	}
	if resp.Repository.PullRequest.StatusCheckRollup == nil {
		return ghContexts{}, nil
	}
	return resp.Repository.PullRequest.StatusCheckRollup.Contexts, nil
}

// mergeState is the pair of merge-button fields GitHub computes lazily.
type mergeState struct {
	Mergeable        string `json:"mergeable"`
	MergeStateStatus string `json:"mergeStateStatus"`
}

// refreshMergeStates re-queries the PRs arriving on unknown, whose merge state
// GitHub had not computed when they were fetched, and returns the states it
// learned. It asks about a PR as soon as one arrives, then again every
// f.mergeBackoff while any is still unknown. It returns when unknown is closed
// and no PR is left unknown, or when ctx ends. Best-effort: a failed query ends
// the refresh and the PRs keep the state they were fetched with.
func (f *flockFetcher) refreshMergeStates(ctx context.Context, unknown <-chan int) map[int]mergeState {
	resolved := map[int]mergeState{}
	pending := map[int]bool{}
	var tick <-chan time.Time // set while a later round is scheduled
	for {
		select {
		case n, ok := <-unknown:
			if !ok {
				if len(pending) == 0 {
					return resolved
				}
				unknown = nil
				continue
			}
			pending[n] = true
			if tick != nil {
				continue
			}
		case <-tick:
		case <-ctx.Done():
			return resolved
		}

		nums := make([]int, 0, len(pending))
		for n := range pending {
			nums = append(nums, n)
		}
		slices.Sort(nums)
		got, err := f.queryMergeStates(ctx, nums[:min(len(nums), mergeStatePerQuery)])
		if err != nil {
			return resolved
		}
		for n, st := range got {
			if !mergeStateUnknown(st.MergeStateStatus) {
				resolved[n] = st
				delete(pending, n)
			}
		}
		tick = nil
		if len(pending) > 0 {
			tick = time.After(f.mergeBackoff)
		} else if unknown == nil {
			return resolved
		}
	}
}

// queryMergeStates asks for the merge state of nums in one aliased query.
func (f *flockFetcher) queryMergeStates(ctx context.Context, nums []int) (map[int]mergeState, error) {
	var b strings.Builder
	b.WriteString("query($owner:String!, $repo:String!) {\n  repository(owner:$owner, name:$repo) {\n")
	for _, n := range nums {
		fmt.Fprintf(&b, "  p%d: pullRequest(number:%d) { mergeable mergeStateStatus }\n", n, n)
	}
	b.WriteString("  }\n}")
	var resp struct {
		Repository map[string]mergeState `json:"repository"`
	}
	if err := f.do(ctx, b.String(), f.vars(), &resp); err != nil {
		return nil, err
	}
	out := make(map[int]mergeState, len(nums))
	for _, n := range nums {
		if st, ok := resp.Repository[fmt.Sprintf("p%d", n)]; ok {
			out[n] = st
		}
	}
	return out, nil
}
