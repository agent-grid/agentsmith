package pause

import (
	"io/fs"
	"time"
)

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
	GIDs   []int    // of its groups, with those that were asked for
	Groups []string // the names of these
	Sudo   bool     // sudo lets it run something
	Rules  []string // that is, one line each as sudo lists them
}

// ground is the machine as the audit reads it, besides system.
type ground interface {
	system
	Lstat(name string) (node, error)
	Readlink(name string) (string, error)
	List(dir string) ([]string, error)
	Text(name string) ([]byte, error)                       // of a plain file; nil for a compiled program
	Systemd() ([]sysUnit, error)                            // units of every type that are loaded or that something can start
	Sockets() ([]string, error)                             // the files of unix sockets, and dockerPort
	Agent(account string) (program, home string, err error) // as its service has them
}

// node is a file, folder or link, as far as it decides who may do what with it.
type node struct {
	Mode     fs.FileMode
	UID, GID int
	ACL      bool // further accounts may do what the group may: an ACL shows its limit there
	Caps     bool // it gives capabilities to whoever runs it
}

// sysUnit is a unit of systemd.
type sysUnit struct {
	Name     string
	User     string
	Files    []string   // the unit's own; if root runs it, or a runner, also those with its environment
	Commands [][]string // what root runs for it: program and arguments
	Starts   []string   // units that it can start

	Restart, KillMode        string
	Stop, Watchdog, RunLimit uint64 // microseconds
}

// dockerPort stands for Docker's port without TLS among the sockets.
const dockerPort = "TCP port 2375"
