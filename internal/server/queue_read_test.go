package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// queueHub is a GitHub that keeps runs and their jobs, answers a request
// whose answer has not changed with 304, and counts both kinds.
type queueHub struct {
	mu        sync.Mutex
	runs      map[string][]*hubRun
	ok, same  int      // answers with a body, and 304s
	paths     []string // every request, path and query
	etags     []string // the If-None-Match of each
	fail      func(path string) bool
	missing   func(path string) bool // answers 404
	refuse    func(path string) bool // answers 403, too many requests
	remaining int
	reset     time.Time         // zero: no header
	tick      func(path string) // on every request, before its answer
	gate      func(path string) // on every request, path and query, before others are held up
	morePages bool              // a list by status always has a next page
	byCreated bool              // a list with created=from..to leaves out the runs outside it, as GitHub does
}

// queueListCount is how many lists one read asks for of each repository.
var queueListCount = len(slices.Concat(queueLists...))

type hubRun struct {
	run  github.Run
	jobs []github.Job
}

// hubGate has every request take d on the server's clock. Job lists take it
// together, wide at a time, and so do the lists of runs that are asked for at
// once: one is answered once wide of them are open, or after
// 3 s if no more come. So a server that asks for them one by one gets a clock
// that shows it.
type hubGate struct {
	wide int
	pass func() // moves the clock

	mu   sync.Mutex
	open int
	full chan struct{}
}

func (g *hubGate) wait(path string) {
	path, query, _ := strings.Cut(path, "?")
	if !strings.HasSuffix(path, "/jobs") && (!strings.Contains(query, "status=") || strings.Contains(query, "status=queued")) {
		g.pass()
		return
	}
	g.mu.Lock()
	if g.open++; g.open == 1 {
		g.full = make(chan struct{})
	}
	full := g.full
	release := func() { g.open = 0; g.pass(); close(full) }
	if g.open == g.wide {
		release()
	}
	g.mu.Unlock()
	select {
	case <-full:
	case <-time.After(3 * time.Second):
		g.mu.Lock()
		if g.full == full && g.open > 0 {
			release()
		}
		g.mu.Unlock()
	}
}

func (h *queueHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	gate := h.gate
	h.mu.Unlock()
	if gate != nil {
		gate(r.URL.Path + "?" + r.URL.RawQuery)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.paths, h.etags = append(h.paths, r.URL.Path+"?"+r.URL.RawQuery), append(h.etags, r.Header.Get("If-None-Match"))
	if h.tick != nil {
		h.tick(h.paths[len(h.paths)-1])
	}
	w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(h.remaining))
	if !h.reset.IsZero() {
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(h.reset.Unix(), 10))
	}
	if h.refuse != nil && h.refuse(r.URL.Path) {
		http.Error(w, "You have exceeded a secondary rate limit", http.StatusForbidden)
		return
	}
	if h.fail != nil && h.fail(r.URL.Path) {
		http.Error(w, "down", http.StatusInternalServerError)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/repos/"), "/")
	if !strings.HasPrefix(r.URL.Path, "/repos/") || len(parts) < 2 || h.missing != nil && h.missing(r.URL.Path) {
		http.NotFound(w, r)
		return
	}
	repo, rest := parts[0]+"/"+parts[1], strings.Join(parts[2:], "/")
	var body any
	switch {
	case rest == "":
		body = github.Repo{DefaultBranch: "main"}
	case rest == "actions/runners":
		body = map[string]any{"runners": []any{}, "total_count": 0}
	case rest == "actions/runs":
		list := []github.Run{}
		for _, hr := range slices.Backward(h.runs[repo]) {
			if status := r.URL.Query().Get("status"); status != "" && hr.run.Status != status {
				continue
			}
			if from, to, ok := strings.Cut(r.URL.Query().Get("created"), ".."); ok && h.byCreated {
				f, _ := time.Parse(time.RFC3339, from)
				t, _ := time.Parse(time.RFC3339, to)
				if hr.run.Created.Before(f) || hr.run.Created.After(t) {
					continue
				}
			}
			list = append(list, hr.run)
		}
		body = map[string]any{"workflow_runs": list, "total_count": len(list)}
		if q := r.URL.Query(); h.morePages && q.Get("status") != "" {
			page, _ := strconv.Atoi(q.Get("page"))
			q.Set("page", strconv.Itoa(page+1))
			w.Header().Set("Link", fmt.Sprintf(`<%s%s?%s>; rel="next"`, testutil.FakeURL(r), r.URL.Path, q.Encode()))
		}
	case strings.HasPrefix(rest, "actions/runs/"):
		id, tail, _ := strings.Cut(strings.TrimPrefix(rest, "actions/runs/"), "/")
		i := slices.IndexFunc(h.runs[repo], func(hr *hubRun) bool { return strconv.FormatInt(hr.run.ID, 10) == id })
		switch {
		case i < 0:
			http.NotFound(w, r)
			return
		case tail == "jobs":
			body = map[string]any{"jobs": h.runs[repo][i].jobs, "total_count": len(h.runs[repo][i].jobs)}
		default:
			body = h.runs[repo][i].run
		}
	default:
		http.NotFound(w, r)
		return
	}
	data, _ := json.Marshal(body)
	etag := fmt.Sprintf(`"%x"`, sha256.Sum256(data))
	if r.Header.Get("If-None-Match") == etag {
		h.same++
		w.WriteHeader(http.StatusNotModified)
		return
	}
	h.ok++
	w.Header().Set("ETag", etag)
	_, _ = w.Write(data)
}

// add puts a run on GitHub with one job per status, all created at created.
func (h *queueHub) add(repo string, id int64, created time.Time, runStatus string, labels []string, jobs ...string) *hubRun {
	h.mu.Lock()
	defer h.mu.Unlock()
	hr := &hubRun{run: github.Run{ID: id, Name: "CI", Event: "push", Branch: "main", Status: runStatus, Attempt: 1, Created: created, Updated: created}}
	for i, status := range jobs {
		hr.jobs = append(hr.jobs, github.Job{ID: id*10 + int64(i), Attempt: 1, Name: "job-" + strconv.Itoa(i), Status: status, Created: created, Started: &created, Labels: labels})
	}
	h.runs[repo] = append(h.runs[repo], hr)
	return hr
}

// heldLong has the runs of repo begin 4 days before now, too long ago to be read
// with the queue while GitHub holds them. Their jobs stay as new as they are.
func (h *queueHub) heldLong(repo string, now time.Time) {
	h.edit(func() {
		for _, hr := range h.runs[repo] {
			hr.run.Created = now.Add(-4 * 24 * time.Hour)
			hr.run.Updated = hr.run.Created
		}
	})
}

func (h *queueHub) edit(fn func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	fn()
}

// hubEvent is a change on GitHub, and when it comes.
type hubEvent struct {
	at time.Time
	do func()
}

// traffic is what happens in acme/web and acme/api when so many runs with so many
// jobs come in the hour from t0. A job starts 20 s after its run was created, the
// next one 40 s later, and each runs 4 minutes.
func (h *queueHub) traffic(t0 time.Time, runs, jobs int) (events []hubEvent) {
	for i := range runs {
		n := jobs / (runs - i)
		jobs -= n
		created := t0.Add(time.Duration(i) * time.Hour / time.Duration(runs))
		var hr *hubRun
		events = append(events, hubEvent{created, func() {
			hr = h.add([]string{"acme/web", "acme/api"}[i%2], int64(1000+i), created, "queued", selfHosted, slices.Repeat([]string{"queued"}, n)...)
		}})
		for k := range n {
			start := created.Add(20*time.Second + time.Duration(k)*40*time.Second)
			end := start.Add(4 * time.Minute)
			events = append(events, hubEvent{start, func() { h.start(hr, k, start) }}, hubEvent{end, func() {
				h.edit(func() {
					hr.jobs[k].Status, hr.jobs[k].Conclusion, hr.jobs[k].Completed, hr.run.Updated = "completed", "success", &end, end
					if !slices.ContainsFunc(hr.jobs, func(j github.Job) bool { return j.Status != "completed" }) {
						hr.run.Status, hr.run.Conclusion = "completed", "success"
					}
				})
			}})
		}
	}
	slices.SortStableFunc(events, func(a, b hubEvent) int { return a.at.Compare(b.at) })
	return events
}

