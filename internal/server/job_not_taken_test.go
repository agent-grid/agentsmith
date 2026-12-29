package server

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// GitHub's answers for a job that was cancelled while it waited. That it gave up
// and that a newer run replaced it are recorded; a cancel by hand isn't.
const (
	noteForm = `{"path":".github","start_line":1,"start_column":null,"end_line":1,"end_column":null,"annotation_level":"failure","title":"","message":%q,"raw_details":""}`
	gaveUp   = "The job was not acquired by Runner of type self-hosted even after multiple attempts"
	replaced = "Canceling since a higher priority waiting request for ci-7 exists"
	byHand   = "The run was canceled by @octocat."

	// A job that GitHub gave up on, and its messages, as recorded but for the
	// names and ids. Its run has this one job and ended as "failure".
	recordedJob = `{"id":41,"run_id":7,"run_attempt":1,"name":"test","workflow_name":"CI","head_branch":"main","status":"completed","conclusion":"cancelled",` +
		`"created_at":"2026-01-02T04:20:37Z","started_at":"2026-01-02T04:20:37Z","completed_at":"2026-01-02T04:24:23Z",` +
		`"runner_id":0,"runner_name":"","runner_group_name":"","steps":[],"labels":["linux"]}`
	recordedNotes = `[{"path":".github","start_line":1,"start_column":null,"end_line":1,"end_column":null,"annotation_level":"failure","title":"",` +
		`"message":"The job was not acquired by Runner of type self-hosted even after multiple attempts","raw_details":""}]`
)

func notes(messages ...string) string {
	var out []string
	for _, m := range messages {
		out = append(out, fmt.Sprintf(noteForm, m))
	}
	return "[" + strings.Join(out, ",") + "]"
}

// notTakenEnv is a server beside a GitHub with one run in each repository, whose
// jobs were cancelled while they waited.
type notTakenEnv struct {
	*testEnv
	jobs      []github.Job
	answer    map[int64]func(http.ResponseWriter) // what GitHub says of a job
	requests  []string                            // the paths of the last cycle
	remaining string
	attempt   int            // of the run; 0: the first
	ended     string         // the run's conclusion
	recorded  string         // GitHub's list of jobs, instead of jobs
	other     map[int64]bool // the jobs of acme/api instead of acme/web
	down      map[string]int // a repository of which everything answers with this
	asking    func()         // called when a job's messages are asked for
}

func newNotTakenEnv(t *testing.T) *notTakenEnv {
	e := &notTakenEnv{testEnv: newTestEnv(t), answer: map[int64]func(http.ResponseWriter){}, remaining: "4200", ended: "cancelled", other: map[int64]bool{}, down: map[string]int{}}
	e.freeze()
	e.watch("acme/web")
	connectGitHub(t, e.st)
	var noting sync.Mutex // the read of the queue asks for several lists at once
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", e.remaining)
		repo, run := "acme/web", int64(7)
		if strings.HasPrefix(r.URL.Path, "/repos/acme/api") {
			repo, run = "acme/api", 8
		}
		path := strings.TrimPrefix(r.URL.Path, "/repos/"+repo)
		noting.Lock()
		e.requests = append(e.requests, path)
		noting.Unlock()
		if status := e.down[repo]; status != 0 {
			w.WriteHeader(status)
			return
		}
		switch path {
		case "":
			testJSON(t, w, github.Repo{DefaultBranch: "main"})
		case "/actions/runs":
			run := github.Run{ID: run, Name: "CI", Event: "push", Branch: "main", Created: e.now().Add(-time.Hour), Updated: e.now(), Status: "completed", Conclusion: e.ended, Attempt: max(e.attempt, 1)}
			if e.attempt > 1 {
				run.Status, run.Conclusion = "queued", ""
			}
			testJSON(t, w, map[string]any{"workflow_runs": []github.Run{run}, "total_count": 1})
		case fmt.Sprintf("/actions/runs/%d/jobs", run):
			if e.recorded != "" {
				fmt.Fprint(w, e.recorded)
				return
			}
			jobs := []github.Job{}
			for _, j := range e.jobs {
				if e.other[j.ID] == (repo == "acme/api") {
					jobs = append(jobs, j)
				}
			}
			testJSON(t, w, map[string]any{"jobs": jobs, "total_count": len(jobs)})
		case "/actions/runners":
			testJSON(t, w, map[string]any{"runners": []any{}, "total_count": 0})
		default:
			var id int64
			if _, err := fmt.Sscanf(path, "/check-runs/%d/annotations", &id); err != nil || e.answer[id] == nil {
				t.Errorf("unexpected GitHub endpoint %q", r.URL.Path)
				http.NotFound(w, r)
				return
			}
			if e.asking != nil {
				e.asking()
			}
			e.answer[id](w)
		}
	}))
	t.Cleanup(fake.Close)
	e.srv.jobs.githubBase = fake.URL
	return e
}

