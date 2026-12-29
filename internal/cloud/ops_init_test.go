package cloud

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestInterruptedFirstOpen(t *testing.T) {
	for _, kind := range []string{"control", "directory", "fleet"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			if os.Chmod(dir, 0700) != nil {
				t.Fatal("private directory")
			}
			path := filepath.Join(dir, "control.db")
			var id, owner string
			if kind == "fleet" {
				f := newTeamTest(t)
				u := f.signup(t)
				id, owner = u.wid, u.id
				dir = f.Config.DataDir
				path = fleetDBPath(dir, id)
				if f.DB.Close() != nil {
					t.Fatal("close control")
				}
			}
			if kind == "directory" && os.Mkdir(filepath.Join(dir, "fleets"), 0700) != nil {
				t.Fatal("private fleets")
			}
			if os.WriteFile(path+".init", nil, 0600) != nil {
				t.Fatal("interrupt creation")
			}
			for range 2 {
				db, err := openControl(t.Context(), dir)
				if err != nil {
					t.Fatal("restart refused first initialization")
				}
				if db.Close() != nil {
					t.Fatal("close restarted control")
				}
				if _, err := os.Lstat(path + ".init"); !os.IsNotExist(err) {
					t.Fatal("abandoned initialization")
				}
				if kind == "fleet" {
					if err := inspectSource(path, func(db *sql.DB) error { return checkBinding(t.Context(), db, id, owner) }); err != nil {
						t.Fatal("missing fleet binding")
					}
				}
			}
		})
	}
}

func TestInterruptedFirstOpenConflicts(t *testing.T) {
	for _, kind := range []string{"control", "fleet"} {
		for _, suffix := range []string{"-wal", "-shm", "-journal", ".init-wal", ".init-shm", ".init-journal", "unknown", "main"} {
			t.Run(kind+suffix, func(t *testing.T) {
				dir := t.TempDir()
				if os.Chmod(dir, 0700) != nil {
					t.Fatal("private directory")
				}
				path := filepath.Join(dir, "control.db")
				if kind == "fleet" || suffix == "main" {
					f := newTeamTest(t)
					u := f.signup(t)
					dir = f.Config.DataDir
					path = filepath.Join(dir, "control.db")
					if kind == "fleet" {
						path = fleetDBPath(dir, u.wid)
						if suffix == "main" {
							seedStoredFleet(t, f.Server, u.wid)
						}
					}
					if f.DB.Close() != nil {
						t.Fatal("close fixture")
					}
				}
				if os.WriteFile(path+".init", nil, 0600) != nil {
					t.Fatal("create marker")
				}
				conflict := suffix
				if conflict == "unknown" {
					conflict = ".init"
				}
				if conflict != "main" && os.WriteFile(path+conflict, []byte("unrecognized"), 0600) != nil {
					t.Fatal("create conflict")
				}
				intact := recoveryFiles(t, dir)
				for range 2 {
					if db, err := openControl(t.Context(), dir); err == nil {
						db.Close()
						t.Fatal("adopted conflicting initialization")
					}
					intact()
				}
			})
		}
	}
}

func TestInterruptedImagePrefix(t *testing.T) {
	for _, kind := range []string{"control", "fleet"} {
		for _, extent := range []string{"partial", "complete", "altered"} {
			t.Run(kind+extent, func(t *testing.T) {
				dir := t.TempDir()
				if os.Chmod(dir, 0700) != nil {
					t.Fatal("private directory")
				}
				path, schema := filepath.Join(dir, "control.db"), controlSchema
				if kind == "fleet" {
					f := newTeamTest(t)
					u := f.signup(t)
					dir = f.Config.DataDir
					path, schema = fleetDBPath(dir, u.wid), boundSchema(u.wid, u.id)
					if f.DB.Close() != nil {
						t.Fatal("close fixture")
					}
				}
				image, err := initialImage(t.Context(), schema)
				if err != nil || len(image) == 0 {
					t.Fatal("generate image")
				}
				switch extent {
				case "partial":
					image = image[:len(image)/2]
				case "altered":
					image[len(image)-1] ^= 1
				}
				if os.WriteFile(path+".init", image, 0600) != nil {
					t.Fatal("interrupt publication")
				}
				intact := recoveryFiles(t, dir)
				for range 2 {
					db, err := openControl(t.Context(), dir)
					if extent == "altered" {
						if err == nil {
							db.Close()
							t.Fatal("overwrote unknown data")
						}
						intact()
						continue
					}
					if err != nil || db.Close() != nil {
						t.Fatal("restart refused generated image")
					}
					if _, err := inspectStorage(t.Context(), dir, false); err != nil {
						t.Fatal("invalid resumed image")
					}
				}
			})
		}
	}
}
