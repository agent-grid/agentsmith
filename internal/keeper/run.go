package keeper

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/agent-grid/agentsmith/internal/mcpbridge"
	"github.com/agent-grid/agentsmith/internal/platform"
)

const (
	roundEvery = 15 * time.Second
	// roundFor ends a round. What it read is at most this much older when its
	// last label is written; the rest is for the next round.
	roundFor       = 45 * time.Second
	requestTimeout = 15 * time.Second
)

// keeper is one running program.
type keeper struct {
	load     func() (File, error)
	first    File // as it was at the start
	act      bool // false: --watch-only
	holds    func(context.Context) (*Holds, error)
	gh       *labelClient
	power    func(ctx context.Context, vmID string) (string, error)
	shutdown *shutdownClient
	alarm    *alarm
	now      func() time.Time
	log      *slog.Logger

	alone    map[string]Alone
	renewals map[string]renewal // by cloud id
	said     []Report
}

// newKeeper prepares the sign-ins. It sends nothing.
func newKeeper(f File, act bool, log *slog.Logger) (*keeper, error) {
	azure, err := newCloud(f.Azure)
	if err != nil {
		return nil, err
	}
	address, err := mcpbridge.ParseDashboardURL(f.Server.URL, f.Server.AllowHTTP)
	if err != nil {
		return nil, err
	}
	key := &vault{keyID: f.GitHub.VaultKeyID, token: azure.vaultToken, http: newHTTP(requestTimeout)}
	server := &holdReader{url: address, tokenFile: f.Server.TokenFile, http: newHTTP(requestTimeout)}
	return &keeper{
		load: func() (File, error) { return Load(path) }, first: f, act: act, now: time.Now, log: log,
		holds: server.read,
		gh: &labelClient{base: githubURL, org: f.org(), app: f.GitHub.AppID, install: f.GitHub.InstallationID, write: act,
			sign: key.sign, http: newHTTP(requestTimeout), now: time.Now},
		power:    azure.power,
		shutdown: &shutdownClient{base: managementURL, token: azure.managementToken, http: newHTTP(requestTimeout)},
		alarm:    &alarm{file: f.AlarmFile, http: newHTTP(requestTimeout)},
	}, nil
}

