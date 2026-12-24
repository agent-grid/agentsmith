package ghrunners

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/agent-grid/agentsmith/internal/burst"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// Every value here is made up.
const (
	burstToken  = "asa_FAKE_BURST_TOKEN"
	pollToken   = "asa_FAKE_POLL_TOKEN"
	testJIT     = "FAKE-JIT-CONFIG"
	runnersPath = "/orgs/acme/actions/runners"
	jitPath     = runnersPath + "/generate-jitconfig"
	groupsPath  = "/orgs/acme/actions/runner-groups"
	reposPath   = groupsPath + "/7/repositories"
	goodGroup   = `{"id":7,"name":"burst","visibility":"selected","allows_public_repositories":false,"inherited":false,"restricted_to_workflows":false}`
	goodRepo    = `{"id":1,"full_name":"acme/web","private":true,"visibility":"private"}`
	forkPath    = "/repos/acme/web/actions/permissions/fork-pr-workflows-private-repos"
)

var ErrGroupOpen = burst.ErrGroupOpen

var spec = burst.RunnerSpec{Org: "acme", Name: "asb-1", GroupID: 7, Labels: []string{"linux"}}

// errOther is an answer that is an error and none of the known ones.
var errOther = errors.New("another error")

type fake struct {
	t        *testing.T
	url      string
	mu       sync.Mutex
	handlers map[string]http.HandlerFunc // "METHOD path"
	calls    map[string]int
}

func newFake(t *testing.T) (*fake, *Runners) {
	t.Helper()
	f := &fake{t: t, handlers: map[string]http.HandlerFunc{}, calls: map[string]int{}}
	srv := testutil.NewServer(t, f)
	t.Cleanup(srv.Close)
	f.url = srv.URL
	r, err := New(srv.URL, burstToken, "test")
	if err != nil {
		t.Fatal(err)
	}
	return f, r
}

func (f *fake) on(call string, h http.HandlerFunc) { f.handlers[call] = h }

func (f *fake) sent(call string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[call]
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body) // so that a lost connection comes after the request
	r.Body = io.NopCloser(bytes.NewReader(body))
	call := r.Method + " " + r.URL.Path
	f.mu.Lock()
	f.calls[call]++
	f.mu.Unlock()
	token := burstToken
	if strings.HasPrefix(r.URL.Path, "/repos/") {
		token = pollToken
	}
	if r.Header.Get("Authorization") != "Bearer "+token {
		f.t.Errorf("%s used the wrong token", call)
	}
	h := f.handlers[call]
	if h == nil {
		f.t.Errorf("unexpected request %s", call)
		w.WriteHeader(http.StatusTeapot)
		return
	}
	h(w, r)
}

func reply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// refuse is a GitHub error that repeats what was sent.
func refuse(status int) http.HandlerFunc {
	return reply(status, `{"message":"no `+burstToken+` `+testJIT+`"}`)
}

func primaryLimit(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("X-RateLimit-Remaining", "0")
	w.WriteHeader(http.StatusForbidden)
}

func secondaryLimit(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusForbidden)
	_, _ = io.WriteString(w, `{"message":"You have exceeded a secondary rate limit"}`)
}

func redirect(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, testutil.FakeURL(r)+"/elsewhere", http.StatusTemporaryRedirect)
}

func hangUp(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }

func cutOff(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Length", "1000")
	_, _ = io.WriteString(w, `{"runner":{"id":42},`)
}

type answer struct {
	name string
	h    http.HandlerFunc
	want error
}

// failures have no meaning of their own for any call.
var failures = []answer{
	{"primary rate limit", primaryLimit, errOther},
	{"secondary rate limit", secondaryLimit, errOther},
	{"429", refuse(429), errOther},
	{"500", refuse(500), errOther},
	{"503", refuse(503), errOther},
	{"redirect", redirect, errOther},
	{"connection lost", hangUp, errOther},
	{"cut off", cutOff, errOther},
	{"timeout", nil, errOther},
}

func wantErr(t *testing.T, err, want error) {
	t.Helper()
	noSecret(t, err)
	if want != errOther {
		if !errors.Is(err, want) {
			t.Fatalf("got %v, want %v", err, want)
		}
		return
	}
	if err == nil {
		t.Fatal("got no error")
	}
	for _, known := range []error{burst.ErrRunnerNotFound, burst.ErrRunnerBusy, burst.ErrRunnerRefused, burst.ErrGitHubReserve, burst.ErrRunnerCredential, burst.ErrRunnerForbidden, ErrGroupOpen} {
		if errors.Is(err, known) {
			t.Fatalf("got %v, want an error that is none of the known ones", err)
		}
	}
}

