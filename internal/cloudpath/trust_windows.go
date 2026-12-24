package cloudpath

import (
	"path/filepath"

	account "github.com/agent-grid/agentsmith/internal/agent/config"
)

func Parents(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && account.CheckUserDirectory(filepath.Dir(path)) == nil
}
