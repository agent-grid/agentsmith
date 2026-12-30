package server

import (
	"os"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// testZone is UTC, but not time.UTC, to tell a server that uses the computer's
// zone from one that uses UTC.
var testZone = time.FixedZone("UTC", 0)

func TestServerUsesTheComputersZone(t *testing.T) {
	if e := newTestEnv(t); e.srv.Zone != testZone {
		t.Errorf("zone %v", e.srv.Zone)
	}
}

// No test reads or writes the agent state of the machine it runs on (#127).
// Costs count in the server's time zone: UTC here, wherever the tests run.
func TestMain(m *testing.M) {
	time.Local = testZone
	os.Exit(testutil.IsolateAgentHome(m, config.SystemTrust().CheckPath))
}
