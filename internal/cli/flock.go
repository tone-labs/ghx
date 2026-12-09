package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/tone-labs/ghx/internal/config"
	"github.com/tone-labs/ghx/internal/flock"
	"github.com/tone-labs/ghx/internal/ghclient"
	"github.com/tone-labs/ghx/internal/model"
	"github.com/tone-labs/ghx/internal/provider"
	"github.com/tone-labs/ghx/internal/render"
)

const (
	// watchDefaultInterval and watchMinInterval keep a watcher well inside
	// GitHub's GraphQL rate limit: a poll costs a handful of queries.
	watchDefaultInterval = 60 * time.Second
	watchMinInterval     = 15 * time.Second

	// watchMaxFailedPolls is how many polls in a row may fail before
	// `watch --until-change` gives up.
	watchMaxFailedPolls = 5

	// watchRateLimitMaxWait caps the wait between polls that GitHub keeps
	// refusing with a rate limit and no Retry-After.
	watchRateLimitMaxWait = 10 * time.Minute
)

// watchRateLimitMinWait is the shortest wait after a rate-limit response that
// carries no Retry-After. GitHub asks for at least a minute.
var watchRateLimitMinWait = time.Minute

// watchSignals are the signals that end a watch cleanly.
var watchSignals = []os.Signal{os.Interrupt, syscall.SIGTERM}

// flockTarget is the PR set a flock command works on.
type flockTarget struct {
	repo       string
	author     string
	numbers    []int // the PRs named as arguments; empty means the author's open PRs
	noProgress bool
	stats      bool
}

func (t *flockTarget) addFlags(cmd *cobra.Command) {
	f := cmd.PersistentFlags()
	f.StringVarP(&t.repo, "repo", "R", "", "target repo as owner/repo (default: current repo)")
	f.StringVar(&t.author, "author", "@me", `whose open PRs to show: a login, "@me", or "" for everyone's`)
	f.BoolVar(&t.noProgress, "no-progress", false, "do not show the fetch progress line (it is only ever shown on a terminal)")
	f.BoolVar(&t.stats, "stats", false, "report on stderr how many GraphQL queries each fetch sent and how many PRs it fetched")
}

// scopeArgs is the cobra argument check of a flock command: any number of PR
// numbers ("123" or "#123"). Naming PRs replaces the author search, so giving
// both is a usage error.
func (t *flockTarget) scopeArgs(cmd *cobra.Command, args []string) error {
	t.numbers = nil
	for _, arg := range args {
		n, err := strconv.Atoi(strings.TrimPrefix(arg, "#"))
		if err != nil || n <= 0 {
			return fmt.Errorf("%q is not a PR number", arg)
		}
		if !slices.Contains(t.numbers, n) {
			t.numbers = append(t.numbers, n)
		}
	}
	if len(t.numbers) > 0 && cmd.Flags().Changed("author") {
		return fmt.Errorf("give PR numbers or --author, not both")
	}
	return nil
}

// validate rejects an --author that could not be a login, so nothing but a
// login reaches the search query.
func (t *flockTarget) validate() error {
	if err := provider.ValidateAuthor(t.author); err != nil {
		return fmt.Errorf("--author: %w", err)
	}
	return nil
}

// flockSource fetches the rows of one PR set under one repo's config.
type flockSource struct {
	client *ghclient.Client
	cfg    config.Repo
	warn   io.Writer // where a truncated listing and PRs that are not open are reported, once each
	warned bool      // the truncated listing has been reported
	noted  bool      // the PRs that are not open have been reported
	// progress shows the first fetch only; nil shows nothing.
	progress *progress
	fetch    func(ctx context.Context, progress provider.Progress) (prs []model.OpenPR, matched int, err error)
	// flock is what fetch reads from; it answers states and cost.
	flock  *provider.Flock
	named  bool           // the PRs are named by number
	gone   []flock.Event  // the PRs the last rows left out because they are merged or closed
	stats  bool           // whether cost reports anything
	costed provider.Stats // the flock's totals at the last cost report
}

