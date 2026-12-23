package github

import (
	"context"
	"fmt"
	"net/url"
	"strings"
)

type RunnerGroup struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Inherited *bool  `json:"inherited"`
}

func (c *Client) runnerGroupEndpoint(owner, suffix string) *url.URL {
	if !validSegment(owner) {
		return nil
	}
	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + "/orgs/" + owner + "/actions/runner-groups" + suffix
	u.RawPath = ""
	u.RawQuery = "per_page=100"
	return &u
}

// RunnerGroups reads the org's complete list, or GitHub's repository-visible
// subset when repo is the unqualified name of a repository in that org.
func (c *Client) RunnerGroups(ctx context.Context, owner, repo string) ([]RunnerGroup, error) {
	u := c.runnerGroupEndpoint(owner, "")
	if u == nil || (repo != "" && !validSegment(repo)) {
		return nil, ErrDecode
	}
	if repo != "" {
		q := u.Query()
		q.Set("visible_to_repository", repo)
		u.RawQuery = q.Encode()
	}
	return readPages(ctx, c, u, true, func(body struct {
		Items []RunnerGroup `json:"runner_groups"`
		Total *int          `json:"total_count"`
	}) ([]RunnerGroup, *int) {
		return body.Items, body.Total
	}, func(group RunnerGroup) int64 { return group.ID }, true)
}

func (c *Client) RunnerGroupMembers(ctx context.Context, owner string, id int64) ([]Runner, error) {
	u := c.runnerGroupEndpoint(owner, fmt.Sprintf("/%d/runners", id))
	if u == nil || id <= 0 {
		return nil, ErrDecode
	}
	return readPages(ctx, c, u, true, func(body struct {
		Items []Runner `json:"runners"`
		Total *int     `json:"total_count"`
	}) ([]Runner, *int) {
		return body.Items, body.Total
	}, func(runner Runner) int64 { return runner.ID }, true)
}
