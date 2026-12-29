package server

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// A stop is one request to Azure, never two (SPEC.md §3.10 "One request per
// stop"): a second one that comes late could turn off a machine that is on
// again and has a job.

// stopRecord bounds what is written down after the request: that it was sent is
// saved already, so a server that is going down still keeps the answer.
const stopRecord = 5 * time.Second

// sendStop sends the one request of a stop. look is the last look: it checks
// everything once more and, in its last transaction, uses up the permit and
// saves that the stop may have been sent (store.SendScalerAction). It runs after
// the sign-in, right before the request. another barrier belongs in it, before
// that transaction.
//
// again: GitHub's answer got too old before anything was written.
func (s *Server) sendStop(ctx context.Context, power machinePower, row *api.ScalerAction, hold int64, size string,
	look func() (sent bool, readAt time.Time, why scaler.Refusal, err error)) (why scaler.Refusal, again bool, err error) {
	request, err := s.Store.PermitStop(ctx, row.MachineID, row.AzureID, hold, s.Now())
	if errors.Is(err, store.ErrHandsOff) || errors.Is(err, store.ErrHandsOffRead) {
		return scaler.Refusal{Reason: scaler.HandsOff}, false, nil
	}
	if err != nil {
		return why, false, err
	}
	row.RequestID = request.ID
	var looked, sent bool
	var called time.Time
	answer := power.DeallocateOnce(ctx, row.AzureID, request.ID, func() bool {
		looked = true
		var readAt time.Time
		if sent, readAt, why, err = look(); err != nil || why.Reason != "" || !sent {
			return false
		}
		if s.scaler.written != nil {
			s.scaler.written()
		}
		if age := s.Now().Sub(readAt); age < 0 || age > scalerSendAge { // writing the row took too long
			why = scaler.Refusal{Reason: refusedGitHub, Detail: "slow"}
			return false
		}
		s.Log.Info("scaler", "row", row.ID, "action", row.Action, "machine_id", row.MachineID, "stage", row.Stage, "request", request.ID,
			"idle_since", row.IdleSince, "due_at", row.DueAt, "decided_at", row.At, "sent_at", *row.SentAt)
		called = s.Now()
		return true
	})
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopRecord)
	defer cancel()
	if !looked || err == nil && why.Reason == "" && sent && !answer.Sent {
		why = scaler.Refusal{Reason: refusedAzure, Detail: answer.Code} // no sign-in, or no connection
	}
	switch {
	case !answer.Sent && row.ID == 0: // nothing was written either
		reason := why.Reason
		if err != nil {
			reason = refusedInternal
		} else if reason == "" {
			reason, again = refusedGitHub, true
		}
		won, e := s.Store.AbortStop(ctx, request.ID, s.Now(), store.StopBySender, reason)
		if err = errors.Join(err, e); err == nil && !won {
			err = store.ErrStopOpen
		}
		return why, again, err
	case !answer.Sent: // the permit is used up, and only this call knows that nothing went out
		err = errors.Join(err, s.Store.CancelUnsentStop(ctx, s.Now(), request.ID, why.Reason, why.Detail))
		*row = api.ScalerAction{MachineID: row.MachineID, Action: row.Action, At: row.At, AzureID: row.AzureID}
		return why, false, err
	}
	if e := s.Store.ObserveCall(ctx, row.ID, called, size, store.ScalerTrigger{}); e != nil {
		s.Log.Warn("could not record the first power call", "row", row.ID, "err", e)
	}
	if answer.Code != "" {
		s.Log.Warn("scaler", "row", row.ID, "action", row.Action, "machine_id", row.MachineID, "error", answer.Code, "definite", answer.Refused)
	}
	switch {
	case answer.Refused:
		s.stopTried(row.MachineID, holdWhy{refusedAzure, answer.Code}, true)
		err = s.Store.RefuseStop(ctx, request.ID, s.Now(), answer.Code)
	case answer.Code != "":
		err = s.Store.SetScalerActionError(ctx, row.ID, answer.Code)
	case answer.Operation != "":
		err = s.Store.SetStopOperation(ctx, request.ID, answer.Operation)
	}
	if err != nil { // it stays open, and is followed by the machine's power
		s.Log.Warn("could not store what Azure said to a stop", "row", row.ID, "err", err)
	}
	return scaler.Refusal{}, false, nil
}