// job was cancelled some time ago after it had waited. GitHub sends such a job
// with its creation as its start.
func (e *notTakenEnv) job(id int64, ago time.Duration, answer string) {
	ended := e.now().Add(-ago)
	created := ended.Add(-226 * time.Second)
	e.jobs = append(e.jobs, github.Job{ID: id, Attempt: 1, Name: "test", Status: "completed", Conclusion: "cancelled",
		Created: created, Started: &created, Completed: &ended, Labels: []string{"linux"}})
	e.says(id, answer)
}

func (e *notTakenEnv) says(id int64, answer string) {
	e.answer[id] = func(w http.ResponseWriter) { fmt.Fprint(w, answer) }
}

func (e *notTakenEnv) fails(id int64, status int, header ...string) {
	e.answer[id] = func(w http.ResponseWriter) {
		for i := 0; i < len(header); i += 2 {
			w.Header().Set(header[i], header[i+1])
		}
		w.WriteHeader(status)
	}
}

// sync is a full sync, and the jobs whose messages it asked for.
func (e *notTakenEnv) sync() []int64 {
	e.t.Helper()
	e.requests = nil
	if _, err := e.srv.pollCycle(e.t.Context()); err != nil {
		e.t.Fatal(err)
	}
	var asked []int64
	for _, path := range e.requests {
		var id int64
		if _, err := fmt.Sscanf(path, "/check-runs/%d/", &id); err == nil {
			asked = append(asked, id)
		}
	}
	return slices.Compact(asked) // Go sends a request again when a kept connection breaks
}

func (e *notTakenEnv) wantAsked(when string, want ...int64) {
	e.t.Helper()
	if got := e.sync(); !slices.Equal(got, want) {
		e.t.Errorf("%s: asked for %v, want %v", when, got, want)
	}
}

// told is the jobs that the Overview says GitHub gave up on.
func (e *notTakenEnv) told() []int64 {
	e.t.Helper()
	alerts, err := e.srv.scalerAlerts(e.t.Context(), e.now())
	if err != nil {
		e.t.Fatal(err)
	}
	var out []int64
	for _, a := range alerts {
		if a.Code == jobNotTaken {
			out = append(out, a.JobID)
		}
	}
	return out
}

func (e *notTakenEnv) wantTold(when string, want ...int64) {
	e.t.Helper()
	if got := e.told(); !slices.Equal(got, want) {
		e.t.Errorf("%s: told of %v, want %v", when, got, want)
	}
}

// The recorded case, from GitHub's answers to the alert.
func TestJobNotTakenRecorded(t *testing.T) {
	e := newNotTakenEnv(t)
	e.mu.Lock()
	e.frozen = time.Date(2026, 1, 2, 4, 25, 0, 0, time.UTC)
	e.mu.Unlock()
	e.ended, e.recorded = "failure", `{"total_count":1,"jobs":[`+recordedJob+`]}`
	e.says(41, recordedNotes)
	e.wantAsked("first sync", 41)
	e.wantTold("read", 41)
}

