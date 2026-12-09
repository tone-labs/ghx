package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cli/go-gh/v2/pkg/api"

	"github.com/tone-labs/ghx/internal/config"
	"github.com/tone-labs/ghx/internal/flock"
	"github.com/tone-labs/ghx/internal/model"
	"github.com/tone-labs/ghx/internal/provider/flockfake"
)

func testFlock(g *flockfake.GitHub, scope Scope) *Flock {
	w := NewFlockWith(g, "acme", "widgets", scope)
	w.f.mergeBackoff, w.f.mergeBudget = time.Millisecond, 20*time.Millisecond
	w.now = func() time.Time { return testNow } // no PR ages unless a test moves the clock
	return w
}

func snapshot(t *testing.T, w *Flock) []model.OpenPR {
	t.Helper()
	prs, _, err := w.Snapshot(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return prs
}

// cost runs one Snapshot and returns the PRs with what it sent.
func cost(t *testing.T, w *Flock) (prs []model.OpenPR, queries, full int) {
	t.Helper()
	before := w.Stats()
	prs = snapshot(t, w)
	after := w.Stats()
	return prs, after.Queries - before.Queries, after.Fetched - before.Fetched
}

// wantFresh fails unless prs is what a Flock that has fetched nothing before
// reads from g now: every PR in full.
func wantFresh(t *testing.T, g *flockfake.GitHub, scope Scope, prs []model.OpenPR) {
	t.Helper()
	fresh := snapshot(t, testFlock(g, scope))
	if !reflect.DeepEqual(prs, fresh) {
		t.Errorf("the incremental snapshot differs from a full fetch:\n got %+v\nwant %+v", prs, fresh)
	}
}

func manyChecks(n int) []flockfake.Check {
	checks := make([]flockfake.Check, n)
	for i := range checks {
		checks[i] = flockfake.Check{Name: fmt.Sprintf("check-%03d", i), Status: "COMPLETED", Conclusion: "SUCCESS", Required: i < 5}
	}
	return checks
}

// The cost of a poll: a flock of 20 PRs with 115 checks each is 41 queries to
// read in full, one query when nothing changed, and one PR's worth more when
// one PR changed.
func TestSnapshotCostFollowsWhatChanged(t *testing.T) {
	g := flockfake.New()
	for n := 1; n <= 20; n++ {
		g.Add(flockfake.PR{Number: n, Checks: manyChecks(115)})
	}
	w := testFlock(g, Scope{})

	steps := []struct {
		name          string
		change        func()
		queries, full int
	}{
		{"first read", func() {}, 1 + 20*2, 20},
		{"nothing changed", func() {}, 1, 0},
		{"one PR's check failed", func() {
			g.Edit(7, func(pr *flockfake.PR) { pr.Checks[110].Conclusion = "FAILURE" })
		}, 1 + 2, 1},
		{"one PR was commented on", func() {
			g.Edit(9, func(pr *flockfake.PR) { pr.UpdatedAt = "2026-01-02T00:00:00Z" })
		}, 1 + 1, 1},
		{"one PR's merge state moved", func() {
			g.Edit(3, func(pr *flockfake.PR) { pr.MergeState = "BEHIND" })
		}, 1, 0},
		{"nothing changed again", func() {}, 1, 0},
	}
	for _, s := range steps {
		s.change()
		prs, queries, full := cost(t, w)
		t.Logf("%-28s %2d queries, %2d PRs fetched", s.name, queries, full)
		if queries != s.queries || full != s.full {
			t.Errorf("%s: %d queries and %d full fetches, want %d and %d", s.name, queries, full, s.queries, s.full)
		}
		if len(prs) != 20 {
			t.Fatalf("%s: %d PRs, want 20", s.name, len(prs))
		}
		wantFresh(t, g, Scope{}, prs)
	}
	if g.Queries() < 41 {
		t.Errorf("the fake saw %d queries; the snapshots never reached it", g.Queries())
	}
}

var (
	testNow = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	testCfg = config.Repo{HoldLabels: []string{"hold"}}
)

func eventsBetween(prev, cur []model.OpenPR) []string {
	var out []string
	for _, e := range flock.Diff(flock.Build("acme/widgets", prev, testCfg, testNow), flock.Build("acme/widgets", cur, testCfg, testNow), nil) {
		out = append(out, strings.TrimSpace(fmt.Sprintf("#%d %s %s>%s", e.Number, e.Event, e.From, e.To)))
	}
	return out
}

// Every input of a flock row is in the signature: when it alone changes on one
// PR (updatedAt held still), that PR and no other is fetched again, the
// snapshot is what a full fetch gives, and the watcher's transition follows.
// With an input missing from the signature its case fetches nothing and fails
// here. The merge state is the one input the listing carries whole, so it
// costs no fetch.
func TestSnapshotSeesEveryRowInputChange(t *testing.T) {
	base := func() *flockfake.GitHub {
		g := flockfake.New()
		for n := 1; n <= 3; n++ {
			g.Add(flockfake.PR{Number: n, ReviewDecision: "APPROVED", Checks: []flockfake.Check{
				{Name: "build", Status: "COMPLETED", Conclusion: "SUCCESS", Required: true},
			}})
		}
		return g
	}
	type step struct {
		change func(*flockfake.PR)
		full   int
		events []string
	}
	queued := func(state string) func(*flockfake.PR) {
		return func(pr *flockfake.PR) { pr.Queue = &flockfake.Queue{Position: 1, State: state} }
	}
	stacked := func(below string) func(*flockfake.PR) {
		return func(pr *flockfake.PR) {
			pr.Stack = &flockfake.Stack{Number: 1, Position: 2, Entries: []flockfake.StackEntry{{Position: 1, Number: 90, State: below}, {Position: 2, Number: 2, State: "OPEN"}}}
		}
	}
	cases := map[string][]step{
		"head commit": {
			{func(pr *flockfake.PR) { pr.Head = "pushed" }, 1, nil},
		},
		"checks": {
			{func(pr *flockfake.PR) { pr.Checks[0].Status = "IN_PROGRESS" }, 1, []string{"#2 next queueable>wait-ci"}},
			{func(pr *flockfake.PR) { pr.Checks[0].Status, pr.Checks[0].Conclusion = "COMPLETED", "FAILURE" }, 1, []string{"#2 checks >fail", "#2 next wait-ci>fix-ci"}},
		},
		"a check within one rollup state": {
			{func(pr *flockfake.PR) {
				pr.Checks = append(pr.Checks, flockfake.Check{Name: "lint", Status: "COMPLETED", Conclusion: "FAILURE"}, flockfake.Check{Name: "test", Status: "QUEUED", Required: true})
			}, 1, []string{"#2 next queueable>wait-ci"}},
			// The rollup stays FAILURE; only the counts move.
			{func(pr *flockfake.PR) { pr.Checks[2].Status, pr.Checks[2].Conclusion = "COMPLETED", "SUCCESS" }, 1, []string{"#2 checks >pass", "#2 next wait-ci>queueable"}},
		},
		"review decision": {
			{func(pr *flockfake.PR) { pr.ReviewDecision = "CHANGES_REQUESTED" }, 1, []string{"#2 review APPROVED>CHANGES_REQUESTED", "#2 next queueable>needs-review"}},
		},
		"draft": {
			{func(pr *flockfake.PR) { pr.Draft = true }, 1, []string{"#2 next queueable>draft"}},
		},
		"merge queue": {
			{queued("QUEUED"), 1, []string{"#2 next queueable>in-queue"}},
			{func(pr *flockfake.PR) { pr.Queue.Position = 2 }, 1, nil},
			{queued("UNMERGEABLE"), 1, []string{"#2 unmergeable >", "#2 next in-queue>needs-rebase"}},
			{func(pr *flockfake.PR) { pr.Queue = nil }, 1, []string{"#2 dequeued >", "#2 next needs-rebase>queueable"}},
		},
		"auto-merge": {
			{func(pr *flockfake.PR) { pr.AutoMerge = true }, 1, []string{"#2 next queueable>in-queue"}},
		},
		"labels": {
			{func(pr *flockfake.PR) { pr.Labels = []string{"hold"} }, 1, []string{"#2 next queueable>held"}},
		},
		"requested reviewers": {
			{func(pr *flockfake.PR) { pr.Reviewers = []string{"bob"} }, 1, nil},
			{func(pr *flockfake.PR) { pr.Reviewers = []string{"carol"} }, 1, nil},
		},
		"review threads": {
			{func(pr *flockfake.PR) { pr.Threads = []flockfake.Thread{{Author: "bob"}} }, 1, []string{"#2 next queueable>answer-threads"}},
			{func(pr *flockfake.PR) { pr.Threads[0].Resolved = true }, 1, []string{"#2 next answer-threads>queueable"}},
		},
		"stack": {
			{stacked("OPEN"), 1, []string{"#2 next queueable>wait-stack"}},
			{stacked("MERGED"), 1, []string{"#2 next wait-stack>queueable"}},
		},
		"base branch": {
			{func(pr *flockfake.PR) { pr.Base = "release" }, 1, nil},
		},
		// The checks belong to a head and a base: the counts holding still
		// does not make the old checks those of a new head or base.
		"head commit whose checks count the same": {
			{func(pr *flockfake.PR) { pr.Head, pr.Checks[0].Name = "pushed", "build-again" }, 1, nil},
		},
		"base branch that requires other checks": {
			{func(pr *flockfake.PR) { pr.Base, pr.Checks[0].Required = "release", false }, 1, nil},
		},
		"rollup state alone": {
			{func(pr *flockfake.PR) { pr.RollupState = "EXPECTED" }, 1, nil},
		},
		"check total alone": {
			{func(pr *flockfake.PR) { pr.ChecksTotal = 5 }, 1, nil},
		},
		"thread total alone": {
			{func(pr *flockfake.PR) { pr.Threads = []flockfake.Thread{{Resolved: true, Author: "bob"}} }, 1, nil},
		},
		"updatedAt": {
			{func(pr *flockfake.PR) { pr.UpdatedAt, pr.Title = "2026-02-02T00:00:00Z", "Renamed" }, 1, nil},
		},
		"merge state": {
			{func(pr *flockfake.PR) { pr.Mergeable = "CONFLICTING" }, 0, []string{"#2 next queueable>needs-rebase"}},
			{func(pr *flockfake.PR) { pr.Mergeable, pr.MergeState = "MERGEABLE", "BLOCKED" }, 0, []string{"#2 next needs-rebase>wait-ci"}},
			{func(pr *flockfake.PR) { pr.Mergeable, pr.MergeState = "CONFLICTING", "DIRTY" }, 0, []string{"#2 next wait-ci>needs-rebase"}},
		},
	}
	for name, steps := range cases {
		t.Run(name, func(t *testing.T) {
			g := base()
			w := testFlock(g, Scope{})
			prev := snapshot(t, w)
			for i, s := range steps {
				g.Edit(2, s.change)
				asked := g.Count(flockfake.KindDetail)
				cur, _, full := cost(t, w)
				if full != s.full || g.Count(flockfake.KindDetail)-asked != s.full {
					t.Errorf("step %d: %d full fetches (%d detail queries), want %d", i, full, g.Count(flockfake.KindDetail)-asked, s.full)
				}
				wantFresh(t, g, Scope{}, cur)
				if got := eventsBetween(prev, cur); !reflect.DeepEqual(got, s.events) {
					t.Errorf("step %d: events %q, want %q", i, got, s.events)
				}
				prev = cur
			}
			// Settled: the signature stored after a fetch is the listing's.
			if _, queries, full := cost(t, w); queries != 1 || full != 0 {
				t.Errorf("a quiet poll after the changes cost %d queries and %d full fetches, want 1 and 0", queries, full)
			}
		})
	}
}

// A new PR is fetched and reported opened; a PR that merged leaves the search
// and its state is there to ask for.
func TestSnapshotSeesOpenedAndMergedPRs(t *testing.T) {
	g := flockfake.New(flockfake.PR{Number: 1}, flockfake.PR{Number: 2})
	w := testFlock(g, Scope{})
	prev := snapshot(t, w)

	g.Add(flockfake.PR{Number: 3})
	g.Edit(1, func(pr *flockfake.PR) { pr.State = "MERGED" })
	cur, queries, full := cost(t, w)
	if queries != 2 || full != 1 {
		t.Errorf("%d queries and %d full fetches, want the listing and #3 alone", queries, full)
	}
	if len(cur) != 2 || cur[0].Number != 3 || cur[1].Number != 2 {
		t.Fatalf("snapshot = %+v, want #3 and #2", cur)
	}
	gone, err := w.States(context.Background(), []int{1})
	if err != nil || gone[1] != "MERGED" {
		t.Fatalf("states = %v, %v; want #1 MERGED", gone, err)
	}
	rows := func(prs []model.OpenPR) []flock.Row { return flock.Build("acme/widgets", prs, testCfg, testNow) }
	var got []string
	for _, e := range flock.Diff(rows(prev), rows(cur), gone) {
		got = append(got, fmt.Sprintf("#%d %s", e.Number, e.Event))
	}
	if want := []string{"#1 merged", "#3 opened"}; !reflect.DeepEqual(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}
	if w.Stats().Queries != g.Queries() {
		t.Errorf("stats count %d queries, the fake saw %d", w.Stats().Queries, g.Queries())
	}
}

// PRs named by number are the whole scope: one listing query names them, the
// others are never asked about, and one that closes is seen as closed.
func TestSnapshotByNumber(t *testing.T) {
	g := flockfake.New(flockfake.PR{Number: 1}, flockfake.PR{Number: 2}, flockfake.PR{Number: 3}, flockfake.PR{Number: 4, State: "CLOSED"})
	scope := Scope{Author: "@me", Numbers: []int{3, 4, 1}}
	w := testFlock(g, scope)
	prs, queries, full := cost(t, w)
	if queries != 1+3 || full != 3 || g.Count(flockfake.KindList) != 1 {
		t.Errorf("%d queries (%d listings) and %d full fetches, want one listing and three PRs", queries, g.Count(flockfake.KindList), full)
	}
	if len(prs) != 3 || prs[0].Number != 3 || prs[1].Number != 4 || prs[2].Number != 1 || prs[1].State != "CLOSED" {
		t.Fatalf("snapshot = %+v, want #3, closed #4, #1 in that order", prs)
	}

	g.Edit(2, func(pr *flockfake.PR) { pr.Draft = true }) // not in scope
	g.Edit(3, func(pr *flockfake.PR) { pr.State = "MERGED" })
	prs, queries, full = cost(t, w)
	if queries != 2 || full != 1 || prs[0].State != "MERGED" {
		t.Errorf("after #3 merged: %d queries, %d full fetches, #3 %s; want 2, 1, MERGED", queries, full, prs[0].State)
	}
	wantFresh(t, g, scope, prs)
	if _, queries, full = cost(t, w); queries != 1 || full != 0 {
		t.Errorf("a quiet poll with closed PRs in scope cost %d queries and %d full fetches, want 1 and 0", queries, full)
	}

	_, _, err := testFlock(g, Scope{Numbers: []int{1, 99}}).Snapshot(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "99") {
		t.Errorf("a number that is no PR: err = %v, want one naming #99", err)
	}
}

// A listing longer than one page is read to the end.
func TestSnapshotFollowsListingPages(t *testing.T) {
	g := flockfake.New()
	for n := 1; n <= 2*lightPage+7; n++ {
		g.Add(flockfake.PR{Number: n})
	}
	prs, matched, err := testFlock(g, Scope{}).Snapshot(context.Background(), nil)
	if err != nil || len(prs) != 2*lightPage+7 || matched != len(prs) || g.Count(flockfake.KindList) != 3 {
		t.Errorf("%d PRs of %d matched in %d listing queries, err %v; want all of them in 3", len(prs), matched, g.Count(flockfake.KindList), err)
	}

	byNumber := make([]int, 0, lightPage+1)
	for n := 1; n <= lightPage+1; n++ {
		byNumber = append(byNumber, n)
	}
	g = flockfake.New()
	for _, n := range byNumber {
		g.Add(flockfake.PR{Number: n})
	}
	prs, _, err = testFlock(g, Scope{Numbers: byNumber}).Snapshot(context.Background(), nil)
	if err != nil || len(prs) != len(byNumber) || g.Count(flockfake.KindList) != 2 {
		t.Errorf("by number: %d PRs in %d listing queries, err %v; want %d in 2", len(prs), g.Count(flockfake.KindList), err, len(byNumber))
	}
}

// A snapshot that fails remembers nothing, so the change that made it fetch is
// fetched again and seen by the next one; a rate limit comes back as one.
func TestSnapshotFailureDoesNotSwallowAChange(t *testing.T) {
	g := flockfake.New(flockfake.PR{Number: 1}, flockfake.PR{Number: 2})
	w := testFlock(g, Scope{})
	snapshot(t, w)

	g.Edit(1, func(pr *flockfake.PR) { pr.Draft = true })
	g.Edit(2, func(pr *flockfake.PR) { pr.Draft = true })
	limit := &api.HTTPError{StatusCode: 403, Message: "You have exceeded a secondary rate limit.", Headers: http.Header{"Retry-After": {"60"}}}
	g.Fail = func(kind string, n int) error {
		if kind == flockfake.KindDetail && n == 4 { // the second PR of this snapshot
			return limit
		}
		return nil
	}
	_, _, err := w.Snapshot(context.Background(), nil)
	var rl *RateLimitError
	if !errors.As(err, &rl) || rl.RetryAfter != "60" {
		t.Fatalf("err = %v, want the rate limit with its Retry-After", err)
	}

	g.Fail = nil
	prs, _, full := cost(t, w)
	if full != 2 || !prs[0].IsDraft || !prs[1].IsDraft {
		t.Errorf("after the failure: %d full fetches, drafts %v %v; want both PRs fetched again and draft", full, prs[0].IsDraft, prs[1].IsDraft)
	}
}

// Checks are asked for again only when the check counts, the head or the base
// moved. When they move between the listing and the detail query, the detail
// response shows it and the checks are fetched after all.
func TestSnapshotReusesChecksOnlyWhileTheirKeyHolds(t *testing.T) {
	g := flockfake.New(flockfake.PR{Number: 1, Checks: manyChecks(115)})
	w := testFlock(g, Scope{})
	snapshot(t, w)

	g.Edit(1, func(pr *flockfake.PR) { pr.UpdatedAt = "2026-01-02T00:00:00Z" })
	prs, queries, _ := cost(t, w)
	if queries != 2 || g.Count(flockfake.KindChecks) != 1 || len(prs[0].Checks) != 115 {
		t.Errorf("a comment cost %d queries (%d check pages so far) and left %d checks; want 2, 1, 115", queries, g.Count(flockfake.KindChecks), len(prs[0].Checks))
	}

	g.Edit(1, func(pr *flockfake.PR) { pr.UpdatedAt = "2026-01-03T00:00:00Z" })
	g.Fail = func(kind string, _ int) error {
		if kind == flockfake.KindDetail { // lands after the listing, before the detail answer
			g.Edit(1, func(pr *flockfake.PR) { pr.Checks[3].Conclusion = "FAILURE" })
		}
		return nil
	}
	prs, queries, _ = cost(t, w)
	g.Fail = nil
	if queries != 1+1+2 {
		t.Errorf("a check that moved under the fetch cost %d queries, want the listing, the PR and two pages of checks", queries)
	}
	wantFresh(t, g, Scope{}, prs)
	if _, queries, full := cost(t, w); queries != 1 || full != 0 {
		t.Errorf("the next quiet poll cost %d queries and %d full fetches, want 1 and 0", queries, full)
	}
}

// An unchanged PR whose merge state GitHub has not computed is asked about by
// the refresh, not fetched again.
func TestSnapshotRefreshesUnknownMergeStateWithoutAFetch(t *testing.T) {
	g := flockfake.New(flockfake.PR{Number: 1}, flockfake.PR{Number: 2})
	w := testFlock(g, Scope{})
	snapshot(t, w)

	g.Edit(1, func(pr *flockfake.PR) { pr.Mergeable, pr.MergeState = "UNKNOWN", "UNKNOWN" })
	g.Fail = func(kind string, _ int) error {
		if kind == flockfake.KindMerge { // GitHub has computed it by the time the refresh asks
			g.Edit(1, func(pr *flockfake.PR) { pr.Mergeable, pr.MergeState = "MERGEABLE", "BEHIND" })
		}
		return nil
	}
	prs, queries, full := cost(t, w)
	if full != 0 || queries != 2 || g.Count(flockfake.KindMerge) != 1 {
		t.Errorf("%d queries (%d refreshes) and %d full fetches, want the listing and one refresh", queries, g.Count(flockfake.KindMerge), full)
	}
	if prs[0].Number != 2 || prs[1].MergeStateStatus != "BEHIND" || prs[1].Mergeable != "MERGEABLE" {
		t.Errorf("#1 merge state = %s/%s, want the refreshed MERGEABLE/BEHIND", prs[1].Mergeable, prs[1].MergeStateStatus)
	}
}

// A change that leaves the signature as it was is not seen at once, and is
// seen once the PR's last full fetch is MaxAge old: the row is stale until
// then and right after.
func TestSnapshotMaxAgeBoundsWhatTheSignatureMisses(t *testing.T) {
	for name, tt := range map[string]struct {
		pr          flockfake.PR
		change      func(*flockfake.PR)
		cfg         config.Repo
		stale, want string
	}{
		"a required and an optional check swap states": {
			pr: flockfake.PR{Number: 1, ReviewDecision: "APPROVED", Checks: []flockfake.Check{
				{Name: "build", Status: "COMPLETED", Conclusion: "FAILURE", Required: true},
				{Name: "lint", Status: "COMPLETED", Conclusion: "SUCCESS"},
			}},
			change: func(pr *flockfake.PR) { pr.Checks[0].Conclusion, pr.Checks[1].Conclusion = "SUCCESS", "FAILURE" },
			stale:  flock.NextFixCI, want: flock.NextQueueable,
		},
		"branch protection starts requiring a pending check": {
			pr: flockfake.PR{Number: 1, ReviewDecision: "APPROVED", Checks: []flockfake.Check{
				{Name: "build", Status: "COMPLETED", Conclusion: "SUCCESS", Required: true},
				{Name: "e2e", Status: "IN_PROGRESS"},
			}},
			change: func(pr *flockfake.PR) { pr.Checks[1].Required = true },
			stale:  flock.NextQueueable, want: flock.NextWaitCI,
		},
		"two threads swap resolved and unresolved": {
			pr: flockfake.PR{Number: 1, ReviewDecision: "APPROVED", Threads: []flockfake.Thread{
				{Author: "bob", Resolved: true}, {Author: "carol"},
			}},
			change: func(pr *flockfake.PR) { pr.Threads[0].Resolved, pr.Threads[1].Resolved = false, true },
			cfg:    config.Repo{BlockingThreadAuthors: []string{"bob"}},
			stale:  flock.NextQueueable, want: flock.NextAnswerThreads,
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := flockfake.New(tt.pr)
			w := testFlock(g, Scope{})
			clock := testNow
			w.now = func() time.Time { return clock }
			next := func(prs []model.OpenPR) string { return flock.BuildRow("acme/widgets", prs[0], tt.cfg, testNow).Next }
			if got := next(snapshot(t, w)); got != tt.stale {
				t.Fatalf("before the change next = %s, want %s", got, tt.stale)
			}

			g.Edit(1, tt.change)
			clock = testNow.Add(DefaultMaxAge - time.Second)
			prs, queries, fetched := cost(t, w)
			if queries != 1 || fetched != 0 || next(prs) != tt.stale {
				t.Errorf("inside the max age: %d queries, %d fetched, next %s; want the listing alone and the stale %s", queries, fetched, next(prs), tt.stale)
			}

			// A fetch that reuses the checks is not a full fetch: a comment on
			// the PR on the way does not put the max age off.
			if len(tt.pr.Checks) > 0 {
				g.Edit(1, func(pr *flockfake.PR) { pr.UpdatedAt = "2026-03-03T00:00:00Z" })
				if prs, _, fetched = cost(t, w); fetched != 1 || next(prs) != tt.stale {
					t.Errorf("a comment inside the max age: %d fetched, next %s; want the PR fetched with its old checks and the stale %s", fetched, next(prs), tt.stale)
				}
			}

			clock = testNow.Add(DefaultMaxAge)
			prs, _, fetched = cost(t, w)
			if fetched != 1 || next(prs) != tt.want {
				t.Errorf("at the max age: %d fetched, next %s; want the PR fetched and %s", fetched, next(prs), tt.want)
			}
			wantFresh(t, g, Scope{}, prs)

			clock = testNow.Add(2*DefaultMaxAge - time.Second) // the age runs from that fetch
			if _, _, fetched = cost(t, w); fetched != 0 {
				t.Errorf("%d fetched a second short of the next max age, want none", fetched)
			}
		})
	}
}

