package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

type Client struct {
	base           *url.URL
	token, version string
	http           *http.Client
	// Polling calls are sequential. Remaining reflects the latest response.
	Remaining *int
	// BeforeRequest gets the request's path below the API base ("/repos/…"):
	// GitHub counts endpoint families apart.
	BeforeRequest func(ctx context.Context, path string) error
	AfterResponse func(context.Context, Rate, *HTTPError) error
	// Auth, when set, supplies the bearer token per request instead of the
	// fixed token, and gets one chance to refresh it after a 401 (the request
	// is then retried exactly once).
	Auth Auth
	// ETags, with a non-empty ETagKey (the credential's budget key), makes
	// the conditional reads (every GET the poller repeats: Run, the run
	// listing, an open run's jobs, runners, runner groups, Repo) send
	// If-None-Match and reuse the cached body on 304.
	ETags   *ETagCache
	ETagKey string
}

// Auth is a versioned credential source (SPEC.md §4.1 step 6).
type Auth interface {
	// Token returns the token to send and an opaque reference to the
	// credential version it came from.
	Token(ctx context.Context) (token string, version any, err error)
	// Unauthorized is called once after a 401 for a request sent with
	// version. It returns nil when a retry may proceed with a newer token.
	Unauthorized(ctx context.Context, version any) error
}

// maxResponseBody bounds every decoded GitHub response.
const maxResponseBody = 8 << 20

type Rate struct {
	Remaining *int
	Reset     time.Time
	// Path is the request's, as BeforeRequest got it. Resource is what GitHub
	// calls the counter (x-ratelimit-resource); "core" can be several.
	Path, Resource string
	// NotModified: GitHub answered a conditional request with 304, which
	// does not count against its primary rate limit.
	NotModified bool
}

var (
	ErrTransport  = errors.New("GitHub transport error")
	ErrDecode     = errors.New("invalid GitHub response")
	ErrPagination = errors.New("incomplete GitHub pagination")
)

type HTTPError struct {
	Status          int
	RateLimitedBody bool
	RetryAfter      string
	Reset           time.Time
	Remaining       *int
	version         any  // the credential version the request used (Auth)
	SSO             bool // 403 carrying X-GitHub-SSO: the org requires SAML SSO authorization
}

func (e *HTTPError) Error() string { return fmt.Sprintf("GitHub returned HTTP %d", e.Status) }

func (e *HTTPError) RetryAt(now time.Time) (time.Time, bool) {
	if e.Status != 403 && e.Status != 429 {
		return time.Time{}, false
	}
	exhausted := e.Remaining != nil && *e.Remaining == 0
	if e.Status != 429 && e.RetryAfter == "" && !exhausted && !e.RateLimitedBody {
		return time.Time{}, false
	}
	var retry time.Time
	if seconds, err := strconv.ParseInt(e.RetryAfter, 10, 32); err == nil && seconds >= 0 {
		retry = now.Add(time.Duration(seconds) * time.Second)
	} else if date, err := http.ParseTime(e.RetryAfter); err == nil {
		retry = date.UTC()
	}
	if exhausted && e.Reset.After(retry) {
		retry = e.Reset
	}
	if !retry.After(now) {
		retry = now.Add(time.Minute)
	}
	return retry, true
}

// NewWithAuth is New with a versioned credential source instead of a fixed
// token.
func NewWithAuth(base string, auth Auth, version string) (*Client, error) {
	c, err := New(base, "", version)
	if err != nil {
		return nil, err
	}
	c.Auth = auth
	return c, nil
}

