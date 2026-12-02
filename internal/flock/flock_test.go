package flock

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tone-labs/ghx/internal/config"
	"github.com/tone-labs/ghx/internal/model"
)

// ready is a row with nothing in its way: approved, checks green, no threads.
func ready() Row {
	return Row{
		Repo: "acme/widgets", Number: 7, Title: "Add sprockets", BaseRef: "main",
		Mergeable: "MERGEABLE", MergeState: "CLEAN", ReviewDecision: "APPROVED",
		Labels: []string{}, Checks: Checks{Pass: 3, Total: 3},
	}
}

func TestNext(t *testing.T) {
	hold := config.Repo{HoldLabels: []string{"do-not-merge"}}
	tests := []struct {
		name   string
		cfg    config.Repo
		edit   func(*Row)
		want   string
		reason string // substring of the reason
	}{
		{"nothing in the way", hold, func(*Row) {}, NextQueueable, "approved, checks green"},
		{"no review required, no checks", hold, func(r *Row) { r.ReviewDecision = ""; r.Checks = Checks{} }, NextQueueable, "no review required, no checks"},
		{"queueable but behind says so", hold, func(r *Row) { r.MergeState = "BEHIND" }, NextQueueable, "behind main"},
		{"draft", hold, func(r *Row) { r.Draft = true }, NextDraft, "draft"},
		{"failed check", hold, func(r *Row) { r.Checks.Fail = 1; r.Checks.Failing = []string{"lint"} }, NextFixCI, "lint"},
		{"conflict", hold, func(r *Row) { r.Conflict = true }, NextNeedsRebase, "conflicts with main"},
		{"pending check", hold, func(r *Row) { r.Checks.Pending = 2 }, NextWaitCI, "2 checks pending"},
		{"pending required check is named", hold, func(r *Row) {
			r.Checks.Required, r.Checks.Pending, r.Checks.PendingRequired = 2, 2, []string{"build"}
		}, NextWaitCI, "required checks pending: build"},

		// With required checks on the PR, only those decide fix-ci and wait-ci.
		{"required check failed", hold, func(r *Row) {
			r.Checks.Required, r.Checks.Fail = 2, 1
			r.Checks.Failing, r.Checks.FailingRequired = []string{"lint"}, []string{"lint"}
		}, NextFixCI, "required checks failing: lint"},
		{"optional check failed is mentioned, not blocking", hold, func(r *Row) {
			r.Checks.Required, r.Checks.Fail, r.Checks.Failing = 2, 1, []string{"flaky"}
		}, NextQueueable, "required checks green; 1 optional check failing"},
		{"optional check pending does not wait", hold, func(r *Row) { r.Checks.Required, r.Checks.Pending = 2, 1 }, NextQueueable, ""},
		{"optional failure rides along with another next", hold, func(r *Row) {
			r.Checks.Required, r.Checks.Fail, r.ReviewDecision = 2, 1, "REVIEW_REQUIRED"
		}, NextNeedsReview, "review required; 1 optional check failing"},

		{"above an unmerged PR in its stack", hold, func(r *Row) {
			r.Stack = &Stack{Number: 3, Position: 3, Size: 3, UnmergedBelow: []int{6, 5}}
		}, NextWaitStack, "waiting on #6 below it in the stack"},
		{"bottom of its stack", hold, func(r *Row) { r.Stack = &Stack{Number: 3, Position: 1, Size: 3} }, NextQueueable, ""},
		{"queue entry unmergeable", hold, func(r *Row) { r.MergeQueue = &Queue{Position: 1, State: "UNMERGEABLE"} }, NextNeedsRebase, "in the merge queue but unmergeable"},
		{"blocking thread", hold, func(r *Row) { r.Threads = Threads{Unresolved: 2, Blocking: 1} }, NextAnswerThreads, "1 blocking thread"},
		{"non-blocking threads do not block", hold, func(r *Row) { r.Threads = Threads{Unresolved: 2} }, NextQueueable, ""},
		{"review required", hold, func(r *Row) { r.ReviewDecision = "REVIEW_REQUIRED"; r.RequestedReviewers = []string{"bob"} }, NextNeedsReview, "bob"},
		{"changes requested", hold, func(r *Row) { r.ReviewDecision = "CHANGES_REQUESTED" }, NextNeedsReview, "changes requested"},
		{"review check waiting", hold, func(r *Row) { r.Checks.ReviewWaiting = []string{"review-gate"} }, NextNeedsReview, "review-gate"},
		{"hold label", hold, func(r *Row) { r.Labels = []string{"bug", "Do-Not-Merge"} }, NextHeld, "Do-Not-Merge"},
		{"hold label means nothing unconfigured", config.Repo{}, func(r *Row) { r.Labels = []string{"do-not-merge"} }, NextQueueable, ""},
		{"auto-merge on, all clear", hold, func(r *Row) { r.AutoMerge = true }, NextInQueue, "auto-merge"},
		{"in the merge queue", hold, func(r *Row) { r.MergeQueue = &Queue{Position: 2, State: "AWAITING_CHECKS"} }, NextInQueue, "position 2"},

		// Precedence: the earlier value wins when several apply.
		{"queue membership beats everything", hold, func(r *Row) {
			r.MergeQueue = &Queue{Position: 1, State: "QUEUED"}
			r.Checks.Fail, r.Checks.Pending, r.Labels = 1, 1, []string{"do-not-merge"}
		}, NextInQueue, ""},
		{"draft beats fix-ci", hold, func(r *Row) { r.Draft = true; r.Checks.Fail = 1 }, NextDraft, ""},
		{"fix-ci beats needs-rebase", hold, func(r *Row) { r.Checks.Fail = 1; r.Conflict = true }, NextFixCI, ""},
		{"fix-ci beats wait-ci", hold, func(r *Row) { r.Checks.Fail = 1; r.Checks.Pending = 1 }, NextFixCI, ""},
		{"needs-rebase beats wait-ci", hold, func(r *Row) { r.Conflict = true; r.Checks.Pending = 1 }, NextNeedsRebase, ""},
		{"wait-ci beats answer-threads", hold, func(r *Row) { r.Checks.Pending = 1; r.Threads.Blocking = 1 }, NextWaitCI, ""},
		{"answer-threads beats needs-review", hold, func(r *Row) { r.Threads.Blocking = 1; r.ReviewDecision = "REVIEW_REQUIRED" }, NextAnswerThreads, ""},
		{"needs-review beats held", hold, func(r *Row) { r.ReviewDecision = "REVIEW_REQUIRED"; r.Labels = []string{"do-not-merge"} }, NextNeedsReview, ""},
		{"unmergeable queue entry beats draft and CI", hold, func(r *Row) {
			r.MergeQueue = &Queue{Position: 1, State: "UNMERGEABLE"}
			r.Checks.Fail, r.Checks.Pending = 1, 1
		}, NextNeedsRebase, "unmergeable"},
		{"held beats wait-stack", hold, func(r *Row) {
			r.Labels, r.Stack = []string{"do-not-merge"}, &Stack{UnmergedBelow: []int{6}}
		}, NextHeld, ""},
		{"needs-review beats wait-stack", hold, func(r *Row) {
			r.ReviewDecision, r.Stack = "REVIEW_REQUIRED", &Stack{UnmergedBelow: []int{6}}
		}, NextNeedsReview, ""},
		{"wait-stack beats auto-merge", hold, func(r *Row) { r.AutoMerge, r.Stack = true, &Stack{UnmergedBelow: []int{6}} }, NextWaitStack, ""},
		{"held beats auto-merge", hold, func(r *Row) { r.Labels = []string{"do-not-merge"}; r.AutoMerge = true }, NextHeld, ""},
		{"auto-merge does not hide a failed check", hold, func(r *Row) { r.AutoMerge = true; r.Checks.Fail = 1 }, NextFixCI, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := ready()
			tt.edit(&r)
			got, reason := Next(r, tt.cfg)
			if got != tt.want {
				t.Fatalf("Next = %q (%s), want %q", got, reason, tt.want)
			}
			if !ValidNext(got) || reason == "" {
				t.Errorf("Next = %q with reason %q: want a known value and a reason", got, reason)
			}
			if !strings.Contains(reason, tt.reason) {
				t.Errorf("reason = %q, want it to contain %q", reason, tt.reason)
			}
		})
	}
}

