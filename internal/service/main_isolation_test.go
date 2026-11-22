package service

import (
	"os"
	"testing"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// No test reads or writes the agent state of the machine it runs on (#127).
func TestMain(m *testing.M) { os.Exit(testutil.IsolateAgentHome(m, config.SystemTrust().CheckPath)) }
