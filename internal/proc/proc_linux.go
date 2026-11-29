package proc

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

func start(pid int) (string, bool, error) {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("proc: reading process %d: %w", pid, err)
	}
	// The command name, in parentheses, may hold spaces and parentheses: the
	// fields are counted from the last ')'.
	i := bytes.LastIndexByte(stat, ')')
	if i < 0 {
		return "", false, fmt.Errorf("proc: process %d: unexpected stat", pid)
	}
	fields := strings.Fields(string(stat[i+1:]))
	// fields[0] is the state (field 3), fields[19] the start time in ticks since
	// boot (field 22).
	if len(fields) < 20 {
		return "", false, fmt.Errorf("proc: process %d: short stat", pid)
	}
	if fields[0] == "Z" || fields[0] == "X" {
		return "", false, nil
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", false, fmt.Errorf("proc: reading boot ID: %w", err)
	}
	return strings.TrimSpace(string(boot)) + ":" + fields[19], true, nil
}
