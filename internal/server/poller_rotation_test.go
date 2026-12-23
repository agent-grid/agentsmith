package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/store"
)

// rotationGitHub is two repositories whose open runs are all too old for the
// recent-runs listing, so each is only read by id, in its turn. Every run
// changes all the time: its jobs are read again on every turn.
type rotationGitHub struct {
	now       *time.Time
	created   time.Time
	done      map[int64]bool // runs whose jobs finished
	remaining int
	read      []int64 // the runs read by id, in order
}

const rotationJobsPerRun = 4

// at is when a run and its jobs were created: a later id is newer.
func (g *rotationGitHub) at(id int64) time.Time {
	return g.created.Add(time.Duration(id) * time.Second)
}

func (g *rotationGitHub) run(id int64) github.Run {
	run := github.Run{ID: id, Attempt: 1, Name: "CI", Event: "push", Branch: "main", Status: "queued", Created: g.at(id), Updated: *g.now}
	if g.done[id] {
		run.Status, run.Conclusion = "completed", "success"
	}
	return run
}

func (g *rotationGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(g.remaining))
	w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(g.now.Add(50*time.Minute).Unix(), 10))
	_, path, _ := strings.Cut(r.URL.Path, "/actions/")
	id, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(path, "runs/"), "/jobs"), 10, 64)
	var body any
	switch {
	case path == "":
		body = github.Repo{DefaultBranch: "main"}
	case path == "runs":
		body = map[string]any{"workflow_runs": []github.Run{}, "total_count": 0}
	case path == "runners":
		body = map[string]any{"runners": []github.Runner{}, "total_count": 0}
	case strings.HasSuffix(path, "/jobs"):
		var jobs []github.Job
		for i := range rotationJobsPerRun {
			job := github.Job{ID: id*10 + int64(i), Attempt: 1, Name: fmt.Sprintf("test (%d)", i), Status: "queued", Created: g.at(id), Labels: []string{"self-hosted", "big"}}
			if g.done[id] {
				started := g.at(id).Add(time.Hour)
				job.Status, job.Conclusion, job.Started, job.Completed = "completed", "success", &started, g.now
			}
			jobs = append(jobs, job)
		}
		body = map[string]any{"jobs": jobs, "total_count": len(jobs)}
	default:
		g.read = append(g.read, id)
		body = g.run(id)
	}
	_ = json.NewEncoder(w).Encode(body)
}