func check(name, bucket string, required bool) model.CheckRun {
	return model.CheckRun{Check: model.Check{Name: name, Bucket: bucket}, Required: required}
}

func thread(author string, resolved bool) model.Thread {
	return model.Thread{IsResolved: resolved, Comments: []model.Comment{{Author: author}}}
}

func TestBuildRow(t *testing.T) {
	pr := model.OpenPR{
		PR: model.PR{
			Number: 7, Title: "Add sprockets", State: "OPEN", ReviewDecision: "APPROVED",
			Mergeable: "MERGEABLE", MergeStateStatus: "BLOCKED",
			Threads: []model.Thread{thread("some-bot[bot]", false), thread("bob", false), thread("bob", true)},
		},
		HeadSHA: "abc123", BaseRef: "main",
		Checks: []model.CheckRun{
			check("build", "pending", true), check("docs", "pending", false), check("lint", "fail", true),
			check("test", "pass", true), check("flaky", "fail", false), check("review-gate", "pending", true),
		},
		Stack: &model.StackEntry{Number: 3, Position: 2, Size: 2, UnmergedBelow: []int{6}},
	}

	t.Run("no config", func(t *testing.T) {
		r := BuildRow("acme/widgets", pr, config.Repo{})
		want := Checks{Pass: 1, Fail: 2, Pending: 3, Total: 6, Required: 4,
			Failing: []string{"flaky", "lint"}, FailingRequired: []string{"lint"},
			PendingRequired: []string{"build", "review-gate"}, ReviewWaiting: []string{}}
		if !reflect.DeepEqual(r.Checks, want) {
			t.Errorf("checks = %+v, want %+v", r.Checks, want)
		}
		if r.Threads != (Threads{Unresolved: 2, Blocking: 2}) {
			t.Errorf("threads = %+v, want every unresolved thread blocking", r.Threads)
		}
		if r.Next != NextFixCI || r.Gate != "BLOCKED" || r.Stack == nil || !reflect.DeepEqual(r.Stack.UnmergedBelow, []int{6}) {
			t.Errorf("next = %q, gate = %q, stack = %+v", r.Next, r.Gate, r.Stack)
		}
		if r.Labels == nil || r.RequestedReviewers == nil {
			t.Error("empty lists must encode as [], not null")
		}
	})

	t.Run("configured", func(t *testing.T) {
		cfg := config.Repo{
			BlockingThreadAuthors: []string{"Bob"},
			ReviewChecks:          []string{"review-gate"},
			IgnoreChecks:          []string{"lint"},
		}
		r := BuildRow("acme/widgets", pr, cfg)
		want := Checks{Pass: 1, Fail: 1, Pending: 2, Total: 4, Required: 4,
			Failing: []string{"flaky"}, FailingRequired: []string{}, PendingRequired: []string{"build"}, ReviewWaiting: []string{"review-gate"}}
		if !reflect.DeepEqual(r.Checks, want) {
			t.Errorf("checks = %+v, want %+v", r.Checks, want)
		}
		if r.Threads != (Threads{Unresolved: 2, Blocking: 1}) {
			t.Errorf("threads = %+v, want only bob's thread blocking", r.Threads)
		}
		// flaky failed but is optional, so the required pending check decides.
		if r.Next != NextWaitCI || !strings.HasSuffix(r.NextReason, "1 optional check failing") {
			t.Errorf("next = %q (%s), want wait-ci noting the optional failure", r.Next, r.NextReason)
		}
	})
}

