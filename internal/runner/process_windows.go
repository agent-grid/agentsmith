package runner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/agent-grid/agentsmith/internal/agent/config"

	"golang.org/x/sys/windows"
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
)

const configEntry = `bin\Runner.Listener.exe`

var kernel = windows.NewLazySystemDLL("kernel32.dll")
var openJob = kernel.NewProc("OpenJobObjectW")
var createJob = kernel.NewProc("CreateJobObjectW")
var restrictToken = windows.NewLazySystemDLL("advapi32.dll").NewProc("CreateRestrictedToken")

// runnerEUID maps any privileged or indeterminate token to the keeper's root
// refusal. Group enumeration includes UAC's deny-only Administrators SID.
func runnerEUID() int {
	t := windows.GetCurrentProcessToken()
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

func restrictedToken() (windows.Token, error) {
	if runnerEUID() == 0 {
		return 0, errors.New("managed runners require an unprivileged account")
	}
	sid, err := windows.CreateWellKnownSid(windows.WinServiceSid)
	if err != nil {
		return 0, err
	}
	group := windows.SIDAndAttributes{Sid: sid}
	var token windows.Token
	var original windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY, &original); err != nil {
		return 0, err
	}
	defer original.Close()
	ok, _, err := restrictToken.Call(uintptr(original), 1, 1, uintptr(unsafe.Pointer(&group)), 0, 0, 0, 0, uintptr(unsafe.Pointer(&token)))
	if ok == 0 {
		return 0, err
	}
	return token, nil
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
	t, err := restrictedToken()
	if err != nil {
		return nil, err
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Token: syscall.Token(t)}
	return func() { t.Close() }, nil
}

func jobName(root string) *uint16 {
	hash := sha256.Sum256([]byte(strings.ToLower(physicalRoot(root))))
	p, _ := windows.UTF16PtrFromString(fmt.Sprintf(`Global\agentsmith-%x`, hash[:6]))
	return p
}

func newJob(root string) (windows.Handle, error) {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return 0, err
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;GA;;;" + u.User.Sid.String() + ")")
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
	script := filepath.Join(root, configEntry)
	if err := config.SystemTrust().CheckPath(script); err != nil {
		return err
	}
	token, err := restrictedToken()
	if err != nil {
		return err
	}
	defer token.Close()
	job, err := newJob(root)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(job)
	output, err := openRunnerFile(filepath.Join(root, "agentsmith-run.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer output.Close()
	input, err := os.Open(os.DevNull)
	if err != nil {
		return err
	}
	defer input.Close()
	var handles [2]windows.Handle
	for i, f := range []*os.File{input, output} {
		if err := windows.DuplicateHandle(windows.CurrentProcess(), windows.Handle(f.Fd()), windows.CurrentProcess(), &handles[i], 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
			return err
		}
		defer windows.CloseHandle(handles[i])
	}
	attrs, err := windows.NewProcThreadAttributeList(2)
	if err != nil {
		return err
	}
	defer attrs.Delete()
	// PROC_THREAD_ATTRIBUTE_JOB_LIST atomically assigns the listener before
	// its first instruction. No kill-on-close or resource limits are applied.
	if err = attrs.Update(0x2000d, unsafe.Pointer(&job), unsafe.Sizeof(job)); err != nil {
		return err
	}
	if err = attrs.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&handles[0]), unsafe.Sizeof(handles)); err != nil {
		return err
	}
	si := windows.StartupInfoEx{ProcThreadAttributeList: attrs.List()}
	si.Cb = uint32(unsafe.Sizeof(si))
	si.Flags = windows.STARTF_USESTDHANDLES
	si.StdInput = handles[0]
	si.StdOutput = handles[1]
	si.StdErr = handles[1]
	// A service may have no console. Allocate one before starting a group:
	// CREATE_NEW_CONSOLE on the listener would ignore CREATE_NEW_PROCESS_GROUP.
	var attached [1]uint32
	if n, _, _ := kernel.NewProc("GetConsoleProcessList").Call(uintptr(unsafe.Pointer(&attached[0])), 1); n == 0 {
		if ok, _, e := kernel.NewProc("AllocConsole").Call(); ok == 0 {
			return e
		}
	}
	env := runnerEnv()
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
	cmd, err := windows.UTF16PtrFromString(windows.ComposeCommandLine([]string{script, "run"}))
	if err != nil {
		return err
	}
	var pi windows.ProcessInformation
	if err := windows.CreateProcessAsUser(token, app, cmd, nil, nil, true, windows.CREATE_NEW_PROCESS_GROUP|windows.EXTENDED_STARTUPINFO_PRESENT|windows.CREATE_UNICODE_ENVIRONMENT, &block[0], dir, &si.StartupInfo, &pi); err != nil {
		return err
	}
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
	return os.Rename(record.Name(), filepath.Join(root, pidFile))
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
	return strings.EqualFold(windows.UTF16ToString(buf[:n]), filepath.Join(root, configEntry)), nil
}

func signalIdle(root string, rec wrapperPID) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "runner", "console-break", root, strconv.Itoa(rec.PID), strconv.FormatInt(rec.Start, 10))
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS}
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
	// Hold the process handle across delivery so the PID cannot be reused.
	// A worker or any other descendant in the job prevents delivery.
	members, err := jobMembers(root)
	if err != nil {
		return err
	}
	if len(members) != 1 || members[0] != uintptr(pid) {
		return ErrRunnerBusy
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
