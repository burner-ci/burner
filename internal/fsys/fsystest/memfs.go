package fsystest

import (
	"io/fs"
	"path/filepath"
	"sync"

	"github.com/burner-ci/burner/internal/fsys"
)

// Mem is an in-memory file system that can lose power. It keeps, for each
// file, what was written and what was synced, and for each directory, the
// names it holds and the names it held at its last sync. PowerLoss puts back
// what a disk that honours fsync keeps: synced content, under the names a
// directory sync made durable. Directories themselves are taken to be durable.
type Mem struct {
	mu      sync.Mutex
	names   map[string]*inode // the current view
	durable map[string]*inode // names as of each directory's last sync
	locks   map[string]*sync.Mutex
}

type inode struct {
	data   []byte
	synced []byte
}

// NewMem returns an empty Mem.
func NewMem() *Mem {
	return &Mem{names: map[string]*inode{}, durable: map[string]*inode{}, locks: map[string]*sync.Mutex{}}
}

var _ fsys.FS = (*Mem)(nil)

// PowerLoss drops everything not made durable.
func (m *Mem) PowerLoss() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.names = map[string]*inode{}
	for name, ino := range m.durable {
		ino.data = append([]byte(nil), ino.synced...)
		m.names[name] = ino
	}
}

func (m *Mem) ReadFile(name string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ino, ok := m.names[filepath.Clean(name)]
	if !ok {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return append([]byte(nil), ino.data...), nil
}

func (m *Mem) open(name string, trunc bool) (fsys.File, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	name = filepath.Clean(name)
	ino, ok := m.names[name]
	if !ok {
		ino = &inode{}
		m.names[name] = ino
	} else if trunc {
		ino.data = nil
	}
	return &memFile{m: m, ino: ino}, nil
}

func (m *Mem) Create(name string) (fsys.File, error) { return m.open(name, true) }
func (m *Mem) Append(name string) (fsys.File, error) { return m.open(name, false) }

func (m *Mem) Rename(oldname, newname string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	oldname, newname = filepath.Clean(oldname), filepath.Clean(newname)
	ino, ok := m.names[oldname]
	if !ok {
		return &fs.PathError{Op: "rename", Path: oldname, Err: fs.ErrNotExist}
	}
	m.names[newname] = ino
	delete(m.names, oldname)
	return nil
}

func (m *Mem) SyncDir(dir string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	dir = filepath.Clean(dir)
	for name := range m.durable {
		if filepath.Dir(name) == dir {
			delete(m.durable, name)
		}
	}
	for name, ino := range m.names {
		if filepath.Dir(name) == dir {
			m.durable[name] = ino
		}
	}
	return nil
}

func (m *Mem) MkdirAll(string) error { return nil }

func (m *Mem) Lock(name string) (func() error, error) {
	m.mu.Lock()
	l, ok := m.locks[name]
	if !ok {
		l = &sync.Mutex{}
		m.locks[name] = l
	}
	m.mu.Unlock()
	l.Lock()
	return func() error { l.Unlock(); return nil }, nil
}

type memFile struct {
	m   *Mem
	ino *inode
}

func (f *memFile) Write(p []byte) (int, error) {
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	f.ino.data = append(f.ino.data, p...)
	return len(p), nil
}

func (f *memFile) Sync() error {
	f.m.mu.Lock()
	defer f.m.mu.Unlock()
	f.ino.synced = append([]byte(nil), f.ino.data...)
	return nil
}

func (f *memFile) Close() error { return nil }