func TestDiff(t *testing.T) {
	row := func(n int, edit func(*Row)) Row {
		r := ready()
		r.Number = n
		r.Next, r.NextReason = Next(r, config.Repo{})
		if edit != nil {
			edit(&r)
			r.Next, r.NextReason = Next(r, config.Repo{})
		}
		return r
	}
	pending := func(r *Row) { r.Checks.Pending = 1 }
	failed := func(r *Row) { r.Checks.Fail = 1; r.Checks.Failing = []string{"lint"} }
	unreviewed := func(r *Row) { r.ReviewDecision = "REVIEW_REQUIRED" }
	queued := func(r *Row) { r.MergeQueue = &Queue{Position: 1, State: "QUEUED"} }
	stuck := func(r *Row) { r.MergeQueue = &Queue{Position: 1, State: "UNMERGEABLE"} }
	optionalPending := func(r *Row) { r.Checks.Required, r.Checks.Pending = 2, 1 }
	requiredPending := func(r *Row) { r.Checks.Required, r.Checks.Pending, r.Checks.PendingRequired = 2, 2, []string{"build"} }

	type ev struct {
		n        int
		kind     string
		from, to string
	}
	tests := []struct {
		name      string
		prev, cur []Row
		gone      map[int]string
		want      []ev
	}{
		{"no change", []Row{row(1, nil)}, []Row{row(1, nil)}, nil, nil},
		{"checks pass", []Row{row(1, pending)}, []Row{row(1, nil)}, nil,
			[]ev{{1, EventChecks, "", "pass"}, {1, EventNext, NextWaitCI, NextQueueable}}},
		{"checks fail", []Row{row(1, pending)}, []Row{row(1, failed)}, nil,
			[]ev{{1, EventChecks, "", "fail"}, {1, EventNext, NextWaitCI, NextFixCI}}},
		{"review lands", []Row{row(1, unreviewed)}, []Row{row(1, nil)}, nil,
			[]ev{{1, EventReview, "REVIEW_REQUIRED", "APPROVED"}, {1, EventNext, NextNeedsReview, NextQueueable}}},
		{"enqueued", []Row{row(1, nil)}, []Row{row(1, queued)}, nil,
			[]ev{{1, EventNext, NextQueueable, NextInQueue}}},
		{"queue entry becomes unmergeable", []Row{row(1, queued)}, []Row{row(1, stuck)}, nil,
			[]ev{{1, EventUnmergeable, "", ""}, {1, EventNext, NextInQueue, NextNeedsRebase}}},
		{"still unmergeable is not news", []Row{row(1, stuck)}, []Row{row(1, stuck)}, nil, nil},
		{"required checks finish while an optional one runs", []Row{row(1, requiredPending)}, []Row{row(1, optionalPending)}, nil,
			[]ev{{1, EventChecks, "", "pass"}, {1, EventNext, NextWaitCI, NextQueueable}}},
		{"removed from the queue", []Row{row(1, queued)}, []Row{row(1, failed)}, nil,
			[]ev{{1, EventDequeued, "", ""}, {1, EventNext, NextInQueue, NextFixCI}}},
		{"merged and closed", []Row{row(1, queued), row(2, nil), row(3, nil)}, []Row{row(3, nil)},
			map[int]string{1: "MERGED", 2: "CLOSED"},
			[]ev{{1, EventMerged, NextInQueue, ""}, {2, EventClosed, NextQueueable, ""}}},
		{"gone with no known end state is silent", []Row{row(1, nil)}, nil, map[int]string{1: "OPEN"}, nil},
		{"new PR", []Row{row(2, nil)}, []Row{row(2, nil), row(1, pending)}, nil,
			[]ev{{1, EventOpened, "", NextWaitCI}}},
		{"ordered by PR number", []Row{row(2, pending), row(1, pending)}, []Row{row(2, nil), row(1, nil)}, nil,
			[]ev{{1, EventChecks, "", "pass"}, {1, EventNext, NextWaitCI, NextQueueable},
				{2, EventChecks, "", "pass"}, {2, EventNext, NextWaitCI, NextQueueable}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []ev
			for _, e := range Diff(tt.prev, tt.cur, tt.gone) {
				got = append(got, ev{e.Number, e.Event, e.From, e.To})
				if e.Repo != "acme/widgets" || e.Title == "" {
					t.Errorf("event %+v is missing its PR identity", e)
				}
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Diff =\n  %+v\nwant\n  %+v", got, tt.want)
			}
		})
	}
}