// followStop asks Azure what became of a stop that may have been sent. Only
// Azure's word ends it: the machine is off or gone, or the operation is over.
// A machine that still runs proves nothing, however long it does: the request
// can come late. It is never sent again.
func (s *Server) followStop(ctx context.Context, row api.ScalerAction) {
	warn := func(what string, err error) {
		if err != nil && ctx.Err() == nil {
			s.Log.Warn(what, "row", row.ID, "err", err)
		}
	}
	request, err := s.Store.StopOfAction(ctx, row.ID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) { // none: sent before schema v42
		warn("could not read the request of a stop", err)
		return
	}
	var operation azureOperation
	var over time.Time
	if request.Operation != "" {
		operation, over, err = s.stopOperation(ctx, request)
		if err != nil && !slices.Contains([]string{azureForbidden, azureNotFound, azureInvalid}, powerCode(err)) {
			operation = azureOperationOpen // not readable just now: it may still run
		}
		// Without the right to read it, or with its record gone, the machine's
		// power says enough.
	}
	vm, err := s.actionVM(ctx, row)
	if ctx.Err() != nil {
		return
	}
	missing := err != nil && powerCode(err) == azureNotFound
	if s.vmGone(row.ID, missing) {
		if err := s.Store.EndScalerAction(ctx, row.ID, s.Now(), scaler.EndGone, azureNotFound, true); err != nil {
			warn("could not end a stop", err)
			return
		}
		s.vmGone(row.ID, false)
		s.Log.Warn("scaler", "row", row.ID, "action", row.Action, "machine_id", row.MachineID, "ended", scaler.EndGone)
		return
	}
	if err != nil {
		warn("could not store why a stop is not confirmed", s.Store.SetScalerActionError(ctx, row.ID, powerCode(err)))
		return
	}
	now := s.Now()
	if !over.IsZero() {
		warn("could not store when a stop was over", s.Store.SetStopOperationEnd(ctx, request.ID, over))
	}
	switch {
	case operation == azureOperationSucceeded, operation != azureOperationOpen && vm.Power == vmDeallocated:
		if operation == azureOperationSucceeded && vm.Power != vmDeallocated && over.After(*row.SentAt) && over.Before(now) {
			now = over // on again since, by someone else
		}
		first, unmarked, err := s.Store.ConfirmScalerAction(ctx, row, now)
		if err != nil || !first {
			warn("could not record that a machine was stopped", err)
			return
		}
		if unmarked != nil {
			s.Log.Warn("could not mark a machine as stopped on purpose", "machine_id", row.MachineID, "err", unmarked)
		}
		s.Log.Info("scaler", "row", row.ID, "action", row.Action, "machine_id", row.MachineID, "stage", store.ScalerConfirmed,
			"decided_at", row.At, "sent_at", *row.SentAt, "confirmed_at", now)
	case operation == azureOperationFailed:
		s.stopTried(row.MachineID, holdWhy{refusedAzure, store.StopOperationFailed}, true)
		if err := s.Store.RefuseStop(ctx, request.ID, now, store.StopOperationFailed); err != nil {
			warn("could not end a stop", err)
			return
		}
		s.Log.Warn("scaler", "row", row.ID, "action", row.Action, "machine_id", row.MachineID, "ended", scaler.EndFailed, "why", store.StopOperationFailed)
	case vm.Power == vmStopping:
		if row.Stage != store.ScalerStopping { // clears the error too
			warn("could not store that a machine is on its way", s.Store.SetScalerActionStage(ctx, row.ID, store.ScalerStopping))
		} else if row.Error != "" {
			warn("could not clear the error of a stop", s.Store.SetScalerActionError(ctx, row.ID, ""))
		}
	case row.Error == azureCredential: // Azure can be read again
		warn("could not clear the error of a stop", s.Store.SetScalerActionError(ctx, row.ID, ""))
	}
}

func (s *Server) stopOperation(ctx context.Context, r store.StopRequest) (state azureOperation, ended time.Time, err error) {
	set, err := s.Store.ScalerSettings(ctx)
	if err != nil {
		return "", ended, err
	}
	power, err := s.scaler.azurePower(set.Azure, s.Now())
	if err != nil {
		return "", ended, err
	}
	ctx, cancel := context.WithTimeout(ctx, azureCall)
	defer cancel()
	return power.Operation(ctx, r.AzureID, r.Operation)
}
