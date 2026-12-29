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
	// The two credentials of on-demand VMs (SPEC.md §3.8). Written only by
	// SetBurstCredential and ClearBurstCredential.
	SecretBurstAzure  = "burst_azure_client_secret"
	SecretBurstGitHub = "burst_github_token"
	// SecretGitHubTokenURL is the credential sent to server.json's
	// github_token_url, never to GitHub.
	SecretGitHubTokenURL = "github_token_url_credential"
	// SecretTelegram is the bot's token of the channel for alarms (SPEC.md §3.11).
	SecretTelegram = "telegram_bot_token"
	// StateAlarms is what is known of that channel, in the state table.
	StateAlarms = "alarms"
)

// Setting keys. The value of each is JSON.
const (
	SettingWatchedRepos  = "watched_repos"   // []string of "owner/repo"
	SettingPollIntervalS = "poll_interval_s" // int
	// SettingQueueIntervalS is the fast queue read's interval; 0 or absent:
	// the default for the polling credential.
	SettingQueueIntervalS = "queue_interval_s" // int
	SettingBackfillHours  = "backfill_hours"   // int
	// SettingGitHubRequestsPerHour is the poller's hourly request cap; 0 or
	// unset = the polling credential's default.
	SettingGitHubRequestsPerHour = "github_requests_per_hour"
	// SettingGitHubAppRequestsPerHour is the same for the GitHub App token of a
	// token source (SPEC.md §4.1.1), so its cap never applies to a login.
	SettingGitHubAppRequestsPerHour = "github_app_requests_per_hour"
	SettingMergesTarget             = "merges_per_day_target" // float64
	SettingProviderRules            = "provider_rules"        // []api.ProviderRule
	SettingBurst                    = "burst"                 // api.BurstSettings
	SettingVMPrices                 = "vm_prices"             // []api.VMPrice
	SettingVMLimit                  = "vm_limit"              // api.VMLimit
	SettingScaler                   = "scaler"                // api.ScalerSettings
	SettingMCPOperate               = "mcp_operate"           // bool, defaults to false
	SettingAlarms                   = "alarms"                // the server's alarmSettings
	SettingAdminPassword            = "admin_password_bcrypt" // string (a hash, not a secret value)
	// SettingGitHubAppCandidate is a GitHub App Client ID pasted in Settings
	// and not yet connected (public identifiers only, never a secret).
	SettingGitHubAppCandidate = "github_app_candidate"
)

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
	if key == SettingScaler {
		raw, err := json.Marshal(v)
		if err != nil {
			return err
		}
		return s.replaceRoster(ctx, raw)
	}
	return s.putJSON(ctx, "settings", key, v)
}

// DeleteSetting removes a setting; a missing one is not an error.
func (s *Store) DeleteSetting(ctx context.Context, key string) error {
	if key == SettingScaler {
		return s.replaceRoster(ctx, nil)
	}
	_, err := s.DB.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, key)
	return err
}

// GetState reads a piece of server state (not user settings) into dst.
func (s *Store) GetState(ctx context.Context, key string, dst any) (found bool, err error) {
	return s.getJSON(ctx, "state", key, dst)
}

// PutState writes a piece of server state.
func (s *Store) PutState(ctx context.Context, key string, v any) error {
	return s.putJSON(ctx, "state", key, v)
}

