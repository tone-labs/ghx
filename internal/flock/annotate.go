package flock

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/tone-labs/ghx/internal/config"
)

// annotateWaitDelay is how long Annotate waits for the command's output pipes
// to close once the command has exited or been killed.
const annotateWaitDelay = 100 * time.Millisecond

// Annotate runs the repo's annotate command and merges what it prints into the
// rows. The command receives the rows as a JSON array on stdin (the `ghx flock
// --json` output) and prints a JSON array of objects, each naming a PR by
// "number". Its "next" and "nextReason" keys override the row's; every other
// key lands in the row's Extra. A PR it leaves out is unchanged. With no
// command configured the rows come back untouched.
//
// The call returns within the timeout plus annotateWaitDelay even when the
// command leaves a child holding its output open.
func Annotate(ctx context.Context, a *config.Annotate, rows []Row) ([]Row, error) {
	if a == nil || len(rows) == 0 {
		return rows, nil
	}
	input, err := json.Marshal(rows)
	if err != nil {
		return nil, fmt.Errorf("annotate: encode rows: %w", err)
	}

	timeout := a.AnnotateTimeout()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, a.Command[0], a.Command[1:]...)
	cmd.Env = append(os.Environ(), "GHX_REPO="+rows[0].Repo)
	cmd.Stdin = bytes.NewReader(input)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = annotateWaitDelay

	name := strings.Join(a.Command, " ")
	// ErrWaitDelay alone means the command exited zero and a child of it kept
	// the pipes open: what it printed is complete.
	if err := cmd.Run(); err != nil && (!errors.Is(err, exec.ErrWaitDelay) || ctx.Err() != nil) {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("annotate command %q timed out after %s", name, timeout)
		}
		if msg := lastLine(stderr.String()); msg != "" {
			return nil, fmt.Errorf("annotate command %q failed: %v: %s", name, err, msg)
		}
		return nil, fmt.Errorf("annotate command %q failed: %v", name, err)
	}

	var patches []map[string]any
	dec := json.NewDecoder(&stdout)
	dec.UseNumber()
	if err := dec.Decode(&patches); err != nil {
		return nil, fmt.Errorf("annotate command %q did not print a JSON array of objects: %v", name, err)
	}
	return merge(rows, patches, name)
}

// merge applies annotate patches to a copy of rows.
func merge(rows []Row, patches []map[string]any, name string) ([]Row, error) {
	out := append([]Row(nil), rows...)
	index := make(map[int]int, len(out))
	for i, r := range out {
		index[r.Number] = i
	}
	for _, p := range patches {
		num, ok := p["number"].(json.Number)
		if !ok {
			return nil, fmt.Errorf("annotate command %q printed an object without a numeric \"number\"", name)
		}
		n, err := num.Int64()
		if err != nil {
			return nil, fmt.Errorf("annotate command %q printed a non-integer \"number\": %s", name, num)
		}
		i, ok := index[int(n)]
		if !ok {
			return nil, fmt.Errorf("annotate command %q printed #%d, which is not one of the rows it was given", name, n)
		}
		r := &out[i]
		for k, v := range p {
			switch k {
			case "number":
			case "next":
				s, _ := v.(string)
				if !ValidNext(s) {
					return nil, fmt.Errorf("annotate command %q set next of #%d to %v, which is not one of: %s", name, n, v, strings.Join(NextValues, ", "))
				}
				computed := r.NextComputed
				if computed == "" {
					computed = r.Next
				}
				r.Next, r.NextComputed = s, ""
				if s != computed {
					r.NextComputed = computed
				}
			case "nextReason":
				s, ok := v.(string)
				if !ok {
					return nil, fmt.Errorf("annotate command %q set nextReason of #%d to a non-string", name, n)
				}
				r.NextReason = s
			default:
				if r.Extra == nil {
					r.Extra = map[string]any{}
				}
				r.Extra[k] = v
			}
		}
	}
	return out, nil
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}
