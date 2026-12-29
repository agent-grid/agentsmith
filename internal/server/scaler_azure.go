package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/azurepower"
)

// What the scaler needs of Azure, and the gates before it may act (SPEC.md
// §3.10).

// The only file of this package that imports azurepower.
type (
	azureVM         = azurepower.VM
	azureError      = azurepower.Error
	azurePowerState = azurepower.Power
	azureStop       = azurepower.StopAnswer
	azureOperation  = azurepower.OperationState
	azureSchedule   = azurepower.Schedule
)

const (
	vmRunning     = azurepower.Running
	vmStarting    = azurepower.Starting
	vmStopping    = azurepower.Stopping
	vmDeallocated = azurepower.Deallocated
	vmStopped     = azurepower.Stopped
	vmUnknown     = azurepower.Unknown

	azureOperationSucceeded = azurepower.OperationSucceeded
	azureOperationFailed    = azurepower.OperationFailed
	azureOperationOpen      = azurepower.OperationOpen

	azureCredential  = azurepower.CodeCredential
	azureForbidden   = azurepower.CodeForbidden
	azureNotFound    = azurepower.CodeNotFound
	azureInvalid     = azurepower.CodeInvalid
	azureUnavailable = azurepower.CodeUnavailable
	azureRateLimited = azurepower.CodeRateLimited
	azureLocked      = azurepower.CodeLocked
)

// machinePower reads, starts and deallocates one VM, named by its full resource
// id. A nil error of Start means accepted, not done: Read says when it is. It
// calls dispatched synchronously once at the first management POST, never for
// sign-in or a failure before that POST. DeallocateOnce sends at most one
// request, after look said yes; Operation says what became of it. Schedule only
// reads when Azure itself turns the VM off.
type machinePower interface {
	Read(ctx context.Context, vmID string) (azureVM, error)
	Schedule(ctx context.Context, vmID string) (azureSchedule, error)
	Start(ctx context.Context, vmID string, dispatched func()) error
	StartOnce(ctx context.Context, vmID, requestID string, look func() bool) azureStop
	DeallocateOnce(ctx context.Context, vmID, requestID string, look func() bool) azureStop
	Operation(ctx context.Context, vmID, ref string) (azureOperation, time.Time, error)
	CertStarts() time.Time
	CertExpires() time.Time
}

// powerCode is the code of a failed call, never its text.
func powerCode(err error) string {
	var e *azureError
	if errors.As(err, &e) {
		return e.Code
	}
	return azureUnavailable
}

func newMachinePower(cfg api.ScalerAzure) (machinePower, error) {
	c, err := azurepower.New(azurepower.Config{TenantID: cfg.TenantID, ClientID: cfg.ClientID, CertFile: cfg.CertFile, KeyFile: cfg.KeyFile})
	if err != nil {
		return nil, err
	}
	return c, nil
}

// sharedPower is the client that every caller shares. Once Azure refuses its
// sign-in to any call it is let go, so the next caller reads the files again:
// the certificate may have been replaced at the same paths. The one who was
// refused does not try again by itself. A start is only called behind the guard,
// in sendAction, which reports its answer to signIn itself.
type sharedPower struct {
	machinePower
	state *scalerState
}

// signIn takes the error of a call that p made.
func (c *scalerState) signIn(p machinePower, err error) {
	worked := err == nil || powerCode(err) == ""
	if !worked && powerCode(err) != azureCredential {
		return
	}
	c.powerMu.Lock()
	defer c.powerMu.Unlock()
	switch {
	case c.power != p: // a newer one is there already
	case worked:
		c.answered = true
	default:
		c.power = nil
	}
}

// azureAnswered: a call that the client in use made has worked, which proves its
// sign-in.
func (c *scalerState) azureAnswered() bool {
	c.powerMu.Lock()
	defer c.powerMu.Unlock()
	return c.power != nil && c.answered
}

func (p *sharedPower) Read(ctx context.Context, vmID string) (azureVM, error) {
	vm, err := p.machinePower.Read(ctx, vmID)
	p.state.signIn(p, err)
	return vm, err
}

func (p *sharedPower) Schedule(ctx context.Context, vmID string) (azureSchedule, error) {
	schedule, err := p.machinePower.Schedule(ctx, vmID)
	p.state.signIn(p, err)
	return schedule, err
}

func (p *sharedPower) Operation(ctx context.Context, vmID, ref string) (azureOperation, time.Time, error) {
	state, ended, err := p.machinePower.Operation(ctx, vmID, ref)
	p.state.signIn(p, err)
	return state, ended, err
}

func (p *sharedPower) DeallocateOnce(ctx context.Context, vmID, requestID string, look func() bool) azureStop {
	answer := p.machinePower.DeallocateOnce(ctx, vmID, requestID, look)
	p.state.signIn(p, &azureError{Code: answer.Code})
	return answer
}

// renew reads the files again when the certificate in use ends soon: a new one
// counts from when it lies there, not from when the old one is refused. Files
// that can't be used now change nothing. Under powerMu.
func (c *scalerState) renew(now time.Time) {
	c.renewErr = nil
	ends := c.power.CertExpires()
	if ends.Sub(now) >= scalerCertEnds {
		return
	}
	fresh, err := c.newPower(c.powerFor)
	switch {
	case err != nil:
		c.renewErr = err
	case !fresh.CertExpires().After(ends): // still the one in use, or an older one
	case fresh.CertStarts().After(now):
		c.renewErr = errors.New("the new certificate is not valid before " + fresh.CertStarts().UTC().Format("2006-01-02 15:04") + " UTC")
	default:
		c.power, c.answered = &sharedPower{fresh, c}, false
	}
}

