package github

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
)

// ListsBeforeStop are the lists of one RunsBeforeStop, in this order. Queued
// first: a run that starts in between is then in one of them. Queued again
// last, for a run in progress that is queued again because its next job waits.
// A run that GitHub shows as held is in none, also while others of its jobs wait
// for a runner: the last look of the hold, right before this read, asks for those,
// and no stop goes without it. ListsForHold says which run that can miss.
var ListsBeforeStop = []string{"queued", "in_progress", "queued"}

// RunsBeforeStop reads active runs without the polling cache.
func (c *Client) RunsBeforeStop(ctx context.Context, repo string) ([]Run, error) {
	return c.runLists(ctx, repo, ListsBeforeStop, "", false)
}

// ListsForHold are the lists by status of one RunsForHold: every state in which
// a run can still give a job to a runner, and the queue first and last as in
// ListsBeforeStop. A run that moves backwards meanwhile, as to its next
// approval, can be in none of them.
var ListsForHold = append([]string{"waiting", "pending", "requested"}, ListsBeforeStop...)

// RunsForHold reads the runs that are open, and those created between from and
// to whatever became of them. What did not change since the last read costs
// nothing (Client.ETags).
func (c *Client) RunsForHold(ctx context.Context, repo string, from, to time.Time) ([]Run, error) {
	return c.runLists(ctx, repo, ListsForHold, from.UTC().Format(time.RFC3339)+".."+to.UTC().Format(time.RFC3339), true)
}

// runLists reads repo's runs by status, and then by when they were created. Of a
// run in more than one list the newest state counts (Run.Replaces). A partial
// listing is never evidence that the runner can be switched off.
func (c *Client) runLists(ctx context.Context, repo string, status []string, created string, cached bool) ([]Run, error) {
	var lists []string
	for _, s := range status {
		lists = append(lists, "per_page=100&status="+s)
	}
	if created != "" {
		lists = append(lists, "per_page=100&created="+url.QueryEscape(created))
	}
	var runs []Run
	at := map[int64]int{}
	for _, list := range lists {
		u := c.endpoint(repo, "/actions/runs")
		if u == nil {
			return nil, ErrPagination
		}
		u.RawQuery = list
		rs, err := readPages(ctx, c, u, cached, func(b struct {
			Runs  []Run `json:"workflow_runs"`
			Total *int  `json:"total_count"`
		}) ([]Run, *int) {
			return b.Runs, b.Total
		}, func(r Run) int64 { return r.ID }, true)
		if err != nil {
			return nil, err
		}
		for _, r := range rs {
			if i, listed := at[r.ID]; listed {
				if r.Replaces(runs[i]) {
					runs[i] = r
				}
				continue
			}
			at[r.ID] = len(runs)
			runs = append(runs, r)
		}
	}
	return runs, nil
}

// JobsBeforeStop accepts an empty listing only with an explicit zero
// count and an empty array. A missing field fails the whole read.
func (c *Client) JobsBeforeStop(ctx context.Context, repo string, id int64) ([]Job, error) {
	return c.runJobs(ctx, repo, id, "latest", false)
}

// EveryJob is JobsBeforeStop with the jobs of the run's attempts before.
func (c *Client) EveryJob(ctx context.Context, repo string, id int64) ([]Job, error) {
	return c.runJobs(ctx, repo, id, "all", true)
}

func (c *Client) runJobs(ctx context.Context, repo string, id int64, filter string, cached bool) ([]Job, error) {
	u := c.endpoint(repo, fmt.Sprintf("/actions/runs/%d/jobs", id))
	if u == nil || id <= 0 {
		return nil, ErrPagination
	}
	u.RawQuery = "filter=" + filter + "&per_page=100"
	return readPages(ctx, c, u, cached, func(b struct {
		Jobs  []Job `json:"jobs"`
		Total *int  `json:"total_count"`
	}) ([]Job, *int) {
		return b.Jobs, b.Total
	}, func(j Job) int64 { return j.ID }, true)
}

// RunListing can be persisted after each stored page, including a split.
type RunListing struct {
	Slices    []RunSlice
	Truncated bool
}

type RunSlice struct {
	From, To time.Time
	Next     string
	Seen     []string
	Count    int
}

