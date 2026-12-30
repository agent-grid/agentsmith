package server

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/vmcost"
)

// Starting and stopping for real (SPEC.md §3.10): every check once more on what
// is read right before, then the row, then Azure, then Read until it is so.
// Each machine has its own goroutine and its own timeouts, so a slow one holds
// up neither the others nor the next decision.

const (
	scalerTick     = 10 * time.Second // how often what is under way is looked at
	scalerSendAge  = 5 * time.Second  // from the look at GitHub to the call
	scalerResend   = time.Minute      // a start without effect for so long: sent again, checked anew
	scalerTries    = 3
	scalerStops    = 20               // stops that are checked and sent at once
	scalerShare    = 2 * time.Second  // how old a list of GitHub's another machine may still use
	stopTimeout    = 15 * time.Minute // a stop that takes longer is said to be slow
	scalerJobReads = 5                // jobs asked about per start
	refusedPause   = 2 * time.Minute  // before a machine that was refused is tried again
	refusedKept    = 5 * time.Minute  // how long a refusal stands when it is not tried again
	goneAnswers    = 3                // so often in a row, for goneFor, Azure says that it has no such VM
	goneFor        = 5 * time.Minute
)

// Why the last check refused a start or stop, besides the codes of
// internal/scaler.
const (
	refusedOff      = "switched_off"
	refusedAzure    = "azure_unreadable" // detail: Azure's code
	refusedTag      = "tag_missing"
	refusedPower    = "power_changed" // detail: what Azure says it is
	refusedLogin    = "github_login"  // GitHub would be read with a person's login
	refusedGitHub   = "github_unreadable"
	refusedJobGone  = "job_gone" // none of the jobs behind a start still waits for a runner
	refusedInternal = "server_error"
	// The jobs that only their labels rule out are too many for one stop.
	refusedTooMuch = "too_much_to_read"
	refusedNoHold  = "no_hold" // nobody holds new jobs back from the machine
)

// refusedFellBack is the error of a start after which Azure turned the machine
// off again before it was on, as without room for it.
const refusedFellBack = "fell_back"

// refusedTurnedOff: it was on by then, so a person may have done it.
const refusedTurnedOff = "turned_off"

// refusedOnce are not about the machine or can be over at once: the next
// decision tries again.
var refusedOnce = []string{refusedJobGone, refusedGitHub, refusedInternal, refusedNoHold, scaler.HoldOpen, scaler.Stale, scaler.QueueNotRead, scaler.NotIdle, scaler.WorkWaits, scaler.HandsOff}

