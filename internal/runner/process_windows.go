package runner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"github.com/agent-grid/agentsmith/internal/agent/config"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

const configEntry = `bin\Runner.Listener.exe`

var ignoreConsole = syscall.NewCallback(func(event uint32) uintptr {
	if event == windows.CTRL_C_EVENT || event == windows.CTRL_BREAK_EVENT {
		return 1
	}
	return 0
})
var kernel = windows.NewLazySystemDLL("kernel32.dll")
var openJob = kernel.NewProc("OpenJobObjectW")
var createJob = kernel.NewProc("CreateJobObjectW")

// runnerEUID maps any privileged or indeterminate token to the keeper's root
// refusal. Group enumeration includes UAC's deny-only Administrators SID.
func runnerEUID() int {
	return tokenEUID(windows.GetCurrentProcessToken())
}
func tokenEUID(t windows.Token) int {
	user, err := t.GetTokenUser()
	if err != nil || user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		return 0
	}
	var elevated, n uint32
	if windows.GetTokenInformation(t, windows.TokenElevation, (*byte)(unsafe.Pointer(&elevated)), 4, &n) != nil || elevated != 0 {
		return 0
	}
	groups, err := t.GetTokenGroups()
	if err != nil {
		return 0
	}
	for _, g := range groups.AllGroups() {
		if g.Sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
			return 0
		}
	}
	// A privilege counts even when disabled: its holder can enable it.
	var size uint32
	if windows.GetTokenInformation(t, windows.TokenPrivileges, nil, 0, &size) != windows.ERROR_INSUFFICIENT_BUFFER || size < 4 {
		return 0
	}
	data := make([]byte, size)
	if windows.GetTokenInformation(t, windows.TokenPrivileges, &data[0], size, &size) != nil {
		return 0
	}
	held := (*windows.Tokenprivileges)(unsafe.Pointer(&data[0])).AllPrivileges()
	for _, name := range []string{"SeDebugPrivilege", "SeTcbPrivilege", "SeBackupPrivilege", "SeRestorePrivilege", "SeTakeOwnershipPrivilege", "SeLoadDriverPrivilege", "SeCreateTokenPrivilege", "SeAssignPrimaryTokenPrivilege"} {
		ptr, _ := windows.UTF16PtrFromString(name)
		var luid windows.LUID
		if windows.LookupPrivilegeValue(nil, ptr, &luid) != nil {
			return 0
		}
		for _, p := range held {
			if p.Luid == luid {
				return 0
			}
		}
	}
	return -1
}

func tokenInfo(t windows.Token, class uint32) ([]byte, error) {
	var n uint32
	if err := windows.GetTokenInformation(t, class, nil, 0, &n); err != windows.ERROR_INSUFFICIENT_BUFFER || n == 0 {
		return nil, errors.New("token information unavailable")
	}
	data := make([]byte, n)
	err := windows.GetTokenInformation(t, class, &data[0], n, &n)
	return data, err
}
func integrity(t windows.Token) (uint32, error) {
	b, err := tokenInfo(t, windows.TokenIntegrityLevel)
	if err != nil {
		return 0, err
	}
	sid := (*windows.Tokenmandatorylabel)(unsafe.Pointer(&b[0])).Label.Sid
	if sid == nil || !sid.IsValid() || sid.SubAuthorityCount() != 1 {
		return 0, errors.New("invalid token integrity label")
	}
	return sid.SubAuthority(0), nil
}
func validateRunnerToken(token windows.Token) error {
	agent := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return err
	}
	service, err := scmIdentity(agentService)
	if err != nil {
		return err
	}
	r, err := token.IsRestricted()
	if err != nil {
		return err
	}
	lower, err := integrity(token)
	if err != nil {
		return err
	}
	higher, err := integrity(agent)
	if err != nil {
		return err
	}
	if lower != 0x2000 || !isolatedAccount(user.User.Sid.Equals(service.sid), tokenEUID(token) == 0, r, lower, higher) {
		return errors.New("unsafe runner account token")
	}
	groups, err := token.GetTokenGroups()
	if err != nil {
		return err
	}
	for _, g := range groups.AllGroups() {
		if (g.Attributes&windows.SE_GROUP_LOGON_ID == windows.SE_GROUP_LOGON_ID || strings.HasPrefix(g.Sid.String(), "S-1-5-80-") || g.Sid.IsWellKnown(windows.WinServiceSid)) && g.Attributes&windows.SE_GROUP_USE_FOR_DENY_ONLY == 0 {
			return errors.New("runner token contains an active service or logon SID")
		}
	}
	b, err := tokenInfo(token, windows.TokenPrivileges)
	if err != nil {
		return err
	}
	var allowed windows.LUID
	ptr, _ := windows.UTF16PtrFromString("SeChangeNotifyPrivilege")
	if err := windows.LookupPrivilegeValue(nil, ptr, &allowed); err != nil {
		return err
	}
	for _, p := range (*windows.Tokenprivileges)(unsafe.Pointer(&b[0])).AllPrivileges() {
		if p.Luid != allowed {
			return errors.New("runner token retains a service privilege")
		}
	}
	return nil
}