// start marks job i started at at, as GitHub shows it.
func (h *queueHub) start(hr *hubRun, i int, at time.Time) {
	h.edit(func() {
		hr.run.Status, hr.run.Updated = "in_progress", at
		hr.jobs[i].Status, hr.jobs[i].Started = "in_progress", &at
	})
}

// jobReads counts the requests for job lists since paths was cleared.
func (h *queueHub) jobReads() (n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, p := range h.paths {
		if path, _, _ := strings.Cut(p, "?"); strings.HasSuffix(path, "/jobs") {
			n++
		}
	}
	return n
}

func (h *queueHub) counts() (ok, same, requests int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.ok, h.same, len(h.paths)
}

type queueEnv struct {
	*testing.T
	s   *Server
	hub *queueHub
	now time.Time
	t0  time.Time
	// clock guards now while requests are open: several move and read it.
	clock sync.Mutex
}

// pass moves the clock on, for the hub's ticks.
func (e *queueEnv) pass(d time.Duration) {
	e.clock.Lock()
	defer e.clock.Unlock()
	e.now = e.now.Add(d)
}

// slow has every request take d, and up to four job lists take it together.
func (e *queueEnv) slow(d time.Duration) {
	e.hub.edit(func() { e.hub.gate = (&hubGate{wide: queueParallel, pass: func() { e.pass(d) }}).wait })
}

// queueTest is a server that watches repos on a queueHub, with a personal
// login (120 s between fast reads), after its first full sync at t0.
func queueTest(t *testing.T, repos ...string) *queueEnv {
	t.Helper()
	e := newQueueEnv(t, repos...)
	e.full()
	return e
}

// ownQueueTest is queueTest with a credential that has an allowance of its own
// (60 s between fast reads): its full sync goes on under the fast read's floor.
func ownQueueTest(t *testing.T, repos ...string) *queueEnv {
	t.Helper()
	e := newOwnQueueEnv(t, repos...)
	e.full()
	return e
}

// newOwnQueueEnv is ownQueueTest before that sync.
func newOwnQueueEnv(t *testing.T, repos ...string) *queueEnv {
	t.Helper()
	e := newQueueEnv(t, repos...)
	if err := e.s.Store.PutSecret(t.Context(), store.SecretGitHubToken, "ghs_TESTTOKEN"); err != nil {
		t.Fatal(err)
	}
	return e
}

// newQueueEnv is queueTest before that sync.
func newQueueEnv(t *testing.T, repos ...string) *queueEnv {
	t.Helper()
	e := &queueEnv{T: t, s: jobTestServer(t, false), hub: &queueHub{runs: map[string][]*hubRun{}, remaining: 4200}, now: jobTestNow, t0: jobTestNow}
	e.s.Now = func() time.Time {
		e.clock.Lock()
		defer e.clock.Unlock()
		return e.now
	}
	fake := testutil.NewServer(t, e.hub)
	t.Cleanup(fake.Close)
	e.s.jobs.githubBase = fake.URL
	e.s.jobs.wait = func(context.Context, time.Duration) {}
	if err := e.s.Store.PutSetting(t.Context(), store.SettingWatchedRepos, repos); err != nil {
		t.Fatal(err)
	}
	if err := e.s.Store.PutSecret(t.Context(), store.SecretGitHubToken, "asa_TESTTOKEN"); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *queueEnv) full() {
	e.Helper()
	if _, err := e.s.pollCycle(e.Context()); err != nil {
		e.Fatal(err)
	}
}

// read makes one fast read at t0+at.
func (e *queueEnv) read(at time.Duration) {
	e.Helper()
	e.now = e.t0.Add(at)
	if _, err := e.s.queueCycle(e.Context()); err != nil {
		e.Fatal(err)
	}
}

func (e *queueEnv) status() api.GitHubStatus {
	e.Helper()
	gh, err := e.s.Store.JobGitHubStatus(e.Context())
	if err != nil || gh.Queue == nil {
		e.Fatalf("status %+v: %v", gh, err)
	}
	return gh
}

func (e *queueEnv) queue() queueNow {
	e.Helper()
	q, err := e.s.queue(e.Context(), e.now, e.status())
	if err != nil {
		e.Fatal(err)
	}
	return q
}

// warned is the labels of every queue item of what_needs_attention.
func (e *queueEnv) warned() []string {
	e.Helper()
	var out []string
	if err := e.s.attentionQueue(e.Context(), e.now, e.status(), nil, func(it mcp.AttentionItem) {
		out = append(out, strings.Join(it.Subject.Labels, ","))
	}); err != nil {
		e.Fatal(err)
	}
	return out
}

var selfHosted = []string{"self-hosted", "linux"}

// Case 1 (#633): a job that starts 20 s after it was created reads as waiting
// for one interval at most, never with a wait counted past the read that saw
// it, and its recorded wait is 20 s.
func TestQueueReadSeesAStartWithinOneInterval(t *testing.T) {
	e := queueTest(t, "acme/web")
	created := e.t0.Add(10 * time.Second)
	run := e.hub.add("acme/web", 1, created, "queued", selfHosted, "queued")
	e.read(15 * time.Second)
	q := e.queue()
	if len(q.Waiting) != 1 || !q.ReadAt.Equal(e.now) || q.Stale || q.Waiting[0].EarlierRead {
		t.Fatalf("after the first read: %+v", q)
	}
	e.hub.start(run, 0, created.Add(20*time.Second))
	// Nearly an interval on it still reads as waiting, for 5 s: what the read saw.
	e.now = e.t0.Add(130 * time.Second)
	if wait := openJobsAt(e.now, e.status()).Sub(created); wait != 5*time.Second {
		t.Fatalf("the wait before the next read is %s, want the 5s the read saw", wait)
	}
	e.read(135 * time.Second)
	if q := e.queue(); len(q.Waiting) != 0 || !q.ReadAt.Equal(e.now) {
		t.Fatalf("after the second read: %+v", q)
	}
	jobs, err := e.s.Store.QueryJobs(t.Context(), store.JobQuery{From: e.t0.Add(-time.Hour), To: e.now, ActiveOnly: true})
	if err != nil || len(jobs) != 1 || jobs[0].Status != "in_progress" || jobs[0].StartedAt == nil || jobs[0].StartedAt.Sub(jobs[0].CreatedAt) != 20*time.Second {
		t.Fatalf("the job: %+v %v", jobs, err)
	}
	waiting, started, err := e.s.Store.JobFirstSeen(t.Context(), 10)
	if err != nil || waiting == nil || !waiting.Equal(e.t0.Add(15*time.Second)) || started == nil || !started.Equal(e.now) {
		t.Fatalf("first seen waiting %v, started %v: %v", waiting, started, err)
	}
	samples, err := e.s.Store.QueueSamples(t.Context(), e.t0, e.now.Add(time.Minute))
	if err != nil || len(samples) < 2 {
		t.Fatalf("%d queue samples: %v", len(samples), err)
	}
	for _, smp := range samples {
		if smp.OldestWaitS != nil && *smp.OldestWaitS > 5 {
			t.Fatalf("a sample has a wait of %d s", *smp.OldestWaitS)
		}
	}
}

