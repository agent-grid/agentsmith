package cloud

import (
	"os"

	"github.com/agent-grid/agentsmith/internal/cloudpath"
	"github.com/agent-grid/agentsmith/internal/platform"

	"golang.org/x/sys/windows"
)

// Serving and offline operations require POSIX storage. Tests also exercise
// the database layer on Windows. Reject redirected and multiply linked files.
func trustedParent(path string) bool { return cloudpath.Parents(path) }

func privateObject(path string, st os.FileInfo) bool {
	if st.IsDir() {
		return true
	}
	if !st.Mode().IsRegular() {
		return false
	}
	f, err := platform.OpenNoFollow(path, os.O_RDONLY, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	var attrs windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &attrs) != nil || attrs.NumberOfLinks != 1 {
		return false
	}
	info, err := f.Stat()
	return err == nil && os.SameFile(info, st)
}
