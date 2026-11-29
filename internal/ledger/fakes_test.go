package ledger

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/burner-ci/burner/internal/fsys"
)

var (
	errDown     = errors.New("fake: not answering")
	errBusy     = fmt.Errorf("fake: %w", ErrRunnerBusy)
	errLost     = errors.New("fake: the answer was lost")
	errNoDelete = errors.New("fake: won't destroy")
)

// fakeBackend holds instances by handle. Foreign ones are not burner's.
type fakeBackend struct {
	mu        sync.Mutex
	inst      map[string]string // handle -> backend ID
	foreign   map[string]bool
	next      int
	lose      string // "exists" or "absent": the next Create's answer is lost
	noDelete  int    // the next n Destroys fail; -1 always
	finds     int
	onFind    func() // runs while Find is answering, outside the lock
	calls     int    // every Destroy call, whatever it found
	onDestroy func() // runs once, at the next Destroy, before it does anything
	destroys  []string
	violation string
}

func newBackend() *fakeBackend {
	b := &fakeBackend{inst: map[string]string{}, foreign: map[string]bool{}}
	// Someone else's instances, one named much like ours.
	for _, h := range []string{"burner-other-aaaaaaaaaa", "dev-box"} {
		b.inst[h] = "f-" + h
		b.foreign[h] = true
	}
	return b
}

func (b *fakeBackend) Create(handle string) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	lose := b.lose
	b.lose = ""
	if lose == "absent" {
		return "", errLost
	}
	b.next++
	id := fmt.Sprintf("i-%d", b.next)
	b.inst[handle] = id
	if lose == "exists" {
		return "", errLost
	}
	return id, nil
}

func (b *fakeBackend) Find(_ context.Context, handle string) (bool, error) {
	b.mu.Lock()
	b.finds++
	_, ok := b.inst[handle]
	hook := b.onFind
	b.mu.Unlock()
	if hook != nil {
		hook()
	}
	return ok, nil
}

func (b *fakeBackend) Destroy(_ context.Context, handle, id string) error {
	b.mu.Lock()
	hook := b.onDestroy
	b.onDestroy = nil
	b.mu.Unlock()
	if hook != nil {
		hook()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls++
	if b.noDelete != 0 {
		if b.noDelete > 0 {
			b.noDelete--
		}
		return errNoDelete
	}
	got, ok := b.inst[handle]
	if !ok {
		return nil
	}
	if id != "" && got != id {
		return fmt.Errorf("fake: %s is %s, not %s", handle, got, id)
	}
	if b.foreign[handle] {
		b.violation = "destroyed a foreign instance " + handle
	}
	delete(b.inst, handle)
	b.destroys = append(b.destroys, handle)
	return nil
}

func (b *fakeBackend) ours() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for h := range b.inst {
		if !b.foreign[h] {
			out = append(out, h)
		}
	}
	return out
}

type fakeRunner struct {
	repo, name string
	busy       bool
	foreign    bool
}

// fakeForge holds runner registrations. A busy runner can't be removed, as on GitHub.
type fakeForge struct {
	mu      sync.Mutex
	runners map[int64]*fakeRunner
	next    int64
	down    bool
	onFind  func() // runs while FindRunner is answering, outside the lock
	removes int    // every RemoveRunner call
}

func newForge() *fakeForge {
	f := &fakeForge{runners: map[int64]*fakeRunner{}, next: 100}
	f.runners[1] = &fakeRunner{repo: "o/r", name: "someone-elses-runner", foreign: true}
	return f
}

func (f *fakeForge) NewRunner(repo, name string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return 0, errDown
	}
	f.next++
	f.runners[f.next] = &fakeRunner{repo: repo, name: name}
	return f.next, nil
}

func (f *fakeForge) setBusy(id int64, busy bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r := f.runners[id]; r != nil {
		r.busy = busy
	}
}

// failLostJobs is the forge noticing that busy runners went away: their jobs
// fail and they can be removed.
func (f *fakeForge) failLostJobs() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.runners {
		r.busy = false
	}
}

func (f *fakeForge) setDown(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
}

func (f *fakeForge) FindRunner(_ context.Context, repo, name string) (int64, bool, error) {
	f.mu.Lock()
	hook := f.onFind
	var id int64
	found, down := false, f.down
	for rid, r := range f.runners {
		if r.repo == repo && r.name == name {
			id, found = rid, true
		}
	}
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	if down {
		return 0, false, errDown
	}
	return id, found, nil
}

func (f *fakeForge) RemoveRunner(_ context.Context, repo string, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removes++
	if f.down {
		return errDown
	}
	r := f.runners[id]
	if r == nil {
		return nil
	}
	if r.busy {
		return errBusy
	}
	delete(f.runners, id)
	return nil
}

func (f *fakeForge) ours() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.runners {
		if !r.foreign {
			out = append(out, r.name)
		}
	}
	return out
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// fakeLive says an owner is dead when it is in dead.
type fakeLive struct {
	mu      sync.Mutex
	dead    map[Owner]bool
	unknown map[Owner]bool // can't be told
}

func (f *fakeLive) kill(o Owner) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dead == nil {
		f.dead = map[Owner]bool{}
	}
	f.dead[o] = true
}

func (f *fakeLive) Alive(_ context.Context, o Owner) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unknown[o] {
		return false, errors.New("fake: can't tell")
	}
	return !f.dead[o], nil
}

var (
	ownerA = ProcessOwner(1001, "100.000001")
	ownerB = ProcessOwner(1002, "200.000002")
)

// world is one machine's state dir, backend and forge.
type world struct {
	t     *testing.T
	dir   string
	b     *fakeBackend
	f     *fakeForge
	clock *clock
	live  *fakeLive
	pool  int // the pool size lifecycle asks for
	base  fsys.FS
	jmax  int
}

