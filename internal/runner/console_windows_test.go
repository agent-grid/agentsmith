//go:build windows

package runner

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// Each console owner creates a group in its own hidden console, just as the
// managed console does. Only the short-lived sender attaches to that console.
func TestConsoleBreakDelivery(t *testing.T) {
	const test = "-test.run=^TestConsoleBreakDelivery$"
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := func(role, marker string, flags uint32) *exec.Cmd {
		cmd := exec.CommandContext(ctx, exe, test)
		cmd.Env = append(os.Environ(), "M2_CONSOLE_ROLE="+role, "M2_CONSOLE_MARKER="+marker)
		cmd.Stderr = os.Stderr
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: flags}
		return cmd
	}
	marker := os.Getenv("M2_CONSOLE_MARKER")
	switch os.Getenv("M2_CONSOLE_ROLE") {
	case "owner":
		cmd := command("group", marker, windows.CREATE_NEW_PROCESS_GROUP)
		cmd.Stdout = os.Stdout
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
		return
	case "group":
		events := make(chan uint32, 1)
		handler := syscall.NewCallback(func(event uint32) uintptr {
			select {
			case events <- event:
			default:
			}
			return 1
		})
		if ok, _, err := kernel.NewProc("SetConsoleCtrlHandler").Call(handler, 1); ok == 0 {
			t.Fatal(err)
		}
		fmt.Println(os.Getpid()) // announce readiness after registration
		select {
		case event := <-events:
			if event != windows.CTRL_BREAK_EVENT {
				t.Fatalf("unexpected console control event %d", event)
			}
			if err := os.WriteFile(marker, []byte("break"), 0600); err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for console break")
		}
		return
	case "sender":
		pid, err := strconv.ParseUint(os.Getenv("M2_CONSOLE_PID"), 10, 32)
		if err != nil {
			t.Fatal(err)
		}
		if err := signalConsoleGroup(uint32(pid), func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		return
	}

	type fixture struct {
		cmd    *exec.Cmd
		pid    int
		marker string
	}
	dir := t.TempDir()
	var groups []fixture
	for _, name := range []string{"first", "second"} {
		marker := filepath.Join(dir, name)
		cmd := command("owner", marker, windows.CREATE_NEW_CONSOLE)
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		})
		reader := bufio.NewScanner(out)
		if !reader.Scan() {
			t.Fatalf("%s group did not become ready: %v", name, reader.Err())
		}
		pid, err := strconv.Atoi(reader.Text())
		if err != nil || pid <= 1 {
			t.Fatalf("invalid %s group announcement %q", name, reader.Text())
		}
		groups = append(groups, fixture{cmd, pid, marker})
	}
	for _, group := range groups {
		// The second group must still be waiting after the first one exited.
		if _, err := os.Stat(group.marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("group received an unsolicited control event or marker is unreadable: %v", err)
		}
		cmd := command("sender", "", windows.DETACHED_PROCESS)
		cmd.Env = append(cmd.Env, "M2_CONSOLE_PID="+strconv.Itoa(group.pid))
		if err := cmd.Run(); err != nil {
			t.Fatal(err)
		}
		if err := group.cmd.Wait(); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(group.marker); err != nil || string(got) != "break" {
			t.Fatalf("group did not acknowledge the break: %v", err)
		}
	}
}
