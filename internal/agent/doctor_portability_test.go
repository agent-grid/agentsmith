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
	d := doctor{list: func(context.Context) ([]runner.Process, error) {
		return nil, fmt.Errorf("list processes: %w", platform.ErrNotOnWindows)
	}}
	var out checks
	d.checkRunners(t.Context(), &out, config.Config{})
	if runtime.GOOS == "windows" {
		if len(out) != 1 || out[0].Name != "runners.discovery" || out[0].Status != api.CheckFail || out[0].Message != "runner discovery is unavailable" || out[0].Fix == "" {
			t.Fatalf("unexpected Windows diagnostic: %+v", out)
		}
		return
	}
	if len(out) != 1 || out[0].Name != "runners.discovery" || out[0].Status != api.CheckFail ||
		!strings.Contains(out[0].Message, "not supported on Windows") || out[0].Fix != "" {
		t.Fatalf("unexpected discovery diagnostic: %+v", out)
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