func noSecret(t *testing.T, v any) {
	t.Helper()
	for _, format := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
		text := fmt.Sprintf(format, v)
		for _, secret := range []string{burstToken, pollToken, testJIT} {
			if strings.Contains(text, secret) {
				t.Errorf("%s of %T shows %s", format, v, secret)
			}
		}
	}
}

// run tries each answer to one call; the rest of setup answers well.
func run(t *testing.T, call string, rows []answer, setup func(*fake), do func(context.Context, *fake, *Runners) error) {
	t.Helper()
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			f, r := newFake(t)
			if setup != nil {
				setup(f)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			h := row.h
			if h == nil { // the caller's time runs out once GitHub has the request
				h = func(_ http.ResponseWriter, r *http.Request) {
					cancel()
					<-r.Context().Done()
				}
			}
			f.on(call, h)
			wantErr(t, do(ctx, f, r), row.want)
			if n := f.sent(call); n != 1 && !strings.HasPrefix(call, "GET ") {
				t.Errorf("sent %d times, want once", n)
			}
			if n := f.sent("POST /elsewhere") + f.sent("GET /elsewhere"); n != 0 {
				t.Error("followed a redirect")
			}
		})
	}
}

// The count is that of a real answer under /orgs. The fake fails the test on a
// GET /rate_limit.
func TestMayStart(t *testing.T) {
	left := func(n string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-RateLimit-Remaining", n)
			reply(200, `{"total_count":0,"runners":[]}`)(w, r)
		}
	}
	run(t, "GET "+runnersPath, append([]answer{
		{"above the reserve", left("1001"), nil},
		{"at the reserve", left("1000"), burst.ErrGitHubReserve},
		{"nothing left", left("0"), burst.ErrGitHubReserve},
		{"no count", reply(200, `{"total_count":0,"runners":[]}`), errOther},
		{"not a count", left("many"), errOther},
		{"negative", left("-1"), errOther},
		{"401", refuse(401), burst.ErrRunnerCredential},
		{"403", refuse(403), burst.ErrRunnerForbidden},
		{"404", refuse(404), errOther},
	}, failures...), nil, func(ctx context.Context, _ *fake, r *Runners) error { return r.MayStart(ctx, "acme") })
}

func groups(items ...string) http.HandlerFunc {
	return reply(200, fmt.Sprintf(`{"total_count":%d,"runner_groups":[%s]}`, len(items), strings.Join(items, ",")))
}

func register(ctx context.Context, f *fake, r *Runners) error {
	id, config, err := r.Register(ctx, spec)
	if err == nil && (id != 42 || config != testJIT) {
		f.t.Errorf("got runner %d", id)
	}
	if err != nil && (id != 0 || config != "") {
		f.t.Error("an error came with a runner")
	}
	return err
}

func TestRegisterAnswers(t *testing.T) {
	run(t, "POST "+jitPath, append([]answer{
		{"201", reply(201, `{"runner":{"id":42},"encoded_jit_config":"`+testJIT+`"}`), nil},
		{"201 without an id", reply(201, `{"runner":{},"encoded_jit_config":"`+testJIT+`"}`), errOther},
		{"201 without a config", reply(201, `{"runner":{"id":42}}`), errOther},
		{"201 with a broken body", reply(201, `{"runner":`), errOther},
		{"401", refuse(401), burst.ErrRunnerRefused},
		{"403", refuse(403), burst.ErrRunnerRefused},
		{"404", refuse(404), burst.ErrRunnerRefused},
		{"409", refuse(409), burst.ErrRunnerRefused},
		{"422", refuse(422), burst.ErrRunnerRefused},
	}, failures...), nil, register)
}

// A refused token is told apart from any other refusal of a runner.
func TestRegisterTellsARefusedToken(t *testing.T) {
	for status, want := range map[int]error{401: burst.ErrRunnerCredential, 403: burst.ErrRunnerForbidden, 404: nil, 409: nil, 422: nil} {
		f, r := newFake(t)
		f.on("POST "+jitPath, refuse(status))
		err := register(t.Context(), f, r)
		if !errors.Is(err, burst.ErrRunnerRefused) ||
			errors.Is(err, burst.ErrRunnerCredential) != (want == burst.ErrRunnerCredential) ||
			errors.Is(err, burst.ErrRunnerForbidden) != (want == burst.ErrRunnerForbidden) {
			t.Errorf("%d: %v", status, err)
		}
	}
}

