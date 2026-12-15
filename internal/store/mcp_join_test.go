package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func testJoin(hash string, now time.Time) JoinToken {
	return JoinToken{Hash: hash, Kind: JoinKindShort, UsesLeft: 1, CreatedAt: now, ExpiresAt: now.Add(time.Minute)}
}

func TestMCPJoinLimits(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	path := filepath.Join(t.TempDir(), "join.db")
	open := func() *Store {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		s.Clock = func() time.Time { return now }
		return s
	}
	s, other := open(), open()
	const first, second = "mcp:tk_first", "mcp:tk_second"
	create := func(actor, hash string) int64 {
		t.Helper()
		issued, err := s.CreateJoinTokenAs(ctx, testJoin(hash, now), actor)
		if err != nil {
			t.Fatal(err)
		}
		return issued.ID
	}
	// Separate connections contend for the final slot. The result must
	// hold regardless of which transaction gets the write lock first.
	contest := func(prefix, a, b string, want error) {
		t.Helper()
		start := make(chan struct{})
		results := make(chan error, 2)
		for i, db := range []*Store{s, other} {
			go func() {
				<-start
				_, err := db.CreateJoinTokenAs(ctx, testJoin(fmt.Sprintf("%s-%d", prefix, i), now), []string{a, b}[i])
				results <- err
			}()
		}
		close(start)
		x, y := <-results, <-results
		if !(x == nil && errors.Is(y, want) || y == nil && errors.Is(x, want)) {
			t.Fatalf("expected one success and one %v, got %v and %v", want, x, y)
		}
	}
	create(ActorDashboard, "dashboard")
	create(first, "used")
	id := create(second, "revoked")
	contest("fleet", first, second, ErrJoinUnusedLimit)
	create(ActorDashboard, "also-dashboard")
	if err := other.EnrollMachine(ctx, "used", s.Clock, NewMachine{ID: "m_test", TokenHash: "fake-machine"}); err != nil {
		t.Fatal(err)
	}
	create(second, "after-use")
	if _, changed, err := other.RevokeJoinCode(ctx, id, first); err != nil || !changed {
		t.Fatal("revoke failed")
	}
	create(first, "after-revoke")
	now = now.Add(time.Minute)
	create(first, "after-expiry")

	// Even revoked and spent codes occupy a daily slot. Restart both
	// connections to exclude a process-local counter.
	const actor = "mcp:tk_daily"
	started := now
	for i := range 9 {
		hash := fmt.Sprintf("day-%d", i)
		id := create(actor, hash)
		if i == 0 {
			if err := s.EnrollMachine(ctx, hash, s.Clock, NewMachine{ID: "m_day", TokenHash: "fake-day"}); err != nil {
				t.Fatal(err)
			}
		} else if _, changed, err := s.RevokeJoinCode(ctx, id, second); err != nil || !changed {
			t.Fatal("daily setup revoke failed")
		}
	}
	s.Close()
	other.Close()
	s, other = open(), open()
	contest("day-limit", actor, actor, ErrJoinDailyLimit)
	create(second, "independent")
	now = started.Add(24*time.Hour - time.Second)
	if _, err := s.Janitor(ctx, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateJoinTokenAs(ctx, testJoin("early", now), actor); !errors.Is(err, ErrJoinDailyLimit) {
		t.Fatal("daily cap expired early")
	}
	now = started.Add(24 * time.Hour)
	create(actor, "next-day")
}

func TestJoinMutationAtomicity(t *testing.T) {
	ctx := t.Context()
	s := openTokens(t)
	now := time.Now().UTC().Truncate(time.Second)
	const actor = "mcp:tk_one"
	s.Clock = func() time.Time { return now }
	issued, err := s.CreateJoinTokenAs(ctx, testJoin("existing", now.Add(-time.Minute)), actor)
	if err != nil {
		t.Fatal(err)
	}
	id := issued.ID
	if !issued.ExpiresAt.Equal(now.Add(time.Minute)) {
		t.Fatal("lock wait shortened lifetime")
	}
	if _, err := s.DB.ExecContext(ctx, `CREATE TRIGGER fail_join BEFORE INSERT ON audit_log BEGIN SELECT RAISE(ABORT,'audit unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateJoinTokenAs(ctx, testJoin("failed", now), actor); err == nil {
		t.Fatal("issued without audit")
	}
	if _, err := s.UsableJoinToken(ctx, "failed", now); !errors.Is(err, ErrJoinToken) {
		t.Fatal("failed creation left a usable invitation")
	}
	if _, changed, err := s.RevokeJoinCode(ctx, id, actor); err == nil || changed {
		t.Fatal("revoked without audit")
	}
	if _, err := s.UsableJoinToken(ctx, "existing", now); err != nil {
		t.Fatal("failed revoke invalidated code")
	}
	if _, err := s.DB.ExecContext(ctx, "DROP TRIGGER fail_join"); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	start := make(chan struct{})
	var used error
	wg.Go(func() {
		<-start
		used = s.EnrollMachine(ctx, "existing", func() time.Time { return now }, NewMachine{ID: "m_test", TokenHash: "fake-machine"})
	})
	var changed [2]bool
	var revokes [2]error
	for i := range changed {
		wg.Go(func() {
			<-start
			_, changed[i], revokes[i] = s.RevokeJoinCode(ctx, id, actor)
		})
	}
	close(start)
	wg.Wait()
	row, err := s.JoinCodeStatus(ctx, id, actor)
	if err != nil || revokes[0] != nil || revokes[1] != nil {
		t.Fatal("failed to resolve race")
	}
	rows, err := s.AuditLog(ctx, "")
	if err != nil || len(rows) == 0 || rows[0].Action != ActionJoinCreate {
		t.Fatal("missing creation audit")
	}
	if used == nil {
		if row.State(now) != "used" || changed[0] || changed[1] || len(rows) != 1 {
			t.Fatal("revocation changed a consumed code")
		}
	} else if !errors.Is(used, ErrJoinToken) || row.State(now) != "revoked" || changed[0] == changed[1] || len(rows) != 2 || rows[1].Action != ActionJoinRevoke {
		t.Fatal("revoke did not win exactly once")
	}
}

func TestMigrateJoinIDs(t *testing.T) {
	ctx, now := t.Context(), time.Now().UTC().Truncate(time.Second)
	path := filepath.Join(t.TempDir(), "old.db")
	all := migrations
	migrations = all[:20]
	old, err := Open(path)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	_, err = old.DB.ExecContext(ctx, `INSERT INTO join_tokens(rowid,hash,kind,created_at,expires_at,uses_left,used_by,used_at)
	VALUES (8,'old','short',?1,?2,1,'',NULL),(12,'spent','short',?1,?2,0,'m_old',?1)`, Unix(now), Unix(now.Add(time.Minute)))
	old.Close()
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if old, err := s.UsableJoinToken(ctx, "old", now); err != nil || old.ID != 8 {
		t.Fatal("lost an outstanding invitation")
	}
	if st, err := s.JoinCodeStatus(ctx, 12, ActorDashboard); err != nil || st.UsedBy != "m_old" || st.UsedAt == nil || !st.UsedAt.Equal(now) {
		t.Fatal("lost prior usage")
	}
	now = now.Add(26 * time.Hour)
	if _, err := s.Janitor(ctx, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.JoinCodeStatus(ctx, 12, ActorDashboard); !errors.Is(err, ErrNotFound) {
		t.Fatal("fixture was not cleaned")
	}
	if id, err := s.CreateJoinToken(ctx, testJoin("new", now)); err != nil || id <= 12 {
		t.Fatal("reused an invitation id after cleanup")
	}
}
