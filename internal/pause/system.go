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

	Owner() (owner, error)  // the owner's file as it is now; any doubt is an error
	Version() (int, error)  // of systemd
	Procs() ([]proc, error) // every process
	// Units has every service unit that systemd has loaded, the listed ones in
	// any case, and the runner services that are only installed.
	Units(listed ...string) (map[string]unit, error)
	Show(names ...string) (map[string]unit, error) // these units, of any type; one that is missing is left out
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

// unit is a unit as systemd has it loaded, whatever its files say. Only a
// service has all of it.
type unit struct {
	Active  string // ActiveState
	Sub     string // SubState
	User    string
	Main    int    // MainPID
	Cgroup  string // ControlGroup; empty without one
	Job     bool   // a start or stop of it is queued
	Guarded bool   // it has the start condition, also after a reload
	Tied    bool   // systemd would stop it because of another unit
	// Needs are the units that it can't do without: what it requires or is bound
	// to. When one of them stops, systemd stops it too.
	Needs []string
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
	Systemd() ([]sysUnit, error)                            // units of every type that are loaded or could be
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
	Stops    []string   // units that stop when it starts, or when it stops
	Unused   bool       // it is not loaded, and only a person would start it
	Stale    bool       // its files have changed since systemd read them
	Blinding []string   // settings that can keep the start condition from seeing the hold

	Restart, KillMode        string
	Stop, Watchdog, RunLimit uint64 // microseconds
}

// dockerPort stands for Docker's port without TLS among the sockets.
const dockerPort = "TCP port 2375"
