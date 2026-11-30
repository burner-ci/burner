package proc

import (
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func awake() (time.Duration, string, bool) {
	// CLOCK_MONOTONIC doesn't count the time a Linux machine is suspended
	// (CLOCK_BOOTTIME does).
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		return 0, "", false
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil || len(strings.TrimSpace(string(boot))) == 0 {
		return 0, "", false
	}
	return time.Duration(ts.Nano()), strings.TrimSpace(string(boot)), true
}
