package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"reflect"
	"strings"
	"syscall"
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

func (f *fakeSource) states(context.Context, []int) (map[int]string, error) { return f.gone, nil }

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

// failingAfterBaseline fails every poll after the first.
func failingAfterBaseline() *fakeSource {
	errs := map[int]error{}
	for i := 1; i <= 50; i++ {
		errs[i] = fmt.Errorf("blip %d", i)
	}
	return &fakeSource{snaps: [][]flock.Row{{frow(1, flock.NextWaitCI)}}, errs: errs}
}

// With --until-change a caller is blocked on the watch, so a watch whose polls
// keep failing ends with the last error rather than retrying forever.
func TestWatchUntilChangeGivesUpAfterFailedPolls(t *testing.T) {
	src := failingAfterBaseline()
	var errw bytes.Buffer
	err := watch(context.Background(), src, time.Millisecond, true, func(flock.Event) error { return nil }, &errw)
	code, show := resolveExit(err)
	if code != 1 || !show {
		t.Fatalf("watch = %v (exit %d), want a runtime failure", err, code)
	}
	if want := fmt.Sprintf("%d polls in a row failed, the last with: blip %d", watchMaxFailedPolls, watchMaxFailedPolls); err.Error() != want {
		t.Errorf("err = %q, want %q", err, want)
	}
	if src.polls != 1+watchMaxFailedPolls {
		t.Errorf("polls = %d, want the baseline and %d failures", src.polls, watchMaxFailedPolls)
	}
	if n := strings.Count(errw.String(), "poll failed, retrying"); n != watchMaxFailedPolls-1 {
		t.Errorf("%d retry notices, want %d", n, watchMaxFailedPolls-1)
	}
}

// Failures that are not consecutive never add up to the limit.
func TestWatchUntilChangeCountsOnlyConsecutiveFailures(t *testing.T) {
	quiet := []flock.Row{frow(1, flock.NextWaitCI)}
	src := &fakeSource{snaps: [][]flock.Row{quiet}, errs: map[int]error{}}
	last := 0
	for i := 1; i <= 3*watchMaxFailedPolls; i++ { // runs of limit-1 failures, a good poll between
		if i%watchMaxFailedPolls != 0 {
			src.errs[i] = errors.New("blip")
		}
		last = i
	}
	for i := 0; i <= last; i++ {
		src.snaps = append(src.snaps, quiet)
	}
	src.snaps = append(src.snaps, []flock.Row{frow(1, flock.NextQueueable)})
	if err := watch(context.Background(), src, time.Millisecond, true, func(flock.Event) error { return nil }, io.Discard); err != nil {
		t.Fatalf("watch = %v, want it to reach the change", err)
	}
}

// Without --until-change the watch is long-lived and keeps retrying.
func TestWatchWithoutUntilChangeKeepsRetrying(t *testing.T) {
	src := failingAfterBaseline()
	ctx, cancel := context.WithCancel(context.Background())
	errw := &countingWriter{after: 3 * watchMaxFailedPolls, then: cancel}
	if err := watch(ctx, src, time.Millisecond, false, func(flock.Event) error { return nil }, errw); err != nil {
		t.Fatalf("watch = %v, want nil after the cancel", err)
	}
	if errw.n < 3*watchMaxFailedPolls {
		t.Errorf("stopped after %d failed polls, want it still retrying past %d", errw.n, watchMaxFailedPolls)
	}
}

// countingWriter calls then once it has been written to after times.
type countingWriter struct {
	n, after int
	then     func()
}

func (w *countingWriter) Write(p []byte) (int, error) {
	if w.n++; w.n == w.after {
		w.then()
	}
	return len(p), nil
}

// The watch's context ends on SIGTERM as well as on an interrupt.
func TestWatchSignalsIncludeTerminate(t *testing.T) {
	ctx, stop := signal.NotifyContext(context.Background(), watchSignals...)
	defer stop()
	self, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Skip("cannot find own process:", err)
	}
	if err := self.Signal(syscall.SIGTERM); err != nil {
		t.Skip("cannot send SIGTERM on this platform:", err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("SIGTERM did not end the watch context")
	}
	src := &fakeSource{snaps: [][]flock.Row{{frow(1, flock.NextWaitCI)}}}
	if err := watch(ctx, src, time.Hour, true, func(flock.Event) error { return nil }, io.Discard); err != nil {
		t.Errorf("watch after SIGTERM = %v, want nil", err)
	}
}

func TestTruncationNote(t *testing.T) {
	if got := truncationNote(1000, 1000); got != "" {
		t.Errorf("complete listing: %q, want no note", got)
	}
	if got := truncationNote(3, 0); got != "" {
		t.Errorf("more listed than matched: %q, want no note", got)
	}
	got := truncationNote(1000, 1234)
	if !strings.Contains(got, "matched 1234 open PRs") || !strings.Contains(got, "newest 1000") {
		t.Errorf("truncated listing: %q", got)
	}
}

// An --author that is not a login is a usage error before any network call,
// on flock and on flock watch.
func TestFlockRejectsAuthorThatIsNotALogin(t *testing.T) {
	for _, args := range [][]string{
		{"flock", "--author", "x repo:other/repo"},
		{"flock", "watch", "--author", "x repo:other/repo"},
	} {
		root := newRootCmd()
		var stderr bytes.Buffer
		root.SetArgs(args)
		root.SetOut(io.Discard)
		root.SetErr(&stderr)
		err := root.Execute()
		if code, _ := resolveExit(err); code != 2 || err == nil || !strings.Contains(err.Error(), `--author: author "x repo:other/repo" is not a login`) {
			t.Errorf("%v: exit %d, err %v; want usage error 2 naming --author", args, code, err)
		}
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
	if f := cmd.PersistentFlags().Lookup("no-progress"); f == nil || f.DefValue != "false" {
		t.Errorf("--no-progress = %+v, want a flag that is off by default", f)
	}
	if f := cmd.Flags().Lookup("flat"); f == nil || f.DefValue != "false" {
		t.Errorf("--flat = %+v, want a flag that is off by default", f)
	}
	watchCmd, _, err := root.Find([]string{"flock", "watch"})
	if err != nil || watchCmd.Name() != "watch" {
		t.Fatalf("flock watch not found: %v", err)
	}
	if watchCmd.InheritedFlags().Lookup("no-progress") == nil {
		t.Error("flock watch does not take --no-progress")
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
