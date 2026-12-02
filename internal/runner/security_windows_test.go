//go:build windows

package runner

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The child hardens its real process and primary token. Hold an ordinary
// query handle across hardening to test the token DACL independently of the
// process DACL. Running as the same non-admin is stricter than a different SID.
func TestAgentProcessAndTokenDenyJobAccess(t *testing.T) {
	if os.Getenv("AGENTSMITH_TEST_PROTECT_CHILD") == "1" {
		fmt.Println("started")
		input := bufio.NewReader(os.Stdin)
		if _, err := input.ReadByte(); err != nil {
			t.Fatal(err)
		}
		if err := ProtectAgentProcess(); err != nil {
			t.Fatal(err)
		}
		fmt.Println("protected")
		_, _ = input.ReadByte()
		return
	}
	if runnerEUID() == 0 {
		t.Skip("requires a non-administrator job account")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestAgentProcessAndTokenDenyJobAccess$")
	cmd.Env = append(os.Environ(), "AGENTSMITH_TEST_PROTECT_CHILD=1")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		in.Close()
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	}()
	r := bufio.NewScanner(out)
	if !r.Scan() || r.Text() != "started" {
		t.Fatal("child setup failed")
	}
	pid := uint32(cmd.Process.Pid)
	before, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(before)
	if _, err := in.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if !r.Scan() || r.Text() != "protected" {
		t.Fatal("child did not secure its process and token")
	}
	for _, access := range []uint32{windows.PROCESS_VM_WRITE, windows.PROCESS_DUP_HANDLE, windows.PROCESS_CREATE_THREAD, windows.PROCESS_QUERY_LIMITED_INFORMATION} {
		h, err := windows.OpenProcess(access, false, pid)
		if err == nil {
			windows.CloseHandle(h)
		}
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			t.Errorf("OpenProcess(%x) = %v", access, err)
		}
	}
	var token windows.Token
	err = windows.OpenProcessToken(before, windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY, &token)
	if err == nil {
		token.Close()
	}
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Errorf("OpenProcessToken = %v", err)
	}
}
func TestDefaultJobDoesNotKillOnClose(t *testing.T) {
	root := t.TempDir()
	h, err := newJob(root)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	var limit windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	if err := windows.QueryInformationJobObject(h, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limit)), uint32(unsafe.Sizeof(limit)), nil); err != nil {
		t.Fatal(err)
	}
	if limit.BasicLimitInformation.LimitFlags&windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE != 0 {
		t.Fatal("job kills on close")
	}
}
