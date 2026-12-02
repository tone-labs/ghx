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
    no_checks_grace: 2m
    annotate:
      command: [annotate-widgets, --fast]
      timeout: 30s
`))
	if err != nil {
		t.Fatal(err)
	}
	got := f.Repo("Acme/Widgets") // GitHub slugs are case-insensitive
	grace := Duration(2 * time.Minute)
	want := Repo{
		NoChecksGrace:         &grace,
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

func TestLoadFileEmpty(t *testing.T) {
	f, err := LoadFile(write(t, ""))
	if err != nil || !reflect.DeepEqual(f.Repo("acme/widgets"), Repo{}) {
		t.Errorf("LoadFile of an empty file = %+v, %v; want an empty config", f, err)
	}
}

// A config file the user named and that is not there is an error: running with
// no config would silently drop their hold labels. Only a default location may
// be absent.
func TestLoadMissingFile(t *testing.T) {
	absent := filepath.Join(t.TempDir(), "absent.yaml")

	t.Setenv("GHX_CONFIG", absent)
	if f, err := Load(); err == nil || !strings.Contains(err.Error(), absent) || !strings.Contains(err.Error(), "GHX_CONFIG") {
		t.Errorf("Load with a missing $GHX_CONFIG = %+v, %v; want an error naming the path", f, err)
	}

	t.Setenv("GHX_CONFIG", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	f, err := Load()
	if err != nil || !reflect.DeepEqual(f.Repo("acme/widgets"), Repo{}) {
		t.Errorf("Load with no file at the default path = %+v, %v; want an empty config", f, err)
	}

	t.Setenv("GHX_CONFIG", write(t, "repos:\n  acme/widgets:\n    hold_labels: [x]\n"))
	f, err = Load()
	if err != nil || len(f.Repo("acme/widgets").HoldLabels) != 1 {
		t.Errorf("Load with $GHX_CONFIG set to a real file = %+v, %v", f, err)
	}
}

func TestFirstCheckGrace(t *testing.T) {
	if got := (Repo{}).FirstCheckGrace(); got != 5*time.Minute {
		t.Errorf("default grace = %s, want 5m", got)
	}
	for body, want := range map[string]time.Duration{"0s": 0, "0": 0, "90s": 90 * time.Second} {
		f, err := LoadFile(write(t, "repos:\n  acme/widgets:\n    no_checks_grace: "+body+"\n"))
		if err != nil {
			t.Errorf("no_checks_grace %s: %v", body, err)
			continue
		}
		if got := f.Repo("acme/widgets").FirstCheckGrace(); got != want {
			t.Errorf("no_checks_grace %s = %s, want %s", body, got, want)
		}
	}
}

func TestLoadFileErrors(t *testing.T) {
	tests := []struct{ name, body, wantErr string }{
		{"misspelled key", "repos:\n  acme/widgets:\n    hold_label: [x]\n", "hold_label"},
		{"bad repo key", "repos:\n  widgets:\n    hold_labels: [x]\n", "not owner/repo"},
		{"bad merge method", "repos:\n  acme/widgets:\n    merge_method: fast-forward\n", "fast-forward"},
		{"empty annotate command", "repos:\n  acme/widgets:\n    annotate:\n      timeout: 5s\n", "annotate.command is empty"},
		{"repo keys differing only by case", "repos:\n  acme/widgets:\n    hold_labels: [x]\n  Acme/Widgets:\n    hold_labels: [y]\n", `"Acme/Widgets" and "acme/widgets" differ only by case`},
		{"negative grace", "repos:\n  acme/widgets:\n    no_checks_grace: -1m\n", "no_checks_grace is negative"},
		{"bad grace", "repos:\n  acme/widgets:\n    no_checks_grace: soon\n", "not a duration"},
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
