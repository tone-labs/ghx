package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cli/go-gh/v2/pkg/api"
	"github.com/spf13/cobra"

	"github.com/tone-labs/ghx/internal/flock"
	"github.com/tone-labs/ghx/internal/ghclient"
	"github.com/tone-labs/ghx/internal/provider"
	"github.com/tone-labs/ghx/internal/provider/flockfake"
)

// fakeFlockSource is a real flockSource reading from a fake GitHub.
func fakeFlockSource(g *flockfake.GitHub, scope provider.Scope) *flockSource {
	src := &flockSource{client: &ghclient.Client{Owner: "acme", Repo: "widgets"}, warn: io.Discard, stats: true, named: len(scope.Numbers) > 0}
	src.read(provider.NewFlockWith(g, "acme", "widgets", scope))
	return src
}

// script runs the nth function of steps just before the watch's nth listing
// query (counting from 1), which is the start of its nth poll, the baseline
// included. A step may edit the PRs or return the error the listing fails
// with; past the last step every listing is quiet.
func script(g *flockfake.GitHub, steps ...func() error) {
	g.Fail = func(kind string, n int) error {
		if kind == flockfake.KindList && n <= len(steps) && steps[n-1] != nil {
			return steps[n-1]()
		}
		return nil
	}
}

func edit(g *flockfake.GitHub, num int, change func(*flockfake.PR)) func() error {
	return func() error { g.Edit(num, change); return nil }
}

func secondaryLimit() error {
	return &api.HTTPError{StatusCode: 403, Message: "You have exceeded a secondary rate limit.", Headers: http.Header{}}
}