func newFlockSource(t flockTarget) (*flockSource, error) {
	c, err := ghclient.New(t.repo)
	if err != nil {
		return nil, err
	}
	file, err := config.Load()
	if err != nil {
		return nil, err
	}
	src := &flockSource{client: c, cfg: file.Repo(c.Slug()), warn: os.Stderr, stats: t.stats, named: len(t.numbers) > 0}
	src.read(provider.NewFlock(c, provider.Scope{Author: t.author, Numbers: t.numbers}))
	return src, nil
}

// read makes the source fetch from f.
func (s *flockSource) read(f *provider.Flock) {
	s.flock, s.fetch = f, f.Snapshot
}

// rows fetches the PRs in scope as annotated rows. Only the open ones get a
// row.
func (s *flockSource) rows(ctx context.Context) ([]flock.Row, error) {
	p := s.progress
	s.progress = nil
	p.start()
	prs, matched, err := s.fetch(ctx, p.update)
	p.clear()
	if err != nil {
		return nil, err
	}
	if note := truncationNote(len(prs), matched); note != "" && !s.warned {
		fmt.Fprintln(s.warn, "ghx: "+note)
		s.warned = true
	}
	if note := notOpenNote(prs); note != "" && !s.noted {
		fmt.Fprintln(s.warn, "ghx: "+note)
		s.noted = true
	}
	s.gone = s.gone[:0]
	for _, pr := range prs {
		kind := ""
		switch pr.State {
		case "MERGED":
			kind = flock.EventMerged
		case "CLOSED":
			kind = flock.EventClosed
		default:
			continue
		}
		s.gone = append(s.gone, flock.Event{Repo: s.client.Slug(), Number: pr.Number, Title: pr.Title, URL: pr.URL, Event: kind})
	}
	return flock.Annotate(ctx, s.cfg.Annotate, flock.Build(s.client.Slug(), prs, s.cfg, time.Now()))
}

// cost says what the fetches since the last call sent to GitHub, or "" when
// --stats is off.
func (s *flockSource) cost() string {
	if !s.stats || s.flock == nil {
		return ""
	}
	now := s.flock.Stats()
	queries, full := now.Queries-s.costed.Queries, now.Fetched-s.costed.Fetched
	s.costed = now
	return fmt.Sprintf("%s, %s fetched", count(queries, "GraphQL query", "GraphQL queries"), count(full, "PR", "PRs"))
}

