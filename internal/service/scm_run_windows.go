package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const scmJoinRunnerDisabled uint32 = 100

// scmJoinEnrolledElsewhere: the agent is enrolled with another dashboard.
const scmJoinEnrolledElsewhere uint32 = 101

const bootstrapPipePrefix = `\\.\pipe\agentsmith-join-`

type agentHandler struct {
	run   func(context.Context, func()) error
	join  func(context.Context, string, bool, io.Reader) error
	admin func(context.Context) error
}

// RunAgentService runs the agent under SCM. admin serves elevated
// `runner observe`, `runner unobserve` and `runner list` requests (SPEC.md §3.6) while it runs.
func RunAgentService(run func(context.Context, func()) error, join func(context.Context, string, bool, io.Reader) error, admin func(context.Context) error) error {
	isService, err := svc.IsWindowsService()
	if err != nil {
		return err
	}
	if isService {
		return svc.Run(scmAgent, agentHandler{run: run, join: join, admin: admin})
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	return run(ctx, func() {})
}

func (h agentHandler) Execute(args []string, requests <-chan svc.ChangeRequest, updates chan<- svc.Status) (bool, uint32) {
	status := svc.Status{State: svc.StartPending, CheckPoint: 1, WaitHint: 30000}
	updates <- status
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	started := make(chan struct{}, 1)
	ready := func() { started <- struct{}{} }
	go func() {
		if err := verifyServiceToken(); err != nil {
			done <- err
			return
		}
		switch {
		case len(args) == 1:
			done <- runSCMAgent(ctx, ready, h.run, h.admin)
		case len(args) == 4 && strings.HasPrefix(args[1], bootstrapPipePrefix):
			ready() // accept stop while enrollment is running
			done <- h.bootstrap(ctx, args[1], args[2], args[3] == "allow-http")
		default:
			done <- cliutil.Usagef("invalid arguments passed by SCM")
		}
	}()
	checkpoint := time.NewTicker(3 * time.Second)
	defer checkpoint.Stop()
	for {
		select {
		case <-started:
			if status.State == svc.StartPending {
				status = svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
				updates <- status
			}
		case request := <-requests:
			switch request.Cmd {
			case svc.Interrogate:
				updates <- status
			case svc.Stop, svc.Shutdown:
				status = svc.Status{State: svc.StopPending, CheckPoint: 1, WaitHint: 30000}
				updates <- status
				cancel()
			}
		case <-checkpoint.C:
			if status.State == svc.StartPending || status.State == svc.StopPending {
				status.CheckPoint++
				updates <- status
			}
		case err := <-done:
			// Stop and shutdown cancel the loop only. SCM does not receive
			// handles to, or send controls to, any runner children.
			if ctx.Err() != nil && len(args) == 1 {
				return false, 0
			}
			if errors.Is(err, ErrWindowsManagedRunnersDisabled) {
				return true, scmJoinRunnerDisabled
			}
			if errors.Is(err, ErrEnrolledElsewhere) {
				return true, scmJoinEnrolledElsewhere
			}
			if code := cliutil.Code(err); code != 0 {
				return true, uint32(code)
			}
			return false, 0
		}
	}
}

func verifyServiceToken() error {
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return err
	}
	if user.User.Sid == nil || !strings.HasPrefix(user.User.Sid.String(), "S-1-5-21-") || token.IsElevated() {
		return errors.New("the Windows agent service requires a dedicated non-elevated user")
	}
	groups, err := token.GetTokenGroups()
	if err != nil {
		return err
	}
	for _, group := range groups.AllGroups() {
		if group.Sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) || group.Sid.IsWellKnown(windows.WinBuiltinRemoteDesktopUsersSid) {
			return errors.New("the Windows agent service account has a forbidden group membership")
		}
	}
	return nil
}

