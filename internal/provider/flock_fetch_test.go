package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cli/go-gh/v2/pkg/api"
)

// fakePR is one PR the fake GitHub serves: its checks arrive in pages of
// pageSize, its merge state is unknown until the refresh has asked resolveAt
// times (0 means it never resolves).
type fakePR struct {
	checks    int
	unknown   bool
	resolveAt int
	fail      error // returned for the PR's first page
}

const fakePageSize = 2

var (
	fakePRNum    = regexp.MustCompile(`pullRequest\(number:(\d+)\)`)
	fakeAfter    = regexp.MustCompile(`after:"(\d+)"`)
	fakeRefresh  = regexp.MustCompile(`p(\d+): pullRequest`)
	fakeIsDetail = "...flockPR"
)

// fakeCall is one PR request waiting in a gated fakeGitHub.
type fakeCall struct {
	pr      int
	last    bool // the PR's final request
	release chan struct{}
}

// fakeGitHub answers the flock queries from memory. With calls set, every PR
// request announces itself there and waits to be released, so a test decides
// the order responses arrive in.
type fakeGitHub struct {
	prs   map[int]fakePR
	calls chan fakeCall

	mu            sync.Mutex
	asked         []int // the PR of every PR request, in arrival order
	refreshes     int
	blockRefresh  bool // a refresh query waits for its context to end
	refreshCtxErr error
}

func (g *fakeGitHub) DoWithContext(ctx context.Context, query string, _ map[string]any, resp any) error {
	if strings.Contains(query, "search(") {
		return errors.New("the fake serves no search")
	}
	if !strings.Contains(query, fakeIsDetail) && !strings.Contains(query, "statusCheckRollup") {
		return g.refresh(ctx, query, resp)
	}
	num, _ := strconv.Atoi(fakePRNum.FindStringSubmatch(query)[1])
	pr := g.prs[num]
	g.mu.Lock()
	g.asked = append(g.asked, num)
	g.mu.Unlock()
	start := 0
	if m := fakeAfter.FindStringSubmatch(query); m != nil {
		start, _ = strconv.Atoi(m[1])
	}
	end := min(start+fakePageSize, pr.checks)
	first := strings.Contains(query, fakeIsDetail)
	failing := first && pr.fail != nil

	if g.calls != nil {
		call := fakeCall{pr: num, last: failing || end == pr.checks, release: make(chan struct{})}
		g.calls <- call
		<-call.release
	}
	if failing {
		return pr.fail
	}

	nodes := make([]map[string]any, 0, end-start)
	for i := start; i < end; i++ {
		nodes = append(nodes, map[string]any{
			"__typename": "CheckRun", "name": fmt.Sprintf("check-%d-%02d", num, i),
			"status": "COMPLETED", "conclusion": "SUCCESS", "startedAt": "2026-01-01T00:00:00Z",
		})
	}
	body := map[string]any{"statusCheckRollup": map[string]any{"contexts": map[string]any{
		"pageInfo": map[string]any{"hasNextPage": end < pr.checks, "endCursor": strconv.Itoa(end)},
		"nodes":    nodes,
	}}}
	if first {
		body["number"], body["title"], body["state"] = num, fmt.Sprintf("PR %d", num), "OPEN"
		body["mergeable"], body["mergeStateStatus"] = "MERGEABLE", "CLEAN"
		if pr.unknown {
			body["mergeable"], body["mergeStateStatus"] = "UNKNOWN", "UNKNOWN"
		}
	}
	return fill(resp, map[string]any{"repository": map[string]any{"pullRequest": body}})
}

func (g *fakeGitHub) refresh(ctx context.Context, query string, resp any) error {
	g.mu.Lock()
	g.refreshes++
	asked, block := g.refreshes, g.blockRefresh
	g.mu.Unlock()
	if block {
		<-ctx.Done()
		g.mu.Lock()
		g.refreshCtxErr = ctx.Err()
		g.mu.Unlock()
		return ctx.Err()
	}
	repo := map[string]any{}
	for _, m := range fakeRefresh.FindAllStringSubmatch(query, -1) {
		num, _ := strconv.Atoi(m[1])
		state := map[string]any{"mergeable": "UNKNOWN", "mergeStateStatus": "UNKNOWN"}
		if at := g.prs[num].resolveAt; at > 0 && asked >= at {
			state = map[string]any{"mergeable": "MERGEABLE", "mergeStateStatus": "BEHIND"}
		}
		repo["p"+m[1]] = state
	}
	return fill(resp, map[string]any{"repository": repo})
}

func fill(resp any, body map[string]any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, resp)
}

func fakeFetcher(g *fakeGitHub, workers int) *flockFetcher {
	return &flockFetcher{gql: g, owner: "acme", repo: "widgets", workers: workers, mergeBackoff: time.Millisecond, mergeBudget: time.Millisecond}
}

