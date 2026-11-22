package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func openTokens(t *testing.T) *Store {
	t.Helper()
	s, err := Open(Memory)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func tokenRow(id string, now time.Time) APITokenRow {
	return APITokenRow{ID: id, Name: "agent " + id, Scope: APIScopeRead, CreatedAt: now, ExpiresAt: now.Add(90 * 24 * time.Hour)}
}

func TestAPITokenLifecycle(t *testing.T) {
	s, ctx := openTokens(t), context.Background()
	now := time.Unix(1_800_000_000, 0).UTC()
	if err := s.CreateAPIToken(ctx, tokenRow("tk_a", now), "hash-a", ActorDashboard); err != nil {
		t.Fatal(err)
	}
	// Only the hash is stored.
	var stored string
	if err := s.DB.QueryRow(`SELECT token_hash FROM api_tokens WHERE id = 'tk_a'`).Scan(&stored); err != nil || stored != "hash-a" {
		t.Fatalf("stored %q %v", stored, err)
	}
	got, ok, err := s.APITokenByHash(ctx, "hash-a", now)
	if err != nil || !ok || got.ID != "tk_a" || got.Scope != APIScopeRead {
		t.Fatalf("lookup: %+v %v %v", got, ok, err)
	}
	if _, ok, _ := s.APITokenByHash(ctx, "hash-b", now); ok {
		t.Fatal("unknown hash found")
	}
	// Expired: refused like an unknown token.
	if _, ok, _ := s.APITokenByHash(ctx, "hash-a", got.ExpiresAt); ok {
		t.Fatal("expired token accepted")
	}
	// last_used_at: at most once a minute.
	for i, at := range []time.Time{now, now.Add(30 * time.Second), now.Add(61 * time.Second)} {
		if err := s.TouchAPIToken(ctx, "tk_a", at, "192.0.2.1"); err != nil {
			t.Fatal(err)
		}
		row, _, _ := s.APITokenByHash(ctx, "hash-a", at)
		want := now
		if i == 2 {
			want = at
		}
		if row.LastUsedAt == nil || !row.LastUsedAt.Equal(want) || row.LastUsedIP != "192.0.2.1" {
			t.Fatalf("touch %d: %v", i, row.LastUsedAt)
		}
	}
	// Revoke takes effect on the next lookup and is idempotent.
	for range 2 {
		if err := s.RevokeAPIToken(ctx, "tk_a", now, ActorDashboard); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RevokeAPIToken(ctx, "tk_missing", now, ActorDashboard); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.APITokenByHash(ctx, "hash-a", now); ok {
		t.Fatal("revoked token accepted")
	}
	list, err := s.ListAPITokens(ctx)
	if err != nil || len(list) != 1 || list[0].RevokedAt == nil {
		t.Fatalf("list: %+v %v", list, err)
	}
	audit, err := s.APITokenAudit(ctx)
	if err != nil || len(audit) != 2 || audit[0].Action != AuditAPITokenCreate || audit[1].Action != AuditAPITokenRevoke {
		t.Fatalf("audit: %+v %v", audit, err)
	}
	if !strings.Contains(audit[0].Detail, `"token_id":"tk_a"`) || strings.Contains(audit[0].Detail, "hash") {
		t.Fatalf("audit detail: %s", audit[0].Detail)
	}
}

func TestAPITokenLimits(t *testing.T) {
	s, ctx := openTokens(t), context.Background()
	now := time.Unix(1_800_000_000, 0).UTC()
	n := 0
	create := func(at time.Time) error {
		n++
		id := fmt.Sprintf("tk_%02d", n)
		return s.CreateAPIToken(ctx, tokenRow(id, at), "hash-"+id, ActorCLI)
	}
	for i := range MaxAPITokensPerHour {
		if err := create(now); err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	if err := create(now.Add(59 * time.Minute)); !errors.Is(err, ErrAPITokenRate) {
		t.Fatalf("11th in an hour: %v", err)
	}
	later := now.Add(time.Hour + time.Second)
	for i := range MaxActiveAPITokens - MaxAPITokensPerHour {
		if err := create(later.Add(time.Duration(i/MaxAPITokensPerHour) * 2 * time.Hour)); err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
	}
	last := later.Add(4 * time.Hour)
	if err := create(last); !errors.Is(err, ErrTooManyAPITokens) {
		t.Fatalf("21st active: %v", err)
	}
	// A revoked token frees a place.
	if err := s.RevokeAPIToken(ctx, "tk_01", last, ActorCLI); err != nil {
		t.Fatal(err)
	}
	if err := create(last); err != nil {
		t.Fatalf("after revoke: %v", err)
	}
}

func TestPasswordResetRevokesAPITokens(t *testing.T) {
	s, ctx := openTokens(t), context.Background()
	now := time.Now().UTC()
	for _, id := range []string{"tk_x", "tk_y"} {
		if err := s.CreateAPIToken(ctx, tokenRow(id, now), "hash-"+id, ActorDashboard); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RevokeAPIToken(ctx, "tk_y", now, ActorDashboard); err != nil {
		t.Fatal(err)
	}
	n, err := s.SetAdminPasswordHash(ctx, "$2a$10$fakefakefakefakefakefa")
	if err != nil || n != 1 {
		t.Fatalf("reset revoked %d: %v", n, err)
	}
	if _, ok, _ := s.APITokenByHash(ctx, "hash-tk_x", now); ok {
		t.Fatal("token survived a password reset")
	}
	audit, _ := s.APITokenAudit(ctx)
	if last := audit[len(audit)-1]; last.Action != AuditAPITokenRevoke || !strings.Contains(last.Detail, "password_reset") {
		t.Fatalf("audit: %+v", last)
	}
	if n, err := s.SetAdminPasswordHash(ctx, "$2a$10$fakefakefakefakefakefb"); err != nil || n != 0 {
		t.Fatalf("second reset: %d %v", n, err)
	}
}
