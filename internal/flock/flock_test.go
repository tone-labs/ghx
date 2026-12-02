package flock

import (
	"context"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tone-labs/ghx/internal/config"
	"github.com/tone-labs/ghx/internal/model"
)

// now is the fixed time the tests evaluate rows at.
var now = time.Date(2026, 1, 3, 15, 0, 0, 0, time.UTC)

// ago is the RFC 3339 time d before now.
func ago(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }

// ready is a row with nothing in its way: approved, checks green, no threads,
// and a head commit an hour old.
func ready() Row {
	return Row{
		Repo: "acme/widgets", Number: 7, Title: "Add sprockets", BaseRef: "main",
		HeadCommittedAt: ago(time.Hour),
		Mergeable:       "MERGEABLE", MergeState: "CLEAN", ReviewDecision: "APPROVED",
		Labels: []string{}, Checks: Checks{Pass: 3, Total: 3},
	}
}

func TestNext(t *testing.T) {
	hold := config.Repo{HoldLabels: []string{"do-not-merge"}}
	grace := func(d time.Duration) config.Repo {
		g := config.Duration(d)
		return config.Repo{NoChecksGrace: &g}
	}
	noChecks := func(age time.Duration) func(*Row) {
		return func(r *Row) { r.Checks = Checks{}; r.HeadCommittedAt = ago(age) }
	}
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
		{"auto-merge with the merge state unknown says so", hold, func(r *Row) { r.AutoMerge = true; r.MergeState = "UNKNOWN" }, NextInQueue, "GitHub has not computed the merge state yet"},

		// Everything ghx can see is clear, but GitHub blocks the merge: not queueable.
		{"all clear but the merge is blocked", hold, func(r *Row) { r.MergeState = "BLOCKED" }, NextWaitCI, "GitHub reports the merge blocked; a required check may not have reported yet"},
		{"required checks green but the merge is blocked", hold, func(r *Row) { r.Checks.Required = 3; r.MergeState = "BLOCKED" }, NextWaitCI, "GitHub reports the merge blocked"},
		{"no review required, no checks, merge blocked", hold, func(r *Row) { r.ReviewDecision = ""; r.Checks = Checks{}; r.MergeState = "BLOCKED" }, NextWaitCI, "GitHub reports the merge blocked"},
		{"blocked with an optional check failing keeps the note", hold, func(r *Row) {
			r.Checks.Required, r.Checks.Fail, r.Checks.Failing, r.MergeState = 2, 1, []string{"flaky"}, "BLOCKED"
		}, NextWaitCI, "may not have reported yet; 1 optional check failing"},
		{"blocked changes nothing when another next applies", hold, func(r *Row) { r.MergeState = "BLOCKED"; r.ReviewDecision = "REVIEW_REQUIRED" }, NextNeedsReview, "review required"},
		{"blocked and held is held", hold, func(r *Row) { r.MergeState = "BLOCKED"; r.Labels = []string{"do-not-merge"} }, NextHeld, "do-not-merge"},
		{"blocked above an unmerged stack entry waits on the stack", hold, func(r *Row) {
			r.MergeState, r.Stack = "BLOCKED", &Stack{UnmergedBelow: []int{6}}
		}, NextWaitStack, "#6"},
		{"blocked with auto-merge on stays in-queue and says so", hold, func(r *Row) { r.AutoMerge = true; r.MergeState = "BLOCKED" }, NextInQueue, "auto-merge enabled; GitHub merges it when its requirements are met (GitHub reports the merge blocked)"},

		// GitHub has not said whether the PR can merge: not queueable either.
		{"all clear but the merge state is unknown", hold, func(r *Row) { r.MergeState = "UNKNOWN" }, NextWaitCI, "GitHub has not computed mergeability yet; try again"},
		{"all clear but there is no merge state", hold, func(r *Row) { r.MergeState = "" }, NextWaitCI, "GitHub has not computed mergeability yet; try again"},
		{"no review required, no checks, merge state unknown", hold, func(r *Row) { r.ReviewDecision = ""; r.Checks = Checks{}; r.MergeState = "UNKNOWN" }, NextWaitCI, "GitHub has not computed mergeability yet"},
		{"unknown changes nothing when another next applies", hold, func(r *Row) { r.MergeState = "UNKNOWN"; r.Checks.Fail = 1; r.Checks.Failing = []string{"lint"} }, NextFixCI, "lint"},
		{"unknown and held is held", hold, func(r *Row) { r.MergeState = "UNKNOWN"; r.Labels = []string{"do-not-merge"} }, NextHeld, "do-not-merge"},
		{"behind is still only a note", hold, func(r *Row) { r.MergeState = "BEHIND" }, NextQueueable, "approved, checks green (branch is behind main)"},

		{"draft", hold, func(r *Row) { r.Draft = true }, NextDraft, "draft"},
		{"failed check", hold, func(r *Row) { r.Checks.Fail = 1; r.Checks.Failing = []string{"lint"} }, NextFixCI, "lint"},
		{"conflict", hold, func(r *Row) { r.Conflict = true }, NextNeedsRebase, "conflicts with main"},
		{"pending check", hold, func(r *Row) { r.Checks.Pending = 2 }, NextWaitCI, "2 checks pending"},
		{"pending required check is named", hold, func(r *Row) {
			r.Checks.Required, r.Checks.Pending, r.Checks.PendingRequired = 2, 2, []string{"build"}
		}, NextWaitCI, "required checks pending: build"},

		// No checks at all on a fresh head commit: CI may not have registered.
		{"no checks, head commit just pushed", hold, noChecks(30 * time.Second), NextWaitCI, "no checks reported yet"},
		{"no checks, just inside the default grace", hold, noChecks(5*time.Minute - time.Second), NextWaitCI, "no checks reported yet"},
		{"no checks, grace over", hold, noChecks(5 * time.Minute), NextQueueable, "no checks"},
		{"no checks, configured grace still running", grace(time.Hour), noChecks(30 * time.Minute), NextWaitCI, "no checks reported yet"},
		{"no checks, grace of zero turns the wait off", grace(0), noChecks(time.Second), NextQueueable, "no checks"},
		{"no checks, head commit time missing waits", hold, func(r *Row) { r.Checks = Checks{}; r.HeadCommittedAt = "" }, NextWaitCI, "no checks reported yet"},
		{"no checks, head commit time unreadable waits", hold, func(r *Row) { r.Checks = Checks{}; r.HeadCommittedAt = "yesterday" }, NextWaitCI, "no checks reported yet"},
		{"checks present on a fresh head commit do not wait", hold, func(r *Row) { r.HeadCommittedAt = ago(time.Second) }, NextQueueable, "checks green"},
		{"no checks yet beats answer-threads", hold, func(r *Row) { noChecks(time.Second)(r); r.Threads.Blocking = 1 }, NextWaitCI, ""},
		{"draft beats no checks yet", hold, func(r *Row) { noChecks(time.Second)(r); r.Draft = true }, NextDraft, ""},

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
			got, reason := Next(r, tt.cfg, now)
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

func TestGroup(t *testing.T) {
	for _, tt := range []struct {
		next, review, want string
	}{
		{NextQueueable, "APPROVED", GroupReady},
		{NextInQueue, "APPROVED", GroupInQueue},
		{NextFixCI, "", GroupNeedsYou},
		{NextNeedsRebase, "", GroupNeedsYou},
		{NextAnswerThreads, "", GroupNeedsYou},
		{NextHeld, "APPROVED", GroupNeedsYou},
		{NextNeedsReview, "CHANGES_REQUESTED", GroupNeedsYou},
		{NextNeedsReview, "REVIEW_REQUIRED", GroupWaiting},
		{NextNeedsReview, "APPROVED", GroupWaiting}, // a review check has not passed
		{NextWaitCI, "CHANGES_REQUESTED", GroupWaiting},
		{NextWaitStack, "APPROVED", GroupWaiting},
		{NextDraft, "CHANGES_REQUESTED", GroupDraft},
	} {
		if got := Group(Row{Next: tt.next, ReviewDecision: tt.review}); got != tt.want {
			t.Errorf("Group(next %s, review %q) = %s, want %s", tt.next, tt.review, got, tt.want)
		}
	}
	// Every next value lands in a listed group.
	for _, next := range NextValues {
		if g := Group(Row{Next: next}); !slices.Contains(Groups, g) {
			t.Errorf("next %s is in group %q, which Groups does not list", next, g)
		}
	}
}

func TestWaitsOn(t *testing.T) {
	for want, r := range map[int]Row{
		0: {},
		6: {Stack: &Stack{UnmergedBelow: []int{6, 5}}},
	} {
		if got := r.WaitsOn(); got != want {
			t.Errorf("WaitsOn = %d, want %d", got, want)
		}
	}
	if got := (Row{Stack: &Stack{UnmergedBelow: []int{}}}).WaitsOn(); got != 0 {
		t.Errorf("bottom of a stack waits on #%d", got)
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
		HeadSHA: "abc123", HeadCommittedAt: ago(time.Minute), BaseRef: "main",
		Checks: []model.CheckRun{
			check("build", "pending", true), check("docs", "pending", false), check("lint", "fail", true),
			check("test", "pass", true), check("flaky", "fail", false), check("review-gate", "pending", true),
		},
		Stack: &model.StackEntry{Number: 3, Position: 2, Size: 2, UnmergedBelow: []int{6}},
	}

	t.Run("no config", func(t *testing.T) {
		r := BuildRow("acme/widgets", pr, config.Repo{}, now)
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
		r := BuildRow("acme/widgets", pr, cfg, now)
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

// Only an open PR gets a row: a merged or closed one that the listing still
// returned must not have a next step computed from it, and neither must a PR
// whose state is missing.
func TestBuildDropsPRsThatAreNotOpen(t *testing.T) {
	pr := func(n int, state string) model.OpenPR {
		return model.OpenPR{PR: model.PR{Number: n, State: state, ReviewDecision: "APPROVED"}, HeadCommittedAt: ago(time.Hour)}
	}
	rows := Build("acme/widgets", []model.OpenPR{pr(1, "MERGED"), pr(2, "OPEN"), pr(3, "CLOSED"), pr(4, "")}, config.Repo{}, now)
	if len(rows) != 1 || rows[0].Number != 2 {
		t.Fatalf("rows = %+v, want only the open #2", rows)
	}
	if rows[0].HeadCommittedAt != ago(time.Hour) {
		t.Errorf("headCommittedAt = %q, want it carried from the PR", rows[0].HeadCommittedAt)
	}
}

func TestDiff(t *testing.T) {
	row := func(n int, edit func(*Row)) Row {
		r := ready()
		r.Number = n
		r.Next, r.NextReason = Next(r, config.Repo{}, now)
		if edit != nil {
			edit(&r)
			r.Next, r.NextReason = Next(r, config.Repo{}, now)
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

	// The command can only be trusted to restrict, so a row it moved to
	// queueable from anything else is marked, and its label shows both values.
	t.Run("raising to queueable is marked", func(t *testing.T) {
		got, err := Annotate(context.Background(), sh(`cat >/dev/null; echo '[{"number":8,"next":"queueable"},{"number":7,"next":"held"}]'`), rows())
		if err != nil {
			t.Fatal(err)
		}
		raised, held := got[1], got[0]
		if !raised.RaisedToQueueable() || raised.NextComputed != NextWaitCI || raised.NextLabel() != "queueable (computed: wait-ci)" {
			t.Errorf("raised row: raised=%v computed=%q label=%q", raised.RaisedToQueueable(), raised.NextComputed, raised.NextLabel())
		}
		if held.RaisedToQueueable() || held.NextLabel() != "held (computed: queueable)" {
			t.Errorf("restricted row: raised=%v label=%q", held.RaisedToQueueable(), held.NextLabel())
		}
	})

	t.Run("an override equal to the computed value is no override", func(t *testing.T) {
		// #7 is held and then put back; #8 is raised by its second patch.
		script := `cat >/dev/null; echo '[{"number":7,"next":"held"},{"number":7,"next":"queueable"},{"number":8,"next":"held"},{"number":8,"next":"queueable"}]'`
		got, err := Annotate(context.Background(), sh(script), rows())
		if err != nil {
			t.Fatal(err)
		}
		if got[0].NextComputed != "" || got[0].RaisedToQueueable() || got[0].NextLabel() != NextQueueable {
			t.Errorf("row put back to its computed next: %+v", got[0])
		}
		if !got[1].RaisedToQueueable() || got[1].NextComputed != NextWaitCI {
			t.Errorf("row raised by a later patch: next=%q computed=%q", got[1].Next, got[1].NextComputed)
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

// A command that is killed at the timeout can leave a child holding its output
// pipes open. The call still returns at the timeout, not when the child exits.
func TestAnnotateTimeoutWithLingeringChild(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh on this platform")
	}
	a := &config.Annotate{Command: []string{"sh", "-c", "sleep 3 & wait"}, Timeout: config.Duration(50 * time.Millisecond)}
	start := time.Now()
	_, err := Annotate(context.Background(), a, []Row{ready()})
	if err == nil || !strings.Contains(err.Error(), "timed out after 50ms") {
		t.Errorf("err = %v, want a timeout", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("Annotate returned after %s, want it back at the 50ms timeout", took)
	}
}

// A command that exits zero while a child still holds its output open has
// printed everything it will: its output is used, not discarded.
func TestAnnotateAcceptsOutputWhenChildLingers(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh on this platform")
	}
	a := &config.Annotate{Command: []string{"sh", "-c", `cat >/dev/null; echo '[{"number":7,"next":"held"}]'; sleep 3 &`}}
	start := time.Now()
	got, err := Annotate(context.Background(), a, []Row{ready()})
	if err != nil || got[0].Next != NextHeld {
		t.Fatalf("Annotate = %+v, %v; want the row held", got, err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("Annotate returned after %s, want it back once the command exited", took)
	}
}
