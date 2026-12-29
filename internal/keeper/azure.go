package keeper

import (
	"context"
	"errors"

	"github.com/agent-grid/agentsmith/internal/azurepower"
)

// The only file of this package that imports azurepower. What it may use of it
// is listed in the server's TestBurstOneWayOut: no start and no stop.

// What the cloud says of a machine that nothing is happening to.
const (
	cloudRunning     = string(azurepower.Running)
	cloudDeallocated = string(azurepower.Deallocated)
	cloudUnknown     = string(azurepower.Unknown)
	cloudStarting    = string(azurepower.Starting)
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

func (id AzureIdentity) config() azurepower.Config {
	return azurepower.Config{TenantID: id.TenantID, ClientID: id.ClientID, CertFile: id.CertFile, KeyFile: id.KeyFile}
}

func newCloud(id AzureIdentity) (cloud, error) {
	c, err := azurepower.New(id.config())
	return cloud{c}, err
}

// azureReader is all that the watch can ask Azure for. With this type a write, a
// start or a stop does not compile.
type azureReader interface {
	Read(ctx context.Context, vmID string) (azurepower.VM, error)
	Schedule(ctx context.Context, vmID string) (azurepower.Schedule, error)
}

// onlooker is the watch's own sign-in at Azure.
type onlooker struct{ client azureReader }

func newOnlooker(id AzureIdentity) (onlooker, error) {
	c, err := azurepower.New(id.config())
	return onlooker{c}, err
}

// see is the power state of a VM and its daily shutdown, "" when it has none that
// fits. With an error the power state is still there when Azure said it.
func (o onlooker) see(ctx context.Context, vmID string) (power, clock string, err error) {
	vm, err := o.client.Read(ctx, vmID)
	if err != nil {
		return "", "", err
	}
	s, err := o.client.Schedule(ctx, vmID)
	if none := (*azurepower.Error)(nil); errors.As(err, &none) && none.Code == azurepower.CodeNotFound {
		err = nil // the VM is there and has no schedule
	}
	if err == nil && s.Enabled {
		clock = s.Clock
	}
	return string(vm.Power), clock, err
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
