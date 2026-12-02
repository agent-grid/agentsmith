//go:build windows

package cliutil

import (
	"os"

	"golang.org/x/sys/windows"
)

// IsTerminal reports whether f is an interactive console: GetConsoleMode
// succeeds on it, the Windows equivalent of isatty. NUL and pipes are not
// consoles.
func IsTerminal(f *os.File) bool {
	var mode uint32
	return windows.GetConsoleMode(windows.Handle(f.Fd()), &mode) == nil
}
