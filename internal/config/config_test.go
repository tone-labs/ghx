package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadFile(t *testing.T) {
	f, err := LoadFile(write(t, `
repos:
  acme/widgets:
    hold_labels: [do-not-merge]
    blocking_thread_authors: ["some-bot[bot]"]
    review_checks: [review-gate]
    ignore_checks: [flaky]
    merge_method: squash
    annotate:
      command: [annotate-widgets, --fast]
      timeout: 30s
`))
	if err != nil {
		t.Fatal(err)
	}
	got := f.Repo("Acme/Widgets") // GitHub slugs are case-insensitive
	want := Repo{
		HoldLabels:            []string{"do-not-merge"},
		BlockingThreadAuthors: []string{"some-bot[bot]"},
		ReviewChecks:          []string{"review-gate"},
		IgnoreChecks:          []string{"flaky"},
		MergeMethod:           "squash",
		Annotate:              &Annotate{Command: []string{"annotate-widgets", "--fast"}, Timeout: Duration(30 * time.Second)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Repo = %+v, want %+v", got, want)
	}
	if got.Annotate.AnnotateTimeout() != 30*time.Second {
		t.Errorf("timeout = %s", got.Annotate.AnnotateTimeout())
	}
	if other := f.Repo("acme/gadgets"); !reflect.DeepEqual(other, Repo{}) {
		t.Errorf("unconfigured repo = %+v, want the zero Repo", other)
	}
}

func TestLoadFileMissingAndEmpty(t *testing.T) {
	for _, path := range []string{filepath.Join(t.TempDir(), "absent.yaml"), write(t, "")} {
		f, err := LoadFile(path)
		if err != nil || !reflect.DeepEqual(f.Repo("acme/widgets"), Repo{}) {
			t.Errorf("LoadFile(%s) = %+v, %v; want an empty config", path, f, err)
		}
	}
}

func TestLoadFileErrors(t *testing.T) {
	tests := []struct{ name, body, wantErr string }{
		{"misspelled key", "repos:\n  acme/widgets:\n    hold_label: [x]\n", "hold_label"},
		{"bad repo key", "repos:\n  widgets:\n    hold_labels: [x]\n", "not owner/repo"},
		{"bad merge method", "repos:\n  acme/widgets:\n    merge_method: fast-forward\n", "fast-forward"},
		{"empty annotate command", "repos:\n  acme/widgets:\n    annotate:\n      timeout: 5s\n", "annotate.command is empty"},
		{"bad timeout", "repos:\n  acme/widgets:\n    annotate:\n      command: [x]\n      timeout: soon\n", "not a duration"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := LoadFile(write(t, tt.body))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("err = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestPath(t *testing.T) {
	t.Setenv("GHX_CONFIG", "")
	t.Setenv("XDG_CONFIG_HOME", "/xdg")
	if got, _ := Path(); got != filepath.Join("/xdg", "ghx", "config.yaml") {
		t.Errorf("Path with XDG_CONFIG_HOME = %q", got)
	}
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "/home/u")
	if got, _ := Path(); got != filepath.Join("/home/u", ".config", "ghx", "config.yaml") {
		t.Errorf("default Path = %q", got)
	}
	t.Setenv("GHX_CONFIG", "/elsewhere.yaml")
	if got, _ := Path(); got != "/elsewhere.yaml" {
		t.Errorf("Path with GHX_CONFIG = %q", got)
	}
}

func TestAnnotateTimeoutDefault(t *testing.T) {
	if got := (&Annotate{}).AnnotateTimeout(); got != DefaultAnnotateTimeout {
		t.Errorf("default timeout = %s, want %s", got, DefaultAnnotateTimeout)
	}
}
