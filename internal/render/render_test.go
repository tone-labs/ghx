package render

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/tone-labs/ghx/internal/flock"
	"github.com/tone-labs/ghx/internal/gate"
	"github.com/tone-labs/ghx/internal/model"
)

var update = flag.Bool("update", false, "update golden files")

// sampleNow is a fixed reference time for relative timestamps so the comment
// goldens stay stable. The sample's timestamps sit 1-2 days before it.
var sampleNow = time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)

func samplePR() *model.PR {
	return &model.PR{
		Number:         42,
		Title:          "Add xpath support",
		URL:            "https://github.com/o/r/pull/42",
		State:          "OPEN",
		IsDraft:        true,
		Author:         "alice",
		ReviewDecision: "CHANGES_REQUESTED",
		Reviews: []model.Review{
			{Author: "bob", State: "COMMENTED", SubmittedAt: "2026-01-01T00:00:00Z"},
			{Author: "bob", State: "CHANGES_REQUESTED", Body: "Needs work", SubmittedAt: "2026-01-02T00:00:00Z"},
			{Author: "ci-bot[bot]", IsBot: true, State: "APPROVED", SubmittedAt: "2026-01-01T12:00:00Z"},
		},
		Threads: []model.Thread{
			{
				ID: "T_open", Path: "src/a.ts", Line: 72, IsResolved: false,
				Comments: []model.Comment{
					{Author: "bob", CreatedAt: "2026-01-01T10:00:00Z", Body: "Why does this return element-not-found?"},
					{Author: "alice", CreatedAt: "2026-01-02T11:00:00Z", Body: "Good catch, fixing."},
				},
			},
			{
				ID: "T_resolved", Path: "src/b.ts", Line: 10, IsResolved: true, IsOutdated: true,
				Comments: []model.Comment{
					{Author: "lint-bot[bot]", IsBot: true, CreatedAt: "2026-01-01T09:00:00Z", Body: "nit: prefer const here for the long explanation that should be truncated in the compact view"},
				},
			},
		},
		Conversation: []model.Comment{
			{Author: "carol", CreatedAt: "2026-01-02T12:00:00Z", Body: "LGTM overall once threads are addressed."},
		},
	}
}

func TestCommentsGolden(t *testing.T) {
	var buf bytes.Buffer
	Comments(&buf, samplePR(), Options{BodyLines: defaultLines, Now: sampleNow})
	checkGolden(t, "comments_default.golden", buf.Bytes())
}

func TestCommentsFullGolden(t *testing.T) {
	var buf bytes.Buffer
	Comments(&buf, samplePR(), Options{BodyLines: 0, ShowConversation: true, Now: sampleNow})
	checkGolden(t, "comments_full.golden", buf.Bytes())
}

func TestRelativeTime(t *testing.T) {
	now := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	// empty, unparseable, and future timestamps all yield "".
	for _, ts := range []string{"", "not-a-time", "2026-01-11T00:00:00Z"} {
		if got := relativeTime(ts, now); got != "" {
			t.Errorf("relativeTime(%q) = %q, want \"\"", ts, got)
		}
	}
	// a past timestamp yields a humanized "… ago" string.
	if got := relativeTime("2026-01-08T12:00:00Z", now); !strings.HasSuffix(got, "ago") {
		t.Errorf("relativeTime(past) = %q, want a '… ago' string", got)
	}
}

func TestDisplayAuthor(t *testing.T) {
	if got := displayAuthor("github-actions[bot]"); got != "github-actions" {
		t.Errorf("displayAuthor(bot) = %q, want github-actions", got)
	}
	if got := displayAuthor("alice"); got != "alice" {
		t.Errorf("displayAuthor(human) = %q, want alice", got)
	}
}

const defaultLines = 2

