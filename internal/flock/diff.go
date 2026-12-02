package flock

import "sort"

// The kinds of Event.
const (
	EventOpened   = "opened"   // a PR joined the flock
	EventNext     = "next"     // its next step changed (From → To)
	EventChecks   = "checks"   // the checks it was waiting on finished (To: pass | fail)
	EventReview   = "review"   // its review decision changed (From → To)
	EventDequeued = "dequeued" // it left the merge queue without merging
	// EventUnmergeable: its merge-queue entry became one GitHub cannot merge.
	EventUnmergeable = "unmergeable"
	EventMerged      = "merged"
	EventClosed      = "closed" // closed without merging
)

// Event is one transition of one PR between two snapshots. Its JSON form is the
// `ghx flock watch --jsonl` line.
type Event struct {
	Time       string `json:"time"` // when the watcher saw it; set by the caller
	Repo       string `json:"repo"`
	Number     int    `json:"number"`
	Title      string `json:"title"`
	URL        string `json:"url"`
	Event      string `json:"event"`
	From       string `json:"from,omitempty"`
	To         string `json:"to,omitempty"`
	Next       string `json:"next,omitempty"` // the PR's next step now; absent once merged or closed
	NextReason string `json:"nextReason,omitempty"`
}

// Diff returns the transitions from snapshot prev to snapshot cur, ordered by
// PR number. gone gives the state (MERGED | CLOSED) of each PR that is in prev
// but not in cur; a PR missing from gone, or listed with any other state,
// yields no event.
func Diff(prev, cur []Row, gone map[int]string) []Event {
	before := make(map[int]Row, len(prev))
	for _, r := range prev {
		before[r.Number] = r
	}
	after := make(map[int]bool, len(cur))

	var events []Event
	for _, r := range cur {
		after[r.Number] = true
		at := func(kind, from, to string) Event {
			return Event{Repo: r.Repo, Number: r.Number, Title: r.Title, URL: r.URL, Event: kind, From: from, To: to, Next: r.Next, NextReason: r.NextReason}
		}
		old, known := before[r.Number]
		if !known {
			events = append(events, at(EventOpened, "", r.Next))
			continue
		}
		if old.Checks.Awaited() > 0 && r.Checks.Awaited() == 0 {
			result := "pass"
			if r.Checks.Blocking() > 0 {
				result = "fail"
			}
			events = append(events, at(EventChecks, "", result))
		}
		if old.ReviewDecision != r.ReviewDecision {
			events = append(events, at(EventReview, old.ReviewDecision, r.ReviewDecision))
		}
		if !old.QueueUnmergeable() && r.QueueUnmergeable() {
			events = append(events, at(EventUnmergeable, "", ""))
		}
		if old.MergeQueue != nil && r.MergeQueue == nil {
			events = append(events, at(EventDequeued, "", ""))
		}
		if old.Next != r.Next {
			events = append(events, at(EventNext, old.Next, r.Next))
		}
	}
	for _, r := range prev {
		if after[r.Number] {
			continue
		}
		kind := ""
		switch gone[r.Number] {
		case "MERGED":
			kind = EventMerged
		case "CLOSED":
			kind = EventClosed
		default:
			continue
		}
		events = append(events, Event{Repo: r.Repo, Number: r.Number, Title: r.Title, URL: r.URL, Event: kind, From: r.Next})
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].Number < events[j].Number })
	return events
}
