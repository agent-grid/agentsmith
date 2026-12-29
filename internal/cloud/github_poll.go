package cloud

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"sync"
	"time"
)

func ghJobURL(repo string, run, id int64) string {
	return fmt.Sprintf("https://github.com/%s/actions/runs/%d/job/%d", repo, run, id)
}

type ghBudgetKey struct{}

// One sequential poll per installation. Count even failed attempts, across
// short-lived installation tokens and restarts. Interactive authorization
// uses a different GitHub principal and must stay available during a pause.
type ghBudget struct {
	workspace string
	pause     int64
}

func (s *Server) ghPollPaused() bool {
	return s.pressure.storageFull.Load() || !s.accountTX(s.Now(), 0)
}

// Pressure can change while waiting for SQLite or while staging a large
// run. Roll back the whole write, including any previous jobs it replaced.
// Revocation and deletion-only cleanup stay outside this guard.
func (s *Server) ghPollWrite(ctx context.Context, db *sql.DB, write func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if s.ghPollPaused() {
		return errCloudFull
	}
	if err := write(tx); err != nil {
		return err
	}
	if s.ghPollPaused() {
		return errCloudFull
	}
	return tx.Commit()
}

func (b *ghBudget) spend(ctx context.Context, s *Server) error {
	// The background grant check also goes through here on every page.
	// Its user requests do not spend the installation's quota.
	if s.ghPollPaused() {
		return errCloudFull
	}
	if b.workspace == "" {
		return nil
	}
	now := s.Now().Unix()
	if b.pause > now {
		return ghError{"rate_limited", b.pause}
	}
	minute := now / 60
	return s.ghPollWrite(ctx, s.DB, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `INSERT INTO gh_budget(workspace,minute,spent)
 SELECT ?,?,1 WHERE (SELECT COALESCE(sum(spent),0) FROM gh_budget WHERE workspace=? AND minute>=?) < 1200
 ON CONFLICT(workspace,minute) DO UPDATE SET spent=spent+1`, b.workspace, minute, b.workspace, minute-60)
		if err != nil {
			return err
		}
		if !ghChanged(result, nil) {
			return ghError{"rate_limited", now + 60}
		}
		return nil
	})
}

