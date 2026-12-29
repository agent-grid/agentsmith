//go:build !windows

package cloud

import (
	"os"
	"path/filepath"
	"testing"
)

func TestHistoryPrivateDirectory(t *testing.T) {
	src, out := historyFiles(t, historyEmpty)
	parent := filepath.Dir(out)
	dir := filepath.Join(parent, "reports")
	if os.Mkdir(dir, 0700) != nil {
		t.Fatal("fixture directory")
	}
	link := filepath.Join(parent, "link")
	if os.Symlink(dir, link) != nil {
		t.Fatal("fixture symlink")
	}
	for _, tc := range []struct {
		name, dst      string
		ancestor, mode os.FileMode
	}{
		{"readable directory", dir, 0700, 0755},
		{"writable ancestor", dir, 0770, 0700},
		{"redirected directory", link, 0700, 0700},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if os.Chmod(parent, tc.ancestor) != nil || os.Chmod(dir, tc.mode) != nil {
				t.Fatal("fixture mode")
			}
			dst := filepath.Join(tc.dst, "report.html")
			if history([]string{"--file", src, "--out", dst}) == nil {
				t.Fatal("accepted unsafe directory")
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 0 {
				t.Fatal("left output after refusal")
			}
		})
	}
}

func TestHistoryStagePrivacy(t *testing.T) {
	for _, action := range []string{"hard link", "replacement", "restrictive umask"} {
		t.Run(action, func(t *testing.T) {
			dir := t.TempDir()
			f, err := os.CreateTemp(dir, "stage-")
			if err != nil {
				t.Fatal("fixture file")
			}
			defer f.Close()
			st, err := f.Stat()
			if err != nil {
				t.Fatal("fixture metadata")
			}
			switch action {
			case "hard link":
				err = os.Link(f.Name(), filepath.Join(dir, "other"))
			case "replacement":
				if err = os.Rename(f.Name(), filepath.Join(dir, "other")); err == nil {
					err = os.WriteFile(f.Name(), nil, 0600)
				}
			case "restrictive umask":
				// Simulate missing owner bits without changing process state.
				err = f.Chmod(0000)
			}
			if err != nil {
				t.Fatal("cannot set up stage")
			}
			ok := writeHistoryStage(f, st, "sample")
			info, err := f.Stat()
			if action == "restrictive umask" {
				if !ok || err != nil || info.Mode().Perm() != 0600 || info.Size() != 7 {
					t.Fatal("expected complete 0600 stage")
				}
			} else if ok || err != nil || info.Size() != 0 {
				t.Fatal("wrote to an unsafe stage")
			}
			removeHistoryStage(f.Name(), st)
			_, err = os.Lstat(f.Name())
			if action == "replacement" {
				if err != nil {
					t.Fatal("removed replacement")
				}
			} else if !os.IsNotExist(err) {
				t.Fatal("left staging file")
			}
		})
	}
}