func ProtectAgentProcess() error {
	level, err := integrity(windows.GetCurrentProcessToken())
	if err != nil {
		return err
	}
	// OWNER RIGHTS prevents implicit owner WRITE_DAC. The mandatory label
	// also denies reads and writes from every lower-integrity process.
	descriptor, err := windows.SecurityDescriptorFromString(fmt.Sprintf("D:P(D;;WDWO;;;OW)(A;;GA;;;SY)(A;;GA;;;BA)S:(ML;;NRNW;;;S-1-16-%d)", level))
	if err != nil {
		return err
	}
	dacl, _, err := descriptor.DACL()
	if err != nil {
		return err
	}
	label, _, err := descriptor.SACL()
	if err != nil {
		return err
	}
	var token windows.Token
	if err = windows.OpenProcessToken(windows.CurrentProcess(), windows.WRITE_DAC|windows.WRITE_OWNER|windows.TOKEN_ADJUST_DEFAULT|windows.TOKEN_QUERY, &token); err != nil {
		return err
	}
	defer token.Close()
	// Protect high-integrity descendants (including the registration shell,
	// PowerShell and Listener) from startup. Their inherited token default
	// DACL grants the service logon SID, which is deny-only in every job.
	if insideService, err := svc.IsWindowsService(); err != nil {
		return err
	} else if insideService {
		groups, err := token.GetTokenGroups()
		if err != nil {
			return err
		}
		var logon string
		for _, g := range groups.AllGroups() {
			if g.Attributes&windows.SE_GROUP_LOGON_ID == windows.SE_GROUP_LOGON_ID {
				logon = g.Sid.String()
				break
			}
		}
		if logon == "" {
			return errors.New("missing service logon SID")
		}
		if err := setObjectDefaults(token, "D:P(D;;WDWO;;;OW)(A;;GA;;;SY)(A;;GA;;;BA)(A;;GA;;;"+logon+")"); err != nil {
			return err
		}
	}
	for _, h := range []windows.Handle{windows.Handle(token), windows.CurrentProcess()} {
		if err := windows.SetSecurityInfo(h, windows.SE_KERNEL_OBJECT, windows.PROTECTED_DACL_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.LABEL_SECURITY_INFORMATION, nil, nil, dacl, label); err != nil {
			return err
		}
	}
	return nil
}

const configScriptName = "config.cmd"

func configCommand(ctx context.Context, script string, args []string) (*exec.Cmd, error) {
	root := filepath.Dir(script)
	// Upstream's batch preamble inserts its own directory into a single-quoted
	// PowerShell literal. Only pass directory spellings safe in both shells.
	if !windowsBatchDirectory.MatchString(root) {
		return nil, errors.New("runner directory contains batch metacharacters")
	}
	if err := config.SystemTrust().CheckPath(script); err != nil {
		return nil, err
	}
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		return nil, err
	}
	args, err = windowsConfigArgs(args, filepath.VolumeName(sys))
	if err != nil {
		return nil, err
	}
	for i, arg := range args {
		if arg == "--work" {
			if err := config.SystemTrust().CheckPath(filepath.Dir(args[i+1])); err != nil {
				return nil, err
			}
			if err := config.SystemTrust().CheckPath(args[i+1]); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
		}
	}
	cmd := exec.CommandContext(ctx, filepath.Join(sys, "cmd.exe"), append([]string{"/d", "/v:off", "/c", `.\config.cmd`}, args...)...)
	return cmd, nil
}

