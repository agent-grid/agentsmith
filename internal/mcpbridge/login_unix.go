//go:build !windows

package mcpbridge

import (
	"errors"
	"fmt"
	"os"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

func ensureTokenDir(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("cannot create the config directory: %v", errors.Unwrap(err))
	}
	fi, err := os.Lstat(dir)
	if err != nil || !fi.IsDir() {
		return cliutil.Usagef("%s must be a directory, not a symlink", dir)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return cliutil.Usagef("%s is accessible to group or others (mode %04o); run `chmod 700 %s` and retry", dir, fi.Mode().Perm(), cliutil.ShellQuote(dir))
	}
	return nil
}
