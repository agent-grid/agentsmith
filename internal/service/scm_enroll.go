package service

import (
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"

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
//
// enrolled reports whether the enrollment itself succeeded: the agent
// answered that it enrolled and saved its credential (also when it could not
// create the runner the token asked for). It is true even when a later step
// fails: turning the service's restart on failure back on, or starting the
// service. Those errors say so ("the machine is enrolled, but …"), and a
// caller must not undo an installation because of them: the dashboard has
// accepted the machine and spent the join code.
func enrollAndStart(service scmEnrollControl, enroll func() error) (enrolled bool, err error) {
	running, err := service.Running()
	if err != nil {
		return false, err
	}
	if running {
		if err := service.Stop(); err != nil {
			return false, fmt.Errorf("stop the agent service for enrollment: %w", err)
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
		// Nothing was sent to the dashboard yet.
		return false, scmJoinNotSent(failed(err))
	}
	enrollResult := enroll()
	recoveryErr := service.SetRecovery(true)
	if enrollResult != nil && !errors.Is(enrollResult, ErrWindowsManagedRunnersDisabled) {
		return false, failed(enrollResult)
	}
	// From here on the machine is enrolled. enrollResult is nil, or the
	// sentinel for "enrolled, without the runner": it stays visible to
	// errors.Is whatever follows.
	if recoveryErr != nil {
		err := fmt.Errorf("its service's restart on failure could not be turned back on: %w", recoveryErr)
		if running {
			if startErr := service.Start(); startErr != nil {
				err = fmt.Errorf("%w; and the agent service was stopped for enrollment and could not be restarted: %v", err, startErr)
			}
		}
		return true, scmEnrolledBut(enrollResult, err)
	}
	if err := service.Start(); err != nil {
		return true, scmEnrolledBut(enrollResult, err)
	}
	return true, enrollResult
}

// scmEnrolledBut is the error for a step that failed after a successful
// enrollment.
func scmEnrolledBut(enrollResult, err error) error {
	if enrollResult != nil {
		return fmt.Errorf("%w; and %w", enrollResult, err)
	}
	return fmt.Errorf("the machine is enrolled, but %w", err)
}

// scmJoinNotSentError marks an enrollment that failed before the join token
// left this machine's elevated command: the dashboard cannot have seen it.
type scmJoinNotSentError struct{ err error }

func (e *scmJoinNotSentError) Error() string { return e.err.Error() }
func (e *scmJoinNotSentError) Unwrap() error { return e.err }

func scmJoinNotSent(err error) error {
	if err == nil {
		return nil
	}
	return &scmJoinNotSentError{err}
}

// scmDashboardUntouched reports whether a failed enrollment is known to have
// left the dashboard as it was: the token was never sent, or the dashboard
// answered and refused it. Every other failure is ambiguous: a request that
// timed out, or a credential that could not be saved, may follow an
// enrollment the dashboard accepted, and then it lists a machine that will
// never report and the join code is spent.
func scmDashboardUntouched(enrollErr error) bool {
	var notSent *scmJoinNotSentError
	return errors.As(enrollErr, &notSent) || cliutil.Code(enrollErr) == cliutil.AuthRefused
}

const windowsJoinUsage = "usage: agentsmith join URL - [--allow-http] | agentsmith join URL --join-token-file FILE [--allow-http]"

// windowsJoinArgs maps the elevated Windows `join` arguments to those of
// `service enroll agent`. The token file's spelling is --join-token-file;
// --token-file is accepted as an alias for now. As with Go's flag package
// (and join on macOS and Linux), a flag may start with - or --, and a value
// may follow = or come as the next argument. The token comes once: on stdin
// (-) or from one token-file option. The token itself never appears in the
// arguments.
func windowsJoinArgs(args []string) ([]string, error) {
	if len(args) < 2 || args[0] == "" || args[0][0] == '-' {
		return nil, cliutil.Usagef("%s", windowsJoinUsage)
	}
	out := []string{"--join", args[0]}
	stdin, file, allowHTTP := false, "", false
	for i := 1; i < len(args); i++ {
		arg := args[i]
		if arg == "-" {
			if stdin {
				return nil, cliutil.Usagef("give the join token once, on stdin (-) or with --join-token-file; %s", windowsJoinUsage)
			}
			stdin = true
			continue
		}
		if len(arg) < 2 || arg[0] != '-' {
			return nil, cliutil.Usagef("unsupported Windows join option; %s", windowsJoinUsage)
		}
		name, value, hasValue := strings.Cut(strings.TrimPrefix(arg[1:], "-"), "=")
		switch name {
		case "join-token-file", "token-file":
			if !hasValue {
				if i+1 == len(args) {
					return nil, cliutil.Usagef("--%s needs a private file", name)
				}
				i++
				value = args[i]
			}
			if value == "" {
				return nil, cliutil.Usagef("--%s needs a private file", name)
			}
			if file != "" {
				return nil, cliutil.Usagef("give the join-token file once; %s", windowsJoinUsage)
			}
			file = value
		case "allow-http":
			on := true
			if hasValue {
				b, err := strconv.ParseBool(value)
				if err != nil {
					return nil, cliutil.Usagef("unsupported Windows join option; %s", windowsJoinUsage)
				}
				on = b
			}
			allowHTTP = on
		case "re-enroll":
			return nil, cliutil.Usagef("%s", windowsEnrolledElsewhere)
		default:
			return nil, cliutil.Usagef("unsupported Windows join option; %s", windowsJoinUsage)
		}
	}
	if stdin == (file != "") {
		return nil, cliutil.Usagef("give the join token once, on stdin (-) or with --join-token-file; %s", windowsJoinUsage)
	}
	if file != "" {
		out = append(out, "--join-token-file", file)
	}
	if allowHTTP {
		out = append(out, "--allow-http")
	}
	return out, nil
}

// windowsJoinNeedsElevation is the refusal for a non-elevated Windows `join
// URL`: it names the command the user typed, not service enroll agent.
func windowsJoinNeedsElevation(elevated bool) error {
	if elevated {
		return nil
	}
	return cliutil.Usagef("run join from an elevated PowerShell: on Windows it runs service enroll agent, which enrols the agent service's account")
}

// scmTokenFileError is the refusal for a join-token file that could not be
// opened or failed the private-file checks. A file that does not exist gets a
// plain message; the private-file rule and its icacls fix are for the rest.
// Neither names the path.
func scmTokenFileError(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return cliutil.Usagef("the join-token file was not found")
	}
	return cliutil.Usagef("%s", "the join-token file must be a private file on a local drive, owned by you, SYSTEM or Administrators; run icacls <file> /inheritance:r /grant:r \"%USERNAME%:F\" \"SYSTEM:F\" \"Administrators:F\" and retry")
}