func restrictConfig(cmd *exec.Cmd) (func(), error) {
	if !insideHost() {
		return nil, errors.New("registration requires the runner host")
	}
	// Run only from the verified private configuration tree, which carries
	// the host integrity label. Every script and DLL there was extracted by
	// the host; CI jobs have never had write access.
	h, err := readPrivateDirectory(cmd.Dir)
	if err != nil {
		return nil, err
	}
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	profile := filepath.Join(cmd.Dir, ".agentsmith-config-profile")
	if err := os.MkdirAll(profile, 0700); err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	win, err := windows.GetWindowsDirectory()
	if err != nil {
		windows.CloseHandle(h)
		return nil, err
	}
	ps := filepath.Join(sys, "WindowsPowerShell", "v1.0")
	cmd.Env = []string{"SYSTEMROOT=" + win, "WINDIR=" + win, "SYSTEMDRIVE=" + filepath.VolumeName(win), "COMSPEC=" + filepath.Join(sys, "cmd.exe"), "PATH=" + sys + ";" + ps, "PATHEXT=.COM;.EXE;.BAT;.CMD", "PSModulePath=" + filepath.Join(ps, "Modules"), "USERPROFILE=" + profile, "APPDATA=" + profile, "LOCALAPPDATA=" + profile, "HOME=" + profile, "TEMP=" + profile, "TMP=" + profile}
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW, CmdLine: windows.EscapeArg(cmd.Path) + ` /d /v:off /s /c ""` + filepath.Join(cmd.Dir, configScriptName) + `" ` + strings.Join(cmd.Args[5:], " ") + `"`}
	return func() { windows.CloseHandle(h) }, nil
}

func jobName(root string) *uint16 {
	hash := sha256.Sum256([]byte(strings.ToLower(physicalRoot(root))))
	p, _ := windows.UTF16PtrFromString(fmt.Sprintf(`Global\agentsmith-%x`, hash[:6]))
	return p
}

func newJob(root string) (windows.Handle, error) {
	groups, err := windows.GetCurrentProcessToken().GetTokenGroups()
	if err != nil {
		return 0, err
	}
	var logon string
	for _, g := range groups.AllGroups() {
		if g.Attributes&windows.SE_GROUP_LOGON_ID == windows.SE_GROUP_LOGON_ID {
			logon = g.Sid.String()
			break
		}
	}
	if logon == "" {
		return 0, errors.New("runner host has no logon SID")
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return 0, err
	}
	level, err := integrity(windows.GetCurrentProcessToken())
	if err != nil {
		return 0, err
	}
	sd, err := windows.SecurityDescriptorFromString(fmt.Sprintf("D:P(D;;WDWO;;;OW)(A;;GA;;;SY)(A;;GA;;;%s)(A;;0x4;;;%s)S:(ML;;NW;;;S-1-16-%d)", logon, user.User.Sid.String(), level))
	if err != nil {
		return 0, err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	// Capture ERROR_ALREADY_EXISTS: an existing object might be owned by
	// somebody else or contain a listener from an earlier agent.
	h, _, last := createJob.Call(uintptr(unsafe.Pointer(&sa)), uintptr(unsafe.Pointer(jobName(root))))
	if h == 0 {
		return 0, last
	}
	if last == windows.ERROR_ALREADY_EXISTS {
		windows.CloseHandle(windows.Handle(h))
		return 0, last
	}
	return windows.Handle(h), nil
}

func jobMembers(root string) ([]uintptr, error) {
	h, _, err := openJob.Call(4, 0, uintptr(unsafe.Pointer(jobName(root)))) // JOB_OBJECT_QUERY
	if h == 0 {
		if err == windows.ERROR_FILE_NOT_FOUND {
			return nil, nil
		}
		return nil, err
	}
	defer windows.CloseHandle(windows.Handle(h))
	return membersOfJob(windows.Handle(h))
}

func membersOfJob(h windows.Handle) ([]uintptr, error) {
	// JOBOBJECT_BASIC_PROCESS_ID_LIST begins with two DWORDs.
	var buf struct {
		Assigned, Count uint32
		PIDs            [1024]uintptr
	}
	e := windows.QueryInformationJobObject(windows.Handle(h), 3, uintptr(unsafe.Pointer(&buf)), uint32(unsafe.Sizeof(buf)), nil)
	if e != nil {
		return nil, e
	}
	if buf.Count != buf.Assigned || buf.Count > uint32(len(buf.PIDs)) {
		return nil, errors.New("incomplete runner job process list")
	}
	return buf.PIDs[:buf.Count], nil
}

func wrapperInProcessList(_ context.Context, root string) (bool, error) {
	members, err := jobMembers(root)
	return len(members) > 0, err
}

func startRunner(root string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	token, err := restrictedAccount()
	if err != nil {
		return err
	}
	defer token.Close()
	if err := windows.SetHandleInformation(windows.Handle(token), windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
		return err
	}
	cmd := exec.Command(exe, "runner", "managed-console", root, strconv.FormatUint(uint64(token), 10))
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_CONSOLE, HideWindow: true, AdditionalInheritedHandles: []syscall.Handle{syscall.Handle(token)}}
	ready, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer ready.Close()
	cmd.Stdout = w
	err = cmd.Start()
	w.Close()
	if err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	var ack [1]byte
	if _, err := io.ReadFull(ready, ack[:]); err != nil || ack[0] != 1 {
		return errors.New("managed console could not start runner")
	}
	return nil
}

