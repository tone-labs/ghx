// Package flockfake is an in-memory GitHub for tests of the flock read path:
// it answers the GraphQL queries that path sends from a set of pull requests a
// test can edit between reads, and counts what it was asked.
package flockfake

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// The kinds of query the fake tells apart, for Count and Fail.
const (
	KindList    = "list"    // the listing: a search, or PRs named by number
	KindDetail  = "detail"  // one PR in full
	KindChecks  = "checks"  // a further page of one PR's checks
	KindThreads = "threads" // a further page of one PR's review threads
	KindMerge   = "merge"   // the merge-state refresh
	KindStates  = "states"  // the states of PRs that left the listing
)

// PR is one pull request the fake serves. New fills in what a test leaves
// zero: an open, mergeable PR into main with no checks.
type PR struct {
	Number          int
	Title           string
	State           string // OPEN | CLOSED | MERGED
	Draft           bool
	Head            string
	HeadCommittedAt string
	Base            string
	UpdatedAt       string
	ReviewDecision  string
	Mergeable       string
	MergeState      string
	AutoMerge       bool
	Queue           *Queue
	Labels          []string
	Reviewers       []string // logins of requested reviewers
	Threads         []Thread
	Checks          []Check
	Stack           *Stack

	// RollupState and ChecksTotal, when set, replace the rollup state and the
	// check total the fake would compute from Checks.
	RollupState string
	ChecksTotal int
	// LaggingCommit makes the PR's commit list end at a commit that is not
	// its head, as GitHub's does for a moment after a push.
	LaggingCommit bool
}

// Queue is a merge-queue entry.
type Queue struct {
	Position int
	State    string
}

// Thread is a review thread.
type Thread struct {
	Resolved bool
	Author   string
}

// Check is a check run. Conclusion counts once Status is COMPLETED.
type Check struct {
	Name       string
	Status     string
	Conclusion string
	Required   bool
}

// Stack is a PR's place in a stack and the stack's entries.
type Stack struct {
	Number   int
	Position int
	Entries  []StackEntry
}

// StackEntry is one PR of a stack.
type StackEntry struct {
	Position int
	Number   int
	State    string
}

// GitHub serves a set of PRs. Its zero value is not usable; call New.
type GitHub struct {
	// Fail, when set, is called before each query is answered; an error it
	// returns is the query's result. n counts the queries of that kind from 1.
	// It may edit the PRs, which is how a test changes one between two queries.
	Fail func(kind string, n int) error

	mu     sync.Mutex
	prs    map[int]*PR
	counts map[string]int
}

// New returns a fake serving prs.
func New(prs ...PR) *GitHub {
	g := &GitHub{prs: map[int]*PR{}, counts: map[string]int{}}
	for _, pr := range prs {
		g.Add(pr)
	}
	return g
}

// Add starts serving pr.
func (g *GitHub) Add(pr PR) {
	def := func(s *string, v string) {
		if *s == "" {
			*s = v
		}
	}
	def(&pr.Title, fmt.Sprintf("PR %d", pr.Number))
	def(&pr.State, "OPEN")
	def(&pr.Head, fmt.Sprintf("head-%d", pr.Number))
	def(&pr.HeadCommittedAt, "2026-01-01T00:00:00Z")
	def(&pr.Base, "main")
	def(&pr.UpdatedAt, "2026-01-01T00:00:00Z")
	def(&pr.Mergeable, "MERGEABLE")
	def(&pr.MergeState, "CLEAN")
	g.mu.Lock()
	defer g.mu.Unlock()
	g.prs[pr.Number] = &pr
}

// Edit changes the PR numbered num.
func (g *GitHub) Edit(num int, change func(*PR)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	change(g.prs[num])
}

// Queries is how many queries the fake has been sent.
func (g *GitHub) Queries() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	total := 0
	for _, n := range g.counts {
		total += n
	}
	return total
}

// Count is how many queries of kind the fake has been sent.
func (g *GitHub) Count(kind string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.counts[kind]
}

var (
	onePR      = regexp.MustCompile(`pullRequest\(number:(\d+)\)`)
	aliasedPR  = regexp.MustCompile(`p(\d+): pullRequest`)
	firstPage  = regexp.MustCompile(`contexts\(first:(\d+)`)
	afterPage  = regexp.MustCompile(`after:"(\d+)"`)
	searchPage = regexp.MustCompile(`search\([^)]*first:(\d+)`)
)

