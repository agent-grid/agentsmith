package server

import (
	"os"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// No test reads or writes the agent state of the machine it runs on (#127).
// Costs count in the server's time zone: UTC here, wherever the tests run.
func TestMain(m *testing.M) {
	time.Local = time.UTC
	os.Exit(testutil.IsolateAgentHome(m, config.SystemTrust().CheckPath))
}
