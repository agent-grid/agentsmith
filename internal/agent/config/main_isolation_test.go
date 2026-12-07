//go:build !windows

package config

import (
	"os"
	"testing"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

// No test reads or writes the agent state of the machine it runs on (#127).
func TestMain(m *testing.M) { os.Exit(testutil.IsolateAgentHome(m, SystemTrust().CheckPath)) }
