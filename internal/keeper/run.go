package keeper

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/agent-grid/agentsmith/internal/mcpbridge"
	"github.com/agent-grid/agentsmith/internal/platform"
)

const (
	roundEvery     = 15 * time.Second
	requestTimeout = 15 * time.Second
	// maxGap: after so long without a look at anything every wait begins again.
	maxGap = 2 * time.Minute
)

// limits bound a round and its parts, so that no slow part takes the time of
// the writes: runners and cloud are read side by side, then the holds, and at
// least one write fits into the rest. renew is for the shutdown times, which
// have a loop of their own.
type limits struct{ round, list, cloud, holds, writes, write, renew, renewOne time.Duration }

var usual = limits{round: 45 * time.Second, list: 20 * time.Second, cloud: 10 * time.Second, holds: 10 * time.Second, writes: 30 * time.Second, write: 15 * time.Second,
	renew: 20 * time.Second, renewOne: 8 * time.Second}

// common is what both loops of the keeper have, each one for itself: they share
// nothing that changes but the waits and what the renewer found (renewer.mu).
type common struct {
	load  func() (File, error)
	first File // as it was at the start
	act   bool // false: --watch-only
	waits *waits
	holds func(context.Context) (*Holds, error)
	now   func() time.Time
	log   *slog.Logger

	limits

	// The details of the last round and of this one, to log each only once.
	told, telling map[string]bool
}

// keeper is one running program: the rounds for the labels, and beside them the
// renewer for the shutdown times.
type keeper struct {
	common
	gh    *labelClient
	power func(ctx context.Context, vmID string) (string, error)
	times *renewer
	alarm *alarm

	lastLook time.Time
	// lost is since when a runner is held and no hold explains it, by its id.
	// Unlike a wait nothing begins it again, also no change of the list, so the
	// outside alarm can count on it.
	lost   map[int64]time.Time
	failed map[int64]time.Time // by runner: the last try to write, when it failed
	said   []Report
}

// waits are the machines that are held alone. The rounds for the labels begin and
// end a wait. The renewer can only end one: whatever it hears of a stop counts,
// also when the server is silent for the labels.
type waits struct {
	mu sync.Mutex
	of map[string]Alone // by machine_id
}

// again: every wait begins again.
func (w *waits) again() { w.mu.Lock(); defer w.mu.Unlock(); w.of = nil }

// keep ends the waits for what is not in the list any more as it was.
func (w *waits) keep(f File) {
	w.mu.Lock()
	defer w.mu.Unlock()
	maps.DeleteFunc(w.of, func(_ string, a Alone) bool {
		return !slices.ContainsFunc(f.Machines, func(m Machine) bool { return f.waitKey(m) == a.For })
	})
}

// hear ends the waits that an answer of the server speaks against, as Decide does.
func (w *waits) hear(in Input) {
	switch in.unusable() {
	case NoAnswer:
	case BadAnswer, HoldLabel:
		w.again()
	default:
		w.mu.Lock()
		defer w.mu.Unlock()
		for _, m := range in.File.Machines {
			if slices.ContainsFunc(in.Holds.Holds, func(h Hold) bool { return h.MachineID == m.ID || namesRunnerOf(h, m) }) {
				delete(w.of, m.ID)
			}
		}
	}
}

func (w *waits) has(machine string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.of[machine]
	return ok
}

// decide is Decide with the waits as they are now, and keeps the new ones.
func (w *waits) decide(in Input) Decision {
	w.mu.Lock()
	defer w.mu.Unlock()
	in.Alone = w.of
	d := Decide(in)
	w.of = maps.Clone(d.Alone)
	return d
}

