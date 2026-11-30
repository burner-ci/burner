//go:build awake

package awake

import (
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

// The real caffeinate: macOS shows its assertions while a job runs, and none
// of burner's after.
//
//	go test -tags awake ./internal/awake
func TestRealCaffeinate(t *testing.T) {
	k := New(t.Logf)
	k.Hold()
	_, pid := k.Held()
	out, _ := exec.Command("pmset", "-g", "assertions").Output()
	if !strings.Contains(string(out), "pid "+strconv.Itoa(pid)+"(caffeinate)") {
		t.Fatalf("no assertion by caffeinate %d:\n%s", pid, out)
	}
	t.Logf("while a job runs: %s", line(string(out), strconv.Itoa(pid)))
	k.Release()
	out, _ = exec.Command("pmset", "-g", "assertions").Output()
	if strings.Contains(string(out), "pid "+strconv.Itoa(pid)+"(") {
		t.Fatalf("still held after:\n%s", out)
	}
}

func line(s, pid string) string {
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, "pid "+pid+"(") {
			return strings.TrimSpace(l)
		}
	}
	return ""
}