// Only GitHub's own message says that it gave up. Each job is read once, on a
// server that starts and stops no machines.
func TestJobNotTaken(t *testing.T) {
	e := newNotTakenEnv(t)
	e.watch("acme/web", "acme/api")
	e.job(1, time.Minute, notes(gaveUp))
	e.job(2, 2*time.Minute, notes(replaced, "The operation was canceled."))
	e.job(3, 3*time.Minute, notes(byHand))
	e.job(4, 4*time.Minute, "[]")
	e.job(5, 25*time.Hour, notes(gaveUp)) // too long ago to be told
	for i, change := range []func(*github.Job){
		func(j *github.Job) { j.RunnerID, j.RunnerName = ptr(int64(9)), "build-1-a" }, // it had a runner
		func(j *github.Job) { j.Conclusion = "failure" },
		func(j *github.Job) { j.Attempt, j.Started = 2, ptr(j.Created.Add(-time.Hour)) }, // a copy in a re-run
	} {
		e.job(int64(10+i), time.Minute, notes(gaveUp))
		change(&e.jobs[len(e.jobs)-1])
	}
	e.other[12] = true // of another run, or job 1's would have been started again
	e.wantTold("not read yet")
	e.wantAsked("first sync", 1, 2, 3, 4)
	e.wantTold("read", 1)
	e.advance(2 * time.Hour)
	e.wantAsked("read before")
	e.wantTold("two hours later", 1)

	ended := e.jobs[0].Completed.UTC()
	e.login()
	ov := decode[api.Overview](t, e.mustStatus(http.StatusOK, "GET", "/api/ui/overview", nil))
	if len(ov.ScalerAlerts) != 1 {
		t.Fatalf("Overview %+v", ov.ScalerAlerts)
	}
	if a := ov.ScalerAlerts[0]; a.Severity != mcp.SeverityCritical || a.JobID != 1 || a.EventID != "1" || a.Repo != "acme/web" || !a.Since.Equal(ended) ||
		a.Text != "GitHub gave up on a job because no runner took it. Run it again." {
		t.Errorf("Overview %+v", a)
	}
	att, err := e.srv.attention(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(att.Items, func(it mcp.AttentionItem) bool { return it.Kind == mcp.KindScaler })
	if i < 0 {
		t.Fatalf("attention %+v", att.Items)
	}
	if it := att.Items[i]; it.ID != "scaler:job_not_taken:1" || it.Subject.Repo != "acme/web" || it.Summary != jobNotTakenText || it.Evidence.ScalerCode != jobNotTaken ||
		it.Next.Tool != "get_job" || it.Next.Args["job_id"] != "1" {
		t.Errorf("attention %+v", it)
	}

	e.advance(22 * time.Hour)
	e.wantTold("a day after it ended")
}

// What can't be read says nothing. When that is the job's own fault it is tried
// a few times, further and further apart.
func TestJobNotTakenUnread(t *testing.T) {
	e := newNotTakenEnv(t)
	e.job(1, time.Minute, "null") // no list
	e.wantAsked("first", 1)
	for i, wait := range []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute} {
		e.advance(wait - time.Second)
		e.wantAsked(fmt.Sprint("too early for ", i+2))
		e.advance(time.Second)
		e.wantAsked(fmt.Sprint("try ", i+2), 1)
	}
	e.says(1, notes(gaveUp))
	e.advance(5 * time.Hour)
	e.wantAsked("after the last try")
	e.wantTold("never read")

	e.advance(time.Minute) // or GitHub's run would look unchanged
	e.job(2, 0, "null")
	e.wantAsked("another job", 2)
	e.says(2, notes(gaveUp))
	e.advance(time.Minute)
	e.wantAsked("its second try", 2)
	e.wantTold("read at last", 2)
}

// A read that fails for another reason uses up no try, however long that lasts.
// The pauses grow to half an hour, and the job is asked about until it is a day old.
func TestJobNotTakenOutage(t *testing.T) {
	cut := func(w http.ResponseWriter) {
		if c, _, err := http.NewResponseController(w).Hijack(); err == nil {
			c.Close()
		}
	}
	for name, fail := range map[string]func(http.ResponseWriter){
		"401": func(w http.ResponseWriter) { w.WriteHeader(http.StatusUnauthorized) }, "502": func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) }, "network": cut,
	} {
		t.Run(name, func(t *testing.T) {
			e := newNotTakenEnv(t)
			e.job(1, 0, "")
			e.answer[1] = fail
			e.wantAsked("first", 1)
			for i, wait := range []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, 30 * time.Minute, 30 * time.Minute, 30 * time.Minute} {
				e.advance(wait - time.Second)
				e.wantAsked(fmt.Sprint("too early for ", i+2))
				e.advance(time.Second)
				e.wantAsked(fmt.Sprint("try ", i+2), 1)
				e.wantRefused("no lack of the permission", false)
			}
			e.advance(22 * time.Hour)
			e.wantAsked("a day old")
		})
	}
}

