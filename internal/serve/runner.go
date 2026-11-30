package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/burner-ci/burner/internal/api"
	"github.com/burner-ci/burner/internal/attention"
	"github.com/burner-ci/burner/internal/fsys"
	"github.com/burner-ci/burner/internal/runner"
)

// Behind is how far behind the newest runner release burner may fall before
// it needs the user: GitHub stops sending jobs to a runner 30 days behind
// (section 7).
const Behind = 21 * 24 * time.Hour

// runnerState is what burner keeps of the runner, in the state directory:
// the one it uses, and what it last learned of releases.
type runnerState struct {
	Version         string    `json:"version"`
	Image           string    `json:"image"`
	Checked         time.Time `json:"checked,omitzero"` // the last check that worked
	Latest          string    `json:"latest,omitempty"`
	LatestPublished time.Time `json:"latest_published,omitzero"`
	// BehindSince is when the first release newer than the one used came out,
	// kept while burner stays behind: a later release doesn't reset it.
	BehindSince time.Time `json:"behind_since,omitzero"`
	CheckErr    string    `json:"check_error,omitempty"`
	NextCheck   time.Time `json:"-"`
}

// runnerWatch checks for a newer runner at start and once a day after.
type runnerWatch struct {
	mu    sync.Mutex
	st    runnerState
	state string
	gh    runner.Getter
	reg   runner.Images
	ready func(ctx context.Context, image string) error
	att   *attention.List
	log   func(format string, args ...any)
	now   func() time.Time
	every time.Duration
}

func (w *runnerWatch) status() api.Runner {
	w.mu.Lock()
	defer w.mu.Unlock()
	return api.Runner{Version: w.st.Version, Image: w.st.Image, Latest: w.st.Latest, Checked: w.st.Checked,
		CheckErr: w.st.CheckErr, NextCheck: w.st.NextCheck}
}

// check asks for the newest release and its image, pulls it, and makes it the
// one used. A check that fails isn't an error while a runner is known: the one
// used last stays. It returns the image to use.
func (w *runnerWatch) check(ctx context.Context) (string, error) {
	w.mu.Lock()
	if w.st.Image == "" {
		if b, err := os.ReadFile(w.state); err == nil {
			json.Unmarshal(b, &w.st)
		}
	}
	w.mu.Unlock()
	reg := w.reg
	if reg.Base == "" {
		reg.Base = runner.Registry
	}
	rel, err := runner.Latest(ctx, w.gh)
	var img string
	if err == nil {
		img, err = reg.Image(ctx, rel.Version)
	}
	w.mu.Lock()
	now := w.now()
	switch {
	case err != nil:
		w.st.CheckErr = err.Error()
	default:
		w.st.Checked, w.st.Latest, w.st.LatestPublished, w.st.CheckErr = now, rel.Version, rel.Published, ""
		if rel.Version != w.st.Version && w.st.Version != "" && w.st.BehindSince.IsZero() {
			w.st.BehindSince = rel.Published
		}
	}
	cur := w.st.Image
	w.mu.Unlock()
	if err == nil && img != cur {
		// Pulled before it is used: a pull that fails leaves the one in use.
		if perr := w.ready(ctx, img); perr != nil {
			w.mu.Lock()
			w.st.CheckErr = fmt.Sprintf("the runner image %s can't be had: %v", rel.Version, perr)
			w.mu.Unlock()
		} else {
			w.mu.Lock()
			if cur != "" {
				w.log("a newer runner: %s, from the next job (was %s)", rel.Version, w.st.Version)
			}
			w.st.Version, w.st.Image, w.st.BehindSince = rel.Version, img, time.Time{}
			w.mu.Unlock()
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.st.CheckErr != "" {
		w.log("checking for a newer runner: %s (the one in use stays)", w.st.CheckErr)
	}
	if b, merr := json.Marshal(w.st); merr == nil {
		fsys.WriteFileAtomic(fsys.OS{}, w.state, b)
	}
	w.behind(now)
	if w.st.Image == "" {
		return "", fmt.Errorf("no runner yet, and the newest can't be had: %v", errors.New(w.st.CheckErr))
	}
	return w.st.Image, nil
}

// behind puts the runner on the attention list when it is more than Behind
// behind the latest release, or when releases couldn't be checked for that
// long. w is locked.
func (w *runnerWatch) behind(now time.Time) {
	switch {
	case w.st.Latest != "" && w.st.Latest != w.st.Version && !w.st.BehindSince.IsZero() && now.Sub(w.st.BehindSince) > Behind:
		w.att.Raise("runner", fmt.Sprintf("burner's runner %s is more than %d days behind the latest release, %s, which it "+
			"can't get (%s)", w.st.Version, int(Behind.Hours()/24), w.st.Latest, w.st.CheckErr),
			"burner env check says why; GitHub stops sending jobs to a runner 30 days behind")
	case !w.st.Checked.IsZero() && now.Sub(w.st.Checked) > Behind:
		w.att.Raise("runner", fmt.Sprintf("burner hasn't been able to check for a newer runner for %d days (%s)",
			int(now.Sub(w.st.Checked).Hours()/24), w.st.CheckErr),
			"burner doctor checks GitHub and the registry; GitHub stops sending jobs to a runner 30 days behind")
	default:
		w.att.Clear("runner")
	}
}

// loop checks once a day, and gives use the image to use when it changes.
func (w *runnerWatch) loop(ctx context.Context, use func(string)) {
	every := w.every
	if every == 0 {
		every = 24 * time.Hour
	}
	for {
		// A check that failed is tried again in an hour, not a day.
		wait := every
		w.mu.Lock()
		if w.st.CheckErr != "" && wait > time.Hour {
			wait = time.Hour
		}
		w.st.NextCheck = w.now().Add(wait)
		w.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		before := w.status().Image
		if img, err := w.check(ctx); err == nil && img != before {
			use(img)
		}
	}
}

// LastRunner is the runner image burner used last, from its state directory:
// empty when none is known.
func LastRunner(stateDir string) string {
	var st runnerState
	b, err := os.ReadFile(filepath.Join(stateDir, "runner.json"))
	if err != nil || json.Unmarshal(b, &st) != nil {
		return ""
	}
	return st.Image
}
