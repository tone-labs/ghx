package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	gh "github.com/cli/go-gh/v2"
	"github.com/spf13/cobra"

	"github.com/tone-labs/ghx/internal/config"
	"github.com/tone-labs/ghx/internal/flock"
	"github.com/tone-labs/ghx/internal/ghclient"
	"github.com/tone-labs/ghx/internal/model"
	"github.com/tone-labs/ghx/internal/provider"
)

func newQueueCmd() *cobra.Command {
	var (
		repo   string
		method string
		dryRun bool
	)
	cmd := &cobra.Command{
		Use:     "queue [PR]",
		Aliases: []string{"q"},
		Short:   "Send a queueable PR to merge (merge queue or auto-merge)",
		Long: "Act on a PR only when its flock next step is `queueable`; otherwise print\n" +
			"the next step and its reason and exit 8. Acting means `gh pr merge --auto`,\n" +
			"pinned to the head commit that was evaluated: on a branch with a merge\n" +
			"queue the PR joins the queue, elsewhere auto-merge is enabled, which\n" +
			"merges at once if the requirements are already met. It says which before\n" +
			"acting. Also refused with exit 8: a PR that is merged or closed, a PR the\n" +
			"annotate command raised to `queueable` from another computed step (the\n" +
			"command may only restrict), and a PR that is part of a stack; merge the\n" +
			"stack with your stack tool.",
		Example: "  ghx queue 42                  # queue #42 if it is queueable\n" +
			"  ghx queue 42 --dry-run        # show the gh command instead of running it\n" +
			"  ghx queue 42 --method squash  # pick the merge method",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			method, err := config.MergeMethodFlag(method)
			if err != nil {
				return err
			}
			cmd.SilenceUsage = true

			src, err := newFlockSource(flockTarget{repo: repo})
			if err != nil {
				return fail(err)
			}
			prNum, err := ghclient.ResolvePR(prArg(args), repo)
			if err != nil {
				return fail(err)
			}
			q := queuer{
				slug: src.client.Slug(),
				cfg:  src.cfg,
				fetch: func(num int) (model.OpenPR, error) {
					prs, err := provider.FetchPRsByNumber(cmd.Context(), src.client, []int{num})
					if err != nil {
						return model.OpenPR{}, err
					}
					return prs[0], nil
				},
				setup: func(branch string) (provider.MergeSetup, error) {
					return provider.FetchMergeSetup(src.client, branch)
				},
				gh:  gh.Exec,
				now: time.Now,
			}
			return q.run(cmd.Context(), os.Stdout, prNum, method, dryRun)
		},
	}
	f := cmd.Flags()
	f.StringVar(&method, "method", "", "merge method: squash, merge or rebase (default: config merge_method, else the repo default; a merge queue sets its own)")
	f.BoolVar(&dryRun, "dry-run", false, "print the gh command instead of running it")
	f.StringVarP(&repo, "repo", "R", "", "target repo as owner/repo (default: current repo)")
	return cmd
}

// queuer is `ghx queue` for one repo: its config, and the calls it makes
// outside the process.
type queuer struct {
	slug  string
	cfg   config.Repo
	fetch func(num int) (model.OpenPR, error)
	setup func(branch string) (provider.MergeSetup, error)
	gh    func(args ...string) (stdout, stderr bytes.Buffer, err error)
	now   func() time.Time
}

// run queues prNum when every gate lets it through, and otherwise prints why
// not on out and returns exit status 8. The gates, in order: the PR is open;
// its next step is queueable; the annotate command did not raise it there; it
// is not part of a stack.
func (q queuer) run(ctx context.Context, out io.Writer, prNum int, method string, dryRun bool) error {
	pr, err := q.fetch(prNum)
	if err != nil {
		return fail(err)
	}
	if pr.State != flock.StateOpen {
		fmt.Fprintf(out, "#%d not queued: it is %s, not open\n", pr.Number, strings.ToLower(pr.State))
		return statusExit(8)
	}
	rows, err := flock.Annotate(ctx, q.cfg.Annotate, []flock.Row{flock.BuildRow(q.slug, pr, q.cfg, q.now())})
	if err != nil {
		return fail(err)
	}
	row := rows[0]

	if row.Next != flock.NextQueueable {
		fmt.Fprintf(out, "#%d not queued: next is %s (%s)\n", row.Number, row.NextLabel(), row.NextReason)
		return statusExit(8)
	}
	if row.RaisedToQueueable() {
		fmt.Fprintf(out, "#%d not queued: the annotate command set next to %s, but ghx computed %s; the command may restrict a merge, not allow one\n",
			row.Number, row.Next, row.NextComputed)
		return statusExit(8)
	}
	if s := row.Stack; s != nil && s.Size > 1 {
		fmt.Fprintf(out, "#%d not queued: it is entry %d of %d in stack %d; merge the stack with your stack tool\n",
			row.Number, s.Position, s.Size, s.Number)
		return statusExit(8)
	}

	setup, err := q.setup(row.BaseRef)
	if err != nil {
		return fail(err)
	}
	ghArgs := queueArgs(row, q.slug, pickMethod(method, q.cfg.MergeMethod, setup))
	fmt.Fprintf(out, "#%d is queueable (%s)\n#%d: %s\n", row.Number, row.NextReason, row.Number, queuePlan(row, setup))
	if dryRun {
		fmt.Fprintf(out, "dry run; would run: gh %s\n", strings.Join(ghArgs, " "))
		return nil
	}
	stdout, stderr, err := q.gh(ghArgs...)
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return fail(fmt.Errorf("gh %s: %s", strings.Join(ghArgs, " "), msg))
	}
	if text := strings.TrimSpace(stdout.String() + stderr.String()); text != "" {
		fmt.Fprintln(out, text)
	}
	fmt.Fprintf(out, "#%d queued\n", row.Number)
	return nil
}

// queuePlan says which of the two things `gh pr merge --auto` will do.
func queuePlan(row flock.Row, setup provider.MergeSetup) string {
	if setup.HasMergeQueue {
		return "adding to the merge queue for " + row.BaseRef
	}
	return "enabling auto-merge; this merges now if requirements are met"
}

// pickMethod resolves the merge method: the flag, then the repo config, then
// (only where no merge queue decides it) the repository's default for the
// viewer. Empty means "pass none", which is what a merge queue wants.
func pickMethod(flag, configured string, setup provider.MergeSetup) string {
	switch {
	case flag != "":
		return flag
	case setup.HasMergeQueue:
		return ""
	case configured != "":
		return strings.ToLower(configured)
	default:
		return strings.ToLower(setup.DefaultMethod)
	}
}

// queueArgs builds the `gh pr merge` invocation for a queueable row. The head
// commit is pinned so a push after the row was evaluated makes gh refuse.
func queueArgs(row flock.Row, slug, method string) []string {
	args := []string{"pr", "merge", strconv.Itoa(row.Number), "--auto", "--match-head-commit", row.HeadSHA, "-R", slug}
	if method != "" {
		args = append(args, "--"+method)
	}
	return args
}