// TestNoLineOverflow guards the wrapping bug class: at realistic widths, no
// rendered line may exceed the budget in terminal cells — in particular the
// wrapped comment bodies, whose "↳" reply marker is an ambiguous-width glyph a
// terminal may render two cells wide. Single-line structural rows (the BLUF
// status line, section/thread headers) are intentionally not wrapped, so the
// widths tested stay above their natural length. Width is set via Options.Width
// to avoid TTY detection.
func TestNoLineOverflow(t *testing.T) {
	for _, width := range []int{70, 80, 100, 120} {
		var buf bytes.Buffer
		Comments(&buf, samplePR(), Options{Width: width, BodyLines: 0, ShowConversation: true})
		for line := range strings.SplitSeq(strings.TrimRight(buf.String(), "\n"), "\n") {
			if w := cellWidth(line); w > width {
				t.Errorf("width=%d: line exceeds budget (%d cells): %q", width, w, line)
			}
		}
	}
}

// TestColorMode verifies --color plumbing: writing to a (non-TTY) buffer,
// `auto` and `never` stay plain while `always` forces ANSI escapes.
func TestColorMode(t *testing.T) {
	hasANSI := func(s string) bool { return strings.Contains(s, "\x1b[") }
	cases := []struct {
		mode    ColorMode
		wantSeq bool
	}{
		{ColorAuto, false},  // non-TTY → no color
		{ColorNever, false}, // explicitly off
		{ColorAlways, true}, // forced even when piped
	}
	for _, tc := range cases {
		var buf bytes.Buffer
		Comments(&buf, samplePR(), Options{Color: tc.mode, BodyLines: defaultLines})
		if got := hasANSI(buf.String()); got != tc.wantSeq {
			t.Errorf("Color=%d: ANSI present = %v, want %v", tc.mode, got, tc.wantSeq)
		}
	}
}

// TestGateGolden feeds real gate.Evaluate output into GateView, so the goldens
// pin the Evaluate→GateView path end-to-end (not a hand-authored Result).
func TestGateGolden(t *testing.T) {
	blockedPR := &model.PR{
		Number: 42, Title: "Add xpath support", URL: "https://github.com/o/r/pull/42",
		State: "OPEN", ReviewDecision: "CHANGES_REQUESTED", MergeStateStatus: "BLOCKED",
		Threads: []model.Thread{{IsResolved: false}, {IsResolved: false}},
	}
	blockedCk := &model.Checks{Counts: map[string]int{}, Failing: []model.Check{{Bucket: "fail"}}}
	var buf bytes.Buffer
	GateView(&buf, gate.Evaluate(blockedPR, blockedCk), ColorAuto)
	checkGolden(t, "gate_blocked.golden", buf.Bytes())

	mergeablePR := &model.PR{
		Number: 42, Title: "Add xpath support", URL: "https://github.com/o/r/pull/42",
		State: "OPEN", ReviewDecision: "APPROVED", MergeStateStatus: "CLEAN",
	}
	var buf2 bytes.Buffer
	GateView(&buf2, gate.Evaluate(mergeablePR, &model.Checks{Counts: map[string]int{}}), ColorAuto)
	checkGolden(t, "gate_mergeable.golden", buf2.Bytes())

	// UNSTABLE is the key fix: non-required checks are red but the PR still
	// merges, so the verdict is MERGEABLE with the reds flagged "not required".
	unstablePR := &model.PR{
		Number: 42, Title: "Add xpath support", URL: "https://github.com/o/r/pull/42",
		State: "OPEN", ReviewDecision: "APPROVED", MergeStateStatus: "UNSTABLE",
	}
	unstableCk := &model.Checks{Counts: map[string]int{"pending": 1}, Failing: []model.Check{{Bucket: "fail"}}}
	var bufU bytes.Buffer
	GateView(&bufU, gate.Evaluate(unstablePR, unstableCk), ColorAuto)
	checkGolden(t, "gate_unstable.golden", bufU.Bytes())

	// DIRTY surfaces the conflict row; CONFLICTING mergeable corroborates it.
	conflictPR := &model.PR{
		Number: 42, Title: "Add xpath support", URL: "https://github.com/o/r/pull/42",
		State: "OPEN", ReviewDecision: "APPROVED", MergeStateStatus: "DIRTY", Mergeable: "CONFLICTING",
	}
	var bufC bytes.Buffer
	GateView(&bufC, gate.Evaluate(conflictPR, &model.Checks{Counts: map[string]int{}}), ColorAuto)
	checkGolden(t, "gate_conflict.golden", bufC.Bytes())

	// The canonical squishy case: gated on an approval that hasn't landed, with
	// unresolved threads alongside. Review is the firm gate (✗); the threads are
	// advisory (○) — surfaced, but not blocking, for a consumer to weigh.
	approvalPendingPR := &model.PR{
		Number: 42, Title: "Add xpath support", URL: "https://github.com/o/r/pull/42",
		State: "OPEN", ReviewDecision: "REVIEW_REQUIRED", MergeStateStatus: "BLOCKED",
		Threads: []model.Thread{{IsResolved: false}, {IsResolved: false}},
	}
	var bufA bytes.Buffer
	GateView(&bufA, gate.Evaluate(approvalPendingPR, &model.Checks{Counts: map[string]int{}}), ColorAuto)
	checkGolden(t, "gate_approval_pending.golden", bufA.Bytes())

	// Mergeable per GitHub, but a human left threads open — must still surface
	// them (○), not hide them behind the ✓ headline.
	mergeableOpenThreadsPR := &model.PR{
		Number: 42, Title: "Add xpath support", URL: "https://github.com/o/r/pull/42",
		State: "OPEN", ReviewDecision: "APPROVED", MergeStateStatus: "CLEAN",
		Threads: []model.Thread{{IsResolved: false}},
	}
	var bufM bytes.Buffer
	GateView(&bufM, gate.Evaluate(mergeableOpenThreadsPR, &model.Checks{Counts: map[string]int{}}), ColorAuto)
	checkGolden(t, "gate_mergeable_threads.golden", bufM.Bytes())

	// Merged is terminal: purple MERGED headline, breakdown still shown.
	mergedPR := &model.PR{
		Number: 42, Title: "Add xpath support", URL: "https://github.com/o/r/pull/42",
		State: "MERGED", ReviewDecision: "APPROVED",
		Threads: []model.Thread{{IsResolved: false}},
	}
	var buf3 bytes.Buffer
	GateView(&buf3, gate.Evaluate(mergedPR, &model.Checks{Counts: map[string]int{}}), ColorAuto)
	checkGolden(t, "gate_merged.golden", buf3.Bytes())

	// Closed (unmerged) is terminal too: red CLOSED headline, breakdown shown.
	closedPR := &model.PR{
		Number: 42, Title: "Add xpath support", URL: "https://github.com/o/r/pull/42",
		State: "CLOSED", ReviewDecision: "CHANGES_REQUESTED",
	}
	var buf4 bytes.Buffer
	GateView(&buf4, gate.Evaluate(closedPR, &model.Checks{Counts: map[string]int{}}), ColorAuto)
	checkGolden(t, "gate_closed.golden", buf4.Bytes())
}