// releaseNewestFirst drives a gated fake: it waits until every live worker has
// a request in flight, then releases the one for the highest PR number, so
// responses arrive in the reverse of the order the PRs were asked for. It
// tracks the worker pool to know how many requests to wait for: a worker whose
// PR is finished takes the next unstarted PR, or exits when none is left.
func releaseNewestFirst(g *fakeGitHub, workers, prs int) (released []int) {
	live := min(workers, prs)
	unstarted := prs - live
	var waiting []fakeCall
	for live > 0 {
		for len(waiting) < live {
			waiting = append(waiting, <-g.calls)
		}
		pick := 0
		for i, c := range waiting {
			if c.pr > waiting[pick].pr {
				pick = i
			}
		}
		c := waiting[pick]
		waiting = append(waiting[:pick], waiting[pick+1:]...)
		if c.last {
			if unstarted == 0 {
				live--
			} else {
				unstarted--
			}
		}
		released = append(released, c.pr)
		close(c.release)
	}
	return released
}

func fakeFlock() (map[int]fakePR, []int) {
	prs := map[int]fakePR{}
	nums := []int{}
	for i := range 9 {
		num := 100 + i
		prs[num] = fakePR{checks: 1 + i%4*2} // 1, 3, 5 or 7 checks: one to four pages
		nums = append(nums, num)
	}
	return prs, nums
}

// The concurrent fetch must give what a one-at-a-time fetch gives, however the
// responses are ordered.
func TestFetchPRsConcurrentMatchesSerial(t *testing.T) {
	prs, nums := fakeFlock()

	serial, err := fakeFetcher(&fakeGitHub{prs: prs}, 1).fetchPRs(context.Background(), nums)
	if err != nil {
		t.Fatal(err)
	}
	if len(serial) != len(nums) || len(serial[3].Checks) != 7 || serial[3].Checks[6].Name != "check-103-06" {
		t.Fatalf("the serial fetch did not follow the pages: %+v", serial)
	}

	const workers = 3
	gated := &fakeGitHub{prs: prs, calls: make(chan fakeCall)}
	f := fakeFetcher(gated, workers)
	var progress [][2]int
	f.progress = func(done, total int) { progress = append(progress, [2]int{done, total}) }

	released := make(chan []int, 1)
	go func() { released <- releaseNewestFirst(gated, workers, len(nums)) }()
	concurrent, err := f.fetchPRs(context.Background(), nums)
	if err != nil {
		t.Fatal(err)
	}
	order := <-released

	if !reflect.DeepEqual(concurrent, serial) {
		t.Errorf("concurrent fetch differs from serial:\n got %+v\nwant %+v", concurrent, serial)
	}
	for i, pr := range concurrent {
		if pr.Number != nums[i] {
			t.Errorf("row %d is #%d, want #%d", i, pr.Number, nums[i])
		}
	}
	// The fake really did answer out of order: #102 before #100.
	if idx := func(n int) int { return indexOf(order, n) }; idx(102) > idx(100) {
		t.Errorf("responses were not released newest first: %v", order)
	}
	want := [][2]int{{0, 9}}
	for done := 1; done <= 9; done++ {
		want = append(want, [2]int{done, 9})
	}
	if !reflect.DeepEqual(progress, want) {
		t.Errorf("progress = %v, want %v", progress, want)
	}
}

func indexOf(s []int, v int) int {
	for i, x := range s {
		if x == v {
			return i
		}
	}
	return -1
}

// When two PRs fail, the error is the earlier PR's, even though the later one
// failed first; that is the error a one-at-a-time fetch reports.
func TestFetchPRsReportsEarliestFailure(t *testing.T) {
	prs := map[int]fakePR{100: {checks: 3}, 101: {fail: errors.New("boom 101")}, 102: {fail: errors.New("boom 102")}, 103: {checks: 1}}
	nums := []int{100, 101, 102}
	_, serialErr := fakeFetcher(&fakeGitHub{prs: prs}, 1).fetchPRs(context.Background(), nums)

	const workers = 3
	gated := &fakeGitHub{prs: prs, calls: make(chan fakeCall)}
	released := make(chan []int, 1)
	go func() { released <- releaseNewestFirst(gated, workers, len(nums)) }()
	got, err := fakeFetcher(gated, workers).fetchPRs(context.Background(), nums)
	order := <-released

	if err == nil || serialErr == nil || err.Error() != serialErr.Error() {
		t.Fatalf("concurrent error %v, serial error %v; want the same", err, serialErr)
	}
	if want := "fetch PRs in acme/widgets: boom 101"; err.Error() != want {
		t.Errorf("error = %q, want %q", err, want)
	}
	if got != nil {
		t.Errorf("rows returned beside an error: %+v", got)
	}
	if indexOf(order, 102) > indexOf(order, 101) {
		t.Errorf("#102 should have failed before #101: %v", order)
	}

	// No PR is started after a failure.
	one := &fakeGitHub{prs: prs}
	if _, err := fakeFetcher(one, 1).fetchPRs(context.Background(), []int{101, 103}); err == nil {
		t.Fatal("the failing fetch returned no error")
	}
	if !reflect.DeepEqual(one.asked, []int{101}) {
		t.Errorf("requests after a failure: asked for %v, want only #101", one.asked)
	}
}

