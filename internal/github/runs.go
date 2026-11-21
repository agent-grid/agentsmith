package github

import (
	"context"
	"net/url"
	"slices"
	"time"
)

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
	next, err := c.request(ctx, "GET", u, &body)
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
