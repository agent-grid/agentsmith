package store

import (
	"context"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// RoomVersion brackets the final local read and the send transaction.
// It is never saved with the action or reused across a hold.
type RoomVersion struct {
	settings, queue, groups, waiting string
	action                           int64
}

func (s *Store) RoomVersion(ctx context.Context) (RoomVersion, error) {
	return roomVersion(ctx, s.DB)
}

// The policy itself is checked in SendScalerAction. Also catch changes to
// the reserve, access snapshot, queue coverage and waiting routes, including
// the job behind the stop being picked up. A newer act means plan again.
func roomVersion(ctx context.Context, q queryer) (v RoomVersion, err error) {
	err = q.QueryRowContext(ctx, `SELECT
		(SELECT json_group_array(json_array(key,value_json) ORDER BY key) FROM settings WHERE key IN (?,?,?)),
		(SELECT json_group_array(json_array(key,value_json) ORDER BY key) FROM state WHERE key IN (?,?)),
		(SELECT json_group_array(json_array(owner,attempt_at_ns,last_ok) ORDER BY owner) FROM github_runner_groups),
		(SELECT json_group_array(json_array(id,repo,CAST(labels_json AS TEXT),runner_id,runner_name) ORDER BY id) FROM jobs WHERE status='queued'),
		(SELECT COALESCE(MAX(id),0) FROM scaler_actions)`,
		SettingVMPrices, SettingVMLimit, SettingWatchedRepos, stateQueueRead, stateQueueLists).
		Scan(&v.settings, &v.queue, &v.groups, &v.waiting, &v.action)
	return v, err
}

func (c ScalerCheck) beforeStop(ctx context.Context, tx queryer, a *api.ScalerAction, now time.Time, idle int) error {
	if len(a.Demand) == 0 && c.WakeLabels == nil && c.Room == (RoomVersion{}) && len(c.Listeners) == 0 {
		return nil
	}
	if err := c.recheckStop(ctx, tx, a.MachineID, now, idle); err != nil {
		return err
	}
	if len(a.Demand) == 0 && c.Room == (RoomVersion{}) {
		return nil
	}
	if len(a.Demand) != 1 || c.WakeLabels != nil || c.Policy == nil || !c.Policy.StartEnabled || c.Room == (RoomVersion{}) {
		return ErrScalerSwitchedOff
	}
	version, err := roomVersion(ctx, tx)
	if err != nil {
		return err
	}
	if version != c.Room {
		return ErrScalerWork
	}
	// A hold whose stop is over, and that only waits for its labels, is no
	// competing stop.
	var blocked bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM scaler_actions WHERE kind='auto' AND action='stop' AND ended_at=0)
		OR EXISTS(SELECT 1 FROM scaler_holds h WHERE h.id<>? AND h.phase<>'closed' AND (h.phase='hold'
			OR EXISTS(SELECT 1 FROM scaler_stops r WHERE r.hold_id=h.id AND r.state='possibly_sent')))
		OR NOT EXISTS(SELECT 1 FROM jobs WHERE id=? AND status='queued' AND COALESCE(runner_id,0)=0
			AND runner_name='' AND COALESCE(machine_id,'')='')`, c.Hold, a.Demand[0]).Scan(&blocked); err != nil {
		return err
	}
	if blocked {
		return ErrScalerWork
	}
	return nil
}
