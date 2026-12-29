package store

// Drain (#78, SPEC.md §3.4): the intent, the agent's report, the ready
// streak, the reboot return, history rows and the audit log. Every change of
// the intent, its history row and its audit row happen in one transaction,
// from the CLI and from HTTP alike.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// Drain timing (SPEC.md §3.4).
const (
	// RebootSilence is how long the server must see no heartbeat before a new
	// boot can end an until-reboot drain.
	RebootSilence = 30 * time.Second
	// ReadyFresh is how recent the last clean scan must be for "drained".
	ReadyFresh = 30 * time.Second
	// DrainStartsPerHour limits dashboard and MCP drain starts per machine.
	DrainStartsPerHour = 6
	MCPDrainCap        = 2
)

// Report flag bits (machines.drain_reported_flags).
const (
	flagOverride    = 1
	flagLimitedView = 2
	flagRebooted    = 4
	flagLauncher    = 8  // a launcher of no known runner still runs
	flagUnreported  = 16 // the latest heartbeat failed its scan or did not fit: the stored report is last known
)

// StopSkew is the tolerance when a stop's time, corrected for the agent's
// clock, is compared with the drain's request.
const StopSkew = 10 * time.Second

// HeartbeatContext is what the server knows about a heartbeat beyond its
// body.
type HeartbeatContext struct {
	// Since is when this server process started: a silence that began
	// before it was not seen by this server.
	Since time.Time
	// SentClamped: the agent's sent_at was missing or too far in the future
	// and the server rewrote it. Such a sent_at orders nothing.
	SentClamped bool
	// AgentSentAt is sent_at as the agent sent it (zero when missing). The
	// gap to the receipt time estimates the agent's clock skew.
	AgentSentAt time.Time
}

// Audit actors and actions.
const (
	ActorDashboard = "dashboard"
	ActorCLI       = "cli"
	ActorAgent     = "agent"
	ActorServer    = "server" // by itself: on-demand VMs

	ActionDrain        = "drain"
	ActionUntilChanged = "until_changed"
	ActionUndrain      = "undrain"
	ActionRebootReturn = "reboot_return"
	ActionLocalUndrain = "local_undrain"
	ActionRevoke       = "revoke"
)

// Drain errors.
var (
	// ErrNotDrained: a revoke without force of a machine that is not drained
	// by the one rule.
	ErrNotDrained  = errors.New("machine is not drained")
	ErrDrainOwner  = errors.New("drain was not started over MCP")
	ErrDrainCap    = errors.New("fleet drain limit reached")
	ErrLastServing = errors.New("no other serving machine in this pool")
)

// RateLimitError is a refused dashboard or MCP drain start.
type RateLimitError struct{ RetryAfter time.Duration }

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("too many drains of this machine; retry in %s", e.RetryAfter.Round(time.Second))
}

// queryer is what both *sql.DB and *sql.Tx offer.
type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// DrainRow is a machine's drain columns.
type DrainRow struct {
	Desired        string
	Until          string
	Rev            int64
	RequestedAt    *time.Time
	RequestedBy    string
	UntilChangedAt *time.Time
	Boot           string
	SilenceAt      *time.Time
	Capable        bool
	ReportedRev    *int64
	ReportedState  string
	ReportedAt     *time.Time
	Override       bool
	LimitedView    bool
	Rebooted       bool
	Launcher       bool // a launcher of no known runner still runs
	// Unreported: the latest heartbeat carried no usable report (a failed
	// scan, or a state that does not fit), so the stored one is last known.
	// An older or repeated heartbeat never sets it.
	Unreported bool
	// Acked: a heartbeat acknowledged this rev. The baseline is set from the
	// first acknowledgement, never taken as proof of one.
	Acked        bool
	ReportedBoot string
	DrainedAt    *time.Time
	ReadyRev     *int64
	ReadyScans   int
	ReadySentAt  *time.Time
	ReadyAt      *time.Time
	// Name and LastSeenAt come from the machine row, for display.
	Name       string
	LastSeenAt *time.Time
	Revoked    bool
	// RejectedLastAt is the latest refused (426) heartbeat while it lasts.
	RejectedLastAt *time.Time
}

// Refused reports a current protocol refusal: one recorded at or after the
// last accepted heartbeat (the "current" rule of MachineRow.Current).
func (d DrainRow) Refused() bool {
	return d.RejectedLastAt != nil && (d.LastSeenAt == nil || !d.RejectedLastAt.Before(*d.LastSeenAt))
}

// Draining reports whether the intent is drain.
func (d DrainRow) Draining() bool { return d.Desired == api.DesiredDrain }

// Applied reports whether the agent's stored report is for the current rev.
func (d DrainRow) Applied() bool { return d.ReportedRev != nil && *d.ReportedRev == d.Rev }

const drainCols = `drain_desired, drain_until, drain_rev, drain_requested_at, drain_requested_by, drain_until_changed_at,
	drain_boot, drain_silence_at, drain_capable, drain_reported_rev, COALESCE(drain_reported_state, ''), drain_reported_at,
	drain_reported_flags, drain_reported_boot, drained_at, drain_ready_rev, drain_ready_scans, drain_ready_sent_at,
	drain_ready_at, display_name, last_seen_at, revoked_at IS NOT NULL, rejected_last_at, drain_acked`

