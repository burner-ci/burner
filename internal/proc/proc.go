// Package proc tells a process from a later one that got the same ID.
//
// A process is named by its ID and a start token: an opaque string that is the
// same each time it is asked for one process, and differs for a process that
// reuses the ID later, across a reboot too.
package proc

import (
	"errors"
	"os"
	"syscall"
)

// Start returns the start token of process pid. exists is false only when the
// system says there is no such process, or it has ended and waits to be reaped;
// any other failure is an error, so a caller never takes an unknown for dead.
func Start(pid int) (token string, exists bool, err error) {
	if pid <= 0 {
		return "", false, errors.New("proc: invalid process ID")
	}
	if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
		return "", false, nil
	}
	// EPERM means it exists under another user: its start time is still readable.
	return start(pid)
}

// Self returns this process's ID and start token.
func Self() (pid int, token string, err error) {
	pid = os.Getpid()
	token, exists, err := Start(pid)
	if err != nil {
		return 0, "", err
	}
	if !exists {
		return 0, "", errors.New("proc: this process can't see itself")
	}
	return pid, token, nil
}
