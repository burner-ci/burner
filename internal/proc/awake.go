package proc

import "time"

// Awake is how long this machine has run since it booted, not counting the
// time it was asleep, and a name for that boot: two readings compare only
// when their boots are the same. ok is false where the system gives neither.
//
// A deadline counted on the wall clock passes while a laptop sleeps, though
// nothing ran meanwhile; one counted here doesn't.
func Awake() (d time.Duration, boot string, ok bool) {
	return awake()
}
