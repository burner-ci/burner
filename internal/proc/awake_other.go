//go:build !darwin && !linux

package proc

import "time"

func awake() (time.Duration, string, bool) { return 0, "", false }
