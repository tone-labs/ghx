package cli

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	gh "github.com/cli/go-gh/v2"
	"github.com/spf13/cobra"

	"github.com/tone-labs/ghx/internal/config"
	"github.com/tone-labs/ghx/internal/flock"
	"github.com/tone-labs/ghx/internal/ghclient"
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
			"acting. A PR that is part of a stack is refused; merge the stack with\n" +
			"your stack tool.",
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
			rows, err := src.rowsFor(cmd.Context(), prNum)
			if err != nil {
				return fail(err)
			}
			row := rows[0]

			if row.Next != flock.NextQueueable {
				fmt.Fprintf(os.Stdout, "#%d not queued: next is %s (%s)\n", row.Number, row.Next, row.NextReason)
				return statusExit(8)
			}
			if s := row.Stack; s != nil && s.Size > 1 {
				fmt.Fprintf(os.Stdout, "#%d not queued: it is entry %d of %d in stack %d; merge the stack with your stack tool\n",
					row.Number, s.Position, s.Size, s.Number)
				return statusExit(8)
			}

			setup, err := provider.FetchMergeSetup(src.client, row.BaseRef)
			if err != nil {
				return fail(err)
			}
			ghArgs := queueArgs(row, src.client.Slug(), pickMethod(method, src.cfg.MergeMethod, setup))
			fmt.Fprintf(os.Stdout, "#%d is queueable (%s)\n#%d: %s\n", row.Number, row.NextReason, row.Number, queuePlan(row, setup))
			if dryRun {
				fmt.Fprintf(os.Stdout, "dry run; would run: gh %s\n", strings.Join(ghArgs, " "))
				return nil
			}
			stdout, stderr, err := gh.Exec(ghArgs...)
			if err != nil {
				msg := strings.TrimSpace(stderr.String())
				if msg == "" {
					msg = err.Error()
				}
				return fail(fmt.Errorf("gh %s: %s", strings.Join(ghArgs, " "), msg))
			}
			if out := strings.TrimSpace(stdout.String() + stderr.String()); out != "" {
				fmt.Fprintln(os.Stdout, out)
			}
			fmt.Fprintf(os.Stdout, "#%d queued\n", row.Number)
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&method, "method", "", "merge method: squash, merge or rebase (default: config merge_method, else the repo default; a merge queue sets its own)")
	f.BoolVar(&dryRun, "dry-run", false, "print the gh command instead of running it")
	f.StringVarP(&repo, "repo", "R", "", "target repo as owner/repo (default: current repo)")
	return cmd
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
