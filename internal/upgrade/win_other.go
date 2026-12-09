//go:build !windows

package upgrade

import (
	"errors"
	"io"
)

// DefaultWinEnv exists only on Windows; elsewhere Main never calls it.
func DefaultWinEnv(io.Writer, io.Writer) (*WinEnv, error) {
	return nil, errors.New("not Windows")
}