// newKeeper prepares the sign-ins. It sends nothing.
func newKeeper(f File, act bool, log *slog.Logger) (*keeper, error) {
	azure, err := newCloud(f.Azure)
	if err != nil {
		return nil, err
	}
	// A sign-in that hangs holds up all others of its client. So the renewer has
	// one of its own.
	forTimes, err := newCloud(f.Azure)
	if err != nil {
		return nil, err
	}
	address, err := mcpbridge.ParseDashboardURL(f.Server.URL, f.Server.AllowHTTP)
	if err != nil {
		return nil, err
	}
	key := &vault{keyID: f.GitHub.VaultKeyID, token: azure.vaultToken, http: newHTTP(requestTimeout)}
	server := &holdReader{url: address, tokenFile: f.Server.TokenFile, http: newHTTP(requestTimeout)}
	own := common{load: func() (File, error) { return Load(path) }, first: f, act: act, waits: &waits{}, holds: server.read, now: time.Now, log: log, limits: usual}
	times := own
	times.log = log.With("part", "shutdown times")
	return &keeper{
		common: own,
		gh: &labelClient{base: githubURL, org: f.org(), app: f.GitHub.AppID, install: f.GitHub.InstallationID, write: act,
			sign: key.sign, http: newHTTP(requestTimeout), now: time.Now},
		power: azure.power,
		times: &renewer{common: times, shutdown: &shutdownClient{base: managementURL, token: forTimes.managementToken, http: newHTTP(requestTimeout)}},
		alarm: &alarm{file: f.AlarmFile, http: newHTTP(requestTimeout)},
	}, nil
}

// run does a round for the labels and one for the shutdown times every 15
// seconds until ctx ends. Neither waits for the other: whatever GitHub does, the
// machines keep their time.
func (k *keeper) run(ctx context.Context) {
	var both sync.WaitGroup
	both.Go(func() { every(ctx, roundEvery, func() { k.times.round(ctx) }) })
	every(ctx, roundEvery, func() { k.round(ctx) })
	both.Wait()
}