// deadline bounds a watch that is expected to end on its own, so that a
// change it misses fails the test instead of hanging it.
func deadline(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func collect(got *[]string) func(flock.Event) error {
	return func(e flock.Event) error {
		*got = append(*got, strings.TrimSpace(fmt.Sprintf("#%d %s %s>%s", e.Number, e.Event, e.From, e.To)))
		return nil
	}
}

// The whole watch over a fake GitHub: a quiet poll costs one query, a changed
// PR is the only one fetched, and each transition is printed.
func TestWatchFetchesOnlyWhatChanged(t *testing.T) {
	pending := []flockfake.Check{{Name: "build", Status: "IN_PROGRESS", Required: true}}
	g := flockfake.New(
		flockfake.PR{Number: 1, ReviewDecision: "APPROVED", Checks: pending},
		flockfake.PR{Number: 2, ReviewDecision: "REVIEW_REQUIRED"},
		flockfake.PR{Number: 3, ReviewDecision: "APPROVED"},
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	script(g,
		nil, // baseline
		nil, // poll 1: quiet
		edit(g, 1, func(pr *flockfake.PR) { pr.Checks[0].Status, pr.Checks[0].Conclusion = "COMPLETED", "SUCCESS" }),
		edit(g, 2, func(pr *flockfake.PR) { pr.ReviewDecision = "APPROVED" }),
		edit(g, 3, func(pr *flockfake.PR) { pr.Queue = &flockfake.Queue{Position: 1, State: "QUEUED"} }),
		func() error {
			g.Add(flockfake.PR{Number: 4, Draft: true})
			g.Edit(3, func(pr *flockfake.PR) { pr.State = "MERGED" })
			return nil
		},
		func() error { cancel(); return nil },
	)
	var (
		got  []string
		errw bytes.Buffer
	)
	if err := watch(ctx, fakeFlockSource(g, provider.Scope{}), time.Millisecond, false, collect(&got), &errw); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"#1 checks >pass", "#1 next wait-ci>queueable",
		"#2 review REVIEW_REQUIRED>APPROVED", "#2 next needs-review>queueable",
		"#3 next queueable>in-queue",
		"#3 merged in-queue>", "#4 opened >draft",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("events = %q\nwant     %q", got, want)
	}
	wantStats := []string{
		"ghx: baseline: 4 GraphQL queries, 3 PRs fetched",
		"ghx: poll 1: 1 GraphQL query, 0 PRs fetched",
		"ghx: poll 2: 2 GraphQL queries, 1 PR fetched",
		"ghx: poll 3: 2 GraphQL queries, 1 PR fetched",
		"ghx: poll 4: 2 GraphQL queries, 1 PR fetched",
		"ghx: poll 5: 3 GraphQL queries, 1 PR fetched", // the listing, #4, and the state of #3
	}
	lines := strings.Split(strings.TrimSpace(errw.String()), "\n")
	if len(lines) < len(wantStats) || !reflect.DeepEqual(lines[:len(wantStats)], wantStats) {
		t.Errorf("stats =\n%s\nwant\n%s", errw.String(), strings.Join(wantStats, "\n"))
	}
}

// Watching PRs by number asks about those and no others.
func TestWatchByNumber(t *testing.T) {
	g := flockfake.New(flockfake.PR{Number: 1}, flockfake.PR{Number: 2}, flockfake.PR{Number: 3})
	script(g,
		nil,
		edit(g, 2, func(pr *flockfake.PR) { pr.Draft = true }), // not watched
		edit(g, 3, func(pr *flockfake.PR) { pr.Draft = true }),
	)
	var (
		got  []string
		errw bytes.Buffer
	)
	if err := watch(deadline(t), fakeFlockSource(g, provider.Scope{Numbers: []int{3, 1}}), time.Millisecond, true, collect(&got), &errw); err != nil {
		t.Fatal(err)
	}
	if want := []string{"#3 next queueable>draft"}; !reflect.DeepEqual(got, want) {
		t.Errorf("events = %q, want %q", got, want)
	}
	want := "ghx: baseline: 3 GraphQL queries, 2 PRs fetched\n" +
		"ghx: poll 1: 1 GraphQL query, 0 PRs fetched\n" +
		"ghx: poll 2: 2 GraphQL queries, 1 PR fetched\n"
	if errw.String() != want {
		t.Errorf("stats =\n%s\nwant\n%s", errw.String(), want)
	}
}

// A rate limit does not end the watch, at the baseline or later, and does not
// count toward the failed polls that end `--until-change`: the watch says it
// is waiting, waits, and polls again.
func TestWatchWaitsOutRateLimits(t *testing.T) {
	defer func(d time.Duration) { watchRateLimitMinWait = d }(watchRateLimitMinWait)
	watchRateLimitMinWait = 0

	g := flockfake.New(flockfake.PR{Number: 1})
	steps := []func() error{secondaryLimit, secondaryLimit, nil} // the baseline succeeds at the third try
	for range watchMaxFailedPolls + 2 {
		steps = append(steps, secondaryLimit)
	}
	steps = append(steps, edit(g, 1, func(pr *flockfake.PR) { pr.Draft = true }))
	script(g, steps...)

	src := fakeFlockSource(g, provider.Scope{})
	src.stats = false
	var (
		got  []string
		errw bytes.Buffer
	)
	if err := watch(deadline(t), src, time.Millisecond, true, collect(&got), &errw); err != nil {
		t.Fatalf("watch = %v, want it to wait the rate limits out", err)
	}
	if want := []string{"#1 next queueable>draft"}; !reflect.DeepEqual(got, want) {
		t.Errorf("events = %q, want %q", got, want)
	}
	if n := strings.Count(errw.String(), "ghx: GitHub rate limit reached; waiting "); n != 2+watchMaxFailedPolls+2 {
		t.Errorf("%d waiting notices, want one per rate-limited poll (%d):\n%s", n, 2+watchMaxFailedPolls+2, errw.String())
	}
	if strings.Contains(errw.String(), "poll failed") {
		t.Errorf("a rate limit was reported as a failed poll:\n%s", errw.String())
	}
	if !strings.HasPrefix(errw.String(), "ghx: GitHub rate limit reached; waiting 1ms before polling again\nghx: GitHub rate limit reached; waiting 2ms before polling again\n") {
		t.Errorf("the baseline waits do not start at the interval and double:\n%s", errw.String())
	}
}

// Any other failure of the baseline still ends the watch.
func TestWatchBaselineFailureThatIsNoRateLimitEndsTheWatch(t *testing.T) {
	g := flockfake.New(flockfake.PR{Number: 1})
	script(g, func() error { return errors.New("boom") })
	err := watch(context.Background(), fakeFlockSource(g, provider.Scope{}), time.Millisecond, false, func(flock.Event) error { return nil }, io.Discard)
	if code, _ := resolveExit(err); code != 1 || !strings.Contains(err.Error(), "boom") {
		t.Errorf("watch = %v (exit %d), want the baseline error and exit 1", err, code)
	}
}

func TestRateLimitWait(t *testing.T) {
	limit := func(retryAfter string) error {
		return fmt.Errorf("list: %w", &provider.RateLimitError{RetryAfter: retryAfter, Err: errors.New("403")})
	}
	if _, ok := rateLimitWait(errors.New("dial tcp: timeout"), time.Minute, 0); ok {
		t.Error("an error that is no rate limit got a wait")
	}
	for _, tt := range []struct {
		err      error
		interval time.Duration
		limited  int
		want     time.Duration
	}{
		{limit("90"), 15 * time.Second, 0, 90 * time.Second}, // GitHub's Retry-After wins
		{limit("90"), 15 * time.Second, 4, 90 * time.Second},
		{limit(""), 15 * time.Second, 0, time.Minute}, // GitHub asks for at least a minute
		{limit(""), 15 * time.Second, 1, 2 * time.Minute},
		{limit(""), 15 * time.Second, 3, 8 * time.Minute},
		{limit(""), 15 * time.Second, 4, 10 * time.Minute}, // capped
		{limit(""), 15 * time.Second, 40, 10 * time.Minute},
		{limit(""), 3 * time.Minute, 0, 3 * time.Minute}, // a longer interval is the start
		{limit(""), 3 * time.Minute, 1, 6 * time.Minute},
		{limit(""), 3 * time.Minute, 2, 10 * time.Minute},
		{limit("soon"), time.Minute, 0, time.Minute}, // an unreadable Retry-After is ignored
	} {
		got, ok := rateLimitWait(tt.err, tt.interval, tt.limited)
		if !ok || got != tt.want {
			t.Errorf("rateLimitWait(%v, %s, %d) = %s, %v; want %s", tt.err, tt.interval, tt.limited, got, ok, tt.want)
		}
	}
}

// PR numbers are the scope of flock and flock watch; anything else, or
// numbers beside --author, is a usage error before any network call.
func TestFlockScopeArgs(t *testing.T) {
	var target flockTarget
	cmd := &cobra.Command{}
	target.addFlags(cmd)
	if err := target.scopeArgs(cmd, []string{"12", "#7", "12"}); err != nil || !reflect.DeepEqual(target.numbers, []int{12, 7}) {
		t.Errorf("numbers = %v, err %v; want [12 7]", target.numbers, err)
	}
	if err := target.scopeArgs(cmd, nil); err != nil || target.numbers != nil {
		t.Errorf("no arguments: numbers = %v, err %v; want none", target.numbers, err)
	}

	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"flock", "12", "wtach"}, `"wtach" is not a PR number`},
		{[]string{"flock", "0"}, `"0" is not a PR number`},
		{[]string{"flock", "watch", "12", "x"}, `"x" is not a PR number`},
		{[]string{"flock", "12", "--author", "alice"}, "give PR numbers or --author, not both"},
		{[]string{"flock", "watch", "--author", "alice", "12"}, "give PR numbers or --author, not both"},
	} {
		root := newRootCmd()
		root.SetArgs(tt.args)
		root.SetOut(io.Discard)
		root.SetErr(io.Discard)
		err := root.Execute()
		if code, _ := resolveExit(err); code != 2 || err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%v: exit %d, err %v; want usage error 2 with %q", tt.args, code, err, tt.want)
		}
	}

	root, cmd := sub(t, "flock")
	if f := cmd.PersistentFlags().Lookup("stats"); f == nil || f.DefValue != "false" {
		t.Errorf("--stats = %+v, want a flag that is off by default", f)
	}
	if watchCmd, _, err := root.Find([]string{"flock", "watch"}); err != nil || watchCmd.InheritedFlags().Lookup("stats") == nil {
		t.Errorf("flock watch does not take --stats (%v)", err)
	}
}

