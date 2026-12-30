package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/vmcost"
)

// PutCloudCosts replaces what is stored for every day in rows, which has each
// day, service and region once.
func (s *Store) PutCloudCosts(ctx context.Context, rows []api.CloudCostRow, now time.Time) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	cleared := map[string]bool{}
	for _, r := range rows {
		if !cleared[r.Day] {
			cleared[r.Day] = true
			if _, err := tx.ExecContext(ctx, `DELETE FROM cloud_costs WHERE day = ?`, r.Day); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO cloud_costs (day, service, region, usd, imported_at) VALUES (?, ?, ?, ?, ?)`,
			r.Day, r.Service, r.Region, r.USD, Unix(now)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// CloudCosts are the billed costs of the last month that has any, without
// estimates.
func (s *Store) CloudCosts(ctx context.Context) (*api.CloudCosts, error) {
	out := &api.CloudCosts{Days: []api.CloudCostDay{}, Services: []api.CloudCostPart{}, Regions: []api.CloudCostPart{}}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var last string
	var at int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(day), ''), COALESCE(MAX(imported_at), 0) FROM cloud_costs`).Scan(&last, &at); err != nil || last == "" {
		return out, err
	}
	imported := Time(at)
	out.ImportedAt, out.Month = &imported, last[:len("2026-05")]
	if err := tx.QueryRowContext(ctx, `SELECT SUM(usd) FROM cloud_costs WHERE day >= ?`, last[:len("2026")]).Scan(&out.YearUSD); err != nil {
		return nil, err
	}
	parts := func(column, order string) ([]api.CloudCostPart, error) {
		rows, err := tx.QueryContext(ctx, `SELECT `+column+`, SUM(usd) FROM cloud_costs WHERE day >= ? GROUP BY 1 ORDER BY `+order, out.Month)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		list := []api.CloudCostPart{}
		for rows.Next() {
			var p api.CloudCostPart
			if err := rows.Scan(&p.Name, &p.USD); err != nil {
				return nil, err
			}
			list = append(list, p)
		}
		return list, rows.Err()
	}
	rows, err := tx.QueryContext(ctx, `SELECT day, SUM(usd), day >= date(MAX(imported_at), 'unixepoch', '-1 day')
		FROM cloud_costs WHERE day >= ? GROUP BY day ORDER BY day DESC`, out.Month)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var d api.CloudCostDay
		if err := rows.Scan(&d.Day, &d.USD, &d.Provisional); err != nil {
			return nil, err
		}
		out.Days = append(out.Days, d)
		out.MonthUSD += d.USD
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if out.Services, err = parts("service", "2 DESC, 1"); err != nil {
		return nil, err
	}
	out.Regions, err = parts("region", "2 DESC, 1")
	return out, err
}

// MachineDay is what one machine's recorded hours of one UTC day add up to.
type MachineDay struct {
	MachineOn
	Day time.Time
}

// MachineDays are the recorded hours per machine and UTC day in [from, to), for
// every machine and day, also with none.
func (s *Store) MachineDays(ctx context.Context, from, to time.Time) ([]MachineDay, error) {
	rows, err := s.DB.QueryContext(ctx, `WITH RECURSIVE days(at) AS (SELECT ?1 WHERE ?1 < ?2 UNION ALL SELECT at + 86400 FROM days WHERE at + 86400 < ?2)
		SELECT d.at, m.id, m.display_name, m.created_at, COALESCE(m.revoked_at, 0), COALESCE(SUM(h.on_s), 0), COALESCE(SUM(h.idle_s), 0)
		FROM days d CROSS JOIN machines m LEFT JOIN machine_hours h ON h.machine_id = m.id AND h.hour >= d.at AND h.hour < d.at + 86400
		GROUP BY d.at, m.id ORDER BY d.at, m.id`, Unix(vmcost.DayStart(from, time.UTC)), Unix(to))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MachineDay
	for rows.Next() {
		var d MachineDay
		var at int64
		if err := rows.Scan(&at, &d.ID, &d.Name, &d.CreatedAt, &d.RevokedAt, &d.OnS, &d.IdleS); err != nil {
			return nil, err
		}
		d.Day = Time(at)
		out = append(out, d)
	}
	return out, rows.Err()
}

// FleetRuns counts the CI runs with a job created since from that ran on a
// machine of ours.
func (s *Store) FleetRuns(ctx context.Context, from time.Time) (n int, err error) {
	err = s.DB.QueryRowContext(ctx, `SELECT COUNT(DISTINCT run_id) FROM jobs INDEXED BY jobs_by_created
		WHERE created_at >= ? AND ran_on = '`+api.RanOnFleet+`' AND `+countedJob(""), Unix(from)).Scan(&n)
	return n, err
}
