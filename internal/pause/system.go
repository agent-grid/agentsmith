package pause

import "time"

// system is the machine as the logic sees it. Nothing behind it decides
// anything: it reads, it does one thing, or it says that it could not.
type system interface {
	Boot() string // runner.BootHash; the boot id itself stays on the machine
	Now() time.Time
	Uptime() (time.Duration, error) // since boot, with the time asleep; no change of the date moves it
	Sleep(time.Duration)

	Owner() (owner, error)           // the owner's file as it is now; any doubt is an error
	Units() (map[string]unit, error) // every service unit, and runner services that are only installed
	Procs() ([]proc, error)          // every process
	Frozen(cgroup string) (bool, error)
	Condition(service string) error // nil if systemd starts the service only without the hold
	Account(name string, gids []int) (account, error)
	Log(listener proc) ([]byte, error) // the end of the log that it writes, in whole lines (log.go)

	Pin(pid int) (pinned, error)
	Freeze(service string) error
	Thaw(service string) error
	Start(service string) error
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
	// of a seal. Held is true for whatever has its name, with an error if
	// systemd would not see it.
	Held() (bool, error)
	Hold(id string) error // on disk when it returns
	Unhold() error
	Audit(line []byte) error
}

// unit is a service unit of systemd.
type unit struct {
	Active string // ActiveState
	Sub    string // SubState
	User   string
	Main   int    // MainPID
	Cgroup string // ControlGroup; empty without one
	Kept   bool   // a condition kept back its last start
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