func TestChecksGolden(t *testing.T) {
	ck := &model.Checks{
		Counts: map[string]int{"pass": 3, "fail": 1, "pending": 2},
		Total:  6,
		Failing: []model.Check{
			{Name: "lint", Bucket: "fail", State: "FAILURE", Workflow: "CI", Link: "https://x/runs/1"},
		},
	}
	var buf bytes.Buffer
	ChecksView(&buf, 42, ck, ColorAuto)
	checkGolden(t, "checks.golden", buf.Bytes())
}

func TestChecksColor(t *testing.T) {
	ck := &model.Checks{
		Counts: map[string]int{"pass": 1, "fail": 1}, Total: 2,
		Failing: []model.Check{{Name: "lint", Bucket: "fail"}},
	}
	var on, off bytes.Buffer
	ChecksView(&on, 1, ck, ColorAlways)
	ChecksView(&off, 1, ck, ColorNever)
	if !strings.Contains(on.String(), "\x1b[") {
		t.Error("ColorAlways should emit ANSI")
	}
	if strings.Contains(off.String(), "\x1b[") {
		t.Error("ColorNever should not emit ANSI")
	}
}

func checkGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden (run `go test -update` to create): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("output mismatch for %s\n--- got ---\n%s\n--- want ---\n%s", name, got, want)
	}
}