func count(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// notOpenNote names the fetched PRs that get no row because they are merged or
// closed, which only PRs named by number can be. Empty when all are open.
func notOpenNote(prs []model.OpenPR) string {
	var parts []string
	for _, pr := range prs {
		if pr.State != flock.StateOpen {
			parts = append(parts, fmt.Sprintf("#%d is %s", pr.Number, strings.ToLower(pr.State)))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, ", ") + "; only open PRs are shown"
}

// truncationNote says so when the listing matched more PRs than it returned,
// which happens at GitHub's cap on search results. Empty when nothing is
// missing.
func truncationNote(listed, matched int) string {
	if matched <= listed {
		return ""
	}
	return fmt.Sprintf("the search matched %d open PRs but returned only the newest %d (GitHub caps search results); the rest are not shown", matched, listed)
}

func newFlockCmd() *cobra.Command {
	var (
		target  flockTarget
		jsonOut bool
		flat    bool
		color   colorFlag
	)
	cmd := &cobra.Command{
		Use:     "flock [PR...]",
		Aliases: []string{"f"},
		Short:   "Every open PR at once, each with its next step",
		Long: "One row per open PR (yours in the current repo by default, or the PRs\n" +
			"named by number), each with\n" +
			"the single next step it needs: " + nextList() + ".\n" +
			"The table groups the PRs by what to do: ready, in queue, needs you,\n" +
			"waiting, draft. --json prints every row with its next step.\n" +
			"Per-repo meaning (hold labels, blocking thread authors, review checks,\n" +
			"an annotate command) comes from the ghx config file; see docs/flock.md.",
		Example: "  ghx flock                         # my open PRs in this repo\n" +
			"  ghx flock --author alice          # someone else's\n" +
			"  ghx flock 42 57                   # only these PRs\n" +
			"  ghx flock -R acme/widgets --json  # rows for an agent\n" +
			"  ghx flock --json | jq -r '.[] | select(.next == \"queueable\") | .number'\n" +
			"  ghx flock watch --until-change    # block until something changes",
		Args: target.scopeArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := target.validate(); err != nil {
				return err
			}
			cmd.SilenceUsage = true

			src, err := newFlockSource(target)
			if err != nil {
				return fail(err)
			}
			src.progress = newProgress(os.Stderr, !jsonOut && !target.noProgress)
			rows, err := src.rows(cmd.Context())
			if line := src.cost(); line != "" {
				fmt.Fprintln(os.Stderr, "ghx: "+line)
			}
			if err != nil {
				return fail(err)
			}
			if jsonOut {
				if err := render.JSON(os.Stdout, rows); err != nil {
					return fail(err)
				}
				return nil
			}
			render.FlockView(os.Stdout, src.client.Slug(), rows, render.FlockOptions{Color: color.mode, Flat: flat})
			return nil
		},
	}
	target.addFlags(cmd)
	f := cmd.Flags()
	f.BoolVar(&jsonOut, "json", false, "machine-readable JSON output (an array of rows)")
	f.BoolVar(&flat, "flat", false, "one listing in the order fetched, newest first, with a NEXT column, instead of groups")
	f.Var(&color, "color", "when to use color: auto, always, never")
	cmd.AddCommand(newFlockWatchCmd(&target))
	return cmd
}

// nextList is the next values in precedence order, wrapped for help text.
func nextList() string {
	v := flock.NextValues
	return strings.Join(v[:5], ", ") + ",\n" + strings.Join(v[5:], ", ")
}

func newFlockWatchCmd(target *flockTarget) *cobra.Command {
	var (
		interval    time.Duration
		maxAge      time.Duration
		jsonl       bool
		untilChange bool
	)
	cmd := &cobra.Command{
		Use:   "watch [PR...]",
		Short: "Print one line per PR transition as it happens",
		Long: "Poll the flock and print one line each time a PR changes: its next step\n" +
			"changed, its checks finished, a review landed, its merge-queue entry\n" +
			"became unmergeable, it left the queue, it merged, it closed, or a new PR\n" +
			"appeared. The first poll is the baseline and prints nothing. Runs until\n" +
			"interrupted or terminated, or with --until-change until the first poll\n" +
			"that finds any transition. A poll asks GitHub for a short listing and\n" +
			"fetches in full only the PRs it shows new or changed; --stats reports\n" +
			"what each poll sent. A failed poll is retried at the next interval;\n" +
			"with --until-change, " + fmt.Sprint(watchMaxFailedPolls) + " failed polls in a row end the watch with exit 1.\n" +
			"A poll GitHub refuses with a rate limit is not a failed poll: the watch\n" +
			"waits as long as GitHub asks (else " + watchRateLimitMinWait.String() + ", doubling to " + watchRateLimitMaxWait.String() + ") and resumes.\n" +
			"A change the listing cannot show (two checks swapping states) is seen\n" +
			"within --max-age, when the PR is fetched in full regardless. Each start\n" +
			"reads every PR in full, so one long-lived watch is far cheaper than\n" +
			"--until-change in a loop.",
		Example: "  ghx flock watch                       # follow my PRs in this repo\n" +
			"  ghx flock watch 42 57                 # follow only these PRs\n" +
			"  ghx flock watch --interval 30s --jsonl\n" +
			"  ghx flock watch --until-change        # exits 0 after the first change",
		Args: target.scopeArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if interval < watchMinInterval {
				return fmt.Errorf("--interval %s is below the %s floor", interval, watchMinInterval)
			}
			if maxAge < 0 {
				return fmt.Errorf("--max-age %s is negative", maxAge)
			}
			if err := target.validate(); err != nil {
				return err
			}
			cmd.SilenceUsage = true

			src, err := newFlockSource(*target)
			if err != nil {
				return fail(err)
			}
			src.progress = newProgress(os.Stderr, !jsonl && !target.noProgress)
			src.flock.MaxAge = maxAge
			ctx, stop := signal.NotifyContext(cmd.Context(), watchSignals...)
			defer stop()

			emit := func(e flock.Event) error {
				if jsonl {
					return json.NewEncoder(os.Stdout).Encode(e)
				}
				render.FlockEvent(os.Stdout, e)
				return nil
			}
			return watch(ctx, src, interval, untilChange, emit, os.Stderr)
		},
	}
	f := cmd.Flags()
	f.DurationVar(&interval, "interval", watchDefaultInterval, "time between polls (minimum "+watchMinInterval.String()+")")
	f.BoolVar(&jsonl, "jsonl", false, "one JSON object per transition")
	f.BoolVar(&untilChange, "until-change", false, "exit 0 after the first poll that finds a transition")
	f.DurationVar(&maxAge, "max-age", provider.DefaultMaxAge, "fetch a PR in full once its last full fetch is this old, even when the listing shows no change (0: never)")
	return cmd
}

