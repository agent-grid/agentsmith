//go:build !linux

package pause

import (
	"fmt"
	"io"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

// Main says that this is for Linux: the pause needs systemd and cgroups.
func Main(_ []string, _ io.Reader, _, stderr io.Writer) int {
	fmt.Fprintln(stderr, Name+": error: the local pause works on Linux only")
	return cliutil.Failure
}

// Setup says the same.
func Setup([]string, io.Writer, io.Writer) error {
	return cliutil.Usagef("the local pause works on Linux only")
}
