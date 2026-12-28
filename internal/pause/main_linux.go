package pause

import (
	"encoding/json"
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
// agent do, it answers the request on stdin. `expire ID` is for its timer.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) != 0 && (len(args) != 2 || args[0] != "expire" || !idRE.MatchString(args[1])) {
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
		a = e.serve(readInput(stdin))
	default:
		a = e.expire(args[1])
	}
	if err := json.NewEncoder(stdout).Encode(a); err != nil || a.Code != "" {
		return cliutil.Failure
	}
	return cliutil.OK
}

// readInput waits for a request only so long, and before the lock is taken.
func readInput(stdin io.Reader) []byte {
	read := make(chan []byte, 1)
	go func() {
		data, _ := io.ReadAll(io.LimitReader(stdin, maxInput+1))
		read <- data
	}()
	select {
	case data := <-read:
		return data
	case <-time.After(inputTime):
		return nil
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