// Once the repository can be read again, no pause of the outage is left, but the
// job's own is.
func TestJobNotTakenBackAfterOutage(t *testing.T) {
	e := newNotTakenEnv(t)
	e.job(1, 0, "")
	e.fails(1, http.StatusBadGateway)
	for _, wait := range []time.Duration{0, time.Minute, 5 * time.Minute, 15 * time.Minute} {
		e.advance(wait)
		e.wantAsked("fails", 1)
	}
	outage := func() {
		t.Helper()
		e.advance(time.Minute)
		e.down["acme/web"] = http.StatusBadGateway
		e.wantAsked("not even the runs")
		delete(e.down, "acme/web")
		e.advance(time.Minute)
	}
	outage()
	e.says(1, notes(gaveUp))
	e.wantAsked("access is back", 1)
	e.wantTold("found", 1)

	e.job(2, 0, "null")
	e.advance(time.Minute)
	e.wantAsked("its own fault", 2)
	e.advance(time.Minute)
	e.wantAsked("and again", 2)
	outage()
	e.wantAsked("its own pause goes on")
	e.advance(3 * time.Minute)
	e.wantAsked("until it is over", 2)
}

// The newest job always fails, and pauses its repository each time. The older
// ones are read all the same, however far apart the syncs are.
func TestJobNotTakenOneAlwaysFails(t *testing.T) {
	for _, status := range []int{http.StatusBadGateway, http.StatusNotFound} {
		for _, every := range []time.Duration{time.Minute, 6 * time.Minute, 2 * time.Hour} {
			t.Run(fmt.Sprint(status, " ", every), func(t *testing.T) {
				e := newNotTakenEnv(t)
				e.job(1, 0, "")
				e.fails(1, status)
				for id := int64(2); id <= 8; id++ {
					e.job(id, time.Duration(id)*time.Minute, notes(gaveUp))
				}
				e.wantAsked("the newest", 1)
				if status == http.StatusNotFound { // it looks like a refusal, for an hour
					e.advance(time.Hour)
				}
				e.advance(every)
				e.wantAsked("then the others", 2, 3, 4, 5, 6)
				e.advance(every)
				if got := e.sync(); !slices.Contains(got, 7) || !slices.Contains(got, 8) {
					t.Errorf("asked for %v", got)
				}
				e.wantTold("all but the one", 2, 3, 4, 5, 6, 7, 8)
			})
		}
	}
}

// A day beside a job that always fails, with syncs 7 or 8 minutes apart: the
// older jobs are read soon, and so is a new one every two hours.
func TestJobNotTakenDayBesideABadJob(t *testing.T) {
	for _, status := range []int{http.StatusBadGateway, http.StatusNotFound} {
		for _, every := range []time.Duration{7 * time.Minute, 8 * time.Minute} {
			t.Run(fmt.Sprint(status, " ", every), func(t *testing.T) {
				e := newNotTakenEnv(t)
				start, newest := e.now(), int64(10)
				e.job(1, 0, "")
				e.fails(1, status)
				e.job(2, time.Minute, notes(replaced))
				e.job(3, 2*time.Minute, notes(replaced))
				// The first 404 looks like a refusal, which holds for an hour.
				soon := map[int]time.Duration{http.StatusBadGateway: 10 * time.Minute, http.StatusNotFound: 70 * time.Minute}[status]
				ended, read, bad := map[int64]time.Duration{2: 0, 3: 0}, map[int64]bool{}, 0
				for e.now().Sub(start) < 23*time.Hour {
					at := e.now().Sub(start)
					if at >= time.Duration(newest-9)*2*time.Hour {
						newest++
						ended[newest] = at
						e.job(newest, 0, notes(replaced))
					}
					for _, id := range e.sync() {
						if read[id] = true; id == 1 {
							bad++
						}
					}
					for id, since := range ended {
						limit := 40 * time.Minute // half an hour's pause, and a sync
						if id < 10 {
							limit = soon
						}
						if !read[id] && at-since > limit {
							t.Fatalf("job %d isn't read %s after it ended", id, at-since)
						}
					}
					if status == http.StatusNotFound {
						e.wantRefused(fmt.Sprint("after ", at), at < soon && !read[2])
					}
					e.advance(every)
				}
				if most := map[int]int{http.StatusBadGateway: 60, http.StatusNotFound: 6}[status]; newest < 20 || bad > most {
					t.Errorf("%d new jobs; asked about the bad one %d times, at most %d", newest-10, bad, most)
				}
			})
		}
	}
}

