package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/service"
)

func TestJoinElevationRefusesBeforeFindingHome(t *testing.T) {
	previous := FindHome
	FindHome = func() (string, error) {
		t.Fatal("join tried to locate the agent home")
		return "", nil
	}
	t.Cleanup(func() { FindHome = previous })

	err := joinMain([]string{"https://example.com", "-"}, func() (bool, error) { return true, nil })
	if err == nil || !strings.Contains(err.Error(), "not yet supported elevated") {
		t.Fatalf("elevated join returned %v", err)
	}
	tokenErr := errors.New("token query failed")
	err = joinMain([]string{"https://example.com", "-"}, func() (bool, error) { return false, tokenErr })
	if !errors.Is(err, tokenErr) {
		t.Fatalf("join returned %v after a token query failure", err)
	}
}

func TestElevatedDoctorSkipsAgentState(t *testing.T) {
	home := filepath.Join(t.TempDir(), "missing")
	d := doctor{
		home: home, skipAgentState: true,
		executable: func() (string, error) { return "", os.ErrNotExist },
		service: func(_ context.Context) service.Probe {
			return service.Probe{Manager: "SCM", Installed: true, Running: true}
		},
		agentRunning: func(string) bool {
			t.Fatal("elevated doctor tried to read the agent lock")
			return false
		},
		github: func(_ context.Context) (int, error) { return 200, nil },
	}
	report := d.run(t.Context())
	if !report.OK {
		t.Fatalf("elevated doctor failed: %+v", report.Checks)
	}
	skipped := false
	for _, check := range report.Checks {
		if check.Name == "install.config" && check.Status == api.CheckWarn && strings.Contains(check.Message, "server connection") {
			skipped = true
		}
		if strings.HasPrefix(check.Name, "server.") || strings.HasPrefix(check.Name, "runners.") || check.Name == "install.home" {
			t.Errorf("elevated doctor ran %s", check.Name)
		}
	}
	if !skipped {
		t.Fatal("elevated doctor did not report the skipped checks")
	}
}
