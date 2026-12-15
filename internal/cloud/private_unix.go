//go:build !windows

package cloud

import (
	"os"
	"runtime"
	"syscall"

	account "github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/cloudpath"
)

func trustedParent(path string) bool { return cloudpath.Parents(path) }

func privateObject(path string, st os.FileInfo) bool {
	info, ok := st.Sys().(*syscall.Stat_t)
	return ok && info.Uid == uint32(os.Geteuid()) && (st.IsDir() || st.Mode().IsRegular() && info.Nlink == 1) &&
		st.Mode()&(0077|os.ModeSetuid|os.ModeSetgid|os.ModeSticky) == 0 &&
		(runtime.GOOS != "darwin" || account.SystemTrust().CheckInfo(path, st) == nil)
}
