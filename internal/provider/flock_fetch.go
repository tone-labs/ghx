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
	// requests, and its guidance is to make requests serially.
	flockWorkers = 3

	// mergeStateBudget is the most the merge-state refresh may add to a fetch
	// once everything else has arrived.
	mergeStateBudget = 1500 * time.Millisecond

	// mergeStatePerQuery caps how many PRs one refresh query asks about.
	mergeStatePerQuery = 100

	// DefaultMaxAge is how long a Flock trusts a PR's signature before it
	// fetches the PR in full regardless.
	DefaultMaxAge = 10 * time.Minute
)

// Progress is told how many of the total PRs have been fetched. The first call
// is (0, total), once the listing is known; calls never overlap.
type Progress func(done, total int)

// Querier is the one call the flock read path makes on a GraphQL client.
type Querier interface {
	DoWithContext(ctx context.Context, query string, variables map[string]any, response any) error
}

// flockFetcher reads the flock state of one repository's PRs.
type flockFetcher struct {
	gql          Querier
	owner, repo  string
	workers      int
	mergeBackoff time.Duration // pause between two merge-state refresh queries
	mergeBudget  time.Duration
	progress     Progress     // may be nil
	queries      atomic.Int64 // how many queries have been sent
}

func newFlockFetcher(gql Querier, owner, repo string) *flockFetcher {
	return &flockFetcher{
		gql:          gql,
		owner:        owner,
		repo:         repo,
		workers:      flockWorkers,
		mergeBackoff: mergeStateBackoff,
		mergeBudget:  mergeStateBudget,
	}
}

func (f *flockFetcher) slug() string { return f.owner + "/" + f.repo }

func (f *flockFetcher) vars() map[string]any {
	return map[string]any{"owner": f.owner, "repo": f.repo}
}

