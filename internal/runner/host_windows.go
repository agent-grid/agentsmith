package runner

import (
	"context"
	"errors"
	"github.com/agent-grid/agentsmith/internal/api"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/runnername"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const runnerService = "agentsmith-runners"
const agentService = "agentsmith-agent"
const runnerPipe = `\\.\pipe\agentsmith-runners`

type serviceIdentity struct {
	sid *windows.SID
	pid uint32
}

func scmIdentity(name string) (serviceIdentity, error) { return scmServiceIdentity(name, true) }

func scmServiceIdentity(name string, running bool) (serviceIdentity, error) {
	var id serviceIdentity
	scm, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return id, err
	}
	defer windows.CloseServiceHandle(scm)
	sh, err := windows.OpenService(scm, windows.StringToUTF16Ptr(name), windows.SERVICE_QUERY_CONFIG|windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return id, err
	}
	service := mgr.Service{Handle: sh}
	defer service.Close()
	c, err := service.Config()
	if err != nil {
		return id, err
	}
	account := c.ServiceStartName
	if local, ok := strings.CutPrefix(account, `.\`); ok {
		computer, err := windows.ComputerName()
		if err != nil {
			return id, err
		}
		account = computer + `\` + local
	}
	sid, _, kind, err := windows.LookupSID("", account)
	if err != nil {
		return id, err
	}
	if kind != windows.SidTypeUser || !sid.IsValid() {
		return id, errors.New("unexpected service account")
	}
	if !running {
		return serviceIdentity{sid: sid}, nil
	}
	status, err := service.Query()
	if err != nil {
		return id, err
	}
	if status.State != svc.Running && status.State != svc.StartPending {
		return id, errors.New("service is stopped")
	}
	if status.ProcessId == 0 {
		return id, errors.New("SCM service PID unavailable")
	}
	return serviceIdentity{sid, status.ProcessId}, nil
}

func hostStateHome() (string, error) {
	data, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0)
	if err != nil {
		return "", err
	}
	return filepath.Join(data, "agentsmith", "runner-host"), nil
}

func hostCall(ctx context.Context, req hostRequest) (hostReply, error) {
	var reply hostReply
	if Privileged() {
		return reply, errors.New("privileged agent cannot operate managed runners")
	}
	agent, err := scmIdentity(agentService)
	if err != nil {
		return reply, err
	}
	self, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return reply, err
	}
	if agent.pid != uint32(os.Getpid()) || !self.User.Sid.Equals(agent.sid) {
		return reply, errors.New("runner operations require the agent service")
	}
	host, err := scmIdentity(runnerService)
	if err != nil {
		return reply, errors.New("runner host unavailable; enable managed runners with agent provision allow")
	}
	if host.sid.Equals(agent.sid) {
		return reply, errors.New("services require distinct accounts")
	}
	h, err := windows.CreateFile(windows.StringToUTF16Ptr(runnerPipe), windows.FILE_READ_DATA|windows.FILE_WRITE_DATA|windows.FILE_WRITE_ATTRIBUTES|windows.READ_CONTROL, 0, nil, windows.OPEN_EXISTING, windows.SECURITY_SQOS_PRESENT|windows.SECURITY_ANONYMOUS|windows.FILE_FLAG_OVERLAPPED, 0)
	if err != nil {
		return reply, err
	}
	defer windows.CloseHandle(h)
	if err := verifyPipeServer(h, runnerService); err != nil {
		return reply, err
	}
	mode := uint32(windows.PIPE_READMODE_MESSAGE)
	if err := windows.SetNamedPipeHandleState(h, &mode, nil, nil); err != nil {
		return reply, err
	}
	data, err := encodeHost(req)
	if err != nil {
		return reply, err
	}
	if _, err := pipeTransfer(ctx, h, data, true); err != nil {
		return reply, err
	}
	buf := make([]byte, hostMessageLimit)
	n, err := pipeTransfer(ctx, h, buf, false)
	if err != nil {
		return reply, err
	}
	if err := decodeHost(buf[:n], &reply); err != nil {
		return reply, err
	}
	_, err = pipeTransfer(ctx, h, []byte{1}, true)
	if err != nil {
		return reply, err
	}
	switch reply.Result {
	case "ok":
		return reply, nil
	case "busy":
		return reply, ErrRunnerBusy
	default:
		return reply, errors.New("runner host refused the operation")
	}
}

func pipeIO(ctx context.Context, h windows.Handle, begin func(*windows.Overlapped, *uint32) error) (uint32, error) {
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(event)
	ov := windows.Overlapped{HEvent: event}
	var n uint32
	err = begin(&ov, &n)
	if err != windows.ERROR_IO_PENDING {
		return n, err
	}
	for ctx.Err() == nil {
		state, err := windows.WaitForSingleObject(event, 100)
		if err != nil {
			break
		}
		if state == windows.WAIT_OBJECT_0 {
			err := windows.GetOverlappedResult(h, &ov, &n, false)
			return n, err
		}
	}
	_ = windows.CancelIoEx(h, &ov)
	_ = windows.GetOverlappedResult(h, &ov, &n, true)
	return 0, errors.New("runner pipe operation cancelled")
}
func pipeTransfer(ctx context.Context, h windows.Handle, buf []byte, write bool) (uint32, error) {
	return pipeIO(ctx, h, func(ov *windows.Overlapped, n *uint32) error {
		if write {
			return windows.WriteFile(h, buf, n, ov)
		}
		return windows.ReadFile(h, buf, n, ov)
	})
}

type hostServiceHandler struct{}

func runHostService() error { return svc.Run(runnerService, hostServiceHandler{}) }
func (hostServiceHandler) Execute(_ []string, requests <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- serveHost(ctx, func() { status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown} })
	}()
	for {
		select {
		case req := <-requests:
			switch req.Cmd {
			case svc.Stop, svc.Shutdown:
				status <- svc.Status{State: svc.StopPending}
				cancel()
			case svc.Interrogate:
				status <- req.CurrentStatus
			}
		case err := <-done:
			if err != nil && ctx.Err() == nil {
				return true, 1
			}
			return false, 0
		}
	}
}
func serveHost(ctx context.Context, ready func()) error {
	if Privileged() {
		return errors.New("runner host requires a non-admin service account")
	}
	me, err := scmIdentity(runnerService)
	if err != nil {
		return err
	}
	tokenUser, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	if me.pid != uint32(os.Getpid()) || !tokenUser.User.Sid.Equals(me.sid) {
		return errors.New("runner host identity mismatch")
	}
	agent, err := scmServiceIdentity(agentService, false)
	if err != nil {
		return err
	}
	if agent.sid.Equals(me.sid) {
		return errors.New("agent and runner host accounts must differ")
	}
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY|windows.TOKEN_DUPLICATE|windows.TOKEN_ADJUST_DEFAULT|windows.TOKEN_ASSIGN_PRIMARY, &hostPrimary); err != nil {
		return err
	}
	defer hostPrimary.Close()
	if err := ProtectAgentProcess(); err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString("O:" + me.sid.String() + "D:P(A;;GA;;;SY)(A;;GA;;;BA)(A;;0x120183;;;" + agent.sid.String() + ")S:(ML;;NWNR;;;SI)")
	if err != nil {
		return err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	h, err := windows.CreateNamedPipe(windows.StringToUTF16Ptr(runnerPipe), windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_FIRST_PIPE_INSTANCE|windows.FILE_FLAG_OVERLAPPED, windows.PIPE_TYPE_MESSAGE|windows.PIPE_READMODE_MESSAGE|windows.PIPE_REJECT_REMOTE_CLIENTS, 1, hostMessageLimit, hostMessageLimit, 0, &sa)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	home, err := hostStateHome()
	if err != nil {
		return err
	}
	// The installer creates this private sibling of the job-writable roots.
	// Pin it and its parents for the lifetime of the broker.
	unpin, err := pinDirectories(home)
	if err != nil {
		return err
	}
	defer unpin()
	private, err := readPrivateDirectory(home)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(private)
	keeper := NewKeeper()
	hostActive.Store(true)
	defer hostActive.Store(false)
	ready()
	for ctx.Err() == nil {
		_, err := pipeIO(ctx, h, func(ov *windows.Overlapped, _ *uint32) error { return windows.ConnectNamedPipe(h, ov) })
		if err != nil && err != windows.ERROR_PIPE_CONNECTED {
			return err
		}
		serveHostRequest(ctx, h, home, keeper)
		if err := windows.DisconnectNamedPipe(h); err != nil && err != windows.ERROR_PIPE_NOT_CONNECTED {
			return err
		}
	}
	return ctx.Err()
}

func serveHostRequest(ctx context.Context, h windows.Handle, home string, keeper *Keeper) {
	agent, err := scmIdentity(agentService)
	if err != nil {
		return
	}
	var pid uint32
	if windows.GetNamedPipeClientProcessId(h, &pid) != nil || verifyServicePeer(pid, agent) != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	buf := make([]byte, hostMessageLimit)
	n, err := pipeTransfer(ctx, h, buf, false)
	if err != nil {
		return
	}
	var req hostRequest
	if decodeHost(buf[:n], &req) != nil {
		return
	}
	reply, err := runHostRequest(ctx, home, req, keeper)
	switch {
	case errors.Is(err, ErrRunnerBusy):
		reply.Result = "busy"
	case err != nil:
		reply.Result = "failed"
	default:
		reply.Result = "ok"
	}
	data, err := encodeHost(reply)
	if err != nil {
		return
	}
	if _, err := pipeTransfer(ctx, h, data, true); err == nil {
		_, _ = pipeTransfer(ctx, h, buf[:1], false)
	}
}
func runHostRequest(ctx context.Context, home string, q hostRequest, k *Keeper) (r hostReply, err error) {
	if q.Op == "add" {
		r.Added, err = addLocal(ctx, home, q.Spec, q.Indexes, q.Token, q.Digest, io.Discard)
		return
	}
	if !runnername.Valid(q.Name) {
		return r, errors.New("invalid managed name")
	}
	cfg, err := config.Load(home)
	if err != nil {
		return r, err
	}
	root := ManagedRoot(home, q.Name)
	if managedIndex(cfg, q.Name) < 0 {
		if q.Op == "remove" {
			// A successful reply may be lost between the two services.
			// Acknowledge a retry only after checking that the managed
			// directory, its Job Object members and runner processes are gone.
			if _, statErr := os.Lstat(root); errors.Is(statErr, os.ErrNotExist) {
				members, e := jobMembers(root)
				if e != nil {
					return r, e
				}
				activity := removal{list: managementProcesses}
				listener, busy, e := activity.runnerActivity(ctx, root)
				if e != nil {
					return r, e
				}
				if len(members) == 0 && !listener && !busy {
					return r, nil
				}
			}
		}
		return r, errors.New("unknown runner")
	}
	switch q.Op {
	case "remove":
		err = removal{managementProcesses, stopWrapper, unregisterRunner}.run(ctx, home, q.Name, q.Token, false, io.Discard)
	case "alive":
		r.Alive, err = wrapperInProcessList(ctx, root)
	case "verify":
		r.Record, r.Alive = verifyForStop(ctx, root)
	case "stop":
		err = signalIdle(root, q.Record)
	case "keep":
		processes, e := managementProcesses(ctx)
		if e != nil {
			return r, e
		}
		roots := Snapshot(home, cfg, processes)
		for i := range roots {
			if roots[i].Managed && roots[i].Root == root {
				if !roots[i].Listener && !roots[i].Removing {
					k.keepRunning(ctx, home, &roots[i], time.Now())
				}
				r.Failing = roots[i].Failing
				return r, nil
			}
		}
		err = errors.New("managed runner not found")
	default:
		err = errors.New("unknown runner operation")
	}
	return
}

var hostActive atomic.Bool

func insideHost() bool { return hostActive.Load() }

var managedDirectory = installedManagedDirectory

func installedManagedDirectory(_ string) string {
	dir, err := hostStateHome()
	if err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(dir), "runners")
}
func remoteKeep(ctx context.Context, name string) bool {
	r, err := hostCall(ctx, hostRequest{Op: "keep", Name: name})
	return err != nil || r.Failing
}
func hostAdd(ctx context.Context, home string, spec api.RunnerSpec, indexes []int, token, checksum string, out io.Writer) ([]api.AddedRunner, error) {
	r, err := hostCall(ctx, hostRequest{Op: "add", Spec: spec, Indexes: indexes, Token: token, Digest: checksum})
	if e := validateAdded(runtime.GOARCH, spec, indexes, r.Added, err == nil); e != nil {
		return nil, e
	}
	if len(r.Added) > 0 {
		save := config.Update(home, func(cfg *config.Config) error {
			for _, a := range r.Added {
				if managedIndex(*cfg, a.Name) < 0 {
					cfg.Managed = append(cfg.Managed, config.Managed{Name: a.Name, Repo: a.Repo, Version: a.Version, Labels: a.Labels})
				}
			}
			return nil
		})
		if save != nil {
			return r.Added, save
		}
	}
	return r.Added, err
}
func hostRemove(ctx context.Context, home, name, token string) error {
	cfg, err := config.Load(home)
	if err != nil {
		return err
	}
	if managedIndex(cfg, name) < 0 {
		return errors.New("runner is not managed by agentsmith")
	}
	_, err = hostCall(ctx, hostRequest{Op: "remove", Name: name, Token: token})
	if err != nil {
		return err
	}
	return config.Update(home, func(cfg *config.Config) error {
		cfg.Managed = slices.DeleteFunc(cfg.Managed, func(m config.Managed) bool { return m.Name == name })
		return nil
	})
}
func configureHostDrainer(d *Drainer) {
	if insideHost() {
		return
	}
	d.trust = func(path string) error {
		if root := ManagedRoot("", filepath.Base(path)); root == "" || root != path {
			return errors.New("invalid managed path")
		}
		return nil
	}
	d.wrapperAlive = func(ctx context.Context, root string) (bool, error) {
		r, e := hostCall(ctx, hostRequest{Op: "alive", Name: filepath.Base(root)})
		return r.Alive, e
	}
	d.groupLive = func(_ wrapperPID, root string, _ Scan) bool {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		v, e := d.wrapperAlive(ctx, root)
		return v || e != nil
	}
	d.verify = func(ctx context.Context, root string) (wrapperPID, bool) {
		r, e := hostCall(ctx, hostRequest{Op: "verify", Name: filepath.Base(root)})
		return r.Record, e == nil && r.Alive && r.Record.PID > 1 && r.Record.Start > 0
	}
	d.signal = func(root string, rec wrapperPID) error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, e := hostCall(ctx, hostRequest{Op: "stop", Name: filepath.Base(root), Record: rec})
		return e
	}
}
