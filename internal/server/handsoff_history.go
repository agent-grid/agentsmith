package server

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

func (c *cli) historyClient(cfg api.ScalerAzure) (machinePower, error) {
	newPower := c.historyPower
	if newPower == nil {
		newPower = newMachinePower
	}
	return newPower(cfg)
}

func (c *cli) readHistoryVM(ctx context.Context, cfg api.ScalerAzure, vm string) (string, string, error) {
	client, err := c.historyClient(cfg)
	if err != nil {
		return "", "", err
	}
	got, err := client.Read(ctx, vm)
	return got.UniqueID, string(got.Power), err
}

func (c *cli) verifyHistory(ctx context.Context, st *store.Store, out *json.Encoder, apply bool) error {
	var v store.HistoryVerification
	raw, err := c.readSecretStdin(1 << 20)
	if err != nil || inventoryObject(raw, map[string]any{
		"version": &v.Version, "machine_id": &v.MachineID, "azure_id": &v.AzureID, "vm_id": &v.VMID,
		"verified_by": &v.VerifiedBy, "evidence": &v.Evidence, "all_requests_resolved": &v.AllRequestsResolved,
		"other_writers": &v.OtherWriters, "quiet_until": &v.QuietUntil, "activity_read_at": &v.ActivityReadAt,
	}) != nil {
		return inventoryFailure(out, "final", store.HandsOffStatus{}, badInventory)
	}
	r, err := st.VerifyHistory(ctx, v, apply, c.clockNow, c.readHistoryVM)
	if err != nil {
		return inventoryFailure(out, "final", r, err)
	}
	if !apply {
		return printInventory(out, "preview", "preview", r, 0, nil)
	}
	return printInventory(out, "commit", r.Outcome, r, 0, nil)
}

func blockHistory(p *store.Protection, reason string) {
	p.State, p.BlockedBy, p.HistoryMissing = "blocked", "history_unverified", reason
}

// A status from the database is provisional. Spend at most four seconds
// across all VM reads, leaving the rest for a last transactional read.
// Never hold the write lock while contacting Azure.
func (c *cli) liveReceipt(ctx context.Context, st *store.Store, r store.HandsOffStatus, targets []store.ExclusionResult) (store.HandsOffStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	reads, stop := context.WithDeadline(ctx, deadline.Add(-time.Second))
	defer stop()
	checked := map[string]store.Protection{}
	// Use the same sign-in for the whole batch. Never spend the limited
	// time authenticating once per machine.
	var client machinePower
	for _, p := range r.Status {
		if p.State != "protected_clear" || targets != nil && !slices.ContainsFunc(targets, func(a store.ExclusionResult) bool {
			return a.ExclusionID == p.ExclusionID && a.MachineID == p.MachineID && a.AzureID == p.AzureID
		}) {
			continue
		}
		if reads.Err() != nil {
			break
		}
		if client == nil {
			var err error
			client, err = c.historyClient(r.HistoryConfig)
			if err != nil {
				break
			}
		}
		vm, err := client.Read(reads, p.AzureID)
		switch {
		case err != nil || reads.Err() != nil:
			blockHistory(&p, "VM identity or power could not be read. Retry show.")
		case !strings.EqualFold(vm.UniqueID, p.VerifiedVM):
			blockHistory(&p, "VM identity missing or changed. Check the instance and verify its history again.")
		default:
			p.ObservedPower = string(vm.Power)
			switch p.ObservedPower {
			case "running", "stopped", "deallocated":
				if p.ExpectedPower != "" && p.ObservedPower != p.ExpectedPower {
					blockHistory(&p, "Power does not match the requested state. Check the VM and repeat show.")
				}
			default:
				blockHistory(&p, "Power is unknown or changing. Wait for a stable reading and repeat show.")
			}
		}
		checked[p.ExclusionID] = p
	}
	if len(checked) == 0 {
		for i := range r.Status {
			if r.Status[i].State == "protected_clear" {
				blockHistory(&r.Status[i], "No current VM reading. Repeat show.")
			}
		}
		return r, nil
	}
	last, err := st.ReadHandsOff(ctx)
	if err != nil || ctx.Err() != nil {
		return store.HandsOffStatus{}, errors.New("final read failed, check handsoff show")
	}
	if r.Version != last.Version || r.HistoryConfig != last.HistoryConfig {
		return store.HandsOffStatus{}, store.ErrHandsOffVersion
	}
	for i := range last.Status {
		p := &last.Status[i]
		if p.State != "protected_clear" {
			continue
		}
		prior, ok := checked[p.ExclusionID]
		if !ok || prior.MachineID != p.MachineID || prior.AzureID != p.AzureID || prior.VerifiedVM != p.VerifiedVM || prior.RegisteredAt != p.RegisteredAt || prior.VerifiedAt != p.VerifiedAt || prior.ExpectedPower != p.ExpectedPower {
			blockHistory(p, "No matching current VM reading. Repeat show.")
			continue
		}
		p.State, p.BlockedBy, p.HistoryMissing, p.ObservedPower = prior.State, prior.BlockedBy, prior.HistoryMissing, prior.ObservedPower
	}
	last.Affected, last.CommittedVersion, last.Outcome = r.Affected, r.CommittedVersion, r.Outcome
	return last, nil
}
