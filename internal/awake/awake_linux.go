package awake

import (
	"context"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// holder is systemd-inhibit holding off sleep and idle while a sleep that
// never ends runs; none without systemd-inhibit.
//
// polkit lets a user block sleep only from an active session (Ubuntu's
// defaults ask for an administrator's authentication otherwise), and a user
// service has none; blocking idle, which is what suspends an idle machine, it
// lets anyone do (seen on Ubuntu 26.04, 2026-11-30). So sleep and idle are
// asked for first, and idle alone when that is refused: a sleep the user asks
// for still happens then.
func holder() func() []string {
	p := ""
	for _, c := range []string{"systemd-inhibit", "/usr/bin/systemd-inhibit", "/bin/systemd-inhibit"} {
		if x, err := exec.LookPath(c); err == nil {
			p = x
			break
		}
	}
	if p == "" {
		return nil
	}
	what := sync.OnceValue(func() string { return inhibitWhat(p) })
	return func() []string {
		return []string{p, "--what=" + what(), "--who=burner", "--why=a CI job runs", "--mode=block", "sleep", "infinity"}
	}
}

// inhibitWhat is what systemd-inhibit may block here: sleep:idle, or idle.
func inhibitWhat(p string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	try := exec.CommandContext(ctx, p, "--what=sleep:idle", "--who=burner", "--why=a check", "--mode=block", "true")
	try.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
	if try.Run() == nil {
		return "sleep:idle"
	}
	return "idle"
}

// Holds is what the holder holds off, for status and doctor.
func Holds() string {
	h := holder()
	if h == nil {
		return "nothing: no systemd-inhibit here"
	}
	switch h()[1] {
	case "--what=sleep:idle":
		return "sleep and idle (systemd-inhibit)"
	default:
		return "idle only (systemd-inhibit): polkit lets a service without a session block idle, which suspends an " +
			"idle machine, and not sleep, which a user can still ask for"
	}
}

// deathSignal kills the holder when burner dies, however it dies.
func deathSignal(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}
