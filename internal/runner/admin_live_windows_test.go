package runner

import (
	"flag"
	"os"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// These opt-in helpers are run only while the Windows test-machine lock is
// held. Ordinary tests never open the installed service's pipe.
var liveAdmin = flag.Bool("admin-pipe-live", false, "test the installed admin pipe with a changed writer token")
var squatAdmin = flag.Bool("admin-pipe-squatter", false, "hold the admin pipe name for 45 seconds")

func TestAdminLiveChangedWriter(t *testing.T) {
	if !*liveAdmin {
		t.Skip("requires installed service and elevated Windows session")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	linked, err := windows.GetCurrentProcessToken().GetLinkedToken()
	if err != nil {
		t.Fatal(err)
	}
	defer linked.Close()
	var writer windows.Token
	if err := windows.DuplicateTokenEx(linked, windows.TOKEN_QUERY|windows.TOKEN_IMPERSONATE, nil, windows.SecurityImpersonation, windows.TokenImpersonation, &writer); err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	pipe, err := windows.CreateFile(windows.StringToUTF16Ptr(adminPipeName), windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING, windows.SECURITY_SQOS_PRESENT|windows.SECURITY_IDENTIFICATION|windows.SECURITY_CONTEXT_TRACKING, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(pipe)
	mode := uint32(windows.PIPE_READMODE_MESSAGE | windows.PIPE_NOWAIT)
	if err := windows.SetNamedPipeHandleState(pipe, &mode, nil, nil); err != nil {
		t.Fatal(err)
	}
	conn := &pipeConn{handle: pipe, deadline: time.Now().Add(5 * time.Second)}
	if err := writeLine(conn, adminHello{Type: "hello"}); err != nil {
		t.Fatal(err)
	}
	line, err := readLine(conn, maxAdminRequest)
	var ready adminReady
	if err != nil || decodeAdmin(line, &ready) != nil || ready.Type != "ready" {
		t.Fatal("no ready", err)
	}
	// Dynamic tracking makes the operation's writer differ from hello's.
	set := windows.NewLazySystemDLL("advapi32.dll").NewProc("SetThreadToken")
	ok, _, err := set.Call(0, uintptr(writer))
	if ok == 0 {
		t.Fatal(err)
	}
	writeErr := writeLine(conn, adminRequest{Op: adminList, Challenge: ready.Challenge})
	if windows.RevertToSelf() != nil {
		// Never let testing recover this thread into its worker pool.
		os.Exit(1)
	}
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	if _, err := readLine(conn, maxAdminReply); err == nil {
		t.Fatal("changed writer received a result")
	}
}

func TestAdminLiveSquatter(t *testing.T) {
	if !*squatAdmin {
		t.Skip("requires stopped service and test-machine lock")
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(D;;GA;;;NU)(A;;GA;;;SY)(A;;GA;;;BA)S:(ML;;NWNR;;;HI)")
	if err != nil {
		t.Fatal(err)
	}
	sa := &windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	pipe, err := createAdminPipe(sa)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(pipe)
	t.Log("squatter ready; holding for 45 seconds")
	time.Sleep(45 * time.Second)
}