func scanDrain(sc interface{ Scan(...any) error }) (DrainRow, error) {
	var d DrainRow
	var req, changed, silence, repAt, drained, readySent, readyAt, seen, rejected sql.NullInt64
	var repRev, readyRev sql.NullInt64
	var flags int
	err := sc.Scan(&d.Desired, &d.Until, &d.Rev, &req, &d.RequestedBy, &changed, &d.Boot, &silence, &d.Capable,
		&repRev, &d.ReportedState, &repAt, &flags, &d.ReportedBoot, &drained, &readyRev, &d.ReadyScans,
		&readySent, &readyAt, &d.Name, &seen, &d.Revoked, &rejected, &d.Acked)
	if errors.Is(err, sql.ErrNoRows) {
		return d, ErrNotFound
	}
	if err != nil {
		return d, err
	}
	d.RequestedAt, d.UntilChangedAt, d.SilenceAt = NullTime(req), NullTime(changed), NullTime(silence)
	d.ReportedAt, d.DrainedAt, d.ReadySentAt, d.ReadyAt = NullTime(repAt), NullTime(drained), NullTime(readySent), NullTime(readyAt)
	d.LastSeenAt, d.RejectedLastAt = NullTime(seen), NullTime(rejected)
	if repRev.Valid {
		d.ReportedRev = &repRev.Int64
	}
	if readyRev.Valid {
		d.ReadyRev = &readyRev.Int64
	}
	d.Override, d.LimitedView, d.Rebooted = flags&flagOverride != 0, flags&flagLimitedView != 0, flags&flagRebooted != 0
	d.Launcher, d.Unreported = flags&flagLauncher != 0, flags&flagUnreported != 0
	return d, nil
}

func loadDrain(ctx context.Context, q queryer, id string) (DrainRow, error) {
	return scanDrain(q.QueryRowContext(ctx, `SELECT `+drainCols+` FROM machines WHERE id = ?`, id))
}

// MachineDrain returns a machine's drain columns, revoked or not.
func (s *Store) MachineDrain(ctx context.Context, id string) (DrainRow, error) {
	return loadDrain(ctx, s.DB, id)
}

// ---------------------------------------------------------------------------
// The one rule for "safe to reboot"

// drainReady is the server's half of "drained" (SPEC.md §3.4): the ready
// streak holds two or more distinct, ordered clean scans for the current rev,
// the last received at most 30 s ago, and GitHub shows no job in progress for
// the machine or its runners. The machine page, Overview, `server drain
// --wait` and revoke all read it; nothing else decides "drained".
func drainReady(ctx context.Context, q queryer, id string, d DrainRow, now time.Time) (bool, error) {
	// A current refusal (426) makes the machine not current: its readiness
	// cannot be read as fresh.
	if !d.Draining() || d.Refused() || d.ReadyRev == nil || *d.ReadyRev != d.Rev || d.ReadyScans < 2 || d.ReadyAt == nil ||
		now.Sub(*d.ReadyAt) > ReadyFresh || now.Before(d.ReadyAt.Add(-time.Second)) {
		return false, nil
	}
	busy, err := gitHubJobInProgress(ctx, q, id)
	return !busy && err == nil, err
}

// DrainReady applies the one rule to a machine now.
func (s *Store) DrainReady(ctx context.Context, id string, now time.Time) (bool, error) {
	d, err := loadDrain(ctx, s.DB, id)
	if err != nil {
		return false, err
	}
	return drainReady(ctx, s.DB, id, d, now)
}

// gitHubJobInProgress: GitHub shows a job in progress for the machine, or for
// one of its managed runners' GitHub ids. A job on a runner the agent only
// observes (matched by GitHub id or name) is left out: observed runners never
// hold a drain back (#122). A job a managed runner also matches (a shared
// name or id) always counts. The poller's view can be a poll old, so this only
// ever withholds "safe".
func gitHubJobInProgress(ctx context.Context, q queryer, id string) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs j WHERE j.status = 'in_progress' AND (j.machine_id = ?
		OR EXISTS (SELECT 1 FROM runners k WHERE k.machine_id = ? AND k.managed = 1 AND k.github_runner_id IS NOT NULL
			AND k.github_runner_id = j.runner_id AND `+runnerScopeFits("k")+`))
		AND (EXISTS (SELECT 1 FROM runners m WHERE m.machine_id = ? AND m.managed = 1 AND `+runnerMatchesJob("m")+`)
		OR NOT EXISTS (SELECT 1 FROM runners r WHERE r.machine_id = ? AND r.managed = 0 AND `+runnerMatchesJob("r")+`))`, id, id, id, id).Scan(&n)
	return n > 0, err
}

// runnerScopeFits: runner alias a can have run job j. GitHub numbers repo
// runners (ids and names) per repository, so an id or name match counts for
// a runner registered to another repo only when that is certain (#186): a
// well-formed owner/repo scope must be j's repo. Any other scope is unknown
// and still counts: empty, malformed, or without a slash. For observed
// runners this is never less cautious than before #186: an unknown scope
// matches as every runner did. A bare owner (an org runner) cannot
// be told apart from the systemd unit-name form discovery records for an
// observed runner (actions.runner.<owner>-<repo>.<name>.service gives
// "<owner>-<repo>"), so both are unknown.
func runnerScopeFits(a string) string {
	return `(NOT ` + runnerScopeKnown(a) + ` OR LOWER(` + a + `.scope) = j.repo)`
}

// runnerScopeKnown: the scope of runner alias a is a well-formed owner/repo.
func runnerScopeKnown(a string) string {
	sc := a + `.scope`
	return `(instr(` + sc + `, '/') > 1 AND substr(` + sc + `, instr(` + sc + `, '/') + 1) <> ''
		AND instr(substr(` + sc + `, instr(` + sc + `, '/') + 1), '/') = 0 AND ` + sc + ` NOT GLOB '*[^A-Za-z0-9._/-]*')`
}

// runnerMatchesJob: runner alias a is the runner GitHub says runs job j.
func runnerMatchesJob(a string) string {
	return `((` + a + `.github_runner_id IS NOT NULL AND ` + a + `.github_runner_id = j.runner_id) OR (` + a + `.name <> '' AND ` + a + `.name = j.runner_name)) AND ` + runnerScopeFits(a)
}

// ObservedRunnersWithGitHubJob returns the root hashes of the machine's
// observed runners GitHub shows running a job, matched by GitHub runner id or
// name (in the job's repo or owner), never by an id or name a managed runner
// of the machine also has.
func (s *Store) ObservedRunnersWithGitHubJob(ctx context.Context, id string) (map[string]bool, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT DISTINCT r.root_hash FROM runners r JOIN jobs j ON j.status = 'in_progress' AND `+runnerMatchesJob("r")+`
		WHERE r.machine_id = ? AND r.managed = 0 AND NOT EXISTS (SELECT 1 FROM runners m WHERE m.machine_id = ? AND m.managed = 1 AND `+runnerMatchesJob("m")+`)`, id, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		out[h] = true
	}
	return out, rows.Err()
}

