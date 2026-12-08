package runner

import "os"

// The Windows state layer checks the owner SID and DACL on every open
// (state_windows.go); config.Load in the test fails if either changed.
func sameOwner(os.FileInfo, os.FileInfo) bool { return true }
