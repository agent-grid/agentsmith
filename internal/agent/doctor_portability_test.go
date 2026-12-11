package agent

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/platform"
	"github.com/agent-grid/agentsmith/internal/runner"
)

func TestDoctorReportsUnsupportedDiscovery(t *testing.T) {
	for _, servicePath := range []bool{false, true} {
		t.Run(fmt.Sprintf("service=%v", servicePath), func(t *testing.T) {
			d := doctor{readOnlyServer: servicePath, list: func(context.Context) ([]runner.Process, error) {
				return nil, fmt.Errorf("list processes: %w", platform.ErrNotOnWindows)
			}}
			var out checks
			d.checkRunners(t.Context(), &out, config.Config{})
			message := "runner discovery is not supported on Windows yet"
			fix := ""
			if runtime.GOOS == "windows" || servicePath {
				message = "runner discovery is unavailable"
				fix = "inspect runner services and processes on this machine; retry later"
			}
			if len(out) != 1 || out[0].Name != "runners.discovery" || out[0].Status != api.CheckFail || out[0].Message != message || out[0].Fix != fix {
				t.Fatalf("unexpected platform diagnostic: %+v; want %q / %q", out, message, fix)
			}
		})
	}
}

func TestDoctorFlaggedRunnerHasNoObserveCommand(t *testing.T) {
	for _, root := range []string{"", "\x00windows-observed:listeners"} {
		for _, name := range []string{"", "odd"} {
			var out checks
			d := doctor{}
			d.observedRunner(&out, "runner:test", runner.Local{Root: root, RunnerState: api.RunnerState{Name: name, Listener: true, Exposed: []string{api.ExposedUnknown}}})
			if len(out) != 1 || out[0].Status != api.CheckWarn || !strings.Contains(out[0].Message, "flagged observed runner") || strings.Contains(out[0].Fix, "runner observe") || !strings.Contains(out[0].Fix, "inspect runner services") {
				t.Fatalf("bad diagnostic: %+v", out)
			}
		}
	}
}
