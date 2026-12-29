package cloud

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func TestStorageOwnerProof(t *testing.T) {
	for _, damage := range []string{"missing", "empty", "wrongUser", "duplicate", "sharedSubject", "invalidProvider"} {
		t.Run(damage, func(t *testing.T) {
			f := newTeamTest(t)
			owner, other := f.signup(t), f.signup(t)
			opsExec(t, f.DB, "DROP INDEX team_audit_creation")
			switch damage {
			case "missing":
				opsExec(t, f.DB, "DELETE FROM identities WHERE user_id=?", owner.id)
			case "empty":
				opsExec(t, f.DB, "UPDATE identities SET subject='' WHERE user_id=?", owner.id)
			case "wrongUser":
				opsExec(t, f.DB, "DELETE FROM identities WHERE user_id=?", owner.id)
				opsExec(t, f.DB, "INSERT INTO members VALUES(?,?,'viewer')", owner.wid, other.id)
			case "duplicate":
				opsExec(t, f.DB, "DROP INDEX members_owner")
				opsExec(t, f.DB, "INSERT INTO members VALUES(?,?,'owner')", owner.wid, other.id)
			case "sharedSubject":
				opsExec(t, f.DB, "ALTER TABLE identities RENAME TO original; CREATE TABLE identities AS SELECT provider,'shared' AS subject,user_id FROM original")
			case "invalidProvider":
				opsExec(t, f.DB, "UPDATE identities SET provider='unknown'")
			}
			if f.DB.Close() != nil {
				t.Fatal("close control")
			}
			unchanged := recoveryFiles(t, f.Config.DataDir)
			for range 2 {
				if db, err := openControl(t.Context(), f.Config.DataDir); err == nil {
					db.Close()
					t.Error("opened ambiguous authority")
				}
				unchanged()
				if _, err := inspectStorage(t.Context(), f.Config.DataDir, false); err == nil {
					t.Error("backup accepted ambiguous authority")
				}
				unchanged()
			}
		})
	}
}

func TestRestoreOwnerContinuity(t *testing.T) {
	for _, change := range []string{"owner", "identity"} {
		t.Run(change, func(t *testing.T) {
			current, stage := t.TempDir(), t.TempDir()
			opsSource(t, current)
			opsSource(t, stage)
			if err := opsDB(filepath.Join(current, "control.db"), func(db *sql.DB) error {
				if change == "owner" {
					opsExec(t, db, "UPDATE members SET user_id=(SELECT user_id FROM identities WHERE subject='four') WHERE role='owner'")
				} else {
					opsExec(t, db, "UPDATE identities SET subject=subject||'changed' WHERE provider='google'; DELETE FROM identities WHERE provider='github'")
				}
				return nil
			}); err != nil {
				t.Fatal("change authority")
			}
			source, backup := recoveryFiles(t, current), recoveryFiles(t, stage)
			for range 2 {
				if reconcileBackup(stage, current) == nil {
					t.Error("accepted conflicting owner")
				}
				source()
				backup()
			}
		})
	}
}
