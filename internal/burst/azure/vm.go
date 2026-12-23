package azure

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/agent-grid/agentsmith/internal/burst"
)

const (
	kindVMs = "/providers/Microsoft.Compute/virtualMachines"

	tagBurst   = "agentsmith-burst"
	tagVM      = "agentsmith-vm"
	tagExpires = "agentsmith-expires"

	// maxCustomData is Azure's limit, before base64.
	maxCustomData = 65535
	// adminUser has to exist. Nobody can sign in as it (publicKey).
	adminUser = "asbadmin"
)

type vmResource struct {
	Name       string            `json:"name"`
	Tags       map[string]string `json:"tags"`
	Properties struct {
		State string `json:"provisioningState"`
	} `json:"properties"`
}

// owned returns the row id of a VM of this installation.
func (p *Provider) owned(name string) (string, bool) {
	return burst.ParseVMName(p.cfg.InstallID, name)
}

func (p *Provider) vmURL(name string) string {
	return p.url(p.cfg.groupPath()+kindVMs+"/"+name, computeVersion)
}

// Create implements burst.Cloud. The network interface and its address are
// part of the one request, and go when the VM does.
// https://learn.microsoft.com/en-us/rest/api/compute/virtual-machines/create-or-update?view=rest-compute-2025-04-01
func (p *Provider) Create(ctx context.Context, vm burst.VMSpec) error {
	row, ok := p.owned(vm.Name)
	if !ok || vm.Expires.IsZero() || vm.JITConfig.Reveal() == "" {
		return refused
	}
	expires := vm.Expires.UTC().Format(time.RFC3339)
	// The end time comes first, so that a tool that logs the start of data it
	// does not know does not log the secret.
	custom, err := json.Marshal(struct {
		Expires   string `json:"expires"`
		JITConfig string `json:"jit_config"`
	}{expires, vm.JITConfig.Reveal()})
	if err != nil || len(custom) > maxCustomData {
		return refused
	}
	key, err := publicKey()
	if err != nil {
		return refused
	}
	type m = map[string]any
	tags := m{tagBurst: p.cfg.InstallID, tagVM: row, tagExpires: expires}
	address := m{
		"name": vm.Name + "-ip",
		"tags": tags,
		"sku":  m{"name": "Standard", "tier": "Regional"},
		"properties": m{
			"deleteOption":             "Delete",
			"publicIPAllocationMethod": "Static", // the only one Standard has
		},
	}
	nic := m{
		"name": vm.Name + "-nic",
		"tags": tags,
		"properties": m{
			"primary":      true,
			"deleteOption": "Delete",
			"ipConfigurations": []m{{
				"name": "ip",
				"properties": m{
					"primary":                      true,
					"subnet":                       m{"id": p.cfg.SubnetID},
					"publicIPAddressConfiguration": address,
				},
			}},
		},
	}
	body, err := json.Marshal(m{
		"location": p.cfg.Region,
		"tags":     tags,
		"properties": m{
			"hardwareProfile": m{"vmSize": p.cfg.VMSize},
			"storageProfile": m{
				"imageReference": m{"id": p.cfg.ImageID},
				// Azure always deletes an ephemeral disk with its VM.
				// https://learn.microsoft.com/en-us/azure/virtual-machines/ephemeral-os-disks
				"osDisk": m{
					"name":             vm.Name + "-os",
					"createOption":     "FromImage",
					"caching":          "ReadOnly",
					"diffDiskSettings": m{"option": "Local", "placement": "NvmeDisk"},
				},
			},
			"osProfile": m{
				"computerName":  vm.Name,
				"adminUsername": adminUser,
				"customData":    base64.StdEncoding.EncodeToString(custom),
				"linuxConfiguration": m{
					"disablePasswordAuthentication": true,
					"ssh": m{"publicKeys": []m{{
						"path":    "/home/" + adminUser + "/.ssh/authorized_keys",
						"keyData": key,
					}}},
				},
			},
			"networkProfile": m{
				"networkApiVersion":              nicVersion,
				"networkInterfaceConfigurations": []m{nic},
			},
		},
	})
	if err != nil {
		return refused
	}
	if failure := p.call(ctx, http.MethodPut, p.vmURL(vm.Name), body, nil); failure != nil {
		if failure.Code == burst.CloudNotFound {
			return refused // the subnet or the image, not this VM
		}
		return failure
	}
	return nil
}

