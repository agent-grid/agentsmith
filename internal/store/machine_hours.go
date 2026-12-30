package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/vmcost"
)

const (
	// bootDriftS: a boot time this close to the last one is the same boot.
	bootDriftS = 120
	// rollChunk bounds how many samples one transaction accounts for.
	rollChunk = 20000
	rollPause = 50 * time.Millisecond
	// liveS: a machine whose last sample is this recent is on now.
	liveS = 120
)

// recordBoot stores when a machine booted, from the uptime in a heartbeat,
// unless that boot is known. The time is on the agent's clock, sent, like its
// samples: on the server's, a sample could seem older than the boot before it.
func recordBoot(ctx context.Context, tx *sql.Tx, machineID string, sent, now time.Time, uptimeS uint64) error {
	if sent.IsZero() {
		sent = now
	}
	if sent.After(now.Add(SampleMaxFuture)) {
		return nil // its samples are refused too; a boot in the future would hide the real one
	}
	at := Unix(sent) - int64(clampU64(uptimeS))
	if uptimeS == 0 || at <= 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO machine_power (machine_id, at, kind)
		SELECT ?1, ?2, 'boot' WHERE NOT EXISTS (SELECT 1 FROM machine_power WHERE machine_id = ?1 AND kind = 'boot' AND at >= ?2 - ?3)`,
		machineID, at, bootDriftS)
	return err
}

// RecordMachinePower stores that a machine was started or stopped at a time,
// by whoever did it. It wins over what boot times say (SPEC.md §3.9).
func (s *Store) RecordMachinePower(ctx context.Context, machineID string, on bool, at time.Time) error {
	kind := vmcost.PowerOff
	if on {
		kind = vmcost.PowerOn
	}
	return oneRow(s.DB.ExecContext(ctx, `INSERT OR REPLACE INTO machine_power (machine_id, at, kind)
		SELECT id, ?, ? FROM machines WHERE id = ?`, Unix(at), string(kind), machineID))
}

// RollMachineHours adds what the samples since the last call say to
// machine_hours, for every machine.
func (s *Store) RollMachineHours(ctx context.Context) error {
	ids, err := s.machineIDs(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		for more := true; more; {
			if more, err = s.rollMachine(ctx, id); err != nil {
				return err
			}
			if more {
				// The first run has a week of samples: let other writers in.
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(rollPause):
				}
			}
		}
	}
	return nil
}

func (s *Store) machineIDs(ctx context.Context) ([]string, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM machines ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) rollMachine(ctx context.Context, id string) (more bool, err error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	k, err := loadTrack(ctx, tx, id)
	if err != nil {
		return false, err
	}
	was := *k
	n, err := feedSamples(ctx, tx, id, k)
	if err != nil {
		return false, err
	}
	if more = n == rollChunk; !more {
		k.Finish()
	}
	if k.Started == was.Started && k.Through == was.Through {
		return false, nil
	}
	for hour, h := range k.Hours {
		if _, err := tx.ExecContext(ctx, `INSERT INTO machine_hours (machine_id, hour, on_s, idle_s) VALUES (?, ?, ?, ?)
			ON CONFLICT (machine_id, hour) DO UPDATE SET on_s = on_s + excluded.on_s, idle_s = idle_s + excluded.idle_s`, id, hour, h.OnS, h.IdleS); err != nil {
			return false, err
		}
	}
	if err := saveStartSpans(ctx, tx, id, k.Counted); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO machine_tracks (machine_id, through, state) VALUES (?, ?, ?)
		ON CONFLICT (machine_id) DO UPDATE SET through = excluded.through, state = excluded.state`, id, k.Through, int(k.State)); err != nil {
		return false, err
	}
	return more, tx.Commit()
}

