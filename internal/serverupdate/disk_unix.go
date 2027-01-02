//go:build !windows

package serverupdate

import (
	"os"

	"golang.org/x/sys/unix"
)

// freeBytes is what an ordinary account may still write on the disk of f.
func freeBytes(f *os.File) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Fstatfs(int(f.Fd()), &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}