func TestRegisterNeedsACheckedGroup(t *testing.T) {
	_, r := newFake(t) // which fails the test on any request
	for _, id := range []int64{0, -1} {
		unchecked := spec
		unchecked.GroupID = id
		_, _, err := r.Register(t.Context(), unchecked)
		wantErr(t, err, burst.ErrRunnerRefused)
	}
}

// The name moves to an open group between the check and the registration. The
// runner goes to the group that was checked, and no name is looked up again.
func TestRegisterUsesTheCheckedGroup(t *testing.T) {
	f, r := newFake(t)
	goodPool(f)
	id, err := check(t.Context(), f, r, "acme/web")
	if err != nil || id != 7 {
		t.Fatalf("checked group %d, %v", id, err)
	}
	f.on("GET "+groupsPath, groups(strings.Replace(goodGroup, "burst", "old", 1),
		`{"id":8,"name":"burst","visibility":"all","allows_public_repositories":true,"inherited":false,"restricted_to_workflows":false}`))
	var sent struct {
		Name   string   `json:"name"`
		Group  int64    `json:"runner_group_id"`
		Labels []string `json:"labels"`
	}
	f.on("POST "+jitPath, func(w http.ResponseWriter, req *http.Request) {
		if err := json.NewDecoder(req.Body).Decode(&sent); err != nil {
			t.Error(err)
		}
		reply(201, `{"runner":{"id":42},"encoded_jit_config":"`+testJIT+`"}`)(w, req)
	})
	checked := spec
	checked.GroupID = id
	if _, _, err := r.Register(t.Context(), checked); err != nil {
		t.Fatal(err)
	}
	if sent.Group != 7 || sent.Name != spec.Name || !slices.Equal(sent.Labels, spec.Labels) {
		t.Errorf("registered %+v", sent)
	}
	if n := f.sent("GET " + groupsPath); n != 1 {
		t.Errorf("read the groups %d times, want once", n)
	}
}

func runner(id int, status string, busy bool) string {
	return fmt.Sprintf(`{"id":%d,"name":"asb-%d","status":%q,"busy":%v}`, id, id, status, busy)
}

func runnerPage(total int, items ...string) string {
	return fmt.Sprintf(`{"total_count":%d,"runners":[%s]}`, total, strings.Join(items, ","))
}

// pages answers page 1 with a link to page 2; total2 is page 2's count at
// each reading of the whole list.
func pages(f *fake, total2 ...int) http.HandlerFunc {
	reading := 0
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "" {
			w.Header().Set("Link", `<`+f.url+runnersPath+`?per_page=100&page=2>; rel="next"`)
			_, _ = io.WriteString(w, runnerPage(2, runner(1, "online", true)))
			return
		}
		total := total2[min(reading, len(total2)-1)]
		reading++
		_, _ = io.WriteString(w, runnerPage(total, runner(2, "offline", false)))
	}
}

func TestList(t *testing.T) {
	both := []burst.Runner{{ID: 1, Name: "asb-1", Online: true, Busy: true}, {ID: 2, Name: "asb-2"}}
	for _, row := range []struct {
		name     string
		totals   []int
		requests int
		want     error
	}{
		{"complete", []int{2}, 2, nil},
		{"the count changes once", []int{3, 2}, 4, nil},
		{"the count changes three times", []int{3, 3, 3, 2}, 8, nil},
		{"the count never settles", []int{3}, 8, errOther},
	} {
		t.Run(row.name, func(t *testing.T) {
			f, r := newFake(t)
			f.on("GET "+runnersPath, pages(f, row.totals...))
			got, err := r.List(t.Context(), "acme")
			wantErr(t, err, row.want)
			if row.want == nil && !slices.Equal(got, both) || row.want != nil && got != nil {
				t.Errorf("got %+v", got)
			}
			if n := f.sent("GET " + runnersPath); n != row.requests {
				t.Errorf("%d requests, want %d", n, row.requests)
			}
		})
	}
}

func list(ctx context.Context, f *fake, r *Runners) error {
	got, err := r.List(ctx, "acme")
	if err != nil && got != nil {
		f.t.Error("a failed list came with runners")
	}
	return err
}

