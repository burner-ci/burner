package proc

import (
	"os/exec"
	"testing"
	"time"
)

func TestSelfIsStable(t *testing.T) {
	pid, a, err := Self()
	if err != nil {
		t.Fatal(err)
	}
	b, exists, err := Start(pid)
	if err != nil || !exists || a != b || a == "" {
		t.Fatalf("Start(self) = %q %v %v, Self gave %q", b, exists, err, a)
	}
}

func TestEndedProcess(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	tok, exists, err := Start(pid)
	if err != nil || !exists || tok == "" {
		t.Fatalf("running child: %q %v %v", tok, exists, err)
	}
	cmd.Process.Kill()
	// Not reaped yet: a zombie counts as ended.
	for range 200 {
		if _, exists, _ = Start(pid); !exists {
			break
		}
		sleepBriefly()
	}
	if exists {
		t.Fatal("killed child still seen as running before it is reaped")
	}
	cmd.Wait()
	if _, exists, err := Start(pid); exists || err != nil {
		t.Fatalf("reaped child: exists=%v err=%v", exists, err)
	}
}

func sleepBriefly() { time.Sleep(10 * time.Millisecond) }
