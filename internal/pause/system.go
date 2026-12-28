package pause

import "time"

// system is the machine as the logic sees it. Nothing behind it decides
// anything: it reads, it does one thing, or it says that it could not.
type system interface {
	Boot() string // runner.BootHash; the boot id itself stays on the machine
	Now() time.Time
	Uptime() (time.Duration, error) // since boot, with the time asleep; no change of the date moves it
	Sleep(time.Duration)

	Owner() (owner, error)  // the owner's file as it is now; any doubt is an error
	Version() (int, error)  // of systemd
	Procs() ([]proc, error) // every process
	// Units has every service unit that systemd has loaded, the listed ones in
	// any case, and the runner services that are only installed.
	Units(listed ...string) (map[string]unit, error)
	Frozen(cgroup string) (bool, error)
	Alive(cgroup string) (bool, error) // whether any process is in it or below it
	Account(name string, gids []int) (account, error)

	Pin(pid int) (pinned, error)
	Freeze(service string) error
	Thaw(service string) error
	Kill(cgroup string) error // ends every process in it and below it, frozen as they are
	// Off has systemd stop the service, which cancels a start that is still to
	// come, and forget that it failed. It would wake what is frozen in it.
	Off(service string) error
	Start(service string) error // no error does not mean that it runs: the condition may have kept it back
	// SetTimer has expire end the pause after that time, then every retryEvery
	// until it is stopped. The timer carries the pause itself and needs no
	// file. It is an error if there is one already.
	SetTimer(p pause, after time.Duration) error
	StopTimer(id string) error

	// The owner's program for local work. Gate runs it only with the
	// checksum that GateSum gave when the pause began.
	GateSum(program string) (string, error)
	Gate(program, sum, verb, id string) (string, error)

	Lock() (unlock func(), err error)
	Load() ([]byte, error) // any doubt is an error, also that there is none
	Save([]byte) error
	// The hold is the file that the start condition looks for, and the one sign
	// of a seal. Held is true for whatever has its name, with an error if the
	// condition would not see it.
	Held() (bool, error)
	Hold(id string) error
	Unhold() error
	Audit(line []byte) error
}

// unit is a service unit as systemd has it loaded, whatever its files say.
type unit struct {
	Active  string // ActiveState
	Sub     string // SubState
	User    string
	Main    int    // MainPID
	Cgroup  string // ControlGroup; empty without one
	Job     bool   // a start or stop of it is queued
	Guarded bool   // it has the start condition, also after a reload
	Tied    bool   // systemd would stop it because of another unit
}

// proc is one process. The start time, in clock ticks since boot, tells it
// from a later one with the same pid.
type proc struct {
	PID     int
	Parent  int
	Start   uint64
	Stopped bool  // by a signal, with all its threads
	Dead    bool  // it has ended, and its parent has not taken note yet
	UIDs    []int // real, effective, saved, file system
	Groups  []int // the same of its groups, and the further ones
	Exe     string
	Cgroup  string
}

// pinned is one process, held by a pidfd: a signal through it can't reach
// another process that was given the same pid.
type pinned interface {
	Start() (uint64, error) // as read after the process was pinned
	Stop() error
	Continue() error
	Close()
}

type account struct {
	UID    int
	Groups []string // names, also of the gids that were asked for
	Sudo   bool     // sudo lets it run something
}
