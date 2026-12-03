package config

import (
	"os"
	"testing"

	"github.com/agent-grid/agentsmith/internal/testutil"
)

// Isolation also holds when the test process runs elevated or as SYSTEM.
func TestMain(m *testing.M) { os.Exit(testutil.IsolateAgentHome(m, nil)) }