func (s *Server) startScaler(ctx context.Context) {
	s.scaler.actMu.Lock()
	s.scaler.base = ctx
	s.scaler.actMu.Unlock()
	if s.Cfg.Demo || s.Cfg.Dev {
		return
	}
	if _, err := s.Store.HandsOff(ctx); errors.Is(err, store.ErrRollback) {
		s.Log.Warn("owner inventory checkpoint mismatch, no new power requests allowed, verify the restore with handsoff show")
	}
	// Before the first decision: who held them is gone. A stop that may have
	// been sent stays as it is, and is followed.
	if err := s.Store.AbortStopPermits(ctx, s.Now()); err != nil {
		s.Log.Warn("could not take back the permits of unsent stops", "err", err)
	}
	s.goBackground(func() { s.decideLoop(ctx) })
	s.goBackground(func() { s.guardLoop(ctx) })
	s.goBackground(func() { s.holdLoop(ctx) })
	s.goBackground(func() {
		tick := time.NewTicker(scalerTick)
		defer tick.Stop()
		for {
			s.followActions(ctx)
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	})
}

// onMachine runs f for the machine, unless something runs for it already.
func (s *Server) onMachine(id string, f func(ctx context.Context)) {
	c := &s.scaler
	c.actMu.Lock()
	defer c.actMu.Unlock()
	if c.acting[id] || c.base.Err() != nil {
		return
	}
	c.acting[id] = true
	ctx := c.base
	s.goBackground(func() {
		defer func() {
			c.actMu.Lock()
			delete(c.acting, id)
			c.actMu.Unlock()
		}()
		f(ctx)
	})
}

// act begins what was decided at the rows' At, all at once.
func (s *Server) act(rows []api.ScalerAction) {
	if s.Cfg.Demo || s.Cfg.Dev {
		return
	}
	for _, row := range rows {
		s.onMachine(row.MachineID, func(ctx context.Context) {
			if row.Action == "stop" { // starts never wait for them
				select {
				case s.scaler.stops <- struct{}{}:
					defer func() { <-s.scaler.stops }()
				case <-ctx.Done():
					return
				}
			}
			why := s.sendAction(ctx, &row, row.At)
			if ctx.Err() == nil {
				s.setRefused(row, why)
			}
		})
	}
}

// followActions looks at every start and stop that is under way, also those
// from before a restart. A start that is confirmed is under way until its
// machine is seen: Azure may turn it off again, and until then it costs money.
func (s *Server) followActions(ctx context.Context) {
	open, err := s.Store.OpenScalerActions(ctx, s.Now())
	if err != nil {
		if ctx.Err() == nil {
			s.Log.Warn("could not read the starts and stops under way", "err", err)
		}
		return
	}
	over, err := s.closeStarts(ctx, open)
	if err != nil && ctx.Err() == nil {
		s.Log.Warn("could not close the confirmed starts while the scaler is off", "err", err)
	}
	for _, row := range open {
		if row.Kind == api.ScalerAuto && row.EndedAt == nil && !over[row.ID] {
			s.onMachine(row.MachineID, func(ctx context.Context) { s.followAction(ctx, row) })
		}
	}
}

// closeStarts ends the confirmed starts while the mode is off: no decision is
// made then that would. The rule is the same, on lists of any age from after the
// start, and nothing is read for it. A late start that it says nothing of ends
// too. done: a matching runner is or was back but not one for each job, or an ordinary
// machine appears on, by its agent or by a list. failed: neither. An enrolled
// start stays open when its VM was neither running nor deallocated at the last
// look at Azure, or could not be read (startPowerBlocked).
func (s *Server) closeStarts(ctx context.Context, open []api.ScalerAction) (over map[int64]bool, err error) {
	confirmed := slices.DeleteFunc(slices.Clone(open), func(a api.ScalerAction) bool {
		return a.Kind != api.ScalerAuto || a.Action != "start" || a.EndedAt != nil || a.Stage != store.ScalerConfirmed || startPowerBlocked(a)
	})
	if len(confirmed) == 0 {
		return nil, nil
	}
	settings, err := s.Store.Settings(ctx)
	if err != nil || settings.Scaler.Mode != api.ScalerOff {
		return nil, err
	}
	now := s.Now()
	p, err := s.waitingPicture(ctx, now)
	if err != nil {
		return nil, err
	}
	s.newestLists(now, &p, false)
	defer s.observeStarts(ctx)
	var last scalerLast
	if _, err = s.Store.ScalerState(ctx, &last); err != nil {
		return nil, err
	}
	in, err := s.scalerInput(ctx, now, p, settings, last)
	if err != nil {
		return nil, err
	}
	in.Stale = true // only what is over is asked
	ended := map[int64]string{}
	d := scaler.Decide(in) // in is stale, so none ends short
	for id := range d.Returned {
		if !in.Returned[id] { // for the next look, and for the first decision when the mode is on again
			if err := s.Store.PutState(ctx, stateReturned, d.Returned); err != nil {
				return nil, err
			}
			break
		}
	}
	for _, e := range d.Ended {
		ended[e.ID] = e.How
	}
	over = map[int64]bool{}
	for _, a := range confirmed {
		how := ended[a.ID]
		if how == "" && slowAction(a, now) {
			how = scaler.EndFailed
			if in.Returned[a.ID] || slices.ContainsFunc(in.Machines, func(m scaler.Machine) bool {
				return m.ID == a.MachineID && m.Power == scaler.On && (m.WakeLabels == nil || in.Back(a.ID))
			}) {
				how = scaler.EndDone
			}
		}
		if how == "" {
			continue
		}
		if err := s.Store.EndScalerAction(ctx, a.ID, now, how, "", false); err != nil {
			return over, err
		}
		over[a.ID] = true
		s.Log.Info("scaler", "row", a.ID, "action", a.Action, "machine_id", a.MachineID, "ended", how, "mode", api.ScalerOff)
	}
	return over, nil
}

// vmGone counts one more look at row's VM: missing is that Azure has no such VM.
// True when it said so goneAnswers times in a row, for goneFor. A restart begins
// again.
func (s *Server) vmGone(id int64, missing bool) bool {
	s.scaler.actMu.Lock()
	defer s.scaler.actMu.Unlock()
	if !missing {
		delete(s.scaler.missing, id)
		return false
	}
	now := s.Now()
	m, ok := s.scaler.missing[id]
	if !ok || m.since.After(now) {
		m = missingVM{since: now}
	}
	m.n++
	s.scaler.missing[id] = m
	return m.n >= goneAnswers && now.Sub(m.since) >= goneFor
}

type missingVM struct {
	since time.Time // the first of the answers
	n     int
}

// slowAction: row takes longer than a start or stop should. That is said, and
// ends nothing by itself.
func slowAction(row api.ScalerAction, now time.Time) bool {
	limit := scaler.StartTimeout
	if row.Action == "stop" {
		limit = stopTimeout
	}
	from := *row.SentAt
	if row.ConfirmedAt != nil {
		from = *row.ConfirmedAt
	}
	return now.Sub(from) >= limit
}

// followAction asks Azure whether a start had its effect (followStop: a stop).
// Only what Azure says of the machine ends it, its power or that it is gone, never a failed read or its age: while Azure can't be
// read or says that the machine is on its way, it is asked again. Only when
// Azure says that nothing happened is it sent again, after every check.
func (s *Server) followAction(ctx context.Context, row api.ScalerAction) {
	if row.Action == "stop" {
		s.followStop(ctx, row)
		return
	}
	if row.RequestID != "" && row.Stage != store.ScalerConfirmed {
		s.followStart(ctx, row)
		return
	}
	end := func(how, why string) {
		if err := s.Store.EndScalerAction(ctx, row.ID, s.Now(), how, why, true); err != nil {
			s.Log.Warn("could not end a start or stop", "row", row.ID, "err", err)
			return
		}
		s.Log.Warn("scaler", "row", row.ID, "action", row.Action, "machine_id", row.MachineID, "ended", how, "why", why)
	}
	vm, err := s.actionVM(ctx, row)
	if ctx.Err() != nil {
		return
	}
	// A confirmed enrolled start still costs money while allocated.
	// Keep following a stopped or unreadable VM even with the mode off.
	if row.RequestID != "" && (err != nil || vm.Power != vmDeallocated) {
		observed := vm.Power
		if err != nil || observed == "" {
			observed = vmUnknown
		}
		var code string
		if err != nil {
			code = powerCode(err)
		}
		if string(observed) != row.StartPower || row.StartReadError == nil || *row.StartReadError != code {
			if e := s.Store.ObserveStartPower(ctx, row.ID, string(observed), code, s.Now()); e != nil {
				s.Log.Warn("could not store confirmed start power", "row", row.ID, "err", e)
				return
			}
		}
		if observed != vmRunning {
			return
		}
	}
	missing := err != nil && powerCode(err) == azureNotFound
	if s.vmGone(row.ID, missing) {
		if err := s.Store.EndScalerAction(ctx, row.ID, s.Now(), scaler.EndGone, azureNotFound, true); err != nil {
			s.Log.Warn("could not end a start or stop", "row", row.ID, "err", err)
			return
		}
		s.vmGone(row.ID, false)
		s.Log.Warn("scaler", "row", row.ID, "action", row.Action, "machine_id", row.MachineID, "ended", scaler.EndGone)
		return
	}
	if err != nil {
		if err := s.Store.SetScalerActionError(ctx, row.ID, powerCode(err)); err != nil {
			s.Log.Warn("could not store why a start or stop is not confirmed", "err", err)
		}
		return
	}
	now := s.Now()
	// none: Azure says that the machine is as if it had never been asked. Only
	// then may end be called.
	done, none, way := vm.Power == vmRunning, vm.Power == vmDeallocated || vm.Power == vmStopped, vm.Power == vmStarting
	// Azure can be read, so an old error is over; but while nothing happened, why
	// the call failed is still the reason.
	if row.Error != "" && (!none || row.Error == azureCredential) {
		if err := s.Store.SetScalerActionError(ctx, row.ID, ""); err != nil {
			s.Log.Warn("could not clear the error of a start or stop", "row", row.ID, "err", err)
		}
		row.Error = ""
	}
	waited := row.TriedAt == nil || now.Sub(*row.TriedAt) >= scalerResend
	switch {
	case done:
		first, _, err := s.Store.ConfirmScalerAction(ctx, row, now)
		s.observeRunning(ctx, row, vm, now)
		if err != nil {
			s.Log.Warn("could not record that a machine was started", "row", row.ID, "err", err)
			return
		}
		if !first { // row is from before: it may be off again by now
			return
		}
		s.Log.Info("scaler", "row", row.ID, "action", row.Action, "machine_id", row.MachineID, "stage", store.ScalerConfirmed,
			"decided_at", row.At, "sent_at", *row.SentAt, "confirmed_at", now)
	case way: // however long that takes
		if row.Stage != store.ScalerStarting {
			if err := s.Store.SetScalerActionStage(ctx, row.ID, store.ScalerStarting); err != nil {
				s.Log.Warn("could not store that a machine is on its way", "row", row.ID, "err", err)
			}
		}
	case !none:
	case row.Stage == store.ScalerStarting: // it never was on: Azure had no room
		end(scaler.EndFailed, refusedFellBack)
	case row.Stage == store.ScalerConfirmed:
		end(scaler.EndFailed, refusedTurnedOff)
	case !waited:
	case row.Tries >= scalerTries || slowAction(row, now):
		end(scaler.EndFailed, cmp.Or(row.Error, "no_effect"))
	default:
		why := s.sendAction(ctx, &row, now)
		switch why.Reason {
		case "", refusedPower, refusedAzure, guardUnreadable, refusedGitHub, refusedInternal: // sent, or not known: looked at again
		default:
			end("dropped", why.Reason)
		}
	}
}

// actionVM reads row's machine at Azure, by the id that it was sent with: the
// machine may have left the settings since.
func (s *Server) actionVM(ctx context.Context, row api.ScalerAction) (vm azureVM, err error) {
	set, err := s.Store.ScalerSettings(ctx)
	if err != nil {
		return vm, err
	}
	power, err := s.scaler.azurePower(set.Azure, s.Now())
	if err != nil {
		return vm, err
	}
	return s.scaler.readVM(ctx, power, row.AzureID)
}

// sendAction checks once more everything that has to hold, writes the row and
// asks Azure. Reason is "" when Azure was asked, whatever it said. decided is
// when it was decided: nothing read before that counts.
func (s *Server) sendAction(ctx context.Context, row *api.ScalerAction, decided time.Time) (result scaler.Refusal) {
	stop := row.Action == "stop"
	no := func(reason, detail string) scaler.Refusal {
		return scaler.Refusal{Machine: row.MachineID, Stop: stop, Reason: reason, Requires: row.Requires, Detail: detail}
	}
	broken := func(err error) scaler.Refusal {
		if ctx.Err() == nil {
			s.Log.Warn("a start or stop could not be checked", "machine_id", row.MachineID, "err", err)
		}
		return no(refusedInternal, "")
	}
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		return broken(err)
	}
	set := settings.Scaler
	i := slices.IndexFunc(set.Machines, func(m api.ScalerMachine) bool { return m.MachineID == row.MachineID })
	switch {
	case stop && !set.StopEnabled || !stop && !set.StartEnabled:
		return no(refusedOff, "")
	case i < 0:
		return no(scaler.NotListed, "")
	}
	vmID := set.Machines[i].AzureID
	if row.ID != 0 && row.AzureID != vmID {
		return no(scaler.NotListed, "") // another VM since
	}
	row.AzureID = vmID

	var hold stopHold
	defer func() { // the whole wait was for nothing
		if hold.id != 0 && result.Reason != "" && !slices.Contains(refusedOnce, result.Reason) {
			s.stopTried(row.MachineID, holdWhy{result.Reason, result.Detail}, true)
		}
	}()
	if stop {
		if hold, err = s.scaler.holdOf(ctx, row.MachineID); err != nil {
			return broken(err)
		} else if hold.id == 0 && !hold.ask {
			return no(refusedNoHold, "")
		}
	}

	power, err := s.scaler.azurePower(set.Azure, s.Now())
	if err != nil {
		return no(refusedAzure, "")
	}
	vm, err := s.scaler.readVM(ctx, power, vmID)
	if err == nil {
		s.observeRunning(ctx, *row, vm, s.Now())
	}
	switch {
	case err != nil:
		return no(refusedAzure, powerCode(err))
	case !tagged(vm, set.Tag):
		return no(refusedTag, "")
	case stop && vm.Power != vmRunning, !stop && vm.Power != vmDeallocated && vm.Power != vmStopped:
		return no(refusedPower, string(vm.Power))
	}

	var guard *startGuard
	if !stop {
		guard = s.newStartGuard(power, vmID, set)
		if why, detail := guard.check(ctx); why != "" {
			return no(why, detail)
		}
	}

	restricted := stop && (set.Machines[i].LinuxWakeLabels != nil || roomStop(row))
	cred, ok, err := s.scalerCredential(ctx)
	switch {
	case err != nil:
		return broken(err)
	case !ok && cred.Source != api.SourceAppToken:
		return no(refusedLogin, "")
	case !ok:
		return no(refusedGitHub, "")
	case stop && hold.id == 0: // nothing else speaks against the stop
		due, why, detail := s.holdTooLate(ctx, power, vmID, set)
		if why != "" {
			return no(why, detail)
		}
		s.wantHold(row.MachineID, holdWanted{vm: vmID, guarded: set.GuardLeadS != 0, due: due})
		return no(refusedNoHold, "")
	}
	keep := 0
	if restricted {
		if !s.beginStopCheck() {
			return scaler.Refusal{Machine: row.MachineID, Stop: true, Reason: refusedGitHub, Detail: "slow"}
		}
		defer func() { s.finishStopCheck(result.Reason == refusedGitHub && result.Detail == "slow") }()
		keep = queueRequestsOwn / 10
	}
	client, err := s.fastClientKeeping(cred, func(int) {}, keep)
	if err != nil {
		return broken(err)
	}
	var trigger store.ScalerTrigger
	var held heldRunWhy
	requires := ""
	if !stop {
		var why string
		if requires, why = s.stillWaits(ctx, client, *row, &trigger, &held); why != "" {
			return no(why, "")
		}
	}

	// A too-old list can leave a saved try behind even when none of the
	// checks reached the cloud. Observe that only after the checks finish.
	skipped := false
	defer func() {
		if skipped {
			if e := s.Store.ObserveSkippedTry(ctx, row.ID, row.Tries+1); e != nil {
				s.Log.Warn("could not record a skipped power call", "row", row.ID, "err", e)
			}
		}
	}()
	look := func() (bool, time.Time, scaler.Refusal, error) {
		return s.sendChecked(ctx, client, row, requires, trigger.ID, hold, decided, set, restricted)
	}
	for range 3 {
		if stop {
			why, again, err := s.sendStop(ctx, power, row, hold.id, vm.Size, look)
			switch {
			case err != nil:
				return broken(err)
			case again && restricted:
				return no(refusedGitHub, "slow")
			case again:
				continue
			case why.Reason != "":
				why.Machine, why.Stop = row.MachineID, true // a reason about no one machine as well
			}
			return why
		}
		if why, detail := guard.check(ctx); why != "" { // GitHub may have taken long
			return no(why, detail)
		}
		sent, readAt, why, err := look()
		if err != nil {
			return broken(err)
		}
		if why.Reason != "" {
			why.Machine, why.Requires = row.MachineID, row.Requires // a reason about no one machine as well
			return why
		}
		if !sent { // GitHub's answer got too old on the way
			continue
		}
		if s.scaler.written != nil {
			s.scaler.written()
		}
		if age := s.Now().Sub(readAt); age < 0 || age > scalerSendAge || guard.expired() { // writing the row took too long
			if row.RequestID != "" {
				s.startAnswer(ctx, *row, azureStop{Code: "check_expired"})
				return no(refusedGitHub, "slow")
			}
			skipped = true
			row.Tries-- // that was none: Azure was not asked
			continue
		}
		s.Log.Info("scaler", "row", row.ID, "action", row.Action, "machine_id", row.MachineID, "stage", row.Stage, "try", row.Tries,
			"decided_at", row.At, "sent_at", *row.SentAt)
		if held.status != "" { // without this rule the job would have started nothing
			s.Log.Info("scaler: start for a queued job of a held run", "row", row.ID, "machine_id", row.MachineID, "try", row.Tries,
				"job", trigger.ID, "run", held.id, "run_status", held.status, "ready_because", held.why)
		}
		clearMark := func() {
			if err := s.Store.ClearMachineStopped(ctx, row.MachineID); err != nil {
				s.Log.Warn("could not clear that a machine was stopped on purpose", "machine_id", row.MachineID, "err", err)
			}
		}
		if row.RequestID == "" {
			clearMark()
		}
		callCtx, cancel := context.WithTimeout(ctx, azureCall)
		var called time.Time
		if row.RequestID != "" {
			answer := power.StartOnce(callCtx, vmID, row.RequestID, func() bool {
				called = s.Now()
				return called.Sub(readAt) >= 0 && called.Sub(readAt) <= scalerSendAge && !guard.expired()
			})
			s.scaler.signIn(power, &azureError{Code: answer.Code})
			s.startAnswer(ctx, *row, answer)
			if !answer.Sent {
				cancel()
				if answer.Code == "" {
					return no(refusedGitHub, "slow")
				}
				return no(refusedAzure, answer.Code)
			}
			clearMark()
		} else {
			err = power.Start(callCtx, vmID, func() { called = s.Now() })
			s.scaler.signIn(power, err)
		}
		cancel()
		skipped = false
		if called.IsZero() {
			if e := s.Store.ObserveUnsent(ctx, row.ID, row.Tries); e != nil {
				s.Log.Warn("could not record an unsent power call", "row", row.ID, "err", e)
			}
		} else if e := s.Store.ObserveCall(ctx, row.ID, called, vm.Size, trigger); e != nil {
			s.Log.Warn("could not record the first power call", "row", row.ID, "err", e)
		}
		if err != nil && ctx.Err() == nil {
			s.startFailed(ctx, *row, err)
		}
		return scaler.Refusal{}
	}
	return no(refusedGitHub, "slow")
}