// snapshotter is the part of flockSource the watch loop needs.
type snapshotter interface {
	rows(ctx context.Context) ([]flock.Row, error)
	states(ctx context.Context, nums []int) (map[int]string, error)
}

func (s *flockSource) states(ctx context.Context, nums []int) (map[int]string, error) {
	return s.flock.States(ctx, nums)
}

// notOpen returns a merged or closed event for each PR the last rows left out
// because it is not open, and whether the source's PRs are named by number.
func (s *flockSource) notOpen() (events []flock.Event, named bool) {
	return s.gone, s.named
}

// scoped is a snapshotter whose PRs may be named by number, and so may be
// merged or closed before the watch starts.
type scoped interface {
	notOpen() (events []flock.Event, named bool)
}

// coster is a snapshotter that can say what its fetches cost.
type coster interface {
	cost() string
}

// rateLimitWait is how long to hold off after err, the limited-th rate-limit
// response in a row counting from zero: the time GitHub asks for when it names
// one, else the longer of interval and watchRateLimitMinWait, doubled for each
// earlier response, up to watchRateLimitMaxWait. ok is false when err is not a
// rate-limit response.
func rateLimitWait(err error, interval time.Duration, limited int) (wait time.Duration, ok bool) {
	var rl *provider.RateLimitError
	if !errors.As(err, &rl) {
		return 0, false
	}
	if secs, err := strconv.Atoi(rl.RetryAfter); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second, true
	}
	wait = max(interval, watchRateLimitMinWait)
	for range limited {
		if wait >= watchRateLimitMaxWait {
			break
		}
		wait *= 2
	}
	return min(wait, watchRateLimitMaxWait), true
}