// Many jobs behind a long sign-in failure: one request at a time for the
// repository while it lasts, then at most five in a sync, until all are found.
func TestJobNotTakenBacklog(t *testing.T) {
	e := newNotTakenEnv(t)
	for id := range int64(23) {
		e.job(id+1, time.Duration(id+1)*time.Minute, "")
		e.fails(id+1, http.StatusUnauthorized)
	}
	asked := 0
	for minute := range 180 {
		got := e.sync()
		if asked += len(got); len(got) > 1 {
			t.Fatalf("minute %d: asked for %v", minute, got)
		}
		if minute == 59 && asked != 5 {
			t.Errorf("%d requests in the first hour, want 5", asked)
		}
		e.advance(time.Minute)
	}
	if asked != 9 { // and two in each hour after it
		t.Errorf("%d requests in three hours, want 9", asked)
	}
	for id := range int64(23) {
		e.says(id+1, notes(gaveUp))
	}
	if err := e.st.PutSecret(t.Context(), store.SecretGitHubToken, "asa_TESTOTHER"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{5, 5, 5, 5, 3, 0} {
		if got := e.sync(); len(got) != want {
			t.Errorf("asked for %v, want %d", got, want)
		}
		e.advance(time.Minute)
	}
	if got := e.told(); len(got) != 23 {
		t.Errorf("told of %v", got)
	}
}

// A credential that may not read the messages costs one request an hour, not
// one for each job, and uses up no tries. The Overview says it until a read works.
func TestJobNotTakenRefused(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			e := newNotTakenEnv(t)
			for id := range int64(2) {
				e.job(id+1, time.Duration(id+1)*time.Minute, "")
				e.fails(id+1, status)
			}
			e.wantRefused("not asked yet", false)
			for hour := range 7 {
				e.wantAsked(fmt.Sprint("hour ", hour), int64(hour%2+1)) // in turns
				e.wantRefused("refused", true)
				if st, err := e.st.JobGitHubStatus(t.Context()); err != nil || st.LastError != "" {
					t.Fatalf("the sync itself is fine: %+v, %v", st, err)
				}
				e.advance(59 * time.Minute)
				e.wantAsked("within the hour")
				e.advance(time.Minute)
			}
			e.watch("acme/api")
			e.wantRefused("not watched", false)
			e.watch("acme/web")
			e.says(1, notes(gaveUp))
			e.says(2, notes(replaced))
			e.wantAsked("allowed now", 2, 1)
			e.wantRefused("a read worked", false)
			e.wantTold("read at last", 1)
		})
	}
	t.Run("syncs 7 minutes apart", func(t *testing.T) {
		e := newNotTakenEnv(t)
		for id := range int64(3) {
			e.job(id+1, time.Duration(id+1)*time.Minute, "")
			e.fails(id+1, http.StatusForbidden)
		}
		var asked []int64
		for range 54 { // 6 hours and 11 minutes; every ninth sync is over an hour later
			asked = append(asked, e.sync()...)
			e.advance(7 * time.Minute)
		}
		if want := []int64{1, 2, 3, 1, 2, 3}; !slices.Equal(asked, want) {
			t.Errorf("asked for %v, want %v", asked, want)
		}
	})
	t.Run("another credential", func(t *testing.T) {
		e := newNotTakenEnv(t)
		e.job(1, time.Minute, "")
		e.fails(1, http.StatusForbidden)
		e.wantAsked("refused", 1)
		if err := e.st.PutSecret(t.Context(), store.SecretGitHubToken, "asa_TESTOTHER"); err != nil {
			t.Fatal(err)
		}
		e.wantRefused("not known of this one", false)
		e.says(1, notes(gaveUp))
		e.advance(2 * time.Minute)
		e.wantAsked("asked at once", 1)
		e.wantRefused("it may", false)
	})
}

// What another sign-in couldn't read is asked about again: its pauses and tries
// say nothing about this one.
func TestJobNotTakenNewSignIn(t *testing.T) {
	e := newNotTakenEnv(t)
	e.job(1, 0, "null")
	for _, wait := range []time.Duration{0, time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute} {
		e.advance(wait)
		e.wantAsked("fails", 1)
	}
	e.says(1, notes(gaveUp))
	e.advance(time.Hour)
	e.wantAsked("its tries are used up")
	if err := e.st.PutSecret(t.Context(), store.SecretGitHubToken, "asa_TESTOTHER"); err != nil {
		t.Fatal(err)
	}
	e.advance(time.Minute)
	e.wantAsked("another sign-in", 1)
	e.wantTold("found", 1)
}

