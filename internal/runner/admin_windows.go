package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"runtime"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/service"
	"golang.org/x/sys/windows"
)

const (
	adminPipeName    = `\\.\pipe\agentsmith-admin`
	adminServiceName = "agentsmith-agent" // service.scmAgent
	adminConnTimeout = 30 * time.Second
)

var errAdminTimeout = errors.New("admin pipe timed out")

var procImpersonateNamedPipeClient = windows.NewLazySystemDLL("advapi32.dll").NewProc("ImpersonateNamedPipeClient")
var procPeekNamedPipe = windows.NewLazySystemDLL("kernel32.dll").NewProc("PeekNamedPipe")

func adminRoute() (bool, error) { return config.ElevatedWindows() }

// callAdminService sends one request to the agent service after checking
// that the pipe's server process is that service.
func callAdminService(req adminRequest) (adminReply, error) {
	name, err := windows.UTF16PtrFromString(adminPipeName)
	if err != nil {
		return adminReply{}, err
	}
	deadline := time.Now().Add(adminConnTimeout)
	var pipe windows.Handle
	for {
		// Identification level: the service can check our groups but
		// cannot act as us.
		pipe, err = windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
			windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION, 0)
		if err == nil {
			break
		}
		if errors.Is(err, windows.ERROR_PIPE_BUSY) && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		return adminReply{}, adminOpenError(err)
	}
	defer windows.CloseHandle(pipe)
	var serverPID uint32
	if err := windows.GetNamedPipeServerProcessId(pipe, &serverPID); err != nil {
		return adminReply{}, errAdminServerIdent
	}
	// This pins the current process at that PID, not the pipe's creator.
	// The object owner and label below authenticate the pipe independently.
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, serverPID)
	if err != nil {
		return adminReply{}, errAdminServerIdent
	}
	defer windows.CloseHandle(process)
	serverUser := processUser(process)
	servicePID, running, err := adminServiceProcess()
	if err != nil {
		return adminReply{}, errAdminServerIdent
	}
	agentUser, err := service.InstalledAgentSID()
	if err != nil {
		return adminReply{}, errAdminServerIdent
	}
	if err := checkAdminServer(serverPID, servicePID, running, serverUser, agentUser); err != nil {
		return adminReply{}, errAdminServerIdent
	}
	mode := uint32(windows.PIPE_READMODE_MESSAGE | windows.PIPE_NOWAIT)
	if err := windows.SetNamedPipeHandleState(pipe, &mode, nil, nil); err != nil {
		return adminReply{}, errAdminServerIdent
	}
	verify := func() error {
		return authenticateAdminServer(func() (adminServerSnapshot, error) {
			security, err := readAdminPipeSecurity(pipe)
			if err != nil {
				return adminServerSnapshot{}, err
			}
			state, err := windows.WaitForSingleObject(process, 0)
			if err != nil {
				return adminServerSnapshot{}, err
			}
			pid, running, err := adminServiceProcess()
			if err != nil {
				return adminServerSnapshot{}, err
			}
			return adminServerSnapshot{alive: state == uint32(windows.WAIT_TIMEOUT), running: running, serverPID: serverPID, servicePID: pid, serverUser: processUser(process), agentUser: agentUser, pipe: security}, nil
		})
	}

	return exchangeAdmin(&pipeConn{handle: pipe, deadline: deadline}, req, verify)
}

func processUser(process windows.Handle) string {
	var token windows.Token
	if windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token) != nil {
		return ""
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil || user.User.Sid == nil {
		return ""
	}
	return user.User.Sid.String()
}

func adminServiceProcess() (uint32, bool, error) {
	scm, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return 0, false, err
	}
	defer windows.CloseServiceHandle(scm)
	handle, err := windows.OpenService(scm, windows.StringToUTF16Ptr(adminServiceName), windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return 0, false, err
	}
	defer windows.CloseServiceHandle(handle)
	var status windows.SERVICE_STATUS_PROCESS
	var needed uint32
	err = windows.QueryServiceStatusEx(handle, windows.SC_STATUS_PROCESS_INFO, (*byte)(unsafe.Pointer(&status)), uint32(unsafe.Sizeof(status)), &needed)
	// Success fills this fixed-size structure. pcbBytesNeeded is defined only
	// on ERROR_INSUFFICIENT_BUFFER; it is not a byte count on success.
	if err != nil {
		return 0, false, errors.New("could not read complete service status")
	}
	return status.ProcessId, status.CurrentState == windows.SERVICE_RUNNING && status.ServiceType == windows.SERVICE_WIN32_OWN_PROCESS, nil
}

