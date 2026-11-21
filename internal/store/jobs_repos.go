package store

import (
	"context"
	"strings"
)

func CanonicalJobRepos(repos []string) []string {
	out := make([]string, 0, len(repos))
	seen := make(map[string]bool, len(repos))
	for _, repo := range repos {
		name := strings.ToLower(repo)
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

// NormalizeJobRepos folds persisted rows from earlier pollers before queries
// start using canonical keys. No fleet-owned tables are written.
func (s *Store) NormalizeJobRepos(ctx context.Context) error {
	var done bool
	if _, err := s.GetState(ctx, "github_canonical_repos", &done); err != nil || done {
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, query := range []string{
		`UPDATE runs SET repo=lower(repo) WHERE repo<>lower(repo)`,
		`UPDATE jobs SET repo=lower(repo) WHERE repo<>lower(repo)`,
		`INSERT INTO repos(full_name,default_branch,first_polled_at,last_polled_at,last_error)
		 SELECT lower(full_name),default_branch,first_polled_at,last_polled_at,last_error FROM repos WHERE full_name<>lower(full_name)
		 ON CONFLICT(full_name) DO UPDATE SET
		 default_branch=COALESCE(NULLIF(repos.default_branch,''),excluded.default_branch),
		 first_polled_at=COALESCE(min(repos.first_polled_at,excluded.first_polled_at),repos.first_polled_at,excluded.first_polled_at)`,
		`DELETE FROM repos WHERE full_name<>lower(full_name)`,
		`INSERT INTO gh_runners(repo,id,name,os,status,busy,labels_json,seen_at)
		 SELECT lower(repo),id,name,os,status,busy,labels_json,seen_at FROM gh_runners WHERE repo<>lower(repo)
		 ON CONFLICT(repo,id) DO UPDATE SET name=excluded.name,os=excluded.os,status=excluded.status,busy=excluded.busy,
		 labels_json=excluded.labels_json,seen_at=excluded.seen_at WHERE excluded.seen_at>gh_runners.seen_at`,
		`DELETE FROM gh_runners WHERE repo<>lower(repo)`,
		`INSERT OR IGNORE INTO state(key,value_json,updated_at)
		 SELECT lower(key),value_json,updated_at FROM state WHERE key LIKE 'github_branch_refreshed/%' AND key<>lower(key)`,
		`DELETE FROM state WHERE key LIKE 'github_branch_refreshed/%' AND key<>lower(key)`,
		`INSERT OR IGNORE INTO state(key,value_json,updated_at) VALUES ('github_canonical_repos','true',unixepoch())`,
	} {
		if _, err := tx.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	return tx.Commit()
}