func New(base, token, version string) (*Client, error) {
	if base == "" {
		base = "https://api.github.com"
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("invalid GitHub API base URL")
	}
	return &Client{base: u, token: token, version: version, http: &http.Client{
		Timeout:       15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

type Repo struct {
	ID       int64  `json:"id"`
	FullName string `json:"full_name"`
	Owner    struct {
		Type string `json:"type"`
	} `json:"owner"`
	DefaultBranch string `json:"default_branch"`
	Private       bool   `json:"private"`
	Visibility    string `json:"visibility"` // public | private | internal
}

type Run struct {
	ID         int64  `json:"id"`
	WorkflowID *int64 `json:"workflow_id"`
	Name       string `json:"name"`
	Event      string `json:"event"`
	Branch     string `json:"head_branch"`
	SHA        string `json:"head_sha"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	Attempt    int    `json:"run_attempt"`
	Actor      struct {
		Login string `json:"login"`
	} `json:"actor"`
	URL     string     `json:"html_url"`
	Created time.Time  `json:"created_at"`
	Started *time.Time `json:"run_started_at"`
	Updated time.Time  `json:"updated_at"`
	// The repository the run's commit came from, and the repository it ran
	// in: different for a pull request from a fork.
	HeadRepository *struct {
		FullName string `json:"full_name"`
	} `json:"head_repository"`
}

// Older: r shows an earlier state of the same run than o. GitHub can answer a
// list from before the answer to another one.
func (r Run) Older(o Run) bool {
	if a, b := max(r.Attempt, 1), max(o.Attempt, 1); a != b {
		return a < b
	}
	return r.Updated.Before(o.Updated)
}

// Replaces reports whether r, from a list read after the one with o, is what
// counts of their run: the newer state. When neither is newer it is the one in
// progress, or the one that GitHub no longer holds back: it can let a run go
// without moving updated_at. GitHub can answer a list from before another.
func (r Run) Replaces(o Run) bool {
	return o.Older(r) || !r.Older(o) && (r.Status == "in_progress" || o.Held() && !r.Held())
}

// Held: GitHub holds the run back, for an approval or its concurrency group, or
// has not taken it up yet. Other jobs of the run can still run or be queued.
func (r Run) Held() bool {
	return r.Status == "waiting" || r.Status == "pending" || r.Status == "requested"
}

// ForkPR reports whether the run is a pull request from a fork of repo:
// its head repository is known and is another repository.
func (r Run) ForkPR(repo string) bool {
	switch r.Event {
	case "pull_request", "pull_request_target", "pull_request_review", "pull_request_review_comment":
	default:
		return false
	}
	return r.HeadRepository != nil && r.HeadRepository.FullName != "" && !strings.EqualFold(r.HeadRepository.FullName, repo)
}

type Job struct {
	ID          int64      `json:"id"`
	Attempt     int        `json:"run_attempt"`
	Workflow    string     `json:"workflow_name"`
	Name        string     `json:"name"`
	Event       string     `json:"event"`
	Branch      string     `json:"head_branch"`
	SHA         string     `json:"head_sha"`
	Status      string     `json:"status"`
	Conclusion  string     `json:"conclusion"`
	URL         string     `json:"html_url"`
	Created     time.Time  `json:"created_at"`
	Started     *time.Time `json:"started_at"`
	Completed   *time.Time `json:"completed_at"`
	RunnerID    *int64     `json:"runner_id"`
	RunnerName  string     `json:"runner_name"`
	RunnerGroup string     `json:"runner_group_name"`
	Labels      []string   `json:"labels"`
	Steps       []Step     `json:"steps"`
}

// Step is one step of a job, in the same answer as the job.
type Step struct {
	Name       string `json:"name"`
	Conclusion string `json:"conclusion"`
}
type Runner struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	OS     string `json:"os"`
	Status string `json:"status"`
	Busy   bool   `json:"busy"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
}
type Registration struct {
	Token   string    `json:"token"`
	Expires time.Time `json:"expires_at"`
}

func (c *Client) Repo(ctx context.Context, repo string) (out Repo, err error) {
	_, err = c.conditional(ctx, c.endpoint(repo, ""), &out)
	return
}

// RunsForkPRs is whether fork pull requests run workflows in a private or
// internal repo. It is nil when GitHub's answer does not say, which is not a
// no: callers must not take such a repo for safe.
func (c *Client) RunsForkPRs(ctx context.Context, repo string) (*bool, error) {
	var out struct {
		Run *bool `json:"run_workflows_from_fork_pull_requests"`
	}
	if _, err := c.conditional(ctx, c.endpoint(repo, "/actions/permissions/fork-pr-workflows-private-repos"), &out); err != nil {
		return nil, err
	}
	return out.Run, nil
}

func (c *Client) Run(ctx context.Context, repo string, id int64) (out Run, err error) {
	_, err = c.conditional(ctx, c.endpoint(repo, fmt.Sprintf("/actions/runs/%d", id)), &out)
	return
}

// WaitingJob is what decides whether a job still waits for a runner.
type WaitingJob struct {
	ID         int64     `json:"id"`
	RunID      int64     `json:"run_id"`
	Status     string    `json:"status"`
	RunnerID   *int64    `json:"runner_id"`
	RunnerName string    `json:"runner_name"`
	Labels     []string  `json:"labels"`
	Created    time.Time `json:"created_at"`
}

// WaitingJob reads one job now, never from the cache.
// https://docs.github.com/en/rest/actions/workflow-jobs#get-a-job-for-a-workflow-run
func (c *Client) WaitingJob(ctx context.Context, repo string, id int64) (out WaitingJob, err error) {
	_, err = c.request(ctx, "GET", c.endpoint(repo, fmt.Sprintf("/actions/jobs/%d", id)), &out)
	return
}

func (c *Client) Registration(ctx context.Context, repo string) (out Registration, err error) {
	_, err = c.request(ctx, "POST", c.endpoint(repo, "/actions/runners/registration-token"), &out)
	if err == nil && (out.Token == "" || out.Expires.IsZero()) {
		err = errors.New("GitHub returned an incomplete registration token")
	}
	return
}

// Jobs lists a run's jobs. open: the run is not completed, so the same list
// is read again soon and goes through the ETag cache; a completed run's list
// is read once and would only push others out.
func (c *Client) Jobs(ctx context.Context, repo string, id int64, open bool) ([]Job, error) {
	u := c.endpoint(repo, fmt.Sprintf("/actions/runs/%d/jobs", id))
	if u == nil {
		return nil, errors.New("invalid GitHub repository")
	}
	u.RawQuery = "filter=all&per_page=100"
	return pages(ctx, c, u, open, func(body struct {
		Items []Job `json:"jobs"`
		Total *int  `json:"total_count"`
	}) ([]Job, *int) {
		return body.Items, body.Total
	}, func(job Job) int64 { return job.ID })
}

func (c *Client) Runners(ctx context.Context, repo string) ([]Runner, error) {
	u := c.endpoint(repo, "/actions/runners")
	if u == nil {
		return nil, errors.New("invalid GitHub repository")
	}
	u.RawQuery = "per_page=100"
	return pages(ctx, c, u, true, func(body struct {
		Items []Runner `json:"runners"`
		Total *int     `json:"total_count"`
	}) ([]Runner, *int) {
		return body.Items, body.Total
	}, func(runner Runner) int64 { return runner.ID })
}

// CheckedRepoRunners keeps the presence of each status field for the
// shared send gate, with the same pagination checks as an organization.
func (c *Client) CheckedRepoRunners(ctx context.Context, repo string) ([]OrgRunner, error) {
	return c.checkedRunners(ctx, c.endpoint(repo, "/actions/runners"))
}

func (c *Client) checkedRunners(ctx context.Context, u *url.URL) ([]OrgRunner, error) {
	if u == nil {
		return nil, ErrDecode
	}
	u.RawQuery = "per_page=100"
	return readPages(ctx, c, u, false, func(body struct {
		Items []OrgRunner `json:"runners"`
		Total *int        `json:"total_count"`
	}) ([]OrgRunner, *int) {
		return body.Items, body.Total
	}, func(r OrgRunner) int64 { return r.ID }, true)
}

func pages[T, B any](ctx context.Context, c *Client, u *url.URL, cached bool, items func(B) ([]T, *int), id func(T) int64) ([]T, error) {
	return readPages(ctx, c, u, cached, items, id, false)
}

func readPages[T, B any](ctx context.Context, c *Client, u *url.URL, cached bool, items func(B) ([]T, *int), id func(T) int64, strict bool) ([]T, error) {
	first := u
	var out []T
	var expected *int
	ids := make(map[int64]bool)
	for seen := map[string]bool{}; u != nil; {
		if seen[u.String()] || (strict && (len(seen) == 100 || !c.sameList(first.Path, u.Path) ||
			u.Query().Get("status") != first.Query().Get("status") || u.Query().Get("filter") != first.Query().Get("filter") || u.Query().Get("created") != first.Query().Get("created") ||
			u.Query().Get("visible_to_repository") != first.Query().Get("visible_to_repository"))) {
			return nil, ErrPagination
		}
		seen[u.String()] = true
		var body B
		next, err := c.send(ctx, "GET", u, nil, &body, cached && c.cacheable())
		if err != nil {
			return nil, err
		}
		page, total := items(body)
		if strict && (page == nil || len(page) > 100 || total == nil || *total < 0 || *total > 10000 || len(out)+len(page) > *total) {
			return nil, ErrPagination
		}
		if total != nil {
			if expected != nil && *expected != *total {
				return nil, ErrPagination
			}
			expected = total
		}
		for _, item := range page {
			if key := id(item); key <= 0 || ids[key] {
				return nil, ErrPagination
			} else {
				ids[key] = true
			}
		}
		out = append(out, page...)
		u = next
	}
	if expected != nil && len(out) != *expected {
		return nil, ErrPagination
	}
	return out, nil
}

// sameList: next is a page of the list at first. GitHub's links to the next page
// name the repository or the organization by its number.
func (c *Client) sameList(first, next string) bool {
	if first == next {
		return true
	}
	parts := func(p string) []string {
		return strings.Split(strings.TrimPrefix(p, strings.TrimRight(c.base.Path, "/")+"/"), "/")
	}
	a, b, by, name := parts(first), parts(next), "organizations", 2 // orgs/acme
	if a[0] == "repos" {
		by, name = "repositories", 3 // repos/acme/web
	}
	if len(a) <= name || len(b) < 3 || b[0] != by {
		return false
	}
	_, err := strconv.ParseUint(b[1], 10, 64)
	return err == nil && slices.Equal(a[name:], b[2:])
}

func (c *Client) endpoint(repo, suffix string) *url.URL {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || !validSegment(owner) || !validSegment(name) {
		return nil
	}
	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + "/repos/" + owner + "/" + name + suffix
	u.RawPath = ""
	return &u
}

func validSegment(s string) bool {
	return s != "" && s != "." && s != ".." && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_.") == ""
}

func (c *Client) request(ctx context.Context, method string, u *url.URL, dst any) (*url.URL, error) {
	return c.send(ctx, method, u, nil, dst, false)
}

// conditional is a GET that uses the ETag cache when the client has one.
func (c *Client) conditional(ctx context.Context, u *url.URL, dst any) (*url.URL, error) {
	return c.send(ctx, "GET", u, nil, dst, c.cacheable())
}

func (c *Client) cacheable() bool { return c.ETags != nil && c.ETagKey != "" }

// send makes one request. body, when not nil, is JSON; a nil dst wants the
// answer that has no body, a 204.
func (c *Client) send(ctx context.Context, method string, u *url.URL, body []byte, dst any, cached bool) (*url.URL, error) {
	if u == nil || u.User != nil || u.Scheme != c.base.Scheme || u.Host != c.base.Host {
		return nil, ErrPagination
	}
	next, err := c.attempt(ctx, method, u, body, dst, cached)
	var failure *HTTPError
	if c.Auth != nil && errors.As(err, &failure) && failure.Status == http.StatusUnauthorized {
		if rerr := c.Auth.Unauthorized(ctx, failure.version); rerr != nil {
			return nil, rerr
		}
		next, err = c.attempt(ctx, method, u, body, dst, cached)
	}
	return next, err
}

func (c *Client) attempt(ctx context.Context, method string, u *url.URL, payload []byte, dst any, cached bool) (*url.URL, error) {
	token, version := c.token, any(nil)
	if c.Auth != nil {
		var err error
		if token, version, err = c.Auth.Token(ctx); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(payload))
	if err != nil {
		return nil, errors.New("could not create GitHub request")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "agentsmith/"+c.version)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	var entry etagEntry
	if cached {
		var hit bool
		if entry, hit = c.ETags.get(c.ETagKey + "\x00" + u.String()); hit {
			req.Header.Set("If-None-Match", entry.etag)
		}
		entry.key = c.ETagKey + "\x00" + u.String()
	}
	path := strings.TrimPrefix(u.Path, strings.TrimRight(c.base.Path, "/"))
	if c.BeforeRequest != nil {
		if err := c.BeforeRequest(ctx, path); err != nil {
			return nil, err
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, ErrTransport
	}
	defer resp.Body.Close()
	rate := Rate{Path: path, Resource: resp.Header.Get("X-RateLimit-Resource")}
	if n, err := strconv.Atoi(resp.Header.Get("X-RateLimit-Remaining")); err == nil && n >= 0 {
		rate.Remaining = &n
	}
	if n, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
		rate.Reset = time.Unix(n, 0).UTC()
	}
	c.Remaining = rate.Remaining
	rate.NotModified = resp.StatusCode == http.StatusNotModified && entry.etag != ""
	var failure *HTTPError
	if (resp.StatusCode < 200 || resp.StatusCode >= 300) && !rate.NotModified {
		failure = &HTTPError{Status: resp.StatusCode, RetryAfter: resp.Header.Get("Retry-After"), Remaining: rate.Remaining, Reset: rate.Reset,
			SSO: resp.StatusCode == http.StatusForbidden && resp.Header.Get("X-GitHub-SSO") != "", version: version}
		if failure.Status == 403 && failure.RetryAfter == "" && (rate.Remaining == nil || *rate.Remaining != 0) {
			prefix, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			failure.RateLimitedBody = strings.Contains(strings.ToLower(string(prefix)), "rate limit")
		}
	}
	if c.AfterResponse != nil {
		if err := c.AfterResponse(ctx, rate, failure); err != nil {
			return nil, err
		}
	}
	if failure != nil {
		if cached && (failure.Status == http.StatusNotFound || failure.Status == http.StatusGone) {
			c.ETags.drop(entry.key)
		}
		return nil, failure
	}
	if rate.NotModified {
		// The page did not change: its body and next link are the cached ones.
		if err := json.Unmarshal(entry.body, dst); err != nil {
			return nil, ErrDecode
		}
		if entry.next == "" {
			return nil, nil
		}
		return c.nextLink(u, "<"+entry.next+`>; rel="next"`)
	}
	if dst == nil {
		if resp.StatusCode != http.StatusNoContent {
			return nil, ErrDecode
		}
		return nil, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
	if err != nil {
		return nil, ErrTransport
	}
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(dst); err != nil {
		return nil, ErrDecode
	}
	next, err := c.nextLink(u, resp.Header.Values("Link")...)
	if cached {
		// Keep only an answer that has an ETag; drop an older one otherwise.
		if entry.etag = resp.Header.Get("ETag"); entry.etag != "" && err == nil {
			entry.body, entry.next = body, ""
			if next != nil {
				entry.next = next.String()
			}
			c.ETags.put(entry)
		} else {
			c.ETags.drop(entry.key)
		}
	}
	return next, err
}

// nextLink returns the rel="next" target of the Link headers, if any.
func (c *Client) nextLink(u *url.URL, headers ...string) (*url.URL, error) {
	for _, header := range headers {
		for _, link := range strings.Split(header, ",") {
			target, attributes, _ := strings.Cut(strings.TrimSpace(link), ">")
			if !strings.Contains(attributes, `rel="next"`) || !strings.HasPrefix(target, "<") {
				continue
			}
			next, err := u.Parse(target[1:])
			if err != nil || next.User != nil || next.Scheme != c.base.Scheme || next.Host != c.base.Host {
				return nil, ErrPagination
			}
			return next, nil
		}
	}
	return nil, nil
}
