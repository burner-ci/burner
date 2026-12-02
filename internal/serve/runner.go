package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/burner-ci/burner/internal/api"
	"github.com/burner-ci/burner/internal/attention"
	"github.com/burner-ci/burner/internal/env/vmpal"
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
	// ImageWas is the image used before GitHub gave the same version
	// another digest, and ImageChanged when burner saw it: a release's image
	// isn't expected to change, so it is said.
	ImageWas     string    `json:"image_was,omitempty"`
	ImageChanged time.Time `json:"image_changed,omitzero"`
	// ImageVersion is the release Image is of: the image can be a newer
	// release's than Version while a VM's file of that release can't be had.
	ImageVersion string `json:"image_version,omitempty"`
	// Tarballs are the runner's files for VMs, by platform (osx-arm64,
	// linux-arm64): downloaded once to this machine, checked against
	// GitHub's SHA-256, and copied into each clone (section 7).
	Tarballs map[string]tarball `json:"tarballs,omitempty"`
}

type tarball struct {
	Path    string `json:"path"`
	SHA256  string `json:"sha256"`
	Version string `json:"version"`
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
	// noImage: no container environment is served, so no runner image is
	// asked for or pulled. platforms are the tarballs the VM environments
	// served need, kept in dir.
	noImage   bool
	platforms []string
	dir       string
	fetch     func(ctx context.Context, a runner.Asset, dir string) (string, error)
	pruned    bool // earlier releases' files were removed, once, at start
}