// sendChecked reads GitHub's runners now, checks with them, and writes the row.
// The row is the promise that Azure is asked next, so that after a restart it
// is looked up and never sent blindly.
func (s *Server) sendChecked(ctx context.Context, client *github.Client, row *api.ScalerAction, requires string, jobID int64, hold stopHold, decided time.Time, original api.ScalerSettings, restrictedStop bool) (sent bool, readAt time.Time, why scaler.Refusal, err error) {
	room := roomStop(row)
	check := store.ScalerCheck{Hold: hold.id, GuardLeadS: original.GuardLeadS}
	var jobs stopJobs
	var fresh map[string][]runnerNow
	var listAt, heldAt time.Time
	var held *holdRead
	if row.Action == "stop" {
		// The longest read comes first, and the runner lists strictly last.
		if heldAt, held, err = hold.look(ctx, client); err != nil {
			return false, heldAt, why, err
		}
	}
	if restrictedStop || room {
		// Start the clock before the first job read. Even a shared runner
		// listing must be newer than the last jobs response.
		readAt = s.Now()
		bounded, cancel := context.WithTimeout(ctx, scalerSendAge)
		defer cancel()
		// Leave 1.5 seconds for runners, the row and the call. Spending
		// three full batches on a saturated queue only delays other reads.
		jobCtx, done := context.WithTimeout(bounded, scalerSendAge-1500*time.Millisecond)
		jobs, err = s.jobsBeforeStop(jobCtx, client, row.MachineID)
		if err == nil && room {
			err = s.readRuledOut(jobCtx, client, row.MachineID, jobs)
		}
		if err == nil && room {
			err = s.roomJob(jobCtx, client, row, jobs)
		}
		timedOut := jobCtx.Err() != nil
		done()
		switch {
		case ctx.Err() != nil:
			return false, readAt, why, ctx.Err()
		case errors.Is(err, errRuledOutReads):
			// Not work_waits, which is tried again at once: the reads cost.
			return false, readAt, scaler.Refusal{Reason: refusedTooMuch}, nil
		case errors.Is(err, errNewRun):
			return false, readAt, scaler.Refusal{Reason: scaler.WorkWaits}, nil
		case timedOut || s.Now().Sub(readAt) > scalerSendAge-1500*time.Millisecond:
			return false, readAt, scaler.Refusal{Reason: refusedGitHub, Detail: "slow"}, nil
		case err == nil:
			fresh, listAt, err = s.runnersNow(bounded, client, row.MachineID, s.Now(), true)
		}
	} else {
		checked := row.Action == "stop" || slices.ContainsFunc(original.Machines, func(m api.ScalerMachine) bool {
			return m.MachineID == row.MachineID && m.LinuxWakeLabels != nil
		})
		if held != nil { // not the list that the look itself began with
			decided = held.ended
		}
		fresh, readAt, err = s.runnersNow(ctx, client, row.MachineID, decided, checked)
		listAt = readAt
	}
	if err != nil {
		if ctx.Err() != nil {
			return false, readAt, why, err
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return false, readAt, why, nil // too slow: read again
		}
		s.Log.Warn("GitHub could not be read right before a start or stop", "machine_id", row.MachineID, "err", err)
		return false, readAt, scaler.Refusal{Reason: refusedGitHub}, nil
	}
	if room {
		if check.Room, err = s.Store.RoomVersion(ctx); err != nil {
			return false, readAt, why, err
		}
	}
	// The jobs are allowed holdLastRead, all that comes after them scalerSendAge.
	if at := heldAt.Add(holdLastRead - scalerSendAge); row.Action == "stop" && at.Before(readAt) {
		readAt = at
	}
	lock := func() {
		if s.scaler.checking != nil {
			s.scaler.checking(false)
		}
		s.scaler.sendMu.Lock()
	}
	// For a start, read the whole local picture in send order. Replacing
	// just the open rows can release a reservation while spend still
	// describes the previous request or the previous day.
	start := row.Action == "start"
	if start {
		lock()
		defer s.scaler.sendMu.Unlock()
	}
	in, p, policy, err := s.inputNow(ctx, fresh, listAt)
	if err != nil {
		return false, readAt, why, err
	}
	if !start {
		// Stops need no new budget. Keep their local reads parallel.
		lock()
		defer s.scaler.sendMu.Unlock()
		if in.Open, in.Known, err = s.scalerOpen(ctx, s.Now()); err != nil {
			return false, readAt, why, err
		}
	}
	// The initial check selected the VM and the type of GitHub proof.
	// The decision and its transaction must use the same policy, including
	// other machines that are the only fallback for a route.
	shared := func(m api.ScalerMachine) bool { return m.LinuxWakeLabels != nil }
	if room || slices.ContainsFunc(original.Machines, shared) || slices.ContainsFunc(policy.Machines, shared) {
		if !reflect.DeepEqual(original, policy) {
			return false, readAt, scaler.Refusal{Reason: refusedOff}, nil
		}
		check.Policy = &policy
		if row.Action == "stop" {
			s.refusedTries(&in, s.Now())
		}
	}
	if row.Action == "start" {
		check.ReleasedStarts = in.ReleasedStarts()
		id := strconv.FormatInt(jobID, 10)
		if in.Woken[id] || in.Replace[id] == row.MachineID || !slices.ContainsFunc(in.Demand, func(w scaler.Demand) bool {
			return w.ID == id && w.Requires == requires && in.CanStart(w)
		}) {
			return false, readAt, scaler.Refusal{Reason: refusedJobGone}, nil
		}
	}
	if room {
		in.Now = s.Now()
		why = scaler.RecheckRoom(in, row.MachineID, row.Requires, row.Detail, row.Demand)
	} else {
		why = scaler.Recheck(in, row.MachineID, row.Action == "stop", requires)
	}
	if why.Reason != "" {
		return false, readAt, why, nil
	}
	i := slices.IndexFunc(in.Machines, func(m scaler.Machine) bool { return m.ID == row.MachineID && m.Listed })
	if in.HandsOffVersion != 0 {
		check.HandsOffVersion, check.Policy = in.HandsOffVersion, &policy
		check.IdleFrom = in.Machines[i].IdleFrom
	}
	check.WakeLabels = in.Machines[i].WakeLabels
	if row.Action == "start" && row.ID == 0 {
		id := strconv.FormatInt(jobID, 10)
		current := in.Assignments(in.Machines[i], row.Takes, id, requires)
		if !slices.Contains(current, id) {
			return false, readAt, scaler.Refusal{Reason: refusedJobGone}, nil
		}
		row.Takes = current
	}
	if row.Action == "stop" && (check.WakeLabels != nil || room) {
		if reason := jobs.check(row.MachineID, p, fresh, &check, room); reason != "" {
			return false, readAt, scaler.Refusal{Reason: reason}, nil
		}
	}
	if row.Action == "stop" && !hold.check(ctx, held, p, fresh, &check) {
		return false, readAt, scaler.Refusal{Reason: refusedNoHold}, nil
	}
	now := s.Now()
	if age := now.Sub(readAt); age < 0 || age > scalerSendAge {
		return false, readAt, why, nil
	}
	if store.ReadTooOld(p.queue.ReadAt, now, store.QueueStaleAfter) { // it was not a moment ago
		return false, readAt, scaler.Refusal{Reason: scaler.Stale}, nil
	}
	if held := p.stopsHeld(now); held != "" && row.Action == "stop" { // nor was this
		return false, readAt, scaler.Refusal{Reason: scaler.QueueNotRead, Detail: held}, nil
	}
	if s.scaler.checking != nil {
		s.scaler.checking(true)
	}
	// Recheck found this listed machine. Bind the transaction to the same
	// policy even if the operator changes it between this read and the write.
	err = s.Store.SendScalerAction(ctx, now, row, check)
	if errors.Is(err, store.ErrHandsOffVersion) {
		return false, readAt, scaler.Refusal{}, nil
	}
	if errors.Is(err, store.ErrHandsOff) || errors.Is(err, store.ErrHandsOffRead) {
		return false, readAt, scaler.Refusal{Reason: scaler.HandsOff}, nil
	}
	if errors.Is(err, store.ErrScalerClaimed) {
		return false, readAt, scaler.Refusal{Reason: refusedJobGone}, nil
	}
	if errors.Is(err, store.ErrScalerWork) {
		return false, readAt, scaler.Refusal{Reason: scaler.WorkWaits}, nil
	}
	if errors.Is(err, store.ErrHoldOpen) {
		return false, readAt, scaler.Refusal{Reason: scaler.HoldOpen}, nil
	}
	if errors.Is(err, store.ErrNoHold) {
		return false, readAt, scaler.Refusal{Reason: refusedNoHold}, nil
	}
	if errors.Is(err, store.ErrScalerSwitchedOff) {
		return false, readAt, scaler.Refusal{Reason: refusedOff}, nil
	}
	return err == nil, readAt, why, err
}