// GitHubJobInProgress is gitHubJobInProgress on the store.
func (s *Store) GitHubJobInProgress(ctx context.Context, id string) (bool, error) {
	return gitHubJobInProgress(ctx, s.DB, id)
}

// ---------------------------------------------------------------------------
// Heartbeats

var bootHash = regexp.MustCompile(`^[0-9a-f]{12}$`)

func validReportState(s string) bool {
	switch s {
	case api.ReportServing, api.ReportDraining, api.ReportIdle, api.ReportDrained:
		return true
	}
	return false
}

// drainHoldsSQL is whether machines m has a drain that holds: every drain but
// one undone on the machine itself (api.DrainOverridden, as drainView decides
// it: the agent's report for the current rev says serving by a local undrain).
// Every count of machines and runners goes by this, never by the intent alone
// (#678), and so does the waiting picture the pages show (#682). What the scaler,
// burst, routing, runner orders and the drain limits read is the intent.
const drainHoldsSQL = `(m.drain_desired = 'drain' AND NOT (COALESCE(m.drain_reported_rev = m.drain_rev, 0) AND COALESCE(m.drain_reported_state, '') = '` + api.ReportServing + `' AND m.drain_reported_flags & 1 <> 0))`

// reportFits: the report's state fits the instruction (SPEC.md §5.1).
func reportFits(desired string, r *api.DrainReport) bool {
	switch desired {
	case api.DesiredServe:
		return r.State == api.ReportServing
	case api.DesiredDrain:
		return r.State == api.ReportDraining || r.State == api.ReportIdle || r.State == api.ReportDrained ||
			(r.State == api.ReportServing && r.Override)
	}
	return false
}

// cleanSnapshot: complete, and shows no managed runner listening, busy or
// in a drain state other than stopped. Runners the agent only observes are
// left out (#122): they keep running and never hold a drain back.
func cleanSnapshot(hb api.Heartbeat) bool {
	if !hb.RunnersOK {
		return false
	}
	for _, r := range hb.Runners {
		if r.Managed && (r.Listener || r.Busy || r.Drain != api.RunnerStopped) {
			return false
		}
	}
	return true
}

// newRev is the Unix ms of now, forced above the previous rev.
func newRev(prev int64, now time.Time) int64 {
	return max(now.UnixMilli(), prev+1)
}