// A PR named by number that is not open has no row, and the source says so
// once rather than leaving it out silently.
func TestFlockSourceNamesPRsThatAreNotOpen(t *testing.T) {
	g := flockfake.New(flockfake.PR{Number: 1}, flockfake.PR{Number: 2, State: "MERGED"})
	src := fakeFlockSource(g, provider.Scope{Numbers: []int{1, 2}})
	var warn bytes.Buffer
	src.warn = &warn
	for range 2 {
		rows, err := src.rows(context.Background())
		if err != nil || len(rows) != 1 || rows[0].Number != 1 {
			t.Fatalf("rows = %+v, %v; want #1 alone", rows, err)
		}
	}
	if want := "ghx: #2 is merged; only open PRs are shown\n"; warn.String() != want {
		t.Errorf("note = %q, want %q", warn.String(), want)
	}
}

// PRs named by number that are already merged or closed are reported when the
// watch starts. With none open there is nothing to wait for: --until-change
// exits 0 on those lines, and a plain watch fails instead of running forever.
func TestWatchNamedPRsThatAreNotOpen(t *testing.T) {
	gone := func() *flockfake.GitHub {
		return flockfake.New(flockfake.PR{Number: 1, State: "MERGED"}, flockfake.PR{Number: 2, State: "CLOSED"}, flockfake.PR{Number: 3})
	}
	scope := provider.Scope{Numbers: []int{1, 2}}
	want := []string{"#1 merged >", "#2 closed >"}

	var got []string
	if err := watch(deadline(t), fakeFlockSource(gone(), scope), time.Millisecond, true, collect(&got), io.Discard); err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("--until-change: watch = %v with events %q; want exit 0 and %q", err, got, want)
	}

	got = nil
	err := watch(deadline(t), fakeFlockSource(gone(), scope), time.Millisecond, false, collect(&got), io.Discard)
	if code, _ := resolveExit(err); code != 1 || !strings.Contains(fmt.Sprint(err), "none of the PRs named is open") || !reflect.DeepEqual(got, want) {
		t.Errorf("plain watch = %v (exit %d) with events %q; want exit 1 naming the cause and %q", err, code, got, want)
	}

	// One named PR still open: the gone one is reported and the watch goes on.
	g := gone()
	script(g, nil, edit(g, 3, func(pr *flockfake.PR) { pr.Draft = true }))
	got = nil
	if err := watch(deadline(t), fakeFlockSource(g, provider.Scope{Numbers: []int{1, 3}}), time.Millisecond, true, collect(&got), io.Discard); err != nil {
		t.Fatal(err)
	}
	if want := []string{"#1 merged >", "#3 next queueable>draft"}; !reflect.DeepEqual(got, want) {
		t.Errorf("events = %q, want %q", got, want)
	}
}

