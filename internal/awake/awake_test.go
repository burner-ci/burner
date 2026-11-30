package awake

import (
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

// Held while at least one job runs, and no longer.
func TestHeldWhileJobsRun(t *testing.T) {
	k := With(func() []string { return []string{"/bin/sleep", "300"} }, nil)
	if held, _ := k.Held(); held {
		t.Fatal("held with no job")
	}
	k.Hold()
	held, pid := k.Held()
	if !held || !alive(pid) {
		t.Fatal("not held with a job")
	}
	k.Hold()
	k.Release()
	if held, p := k.Held(); !held || p != pid {
		t.Fatal("let go with a job still running")
	}
	k.Release()
	if held, _ := k.Held(); held {
		t.Fatal("held after the last job")
	}
	deadline := time.Now().Add(2 * time.Second)
	for alive(pid) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if alive(pid) {
		t.Fatal("the holder still runs")
	}
	k.Release() // more releases than holds: nothing
}

// A holder that ends on its own isn't taken as held: it is started again, a
// few times at most.
func TestHolderEndingOnItsOwn(t *testing.T) {
	k := With(func() []string { return []string{"/usr/bin/false"} }, nil)
	k.Hold()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		k.mu.Lock()
		tries, cmd := k.tries, k.cmd
		k.mu.Unlock()
		if tries == 3 && cmd == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if held, _ := k.Held(); held {
		t.Fatal("held, by a holder that ended")
	}
	k.Release()
}

// The holder gets a short, explicit environment: nothing of burner's.
func TestHolderEnvironment(t *testing.T) {
	t.Setenv("GH_TOKEN", "do-not-pass")
	out := t.TempDir() + "/env"
	k := With(func() []string { return []string{"/bin/sh", "-c", "env > " + out + "; sleep 30"} }, nil)
	k.Hold()
	defer k.Release()
	deadline := time.Now().Add(3 * time.Second)
	var b []byte
	for len(b) == 0 && time.Now().Before(deadline) {
		b, _ = os.ReadFile(out)
		time.Sleep(10 * time.Millisecond)
	}
	if strings.Contains(string(b), "do-not-pass") || !strings.Contains(string(b), "PATH=/usr/bin:/bin") {
		t.Fatalf("%s", b)
	}
}