// Case 2: the fast read fails three times. The queue is marked stale, the
// figures stay those of the last read with its time, and a wait that was
// under the warning's limit then raises no warning by getting older unread.
func TestQueueReadFailing(t *testing.T) {
	e := queueTest(t, "acme/web")
	created := e.t0.Add(-7*time.Minute - 30*time.Second)
	e.hub.add("acme/web", 1, created, "queued", selfHosted, "queued")
	e.read(10 * time.Second)
	readAt := e.now
	e.hub.edit(func() { e.hub.fail = func(string) bool { return true } })
	for _, at := range []time.Duration{70, 130, 200} {
		e.read(at * time.Second)
		if q := e.status().Queue; !q.Failed || !q.DisplayStale || q.Stale != (at > 100) || q.LastError == "" || q.ReadAt == nil || !q.ReadAt.Equal(readAt) || q.PauseReason != "" {
			t.Fatalf("after a failed read at %ds: %+v", at, q)
		}
	}
	q := e.queue()
	if len(q.Waiting) != 1 || !q.Stale || !q.ReadAt.Equal(readAt) || e.status().Stale {
		t.Fatalf("the figures after three failures: %+v", q)
	}
	// Nearly 11 minutes after it was created, under 8 at the last read: the
	// warning starts at 10.
	if e.now.Sub(created) <= attnQueueWaitWarn || readAt.Sub(created) >= attnQueueWaitWarn {
		t.Fatal("the test's times are off")
	}
	if at := openJobsAt(e.now, e.status()); !at.Equal(readAt) {
		t.Fatalf("waits are measured to %s, want the last read at %s", at, readAt)
	}
	if got := e.warned(); len(got) != 0 {
		t.Fatalf("a warning from figures that are not being refreshed: %q", got)
	}
	// It reads again: fresh, and the job really is over the limit now.
	e.hub.edit(func() { e.hub.fail = nil })
	e.read(260 * time.Second)
	if q := e.status().Queue; q.Failed || q.Stale || q.DisplayStale || q.LastError != "" || !q.ReadAt.Equal(e.now) {
		t.Fatalf("after a good read: %+v", q)
	}
	if got := e.warned(); len(got) != 1 {
		t.Fatalf("warnings after a good read: %q", got)
	}
}

// Case 3: a wait over 5 minutes that the read did not see is read once more
// before it counts: it is cleared, confirmed, or left out of every decision.
func TestLongWaitIsConfirmedByOneRead(t *testing.T) {
	e := queueTest(t, "acme/web")
	old := e.t0.Add(-12 * time.Minute)
	// Of runs held for over 72 hours the fast read asks only for the jobs of those
	// with a long wait, so the full sync sees these first.
	started := e.hub.add("acme/web", 1, old, "waiting", []string{"self-hosted", "a"}, "queued")
	e.hub.add("acme/web", 2, old, "waiting", []string{"self-hosted", "b"}, "queued")
	e.hub.add("acme/web", 3, old, "waiting", []string{"self-hosted", "c"}, "queued")
	e.hub.heldLong("acme/web", e.t0)
	e.full()
	if q := e.queue(); len(q.Waiting) != 3 {
		t.Fatalf("after the full sync: %+v", q)
	}
	// One starts; of the two that still wait, one can't be read.
	e.hub.edit(func() {
		at := e.t0.Add(30 * time.Second)
		started.jobs[0].Status, started.jobs[0].Started = "in_progress", &at
		e.hub.fail = func(path string) bool { return strings.HasSuffix(path, "/runs/3/jobs") }
		e.hub.paths = nil
	})
	e.read(2 * time.Minute)
	reads := map[string]int{}
	for _, p := range e.hub.paths {
		if path, _, _ := strings.Cut(p, "?"); strings.HasSuffix(path, "/jobs") {
			reads[path[strings.Index(path, "/runs/"):]]++
		}
	}
	if len(reads) != 3 || reads["/runs/1/jobs"] != 1 || reads["/runs/2/jobs"] != 1 || reads["/runs/3/jobs"] != 1 {
		t.Fatalf("job reads to confirm the long waits: %v", reads)
	}
	q := e.queue()
	if len(q.Waiting) != 2 {
		t.Fatalf("after the read: %+v", q)
	}
	byID := map[int64]bool{}
	for _, j := range q.Waiting {
		byID[j.ID] = j.EarlierRead
	}
	if earlier, ok := byID[20]; !ok || earlier {
		t.Fatalf("the confirmed job: listed %v, earlier read %v", ok, earlier)
	}
	if earlier, ok := byID[30]; !ok || !earlier {
		t.Fatalf("the job that could not be read: listed %v, earlier read %v", ok, earlier)
	}
	// Only the confirmed wait warns, and only it may start a machine.
	if got := e.warned(); len(got) != 1 || !strings.Contains(got[0], "b") {
		t.Fatalf("warnings: %q", got)
	}
	settings, err := e.s.Store.Settings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.s.waitingPicture(t.Context(), e.now)
	if err != nil {
		t.Fatal(err)
	}
	in, err := e.s.scalerInput(t.Context(), e.now, p, settings, scalerLast{})
	if err != nil || len(in.Demand) != 2 {
		t.Fatalf("scaler demand %+v: %v", in.Demand, err)
	}
	for _, d := range in.Demand {
		if d.StopOnly != (d.ID == "30") {
			t.Fatalf("job %s: stop only %v", d.ID, d.StopOnly)
		}
	}
}

// Case 3, in the full sync: it confirms an unchanged run without reading its
// jobs again, but nothing starts on jobs last read more than 90 seconds ago,
// and none is warned about after 3 minutes, until a fast read has seen them.
func TestFullSyncCarriesNoWaitOn(t *testing.T) {
	e := queueTest(t, "acme/web")
	e.hub.add("acme/web", 1, e.t0.Add(-12*time.Minute), "queued", selfHosted, "queued")
	e.full()
	for _, tc := range []struct {
		at             time.Duration
		earlier, warns bool // no start on it; still a warning
	}{{80 * time.Second, false, true}, {2 * time.Minute, true, true}, {4 * time.Minute, true, false}} {
		e.hub.edit(func() { e.hub.paths = nil })
		e.now = e.t0.Add(tc.at)
		e.full()
		if n := e.hub.jobReads(); n != 0 {
			t.Fatalf("%s after the last read of the jobs: %d job reads", tc.at, n)
		}
		if q := e.queue(); len(q.Waiting) != 1 || q.Waiting[0].EarlierRead != tc.earlier || !q.ReadAt.Equal(e.now) || (len(e.warned()) == 1) != tc.warns {
			t.Fatalf("%s after the last read of the jobs: %+v, warnings %q", tc.at, q, e.warned())
		}
	}
	e.read(5 * time.Minute)
	if q := e.queue(); len(q.Waiting) != 1 || q.Waiting[0].EarlierRead || len(e.warned()) != 1 {
		t.Fatalf("after a fast read: %+v, warnings %q", q, e.warned())
	}
}

// Case 4: a pending job waits its turn in a concurrency group, not for a
// runner.
func TestPendingIsNotWaitingForARunner(t *testing.T) {
	e := queueTest(t, "acme/web")
	e.hub.add("acme/web", 1, e.t0.Add(5*time.Second), "queued", selfHosted, "queued", "pending")
	e.read(10 * time.Second)
	q := e.queue()
	if len(q.Waiting) != 1 || q.Waiting[0].ID != 10 || q.Pending != 1 {
		t.Fatalf("%+v", q)
	}
	p, err := e.s.waitingPicture(t.Context(), e.now)
	if err != nil || p.now.Jobs != 1 || p.now.PendingJobs != 1 {
		t.Fatalf("waiting now: %d jobs, %d pending: %v", p.now.Jobs, p.now.PendingJobs, err)
	}
	totals, err := e.s.Store.OpenJobTotals(t.Context(), e.t0.Add(-time.Hour), e.now)
	if err != nil || totals.Queued != 1 || totals.Pending != 1 {
		t.Fatalf("open totals %+v: %v", totals, err)
	}
}