// The trusted console host holds the job handle across agent upgrades.
// It has its own console; only the child starts a new process group there.
func managedConsole(args []string) error {
	if len(args) != 2 || runnerEUID() == 0 {
		return errors.New("invalid runner console request")
	}
	root := args[0]
	home, err := hostStateHome()
	if err != nil {
		return err
	}
	name := filepath.Base(root)
	if ManagedRoot(home, name) != root {
		return errors.New("invalid managed root")
	}
	cfg, err := config.Load(home)
	if err != nil {
		return err
	}
	if cfg.Draining() || !slices.ContainsFunc(cfg.Managed, func(m config.Managed) bool { return m.Name == name && m.State != config.Removing }) {
		return errors.New("runner no longer eligible")
	}
	raw, err := strconv.ParseUint(args[1], 10, 64)
	token := windows.Token(raw)
	if err != nil {
		return err
	}
	defer token.Close()
	return startWithAccount(root, token)
}

func startWithAccount(root string, token windows.Token) error {
	if !windowsBatchDirectory.MatchString(root) {
		return errors.New("invalid Windows runner directory")
	}
	if err := pinnedWork(root, func(path string) error { return config.SystemTrust().CheckPath(path) }); err != nil {
		return err
	}
	// Ignore console signals in the custodian until it detaches. The flag
	// is process-local (unlike the inheritable NULL Ctrl-C handler).
	if ok, _, e := kernel.NewProc("SetConsoleCtrlHandler").Call(ignoreConsole, 1); ok == 0 {
		return e
	}

	if _, err := managementProcesses(context.Background()); err != nil {
		return err
	}
	if err := validateRunnerToken(token); err != nil {
		return err
	}
	if err := config.SystemTrust().CheckPath(filepath.Join(root, "run.cmd")); err != nil {
		return err
	}
	job, err := newJob(root)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(job)
	script, err := os.Executable()
	if err != nil {
		return err
	}
	attrs, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		return err
	}
	defer attrs.Delete()
	// PROC_THREAD_ATTRIBUTE_JOB_LIST atomically assigns the listener before
	// its first instruction. No kill-on-close or resource limits are applied.
	if err = attrs.Update(0x2000d, unsafe.Pointer(&job), unsafe.Sizeof(job)); err != nil {
		return err
	}
	si := windows.StartupInfoEx{ProcThreadAttributeList: attrs.List()}
	si.Cb = uint32(unsafe.Sizeof(si))
	profile, err := token.Environ(false)
	if err != nil {
		return err
	}
	env := allowedRunnerEnv(profile)
	slices.SortFunc(env, func(a, b string) int { return strings.Compare(strings.ToUpper(a), strings.ToUpper(b)) })
	block := utf16.Encode([]rune(strings.Join(env, "\x00") + "\x00\x00"))
	app, err := windows.UTF16PtrFromString(script)
	if err != nil {
		return err
	}
	dir, err := windows.UTF16PtrFromString(root)
	if err != nil {
		return err
	}
	cmd, err := windows.UTF16PtrFromString(windows.ComposeCommandLine([]string{script, "runner", "launch"}))
	if err != nil {
		return err
	}
	var pi windows.ProcessInformation
	if err := windows.CreateProcessAsUser(token, app, cmd, nil, nil, false, windows.CREATE_NEW_PROCESS_GROUP|windows.EXTENDED_STARTUPINFO_PRESENT|windows.CREATE_UNICODE_ENVIRONMENT, &block[0], dir, &si.StartupInfo, &pi); err != nil {
		return err
	}
	// From here the child can accept work. Even a failed PID publication
	// must keep the name live and must never terminate the runner.
	defer func() {
		os.Stdout.Close()
		for {
			members, err := membersOfJob(job)
			if err == nil && len(members) == 0 {
				return
			}
			time.Sleep(time.Second)
		}
	}()
	_, _, _ = kernel.NewProc("FreeConsole").Call()
	defer windows.CloseHandle(pi.Process)
	defer windows.CloseHandle(pi.Thread)
	start, err := created(pi.Process)
	if err != nil {
		return err
	}
	record, err := os.CreateTemp(root, ".agentsmith-pid-*")
	if err != nil {
		return err
	}
	defer os.Remove(record.Name())
	err = json.NewEncoder(record).Encode(wrapperPID{PID: int(pi.ProcessId), Start: start})
	if err = errors.Join(err, record.Close()); err != nil {
		return err
	}
	if err := os.Rename(record.Name(), filepath.Join(root, pidFile)); err != nil {
		return err
	}
	// The host stays alive even if the requesting agent has gone away.
	_, _ = os.Stdout.Write([]byte{1})
	return nil
}