func TestListAnswers(t *testing.T) {
	run(t, "GET "+runnersPath, append([]answer{
		{"none", reply(200, runnerPage(0)), nil},
		{"no count", reply(200, `{"runners":[]}`), errOther},
		{"no list", reply(200, `{"total_count":0}`), errOther},
		{"a runner without busy", reply(200, runnerPage(1, `{"id":1,"name":"asb-1","status":"online"}`)), errOther},
		{"a runner with an unknown status", reply(200, runnerPage(2, runner(1, "online", false), runner(2, "paused", false))), errOther},
		{"a busy runner with an unknown status", reply(200, runnerPage(1, runner(1, "paused", true))), errOther},
		{"a runner with an empty status", reply(200, runnerPage(1, runner(1, "", false))), errOther},
		{"a runner without status", reply(200, runnerPage(1, `{"id":1,"name":"asb-1","busy":false}`)), errOther},
		{"401", refuse(401), burst.ErrRunnerCredential},
		{"403", refuse(403), burst.ErrRunnerForbidden},
		{"404", refuse(404), errOther},
	}, failures...), nil, list)
}

func TestListFailsWhenALaterPageDoes(t *testing.T) {
	f, r := newFake(t)
	first := pages(f, 2)
	f.on("GET "+runnersPath, func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Query().Get("page") != "" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		first(w, req)
	})
	wantErr(t, list(t.Context(), f, r), errOther)
	if n := f.sent("GET " + runnersPath); n != 2 {
		t.Errorf("%d requests: a failure is not a changed count", n)
	}
}

func TestGetAnswers(t *testing.T) {
	var got burst.Runner
	get := func(ctx context.Context, _ *fake, r *Runners) (err error) {
		got, err = r.Get(ctx, "acme", 42)
		return err
	}
	for body, want := range map[string]burst.Runner{
		runner(42, "online", true):   {ID: 42, Name: "asb-42", Online: true, Busy: true},
		runner(42, "online", false):  {ID: 42, Name: "asb-42", Online: true},
		runner(42, "offline", true):  {ID: 42, Name: "asb-42", Busy: true},
		runner(42, "offline", false): {ID: 42, Name: "asb-42"},
	} {
		run(t, "GET "+runnersPath+"/42", []answer{{"200", reply(200, body), nil}}, nil, get)
		if got != want {
			t.Errorf("got %+v, want %+v", got, want)
		}
	}
	run(t, "GET "+runnersPath+"/42", append([]answer{
		{"404", refuse(404), burst.ErrRunnerNotFound},
		{"another id", reply(200, runner(43, "online", false)), errOther},
		{"no busy", reply(200, `{"id":42,"name":"asb-42","status":"online"}`), errOther},
		{"no status", reply(200, `{"id":42,"name":"asb-42","busy":false}`), errOther},
		{"unknown status", reply(200, runner(42, "paused", false)), errOther},
		{"unknown status, busy", reply(200, runner(42, "paused", true)), errOther},
		{"status in capitals", reply(200, runner(42, "Online", false)), errOther},
		{"empty", reply(200, `{}`), errOther},
		{"401", refuse(401), burst.ErrRunnerCredential},
		{"403", refuse(403), burst.ErrRunnerForbidden},
	}, failures...), nil, get)
}

func TestDeleteAnswers(t *testing.T) {
	rows := []answer{
		{"204", reply(204, ""), nil},
		{"404", refuse(404), burst.ErrRunnerNotFound},
		{"422", refuse(422), burst.ErrRunnerBusy},
		{"200", reply(200, "{}"), errOther},
		{"202", reply(202, ""), errOther},
		{"401", refuse(401), burst.ErrRunnerCredential},
		{"403", refuse(403), burst.ErrRunnerForbidden},
		{"409", refuse(409), errOther},
	}
	run(t, "DELETE "+runnersPath+"/42", append(rows, failures...), nil, func(ctx context.Context, _ *fake, r *Runners) error {
		return r.Delete(ctx, "acme", 42)
	})
}

