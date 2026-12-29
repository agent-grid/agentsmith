package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// The rows of real starts and stops (SPEC.md §3.10).

// ScalerAction.Stage.
const (
	ScalerSent      = "sent"
	ScalerStarting  = "starting"
	ScalerStopping  = "stopping"
	ScalerConfirmed = "confirmed"
)

// ErrScalerSwitchedOff: starts or stops were turned off, the machine left the
// list or got another azure_id, or another start or stop of it is under way.
var ErrScalerSwitchedOff = errors.New("the scaler may not do this now")

// Before starts required distinct assignments, the job actually checked
// could be outside Takes. Include it for ownership without rewriting history,
// but not for a start that ended without a listener for each of its jobs.
const assignedJobs = `CASE WHEN a.trigger_json IS NOT NULL AND a.error<>'listeners_short' AND
	CAST(json_extract(a.trigger_json, '$.id') AS TEXT) NOT IN (SELECT value FROM json_each(a.takes_json))
	THEN json_insert(a.takes_json, '$[#]', CAST(json_extract(a.trigger_json, '$.id') AS TEXT))
	ELSE a.takes_json END`

// Spent replacements count even on failure. Compare action IDs, not
// timestamps: a decision may release and reassign a job in the same second.
const missingListeners = `WITH missing AS (
	SELECT j.value AS job, MIN(a.id) AS first_id
	FROM scaler_actions a, json_each(` + assignedJobs + `) j
	WHERE a.kind='auto' AND a.action='start' AND (a.ended='failed' AND a.error='listener_missing' OR a.start_released=1)
	GROUP BY j.value
) `

// ScalerWoken returns jobs with a successful start or a spent replacement,
// and the original machine excluded from each replacement. Look back to
// job creation even across gaps in queue coverage. A dry run never spends
// a real wake. A closure as "done" does not prove a listener for every job.
func (s *Store) ScalerWoken(ctx context.Context, since time.Time, live bool) (map[string]bool, map[string]string, error) {
	rows, err := s.DB.QueryContext(ctx, missingListeners+`SELECT j.value, a.machine_id, COALESCE(a.id=m.first_id AND a.ended<>'on',0)
		FROM scaler_actions a, json_each(`+assignedJobs+`) j
		LEFT JOIN missing m ON m.job=j.value
		WHERE (a.ended_at >= ? OR (a.ended_at=0 AND (a.stage='confirmed' OR a.start_released=1))) AND a.action='start'
		AND ((a.kind='auto' AND a.refused='' AND a.start_state<>'never_sent' AND (a.ended='on' OR (a.stage<>'' AND a.id>=m.first_id)))
			OR (? AND a.kind='dry_run' AND a.ended='on'))`, Unix(since), !live)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	out := make(map[string]bool)
	replace := make(map[string]string)
	for rows.Next() {
		var id, machine string
		var first bool
		if err := rows.Scan(&id, &machine, &first); err != nil {
			return nil, nil, err
		}
		if first {
			replace[id] = machine
		} else {
			out[id] = true
		}
	}
	return out, replace, rows.Err()
}

// ErrScalerClaimed means another machine has already taken this demand.
var ErrScalerClaimed = errors.New("another start already covers the job")