func created(h windows.Handle) (int64, error) {
	var start, exit, k, u windows.Filetime
	err := windows.GetProcessTimes(h, &start, &exit, &k, &u)
	return int64(start.HighDateTime)<<32 | int64(start.LowDateTime), err
}
func kernelProcess(pid int) (processIdentity, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return processIdentity{}, err
	}
	defer windows.CloseHandle(h)
	start, err := created(h)
	return processIdentity{start: start}, err
}
func cwdIs(int, string) bool { return true } // verifyWrapper checks the actual executable image.
func verifyWrapper(_ context.Context, root string, rec wrapperPID) (bool, error) {
	members, err := jobMembers(root)
	if err != nil || !slices.Contains(members, uintptr(rec.PID)) {
		return false, err
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(rec.PID))
	if err != nil {
		return false, err
	}
	defer windows.CloseHandle(h)
	return matchesListener(h, root, rec)
}
func matchesListener(h windows.Handle, root string, rec wrapperPID) (bool, error) {
	start, err := created(h)
	if err != nil || start != rec.Start {
		return false, err
	}
	buf := make([]uint16, 32768)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &n); err != nil {
		return false, err
	}
	exe, err := os.Executable()
	if err != nil {
		return false, err
	}
	return strings.EqualFold(windows.UTF16ToString(buf[:n]), exe), nil
}

func signalIdle(root string, rec wrapperPID) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "runner", "console-break", root, strconv.Itoa(rec.PID), strconv.FormatInt(rec.Start, 10))
	t, err := restrictedAccount()
	if err != nil {
		return err
	}
	defer t.Close()
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS, Token: syscall.Token(t), NoInheritHandles: true}
	return cmd.Run()
}

