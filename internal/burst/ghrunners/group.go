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

// CheckGroup returns the group's id when only the pool's repositories can use
// it and none of them runs code from outside. It is read live before every
// start, and the runner is registered with this id: a name can move to another
// group in between.
// repos are full names. The burst token can't read repositories, so poll
// does, with the polling credential; nothing else may use poll meanwhile.
// Any other error than ErrGroupOpen is a read that failed: no start either.
// burst.ErrRunnerCredential and ErrRunnerForbidden are about burst's token
// only, never poll's.
func (r *Runners) CheckGroup(ctx context.Context, poll *github.Client, org, name string, repos []string) (int64, error) {
	if len(repos) == 0 {
		return 0, open("the pool has no repositories")
	}
	c := r.client()
	group, err := findGroup(ctx, c, org, name)
	if err != nil {
		return 0, incomplete(credential(err))
	}
	isFalse := func(b *bool) bool { return b != nil && !*b }
	switch {
	case group == nil:
		return 0, open("no single group of that name")
	case group.Visibility != "selected":
		return 0, open("it is not limited to selected repositories")
	case !isFalse(group.AllowsPublic):
		return 0, open("it allows public repositories")
	case !isFalse(group.Inherited):
		return 0, open("it belongs to the enterprise")
	case !isFalse(group.RestrictedToWorkflows):
		return 0, open("it is limited to some workflows")
	}
	admitted, err := c.RunnerGroupRepos(ctx, org, group.ID)
	if err != nil {
		return 0, incomplete(credential(err))
	}
	if !sameRepos(admitted, repos) {
		return 0, open("its repositories are not the pool's")
	}
	for _, repo := range repos {
		if err := checkRepo(ctx, poll, repo); err != nil {
			return 0, err
		}
	}
	return group.ID, nil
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