// SendScalerAction writes, right before Azure is asked, that a starts or stops
// its machine at now: a new row, or one more try of a start. The settings must
// still allow it in the same transaction. A stop is sent once: there it needs its
// hold (ErrNoHold) and uses up the permit of a.RequestID (ErrNoPermit). A start
// needs every hold of its machine closed (ErrHoldOpen).
func (s *Store) SendScalerAction(ctx context.Context, now time.Time, a *api.ScalerAction, check ScalerCheck) error {
	if a.Action == "stop" && a.ID != 0 {
		return ErrNoPermit
	}
	write, err := s.beginCheckpoint(ctx)
	if err != nil {
		return err
	}
	defer write.close()
	tx := write.tx
	set, err := scalerSettings(ctx, tx)
	if err != nil {
		return err
	}
	if a.Action == "start" && set.GuardLeadS != check.GuardLeadS {
		return ErrScalerSwitchedOff
	}
	if check.Policy != nil && !reflect.DeepEqual(*check.Policy, set) {
		return ErrScalerSwitchedOff
	}
	on := set.StartEnabled
	if a.Action == "stop" {
		on = set.StopEnabled
	}
	if !on || !slices.ContainsFunc(set.Machines, func(m api.ScalerMachine) bool {
		return m.MachineID == a.MachineID && m.AzureID == a.AzureID && slices.Equal(m.LinuxWakeLabels, check.WakeLabels)
	}) {
		return ErrScalerSwitchedOff
	}
	idle, err := checkHandsOff(ctx, tx, a.MachineID, &a.AzureID, &check)
	if err != nil {
		return err
	}
	if a.Action == "stop" {
		if idle > 0 && (check.IdleFrom.IsZero() || now.Sub(check.IdleFrom) < time.Duration(idle)*time.Second) {
			return ErrScalerWork
		}
		if err := check.beforeStop(ctx, tx, a, now, max(idle, set.IdleS)); err != nil {
			return err
		}
	}
	// Different machines can reach this transaction with overlapping
	// decisions. Ignore the same row on retry and the exact confirmed
	// late rows and jobs released by the final check. A success always wins.
	if a.Action == "start" {
		if check.HandsOffVersion != 0 && a.ID != 0 {
			return ErrHandsOff
		}
		if len(a.Takes) == 0 {
			return ErrScalerClaimed
		}
		ids, err := json.Marshal(a.Takes)
		if err != nil {
			return err
		}
		released, err := json.Marshal(check.ReleasedStarts)
		if err != nil {
			return err
		}
		var claimed bool
		if err := tx.QueryRowContext(ctx, missingListeners+`SELECT EXISTS (
			SELECT 1 FROM scaler_actions a, json_each(`+assignedJobs+`) j
			LEFT JOIN missing m ON m.job=j.value
			WHERE a.kind='auto' AND a.stage<>'' AND a.action='start' AND a.start_state<>'never_sent' AND a.id<>?
			AND j.value IN (SELECT value FROM json_each(?))
			AND (a.ended='on' OR a.id>m.first_id
				OR (a.id=m.first_id AND a.machine_id=?)
				OR (a.ended_at=0 AND ((a.stage<>'confirmed' AND a.start_released=0) OR NOT EXISTS (
					SELECT 1 FROM json_each(?) r, json_each(r.value) free WHERE r.key=CAST(a.id AS TEXT) AND free.value=j.value)))))`, a.ID, string(ids), a.MachineID, string(released)).Scan(&claimed); err != nil {
			return err
		}
		if claimed {
			return ErrScalerClaimed
		}
	}
	// No other one of this machine, nor of its VM under another machine id.
	var others int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM scaler_actions WHERE ended_at = 0 AND kind = ? AND id <> ?
		AND (machine_id = ? OR stage <> '' AND azure_id <> '' AND azure_id = ? COLLATE NOCASE)`, api.ScalerAuto, a.ID, a.MachineID, a.AzureID).Scan(&others); err != nil {
		return err
	}
	if others > 0 {
		return ErrScalerSwitchedOff
	}
	if a.Action == "start" {
		var held bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM scaler_holds WHERE machine_id = ? AND phase <> 'closed')`, a.MachineID).Scan(&held); err != nil {
			return err
		}
		if held {
			return ErrHoldOpen
		}
	}
	row := *a
	row.Kind, row.Stage, row.TriedAt, row.Tries, row.Error = api.ScalerAuto, ScalerSent, &now, a.Tries+1, ""
	if row.ID == 0 {
		row.SentAt = &now
		if row.ID, err = addScalerRow(ctx, tx, row); err != nil {
			return err
		}
	} else if err := oneRow(tx.ExecContext(ctx, `UPDATE scaler_actions SET stage = 'sent', tried_at = ?, tries = ?, error = '' WHERE id = ? AND ended_at = 0 AND stage <> 'confirmed'`,
		Unix(now), row.Tries, row.ID)); err != nil {
		return err
	}
	if a.Action == "stop" {
		if err := check.holdForStop(ctx, tx, a.MachineID, row.ID, now); err != nil {
			return err
		}
		if err := useStopPermit(ctx, tx, a.RequestID, a.MachineID, a.AzureID, check.Hold, row.ID, now); err != nil {
			return err
		}
	}
	if a.Action == "start" && check.HandsOffVersion != 0 {
		if err := beginStart(ctx, tx, &row); err != nil {
			return err
		}
	}
	if check.HandsOffVersion == 0 {
		if err := write.voidHistory(ctx, ActorServer, a.MachineID, a.AzureID, now); err != nil {
			return err
		}
	}
	if err := write.commit(ctx); err != nil {
		return err
	}
	*a = row
	return nil
}