// RunsWithStatus lists repo's runs GitHub shows with status (queued,
// in_progress, waiting, ...), newest first, with conditional requests: an unchanged page
// answers 304. complete is false when there are more than maxPages pages.
func (c *Client) RunsWithStatus(ctx context.Context, repo, status string, maxPages int) (runs []Run, complete bool, err error) {
	u := c.endpoint(repo, "/actions/runs")
	if u == nil {
		return nil, false, ErrPagination
	}
	u.RawQuery = url.Values{"per_page": {"100"}, "status": {status}}.Encode()
	seen := map[string]bool{}
	for page := 0; u != nil; page++ {
		if page == maxPages {
			return runs, false, nil
		}
		if seen[u.String()] {
			return nil, false, ErrPagination
		}
		seen[u.String()] = true
		var body struct {
			Runs []Run `json:"workflow_runs"`
		}
		next, err := c.conditional(ctx, u, &body)
		if err != nil {
			return nil, false, err
		}
		runs = append(runs, body.Runs...)
		u = next
	}
	return runs, true, nil
}

func NewRunListing(from, to time.Time) RunListing {
	if from.After(to) {
		return RunListing{}
	}
	return RunListing{Slices: []RunSlice{{From: from, To: to}}}
}

func (c *Client) RunPage(ctx context.Context, repo string, listing *RunListing) ([]Run, error) {
	if len(listing.Slices) == 0 {
		return nil, nil
	}
	window := listing.Slices[0]
	u := c.endpoint(repo, "/actions/runs")
	if u == nil {
		return nil, ErrPagination
	}
	u.RawQuery = url.Values{"per_page": {"100"}, "created": {window.From.UTC().Format(time.RFC3339) + ".." + window.To.UTC().Format(time.RFC3339)}}.Encode()
	if window.Next != "" {
		var err error
		u, err = url.Parse(window.Next)
		if err != nil {
			return nil, ErrPagination
		}
	}
	if slices.Contains(window.Seen, u.String()) {
		return nil, ErrPagination
	}
	var body struct {
		Runs  []Run `json:"workflow_runs"`
		Total *int  `json:"total_count"`
	}
	next, err := c.conditional(ctx, u, &body)
	if err != nil {
		return nil, err
	}
	window.Seen = append(window.Seen, u.String())
	if next != nil && slices.Contains(window.Seen, next.String()) {
		return body.Runs, ErrPagination
	}
	window.Count += len(body.Runs)
	needsSplit := len(window.Seen) == 10 && (len(body.Runs) >= 100 || next != nil)
	if body.Total != nil && (*body.Total > 1000 || (*body.Total == 1000 && next == nil && window.Count < 1000)) {
		needsSplit = true
	}
	switch {
	case needsSplit && window.To.Sub(window.From) > 5*time.Minute:
		mid := window.From.Add(window.To.Sub(window.From) / 2).Truncate(time.Second)
		children := []RunSlice{{From: mid.Add(time.Second), To: window.To}, {From: window.From, To: mid}}
		listing.Slices = append(children, listing.Slices[1:]...)
	case needsSplit && (len(window.Seen) == 10 || next == nil):
		listing.Truncated = true
		listing.Slices = listing.Slices[1:]
	case next != nil:
		window.Next = next.String()
		listing.Slices[0] = window
	case body.Total != nil && window.Count != *body.Total:
		// Keep the current cursor for retry, but allow the caller to store the page.
		return body.Runs, ErrPagination
	default:
		listing.Slices = listing.Slices[1:]
	}
	return body.Runs, nil
}

// notAcquired is what GitHub writes on a job that it offered to self-hosted
// runners several times and then cancelled, because none took it. GitHub doesn't
// document it. Other cancelled jobs carry other messages.
const notAcquired = "The job was not acquired by Runner of type self-hosted even after multiple attempts"

// NotAcquired reports whether GitHub gave up on a job because no runner took
// it, by GitHub's own message on the job. It is never read from the cache. A
// GitHub App needs Checks: read for it.
// https://docs.github.com/en/rest/checks/runs#list-check-run-annotations
func (c *Client) NotAcquired(ctx context.Context, repo string, job int64) (bool, error) {
	u := c.endpoint(repo, fmt.Sprintf("/check-runs/%d/annotations", job)) // a job's id is that of its check run
	if u == nil {
		return false, ErrPagination
	}
	u.RawQuery = "per_page=100"
	var notes []struct {
		Message string `json:"message"`
	}
	if _, err := c.request(ctx, "GET", u, &notes); err != nil {
		return false, err
	}
	if notes == nil {
		return false, ErrDecode // null is no list
	}
	for _, n := range notes {
		if strings.Contains(n.Message, notAcquired) {
			return true, nil
		}
	}
	return false, nil
}