// Called once per minute. A slow installation cannot hold a SQLite connection
// or the fleet lock while waiting for GitHub, or abort another tenant's sync.
func (s *Server) pollGitHub(ctx context.Context) error {
	now := s.Now().Unix()
	if _, err := s.DB.ExecContext(ctx, "DELETE FROM gh_flows WHERE expires<=?", now); err != nil {
		return err
	}
	if _, err := s.DB.ExecContext(ctx, "DELETE FROM gh_deliveries WHERE received<?", now-30*86400); err != nil {
		return err
	}
	if _, err := s.DB.ExecContext(ctx, "DELETE FROM gh_budget WHERE minute<?", now/60-60); err != nil {
		return err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT l.workspace,l.owner FROM gh_links l JOIN workspaces w ON l.workspace=w.id
 WHERE w.deleted_at IS NULL AND l.retry<=? ORDER BY l.workspace`, now)
	if err != nil {
		return err
	}
	var pending [][2]string
	for rows.Next() {
		var p [2]string
		if err = rows.Scan(&p[0], &p[1]); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, p)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	// The scheduler makes exactly one pass per tick. Bound concurrency across
	// installations so a slow workspace does not serialize unrelated owners.
	return pollWorkspaces(ctx, pending, s.pollInstallation)
}

func pollWorkspaces(ctx context.Context, pending [][2]string, poll func(context.Context, string, string) error) error {
	var workers sync.WaitGroup
	work := make(chan [2]string)
	failed := make(chan error, 1)
	for range min(8, len(pending)) {
		workers.Go(func() {
			for p := range work {
				if err := poll(ctx, p[0], p[1]); err != nil {
					select {
					case failed <- err:
					default:
					}
				}
			}
		})
	}
dispatch:
	for _, p := range pending {
		select {
		case work <- p:
		case <-ctx.Done():
			break dispatch
		}
	}
	close(work)
	workers.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case err := <-failed:
		return err
	default:
		return nil
	}
}

func (s *Server) pollInstallation(ctx context.Context, wid, owner string) error {
	if s.ghPollPaused() {
		return errCloudFull
	}
	a, e := s.ghLink(ctx, wid, owner)
	if errors.Is(e, sql.ErrNoRows) {
		return nil
	}
	if e != nil {
		return e
	}
	// A retired owner credential requires interactive authorization. The
	// next successful bind resets the installation's retry state.
	if a.needsReauth {
		return nil
	}
	e = s.ghPollWorkspace(ctx, &a)
	if errors.Is(e, errCloudFull) {
		return e
	}
	// Persist upstream retry hints and exponential fallback across restarts.
	// A local capacity pause needs no additional per-installation backoff.
	err := s.ghPollWrite(ctx, s.DB, func(tx *sql.Tx) error {
		if e != nil {
			_, err := tx.ExecContext(ctx, `UPDATE gh_links SET retry=max(?,?+min(900,60 << min(failures,4))),failures=failures+1
    WHERE workspace=? AND revision=?`, ghReason(e).retry, s.Now().Unix(), a.workspace, a.revision)
			return err
		}
		_, err := tx.ExecContext(ctx, "UPDATE gh_links SET retry=0,failures=0 WHERE workspace=? AND revision=?", a.workspace, a.revision)
		return err
	})
	return errors.Join(err, e)
}

func (s *Server) ghPollWorkspace(ctx context.Context, a *ghAccess) error {
	proof := context.WithValue(ctx, ghBudgetKey{}, &ghBudget{})
	if err := s.ghCheck(proof, a); err != nil {
		return err
	}
	var repos []ghRepo
	err := s.fleet(ctx, a.workspace, func(db *sql.DB) error {
		if !s.ghCurrent(ctx, *a) {
			return ghDenied
		}
		rows, err := db.QueryContext(ctx, "SELECT id,name FROM gh_repos ORDER BY attempted,id")
		if err != nil {
			return err
		}
		keep := map[int64]string{}
		prune := false
		for rows.Next() {
			var r ghRepo
			if err = rows.Scan(&r.ID, &r.Name); err != nil {
				rows.Close()
				return err
			}
			if a.allowed[r.ID] == r.Name {
				repos = append(repos, r)
				keep[r.ID] = r.Name
			} else {
				prune = true
			}
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return err
		}
		if !prune {
			return nil
		}
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if !a.current(ctx, tx) {
			return ghDenied
		}
		if err := ghStageSelection(ctx, tx, a, keep); err != nil {
			return err
		}
		return s.ghCommit(ctx, tx, db, a.workspace)
	})
	if err != nil {
		return err
	}
	var problem error
	budget := &ghBudget{workspace: a.workspace}
	ctx = context.WithValue(ctx, ghBudgetKey{}, budget)
	for _, repo := range repos {
		if s.ghPollPaused() {
			return errCloudFull
		}
		poll := ghPoll{s: s, a: *a, repo: repo, base: "/repos/" + repo.Name + "/actions/runs"}
		err = poll.sync(ctx)
		if errors.Is(err, errCloudFull) {
			return err
		}
		if err != nil {
			problem = err
		}
		if e := s.fleet(ctx, a.workspace, func(db *sql.DB) error {
			if !s.ghCurrent(ctx, *a) {
				return ghDenied
			}
			return s.ghPollWrite(ctx, db, func(tx *sql.Tx) error {
				now := s.Now().Unix()
				if err != nil {
					_, e := tx.ExecContext(ctx, "UPDATE gh_repos SET attempted=?,problem=? WHERE id=?", now, ghReason(err).code, repo.ID)
					return e
				}
				_, e := tx.ExecContext(ctx, "UPDATE gh_repos SET attempted=?,synced=?,problem='' WHERE id=?", now, now, repo.ID)
				return e
			})
		}); e != nil {
			return e
		}
		if err != nil && ghReason(err).code == "rate_limited" {
			return err
		}
	}
	if budget.pause > s.Now().Unix() {
		return ghError{"rate_limited", budget.pause}
	}
	return problem
}

type ghRun struct {
	ID      int64
	Updated time.Time `json:"updated_at"`
	Attempt int64     `json:"run_attempt"`
	Status  string
	Repo    struct{ ID int64 } `json:"repository"`
}

type ghStored struct {
	updated, attempt int64
	open             bool
}

type ghPoll struct {
	s           *Server
	a           ghAccess
	repo        ghRepo
	base, token string
	known       map[int64]ghStored
}

func (p *ghPoll) sync(ctx context.Context) error {
	p.known = map[int64]ghStored{}
	now := p.s.Now().Unix()
	err := p.s.fleet(ctx, p.a.workspace, func(db *sql.DB) error {
		if !p.s.ghCurrent(ctx, p.a) {
			return ghDenied
		}
		if _, e := db.ExecContext(ctx, "DELETE FROM gh_runs WHERE repo=? AND open=0 AND updated<?", p.repo.ID, now-30*86400); e != nil {
			return e
		}
		rows, e := db.QueryContext(ctx, `SELECT id,updated,attempt,open FROM gh_runs WHERE repo=? AND (open=1 OR updated>=?)`, p.repo.ID, now-86400)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var state ghStored
			if e = rows.Scan(&id, &state.updated, &state.attempt, &state.open); e != nil {
				return e
			}
			p.known[id] = state
		}
		return rows.Err()
	})
	if err != nil {
		return err
	}
	p.token, err = p.s.ghRepoToken(ctx, p.a.installation, p.repo.ID)
	if err != nil {
		return err
	}
	if err = p.list(ctx, now-86400, now); err != nil {
		return err
	}
	for id, old := range p.known {
		if !old.open {
			continue
		}
		var run ghRun
		_, err = p.s.ghCall(ctx, p.token, fmt.Sprintf("%s/%d", p.base, id), nil, &run)
		if errors.Is(err, ghMissing) {
			if err = p.store(ctx, ghRun{ID: id}, nil, false); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if run.ID != id {
			return ghDenied
		}
		if err = p.readRun(ctx, run); err != nil {
			return err
		}
	}
	return nil
}

// GitHub's filtered listing stops at 1,000 runs. Bisect full windows instead
// of certifying a partial listing as fresh.
func (p *ghPoll) list(ctx context.Context, from, to int64) error {
	stamp := func(t int64) string { return time.Unix(t, 0).UTC().Format(time.RFC3339) }
	path := p.base + "?created=" + url.QueryEscape(stamp(from)+".."+stamp(to))
	type page struct {
		Total int     `json:"total_count"`
		Runs  []ghRun `json:"workflow_runs"`
	}
	split := errors.New("split window")
	var count int
	err := ghPages(ctx, p.s, p.token, path, func(response page) error {
		count += len(response.Runs)
		if response.Total > 1000 || count >= 1000 && response.Total == 0 {
			return split
		}
		if response.Runs == nil {
			return ghUnavailable
		}
		for _, run := range response.Runs {
			if err := p.readRun(ctx, run); err != nil {
				return err
			}
		}
		return nil
	})
	if !errors.Is(err, split) {
		return err
	}
	if from >= to {
		return ghUnavailable
	}
	mid := from + (to-from)/2
	if err = p.list(ctx, mid+1, to); err != nil {
		return err
	}
	return p.list(ctx, from, mid)
}

type ghWork struct {
	ID         int64
	Run        int64 `json:"run_id"`
	Status     string
	Conclusion string
	Created    time.Time `json:"created_at"`
	Started    time.Time `json:"started_at"`
	Completed  time.Time `json:"completed_at"`
	Runner     int64     `json:"runner_id"`
}

func ghSeconds(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func (p *ghPoll) readRun(ctx context.Context, run ghRun) error {
	if run.ID <= 0 || run.Repo.ID != p.repo.ID || run.Updated.IsZero() || run.Attempt < 1 || run.Status == "" {
		return ghDenied
	}
	old := p.known[run.ID]
	delete(p.known, run.ID)
	if !old.open && run.Status == "completed" && old.updated == run.Updated.Unix() && old.attempt == run.Attempt {
		return nil
	}
	if !p.s.ghCurrent(ctx, p.a) {
		return ghDenied
	}
	open := run.Status != "completed"
	jobs := []ghWork{}
	path := fmt.Sprintf("%s/%d/jobs?filter=all", p.base, run.ID)
	type page struct{ Jobs []ghWork }
	err := ghPages(ctx, p.s, p.token, path, func(result page) error {
		if result.Jobs == nil {
			return ghUnavailable
		}
		for _, job := range result.Jobs {
			if job.ID <= 0 || job.ID > ghMaxID || job.Run != run.ID || job.Runner < 0 || job.Runner > ghMaxID ||
				!ghCode.MatchString(job.Status) || job.Conclusion != "" && !ghCode.MatchString(job.Conclusion) ||
				ghSeconds(job.Created) < 0 || ghSeconds(job.Started) < 0 || ghSeconds(job.Completed) < 0 {
				return ghDenied
			}
			if job.Status != "completed" {
				open = true
			}
			// GitHub can send created_at as started_at while still queued.
			if job.Status != "in_progress" && job.Status != "completed" {
				job.Started = time.Time{}
				job.Runner = 0
			}
			if job.Status != "completed" {
				job.Completed = time.Time{}
				job.Conclusion = ""
			}
			jobs = append(jobs, job)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return p.store(ctx, run, jobs, open)
}

// Commit only complete job pages and their parent watermark together. An
// interrupted page leaves the prior version intact and eligible for retry.
func (p *ghPoll) store(ctx context.Context, run ghRun, jobs []ghWork, open bool) error {
	return p.s.fleet(ctx, p.a.workspace, func(db *sql.DB) error {
		if !p.s.ghCurrent(ctx, p.a) {
			return ghDenied
		}
		const remove = "DELETE FROM gh_runs WHERE repo=? AND id=?"
		if jobs == nil {
			_, err := db.ExecContext(ctx, remove, p.repo.ID, run.ID)
			return err
		}
		return p.s.ghPollWrite(ctx, db, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, remove, p.repo.ID, run.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO gh_runs(repo,id,updated,attempt,open) VALUES(?,?,?,?,?)",
				p.repo.ID, run.ID, run.Updated.Unix(), run.Attempt, open); err != nil {
				return err
			}
			for _, j := range jobs {
				if p.s.ghPollPaused() {
					return errCloudFull
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO gh_jobs(repo,run,id,status,conclusion,queued,started,completed,runner)
    VALUES(?,?,?,?,?,?,?,?,?)`, p.repo.ID, run.ID, j.ID, j.Status, j.Conclusion, ghSeconds(j.Created), ghSeconds(j.Started), ghSeconds(j.Completed), j.Runner); err != nil {
					return err
				}
			}
			return nil
		})
	})
}