func (h agentHandler) bootstrap(ctx context.Context, pipeName, origin string, allowHTTP bool) error {
	name, err := windows.UTF16PtrFromString(pipeName)
	if err != nil {
		return err
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING,
		windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
	if err != nil {
		return errors.New("could not open the installer enrollment pipe")
	}
	input := os.NewFile(uintptr(handle), "installer enrollment pipe")
	token, err := config.ReadToken(input)
	input.Close()
	if err != nil {
		return cliutil.Wrap(cliutil.Usage, err)
	}
	return h.join(ctx, origin, allowHTTP, strings.NewReader(token+"\n"))
}

// enrollSCMAgent hands the join token to the agent service and reports how
// its enrollment ended. An error from before the token reached the agent is
// marked scmJoinNotSent: the dashboard cannot have seen that attempt.
func enrollSCMAgent(service *mgr.Service, sid *windows.SID, origin string, allowHTTP bool, token string) error {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return scmJoinNotSent(err)
	}
	pipeName := bootstrapPipePrefix + hex.EncodeToString(nonce[:])
	name, _ := windows.UTF16PtrFromString(pipeName)
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;GR;;;" + sid.String() + ")")
	if err != nil {
		return scmJoinNotSent(err)
	}
	sa := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	pipe, err := windows.CreateNamedPipe(name, windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_TYPE_BYTE|windows.PIPE_NOWAIT|windows.PIPE_REJECT_REMOTE_CLIENTS, 1, 4096, 0, 0, &sa)
	if err != nil {
		return scmJoinNotSent(err)
	}
	defer windows.CloseHandle(pipe)
	transport := "https"
	if allowHTTP {
		transport = "allow-http"
	}
	if err := service.Start(pipeName, origin, transport); err != nil {
		return scmJoinNotSent(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := sendEnrollmentToken(ctx, service, pipe, token); err != nil {
		return scmJoinNotSent(err)
	}
	status, err := waitSCMAgent(ctx, service, func(s svc.Status) bool { return s.State == svc.Stopped })
	if err != nil {
		return err
	}
	if status.Win32ExitCode == uint32(windows.ERROR_SERVICE_SPECIFIC_ERROR) {
		if status.ServiceSpecificExitCode == scmJoinRunnerDisabled {
			return ErrWindowsManagedRunnersDisabled
		}
		if status.ServiceSpecificExitCode == scmJoinEnrolledElsewhere {
			return errors.New(windowsEnrolledElsewhere)
		}
		switch code := int(status.ServiceSpecificExitCode); code {
		case cliutil.Usage:
			return cliutil.Usagef("the agent refused the enrollment input")
		case cliutil.NotConfigured, cliutil.Unreachable, cliutil.AuthRefused:
			return cliutil.Errorf(code, "the agent could not enroll; check the dashboard connection and join token")
		}
	}
	if status.Win32ExitCode != 0 {
		return errors.New("enrollment failed; retry with service enroll agent after checking the dashboard")
	}
	return nil
}

func sendEnrollmentToken(ctx context.Context, service *mgr.Service, pipe windows.Handle, token string) error {
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		status, err := service.Query()
		if err != nil {
			return err
		}
		if status.State == svc.Stopped {
			return errors.New("the agent stopped before it could receive the join token")
		}
		switch err := windows.ConnectNamedPipe(pipe, nil); {
		case errors.Is(err, windows.ERROR_PIPE_CONNECTED):
			var pid uint32
			if err := windows.GetNamedPipeClientProcessId(pipe, &pid); err != nil || pid == 0 || pid != status.ProcessId {
				return errors.New("the enrollment pipe client was not the SCM agent")
			}
			secret := []byte(token + "\n")
			defer clear(secret)
			var sent uint32
			if err := windows.WriteFile(pipe, secret, &sent, nil); err != nil || int(sent) != len(secret) {
				return errors.New("could not transfer the join token")
			}
			return nil
		case err == nil || errors.Is(err, windows.ERROR_PIPE_LISTENING):
			// In nonblocking mode a successful call can mean the pipe
			// just became available. Only PIPE_CONNECTED means it has a client.
		default:
			return fmt.Errorf("connect the enrollment pipe: %w", err)
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			return errors.New("timed out waiting for the service to receive the join token")
		}
	}
}