// rotationServer polls perRepo open runs in each of two repositories every six
// minutes, at most 800 requests an hour, with the burst dry run on.
func rotationServer(t *testing.T, perRepo int) (*Server, *rotationGitHub, *time.Time) {
	t.Helper()
	s := jobTestServer(t, false)
	now := jobTestNow
	s.Now = func() time.Time { return now }
	s.Store.Clock = s.Now
	g := &rotationGitHub{now: &now, created: now.Add(-30 * time.Hour), done: map[int64]bool{}, remaining: 4800}
	fake := httptest.NewServer(g)
	t.Cleanup(fake.Close)
	repos := []string{"acme/api", "acme/web"}
	configurePollTest(t, s, fake.URL, "asa_TESTTOKEN", repos)
	b := burstDryRun()
	b.MaxVMs, b.MaxUSDPerDay, b.MaxVMHoursPerDay = 50, 1000, 480
	b.Pools[0].Repos = repos
	for key, v := range map[string]any{store.SettingPollIntervalS: 360, store.SettingGitHubRequestsPerHour: 800, store.SettingBurst: b} {
		if err := s.Store.PutSetting(t.Context(), key, v); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 2 * perRepo {
		run := g.run(int64(100 + i))
		run.Updated = run.Created
		if err := s.Store.UpsertPollRun(t.Context(), repos[i%2], run); err != nil {
			t.Fatal(err)
		}
	}
	return s, g, &now
}

// rotationView is what each reader makes of the waiting jobs.
type rotationView struct {
	Live, Picture, Groups, Capability, Queued, BurstWaiting, BurstOverdue, Called int
	Oldest                                                                        time.Time
}

func viewRotation(t *testing.T, s *Server) (rotationView, api.Overview) {
	t.Helper()
	ov, err := s.computeOverview(t.Context(), "24h", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	queued, err := s.Store.QueuedSummary(t.Context(), s.Now().Add(-waitingHorizon), "", "")
	if err != nil {
		t.Fatal(err)
	}
	v := rotationView{Live: ov.Live.Waiting, Picture: ov.Waiting.Jobs, Queued: queued.Jobs, Called: ov.Burst.Wanted + ov.Burst.Unserved}
	for _, g := range ov.Waiting.Groups {
		v.Groups += g.Jobs
	}
	for _, c := range ov.Capability {
		v.Capability += c.Waiting
	}
	for _, g := range ov.Burst.Groups {
		v.BurstWaiting += g.Waiting
		v.BurstOverdue += g.Overdue
	}
	if ov.Live.OldestCreatedAt != nil {
		v.Oldest = *ov.Live.OldestCreatedAt
	}
	return v, ov
}

// Rotation never lowers a number (#588): with more open runs than one cycle
// re-reads, the waiting count, the oldest wait, the label rows and the burst
// dry run's demand are the same after every cycle and right before the next
// one while all jobs still wait. Only the note says which were read earlier.
// Once with cycles stretched by the hourly cap, where fewer runs are re-read as
// it fills, and once near the shared reserve, with cycles over 20 minutes apart.
func TestRotationNeverLowersTheWaitingCount(t *testing.T) {
	for name, c := range map[string]struct {
		remaining       int
		apart           time.Duration // the longest time between two cycles
		earlier, cycles int           // the most jobs from an earlier read, and in how many cycles any
	}{
		"hourly cap":     {4800, 9 * time.Minute, 184, 20},
		"shared reserve": {1800, 21 * time.Minute, 96, 23},
	} {
		t.Run(name, func(t *testing.T) {
			const perRepo, jobs = 30, 2 * 30 * rotationJobsPerRun
			s, g, now := rotationServer(t, perRepo)
			g.remaining = c.remaining
			want := rotationView{jobs, jobs, jobs, jobs, jobs, jobs, jobs, jobs, g.at(100)}
			var apart time.Duration
			most, cycles, full := 0, 0, false
			for cycle := range 24 {
				g.read = nil
				last := *now
				delay, st := quotaCycle(t, s)
				if n := len(g.read); n > 2*openRunBase(800) {
					t.Fatalf("cycle %d re-read %d runs", cycle, n)
				}
				got, ov := viewRotation(t, s)
				if !full && got.Live < jobs {
					*now = last.Add(delay)
					continue // not every run was read once yet
				}
				full = true
				apart = max(apart, delay)
				if got != want || st.Stale || ov.Live.Unconfirmed != 0 {
					t.Fatalf("cycle %d: %+v, %d unconfirmed, stale %v; want %+v", cycle, got, ov.Live.Unconfirmed, st.Stale, want)
				}
				live, dry := ov.Live.WaitingEarlierRead, ov.Burst.EarlierRead
				if (live == nil) != (dry == nil) || live != nil && (*live != *dry || !live.ReadAt.Before(last)) {
					t.Fatalf("cycle %d: earlier read %+v, dry run %+v", cycle, live, dry)
				}
				if live != nil {
					cycles++
					most = max(most, live.Jobs)
				}
				// Right before the next cycle; past 18 minutes last known, and
				// then no demand is worked out.
				*now = last.Add(delay - time.Second)
				got, ov = viewRotation(t, s)
				if ov.Burst.Reason == api.BurstReasonStale {
					got.Called = want.Called
				}
				if got != want || ov.Waiting.Stale != (delay > store.UnconfirmedAfter(360)) || ov.Waiting.Stale && ov.Live.WaitingEarlierRead != nil {
					t.Fatalf("before cycle %d: %+v, stale %v, earlier %+v; want %+v", cycle+1, got, ov.Waiting.Stale, ov.Live.WaitingEarlierRead, want)
				}
				*now = last.Add(delay)
			}
			if name == "hourly cap" {
				checkRotationTools(t, s, jobs)
			}
			if most != c.earlier || cycles != c.cycles || apart < c.apart {
				t.Errorf("at most %d jobs from an earlier read, in %d cycles, up to %s apart; want %d, %d, %s", most, cycles, apart, c.earlier, c.cycles, c.apart)
			}
		})
	}
}

// checkRotationTools: the MCP tools count every job and carry the same note.
func checkRotationTools(t *testing.T, s *Server, jobs int) {
	t.Helper()
	want, err := s.Store.QueuedSummary(t.Context(), s.Now().Add(-waitingHorizon), "", "")
	if err != nil || want.EarlierRead == nil {
		t.Fatalf("%+v %v", want, err)
	}
	fleet := structured(t, callTool(t, s, "fleet_summary", map[string]any{"window": "24h"}))
	live, dry := fleet["live"].(map[string]any), fleet["burst"].(map[string]any)
	queue := structured(t, callTool(t, s, "queue_times", map[string]any{}))
	if live["waiting"] != float64(jobs) || queue["queued_now"] != float64(jobs) || live["unconfirmed"] != nil {
		t.Errorf("fleet_summary.live %v, queue_times.queued_now %v; want %d waiting", live, queue["queued_now"], jobs)
	}
	for name, got := range map[string]any{"live": live["waiting_earlier_read"], "burst": dry["earlier_read"], "queue_times": queue["queued_earlier_read"]} {
		note, _ := got.(map[string]any)
		if note["jobs"] != float64(want.EarlierRead.Jobs) || note["read_at"] != want.EarlierRead.ReadAt.Format(time.RFC3339) {
			t.Errorf("%s: %v, want %+v", name, got, want.EarlierRead)
		}
	}
}

// A run that finished leaves the count when its turn comes, not before.
func TestRotationFinishedRunLeavesOnItsTurn(t *testing.T) {
	const jobs = 2 * 30 * rotationJobsPerRun
	s, g, now := rotationServer(t, 30)
	step := func() int {
		t.Helper()
		g.read = nil
		delay, _ := quotaCycle(t, s)
		*now = now.Add(delay)
		v, _ := viewRotation(t, s)
		return v.Live
	}
	for step() < jobs {
	}
	turn := func() bool { return slices.Contains(g.read, 100) }
	for turn() { // as the hour's requests fill up, fewer runs are read
		step()
	}
	for !turn() {
		step()
	}
	g.done[100] = true
	turns := 0
	for {
		got := step()
		if turn() {
			if got != jobs-rotationJobsPerRun {
				t.Errorf("%d waiting after the run's turn, want %d", got, jobs-rotationJobsPerRun)
			}
			break
		}
		if turns++; got != jobs || turns > 3 {
			t.Fatalf("%d waiting before the run's turn, %d cycles on", got, turns)
		}
	}
	if turns == 0 {
		t.Error("the run was read in the first cycle: nothing was tested")
	}
}

func TestOpenRunsTakeTurns(t *testing.T) {
	order := func(after int64, ids ...int64) string {
		var runs []github.Run
		for _, id := range ids {
			runs = append(runs, github.Run{ID: id})
		}
		out := ""
		for _, r := range openFrom(runs, after) {
			out += strconv.FormatInt(r.ID, 10) + " "
		}
		return out
	}
	for _, c := range []struct {
		after int64
		ids   []int64
		want  string
	}{
		{0, []int64{5, 9, 7}, "9 7 5 "},
		{7, []int64{5, 9, 7}, "5 9 7 "},
		{7, []int64{5, 9, 12, 3}, "5 3 12 9 "}, // 7 finished, 12 is new
		{5, []int64{5, 9, 7}, "9 7 5 "},
		{2, []int64{5, 9}, "9 5 "},
		{7, nil, ""},
	} {
		if got := order(c.after, c.ids...); got != c.want {
			t.Errorf("after %d of %v: %s, want %s", c.after, c.ids, got, c.want)
		}
	}
}