// List, Get and Delete work with nothing left of the reserve, and never ask.
// The fake fails the test on a GET /rate_limit.
func TestCleanUpIgnoresTheReserve(t *testing.T) {
	f, r := newFake(t)
	low := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("X-RateLimit-Remaining", "1")
			h(w, req)
		}
	}
	f.on("GET "+runnersPath, low(reply(200, runnerPage(0))))
	f.on("GET "+runnersPath+"/42", low(reply(200, runner(42, "online", false))))
	f.on("DELETE "+runnersPath+"/42", low(reply(204, "")))
	for range 2 {
		wantErr(t, list(t.Context(), f, r), nil)
		_, err := r.Get(t.Context(), "acme", 42)
		wantErr(t, err, nil)
		wantErr(t, r.Delete(t.Context(), "acme", 42), nil)
	}
}

func goodPool(f *fake) {
	f.on("GET "+groupsPath, groups(goodGroup))
	f.on("GET "+reposPath, reply(200, `{"total_count":1,"repositories":[{"id":1,"full_name":"Acme/Web"}]}`))
	f.on("GET /repos/acme/web", reply(200, goodRepo))
	f.on("GET "+forkPath, reply(200, `{"run_workflows_from_fork_pull_requests":false}`))
}

func checkGroup(ctx context.Context, f *fake, r *Runners) error {
	_, err := check(ctx, f, r, "acme/web")
	return err
}

// check is CheckGroup for a pool of these repositories.
func check(ctx context.Context, f *fake, r *Runners, repos ...string) (int64, error) {
	poll, err := github.New(f.url, pollToken, "test")
	if err != nil {
		f.t.Fatal(err)
	}
	id, err := r.CheckGroup(ctx, poll, "acme", "burst", repos)
	if err != nil && id != 0 {
		f.t.Error("a refused group came with an id")
	}
	return id, err
}

// without is s with one field left out.
func without(s, field string) string {
	i := strings.Index(s, `,"`+field+`":`)
	if i < 0 {
		panic("no field " + field)
	}
	end := strings.IndexAny(s[i+1:], ",}")
	return s[:i] + s[i+1+end:]
}

func TestCheckGroupReadsTheGroup(t *testing.T) {
	changed := func(old, new string) http.HandlerFunc { return groups(strings.Replace(goodGroup, old, new, 1)) }
	rows := []answer{
		{"good", groups(goodGroup), nil},
		{"visible to all", changed("selected", "all"), ErrGroupOpen},
		{"visible to private", changed("selected", "private"), ErrGroupOpen},
		{"allows public", changed(`"allows_public_repositories":false`, `"allows_public_repositories":true`), ErrGroupOpen},
		{"inherited", changed(`"inherited":false`, `"inherited":true`), ErrGroupOpen},
		{"restricted to workflows", changed(`"restricted_to_workflows":false`, `"restricted_to_workflows":true`), ErrGroupOpen},
		{"null field", changed(`"inherited":false`, `"inherited":null`), ErrGroupOpen},
		{"no such group", groups(), ErrGroupOpen},
		{"two of that name", groups(goodGroup, strings.Replace(goodGroup, "7", "8", 1)), ErrGroupOpen},
		{"no count", reply(200, `{"runner_groups":[`+goodGroup+`]}`), ErrGroupOpen},
		{"401", refuse(401), burst.ErrRunnerCredential},
		{"403", refuse(403), burst.ErrRunnerForbidden},
		{"404", refuse(404), errOther},
	}
	for _, field := range []string{"visibility", "allows_public_repositories", "inherited", "restricted_to_workflows"} {
		rows = append(rows, answer{"no " + field, groups(without(goodGroup, field)), ErrGroupOpen})
	}
	run(t, "GET "+groupsPath, append(rows, failures...), goodPool, checkGroup)
}

func TestCheckGroupReadsItsRepositories(t *testing.T) {
	const web, api = `{"id":1,"full_name":"acme/web"}`, `{"id":2,"full_name":"acme/api"}`
	run(t, "GET "+reposPath, append([]answer{
		{"one more", reply(200, `{"total_count":2,"repositories":[`+web+`,`+api+`]}`), ErrGroupOpen},
		{"one more that the token can't see", reply(200, `{"total_count":2,"repositories":[`+web+`]}`), ErrGroupOpen},
		{"another", reply(200, `{"total_count":1,"repositories":[`+api+`]}`), ErrGroupOpen},
		{"none", reply(200, `{"total_count":0,"repositories":[]}`), ErrGroupOpen},
		{"no name", reply(200, `{"total_count":1,"repositories":[{"id":1}]}`), ErrGroupOpen},
		{"no count", reply(200, `{"repositories":[`+web+`]}`), ErrGroupOpen},
		{"no list", reply(200, `{"total_count":1}`), ErrGroupOpen},
		{"403", refuse(403), burst.ErrRunnerForbidden},
		{"404", refuse(404), errOther},
	}, failures...), goodPool, checkGroup)
}

