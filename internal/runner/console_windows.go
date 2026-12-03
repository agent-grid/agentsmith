package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/agent-grid/agentsmith/internal/agent/config"

	"golang.org/x/sys/windows"
)

func signalIdle(root string, rec wrapperPID) error {
	saved, err := readWrapper(root)
	if err != nil || rec != saved {
		return errors.New("runner record changed")
	}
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
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	ok, err := matchesListener(h, root, rec)
	if err != nil || !ok {
		return errors.New("runner identity changed")
	}
	return signalConsoleGroup(uint32(pid), func() error { return verifyIdleGroup(root, pid) })
}

// The caller holds the verified target process open until delivery completes.
// Attach in the detached sender, then make the final idle check before signalling.
func signalConsoleGroup(pid uint32, verifyIdle func() error) error {
	if pid <= 1 {
		return errors.New("invalid console group")
	}
	if ok, _, err := kernel.NewProc("AttachConsole").Call(uintptr(pid)); ok == 0 {
		return err
	}
	if err := verifyIdle(); err != nil {
		return err
	}
	return windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, pid)
}

func verifyIdleGroup(root string, pid int) error {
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
	return nil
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
	// Select the upstream batch launcher by default. The VM can compare
	// direct Listener behavior using the same console, token and Job Object.
	const useBatchLauncher = true
	entry := `"` + filepath.Join(root, configEntry) + `" run`
	if useBatchLauncher {
		entry = `"` + filepath.Join(root, "run.cmd") + `"`
	}
	cmd := exec.Command(filepath.Join(sys, "cmd.exe"))
	cmd.SysProcAttr = &syscall.SysProcAttr{NoInheritHandles: true, CmdLine: windows.EscapeArg(cmd.Path) + ` /d /v:off /s /c "` + entry + ` >>agentsmith-run.log 2>&1"`}
	return cmd.Run()
}
