package service

import (
	"errors"
	"fmt"

	"github.com/agent-grid/agentsmith/internal/cliutil"
)

// ErrEnrolledElsewhere means the agent is already enrolled with another
// dashboard; join changed nothing.
var ErrEnrolledElsewhere = errors.New("this machine is enrolled with another dashboard")

// windowsEnrolledElsewhere is the one message Windows gives for it: there is
// no --re-enroll on Windows yet.
const windowsEnrolledElsewhere = "this machine is already enrolled with another dashboard; nothing changed. " +
	"Windows has no --re-enroll yet: to move it, run service uninstall agent from a copy of agentsmith.exe, " +
	"then install again with the new dashboard's installer"

// scmEnrollControl is the part of the agent service that enrollment drives.
type scmEnrollControl interface {
	// Running reports whether the service is anything but stopped.
	Running() (bool, error)
	// Stop stops the service and waits until SCM reports it stopped.
	Stop() error
	// Start starts the service and waits until it runs; an error when it
	// stops during startup.
	Start() error
	// SetRecovery turns SCM's restart on non-crash failures on or off.
	SetRecovery(on bool) error
}

// enrollAndStart stops a running agent service, enrolls it, and starts it.
// When enrollment fails after this command stopped a running agent, the
// agent is started again unchanged before the error is returned, so a
// failed re-enroll never leaves a healthy agent stopped. A service that was
// not running stays stopped on failure: an agent that is not enrolled would
// only fail to start.
func enrollAndStart(service scmEnrollControl, enroll func() error) error {
	running, err := service.Running()
	if err != nil {
		return err
	}
	if running {
		if err := service.Stop(); err != nil {
			return fmt.Errorf("stop the agent service for enrollment: %w", err)
		}
	}
	failed := func(cause error) error {
		if !running {
			return cause
		}
		if err := service.Start(); err != nil {
			return errors.Join(cause, fmt.Errorf("the agent service was stopped for enrollment and could not be restarted: %w", err))
		}
		return fmt.Errorf("%w; enrollment failed; the agent service was restarted unchanged", cause)
	}
	// A user-initiated enrollment attempt must not queue a recovery restart.
	if err := service.SetRecovery(false); err != nil {
		return failed(err)
	}
	enrollResult := enroll()
	recoveryErr := service.SetRecovery(true)
	if enrollResult != nil && !errors.Is(enrollResult, ErrWindowsManagedRunnersDisabled) {
		return failed(enrollResult)
	}
	if recoveryErr != nil {
		return failed(recoveryErr)
	}
	if err := service.Start(); err != nil {
		return err
	}
	return enrollResult
}

const windowsJoinUsage = "usage: agentsmith join URL - [--allow-http] | agentsmith join URL --join-token-file FILE [--allow-http]"

// windowsJoinArgs maps the elevated Windows `join` arguments to those of
// `service enroll agent`. The token file's spelling is --join-token-file;
// --token-file is accepted as an alias for now. The token itself never
// appears in the arguments.
func windowsJoinArgs(args []string) ([]string, error) {
	if len(args) < 2 || args[0] == "" || args[0][0] == '-' {
		return nil, cliutil.Usagef("%s", windowsJoinUsage)
	}
	out := []string{"--join", args[0]}
	stdin, file := false, false
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "-":
			stdin = true
		case "--join-token-file", "--token-file":
			if i+1 == len(args) {
				return nil, cliutil.Usagef("%s needs a private file", args[i])
			}
			i++
			file = true
			out = append(out, "--join-token-file", args[i])
		case "--allow-http":
			out = append(out, args[i])
		case "--re-enroll":
			return nil, cliutil.Usagef("%s", windowsEnrolledElsewhere)
		default:
			return nil, cliutil.Usagef("unsupported Windows join option; %s", windowsJoinUsage)
		}
	}
	if stdin == file {
		return nil, cliutil.Usagef("give the join token once, on stdin (-) or with --join-token-file; %s", windowsJoinUsage)
	}
	return out, nil
}
