package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/burst"
)

// No VM can start between the check and the write: another connection can't
// write a row until the settings are saved.
func TestBurstSettingsCheckAndWriteTogether(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	other, err := sql.Open("sqlite", sqliteFileURI(path)+"?_pragma=busy_timeout(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	insert := func() error {
		return (&Store{DB: other}).InsertBurstVM(t.Context(), burst.Row{ID: "a", Name: "asb-a", State: burst.Planned})
	}
	now := time.Unix(1_800_000_000, 0)
	err = s.UpdateBurstSettings(t.Context(), "", ActorDashboard, now, func(cur api.BurstSettings, live func() (bool, error)) (api.BurstSettings, error) {
		if exist, err := live(); exist || err != nil {
			t.Fatal(exist, err)
		}
		if err := insert(); err == nil {
			t.Error("a VM was added after the check")
		}
		cur.MaxVMs = 3
		return cur, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if b, err := s.BurstSettings(t.Context()); err != nil || b.MaxVMs != 3 {
		t.Fatal(b, err)
	}
	if err := insert(); err != nil {
		t.Fatalf("after the save: %v", err)
	}
}

// The password that was checked must still be the password at the write.
func TestBurstSettingsPasswordChanged(t *testing.T) {
	s, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.PutSetting(t.Context(), SettingAdminPassword, "hash-new"); err != nil {
		t.Fatal(err)
	}
	change := func(hash string) error {
		return s.UpdateBurstSettings(t.Context(), hash, ActorDashboard, time.Unix(0, 0), func(cur api.BurstSettings, _ func() (bool, error)) (api.BurstSettings, error) {
			cur.MaxVMs++
			return cur, nil
		})
	}
	if err := change("hash-old"); !errors.Is(err, ErrPasswordChanged) {
		t.Errorf("an old password: %v", err)
	}
	if b, _ := s.BurstSettings(t.Context()); b.MaxVMs != 6 {
		t.Errorf("saved: %+v", b)
	}
	if err := change("hash-new"); err != nil {
		t.Error(err)
	}
}
