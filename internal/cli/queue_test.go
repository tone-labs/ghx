package cli

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/tone-labs/ghx/internal/config"
	"github.com/tone-labs/ghx/internal/model"
	"github.com/tone-labs/ghx/internal/provider"
)

var queueNow = time.Date(2026, 1, 3, 15, 0, 0, 0, time.UTC)

// queueablePR is an open, approved PR with green checks and an old head commit:
// one `ghx queue` acts on.
func queueablePR() model.OpenPR {
	return model.OpenPR{
		PR: model.PR{
			Number: 42, Title: "Add sprockets", State: "OPEN", ReviewDecision: "APPROVED",
			Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN",
		},
		HeadSHA: "abc123", HeadCommittedAt: queueNow.Add(-time.Hour).Format(time.RFC3339), BaseRef: "main",
		Checks: []model.CheckRun{{Check: model.Check{Name: "test", Bucket: "pass"}}},
	}
}

// queueResult is what one run of the queue command did.
type queueResult struct {
	out    string
	code   int
	ghArgs []string // the gh invocation, nil when gh was not run
	setups int      // merge-setup lookups
}

func runQueue(t *testing.T, pr model.OpenPR, cfg config.Repo, dryRun bool) queueResult {
	t.Helper()
	var res queueResult
	q := queuer{
		slug:  "acme/widgets",
		cfg:   cfg,
		fetch: func(int) (model.OpenPR, error) { return pr, nil },
		setup: func(string) (provider.MergeSetup, error) {
			res.setups++
			return provider.MergeSetup{DefaultMethod: "SQUASH"}, nil
		},
		gh: func(args ...string) (stdout, stderr bytes.Buffer, err error) {
			res.ghArgs = args
			return stdout, stderr, nil
		},
		now: func() time.Time { return queueNow },
	}
	var out bytes.Buffer
	res.code, _ = resolveExit(q.run(context.Background(), &out, pr.Number, "", dryRun))
	res.out = out.String()
	return res
}

// annotateWith is a config whose annotate command prints patch for any input.
func annotateWith(t *testing.T, patch string) config.Repo {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh on this platform")
	}
	return config.Repo{Annotate: &config.Annotate{Command: []string{"sh", "-c", "cat >/dev/null; echo '" + patch + "'"}}}
}

func TestQueueActsOnAQueueablePR(t *testing.T) {
	res := runQueue(t, queueablePR(), config.Repo{}, false)
	want := "pr merge 42 --auto --match-head-commit abc123 -R acme/widgets --squash"
	if res.code != 0 || strings.Join(res.ghArgs, " ") != want {
		t.Fatalf("exit %d, gh %v; want exit 0 running gh %s\n%s", res.code, res.ghArgs, want, res.out)
	}
	if !strings.Contains(res.out, "#42 is queueable (approved, checks green)") || !strings.Contains(res.out, "#42 queued") {
		t.Errorf("output = %q", res.out)
	}

	dry := runQueue(t, queueablePR(), config.Repo{}, true)
	if dry.code != 0 || dry.ghArgs != nil || !strings.Contains(dry.out, "dry run; would run: gh "+want) {
		t.Errorf("dry run: exit %d, gh %v, output %q", dry.code, dry.ghArgs, dry.out)
	}
}

