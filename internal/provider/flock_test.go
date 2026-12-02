package provider

import (
	"testing"
)

func TestCheckRuns(t *testing.T) {
	run := func(name, status, conclusion, started string, required bool) ghContext {
		c := ghContext{Typename: "CheckRun", Name: name, Status: status, Conclusion: conclusion, StartedAt: started, IsRequired: required}
		c.CheckSuite.WorkflowRun.Workflow.Name = "ci"
		c.CheckSuite.WorkflowRun.Event = "pull_request"
		return c
	}
	got := checkRuns([]ghContext{
		run("test", "COMPLETED", "FAILURE", "2026-01-01T00:00:00Z", true),
		run("test", "COMPLETED", "SUCCESS", "2026-01-01T01:00:00Z", true), // the re-run wins
		run("build", "IN_PROGRESS", "", "2026-01-01T00:00:00Z", true),
		run("lint", "COMPLETED", "CANCELLED", "2026-01-01T00:00:00Z", false),
		run("docs", "COMPLETED", "SKIPPED", "2026-01-01T00:00:00Z", false),
		run("boot", "COMPLETED", "STARTUP_FAILURE", "2026-01-01T00:00:00Z", false),
		{Typename: "StatusContext", Context: "deploy/preview", State: "ERROR", TargetURL: "https://example.test/1"},
		{}, // a node the API returned empty
	})

	want := []struct {
		name, bucket string
		required     bool
	}{
		{"boot", "fail", false}, {"build", "pending", true}, {"deploy/preview", "fail", false},
		{"docs", "skipping", false}, {"lint", "cancel", false}, {"test", "pass", true},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d checks, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		if got[i].Name != w.name || got[i].Bucket != w.bucket || got[i].Required != w.required {
			t.Errorf("check %d = %s/%s required=%v, want %s/%s required=%v",
				i, got[i].Name, got[i].Bucket, got[i].Required, w.name, w.bucket, w.required)
		}
	}
	if got[2].Link != "https://example.test/1" || got[5].Workflow != "ci" {
		t.Errorf("link/workflow not carried: %+v, %+v", got[2], got[5])
	}
}

func TestUnmergedBelow(t *testing.T) {
	entry := func(pos, num int, state string) ghStackEntry {
		e := ghStackEntry{Position: pos}
		e.PullRequest.Number, e.PullRequest.State = num, state
		return e
	}
	entries := []ghStackEntry{entry(3, 13, "OPEN"), entry(1, 11, "MERGED"), entry(4, 14, "OPEN"), entry(2, 12, "OPEN")}
	for pos, want := range map[int][]int{1: {}, 2: {}, 3: {12}, 4: {13, 12}} {
		got := unmergedBelow(entries, pos)
		if len(got) != len(want) {
			t.Errorf("position %d: got %v, want %v", pos, got, want)
			continue
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("position %d: got %v, want %v (nearest first)", pos, got, want)
			}
		}
	}
}
