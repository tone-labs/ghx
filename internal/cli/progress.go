package cli

import (
	"fmt"
	"io"
	"os"

	"golang.org/x/term"
)

// progress is the single updating line a fetch shows on a terminal. A nil
// *progress, or one that is off, writes nothing.
type progress struct {
	w     io.Writer
	on    bool
	shown bool
}

// newProgress returns a progress line on w, which stays off unless wanted is
// true and w is a terminal that can redraw a line.
func newProgress(w io.Writer, wanted bool) *progress {
	return &progress{w: w, on: wanted && isTerminal(w) && os.Getenv("TERM") != "dumb"}
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

// The line carries no color, so there is nothing for NO_COLOR to turn off.
func (p *progress) draw(text string) {
	if p == nil || !p.on {
		return
	}
	fmt.Fprint(p.w, "\r\x1b[K"+text)
	p.shown = true
}

// start shows the line before the number of PRs is known.
func (p *progress) start() { p.draw("fetching open PRs…") }

// update shows how many of total PRs have been fetched.
func (p *progress) update(done, total int) {
	noun := "PRs"
	if total == 1 {
		noun = "PR"
	}
	p.draw(fmt.Sprintf("fetching %d open %s… %d/%d", total, noun, done, total))
}

// clear erases the line, leaving the cursor at the start of an empty one.
func (p *progress) clear() {
	if p == nil || !p.shown {
		return
	}
	fmt.Fprint(p.w, "\r\x1b[K")
	p.shown = false
}