// A PR that left the listing is reported merged or closed only on the states
// query's word: when that query fails the poll fails, and the next one reports
// it.
func TestWatchStatesFailureReportsNothing(t *testing.T) {
	g := flockfake.New(flockfake.PR{Number: 1}, flockfake.PR{Number: 2})
	g.Fail = func(kind string, n int) error {
		switch {
		case kind == flockfake.KindList && n == 2:
			g.Edit(1, func(pr *flockfake.PR) { pr.State = "MERGED" })
		case kind == flockfake.KindStates && n == 1:
			return errors.New("boom")
		}
		return nil
	}
	src := fakeFlockSource(g, provider.Scope{})
	src.stats = false
	var (
		got  []string
		errw bytes.Buffer
	)
	if err := watch(deadline(t), src, time.Millisecond, true, collect(&got), &errw); err != nil {
		t.Fatal(err)
	}
	if want := []string{"#1 merged queueable>"}; !reflect.DeepEqual(got, want) {
		t.Errorf("events = %q, want %q", got, want)
	}
	if want := "ghx: poll failed, retrying: fetch PR states in acme/widgets: boom\n"; errw.String() != want || g.Count(flockfake.KindStates) != 2 {
		t.Errorf("stderr = %q after %d states queries; want %q and 2", errw.String(), g.Count(flockfake.KindStates), want)
	}
}

// An interrupt ends the watch with exit 0 wherever it lands: during the first
// read, and during the states query of a later poll, which runs under the
// watch's context and so reports nothing once it is done.
func TestWatchInterruptedMidPollExitsCleanly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	g := flockfake.New(flockfake.PR{Number: 1})
	script(g, func() error { cancel(); return nil }) // the listing answers, the PR's fetch is cut off
	if err := watch(ctx, fakeFlockSource(g, provider.Scope{}), time.Millisecond, false, func(flock.Event) error { return nil }, io.Discard); err != nil {
		t.Errorf("watch interrupted during the baseline = %v, want nil", err)
	}

	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	g = flockfake.New(flockfake.PR{Number: 1}, flockfake.PR{Number: 2})
	script(g, nil, func() error {
		g.Edit(1, func(pr *flockfake.PR) { pr.State = "MERGED" })
		cancel()
		return nil
	})
	var got []string
	if err := watch(ctx, fakeFlockSource(g, provider.Scope{}), time.Millisecond, false, collect(&got), io.Discard); err != nil || got != nil {
		t.Errorf("watch interrupted before the states query = %v with events %q, want nil and none", err, got)
	}
	if g.Count(flockfake.KindStates) != 0 { // the fake refuses a query whose context is done before counting it
		t.Errorf("%d states queries answered after the interrupt, want none", g.Count(flockfake.KindStates))
	}
}
