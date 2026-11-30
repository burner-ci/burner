package awake

import (
	"os/exec"
	"syscall"
)

// holder is systemd-inhibit holding off sleep and idle while a sleep that
// never ends runs; none without systemd-inhibit.
func holder() func() []string {
	p, err := exec.LookPath("systemd-inhibit")
	if err != nil {
		for _, c := range []string{"/usr/bin/systemd-inhibit", "/bin/systemd-inhibit"} {
			if _, err := exec.LookPath(c); err == nil {
				p = c
				break
			}
		}
	}
	if p == "" {
		return nil
	}
	return func() []string {
		return []string{p, "--what=sleep:idle", "--who=burner", "--why=a CI job runs", "--mode=block", "sleep", "infinity"}
	}
}

// deathSignal kills the holder when burner dies, however it dies.
func deathSignal(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}