func every(ctx context.Context, d time.Duration, do func()) {
	tick := time.NewTicker(d)
	defer tick.Stop()
	for {
		do()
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
	whole := ctx
	ctx, cancel := context.WithTimeout(ctx, k.limits.round)
	defer cancel()
	k.look()
	f, err := k.load()
	if code := k.refused(f, err); code != "" {
		k.waits.again()
		return k.report(false, []Report{{"", code}})
	}

	in := Input{File: f, Seen: map[string][]Runner{}}
	var reports []Report
	var all map[int64]Runner
	var listErr error
	var both sync.WaitGroup
	both.Go(func() {
		ctx, cancel := context.WithTimeout(ctx, k.limits.list)
		defer cancel()
		all, listErr = k.gh.list(ctx)
	})
	in.Power = k.readPower(ctx, f)
	both.Wait()
	k.look()
	if listErr != nil {
		all = nil
		k.tell("runners not read", "error", listErr)
		reports = append(reports, Report{"", GitHubFailed})
	} else {
		in.Seen = seenBy(f, all)
		if strays := heldElsewhere(f, all); len(strays) > 0 {
			in.Strays = len(strays)
			k.tell("held runners that are not in the list", "github_ids", strays)
			reports = append(reports, Report{"", StillHeld})
		}
	}
	// The holds last: they are the freshest when a label is written.
	k.ask(ctx, &in)
	k.look()
	d := k.waits.decide(in)
	reports = append(reports, d.Reports...)
	fit := in.unusable() == ""
	if fit && !in.deciding(in.Now) {
		fit = false
		reports = append(reports, Report{"", NoDecision})
	}
	failed := k.write(ctx, in, d.Writes)
	reports = append(reports, failed...)
	renewed, late := k.times.renewed(f)
	for _, r := range late {
		if !slices.Contains(reports, r) {
			reports = append(reports, r)
		}
	}
	explained := k.explained(in, all)
	loose, settled := unsettled(in, d)
	for _, r := range loose {
		if !slices.Contains(reports, r) {
			reports = append(reports, r)
		}
	}
	// Good is only a round in which all was read, all written was confirmed, and
	// nothing is left that needs somebody.
	ok := fit && renewed && len(failed) == 0 && in.Strays == 0 && settled && explained && in.deciding(k.now())
	if ok && k.act {
		if err := k.alarm.ping(whole, k.now()); err != nil {
			k.tell("the outside alarm was not told", "error", err)
		}
	}
	return k.report(ok, reports)
}

// ask gets the server's answer.
func (c *common) ask(ctx context.Context, in *Input) {
	ctx, cancel := context.WithTimeout(ctx, c.limits.holds)
	defer cancel()
	var err error
	in.Asked = c.now()
	if in.Holds, err = c.holds(ctx); err != nil {
		c.tell("holds not read", "error", err)
	}
	in.Unfit = errors.Is(err, errUnfit)
	in.Now = c.now()
}

// explained reports whether no runner is held for too long without a hold that
// explains it. While the server is silent nothing does. What counts is what
// GitHub shows (all, nil when it wasn't read), whatever the list says of it: a
// hold explains only the runners that it names itself.
func (k *keeper) explained(in Input, all map[int64]Runner) bool {
	if all != nil {
		of := map[int64]string{}
		for _, m := range in.File.Machines {
			for _, r := range m.Runners {
				of[r.GitHubID] = m.ID
			}
		}
		var holds []Hold
		if in.unusable() == "" {
			holds = in.Holds.Holds
		}
		loose := func(r Runner) bool {
			return in.File.marked(r) && !slices.ContainsFunc(holds, func(h Hold) bool {
				return h.MachineID == of[r.GitHubID] && slices.ContainsFunc(h.Runners, func(own Runner) bool { return sameID(own, r) })
			})
		}
		maps.DeleteFunc(k.lost, func(id int64, _ time.Time) bool {
			r, seen := all[id]
			if !seen { // GitHub may have left it out: only one that nobody lists is gone
				return of[id] == ""
			}
			return !loose(r)
		})
		for id, r := range all {
			if loose(r) && k.lost[id].IsZero() {
				if k.lost == nil {
					k.lost = map[int64]time.Time{}
				}
				k.lost[id] = in.Now
			}
		}
	}
	for _, since := range k.lost {
		if elapsed(since, k.now()) >= overdue {
			return false
		}
	}
	return true
}

// look notes that somebody looks right now. After a long time in which nobody
// did, also within a round, every wait begins again, and it reports false.
func (k *keeper) look() bool {
	now := k.now()
	gap := elapsed(k.lastLook, now)
	k.lastLook = now
	if gap < maxGap {
		return true
	}
	k.waits.again()
	return false
}

// refused says why nothing may be done with the list as it is now, or "".
func (c *common) refused(f File, err error) string {
	switch {
	case err != nil:
		c.tell("the list can't be used", "error", err)
		return ListRefused
	case f.Connection != c.first.Connection || f.Act != c.first.Act || !strings.EqualFold(f.org(), c.first.org()):
		return RestartNeeded
	}
	return ""
}

// stillListed reads the list again right before a write: is it still the same?
// The code says why nothing at all may be done with it.
func (k *keeper) stillListed(was File) (code string, same bool) {
	f, err := k.load()
	if code := k.refused(f, err); code != "" {
		k.waits.again()
		return code, false
	}
	if reflect.DeepEqual(f, was) {
		return "", true
	}
	k.waits.keep(f)
	return "", false
}

// readPower asks the cloud about every machine that waits alone, all at once: a
// slow answer is late only for its own machine.
func (k *keeper) readPower(ctx context.Context, f File) map[string]Reading {
	ctx, cancel := context.WithTimeout(ctx, k.limits.cloud)
	defer cancel()
	out := map[string]Reading{}
	var mu sync.Mutex
	var reads sync.WaitGroup
	for _, m := range f.Machines {
		if !k.waits.has(m.ID) {
			continue
		}
		reads.Go(func() {
			from := k.now()
			state, err := k.power(ctx, m.AzureID)
			if err != nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			out[m.ID] = Reading{State: state, From: from, To: k.now()}
		})
	}
	reads.Wait()
	return out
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
		if !listed[id] && f.marked(r) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

// write does the writes one after the other, in one queue: who failed goes behind
// all that did not since, whatever it is, so whoever waits gets to the front.
// Among those without a failure the way back comes before the holds. A hold that
// fails on one runner ends there for its machine; the way back goes on with the
// other runners.
func (k *keeper) write(ctx context.Context, in Input, writes []Write) []Report {
	ctx, cancel := context.WithTimeout(ctx, k.limits.writes)
	defer cancel()
	slices.SortStableFunc(writes, func(a, b Write) int {
		if c := k.failed[a.Runner.GitHubID].Compare(k.failed[b.Runner.GitHubID]); c != 0 || a.Hold == b.Hold {
			return c
		}
		if b.Hold {
			return -1
		}
		return 1
	})
	if k.failed == nil {
		k.failed = map[int64]time.Time{}
	}
	var reports []Report
	stopped := map[string]bool{}
	over := false // nothing more in this round
	end, _ := ctx.Deadline()
	for i, w := range writes {
		if stopped[w.MachineID] {
			continue
		}
		r := Report{w.MachineID, WriteFailed} // the round is over: not tried
		if !over && ctx.Err() == nil && !k.gh.paused() {
			// The short rest of a round is no fair try, nor is one that ends the
			// round: it keeps its turn. The first had all of it, so it goes back.
			began, fair := k.now(), i == 0 || time.Until(end) >= k.limits.write
			if r.Code, over = k.writeOne(ctx, in, w); r.Code == ListRefused || r.Code == RestartNeeded {
				r.Machine = ""
			}
			// A preview changes nothing, so it comes again: it goes behind, too.
			// And a refusal is an answer, however late in the round.
			if r.Code == "" && k.act {
				delete(k.failed, w.Runner.GitHubID)
			} else if i == 0 || k.gh.paused() || fair && !over {
				k.failed[w.Runner.GitHubID] = began
			}
		}
		if r.Code == "" {
			continue
		}
		if !slices.Contains(reports, r) {
			reports = append(reports, r)
		}
		stopped[w.MachineID] = w.Hold
	}
	return reports
}

// writeOne sets the labels of one runner, or says why not, and whether the round
// ends with that. Right before, the runner is read by its id: only one with the
// name of the file, and with the labels that Decide saw, is changed. And only
// while the list is still the same and the decision is not too old.
func (k *keeper) writeOne(ctx context.Context, in Input, w Write) (code string, over bool) {
	ctx, cancel := context.WithTimeout(ctx, k.limits.write)
	defer cancel()
	about := []any{"machine_id", w.MachineID, "github_id", w.Runner.GitHubID, "hold", w.Hold}
	from := []string{in.File.HoldLabel}
	if w.Hold {
		from = w.Runner.Labels
	}
	now, err := k.gh.read(ctx, w.Runner.GitHubID)
	switch {
	case err != nil:
		k.tell("runner not read before its labels are set", append(about, "error", err)...)
		return WriteFailed, false
	case !sameRunner(now, w.Runner):
		return RosterDiffers, false
	case sameLabels(now.Labels, w.Labels):
		return "", false
	case w.Hold && now.Fixed:
		return DefaultLabel, false
	case !sameLabels(now.Labels, from):
		return LabelsChanged, false
	}
	awake := k.look()
	if code, same := k.stillListed(in.File); code != "" {
		return code, true
	} else if !same {
		k.tell("the list changed: the next round decides", about...)
		return WriteFailed, true
	}
	if !awake || !in.stands(w, k.now()) {
		k.tell("the decision is too old: the next round decides", about...)
		return WriteFailed, !awake || in.expired(k.now())
	}
	if !w.Hold && !in.asks(w.MachineID) && !k.waits.has(w.MachineID) {
		k.tell("the server spoke of a stop meanwhile: the next round decides", about...)
		return WriteFailed, false
	}
	if !k.act {
		k.tell("would set labels", append(about, "labels", w.Labels)...)
		return "", false
	}
	if err := k.gh.set(ctx, w.Runner.GitHubID, w.Labels); err != nil {
		k.tell("labels not confirmed", append(about, "error", err)...)
		return WriteFailed, false
	}
	k.log.Info("labels set", append(about, "labels", w.Labels)...)
	return "", false
}

// tell logs a detail that the round before did not log.
func (c *common) tell(what string, about ...any) {
	line := fmt.Sprint(what, about)
	if c.telling == nil {
		c.telling = map[string]bool{}
	}
	if !c.told[line] && !c.telling[line] {
		c.log.Warn(what, about...)
	}
	c.telling[line] = true
}

// report logs what changed since the last round.
func (k *keeper) report(ok bool, now []Report) bool {
	if k.alarm.failed { // until a request is taken, whatever this round was
		now = append(now, Report{"", AlarmFailed})
	}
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
	k.roundOver()
	return ok
}

func (c *common) roundOver() { c.told, c.telling = c.telling, nil }

// lock makes this the only keeper with label rights on the host. It locks the
// folder of the list, which no setting moves and only root can replace.
func lock(list string) (*os.File, error) {
	f, err := os.Open(filepath.Dir(list))
	if err != nil {
		return nil, errors.New("the folder of the list can't be opened")
	}
	if err := platform.Lock(f, false, true); err != nil {
		f.Close()
		return nil, errors.New("another keeper is running")
	}
	return f, nil
}

// found is what a look at GitHub, Azure and the server says.
type found struct {
	problems []string
	held     []string // the listed machines with a held runner
	asked    []string // those with a hold at the server that is not closed
	deciding bool     // the server decided lately
}

// online looks at Azure, the server and GitHub without changing anything, and says
// what is in the way of a hold or of a machine that was taken out of the file.
// Of Azure it also asks what a round needs only for a machine that is held alone.
// GitHub comes last: a hold that is over by then has left its labels as they stay.
func (k *keeper) online(ctx context.Context) (found, error) {
	f := k.first
	out := found{held: []string{}, asked: []string{}}
	add := func(format string, args ...any) { out.problems = append(out.problems, fmt.Sprintf(format, args...)) }
	whole := ctx
	for _, m := range f.Machines { // many take their time
		ctx, cancel := context.WithTimeout(whole, k.limits.renewOne)
		_, _, ok, err := k.times.shutdown.read(ctx, m.AzureID)
		cancel()
		if err != nil {
			return found{}, fmt.Errorf("the shutdown time of machine %s can't be read: %w", m.ID, err)
		} else if !ok {
			add("machine %s: Azure has no daily shutdown in UTC for it, or it is off", m.ID)
		}
		ctx, cancel = context.WithTimeout(whole, k.limits.cloud)
		power, err := k.power(ctx, m.AzureID)
		cancel()
		if err != nil {
			return found{}, fmt.Errorf("whether machine %s is on can't be read: %w", m.ID, err)
		} else if power == cloudUnknown {
			add("machine %s: Azure doesn't say whether it is on", m.ID)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, k.limits.round)
	defer cancel()
	in := Input{File: f, Asked: k.now()}
	holds, err := k.holds(ctx)
	if err != nil {
		return found{}, err
	}
	in.Holds, in.Now = holds, k.now()
	if !holds.recent(in.Now) || !holds.understood() {
		return found{}, errors.New("the dashboard gave no whole, recent list of holds that this version knows")
	}
	all, err := k.gh.list(ctx)
	if err != nil {
		return found{}, fmt.Errorf("the runners can't be read: %w", err)
	}
	if holds.HoldLabel != f.HoldLabel {
		add("the server looks for another hold label")
	}
	seen := seenBy(f, all)
	for _, m := range f.Machines {
		v := f.view(m, seen[m.ID])
		if v.taken {
			out.held = append(out.held, m.ID)
		}
		if !v.read || v.differs {
			add("machine %s: its runners at GitHub are not those of the list", m.ID)
		}
		if v.fixed {
			add("machine %s: a runner has a default label of GitHub, so it can't be held", m.ID)
		}
		for _, i := range v.other {
			add("machine %s: runner %d has other labels than the list", m.ID, m.Runners[i].GitHubID)
		}
		for _, h := range holds.Holds {
			if h.MachineID == m.ID {
				out.asked = append(out.asked, m.ID)
			}
			if h.MachineID == m.ID && !sameRoster(m, h.Runners) || namesRunnerOf(h, m) {
				add("machine %s: hold %s has other runners or labels than the list, so nothing is put back", m.ID, h.ID)
			}
		}
	}
	if _, err := k.alarm.address(); err != nil {
		add("%s", err)
	}
	for _, h := range holds.Holds {
		if !slices.ContainsFunc(f.Machines, func(m Machine) bool { return m.ID == h.MachineID }) {
			add("hold %s is for a machine that is not in the list: put it back until it is released", h.ID)
		}
	}
	for _, id := range heldElsewhere(f, all) {
		add("runner %d is held and not in the list: put its machine back until it is released", id)
	}
	out.deciding = in.deciding(k.now())
	return out, nil
}
