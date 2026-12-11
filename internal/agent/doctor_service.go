package agent

import (
	"context"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/runner"
)

// DoctorService runs the agent-account portion of an elevated Windows doctor.
// The service supplies its own home after authenticating the request. No path,
// credential, URL or executable is accepted from the caller.
func DoctorService(ctx context.Context, home string) api.DoctorReport {
	d := doctor{
		home: home, client: newClient(), readOnlyServer: true,
		list: runner.ListProcessesForDoctor, alive: runner.ManagedAlive,
	}
	return d.agentChecks(ctx)
}

func (d doctor) agentChecks(ctx context.Context) api.DoctorReport {
	var out checks
	cfg, enrolled := d.checkInstall(&out)
	if enrolled {
		d.checkServer(ctx, &out, cfg)
	}
	d.checkRunners(ctx, &out, cfg)
	report := api.DoctorReport{OK: true, Checks: out}
	for _, c := range out {
		if c.Status == api.CheckFail {
			report.OK = false
		}
	}
	return report
}