// watch polls src every interval and emits the transitions between
// consecutive snapshots. PRs named by number that are merged or closed when
// the watch starts are emitted as such after the first snapshot; when none of
// the named PRs is open the watch ends there, cleanly with untilChange and as
// a failure without. A poll GitHub refuses with a rate limit, the first
// included, is waited out (see rateLimitWait) with one line on errw and then
// taken again. Any other failure of the first snapshot ends the watch; after
// that a failed poll is reported on errw and retried at the next tick, so a
// network blip does not end a long watch. With untilChange,
// watchMaxFailedPolls failed polls in a row end it with the last error, so a
// caller blocked on the next change is not left waiting on a watch that can no
// longer see one; rate-limit responses do not count. A done ctx ends it
// cleanly.
func watch(ctx context.Context, src snapshotter, interval time.Duration, untilChange bool, emit func(flock.Event) error, errw io.Writer) error {
	report := func(what string) {
		if c, ok := src.(coster); ok {
			if line := c.cost(); line != "" {
				fmt.Fprintf(errw, "ghx: %s: %s\n", what, line)
			}
		}
	}
	limited := 0 // rate-limit responses in a row
	// held waits out a rate-limit response. It reports whether err was one,
	// and whether the watch should go on (false once ctx is done).
	held := func(err error) (rateLimited, goOn bool) {
		wait, ok := rateLimitWait(err, interval, limited)
		if !ok {
			return false, true
		}
		limited++
		fmt.Fprintf(errw, "ghx: GitHub rate limit reached; waiting %s before polling again\n", wait)
		select {
		case <-ctx.Done():
			return true, false
		case <-time.After(wait):
			return true, true
		}
	}

	var prev []flock.Row
	for {
		rows, err := src.rows(ctx)
		report("baseline")
		if err == nil {
			prev = rows
			break
		}
		if ctx.Err() != nil {
			return nil
		}
		rateLimited, goOn := held(err)
		if !rateLimited {
			return fail(err)
		}
		if !goOn {
			return nil
		}
	}
	if s, ok := src.(scoped); ok {
		events, named := s.notOpen()
		now := time.Now().UTC().Format(time.RFC3339)
		for _, e := range events {
			e.Time = now
			if err := emit(e); err != nil {
				return fail(err)
			}
		}
		if named && len(prev) == 0 {
			if untilChange {
				return nil
			}
			return fail(errors.New("none of the PRs named is open; there is nothing to watch"))
		}
	}
	limited = 0

	tick := time.NewTicker(interval)
	defer tick.Stop()
	failed, polls := 0, 0
	resume := false // a rate-limit wait just ended: poll without waiting for the tick
	for {
		if !resume {
			select {
			case <-ctx.Done():
				return nil
			case <-tick.C:
			}
		}
		resume = false
		polls++
		cur, events, err := poll(ctx, src, prev)
		report(fmt.Sprintf("poll %d", polls))
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			rateLimited, goOn := held(err)
			if !goOn {
				return nil
			}
			if rateLimited {
				tick.Reset(interval)
				resume = true
				continue
			}
			failed++
			if untilChange && failed >= watchMaxFailedPolls {
				return fail(fmt.Errorf("%d polls in a row failed, the last with: %w", failed, err))
			}
			fmt.Fprintf(errw, "ghx: poll failed, retrying: %v\n", err)
			continue
		}
		failed, limited = 0, 0
		prev = cur
		now := time.Now().UTC().Format(time.RFC3339)
		for _, e := range events {
			e.Time = now
			if err := emit(e); err != nil {
				return fail(err)
			}
		}
		if untilChange && len(events) > 0 {
			return nil
		}
	}
}

// poll takes the next snapshot and diffs it against prev. A PR that dropped
// out of the listing but is still open (the search index can lag) is carried
// over unchanged, so it neither vanishes nor reappears as newly opened.
func poll(ctx context.Context, src snapshotter, prev []flock.Row) ([]flock.Row, []flock.Event, error) {
	cur, err := src.rows(ctx)
	if err != nil {
		return nil, nil, err
	}
	present := make(map[int]bool, len(cur))
	for _, r := range cur {
		present[r.Number] = true
	}
	var missing []int
	for _, r := range prev {
		if !present[r.Number] {
			missing = append(missing, r.Number)
		}
	}
	var gone map[int]string
	if len(missing) > 0 {
		if gone, err = src.states(ctx, missing); err != nil {
			return nil, nil, err
		}
		for _, r := range prev {
			if !present[r.Number] && gone[r.Number] == "OPEN" {
				cur = append(cur, r)
			}
		}
	}
	return cur, flock.Diff(prev, cur, gone), nil
}