func TestCheckGroupReadsEachRepository(t *testing.T) {
	run(t, "GET /repos/acme/web", append([]answer{
		{"internal", reply(200, strings.Replace(goodRepo, `"visibility":"private"`, `"visibility":"internal"`, 1)), nil},
		{"public", reply(200, `{"id":1,"full_name":"acme/web","private":false,"visibility":"public"}`), ErrGroupOpen},
		{"no private", reply(200, without(goodRepo, "private")), ErrGroupOpen},
		{"no visibility", reply(200, without(goodRepo, "visibility")), ErrGroupOpen},
		{"another repository", reply(200, strings.Replace(goodRepo, "acme/web", "acme/api", 1)), ErrGroupOpen},
		{"404", refuse(404), errOther},
	}, failures...), goodPool, checkGroup)
	run(t, "GET "+forkPath, append([]answer{
		{"runs fork pull requests", reply(200, `{"run_workflows_from_fork_pull_requests":true}`), ErrGroupOpen},
		{"no answer to that", reply(200, `{}`), ErrGroupOpen},
		{"404", refuse(404), errOther},
	}, failures...), goodPool, checkGroup)
}

func TestCheckGroupRefusesAnEmptyPool(t *testing.T) {
	_, r := newFake(t)
	_, err := r.CheckGroup(t.Context(), nil, "acme", "burst", nil)
	wantErr(t, err, ErrGroupOpen)
}

// Each repository of the pool is checked, not only the first ones. Every one
// takes its turn at being the bad one, the last included.
func TestCheckGroupChecksEveryRepository(t *testing.T) {
	pool := []string{"acme/web", "acme/api", "acme/docs"}
	const fork = "/actions/permissions/fork-pr-workflows-private-repos"
	setup := func(f *fake) {
		goodPool(f)
		var items []string
		for i, repo := range pool {
			items = append(items, fmt.Sprintf(`{"id":%d,"full_name":%q}`, i+1, repo))
			f.on("GET /repos/"+repo, reply(200, strings.Replace(goodRepo, "acme/web", repo, 1)))
			f.on("GET /repos/"+repo+fork, reply(200, `{"run_workflows_from_fork_pull_requests":false}`))
		}
		f.on("GET "+reposPath, reply(200, fmt.Sprintf(`{"total_count":%d,"repositories":[%s]}`, len(items), strings.Join(items, ","))))
	}
	f, r := newFake(t)
	setup(f)
	if id, err := check(t.Context(), f, r, pool...); err != nil || id != 7 {
		t.Fatalf("group %d, %v", id, err)
	}
	for _, repo := range pool {
		if f.sent("GET /repos/"+repo) != 1 || f.sent("GET /repos/"+repo+fork) != 1 {
			t.Errorf("%s was not checked in full", repo)
		}
	}
	for _, bad := range pool {
		for _, row := range []struct {
			name, path string
			h          http.HandlerFunc
			want       error
		}{
			{"public", "", reply(200, fmt.Sprintf(`{"id":1,"full_name":%q,"private":false,"visibility":"public"}`, bad)), ErrGroupOpen},
			{"unreadable", "", refuse(404), errOther},
			{"runs fork pull requests", fork, reply(200, `{"run_workflows_from_fork_pull_requests":true}`), ErrGroupOpen},
			{"does not say", fork, reply(200, `{}`), ErrGroupOpen},
			{"policy unreadable", fork, refuse(403), errOther},
		} {
			t.Run(bad+" "+row.name, func(t *testing.T) {
				f, r := newFake(t)
				setup(f)
				f.on("GET /repos/"+bad+row.path, row.h)
				_, err := check(t.Context(), f, r, pool...)
				wantErr(t, err, row.want)
			})
		}
	}
}

func TestNew(t *testing.T) {
	if _, err := New("", "", "test"); err == nil {
		t.Error("accepted an empty token")
	}
	_, r := newFake(t)
	noSecret(t, r)
	noSecret(t, *r)
}

// The engine registers one runner while its pass reads others.
func TestCallsAtTheSameTime(t *testing.T) {
	f, r := newFake(t)
	f.on("GET "+runnersPath, reply(200, runnerPage(0)))
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := r.List(t.Context(), "acme"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
}
