package routing

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestCapabilities(t *testing.T) {
	now := time.Date(2026, 1, 2, 15, 0, 0, 0, time.UTC)
	set := func(s string) []string {
		if s == "" {
			return nil
		}
		return strings.Split(s, ",")
	}
	run := func(scope, labels string, busy bool) Runner {
		return Runner{Scope: scope, Labels: set(labels), Busy: busy}
	}
	wait := func(repo, labels string, min int) Job {
		return Job{Repo: repo, Labels: set(labels), CreatedAt: now.Add(-time.Duration(min) * time.Minute)}
	}
	past := func(repo, labels string) Job { return wait(repo, labels, 300) }
	for name, tc := range map[string]struct {
		runners         []Runner
		waiting, window []Job
		// "labels runners/busy/possible w<waiting>@<oldest min>[<runners>/<possible>/<unmatched> for them] idle<can take>@<min> j<jobs>"
		want       []string
		unlabelled int
	}{
		"nothing asked": {runners: []Runner{run("acme/web", "self-hosted,Linux", false)}},
		"idle runner can take a waiting job": {
			runners: []Runner{run("acme/web", "self-hosted,Linux,big", false), run("acme/web", "self-hosted,Linux,big", true), run("acme/web", "self-hosted,Linux", false)},
			waiting: []Job{wait("acme/web", "self-hosted,linux,big", 4), wait("acme/web", "big,self-hosted,LINUX,big", 12)},
			window:  []Job{past("ACME/web", "Self-Hosted,linux,big")},
			want:    []string{"self-hosted,linux,big 2/1/0 w2@12[2/0/0] idle1@12 j1"},
		},
		"all busy, none online, waiting oldest first, then by jobs": {
			runners: []Runner{run("acme/web", "self-hosted,Linux", true)},
			waiting: []Job{wait("acme/web", "self-hosted,linux", 3), wait("acme/web", "self-hosted,gpu", 9)},
			window: []Job{past("acme/web", "self-hosted,rare"), past("acme/web", "self-hosted,common"), past("acme/web", "self-hosted,common"),
				past("acme/web", "self-hosted,linux")},
			want: []string{"self-hosted,gpu 0/0/0 w1@9[0/0/1] idle0 j0", "self-hosted,linux 1/1/0 w1@3[1/0/0] idle0 j1",
				"self-hosted,common 0/0/0 w0[0/0/0] idle0 j2", "self-hosted,rare 0/0/0 w0[0/0/0] idle0 j1"},
		},
		"a runner of a repo that never asked is not counted": {
			runners: []Runner{run("acme/docs", "self-hosted,Linux", false), run("", "self-hosted,Linux", false)},
			waiting: []Job{wait("acme/web", "self-hosted,linux", 1)},
			want:    []string{"self-hosted,linux 0/0/0 w1@1[0/0/1] idle0 j0"},
		},
		"idle for another repo that asked is able, but can't take the waiting job": {
			runners: []Runner{run("acme/api", "self-hosted,Linux", false), run("acme/web", "self-hosted,Linux", true)},
			waiting: []Job{wait("acme/web", "self-hosted,linux", 20)},
			window:  []Job{past("acme/api", "self-hosted,linux")},
			want:    []string{"self-hosted,linux 2/1/0 w1@20[1/0/0] idle0 j1"},
		},
		"runners of another repo that asked, busy, can't take the waiting job": {
			runners: []Runner{run("acme/api", "self-hosted,Linux", true), run("acme/api", "self-hosted,Linux", true)},
			waiting: []Job{wait("acme/web", "self-hosted,linux", 40)},
			window:  []Job{past("acme/api", "self-hosted,linux")},
			want:    []string{"self-hosted,linux 2/2/0 w1@40[0/0/1] idle0 j1"},
		},
		"two repos wait, one has no runner": {
			runners: []Runner{run("acme/api", "self-hosted,Linux", true)},
			waiting: []Job{wait("acme/web", "self-hosted,linux", 40), wait("acme/api", "self-hosted,linux", 2)},
			want:    []string{"self-hosted,linux 1/1/0 w2@40[1/0/1] idle0 j0"},
		},
		"org runners of an owner whose jobs don't wait": {
			runners: []Runner{run("other", "self-hosted,Linux", false)},
			waiting: []Job{wait("acme/web", "self-hosted,linux", 5)},
			window:  []Job{past("other/app", "self-hosted,linux")},
			want:    []string{"self-hosted,linux 0/0/1 w1@5[0/0/1] idle0 j1"},
		},
		"the takeable wait is the idle runner's repo's, not the set's oldest": {
			runners: []Runner{run("acme/api", "self-hosted,Linux", false), run("acme/web", "self-hosted,Linux", true)},
			waiting: []Job{wait("acme/web", "self-hosted,linux", 20), wait("acme/api", "self-hosted,linux", 2)},
			want:    []string{"self-hosted,linux 2/1/0 w2@20[2/0/0] idle1@2 j0"},
		},
		"org runners are possible only, once each": {
			runners: []Runner{run("acme", "self-hosted,gpu", false), run("other", "self-hosted,gpu", false)},
			waiting: []Job{wait("acme/web", "self-hosted,gpu", 5), wait("acme/api", "self-hosted,gpu", 6)},
			want:    []string{"self-hosted,gpu 0/0/1 w2@6[0/1/2] idle0 j0"},
		},
		"hosted sets are left out, unlabelled jobs only counted": {
			runners:    []Runner{run("acme/web", "self-hosted,Linux", false)},
			waiting:    []Job{wait("acme/web", "", 5), wait("acme/web", "ubuntu-latest", 5)},
			window:     []Job{past("acme/web", ""), past("acme/web", ""), past("acme/web", "ubuntu-latest"), past("acme/web", "self-hosted")},
			want:       []string{"self-hosted 1/0/0 w0[0/0/0] idle0 j1"},
			unlabelled: 3,
		},
	} {
		t.Run(name, func(t *testing.T) {
			sets, unlabelled := Capabilities(tc.runners, tc.waiting, tc.window)
			var got []string
			for _, c := range sets {
				at := func(x time.Time) string {
					if x.IsZero() {
						return ""
					}
					return fmt.Sprintf("@%d", int(now.Sub(x).Minutes()))
				}
				got = append(got, fmt.Sprintf("%s %d/%d/%d w%d%s[%d/%d/%d] idle%d%s j%d", strings.Join(c.Labels, ","), c.Runners, c.Busy, c.Possible,
					c.Waiting, at(c.Oldest), c.WaitingRunners, c.WaitingPossible, c.WaitingUnmatched, c.IdleCanTake, at(c.TakeableSince), c.Jobs))
			}
			if g, w := strings.Join(got, "\n"), strings.Join(tc.want, "\n"); g != w {
				t.Errorf("got\n%s\nwant\n%s", g, w)
			}
			if unlabelled != tc.unlabelled {
				t.Errorf("unlabelled = %d, want %d", unlabelled, tc.unlabelled)
			}
		})
	}
}
