//go:build darwin || linux

package token

import (
	"os"

	"golang.org/x/sys/unix"
)

// noEcho turns a terminal's echo off, and returns what puts it back; an error
// when f isn't a terminal.
func noEcho(f *os.File) (func(), error) {
	fd := int(f.Fd())
	t, err := unix.IoctlGetTermios(fd, getTermios)
	if err != nil {
		return nil, err
	}
	old := *t
	t.Lflag &^= unix.ECHO
	if err := unix.IoctlSetTermios(fd, setTermios, t); err != nil {
		return nil, err
	}
	return func() { unix.IoctlSetTermios(fd, setTermios, &old) }, nil
}