// startFailed is about a call that Azure did not accept, or not in time. What
// can't get better by itself ends at once, when Azure also says that nothing
// happened.
func (s *Server) startFailed(ctx context.Context, row api.ScalerAction, err error) {
	code := powerCode(err)
	var e *azureError
	definite := errors.As(err, &e) && e.Definite
	s.Log.Warn("scaler", "row", row.ID, "action", row.Action, "machine_id", row.MachineID, "error", code, "definite", definite)
	over := false
	if definite && slices.Contains([]string{azureForbidden, azureNotFound, azureInvalid}, code) {
		vm, err := s.actionVM(ctx, row)
		if err == nil {
			s.observeRunning(ctx, row, vm, s.Now())
		}
		over = err == nil && (vm.Power == vmDeallocated || vm.Power == vmStopped)
	}
	if over {
		err = s.Store.EndScalerAction(ctx, row.ID, s.Now(), scaler.EndFailed, code, true)
	} else {
		err = s.Store.SetScalerActionError(ctx, row.ID, code)
	}
	if err != nil {
		s.Log.Warn("could not store why a start failed", "row", row.ID, "err", err)
	}
}

// inputNow is the input of a decision made now. fresh replaces what the stored
// lists say of the runners in its scopes.
func (s *Server) inputNow(ctx context.Context, fresh map[string][]runnerNow, readAt time.Time) (in scaler.Input, p waitPicture, policy api.ScalerSettings, err error) {
	now := s.Now()
	if p, err = s.waitingPicture(ctx, now); err != nil {
		return in, p, policy, err
	}
	for scope, list := range fresh {
		p.useList(scope, list, readAt)
	}
	s.newestLists(now, &p, true)
	settings, err := s.Store.Settings(ctx)
	if err != nil {
		return in, p, policy, err
	}
	var last scalerLast
	if _, err = s.Store.ScalerState(ctx, &last); err != nil {
		return in, p, policy, err
	}
	policy = settings.Scaler
	in, err = s.scalerInput(ctx, now, p, settings, last)
	return in, p, policy, err
}

