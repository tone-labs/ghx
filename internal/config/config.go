// Package config loads ghx's per-user configuration: what a given repository's
// labels, review threads and checks mean for the flock views. It lives in the
// user's config directory, never in the target repository, and has no built-in
// knowledge of any repository's conventions.
package config

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// DefaultAnnotateTimeout bounds an annotate command that sets no timeout.
const DefaultAnnotateTimeout = 10 * time.Second

// DefaultNoChecksGrace is how long a PR with no checks waits after its head
// commit before it can be queueable, when the repo sets no grace.
const DefaultNoChecksGrace = 5 * time.Minute

// File is the whole config file.
type File struct {
	Repos map[string]Repo `yaml:"repos"`
}

// Repo is the configuration for one "owner/repo". The zero value is the
// behavior with no config: no hold labels, every unresolved thread blocks, no
// review-gate checks, nothing ignored, the default no-checks grace, no annotate
// command.
type Repo struct {
	// HoldLabels are labels that mean "do not merge yet".
	HoldLabels []string `yaml:"hold_labels"`
	// BlockingThreadAuthors limits which unresolved review threads count as
	// blocking to those started by these logins. Empty means all of them.
	BlockingThreadAuthors []string `yaml:"blocking_thread_authors"`
	// ReviewChecks are check names that stand for "waiting on a review" rather
	// than CI.
	ReviewChecks []string `yaml:"review_checks"`
	// IgnoreChecks are check names left out of the flock entirely.
	IgnoreChecks []string `yaml:"ignore_checks"`
	// NoChecksGrace is how long after its head commit a PR with no checks
	// stays wait-ci. Nil means DefaultNoChecksGrace; zero turns the wait off.
	NoChecksGrace *Duration `yaml:"no_checks_grace"`
	// MergeMethod is the default for `ghx queue`: squash, merge or rebase.
	MergeMethod string `yaml:"merge_method"`
	// Annotate is an optional command that adds to the rows.
	Annotate *Annotate `yaml:"annotate"`
}

// Annotate is the annotate hook: an argv (no shell) and a timeout.
type Annotate struct {
	Command []string `yaml:"command"`
	Timeout Duration `yaml:"timeout"`
}

// Duration is a time.Duration written as a Go duration string ("10s").
type Duration time.Duration

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("line %d: %q is not a duration like 10s", n.Line, s)
	}
	*d = Duration(v)
	return nil
}

// Path returns the config file location: $GHX_CONFIG when set, else
// $XDG_CONFIG_HOME/ghx/config.yaml, else ~/.config/ghx/config.yaml.
func Path() (string, error) {
	if p := os.Getenv("GHX_CONFIG"); p != "" {
		return p, nil
	}
	if dir := os.Getenv("XDG_CONFIG_HOME"); dir != "" {
		return filepath.Join(dir, "ghx", "config.yaml"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("locate the ghx config file: %w", err)
	}
	return filepath.Join(home, ".config", "ghx", "config.yaml"), nil
}

// Load reads the config file at Path. A missing file at a default location is
// an empty config; a missing file named by $GHX_CONFIG is an error.
func Load() (*File, error) {
	path, err := Path()
	if err != nil {
		return nil, err
	}
	f, err := LoadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		if os.Getenv("GHX_CONFIG") != "" {
			return nil, fmt.Errorf("config file %s, named by $GHX_CONFIG, does not exist", path)
		}
		return &File{}, nil
	}
	return f, err
}

// LoadFile reads and validates the config file at path. A missing file is an
// error wrapping fs.ErrNotExist.
func LoadFile(path string) (*File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	defer f.Close() //nolint:errcheck // read-only

	var out File
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true) // a misspelled key is an error, not a silent no-op
	if err := dec.Decode(&out); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	slugs := make([]string, 0, len(out.Repos))
	for slug := range out.Repos {
		slugs = append(slugs, slug)
	}
	sort.Strings(slugs)
	folded := make(map[string]string, len(slugs))
	for _, slug := range slugs {
		r := out.Repos[slug]
		if strings.Count(slug, "/") != 1 {
			return nil, fmt.Errorf("config %s: repo key %q is not owner/repo", path, slug)
		}
		if other, dup := folded[strings.ToLower(slug)]; dup {
			return nil, fmt.Errorf("config %s: repo keys %q and %q differ only by case, and repo keys match case-insensitively", path, other, slug)
		}
		folded[strings.ToLower(slug)] = slug
		if g := r.NoChecksGrace; g != nil && *g < 0 {
			return nil, fmt.Errorf("config %s: %s: no_checks_grace is negative", path, slug)
		}
		if _, err := MergeMethodFlag(r.MergeMethod); err != nil {
			return nil, fmt.Errorf("config %s: %s: %w", path, slug, err)
		}
		if a := r.Annotate; a != nil {
			if len(a.Command) == 0 {
				return nil, fmt.Errorf("config %s: %s: annotate.command is empty", path, slug)
			}
			if a.Timeout < 0 {
				return nil, fmt.Errorf("config %s: %s: annotate.timeout is negative", path, slug)
			}
		}
	}
	return &out, nil
}

// Repo returns the configuration for "owner/repo", matched case-insensitively
// as GitHub does. An unconfigured repo gets the zero Repo.
func (f *File) Repo(slug string) Repo {
	for k, r := range f.Repos {
		if strings.EqualFold(k, slug) {
			return r
		}
	}
	return Repo{}
}

// FirstCheckGrace is the repo's no-checks grace, defaulted. Zero means off.
func (r Repo) FirstCheckGrace() time.Duration {
	if r.NoChecksGrace == nil {
		return DefaultNoChecksGrace
	}
	return time.Duration(*r.NoChecksGrace)
}

// AnnotateTimeout is the annotate command's timeout, defaulted.
func (a *Annotate) AnnotateTimeout() time.Duration {
	if a.Timeout <= 0 {
		return DefaultAnnotateTimeout
	}
	return time.Duration(a.Timeout)
}

// MergeMethodFlag validates a merge method name and returns it lower-cased.
// Empty is valid and means "not set".
func MergeMethodFlag(method string) (string, error) {
	switch m := strings.ToLower(method); m {
	case "", "squash", "merge", "rebase":
		return m, nil
	default:
		return "", fmt.Errorf("merge method %q is not squash, merge or rebase", method)
	}
}
