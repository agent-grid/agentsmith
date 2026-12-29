package keeper

import "github.com/agent-grid/agentsmith/internal/azurepower"

// The only file of this package that imports azurepower. What it may use of it
// is listed in the server's TestBurstOneWayOut: no start and no stop.

// What the cloud says of a machine that nothing is happening to.
const (
	cloudRunning     = string(azurepower.Running)
	cloudDeallocated = string(azurepower.Deallocated)
)

func validVMID(id string) bool { return azurepower.ValidVMID(id) }
