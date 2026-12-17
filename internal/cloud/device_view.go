package cloud

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/agent-grid/agentsmith/internal/api"
)

type deviceMetrics struct {
	CPUPct  *float64 `json:"cpu_pct"`
	MemPct  *float64 `json:"mem_pct"`
	DiskPct *float64 `json:"disk_pct"`
}

type deviceSample struct {
	At int64 `json:"at"`
	deviceMetrics
}

type deviceView struct {
	ID       string `json:"id"`
	Alias    string `json:"alias"`
	Mode     string `json:"mode"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	LastSeen int64  `json:"last_seen"`
	Online   bool   `json:"online"`
	deviceMetrics
	Discovery   string             `json:"discovery"`
	Busy        *bool              `json:"busy"`
	RunnerCount *int               `json:"runner_count"`
	BusyCount   *int               `json:"busy_count"`
	Runners     []api.ReportRunner `json:"runners"`
}

type deviceList struct {
	Devices []deviceView `json:"devices"`
}

type deviceHistory struct {
	deviceView
	Samples []deviceSample `json:"samples"`
}

// Counts are available even when the caller cannot read a single repository.
// Unknown discovery is distinct from a successful scan with zero runners.
func (v *deviceView) setRunners(raw string) error {
	v.Runners = []api.ReportRunner{}
	if v.Discovery != "known" {
		return nil
	}
	if err := json.Unmarshal([]byte(raw), &v.Runners); err != nil {
		return err
	}
	total, busy := len(v.Runners), 0
	for _, runner := range v.Runners {
		if runner.Busy {
			busy++
		}
	}
	active := busy > 0
	v.Busy, v.RunnerCount, v.BusyCount = &active, &total, &busy
	return nil
}

func (v *deviceView) filterRunners(allowed map[string]bool) {
	visible := []api.ReportRunner{}
	for _, r := range v.Runners {
		if allowed[strings.ToLower(r.Repo)] {
			visible = append(visible, r)
		}
	}
	v.Runners = visible
}

func readDevices(ctx context.Context, db *sql.DB, id string, now int64) ([]deviceView, error) {
	installed, err := hasDeviceJournal(ctx, db)
	if err != nil {
		return nil, err
	}
	query := `SELECT id,alias,mode,os,arch,last_seen,cpu_pct,mem_pct,disk_pct,discovery,runners FROM devices WHERE 1`
	if installed {
		query += " AND NOT EXISTS(SELECT 1 FROM device_changes WHERE device_id=devices.id)"
	}
	var args []any
	if id != "" {
		query += " AND id=?"
		args = append(args, id)
	}
	rows, err := db.QueryContext(ctx, query+" ORDER BY alias COLLATE NOCASE,id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	devices := []deviceView{}
	for rows.Next() {
		var d deviceView
		var raw string
		if err := rows.Scan(&d.ID, &d.Alias, &d.Mode, &d.OS, &d.Arch, &d.LastSeen,
			&d.CPUPct, &d.MemPct, &d.DiskPct, &d.Discovery, &raw); err != nil {
			return nil, err
		}
		d.Online = d.LastSeen > 0 && d.LastSeen <= now && now-d.LastSeen < deviceSkew
		// The maintenance job runs hourly. Apply the rolling window on reads
		// too, including to the last observation of a long-offline device.
		if d.LastSeen <= now-deviceRetention {
			d.deviceMetrics = deviceMetrics{}
			d.Discovery = "unknown"
		}
		if err := d.setRunners(raw); err != nil {
			return nil, err
		}
		devices = append(devices, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if id != "" && len(devices) == 0 {
		return nil, sql.ErrNoRows
	}
	return devices, nil
}

func readDeviceSamples(ctx context.Context, db *sql.DB, id string, now int64) ([]deviceSample, error) {
	rows, err := db.QueryContext(ctx, `SELECT at,cpu_pct,mem_pct,disk_pct FROM device_samples
 WHERE device_id=? AND at>? ORDER BY minute`, id, now-deviceRetention)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	samples := []deviceSample{}
	for rows.Next() {
		var point deviceSample
		if err := rows.Scan(&point.At, &point.CPUPct, &point.MemPct, &point.DiskPct); err != nil {
			return nil, err
		}
		samples = append(samples, point)
	}
	return samples, rows.Err()
}

func (s *Server) getDevices(w http.ResponseWriter, r *http.Request) {
	uid, wid, ok := s.access(r, false)
	if !ok {
		fail(w, 404, "not_found")
		return
	}
	ctx, id := r.Context(), r.PathValue("id")
	var devices []deviceView
	var samples []deviceSample
	err := s.fleet(ctx, wid, func(db *sql.DB) error {
		now := s.Now().Unix()
		var err error
		devices, err = readDevices(ctx, db, id, now)
		if err == nil && id != "" {
			samples, err = readDeviceSamples(ctx, db, id, now)
		}
		return err
	})
	if err != nil {
		deviceError(w, err)
		return
	}

	// Live authorization may itself enter fleet. Never hold the lock over
	// GitHub I/O. Fail closed for every role and recheck membership afterward.
	var allowed map[string]bool
	for _, d := range devices {
		if len(d.Runners) > 0 {
			allowed = s.githubRepos(ctx, uid, wid)
			break
		}
	}
	// Revocation may have committed while repository access was checked.
	// Revalidate the workspace's history grants before returning samples.
	if len(devices) > 0 {
		grants, err := s.deviceHistoryIDs(ctx, wid)
		if err != nil {
			deviceError(w, err)
			return
		}
		visible := devices[:0]
		for _, d := range devices {
			if grants[d.ID] {
				d.filterRunners(allowed)
				visible = append(visible, d)
			}
		}
		devices = visible
		if id != "" && len(devices) == 0 {
			fail(w, 404, "not_found")
			return
		}
	}
	if user, workspace, ok := s.access(r, false); !ok || user != uid || workspace != wid {
		fail(w, 404, "not_found")
		return
	}
	if id != "" {
		send(w, 200, struct {
			Device  deviceView     `json:"device"`
			Samples []deviceSample `json:"samples"`
		}{devices[0], samples})
		return
	}
	send(w, 200, deviceList{Devices: devices})
}

// deviceSnapshot is the owner export. Never give exports runner mappings,
// even for owners with a live grant. Include the full retained metric series.
func deviceSnapshot(ctx context.Context, db *sql.DB, now int64) (any, error) {
	devices, err := readDevices(ctx, db, "", now)
	if err != nil {
		return nil, err
	}
	result := struct {
		Devices []deviceHistory `json:"devices"`
	}{Devices: make([]deviceHistory, 0, len(devices))}
	for _, d := range devices {
		d.filterRunners(nil)
		samples, err := readDeviceSamples(ctx, db, d.ID, now)
		if err != nil {
			return nil, err
		}
		result.Devices = append(result.Devices, deviceHistory{d, samples})
	}
	return result, nil
}