// run does a round every 15 seconds until ctx ends.
func (k *keeper) run(ctx context.Context) {
	tick := time.NewTicker(roundEvery)
	defer tick.Stop()
	for {
		k.round(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// round looks once and writes what Decide says. It reports whether all of it
// was read and written.
func (k *keeper) round(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, roundFor)
	defer cancel()
	f, err := k.load()
	switch {
	case err != nil:
		k.log.Error("the list can't be used", "error", err)
		return k.report(false, []Report{{"", ListRefused}})
	case f.Connection != k.first.Connection || f.Act != k.first.Act || f.org() != k.first.org():
		return k.report(false, []Report{{"", RestartNeeded}})
	}

	in := Input{File: f, Alone: k.alone, Seen: map[string][]Runner{}, Power: map[string]string{}}
	var reports []Report
	all, err := k.gh.list(ctx)
	if err != nil {
		k.log.Warn("runners not read", "error", err)
		reports = append(reports, Report{"", GitHubFailed})
	} else {
		in.Seen = seenBy(f, all)
		if strays := heldElsewhere(f, all); len(strays) > 0 {
			in.Strays = len(strays)
			k.log.Warn("held runners that are not in the list", "github_ids", strays)
			reports = append(reports, Report{"", StillHeld})
		}
	}
	for _, m := range f.Machines {
		if _, waiting := k.alone[m.ID]; !waiting {
			continue
		}
		if power, err := k.power(ctx, m.AzureID); err == nil {
			in.Power[m.ID] = power
		}
	}
	// The holds last: they are the freshest when a label is written.
	if in.Holds, err = k.holds(ctx); err != nil {
		k.log.Warn("holds not read", "error", err)
		in.Unfit = errors.Is(err, errUnfit)
	}
	in.Now = k.now()
	d := Decide(in)
	k.alone = d.Alone
	reports = append(reports, d.Reports...)
	fit := !slices.ContainsFunc(d.Reports, func(r Report) bool {
		return r.Code == NoAnswer || r.Code == BadAnswer || r.Code == HoldLabel
	})
	failed := k.write(ctx, f, d.Writes)
	reports = append(reports, failed...)
	renewed := false
	if fit {
		var late []Report
		renewed, late = k.renew(ctx, f, in.Holds)
		reports = append(reports, late...)
	}
	// Good is only a round in which all was read, all written was confirmed, and
	// no machine or runner is left that nobody else would report.
	ok := fit && renewed && len(all) > 0 && len(failed) == 0 && !slices.ContainsFunc(reports, func(r Report) bool {
		return r.Code == CloudNotRead || r.Code == RosterDiffers || r.Code == StillHeld
	})
	if ok && k.act {
		if err := k.alarm.ping(ctx, k.now()); err != nil {
			k.log.Warn("the outside alarm was not told", "error", err)
			reports = append(reports, Report{"", AlarmFailed})
		}
	}
	return k.report(ok, reports)
}

// seenBy sorts the organization's runners to their machines by id. One that is
// gone leaves its machine a runner short, which Decide refuses.
func seenBy(f File, all map[int64]Runner) map[string][]Runner {
	out := map[string][]Runner{}
	for _, m := range f.Machines {
		runners := []Runner{}
		for _, r := range m.Runners {
			if seen, ok := all[r.GitHubID]; ok {
				runners = append(runners, seen)
			}
		}
		out[m.ID] = runners
	}
	return out
}

// heldElsewhere are runners with our hold that nobody will let go: their
// machine was taken out of the file too early.
func heldElsewhere(f File, all map[int64]Runner) []int64 {
	listed := map[int64]bool{}
	for _, m := range f.Machines {
		for _, r := range m.Runners {
			listed[r.GitHubID] = true
		}
	}
	var out []int64
	for id, r := range all {
		if !listed[id] && sameLabels(r.Labels, []string{f.HoldLabel}) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// write does the writes one after the other. Right before each the runner is
// read by its id: only one with the name of the file, and with the labels that
// Decide saw, is changed. A hold that fails on one runner ends there for its
// machine; the way back goes on with the other runners.
func (k *keeper) write(ctx context.Context, f File, writes []Write) []Report {
	var reports []Report
	stopped := map[string]bool{}
	fail := func(w Write, code string) {
		if r := (Report{w.MachineID, code}); !slices.Contains(reports, r) {
			reports = append(reports, r)
		}
		stopped[w.MachineID] = stopped[w.MachineID] || w.Hold
	}
	for _, w := range writes {
		if stopped[w.MachineID] {
			continue
		}
		line := k.log.With("machine_id", w.MachineID, "github_id", w.Runner.GitHubID, "hold", w.Hold)
		if !k.act {
			line.Info("would set labels", "labels", w.Labels)
			continue
		}
		from := []string{f.HoldLabel}
		if w.Hold {
			from = w.Runner.Labels
		}
		now, err := k.gh.read(ctx, w.Runner.GitHubID)
		switch {
		case err != nil:
			line.Warn("runner not read before its labels are set", "error", err)
			fail(w, WriteFailed)
			continue
		case !sameRunner(now, w.Runner):
			fail(w, RosterDiffers)
			continue
		case sameLabels(now.Labels, w.Labels):
			continue
		case w.Hold && now.Fixed:
			fail(w, DefaultLabel)
			continue
		case !sameLabels(now.Labels, from):
			fail(w, LabelsChanged)
			continue
		}
		if err := k.gh.set(ctx, w.Runner.GitHubID, w.Labels); err != nil {
			line.Warn("labels not confirmed", "error", err)
			fail(w, WriteFailed)
			continue
		}
		line.Info("labels set", "labels", w.Labels)
	}
	return reports
}

// report logs what changed since the last round.
func (k *keeper) report(ok bool, now []Report) bool {
	for _, r := range now {
		if !slices.Contains(k.said, r) {
			k.log.Warn("needs a look", "machine_id", r.Machine, "code", r.Code)
		}
	}
	for _, r := range k.said {
		if !slices.Contains(now, r) {
			k.log.Info("over", "machine_id", r.Machine, "code", r.Code)
		}
	}
	k.said = now
	return ok
}

// lock makes this the only keeper with label rights on the host.
func lock(dir string) (*os.File, error) {
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() || fi.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("state_dir is not a directory of mode 0700")
	}
	f, err := os.OpenFile(filepath.Join(dir, "keeper.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, errors.New("state_dir can't be written")
	}
	if err := platform.Lock(f, false, true); err != nil {
		f.Close()
		return nil, errors.New("another keeper is running")
	}
	return f, nil
}

// online looks at GitHub, Azure and the server without changing anything, and says
// what is in the way of a hold or of a machine that was taken out of the file.
func (k *keeper) online(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, roundFor)
	defer cancel()
	all, err := k.gh.list(ctx)
	if err != nil {
		return nil, fmt.Errorf("the runners can't be read: %w", err)
	}
	holds, err := k.holds(ctx)
	if err != nil {
		return nil, err
	}
	if !holds.recent(k.now()) || !holds.understood() {
		return nil, errors.New("the dashboard gave no whole, recent list of holds that this version knows")
	}
	f := k.first
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	if holds.HoldLabel != f.HoldLabel {
		add("the server looks for another hold label")
	}
	seen := seenBy(f, all)
	for _, m := range f.Machines {
		v := f.view(m, seen[m.ID])
		if !v.read || v.differs {
			add("machine %s: its runners at GitHub are not those of the list", m.ID)
		}
		if v.fixed {
			add("machine %s: a runner has a default label of GitHub, so it can't be held", m.ID)
		}
		for _, i := range v.other {
			add("machine %s: runner %d has other labels than the list", m.ID, m.Runners[i].GitHubID)
		}
	}
	for _, m := range f.Machines {
		if _, _, ok, err := k.shutdown.read(ctx, m.AzureID); err != nil {
			return nil, fmt.Errorf("the shutdown time of machine %s can't be read: %w", m.ID, err)
		} else if !ok {
			add("machine %s: Azure has no daily shutdown in UTC for it, or it is off", m.ID)
		}
	}
	if _, err := k.alarm.address(); err != nil {
		add("%s", err)
	}
	for _, h := range holds.Holds {
		if !slices.ContainsFunc(f.Machines, func(m Machine) bool { return m.ID == h.MachineID }) {
			add("machine %s is held and not in the list: put it back until it is released", h.MachineID)
		}
	}
	for _, id := range heldElsewhere(f, all) {
		add("runner %d is held and not in the list: put its machine back until it is released", id)
	}
	return problems, nil
}