// applyDrainHeartbeat weighs one accepted heartbeat against the machine's
// drain, inside the heartbeat's transaction, and returns the instruction for
// the reply. prevSeen is last_seen_at before this heartbeat.
func applyDrainHeartbeat(ctx context.Context, tx *sql.Tx, id string, now time.Time, hc HeartbeatContext, prevSeen sql.NullInt64,
	hb api.Heartbeat, snapshotApplied bool) (api.DrainOrder, error) {
	d, err := loadDrain(ctx, tx, id)
	if err != nil {
		return api.DrainOrder{}, err
	}
	// The ordering watermark: the newest usable sent_at weighed so far. It
	// only moves forward, also across a disagreement. A sent_at the server
	// had to rewrite (missing, or too far in the future) is not usable: it
	// orders nothing, so it can never extend the streak or move a boot.
	sent := Unix(hb.SentAt)
	usable := !hc.SentClamped
	newest := usable && (d.ReadySentAt == nil || sent > Unix(*d.ReadySentAt))
	ordered := usable && (d.ReadySentAt == nil || sent >= Unix(*d.ReadySentAt))
	if usable {
		if _, err := tx.ExecContext(ctx, `UPDATE machines SET drain_ready_sent_at = MAX(COALESCE(drain_ready_sent_at, ?), ?) WHERE id = ?`,
			sent, sent, id); err != nil {
			return api.DrainOrder{}, err
		}
	}
	// A silence counts only when the server saw all of it: it ended with
	// this heartbeat and began after this server process started.
	silenceEnded := prevSeen.Valid && now.Unix()-prevSeen.Int64 >= int64(RebootSilence/time.Second) &&
		(hc.Since.IsZero() || prevSeen.Int64 >= hc.Since.Unix())
	if silenceEnded {
		if _, err := tx.ExecContext(ctx, `UPDATE machines SET drain_silence_at = ? WHERE id = ?`, Unix(now), id); err != nil {
			return api.DrainOrder{}, err
		}
	}
	order := func() api.DrainOrder { return api.DrainOrder{Desired: d.Desired, Rev: d.Rev} }
	rep := hb.Drain
	if rep == nil {
		// A legacy agent (or a downgrade): clear the report and end the streak.
		_, err := tx.ExecContext(ctx, `UPDATE machines SET drain_capable = 0, drain_reported_rev = NULL, drain_reported_state = NULL,
			drain_reported_at = NULL, drain_reported_flags = 0, `+resetStreak+` WHERE id = ?`, id)
		return order(), err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE machines SET drain_capable = 1 WHERE id = ?`, id); err != nil {
		return api.DrainOrder{}, err
	}
	// The boot counts only from an ordered heartbeat: an older report never
	// moves the latest boot, the baseline, or a return.
	boot := ""
	if bootHash.MatchString(rep.Boot) && ordered {
		boot = rep.Boot
		if _, err := tx.ExecContext(ctx, `UPDATE machines SET drain_reported_boot = ? WHERE id = ?`, boot, id); err != nil {
			return api.DrainOrder{}, err
		}
	}
	forCurrent := rep.Rev != nil && *rep.Rev == d.Rev

	// Stops first, so no transition below can lose them. They are kept with
	// the drain that issued them, even when an undrain closed its interval.
	if rep.Rev != nil && hb.RunnersOK && (rep.State == api.ReportDraining || rep.State == api.ReportIdle || rep.State == api.ReportDrained) {
		if err := recordStops(ctx, tx, id, *rep.Rev, now, hb.Runners); err != nil {
			return api.DrainOrder{}, err
		}
	}

	if d.Draining() && forCurrent && ordered {
		// The reboot return: until reboot, this rev acknowledged by an
		// earlier heartbeat, a new boot from an ordered report, and a silence
		// the server saw itself, ended by this heartbeat.
		if d.Until == api.UntilReboot && d.Acked && boot != "" && d.Boot != "" && boot != d.Boot && silenceEnded {
			rev := newRev(d.Rev, now)
			if err := setIntent(ctx, tx, id, d, api.DesiredServe, "", rev, now); err != nil {
				return api.DrainOrder{}, err
			}
			if err := endDrain(ctx, tx, id, now, ActionRebootReturn); err != nil {
				return api.DrainOrder{}, err
			}
			if err := audit(ctx, tx, now, ActorAgent, ActionRebootReturn, id, auditDetail{PrevRev: d.Rev, Rev: rev, Name: d.Name}); err != nil {
				return api.DrainOrder{}, err
			}
			return api.DrainOrder{Desired: api.DesiredServe, Rev: rev}, nil
		}
		switch {
		case !d.Acked:
			// The first acknowledgement of this rev: its boot is the
			// baseline, whatever an until edit copied before it.
			if _, err := tx.ExecContext(ctx, `UPDATE machines SET drain_acked = 1, drain_boot = ? WHERE id = ?`, boot, id); err != nil {
				return api.DrainOrder{}, err
			}
		case boot != "" && d.Boot == "":
			if _, err := tx.ExecContext(ctx, `UPDATE machines SET drain_boot = ? WHERE id = ?`, boot, id); err != nil {
				return api.DrainOrder{}, err
			}
		case boot != "" && boot != d.Boot && d.Until == api.UntilReboot:
			// A reboot faster than the silence: no automatic return. The new
			// boot becomes the baseline, so only the next real reboot returns.
			if _, err := tx.ExecContext(ctx, `UPDATE machines SET drain_boot = ?, drain_reported_flags = drain_reported_flags | ? WHERE id = ?`,
				boot, flagRebooted, id); err != nil {
				return api.DrainOrder{}, err
			}
		}
	}

	// Store the report for display only when it is for the current rev, the
	// same heartbeat's snapshot was accepted, and its state fits.
	if forCurrent && snapshotApplied && validReportState(rep.State) && reportFits(d.Desired, rep) {
		flags := 0
		if rep.Override {
			flags |= flagOverride
		}
		if rep.LimitedView {
			flags |= flagLimitedView
		}
		if rep.Launchers > 0 {
			flags |= flagLauncher
		}
		if _, err := tx.ExecContext(ctx, `UPDATE machines SET drain_reported_rev = ?, drain_reported_state = ?, drain_reported_at = ?,
			drain_reported_flags = ? | CASE WHEN drain_reported_rev = ? THEN drain_reported_flags & ? ELSE 0 END WHERE id = ?`,
			d.Rev, rep.State, Unix(now), flags, d.Rev, flagRebooted, id); err != nil {
			return api.DrainOrder{}, err
		}
	}

	// A scan that failed, or a report that does not fit, leaves the stored
	// report as last known. An older heartbeat whose snapshot the store
	// declined says nothing new and changes nothing here.
	if !hb.RunnersOK || (forCurrent && snapshotApplied && !(validReportState(rep.State) && reportFits(d.Desired, rep))) {
		if _, err := tx.ExecContext(ctx, `UPDATE machines SET drain_reported_flags = drain_reported_flags | ? WHERE id = ?`, flagUnreported, id); err != nil {
			return api.DrainOrder{}, err
		}
	}

	// A local undrain: shown, one audit row per rev, the interval ends. The
	// intent never changes.
	if d.Draining() && forCurrent && rep.State == api.ReportServing && rep.Override {
		res, err := tx.ExecContext(ctx, `UPDATE drains SET ended_at = ?, end_reason = ? WHERE machine_id = ? AND rev = ? AND ended_at IS NULL`,
			Unix(now), ActionLocalUndrain, id, d.Rev)
		if err != nil {
			return api.DrainOrder{}, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			if err := audit(ctx, tx, now, ActorAgent, ActionLocalUndrain, id, auditDetail{Rev: d.Rev, Name: d.Name}); err != nil {
				return api.DrainOrder{}, err
			}
		}
	}

	// The ready streak. A clean scan extends it only when its sent_at is
	// usable and newer than every heartbeat weighed before, and its snapshot
	// was the one the store kept. A clean scan that fails only those checks
	// (a repeat, an older or a rewritten one) changes nothing. Anything else
	// ends the streak at once, whatever its sent_at.
	clean := d.Draining() && forCurrent && rep.State == api.ReportDrained && !rep.LimitedView && !rep.Override && cleanSnapshot(hb)
	if !clean {
		_, err := tx.ExecContext(ctx, `UPDATE machines SET `+resetStreak+` WHERE id = ?`, id)
		return order(), err
	}
	if !newest || !snapshotApplied {
		return order(), nil
	}
	switch {
	case d.ReadyRev != nil && *d.ReadyRev == d.Rev && d.ReadyScans > 0:
		if _, err := tx.ExecContext(ctx, `UPDATE machines SET drain_ready_scans = drain_ready_scans + 1,
			drain_ready_at = ? WHERE id = ?`, Unix(now), id); err != nil {
			return api.DrainOrder{}, err
		}
		if d.ReadyScans+1 == 2 {
			if _, err := tx.ExecContext(ctx, `UPDATE machines SET drained_at = ? WHERE id = ?`, Unix(now), id); err != nil {
				return api.DrainOrder{}, err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE drains SET drained_at = COALESCE(drained_at, ?) WHERE machine_id = ? AND rev = ? AND ended_at IS NULL`,
				Unix(now), id, d.Rev); err != nil {
				return api.DrainOrder{}, err
			}
		}
	default:
		if _, err := tx.ExecContext(ctx, `UPDATE machines SET drain_ready_rev = ?, drain_ready_scans = 1,
			drain_ready_at = ? WHERE id = ?`, d.Rev, Unix(now), id); err != nil {
			return api.DrainOrder{}, err
		}
	}
	return order(), nil
}