// runnerNow is a runner as GitHub lists it right now.
type runnerNow struct {
	id           int64
	name         string
	online, busy bool
	labels       []string
	own          bool  // GitHub gave it labels itself, which nobody can take off
	group        int64 // its runner group, 0 when the list does not say
}

// sharedList is one read of GitHub's runners of a scope, for every machine that
// has one there.
type sharedList struct {
	previousChecked *sharedList // last strict read when a routine repo read supersedes it
	checked         bool        // complete registration fields required by shared machines
	at              time.Time   // when it began
	done            chan struct{}
	runners         []runnerNow
	err             error
}

// runnersNow reads the lists, by scope, that the machine's runners are in, and
// when the oldest began. An organization's list has the runners of all its
// groups. Machines checked at the same time share a read that began after each
// was decided.
func (s *Server) runnersNow(ctx context.Context, client *github.Client, machineID string, decided time.Time, checked bool) (map[string][]runnerNow, time.Time, error) {
	at := s.Now()
	machines, _, err := s.loadFleet(ctx, nil)
	if err != nil {
		return nil, at, err
	}
	out := map[string][]runnerNow{}
	for _, m := range machines {
		if m.row.ID != machineID {
			continue
		}
		for _, r := range m.runners {
			scope := strings.ToLower(r.scope)
			if _, read := out[scope]; read {
				continue
			}
			l := s.sharedList(client, scope, decided, checked)
			select {
			case <-l.done:
			case <-ctx.Done():
				return nil, at, ctx.Err()
			}
			if l.err != nil {
				return nil, at, l.err
			}
			if l.at.Before(at) {
				at = l.at
			}
			out[scope] = l.runners
		}
	}
	return out, at, nil
}