// The first read spreads the PRs' ages, so a quiet flock of 20 polled every
// minute with a max age of ten fetches two PRs a poll, not twenty every tenth;
// with no max age it fetches none.
func TestSnapshotMaxAgeSpreadsTheFlock(t *testing.T) {
	g := flockfake.New()
	for n := 1; n <= 20; n++ {
		g.Add(flockfake.PR{Number: n, Checks: manyChecks(115)})
	}
	w := testFlock(g, Scope{})
	clock := testNow
	w.now = func() time.Time { return clock }
	snapshot(t, w)
	for poll := 1; poll <= 25; poll++ {
		clock = clock.Add(time.Minute)
		_, queries, fetched := cost(t, w)
		if queries != 1+2*2 || fetched != 2 {
			t.Fatalf("poll %d: %d queries and %d PRs fetched, want 5 and 2", poll, queries, fetched)
		}
	}

	w = testFlock(g, Scope{})
	w.MaxAge = 0
	w.now = func() time.Time { return clock }
	snapshot(t, w)
	clock = clock.Add(24 * time.Hour)
	if _, queries, fetched := cost(t, w); queries != 1 || fetched != 0 {
		t.Errorf("with no max age: %d queries and %d PRs fetched a day later, want 1 and 0", queries, fetched)
	}
}

