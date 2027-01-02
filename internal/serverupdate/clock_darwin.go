package serverupdate

import (
	"time"

	"golang.org/x/sys/unix"
)

// sinceBoot names this boot and says how long it has lasted, sleep included.
// CLOCK_MONOTONIC_RAW goes on while the computer sleeps; CLOCK_UPTIME_RAW is the
// one that does not (clock_gettime(3)). Neither value here changes when the
// clock is set, as kern.boottime does.
func sinceBoot() (string, time.Duration, error) {
	id, err := unix.Sysctl("kern.bootsessionuuid")
	if err != nil {
		return "", 0, err
	}
	var t unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC_RAW, &t); err != nil {
		return "", 0, err
	}
	return id, time.Duration(t.Nano()), nil
}
