package agent

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/runner"
)

type fakeServiceStates string

func (f fakeServiceStates) Fill(_ context.Context, _ time.Time, local []runner.Local) {
	for i := range local {
		local[i].ServiceState = string(f)
	}
}

// Every tick asks for the service states, and sends only the two known ones.
func TestTickSendsServiceState(t *testing.T) {
	d := newDrainServer(t)
	a := drainLoop(t, d)
	a.cfg.Observe = []config.Observed{{Root: filepath.Join(t.TempDir(), "runner"), Name: "build-1-a", Repo: "acme/web"}}
	for i, tc := range []struct{ state, want string }{
		{api.ServiceDisabled, api.ServiceDisabled}, {api.ServiceEnabled, api.ServiceEnabled}, {"\x1b[31mother", ""},
	} {
		a.services = fakeServiceStates(tc.state)
		a.tick(t.Context(), time.Now().Add(time.Duration(i)*10*time.Second))
		if got := d.last().Runners; len(got) != 1 || got[0].ServiceState != tc.want {
			t.Fatalf("%q: sent %+v, want service_state %q", tc.state, got, tc.want)
		}
	}
}

func TestDoctorStoppedOnPurpose(t *testing.T) {
	d := fakeDoctor(t, t.TempDir())
	d.services = fakeServiceStates(api.ServiceDisabled)
	var out checks
	d.checkRunners(t.Context(), &out, config.Config{Observe: []config.Observed{{Root: filepath.Join(t.TempDir(), "runner"), Name: "build-1-a"}}})
	for _, c := range out {
		if c.Name == "runner:build-1-a" && c.Status == api.CheckOK && c.Message == "observed (read-only), stopped on purpose (service disabled)" {
			return
		}
	}
	t.Fatalf("%+v", out)
}
