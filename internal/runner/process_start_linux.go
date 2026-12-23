package runner

import (
	"time"

	"golang.org/x/sys/unix"
)

// clockTick is the unit of /proc/<pid>/stat times: USER_HZ, 100 on every
// Linux architecture Go supports.
const clockTick = 10 * time.Millisecond

// ProcessStarted is when a live process started, from /proc/<pid>/stat.
func ProcessStarted(pid int) (time.Time, error) {
	id, err := kernelProcess(pid)
	if err != nil {
		return time.Time{}, err
	}
	var up unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &up); err != nil {
		return time.Time{}, err
	}
	return time.Now().Add(time.Duration(id.start)*clockTick - time.Duration(up.Nano())), nil
}
