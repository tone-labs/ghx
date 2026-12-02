package render

import (
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/lipgloss"
	"github.com/mattn/go-runewidth"

	"github.com/tone-labs/ghx/internal/flock"
)

// flockTitleWidth caps the title column so a row stays on one line.
const flockTitleWidth = 60

// FlockOptions controls the human flock view.
type FlockOptions struct {
	Color ColorMode
	Width int  // the width rows are fitted to; <= 0 detects the terminal
	Flat  bool // one listing in the order given instead of groups
}

// The widths the grouped view lays rows out with.
const (
	flockMinWidth      = 40  // the narrowest width rows are fitted to
	flockFallbackWidth = 120 // the width when the output is not a terminal
	flockTitleMin      = 50  // what the title column keeps from the reason when the row has room
	flockReasonMin     = 30  // what the reason column keeps from the title's minimum
)

// flockGroupTitles heads each group in the grouped view.
var flockGroupTitles = map[string]string{
	flock.GroupReady:    "READY",
	flock.GroupInQueue:  "IN QUEUE",
	flock.GroupNeedsYou: "NEEDS YOU",
	flock.GroupWaiting:  "WAITING",
	flock.GroupDraft:    "DRAFT",
}

// FlockView renders the open PRs grouped by what the reader should do, most
// actionable group first, one line per PR: number, title, a checks summary
// when checks are failing or pending, and the reason for its next step. A row
// is fitted to the width and never wraps.
func FlockView(w io.Writer, repo string, rows []flock.Row, opts FlockOptions) {
	s := newStyles(w, opts.Color)
	if opts.Flat {
		flockFlat(w, s, repo, rows)
		return
	}
	width := opts.Width
	if width <= 0 {
		width = flockFallbackWidth
		if wd, ok := terminalWidth(w); ok {
			width = wd - rightGutter
		}
	}
	width = max(width, flockMinWidth)

	groups := map[string][]flockLine{}
	for _, g := range flock.Groups {
		groups[g] = flockLines(rows, g)
	}
	// The summary follows the repo name, or goes on a line of its own when
	// the two do not fit side by side.
	summary := flockSummary(len(rows), groups)
	if head := "  " + repo + "  ·  " + summary; colWidth("flock"+head) <= width {
		fmt.Fprintln(w, s.bold.Render("flock")+s.faint.Render(head))
	} else {
		fmt.Fprintln(w, s.bold.Render("flock")+s.faint.Render(ellipsize("  "+repo, width-colWidth("flock"))))
		fmt.Fprintln(w, s.faint.Render(ellipsize(summary, width)))
	}

	// One set of column widths for every group, so the columns line up down
	// the whole table.
	var numW, titleMax, checksW, reasonMax int
	for _, lines := range groups {
		for _, l := range lines {
			numW = max(numW, colWidth(l.num))
			titleMax = max(titleMax, colWidth(l.title))
			checksW = max(checksW, colWidth(l.checks))
			reasonMax = max(reasonMax, colWidth(l.reason))
		}
	}
	const gap = 2
	rest := width - gap - numW - gap - gap // what the title and reason share
	if checksW > 0 {
		rest -= checksW + gap
	}
	// The title keeps its minimum, less in a row too narrow to leave the
	// reason its own, and takes whatever the reasons leave beyond that; the
	// reason takes the remainder.
	titleFloor := min(flockTitleMin, max(rest-flockReasonMin, rest/2))
	titleW := min(titleMax, max(rest-reasonMax, titleFloor))
	reasonW := min(reasonMax, rest-titleW)

	for _, g := range flock.Groups {
		lines := groups[g]
		if len(lines) == 0 {
			continue
		}
		st := flockGroupStyle(s, g)
		fmt.Fprintln(w)
		fmt.Fprintln(w, st.head.Render(flockGroupTitles[g]))
		for _, l := range lines {
			var b strings.Builder
			b.WriteString(strings.Repeat(" ", gap) + st.num.Render(l.num) + padTo(l.num, numW+gap))
			title := ellipsize(l.title, titleW)
			b.WriteString(st.title.Render(title) + padTo(title, titleW+gap))
			if checksW > 0 {
				if l.checks != "" {
					b.WriteString(s.faint.Render(l.checks))
				}
				b.WriteString(padTo(l.checks, checksW+gap))
			}
			b.WriteString(st.reason.Render(ellipsize(l.reason, reasonW)))
			fmt.Fprintln(w, strings.TrimRight(b.String(), " "))
		}
	}
}

// flockLine is the text of one row of the grouped view, before fitting.
type flockLine struct {
	num, title, checks, reason string
}

