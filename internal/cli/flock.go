package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/tone-labs/ghx/internal/config"
	"github.com/tone-labs/ghx/internal/flock"
	"github.com/tone-labs/ghx/internal/ghclient"
	"github.com/tone-labs/ghx/internal/provider"
	"github.com/tone-labs/ghx/internal/render"
)

const (
	// watchDefaultInterval and watchMinInterval keep a watcher well inside
	// GitHub's GraphQL rate limit: a poll costs a handful of queries.
	watchDefaultInterval = 60 * time.Second
	watchMinInterval     = 15 * time.Second
)

// flockTarget is the PR set a flock command works on.
type flockTarget struct {
	repo   string
	author string
}

func (t *flockTarget) addFlags(cmd *cobra.Command) {
	f := cmd.PersistentFlags()
	f.StringVarP(&t.repo, "repo", "R", "", "target repo as owner/repo (default: current repo)")
	f.StringVar(&t.author, "author", "@me", `whose open PRs to show: a login, "@me", or "" for everyone's`)
}

// flockSource fetches the rows of one PR set under one repo's config.
type flockSource struct {
	client *ghclient.Client
	cfg    config.Repo
	author string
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
	return &flockSource{client: c, cfg: file.Repo(c.Slug()), author: t.author}, nil
}

// rows fetches the author's open PRs as annotated rows.
func (s *flockSource) rows(ctx context.Context) ([]flock.Row, error) {
	prs, err := provider.FetchOpenPRs(s.client, s.author)
	if err != nil {
		return nil, err
	}
	return flock.Annotate(ctx, s.cfg.Annotate, flock.Build(s.client.Slug(), prs, s.cfg))
}

// rowsFor fetches the given PRs as annotated rows.
func (s *flockSource) rowsFor(ctx context.Context, nums ...int) ([]flock.Row, error) {
	prs, err := provider.FetchPRsByNumber(s.client, nums)
	if err != nil {
		return nil, err
	}
	return flock.Annotate(ctx, s.cfg.Annotate, flock.Build(s.client.Slug(), prs, s.cfg))
}

func newFlockCmd() *cobra.Command {
	var (
		target  flockTarget
		jsonOut bool
		color   colorFlag
	)
	cmd := &cobra.Command{
		Use:     "flock",
		Aliases: []string{"f"},
		Short:   "Every open PR at once, each with its next step",
		Long: "One row per open PR (yours in the current repo by default), each with\n" +
			"the single next step it needs: " + nextList() + ".\n" +
			"Per-repo meaning (hold labels, blocking thread authors, review checks,\n" +
			"an annotate command) comes from the ghx config file; see docs/flock.md.",
		Example: "  ghx flock                         # my open PRs in this repo\n" +
			"  ghx flock --author alice          # someone else's\n" +
			"  ghx flock -R acme/widgets --json  # rows for an agent\n" +
			"  ghx flock --json | jq -r '.[] | select(.next == \"queueable\") | .number'\n" +
			"  ghx flock watch --until-change    # block until something changes",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true

			src, err := newFlockSource(target)
			if err != nil {
				return fail(err)
			}
			rows, err := src.rows(cmd.Context())
			if err != nil {
				return fail(err)
			}
			if jsonOut {
				if err := render.JSON(os.Stdout, rows); err != nil {
					return fail(err)
				}
				return nil
			}
			render.FlockView(os.Stdout, src.client.Slug(), rows, color.mode)
			return nil
		},
	}
	target.addFlags(cmd)
	f := cmd.Flags()
	f.BoolVar(&jsonOut, "json", false, "machine-readable JSON output (an array of rows)")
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
		jsonl       bool
		untilChange bool
	)
	cmd := &cobra.Command{
		Use:   "watch",
		Short: "Print one line per PR transition as it happens",
		Long: "Poll the flock and print one line each time a PR changes: its next step\n" +
			"changed, its checks finished, a review landed, its merge-queue entry\n" +
			"became unmergeable, it left the queue, it merged, it closed, or a new PR\n" +
			"appeared. The first poll is the baseline and prints nothing. Runs until\n" +
			"interrupted, or with --until-change until the first poll that finds any\n" +
			"transition.",
		Example: "  ghx flock watch                       # follow my PRs in this repo\n" +
			"  ghx flock watch --interval 30s --jsonl\n" +
			"  ghx flock watch --until-change        # exits 0 after the first change",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if interval < watchMinInterval {
				return fmt.Errorf("--interval %s is below the %s floor", interval, watchMinInterval)
			}
			cmd.SilenceUsage = true

			src, err := newFlockSource(*target)
			if err != nil {
				return fail(err)
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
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
	return cmd
}

// snapshotter is the part of flockSource the watch loop needs.
type snapshotter interface {
	rows(ctx context.Context) ([]flock.Row, error)
	states(nums []int) (map[int]string, error)
}

func (s *flockSource) states(nums []int) (map[int]string, error) {
	return provider.FetchPRStates(s.client, nums)
}

// watch polls src every interval and emits the transitions between
// consecutive snapshots. The first snapshot must succeed; after that a failed
// poll is reported on errw and retried at the next tick, so a network blip
// does not end a long watch. An interrupt ends it cleanly.
func watch(ctx context.Context, src snapshotter, interval time.Duration, untilChange bool, emit func(flock.Event) error, errw io.Writer) error {
	prev, err := src.rows(ctx)
	if err != nil {
		return fail(err)
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
		cur, events, err := poll(ctx, src, prev)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			fmt.Fprintf(errw, "ghx: poll failed, retrying: %v\n", err)
			continue
		}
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
		if gone, err = src.states(missing); err != nil {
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
