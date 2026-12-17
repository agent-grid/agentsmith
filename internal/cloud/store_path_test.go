package cloud

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCloudStoreRefusesLinks(t *testing.T) {
	for _, suffix := range []string{"", "-shm", "-wal", "-journal"} {
		t.Run("linked"+suffix, func(t *testing.T) {
			root := t.TempDir()
			if err := os.Chmod(root, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, "control.db")
			other := filepath.Join(root, "unrelated")
			if suffix != "" {
				if err := os.WriteFile(path, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(other, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(other, path+suffix); err != nil {
				t.Fatal(err)
			}
			if db, err := database(t.Context(), path, "CREATE TABLE users(id)"); err == nil {
				db.Close()
				t.Fatal("accepted linked file")
			}
			if st, err := os.Stat(other); err != nil || st.Size() != 0 {
				t.Fatal("modified another file")
			}
		})
	}
}

func TestCloudStoreRefusesRedirection(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "control.db")
	other := filepath.Join(root, "missing")
	if err := os.Symlink(other, path); err != nil {
		t.Skip("symbolic links unavailable")
	}
	if db, err := database(t.Context(), path, "CREATE TABLE users(id)"); err == nil {
		db.Close()
		t.Fatal("accepted symbolic link")
	}
	if _, err := os.Lstat(other); !os.IsNotExist(err) {
		t.Fatal("created redirected file")
	}
}

func TestCloudStoreOrphanJournal(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "control.db")
	if err := os.WriteFile(path+"-wal", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if db, err := database(t.Context(), path, "CREATE TABLE users(id)"); err == nil {
		db.Close()
		t.Fatal("adopted orphan WAL")
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("created new database over old journal")
	}
}