// do runs one query. A rate-limit response comes back as a *RateLimitError;
// nothing is retried.
func (f *flockFetcher) do(ctx context.Context, query string, vars map[string]any, resp any) error {
	f.queries.Add(1)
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

// Scope is the set of PRs a flock covers: the ones named by Numbers when there
// are any, otherwise the open PRs by Author (a login or "@me"; empty means
// every author).
type Scope struct {
	Author  string
	Numbers []int
}

// Stats is what a Flock has asked of GitHub so far.
type Stats struct {
	Queries int // GraphQL queries sent
	Fetched int // PRs fetched in detail
}

// Flock reads one repository's flock again and again, and fetches a PR in
// detail only when the listing shows it new or changed. It is not safe for
// concurrent use.
type Flock struct {
	// MaxAge bounds how stale a PR can be when a change left its signature as
	// it was (two checks that swapped states, a check that branch protection
	// started or stopped requiring): a PR whose last full fetch is this old
	// is fetched in full at the next Snapshot whatever its signature says.
	// Zero never does.
	MaxAge time.Duration

	f       *flockFetcher
	scope   Scope
	now     func() time.Time
	known   map[int]knownPR
	fetched int // PRs fetched in detail so far
}

// knownPR is a PR as last fetched and the signature it was fetched under.
type knownPR struct {
	sig signature
	pr  model.OpenPR
	// fullAt is when the PR was last fetched in full, its checks included.
	// fetchPR leaves it zero for such a fetch and Snapshot stamps it.
	fullAt time.Time
}

// NewFlock returns a Flock over scope in c's repository.
func NewFlock(c *ghclient.Client, scope Scope) *Flock {
	return NewFlockWith(c.GraphQL(), c.Owner, c.Repo, scope)
}

// NewFlockWith is NewFlock on any Querier.
func NewFlockWith(gql Querier, owner, repo string, scope Scope) *Flock {
	return &Flock{MaxAge: DefaultMaxAge, f: newFlockFetcher(gql, owner, repo), scope: scope, now: time.Now}
}

// Stats returns the running totals.
func (w *Flock) Stats() Stats {
	return Stats{Queries: int(w.f.queries.Load()), Fetched: w.fetched}
}

// States returns the state (OPEN | CLOSED | MERGED) of each given PR.
func (w *Flock) States(ctx context.Context, nums []int) (map[int]string, error) {
	return w.f.states(ctx, nums)
}

// Snapshot returns the PRs in scope as they are now, in listing order, and how
// many PRs the listing matched, which is more than it returned when a search
// hit GitHub's result cap. It sends the listing, then a detail fetch for each
// PR that is new or whose signature differs from the one it was last fetched
// under, or whose last full fetch is MaxAge old; the rest are returned as last
// fetched, with the merge state the listing reports. The first Snapshot
// spreads the ages of the PRs it fetches over MaxAge, so that they do not all
// come due in one later Snapshot. A PR whose head commit date GitHub has not
// caught up on is fetched again by the next Snapshot. When a Snapshot fails,
// the next one fetches the same PRs again: nothing is remembered from a failed
// one. progress may be nil.
func (w *Flock) Snapshot(ctx context.Context, progress Progress) (prs []model.OpenPR, matched int, err error) {
	listed, matched, err := w.f.list(ctx, w.scope)
	if err != nil {
		return nil, 0, err
	}
	var (
		reqs    []fetchReq
		unknown []int // unchanged PRs whose merge state GitHub has not computed
	)
	now := w.now()
	for _, l := range listed {
		old, ok := w.known[l.Number]
		sig := l.signature()
		switch {
		case !ok, w.MaxAge > 0 && now.Sub(old.fullAt) >= w.MaxAge:
			reqs = append(reqs, fetchReq{num: l.Number})
		case old.sig != sig:
			req := fetchReq{num: l.Number}
			if key := old.sig.checksKey(); key == sig.checksKey() {
				req.have = &haveChecks{key: key, checks: old.pr.Checks, fullAt: old.fullAt}
			}
			reqs = append(reqs, req)
		case l.State == "OPEN" && mergeStateUnknown(l.MergeStateStatus):
			unknown = append(unknown, l.Number)
		}
	}
	w.f.progress = progress
	fetched, states, err := w.f.fetch(ctx, reqs, unknown)
	if err != nil {
		return nil, 0, err
	}
	w.fetched += len(reqs)

	byNum := make(map[int]knownPR, len(fetched))
	for i, k := range fetched {
		if k.fullAt.IsZero() {
			k.fullAt = now
			if w.known == nil { // the first Snapshot: spread the ages
				k.fullAt = now.Add(-w.MaxAge * time.Duration(i) / time.Duration(len(fetched)))
			}
		}
		byNum[k.pr.Number] = k
	}
	known := make(map[int]knownPR, len(listed))
	prs = make([]model.OpenPR, 0, len(listed))
	for _, l := range listed {
		k, ok := byNum[l.Number]
		if !ok {
			k = w.known[l.Number]
			k.pr.Mergeable, k.pr.MergeStateStatus = l.Mergeable, l.MergeStateStatus
			if st, ok := states[l.Number]; ok {
				k.pr.Mergeable, k.pr.MergeStateStatus = st.Mergeable, st.MergeStateStatus
			}
		}
		prs = append(prs, k.pr)
		// A head commit with no date is one GitHub's commit list has not
		// caught up on: the PR is not remembered, so it is fetched again.
		if k.pr.HeadCommittedAt != "" {
			known[l.Number] = k
		}
	}
	w.known = known
	return prs, matched, nil
}

// FetchPRsByNumber fetches the flock state of the given PRs, in the order
// given. A number that is not a pull request in the repo is an error.
func FetchPRsByNumber(ctx context.Context, c *ghclient.Client, nums []int) ([]model.OpenPR, error) {
	return newFlockFetcher(c.GraphQL(), c.Owner, c.Repo).fetchPRs(ctx, nums)
}

// list returns the signature fields of the PRs in scope and how many PRs the
// listing matched: the PRs named by number in the order given, or the open PRs
// by author, newest first. GitHub returns at most the first 1000 results of a
// search, so matched can exceed the PRs returned.
func (f *flockFetcher) list(ctx context.Context, scope Scope) (listed []ghFlockPR, matched int, err error) {
	if len(scope.Numbers) > 0 {
		listed, err = f.listNumbers(ctx, scope.Numbers)
		return listed, len(listed), err
	}
	q, err := openPRSearch(f.slug(), scope.Author)
	if err != nil {
		return nil, 0, err
	}
	query := fmt.Sprintf(searchQuery, lightPage) + lightFragment
	var cursor *string
	for {
		var resp struct {
			Search struct {
				IssueCount int         `json:"issueCount"`
				PageInfo   ghPageInfo  `json:"pageInfo"`
				Nodes      []ghFlockPR `json:"nodes"`
			} `json:"search"`
		}
		if err := f.do(ctx, query, map[string]any{"q": q, "cursor": cursor}, &resp); err != nil {
			return nil, 0, fmt.Errorf("list open PRs in %s: %w", f.slug(), err)
		}
		matched = resp.Search.IssueCount
		for _, n := range resp.Search.Nodes {
			if n.Number > 0 {
				listed = append(listed, n)
			}
		}
		if !resp.Search.PageInfo.HasNextPage {
			return listed, matched, nil
		}
		end := resp.Search.PageInfo.EndCursor
		cursor = &end
	}
}

// listNumbers returns the signature fields of the PRs named by nums, in the
// order given. A number that is not a pull request in the repo is an error.
func (f *flockFetcher) listNumbers(ctx context.Context, nums []int) ([]ghFlockPR, error) {
	listed := make([]ghFlockPR, 0, len(nums))
	for start := 0; start < len(nums); start += lightPage {
		chunk := nums[start:min(start+lightPage, len(nums))]
		var b strings.Builder
		b.WriteString("query($owner:String!, $repo:String!) {\n  repository(owner:$owner, name:$repo) {\n")
		for _, n := range chunk {
			fmt.Fprintf(&b, "  p%d: pullRequest(number:%d) { ...flockLight }\n", n, n)
		}
		b.WriteString("  }\n}")
		var resp struct {
			Repository map[string]*ghFlockPR `json:"repository"`
		}
		if err := f.do(ctx, b.String()+lightFragment, f.vars(), &resp); err != nil {
			return nil, fmt.Errorf("list PRs in %s: %w", f.slug(), err)
		}
		for _, n := range chunk {
			pr := resp.Repository[fmt.Sprintf("p%d", n)]
			if pr == nil {
				return nil, fmt.Errorf("list PRs in %s: no data for #%d", f.slug(), n)
			}
			listed = append(listed, *pr)
		}
	}
	return listed, nil
}

// fetchReq asks for one PR in detail.
type fetchReq struct {
	num int
	// have is the PR's checks from an earlier fetch; nil fetches them.
	have *haveChecks
}

// haveChecks is a PR's checks and the key they were fetched under. They are
// reused for as long as the PR still has that key.
type haveChecks struct {
	key    checksKey
	checks []model.CheckRun
	fullAt time.Time // when they were fetched
}

// fetchPRs fetches the given PRs in detail and returns them in the order
// given.
func (f *flockFetcher) fetchPRs(ctx context.Context, nums []int) ([]model.OpenPR, error) {
	reqs := make([]fetchReq, len(nums))
	for i, n := range nums {
		reqs[i] = fetchReq{num: n}
	}
	fetched, _, err := f.fetch(ctx, reqs, nil)
	if err != nil {
		return nil, err
	}
	prs := make([]model.OpenPR, len(fetched))
	for i, k := range fetched {
		prs[i] = k.pr
	}
	return prs, nil
}

// fetch fetches the PRs of reqs, f.workers at a time, and returns them in the
// order given. When fetches fail, the error is that of the earliest PR in reqs
// that failed, whichever finished first; after a failure no further PR is
// started. The merge-state refresh runs beside the fetch, for the fetched PRs
// whose merge state GitHub had not computed and for the PRs of alsoUnknown;
// the states it learned for the latter are returned.
func (f *flockFetcher) fetch(ctx context.Context, reqs []fetchReq, alsoUnknown []int) ([]knownPR, map[int]mergeState, error) {
	total := len(reqs)
	if f.progress != nil {
		f.progress(0, total)
	}
	if total == 0 && len(alsoUnknown) == 0 {
		return nil, nil, nil
	}
	prs := make([]knownPR, total)
	errs := make([]error, total)

	// Buffered for every PR, so a worker never waits on the refresher.
	unknown := make(chan int, total+len(alsoUnknown))
	for _, n := range alsoUnknown {
		unknown <- n
	}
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
				prs[i], errs[i] = f.fetchPR(ctx, reqs[i])
				if errs[i] != nil {
					failed.Store(true)
					return
				}
				if prs[i].pr.State == "OPEN" && mergeStateUnknown(prs[i].pr.MergeStateStatus) {
					unknown <- reqs[i].num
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
			return nil, nil, err
		}
	}
	for i := range prs {
		if st, ok := states[prs[i].pr.Number]; ok {
			prs[i].pr.Mergeable, prs[i].pr.MergeStateStatus = st.Mergeable, st.MergeStateStatus
		}
	}
	return prs, states, nil
}

