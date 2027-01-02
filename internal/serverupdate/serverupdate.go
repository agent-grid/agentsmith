// Package serverupdate is `agentsmith server update`: one round that looks for
// a newer signed release, waits, installs it, checks the server and keeps it or
// goes back (SPEC.md §9.2). It can be killed at any point; the next round
// finishes or undoes what was begun.
package serverupdate

import (
	"context"
	"errors"
	"io"
	"os"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
)

// The times of a round.
const (
	defaultDelay = 12 * time.Hour
	longWait     = 24 * time.Hour // of waiting after the delay: worth an alarm
	backOff      = 24 * time.Hour // after a stop that installed nothing
	maxDown      = 8 * time.Minute
	firstGood    = 10 * time.Minute // from the start to the first right look
	stayGood     = 5 * time.Minute  // and right from then on
	lastLook     = 20 * time.Minute // the whole check
	wrongInRow   = 3                // failed looks that are more than a hiccup
	startEvery   = 30 * time.Second // while nothing runs
	lookBefore   = time.Minute      // for the look before the stop
	tryAgain     = 10 * time.Second // after a step of going back that failed
	backWithin   = time.Hour        // after the copy, an older database goes over what a server may have written
	staysUp      = 30 * time.Second // a process that lasts this long runs; a shorter one is a restart
	lookDown     = 90 * time.Second // without one that lasts: nothing runs
	askFor       = 4 * time.Minute  // then it is not known what runs
	tryFor       = 3 * time.Minute  // all such tries of a round together
	lookEvery    = 10 * time.Second
	agentFresh   = 90 * time.Second // an agent that was not heard from for this long is gone
	clockJump    = 5 * time.Minute
	maxSeen      = 10
	maxTries     = 3
)

// Exit codes, as those of `agentsmith upgrade`.
const (
	CodeOK          = 0 // updated, nothing to do, or waiting
	CodeFailed      = 1 // nothing was installed
	CodeWentBack    = 3
	CodeNeedsPerson = 4
)

// Source is where releases come from. Nothing it says is trusted.
type Source interface {
	// List names the published releases that are no pre-releases.
	List(ctx context.Context) ([]string, error)
	// Open opens one file of a release.
	Open(ctx context.Context, version, file string) (io.ReadCloser, error)
}

// Clock is time. Only Now can be set by somebody.
type Clock interface {
	Now() time.Time // for what people read
	// Boot names this boot and says how long it has lasted.
	Boot() (id string, up time.Duration, err error)
	// Elapsed is the time since any fixed moment of this process.
	Elapsed() time.Duration
	Sleep(ctx context.Context, d time.Duration) error
	WithTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc)
}

// Service is the server's service as its manager runs it.
type Service interface {
	// Stop returns nil only when no process of the server is left.
	Stop(ctx context.Context) error
	// Start starts it when it does not run.
	Start(ctx context.Context) error
	// Running is the server's main process, 0 for none, and the SHA-256 of the
	// program that this process executes.
	Running(ctx context.Context) (pid int, program string, err error)
}

// Look is what the server says of itself.
type Look struct {
	Healthy bool
	Version string
	Page    bool
}

// Server asks the running server.
type Server interface {
	Look(ctx context.Context, address string) (Look, error)
}

// Sender sends a message to the people of this server. nil means that it was
// delivered for certain.
type Sender interface {
	Send(ctx context.Context, text string) error
}

// Disk says how much room there is, and on which disk.
type Disk interface {
	Free(path string) (dev, free uint64, err error)
}

// Runner runs a program that was checked, with no rights, and returns what it
// printed.
type Runner interface {
	Run(ctx context.Context, program string, args ...string) (string, error)
}

// Updater is everything a round needs.
type Updater struct {
	Folder  string // the updater's own folder, which only its account can write
	Program string // the server's installed program
	GOOS    string
	GOARCH  string
	Trust   config.Trust
	Owner   uint32 // who must own Program

	Source  Source
	Clock   Clock
	Service Service
	Server  Server
	Data    Data
	Disk    Disk
	Sender  Sender
	Runner  Runner
	// Verify is release.Verify.
	Verify func(signature, checksums []byte, version string) (commit string, err error)
	// PackageOwned reports whether a package manager owns the file.
	PackageOwned func(path string) bool
	// OwnMachine is the machine of this computer's own agent, "" without one.
	OwnMachine func(ctx context.Context) (string, error)
	Say        func(format string, args ...any)
	// Hook is called before and after every step. Tests stop a round there.
	Hook func(step string)
	sync func(*os.File) error // tests that run very many rounds do less; nil: fsync
}

var (
	errStopped = errors.New("the round was told to stop; the next one goes on from here")
	errBusy    = errors.New("another round, upgrade or rollback is running")
)