func sampleFlock() []flock.Row {
	return []flock.Row{
		{Number: 42, Title: "Add xpath support", ReviewDecision: "APPROVED", Checks: flock.Checks{Pass: 8},
			Next: flock.NextQueueable, NextReason: "approved, checks green"},
		{Number: 107, Title: "Rework the sprocket cache", ReviewDecision: "REVIEW_REQUIRED",
			Checks: flock.Checks{Pass: 5, Fail: 1, Pending: 2}, Threads: flock.Threads{Unresolved: 3, Blocking: 1},
			Next: flock.NextFixCI, NextReason: "failing: lint"},
		{Number: 9, Title: "Docs", Next: flock.NextDraft, NextReason: "marked draft"},
	}
}

// sampleFlockGroups is a flock with every group, a stack, an overridden next
// and a title too long for a row.
func sampleFlockGroups() []flock.Row {
	stack := func(below ...int) *flock.Stack { return &flock.Stack{Number: 3, UnmergedBelow: below} }
	return []flock.Row{
		{Number: 131, Title: "Sketch a plugin loader", Next: flock.NextDraft, NextReason: "marked draft"},
		{Number: 128, Title: "Teach the gear planner about reverse", Stack: stack(127, 126), ReviewDecision: "APPROVED",
			Checks: flock.Checks{Pass: 140}, Next: flock.NextWaitStack, NextReason: "waiting on #127 below it in the stack"},
		{Number: 127, Title: "Split the gear planner out of the sprocket package so that it can be tested on its own",
			Stack: stack(126), ReviewDecision: "REVIEW_REQUIRED", Checks: flock.Checks{Pass: 140},
			Next: flock.NextNeedsReview, NextReason: "review required from alice"},
		{Number: 126, Title: "Add a gear planner", Stack: stack(), Checks: flock.Checks{Pass: 92, Pending: 32},
			Next: flock.NextWaitCI, NextReason: "required checks pending: build, test"},
		{Number: 120, Title: "Rework the sprocket cache", ReviewDecision: "REVIEW_REQUIRED",
			Checks: flock.Checks{Pass: 5, Fail: 1, Pending: 2}, Threads: flock.Threads{Unresolved: 3, Blocking: 1},
			Next: flock.NextFixCI, NextReason: "failing: lint"},
		{Number: 118, Title: "Rename widget to gadget", ReviewDecision: "CHANGES_REQUESTED", Checks: flock.Checks{Pass: 8},
			Next: flock.NextNeedsReview, NextReason: "changes requested"},
		{Number: 115, Title: "Cut the 2.0 release", ReviewDecision: "APPROVED", Checks: flock.Checks{Pass: 8},
			Next: flock.NextHeld, NextComputed: flock.NextQueueable, NextReason: "release freeze"},
		{Number: 107, Title: "Bump the gear ratio", ReviewDecision: "APPROVED", Checks: flock.Checks{Pass: 8},
			Next: flock.NextInQueue, NextReason: "in the merge queue at position 1 (queued)"},
		{Number: 99, Title: "Wire the flux coupling", ReviewDecision: "APPROVED", Checks: flock.Checks{Pass: 140},
			Next: flock.NextWaitCI, NextReason: "GitHub reports the merge blocked; a required check may not have reported yet"},
		{Number: 42, Title: "Add xpath support", ReviewDecision: "APPROVED", Checks: flock.Checks{Pass: 8},
			Next: flock.NextQueueable, NextReason: "approved, checks green"},
		{Number: 9, Title: "Docs", Next: flock.NextDraft, NextReason: "marked draft"},
	}
}

// sampleFlockLong is a flock whose titles and reasons are both longer than a
// row has room for.
func sampleFlockLong() []flock.Row {
	return []flock.Row{
		{Number: 212, Title: "Teach the sprocket planner to schedule reverse gears across every axle",
			ReviewDecision: "APPROVED", Checks: flock.Checks{Pass: 140},
			Next: flock.NextWaitCI, NextReason: "GitHub reports the merge blocked; a required check may not have reported yet"},
		{Number: 208, Title: "Move the widget cache behind the gadget interface and drop the old path",
			Checks: flock.Checks{Pass: 120, Fail: 2, Pending: 18},
			Next:   flock.NextFixCI, NextReason: "required checks failing: build (linux), build (darwin), +1 more"},
		{Number: 42, Title: "Add xpath support", ReviewDecision: "APPROVED", Checks: flock.Checks{Pass: 8},
			Next: flock.NextQueueable, NextReason: "approved, checks green"},
	}
}

