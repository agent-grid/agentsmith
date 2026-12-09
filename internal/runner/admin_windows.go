package runner

import (
	"context"
	"errors"
	"io"
	"log"
	"runtime"
	"time"
	"unsafe"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const (
	adminPipeName    = `\\.\pipe\agentsmith-admin`
	adminServiceName = "agentsmith-agent" // service.scmAgent
	adminConnTimeout = 30 * time.Second
)

var errAdminTimeout = errors.New("admin pipe timed out")

var procImpersonateNamedPipeClient = windows.NewLazySystemDLL("advapi32.dll").NewProc("ImpersonateNamedPipeClient")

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
		switch {
		case errors.Is(err, windows.ERROR_FILE_NOT_FOUND):
			return adminReply{}, errAdminServiceDown
		case errors.Is(err, windows.ERROR_ACCESS_DENIED):
			// We are already elevated: the pipe's DACL is not the agent's.
			return adminReply{}, errAdminServerIdent
		case errors.Is(err, windows.ERROR_PIPE_BUSY) && time.Now().Before(deadline):
			time.Sleep(100 * time.Millisecond)
			continue
		}
		return adminReply{}, errors.New("could not open the agent's admin pipe")
	}
	defer windows.CloseHandle(pipe)
	var serverPID uint32
	if err := windows.GetNamedPipeServerProcessId(pipe, &serverPID); err != nil {
		return adminReply{}, errAdminServerIdent
	}
	// Holding a handle pins the PID for the rest of the exchange.
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, serverPID)
	if err != nil {
		return adminReply{}, errAdminServerIdent
	}
	defer windows.CloseHandle(process)
	serverUser := processUser(process)
	servicePID, running, err := adminServiceProcess()
	if err != nil {
		return adminReply{}, errAdminServiceDown
	}
	agentUser, err := config.InstalledWindowsAgentSID()
	if err != nil {
		return adminReply{}, errAdminServiceDown
	}
	if err := checkAdminServer(serverPID, servicePID, running, serverUser, agentUser); err != nil {
		return adminReply{}, err
	}
	mode := uint32(windows.PIPE_READMODE_BYTE | windows.PIPE_NOWAIT)
	if err := windows.SetNamedPipeHandleState(pipe, &mode, nil, nil); err != nil {
		return adminReply{}, err
	}
	return exchangeAdmin(&pipeConn{handle: pipe, deadline: deadline}, req)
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
	service := &mgr.Service{Handle: handle}
	defer service.Close()
	status, err := service.Query()
	if err != nil {
		return 0, false, err
	}
	return status.ProcessId, status.State == svc.Running, nil
}

// ServeAdminPipe answers admin requests until ctx ends. It runs only inside
// the SCM agent service, as the agent account. One instance, reused for
// each connection, so the name is never released while the agent runs.
func ServeAdminPipe(ctx context.Context) error {
	home, err := config.Home()
	if err != nil {
		return err
	}
	// SYSTEM and Administrators only; NETWORK denied (with
	// PIPE_REJECT_REMOTE_CLIENTS). A filtered admin token holds
	// Administrators deny-only, so only an elevated prompt opens it.
	sd, err := windows.SecurityDescriptorFromString("D:P(D;;GA;;;NU)(A;;GA;;;SY)(A;;GA;;;BA)")
	if err != nil {
		return err
	}
	sa := &windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	var pipe windows.Handle
	for logged := false; ; logged = true {
		if pipe, err = createAdminPipe(sa); err == nil {
			break
		}
		if !logged {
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
		if err := serveAdmin(conn, home, func() (bool, error) { return adminPipeClient(pipe) }, list, log.Printf); err != nil {
			// This thread may still carry the client's token. Returning
			// ends the goroutine with the thread locked, so Go discards
			// it; the service starts a fresh server goroutine.
			windows.DisconnectNamedPipe(pipe)
			return err
		}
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
		windows.PIPE_TYPE_BYTE|windows.PIPE_NOWAIT|windows.PIPE_REJECT_REMOTE_CLIENTS, 1, maxAdminReply, maxAdminRequest, 0, sa)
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
func adminPipeClient(pipe windows.Handle) (bool, error) {
	runtime.LockOSThread()
	if ok, _, _ := procImpersonateNamedPipeClient.Call(uintptr(pipe)); ok == 0 {
		runtime.UnlockOSThread()
		return false, nil
	}
	admin := impersonatedAdmin()
	if windows.RevertToSelf() != nil {
		return false, errors.New("could not stop impersonating an admin pipe client")
	}
	runtime.UnlockOSThread()
	return admin, nil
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
		var n uint32
		err := windows.ReadFile(c.handle, p, &n, nil)
		switch {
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
	buf := make([]byte, 512)
	for {
		if _, err := c.Read(buf); err != nil {
			return
		}
	}
}
