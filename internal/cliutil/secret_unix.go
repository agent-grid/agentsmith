//go:build !windows

package cliutil

import (
	"os"
	"syscall"

	"github.com/agent-grid/agentsmith/internal/platform"
)

func openSecretFile(path string) (*os.File, error) {
	f, err := platform.OpenNoFollow(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, Usagef("cannot open the secret file: %v; give the path of a regular file you can read", secretFileError(err))
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, Usagef("the secret file must be a regular file, not a symlink, device or pipe")
	}
	if fi.Mode().Perm()&0o077 != 0 {
		f.Close()
		return nil, Usagef("the secret file is accessible to group or others (mode %04o); run `chmod 600 <file>` and retry", fi.Mode().Perm())
	}
	return f, nil
}

func createSecretFile(path string) (*os.File, error) {
	f, err := platform.OpenNoFollow(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	// The umask can only remove bits; make the mode exact on our own fd.
	if err := f.Chmod(0o600); err != nil {
		removeIncompleteSecret(f)
		return nil, err
	}
	return f, nil
}

func removeIncompleteSecret(f *os.File) {
	f.Close()
	os.Remove(f.Name())
}
