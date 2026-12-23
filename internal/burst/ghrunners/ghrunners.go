// Package ghrunners is burst's GitHub side (SPEC.md §3.8 "Runner
// registration"): single-use organization runners, and the check of their
// group. It holds no policy; internal/burst decides.
package ghrunners

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/agent-grid/agentsmith/internal/burst"
	"github.com/agent-grid/agentsmith/internal/github"
)

const (
	// reserve is how many requests are kept for cleaning up (SPEC.md §3.1).
	reserve = 1000
	// rereads is how often a list that changed while it was read is read again.
	rereads = 3
)

// Runners is burst.Runners on GitHub, with burst's own token.
type Runners struct {
	// client makes a client for one call. A github.Client notes the last
	// answer's count in itself, so calls at the same time can't share one.
	// A function, because fmt would print the token inside a client.
	client func() *github.Client
}

var _ burst.Runners = (*Runners)(nil)

// New makes the client; it sends nothing. base is "" for github.com. The
// client has no budget hooks: clean-up never waits for the reserve.
func New(base, token, version string) (*Runners, error) {
	if token == "" {
		return nil, errors.New("no burst token")
	}
	c, err := github.New(base, token, version)
	if err != nil {
		return nil, err
	}
	return &Runners{func() *github.Client {
		own := *c
		return &own
	}}, nil
}

// MayStart implements burst.Runners.
func (r *Runners) MayStart(ctx context.Context, org string) error {
	left, err := r.client().OrgRemaining(ctx, org)
	if err != nil {
		return credential(err)
	}
	if left <= reserve {
		return burst.ErrGitHubReserve
	}
	return nil
}

// Register implements burst.Runners. It never looks the group up: the id is
// the one CheckGroup returned.
func (r *Runners) Register(ctx context.Context, spec burst.RunnerSpec) (int64, string, error) {
	if spec.GroupID <= 0 {
		return 0, "", fmt.Errorf("%w: no runner group was checked", burst.ErrRunnerRefused)
	}
	id, config, err := r.client().OrgJITConfig(ctx, spec.Org, spec.Name, spec.GroupID, spec.Labels)
	if err != nil {
		return 0, "", refusal(credential(err))
	}
	return id, config, nil
}

// credential marks an answer that refuses the token itself (401: it is wrong
// or has expired) or its access to this organization (403). A rate limit is
// neither, and nor is a 404, which can be about the thing that was asked for.
func credential(err error) error {
	var failure *github.HTTPError
	if !errors.As(err, &failure) {
		return err
	}
	_, limited := failure.RetryAt(time.Time{})
	switch {
	case failure.Status == http.StatusUnauthorized:
		return fmt.Errorf("%w: %w", burst.ErrRunnerCredential, err)
	case failure.Status == http.StatusForbidden && !limited:
		return fmt.Errorf("%w: %w", burst.ErrRunnerForbidden, err)
	}
	return err
}

// refusal marks an answer that says no for good. A rate limit is not one.
func refusal(err error) error {
	var failure *github.HTTPError
	if !errors.As(err, &failure) {
		return err
	}
	switch failure.Status {
	case http.StatusForbidden:
		if _, limited := failure.RetryAt(time.Time{}); limited {
			return err
		}
	case http.StatusUnauthorized, http.StatusNotFound, http.StatusConflict, http.StatusUnprocessableEntity:
	default:
		return err
	}
	return fmt.Errorf("%w: %w", burst.ErrRunnerRefused, err)
}

// findGroup is the one group of this name, or nil: an enterprise's group can
// have the name of one of the organization's own.
func findGroup(ctx context.Context, c *github.Client, org, name string) (*github.OrgRunnerGroup, error) {
	groups, err := c.OrgRunnerGroups(ctx, org)
	if err != nil {
		return nil, err
	}
	var found *github.OrgRunnerGroup
	for i := range groups {
		if groups[i].Name != name {
			continue
		}
		if found != nil {
			return nil, nil
		}
		found = &groups[i]
	}
	return found, nil
}

// List implements burst.Runners.
func (r *Runners) List(ctx context.Context, org string) ([]burst.Runner, error) {
	c := r.client()
	listed, err := c.OrgRunners(ctx, org)
	for i := 0; i < rereads && errors.Is(err, github.ErrPagination); i++ {
		listed, err = c.OrgRunners(ctx, org)
	}
	if err != nil {
		return nil, credential(err)
	}
	out := make([]burst.Runner, len(listed))
	for i, x := range listed {
		if out[i], err = convert(x); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Get implements burst.Runners.
func (r *Runners) Get(ctx context.Context, org string, id int64) (burst.Runner, error) {
	x, err := r.client().OrgRunner(ctx, org, id)
	if status(err) == http.StatusNotFound {
		return burst.Runner{}, burst.ErrRunnerNotFound
	}
	if err != nil {
		return burst.Runner{}, credential(err)
	}
	if x.ID != id {
		return burst.Runner{}, github.ErrDecode
	}
	return convert(x)
}

// convert refuses a runner that GitHub did not describe in full, or whose
// status is not one we know: one taken for free by mistake would lose its VM
// in the middle of a job. An error is a failed read, which moves nothing.
func convert(x github.OrgRunner) (burst.Runner, error) {
	if x.Status == nil || x.Busy == nil {
		return burst.Runner{}, github.ErrDecode
	}
	if *x.Status != "online" && *x.Status != "offline" {
		return burst.Runner{}, fmt.Errorf("%w: a runner's status is neither online nor offline", github.ErrDecode)
	}
	return burst.Runner{ID: x.ID, Name: x.Name, Online: *x.Status == "online", Busy: *x.Busy}, nil
}

// Delete implements burst.Runners.
func (r *Runners) Delete(ctx context.Context, org string, id int64) error {
	err := r.client().DeleteOrgRunner(ctx, org, id)
	switch status(err) {
	case http.StatusNotFound:
		return burst.ErrRunnerNotFound
	case http.StatusUnprocessableEntity:
		return burst.ErrRunnerBusy
	}
	return credential(err)
}

// status is the HTTP status GitHub refused with, or 0.
func status(err error) int {
	var failure *github.HTTPError
	if errors.As(err, &failure) {
		return failure.Status
	}
	return 0
}
