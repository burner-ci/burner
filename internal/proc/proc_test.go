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

// The awake clock goes forward, names its boot, and never runs ahead of the
// wall clock: asleep or not, a machine isn't awake longer than time passed.
func TestAwake(t *testing.T) {
	d1, boot, ok := Awake()
	if !ok {
		t.Skip("no awake clock on this system")
	}
	if boot == "" || d1 <= 0 {
		t.Fatalf("awake %v, boot %q", d1, boot)
	}
	t0 := time.Now()
	time.Sleep(30 * time.Millisecond)
	d2, boot2, _ := Awake()
	if boot2 != boot {
		t.Fatalf("the boot changed: %q, %q", boot, boot2)
	}
	if got, wall := d2-d1, time.Since(t0); got < 20*time.Millisecond || got > wall+50*time.Millisecond {
		t.Fatalf("awake advanced %v while %v passed", got, wall)
	}
}