// Just after a push GitHub can report the new head before its commit list has
// it, and the head then has no commit date. Such a PR is not remembered, so
// the next poll fetches it again and gets the date.
func TestSnapshotRefetchesAHeadWithNoCommitDate(t *testing.T) {
	g := flockfake.New(flockfake.PR{Number: 1, LaggingCommit: true}, flockfake.PR{Number: 2})
	w := testFlock(g, Scope{})
	prs := snapshot(t, w)
	if prs[1].Number != 1 || prs[1].HeadCommittedAt != "" {
		t.Fatalf("#1 head commit date = %q, want none while the commit list lags", prs[1].HeadCommittedAt)
	}
	if _, _, fetched := cost(t, w); fetched != 1 {
		t.Errorf("%d PRs fetched while #1 has no head commit date, want #1 again", fetched)
	}
	g.Edit(1, func(pr *flockfake.PR) { pr.LaggingCommit = false })
	prs, _, fetched := cost(t, w)
	if fetched != 1 || prs[1].HeadCommittedAt == "" {
		t.Errorf("%d fetched, head commit date %q; want #1 fetched with its date", fetched, prs[1].HeadCommittedAt)
	}
	if _, _, fetched := cost(t, w); fetched != 0 {
		t.Errorf("%d fetched once the date is known, want none", fetched)
	}
}

// A states query that fails is an error, never an empty answer.
func TestStatesFailureIsAnError(t *testing.T) {
	g := flockfake.New(flockfake.PR{Number: 1, State: "MERGED"})
	g.Fail = func(kind string, _ int) error {
		if kind == flockfake.KindStates {
			return errors.New("boom")
		}
		return nil
	}
	states, err := testFlock(g, Scope{}).States(context.Background(), []int{1})
	if err == nil || states != nil {
		t.Errorf("states = %v, %v; want no states and the error", states, err)
	}
}
