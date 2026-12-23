package ghrunners

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/agent-grid/agentsmith/internal/github"
)

// ErrGroupOpen: the runner group admits more than the pool's repositories, or
// one of those could run a stranger's code, or GitHub did not say.
var ErrGroupOpen = errors.New("the runner group is open")

func open(why string) error { return fmt.Errorf("%w: %s", ErrGroupOpen, why) }

// incomplete turns a list that GitHub did not give whole into ErrGroupOpen.
// It may count a repository that it does not show.
func incomplete(err error) error {
	if errors.Is(err, github.ErrPagination) {
		return open("GitHub's list is incomplete")
	}
	return err
}

// CheckGroup is nil when only the pool's repositories can use the group and
// none of them runs code from outside. It is read live before every start.
// repos are full names. The burst token can't read repositories, so poll
// does, with the polling credential; nothing else may use poll meanwhile.
// Any other error than ErrGroupOpen is a read that failed: no start either.
func (r *Runners) CheckGroup(ctx context.Context, poll *github.Client, org, name string, repos []string) error {
	if len(repos) == 0 {
		return open("the pool has no repositories")
	}
	c := r.client()
	group, err := findGroup(ctx, c, org, name)
	if err != nil {
		return incomplete(err)
	}
	isFalse := func(b *bool) bool { return b != nil && !*b }
	switch {
	case group == nil:
		return open("no single group of that name")
	case group.Visibility != "selected":
		return open("it is not limited to selected repositories")
	case !isFalse(group.AllowsPublic):
		return open("it allows public repositories")
	case !isFalse(group.Inherited):
		return open("it belongs to the enterprise")
	case !isFalse(group.RestrictedToWorkflows):
		return open("it is limited to some workflows")
	}
	admitted, err := c.RunnerGroupRepos(ctx, org, group.ID)
	if err != nil {
		return incomplete(err)
	}
	if !sameRepos(admitted, repos) {
		return open("its repositories are not the pool's")
	}
	for _, repo := range repos {
		if err := checkRepo(ctx, poll, repo); err != nil {
			return err
		}
	}
	return nil
}

// sameRepos compares two sets of names. GitHub ignores their case.
func sameRepos(a, b []string) bool {
	set := func(names []string) map[string]bool {
		m := map[string]bool{}
		for _, n := range names {
			m[strings.ToLower(n)] = true
		}
		return m
	}
	x, y := set(a), set(b)
	for n := range x {
		if !y[n] {
			return false
		}
	}
	return len(x) == len(y)
}

func checkRepo(ctx context.Context, poll *github.Client, repo string) error {
	info, err := poll.Repo(ctx, repo)
	if err != nil {
		return err
	}
	if !strings.EqualFold(info.FullName, repo) || !info.Private || (info.Visibility != "private" && info.Visibility != "internal") {
		return open("a repository is not private or internal")
	}
	runs, err := poll.RunsForkPRs(ctx, repo)
	if err != nil {
		return err
	}
	if runs == nil || *runs {
		return open("a repository runs workflows from fork pull requests")
	}
	return nil
}
