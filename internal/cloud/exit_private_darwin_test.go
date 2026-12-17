package cloud

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/agent-grid/agentsmith/internal/cloudpath"
)

func TestHistoryInheritedACL(t *testing.T) {
	src, out := historyFiles(t, historyEmpty)
	dir := filepath.Dir(out)
	if exec.CommandContext(t.Context(), "/bin/chmod", "+a", "group:everyone allow read,file_inherit,only_inherit", dir).Run() != nil {
		t.Fatal("cannot set fixture ACL")
	}
	t.Cleanup(func() { _ = exec.Command("/bin/chmod", "-N", dir).Run() })

	// Exercise the file check independently of the directory check. An
	// inherited read grant must stop the writer while the stage is empty.
	f, err := os.CreateTemp(dir, "stage-")
	if err != nil {
		t.Fatal("fixture file")
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Mode().Perm() != 0600 || cloudpath.PrivateACL(f.Name()) {
		t.Fatal("expected a 0600 file with an inherited ACL")
	}
	if writeHistoryStage(f, st, "sample") {
		t.Fatal("accepted inherited ACL")
	}
	if info, err := f.Stat(); err != nil || info.Size() != 0 {
		t.Fatal("wrote bytes before rejecting ACL")
	}
	if history([]string{"--file", src, "--out", out}) == nil {
		t.Fatal("accepted private directory with extended ACL")
	}
	if _, err := os.Lstat(out); !os.IsNotExist(err) {
		t.Fatal("published report")
	}
}