// renewFault is why the files can't replace a certificate that ends soon.
func (c *scalerState) renewFault() error {
	c.powerMu.Lock()
	defer c.powerMu.Unlock()
	return c.renewErr
}

// azurePower is the client for cfg, kept while cfg stays the same and Azure
// accepts it (sharedPower), until a new certificate replaces one that ends soon.
func (c *scalerState) azurePower(cfg api.ScalerAzure, now time.Time) (machinePower, error) {
	c.powerMu.Lock()
	defer c.powerMu.Unlock()
	if c.power != nil && c.powerFor == cfg {
		c.renew(now)
		return c.power, nil
	}
	if cfg.TenantID == "" || cfg.ClientID == "" || cfg.CertFile == "" || cfg.KeyFile == "" {
		return nil, errors.New("tenant_id, client_id, cert_file and key_file must be set")
	}
	p, err := c.newPower(cfg)
	if err != nil {
		return nil, err
	}
	c.power, c.powerFor, c.renewErr, c.answered = &sharedPower{p, c}, cfg, nil, false
	return c.power, nil
}

// azureCall bounds one call: a slow Azure ends no more than that.
const azureCall = 20 * time.Second

func (c *scalerState) readVM(ctx context.Context, p machinePower, id string) (azureVM, error) {
	ctx, cancel := context.WithTimeout(ctx, azureCall)
	defer cancel()
	return p.Read(ctx, id)
}

// tagged: vm carries tag, "name" or "name=value". Azure's tag names have no case.
func tagged(vm azureVM, tag string) bool {
	name, value, exact := strings.Cut(tag, "=")
	for k, v := range vm.Tags {
		if name != "" && strings.EqualFold(k, name) && (!exact || v == value) {
			return true
		}
	}
	return false
}

// scalerCredential is what GitHub is read with right before an action. Never a
// person's login: such an answer depends on what that person may see.
func (s *Server) scalerCredential(ctx context.Context) (pollCredential, bool, error) {
	cred, err := s.pollingCredential(ctx)
	return cred, cred.Source == api.SourceAppToken && cred.usable(), err
}

// scalerGates is why next may not act, a conflictError, or nil.
func (s *Server) scalerGates(ctx context.Context, next api.ScalerSettings) error {
	no := func(code, format string, args ...any) error {
		return &conflictError{"scaler_" + code, fmt.Sprintf(format, args...)}
	}
	if len(next.Machines) == 0 {
		return no("no_machines", "No machines are listed.")
	}
	if next.Tag == "" {
		return no("no_tag", "No tag is set. A machine without the tag is never started or stopped.")
	}
	limit, err := s.Store.VMLimit(ctx)
	if err != nil {
		return err
	}
	if limit.USDPerDay <= 0 {
		return no("no_limit", "No daily limit is set.")
	}
	cred, ok, err := s.scalerCredential(ctx)
	if err != nil {
		return err
	}
	if !ok {
		if cred.Source == api.SourceAppToken {
			return no("github", "GitHub can't be read with the App token now.")
		}
		return no("github_login", "GitHub is read with a personal login or token. Set up the GitHub App token source first.")
	}
	if _, err := s.Store.JobLabelSets(ctx, s.Now().Add(-scalerHistory)); err != nil {
		s.Log.Warn("scaler gate: the job history can't be read", "err", err)
		return no("history", "The job history can't be read.")
	}
	power, err := s.scaler.azurePower(next.Azure, s.Now())
	if err != nil {
		return no("azure", "Azure is not set up: %s.", strings.TrimPrefix(err.Error(), "azurepower: ")) // names the field, never its contents
	}
	rows, err := s.Store.ListMachines(ctx)
	if err != nil {
		return err
	}
	names := map[string]string{}
	for _, r := range rows {
		names[r.ID] = r.DisplayName
	}
	aside, err := s.setAside(ctx, next.Machines) // once given back, its start checks it
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	type answer struct {
		i  int
		no error
	}
	answers := make(chan answer, len(next.Machines))
	room := make(chan struct{}, 4) // calls at once
	for i, m := range next.Machines {
		go func() {
			room <- struct{}{}
			defer func() { <-room }()
			if m.AzureID == "" {
				answers <- answer{i, no("azure_id", "%s has no Azure id.", names[m.MachineID])}
				return
			}
			vm, err := s.scaler.readVM(ctx, power, m.AzureID)
			switch {
			case err != nil:
				answers <- answer{i, no("azure_read", "Azure can't read %s: %s.", names[m.MachineID], powerCode(err))}
			case vm.Power == vmUnknown:
				answers <- answer{i, no("azure_read", "Azure does not say whether %s is on.", names[m.MachineID])}
			case next.StartEnabled && next.GuardLeadS > 0 && !aside[m.MachineID]:
				if why, detail := s.newStartGuard(power, m.AzureID, next).check(ctx); why != "" {
					words := guardWords[why]
					if detail != "" {
						words += " (" + detail + ")"
					}
					answers <- answer{i, no("guard", "%s can't be started: %s.", names[m.MachineID], words)}
					return
				}
				answers <- answer{i, nil}
			default:
				answers <- answer{i, nil}
			}
		}()
	}
	first := answer{i: len(next.Machines)}
	for range next.Machines {
		if a := <-answers; a.no != nil && a.i < first.i {
			first = a
		}
	}
	return first.no
}

// validVMID: id is the resource id of one VM that Azure can be asked about.
func validVMID(id string) bool { return azurepower.ValidVMID(id) }