const threadPage = 100

// DoWithContext answers one query of the flock read path.
func (g *GitHub) DoWithContext(ctx context.Context, query string, vars map[string]any, resp any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	kind := kindOf(query)
	g.mu.Lock()
	g.counts[kind]++
	n := g.counts[kind]
	g.mu.Unlock()
	if g.Fail != nil {
		if err := g.Fail(kind, n); err != nil {
			return err
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()

	switch kind {
	case KindList:
		if strings.Contains(query, "search(") {
			return fill(resp, map[string]any{"search": g.search(query, vars)})
		}
		return g.aliased(query, resp, func(pr *PR) map[string]any { return pick(pr.body(), prSelection(query)) })
	case KindMerge:
		return g.aliased(query, resp, func(pr *PR) map[string]any {
			return map[string]any{"mergeable": pr.Mergeable, "mergeStateStatus": pr.MergeState}
		})
	case KindStates:
		return g.aliased(query, resp, func(pr *PR) map[string]any { return map[string]any{"state": pr.State} })
	case KindThreads:
		pr, err := g.pr(vars["pr"].(int))
		if err != nil {
			return err
		}
		start, _ := strconv.Atoi(vars["cursor"].(string))
		return one(resp, map[string]any{"reviewThreads": pr.threads(start)})
	}

	// A detail query, or a page of one PR's checks.
	num, _ := strconv.Atoi(onePR.FindStringSubmatch(query)[1])
	pr, err := g.pr(num)
	if err != nil {
		return err
	}
	body := pr.body()
	if m := firstPage.FindStringSubmatch(query); m != nil && len(pr.Checks) > 0 {
		size, _ := strconv.Atoi(m[1])
		start := 0
		if a := afterPage.FindStringSubmatch(query); a != nil {
			start, _ = strconv.Atoi(a[1])
		}
		body["statusCheckRollup"].(map[string]any)["contexts"] = pr.contexts(start, size)
	}
	return one(resp, pick(body, prSelection(query)))
}

func kindOf(query string) string {
	switch {
	case strings.Contains(query, "search("), strings.Contains(query, "...flockLight"):
		return KindList
	case strings.Contains(query, "...flockPR"):
		return KindDetail
	case strings.Contains(query, "reviewThreads(first:100, after:$cursor)"):
		return KindThreads
	case strings.Contains(query, "contexts(first:"):
		return KindChecks
	case strings.Contains(query, "{ mergeable mergeStateStatus }"):
		return KindMerge
	default:
		return KindStates
	}
}

func (g *GitHub) pr(num int) (*PR, error) {
	pr, ok := g.prs[num]
	if !ok {
		return nil, fmt.Errorf("could not resolve to a PullRequest with the number of %d", num)
	}
	return pr, nil
}

// search lists the open PRs, newest (highest number) first, a page at a time.
func (g *GitHub) search(query string, vars map[string]any) map[string]any {
	var open []*PR
	for _, pr := range g.prs {
		if pr.State == "OPEN" {
			open = append(open, pr)
		}
	}
	sort.Slice(open, func(i, j int) bool { return open[i].Number > open[j].Number })

	size := len(open)
	if m := searchPage.FindStringSubmatch(query); m != nil {
		size, _ = strconv.Atoi(m[1])
	}
	start := 0
	if c, ok := vars["cursor"].(*string); ok && c != nil {
		start, _ = strconv.Atoi(*c)
	}
	end := min(start+size, len(open))
	nodes := make([]map[string]any, 0, end-start)
	for _, pr := range open[start:end] {
		nodes = append(nodes, pick(pr.body(), prSelection(query)))
	}
	return map[string]any{
		"issueCount": len(open),
		"pageInfo":   map[string]any{"hasNextPage": end < len(open), "endCursor": strconv.Itoa(end)},
		"nodes":      nodes,
	}
}

// aliased answers a query that names PRs as p<number> aliases.
func (g *GitHub) aliased(query string, resp any, body func(*PR) map[string]any) error {
	repo := map[string]any{}
	for _, m := range aliasedPR.FindAllStringSubmatch(query, -1) {
		num, _ := strconv.Atoi(m[1])
		pr, err := g.pr(num)
		if err != nil {
			return err
		}
		repo["p"+m[1]] = body(pr)
	}
	return fill(resp, map[string]any{"repository": repo})
}

// selection is the fields a query selects on one object, by response key,
// each with the selection on its own value.
type selection map[string]selection

var (
	fragmentDef = regexp.MustCompile(`fragment (\w+) on \w+ \{`)
	prBlock     = regexp.MustCompile(`pullRequest\(number:[^)]*\) \{|nodes \{ \.\.\.flockLight`)
	token       = regexp.MustCompile(`\.\.\. on \w+|\.\.\.\w+|\w+: \w+|\w+|[{}()]`)
)

// prSelection is what query selects on a pull request: the block after its
// first pullRequest(number:) field, or a search's nodes.
func prSelection(query string) selection {
	fragments := map[string]string{}
	for _, m := range fragmentDef.FindAllStringSubmatchIndex(query, -1) {
		fragments[query[m[2]:m[3]]] = query[m[1]:]
	}
	loc := prBlock.FindStringIndex(query)
	if loc == nil {
		return selection{}
	}
	block := query[loc[1]:]
	if strings.HasSuffix(query[loc[0]:loc[1]], "...flockLight") {
		block = "...flockLight }"
	}
	out := selection{}
	parseSelection(token.FindAllString(block, -1), fragments, out)
	return out
}

// parseSelection reads the fields of one block, whose opening brace is already
// consumed, into out, and returns the tokens after its closing brace. A
// fragment spread or an inline fragment adds its fields to the same object.
func parseSelection(toks []string, fragments map[string]string, out selection) []string {
	last := ""
	for len(toks) > 0 {
		t := toks[0]
		toks = toks[1:]
		switch {
		case t == "}":
			return toks
		case t == "(": // arguments: skip to the matching parenthesis
			for len(toks) > 0 && toks[0] != ")" {
				toks = toks[1:]
			}
			if len(toks) > 0 {
				toks = toks[1:]
			}
		case t == "{":
			toks = parseSelection(toks, fragments, out[last])
		case strings.HasPrefix(t, "... on "):
			toks = parseSelection(toks[1:], fragments, out)
		case strings.HasPrefix(t, "..."):
			parseSelection(token.FindAllString(fragments[t[3:]], -1), fragments, out)
		default:
			last = t
			if alias, _, ok := strings.Cut(t, ": "); ok {
				last = alias
			}
			if out[last] == nil {
				out[last] = selection{}
			}
		}
	}
	return nil
}

// pick keeps the parts of v that sel selects, so a field missing from a query
// is missing from its answer.
func pick(v any, sel selection) map[string]any {
	body, _ := v.(map[string]any)
	out := make(map[string]any, len(sel))
	for key, sub := range sel {
		switch val := body[key].(type) {
		case nil:
		case map[string]any:
			out[key] = pick(val, sub)
		case []map[string]any:
			items := make([]map[string]any, len(val))
			for i, item := range val {
				items[i] = pick(item, sub)
			}
			out[key] = items
		default:
			out[key] = val
		}
	}
	return out
}

// body is every PR field the flock queries may select, apart from the checks.
func (pr *PR) body() map[string]any {
	labels := make([]map[string]any, 0, len(pr.Labels))
	for _, l := range pr.Labels {
		labels = append(labels, map[string]any{"name": l})
	}
	reviewers := make([]map[string]any, 0, len(pr.Reviewers))
	for _, r := range pr.Reviewers {
		reviewers = append(reviewers, map[string]any{"requestedReviewer": map[string]any{"__typename": "User", "login": r}})
	}
	body := map[string]any{
		"id":               fmt.Sprintf("PR_%d", pr.Number),
		"number":           pr.Number,
		"title":            pr.Title,
		"url":              fmt.Sprintf("https://github.com/acme/widgets/pull/%d", pr.Number),
		"state":            pr.State,
		"isDraft":          pr.Draft,
		"author":           map[string]any{"login": "alice"},
		"reviewDecision":   pr.ReviewDecision,
		"mergeable":        pr.Mergeable,
		"mergeStateStatus": pr.MergeState,
		"headRefOid":       pr.Head,
		"commits": map[string]any{"nodes": []map[string]any{
			{"commit": map[string]any{"oid": pr.lastCommit(), "committedDate": pr.HeadCommittedAt}},
		}},
		"baseRefName":    pr.Base,
		"updatedAt":      pr.UpdatedAt,
		"labels":         map[string]any{"nodes": labels},
		"reviewRequests": map[string]any{"nodes": reviewers},
		"reviewThreads":  pr.threads(0),
	}
	if pr.AutoMerge {
		body["autoMergeRequest"] = map[string]any{"mergeMethod": "SQUASH", "enabledAt": "2026-01-01T00:00:00Z"}
	}
	if q := pr.Queue; q != nil {
		body["mergeQueueEntry"] = map[string]any{"position": q.Position, "state": q.State}
	}
	if s := pr.Stack; s != nil {
		entries := make([]map[string]any, 0, len(s.Entries))
		for _, e := range s.Entries {
			entries = append(entries, map[string]any{
				"position":    e.Position,
				"pullRequest": map[string]any{"number": e.Number, "state": e.State},
			})
		}
		body["stack"] = map[string]any{"number": s.Number, "size": len(s.Entries), "entries": map[string]any{"nodes": entries}}
		body["stackEntry"] = map[string]any{"position": s.Position}
	}
	if len(pr.Checks) > 0 {
		body["statusCheckRollup"] = pr.rollup()
	}
	return body
}

func (pr *PR) lastCommit() string {
	if pr.LaggingCommit {
		return "before-" + pr.Head
	}
	return pr.Head
}

func (pr *PR) threads(start int) map[string]any {
	end := min(start+threadPage, len(pr.Threads))
	nodes := make([]map[string]any, 0, end-start)
	for i := start; i < end; i++ {
		t := pr.Threads[i]
		nodes = append(nodes, map[string]any{
			"id":         fmt.Sprintf("T_%d_%d", pr.Number, i),
			"isResolved": t.Resolved,
			"comments": map[string]any{"nodes": []map[string]any{
				{"author": map[string]any{"login": t.Author, "__typename": "User"}},
			}},
		})
	}
	return map[string]any{
		"totalCount": len(pr.Threads),
		"pageInfo":   map[string]any{"hasNextPage": end < len(pr.Threads), "endCursor": strconv.Itoa(end)},
		"nodes":      nodes,
	}
}

func (c Check) state() string {
	if c.Status == "COMPLETED" {
		return c.Conclusion
	}
	return c.Status
}

// rollup is the checks' overall state and how many are in each state.
func (pr *PR) rollup() map[string]any {
	byState := map[string]int{}
	state := "SUCCESS"
	for _, c := range pr.Checks {
		byState[c.state()]++
		switch c.state() {
		case "FAILURE", "TIMED_OUT", "CANCELLED", "STARTUP_FAILURE", "ACTION_REQUIRED":
			state = "FAILURE"
		case "SUCCESS", "SKIPPED", "NEUTRAL":
		default:
			if state != "FAILURE" {
				state = "PENDING"
			}
		}
	}
	counts := make([]map[string]any, 0, len(byState))
	for s, n := range byState {
		counts = append(counts, map[string]any{"state": s, "count": n})
	}
	if pr.RollupState != "" {
		state = pr.RollupState
	}
	total := len(pr.Checks)
	if pr.ChecksTotal != 0 {
		total = pr.ChecksTotal
	}
	return map[string]any{
		"state": state,
		"counts": map[string]any{
			"totalCount":                 total,
			"checkRunCountsByState":      counts,
			"statusContextCountsByState": []map[string]any{},
		},
	}
}

func (pr *PR) contexts(start, size int) map[string]any {
	end := min(start+size, len(pr.Checks))
	nodes := make([]map[string]any, 0, end-start)
	for _, c := range pr.Checks[start:end] {
		nodes = append(nodes, map[string]any{
			"__typename": "CheckRun", "name": c.Name, "status": c.Status, "conclusion": c.Conclusion,
			"startedAt": "2026-01-01T00:00:00Z", "isRequired": c.Required,
		})
	}
	return map[string]any{
		"pageInfo": map[string]any{"hasNextPage": end < len(pr.Checks), "endCursor": strconv.Itoa(end)},
		"nodes":    nodes,
	}
}

func one(resp any, pr map[string]any) error {
	return fill(resp, map[string]any{"repository": map[string]any{"pullRequest": pr}})
}

func fill(resp any, body map[string]any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, resp)
}
