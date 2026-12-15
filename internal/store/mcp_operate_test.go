package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestMigrateMCPOperateGrants(t *testing.T) {
	ctx, now := t.Context(), time.Now().Truncate(time.Second)
	path := filepath.Join(t.TempDir(), "agentsmith.db")
	all := migrations
	migrations = all[:19]
	prior, err := Open(path)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	_, err = prior.DB.ExecContext(ctx, `INSERT INTO api_tokens (id, name, scope, token_hash, created_at, expires_at)
		VALUES ('tk_old', 'old token', 'read', 'hash-old', ?, ?)`, Unix(now), Unix(now.Add(time.Hour)))
	prior.Close()
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	row, ok, err := s.APITokenByHash(ctx, "hash-old", now)
	if err != nil || !ok || row.Scope != APIScopeRead || len(row.Tools) != 0 || row.ID != "tk_old" {
		t.Fatal("migration changed existing read token access")
	}
	if enabled, err := s.MCPOperateEnabled(ctx); err != nil || enabled {
		t.Fatal("migration enabled operate")
	}
}

func TestMCPAccessRejectsStalePasswordConfirmation(t *testing.T) {
	s, ctx, now := openTokens(t), t.Context(), time.Now()
	const old, current = "hash-old", "hash-current"
	if _, err := s.SetAdminPasswordHash(ctx, old); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMCPOperate(ctx, true, ActorDashboard, old, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetAdminPasswordHash(ctx, current); err != nil {
		t.Fatal(err)
	}

	row := tokenRow("tk_demo", now)
	row.Scope, row.Tools = APIScopeOperate, []string{"drain_machine"}
	if err := s.CreateAPITokenWithPolicy(ctx, row, "hash-token", ActorDashboard, old, MaxActiveAPITokens); !errors.Is(err, ErrPasswordChanged) {
		t.Fatalf("stale confirmation could mint a token: %v", err)
	}
	if err := s.SetMCPOperate(ctx, false, ActorDashboard, old, now); !errors.Is(err, ErrPasswordChanged) {
		t.Fatalf("stale confirmation could change opt-in: %v", err)
	}
	if enabled, err := s.MCPOperateEnabled(ctx); err != nil || !enabled {
		t.Fatal("reset or stale confirmation changed the opt-in")
	}
	if rows, err := s.APITokenAudit(ctx); err != nil || len(rows) != 0 {
		t.Fatal("stale token creation produced an audit row")
	}
	if err := s.CreateAPITokenWithPolicy(ctx, row, "hash-token", ActorDashboard, current, MaxActiveAPITokens); err != nil {
		t.Fatal(err)
	}
}

func TestAPITokenActiveLimitConcurrent(t *testing.T) {
	s, ctx, now := openTokens(t), t.Context(), time.Now()
	const maxActive = 3
	results := make(chan error, 8)
	start := make(chan struct{})
	for i := range cap(results) {
		go func() {
			<-start
			id := "tk_" + string(rune('a'+i))
			results <- s.CreateAPITokenWithPolicy(ctx, tokenRow(id, now), "hash-"+id, ActorDashboard, "", maxActive)
		}()
	}
	close(start)
	created := 0
	for range cap(results) {
		err := <-results
		if err == nil {
			created++
		} else if !errors.Is(err, ErrTooManyAPITokens) {
			t.Error(err)
		}
	}
	if created != maxActive {
		t.Fatalf("created %d tokens with limit %d", created, maxActive)
	}
}