// A merge state GitHub never computes must not hold the fetch: the refresh
// query in flight is cancelled when the budget runs out and the PR comes back
// still unknown. Without the bound this test does not return.
func TestMergeStateRefreshIsBounded(t *testing.T) {
	g := &fakeGitHub{prs: map[int]fakePR{7: {checks: 1, unknown: true}, 8: {checks: 1}}, blockRefresh: true}
	prs, err := fakeFetcher(g, 2).fetchPRs(context.Background(), []int{7, 8})
	if err != nil {
		t.Fatal(err)
	}
	if prs[0].MergeStateStatus != "UNKNOWN" || prs[0].Mergeable != "UNKNOWN" {
		t.Errorf("#7 merge state = %s/%s, want it left UNKNOWN", prs[0].Mergeable, prs[0].MergeStateStatus)
	}
	if prs[1].MergeStateStatus != "CLEAN" {
		t.Errorf("#8 merge state = %s, want CLEAN", prs[1].MergeStateStatus)
	}
	if !errors.Is(g.refreshCtxErr, context.Canceled) || g.refreshes != 1 {
		t.Errorf("refresh query: %d asked, ended with %v; want one, cancelled", g.refreshes, g.refreshCtxErr)
	}
}

func TestMergeStateRefreshFillsInLateState(t *testing.T) {
	g := &fakeGitHub{prs: map[int]fakePR{7: {checks: 3, unknown: true, resolveAt: 2}, 8: {checks: 1}}}
	f := fakeFetcher(g, 2)
	f.mergeBudget = time.Minute // the refresh ends by resolving, not by the budget
	prs, err := f.fetchPRs(context.Background(), []int{7, 8})
	if err != nil {
		t.Fatal(err)
	}
	if prs[0].MergeStateStatus != "BEHIND" || prs[0].Mergeable != "MERGEABLE" {
		t.Errorf("#7 merge state = %s/%s, want MERGEABLE/BEHIND from the second refresh", prs[0].Mergeable, prs[0].MergeStateStatus)
	}
	if g.refreshes != 2 {
		t.Errorf("%d refresh queries, want 2", g.refreshes)
	}
}

func TestAsRateLimit(t *testing.T) {
	secondary := &api.HTTPError{StatusCode: 403, Message: "You have exceeded a secondary rate limit.", Headers: http.Header{"Retry-After": {"60"}}}
	for name, tt := range map[string]struct {
		err     error
		limited bool
		want    string
	}{
		"secondary limit": {secondary, true, "GitHub rate limit reached, not retrying (GitHub asks to wait 60s): "},
		"429":             {&api.HTTPError{StatusCode: 429, Headers: http.Header{}}, true, "GitHub rate limit reached, not retrying: "},
		"graphql primary": {&api.GraphQLError{Errors: []api.GraphQLErrorItem{{Type: "RATE_LIMITED", Message: "API rate limit exceeded"}}}, true, "GitHub rate limit reached, not retrying: "},
		"plain 403":       {&api.HTTPError{StatusCode: 403, Message: "Resource not accessible", Headers: http.Header{}}, false, ""},
		"not found":       {&api.GraphQLError{Errors: []api.GraphQLErrorItem{{Type: "NOT_FOUND"}}}, false, ""},
		"other":           {errors.New("dial tcp: timeout"), false, ""},
	} {
		got := asRateLimit(fmt.Errorf("wrapped: %w", tt.err))
		var rl *RateLimitError
		if errors.As(got, &rl) != tt.limited {
			t.Errorf("%s: rate limited = %v, want %v", name, !tt.limited, tt.limited)
			continue
		}
		if tt.limited && !strings.HasPrefix(got.Error(), tt.want) {
			t.Errorf("%s: %q, want prefix %q", name, got, tt.want)
		}
	}
	if asRateLimit(nil) != nil {
		t.Error("nil error became a rate limit")
	}
}

// A rate-limited request ends the fetch with that error; nothing is retried.
func TestFetchPRsSurfacesRateLimit(t *testing.T) {
	limit := &api.HTTPError{StatusCode: 403, Message: "You have exceeded a secondary rate limit.", Headers: http.Header{"Retry-After": {"60"}}}
	g := &fakeGitHub{prs: map[int]fakePR{7: {checks: 1, fail: limit}}}
	_, err := fakeFetcher(g, 2).fetchPRs(context.Background(), []int{7})
	var rl *RateLimitError
	if !errors.As(err, &rl) || rl.RetryAfter != "60" {
		t.Fatalf("error = %v, want a rate-limit error with Retry-After 60", err)
	}
	if !strings.Contains(err.Error(), "GitHub rate limit reached, not retrying (GitHub asks to wait 60s)") {
		t.Errorf("error does not say what happened: %q", err)
	}
}
