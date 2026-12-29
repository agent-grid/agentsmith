package server

import (
	"context"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/burst"
	"github.com/agent-grid/agentsmith/internal/burst/azure"
	"github.com/agent-grid/agentsmith/internal/routing"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Burst runners (SPEC.md §3.7): the rules for each setting and the dry run.
// Nothing here creates a VM or calls a cloud.

const (
	burstDay          = 24 * time.Hour
	burstStaleMin     = 5 * time.Minute // at least this old before the queue counts as unknown
	maxBurstPools     = 10
	maxBurstPoolRepos = 20
	maxBurstLabels    = 20
	maxBurstLabelLen  = 100
	maxBurstGroupLen  = 100
)

// cleanBurstSettings validates and normalizes the whole object.
func cleanBurstSettings(in api.BurstSettings) (api.BurstSettings, error) {
	if !slices.Contains([]string{api.BurstOff, api.BurstDryRun, api.BurstOn}, in.Mode) {
		return in, inputErrorf("burst mode must be off or dry_run")
	}
	for _, f := range []struct {
		name      string
		v, lo, hi float64
	}{
		{"max_vms", float64(in.MaxVMs), 1, 50},
		{"wait_s", float64(in.WaitS), 60, 21600},
		{"max_lifetime_s", float64(in.MaxLifetimeS), 1800, 86400},
		{"idle_timeout_s", float64(in.IdleTimeoutS), 120, 3600},
		{"max_vm_hours_per_day", in.MaxVMHoursPerDay, 1, 480},
		{"max_usd_per_day", in.MaxUSDPerDay, 1, 1000},
		{"vm_usd_per_hour", in.VMUSDPerHour, 0.01, 50},
	} {
		if !(f.v >= f.lo && f.v <= f.hi) {
			return in, inputErrorf("burst %s must be %g–%g", f.name, f.lo, f.hi)
		}
	}
	if len(in.Pools) > maxBurstPools {
		return in, inputErrorf("at most %d burst pools", maxBurstPools)
	}
	pools := make([]api.BurstPool, 0, len(in.Pools))
	for i, p := range in.Pools {
		clean, err := cleanBurstPool(p, i+1)
		if err != nil {
			return in, err
		}
		pools = append(pools, clean)
	}
	in.Pools = pools
	if in.Azure != nil {
		a, err := cleanAzureSettings(*in.Azure)
		if err != nil {
			return in, err
		}
		in.Azure = &a
	}
	return in, nil
}

// cleanAzureSettings trims the fields and holds them to the provider's own
// rules. An error names the field, never its value.
func cleanAzureSettings(in api.AzureSettings) (api.AzureSettings, error) {
	for _, f := range []*string{&in.SubscriptionID, &in.TenantID, &in.ClientID, &in.ResourceGroup, &in.Region, &in.SubnetID, &in.ImageID, &in.VMSize} {
		*f = strings.TrimSpace(*f)
	}
	if in.VMSize == "" {
		in.VMSize = azure.DefaultVMSize
	}
	bad := azure.Config{SubscriptionID: in.SubscriptionID, TenantID: in.TenantID, ClientID: in.ClientID, ResourceGroup: in.ResourceGroup,
		Region: in.Region, SubnetID: in.SubnetID, ImageID: in.ImageID, VMSize: in.VMSize}.Invalid()
	switch bad {
	case "":
		return in, nil
	case "subnet_id", "image_id":
		return in, inputErrorf("burst azure.%s must be the full resource id of one in the resource group", bad)
	}
	return in, inputErrorf("burst azure.%s is missing or not valid", bad)
}

func cleanBurstPool(p api.BurstPool, n int) (api.BurstPool, error) {
	out := api.BurstPool{Group: strings.TrimSpace(p.Group), Repos: []string{}, Labels: []string{}}
	owner := ""
	for _, r := range p.Repos {
		r = strings.ToLower(strings.TrimSpace(r))
		if !validRepo(r) {
			return out, inputErrorf("pool %d: %q is not owner/repo", n, r)
		}
		o, _, _ := strings.Cut(r, "/")
		if owner != "" && o != owner {
			return out, inputErrorf("pool %d: all repos must have the same owner, because a runner group belongs to one organization", n)
		}
		owner = o
		if !slices.Contains(out.Repos, r) {
			out.Repos = append(out.Repos, r)
		}
	}
	if len(out.Repos) == 0 || len(out.Repos) > maxBurstPoolRepos {
		return out, inputErrorf("pool %d: name 1–%d repos", n, maxBurstPoolRepos)
	}
	unprintable := func(c rune) bool { return !unicode.IsPrint(c) }
	if out.Group == "" || utf8.RuneCountInString(out.Group) > maxBurstGroupLen || strings.ContainsFunc(out.Group, unprintable) {
		return out, inputErrorf("pool %d: name the runner group (1–%d characters)", n, maxBurstGroupLen)
	}
	for _, l := range p.Labels {
		l = strings.TrimSpace(l)
		if l == "" || utf8.RuneCountInString(l) > maxBurstLabelLen ||
			strings.ContainsFunc(l, func(c rune) bool { return c == ',' || unicode.IsSpace(c) || unprintable(c) }) {
			return out, inputErrorf("pool %d: a label must be 1–%d characters without spaces or commas", n, maxBurstLabelLen)
		}
		if !slices.ContainsFunc(out.Labels, func(have string) bool { return strings.EqualFold(have, l) }) {
			out.Labels = append(out.Labels, l)
		}
	}
	if len(out.Labels) == 0 || len(out.Labels) > maxBurstLabels {
		return out, inputErrorf("pool %d: name 1–%d labels", n, maxBurstLabels)
	}
	// The VMs are Linux x64, and never a runner kept for releases.
	for _, l := range out.Labels {
		if slices.ContainsFunc([]string{"macos", "windows", "arm", "arm64"}, func(w string) bool { return strings.EqualFold(w, l) }) {
			return out, inputErrorf("pool %d: burst runners are Linux x64, so they can't carry the label %q", n, l)
		}
	}
	if l := routing.ReservedLabel(out.Labels); l != "" {
		return out, inputErrorf("pool %d: the label %q is for release runners; burst runners never take release jobs", n, l)
	}
	// One at a time: beside self-hosted, an image name is not Hosted.
	if slices.ContainsFunc(out.Labels, func(l string) bool { return routing.Hosted([]string{l}) }) {
		return out, inputErrorf("pool %d: these labels name a GitHub-hosted runner", n)
	}
	return out, nil
}

// burstNow makes the decision at now for the whole fleet: every serving
// runner (waitPicture.serving, by the drain's intent, never
// waitPicture.runners) and every queued job, never a project filter's. listed has the
// runners without an agent: an idle one takes a job like the fleet's own, and
// one that carries a pool's labels is a VM that exists, so it leaves one less
// under max_vms. nil while burst is off.
func (s *Server) burstNow(ctx context.Context, runners []routing.Runner, listed fleetListing, jobs []routing.Job, st api.Settings, gh api.GitHubStatus, now time.Time) (*api.BurstState, error) {
	if st.Burst.Mode == api.BurstOff {
		return nil, nil
	}
	samples, err := s.Store.BurstSamples(ctx, now.Add(-burstDay-queueSampleSpanMax), now)
	if err != nil {
		return nil, err
	}
	out := &api.BurstState{Mode: st.Burst.Mode, AsOf: now, MaxUSDPerDay: st.Burst.MaxUSDPerDay, VMUSDPerHour: st.Burst.VMUSDPerHour, Groups: []api.BurstGroup{},
		Day: burstUsage(samples, queueSampleSpan(st.PollIntervalS), now)}
	out.Day.USD = math.Round(out.Day.VMHours*st.Burst.VMUSDPerHour*100) / 100
	created, earlier, unseen := map[string][]time.Time{}, map[string][]time.Time{}, map[string]map[time.Time]int{}
	for _, j := range jobs {
		k := routing.GroupKey(j.Repo, j.Labels)
		created[k] = append(created[k], j.CreatedAt)
		if j.EarlierRead {
			earlier[k] = append(earlier[k], j.ReadAt)
			if unseen[k] == nil {
				unseen[k] = map[time.Time]int{}
			}
			unseen[k][j.CreatedAt]++
		}
	}
	idle, existing, read := listed.burstNoAgent(st.Burst.Pools)
	out.NoAgentRead = read
	st.Burst.MaxVMs = max(st.Burst.MaxVMs-existing, 0)
	out.ExistingNoAgent, runners = existing, append(slices.Clone(runners), idle...)
	// While open jobs are only last known, waits are as they were at the last
	// sync, as on the whole page.
	in := burst.Input{Now: openJobsAt(now, gh), Settings: st.Burst, Stale: gh.Stale || burstStale(gh, st.PollIntervalS, now), VMHours: out.Day.VMHours, USD: out.Day.USD}
	// A job of a run that only the last read skipped holds no stop by that rule,
	// but it is not seen, so it counts for no VM here.
	in.Incomplete = in.Stale || store.QueueHoldsStops(gh.Queue, now) != "" || len(unseen) > 0
	var since int64
	if _, err := s.Store.GetState(ctx, store.StateBurstSince, &since); err != nil {
		return nil, err
	}
	on := time.Unix(since, 0)
	if store.Ahead(on, now) { // the clock was set back since: when is not known
		on = time.Time{}
	}
	in.Last = lastBurstWanted(samples, on)
	public := s.publicRepos(ctx, now)
	for _, g := range routing.Classify(runners, jobs).Groups { // oldest first
		in.Groups = append(in.Groups, burst.Group{Repo: g.Repo, Labels: g.Labels,
			Jobs: created[routing.GroupKey(g.Repo, g.Labels)], Unseen: unseen[routing.GroupKey(g.Repo, g.Labels)], Idle: g.Idle, Public: public[strings.ToLower(g.Repo)]})
	}
	d := burst.Decide(in)
	waits := longestWaits(jobs, in.Now, jobGroup)
	out.Wanted, out.Kept, out.Unserved, out.Reason = d.Wanted, d.Kept, d.Unserved, d.Reason
	for _, g := range d.Groups {
		out.Groups = append(out.Groups, api.BurstGroup{Repo: g.Repo, Labels: nonNil(g.Labels), Waiting: g.Waiting, Overdue: g.Overdue,
			OldestCreatedAt: g.Oldest, LongestWaitS: waits[routing.GroupKey(g.Repo, g.Labels)], Wanted: g.Wanted, Reason: g.Reason})
		for _, t := range earlier[routing.GroupKey(g.Repo, g.Labels)] {
			if out.EarlierRead == nil {
				out.EarlierRead = &api.EarlierRead{ReadAt: t}
			}
			out.EarlierRead.Jobs++
			if t.Before(out.EarlierRead.ReadAt) {
				out.EarlierRead.ReadAt = t
			}
		}
	}
	return out, nil
}

// lastBurstWanted is the last decision in samples (oldest first) recorded since
// burst was last switched on, 0 for none: while it was off nothing was kept.
// Its age does not matter otherwise: a stale decision is not recorded, and the
// first read after a pause is one that may miss jobs.
func lastBurstWanted(samples []store.QueueSample, since time.Time) int {
	for _, q := range slices.Backward(samples) {
		if q.T.Before(since) {
			break
		}
		if q.BurstWanted != nil {
			return *q.BurstWanted
		}
	}
	return 0
}

// burstStale: syncing is paused, or GitHub was not read recently enough to
// know what waits. Its age limit is burst's own and stricter than the shared
// rule's (GitHubStatus.Stale), which spaced-out cycles extend: both must hold
// before burst calls for a VM. And the waiting jobs themselves were read no
// longer ago than every reader that acts allows (store.QueueStale).
func burstStale(gh api.GitHubStatus, pollIntervalS int, now time.Time) bool {
	return gh.PauseReason != "" || gh.LastSuccessAt == nil ||
		now.Sub(*gh.LastSuccessAt) > max(3*time.Duration(pollIntervalS)*time.Second, burstStaleMin) ||
		store.QueueStale(gh.Queue, now)
}

// burstUsage adds up the recorded decisions of the last 24 hours. As in the
// chart (queueSeries), a sample stands until the next one, at most span and
// never past now.
func burstUsage(samples []store.QueueSample, span time.Duration, now time.Time) api.BurstUsage {
	var out api.BurstUsage
	var used, covered time.Duration
	from := now.Add(-burstDay)
	for i, q := range samples {
		if q.BurstWanted == nil {
			continue
		}
		start, end := q.T, q.T.Add(span)
		if i+1 < len(samples) && samples[i+1].T.Before(end) {
			end = samples[i+1].T
		}
		if !end.After(from) {
			continue // ended before the window
		}
		if start.Before(from) {
			start = from
		}
		if end.After(now) {
			end = now
		}
		covered += end.Sub(start)
		used += time.Duration(*q.BurstWanted) * end.Sub(start)
		out.PeakVMs = max(out.PeakVMs, *q.BurstWanted)
		out.PeakUnserved = max(out.PeakUnserved, q.BurstUnserved)
	}
	tenth := func(d time.Duration) float64 { return math.Round(d.Hours()*10) / 10 }
	out.VMHours, out.HoursCovered = tenth(used), tenth(covered)
	return out
}