// ServeAdminPipe answers admin requests until ctx ends. It runs only inside
// the SCM agent service, as the agent account. One instance, reused for
// each connection, so the name is never released while the agent runs.
func ServeAdminPipe(ctx context.Context, doctor AdminDoctor) error {
	home, err := config.Home()
	if err != nil {
		return err
	}
	// SYSTEM and Administrators only; NETWORK denied (with
	// PIPE_REJECT_REMOTE_CLIENTS). A filtered admin token holds
	// Administrators deny-only, so only an elevated prompt opens it.
	sd, err := windows.SecurityDescriptorFromString("D:P(D;;GA;;;NU)(A;;GA;;;SY)(A;;GA;;;BA)S:(ML;;NWNR;;;HI)")
	if err != nil {
		return err
	}
	sa := &windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	var pipe windows.Handle
	for {
		if pipe, err = createAdminPipe(sa); err == nil {
			if err := checkCreatedAdminPipe(func() (adminPipeSecurity, error) { return readAdminPipeSecurity(pipe) }); err != nil {
				windows.CloseHandle(pipe)
				return err
			}
			if adminPipeTaken.Swap(false) {
				log.Print("admin pipe name is available; serving")
			}
			break
		}
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) && !errors.Is(err, windows.ERROR_PIPE_BUSY) {
			var code windows.Errno
			errors.As(err, &code)
			return adminStop(ctx, uintptr(code))
		}
		if !adminPipeTaken.Swap(true) {
			// FILE_FLAG_FIRST_PIPE_INSTANCE: someone else holds the name.
			log.Print("admin pipe name is taken by another process; retrying every 10 s")
		}
		select {
		case <-time.After(10 * time.Second):
		case <-ctx.Done():
			return nil
		}
	}
	defer windows.CloseHandle(pipe)
	list := func(ctx context.Context) (runnerList, error) { return localRunners(ctx, home, ListProcesses) }
	for {
		if err := waitAdminClient(ctx, pipe); err != nil {
			// Shutdown returns nil; any other failure is an error with the
			// code only, so the service logs it and restarts the server.
			var code windows.Errno
			errors.As(err, &code)
			return adminStop(ctx, uintptr(code))
		}
		conn := &pipeConn{handle: pipe, deadline: time.Now().Add(adminConnTimeout)}
		runtime.LockOSThread()
		if err := serveAdmin(conn, home, checkedAdminWriter{windowsAdminWriter{pipe: pipe}}, list, log.Printf, doctor); err != nil {
			if errors.Is(err, errAdminDrop) {
				runtime.UnlockOSThread()
				windows.DisconnectNamedPipe(pipe)
				continue
			}
			// This thread may still carry the client's token. Returning
			// ends the goroutine with the thread locked, so Go discards
			// it; the service starts a fresh server goroutine.
			windows.DisconnectNamedPipe(pipe)
			return err
		}
		runtime.UnlockOSThread()
		conn.drain()
		windows.DisconnectNamedPipe(pipe)
	}
}

func createAdminPipe(sa *windows.SecurityAttributes) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(adminPipeName)
	if err != nil {
		return 0, err
	}
	return windows.CreateNamedPipe(name, windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_FIRST_PIPE_INSTANCE,
		windows.PIPE_TYPE_MESSAGE|windows.PIPE_READMODE_MESSAGE|windows.PIPE_NOWAIT|windows.PIPE_REJECT_REMOTE_CLIENTS, 1, maxAdminReply, maxAdminRequest, 0, sa)
}