// resetStreak ends the streak. The ordering watermark (drain_ready_sent_at)
// stays: it never moves back.
const resetStreak = `drain_ready_rev = NULL, drain_ready_scans = 0, drain_ready_at = NULL`

// recordStops keeps every stop of the drain that issued rev with its history
// row, open or closed, so it outlives the runner and a racing undrain. It
// runs for every heartbeat that carries runners, whatever its snapshot's
// freshness. Signal times arrive corrected for the agent's clock skew.
func recordStops(ctx context.Context, tx *sql.Tx, id string, rev int64, now time.Time, runners []api.RunnerState) error {
	for _, r := range runners {
		if r.SignalledAt == nil {
			continue
		}
		if _, err := recordStop(ctx, tx, id, now, stopEvidence{Rev: rev, RootHash: r.RootHash, Name: r.Name, GitHubRunnerID: r.GitHubRunnerID,
			SignalledAt: *r.SignalledAt, Uncertain: r.Drain == api.RunnerUncertain, Interrupted: r.Interrupted}); err != nil {
			return err
		}
	}
	return nil
}

type stopEvidence struct {
	Rev            int64
	RootHash, Name string
	GitHubRunnerID int64
	SignalledAt    time.Time // on the server's clock, as far as known
	Uncertain      bool      // the signal was not confirmed
	Interrupted    bool
}

// recordStop stores one stop with the drain of its rev on this machine, if
// that drain exists. A stop is never discarded for its time: one that falls
// outside the drain (the agent's clock was corrected between the stop and
// the report) is kept with time_uncertain, its interruption flag intact. A
// later report with a time inside the window replaces an uncertain one.
func recordStop(ctx context.Context, tx *sql.Tx, id string, now time.Time, st stopEvidence) (bool, error) {
	var drainID, requested int64
	err := tx.QueryRowContext(ctx, `SELECT id, requested_at FROM drains WHERE machine_id = ? AND rev = ?`, id, st.Rev).Scan(&drainID, &requested)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	timeUncertain := st.SignalledAt.Before(Time(requested).Add(-StopSkew)) || st.SignalledAt.After(now.Add(StopSkew))
	var gid any
	if st.GitHubRunnerID != 0 {
		gid = st.GitHubRunnerID
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO drain_stops (drain_id, root_hash, name, github_runner_id, signalled_at, uncertain, interrupted, time_uncertain)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(drain_id, root_hash) DO UPDATE SET
		name = CASE WHEN excluded.name <> '' THEN excluded.name ELSE drain_stops.name END,
		github_runner_id = COALESCE(excluded.github_runner_id, drain_stops.github_runner_id),
		signalled_at = CASE WHEN drain_stops.time_uncertain = 1 AND excluded.time_uncertain = 0 THEN excluded.signalled_at ELSE drain_stops.signalled_at END,
		time_uncertain = MIN(drain_stops.time_uncertain, excluded.time_uncertain),
		uncertain = MAX(drain_stops.uncertain, excluded.uncertain), interrupted = MAX(drain_stops.interrupted, excluded.interrupted)`,
		drainID, st.RootHash, st.Name, gid, Unix(st.SignalledAt), st.Uncertain, st.Interrupted, timeUncertain)
	return err == nil, err
}

// recordReportedStops stores the stop reservations the agent reports in its
// drain report, of any rev, and returns the ones stored for the reply.
func recordReportedStops(ctx context.Context, tx *sql.Tx, id string, now time.Time, hc HeartbeatContext, rep *api.DrainReport) ([]api.StopAck, error) {
	if rep == nil {
		return nil, nil
	}
	var skew time.Duration
	if !hc.AgentSentAt.IsZero() {
		skew = now.Sub(hc.AgentSentAt)
	}
	var acks []api.StopAck
	for _, st := range rep.Stops {
		ok, err := recordStop(ctx, tx, id, now, stopEvidence{Rev: st.Rev, RootHash: st.RootHash, Name: st.Name,
			SignalledAt: st.SignalledAt.Add(skew).UTC().Truncate(time.Second), Uncertain: st.Unsent, Interrupted: st.Interrupted})
		if err != nil {
			return nil, err
		}
		if ok {
			acks = append(acks, api.StopAck{Rev: st.Rev, RootHash: st.RootHash})
		}
	}
	return acks, nil
}

// ---------------------------------------------------------------------------
// Writes: drain, until, undrain, revoke

// DrainActor says who writes and from where. IP is recorded for the
// dashboard only: the socket peer, never a forwarded header.
type DrainActor struct {
	Actor string // ActorDashboard | ActorCLI | mcp:<token id>
	IP    string
}

// DrainChange is what a write did. Action is empty for a no-op.
type DrainChange struct {
	Action string
	Rev    int64
}

// The actor comes from the authenticated request. The original requester
// stays on the machine across until changes, even after audit retention.
func mcpTokenID(actor string) string {
	id, ok := strings.CutPrefix(actor, "mcp:")
	if !ok {
		return ""
	}
	return id
}

type auditDetail struct {
	TokenID string `json:"token_id,omitempty"`
	Until   string `json:"until,omitempty"`
	Forced  bool   `json:"forced,omitempty"`
	State   string `json:"state,omitempty"`
	PrevRev int64  `json:"prev_rev,omitempty"`
	Rev     int64  `json:"rev,omitempty"`
	Name    string `json:"name,omitempty"`
	OldName string `json:"old_name,omitempty"` // machine_rename: free text, stored as data
	NewName string `json:"new_name,omitempty"` // machine_rename
	IP      string `json:"ip,omitempty"`
}

// ActionMachineRename is the audit action of a display-name change.
const ActionMachineRename = "machine_rename"

func audit(ctx context.Context, tx *sql.Tx, now time.Time, actor, action, id string, detail auditDetail) error {
	detail.TokenID = mcpTokenID(actor)
	if actor != ActorDashboard {
		detail.IP = ""
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO audit_log (at, actor, action, machine_id, detail_json) VALUES (?, ?, ?, ?, ?)`,
		Unix(now), actor, action, id, string(raw))
	return err
}