// What passes is no refusal: GitHub's rate limit, an error of GitHub, and one
// job whose messages are gone.
func TestJobNotTakenNotRefused(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		header []string
	}{
		"rate limit": {http.StatusForbidden, []string{"Retry-After", "60"}},
		"429":        {http.StatusTooManyRequests, nil},
		"502":        {http.StatusBadGateway, nil},
	} {
		t.Run(name, func(t *testing.T) {
			e := newNotTakenEnv(t)
			e.job(1, time.Minute, "")
			e.fails(1, c.status, c.header...)
			e.wantAsked("fails", 1)
			e.wantRefused("it passes", false)
			e.says(1, notes(gaveUp))
			e.advance(20 * time.Minute)
			e.wantAsked("works again", 1)
			e.wantTold("read", 1)
			e.wantRefused("works", false)
		})
	}
	t.Run("one job's are gone", func(t *testing.T) {
		e := newNotTakenEnv(t)
		e.job(1, time.Minute, notes(replaced))
		e.job(2, 2*time.Minute, "")
		e.fails(2, http.StatusNotFound)
		e.wantAsked("both", 1, 2)
		e.wantRefused("others can be read", false)
	})
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		t.Run(fmt.Sprint("nothing of the repository can be read, ", status), func(t *testing.T) {
			e := newNotTakenEnv(t)
			e.job(1, time.Minute, "")
			e.fails(1, http.StatusBadGateway)
			e.wantAsked("first", 1)
			e.down["acme/web"] = status
			for range 8 {
				e.advance(time.Hour)
				e.wantAsked("it would say nothing about checks")
				e.wantRefused("nor does it blame them", false)
			}
			delete(e.down, "acme/web")
			e.says(1, notes(gaveUp))
			e.advance(10 * time.Minute)
			e.wantAsked("access is back", 1)
			e.wantTold("found", 1)
		})
	}
	t.Run("refused, then all of it, then back", func(t *testing.T) {
		e := newNotTakenEnv(t)
		e.job(1, 2*time.Minute, "")
		e.job(2, time.Minute, "")
		e.fails(2, http.StatusForbidden)
		e.wantAsked("refused", 2)
		e.wantRefused("refused", true)
		e.down["acme/web"] = http.StatusForbidden
		e.advance(time.Minute)
		e.wantAsked("all of it")
		delete(e.down, "acme/web")
		e.says(1, notes(gaveUp))
		e.says(2, notes(replaced))
		e.advance(time.Minute)
		e.wantAsked("back, long before the hour is over", 1, 2)
		e.wantRefused("a read worked", false)
	})
}

// One sign-in, two repositories, and only one owner accepted the permission.
func TestJobNotTakenTwoInstallations(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			e := newNotTakenEnv(t)
			e.watch("acme/web", "acme/api")
			e.job(2, 0, "")
			e.other[2] = true
			e.fails(2, status)
			for hour := range int64(8) {
				e.job(10+hour, 0, notes(replaced)) // acme/web's can be read, each hour
				if got := e.sync(); !slices.Contains(got, 2) || !slices.Contains(got, 10+hour) {
					t.Errorf("hour %d: asked for %v", hour, got)
				}
				e.wantRefused(fmt.Sprint("hour ", hour), true)
				e.advance(10 * time.Minute)
				e.job(30+hour, 0, notes(replaced))
				e.wantAsked("only where it may read", 30+hour)
				e.wantRefused(fmt.Sprint("a read elsewhere, hour ", hour), true)
				e.advance(51 * time.Minute)
			}
			e.says(2, notes(gaveUp))
			e.wantAsked("accepted there too", 2)
			e.wantRefused("both can be read", false)
			e.wantTold("found", 2)
		})
	}
}

// State that can't be understood is as good as none, for the pages and the next
// sync, which writes it anew.
func TestJobNotTakenBrokenState(t *testing.T) {
	for _, raw := range []string{`{"jobs":[]}`, `{"jobs":`, `null`, `[]`, `{"jobs":{"1":{"read":"x"}}}`, `{"jobs":{"x":{}}}`} {
		t.Run(raw, func(t *testing.T) {
			e := newNotTakenEnv(t)
			e.job(1, time.Minute, notes(gaveUp))
			e.sync()
			e.login()
			if _, err := e.st.DB.Exec(`UPDATE state SET value_json=? WHERE key=?`, raw, notTakenKey); err != nil {
				t.Fatal(err)
			}
			pages := func() {
				t.Helper()
				for _, p := range []string{"/api/ui/overview", "/api/ui/jobs"} {
					e.mustStatus(http.StatusOK, "GET", p, nil)
				}
			}
			pages()
			e.advance(time.Minute)
			e.wantAsked("asked again", 1)
			e.wantTold("found again", 1)
			pages()
			e.advance(time.Minute)
			e.wantAsked("and kept")
		})
	}
	var log bytes.Buffer
	e := newNotTakenEnv(t)
	e.srv.Log = slog.New(slog.NewTextHandler(&log, nil))
	if err := e.st.PutState(t.Context(), notTakenKey, "asa_TESTTOKEN"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		e.told()
		e.sync()
	}
	if got := log.String(); strings.Count(got, "could not be read, so they are asked about again") != 1 || strings.Contains(got, "asa_TESTTOKEN") {
		t.Errorf("log %q", got)
	}
}