func feedSamples(ctx context.Context, tx *sql.Tx, id string, k *vmcost.Track) (n int, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT t, runners_busy FROM samples WHERE machine_id = ? AND t > ? ORDER BY t LIMIT ?`, id, k.Through, rollChunk)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	for ; rows.Next(); n++ {
		var t int64
		var busy sql.NullInt64
		if err := rows.Scan(&t, &busy); err != nil {
			return n, err
		}
		if busy.Valid {
			k.Sample(t, &busy.Int64)
		} else {
			k.Sample(t, nil)
		}
	}
	return n, rows.Err()
}

func loadTrack(ctx context.Context, q queryer, id string) (*vmcost.Track, error) {
	k := &vmcost.Track{}
	var state int
	err := q.QueryRowContext(ctx, `SELECT through, state FROM machine_tracks WHERE machine_id = ?`, id).Scan(&k.Through, &state)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	k.Started, k.State = err == nil, vmcost.State(state)
	rows, err := q.QueryContext(ctx, `SELECT at, kind FROM machine_power WHERE machine_id = ? ORDER BY at`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var e vmcost.Event
		if err := rows.Scan(&e.At, &e.Kind); err != nil {
			return nil, err
		}
		k.Events = append(k.Events, e)
	}
	return k, rows.Err()
}

// MachineOn is how long a machine was on in a period that ends now.
type MachineOn struct {
	ID, Name             string
	CreatedAt, RevokedAt int64 // Unix; RevokedAt 0 while enrolled
	OnS, IdleS           int64 // up to now for a machine that is on
	OnNow                bool
	tailS                int64 // part of OnS through now, not in machine_hours
	// Missing: it is on, but its hours are not up to date.
	Missing bool
	// lost is when a disconnected machine may have been on, in no record:
	// from its last sample or start until it was disconnected.
	lost vmcost.Span
}

// MachinesOn is every machine's MachineOn since from, a full UTC hour.
func (s *Store) MachinesOn(ctx context.Context, from, now time.Time) ([]MachineOn, error) {
	// One read transaction: a roll in between would hide what it moved.
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	return machinesOn(ctx, tx, from, now)
}

func machinesOn(ctx context.Context, tx *sql.Tx, from, now time.Time) ([]MachineOn, error) {
	rows, err := tx.QueryContext(ctx, `SELECT m.id, m.display_name, m.created_at, COALESCE(m.revoked_at, 0), COALESCE(m.last_seen_at, 0),
		COALESCE(SUM(h.on_s), 0), COALESCE(SUM(h.idle_s), 0)
		FROM machines m LEFT JOIN machine_hours h ON h.machine_id = m.id AND h.hour >= ? GROUP BY m.id ORDER BY m.display_name, m.id`, Unix(from))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MachineOn
	var seen []int64
	for rows.Next() {
		var m MachineOn
		var at int64
		if err := rows.Scan(&m.ID, &m.Name, &m.CreatedAt, &m.RevokedAt, &at, &m.OnS, &m.IdleS); err != nil {
			return nil, err
		}
		out, seen = append(out, m), append(seen, at)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	for i := range out {
		k, err := loadTrack(ctx, tx, out[i].ID)
		if err != nil {
			return nil, err
		}
		out[i].live(k, seen[i], Unix(from), Unix(now))
	}
	return out, nil
}

// live adds the time after the last recorded sample.
func (m *MachineOn) live(k *vmcost.Track, seen, from, now int64) {
	if m.RevokedAt != 0 {
		// The same rules as of then. What they add is no measured time.
		was := MachineOn{CreatedAt: m.CreatedAt}
		was.live(k, seen, 0, min(now, m.RevokedAt))
		if was.OnNow || was.Missing {
			m.lost = vmcost.Span{Start: max(k.Through, m.CreatedAt), End: min(now, m.RevokedAt)}
			if on := k.PendingOn(); on > 0 && (!k.Started || k.State == vmcost.Off) {
				m.lost.Start = on
			}
		}
		return
	}
	add := func(since int64, idle bool) {
		d := max(now-max(since, from), 0)
		m.OnNow, m.OnS, m.tailS = true, m.OnS+d, d
		if idle {
			m.IdleS += d
		}
	}
	switch started := k.PendingOn(); {
	case started > 0:
		// Started, and no sample since.
		add(started, false)
		m.Missing = now-started > vmcost.MaxGapS
	case k.Started && k.State != vmcost.Off && now-k.Through <= liveS:
		add(k.Through, k.State == vmcost.Idle)
	case k.State == vmcost.Off && seen <= k.Through:
		// Stopped, and not heard from since.
	case now-seen <= liveS:
		// Its agent reports, but the hours lag behind.
		since := max(k.Through, m.CreatedAt)
		m.OnNow, m.Missing = true, now-since > vmcost.MaxGapS
		if !m.Missing {
			add(since, false)
		}
	case k.Started && k.State != vmcost.Off && lastPower(k) == vmcost.PowerOn:
		// Started by us, never stopped by us, and silent: it may still bill.
		m.Missing = now-k.Through > vmcost.MaxGapS
	}
}

func lastPower(k *vmcost.Track) (last vmcost.Kind) {
	for _, e := range k.Events {
		if e.Kind != vmcost.Boot {
			last = e.Kind
		}
	}
	return last
}

// MachineHoursSince is the first hour any machine has, or zero.
func (s *Store) MachineHoursSince(ctx context.Context) (time.Time, error) {
	var at sql.NullInt64
	if err := s.DB.QueryRowContext(ctx, `SELECT MIN(at) FROM (
		SELECT (SELECT MIN(hour) FROM machine_hours WHERE machine_id = m.id) AS at FROM machines m)`).Scan(&at); err != nil || !at.Valid {
		return time.Time{}, err
	}
	return Time(at.Int64), nil
}

// VMPrices are the price rows of Settings, [] when unset.
func (s *Store) VMPrices(ctx context.Context) (vmcost.Prices, error) {
	p := vmcost.Prices{}
	_, err := s.GetSetting(ctx, SettingVMPrices, &p)
	return p, err
}

// VMCostChange is what a change of the price list, of the daily limit or of a
// machine's name, which its price goes by, is judged by, as stored in its transaction.
type VMCostChange struct {
	Prices vmcost.Prices
	Limit  api.VMLimit
	Scaler api.ScalerSettings
	Names  map[string]string // display name by machine id
}

// UpdateVMCosts stores prices and limit, nil for no change, unless check
// refuses them, or passwordHash, "" for none, is no longer the admin password's.
func (s *Store) UpdateVMCosts(ctx context.Context, passwordHash string, prices *[]api.VMPrice, limit *api.VMLimit, check func(cur VMCostChange) error) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if passwordHash != "" {
		if err := checkPasswordHashTx(ctx, tx, passwordHash); err != nil {
			return err
		}
	}
	cur, err := vmCosts(ctx, tx)
	if err != nil {
		return err
	}
	if err := check(cur); err != nil {
		return err
	}
	put := func(key string, v any) error {
		raw, err := json.Marshal(v)
		if err != nil {
			return err
		}
		return putSettingTx(ctx, tx, key, raw)
	}
	if prices != nil {
		if err := put(SettingVMPrices, *prices); err != nil {
			return err
		}
	}
	if limit != nil {
		if err := put(SettingVMLimit, *limit); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func vmCosts(ctx context.Context, tx *sql.Tx) (cur VMCostChange, err error) {
	cur.Names = map[string]string{}
	for key, dst := range map[string]any{SettingVMPrices: &cur.Prices, SettingVMLimit: &cur.Limit} {
		var raw string
		err := tx.QueryRowContext(ctx, `SELECT value_json FROM settings WHERE key = ?`, key).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err == nil {
			err = json.Unmarshal([]byte(raw), dst)
		}
		if err != nil {
			return cur, err
		}
	}
	if cur.Scaler, err = scalerSettings(ctx, tx); err != nil {
		return cur, err
	}
	for _, m := range cur.Scaler.Machines {
		var name string
		if err := tx.QueryRowContext(ctx, `SELECT display_name FROM machines WHERE id = ?`, m.MachineID).Scan(&name); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return cur, err
		}
		cur.Names[m.MachineID] = name
	}
	return cur, nil
}

// VMLimit is the daily compute limit of Settings, 0 when unset.
func (s *Store) VMLimit(ctx context.Context) (api.VMLimit, error) {
	var l api.VMLimit
	_, err := s.GetSetting(ctx, SettingVMLimit, &l)
	return l, err
}

// DayCompute keeps possible charges out of the measured compute total.
type DayCompute struct {
	vmcost.Spend
	StartSeconds map[string]int64 // additional upper bound per machine
	GoneUSD      float64          // the same of the machines disconnected, in USD
}

// VMComputeToday reads recorded hours and closed starts since from, where the
// day began (a full UTC hour), in one snapshot. gone are ids of listed machines
// that are not connected: what they cost before that stays spent, recorded or
// not. An id that never was a machine counts nothing.
// A concurrent roll must not reduce the bound before its hours reach USD.
func (s *Store) VMComputeToday(ctx context.Context, from, now time.Time, machineIDs, gone []string) (DayCompute, error) {
	var out DayCompute
	prices, err := s.VMPrices(ctx)
	if err != nil {
		return out, err
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	on, err := machinesOn(ctx, tx, from, now)
	if err != nil {
		return out, err
	}
	names := map[string]string{} // of those gone, by id
	ids := slices.Clone(machineIDs)
	for _, m := range on {
		if slices.Contains(gone, m.ID) && !slices.Contains(machineIDs, m.ID) {
			ids, names[m.ID] = append(ids, m.ID), m.Name
		}
	}
	out.Spend = SpendOf(on, prices, ids)
	if out.StartSeconds, err = closedStartSeconds(ctx, tx, on, ids, Unix(from), Unix(now)); err != nil {
		return out, err
	}
	for id, name := range names {
		seconds := out.StartSeconds[id]
		delete(out.StartSeconds, id)
		if seconds == 0 {
			continue
		}
		if usd, ok := prices.ComputeUSDPerHour(name); ok {
			out.GoneUSD += float64(seconds) / 3600 * usd
		} else if !slices.Contains(out.NoPrice, id) {
			out.NoPrice = append(out.NoPrice, id)
		}
	}
	slices.Sort(out.NoPrice)
	return out, nil
}

// SpendOf is the compute cost of the machines in ids.
func SpendOf(on []MachineOn, prices vmcost.Prices, ids []string) vmcost.Spend {
	var out vmcost.Spend
	byID := map[string]MachineOn{}
	for _, m := range on {
		byID[m.ID] = m
	}
	for _, id := range slices.Compact(slices.Sorted(slices.Values(ids))) {
		m, ok := byID[id]
		if !ok || m.Missing {
			out.NotRecorded = append(out.NotRecorded, id)
		}
		if m.OnS == 0 && !m.OnNow {
			continue
		}
		usd, ok := prices.ComputeUSDPerHour(m.Name)
		if !ok {
			out.NoPrice = append(out.NoPrice, id)
			continue
		}
		out.USD += float64(m.OnS) / 3600 * usd
	}
	return out
}
