package service

import (
	"errors"
	"io/fs"
	"slices"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

type fakeEnrollService struct {
	running  bool
	startErr error
	// recoveryOffErr and recoveryOnErr fail turning the service's restart
	// on failure off (before enrollment) and back on (after it).
	recoveryOffErr, recoveryOnErr error
	ops                           []string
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
	if on {
		return f.recoveryOnErr
	}
	return f.recoveryOffErr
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
		// enrolled: the enrollment itself succeeded.
		enrolled bool
	}{
		{name: "running, enrolled", running: true, enrolled: true,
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
		{name: "stopped, enrolled", enrolled: true, wantOps: []string{"recovery off", "recovery on", "start"}},
		{name: "managed runners disabled still starts", enroll: ErrWindowsManagedRunnersDisabled, enrolled: true,
			wantOps: []string{"recovery off", "recovery on", "start"}, wantErr: []string{"managed runners"}},
		{name: "stopped, enrolled, the service does not start", startErr: errors.New("start refused"), enrolled: true,
			wantOps: []string{"recovery off", "recovery on", "start"},
			wantErr: []string{"the machine is enrolled, but", "start refused"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeEnrollService{running: tt.running, startErr: tt.startErr}
			enrolled, err := enrollAndStart(f, func() error {
				if f.running {
					t.Fatal("enrolled while the service was running")
				}
				return tt.enroll
			})
			if !slices.Equal(f.ops, tt.wantOps) {
				t.Fatalf("ops = %q, want %q", f.ops, tt.wantOps)
			}
			if enrolled != tt.enrolled {
				t.Fatalf("enrolled = %v, want %v (err %v)", enrolled, tt.enrolled, err)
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

// The slot-1 finding on #382: a first install was rolled back on any error
// from enroll-and-start, also one from after the dashboard had accepted the
// machine and spent the join code. An enrollment that succeeded is reported
// as such whatever fails next, the "enrolled without the runner" sentinel
// stays visible, and the install is kept: the rollback rule sees enrolled.
func TestFirstInstallKeepsAnEnrolledMachineWhenALaterStepFails(t *testing.T) {
	recovery, start := errors.New("access is denied"), errors.New("the agent service stopped during startup (Windows exit 1066, agent exit 1)")
	for _, tt := range []struct {
		name    string
		running bool
		enroll  error
		setup   func(*fakeEnrollService)
		wantOps []string
		wantErr []string
	}{
		{name: "restart on failure cannot be turned back on", setup: func(f *fakeEnrollService) { f.recoveryOnErr = recovery },
			wantOps: []string{"recovery off", "recovery on"},
			wantErr: []string{"the machine is enrolled, but", "restart on failure could not be turned back on", "access is denied"}},
		{name: "restart on failure cannot be turned back on, the agent was running", running: true,
			setup:   func(f *fakeEnrollService) { f.recoveryOnErr = recovery },
			wantOps: []string{"stop", "recovery off", "recovery on", "start"},
			wantErr: []string{"the machine is enrolled, but", "could not be turned back on"}},
		{name: "the service does not start", setup: func(f *fakeEnrollService) { f.startErr = start },
			wantOps: []string{"recovery off", "recovery on", "start"},
			wantErr: []string{"the machine is enrolled, but", "stopped during startup"}},
		{name: "enrolled without the runner, the service does not start", enroll: ErrWindowsManagedRunnersDisabled,
			setup:   func(f *fakeEnrollService) { f.startErr = start },
			wantOps: []string{"recovery off", "recovery on", "start"},
			wantErr: []string{"managed runners are not enabled", "stopped during startup"}},
		{name: "enrolled without the runner, restart on failure cannot be turned back on", enroll: ErrWindowsManagedRunnersDisabled,
			setup:   func(f *fakeEnrollService) { f.recoveryOnErr = recovery },
			wantOps: []string{"recovery off", "recovery on"},
			wantErr: []string{"managed runners are not enabled", "could not be turned back on"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeEnrollService{running: tt.running}
			tt.setup(f)
			enrolled, err := enrollAndStart(f, func() error { return tt.enroll })
			if !enrolled || err == nil {
				t.Fatalf("enrolled = %v, err = %v; want an enrolled machine and the later failure", enrolled, err)
			}
			if !slices.Equal(f.ops, tt.wantOps) {
				t.Fatalf("ops = %q, want %q", f.ops, tt.wantOps)
			}
			for _, want := range tt.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err = %v, want %q", err, want)
				}
			}
			if (tt.enroll != nil) != errors.Is(err, ErrWindowsManagedRunnersDisabled) {
				t.Errorf("the enrolled-without-the-runner sentinel: errors.Is = %v, enroll returned %v", errors.Is(err, ErrWindowsManagedRunnersDisabled), tt.enroll)
			}
			if strings.Contains(err.Error(), "enrollment failed") {
				t.Errorf("err = %v says the enrollment failed", err)
			}
			// What service install agent does with it on a first install.
			if scmInstallRollsBack(true, enrolled, err) {
				t.Fatal("a first install was rolled back after its enrollment succeeded")
			}
		})
	}

	// The enrollment did not succeed: undone on a first install. A failure
	// from before the token was handed over is known not to have reached
	// the dashboard.
	refused := cliutil.Errorf(cliutil.AuthRefused, "the agent could not enroll")
	for _, tt := range []struct {
		name      string
		enroll    error
		setup     func(*fakeEnrollService)
		untouched bool
	}{
		{"the dashboard refuses", refused, func(*fakeEnrollService) {}, true},
		{"the dashboard cannot be reached", cliutil.Errorf(cliutil.Unreachable, "the agent could not enroll"), func(*fakeEnrollService) {}, false},
		{"restart on failure cannot be turned off first", nil, func(f *fakeEnrollService) { f.recoveryOffErr = recovery }, true},
		{"refused, and restart on failure cannot be turned back on", refused, func(f *fakeEnrollService) { f.recoveryOnErr = recovery }, true},
	} {
		f := &fakeEnrollService{}
		tt.setup(f)
		called := false
		enrolled, err := enrollAndStart(f, func() error { called = true; return tt.enroll })
		if enrolled || err == nil || !scmInstallRollsBack(true, enrolled, err) || scmInstallRollsBack(false, enrolled, err) {
			t.Errorf("%s: enrolled = %v, err = %v; want a failed enrollment that undoes a first install only", tt.name, enrolled, err)
		}
		if got := scmDashboardUntouched(err); got != tt.untouched {
			t.Errorf("%s: dashboard known untouched = %v, want %v (err %v)", tt.name, got, tt.untouched, err)
		}
		if f.recoveryOffErr != nil && called {
			t.Errorf("%s: enrolled although restart on failure could not be turned off", tt.name)
		}
		if slices.Contains(f.ops, "start") {
			t.Errorf("%s: started a service that is not enrolled: %q", tt.name, f.ops)
		}
	}
}

func TestWindowsJoinArgs(t *testing.T) {
	for _, tt := range []struct {
		args []string
		want []string
		err  string
	}{
		{args: []string{"https://dash.example.com", "-"}, want: []string{"--join", "https://dash.example.com"}},
		{args: []string{"https://dash.example.com", "-", "--allow-http"}, want: []string{"--join", "https://dash.example.com", "--allow-http"}},
		{args: []string{"https://dash.example.com", "--join-token-file", `C:\t\token`}, want: []string{"--join", "https://dash.example.com", "--join-token-file", `C:\t\token`}},
		{args: []string{"https://dash.example.com", "--token-file", `C:\t\token`}, want: []string{"--join", "https://dash.example.com", "--join-token-file", `C:\t\token`}},
		{args: []string{"https://dash.example.com", "-", "--join-token-file", "f"}, err: "once"},
		{args: []string{"https://dash.example.com"}, err: "usage"},
		{args: []string{"https://dash.example.com", "--join-token-file"}, err: "needs a private file"},
		{args: []string{"https://dash.example.com", "-", "--re-enroll"}, err: "no --re-enroll"},
		{args: []string{"https://dash.example.com", "asa_TESTTOKEN"}, err: "unsupported"},
		// = and single-dash forms, as join takes them on macOS and Linux.
		{args: []string{"https://dash.example.com", "--join-token-file=" + `C:\t\token`}, want: []string{"--join", "https://dash.example.com", "--join-token-file", `C:\t\token`}},
		{args: []string{"https://dash.example.com", "--token-file=" + `C:\t\token`, "-allow-http"}, want: []string{"--join", "https://dash.example.com", "--join-token-file", `C:\t\token`, "--allow-http"}},
		{args: []string{"https://dash.example.com", "-token-file", "f", "--allow-http=true"}, want: []string{"--join", "https://dash.example.com", "--join-token-file", "f", "--allow-http"}},
		{args: []string{"https://dash.example.com", "-", "--allow-http=false"}, want: []string{"--join", "https://dash.example.com"}},
		{args: []string{"https://dash.example.com", "--join-token-file="}, err: "needs a private file"},
		{args: []string{"https://dash.example.com", "--allow-http=maybe", "-"}, err: "unsupported"},
		// One token source, given once.
		{args: []string{"https://dash.example.com", "--join-token-file", "a", "--token-file", "b"}, err: "once"},
		{args: []string{"https://dash.example.com", "--join-token-file", "a", "--join-token-file=b"}, err: "once"},
		{args: []string{"https://dash.example.com", "-", "-"}, err: "once"},
		{args: []string{"https://dash.example.com", "--token-file=f", "-"}, err: "once"},
	} {
		got, err := windowsJoinArgs(tt.args)
		if tt.err != "" {
			if err == nil || !strings.Contains(err.Error(), tt.err) || cliutil.Code(err) != cliutil.Usage {
				t.Errorf("%q: err %v, want %q", tt.args, err, tt.err)
			}
			if err != nil && strings.Contains(err.Error(), "asa_TESTTOKEN") {
				t.Errorf("%q: the error echoes a token", tt.args)
			}
			continue
		}
		if err != nil || !slices.Equal(got, tt.want) {
			t.Errorf("%q: %q, %v; want %q", tt.args, got, err, tt.want)
		}
	}
}

func TestWindowsJoinRefusals(t *testing.T) {
	if err := windowsJoinNeedsElevation(true); err != nil {
		t.Fatalf("elevated join refused: %v", err)
	}
	if err := windowsJoinNeedsElevation(false); cliutil.Code(err) != cliutil.Usage ||
		!strings.Contains(err.Error(), "run join from an elevated PowerShell") {
		t.Fatalf("non-elevated join: %v", err)
	}
	missing := scmTokenFileError(&fs.PathError{Op: "open", Path: "token", Err: fs.ErrNotExist})
	if cliutil.Code(missing) != cliutil.Usage || missing.Error() != "the join-token file was not found" {
		t.Fatalf("missing token file: %v", missing)
	}
	for _, err := range []error{fs.ErrPermission, errors.New("reparse point"), nil} {
		got := scmTokenFileError(err)
		if cliutil.Code(got) != cliutil.Usage || !strings.Contains(got.Error(), "icacls <file>") || strings.Contains(got.Error(), "%!") {
			t.Fatalf("%v: %v", err, got)
		}
	}
}