// ReplaceState writes a piece of server state and, in the same transaction,
// deletes the state row old (unless old is empty or key itself).
func (s *Store) ReplaceState(ctx context.Context, key string, v any, old string) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO state (key, value_json, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`,
		key, string(raw), time.Now().Unix()); err != nil {
		return err
	}
	if old != "" && old != key {
		if _, err := tx.ExecContext(ctx, `DELETE FROM state WHERE key = ?`, old); err != nil {
			return err
		}
	}
	return tx.Commit()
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

// PutAlarmChannel writes the bot's token ("" removes it), the settings and the
// state of the channel for alarms in one transaction: what was confirmed for one
// token or group never stands beside another. forget drops every alarm that is
// open or not told: whoever is written to from now on has heard of none of them.
func (s *Store) PutAlarmChannel(ctx context.Context, token string, set, state any, forget bool) error {
	rawSet, err := json.Marshal(set)
	if err != nil {
		return err
	}
	rawState, err := json.Marshal(state)
	if err != nil {
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().Unix()
	if token == "" {
		_, err = tx.ExecContext(ctx, `DELETE FROM secrets WHERE key = ?`, SecretTelegram)
	} else {
		_, err = tx.ExecContext(ctx, `INSERT INTO secrets (key, value, updated_at) VALUES (?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`, SecretTelegram, token, now)
	}
	if err != nil {
		return err
	}
	if err := putSettingTx(ctx, tx, SettingAlarms, rawSet); err != nil {
		return err
	}
	if forget {
		if _, err := tx.ExecContext(ctx, `DELETE FROM alarms WHERE over_at = 0 OR pending <> ''`); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO state (key, value_json, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`, StateAlarms, string(rawState), now); err != nil {
		return err
	}
	return tx.Commit()
}

// Settings assembles api.Settings with defaults for anything unset.
// PublicURL is left empty; the HTTP layer fills it from server config.
func (s *Store) Settings(ctx context.Context) (api.Settings, error) {
	out := api.Settings{
		WatchedRepos:  []string{},
		PollIntervalS: 60,
		BackfillHours: 72,
	}
	if _, err := s.GetSetting(ctx, SettingWatchedRepos, &out.WatchedRepos); err != nil {
		return out, err
	}
	if _, err := s.GetSetting(ctx, SettingPollIntervalS, &out.PollIntervalS); err != nil {
		return out, err
	}
	if _, err := s.GetSetting(ctx, SettingQueueIntervalS, &out.QueueIntervalS); err != nil {
		return out, err
	}
	if _, err := s.GetSetting(ctx, SettingBackfillHours, &out.BackfillHours); err != nil {
		return out, err
	}
	if _, err := s.GetSetting(ctx, SettingGitHubRequestsPerHour, &out.GitHubRequestsPerHour); err != nil {
		return out, err
	}
	if _, err := s.GetSetting(ctx, SettingGitHubAppRequestsPerHour, &out.GitHubAppRequestsPerHour); err != nil {
		return out, err
	}
	if _, err := s.GetSetting(ctx, SettingMergesTarget, &out.MergesPerDayTarget); err != nil {
		return out, err
	}
	rules, err := s.ProviderRules(ctx)
	if err != nil {
		return out, err
	}
	out.ProviderRules = rules
	if out.VMPrices, err = s.VMPrices(ctx); err != nil {
		return out, err
	}
	if out.VMLimit, err = s.VMLimit(ctx); err != nil {
		return out, err
	}
	if out.MCPOperate, err = s.MCPOperateEnabled(ctx); err != nil {
		return out, err
	}
	if out.Burst, err = s.BurstSettings(ctx); err != nil {
		return out, err
	}
	if out.Scaler, err = s.ScalerSettings(ctx); err != nil {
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
	if _, out.BurstAzureSecretSet, err = s.GetSecret(ctx, SecretBurstAzure); err != nil {
		return out, err
	}
	_, out.BurstGitHubTokenSet, err = s.GetSecret(ctx, SecretBurstGitHub)
	return out, err
}

// ProviderRules returns the user-defined provider rules, [] when unset.
func (s *Store) ProviderRules(ctx context.Context) ([]api.ProviderRule, error) {
	rules := []api.ProviderRule{}
	if _, err := s.GetSetting(ctx, SettingProviderRules, &rules); err != nil {
		return nil, err
	}
	if rules == nil {
		rules = []api.ProviderRule{}
	}
	return rules, nil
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
	if err := s.PutSetting(ctx, SettingGitHubRequestsPerHour, in.GitHubRequestsPerHour); err != nil {
		return err
	}
	if err := s.PutSetting(ctx, SettingGitHubAppRequestsPerHour, in.GitHubAppRequestsPerHour); err != nil {
		return err
	}
	return s.PutSetting(ctx, SettingMergesTarget, in.MergesPerDayTarget)
}
