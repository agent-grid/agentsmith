package server

import (
	"context"
	"errors"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// The transaction preceding the POST is sufficient to survive a lost reply.
// On restart followStart only reads. It never re-enters the send path.
func (s *Server) startAnswer(ctx context.Context, a api.ScalerAction, reply azureStop) {
	record, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopRecord)
	defer cancel()
	r := store.StartRequest{RequestID: a.RequestID, State: store.StartSending, Operation: reply.Operation}
	state := store.StartUnknown
	if !reply.Sent || reply.Refused {
		state = store.StartFailed
		if !reply.Sent {
			state = store.StartUnsent
		}
		if reply.Code == "" {
			reply.Code = "check_expired"
		}
	}
	if err := s.Store.RecordStart(record, r, state, reply.Code, s.Now(), time.Time{}, false); err != nil {
		s.Log.Warn("could not save start reply", "row", a.ID, "err", err)
	}
}

func (s *Server) followStart(ctx context.Context, a api.ScalerAction) {
	r, err := s.Store.PendingStart(ctx, a.RequestID)
	if err != nil {
		return
	}
	state, code := store.StartUnknown, a.Error
	var ended time.Time
	if r.Operation != "" {
		op, over, e := s.stopOperation(ctx, store.StopRequest{AzureID: r.AzureID, Operation: r.Operation})
		switch {
		case e != nil:
			code = powerCode(e)
		case op == azureOperationSucceeded:
			state, code, ended = store.StartSucceeded, "", over
		case op == azureOperationFailed:
			state, code, ended = store.StartFailed, "operation_failed", over
		case op == azureOperationOpen:
			state, code = store.StartRunning, ""
		}
	} else {
		// A power transition may prove the requested effect. A negative
		// observation alone cannot disprove a delayed POST.
		vm, e := s.actionVM(ctx, a)
		switch {
		case e != nil:
			code = powerCode(e)
		case vm.Power == vmRunning:
			state, code = store.StartSucceeded, ""
			s.observeRunning(ctx, a, vm, s.Now())
		case vm.Power == vmStarting:
			state, code = store.StartRunning, ""
		}
	}
	if err := s.Store.RecordStart(ctx, r, state, code, s.Now(), ended, false); err != nil && ctx.Err() == nil {
		s.Log.Warn("could not record start outcome", "row", a.ID, "err", err)
	}
}

// settleStart never sends power requests. A saved operation must be readable
// and failed. Without a reference the owner checks the request in Azure.
func settleStart(ctx context.Context, st *store.Store, power machinePower, id string, now time.Time, apply bool) error {
	r, err := st.PendingStart(ctx, id)
	if err != nil {
		return errors.New("no such unresolved start")
	}
	if r.State == store.StartSending || now.Sub(store.Time(r.SentAt)) < store.StartWarning {
		return errors.New("wait for the unresolved start warning")
	}
	ctx, cancel := context.WithTimeout(ctx, azureCall)
	defer cancel()
	var ended time.Time
	if r.Operation != "" {
		op, at, err := power.Operation(ctx, r.AzureID, r.Operation)
		if err != nil || op != azureOperationFailed {
			return errors.New("Azure has not confirmed that this operation failed")
		}
		ended = at
	}
	vm, err := power.Read(ctx, r.AzureID)
	if err != nil || vm.Power != vmDeallocated && vm.Power != vmStopped {
		return errors.New("Azure must confirm that this VM is off")
	}
	if !apply {
		return nil
	}
	return st.RecordStart(ctx, r, store.StartFailed, "owner_confirmed_failed", now, ended, true)
}