// Counts and times that can't be right, as after the clock was set back, neither
// stop the reads nor the server.
func TestJobNotTakenDamagedState(t *testing.T) {
	e := newNotTakenEnv(t)
	e.job(1, time.Minute, "")
	e.fails(1, http.StatusUnauthorized)
	far := e.now().Add(1000 * time.Hour)
	if err := e.st.PutState(t.Context(), notTakenKey, notTakenState{Credential: budgetKey("asa_TESTPOLL"),
		Jobs: map[int64]notTakenJob{1: {Tries: -9, Fails: -9, NextAt: far}}, Repos: map[string]notTakenRepo{"acme/web": {Fails: -9, NextAt: far}}}); err != nil {
		t.Fatal(err)
	}
	e.wantAsked("at once", 1)
	e.says(1, notes(gaveUp))
	e.advance(time.Minute)
	e.wantAsked("after the first pause", 1)
	e.wantTold("found", 1)
}

func TestJobNotTakenUnwatched(t *testing.T) {
	e := newNotTakenEnv(t)
	e.job(1, time.Minute, notes(gaveUp))
	e.sync()
	e.watch("acme/api")
	e.wantTold("not watched")
	e.watch("Acme/Web")
	e.wantTold("watched again", 1)
}

// GitHub can leave out when a job ended. Its creation counts then.
func TestJobNotTakenWithoutEnd(t *testing.T) {
	e := newNotTakenEnv(t)
	e.job(1, time.Minute, notes(gaveUp))
	e.jobs[0].Completed = nil
	e.wantAsked("first", 1)
	alerts, err := e.srv.scalerAlerts(t.Context(), e.now())
	if err != nil || len(alerts) != 1 || !alerts[0].Since.Equal(e.jobs[0].Created) {
		t.Errorf("%+v, %v", alerts, err)
	}
}

// The queue read that comes due while these requests are made runs between them.
func TestJobNotTakenLetsTheQueueReadIn(t *testing.T) {
	e := newNotTakenEnv(t)
	for id := range int64(3) {
		e.job(id+1, time.Duration(id+1)*time.Minute, notes(replaced))
	}
	due := false
	e.asking = func() {
		if !due {
			due, e.srv.jobs.queueStart = true, time.Now().Add(-time.Hour)
		}
	}
	e.wantAsked("all", 1, 2, 3)
	first := slices.Index(e.requests, "/check-runs/1/annotations")
	if second := slices.Index(e.requests, "/check-runs/2/annotations"); !slices.Contains(e.requests[first:second], "/actions/runs") {
		t.Errorf("no queue read between them: %q", e.requests)
	}
}

// One job that can't be read is no failure of the sync.
func TestJobNotTakenOwnFaultIsNoSyncFailure(t *testing.T) {
	for name, fail := range map[string]func(*notTakenEnv){
		"404 after others were read": func(e *notTakenEnv) { e.fails(2, http.StatusNotFound) },
		"410":                        func(e *notTakenEnv) { e.fails(2, http.StatusGone) },
		"no list":                    func(e *notTakenEnv) { e.says(2, "{}") },
	} {
		t.Run(name, func(t *testing.T) {
			e := newNotTakenEnv(t)
			e.job(1, time.Minute, notes(replaced))
			e.job(2, 2*time.Minute, "")
			fail(e)
			for range 7 {
				e.sync()
				if st, err := e.st.JobGitHubStatus(t.Context()); err != nil || st.LastError != "" {
					t.Errorf("%q, %v", st.LastError, err)
				}
				e.wantRefused("nor a lack of the permission", false)
				e.advance(31 * time.Minute)
			}
			e.wantAsked("after five tries")
		})
	}
}