// setIntent writes a new desired state and rev, and ends the ready streak.
func setIntent(ctx context.Context, tx *sql.Tx, id string, d DrainRow, desired, until string, rev int64, now time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE machines SET drain_desired = ?, drain_until = ?, drain_rev = ?, drain_boot = '', drain_acked = 0,
		drain_reported_flags = drain_reported_flags & ~?, `+resetStreak+` WHERE id = ?`,
		desired, until, rev, flagRebooted, id)
	return err
}

// endDrain closes the machine's open history row.
func endDrain(ctx context.Context, tx *sql.Tx, id string, now time.Time, reason string) error {
	_, err := tx.ExecContext(ctx, `UPDATE drains SET ended_at = ?, end_reason = ? WHERE machine_id = ? AND ended_at IS NULL`,
		Unix(now), reason, id)
	return err
}

func liveDrainTx(ctx context.Context, tx *sql.Tx, id string) (DrainRow, error) {
	d, err := loadDrain(ctx, tx, id)
	if err != nil {
		return d, err
	}
	if d.Revoked {
		return d, ErrNotFound
	}
	return d, nil
}

// checkMCPDrainStart runs inside SetDrain's immediate write transaction.
// Count other live intents, including pending and offline drains, regardless
// of actor. A returning peer cannot cover the pool until it applies serve.
// Exclude the target itself even when reissuing after a local override.
func checkMCPDrainStart(ctx context.Context, tx *sql.Tx, id string, now time.Time) error {
	var draining, peers int
	err := tx.QueryRowContext(ctx, `SELECT
		COUNT(CASE WHEN m.drain_desired = 'drain' THEN 1 END),
		COUNT(CASE WHEN m.os = target.os AND m.arch = target.arch
			AND m.drain_desired = 'serve' AND `+CurrentSQL+`
			AND (m.drain_capable = 0 OR m.drain_rev = 0 OR m.drain_reported_rev = m.drain_rev)
			THEN 1 END)
		FROM machines target JOIN machines m ON m.id <> target.id
		WHERE target.id = ? AND m.revoked_at IS NULL`, Unix(now.Add(-OnlineAfter)), id).Scan(&draining, &peers)
	switch {
	case err != nil:
		return err
	case draining >= MCPDrainCap:
		return ErrDrainCap
	case peers == 0:
		return ErrLastServing
	}
	return nil
}

// SetDrain is PUT drain and `server drain`: it starts a drain (a new rev and
// history row), changes until of the current one, or issues a new rev after a
// local undrain. limit applies the dashboard's start limit, counted from the
// drain audit rows of the last hour from any actor, in this transaction. The
// same until again changes nothing and writes no row.
func (s *Store) SetDrain(ctx context.Context, id, until string, by DrainActor, now time.Time, limit bool) (DrainChange, error) {
	if until != api.UntilReboot && until != api.UntilUndrain {
		return DrainChange{}, errors.New("until must be reboot or undrain")
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return DrainChange{}, err
	}
	defer func() { _ = tx.Rollback() }()
	d, err := liveDrainTx(ctx, tx, id)
	if err != nil {
		return DrainChange{}, err
	}
	overridden := d.Draining() && d.Applied() && d.Override && d.ReportedState == api.ReportServing
	if d.Draining() && !overridden && d.Until == until {
		return DrainChange{Rev: d.Rev}, nil
	}
	operate := mcpTokenID(by.Actor) != ""
	// Changing an admin drain to reboot could indirectly undrain it.
	if operate && d.Draining() && mcpTokenID(d.RequestedBy) == "" {
		return DrainChange{}, ErrDrainOwner
	}
	if d.Draining() && !overridden {
		// A change of until keeps the rev; the agent never learns it.
		q := `UPDATE machines SET drain_until = ?, drain_until_changed_at = ? WHERE id = ?`
		args := []any{until, Unix(now), id}
		if until == api.UntilReboot {
			// The baseline becomes the latest reported boot, so only a boot
			// after this change returns the machine.
			// Before the first acknowledgement the baseline is left to it.
			q = `UPDATE machines SET drain_until = ?, drain_until_changed_at = ?,
				drain_boot = CASE WHEN drain_acked = 1 THEN drain_reported_boot ELSE drain_boot END,
				drain_reported_flags = drain_reported_flags & ~? WHERE id = ?`
			args = []any{until, Unix(now), flagRebooted, id}
		}
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return DrainChange{}, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE drains SET until = ? WHERE machine_id = ? AND ended_at IS NULL`, until, id); err != nil {
			return DrainChange{}, err
		}
		if err := audit(ctx, tx, now, by.Actor, ActionUntilChanged, id, auditDetail{Until: until, Rev: d.Rev, Name: d.Name, IP: by.IP}); err != nil {
			return DrainChange{}, err
		}
		return DrainChange{Action: ActionUntilChanged, Rev: d.Rev}, tx.Commit()
	}
	if operate {
		if err := checkMCPDrainStart(ctx, tx, id, now); err != nil {
			return DrainChange{}, err
		}
	}
	if limit || operate {
		var n int
		var oldest sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), MIN(at) FROM audit_log WHERE machine_id = ? AND action = ? AND at > ?`,
			id, ActionDrain, Unix(now.Add(-time.Hour))).Scan(&n, &oldest); err != nil {
			return DrainChange{}, err
		}
		if n >= DrainStartsPerHour {
			wait := max(time.Unix(oldest.Int64, 0).Add(time.Hour).Sub(now), time.Second)
			return DrainChange{}, &RateLimitError{RetryAfter: wait}
		}
	}
	rev := newRev(d.Rev, now)
	if err := setIntent(ctx, tx, id, d, api.DesiredDrain, until, rev, now); err != nil {
		return DrainChange{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE machines SET drain_requested_at = ?, drain_requested_by = ?, drain_until_changed_at = ?,
		drain_silence_at = NULL, drained_at = NULL WHERE id = ?`, Unix(now), by.Actor, Unix(now), id); err != nil {
		return DrainChange{}, err
	}
	// After a local undrain the old row has already ended; close any other.
	if err := endDrain(ctx, tx, id, now, ActionUndrain); err != nil {
		return DrainChange{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO drains (machine_id, rev, requested_at, until) VALUES (?, ?, ?, ?)`,
		id, rev, Unix(now), until); err != nil {
		return DrainChange{}, err
	}
	if err := audit(ctx, tx, now, by.Actor, ActionDrain, id, auditDetail{Until: until, PrevRev: d.Rev, Rev: rev, Name: d.Name, IP: by.IP}); err != nil {
		return DrainChange{}, err
	}
	return DrainChange{Action: ActionDrain, Rev: rev}, tx.Commit()
}

// Undrain returns a machine to service with a new rev. It is never limited;
// a serving machine is a no-op that writes no row.
func (s *Store) Undrain(ctx context.Context, id string, by DrainActor, now time.Time) (DrainChange, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return DrainChange{}, err
	}
	defer func() { _ = tx.Rollback() }()
	d, err := liveDrainTx(ctx, tx, id)
	if err != nil {
		return DrainChange{}, err
	}
	if !d.Draining() {
		return DrainChange{Rev: d.Rev}, nil
	}
	if mcpTokenID(by.Actor) != "" && mcpTokenID(d.RequestedBy) == "" {
		return DrainChange{}, ErrDrainOwner
	}
	rev := newRev(d.Rev, now)
	if err := setIntent(ctx, tx, id, d, api.DesiredServe, "", rev, now); err != nil {
		return DrainChange{}, err
	}
	if err := endDrain(ctx, tx, id, now, ActionUndrain); err != nil {
		return DrainChange{}, err
	}
	if err := audit(ctx, tx, now, by.Actor, ActionUndrain, id, auditDetail{PrevRev: d.Rev, Rev: rev, Name: d.Name, IP: by.IP}); err != nil {
		return DrainChange{}, err
	}
	return DrainChange{Action: ActionUndrain, Rev: rev}, tx.Commit()
}

// RevokeOptions: Force revokes a machine that is not drained.
type RevokeOptions struct {
	Force bool
	DrainActor
}

// Revoke deletes the machine's credential, marks it revoked and removes its
// runners. Without Force it first checks, inside the transaction, that the
// machine is drained by the one rule (ErrNotDrained otherwise). The drain
// interval ends and one audit row is written. Samples stay until the janitor
// ages them out. Revoke never stops a runner and is never limited.
func (s *Store) Revoke(ctx context.Context, id string, now time.Time, opts RevokeOptions) error {
	write, err := s.beginCheckpoint(ctx)
	if err != nil {
		return err
	}
	defer write.close()
	tx := write.tx
	d, err := liveDrainTx(ctx, tx, id)
	if err != nil {
		return err
	}
	ready, err := drainReady(ctx, tx, id, d, now)
	if err != nil {
		return err
	}
	if !ready && !opts.Force {
		return ErrNotDrained
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE machines SET token_hash = NULL, revoked_at = ?, rejected_reason = '', rejected_since = NULL, rejected_last_at = NULL
		 WHERE id = ? AND revoked_at IS NULL`, Unix(now), id)
	if err := oneRow(res, err); err != nil {
		return err
	}
	if err := dropRunners(ctx, tx, id, "", now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM runners WHERE machine_id = ?`, id); err != nil {
		return err
	}
	if err := endDrain(ctx, tx, id, now, ActionRevoke); err != nil {
		return err
	}
	state := "serving"
	switch {
	case ready:
		state = api.DrainDrained
	case d.Draining() && d.Applied():
		state = d.ReportedState
	case d.Draining():
		state = api.DrainPending
	}
	actor := opts.Actor
	if actor == "" {
		actor = ActorDashboard
	}
	if err := audit(ctx, tx, now, actor, ActionRevoke, id, auditDetail{Forced: opts.Force, State: state, Rev: d.Rev, Name: d.Name, IP: opts.IP}); err != nil {
		return err
	}
	if err := write.voidHistory(ctx, actor, id, "", now); err != nil {
		return err
	}
	return write.commit(ctx)
}

// ---------------------------------------------------------------------------
// Reads for the drain view

// DrainStop is one stop of a drain, kept after its runner row is gone.
type DrainStop struct {
	RootHash       string
	Name           string
	GitHubRunnerID int64
	SignalledAt    time.Time
	Uncertain      bool
	Interrupted    bool
	TimeUncertain  bool
}

// DrainStops returns the stops of the machine's drain for rev.
func (s *Store) DrainStops(ctx context.Context, id string, rev int64) ([]DrainStop, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT st.root_hash, st.name, st.github_runner_id, st.signalled_at, st.uncertain, st.interrupted, st.time_uncertain
		FROM drain_stops st JOIN drains d ON d.id = st.drain_id WHERE d.machine_id = ? AND d.rev = ? ORDER BY st.name, st.root_hash`, id, rev)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DrainStop
	for rows.Next() {
		var st DrainStop
		var gid sql.NullInt64
		var at int64
		if err := rows.Scan(&st.RootHash, &st.Name, &gid, &at, &st.Uncertain, &st.Interrupted, &st.TimeUncertain); err != nil {
			return nil, err
		}
		st.GitHubRunnerID, st.SignalledAt = gid.Int64, Time(at)
		out = append(out, st)
	}
	return out, rows.Err()
}