func newWorld(t *testing.T) *world { return newWorldOn(t, nil, 50) }

// newWorldOn is a world whose state goes through base (nil: the real file
// system in a temp dir) with a journal bound of jmax.
func newWorldOn(t *testing.T, base fsys.FS, jmax int) *world {
	t.Helper()
	dir := "/state"
	if base == nil {
		dir = t.TempDir()
	}
	w := &world{t: t, dir: dir, b: newBackend(), f: newForge(),
		clock: &clock{t: time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)}, live: &fakeLive{}, pool: 2,
		base: base, jmax: jmax}
	if _, err := Init(w.dir, w.opts(ownerA, nil)); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *world) opts(self Owner, fs fsys.FS) Options {
	if fs == nil {
		fs = w.base
	}
	return Options{FS: fs, Self: self, Now: w.clock.now, JournalMax: w.jmax}
}

func (w *world) open(self Owner, fs fsys.FS) *Ledger {
	w.t.Helper()
	l, err := Open(w.dir, w.opts(self, fs))
	if err != nil {
		w.t.Fatal(err)
	}
	return l
}

func (w *world) settlers() Settlers {
	return Settlers{
		Instances: func(name string) (Instances, error) {
			if name != "fake" {
				return nil, fmt.Errorf("no backend %q", name)
			}
			return w.b, nil
		},
		Runners: func(name string) (Runners, error) {
			if name != "gh" {
				return nil, fmt.Errorf("no forge %q", name)
			}
			return w.f, nil
		},
	}
}

var spec = Spec{Forge: "gh", Repo: "o/r", Queue: "set-1", Label: "burner-linux",
	Pool: "linux", Backend: "fake", Template: "img", HandlePrefix: "burner-linux"}

// lifecycle runs section 5's steps for one job against the fakes. It stops at
// the first error, as a process that dies there would, or after step stop when
// stop > 0. It returns the attempt's ID once Begin wrote it.
func (w *world) lifecycle(ctx context.Context, l *Ledger, stop int) (id string, err error) {
	var a Attempt
	var inst string
	var rid int64
	name := "burner-linux-m-" + randomID()[:8]
	steps := []func() error{
		func() (err error) { a, err = l.Begin(spec, w.pool); id = a.ID; return },        // 1: lease, attempt, handle
		func() (err error) { inst, err = w.b.Create(a.Handle); return },                 // 2: create the instance
		func() (err error) { _, err = l.Created(a.ID, inst); return },                   // 3
		func() (err error) { _, err = l.RunnerRequested(a.ID, name); return },           // 4
		func() (err error) { rid, err = w.f.NewRunner(a.Repo, name); return },           // 5: one-job runner
		func() (err error) { _, err = l.RunnerRegistered(a.ID, rid); return },           // 6
		func() (err error) { _, err = l.Listening(a.ID); return },                       // 7: runner listening
		func() (err error) { w.f.setBusy(rid, true); _, err = l.Running(a.ID); return }, // 8: took the job
		func() (err error) { // 9: the forge says the job ended
			w.f.setBusy(rid, false)
			_, err = l.JobEnded(a.Forge, a.Repo, name, "succeeded")
			return
		},
		func() error { // 10: destroy and remove, then the journal
			done, err := l.Settle(ctx, a.ID, "", w.settlers())
			if err == nil && !done {
				err = errors.New("settle not done")
			}
			return err
		},
	}
	for i, step := range steps {
		if stop > 0 && i >= stop {
			return id, nil
		}
		if err := step(); err != nil {
			return id, err
		}
	}
	return id, nil
}

// recoverAll is another process starting after the first one died: it
// recovers until nothing is owed, letting time pass and letting the forge fail
// jobs whose runner went away.
func (w *world) recoverAll(ctx context.Context, l *Ledger) {
	w.t.Helper()
	if err := w.tryRecoverAll(ctx, l); err != nil {
		w.t.Fatalf("recover: %v", err)
	}
}

// tryRecoverAll is recoverAll for a process that may die on the way.
func (w *world) tryRecoverAll(ctx context.Context, l *Ledger) error {
	for range 4 {
		if _, err := l.Recover(ctx, w.live, w.settlers()); err != nil {
			return err
		}
		left, err := l.Attempts()
		if err != nil {
			return err
		}
		if len(left) == 0 {
			return nil
		}
		w.f.failLostJobs()
		w.clock.advance(time.Hour)
	}
	return nil
}

// clean asserts that nothing is lost track of and nothing foreign was touched.
func (w *world) clean(l *Ledger) {
	w.t.Helper()
	if left, err := l.Attempts(); err != nil || len(left) != 0 {
		w.t.Fatalf("ledger not empty: %+v %v", left, err)
	}
	if ours := w.b.ours(); len(ours) != 0 {
		w.t.Fatalf("instances left: %v", ours)
	}
	if w.b.violation != "" {
		w.t.Fatal(w.b.violation)
	}
	if len(w.b.foreign) != 2 || w.b.inst["dev-box"] == "" || w.b.inst["burner-other-aaaaaaaaaa"] == "" {
		w.t.Fatal("a foreign instance is gone")
	}
	if ours := w.f.ours(); len(ours) != 0 {
		w.t.Fatalf("runners left: %v", ours)
	}
	if _, ok := w.f.runners[1]; !ok {
		w.t.Fatal("a foreign runner is gone")
	}
	if n, err := l.PoolUsage(spec.Pool); err != nil || n != 0 {
		w.t.Fatalf("pool usage %d %v", n, err)
	}
}
