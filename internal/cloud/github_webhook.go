package cloud

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// Installation lifecycle events are infrequent. Serialize deduplication and
// application within the single process that holds the data directory lock.
// The receipt commits with the decision, even if fleet cleanup must retry.
var ghDeliveryLock sync.Mutex

const pressureDeliveries = 4096

type ghEvent struct {
	Action       string
	Installation ghInstallation
	Sender       ghAccount
	Removed      []struct{ ID int64 } `json:"repositories_removed"`
	Selection    string               `json:"repository_selection"`
}

func (s *Server) ghWebhook(w http.ResponseWriter, r *http.Request) {
	sig := r.Header.Get("X-Hub-Signature-256")
	if s.Config.WebhookSecret == "" || len(r.Header.Values("X-Hub-Signature-256")) != 1 ||
		!strings.HasPrefix(sig, "sha256=") || len(sig) != len("sha256=")+2*sha256.Size {
		fail(w, 401, "invalid_signature")
		return
	}
	supplied, err := hex.DecodeString(strings.TrimPrefix(sig, "sha256="))
	if err != nil {
		fail(w, 401, "invalid_signature")
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 25<<20))
	if err != nil {
		fail(w, 413, "payload_too_large")
		return
	}
	mac := hmac.New(sha256.New, []byte(s.Config.WebhookSecret))
	mac.Write(data)
	if !hmac.Equal(supplied, mac.Sum(nil)) {
		fail(w, 401, "invalid_signature")
		return
	}
	delivery := r.Header.Get("X-GitHub-Delivery")
	event := r.Header.Get("X-GitHub-Event")
	var body ghEvent
	if delivery == "" || len(delivery) > 128 || event == "" || len(r.Header.Values("X-GitHub-Delivery")) != 1 || len(r.Header.Values("X-GitHub-Event")) != 1 || json.Unmarshal(data, &body) != nil {
		fail(w, 400, "invalid_delivery")
		return
	}
	if event != "installation" && event != "installation_repositories" && event != "github_app_authorization" {
		send(w, 200, struct{}{})
		return
	}
	if event == "github_app_authorization" {
		if body.Action != "revoked" || body.Sender.ID <= 0 {
			fail(w, 400, "invalid_delivery")
			return
		}
	} else if body.Installation.ID <= 0 || body.Installation.AppID != 0 && strconv.FormatInt(body.Installation.AppID, 10) != s.Config.AppID {
		fail(w, 400, "invalid_delivery")
		return
	}
	// A notification which can never withdraw access needs no replay
	// receipt. In particular, additions must not displace removals.
	if event != "github_app_authorization" && !body.withdrawInstallation() &&
		!(event == "installation_repositories" && body.Action == "removed") {
		send(w, 200, struct{}{})
		return
	}
	// GitHub signs the bytes only, not the headers. Also deduplicate by the
	// signed payload, so replacing a delivery ID cannot replay an old removal.
	ctx := r.Context()
	id, hash := digest(delivery), sha256.Sum256(data)
	fingerprint := hex.EncodeToString(hash[:])
	ghDeliveryLock.Lock()
	defer ghDeliveryLock.Unlock()
	var seen int
	err = s.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM gh_deliveries WHERE delivery=? OR body=?)`, id, fingerprint).Scan(&seen)
	if err == nil && seen == 0 {
		err = s.ghEvent(ctx, event, body, func(tx *sql.Tx) error { return s.rememberDelivery(ctx, tx, id, fingerprint) })
	}
	if err != nil {
		fail(w, 503, "webhook_unavailable")
		return
	}
	send(w, 200, struct{}{})
}

// Called under ghDeliveryLock in the authority transaction. Polling
// (and thus ordinary 30-day receipt cleanup) can be paused under pressure.
// Recycle the oldest receipt atomically instead of refusing a new removal.
func (s *Server) rememberDelivery(ctx context.Context, tx *sql.Tx, id, fingerprint string) error {
	if s.pressure.storageFull.Load() {
		_, err := tx.ExecContext(ctx, `DELETE FROM gh_deliveries WHERE rowid=(
 SELECT rowid FROM gh_deliveries ORDER BY received,rowid LIMIT 1)
 AND EXISTS(SELECT 1 FROM gh_deliveries LIMIT 1 OFFSET ?)`, pressureDeliveries-1)
		if err != nil {
			return err
		}
	}
	if !ghChanged(tx.ExecContext(ctx, "INSERT INTO gh_deliveries(delivery,body,received) VALUES(?,?,?)", id, fingerprint, s.Now().Unix())) {
		return ghUnavailable
	}
	return nil
}

func (body ghEvent) withdrawInstallation() bool {
	i := body.Installation
	return body.Action == "deleted" || body.Action == "suspend" || i.Suspended != nil ||
		(i.Selection != "" && i.Selection != "selected") || body.Selection == "all" ||
		(i.Permissions != nil && !ghReadOnly(i.Permissions)) || body.Action == "new_permissions_accepted" && !ghReadOnly(i.Permissions)
}

func (s *Server) ghEvent(ctx context.Context, event string, body ghEvent, receipt func(*sql.Tx) error) error {
	if event == "github_app_authorization" {
		rows, err := s.DB.QueryContext(ctx, "SELECT workspace,member,generation FROM gh_grants WHERE subject=?", body.Sender.ID)
		if err != nil {
			return err
		}
		var grants []ghGrant
		for rows.Next() {
			var g ghGrant
			if err = rows.Scan(&g.workspace, &g.member, &g.generation); err != nil {
				rows.Close()
				return err
			}
			grants = append(grants, g)
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return err
		}
		return s.ghWithdraw(ctx, grants, nil, receipt)
	}
	var g ghGrant
	err := s.DB.QueryRowContext(ctx, `SELECT l.workspace,l.owner,g.generation FROM gh_links l JOIN gh_grants g
 ON g.workspace=l.workspace AND g.member=l.owner WHERE l.installation=?`, body.Installation.ID).Scan(&g.workspace, &g.member, &g.generation)
	if errors.Is(err, sql.ErrNoRows) {
		return s.ghWithdraw(ctx, nil, nil, receipt)
	}
	if err != nil {
		return err
	}
	var removed map[int64]bool
	if !body.withdrawInstallation() {
		removed = make(map[int64]bool)
		for _, repo := range body.Removed {
			if repo.ID <= 0 || repo.ID > ghMaxID {
				return ghDenied
			}
			removed[repo.ID] = true
		}
	}
	return s.ghWithdraw(ctx, []ghGrant{g}, removed, receipt)
}

// A subject may hold several grants. Take each affected shard once in
// index order, then recheck the captured generations inside one control
// transaction. No fleet must be writable for revocation to take effect.
func (s *Server) ghWithdraw(ctx context.Context, grants []ghGrant, removed map[int64]bool, receipt func(*sql.Tx) error) error {
	pending := make(map[string]bool)
	err := func() error {
		var shards [len(s.locks)]bool
		for _, g := range grants {
			shards[sha256.Sum256([]byte(g.workspace))[0]] = true
		}
		for i, needed := range shards {
			if needed {
				s.locks[i].Lock()
				defer s.locks[i].Unlock()
			}
		}
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		for _, g := range grants {
			var owner string
			err := tx.QueryRowContext(ctx, `SELECT l.owner FROM gh_links l JOIN gh_grants g ON l.workspace=g.workspace
 WHERE l.workspace=? AND g.member=? AND g.generation=?`, g.workspace, g.member, g.generation).Scan(&owner)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			if removed != nil {
				if err := ghWithdrawRepos(ctx, tx, g.workspace, removed); err != nil {
					return err
				}
			} else if err := ghRemove(ctx, tx, g.workspace, g.member, owner == g.member); err != nil {
				return err
			}
			if owner == g.member {
				pending[g.workspace] = true
			}
		}
		if receipt != nil {
			if err := receipt(tx); err != nil {
				return err
			}
		}
		return tx.Commit()
	}()
	if err != nil {
		return err
	}
	// Release all shards before entering fleet. Its recovery hook applies
	// the latest committed decision even if another withdrawal got here first.
	var first error
	for wid := range pending {
		if err := s.fleet(ctx, wid, func(*sql.DB) error { return nil }); err != nil && !errors.Is(err, errWorkspace) && first == nil {
			first = err
		}
	}
	return first
}

func ghWithdrawRepos(ctx context.Context, tx *sql.Tx, wid string, removed map[int64]bool) error {
	if !ghChanged(tx.ExecContext(ctx, "UPDATE gh_links SET revision=? WHERE workspace=?", randomID(), wid)) {
		return ghUnavailable
	}
	if len(removed) == 0 {
		return ghStage(ctx, tx, wid, ghChange{Replace: map[int64]string{}})
	}
	change, err := ghPending(ctx, tx, wid)
	if errors.Is(err, sql.ErrNoRows) {
		change.Remove = removed
	} else if err != nil {
		return err
	} else {
		for id := range removed {
			if change.Replace != nil {
				delete(change.Replace, id)
			} else {
				change.Remove[id] = true
			}
		}
	}
	return ghStage(ctx, tx, wid, change)
}