// tarballFor is the runner to copy into a VM of a platform.
func (w *runnerWatch) tarballFor(platform string) (vmpal.Tarball, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	t, ok := w.st.Tarballs[platform]
	if !ok {
		return vmpal.Tarball{}, fmt.Errorf("burner has no runner for %s yet (%s)", platform, cmpOr(w.st.CheckErr, "not downloaded"))
	}
	return vmpal.Tarball{Path: t.Path, SHA256: t.SHA256, Version: t.Version}, nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (w *runnerWatch) status() api.Runner {
	w.mu.Lock()
	defer w.mu.Unlock()
	return api.Runner{Version: w.st.Version, Image: w.st.Image, Latest: w.st.Latest, Checked: w.st.Checked,
		CheckErr: w.st.CheckErr, NextCheck: w.st.NextCheck, ImageWas: w.st.ImageWas, ImageChanged: w.st.ImageChanged}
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
	var imgErr error
	if err == nil && !w.noImage {
		img, imgErr = reg.Image(ctx, rel.Version)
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
	cur, was := w.st.Image, w.st.Version
	w.mu.Unlock()
	// Each form the runner is used in is had by itself, before it is used:
	// the image for containers, a file for each kind of VM. One that can't
	// be had leaves the one in use, and holds none of the others back: a
	// download that fails doesn't keep container jobs from running.
	var errs []string
	if imgErr != nil {
		errs = append(errs, imgErr.Error())
	} else if err == nil && !w.noImage && img != cur {
		// Pulled before it is used.
		if perr := w.ready(ctx, img); perr != nil {
			errs = append(errs, fmt.Sprintf("the runner image %s can't be had: %v", rel.Version, perr))
		} else {
			w.mu.Lock()
			if w.st.ImageVersion == "" {
				w.st.ImageVersion = imageRelease(cur) // a state written before it was kept
			}
			switch {
			case cur != "" && w.st.ImageVersion == rel.Version:
				// The same release under another digest: taken, as GitHub
				// publishes it, and said.
				w.st.ImageWas, w.st.ImageChanged = cur, w.now()
				w.log("the runner image of release %s changed: now %s (was %s)", rel.Version, img, cur)
			default:
				w.st.ImageWas, w.st.ImageChanged = "", time.Time{} // another release's image: a note of an earlier one goes
			}
			w.st.Image, w.st.ImageVersion = img, rel.Version
			w.mu.Unlock()
		}
	}
	var keep []string
	if err == nil {
		fetch := w.fetch
		if fetch == nil {
			fetch = func(ctx context.Context, a runner.Asset, dir string) (string, error) {
				return runner.Fetch(ctx, nil, a, dir)
			}
		}
		for _, p := range w.platforms {
			a, ok := rel.Tarballs[p]
			if !ok {
				errs = append(errs, fmt.Sprintf("runner %s has no file for %s", rel.Version, p))
				continue
			}
			// Asked for at every check: the file that is there is checked
			// against GitHub's digest again, and fetched again when it is
			// gone or isn't the one.
			path, ferr := fetch(ctx, a, w.dir)
			if ferr != nil {
				errs = append(errs, fmt.Sprintf("the runner %s for %s can't be had: %v", rel.Version, p, ferr))
				continue
			}
			w.mu.Lock()
			if w.st.Tarballs == nil {
				w.st.Tarballs = map[string]tarball{}
			}
			w.st.Tarballs[p] = tarball{Path: path, SHA256: a.SHA256, Version: rel.Version}
			w.mu.Unlock()
			keep = append(keep, path)
		}
	}
	if err == nil {
		w.mu.Lock()
		switch {
		case len(errs) > 0:
			w.st.CheckErr = strings.Join(errs, "; ")
			if w.st.Version == "" && (w.noImage || (img != "" && w.st.Image == img)) {
				w.st.Version = rel.Version // the first runner, as far as it was had
			}
		default:
			if was != "" && was != rel.Version {
				w.log("a newer runner: %s, from the next job (was %s)", rel.Version, was)
			}
			w.st.Version, w.st.BehindSince = rel.Version, time.Time{}
		}
		prune := len(errs) == 0 && !w.pruned && w.dir != ""
		w.pruned = w.pruned || prune
		w.mu.Unlock()
		// Earlier releases' files go when burner starts, not while it
		// serves: a clone being started may be copying one.
		if prune {
			runner.Prune(w.dir, keep...)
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
	if w.st.Image == "" && !w.noImage {
		return "", fmt.Errorf("no runner yet, and the newest can't be had: %v", errors.New(w.st.CheckErr))
	}
	if w.noImage {
		return "", nil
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

// lastTarballs are the runner's files for VMs as burner last kept them.
type lastTarballs map[string]tarball

func (l lastTarballs) tarballFor(platform string) (vmpal.Tarball, error) {
	t, ok := l[platform]
	if !ok {
		return vmpal.Tarball{}, fmt.Errorf("burner has no runner for %s yet: burner run downloads it", platform)
	}
	return vmpal.Tarball{Path: t.Path, SHA256: t.SHA256, Version: t.Version}, nil
}

// Tarballs is where the runner to copy into a clone comes from.
type Tarballs = tarballs

// LastTarballs is where env check gets the runner to copy into a clone when
// no burner runs: what the last one kept in its state directory.
func LastTarballs(stateDir string) Tarballs {
	var st runnerState
	if b, err := os.ReadFile(filepath.Join(stateDir, "runner.json")); err == nil {
		json.Unmarshal(b, &st)
	}
	return lastTarballs(st.Tarballs)
}

// FetchTarballs has a release's files for the VM kinds on this machine,
// downloading and checking those that aren't (as burner run does), and gives
// them as a source. A kind whose file can't be had has none.
func FetchTarballs(ctx context.Context, rel runner.Release, stateDir string, kinds []string) Tarballs {
	out := lastTarballs{}
	for _, k := range kinds {
		p := vmpal.Platform(k)
		a, ok := rel.Tarballs[p]
		if !ok {
			continue
		}
		if path, err := runner.Fetch(ctx, nil, a, RunnersDir(stateDir)); err == nil {
			out[p] = tarball{Path: path, SHA256: a.SHA256, Version: rel.Version}
		}
	}
	return out
}

// imageRelease is the release an image reference names
// (ghcr.io/actions/actions-runner:2.338.2@sha256:…), or "".
func imageRelease(ref string) string {
	name, _, ok := strings.Cut(ref, "@")
	if !ok {
		return ""
	}
	if i := strings.LastIndex(name, ":"); i >= 0 && !strings.Contains(name[i:], "/") {
		return name[i+1:]
	}
	return ""
}
