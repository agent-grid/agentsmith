package runner

import (
	"context"
	"errors"
	"strings"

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
		return api.DoctorReport{}, errors.New("agent doctor checks are still running; wait for completion or restart the agentsmith-agent service")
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
		return DoctorReportForOperator(report)
	case <-ctx.Done():
		return api.DoctorReport{}, errors.New("agent doctor checks timed out; wait for completion or restart the agentsmith-agent service")
	}
}

func validateDoctorReport(report *api.DoctorReport) error {
	if len(report.Checks) == 0 || len(report.Checks) > maxDoctorChecks {
		return errors.New("invalid agent doctor report")
	}
	report.OK = true
	for _, c := range report.Checks {
		if _, allowed := DoctorFixForOperator(c.Name, c.Status); !allowed {
			return errors.New("invalid agent doctor check name")
		}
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

// DoctorFixForOperator supplies trusted guidance for the agent-owned checks.
// Remote reports cannot supply local-check names or executable fix text.
func DoctorFixForOperator(name, status string) (string, bool) {
	var fix string
	switch name {
	case "install.home", "install.config":
		fix = "check the agent installation or enroll again from a local elevated prompt"
	case "server.health":
		fix = "check the dashboard service and this machine's network connection"
	case "server.auth":
		fix = "check the enrollment and dashboard availability"
	case "runners.discovery":
		fix = "inspect runner services and processes on this machine; retry later"
	case "doctor.limit":
		fix = "use agentsmith runner list for the full runner snapshot"
	default:
		if !strings.HasPrefix(name, "runner:") || len(name) == len("runner:") {
			return "", false
		}
		fix = "inspect runner services and processes on this machine; use agentsmith runner list for details"
	}
	if status == api.CheckOK {
		fix = ""
	}
	return fix, true
}

// DoctorReportForOperator validates the remote namespace and replaces fixes
// before the elevated caller merges diagnostic data with local checks.
func DoctorReportForOperator(report api.DoctorReport) (api.DoctorReport, error) {
	if err := validateDoctorReport(&report); err != nil {
		return api.DoctorReport{}, err
	}
	report.Checks = append([]api.DoctorCheck(nil), report.Checks...)
	for i := range report.Checks {
		c := &report.Checks[i]
		c.Fix, _ = DoctorFixForOperator(c.Name, c.Status)
	}
	reply := adminReply{Doctor: &report}
	cleanAdminReply(&reply)
	return report, nil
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
	return DoctorReportForOperator(*reply.Doctor)
}

// ListProcessesForDoctor shares runner list's bounded, single-flight scan.
func ListProcessesForDoctor(ctx context.Context) ([]Process, error) {
	return boundedList(ctx, ListProcesses, listTimeout)
}
