// Package azure makes burst VMs on Azure (SPEC.md §3.8 "Azure"): plain HTTPS
// to two hosts, no SDK. It holds no policy; internal/burst decides.
package azure

import (
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/burst"
)

const (
	loginURL      = "https://login.microsoftonline.com"
	managementURL = "https://management.azure.com"

	// DefaultVMSize has 8 vCPU and a local NVMe disk.
	DefaultVMSize = "Standard_D8ads_v6"

	// requestTimeout covers one request with its answer.
	requestTimeout = 30 * time.Second
)

// API versions, pinned: Azure changes behavior only under a new one.
const (
	// The network interface and public address inside a VM request take tags
	// in this version and not in 2024-07-01.
	// https://learn.microsoft.com/en-us/rest/api/compute/virtual-machines/create-or-update?view=rest-compute-2025-04-01
	computeVersion = "2025-04-01"
	// The newer of the two networkApiVersion values that request accepts.
	// https://learn.microsoft.com/en-us/rest/api/compute/virtual-machines/create-or-update?view=rest-compute-2025-04-01#networkapiversion
	nicVersion = "2022-11-01"
	// https://learn.microsoft.com/en-us/rest/api/virtualnetwork/network-interfaces/list?view=rest-virtualnetwork-2026-03-01
	// https://learn.microsoft.com/en-us/rest/api/virtualnetwork/public-ip-addresses/list?view=rest-virtualnetwork-2026-03-01
	networkVersion = "2026-03-01"
	// https://learn.microsoft.com/en-us/rest/api/compute/disks/list-by-resource-group?view=rest-compute-2025-04-01
	diskVersion = "2025-01-02"
	// https://learn.microsoft.com/en-us/rest/api/compute/gallery-image-versions/get?view=rest-compute-2025-04-01
	galleryVersion = "2024-03-03"
)

// Config is where the VMs go. It holds no secret.
type Config struct {
	InstallID      string // burst.NewInstallID
	SubscriptionID string
	TenantID       string
	ClientID       string
	ResourceGroup  string
	Region         string
	SubnetID       string // full resource id, in ResourceGroup
	ImageID        string // full resource id of a gallery image version, in ResourceGroup
	VMSize         string // DefaultVMSize when empty
}

// Provider is the Azure burst.Cloud.
type Provider struct {
	cfg    Config
	secret secret
	http   *http.Client
	now    func() time.Time
	// The two hosts. Only tests in this package change them.
	login, management string

	// tokenLock holds one value while the cached token is read or renewed.
	// A channel, so that waiting for it ends with the caller's context.
	tokenLock chan struct{}
	cached    token
}

var _ burst.Cloud = (*Provider)(nil)

// secret keeps a value out of every log line. fmt ignores the methods of an
// unexported field and prints what is in it, so the value sits in a closure,
// of which fmt can print only an address.
type secret struct{ get func() string }

func newSecret(s string) secret { return secret{func() string { return s }} }

func (s secret) reveal() string {
	if s.get == nil {
		return ""
	}
	return s.get()
}

var (
	uuidRE   = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)
	wordRE   = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}$`)
	subnetRE = regexp.MustCompile(`(?i)^/providers/Microsoft\.Network/virtualNetworks/([^/]+)/subnets/([^/]+)$`)
	imageRE  = regexp.MustCompile(`(?i)^/providers/Microsoft\.Compute/galleries/([^/]+)/images/([^/]+)/versions/([^/]+)$`)
)

// New checks the settings and makes a provider. It sends nothing. Its errors
// name the setting, never its value.
func New(cfg Config, clientSecret string) (*Provider, error) {
	if cfg.VMSize == "" {
		cfg.VMSize = DefaultVMSize
	}
	// A row id of the right form, to check the installation id alone.
	if _, ok := burst.ParseVMName(cfg.InstallID, burst.VMName(cfg.InstallID, burst.NewRowID())); !ok {
		return nil, errors.New("azure: invalid installation id")
	}
	for _, f := range []struct {
		name string
		ok   bool
	}{
		{"subscription_id", uuidRE.MatchString(cfg.SubscriptionID)},
		{"tenant_id", uuidRE.MatchString(cfg.TenantID)},
		{"client_id", uuidRE.MatchString(cfg.ClientID)},
		{"resource_group", validSegment(cfg.ResourceGroup)},
		{"region", wordRE.MatchString(cfg.Region)},
		{"vm_size", wordRE.MatchString(cfg.VMSize)},
		{"subnet_id", cfg.owns(cfg.SubnetID, subnetRE)},
		{"image_id", cfg.owns(cfg.ImageID, imageRE)},
		{"client secret", clientSecret != ""},
	} {
		if !f.ok {
			return nil, errors.New("azure: invalid " + f.name)
		}
	}
	return &Provider{
		cfg: cfg, secret: newSecret(clientSecret), now: time.Now,
		login: loginURL, management: managementURL, tokenLock: make(chan struct{}, 1),
		http: &http.Client{
			Timeout:       requestTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (c Config) groupPath() string {
	return "/subscriptions/" + c.SubscriptionID + "/resourceGroups/" + c.ResourceGroup
}

// owns reports whether id is a resource of the one resource group, the only
// place the role reaches, whose part after the group matches re. Azure
// compares ids without regard to case, and writes them in more than one.
func (c Config) owns(id string, re *regexp.Regexp) bool {
	n := len(c.groupPath())
	if len(id) < n || !strings.EqualFold(id[:n], c.groupPath()) {
		return false
	}
	names := re.FindStringSubmatch(id[n:])
	if names == nil {
		return false
	}
	for _, name := range names[1:] {
		if !validSegment(name) {
			return false
		}
	}
	return true
}

// validSegment reports whether s is safe as one part of a URL path.
func validSegment(s string) bool {
	return s != "" && len(s) <= 90 && s != "." && s != ".." &&
		strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_.()") == ""
}
