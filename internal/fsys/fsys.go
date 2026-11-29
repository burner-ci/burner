// Package fsys is the narrow file system burner's state is written through.
//
// Everything that must survive a crash goes through FS, so a test can make any
// single write, sync or rename fail, before or after it takes effect.
package fsys

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// File is a file open for writing.
type File interface {
	io.Writer
	Sync() error
	Close() error
}

// FS is what burner's state code needs from a file system.
type FS interface {
	ReadFile(name string) ([]byte, error)
	// Create opens name for writing, truncated, readable by the user alone.
	Create(name string) (File, error)
	// Append opens name for appending, creating it if needed.
	Append(name string) (File, error)
	Rename(oldname, newname string) error
	// SyncDir makes a rename or a new file in dir durable.
	SyncDir(dir string) error
	MkdirAll(dir string) error
	// Lock takes an exclusive lock on name, held across processes, waiting for it.
	// The lock is released by unlock, or by the kernel when the process ends.
	Lock(name string) (unlock func() error, err error)
}

// OS is the real file system.
type OS struct{}

var _ FS = OS{}

func (OS) ReadFile(name string) ([]byte, error) { return os.ReadFile(name) }

func (OS) Create(name string) (File, error) {
	return os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
}

func (OS) Append(name string) (File, error) {
	return os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
}

func (OS) Rename(oldname, newname string) error { return os.Rename(oldname, newname) }

func (OS) SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}

func (OS) MkdirAll(dir string) error { return os.MkdirAll(dir, 0o700) }

func (OS) Lock(name string) (func() error, error) {
	f, err := os.OpenFile(name, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return func() error {
		uerr := syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		if cerr := f.Close(); uerr == nil {
			uerr = cerr
		}
		return uerr
	}, nil
}

// WriteFileAtomic replaces name with data so that a crash leaves either the old
// content or the new, never a mix: write a temporary file, sync it, rename it
// over name, sync the directory.
func WriteFileAtomic(fs FS, name string, data []byte) error {
	tmp := name + ".tmp"
	f, err := fs.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := fs.Rename(tmp, name); err != nil {
		return err
	}
	return fs.SyncDir(filepath.Dir(name))
}
