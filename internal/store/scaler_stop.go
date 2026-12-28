package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/routing"
)

// ScalerCheck is the policy from the last recheck. A restricted stop also
// names each registration and the repositories checked for new work.
type ScalerCheck struct {
	HandsOffVersion int64               // snapshot used by the final decision, zero before enrollment
	IdleFrom        time.Time           // from the same final look
	ReleasedStarts  []int64             // confirmed starts past their deadline, still without a runner
	Policy          *api.ScalerSettings // when the decision involved shared routes
	GuardLeadS      int                 // of a start: the setting that its guard was checked with
	WakeLabels      []string
	Listeners       []StopListener
	Hold            int64       // of a stop: the hold it is sent under
	Room            RoomVersion // only for an ordinary stop making room
}

type StopListener struct {
	Disabled      bool
	ID            int64
	Name, Root    string
	Repos, Labels []string
}

var ErrScalerWork = errors.New("work arrived during the stop check")

// HoldsStop checks actual routing, independent of the labels allowed to wake
// the machine. GitHub may report an assignment before it reports the name.
func (c ScalerCheck) HoldsStop(repo string, id int64, name string, labels []string) bool {
	for _, r := range c.Listeners {
		for _, allowed := range r.Repos {
			if !strings.EqualFold(allowed, repo) {
				continue
			}
			if id > 0 && r.ID == id || name != "" && strings.EqualFold(name, r.Name) {
				return true
			}
			if id == 0 && name == "" {
				if fit, _ := routing.Fits(r.Labels, false, labels); len(labels) == 0 || fit != routing.FitNo {
					return true
				}
			}
		}
	}
	return false
}

// recheckStop runs inside the send transaction. Only local reads here.
func (c ScalerCheck) recheckStop(ctx context.Context, tx queryer, machine string, now time.Time, idle int) error {
	if len(c.Listeners) == 0 {
		return ErrScalerWork
	}
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM runners WHERE machine_id=?", machine).Scan(&count); err != nil {
		return err
	}
	if count != len(c.Listeners) {
		return ErrScalerWork
	}
	since := Unix(now.Add(-time.Duration(idle) * time.Second))
	for _, r := range c.Listeners {
		var ok bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM runners WHERE machine_id=? AND root_hash=? AND name=?
			AND (github_runner_id IS NULL OR github_runner_id=?) AND busy=0 AND
			((?=1 AND listener=0 AND managed=0 AND service_state=?) OR
			 (?=0 AND listener=1 AND quiet_since<=? AND idle_at=last_seen_at)))`,
			machine, r.Root, r.Name, r.ID, r.Disabled, api.ServiceDisabled, r.Disabled, since).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return ErrScalerWork
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT repo,COALESCE(runner_id,0),runner_name,labels_json,status,COALESCE(machine_id,'')
		FROM jobs WHERE status IN ('queued','in_progress') AND (created_at>=?1 OR released_at>=?1)
		AND NOT (status='queued' AND `+endedUnread("jobs")+`)
		UNION ALL SELECT repo,COALESCE(runner_id,0),runner_name,labels_json,status,COALESCE(machine_id,'')
		FROM jobs WHERE +status='completed' AND completed_at>?2 AND (runner_id IS NOT NULL OR runner_name<>'' OR machine_id=?3)`,
		Unix(now.Add(-runnerWorkMax)), since, machine)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var repo, name, raw, status, owner string
		var id int64
		if err := rows.Scan(&repo, &id, &name, &raw, &status, &owner); err != nil {
			return err
		}
		var labels []string
		if status == "queued" && id == 0 && name == "" {
			if err := json.Unmarshal([]byte(raw), &labels); err != nil {
				return err
			}
		}
		if owner == machine || c.HoldsStop(repo, id, name, labels) {
			return ErrScalerWork
		}
	}
	return rows.Err()
}
