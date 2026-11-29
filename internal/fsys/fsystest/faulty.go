// Package fsystest has a file system that fails on purpose, for tests.
package fsystest

import (
	"errors"
	"sync"

	"github.com/burner-ci/burner/internal/fsys"
)

// ErrInjected is the error of the operation chosen to fail.
var ErrInjected = errors.New("fsystest: injected fault")

// ErrCrashed is the error of every operation after the injected fault: the
// process is taken to be dead from then on.
var ErrCrashed = errors.New("fsystest: process crashed")

// Faulty wraps a file system and fails its FailAt-th counted operation (1-based;
// 0 never fails). Counted operations: Create, Append, Write, Sync, Close, Rename,
// SyncDir, MkdirAll. With After false the operation doesn't take effect (a Write
// writes half its bytes, as a torn write would); with After true it takes
// effect and the error is returned anyway, as when a process dies just after.
// Every operation after that fails with ErrCrashed and does nothing, except
// releasing a lock, which the kernel does for a dead process.
//
// With Survive the process lives on: only the FailAt-th operation fails, and
// the ones after it work, as after an I/O error that a running process sees.
type Faulty struct {
	FS      fsys.FS
	FailAt  int
	After   bool
	Survive bool
	// Also is a second operation that fails (with Survive), 0 for none.
	Also int

	mu      sync.Mutex
	n       int
	crashed bool
	hit     bool
}

var _ fsys.FS = (*Faulty)(nil)

// Ops is how many counted operations were seen.
func (f *Faulty) Ops() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.n
}

// Crashed says whether the fault was hit.
func (f *Faulty) Crashed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hit
}

// step decides the fate of one counted operation: run it fully, partly, or not.
func (f *Faulty) step() (fail, doIt bool, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.crashed {
		return true, false, ErrCrashed
	}
	f.n++
	if f.Survive && f.Also != 0 && f.n == f.Also {
		return true, false, ErrInjected
	}
	if f.FailAt != 0 && f.n == f.FailAt {
		f.crashed = !f.Survive
		f.hit = true
		return true, f.After, ErrInjected
	}
	return false, true, nil
}

func (f *Faulty) dead() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.crashed
}

func (f *Faulty) ReadFile(name string) ([]byte, error) {
	if f.dead() {
		return nil, ErrCrashed
	}
	return f.FS.ReadFile(name)
}

func (f *Faulty) open(open func(string) (fsys.File, error), name string) (fsys.File, error) {
	fail, doIt, err := f.step()
	if fail && !doIt {
		return nil, err
	}
	file, oerr := open(name)
	if oerr != nil {
		return nil, oerr
	}
	if fail {
		file.Close()
		return nil, err
	}
	return &faultyFile{f: f, file: file}, nil
}

func (f *Faulty) Create(name string) (fsys.File, error) { return f.open(f.FS.Create, name) }
func (f *Faulty) Append(name string) (fsys.File, error) { return f.open(f.FS.Append, name) }

func (f *Faulty) simple(do func() error) error {
	fail, doIt, err := f.step()
	if doIt {
		if derr := do(); derr != nil && !fail {
			return derr
		}
	}
	return err
}

func (f *Faulty) Rename(o, n string) error {
	return f.simple(func() error { return f.FS.Rename(o, n) })
}
func (f *Faulty) SyncDir(dir string) error {
	return f.simple(func() error { return f.FS.SyncDir(dir) })
}
func (f *Faulty) MkdirAll(dir string) error {
	return f.simple(func() error { return f.FS.MkdirAll(dir) })
}

func (f *Faulty) Lock(name string) (func() error, error) {
	if f.dead() {
		return nil, ErrCrashed
	}
	return f.FS.Lock(name)
}

type faultyFile struct {
	f    *Faulty
	file fsys.File
}

func (w *faultyFile) Write(p []byte) (int, error) {
	fail, doIt, err := w.f.step()
	switch {
	case !fail:
		return w.file.Write(p)
	case doIt:
		n, _ := w.file.Write(p)
		return n, err
	default:
		if err == ErrInjected {
			n, _ := w.file.Write(p[:len(p)/2])
			return n, err
		}
		return 0, err
	}
}

func (w *faultyFile) Sync() error { return w.f.simple(w.file.Sync) }

func (w *faultyFile) Close() error {
	fail, doIt, err := w.f.step()
	cerr := w.file.Close() // the descriptor goes either way, as it would when a process dies
	if !fail {
		return cerr
	}
	_ = doIt
	return err
}
