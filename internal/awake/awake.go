// Package awake keeps the host awake while a job runs (section 6), and no
// longer: caffeinate on macOS, systemd-inhibit on Linux, held while at least
// one job runs and ended when the last ends. The holder can't outlive burner:
// caffeinate watches burner's process, and on Linux it gets a signal when
// burner dies.
package awake

import (
	"os"
	"os/exec"
	"strconv"
	"sync"
)

// Keeper holds the host awake for its jobs.
type Keeper struct {
	mu    sync.Mutex
	n     int
	cmd   *exec.Cmd
	argv  func() []string // the holder's command; nil: none on this system
	log   func(format string, args ...any)
	tries int // holders that ended on their own, started again
}

// New is the keeper of this system, logging with log.
func New(log func(format string, args ...any)) *Keeper {
	if log == nil {
		log = func(string, ...any) {}
	}
	return &Keeper{argv: holder(), log: log}
}

// With is a keeper with a given holder, for tests.
func With(argv func() []string, log func(format string, args ...any)) *Keeper {
	k := New(log)
	k.argv = argv
	return k
}

// Hold is a job starting.
func (k *Keeper) Hold() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.n++
	k.start()
}

// restart is Hold for a holder that ended while jobs run; k is locked.
func (k *Keeper) restart() {
	if k.tries >= 3 {
		k.n++ // counted, not held: three holders ended on their own
		return
	}
	k.tries++
	k.n++
	k.start()
}

// start starts the holder if none runs and a job does; k is locked.
func (k *Keeper) start() {
	if k.n >= 1 && k.cmd == nil && k.argv != nil {
		a := k.argv()
		cmd := exec.Command(a[0], a[1:]...)
		cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
		deathSignal(cmd)
		if err := cmd.Start(); err != nil {
			k.log("keeping the host awake (%s): %v", a[0], err)
			return
		}
		k.cmd = cmd
		go func() {
			cmd.Wait()
			k.mu.Lock()
			defer k.mu.Unlock()
			if k.cmd == cmd {
				// It ended on its own: not held any more, and said so.
				k.cmd = nil
				k.log("the host isn't kept awake any more: %s ended", a[0])
				if k.n > 0 {
					k.n-- // the next Hold starts another
					k.restart()
				}
			}
		}()
	}
}

// Release is a job ending.
func (k *Keeper) Release() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.n == 0 {
		return
	}
	k.n--
	if k.n == 0 && k.cmd != nil {
		k.cmd.Process.Kill()
		k.cmd = nil
	}
}

// Held says whether the host is held awake now, and by what process.
func (k *Keeper) Held() (bool, int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.cmd == nil {
		return false, 0
	}
	return true, k.cmd.Process.Pid
}

var pid = strconv.Itoa(os.Getpid())
