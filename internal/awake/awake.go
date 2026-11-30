// Package awake keeps the host awake while a job runs (section 6), and no
// longer: caffeinate on macOS, systemd-inhibit on Linux, held while at least
// one job runs and ended when the last ends. The holder can't outlive burner:
// caffeinate watches burner's process, and on Linux it gets a signal when
// burner dies.
package awake

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"sync"
)

// Keeper holds the host awake for its jobs.
type Keeper struct {
	mu   sync.Mutex
	n    int
	cmd  *exec.Cmd
	argv func() []string // the holder's command; nil: none on this system
	log  func(format string, args ...any)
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
	if k.n == 1 && k.argv != nil {
		a := k.argv()
		cmd := exec.Command(a[0], a[1:]...)
		cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
		deathSignal(cmd)
		if err := cmd.Start(); err != nil {
			k.log("keeping the host awake (%s): %v", a[0], err)
			return
		}
		k.cmd = cmd
		go cmd.Wait()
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

func describe(argv []string) string { return fmt.Sprint(argv) }
