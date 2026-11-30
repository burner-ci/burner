package awake

import "os/exec"

// holder is caffeinate: no idle sleep, no system sleep on power, for as long as
// burner's process lives (-w), whatever ends it.
func holder() func() []string {
	return func() []string { return []string{"/usr/bin/caffeinate", "-i", "-s", "-w", pid} }
}

func deathSignal(*exec.Cmd) {}