// Every refusal exits 8, says why, and stops before the merge-setup lookup and
// before gh.
func TestQueueRefuses(t *testing.T) {
	tests := []struct {
		name string
		edit func(*model.OpenPR)
		cfg  func(*testing.T) config.Repo
		want string
	}{
		{"a failing check", func(pr *model.OpenPR) { pr.Checks[0].Bucket = "fail" }, nil,
			"#42 not queued: next is fix-ci (failing: test)\n"},
		{"review required", func(pr *model.OpenPR) { pr.ReviewDecision = "REVIEW_REQUIRED" }, nil,
			"#42 not queued: next is needs-review (review required)\n"},
		{"a hold label", func(pr *model.OpenPR) { pr.Labels = []string{"do-not-merge"} },
			func(*testing.T) config.Repo { return config.Repo{HoldLabels: []string{"do-not-merge"}} },
			"#42 not queued: next is held (hold label: do-not-merge)\n"},
		{"no checks yet on a fresh head commit", func(pr *model.OpenPR) {
			pr.Checks, pr.HeadCommittedAt = nil, queueNow.Add(-time.Minute).Format(time.RFC3339)
		}, nil, "#42 not queued: next is wait-ci (no checks reported yet)\n"},
		{"a merge GitHub reports blocked", func(pr *model.OpenPR) { pr.MergeStateStatus = "BLOCKED" }, nil,
			"#42 not queued: next is wait-ci (GitHub reports the merge blocked; a required check may not have reported yet)\n"},
		{"a merge state GitHub has not computed", func(pr *model.OpenPR) { pr.Mergeable, pr.MergeStateStatus = "UNKNOWN", "UNKNOWN" }, nil,
			"#42 not queued: next is wait-ci (GitHub has not computed mergeability yet; try again)\n"},

		{"a stack", func(pr *model.OpenPR) { pr.Stack = &model.StackEntry{Number: 7, Position: 1, Size: 3} }, nil,
			"#42 not queued: it is entry 1 of 3 in stack 7; merge the stack with your stack tool\n"},

		{"merged", func(pr *model.OpenPR) { pr.State = "MERGED" }, nil, "#42 not queued: it is merged, not open\n"},
		{"closed", func(pr *model.OpenPR) { pr.State = "CLOSED" }, nil, "#42 not queued: it is closed, not open\n"},
		// A merged PR is refused for its state even when the hook calls it queueable.
		{"merged, hook says queueable", func(pr *model.OpenPR) { pr.State = "MERGED" },
			func(t *testing.T) config.Repo { return annotateWith(t, `[{"number":42,"next":"queueable"}]`) },
			"#42 not queued: it is merged, not open\n"},

		{"hook restricts a queueable PR", nil,
			func(t *testing.T) config.Repo {
				return annotateWith(t, `[{"number":42,"next":"held","nextReason":"release freeze"}]`)
			},
			"#42 not queued: next is held (computed: queueable) (release freeze)\n"},
		{"hook raises a held PR to queueable", func(pr *model.OpenPR) { pr.Labels = []string{"do-not-merge"} },
			func(t *testing.T) config.Repo {
				cfg := annotateWith(t, `[{"number":42,"next":"queueable","nextReason":"waved through"}]`)
				cfg.HoldLabels = []string{"do-not-merge"}
				return cfg
			},
			"#42 not queued: the annotate command set next to queueable, but ghx computed held; the command may restrict a merge, not allow one\n"},
		{"hook raises a PR with a failing check to queueable", func(pr *model.OpenPR) { pr.Checks[0].Bucket = "fail" },
			func(t *testing.T) config.Repo { return annotateWith(t, `[{"number":42,"next":"queueable"}]`) },
			"#42 not queued: the annotate command set next to queueable, but ghx computed fix-ci; the command may restrict a merge, not allow one\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pr := queueablePR()
			if tt.edit != nil {
				tt.edit(&pr)
			}
			var cfg config.Repo
			if tt.cfg != nil {
				cfg = tt.cfg(t)
			}
			for _, dryRun := range []bool{false, true} {
				res := runQueue(t, pr, cfg, dryRun)
				if res.code != 8 || res.out != tt.want {
					t.Errorf("dry-run=%v: exit %d, output %q\nwant exit 8, output %q", dryRun, res.code, res.out, tt.want)
				}
				if res.ghArgs != nil || res.setups != 0 {
					t.Errorf("dry-run=%v: went on after refusing: gh %v, %d merge-setup lookups", dryRun, res.ghArgs, res.setups)
				}
			}
		})
	}
}

// A hook that names queueable for a PR ghx already computed as queueable has
// raised nothing.
func TestQueueAllowsHookAgreeingWithQueueable(t *testing.T) {
	res := runQueue(t, queueablePR(), annotateWith(t, `[{"number":42,"next":"queueable","ticket":"W-12"}]`), false)
	if res.code != 0 || res.ghArgs == nil {
		t.Errorf("exit %d, gh %v, output %q; want it queued", res.code, res.ghArgs, res.out)
	}
}
