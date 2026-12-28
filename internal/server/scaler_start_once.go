package server

import (
	"context"
	"errors"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// Keep a confirmed start under observation if the VM stopped without
// deallocation, or its last power read was inconclusive.
func startPowerBlocked(a api.ScalerAction) bool {
	return a.Action == "start" && a.RequestID != "" && a.StartPower != "" && a.StartPower != string(vmRunning) && a.ConfirmedAt != nil
}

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
	// Never forget a refusal or a terminal failure while waiting for
	// a separate VM reading, even if the operation later disappears.
	state, code := store.StartUnknown, ""
	r.Power = ""
	var ended time.Time
	switch {
	case r.State == store.StartFailed:
		state, code = store.StartFailed, r.Error // a may be from before the answer
	case r.Operation != "":
		op, over, e := s.stopOperation(ctx, store.StopRequest{AzureID: r.AzureID, Operation: r.Operation})
		switch {
		case e != nil:
			code = powerCode(e)
			// As for a stop, a permanently inaccessible operation may
			// use positive evidence of the requested effect. An off
			// reading cannot disprove a delayed start.
			if code != azureForbidden && code != azureNotFound && code != azureInvalid {
				s.recordStartLook(ctx, r, state, code, ended)
				return
			}
		case op == azureOperationSucceeded:
			s.recordStartLook(ctx, r, store.StartSucceeded, "", over)
			return
		case op == azureOperationFailed:
			state, code, ended = store.StartFailed, "operation_failed", over
		default:
			s.recordStartLook(ctx, r, store.StartRunning, "", ended)
			return
		}
	}
	vm, e := s.actionVM(ctx, a)
	switch {
	case e != nil:
		r.Power = string(vmUnknown)
		r.ReadError = powerCode(e)
		if state != store.StartFailed {
			code = r.ReadError
		}
	case vm.Power == vmRunning:
		r.Power = string(vmRunning)
		if state != store.StartFailed {
			state, code = store.StartSucceeded, ""
		}
		s.observeRunning(ctx, a, vm, s.Now())
	case vm.Power == vmStarting:
		r.Power = string(vmStarting)
		if state != store.StartFailed {
			state = store.StartRunning
		}
	case vm.Power == vmDeallocated || vm.Power == vmStopped || vm.Power == vmStopping:
		r.Power = string(vm.Power)
	default:
		r.Power = string(vmUnknown)
	}
	s.recordStartLook(ctx, r, state, code, ended)
}

func (s *Server) recordStartLook(ctx context.Context, r store.StartRequest, state, code string, ended time.Time) {
	if err := s.Store.RecordStart(ctx, r, state, code, s.Now(), ended, false); err != nil && ctx.Err() == nil {
		s.Log.Warn("could not record start outcome", "machine_id", r.MachineID, "err", err)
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
	if err != nil || vm.Power != vmDeallocated {
		return errors.New("Azure must confirm that this VM is deallocated")
	}
	if !apply {
		return nil
	}
	r.Power = string(vm.Power)
	return st.RecordStart(ctx, r, store.StartFailed, "owner_confirmed_failed", now, ended, true)
}
