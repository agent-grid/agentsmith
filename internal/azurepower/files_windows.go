//go:build windows

package azurepower

import "os"

// nonBlock is not needed here: no key file is ever opened.
const nonBlock = 0

// openKey refuses every key file: this package can't tell who may read a
// file on Windows, where the dashboard does not run (README).
func openKey(string) (*os.File, string) {
	return nil, "is not supported on Windows"
}