func (s *Server) sharedList(client *github.Client, scope string, decided time.Time, checked bool) *sharedList {
	checked = checked || !strings.Contains(scope, "/") // organization reads always require complete fields
	c := &s.scaler
	c.listsMu.Lock()
	defer c.listsMu.Unlock()
	now := s.Now()
	if l := c.lists[scope]; l != nil && (!checked || l.checked) && !l.at.Before(decided) {
		if age := now.Sub(l.at); age >= 0 && age <= scalerShare {
			return l
		}
	}
	l := &sharedList{at: now, checked: checked, done: make(chan struct{})}
	if prev := c.lists[scope]; !checked && prev != nil {
		l.previousChecked = prev.previousChecked
		if prev.checked {
			l.previousChecked = prev
		}
	}
	c.lists[scope] = l
	c.actMu.Lock()
	base := c.base // no one machine's: others wait for it too
	c.actMu.Unlock()
	// A client makes one request at a time, and the caller goes on with its own:
	// it reads several lists at once, or gives up on a slow one.
	own := *client
	s.goBackground(func() {
		defer close(l.done)
		ctx, cancel := context.WithTimeout(base, c.listMax) // a later answer is too old
		defer cancel()
		if !checked && strings.Contains(scope, "/") {
			l.runners, l.err = ordinaryRepoRunners(ctx, &own, scope)
		} else {
			l.runners, l.err = listRunners(ctx, &own, scope)
		}
		if l.err != nil && ctx.Err() != nil {
			l.err = ctx.Err()
		}
	})
	return l
}

