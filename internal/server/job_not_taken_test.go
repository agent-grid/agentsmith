package server

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// GitHub's answers for a job that was cancelled while it waited. The form and
// the message of a replaced one are recorded; the message of one that GitHub
// gave up on is as #910 quotes it.
const (
	noteForm = `{"path":".github","blob_href":"https://github.com/acme/web/blob/0000000/.github","start_line":1,"start_column":null,"end_line":1,"end_column":null,"annotation_level":"failure","title":"","message":%q,"raw_details":""}`
	gaveUp   = "The job was not acquired by Runner of type self-hosted even after multiple attempts"
	replaced = "Canceling since a higher priority waiting request for ci-7 exists"
	byHand   = "The run was canceled by @octocat."
)

func notes(messages ...string) string {
	var out []string
	for _, m := range messages {
		out = append(out, fmt.Sprintf(noteForm, m))
	}
	return "[" + strings.Join(out, ",") + "]"
}

// notTakenEnv is a server beside a GitHub with one run, whose jobs were
// cancelled while they waited.
type notTakenEnv struct {
	*testEnv
	jobs      []github.Job
	answer    map[int64]func(http.ResponseWriter) // what GitHub says of a job
	requests  []string                            // the paths of the last cycle
	remaining string
}

func newNotTakenEnv(t *testing.T) *notTakenEnv {
	e := &notTakenEnv{testEnv: newTestEnv(t), answer: map[int64]func(http.ResponseWriter){}, remaining: "4200"}
	e.freeze()
	e.watch("acme/web")
	connectGitHub(t, e.st)
	began := e.now().Add(-time.Hour)
	fake := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", e.remaining)
		path := strings.TrimPrefix(r.URL.Path, "/repos/acme/web")
		e.requests = append(e.requests, path)
		switch path {
		case "":
			testJSON(t, w, github.Repo{DefaultBranch: "main"})
		case "/actions/runs":
			run := github.Run{ID: 7, Name: "CI", Event: "push", Branch: "main", Created: began, Updated: e.now(), Status: "completed", Conclusion: "cancelled", Attempt: 1}
			testJSON(t, w, map[string]any{"workflow_runs": []github.Run{run}, "total_count": 1})
		case "/actions/runs/7/jobs":
			testJSON(t, w, map[string]any{"jobs": e.jobs, "total_count": len(e.jobs)})
		case "/actions/runners":
			testJSON(t, w, map[string]any{"runners": []any{}, "total_count": 0})
		default:
			var id int64
			if _, err := fmt.Sscanf(path, "/check-runs/%d/annotations", &id); err != nil || e.answer[id] == nil {
				t.Errorf("unexpected GitHub endpoint %q", r.URL.Path)
				http.NotFound(w, r)
				return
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
	return asked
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

// Only GitHub's own message says that it gave up. Each job is read once, on a
// server that starts and stops no machines.
func TestJobNotTaken(t *testing.T) {
	e := newNotTakenEnv(t)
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

// A failed read says nothing. It is tried again a few times, further and
// further apart.
func TestJobNotTakenUnread(t *testing.T) {
	e := newNotTakenEnv(t)
	e.job(1, time.Minute, "")
	e.fails(1, http.StatusBadGateway)
	e.wantAsked("first", 1)
	for i, wait := range []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour} {
		e.advance(wait - time.Second)
		e.wantAsked(fmt.Sprint("too early for ", i+2))
		e.advance(time.Second)
		if i == 1 {
			e.says(1, "null") // no list: not read either
		}
		e.wantAsked(fmt.Sprint("try ", i+2), 1)
	}
	e.says(1, notes(gaveUp))
	e.advance(5 * time.Hour)
	e.wantAsked("after the last try")
	e.wantTold("never read")

	e.job(2, 0, "")
	e.fails(2, http.StatusNotFound)
	e.wantAsked("another job", 2)
	e.says(2, notes(gaveUp))
	e.advance(time.Minute)
	e.wantAsked("its second try", 2)
	e.wantTold("read at last", 2)
}

// A credential that may not read the messages costs one request an hour, not
// one for each job, and uses up no tries.
func TestJobNotTakenRefused(t *testing.T) {
	e := newNotTakenEnv(t)
	for id := range int64(3) {
		e.job(id+1, time.Duration(id+1)*time.Minute, "")
		e.fails(id+1, http.StatusForbidden)
	}
	for hour := range 7 {
		e.wantAsked(fmt.Sprint("hour ", hour), 1)
		if st, err := e.st.JobGitHubStatus(t.Context()); err != nil || st.LastError != "" {
			t.Fatalf("the sync itself is fine: %+v, %v", st, err)
		}
		e.advance(59 * time.Minute)
		e.wantAsked("within the hour")
		e.advance(time.Minute)
	}
	for id := range int64(3) {
		e.says(id+1, notes(gaveUp))
	}
	e.wantAsked("allowed now", 1, 2, 3)
	e.wantTold("all of them", 1, 2, 3)
}

// When GitHub asks to wait, nothing more is asked and no try is used up.
func TestJobNotTakenThrottled(t *testing.T) {
	e := newNotTakenEnv(t)
	for id := range int64(2) {
		e.job(id+1, time.Duration(id+1)*time.Minute, notes(gaveUp))
	}
	e.fails(1, http.StatusForbidden, "Retry-After", "60")
	e.wantAsked("throttled", 1)
	st, err := e.srv.notTaken(t.Context())
	if err != nil || len(st.Jobs)+len(st.Refused) != 0 {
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

// Each such job sounds once, several in one look are one message, and none is
// said to have been lost at a stop.
func TestJobNotTakenAlarm(t *testing.T) {
	e := newNotTakenEnv(t)
	e.job(1, time.Minute, notes(gaveUp))
	e.sync()
	x := listen(e.testEnv)
	const word = "GitHub gave up"
	x.want("one", x.hear(word), "sound|ACT NOW · No. 1\nGitHub gave up on a job because no runner took it. Run it again.")
	e.advance(2 * time.Hour)
	x.want("not again", x.hear(word))
	for id := int64(2); id <= 4; id++ {
		e.job(id, time.Minute, notes(gaveUp))
	}
	e.sync()
	x.want("three more", x.hear(word), "sound|ACT NOW · No. 2, 3, 4\nGitHub gave up on 3 jobs because no runner took them. Run them again.")
	e.advance(23 * time.Hour)
	x.want("no end", x.hear(word, "ENDED", "lost"))
}
