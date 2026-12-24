//go:build windows

package runner

import "os"

// Windows reads the state from the service manager, never from a file.
func fileOwner(os.FileInfo) (int, bool) { return 0, false }
