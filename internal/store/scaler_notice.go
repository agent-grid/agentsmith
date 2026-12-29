package store

import (
	"context"
	"os"
	"os/user"
	"runtime"
	"strconv"
	"time"
)

// Informational only. Resolve once per request, before taking the write
// lock. Neither the account nor the read time is part of the replay key.
type exclusionOrigin struct {
	uid      int64
	name     string
	recorded int64
}

func reportedUID(s string, present bool, owner int) int64 {
	if !present {
		return int64(owner)
	}
	// ParseUint with base 10 accepts only decimal digits. The largest
	// uint32 is the reserved uid -1.
	u, err := strconv.ParseUint(s, 10, 32)
	if err != nil || u == 1<<32-1 {
		return -1
	}
	return int64(u)
}

func noticeOrigin(now time.Time) exclusionOrigin {
	o := exclusionOrigin{uid: -1, recorded: Unix(now)}
	if runtime.GOOS == "windows" {
		if u, err := user.Current(); err == nil {
			o.name = u.Username
		}
		return o
	}
	value, present := os.LookupEnv("SUDO_UID")
	o.uid = reportedUID(value, present, os.Geteuid())
	if o.uid >= 0 {
		if u, err := user.LookupId(strconv.FormatInt(o.uid, 10)); err == nil {
			o.name = u.Username
		}
	}
	return o
}

// ExclusionNotice is private. Shared views must construct their own text.
// Neither the credential nor the VM resource path is needed here.
type ExclusionNotice struct {
	ID, MachineID string
	Recorded, UID int64
	Name, Reason  string
	Repair, Ended bool
}

func (s *Store) ExclusionNotices(ctx context.Context, after time.Time) ([]ExclusionNotice, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, machine_id, recorded, by_uid, by_name,
		reason, digest IS NULL, ended != 0 FROM scaler_exclusions
		WHERE recorded > ? ORDER BY recorded DESC, acquired DESC, id`, max(0, Unix(after)))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ExclusionNotice
	for rows.Next() {
		var n ExclusionNotice
		if err := rows.Scan(&n.ID, &n.MachineID, &n.Recorded, &n.UID, &n.Name, &n.Reason, &n.Repair, &n.Ended); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}
