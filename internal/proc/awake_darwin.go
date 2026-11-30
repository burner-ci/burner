package proc

import (
	"time"

	"golang.org/x/sys/unix"
)

// clockUptimeRaw is CLOCK_UPTIME_RAW: mach_absolute_time, which stops while
// the Mac sleeps.
const clockUptimeRaw = 8

func awake() (time.Duration, string, bool) {
	var ts unix.Timespec
	if err := unix.ClockGettime(clockUptimeRaw, &ts); err != nil {
		return 0, "", false
	}
	boot, err := unix.Sysctl("kern.bootsessionuuid")
	if err != nil || boot == "" {
		return 0, "", false
	}
	return time.Duration(ts.Nano()), boot, true
}
