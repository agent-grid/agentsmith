package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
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
}

type HTTPError struct {
	Status     int
	RetryAfter string
	Reset      time.Time
	Remaining  *int
}

func (e *HTTPError) Error() string { return fmt.Sprintf("GitHub returned HTTP %d", e.Status) }

func (e *HTTPError) RetryAt(now time.Time) (time.Time, bool) {
	if e.Status != 403 && e.Status != 429 {
		return time.Time{}, false
	}
	exhausted := e.Remaining != nil && *e.Remaining == 0
	if e.RetryAfter == "" && !exhausted {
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
	DefaultBranch string `json:"default_branch"`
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
	_, err = c.request(ctx, "GET", c.endpoint(repo, ""), &out)
	return
}

func (c *Client) Run(ctx context.Context, repo string, id int64) (out Run, err error) {
	_, err = c.request(ctx, "GET", c.endpoint(repo, fmt.Sprintf("/actions/runs/%d", id)), &out)
	return
}

func (c *Client) Registration(ctx context.Context, repo string) (out Registration, err error) {
	_, err = c.request(ctx, "POST", c.endpoint(repo, "/actions/runners/registration-token"), &out)
	if err == nil && (out.Token == "" || out.Expires.IsZero()) {
		err = errors.New("GitHub returned an incomplete registration token")
	}
	return
}

func (c *Client) Runs(ctx context.Context, repo string, from, to time.Time) ([]Run, error) {
	u := c.endpoint(repo, "/actions/runs")
	if u == nil {
		return nil, errors.New("invalid GitHub repository")
	}
	u.RawQuery = url.Values{"per_page": {"100"}, "created": {from.UTC().Format(time.RFC3339) + ".." + to.UTC().Format(time.RFC3339)}}.Encode()
	var runs []Run
	for page := 1; u != nil && page <= 10; page++ {
		var body struct {
			Runs []Run `json:"workflow_runs"`
		}
		next, err := c.request(ctx, "GET", u, &body)
		if err != nil {
			return nil, err
		}
		if page == 10 && (len(body.Runs) >= 100 || next != nil) {
			if to.Sub(from) <= 5*time.Minute {
				return nil, errors.New("GitHub run listing exceeded 1,000 results in a five-minute window")
			}
			middle := from.Add(to.Sub(from) / 2).Truncate(time.Second)
			newer, err := c.Runs(ctx, repo, middle.Add(time.Second), to)
			if err != nil {
				return nil, err
			}
			older, err := c.Runs(ctx, repo, from, middle)
			return append(newer, older...), err
		}
		runs = append(runs, body.Runs...)
		u = next
	}
	return runs, nil
}

func (c *Client) Jobs(ctx context.Context, repo string, id int64) ([]Job, error) {
	u := c.endpoint(repo, fmt.Sprintf("/actions/runs/%d/jobs", id))
	if u == nil {
		return nil, errors.New("invalid GitHub repository")
	}
	u.RawQuery = "filter=all&per_page=100"
	return pages(ctx, c, u, func(body struct {
		Items []Job `json:"jobs"`
	}) []Job { return body.Items })
}

func (c *Client) Runners(ctx context.Context, repo string) ([]Runner, error) {
	u := c.endpoint(repo, "/actions/runners")
	if u == nil {
		return nil, errors.New("invalid GitHub repository")
	}
	u.RawQuery = "per_page=100"
	return pages(ctx, c, u, func(body struct {
		Items []Runner `json:"runners"`
	}) []Runner { return body.Items })
}

func pages[T, B any](ctx context.Context, c *Client, u *url.URL, items func(B) []T) ([]T, error) {
	var out []T
	for seen := map[string]bool{}; u != nil; {
		if seen[u.String()] {
			return nil, errors.New("GitHub pagination loop")
		}
		seen[u.String()] = true
		var body B
		next, err := c.request(ctx, "GET", u, &body)
		if err != nil {
			return nil, err
		}
		out = append(out, items(body)...)
		u = next
	}
	return out, nil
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
	if u == nil {
		return nil, errors.New("invalid GitHub repository")
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return nil, errors.New("could not create GitHub request")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "agentsmith/"+c.version)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, errors.New("GitHub request failed")
	}
	defer resp.Body.Close()
	c.Remaining = nil
	if n, err := strconv.Atoi(resp.Header.Get("X-RateLimit-Remaining")); err == nil && n >= 0 {
		c.Remaining = &n
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		failure := &HTTPError{Status: resp.StatusCode, RetryAfter: resp.Header.Get("Retry-After"), Remaining: c.Remaining}
		if n, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			failure.Reset = time.Unix(n, 0).UTC()
		}
		return nil, failure
	}
	if err := json.NewDecoder(resp.Body).Decode(dst); err != nil {
		return nil, errors.New("could not decode GitHub response")
	}
	for _, header := range resp.Header.Values("Link") {
		for _, link := range strings.Split(header, ",") {
			target, attributes, _ := strings.Cut(strings.TrimSpace(link), ">")
			if !strings.Contains(attributes, `rel="next"`) || !strings.HasPrefix(target, "<") {
				continue
			}
			next, err := u.Parse(target[1:])
			if err != nil || next.User != nil || next.Scheme != c.base.Scheme || next.Host != c.base.Host || next.Path != u.Path {
				return nil, errors.New("invalid GitHub pagination link")
			}
			return next, nil
		}
	}
	return nil, nil
}
