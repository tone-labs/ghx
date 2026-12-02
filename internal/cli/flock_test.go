package cli

import (
	"context"
	"errors"
	"io"
	"reflect"
	"testing"
	"time"

	"github.com/tone-labs/ghx/internal/flock"
	"github.com/tone-labs/ghx/internal/provider"
)

// fakeSource replays a fixed sequence of snapshots; the last one repeats.
type fakeSource struct {
	snaps [][]flock.Row
	errs  map[int]error // poll index -> error
	gone  map[int]string
	polls int
}

func (f *fakeSource) rows(context.Context) ([]flock.Row, error) {
	i := f.polls
	f.polls++
	if err := f.errs[i]; err != nil {
		return nil, err
	}
	return f.snaps[min(i, len(f.snaps)-1)], nil
}

func (f *fakeSource) states([]int) (map[int]string, error) { return f.gone, nil }

func frow(n int, next string) flock.Row {
	return flock.Row{Repo: "acme/widgets", Number: n, Title: "t", Next: next}
}

func TestWatchUntilChange(t *testing.T) {
	src := &fakeSource{
		snaps: [][]flock.Row{
			{frow(1, flock.NextWaitCI), frow(2, flock.NextQueueable)}, // baseline
			nil, // this poll fails
			{frow(1, flock.NextWaitCI), frow(2, flock.NextQueueable)}, // quiet poll
			{frow(1, flock.NextQueueable)},                            // #1 moves, #2 merges
		},
		errs: map[int]error{1: errors.New("blip")}, // a failed poll is skipped, not fatal
		gone: map[int]string{2: "MERGED"},
	}
	var got []string
	emit := func(e flock.Event) error {
		if e.Time == "" {
			t.Error("event has no time")
		}
		got = append(got, e.Event)
		return nil
	}
	if err := watch(context.Background(), src, time.Millisecond, true, emit, io.Discard); err != nil {
		t.Fatal(err)
	}
	if want := []string{flock.EventNext, flock.EventMerged}; !reflect.DeepEqual(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}
	if src.polls != 4 { // baseline, blip, quiet, changed
		t.Errorf("polls = %d, want 4", src.polls)
	}
}

func TestWatchStopsOnInterrupt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	src := &fakeSource{snaps: [][]flock.Row{{frow(1, flock.NextWaitCI)}}}
	if err := watch(ctx, src, time.Hour, false, func(flock.Event) error { return nil }, io.Discard); err != nil {
		t.Errorf("watch after cancel = %v, want nil", err)
	}
}

// A PR that drops out of the listing while still open is carried over: no
// event now, and no spurious "opened" when it reappears.
func TestPollCarriesOverStillOpenPR(t *testing.T) {
	prev := []flock.Row{frow(1, flock.NextWaitCI), frow(2, flock.NextQueueable)}
	src := &fakeSource{snaps: [][]flock.Row{{frow(1, flock.NextWaitCI)}}, gone: map[int]string{2: "OPEN"}}
	cur, events, err := poll(context.Background(), src, prev)
	if err != nil || len(events) != 0 {
		t.Fatalf("poll = %v events, err %v; want none", events, err)
	}
	if len(cur) != 2 {
		t.Errorf("snapshot has %d rows, want the still-open PR carried over", len(cur))
	}
}

func TestQueueArgs(t *testing.T) {
	row := flock.Row{Number: 42, HeadSHA: "abc123"}
	tests := []struct {
		name             string
		flag, configured string
		setup            provider.MergeSetup
		want             []string
	}{
		{"flag wins", "rebase", "squash", provider.MergeSetup{DefaultMethod: "MERGE"},
			[]string{"pr", "merge", "42", "--auto", "--match-head-commit", "abc123", "-R", "acme/widgets", "--rebase"}},
		{"config next", "", "squash", provider.MergeSetup{DefaultMethod: "MERGE"},
			[]string{"pr", "merge", "42", "--auto", "--match-head-commit", "abc123", "-R", "acme/widgets", "--squash"}},
		{"repo default last", "", "", provider.MergeSetup{DefaultMethod: "MERGE"},
			[]string{"pr", "merge", "42", "--auto", "--match-head-commit", "abc123", "-R", "acme/widgets", "--merge"}},
		{"merge queue sets its own method", "", "squash", provider.MergeSetup{HasMergeQueue: true, DefaultMethod: "MERGE"},
			[]string{"pr", "merge", "42", "--auto", "--match-head-commit", "abc123", "-R", "acme/widgets"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := queueArgs(row, "acme/widgets", pickMethod(tt.flag, tt.configured, tt.setup))
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("args = %v\nwant   %v", got, tt.want)
			}
		})
	}
}

func TestFlockFlagWiring(t *testing.T) {
	root, cmd := sub(t, "flock")
	if f := cmd.PersistentFlags().Lookup("author"); f == nil || f.DefValue != "@me" {
		t.Errorf("--author default = %+v, want @me", f)
	}
	watchCmd, _, err := root.Find([]string{"flock", "watch"})
	if err != nil || watchCmd.Name() != "watch" {
		t.Fatalf("flock watch not found: %v", err)
	}
	if f := watchCmd.Flags().Lookup("interval"); f == nil || f.DefValue != watchDefaultInterval.String() {
		t.Errorf("--interval default = %+v, want %s", f, watchDefaultInterval)
	}

	// An interval under the floor is a usage error, before any network call.
	root.SetArgs([]string{"flock", "watch", "--interval", "1s"})
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	if code, _ := resolveExit(root.Execute()); code != 2 {
		t.Errorf("exit code = %d, want 2", code)
	}
}

func TestQueuePlan(t *testing.T) {
	row := flock.Row{Number: 42, BaseRef: "main"}
	if got := queuePlan(row, provider.MergeSetup{HasMergeQueue: true}); got != "adding to the merge queue for main" {
		t.Errorf("with a merge queue: %q", got)
	}
	if got := queuePlan(row, provider.MergeSetup{}); got != "enabling auto-merge; this merges now if requirements are met" {
		t.Errorf("without a merge queue: %q", got)
	}
}
