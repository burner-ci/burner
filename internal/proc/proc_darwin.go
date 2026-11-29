package proc

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

const szomb = 5 // p_stat of a process that ended and waits to be reaped

func start(pid int) (string, bool, error) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		// The sysctl answers with nothing (EIO in x/sys) for a process that went
		// between the kill check and here. Ask again to tell that from a failure.
		if errors.Is(err, unix.EIO) && unix.Kill(pid, 0) == unix.ESRCH {
			return "", false, nil
		}
		return "", false, fmt.Errorf("proc: reading process %d: %w", pid, err)
	}
	if int(kp.Proc.P_pid) != pid {
		return "", false, fmt.Errorf("proc: asked for process %d, got %d", pid, kp.Proc.P_pid)
	}
	if kp.Proc.P_stat == szomb {
		return "", false, nil
	}
	t := kp.Proc.P_starttime
	return fmt.Sprintf("%d.%06d", t.Sec, t.Usec), true, nil
}
