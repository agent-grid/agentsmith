//go:build windows

package config

import (
	"fmt"

	"github.com/agent-grid/agentsmith/internal/platform"
)

// Windows has owner SIDs and DACLs, not uids and mode bits: the trust check
// is not ported yet, so it refuses every path.
var errOwnerUnavailable = fmt.Errorf("the agent state trust check is %w", platform.ErrNotOnWindows)

const symlinkACLs = false

func aclWrite(string, uint32) (string, error) {
	return "", fmt.Errorf("reading ACLs is %w", platform.ErrNotOnWindows)
}