// fetchPR fetches one PR and follows its checks and threads connections past
// their first page. The signature it returns is that of the response the PR
// was built from. Checks the request already has are kept, and no check is
// asked for, unless that response shows their key no longer holds; fullAt is
// then the time those checks were fetched, and zero otherwise.
func (f *flockFetcher) fetchPR(ctx context.Context, req fetchReq) (knownPR, error) {
	num := req.num
	contexts := ""
	if req.have == nil {
		contexts = contextsSelection(num, "")
	}
	q := fmt.Sprintf("query($owner:String!, $repo:String!) {\n  repository(owner:$owner, name:$repo) {\n  pullRequest(number:%d) { ...flockPR %s }\n  }\n}\n",
		num, contexts) + flockFragment
	var resp struct {
		Repository struct {
			PullRequest *ghFlockPR `json:"pullRequest"`
		} `json:"repository"`
	}
	if err := f.do(ctx, q, f.vars(), &resp); err != nil {
		return knownPR{}, fmt.Errorf("fetch PRs in %s: %w", f.slug(), err)
	}
	raw := resp.Repository.PullRequest
	if raw == nil {
		return knownPR{}, fmt.Errorf("fetch PRs in %s: no data for #%d", f.slug(), num)
	}
	out := knownPR{sig: raw.signature(), pr: mapFlockPR(*raw)}
	pr := &out.pr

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
			return out, err
		}
		threads = next
	}

	if req.have != nil && req.have.key == out.sig.checksKey() {
		pr.Checks, out.fullAt = req.have.checks, req.have.fullAt
		return out, nil
	}
	var all []ghContext
	if raw.StatusCheckRollup != nil {
		page := raw.StatusCheckRollup.Contexts
		if req.have != nil { // the query asked for no checks: start at their first page
			var err error
			if page, err = f.moreContexts(ctx, num, ""); err != nil {
				return out, err
			}
		}
		for {
			all = append(all, page.Nodes...)
			if !page.PageInfo.HasNextPage {
				break
			}
			next, err := f.moreContexts(ctx, num, page.PageInfo.EndCursor)
			if err != nil {
				return out, err
			}
			page = next
		}
	}
	pr.Checks = checkRuns(all)
	return out, nil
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

// moreContexts fetches the page of pr's checks after cursor, or the first page
// when cursor is empty.
func (f *flockFetcher) moreContexts(ctx context.Context, pr int, cursor string) (ghContexts, error) {
	after := ""
	if cursor != "" {
		quoted, err := json.Marshal(cursor)
		if err != nil {
			return ghContexts{}, err
		}
		after = ", after:" + string(quoted)
	}
	q := fmt.Sprintf("query($owner:String!, $repo:String!) {\n  repository(owner:$owner, name:$repo) {\n  pullRequest(number:%d) { %s }\n  }\n}",
		pr, contextsSelection(pr, after))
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
