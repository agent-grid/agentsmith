package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"time"
	"unsafe"

	"github.com/agent-grid/agentsmith/internal/cliutil"
	"golang.org/x/sys/windows"
)

const adminPipe = `\\.\pipe\agentsmith-admin`

var impersonatePipe = windows.NewLazySystemDLL("advapi32.dll").NewProc("ImpersonateNamedPipeClient")

func elevatedAdminClient(h windows.Handle) bool {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	ok, _, _ := impersonatePipe.Call(uintptr(h))
	if ok == 0 {
		return false
	}
	defer func() {
		if windows.RevertToSelf() != nil {
			os.Exit(1)
		}
	}()
	var t windows.Token
	if windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_QUERY, true, &t) != nil {
		return false
	}
	defer t.Close()
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return false
	}
	member, err := t.IsMember(admins)
	return err == nil && member && t.IsElevated()
}

func ServeAdmin(ctx context.Context, handle AdminHandler) (bool, error) {
	agent, err := scmIdentity(agentService)
	if err != nil || agent.pid != uint32(os.Getpid()) {
		return false, nil
	}
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return false, err
	}
	if !agent.sid.Equals(u.User.Sid) {
		return false, errors.New("unexpected agent service identity")
	}
	// Elevated interactive administrators have High integrity. Medium jobs
	// cannot write; the DACL and elevated membership check apply independently.
	sd, err := windows.SecurityDescriptorFromString("O:" + agent.sid.String() + "D:P(A;;GA;;;SY)(A;;GA;;;BA)S:(ML;;NWNR;;;HI)")
	if err != nil {
		return false, err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	h, err := windows.CreateNamedPipe(windows.StringToUTF16Ptr(adminPipe), windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_FIRST_PIPE_INSTANCE|windows.FILE_FLAG_OVERLAPPED, windows.PIPE_TYPE_MESSAGE|windows.PIPE_READMODE_MESSAGE|windows.PIPE_REJECT_REMOTE_CLIENTS, 1, hostMessageLimit, hostMessageLimit, 0, &sa)
	if err != nil {
		return false, err
	}
	go func() {
		defer windows.CloseHandle(h)
		for ctx.Err() == nil {
			_, err := pipeIO(ctx, h, func(ov *windows.Overlapped, _ *uint32) error { return windows.ConnectNamedPipe(h, ov) })
			if err != nil && err != windows.ERROR_PIPE_CONNECTED {
				return
			}
			adminConnection(ctx, h, handle)
			if err := windows.DisconnectNamedPipe(h); err != nil && err != windows.ERROR_PIPE_NOT_CONNECTED {
				return
			}
		}
	}()
	return true, nil
}
func adminConnection(ctx context.Context, h windows.Handle, handle AdminHandler) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	buf := make([]byte, hostMessageLimit)
	n, err := pipeTransfer(ctx, h, buf, false)
	if err != nil || !elevatedAdminClient(h) {
		return
	}
	var q AdminRequest
	if decodeHost(buf[:n], &q) != nil {
		return
	}
	r, err := handle(ctx, q)
	r.Code = cliutil.Code(err)
	if err != nil {
		r.Output = cliutil.Line(err)
	}
	data, err := encodeHost(r)
	if err != nil {
		return
	}
	if _, err = pipeTransfer(ctx, h, data, true); err == nil {
		_, _ = pipeTransfer(ctx, h, buf[:1], false)
	}
}
func AdminCall(ctx context.Context, q AdminRequest) (r AdminReply, err error) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		return r, errors.New("use an elevated Administrator prompt")
	}
	h, err := windows.CreateFile(windows.StringToUTF16Ptr(adminPipe), windows.FILE_READ_DATA|windows.FILE_WRITE_DATA|windows.FILE_WRITE_ATTRIBUTES|windows.READ_CONTROL, 0, nil, windows.OPEN_EXISTING, windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION|windows.FILE_FLAG_OVERLAPPED, 0)
	if err != nil {
		return r, err
	}
	defer windows.CloseHandle(h)
	if err = verifyPipeServer(h, agentService); err != nil {
		return r, err
	}
	mode := uint32(windows.PIPE_READMODE_MESSAGE)
	if err := windows.SetNamedPipeHandleState(h, &mode, nil, nil); err != nil {
		return r, err
	}
	data, err := encodeHost(q)
	if err != nil {
		return r, err
	}
	if _, err = pipeTransfer(ctx, h, data, true); err != nil {
		return r, err
	}
	buf := make([]byte, hostMessageLimit)
	n, err := pipeTransfer(ctx, h, buf, false)
	if err != nil {
		return r, err
	}
	if err = decodeHost(buf[:n], &r); err != nil {
		return r, err
	}
	_, err = pipeTransfer(ctx, h, []byte{1}, true)
	if err != nil {
		return r, err
	}
	if r.Code != 0 {
		if r.Code < 1 || r.Code > 6 {
			return r, errors.New("invalid admin reply")
		}
		return r, cliutil.Errorf(r.Code, "%s", r.Output)
	}
	return r, nil
}
func verifyPipeServer(h windows.Handle, service string) error {
	peer, err := scmIdentity(service)
	if err != nil {
		return err
	}
	var pid uint32
	if err = windows.GetNamedPipeServerProcessId(h, &pid); err != nil || verifyServicePeer(pid, peer) != nil {
		return fmt.Errorf("unexpected %s server PID", service)
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_KERNEL_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !owner.Equals(peer.sid) {
		return errors.New("untrusted pipe owner")
	}
	return nil
}

// A pipe's owner and the service configuration alone do not identify the
// live peer. Inspect the token of the PID bound to this pipe connection.
func verifyServicePeer(pid uint32, service serviceIdentity) error {
	if pid == 0 || pid != service.pid {
		return errors.New("pipe peer is not the SCM process")
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(process)
	var token windows.Token
	if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token); err != nil {
		return err
	}
	defer token.Close()
	user, err := token.GetTokenUser()
	if err != nil {
		return err
	}
	if !service.sid.Equals(user.User.Sid) {
		return errors.New("pipe peer account differs from SCM")
	}
	return nil
}