func consoleBreak(args []string) error {
	if len(args) != 3 || runnerEUID() == 0 {
		return errors.New("invalid managed console stop")
	}
	root := args[0]
	if err := config.SystemTrust().CheckPath(root); err != nil {
		return err
	}
	pid, err := strconv.Atoi(args[1])
	if err != nil || pid <= 1 {
		return errors.New("invalid listener pid")
	}
	start, err := strconv.ParseInt(args[2], 10, 64)
	if err != nil {
		return err
	}
	rec := wrapperPID{PID: pid, Start: start}
	saved, err := readWrapper(root)
	if err != nil || saved != rec {
		return errors.New("runner record changed")
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	ok, err := matchesListener(h, root, rec)
	if err != nil || !ok {
		return errors.New("runner identity changed")
	}
	if ok, _, err := kernel.NewProc("AttachConsole").Call(uintptr(pid)); ok == 0 {
		return err
	}
	processes, err := managementProcesses(context.Background())
	if err != nil {
		return err
	}
	for _, p := range processes {
		if p.Worker && strings.EqualFold(physicalRoot(root), physicalRoot(p.Root)) {
			return ErrRunnerBusy
		}
	}
	// Hold the process handle across delivery so the PID cannot be reused.
	// A worker or any other descendant in the job prevents delivery.
	members, err := jobMembers(root)
	if err != nil {
		return err
	}
	if !slices.Contains(members, uintptr(pid)) {
		return errors.New("runner left job")
	}
	for _, member := range members {
		if member == uintptr(pid) {
			continue
		}
		other, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(member))
		if err != nil {
			return err
		}
		var buf [32768]uint16
		n := uint32(len(buf))
		err = windows.QueryFullProcessImageName(other, 0, &buf[0], &n)
		windows.CloseHandle(other)
		if err != nil {
			return err
		}
		img := windows.UTF16ToString(buf[:n])
		sys, err := windows.GetSystemDirectory()
		if err != nil {
			return err
		}
		if !strings.EqualFold(img, filepath.Join(sys, "cmd.exe")) && !strings.EqualFold(img, filepath.Join(root, configEntry)) {
			return ErrRunnerBusy
		}
	}
	return windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(pid))
}

func stopWrapperAfter(ctx context.Context, root string, grace time.Duration) error {
	members, err := jobMembers(root)
	if err != nil || len(members) == 0 {
		return err
	}
	rec, err := readWrapper(root)
	if err != nil {
		return err
	}
	if err := signalIdle(root, rec); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, grace)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		members, err := jobMembers(root)
		if err != nil || len(members) == 0 {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.New("runner did not stop before deadline")
		case <-ticker.C:
		}
	}
}

func openRunnerFile(path string, flags int, _ os.FileMode) (*os.File, error) {
	access := uint32(windows.GENERIC_READ)
	disposition := uint32(windows.OPEN_EXISTING)
	if flags&os.O_APPEND != 0 {
		access = windows.FILE_APPEND_DATA
		disposition = windows.OPEN_ALWAYS
	}
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(ptr, access|windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, disposition, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil || info.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		windows.CloseHandle(h)
		return nil, errors.New("invalid managed runner file")
	}
	return os.NewFile(uintptr(h), path), nil
}

// launchRunner is the first process in the new console group, already at
// job integrity. New groups initially ignore Ctrl-C. Reset that flag before
// starting cmd.exe; our own handler does not propagate to its children.
func launchRunner() error {
	root, err := os.Getwd()
	if err != nil {
		return err
	}
	if !windowsBatchDirectory.MatchString(root) {
		return errors.New("invalid runner directory")
	}
	if il, err := integrity(windows.GetCurrentProcessToken()); err != nil || il != 0x2000 || runnerEUID() == 0 {
		return errors.New("launcher requires a Medium-integrity runner token")
	}
	if ok, _, e := kernel.NewProc("SetConsoleCtrlHandler").Call(0, 0); ok == 0 {
		return e
	}
	if ok, _, e := kernel.NewProc("SetConsoleCtrlHandler").Call(ignoreConsole, 1); ok == 0 {
		return e
	}
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	cmd := exec.Command(filepath.Join(sys, "cmd.exe"))
	cmd.SysProcAttr = &syscall.SysProcAttr{NoInheritHandles: true, CmdLine: windows.EscapeArg(cmd.Path) + ` /d /v:off /s /c ""` + filepath.Join(root, "run.cmd") + `" >>agentsmith-run.log 2>&1"`}
	return cmd.Run()
}
