//go:build !darwin && !linux

package proc

import "errors"

func start(pid int) (string, bool, error) {
	return "", false, errors.New("proc: not supported on this system")
}
