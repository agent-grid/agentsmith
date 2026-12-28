package pause

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/redact"
)

const (
	codeNotRoot = "not_root"
	inputTime   = 10 * time.Second
)

// Main is the command. Without arguments, which is all that sudo lets the
// agent do, it answers the request on stdin. With two it is run by its timer.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var timed pause
	var err error
	switch {
	case len(args) == 2 && args[0] == expireArg:
		timed, err = fromTimer(args[1])
	case len(args) > 0:
		err = errors.New("unknown arguments")
	}
	if err != nil {
		fmt.Fprintln(stderr, Name+": error: it takes one request on stdin and no arguments (SPEC.md §3.10)")
		return cliutil.Usage
	}
	// A signal or a closed pipe must not end it halfway. They are caught, not
	// ignored, because a program started here would inherit that.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE, syscall.SIGHUP, syscall.SIGINT, syscall.SIGQUIT,
		syscall.SIGTERM, syscall.SIGTSTP, syscall.SIGTTIN, syscall.SIGTTOU)
	syscall.Umask(0o077)
	os.Clearenv()
	keepFiles()

	e := &engine{sys: newLinux(), log: slog.New(redact.NewHandler(slog.NewTextHandler(stderr, nil)))}
	var a answer
	switch {
	case os.Geteuid() != 0:
		a = e.finish("", answer{}, refuse(codeNotRoot))
	case len(args) == 0:
		input, _ := within(inputTime, func() ([]byte, error) { return io.ReadAll(io.LimitReader(stdin, maxInput+1)) })
		a = e.serve(input) // the lock is taken only now
	default:
		a = e.expire(timed)
	}
	if err := json.NewEncoder(stdout).Encode(a); err != nil || a.Code != "" {
		return cliutil.Failure
	}
	return cliutil.OK
}

// within reads something that may never come. What still waits after that time
// is left behind, and ends with the program.
func within(limit time.Duration, read func() ([]byte, error)) ([]byte, error) {
	var data []byte
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		data, err = read()
	}()
	select {
	case <-done:
		return data, err
	case <-time.After(limit):
		return nil, errors.New("no answer in time")
	}
}

// keepFiles keeps what the caller left open to this process: no program that
// it starts gets any of it.
func keepFiles() {
	open, _ := os.ReadDir("/proc/self/fd")
	for _, f := range open {
		if n, err := strconv.Atoi(f.Name()); err == nil && n > 2 {
			syscall.CloseOnExec(n)
		}
	}
}
