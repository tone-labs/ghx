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
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// DefaultAnnotateTimeout bounds an annotate command that sets no timeout.
const DefaultAnnotateTimeout = 10 * time.Second

// File is the whole config file.
type File struct {
	Repos map[string]Repo `yaml:"repos"`
}

// Repo is the configuration for one "owner/repo". The zero value is the
// behavior with no config: no hold labels, every unresolved thread blocks, no
// review-gate checks, nothing ignored, no annotate command.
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

// Load reads the config file at Path. A missing file is an empty config.
func Load() (*File, error) {
	path, err := Path()
	if err != nil {
		return nil, err
	}
	return LoadFile(path)
}

// LoadFile reads and validates the config file at path.
func LoadFile(path string) (*File, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return &File{}, nil
	}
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
	for slug, r := range out.Repos {
		if strings.Count(slug, "/") != 1 {
			return nil, fmt.Errorf("config %s: repo key %q is not owner/repo", path, slug)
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