func sh(script string) *config.Annotate {
	return &config.Annotate{Command: []string{"sh", "-c", script}}
}

func TestAnnotate(t *testing.T) {
	rows := func() []Row {
		a, b := ready(), ready()
		a.Next, a.NextReason = NextQueueable, "approved, checks green"
		b.Number, b.Next = 8, NextWaitCI
		return []Row{a, b}
	}

	t.Run("no command leaves rows alone", func(t *testing.T) {
		got, err := Annotate(context.Background(), nil, rows())
		if err != nil || !reflect.DeepEqual(got, rows()) {
			t.Fatalf("Annotate = %+v, %v", got, err)
		}
	})

	t.Run("merges extra fields and overrides next", func(t *testing.T) {
		// The command proves it received the rows by echoing a field of the first.
		script := `n=$(grep -o '"number":[0-9]*' | head -1 | cut -d: -f2)
printf '[{"number":%s,"next":"held","nextReason":"release freeze","ticket":"W-12","risk":2}]' "$n"`
		got, err := Annotate(context.Background(), sh(script), rows())
		if err != nil {
			t.Fatal(err)
		}
		r := got[0]
		if r.Next != NextHeld || r.NextReason != "release freeze" || r.NextComputed != NextQueueable {
			t.Errorf("next = %q (%q), computed %q", r.Next, r.NextReason, r.NextComputed)
		}
		if r.Extra["ticket"] != "W-12" || r.Extra["risk"].(interface{ String() string }).String() != "2" {
			t.Errorf("extra = %+v", r.Extra)
		}
		if !reflect.DeepEqual(got[1], rows()[1]) {
			t.Errorf("a PR the command left out changed: %+v", got[1])
		}
	})

	t.Run("sees the repo in its environment", func(t *testing.T) {
		got, err := Annotate(context.Background(), sh(`cat >/dev/null; printf '[{"number":7,"repo_seen":"%s"}]' "$GHX_REPO"`), rows())
		if err != nil || got[0].Extra["repo_seen"] != "acme/widgets" {
			t.Fatalf("Annotate = %+v, %v", got, err)
		}
	})

	failures := []struct {
		name    string
		a       *config.Annotate
		wantErr string
	}{
		{"non-zero exit", sh(`echo "cannot reach tracker" >&2; exit 3`), "cannot reach tracker"},
		{"not JSON", sh(`cat >/dev/null; echo nope`), "did not print a JSON array"},
		{"unknown PR", sh(`cat >/dev/null; echo '[{"number":99}]'`), "#99"},
		{"no number", sh(`cat >/dev/null; echo '[{"next":"held"}]'`), "numeric \"number\""},
		{"unknown next", sh(`cat >/dev/null; echo '[{"number":7,"next":"ship-it"}]'`), "not one of"},
		{"missing command", &config.Annotate{Command: []string{"ghx-no-such-annotator"}}, "failed"},
		{"timeout", &config.Annotate{Command: []string{"sleep", "5"}, Timeout: config.Duration(50 * time.Millisecond)}, "timed out after 50ms"},
	}
	for _, tt := range failures {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Annotate(context.Background(), tt.a, rows())
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}
