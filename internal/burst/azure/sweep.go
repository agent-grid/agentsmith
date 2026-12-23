package azure

import (
	"context"
	"encoding/json"
	"path"
	"slices"
	"strings"

	"github.com/agent-grid/agentsmith/internal/burst"
)

// partKinds in the order they can go: an address is held by its interface.
var partKinds = []struct{ path, version string }{
	{"/providers/Microsoft.Network/networkInterfaces", networkVersion},
	{"/providers/Microsoft.Network/publicIPAddresses", networkVersion},
	{"/providers/Microsoft.Compute/disks", diskVersion},
}

// partResource is a network interface, a public address or a disk.
type partResource struct {
	Name       string            `json:"name"`
	Tags       map[string]string `json:"tags"`
	ManagedBy  string            `json:"managedBy"` // a disk's VM
	Properties struct {
		VM        json.RawMessage `json:"virtualMachine"`  // an interface's VM
		Interface json.RawMessage `json:"ipConfiguration"` // an address's interface
	} `json:"properties"`
}

// inUse: Azure would refuse to delete it. It goes with its VM, or in a later
// sweep once what holds it is gone.
func (r partResource) inUse() bool {
	set := func(v json.RawMessage) bool { return len(v) > 0 && string(v) != "null" }
	return r.ManagedBy != "" || set(r.Properties.VM) || set(r.Properties.Interface)
}

// Sweep implements burst.Cloud. It deletes nothing unless it could read all
// three lists and the live rows. A part in use is left alone and named too:
// what holds it may never go.
func (p *Provider) Sweep(ctx context.Context, live func(context.Context) (map[string]bool, error)) ([]string, bool, error) {
	type leftover struct {
		vm, name, address string
		inUse             bool
	}
	var found []leftover
	for _, kind := range partKinds {
		parts, err := list[partResource](ctx, p, kind.path, kind.version)
		if err != nil {
			return nil, false, err
		}
		for _, part := range parts {
			if vm, ok := p.partOf(part); ok && validSegment(part.Name) {
				// Azure ignores case, and may change it.
				name := path.Base(kind.path) + "/" + strings.ToLower(part.Name)
				found = append(found, leftover{vm, name, p.url(p.cfg.groupPath()+kind.path+"/"+part.Name, kind.version), part.inUse()})
			}
		}
	}
	// Only now: a VM started while the lists were read has its row already.
	alive, err := live(ctx)
	if err != nil {
		return nil, false, unavailable
	}
	found = slices.DeleteFunc(found, func(l leftover) bool { return alive[l.vm] })
	left := make([]string, len(found))
	for i, l := range found {
		left[i] = l.name
	}
	var first *burst.CloudError
	for _, l := range found {
		if l.inUse {
			continue
		}
		if err := p.remove(ctx, l.address); err != nil {
			// A refused credential is the one the caller must hear of.
			if first == nil || err.Code == burst.CloudCredential {
				first = err
			}
			// The rest would get the same answer.
			if err.Code == burst.CloudCredential || err.Code == burst.CloudRateLimited || ctx.Err() != nil {
				break
			}
		}
	}
	if first != nil {
		return left, true, first
	}
	return left, true, nil
}

// partOf returns the name of the VM a part was made for. Its tags decide.
// Without them, or with ours but no usable VM tag, it is ours when its name
// is a VM's name, alone or with a hyphen after it, since Azure may put a
// suffix of its own at the end.
func (p *Provider) partOf(r partResource) (string, bool) {
	switch tag(r.Tags, tagBurst) {
	case "":
	case p.cfg.InstallID:
		vm := burst.VMName(p.cfg.InstallID, tag(r.Tags, tagVM))
		if _, ok := p.owned(vm); ok {
			return vm, true
		}
	default:
		return "", false
	}
	name := strings.ToLower(r.Name)
	n := len(burst.VMName(p.cfg.InstallID, burst.NewRowID()))
	if len(name) < n || (len(name) > n && name[n] != '-') {
		return "", false
	}
	_, ok := p.owned(name[:n])
	return name[:n], ok
}
