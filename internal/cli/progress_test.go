package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"testing"

	"github.com/tone-labs/ghx/internal/ghclient"
	"github.com/tone-labs/ghx/internal/model"
	"github.com/tone-labs/ghx/internal/provider"
)

func drive(p *progress) {
	p.start()
	p.update(0, 3)
	p.update(3, 3)
	p.clear()
}

// Nothing reaches a stderr that is not a terminal, wanted or not.
func TestProgressSilentOffTerminal(t *testing.T) {
	var buf bytes.Buffer
	drive(newProgress(&buf, true))
	if buf.Len() != 0 {
		t.Errorf("progress written to a buffer: %q", buf.String())
	}

	// A pipe is an *os.File, as a redirected stderr is, and still no terminal.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	p := newProgress(w, true)
	drive(p)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if p.on || len(got) != 0 {
		t.Errorf("progress on a pipe: on=%v, wrote %q", p.on, got)
	}

	drive(nil) // a source with no progress line
}

// An unwanted line (--json, --jsonl, --no-progress) stays off even where the
// writer would take it.
func TestProgressOffWhenNotWanted(t *testing.T) {
	if newProgress(os.Stderr, false).on {
		t.Error("progress on though not wanted")
	}
}

func TestProgressLine(t *testing.T) {
	var buf bytes.Buffer
	p := &progress{w: &buf, on: true}
	p.clear() // nothing shown yet: nothing to erase
	p.start()
	p.update(0, 10)
	p.update(6, 10)
	p.clear()
	want := "\r\x1b[Kfetching open PRs…" +
		"\r\x1b[Kfetching 10 open PRs… 0/10" +
		"\r\x1b[Kfetching 10 open PRs… 6/10" +
		"\r\x1b[K"
	if buf.String() != want {
		t.Errorf("progress = %q, want %q", buf.String(), want)
	}

	buf.Reset()
	p.update(1, 1)
	if want := "\r\x1b[Kfetching 1 open PR… 1/1"; buf.String() != want {
		t.Errorf("one PR: %q, want %q", buf.String(), want)
	}
}

// A source shows the line for its first fetch only, which is what keeps
// `flock watch` quiet after the baseline poll, and clears it before returning.
func TestFlockSourceShowsProgressOnFirstFetchOnly(t *testing.T) {
	var buf bytes.Buffer
	fetches := 0
	src := &flockSource{
		client:   &ghclient.Client{Owner: "acme", Repo: "widgets"},
		warn:     io.Discard,
		progress: &progress{w: &buf, on: true},
		fetch: func(_ context.Context, progress provider.Progress) ([]model.OpenPR, int, error) {
			fetches++
			progress(0, 1)
			progress(1, 1)
			return []model.OpenPR{{PR: model.PR{Number: 1, State: "OPEN"}}}, 1, nil
		},
	}
	for range 3 {
		rows, err := src.rows(context.Background())
		if err != nil || len(rows) != 1 {
			t.Fatalf("rows = %v, %v", rows, err)
		}
	}
	want := "\r\x1b[Kfetching open PRs…\r\x1b[Kfetching 1 open PR… 0/1\r\x1b[Kfetching 1 open PR… 1/1\r\x1b[K"
	if fetches != 3 || buf.String() != want {
		t.Errorf("after %d fetches progress = %q, want one fetch's worth: %q", fetches, buf.String(), want)
	}
}