// DrainRunnerRow is a runner row with its drain columns.
type DrainRunnerRow struct {
	RootHash       string
	Name           string
	GitHubRunnerID int64
	Listener, Busy bool
	Managed        bool
	Drain          string
	SignalledAt    *time.Time
	Interrupted    bool
}

// DrainRunners returns a machine's runners with their drain columns.
func (s *Store) DrainRunners(ctx context.Context, id string) ([]DrainRunnerRow, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT root_hash, name, github_runner_id, listener, busy, managed, drain, signalled_at, interrupted
		FROM runners WHERE machine_id = ? ORDER BY name COLLATE NOCASE, root_hash`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DrainRunnerRow
	for rows.Next() {
		var r DrainRunnerRow
		var gid, sig sql.NullInt64
		if err := rows.Scan(&r.RootHash, &r.Name, &gid, &r.Listener, &r.Busy, &r.Managed, &r.Drain, &sig, &r.Interrupted); err != nil {
			return nil, err
		}
		r.GitHubRunnerID, r.SignalledAt = gid.Int64, NullTime(sig)
		out = append(out, r)
	}
	return out, rows.Err()
}

// RunnerJobsAround returns GitHub's jobs for a runner of the machine (by
// GitHub id, else by name on that machine) that are in progress now, or were
// in progress within 30 s of at when at is set. At most 10, newest first.
func (s *Store) RunnerJobsAround(ctx context.Context, machineID string, gid int64, name string, at *time.Time) ([]JobRecord, error) {
	if gid == 0 && name == "" {
		return nil, nil
	}
	fresh, err := s.jobFreshness(ctx)
	if err != nil {
		return nil, err
	}
	query := `SELECT ` + jobCols(fresh) + `
		FROM jobs j LEFT JOIN machines m ON j.machine_id=m.id WHERE `
	var args []any
	if gid != 0 {
		// The id names this machine's runner only in its own repo (#186): a
		// job of another repo on the same id runs on another machine. A
		// runner no longer in the snapshot has no known scope and matches
		// by id as before.
		query += `j.runner_id = ? AND (NOT EXISTS (SELECT 1 FROM runners k WHERE k.machine_id = ? AND k.github_runner_id = ?)
			OR EXISTS (SELECT 1 FROM runners k WHERE k.machine_id = ? AND k.github_runner_id = ? AND ` + runnerScopeFits("k") + `))`
		args = append(args, gid, machineID, gid, machineID, gid)
	} else {
		query += `j.machine_id = ? AND j.runner_name = ?`
		args = append(args, machineID, name)
	}
	if at != nil {
		query += ` AND (j.status = 'in_progress' OR (j.started_at IS NOT NULL AND j.started_at <= ? AND (j.completed_at IS NULL OR j.completed_at >= ?)))`
		args = append(args, Unix(*at)+30, Unix(*at)-30)
	} else {
		query += ` AND j.status = 'in_progress'`
	}
	// A re-run copy repeats its original's times: the original is listed.
	query += ` AND ` + notCopied("j.") + ` ORDER BY j.started_at DESC, j.id DESC LIMIT 10`
	rules, err := s.ProviderRules(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []JobRecord
	for rows.Next() {
		job, err := scanJob(rows, rules, fresh)
		if err != nil {
			return nil, err
		}
		out = append(out, job)
	}
	return out, rows.Err()
}

// JobsStartedSince counts jobs GitHub shows starting on the machine at or
// after t. A re-run copy repeats its original's start and is not counted.
func (s *Store) JobsStartedSince(ctx context.Context, machineID string, t time.Time) (int, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE machine_id = ? AND started_at >= ? AND `+notCopied(""), machineID, Unix(t)).Scan(&n)
	return n, err
}

