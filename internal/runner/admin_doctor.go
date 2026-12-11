package runner

import (
	"context"
	"errors"

	"github.com/agent-grid/agentsmith/internal/api"
)

// AdminDoctor runs only as the service account, after protocol authentication.
// It returns diagnostic lines, never configuration or credentials.
type AdminDoctor func(context.Context, string) api.DoctorReport

const maxDoctorChecks = 32

// Keep one worker even if an OS query ignores cancellation. Timed-out work
// cannot accumulate goroutines or keep the pipe busy on subsequent requests.
var adminDoctorWork = make(chan struct{}, 1)

func runAdminDoctor(ctx context.Context, home string, check AdminDoctor) (api.DoctorReport, error) {
	select {
	case adminDoctorWork <- struct{}{}:
	default:
		return api.DoctorReport{}, errors.New("agent doctor checks are still running; retry later")
	}
	done := make(chan api.DoctorReport, 1)
	go func() {
		report := check(ctx, home)
		<-adminDoctorWork
		done <- report
	}()
	select {
	case report := <-done:
		if len(report.Checks) > maxDoctorChecks {
			report.Checks = report.Checks[:maxDoctorChecks]
			report.Checks[maxDoctorChecks-1] = api.DoctorCheck{Name: "doctor.limit", Status: api.CheckFail, Message: "too many agent checks; use runner list for the full runner snapshot"}
		}
		if err := validateDoctorReport(&report); err != nil {
			return api.DoctorReport{}, err
		}
		r := adminReply{Doctor: &report}
		cleanAdminReply(&r)
		return report, nil
	case <-ctx.Done():
		return api.DoctorReport{}, errors.New("agent doctor checks timed out; retry later")
	}
}

func validateDoctorReport(report *api.DoctorReport) error {
	if len(report.Checks) == 0 || len(report.Checks) > maxDoctorChecks {
		return errors.New("invalid agent doctor report")
	}
	report.OK = true
	for _, c := range report.Checks {
		switch c.Status {
		case api.CheckOK, api.CheckWarn:
		case api.CheckFail:
			report.OK = false
		default:
			return errors.New("invalid agent doctor report")
		}
	}
	return nil
}

// DoctorViaAdminPipe returns only the authenticated service's diagnostics.
// There is deliberately no elevated agent-home fallback.
func DoctorViaAdminPipe() (api.DoctorReport, error) {
	reply, err := callAdminService(adminRequest{Op: adminDoctor})
	if err != nil {
		return api.DoctorReport{}, err
	}
	if reply.Doctor == nil {
		return api.DoctorReport{}, errors.New("invalid agent doctor report")
	}
	if err := validateDoctorReport(reply.Doctor); err != nil {
		return api.DoctorReport{}, err
	}
	return *reply.Doctor, nil
}

// ListProcessesForDoctor shares runner list's bounded, single-flight scan.
func ListProcessesForDoctor(ctx context.Context) ([]Process, error) {
	return boundedList(ctx, ListProcesses, listTimeout)
}
