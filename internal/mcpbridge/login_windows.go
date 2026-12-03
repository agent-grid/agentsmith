package mcpbridge

import "github.com/agent-grid/agentsmith/internal/cliutil"

func ensureTokenDir(path string) error { return cliutil.EnsureSecretDirectory(path) }