// flockLines returns the lines of one group, in the order of rows, except
// that a PR stacked directly on another PR of the same group follows it,
// marked as its child.
func flockLines(rows []flock.Row, group string) []flockLine {
	var members []flock.Row
	in := map[int]bool{}
	for _, r := range rows {
		if flock.Group(r) == group {
			members = append(members, r)
			in[r.Number] = true
		}
	}
	above := map[int][]flock.Row{} // PR number -> the members stacked directly on it
	var roots []flock.Row
	for _, r := range members {
		if on := r.WaitsOn(); on != 0 && on != r.Number && in[on] {
			above[on] = append(above[on], r)
		} else {
			roots = append(roots, r)
		}
	}
	var out []flockLine
	var emit func(r flock.Row, depth int)
	emit = func(r flock.Row, depth int) {
		title := r.Title
		if depth > 0 {
			title = strings.Repeat("  ", depth-1) + "└ " + title
		}
		out = append(out, flockLine{
			num:    fmt.Sprintf("#%d", r.Number),
			title:  title,
			checks: flockChecksInFlight(r.Checks),
			reason: flockReason(r),
		})
		children := above[r.Number]
		delete(above, r.Number) // a PR is listed once, whatever the stack data says
		for _, c := range children {
			emit(c, depth+1)
		}
	}
	for _, r := range roots {
		emit(r, 0)
	}
	return out
}

// flockReason is the right-hand column: why the row has its next step. A next
// the annotate command overrode is named with what ghx computed.
func flockReason(r flock.Row) string {
	reason := r.NextReason
	if r.NextComputed != "" {
		if reason == "" {
			return r.NextLabel()
		}
		return reason + " · " + r.NextLabel()
	}
	if reason == "" {
		return r.Next
	}
	return reason
}

// flockChecksInFlight is the checks summary for a row with failed or pending
// checks, and empty for one whose checks all passed or that has none: there the
// reason already says everything the counts would.
func flockChecksInFlight(c flock.Checks) string {
	if c.Fail == 0 && c.Pending == 0 {
		return ""
	}
	return flockChecks(c)
}

// flockSummary counts the open PRs and each group that has any.
func flockSummary(total int, groups map[string][]flockLine) string {
	parts := []string{fmt.Sprintf("%d open", total)}
	for _, g := range flock.Groups {
		n := len(groups[g])
		if n == 0 {
			continue
		}
		label := strings.ToLower(flockGroupTitles[g])
		switch {
		case g == flock.GroupNeedsYou && n == 1:
			label = "needs you"
		case g == flock.GroupNeedsYou:
			label = "need you"
		}
		parts = append(parts, fmt.Sprintf("%d %s", n, label))
	}
	return strings.Join(parts, " · ")
}

// flockGroupStyles is how one group's header and row cells are drawn.
type flockGroupStyles struct {
	head, num, title, reason lipgloss.Style
}

// flockGroupStyle colors a group by how much it asks of the reader: ready and
// in-queue rows carry one calm color on the number, a needs-you row is red on
// both the number and the reason, and waiting and draft rows are dim
// throughout.
func flockGroupStyle(s styles, group string) flockGroupStyles {
	plain := lipgloss.NewStyle()
	switch group {
	case flock.GroupReady:
		return flockGroupStyles{head: s.green.Bold(true), num: s.green.Bold(true), title: plain, reason: s.faint}
	case flock.GroupInQueue:
		return flockGroupStyles{head: s.purple.Bold(true), num: s.purple.Bold(true), title: plain, reason: s.faint}
	case flock.GroupNeedsYou:
		return flockGroupStyles{head: s.red.Bold(true), num: s.red.Bold(true), title: plain, reason: s.red}
	default:
		return flockGroupStyles{head: s.faint, num: s.faint, title: s.faint, reason: s.faint}
	}
}

// colWidth is the width of s in cells for lining columns up, counting each
// ambiguous-width glyph (the check marks, "…", "└") as the one cell most
// terminals draw it in.
func colWidth(s string) int { return runewidth.StringWidth(s) }

// padTo is the spaces that bring text up to width cells.
func padTo(text string, width int) string {
	return strings.Repeat(" ", max(width-colWidth(text), 0))
}

// ellipsize fits s into width cells, ending a cut string with "…".
func ellipsize(s string, width int) string {
	if colWidth(s) <= width {
		return s
	}
	if width <= 0 {
		return ""
	}
	r := []rune(s)
	for len(r) > 0 && colWidth(string(r)) > width-1 {
		r = r[:len(r)-1]
	}
	return strings.TrimRight(string(r), " ") + "…"
}

