//go:build windows

package upgrade

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

// The real Windows calls behind WinEnv (SPEC.md §3.6). Every file and
// directory is opened with FILE_FLAG_OPEN_REPARSE_POINT and refused when it
// is a reparse point; security is read from the open handle.

// DACLs, as SDDL: a staged download is for SYSTEM and Administrators only;
// a verified binary also lets Users read and execute it (the agent account
// runs it), as the Program Files ACL it would inherit does.
const (
	sddlStaged = "D:P(A;;FA;;;SY)(A;;FA;;;BA)"
	sddlBinary = "D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;0x1200a9;;;BU)"
)

// DefaultWinEnv is this machine.
func DefaultWinEnv(stdout, stderr io.Writer) (*WinEnv, error) {
	pf, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	if err != nil {
		return nil, errors.New("could not find the Program Files folder")
	}
	pd, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0)
	if err != nil {
		return nil, errors.New("could not find the ProgramData folder")
	}
	exe, _ := os.Executable()
	return &WinEnv{
		GOARCH: runtime.GOARCH, Executable: exe,
		Elevated:     func() (bool, error) { return windows.GetCurrentProcessToken().IsElevated(), nil },
		ProgramFiles: pf, ProgramData: pd,
		OpenDir:     openWinDir,
		OpenService: openAgentService,
		AgentHome:   func() (string, error) { return agentHomeWin(pd) },
		ReadFile:    readNoReparse,
		RunBinary:   runBinaryWin,
		HTTP:        httpClient,
		Alive:       aliveWin,
		ProcExe:     procExeWin,
		OpenProcess: openProcessWin,
		Now:         time.Now, Sleep: time.Sleep,
		StopTimeout: 30 * time.Second, ConfirmTimeout: 60 * time.Second,
		Out: stdout, Err: stderr,
	}, nil
}

// openNoReparse opens path without following a reparse point and refuses the
// handle when it is one. dir adds FILE_FLAG_BACKUP_SEMANTICS (needed to open
// a directory).
func openNoReparse(path string, access, share, disposition uint32, sa *windows.SecurityAttributes, dir bool) (windows.Handle, *windows.ByHandleFileInformation, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return windows.InvalidHandle, nil, err
	}
	flags := uint32(windows.FILE_FLAG_OPEN_REPARSE_POINT)
	if dir {
		flags |= windows.FILE_FLAG_BACKUP_SEMANTICS
	}
	h, err := windows.CreateFile(p, access, share, sa, disposition, flags, 0)
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
			return windows.InvalidHandle, nil, fs.ErrNotExist
		}
		return windows.InvalidHandle, nil, err
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		windows.CloseHandle(h)
		return windows.InvalidHandle, nil, err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		windows.CloseHandle(h)
		return windows.InvalidHandle, nil, fmt.Errorf("%s is a symbolic link, junction or mount point", path)
	}
	isDir := info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
	if isDir != dir {
		windows.CloseHandle(h)
		if dir {
			return windows.InvalidHandle, nil, fmt.Errorf("%s is not a directory", path)
		}
		return windows.InvalidHandle, nil, fmt.Errorf("%s is not a regular file", path)
	}
	return h, &info, nil
}

// securityOf reads the owner and DACL of an open handle (READ_CONTROL).
func securityOf(h windows.Handle) (winSecurity, error) {
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return winSecurity{}, err
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return winSecurity{}, errors.New("has no owner")
	}
	sec := winSecurity{Owner: owner.String()}
	dacl, _, err := sd.DACL()
	if errors.Is(err, windows.ERROR_OBJECT_NOT_FOUND) || (err == nil && dacl == nil) {
		sec.NullDACL = true
		return sec, nil
	}
	if err != nil {
		return winSecurity{}, err
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return winSecurity{}, err
		}
		e := winACE{Type: ace.Header.AceType, Flags: ace.Header.AceFlags, Mask: uint32(ace.Mask)}
		if e.Type == aceAllowed || e.Type == aceDenied {
			e.SID = (*windows.SID)(unsafe.Pointer(&ace.SidStart)).String()
		}
		sec.DACL = append(sec.DACL, e)
	}
	return sec, nil
}

// realWinDir holds every component of the binary's directory open without
// FILE_SHARE_DELETE, so none can be renamed or replaced while the upgrade
// runs, and the upgrade lock.
type realWinDir struct {
	path  string
	held  []windows.Handle
	lock  windows.Handle
	files map[string]bool
}

const shareAll = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE

