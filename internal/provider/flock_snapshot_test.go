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
		"updatedAt": {
			{func(pr *flockfake.PR) { pr.UpdatedAt, pr.Title = "2026-02-02T00:00:00Z", "Renamed" }, 1, nil},
		},
		"merge state": {
			{func(pr *flockfake.PR) { pr.MergeState = "BLOCKED" }, 0, []string{"#2 next queueable>wait-ci"}},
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
