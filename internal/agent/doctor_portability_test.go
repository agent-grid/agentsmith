package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/platform"
	"github.com/agent-grid/agentsmith/internal/runner"
)

func TestDoctorReportsUnsupportedDiscovery(t *testing.T) {
	d := doctor{list: func(context.Context) ([]runner.Process, error) {
		return nil, fmt.Errorf("list processes: %w", platform.ErrNotOnWindows)
	}}
	var out checks
	d.checkRunners(t.Context(), &out, config.Config{})
	if len(out) != 1 || out[0].Name != "runners.discovery" || out[0].Status != api.CheckFail ||
		!strings.Contains(out[0].Message, "not supported on Windows") || out[0].Fix != "" {
		t.Fatalf("unexpected discovery diagnostic: %+v", out)
	}
}
