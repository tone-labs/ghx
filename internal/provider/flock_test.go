package provider

import (
	"strings"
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

// The author goes into the search query as text, so anything but a login must
// be refused: a value with a space or a colon would add a qualifier of its own.
func TestOpenPRSearch(t *testing.T) {
	for author, want := range map[string]string{
		"":              "repo:acme/widgets is:pr is:open sort:created-desc",
		"@me":           "repo:acme/widgets is:pr is:open sort:created-desc author:@me",
		"alice":         "repo:acme/widgets is:pr is:open sort:created-desc author:alice",
		"alice-b_c2":    "repo:acme/widgets is:pr is:open sort:created-desc author:alice-b_c2",
		"some-bot[bot]": "repo:acme/widgets is:pr is:open sort:created-desc author:some-bot[bot]",
		"app/some-bot":  "repo:acme/widgets is:pr is:open sort:created-desc author:app/some-bot",
	} {
		got, err := openPRSearch("acme/widgets", author)
		if err != nil || got != want {
			t.Errorf("openPRSearch(%q) = %q, %v; want %q", author, got, err, want)
		}
	}
	for _, author := range []string{
		"x repo:other/repo", "x\trepo:other/repo", "x\nrepo:other/repo", `x"`, "x:y", "repo:other/repo",
		"-alice", "@you", " alice", "alice ", "a/b", "x[bot]y", "al,ice",
	} {
		got, err := openPRSearch("acme/widgets", author)
		if err == nil || got != "" || !strings.Contains(err.Error(), "is not a login") {
			t.Errorf("openPRSearch(%q) = %q, %v; want it refused", author, got, err)
		}
	}
}

func TestHeadCommittedAt(t *testing.T) {
	pr := ghFlockPR{HeadRefOid: "abc"}
	if got := pr.headCommittedAt(); got != "" {
		t.Errorf("no commits listed: %q, want empty", got)
	}
	pr.Commits.Nodes = append(pr.Commits.Nodes, struct {
		Commit struct {
			OID           string `json:"oid"`
			CommittedDate string `json:"committedDate"`
		} `json:"commit"`
	}{})
	pr.Commits.Nodes[0].Commit.OID, pr.Commits.Nodes[0].Commit.CommittedDate = "abc", "2026-01-03T15:00:00Z"
	if got := pr.headCommittedAt(); got != "2026-01-03T15:00:00Z" {
		t.Errorf("head commit listed: %q", got)
	}
	// A push between the two fields being read: the listed commit is not the head.
	pr.HeadRefOid = "def"
	if got := pr.headCommittedAt(); got != "" {
		t.Errorf("listed commit is not the head: %q, want empty", got)
	}
}
