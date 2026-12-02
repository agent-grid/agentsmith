package runner

import (
	"context"
	"encoding/json"
	"errors"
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
	work, err := pinClaimedWork(root)
	if err != nil {
		return err
	}
	defer work.Close()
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
	path := wrapperRecordPath(root)
	record, err := os.CreateTemp(filepath.Dir(path), ".agentsmith-pid-*")
	if err != nil {
		return err
	}
	defer os.Remove(record.Name())
	err = json.NewEncoder(record).Encode(wrapperPID{PID: int(pi.ProcessId), Start: start})
	if err = errors.Join(err, record.Close()); err != nil {
		return err
	}
	if err := os.Rename(record.Name(), path); err != nil {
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
	if err := windows.GetFileInformationByHandle(h, &info); err != nil || info.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 || info.NumberOfLinks != 1 {
		windows.CloseHandle(h)
		return nil, errors.New("invalid managed runner file")
	}
	return os.NewFile(uintptr(h), path), nil
}

func wrapperRecordPath(root string) string { return configRoot(root) + ".pid" }
func unregisterMarker(root string) string  { return configRoot(root) + ".unregistered" }