// ConfirmScalerAction: Azure says that the machine is on, or off since at the
// latest at. It records that power change once per row, and ends a stop. The
// first time a stop is confirmed also marks the machine as stopped on purpose,
// in the same transaction; unmarked is why that could not be written, and undoes
// nothing.
func (s *Store) ConfirmScalerAction(ctx context.Context, a api.ScalerAction, at time.Time) (first bool, unmarked, err error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if first, err = scalerPowerTx(ctx, tx, a.ID, a.Action == "start", at); err != nil {
		return false, nil, err
	}
	if a.Action == "stop" {
		if _, err := tx.ExecContext(ctx, `UPDATE scaler_actions SET ended_at = ?1, ended = 'off', off_at = ?1 WHERE id = ?2 AND ended_at = 0`, Unix(at), a.ID); err != nil {
			return false, nil, err
		}
		if err := endStop(ctx, tx, a.ID, StopOff, "", at); err != nil {
			return false, nil, err
		}
		if first {
			_, unmarked = tx.ExecContext(ctx, setStoppedSQL, setStoppedArgs(a.MachineID, api.StoppedByScaler, Unix(at))...)
		}
	}
	return first, unmarked, tx.Commit()
}

// scalerPowerTx confirms a row that was sent and records its power change. A
// machine is paid for from the moment its start was sent, and until its stop is
// confirmed.
func scalerPowerTx(ctx context.Context, tx *sql.Tx, id int64, on bool, at time.Time) (first bool, err error) {
	action, kind, when := "stop", "off", Unix(at)
	if on {
		action, kind, when = "start", "on", 0
	}
	var machine string
	var sent int64
	err = tx.QueryRowContext(ctx, `UPDATE scaler_actions SET stage = 'confirmed', confirmed_at = ? WHERE id = ? AND stage IN ('sent', 'starting', 'stopping') AND action = ? RETURNING machine_id, tried_at`,
		Unix(at), id, action).Scan(&machine, &sent)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil // recorded already, or a dry run
	}
	if err != nil {
		return false, err
	}
	if on {
		when = sent
	}
	_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO machine_power (machine_id, at, kind) VALUES (?, ?, ?)`, machine, when, kind)
	return err == nil, err
}

// EndScalerAction ends a real start that did not work out, or a start or stop of
// a machine that Azure has no more ("gone"). A stop ends in no other way here
// (ErrStopOpen): it may still work. why is a
// code: of the error, or of the check that refused to send it again.
// off: Azure says that the machine is off, or has it no more (gone); what a
// confirmed start costs ends then.
func (s *Store) EndScalerAction(ctx context.Context, id int64, now time.Time, how, why string, off bool) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	at := int64(0)
	if off {
		at = Unix(now)
	}
	var machine, stage, action string
	err = tx.QueryRowContext(ctx, `UPDATE scaler_actions SET ended_at = ?, ended = ?, error = ?, off_at = ? WHERE id = ? AND ended_at = 0 AND (? OR NOT (`+pendingStartPower+`)) RETURNING machine_id, stage, action`,
		Unix(now), how, why, at, id, off).Scan(&machine, &stage, &action)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // over already
	}
	if err != nil {
		return err
	}
	if action == "stop" {
		if how != "gone" {
			return ErrStopOpen
		}
		if err := endStop(ctx, tx, id, StopOff, how, now); err != nil {
			return err
		}
	}
	// Of a machine that is gone nothing costs any more, whatever was asked.
	if off && (stage == ScalerConfirmed || how == "gone") {
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO machine_power (machine_id, at, kind) VALUES (?, ?, 'off')`, machine, at); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ScalerPower is what the scaler last knows of a machine's power: when Azure
// last said that it is off, and when it was last asked to start it.
type ScalerPower struct{ OffAt, StartedAt time.Time }

// ScalerPowers is that per machine. A time after now is left out: the clock was
// set back, and nothing could ever be newer.
func (s *Store) ScalerPowers(ctx context.Context, now time.Time) (map[string]ScalerPower, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT machine_id, MAX(CASE WHEN off_at <= ?1 THEN off_at ELSE 0 END),
		MAX(CASE WHEN action = 'start' AND tried_at <= ?1 THEN tried_at ELSE 0 END)
		FROM scaler_actions WHERE kind = 'auto' AND stage <> '' AND start_state <> 'never_sent' GROUP BY machine_id`, Unix(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]ScalerPower{}
	for rows.Next() {
		var id string
		var off, started int64
		if err := rows.Scan(&id, &off, &started); err != nil {
			return nil, err
		}
		var p ScalerPower
		if off > 0 {
			p.OffAt = Time(off)
		}
		if started > 0 {
			p.StartedAt = Time(started)
		}
		out[id] = p
	}
	return out, rows.Err()
}

// SetScalerActionStage: Azure says that the machine is on its way: stage is
// ScalerStarting or ScalerStopping.
func (s *Store) SetScalerActionStage(ctx context.Context, id int64, stage string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE scaler_actions SET stage = ?, error = '' WHERE id = ? AND ended_at = 0 AND stage = 'sent'`, stage, id)
	return err
}

