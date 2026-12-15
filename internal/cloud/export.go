package cloud

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

var (
	errExportDenied = errors.New("export access denied")
	errExportSize   = errors.New("export exceeds history limit")
)

// Reserve time for a fleet-only download even if GitHub pagination stalls.
// A failed proof never supplies a repository filter (nil means unrestricted
// to ghReadRepos), so only a successful check can enable GitHub reads.
func (s *Server) exportProof(ctx context.Context, uid, wid string) (ghAccess, ghView, error) {
	a, err := s.ghLink(ctx, wid, uid)
	if errors.Is(err, sql.ErrNoRows) {
		return ghAccess{}, ghEmpty(), nil
	}
	if err != nil {
		return ghAccess{}, ghView{}, err
	}
	if a.owner != uid {
		return ghAccess{}, ghView{}, errExportDenied
	}
	proof, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := s.ghCheck(proof, &a); err != nil {
		var provider ghError
		if errors.As(err, &provider) || errors.Is(err, context.DeadlineExceeded) {
			return ghAccess{}, ghUnproven(err), nil
		}
		return ghAccess{}, ghView{}, err
	}
	if proof.Err() != nil {
		return ghAccess{}, ghUnproven(ghUnavailable), nil
	}
	if a.allowed == nil {
		return ghAccess{}, ghUnproven(ghDenied), nil
	}
	return a, ghEmpty(), nil
}

func (s *Server) prepareExport(r *http.Request, session authSession, wid string) ([]byte, error) {
	a, view, err := s.exportProof(r.Context(), session.userID, wid)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	var body []byte
	err = s.fleet(ctx, wid, func(db *sql.DB) error {
		if a.allowed != nil {
			var err error
			view, err = s.exportRepositories(ctx, db, a)
			if err != nil {
				return err
			}
		}
		now := s.Now().Unix()
		fleet, err := s.exportDevices(ctx, db, wid, now)
		if err != nil {
			return err
		}
		snapshot := api.CloudExport{Version: 1, ExportedAt: now, Fleet: fleet}
		body, err = s.encodeExport(r.WithContext(ctx), session, wid, snapshot, a, view)
		return err
	})
	return body, err
}

func (s *Server) exportRepositories(ctx context.Context, db *sql.DB, a ghAccess) (ghView, error) {
	if !s.ghCurrent(ctx, a) {
		return ghUnproven(ghDenied), nil
	}
	view, _, err := ghReadRepos(ctx, db, a.allowed)
	if err != nil {
		return ghView{}, err
	}
	// Even the shortest v1 job exceeds 128 bytes. Stop before
	// materializing an unbounded backlog, never truncate it.
	const maxJobs = historyMaxInput / 128
	if err := ghReadJobs(ctx, db, &view, maxJobs+1); err != nil {
		return ghView{}, err
	}
	if len(view.Jobs) > maxJobs {
		return ghView{}, errExportSize
	}
	view.Connected = true
	return view, nil
}

// The fleet lock protects the device journal and repository selection.
// Take the control transaction only after the history reads. Session,
// membership and grant changes are serialized with the final local encoding.
// Both locks are released before the first HTTP write.
func (s *Server) encodeExport(r *http.Request, session authSession, wid string, snapshot api.CloudExport, a ghAccess, view ghView) ([]byte, error) {
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	now := s.Now().Unix()
	current, err := s.authLookup(tx, r, now)
	if err != nil || current.ID != session.ID || current.userID != session.userID || !current.fresh(now) {
		return nil, errExportDenied
	}
	if accounts, present := r.Header["X-Cloud-Account"]; present && (len(accounts) != 1 || accounts[0] != current.userID) {
		return nil, errExportDenied
	}
	err = tx.QueryRowContext(ctx, `SELECT w.name FROM workspaces w JOIN members m ON m.workspace_id=w.id
 WHERE w.id=? AND w.deleted_at IS NULL AND m.user_id=? AND m.role='owner'`, wid, current.userID).Scan(&snapshot.Workspace)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errExportDenied
	}
	if err != nil {
		return nil, err
	}
	if view.Connected {
		link, err := ghLookup(ctx, tx, wid, current.userID)
		if err != nil || !a.sameLink(link) || link.pending || link.needsReauth || link.refreshing {
			view = ghUnproven(ghDenied)
		} else if len(view.Repos) > 0 {
			view.Stale = view.Stale || now-view.LastSync > 180 || link.retry > now
			if link.retry > now && view.Error == "" {
				view.Error = "rate_limited"
			}
		}
	}
	snapshot.GitHub = view
	body, err := json.Marshal(snapshot)
	if err != nil {
		return nil, err
	}
	if len(body) >= historyMaxInput {
		return nil, errExportSize
	}
	if !current.fresh(s.Now().Unix()) {
		return nil, errExportDenied
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return append(body, '\n'), nil
}

type exportFleet struct {
	Devices []deviceHistory `json:"devices"`
}

// Called under the fleet lock after provider I/O. A visible fleet row also
// needs a live history grant, including disabled credentials from a restore.
func (s *Server) exportDevices(ctx context.Context, db *sql.DB, wid string, now int64) (exportFleet, error) {
	fleet := exportFleet{Devices: []deviceHistory{}}
	grants, err := s.deviceHistoryIDs(ctx, wid)
	if err != nil {
		return fleet, err
	}
	devices, err := readDevices(ctx, db, "", now)
	if err != nil {
		return fleet, err
	}
	// The journal limits visibility, and each device retains at most a
	// week of minute samples. Bound the aggregate across restored devices.
	remaining := historyMaxInput / 40 // lower bound on bytes per v1 sample
	for _, d := range devices {
		if !grants[d.ID] {
			continue
		}
		d.filterRunners(nil)
		samples, err := readDeviceSamples(ctx, db, d.ID, now)
		if err != nil {
			return fleet, err
		}
		remaining -= len(samples)
		if remaining < 0 {
			return fleet, errExportSize
		}
		fleet.Devices = append(fleet.Devices, deviceHistory{d, samples})
	}
	return fleet, nil
}
