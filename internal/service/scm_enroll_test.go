package service

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

type fakeEnrollService struct {
	running  bool
	startErr error
	ops      []string
}

func (f *fakeEnrollService) Running() (bool, error) { return f.running, nil }
func (f *fakeEnrollService) Stop() error {
	f.ops = append(f.ops, "stop")
	f.running = false
	return nil
}
func (f *fakeEnrollService) Start() error {
	f.ops = append(f.ops, "start")
	if f.startErr != nil {
		return f.startErr
	}
	f.running = true
	return nil
}
func (f *fakeEnrollService) SetRecovery(on bool) error {
	f.ops = append(f.ops, map[bool]string{true: "recovery on", false: "recovery off"}[on])
	return nil
}

// A re-run with a token on a running agent: it is stopped, enrolled and
// started; when enrollment fails it is started again unchanged.
func TestEnrollRestartsARunningAgentWhenEnrollmentFails(t *testing.T) {
	refused := cliutil.Errorf(cliutil.Unreachable, "the agent could not enroll")
	for _, tt := range []struct {
		name     string
		running  bool
		enroll   error
		startErr error
		wantOps  []string
		wantErr  []string
		wantCode int
	}{
		{name: "running, enrolled", running: true,
			wantOps: []string{"stop", "recovery off", "recovery on", "start"}},
		{name: "running, enrollment fails", running: true, enroll: refused,
			wantOps:  []string{"stop", "recovery off", "recovery on", "start"},
			wantErr:  []string{"could not enroll", "the agent service was restarted unchanged"},
			wantCode: cliutil.Unreachable},
		{name: "running, enrolled elsewhere", running: true, enroll: errors.New(windowsEnrolledElsewhere),
			wantOps: []string{"stop", "recovery off", "recovery on", "start"},
			wantErr: []string{"another dashboard", "no --re-enroll", "restarted unchanged"}},
		{name: "running, fails, restart fails too", running: true, enroll: refused, startErr: errors.New("start refused"),
			wantOps:  []string{"stop", "recovery off", "recovery on", "start"},
			wantErr:  []string{"could not enroll", "could not be restarted", "start refused"},
			wantCode: cliutil.Unreachable},
		{name: "stopped, enrollment fails", enroll: refused,
			wantOps: []string{"recovery off", "recovery on"}, wantErr: []string{"could not enroll"}, wantCode: cliutil.Unreachable},
		{name: "stopped, enrolled", wantOps: []string{"recovery off", "recovery on", "start"}},
		{name: "managed runners disabled still starts", enroll: ErrWindowsManagedRunnersDisabled,
			wantOps: []string{"recovery off", "recovery on", "start"}, wantErr: []string{"managed runners"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeEnrollService{running: tt.running, startErr: tt.startErr}
			err := enrollAndStart(f, func() error {
				if f.running {
					t.Fatal("enrolled while the service was running")
				}
				return tt.enroll
			})
			if !slices.Equal(f.ops, tt.wantOps) {
				t.Fatalf("ops = %q, want %q", f.ops, tt.wantOps)
			}
			if len(tt.wantErr) == 0 && err != nil {
				t.Fatalf("err = %v", err)
			}
			for _, want := range tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("err = %v, want %q", err, want)
				}
			}
			if tt.wantCode != 0 && cliutil.Code(err) != tt.wantCode {
				t.Fatalf("exit code %d, want %d", cliutil.Code(err), tt.wantCode)
			}
			if tt.running && f.startErr == nil && !f.running {
				t.Fatal("a healthy agent was left stopped")
			}
		})
	}
}
