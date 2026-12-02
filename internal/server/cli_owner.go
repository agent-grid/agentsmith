package server

import (
	"os"

	"github.com/agent-grid/agentsmith/internal/platform"
)

// ownerUID returns the owning uid of fi when the platform reports one.
func ownerUID(fi os.FileInfo) (int, bool) {
	uid, ok := platform.FileUID(fi)
	if !ok {
		return 0, false
	}
	return int(uid), true
}