func (e *queueEnv) fastCount() int {
	e.Helper()
	var key string
	if _, err := e.s.Store.GetState(e.Context(), "github_poll_budget_key", &key); err != nil {
		e.Fatal(err)
	}
	b, err := e.s.readGitHubBudget(e.Context(), key)
	if err != nil {
		e.Fatal(err)
	}
	n := 0
	for _, c := range b.FastMinutes {
		n += c
	}
	return n
}

// Case 5: nothing changed on GitHub between two fast reads: every answer of
// the second is a 304, and it counts no request.
func TestQueueReadUnchangedCostsNothing(t *testing.T) {
	e := queueTest(t, "acme/web", "acme/api")
	e.hub.add("acme/web", 1, e.t0.Add(5*time.Second), "queued", selfHosted, "queued", "queued")
	run := e.hub.add("acme/api", 2, e.t0.Add(5*time.Second), "queued", selfHosted, "queued")
	e.hub.start(run, 0, e.t0.Add(8*time.Second))
	e.read(10 * time.Second)
	ok, same, _ := e.hub.counts()
	counted := e.fastCount()
	if counted == 0 {
		t.Fatal("the first read counted no request")
	}
	e.read(130 * time.Second)
	ok2, same2, _ := e.hub.counts()
	// The lists of each repository and the jobs of both open runs.
	if ok2 != ok || same2-same != 2*queueListCount+2 || e.fastCount() != counted {
		t.Fatalf("second read: %d answers with a body, %d not modified, %d counted (was %d)", ok2-ok, same2-same, e.fastCount(), counted)
	}
	if q := e.queue(); len(q.Waiting) != 2 || !q.ReadAt.Equal(e.now) || q.Waiting[0].EarlierRead {
		t.Fatalf("the unchanged read did not confirm the queue: %+v", q)
	}
}

// Every read that succeeds moves read_at, also one that brought nothing new:
// all its answers were 304.
func TestQueueReadAllNotModifiedMovesReadAt(t *testing.T) {
	e := queueTest(t, "acme/web", "acme/api")
	e.hub.add("acme/web", 1, e.t0.Add(5*time.Second), "queued", selfHosted, "queued")
	e.read(10 * time.Second)
	for i := range 3 {
		ok, same, _ := e.hub.counts()
		e.now = e.now.Add(100 * time.Second)
		if q := e.status().Queue; !q.Stale || q.DisplayStale {
			t.Fatalf("100 s after a read: %+v", q)
		}
		e.read(e.now.Sub(e.t0))
		if ok2, same2, _ := e.hub.counts(); ok2 != ok || same2 == same {
			t.Fatalf("read %d: %d answers with a body, %d not modified", i, ok2-ok, same2-same)
		}
		if q := e.status().Queue; q.Stale || q.DisplayStale || q.Failed || q.ReadAt == nil || !q.ReadAt.Equal(e.now) {
			t.Fatalf("read %d, all 304: %+v", i, q)
		}
	}
}

// Reads that would take 40 seconds, a minute apart from start to start: each
// is cut in time, so the one before it is never stale when it is stored, and
// what it did not reach comes first in the next.
func TestSlowQueueReadsAreNeverStale(t *testing.T) {
	e := queueTest(t, "acme/web")
	if err := e.s.Store.PutSetting(t.Context(), store.SettingQueueIntervalS, 60); err != nil {
		t.Fatal(err)
	}
	e.s.jobs.requestLimit = 1 << 20
	const runs = 32 // with the lists, over 40 s at 4 s a request, four job lists at a time
	for id := range int64(runs) {
		e.hub.add("acme/web", id+1, e.t0.Add(time.Second), "queued", selfHosted, "queued")
	}
	e.hub.edit(func() { e.hub.paths = nil })
	e.slow(4 * time.Second)
	start, longest := e.t0.Add(time.Minute), time.Duration(0)
	for i := range 6 {
		before := *e.status().Queue
		e.now = start
		delay, err := e.s.queueCycle(t.Context())
		if err != nil || delay != time.Minute {
			t.Fatalf("read %d: next in %s, %v", i, delay, err)
		}
		q := e.status().Queue
		if store.QueueStale(&before, e.now) || q.Stale || q.Failed || !q.ReadAt.Equal(start) {
			t.Fatalf("read %d ended %s after its start: before %+v, now %+v", i, e.now.Sub(start), before, q)
		}
		longest = max(longest, e.now.Sub(start))
		if i == 1 {
			read := map[string]bool{}
			for _, p := range e.hub.paths {
				if strings.Contains(p, "/jobs?") {
					read[p] = true
				}
			}
			if len(read) != runs {
				t.Fatalf("%d of %d runs had their jobs read in two reads", len(read), runs)
			}
		}
		if start = queueDue(start, delay); e.now.After(start) {
			start = e.now
		}
	}
	if longest < queueReadTimeMin || longest > store.QueueStaleAfter-time.Minute {
		t.Fatalf("the longest read took %s", longest)
	}
	t.Logf("reads cut after %s at the longest, at 4 s a request", longest)
}

// A request that hangs is cut at the deadline of its read (wall clock): in a
// job list it ends the read, which counts; in a listing the read failed.
func TestQueueReadCutsARequestThatHangs(t *testing.T) {
	e := queueTest(t, "acme/web")
	c := queueCycle{server: e.s, ctx: t.Context()}
	done, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	c.req = done
	if !c.cut() || c.more() || c.fail("acme/web", "list queued runs", context.DeadlineExceeded) || !strings.Contains(c.err, "took too long") {
		t.Fatalf("after the deadline: %+v", c.err)
	}
	for interval, want := range map[time.Duration]time.Duration{30 * time.Second: 55 * time.Second, time.Minute: 25 * time.Second, 2 * time.Minute: 25 * time.Second} {
		if got := queueReadTime(interval); got != want {
			t.Errorf("a read at %s has %s, want %s", interval, got, want)
		}
	}
}

// A full sync takes longer than the queue may go unread: the fast read that
// comes due runs between its requests, and what the sync stores after it does
// not make those jobs older again.
func TestFastReadDuringAFullSync(t *testing.T) {
	e := queueTest(t, "acme/web", "acme/api")
	e.hub.add("acme/web", 1, e.t0.Add(time.Second), "queued", selfHosted, "queued")
	e.hub.add("acme/api", 2, e.t0.Add(time.Second), "queued", selfHosted, "queued")
	start := e.t0.Add(6 * time.Minute)
	e.now = start
	due := false
	e.hub.edit(func() {
		e.hub.paths = nil
		e.hub.tick = func(path string) {
			e.pass(2 * time.Second)
			if !due && strings.Contains(path, "created=") {
				due, e.s.jobs.queueStart = true, time.Now().Add(-time.Hour)
			}
		}
	})
	e.full()
	fast := 0
	for _, p := range e.hub.paths {
		if strings.Contains(p, "status=") {
			fast++
		}
	}
	gh := e.status()
	if fast != 2*queueListCount || !gh.LastSuccessAt.Equal(start) || gh.LastError != "" {
		t.Fatalf("%d status listings, want one read of 2 repositories; %+v", fast, gh)
	}
	if want := start.Add(2 * time.Second); !gh.Queue.ReadAt.Equal(want) || gh.Queue.Failed {
		t.Fatalf("queue %+v, want read at %s", gh.Queue, want)
	}
	if q := e.queue(); len(q.Waiting) != 2 || q.Waiting[0].EarlierRead || q.Waiting[1].EarlierRead {
		t.Fatalf("after the sync: %+v", q)
	}
	if time.Since(e.s.jobs.queueStart) > time.Minute {
		t.Fatal("the next fast read is not counted from the one in the sync")
	}
}

