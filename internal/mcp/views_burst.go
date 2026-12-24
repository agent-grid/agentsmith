package mcp

import "github.com/agent-grid/agentsmith/internal/api"

// BurstStatus is burst_status's result: the dashboard's, with names cleaned.
type BurstStatus struct {
	api.BurstStatus
	Truncated bool `json:"truncated,omitempty"` // vms was cut to fit 64 KiB; states counts them all
}

// Cut implements Pager.
func (b *BurstStatus) Cut() bool { return cutTail(&b.VMs, &b.Truncated) }

func burstPoolProps(more map[string]Schema) map[string]Schema {
	out := map[string]Schema{"org": Untrusted("GitHub organization."), "group": Untrusted("Runner group."), "labels": Arr(Untrusted(""), "What its runners carry.")}
	for k, v := range more {
		out[k] = v
	}
	return out
}

// BurstStatusSchema is burst_status's outputSchema.
var BurstStatusSchema = Obj(map[string]Schema{
	"as_of": asOfSchema, "truncated": Bool("vms was cut to fit 64 KiB; states counts them all."),
	"mode": Enum("off, dry_run (it only shows what it would start) or on.", api.BurstOff, api.BurstDryRun, api.BurstOn),
	"blocked": Arr(Enum("", api.BurstBlockedUnavailable, api.BurstBlockedAzureUnset, api.BurstBlockedAzureSecret, api.BurstBlockedGitHubToken, api.BurstBlockedSyncStale, api.BurstBlockedNoPools, api.BurstBlockedClients),
		"Every reason why no VM can start for any pool. unavailable: this version or server can't make VMs at all. sync_stale: what waits is not known. clients_failed: the server's log says why."),
	"pause": Obj(map[string]Schema{
		"since": timeS(""), "reason": Enum("failures: three in a row of pool. delete_all: the admin deleted every VM.", "failures", "quota", "credential", "delete_all"),
		"pool": Obj(burstPoolProps(nil), "org", "group", "labels"),
	}, "since", "reason"),
	"states": Schema{"type": "object", "additionalProperties": Schema{"type": "integer"}, "description": "VMs by state; a state without any is absent."},
	"vms": Arr(Obj(burstPoolProps(map[string]Schema{
		"name": Str("Also its runner's name."), "state": Enum("", "planned", "creating", "booting", "idle", "busy", "deleting"),
		"repo":        Untrusted("Whose waiting job it was started for; it can run another's."),
		"state_since": timeS(""), "created_at": timeS(""), "expires_at": timeS("It is deleted then, even while busy."),
		"end_reason": Str("Why it goes: a fixed code."),
	}), "org", "group", "labels", "name", "state", "repo", "state_since", "created_at", "expires_at"), "Not deleted, oldest first."),
	"pools": Arr(Obj(burstPoolProps(map[string]Schema{
		"reason": Enum("The first limit its next VM would meet; absent when none. backoff: it waits after a failure.",
			api.BurstReasonPaused, api.BurstReasonOff, api.BurstReasonBackoff, api.BurstReasonHoursCap, api.BurstReasonSpendCap, api.BurstReasonMaxVMs),
	}), "org", "group", "labels"), ""),
	"queue_read_at": timeS("When the waiting jobs were last read from GitHub. Absent before the first read."),
	"queue_age_s":   Int("How long ago that was, in seconds. Over 90, blocked has sync_stale and no VM starts."),
	"last_list":     Obj(map[string]Schema{"at": timeS(""), "vms": Int("VMs of this installation that the cloud named, also those that vms lacks; the reaper deletes those.")}, "at", "vms"),
	"day": Obj(map[string]Schema{
		"vm_hours": Num("The last 24 hours, as the daily cap counts them, rounded up to 0.01."),
		"usd":      Num("An estimate at each VM's own price, not a bill; absent when a price is not known."),
	}, "vm_hours"),
}, "as_of", "mode", "blocked", "states", "vms", "pools", "day")
