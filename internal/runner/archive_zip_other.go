//go:build !windows

package runner

import (
	"errors"
	"os"
)

// The runner ships as a ZIP for Windows only, and only Windows can hold the
// file against writers while it is read. Elsewhere there is no handle to
// extract from.
func openRunnerZIP(string) (*os.File, error) {
	return nil, errors.New("runner ZIP archives are opened on Windows only")
}