func ordinaryRepoRunners(ctx context.Context, client *github.Client, scope string) ([]runnerNow, error) {
	list := []runnerNow{}
	rs, err := client.Runners(ctx, scope)
	for _, r := range rs {
		n := runnerNow{id: r.ID, name: r.Name, online: r.Status == "online", busy: r.Busy}
		for _, l := range r.Labels {
			n.labels = append(n.labels, l.Name)
		}
		list = append(list, n)
	}
	return list, err
}

func listRunners(ctx context.Context, client *github.Client, scope string) ([]runnerNow, error) {
	list := []runnerNow{}
	read := client.OrgRunners
	repo := strings.Contains(scope, "/")
	if repo {
		read = client.CheckedRepoRunners
	}
	rs, err := read(ctx, scope)
	for _, r := range rs {
		if r.Status == nil || r.Busy == nil || *r.Status != "online" && *r.Status != "offline" {
			return nil, errors.New("GitHub did not say whether a runner is online or busy")
		}
		n := runnerNow{id: r.ID, name: r.Name, online: *r.Status == "online", busy: *r.Busy, group: r.GroupID}
		if r.Labels != nil { // GitHub gave them, none included
			n.labels = []string{}
		}
		for _, l := range r.Labels {
			n.labels = append(n.labels, l.Name)
			n.own = n.own || l.Type == github.OwnLabel
		}
		list = append(list, n)
	}
	return list, err
}

// stillWaits asks GitHub whether one of the jobs behind a start still waits for
// a runner, long enough and for what the machine offers, and returns what that
// one requires. Only a job assigned to this machine can justify its start.
func (s *Server) stillWaits(ctx context.Context, client *github.Client, row api.ScalerAction, trigger *store.ScalerTrigger, held *heldRunWhy) (requires, why string) {
	in, p, _, err := s.inputNow(ctx, nil, time.Time{})
	if err != nil {
		if ctx.Err() == nil {
			s.Log.Warn("a start could not be checked", "machine_id", row.MachineID, "err", err)
		}
		return "", refusedInternal
	}
	if in.Stale {
		return "", scaler.Stale
	}
	read, failed := 0, false
	for _, w := range in.Demand {
		if !in.CanStart(w) || in.Woken[w.ID] || in.Replace[w.ID] == row.MachineID || !slices.Contains(row.Takes, w.ID) || read == scalerJobReads {
			continue
		}
		i := slices.IndexFunc(in.Machines, func(m scaler.Machine) bool { return m.ID == row.MachineID })
		if i >= 0 && in.Machines[i].WakeLabels != nil && (w.Requires != row.Requires || !in.Machines[i].MayWake(w.Requires)) {
			continue
		}
		if i < 0 || !slices.ContainsFunc(in.Machines[i].Slots, func(s scaler.Slot) bool { return s.Serves[w.Requires] }) {
			continue
		}
		read++
		said, job, err := s.askJob(ctx, client, p, w)
		if err != nil {
			if ctx.Err() != nil {
				return "", refusedInternal
			}
			s.Log.Warn("GitHub could not say whether a job still waits", "job", w.ID, "err", err)
			failed = true
		} else if said.state == jobReady {
			*trigger, *held = job, said.held
			return w.Requires, ""
		}
	}
	if failed {
		return "", refusedGitHub
	}
	return "", refusedJobGone
}

// jobWaits: jobReady when the job is ready for a runner right now and has none.
// "queued" is the only such status of the job. Its run can be listed as held
// because it waits as a whole for its concurrency group or an approval, and then no
// runner may take the job, or because another of its jobs is held: heldRunWhy.
func (s *Server) jobWaits(ctx context.Context, client *github.Client, repo string, id int64, requires string) (jobState, heldRunWhy, error) {
	state, run, err := s.askWaits(ctx, client, repo, id, requires)
	if err != nil || state != jobHeld || !run.Held() {
		return state, heldRunWhy{}, err
	}
	held, ran, err := s.Store.JobsBeside(ctx, run.ID, run.Attempt, id)
	switch {
	case err != nil:
		return jobGone, heldRunWhy{}, err
	case held:
		return jobReady, heldRunWhy{run.ID, run.Status, siblingHeld}, nil
	case ran:
		return jobReady, heldRunWhy{run.ID, run.Status, siblingRan}, nil
	}
	return jobHeld, heldRunWhy{}, nil
}