// publicKey is an SSH key that nobody holds the private half of: Azure wants
// a key when passwords are off, and nobody is to sign in. RSA, because the
// API asks for the ssh-rsa format. One for the life of the process.
var publicKey = sync.OnceValues(func() (string, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", err
	}
	// RFC 4253 §6.6: three strings, each after its length. The numbers are
	// signed, so one whose top bit is set needs a zero byte in front.
	number := func(n *big.Int) []byte {
		b := n.Bytes()
		if b[0]&0x80 != 0 {
			b = append([]byte{0}, b...)
		}
		return b
	}
	var wire []byte
	for _, field := range [][]byte{[]byte("ssh-rsa"), number(big.NewInt(int64(key.E))), number(key.N)} {
		wire = binary.BigEndian.AppendUint32(wire, uint32(len(field)))
		wire = append(wire, field...)
	}
	return "ssh-rsa " + base64.StdEncoding.EncodeToString(wire), nil
})

// Get implements burst.Cloud.
func (p *Provider) Get(ctx context.Context, name string) (burst.VM, error) {
	if _, ok := p.owned(name); !ok {
		return burst.VM{}, refused
	}
	var r vmResource
	if err := p.call(ctx, http.MethodGet, p.vmURL(name), nil, &r); err != nil {
		return burst.VM{}, err
	}
	if !strings.EqualFold(r.Name, name) || r.Properties.State == "" {
		return burst.VM{}, unavailable
	}
	return r.vm(name), nil
}

// Delete implements burst.Cloud.
func (p *Provider) Delete(ctx context.Context, name string) error {
	if _, ok := p.owned(name); !ok {
		return refused
	}
	if err := p.remove(ctx, p.vmURL(name)); err != nil {
		return err
	}
	return nil
}

// remove deletes one resource; one that is already gone is fine.
func (p *Provider) remove(ctx context.Context, address string) *burst.CloudError {
	err := p.call(ctx, http.MethodDelete, address, nil, nil)
	if err != nil && err.Code == burst.CloudNotFound {
		return nil
	}
	return err
}

// List implements burst.Cloud. A VM is ours by its name alone: every VM made
// here has one, and a name can't be changed later as a tag can.
func (p *Provider) List(ctx context.Context) ([]burst.VM, error) {
	all, err := list[vmResource](ctx, p, kindVMs, computeVersion)
	if err != nil {
		return nil, err
	}
	var out []burst.VM
	for _, r := range all {
		if r.Name == "" {
			return nil, unavailable // it may be one of ours
		}
		name := strings.ToLower(r.Name) // Azure ignores case, and may change it
		if _, ok := p.owned(name); !ok {
			continue
		}
		if r.Properties.State == "" {
			return nil, unavailable
		}
		out = append(out, r.vm(name))
	}
	return out, nil
}

func (r vmResource) vm(name string) burst.VM {
	expires, err := time.Parse(time.RFC3339, tag(r.Tags, tagExpires))
	if err != nil {
		expires = time.Time{}
	}
	return burst.VM{Name: name, State: vmState(r.Properties.State), Expires: expires}
}

// vmState maps Azure's provisioning states.
// https://learn.microsoft.com/en-us/azure/virtual-machines/states-billing#provisioning-states
func vmState(state string) burst.VMState {
	switch strings.ToLower(state) {
	case "creating":
		return burst.VMStarting
	case "failed", "canceled":
		return burst.VMFailed
	case "deleting":
		return burst.VMDeleting
	}
	// Succeeded, Updating, and any state we don't know: the VM exists, and
	// nothing says that it failed.
	return burst.VMRunning
}

// tag reads a tag. Azure ignores the case of tag names, and may change it.
func tag(tags map[string]string, name string) string {
	for key, value := range tags {
		if strings.EqualFold(key, name) {
			return value
		}
	}
	return ""
}

// Check implements burst.Cloud. CloudNotFound: the image is not there.
func (p *Provider) Check(ctx context.Context) error {
	var image struct{}
	if err := p.call(ctx, http.MethodGet, p.url(p.cfg.ImageID, galleryVersion), nil, &image); err != nil {
		return err
	}
	_, err := p.List(ctx)
	return err
}