func flockView(rows []flock.Row, opts FlockOptions) string {
	var buf bytes.Buffer
	FlockView(&buf, "acme/widgets", rows, opts)
	return buf.String()
}

func TestFlockGolden(t *testing.T) {
	for name, width := range map[string]int{"flock_wide.golden": 120, "flock_narrow.golden": 72} {
		got := flockView(sampleFlockGroups(), FlockOptions{Color: ColorNever, Width: width})
		checkGolden(t, name, []byte(got))
		for _, line := range strings.Split(got, "\n") {
			if w := colWidth(line); w > width {
				t.Errorf("%s: a row is %d cells wide, over the %d asked for: %q", name, w, width, line)
			}
		}
	}

	if got, want := flockView(nil, FlockOptions{Color: ColorNever}), "flock  acme/widgets  ·  0 open\n"; got != want {
		t.Errorf("empty flock = %q, want %q", got, want)
	}
	// A buffer is no terminal: the fallback width applies. Titles longer than
	// the row has room for keep their minimum, and the reason gives way.
	fallback := flockView(sampleFlockLong(), FlockOptions{Color: ColorNever})
	checkGolden(t, "flock_fallback.golden", []byte(fallback))
	for _, line := range strings.Split(fallback, "\n") {
		if w := colWidth(line); w > flockFallbackWidth {
			t.Errorf("fallback: a row is %d cells wide, over %d: %q", w, flockFallbackWidth, line)
		}
	}
	if kept := "Teach the sprocket planner to schedule reverse ge…"; colWidth(kept) != flockTitleMin || !strings.Contains(fallback, kept) {
		t.Errorf("fallback: want the title cut at %d cells as %q (%d cells), got\n%s", flockTitleMin, kept, colWidth(kept), fallback)
	}
	// One PR in one group still gets its group header.
	one := flockView(sampleFlock()[:1], FlockOptions{Color: ColorNever})
	if want := "flock  acme/widgets  ·  1 open · 1 ready\n\nREADY\n  #42  Add xpath support  approved, checks green\n"; one != want {
		t.Errorf("one-row flock = %q, want %q", one, want)
	}
}

// The old one-listing layout stays available.
func TestFlockFlatGolden(t *testing.T) {
	checkGolden(t, "flock_flat.golden", []byte(flockView(sampleFlock(), FlockOptions{Color: ColorNever, Flat: true})))
	if got := flockView(nil, FlockOptions{Color: ColorNever, Flat: true}); got != "flock  acme/widgets  ·  0 PRs open\n" {
		t.Errorf("empty flat flock = %q", got)
	}
}

// Color adds only escape sequences: without them the colored table is the
// plain one, so nothing is said by color alone.
func TestFlockColorIsOnlyDecoration(t *testing.T) {
	plain := flockView(sampleFlockGroups(), FlockOptions{Color: ColorNever, Width: 120})
	colored := flockView(sampleFlockGroups(), FlockOptions{Color: ColorAlways, Width: 120})
	if !strings.Contains(colored, "\x1b[") || strings.Contains(plain, "\x1b[") {
		t.Fatal("ColorAlways should emit ANSI and ColorNever none")
	}
	if got := regexp.MustCompile(`\x1b\[[0-9;]*m`).ReplaceAllString(colored, ""); got != plain {
		t.Errorf("colored table minus its escapes differs from the plain one:\n%s\n--- plain ---\n%s", got, plain)
	}
}

// A PR stacked directly on another PR of its group is listed under it.
func TestFlockNestsStackWithinGroup(t *testing.T) {
	stack := func(below ...int) *flock.Stack { return &flock.Stack{UnmergedBelow: below} }
	rows := []flock.Row{
		{Number: 5, Title: "top", Stack: stack(4, 3, 2), Next: flock.NextWaitStack, NextReason: "waiting on #4"},
		{Number: 4, Title: "middle", Stack: stack(3, 2), Next: flock.NextWaitStack, NextReason: "waiting on #3"},
		{Number: 3, Title: "bottom", Stack: stack(2), Next: flock.NextWaitCI, NextReason: "1 check pending"},
		{Number: 2, Title: "base", Stack: stack(), Next: flock.NextQueueable, NextReason: "approved"}, // another group
		{Number: 1, Title: "alone", Next: flock.NextWaitCI, NextReason: "1 check pending"},
	}
	got := flockView(rows, FlockOptions{Color: ColorNever, Width: 80})
	want := "flock  acme/widgets  ·  5 open · 1 ready · 4 waiting\n" +
		"\nREADY\n" +
		"  #2  base      approved\n" +
		"\nWAITING\n" +
		"  #3  bottom    1 check pending\n" +
		"  #4  └ middle  waiting on #3\n" +
		"  #5    └ top   waiting on #4\n" +
		"  #1  alone     1 check pending\n"
	if got != want {
		t.Errorf("stack nesting:\n%s\n--- want ---\n%s", got, want)
	}
}

