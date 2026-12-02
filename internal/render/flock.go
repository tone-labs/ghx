package render

import (
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/lipgloss"

	"github.com/tone-labs/ghx/internal/flock"
)

// flockTitleWidth caps the title column so a row stays on one line.
const flockTitleWidth = 60

// FlockView renders one row per open PR: its next step first, then the facts
// behind it, with the reason on a faint line beneath.
func FlockView(w io.Writer, repo string, rows []flock.Row, color ColorMode) {
	s := newStyles(w, color)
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