func waitAdminClient(ctx context.Context, pipe windows.Handle) error {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		switch err := windows.ConnectNamedPipe(pipe, nil); {
		case errors.Is(err, windows.ERROR_PIPE_CONNECTED):
			return nil
		case errors.Is(err, windows.ERROR_NO_DATA):
			// The client connected and left already.
			windows.DisconnectNamedPipe(pipe)
		case err == nil || errors.Is(err, windows.ERROR_PIPE_LISTENING):
		default:
			return err
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// adminPipeClient reports whether the writer of the request just read is an
// elevated administrator or SYSTEM. The client allows identification only,
// enough to check its groups, never to act as it. An error means
// RevertToSelf failed: the thread stays locked, and the caller must end its
// goroutine so Go discards that thread.
type windowsAdminWriter struct{ pipe windows.Handle }

func (w windowsAdminWriter) Impersonate() bool {
	ok, _, _ := procImpersonateNamedPipeClient.Call(uintptr(w.pipe))
	return ok != 0
}
func (windowsAdminWriter) Revert() error { return windows.RevertToSelf() }
func (windowsAdminWriter) Identity() string {
	identity := ""
	if impersonatedAdmin() {
		var token windows.Token
		if windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_QUERY, true, &token) == nil {
			user, e1 := token.GetTokenUser()
			var stats struct {
				TokenID          windows.LUID
				AuthenticationID windows.LUID
				Expiration       int64
				TokenType        uint32
				Impersonation    uint32
				DynamicCharged   uint32
				DynamicAvailable uint32
				GroupCount       uint32
				PrivilegeCount   uint32
				ModifiedID       windows.LUID
			}
			var size uint32
			e2 := windows.GetTokenInformation(token, windows.TokenStatistics, (*byte)(unsafe.Pointer(&stats)), uint32(unsafe.Sizeof(stats)), &size)
			if e1 == nil && e2 == nil && user.User.Sid != nil {
				identity = fmt.Sprintf("%s/%d/%d", user.User.Sid.String(), stats.AuthenticationID.HighPart, stats.AuthenticationID.LowPart)
			}
			token.Close()
		}
	}
	return identity
}

func impersonatedAdmin() bool {
	var token windows.Token
	if err := windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_QUERY, true, &token); err != nil {
		return false
	}
	defer token.Close()
	var level uint32
	var size uint32
	if windows.GetTokenInformation(token, windows.TokenImpersonationLevel, (*byte)(unsafe.Pointer(&level)), uint32(unsafe.Sizeof(level)), &size) != nil ||
		level != windows.SecurityIdentification {
		return false
	}
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return false
	}
	// A filtered admin token holds Administrators deny-only: IsMember
	// reports false. SYSTEM is elevated and a member.
	member, err := token.IsMember(admins)
	return err == nil && member && token.IsElevated()
}

// pipeConn reads and writes a PIPE_NOWAIT handle with one deadline.
type pipeConn struct {
	handle   windows.Handle
	deadline time.Time
}

func (c *pipeConn) Read(p []byte) (int, error) {
	for {
		if time.Now().After(c.deadline) {
			return 0, errAdminTimeout
		}
		var n uint32
		err := windows.ReadFile(c.handle, p, &n, nil)
		switch {
		case errors.Is(err, windows.ERROR_MORE_DATA):
			return 0, errAdminTooLarge
		case n > 0:
			return int(n), nil
		case errors.Is(err, windows.ERROR_BROKEN_PIPE), errors.Is(err, windows.ERROR_PIPE_NOT_CONNECTED):
			return 0, io.EOF
		case err != nil && !errors.Is(err, windows.ERROR_NO_DATA):
			return 0, err
		}
		if err := c.wait(); err != nil {
			return 0, err
		}
	}
}

func (c *pipeConn) Write(p []byte) (int, error) {
	written := 0
	for written < len(p) {
		if time.Now().After(c.deadline) {
			return written, errAdminTimeout
		}
		var n uint32
		err := windows.WriteFile(c.handle, p[written:], &n, nil)
		written += int(n)
		if err != nil {
			return written, err
		}
		if n == 0 {
			if err := c.wait(); err != nil {
				return written, err
			}
		}
	}
	return written, nil
}

func (c *pipeConn) wait() error {
	if time.Now().After(c.deadline) {
		return errAdminTimeout
	}
	time.Sleep(20 * time.Millisecond)
	return nil
}

// drain waits for the client to close so DisconnectNamedPipe does not
// discard the reply before the client has read it.
func (c *pipeConn) drain() {
	// Wait for disconnect without reading another client message. A queued
	// second operation ends the session; it is never consumed as a frame.
	for !c.queued() {
		if c.wait() != nil {
			return
		}
	}

}

// AdminPipeTakenForReport is the state hook for Heartbeat.degraded (PR 5).
var adminPipeTaken atomic.Bool

func AdminPipeTakenForReport() bool { return adminPipeTaken.Load() }

// queued rejects read-ahead: a client must wait for ready before sending data.
func (c *pipeConn) queued() bool {
	var available uint32
	ok, _, _ := procPeekNamedPipe.Call(uintptr(c.handle), 0, 0, 0, uintptr(unsafe.Pointer(&available)), 0)
	return ok == 0 || available != 0
}

// Each frame is exactly one pipe message. Never concatenate messages before
// checking their writer: impersonation identifies only the last one read.
func (c *pipeConn) readAdminFrame(limit int) ([]byte, error) {
	buf := make([]byte, limit+1)
	n, err := c.Read(buf)
	if err != nil {
		return nil, err
	}
	if n == 0 || n > limit || buf[n-1] != '\n' || bytes.IndexByte(buf[:n-1], '\n') >= 0 {
		return nil, errAdminTooLarge
	}
	return buf[:n-1], nil
}
