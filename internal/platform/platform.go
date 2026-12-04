// Package platform holds the file and process calls that differ between
// Unix and Windows. On darwin and linux each function is exactly the call it
// replaced. On Windows, what Agent Smith does not support yet fails closed
// with ErrNotOnWindows: it never falls back to a weaker check (a plain open
// for a no-follow open, a missing owner for an owner check).
package platform

import "errors"

// ErrNotOnWindows is returned, wrapped, by every function Windows does not
// support yet. errors.Is(err, errors.ErrUnsupported) holds too.
var ErrNotOnWindows error = notOnWindows{}

type notOnWindows struct{}

func (notOnWindows) Error() string        { return "not supported on Windows yet" }
func (notOnWindows) Is(target error) bool { return target == errors.ErrUnsupported }
