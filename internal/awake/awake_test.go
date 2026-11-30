package awake

import (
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