func openWinDir(dir string, _ func(string) error) (winDir, error) {
	clean := filepath.Clean(dir)
	vol := filepath.VolumeName(clean)
	if len(vol) != 2 || vol[1] != ':' || !filepath.IsAbs(clean) {
		return nil, fmt.Errorf("%s is not on a local drive", dir)
	}
	d := &realWinDir{path: clean}
	parts := strings.Split(strings.TrimPrefix(clean, vol+`\`), `\`)
	cur := vol + `\`
	for i := -1; i < len(parts); i++ {
		if i >= 0 {
			cur = filepath.Join(cur, parts[i])
		}
		h, _, err := openNoReparse(cur, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES|windows.SYNCHRONIZE,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.OPEN_EXISTING, nil, true)
		if err != nil {
			d.Close()
			if errors.Is(err, fs.ErrNotExist) {
				return nil, fmt.Errorf("%s does not exist; install the agent first", cur)
			}
			return nil, fmt.Errorf("cannot open %s: %v", cur, err)
		}
		d.held = append(d.held, h)
		sec, err := securityOf(h)
		if err == nil {
			err = winTrust(sec, i < len(parts)-1)
		}
		if err != nil {
			d.Close()
			return nil, fmt.Errorf("%s %v; another account could swap the binary", cur, err)
		}
	}
	h, _, err := openNoReparse(filepath.Join(clean, winLockName), windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.OPEN_ALWAYS, nil, false)
	if err != nil {
		d.Close()
		return nil, fmt.Errorf("cannot open the upgrade lock in %s", clean)
	}
	d.lock = h
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(windows.Overlapped)); err != nil {
		d.Close()
		return nil, errors.New("another agentsmith upgrade or rollback is running on this binary")
	}
	return d, nil
}

func (d *realWinDir) Path() string { return d.path }

func (d *realWinDir) full(name string) (string, error) {
	if name == "" || strings.ContainsAny(name, `/\:`) || name == "." || name == ".." {
		return "", fmt.Errorf("invalid name %q", name)
	}
	return filepath.Join(d.path, name), nil
}

func (d *realWinDir) Hash(name string) (string, error) {
	p, err := d.full(name)
	if err != nil {
		return "", err
	}
	h, _, err := openNoReparse(p, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_DELETE, windows.OPEN_EXISTING, nil, false)
	if err != nil {
		return "", err
	}
	f := os.NewFile(uintptr(h), p)
	defer f.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, io.LimitReader(f, maxBinary+1)); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

func (d *realWinDir) Check(name string) error {
	p, err := d.full(name)
	if err != nil {
		return err
	}
	h, _, err := openNoReparse(p, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES, shareAll, windows.OPEN_EXISTING, nil, false)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	sec, err := securityOf(h)
	if err != nil {
		return err
	}
	return winTrust(sec, false)
}

func securityAttributes(sddl string) (*windows.SecurityAttributes, error) {
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return nil, err
	}
	return &windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}, nil
}

// syncedFile flushes (FlushFileBuffers) before it closes.
type syncedFile struct{ *os.File }

func (f syncedFile) Close() error {
	err := f.File.Sync()
	if cerr := f.File.Close(); err == nil {
		err = cerr
	}
	return err
}

func (d *realWinDir) Create(name string) (io.WriteCloser, error) {
	p, err := d.full(name)
	if err != nil {
		return nil, err
	}
	sa, err := securityAttributes(sddlStaged)
	if err != nil {
		return nil, err
	}
	h, _, err := openNoReparse(p, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, windows.CREATE_NEW, sa, false)
	if err != nil {
		return nil, err
	}
	return syncedFile{os.NewFile(uintptr(h), p)}, nil
}

func (d *realWinDir) Release(name string) error {
	p, err := d.full(name)
	if err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString(sddlBinary)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return errors.New("invalid binary DACL")
	}
	h, _, err := openNoReparse(p, windows.READ_CONTROL|windows.WRITE_DAC, windows.FILE_SHARE_READ, windows.OPEN_EXISTING, nil, false)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil)
}

func (d *realWinDir) move(from, to string, flags uint32) error {
	f, err := d.full(from)
	if err != nil {
		return err
	}
	t, err := d.full(to)
	if err != nil {
		return err
	}
	fp, err := windows.UTF16PtrFromString(f)
	if err != nil {
		return err
	}
	tp, err := windows.UTF16PtrFromString(t)
	if err != nil {
		return err
	}
	if err := windows.MoveFileEx(fp, tp, flags|windows.MOVEFILE_WRITE_THROUGH); err != nil {
		return fmt.Errorf("could not rename %s to %s: %v", from, to, err)
	}
	return nil
}

func (d *realWinDir) Rename(from, to string) error { return d.move(from, to, 0) }
func (d *realWinDir) Publish(from, to string) error {
	return d.move(from, to, windows.MOVEFILE_REPLACE_EXISTING)
}

func (d *realWinDir) Remove(name string) error {
	p, err := d.full(name)
	if err != nil {
		return err
	}
	ptr, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return err
	}
	if err := windows.DeleteFile(ptr); err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
			return fs.ErrNotExist
		}
		return err
	}
	return nil
}

func (d *realWinDir) Read(name string, max int64) ([]byte, error) {
	p, err := d.full(name)
	if err != nil {
		return nil, err
	}
	return readNoReparse(p, max)
}

func (d *realWinDir) List(prefix string) ([]string, error) {
	entries, err := os.ReadDir(d.path)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), prefix) {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

func (d *realWinDir) Close() {
	if d.lock != 0 && d.lock != windows.InvalidHandle {
		windows.UnlockFileEx(d.lock, 0, 1, 0, new(windows.Overlapped))
		windows.CloseHandle(d.lock)
		d.lock = 0
	}
	for _, h := range d.held {
		windows.CloseHandle(h)
	}
	d.held = nil
}

// readNoReparse reads an untrusted file: no reparse point, a regular file,
// at most max bytes.
func readNoReparse(path string, max int64) ([]byte, error) {
	h, _, err := openNoReparse(path, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.OPEN_EXISTING, nil, false)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(h), path)
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, max)
	}
	return data, nil
}

// agentHomeWin is the agent home `service install` recorded (WinEnv.AgentHome):
// <ProgramData>\agentsmith\install.json, held to the rules that command
// writes it under, cross-checked with the service's registry environment.
func agentHomeWin(programData string) (string, error) {
	machine := filepath.Join(programData, "agentsmith")
	def := filepath.Join(machine, "agent")
	home, err := recordedHome(machine)
	if errors.Is(err, fs.ErrNotExist) {
		home = def
	} else if err != nil {
		return "", err
	}
	if reg, ok := registryHome(); ok && !strings.EqualFold(reg, home) {
		return "", errors.New("the service's AGENTSMITH_HOME differs from install.json")
	}
	return home, nil
}

// recordedHome reads install.json without following a reparse point: the
// machine directory and the file owned by SYSTEM or Administrators with no
// write for anyone else, the file a single-link regular file of at most
// 4 KiB. fs.ErrNotExist when there is no record.
func recordedHome(machine string) (string, error) {
	dh, _, err := openNoReparse(machine, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, windows.OPEN_EXISTING, nil, true)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(dh)
	if err := ownedByAdmins(dh); err != nil {
		return "", fmt.Errorf("%s %v", machine, err)
	}
	p := filepath.Join(machine, installRecordName)
	h, info, err := openNoReparse(p, windows.GENERIC_READ, windows.FILE_SHARE_READ, windows.OPEN_EXISTING, nil, false)
	if err != nil {
		return "", err
	}
	f := os.NewFile(uintptr(h), p)
	defer f.Close()
	if info.NumberOfLinks != 1 {
		return "", fmt.Errorf("%s has more than one link", p)
	}
	if err := ownedByAdmins(h); err != nil {
		return "", fmt.Errorf("%s %v", p, err)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxInstallRecord+1))
	if err != nil {
		return "", err
	}
	return installRecordHome(data)
}

// ownedByAdmins: owner SYSTEM or Administrators, and winTrust's rule on the
// DACL (no one else may change it).
func ownedByAdmins(h windows.Handle) error {
	sec, err := securityOf(h)
	if err != nil {
		return err
	}
	if sec.Owner != sidSystem && sec.Owner != sidAdministrators {
		return fmt.Errorf("is owned by %s, not by SYSTEM or Administrators", sec.Owner)
	}
	return winTrust(sec, false)
}

// registryHome is AGENTSMITH_HOME from the service's registry environment.
func registryHome() (string, bool) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Services\`+WinServiceName, registry.QUERY_VALUE)
	if err != nil {
		return "", false
	}
	defer k.Close()
	env, _, err := k.GetStringsValue("Environment")
	if err != nil {
		return "", false
	}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.EqualFold(k, "AGENTSMITH_HOME") {
			return strings.TrimRight(v, `\`), true
		}
	}
	return "", false
}

// scmService is the agent service, opened with query, start and stop rights
// only: no right to change its configuration, and no handle to any other
// service.
type scmService struct {
	scm windows.Handle
	s   *mgr.Service
}

func openAgentService() (winService, error) {
	m, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return nil, err
	}
	name, _ := windows.UTF16PtrFromString(WinServiceName)
	h, err := windows.OpenService(m, name, windows.SERVICE_QUERY_CONFIG|windows.SERVICE_QUERY_STATUS|windows.SERVICE_START|windows.SERVICE_STOP)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		windows.CloseServiceHandle(m)
		return nil, nil
	}
	if err != nil {
		windows.CloseServiceHandle(m)
		return nil, err
	}
	return &scmService{scm: m, s: &mgr.Service{Name: WinServiceName, Handle: h}}, nil
}

func (s *scmService) Config() (winServiceConfig, error) {
	c, err := s.s.Config()
	if err != nil {
		return winServiceConfig{}, err
	}
	return winServiceConfig{
		BinaryPathName: c.BinaryPathName,
		OwnProcess:     c.ServiceType == windows.SERVICE_WIN32_OWN_PROCESS,
		Disabled:       c.StartType == windows.SERVICE_DISABLED,
	}, nil
}

func (s *scmService) Status() (winStatus, error) {
	st, err := s.s.Query()
	if err != nil {
		return winStatus{}, err
	}
	out := winStatus{PID: int(st.ProcessId)}
	switch st.State {
	case svc.Stopped:
		out.State, out.PID = winStopped, 0
	case svc.StartPending:
		out.State = winStartPending
	case svc.StopPending:
		out.State = winStopPending
	case svc.Running:
		out.State = winRunning
	default:
		out.State = winOtherState
	}
	return out, nil
}

func (s *scmService) Stop() error {
	_, err := s.s.Control(svc.Stop)
	if errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
		return nil
	}
	return err
}

func (s *scmService) Start() error {
	err := s.s.Start()
	if errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
		return nil
	}
	return err
}

func (s *scmService) Close() error {
	err := s.s.Close()
	windows.CloseServiceHandle(s.scm)
	return err
}

// runBinaryWin runs a verified or installed binary with a clean environment,
// working directory the system root, no window, and a 10 s timeout. The
// process is put in a job object that kills on close, so the whole tree ends
// with it, and the wait for its stdout is bounded.
func runBinaryWin(ctx context.Context, bin string, args []string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	sysRoot, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		return "", err
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(job)
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = []string{"SystemRoot=" + sysRoot, "LC_ALL=C"}
	cmd.Dir = sysRoot
	// The child is created suspended and runs its first instruction only
	// once it is in the job, so nothing it starts can escape the timeout.
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_SUSPENDED}
	cmd.Cancel = func() error { return windows.TerminateJobObject(job, 1) }
	cmd.WaitDelay = time.Second
	var out bytes.Buffer
	cmd.Stdout = &limitedWriter{w: &out, n: 4096}
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("%s did not run", filepath.Base(bin))
	}
	if err := jobAndResume(job, cmd.Process.Pid); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return "", fmt.Errorf("%s was not run: %v", filepath.Base(bin), err)
	}
	if err := cmd.Wait(); err != nil {
		return "", fmt.Errorf("%s did not run", filepath.Base(bin))
	}
	return out.String(), nil
}

var ntResumeProcess = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtResumeProcess")

// jobAndResume puts the suspended child in job and only then resumes it. A
// child that cannot be put in the job is never resumed.
func jobAndResume(job windows.Handle, pid int) error {
	const processSuspendResume = 0x0800 // PROCESS_SUSPEND_RESUME
	ph, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|processSuspendResume, false, uint32(pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(ph)
	if err := windows.AssignProcessToJobObject(job, ph); err != nil {
		return err
	}
	if err := ntResumeProcess.Find(); err != nil {
		return err
	}
	if status, _, _ := ntResumeProcess.Call(uintptr(ph)); status != 0 {
		return windows.NTStatus(status)
	}
	return nil
}

func aliveWin(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		// A process we may not open still exists; a missing one is gone.
		return !errors.Is(err, windows.ERROR_INVALID_PARAMETER)
	}
	defer windows.CloseHandle(h)
	ev, err := windows.WaitForSingleObject(h, 0)
	return err == nil && ev == uint32(windows.WAIT_TIMEOUT)
}

func procExeWin(pid int) (string, bool) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return "", false
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &n); err != nil {
		return "", false
	}
	return windows.UTF16ToString(buf[:n]), true
}

// winProc is a process held by handle: its pid cannot be reused while the
// handle is open.
type winProc struct{ h windows.Handle }

func openProcessWin(pid int) (winProcess, error) {
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return nil, err
	}
	return &winProc{h: h}, nil
}

func (p *winProc) Exited() bool {
	ev, err := windows.WaitForSingleObject(p.h, 0)
	return err != nil || ev != uint32(windows.WAIT_TIMEOUT)
}

func (p *winProc) Terminate() error { return windows.TerminateProcess(p.h, 1) }

func (p *winProc) Close() { windows.CloseHandle(p.h) }