// slowFull runs a full sync at start in which one fast read comes due after the
// first listing. on is called for every request from that read on.
func (e *queueEnv) slowFull(start time.Time, on func(path string)) {
	e.Helper()
	e.now = start
	due := false
	e.hub.edit(func() {
		e.hub.tick = func(path string) {
			e.pass(time.Second)
			switch {
			case !due && strings.Contains(path, "created="):
				due, e.s.jobs.queueStart = true, time.Now().Add(-time.Hour)
			case due:
				on(path)
			}
		}
	})
	e.full()
	e.hub.edit(func() { e.hub.tick = nil })
}

// A fast read in a full sync is cut before it reaches a run that was cancelled
// after the sync listed it. The sync then confirms the run as listed: that is
// as old as the sync, not as the fast read, so nothing may start for its job.
func TestCutReadInAFullSyncConfirmsNothing(t *testing.T) {
	e := queueTest(t, "acme/web")
	run := e.hub.add("acme/web", 1, e.t0.Add(-time.Hour), "queued", selfHosted, "queued")
	e.full()
	start := e.t0.Add(20 * time.Second)
	cut := false
	e.slowFull(start, func(path string) {
		if !strings.Contains(path, "status=") {
			return
		}
		if !cut {
			cut = true
			run.run.Status, run.run.Conclusion, run.run.Updated = "completed", "cancelled", e.now
			run.jobs[0].Status, run.jobs[0].Conclusion = "completed", "cancelled"
		}
		e.pass(4 * time.Second) // with slowFull's one, six listings use up the read's 25 s
	})
	q := e.queue()
	if !cut || !q.ReadAt.After(start) || q.Stale || len(q.Ready) != 1 {
		t.Fatalf("not a sync with a cut read: %+v", q)
	}
	if !q.Ready[0].EarlierRead || !q.Ready[0].ReadAt.Equal(start) {
		t.Fatalf("a job the read did not reach counts as seen by it: %+v, read at %s", q.Ready[0], q.ReadAt)
	}
	settings, err := e.s.Store.Settings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.s.waitingPicture(t.Context(), e.now)
	if err != nil {
		t.Fatal(err)
	}
	in, err := e.s.scalerInput(t.Context(), e.now, p, settings, scalerLast{})
	if err != nil || len(in.Demand) != 1 || !in.Demand[0].StopOnly {
		t.Fatalf("scaler demand %+v: %v", in.Demand, err)
	}
	// The next read reaches it.
	e.read(2 * time.Minute)
	if q := e.queue(); len(q.Waiting) != 0 {
		t.Fatalf("after the next read: %+v", q)
	}
}

// A fast read in a full sync fails after it reached a run. The sync began
// before that read: it must not date the run's jobs back, which would hide
// them (known: read since, and not in it).
func TestFailedReadInAFullSyncHidesNoJob(t *testing.T) {
	e := queueTest(t, "acme/web")
	for id := range int64(4) {
		e.hub.add("acme/web", id+1, e.t0.Add(-time.Minute), "queued", selfHosted, "queued")
	}
	e.full()
	start, reached, failed := e.t0.Add(20*time.Second), 0, false
	e.hub.edit(func() {
		e.hub.fail = func(path string) bool { // all job lists of the fast read but the first
			if !strings.HasSuffix(path, "/jobs") {
				return false
			}
			reached++
			failed = failed || reached == 1+queueFailedRuns
			return reached <= 1+queueFailedRuns && !strings.HasSuffix(path, "/runs/4/jobs") // run 4 comes first
		}
	})
	e.slowFull(start, func(string) {})
	gh := e.status()
	if !failed || !gh.Queue.ReadAt.Equal(start) || !gh.LastSuccessAt.Equal(start) {
		t.Fatalf("%d job lists asked for; %+v", reached, gh.Queue)
	}
	q := e.queue()
	if len(q.Waiting) != 4 {
		t.Fatalf("%d jobs wait, want 4: %+v", len(q.Waiting), q)
	}
	later := 0
	for _, j := range q.Waiting {
		if j.ReadAt.Before(start) {
			t.Errorf("job %d was read at %s, before the sync", j.ID, j.ReadAt)
		}
		if j.ReadAt.After(start) {
			later++
		}
	}
	// The one the fast read read, and the two the sync read after it.
	if later != 3 {
		t.Errorf("%d jobs have the time of the fast read, want 3: %+v", later, q.Waiting)
	}
}

