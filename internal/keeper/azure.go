package keeper

import (
	"context"

	"github.com/agent-grid/agentsmith/internal/azurepower"
)

// The only file of this package that imports azurepower. What it may use of it
// is listed in the server's TestBurstOneWayOut: no start and no stop.

// What the cloud says of a machine that nothing is happening to.
const (
	cloudRunning     = string(azurepower.Running)
	cloudDeallocated = string(azurepower.Deallocated)
	cloudUnknown     = string(azurepower.Unknown)
)

func validVMID(id string) bool { return azurepower.ValidVMID(id) }

// azurePower is all that the keeper can ask Azure for: with this type a power
// request does not compile.
type azurePower interface {
	Read(ctx context.Context, vmID string) (azurepower.VM, error)
	VaultToken(ctx context.Context, refused string) (string, error)
	ManagementToken(ctx context.Context, refused string) (string, error)
}

// cloud is the keeper's own sign-in at Azure.
type cloud struct{ client azurePower }

func newCloud(id AzureIdentity) (cloud, error) {
	c, err := azurepower.New(azurepower.Config{TenantID: id.TenantID, ClientID: id.ClientID, CertFile: id.CertFile, KeyFile: id.KeyFile})
	return cloud{c}, err
}

func (c cloud) power(ctx context.Context, vmID string) (string, error) {
	vm, err := c.client.Read(ctx, vmID)
	return string(vm.Power), err
}

func (c cloud) managementToken(ctx context.Context, refused string) (string, error) {
	return c.client.ManagementToken(ctx, refused)
}

const managementURL = azurepower.ManagementURL

func scheduleURL(vmID string) string { return azurepower.ScheduleURL(vmID) }

// shutdownClock is the time of day at which Azure turns the VM off, "HHMM" in
// UTC. ok is false when it does not do that every day.
func shutdownClock(vmID string, body []byte) (clock string, ok bool, err error) {
	s, err := azurepower.ParseSchedule(vmID, body)
	return s.Clock, s.Enabled && s.Clock != "", err
}

func (c cloud) vaultToken(ctx context.Context, refused string) (string, error) {
	return c.client.VaultToken(ctx, refused)
}
