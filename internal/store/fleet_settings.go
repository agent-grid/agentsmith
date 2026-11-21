package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/agent-grid/agentsmith/internal/api"
)

// ReplaceSettings writes every editable field of api.Settings in one
// transaction, so a failed or cancelled request leaves the old values. The
// caller validates first. A nil price map keeps the stored prices.
func (s *Store) ReplaceSettings(ctx context.Context, in api.Settings) error {
	if in.WatchedRepos == nil {
		in.WatchedRepos = []string{}
	}
	values := []struct {
		key string
		v   any
	}{
		{SettingWatchedRepos, in.WatchedRepos},
		{SettingPollIntervalS, in.PollIntervalS},
		{SettingBackfillHours, in.BackfillHours},
		{SettingMergesTarget, in.MergesPerDayTarget},
	}
	if in.PricePerMinuteUSD != nil {
		values = append(values, struct {
			key string
			v   any
		}{SettingPrices, in.PricePerMinuteUSD})
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, kv := range values {
		raw, err := json.Marshal(kv.v)
		if err != nil {
			return err
		}
		if err := putSettingTx(ctx, tx, kv.key, raw); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// UpdateWatchedRepos is an atomic read-modify-write of the watched_repos
// setting only. fn gets the current list and returns the new one; an error
// from fn aborts without writing.
func (s *Store) UpdateWatchedRepos(ctx context.Context, fn func([]string) ([]string, error)) ([]string, error) {
	tx, err := s.DB.BeginTx(ctx, nil) // immediate: no other writer between read and write
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	cur := []string{}
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT value_json FROM settings WHERE key = ?`, SettingWatchedRepos).Scan(&raw)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal([]byte(raw), &cur); err != nil {
			return nil, err
		}
	}
	next, err := fn(cur)
	if err != nil {
		return nil, err
	}
	if next == nil {
		next = []string{}
	}
	b, err := json.Marshal(next)
	if err != nil {
		return nil, err
	}
	if err := putSettingTx(ctx, tx, SettingWatchedRepos, b); err != nil {
		return nil, err
	}
	return next, tx.Commit()
}