// A next the annotate command overrode is shown with what ghx computed, in
// both layouts.
func TestFlockViewShowsOverriddenNext(t *testing.T) {
	rows := []flock.Row{
		{Number: 1, Title: "a", Next: flock.NextHeld, NextComputed: flock.NextQueueable, NextReason: "release freeze"},
		{Number: 2, Title: "b", Next: flock.NextQueueable, NextComputed: flock.NextHeld, NextReason: "waved through"},
		{Number: 3, Title: "c", Next: flock.NextQueueable, NextReason: "approved, checks green"},
		{Number: 4, Title: "d", Next: flock.NextHeld, NextComputed: flock.NextQueueable},
	}
	got := flockView(rows, FlockOptions{Color: ColorNever, Width: 100})
	for _, want := range []string{
		"#1  a  release freeze · held (computed: queueable)\n",
		"#2  b  waved through · queueable (computed: held)\n",
		"#3  c  approved, checks green\n",
		"#4  d  held (computed: queueable)\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("flock view lacks %q:\n%s", want, got)
		}
	}
	flat := flockView(rows, FlockOptions{Color: ColorNever, Flat: true})
	for _, want := range []string{
		"#1  held (computed: queueable)  ",
		"#2  queueable (computed: held)  ",
		"#3  queueable                   ",
	} {
		if !strings.Contains(flat, want) {
			t.Errorf("flat flock view lacks %q:\n%s", want, flat)
		}
	}
}

func TestEllipsize(t *testing.T) {
	for _, tt := range []struct {
		in    string
		width int
		want  string
	}{
		{"short", 10, "short"},
		{"exactly10!", 10, "exactly10!"},
		{"a longer title", 10, "a longer…"}, // the space before the cut is dropped
		{"abcdefghijkl", 10, "abcdefghi…"},
		{"日本語のタイトル", 7, "日本語…"}, // wide runes count two cells each
		{"abc", 1, "…"},
		{"abc", 0, ""},
	} {
		if got := ellipsize(tt.in, tt.width); got != tt.want || colWidth(got) > max(tt.width, 0) {
			t.Errorf("ellipsize(%q, %d) = %q, want %q", tt.in, tt.width, got, tt.want)
		}
	}
}

func TestFlockEvent(t *testing.T) {
	base := flock.Event{Time: "2026-01-03T15:04:05Z", Number: 42, Title: "Add xpath support"}
	tests := []struct {
		edit func(*flock.Event)
		want string
	}{
		{func(e *flock.Event) {
			e.Event, e.From, e.To, e.NextReason = flock.EventNext, flock.NextWaitCI, flock.NextQueueable, "approved, checks green"
		}, "15:04:05  #42  next wait-ci → queueable  (approved, checks green)  Add xpath support\n"},
		{func(e *flock.Event) { e.Event, e.To = flock.EventChecks, "fail" }, "15:04:05  #42  checks fail  Add xpath support\n"},
		{func(e *flock.Event) { e.Event, e.To = flock.EventReview, "APPROVED" }, "15:04:05  #42  review - → approved  Add xpath support\n"},
		{func(e *flock.Event) { e.Event = flock.EventMerged }, "15:04:05  #42  merged  Add xpath support\n"},
	}
	for _, tt := range tests {
		e := base
		tt.edit(&e)
		var buf bytes.Buffer
		FlockEvent(&buf, e)
		if buf.String() != tt.want {
			t.Errorf("FlockEvent = %q, want %q", buf.String(), tt.want)
		}
	}
}