// DrainInterval is one drain of a machine, half-open [From, To); To is nil
// while it lasts. Capacity maths leaves these spans out (SPEC.md §6).
type DrainInterval struct {
	MachineID string
	From      time.Time
	To        *time.Time
}

// DrainIntervals returns every drain interval that overlaps [from, to).
func (s *Store) DrainIntervals(ctx context.Context, from, to time.Time) ([]DrainInterval, error) {
	return drainIntervals(ctx, s.DB, from, to, "")
}

func drainIntervals(ctx context.Context, db queryer, from, to time.Time, machine string) ([]DrainInterval, error) {
	q := `SELECT machine_id, requested_at, ended_at FROM drains
		WHERE requested_at < ? AND (ended_at IS NULL OR ended_at > ?)`
	args := []any{Unix(to), Unix(from)}
	if machine != "" {
		q += " AND machine_id = ?"
		args = append(args, machine)
	}
	rows, err := db.QueryContext(ctx, q+" ORDER BY machine_id, requested_at", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DrainInterval
	for rows.Next() {
		var iv DrainInterval
		var start int64
		var end sql.NullInt64
		if err := rows.Scan(&iv.MachineID, &start, &end); err != nil {
			return nil, err
		}
		iv.From, iv.To = Time(start), NullTime(end)
		out = append(out, iv)
	}
	return out, rows.Err()
}

// AuditRow is one audit_log row.
type AuditRow struct {
	At        time.Time
	Actor     string
	Action    string
	MachineID string
	Detail    string
}

// AuditLog returns a machine's audit rows, oldest first.
func (s *Store) AuditLog(ctx context.Context, machineID string) ([]AuditRow, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT at, actor, action, machine_id, detail_json FROM audit_log WHERE machine_id = ? ORDER BY id`, machineID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditRow
	for rows.Next() {
		var r AuditRow
		var at int64
		if err := rows.Scan(&at, &r.Actor, &r.Action, &r.MachineID, &r.Detail); err != nil {
			return nil, err
		}
		r.At = Time(at)
		out = append(out, r)
	}
	return out, rows.Err()
}

// LatestAudit returns the machine's newest audit row, or nil.
func (s *Store) LatestAudit(ctx context.Context, machineID string) (*AuditRow, error) {
	rows, err := s.AuditLog(ctx, machineID)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return &rows[len(rows)-1], nil
}

// correctSkew moves the runners' signal times from the agent's clock to the
// server's: by the gap between the agent's sent_at and the receipt time.
func correctSkew(runners []api.RunnerState, agentSent, now time.Time) {
	if agentSent.IsZero() {
		return
	}
	skew := now.Sub(agentSent)
	for i := range runners {
		if runners[i].SignalledAt != nil {
			t := runners[i].SignalledAt.Add(skew).UTC().Truncate(time.Second)
			runners[i].SignalledAt = &t
		}
	}
}
