package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// Secret keys.
const (
	SecretGitHubToken          = "github_token"           // poller token (read)
	SecretGitHubProvisionToken = "github_provision_token" // optional; only for runner registration tokens
)

// Setting keys. The value of each is JSON.
const (
	SettingWatchedRepos  = "watched_repos"         // []string of "owner/repo"
	SettingPollIntervalS = "poll_interval_s"       // int
	SettingBackfillHours = "backfill_hours"        // int
	SettingPrices        = "price_per_minute_usd"  // map[string]float64
	SettingMergesTarget  = "merges_per_day_target" // float64
	SettingAdminPassword = "admin_password_bcrypt" // string (a hash, not a secret value)
)

// DefaultPrices are example per-minute list prices for the smallest
// GitHub-hosted runners. They are estimates and editable in Settings.
func DefaultPrices() map[string]float64 {
	return map[string]float64{"linux": 0.006, "macos": 0.062, "windows": 0.010}
}

// GetJSON reads one row of the settings or state table into dst.
func (s *Store) getJSON(ctx context.Context, table, key string, dst any) (bool, error) {
	var raw string
	err := s.DB.QueryRowContext(ctx, `SELECT value_json FROM `+table+` WHERE key = ?`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, json.Unmarshal([]byte(raw), dst)
}

func (s *Store) putJSON(ctx context.Context, table, key string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx,
		`INSERT INTO `+table+` (key, value_json, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`,
		key, string(raw), time.Now().Unix())
	return err
}

// GetSetting reads a setting into dst; found is false when it was never set.
func (s *Store) GetSetting(ctx context.Context, key string, dst any) (found bool, err error) {
	return s.getJSON(ctx, "settings", key, dst)
}

// PutSetting writes a setting.
func (s *Store) PutSetting(ctx context.Context, key string, v any) error {
	return s.putJSON(ctx, "settings", key, v)
}

// GetState reads a piece of server state (not user settings) into dst.
func (s *Store) GetState(ctx context.Context, key string, dst any) (found bool, err error) {
	return s.getJSON(ctx, "state", key, dst)
}

// PutState writes a piece of server state.
func (s *Store) PutState(ctx context.Context, key string, v any) error {
	return s.putJSON(ctx, "state", key, v)
}

// GetSecret returns a secret value. Never log the result.
func (s *Store) GetSecret(ctx context.Context, key string) (value string, found bool, err error) {
	err = s.DB.QueryRowContext(ctx, `SELECT value FROM secrets WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return value, err == nil, err
}

// PutSecret stores a secret value.
func (s *Store) PutSecret(ctx context.Context, key, value string) error {
	_, err := s.DB.ExecContext(ctx,
		`INSERT INTO secrets (key, value, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		key, value, time.Now().Unix())
	return err
}

// DeleteSecret removes a secret.
func (s *Store) DeleteSecret(ctx context.Context, key string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM secrets WHERE key = ?`, key)
	return err
}

// Settings assembles api.Settings with defaults for anything unset.
// PublicURL is left empty; the HTTP layer fills it from server config.
func (s *Store) Settings(ctx context.Context) (api.Settings, error) {
	out := api.Settings{
		WatchedRepos:      []string{},
		PollIntervalS:     60,
		BackfillHours:     72,
		PricePerMinuteUSD: DefaultPrices(),
	}
	if _, err := s.GetSetting(ctx, SettingWatchedRepos, &out.WatchedRepos); err != nil {
		return out, err
	}
	if _, err := s.GetSetting(ctx, SettingPollIntervalS, &out.PollIntervalS); err != nil {
		return out, err
	}
	if _, err := s.GetSetting(ctx, SettingBackfillHours, &out.BackfillHours); err != nil {
		return out, err
	}
	prices := map[string]float64{}
	if found, err := s.GetSetting(ctx, SettingPrices, &prices); err != nil {
		return out, err
	} else if found {
		for k, v := range prices {
			out.PricePerMinuteUSD[k] = v
		}
	}
	if _, err := s.GetSetting(ctx, SettingMergesTarget, &out.MergesPerDayTarget); err != nil {
		return out, err
	}
	if out.WatchedRepos == nil {
		out.WatchedRepos = []string{}
	}
	_, found, err := s.GetSecret(ctx, SecretGitHubToken)
	if err != nil {
		return out, err
	}
	out.GitHubTokenSet = found
	_, found, err = s.GetSecret(ctx, SecretGitHubProvisionToken)
	if err != nil {
		return out, err
	}
	out.ProvisionTokenSet = found
	return out, nil
}

// SaveSettings persists the editable fields of api.Settings. The caller
// validates them first. GitHubTokenSet and PublicURL are ignored.
func (s *Store) SaveSettings(ctx context.Context, in api.Settings) error {
	if in.WatchedRepos == nil {
		in.WatchedRepos = []string{}
	}
	if err := s.PutSetting(ctx, SettingWatchedRepos, in.WatchedRepos); err != nil {
		return err
	}
	if err := s.PutSetting(ctx, SettingPollIntervalS, in.PollIntervalS); err != nil {
		return err
	}
	if err := s.PutSetting(ctx, SettingBackfillHours, in.BackfillHours); err != nil {
		return err
	}
	if in.PricePerMinuteUSD != nil {
		if err := s.PutSetting(ctx, SettingPrices, in.PricePerMinuteUSD); err != nil {
			return err
		}
	}
	return s.PutSetting(ctx, SettingMergesTarget, in.MergesPerDayTarget)
}