// flockFlat renders one row per open PR in the order given: its next step
// first, then the facts behind it, with the reason on a faint line beneath.
func flockFlat(w io.Writer, s styles, repo string, rows []flock.Row) {
	fmt.Fprintln(w, s.bold.Render("flock")+s.faint.Render(fmt.Sprintf("  %s  ·  %s open", repo, plural(len(rows), "PR"))))
	if len(rows) == 0 {
		return
	}
	fmt.Fprintln(w)

	type cell struct {
		text  string
		style lipgloss.Style
	}
	header := []string{"PR", "NEXT", "CHECKS", "REVIEW", "THREADS", "TITLE"}
	table := make([][]cell, 0, len(rows))
	// Padded columns hold only ASCII and the single-cell check glyphs, so rune
	// count is their width; the title, which may not be, is last and unpadded.
	width := utf8.RuneCountInString
	widths := make([]int, len(header))
	for i, h := range header {
		widths[i] = width(h)
	}
	for _, r := range rows {
		line := []cell{
			{fmt.Sprintf("#%d", r.Number), s.bold},
			{r.NextLabel(), nextStyle(s, r.Next)},
			{flockChecks(r.Checks), s.faint},
			{flockReview(r.ReviewDecision), s.faint},
			{flockThreads(r.Threads), s.faint},
			{clampWidth(r.Title, flockTitleWidth), lipgloss.NewStyle()},
		}
		for i, c := range line {
			widths[i] = max(widths[i], width(c.text))
		}
		table = append(table, line)
	}

	pad := func(text string, col int) string {
		if col == len(header)-1 {
			return ""
		}
		return strings.Repeat(" ", widths[col]-width(text)+2)
	}
	var head strings.Builder
	for i, h := range header {
		head.WriteString(h + pad(h, i))
	}
	fmt.Fprintln(w, "  "+s.faint.Render(head.String()))
	for n, line := range table {
		var b strings.Builder
		for i, c := range line {
			b.WriteString(c.style.Render(c.text) + pad(c.text, i))
		}
		fmt.Fprintln(w, "  "+b.String())
		if reason := rows[n].NextReason; reason != "" {
			fmt.Fprintln(w, "  "+strings.Repeat(" ", widths[0]+2)+s.faint.Render(reason))
		}
	}
}

// FlockEvent renders one watch transition as a single line.
func FlockEvent(w io.Writer, e flock.Event) {
	clock := e.Time
	if len(clock) >= len("2006-01-02T15:04:05") {
		clock = clock[11:19]
	}
	var what string
	switch e.Event {
	case flock.EventNext, flock.EventReview:
		what = fmt.Sprintf("%s %s → %s", e.Event, orDash(strings.ToLower(e.From)), orDash(strings.ToLower(e.To)))
	case flock.EventChecks, flock.EventOpened:
		what = e.Event + " " + e.To
	default:
		what = e.Event
	}
	line := fmt.Sprintf("%s  #%d  %s", clock, e.Number, what)
	if e.NextReason != "" && (e.Event == flock.EventNext || e.Event == flock.EventOpened) {
		line += "  (" + e.NextReason + ")"
	}
	fmt.Fprintln(w, line+"  "+clampWidth(e.Title, flockTitleWidth))
}

func nextStyle(s styles, next string) lipgloss.Style {
	switch next {
	case flock.NextQueueable:
		return s.green
	case flock.NextInQueue:
		return s.purple
	case flock.NextFixCI, flock.NextNeedsRebase, flock.NextAnswerThreads:
		return s.red
	case flock.NextWaitCI, flock.NextNeedsReview, flock.NextHeld, flock.NextWaitStack:
		return s.yellow
	default:
		return s.faint
	}
}

func flockChecks(c flock.Checks) string {
	var parts []string
	for _, p := range []struct {
		n     int
		glyph string
	}{{c.Fail, "✗"}, {c.Pending, "○"}, {c.Pass, "✓"}} {
		if p.n > 0 {
			parts = append(parts, fmt.Sprintf("%d%s", p.n, p.glyph))
		}
	}
	return orDash(strings.Join(parts, " "))
}

func flockReview(decision string) string {
	switch decision {
	case "APPROVED":
		return "approved"
	case "CHANGES_REQUESTED":
		return "changes"
	case "REVIEW_REQUIRED":
		return "required"
	default:
		return "-"
	}
}

// flockThreads shows unresolved threads, as blocking/unresolved when they differ.
func flockThreads(t flock.Threads) string {
	switch {
	case t.Unresolved == 0:
		return "-"
	case t.Blocking == t.Unresolved:
		return fmt.Sprintf("%d", t.Unresolved)
	default:
		return fmt.Sprintf("%d/%d", t.Blocking, t.Unresolved)
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