// heldRunWhy is why a queued job is ready although GitHub lists its run as held. That
// GitHub gives such a job to a runner was seen once and is documented nowhere. If
// it is wrong a machine starts too early and the pool stays on for a job that can't
// start yet, but no job is lost.
type heldRunWhy struct {
	id     int64
	status string // of the run; "" for a job that is ready without all this
	why    string
}

const (
	siblingHeld = "sibling_held"         // it explains the status of the run
	siblingRan  = "sibling_had_a_runner" // so the run was let go
)

// askWaits is jobWaits by GitHub's word alone: jobHeld for each held run.
func (s *Server) askWaits(ctx context.Context, client *github.Client, repo string, id int64, requires string) (_ jobState, run github.Run, _ error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	job, err := client.WaitingJob(ctx, repo, id)
	var gone *github.HTTPError
	if errors.As(err, &gone) && gone.Status == 404 {
		return jobGone, run, nil
	}
	if err != nil {
		return jobGone, run, err
	}
	// An incomplete direct read cannot release the hold on ordinary stops.
	if job.ID != id || job.Status == "" {
		return jobGone, run, errors.New("GitHub did not identify the waiting job and its status")
	}
	switch given := job.RunnerID != nil && *job.RunnerID != 0 || job.RunnerName != ""; {
	case job.Status == "in_progress", job.Status == "queued" && given:
		return jobTaken, run, nil
	case job.Status != "queued":
		return jobGone, run, nil
	}
	if job.RunID <= 0 || len(job.Labels) == 0 || newNeed(repo, job.Labels).String() != requires {
		return jobGone, run, errors.New("GitHub did not confirm the queued job's run and labels")
	}
	switch run, err = client.Run(ctx, repo, job.RunID); {
	case err != nil:
		return jobGone, run, err
	case run.ID != job.RunID || run.Status == "":
		return jobGone, run, errors.New("GitHub did not identify the waiting run and its status")
	case run.Status == "queued" || run.Status == "in_progress":
		return jobReady, run, nil
	case run.Status == "completed":
		return jobGone, run, nil
	}
	return jobHeld, run, nil
}

// refusedKey names a start or stop of one machine that a check refused.
type refusedKey struct {
	machine string
	stop    bool
}

type refusedTry struct {
	at   time.Time
	why  scaler.Refusal
	told bool // as a missed stop: it has its row
}

// stopsTold: these tries, by machine, have their row. A newer one does not.
func (s *Server) stopsTold(tries map[string]refusedTry) {
	s.scaler.actMu.Lock()
	defer s.scaler.actMu.Unlock()
	for machine, try := range tries {
		key := refusedKey{machine, true}
		if r, ok := s.scaler.refused[key]; ok && r.at.Equal(try.at) {
			r.told = true
			s.scaler.refused[key] = r
		}
	}
}

func (s *Server) setRefused(row api.ScalerAction, why scaler.Refusal) {
	if row.Action == "stop" && why.Reason != refusedNoHold {
		c := &s.scaler.holds
		c.mu.Lock()
		c.withdraw(row.MachineID) // an older request: this try got further, or found something against it
		c.mu.Unlock()
		if why.Reason != "" && !slices.Contains(refusedOnce, why.Reason) {
			s.stopTried(row.MachineID, holdWhy{why.Reason, why.Detail}, false)
		}
	}
	s.scaler.actMu.Lock()
	defer s.scaler.actMu.Unlock()
	key := refusedKey{row.MachineID, row.Action == "stop"}
	if why.Reason == "" {
		delete(s.scaler.refused, key)
		return
	}
	s.scaler.refused[key] = refusedTry{at: s.Now(), why: why}
	s.Log.Info("scaler", "action", row.Action, "machine_id", row.MachineID, "not_sent", why.Reason, "detail", why.Detail)
}

// refusedTries keeps the machines whose last try was refused out of in for a
// while, so that others get their turn. The daily limit counts anew
// each day: what it refused the day before is forgotten. It returns the refusals that stand.
func (s *Server) refusedTries(in *scaler.Input, now time.Time) map[refusedKey]refusedTry {
	s.scaler.actMu.Lock()
	defer s.scaler.actMu.Unlock()
	for key, r := range s.scaler.refused {
		age := now.Sub(r.at)
		if age < 0 && !r.at.After(s.Now()) {
			age = 0 // refused since the decision began: the clock was not set back
		}
		if age < 0 || age >= refusedKept || key.stop && !in.Settings.Stops || !key.stop && !in.Settings.Starts {
			delete(s.scaler.refused, key)
			continue
		}
		// As the detail it is why the last machine on can't be stopped.
		if (r.why.Reason == scaler.MaxUSD || r.why.Detail == scaler.MaxUSD) && !vmcost.DayStart(r.at, s.Zone).Equal(vmcost.DayStart(now, s.Zone)) {
			delete(s.scaler.refused, key)
			continue
		}
		if age >= refusedPause || slices.Contains(refusedOnce, r.why.Reason) {
			continue
		}
		for i := range in.Machines {
			if m := &in.Machines[i]; m.ID == key.machine {
				if key.stop {
					m.CantStop = r.why.Reason
				} else {
					m.CantStart = r.why.Reason
				}
			}
		}
	}
	return maps.Clone(s.scaler.refused)
}

// refusedNow is the refusals in refused that stand while their machine is tried
// again.
func refusedNow(refused map[refusedKey]refusedTry, tried []scaler.Action) (out []scaler.Refusal) {
	for _, a := range tried {
		if r, ok := refused[refusedKey{a.Machine, a.Stop}]; ok {
			r.why.Requires = a.Requires
			out = append(out, r.why)
		}
	}
	return out
}

// refusedDetail is the detail of the try that r repeats.
func refusedDetail(refused map[refusedKey]refusedTry, r scaler.Refusal) string {
	if t, ok := refused[refusedKey{r.Machine, r.Stop}]; ok && t.why.Reason == r.Reason {
		return t.why.Detail
	}
	return ""
}