// The warning says how many jobs couldn't be checked.
func TestJobNotTakenUnreadCount(t *testing.T) {
	e := newNotTakenEnv(t)
	e.watch("acme/web", "acme/api")
	for id := range int64(3) {
		e.job(id+1, time.Duration(id+1)*time.Minute, "")
		e.fails(id+1, http.StatusForbidden)
	}
	e.job(4, 0, notes(replaced)) // of the other repository, where nothing is refused
	e.job(5, 0, "")
	e.fails(5, http.StatusBadGateway)
	e.other[4], e.other[5] = true, true
	e.sync()
	if st, err := e.srv.githubStatus(t.Context()); err != nil || !st.ChecksRefused || st.ChecksUnread != 3 {
		t.Errorf("%v %d, %v", st.ChecksRefused, st.ChecksUnread, err)
	}
	e.advance(25 * time.Hour)
	if st, err := e.srv.githubStatus(t.Context()); err != nil || !st.ChecksRefused || st.ChecksUnread != 0 {
		t.Errorf("a day later: %v %d, %v", st.ChecksRefused, st.ChecksUnread, err)
	}
}

// Fewer reads as the hourly budget fills, none once it is used up.
func TestJobNotTakenHourlyBudget(t *testing.T) {
	for used, want := range map[int]int{0: 5, 300: 2, 394: 0} {
		t.Run(fmt.Sprint(used), func(t *testing.T) {
			e := newNotTakenEnv(t)
			e.srv.jobs.requestLimit = 400
			for id := range int64(7) {
				e.job(id+1, time.Duration(id+1)*time.Minute, notes(replaced))
			}
			if err := e.st.PutState(t.Context(), budgetKey("asa_TESTPOLL"), githubBudget{Minutes: map[int64]int{e.now().Truncate(time.Minute).Unix(): used}}); err != nil {
				t.Fatal(err)
			}
			if got := e.sync(); len(got) != want {
				t.Errorf("asked for %v, want %d", got, want)
			}
		})
	}
}

// again starts the run again: a newer attempt that queues.
func (e *notTakenEnv) again(id int64) {
	e.attempt = 2
	e.jobs = append(e.jobs, github.Job{ID: id, Attempt: 2, Name: "test", Status: "queued", Created: e.now(), Labels: []string{"linux"}})
}

func (e *notTakenEnv) wantRefused(when string, want bool) {
	e.t.Helper()
	if st, err := e.srv.githubStatus(e.t.Context()); err != nil || st.ChecksRefused != want {
		e.t.Errorf("%s: refused %v, want %v, %v", when, st.ChecksRefused, want, err)
	}
}

// When GitHub asks to wait, nothing more is asked and no try is used up.
func TestJobNotTakenThrottled(t *testing.T) {
	e := newNotTakenEnv(t)
	for id := range int64(2) {
		e.job(id+1, time.Duration(id+1)*time.Minute, notes(gaveUp))
	}
	e.fails(1, http.StatusForbidden, "Retry-After", "60")
	e.wantAsked("throttled", 1)
	st, _, err := e.srv.notTaken(t.Context())
	if err != nil || len(st.Jobs)+len(st.Repos) != 0 {
		t.Errorf("%+v, %v", st, err)
	}
	e.says(1, notes(gaveUp))
	e.advance(20 * time.Minute)
	e.wantAsked("after the wait", 1, 2)
}

// The reads are optional work: after the live reads, a few in each sync, fewer
// as GitHub's count falls and none at the reserve.
func TestJobNotTakenBudget(t *testing.T) {
	e := newNotTakenEnv(t)
	for id := range int64(7) {
		e.job(id+1, time.Duration(id+1)*time.Minute, notes(gaveUp))
	}
	e.remaining = "1750"
	e.wantAsked("half of the room", 1, 2, 3)
	live := slices.Index(e.requests, "/actions/runs/7/jobs")
	if first := slices.IndexFunc(e.requests, func(p string) bool { return strings.HasPrefix(p, "/check-runs/") }); live < 0 || first < live {
		t.Errorf("not after the live reads: %q", e.requests)
	}
	e.remaining = "1000"
	e.advance(2 * time.Hour)
	e.wantAsked("at the reserve")
	e.remaining = "4200"
	e.advance(2 * time.Hour)
	e.wantAsked("the rest", 4, 5, 6, 7)

	for id := int64(11); id <= 17; id++ {
		e.job(id, time.Duration(id)*time.Minute, notes(gaveUp))
	}
	e.advance(2 * time.Hour)
	e.wantAsked("at most five", 11, 12, 13, 14, 15)
	e.advance(2 * time.Hour)
	e.wantAsked("then the others", 16, 17)
}
