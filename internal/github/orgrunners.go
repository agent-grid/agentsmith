package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

// The organization calls of on-demand runners (SPEC.md §3.8 "Runner
// registration"). A field whose absence must not read as a safe value is a
// pointer: nil is "GitHub did not say". None of these reads uses the ETag
// cache.

// OrgRunner is a runner as the organization's endpoints report it.
type OrgRunner struct {
	ID     int64   `json:"id"`
	Name   string  `json:"name"`
	Status *string `json:"status"`
	Busy   *bool   `json:"busy"`
}

// OrgRunnerGroup is a runner group with the fields that say who can use it.
type OrgRunnerGroup struct {
	ID                    int64  `json:"id"`
	Name                  string `json:"name"`
	Visibility            string `json:"visibility"` // all | private | selected
	AllowsPublic          *bool  `json:"allows_public_repositories"`
	Inherited             *bool  `json:"inherited"`
	RestrictedToWorkflows *bool  `json:"restricted_to_workflows"`
}

func (c *Client) orgEndpoint(org, suffix string) *url.URL {
	if !validSegment(org) {
		return nil
	}
	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + "/orgs/" + org + suffix
	u.RawPath = ""
	return &u
}

func (c *Client) orgRunnerEndpoint(org string, id int64) *url.URL {
	if id <= 0 {
		return nil
	}
	return c.orgEndpoint(org, fmt.Sprintf("/actions/runners/%d", id))
}

// OrgRunners is every runner of the organization. ErrPagination: the list
// changed while it was read.
// https://docs.github.com/en/rest/actions/self-hosted-runners#list-self-hosted-runners-for-an-organization
func (c *Client) OrgRunners(ctx context.Context, org string) ([]OrgRunner, error) {
	u := c.orgEndpoint(org, "/actions/runners")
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

func (c *Client) OrgRunner(ctx context.Context, org string, id int64) (out OrgRunner, err error) {
	_, err = c.request(ctx, "GET", c.orgRunnerEndpoint(org, id), &out)
	return
}

// DeleteOrgRunner is nil only for GitHub's 204.
func (c *Client) DeleteOrgRunner(ctx context.Context, org string, id int64) error {
	_, err := c.request(ctx, "DELETE", c.orgRunnerEndpoint(org, id), nil)
	return err
}

// OrgJITConfig registers a runner for one job and returns its id and its
// config, a secret. Unless GitHub refused (a 4xx), it may exist after an error.
// https://docs.github.com/en/rest/actions/self-hosted-runners#create-configuration-for-a-just-in-time-runner-for-an-organization
func (c *Client) OrgJITConfig(ctx context.Context, org, name string, group int64, labels []string) (int64, string, error) {
	body, err := json.Marshal(struct {
		Name   string   `json:"name"`
		Group  int64    `json:"runner_group_id"`
		Labels []string `json:"labels"`
	}{name, group, labels})
	if err != nil {
		return 0, "", ErrDecode
	}
	var out struct {
		Runner struct {
			ID int64 `json:"id"`
		} `json:"runner"`
		Config string `json:"encoded_jit_config"`
	}
	if _, err := c.send(ctx, "POST", c.orgEndpoint(org, "/actions/runners/generate-jitconfig"), body, &out, false); err != nil {
		return 0, "", err
	}
	if out.Runner.ID <= 0 || out.Config == "" {
		return 0, "", ErrDecode
	}
	return out.Runner.ID, out.Config, nil
}

// OrgRunnerGroups is every runner group of the organization.
// https://docs.github.com/en/rest/actions/self-hosted-runner-groups#list-self-hosted-runner-groups-for-an-organization
func (c *Client) OrgRunnerGroups(ctx context.Context, org string) ([]OrgRunnerGroup, error) {
	u := c.runnerGroupEndpoint(org, "")
	if u == nil {
		return nil, ErrDecode
	}
	return readPages(ctx, c, u, false, func(body struct {
		Items []OrgRunnerGroup `json:"runner_groups"`
		Total *int             `json:"total_count"`
	}) ([]OrgRunnerGroup, *int) {
		return body.Items, body.Total
	}, func(g OrgRunnerGroup) int64 { return g.ID }, true)
}

// RunnerGroupRepos is the full name of every repository a group admits.
// ErrPagination: GitHub counts more than it shows, or gave no count.
func (c *Client) RunnerGroupRepos(ctx context.Context, org string, id int64) ([]string, error) {
	u := c.runnerGroupEndpoint(org, fmt.Sprintf("/%d/repositories", id))
	if u == nil || id <= 0 {
		return nil, ErrDecode
	}
	repos, err := readPages(ctx, c, u, false, func(body struct {
		Items []Repo `json:"repositories"`
		Total *int   `json:"total_count"`
	}) ([]Repo, *int) {
		return body.Items, body.Total
	}, func(r Repo) int64 { return r.ID }, true)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(repos))
	for i, r := range repos {
		names[i] = r.FullName
	}
	return names, nil
}

// RunsForkPRs is ForkPRPolicy for a check that must not take silence for no:
// nil when GitHub's answer does not say.
func (c *Client) RunsForkPRs(ctx context.Context, repo string) (*bool, error) {
	var out struct {
		Run *bool `json:"run_workflows_from_fork_pull_requests"`
	}
	_, err := c.request(ctx, "GET", c.endpoint(repo, "/actions/permissions/fork-pr-workflows-private-repos"), &out)
	return out.Run, err
}

// CoreRemaining is how many requests are left for the token's user. Unlike
// RateLimit, an answer without the count is an error, not 0.
func (c *Client) CoreRemaining(ctx context.Context) (int, error) {
	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + "/rate_limit"
	u.RawPath, u.RawQuery = "", ""
	var out struct {
		Resources struct {
			Core struct {
				Remaining *int `json:"remaining"`
			} `json:"core"`
		} `json:"resources"`
	}
	if _, err := c.request(context.WithValue(ctx, freeRequest{}, true), "GET", &u, &out); err != nil {
		return 0, err
	}
	n := out.Resources.Core.Remaining
	if n == nil || *n < 0 {
		return 0, ErrDecode
	}
	return *n, nil
}