// SetScalerActionError stores the code of the last failed call.
func (s *Store) SetScalerActionError(ctx context.Context, id int64, code string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE scaler_actions SET error = ? WHERE id = ? AND ended_at = 0`, code, id)
	return err
}

// ScalerLostWindow is how long after a stop a job is still looked for that
// GitHub gave the machine as it went off: a poll can bring it late.
const ScalerLostWindow = 6 * time.Hour

// jobsRunner is that a runner r has the name of job j's and is registered to its
// repository or that one's owner. Ids of the two are separate numbers.
const jobsRunner = `r.name = j.runner_name COLLATE NOCASE
				AND LOWER(r.scope) IN (LOWER(j.repo), LOWER(SUBSTR(j.repo, 1, INSTR(j.repo, '/') - 1)))`

// maybeJobsRunner is that a runner r can be the one of job j, as far as it is
// known: an agent that can't read a registration reports no scope, no name or no
// id, and a service's scope can be a flattened owner-repo (agentRunner.is).
const maybeJobsRunner = `LOWER(r.scope) IN ('', LOWER(j.repo), LOWER(SUBSTR(j.repo, 1, INSTR(j.repo, '/') - 1)), LOWER(REPLACE(j.repo, '/', '-')))
				AND r.name COLLATE NOCASE IN (j.runner_name, '') -- for the index: the OR alone uses none
				AND (r.name = j.runner_name COLLATE NOCASE AND (COALESCE(j.runner_id, 0) = 0 OR COALESCE(r.github_runner_id, 0) IN (0, j.runner_id))
					OR r.name = '' AND r.github_runner_id = j.runner_id)`

// MarkScalerLostJobs finds the jobs that began on a machine between the last
// look at GitHub before its stop and its end. One that succeeded or was skipped
// is never lost, whenever GitHub says it ended. The 30 s are for GitHub's clock at
// the start.
//
// A job without a machine is the stop's when the machine has its runner: by the
// name, the scope and, where both are known, GitHub's id. A machine that was
// removed has no runners. Then it must have dropped the job's runner after the stop
// was decided, however long after: by the id and the name together. Both times are
// the server's: a clock set back can hide a job, or very rarely take a runner
// dropped before the stop for one dropped after it.
//
// In doubt a job is no stop's: when another machine, there or removed, has or had a
// runner that could be the same. That goes for one that is tied to the machine too,
// because the name alone can have tied it. Only the job's very runner, by its id,
// there or dropped since the decision, is beyond doubt.
//
// A stop that ended as "gone" isn't searched: Azure may only have the machine
// under another id, and then its jobs run on.
func (s *Store) MarkScalerLostJobs(ctx context.Context, now time.Time) (found int64, err error) {
	const droppedIt = `j.runner_id > 0 AND EXISTS (SELECT 1 FROM dropped_runners r
				WHERE r.machine_id = a.machine_id AND r.dropped_at >= a.at AND r.github_runner_id = j.runner_id AND ` + jobsRunner + `)`
	res, err := s.DB.ExecContext(ctx, `UPDATE scaler_actions SET lost_job = found.job FROM (
		SELECT a.id AS row, MIN(j.repo || '#' || j.id) AS job FROM scaler_actions a
		JOIN jobs j ON j.started_at >= a.tried_at - 30 AND j.started_at <= a.ended_at
		WHERE a.ended_at >= ? AND a.kind = 'auto' AND a.action = 'stop' AND a.ended = 'off' AND a.lost_job = ''
		AND NOT (j.status = 'completed' AND j.conclusion IN ('success', 'skipped'))
		AND (j.machine_id = a.machine_id OR j.machine_id IS NULL AND j.runner_name <> '' AND (EXISTS (
				SELECT 1 FROM runners r WHERE r.machine_id = a.machine_id AND `+jobsRunner+`
				AND (COALESCE(r.github_runner_id, 0) = 0 OR COALESCE(j.runner_id, 0) IN (0, r.github_runner_id)))
			OR `+droppedIt+`))
		AND (j.machine_id = a.machine_id AND (`+droppedIt+` OR EXISTS (
				SELECT 1 FROM runners r WHERE r.machine_id = a.machine_id AND r.github_runner_id = j.runner_id AND `+jobsRunner+`))
			OR NOT EXISTS (SELECT 1 FROM dropped_runners r WHERE r.machine_id <> a.machine_id AND `+maybeJobsRunner+`)
			AND NOT EXISTS (SELECT 1 FROM runners r WHERE r.machine_id <> a.machine_id AND `+maybeJobsRunner+`))
		GROUP BY a.id) AS found
		WHERE scaler_actions.id = found.row`, Unix(now.Add(-ScalerLostWindow)))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