// On-demand VMs, like the scaler, are wanted only for jobs the last read saw.
// An idle runner without an agent takes one of those, never the job of an
// earlier read, which may have started; that one stays in the count (#594).
func TestBurstWantsOnlyJobsTheReadSaw(t *testing.T) {
	e := queueTest(t, "acme/web")
	b := burstDryRun()
	b.Pools = []api.BurstPool{{Repos: []string{"acme/web"}, Group: "ci", Labels: []string{"self-hosted", "linux", "big"}}}
	if err := e.s.Store.PutSetting(t.Context(), store.SettingBurst, b); err != nil {
		t.Fatal(err)
	}
	old := e.t0.Add(-20 * time.Minute)
	e.hub.add("acme/web", 1, old, "waiting", b.Pools[0].Labels, "queued")
	e.hub.add("acme/web", 2, old, "waiting", b.Pools[0].Labels, "queued")
	e.hub.heldLong("acme/web", e.t0)
	e.full()
	want := func(wanted int, earlier bool) {
		t.Helper()
		ov, err := e.s.computeOverview(t.Context(), "1h", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if got := ov.Burst; got.Wanted-got.Kept+got.Unserved != wanted || (got.EarlierRead != nil) != earlier || earlier && got.EarlierRead.Jobs != 1 || len(got.Groups) != 1 || got.Groups[0].Waiting != 2 || got.Groups[0].Overdue != 2 {
			t.Fatalf("burst %+v, want %d called for", got, wanted)
		}
	}
	idle := func(on bool) {
		t.Helper()
		if err := e.s.Store.PutState(t.Context(), runnerPollStatusKey+"acme/web", runnerPollStatus{CheckedAt: e.now}); err != nil {
			t.Fatal(err)
		}
		query := `DELETE FROM gh_runners WHERE id = 301`
		if on {
			query = `INSERT INTO gh_runners (repo, id, name, os, status, busy, labels_json, seen_at)
				VALUES ('acme/web', 301, 'vm-301', 'Linux', 'online', 0, '["self-hosted","linux","big"]', ` + strconv.FormatInt(e.now.Unix(), 10) + `)`
		}
		if _, err := e.s.Store.DB.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	want(2, false)
	idle(true)
	want(1, false)
	idle(false)
	e.hub.edit(func() { e.hub.fail = func(path string) bool { return strings.HasSuffix(path, "/runs/2/jobs") } })
	e.read(2 * time.Minute)
	want(1, true)
	idle(true)
	want(0, true)
}

// A sync on request without "full" is the fast read only while the full sync is
// healthy. After a failed one, and in a pause, it is the full sync's retry: the
// error goes away, and the allowance is read again.
func TestSyncOnRequestRetriesTheFullSync(t *testing.T) {
	post := func(e *queueEnv) {
		t.Helper()
		rec := httptest.NewRecorder()
		e.s.handleGitHubRetry(rec, httptest.NewRequest("POST", "/api/ui/github/sync", strings.NewReader("{}")))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("POST: %d %s", rec.Code, rec.Body)
		}
	}
	t.Run("failed", func(t *testing.T) {
		e := queueTest(t, "acme/web")
		e.hub.edit(func() { e.hub.fail = func(string) bool { return true } })
		e.now = e.t0.Add(6 * time.Minute)
		e.full()
		if e.status().LastError == "" {
			t.Fatal("the full sync did not fail")
		}
		e.hub.edit(func() { e.hub.fail = nil })
		e.now = e.now.Add(time.Minute)
		if post(e); !e.s.jobs.retry.wantsFull() {
			t.Fatal("a retry after a failed full sync is a fast read")
		}
		e.full()
		if gh := e.status(); gh.LastError != "" || !gh.LastSuccessAt.Equal(e.now) {
			t.Fatalf("after the retry: %+v", gh)
		}
		e.now = e.now.Add(time.Minute)
		if post(e); e.s.jobs.retry.wantsFull() {
			t.Fatal("a request while the full sync is healthy is a full one")
		}
	})
	t.Run("paused", func(t *testing.T) {
		e := queueTest(t, "acme/web")
		var key string
		if _, err := e.s.Store.GetState(t.Context(), "github_poll_budget_key", &key); err != nil {
			t.Fatal(err)
		}
		left := githubRateReserve - 1
		e.hub.edit(func() { e.hub.reset = e.now.Add(2 * time.Hour) })
		if err := e.s.editGitHubBudget(t.Context(), key, func(b *githubBudget) error {
			b.Remaining, b.Reset = &left, e.now.Add(time.Hour)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		e.now = e.now.Add(time.Minute)
		if post(e); !e.s.jobs.retry.wantsFull() {
			t.Fatal("a request in a pause is a fast read, which is paused too")
		}
		e.full() // reads the allowance, 4200 again, and syncs
		if gh := e.status(); gh.PauseReason != "" || !gh.LastSuccessAt.Equal(e.now) {
			t.Fatalf("after the retry: %+v", gh)
		}
	})
}

// On the App token the fast read and the full sync share GitHub's 5,000 an
// hour. The fast read comes first and never reaches the floor at which it
// stops. The full sync, at 100 requests a cycle here, runs on what is left,
// spread over the hour: never all of them at its start and then none.
func TestFullSyncLeavesTheFastReadItsAllowance(t *testing.T) {
	const floor, cost, every = syncNowFloor, 100, 6 // minutes
	steady := func(n int) func(int) int { return func(int) int { return n } }
	for _, tc := range []struct {
		name   string
		fast   func(minute int) int // the fast read's requests
		before int                  // the same a minute, in the hour before
		maxGap int                  // minutes without a full sync, the reset included
	}{
		{"quiet", steady(6), 6, every},
		{"busy", steady(44), 44, 13},
		{"at its cap", steady(50), 50, 25},
		{"at its cap, just started", steady(50), 0, 25},
		{"at its cap every other minute", func(m int) int { return 100 * (1 - m%2) }, 50, 30}, // two fit after the reads' lead: 0 and 30
		{"quiet, then at its cap", func(m int) int {
			if m < 20 {
				return 6
			}
			return 50
		}, 6, 13},
	} {
		t.Run(tc.name, func(t *testing.T) {
			left := 5000
			b := githubBudget{rateReading: rateReading{Remaining: &left, Reset: jobTestNow.Add(time.Hour)}, FastMinutes: map[int64]int{}}
			for m := 1; m < 60; m++ {
				b.FastMinutes[jobTestNow.Add(-time.Duration(m)*time.Minute).Unix()] = tc.before
			}
			next := jobTestNow
			var syncs []int
			for m := range 60 {
				now := jobTestNow.Add(time.Duration(m) * time.Minute)
				b.FastMinutes[now.Unix()] += tc.fast(m)
				left -= tc.fast(m)
				if !now.Before(next) {
					left -= cost
					syncs = append(syncs, m)
					next = now.Add(max(every*time.Minute, queueRoomDelay(cost, b, queueRequestsOwn, floor, now)))
				}
				if left < floor {
					t.Fatalf("the fast read stops at minute %d with %d left; syncs at %v", m, left, syncs)
				}
			}
			t.Logf("full syncs at minutes %v, %d requests left at the reset", syncs, left)
			for i, at := range syncs {
				if until := append(syncs, 60)[i+1]; until-at > tc.maxGap {
					t.Errorf("no full sync from minute %d to %d, want at most %d minutes; syncs at %v", at, until, tc.maxGap, syncs)
				}
			}
		})
	}
	low := floor
	if d := queueRoomDelay(cost, githubBudget{rateReading: rateReading{Remaining: &low, Reset: jobTestNow.Add(time.Hour)}}, queueRequestsOwn, floor, jobTestNow); d != 0 {
		t.Errorf("under the floor, where the fast read is paused, the full sync waits %s", d)
	}
}

// Agents are told how old the read is: past 90 seconds the replies say not to
// act on it and there is an attention item, info while only the interval of a
// login does it, a warning once a read is missing.
func TestQueueReadStaleIsSaid(t *testing.T) {
	e := queueTest(t, "acme/web")
	e.read(10 * time.Second)
	said := func(at time.Duration) (mcp.OpenJobs, *mcp.AttentionItem) {
		t.Helper()
		e.now = e.t0.Add(10*time.Second + at)
		out, err := e.s.attention(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range out.Items {
			if it.Kind == mcp.KindQueueReadStale {
				return out.OpenJobs, &it
			}
		}
		return out.OpenJobs, nil
	}
	if o, it := said(90 * time.Second); it != nil || o.ReadStale || o.ReadAt == nil || o.AgeS == nil || *o.AgeS != 90 {
		t.Fatalf("at 90 s: %+v, item %+v", o, it)
	}
	if o, it := said(100 * time.Second); it == nil || it.Severity != mcp.SeverityInfo || *it.Evidence.QueueAgeS != 100 || !o.ReadStale || o.Stale || *o.AgeS != 100 {
		t.Fatalf("at 100 s: %+v, item %+v", o, it)
	}
	if _, it := said(200 * time.Second); it == nil || it.Severity != mcp.SeverityWarning {
		t.Fatalf("at 200 s: item %+v", it)
	}
	gh := e.status()
	if s := mcpSync(gh, e.now); !s.QueueStale || s.QueueAgeS == nil || *s.QueueAgeS != 200 || !s.OK {
		t.Fatalf("the sync state: %+v", s)
	}
	if !burstStale(gh, 60, e.now) || burstStale(gh, 60, gh.Queue.ReadAt.Add(90*time.Second)) {
		t.Fatal("on-demand VMs go by another limit")
	}
}

// The fast read fails for 15 minutes, with a full sync every 4 (#662). The
// page's mark, the attention item and the reason that holds stops stay as they
// are after each sync, and all go with the first read that succeeds.
func TestAFailingQueueReadIsSaidSteadily(t *testing.T) {
	e := queueTest(t, "acme/web")
	e.appPace()
	e.read(10 * time.Second)
	item := func() (found *mcp.AttentionItem) {
		out, err := e.s.attention(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range out.Items {
			if it.Kind == mcp.KindQueueReadStale {
				found = &it
			}
		}
		return found
	}
	fresh := 0
	said := func(at time.Duration) {
		t.Helper()
		ov, err := e.s.computeOverview(t.Context(), "1h", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		q := ov.GitHub.Queue
		if !q.Failed || !q.DisplayStale || !strings.HasPrefix(q.LastError, "acme/web: ") || q.FailedSince == nil || !q.FailedSince.Equal(e.t0.Add(time.Minute)) {
			t.Fatalf("%s: the page gets %+v", at, q)
		}
		if at < 2*time.Minute { // the read before it still counts
			return
		}
		if !q.Stale {
			fresh++
		}
		if why := e.holds(); why != "the last queue read failed" {
			t.Fatalf("%s: stops held: %q", at, why)
		}
		if it := item(); it == nil || it.Severity != mcp.SeverityWarning || *it.Since != *mcp.TimePtr(q.FailedSince) || !strings.HasPrefix(it.Summary, "The last fast read of the waiting and running jobs failed") || strings.Contains(it.Summary, "none is started") != q.Stale {
			t.Fatalf("%s: item %+v", at, it)
		}
	}
	for m := 1; m <= 16; m++ {
		at := time.Duration(m) * time.Minute
		e.hub.edit(func() { e.hub.fail = func(path string) bool { return strings.HasSuffix(path, "/actions/runs") } })
		e.read(at)
		e.hub.edit(func() { e.hub.fail = nil })
		said(at)
		if m%4 == 0 {
			e.now = e.now.Add(30 * time.Second)
			e.full()
			said(at + 30*time.Second)
		}
	}
	if fresh < 6 {
		t.Fatalf("%d looks right after a full sync", fresh)
	}
	e.read(17 * time.Minute)
	if q := e.status().Queue; q.Failed || q.DisplayStale || q.LastError != "" || q.FailedSince != nil || e.holds() != "" || item() != nil {
		t.Fatalf("after a read that succeeds: %+v, %q, %+v", q, e.holds(), item())
	}
}

// Case 6: with an allowance of its own, under the floor of a sync on request the
// fast read pauses and says so. The full sync, which has a lower floor, goes on
// and refreshes the queue.
func TestQueueReadPausesUnderTheFloor(t *testing.T) {
	e := ownQueueTest(t, "acme/web")
	e.hub.add("acme/web", 1, e.t0.Add(5*time.Second), "queued", selfHosted, "queued")
	e.read(10 * time.Second)
	readAt := e.now
	e.hub.edit(func() { e.hub.remaining = syncNowFloor - 100 })
	e.read(130 * time.Second) // learns the count from its first answer, and stops
	_, _, before := e.hub.counts()
	e.read(250 * time.Second)
	if _, _, after := e.hub.counts(); after != before {
		t.Fatalf("%d requests while paused", after-before)
	}
	gh := e.status()
	if q := gh.Queue; q.PauseReason != api.GitHubPauseReserve || q.PausedUntil == nil || !q.PausedUntil.After(e.now) || q.Failed || !q.ReadAt.Equal(readAt) || !q.Stale {
		t.Fatalf("paused: %+v", q)
	}
	if gh.PauseReason != "" || gh.NextRetryAt != nil {
		t.Fatalf("the full sync is paused too: %+v", gh)
	}
	e.now = e.t0.Add(400 * time.Second)
	e.full()
	gh = e.status()
	if _, _, after := e.hub.counts(); after == before || gh.PauseReason != "" || gh.LastError != "" || gh.LastSuccessAt == nil || !gh.LastSuccessAt.Equal(e.now) {
		t.Fatalf("the full sync did not run: %+v", gh)
	}
	if q := gh.Queue; q.PauseReason != api.GitHubPauseReserve || !q.ReadAt.Equal(e.now) || q.Stale {
		t.Fatalf("after the full sync: %+v", q)
	}
}

// Other tools share a login's allowance. The fast read, which stops of machines
// need, goes on down to the login's reserve, and pauses there until the reset.
func TestQueueReadOnALoginGoesOnToItsReserve(t *testing.T) {
	e := queueTest(t, "acme/web")
	reset := e.t0.Add(40 * time.Minute)
	allow := func(remaining int, reset time.Time) {
		e.hub.edit(func() { e.hub.remaining, e.hub.reset = remaining, reset })
	}
	reads := func(at time.Duration) {
		t.Helper()
		e.read(at)
		if q := e.status().Queue; q.PauseReason != "" || q.PausedUntil != nil || q.Failed || !q.ReadAt.Equal(e.now) || e.holds() != "" {
			t.Fatalf("at %s: %+v, stops held: %q", at, q, e.holds())
		}
	}
	e.hub.add("acme/web", 1, e.t0.Add(time.Minute), "queued", selfHosted, "queued")
	allow(1500, reset)
	reads(2 * time.Minute)
	reads(4 * time.Minute) // with the count known from the start
	readAt := e.now

	paused := func(at time.Duration) {
		t.Helper()
		e.read(at)
		if q := e.status().Queue; q.PauseReason != api.GitHubPauseReserve || q.PausedUntil == nil || !q.PausedUntil.Equal(reset) || q.Failed || !q.ReadAt.Equal(readAt) || e.holds() == "" {
			t.Fatalf("at %s: %+v, stops held: %q", at, q, e.holds())
		}
	}
	allow(1000, reset)
	paused(6 * time.Minute) // learns the count from its first answer, and stops
	_, _, before := e.hub.counts()
	paused(8 * time.Minute)
	paused(39 * time.Minute)
	if _, _, after := e.hub.counts(); after != before {
		t.Fatalf("%d requests while paused", after-before)
	}
	allow(5000, reset.Add(time.Hour))
	reads(40 * time.Minute)
}

// A credential with an allowance of its own keeps the higher floor: the fast read
// pauses at 1,600, which leaves the rest to the full sync.
func TestQueueReadWithItsOwnAllowancePausesAt1600(t *testing.T) {
	e := ownQueueTest(t, "acme/web")
	e.hub.edit(func() { e.hub.remaining = 1700 })
	e.read(time.Minute)
	if q := e.status().Queue; q.PauseReason != "" || q.Failed || !q.ReadAt.Equal(e.now) || e.holds() != "" {
		t.Fatalf("at 1,700: %+v, stops held: %q", q, e.holds())
	}
	readAt := e.now
	e.hub.edit(func() { e.hub.remaining = 1600 })
	e.read(2 * time.Minute)
	if q := e.status().Queue; q.PauseReason != api.GitHubPauseReserve || q.PausedUntil == nil || !q.PausedUntil.After(e.now) || q.Failed || !q.ReadAt.Equal(readAt) {
		t.Fatalf("at 1,600: %+v", q)
	}
	for _, tc := range []struct {
		cred pollCredential
		want int
	}{
		{pollCredential{Source: api.SourceAppToken}, 1600},
		{pollCredential{Source: api.SourcePollToken, Token: "ghs_TESTTOKEN"}, 1600},
		{pollCredential{Source: api.SourcePollToken, Token: "asa_TESTTOKEN"}, 1000},
		{pollCredential{Source: api.SourceApp}, 1000},
	} {
		if got := tc.cred.queueFloor(); got != tc.want {
			t.Errorf("%s, login %t: the fast read stops at %d, want %d", tc.cred.Source, tc.cred.userLogin(), got, tc.want)
		}
	}
}

// Case 7: the queue comes with the time of its read, and the scaler decides
// nothing on one older than its limit. A wait counts from the read that first
// saw the job queued.
func TestScalerNeverActsOnAnOldQueueRead(t *testing.T) {
	e := queueTest(t, "acme/web")
	created := e.t0.Add(10 * time.Second)
	e.hub.add("acme/web", 1, created, "queued", selfHosted, "queued")
	e.read(15 * time.Second)
	readAt := e.now
	if q := e.queue(); !q.ReadAt.Equal(readAt) || len(q.Waiting) != 1 {
		t.Fatalf("%+v", q)
	}
	settings, err := e.s.Store.Settings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	settings.Scaler.StartEnabled = true
	input := func(at time.Duration) scaler.Input {
		t.Helper()
		e.now = readAt.Add(at)
		p, err := e.s.waitingPicture(t.Context(), e.now)
		if err != nil {
			t.Fatal(err)
		}
		in, err := e.s.scalerInput(t.Context(), e.now, p, settings, scalerLast{})
		if err != nil || len(in.Demand) != 1 {
			t.Fatalf("scaler input %+v: %v", in, err)
		}
		return in
	}
	in := input(time.Minute)
	if in.Stale || in.Now.Sub(in.Demand[0].Since) != time.Minute {
		t.Fatalf("a minute after the read: stale %v, wait %s", in.Stale, in.Now.Sub(in.Demand[0].Since))
	}
	in = input(store.QueueStaleAfter + time.Second)
	if d := scaler.Decide(in); !in.Stale || !d.Stale || len(d.Actions) != 0 {
		t.Fatalf("on a read older than the limit: stale %v, %d actions", in.Stale, len(d.Actions))
	}
}

// Case 8: "Sync now" is the fast read unless the full sync is asked for, and
// one 30 s limit covers both.
func TestSyncNowIsTheFastRead(t *testing.T) {
	e := queueTest(t, "acme/web")
	post := func(body string) int {
		t.Helper()
		rec := httptest.NewRecorder()
		e.s.handleGitHubRetry(rec, httptest.NewRequest("POST", "/api/ui/github/sync", strings.NewReader(body)))
		return rec.Code
	}
	listings := func() (fast, full int) {
		e.hub.mu.Lock()
		defer e.hub.mu.Unlock()
		for _, p := range e.hub.paths {
			switch {
			case strings.Contains(p, "/actions/runs?") && strings.Contains(p, "status="):
				fast++
			case strings.Contains(p, "/actions/runs?") && strings.Contains(p, "created="):
				full++
			}
		}
		e.hub.paths = nil
		return fast, full
	}
	listings()
	e.now = e.t0.Add(time.Minute)
	if code := post(""); code != http.StatusAccepted || e.s.jobs.retry.pending() == "" || e.s.jobs.retry.wantsFull() {
		t.Fatalf("without a body: %d, pending %q, full %v", code, e.s.jobs.retry.pending(), e.s.jobs.retry.wantsFull())
	}
	e.read(time.Minute)
	if fast, full := listings(); fast != queueListCount || full != 0 || e.s.jobs.retry.pending() != "" {
		t.Fatalf("the read it started: %d status listings, %d full ones", fast, full)
	}
	// Within the 30 s: neither kind starts.
	e.now = e.t0.Add(time.Minute + 29*time.Second)
	for _, body := range []string{"", `{"full": true}`, `{"full": false}`} {
		if code := post(body); code != http.StatusTooManyRequests || e.s.jobs.retry.pending() != "" {
			t.Fatalf("%q within the limit: %d", body, code)
		}
	}
	if code := post(`{"full": "yes"}`); code != http.StatusBadRequest {
		t.Fatalf("a bad body: %d", code)
	}
	e.now = e.t0.Add(time.Minute + 31*time.Second)
	if code := post(`{"full": true}`); code != http.StatusAccepted || !e.s.jobs.retry.wantsFull() {
		t.Fatalf("with full: %d, full %v", code, e.s.jobs.retry.wantsFull())
	}
	e.full()
	if fast, full := listings(); full == 0 || fast != 0 || e.s.jobs.retry.pending() != "" || e.s.jobs.retry.wantsFull() {
		t.Fatalf("the full sync it started: %d status listings, %d full ones", fast, full)
	}
	// A fast read asked for while a full one is pending stays a full one.
	e.now = e.t0.Add(3 * time.Minute)
	if post(`{"full": true}`) != http.StatusAccepted || post("") != http.StatusAccepted || !e.s.jobs.retry.wantsFull() {
		t.Fatal("a pending full sync became a fast read")
	}
}

// The requests of the fast read, counted on a GitHub that answers 304 for
// what has not changed: an hour of 30 runs with 130 jobs and one of 300 runs
// with 1,500 jobs, in two repositories, read every 60 and every 120 seconds
// (queueHub.traffic). No cap applies here: this is what the read asks for.
func TestQueueReadRequestsPerHour(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		runs, jobs, intervalS int
		atMost                int
	}{
		{"quiet hour, 120 s", 30, 130, 120, 320},
		{"quiet hour, 60 s", 30, 130, 60, 420},
		{"busy hour, 120 s", 300, 1500, 120, 1800},
		{"busy hour, 60 s", 300, 1500, 60, 3000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel() // each case has its own server, GitHub and clock
			e := queueTest(t, "acme/web", "acme/api")
			// No cap, and an allowance that never gets low.
			e.s.jobs.requestLimit = 1 << 20
			e.hub.edit(func() { e.hub.remaining = 1 << 20 })
			var key string
			if _, err := e.s.Store.GetState(t.Context(), "github_poll_budget_key", &key); err != nil {
				t.Fatal(err)
			}
			if err := e.s.editGitHubBudget(t.Context(), key, func(b *githubBudget) error { b.Remaining = nil; return nil }); err != nil {
				t.Fatal(err)
			}
			if err := e.s.Store.PutSetting(t.Context(), store.SettingQueueIntervalS, tc.intervalS); err != nil {
				t.Fatal(err)
			}
			events := e.hub.traffic(e.t0, tc.runs, tc.jobs)
			base, _, _ := e.hub.counts()
			hour, lists, most, longest := 0, 0, 0, time.Duration(0)
			// Each request takes 300 ms on the server's clock.
			e.hub.edit(func() { e.hub.tick = func(string) { e.pass(300 * time.Millisecond) } })
			step := time.Duration(tc.intervalS) * time.Second
			for at := step; at <= time.Hour+15*time.Minute; at += step {
				for len(events) > 0 && !events[0].at.After(e.t0.Add(at)) {
					events[0].do()
					events = events[1:]
				}
				_, _, sent := e.hub.counts()
				e.read(at)
				_, _, now := e.hub.counts()
				most, longest = max(most, now-sent), max(longest, e.now.Sub(e.t0.Add(at)))
				if q := e.status().Queue; q.Failed || q.PauseReason != "" || !q.ReadAt.Equal(e.t0.Add(at)) {
					t.Fatalf("read at %s: %+v", at, q)
				}
				if at == time.Hour {
					ok, _, _ := e.hub.counts()
					hour = ok - base
				}
			}
			e.hub.mu.Lock()
			for _, p := range e.hub.paths {
				if strings.Contains(p, "/actions/runs?status=") || strings.Contains(p, "&status=") {
					lists++
				}
			}
			e.hub.mu.Unlock()
			totals, err := e.s.Store.OpenJobTotals(t.Context(), e.t0.Add(-time.Hour), e.now)
			if err != nil || totals.Total != 0 || len(events) != 0 {
				t.Fatalf("jobs still open after the last read: %+v, %d events left: %v", totals, len(events), err)
			}
			t.Logf("%s: %d requests counted in the hour (%d runs, %d jobs; %d list requests sent in 75 minutes, 304s included)", tc.name, hour, tc.runs, tc.jobs, lists)
			t.Logf("%s: the longest read took %.1f s at 0.3 s a request (%d requests, 304s included; a read has %s)", tc.name, longest.Seconds(), most, queueReadTime(step))
			if longest > queueReadTime(step)+time.Second { // the request under way may end
				t.Errorf("a read took %s", longest)
			}
			if hour > tc.atMost {
				t.Errorf("%d requests in the hour, more than %d", hour, tc.atMost)
			}
		})
	}
}
