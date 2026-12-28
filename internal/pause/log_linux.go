package pause

import "time"

const logTimeout = 5 * time.Second

// Log has a time limit, as the runner's account chooses where that file is.
func (linux) Log(listener proc) ([]byte, error) {
	return within(logTimeout, func() ([]byte, error) { return readLog("/proc", listener) })
}
