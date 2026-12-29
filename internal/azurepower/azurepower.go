// Package azurepower reads, starts and deallocates Azure VMs that already
// exist, and reads when Azure itself turns one off: plain HTTPS to two hosts, no SDK. It signs in with a certificate.
// It holds no policy and can't create, delete or change a VM; the caller
// decides which VM and when (docs/azure-power.md).
package azurepower

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// ManagementURL is the host of Azure's management API.
const ManagementURL = "https://management.azure.com"

const (
	loginURL      = "https://login.microsoftonline.com"
	managementURL = ManagementURL
	vaultURL      = "https://vault.azure.net"

	// Pinned: Azure changes behavior only under a new version.
	// https://learn.microsoft.com/en-us/rest/api/compute/virtual-machines/get?view=rest-compute-2025-04-01
	computeVersion = "2025-04-01"

	// requestTimeout covers one request with its answer.
	requestTimeout = 30 * time.Second
)

// Power is what Azure says a VM is doing.
type Power string

const (
	Running  Power = "running"
	Starting Power = "starting"
	// Stopping is on its way to Stopped or to Deallocated.
	Stopping Power = "stopping"
	// Deallocated is off and no longer billed for compute.
	Deallocated Power = "deallocated"
	// Stopped is off but still billed: this package never asks for it.
	Stopped Power = "stopped"
	// Unknown is no power state, or one this package has no name for.
	Unknown Power = "unknown"
)

// VM is one answer of Read.
type VM struct {
	Power    Power
	UniqueID string            // properties.vmId, independent of the reusable resource path
	Size     string            // optional VM size
	Tags     map[string]string // never nil
}

// Codes of an Error.
const (
	// CodeCredential: no sign-in. The certificate is expired, not yet valid,
	// unknown to the app registration, or the token was refused twice.
	CodeCredential = "credential"
	// CodeForbidden: signed in, but without the right on this VM.
	CodeForbidden   = "forbidden"
	CodeNotFound    = "not_found"
	CodeRateLimited = "rate_limited"
	// CodeConflict: the VM is in a state that does not allow it now.
	CodeConflict = "conflict"
	// CodeLocked: a read-only lock is on the VM or above it. Only of a stop.
	CodeLocked = "locked"
	// CodeUnavailable: no usable answer.
	CodeUnavailable = "unavailable"
	// CodeInvalid: not the resource id of one VM, so nothing was sent; or
	// Azure called the request itself wrong.
	CodeInvalid = "invalid"
)

// Error is every failure of Read, Schedule, Start and Operation. It holds a fixed code
// and nothing of the request or the answer.
type Error struct {
	Code string
	// Definite is false when a start may have happened all the
	// same: look with Read. A failed Read is always definite.
	Definite bool
}

func (e *Error) Error() string {
	if e.Definite {
		return "azurepower: " + e.Code
	}
	return "azurepower: " + e.Code + " (may have happened)"
}

// Config is the app registration and its certificate. CertFile and KeyFile
// are paths to PEM files; neither value is a secret, the key file's content is.
type Config struct {
	TenantID, ClientID, CertFile, KeyFile string
	// Transport is how both hosts are reached, nil for Go's default. A copy of it
	// is used.
	Transport *http.Transport
}

// Format prints a fixed word for every verb: the ids and the paths of a
// Config stay out of every log line.
func (Config) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "azurepower.Config") }

// Client is one signed-in app registration.
type Client struct {
	tenant, clientID string
	cert             certificate
	// sign makes the PS256 signature of a digest. The key sits in the
	// closure, of which fmt can print only an address.
	sign func(digest []byte) ([]byte, error)
	http *http.Client
	// stops sends the one request of DeallocateOnce and nothing else.
	stops *http.Client
	// Tests in this package change the clock, the pause and the two hosts.
	now               func() time.Time
	sleep             func(context.Context, time.Duration) bool
	login, management string

	// tokenLock holds one value while the cached token is read or renewed.
	// A channel, so that waiting for it ends with the caller's context.
	tokenLock chan struct{}
	cached    token // for the management host
	vault     token
}

// Format prints a fixed word for every verb, so that no log line gets the
// tenant, the client id or anything else of a client.
func (c Client) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "azurepower.Client") }

var uuidRE = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

// New checks the settings and reads both files. It sends nothing. Its errors
// name the setting, never its value or what a file holds.
//
// A certificate outside its validity period is not an error here, so that
// CertExpires can still be asked: every call then fails with CodeCredential
// before anything is sent.
func New(cfg Config) (*Client, error) {
	if !uuidRE.MatchString(cfg.TenantID) {
		return nil, errors.New("azurepower: invalid tenant_id")
	}
	if !uuidRE.MatchString(cfg.ClientID) {
		return nil, errors.New("azurepower: invalid client_id")
	}
	cert, reason := loadCert(cfg.CertFile)
	if reason != "" {
		return nil, errors.New("azurepower: cert_file: " + reason)
	}
	sign, reason := loadKey(cfg.KeyFile, cert)
	if reason != "" {
		return nil, errors.New("azurepower: key_file: " + reason)
	}
	// One connection per request: Go sends a request again by itself when a
	// kept connection turns out closed, and here one call is one request.
	transport := cfg.Transport
	if transport == nil {
		transport = http.DefaultTransport.(*http.Transport)
	}
	transport = transport.Clone()
	transport.DisableKeepAlives = true
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{
		tenant: cfg.TenantID, clientID: cfg.ClientID, cert: cert, sign: sign,
		now: time.Now, sleep: sleep,
		login: loginURL, management: managementURL, tokenLock: make(chan struct{}, 1),
		http: &http.Client{
			Transport:     transport,
			Timeout:       requestTimeout,
			CheckRedirect: noRedirect,
		},
		stops: &http.Client{Transport: onlyOnce(transport.Clone()), Timeout: requestTimeout, CheckRedirect: noRedirect},
	}, nil
}

// CertStarts is from when Azure may accept the certificate.
func (c *Client) CertStarts() time.Time { return c.cert.notBefore }

// CertExpires is the end of the certificate's validity.
func (c *Client) CertExpires() time.Time { return c.cert.notAfter }

var vmSize = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)

// Read is the VM's power state, size and tags, as of now.
func (c *Client) Read(ctx context.Context, vmID string) (VM, error) {
	var answer struct {
		ID         string            `json:"id"`
		Tags       map[string]string `json:"tags"`
		Properties struct {
			VMID            json.RawMessage `json:"vmId"`
			HardwareProfile json.RawMessage `json:"hardwareProfile"`
			InstanceView    struct {
				Statuses []struct {
					Code string `json:"code"`
				} `json:"statuses"`
			} `json:"instanceView"`
		} `json:"properties"`
	}
	if err := c.do(ctx, opRead, vmID, &answer, nil); err != nil {
		return VM{}, err
	}
	// Azure writes ids in more than one case. Another VM's answer is none.
	if !strings.EqualFold(answer.ID, vmID) {
		return VM{}, &Error{Code: CodeUnavailable, Definite: true}
	}
	vm := VM{Power: Unknown, Tags: answer.Tags}
	// Only the history check requires a unique instance id.
	_ = json.Unmarshal(answer.Properties.VMID, &vm.UniqueID)
	// An absent or malformed size must never invalidate the power read.
	var profile struct {
		Size string `json:"vmSize"`
	}
	if json.Unmarshal(answer.Properties.HardwareProfile, &profile) == nil && vmSize.MatchString(profile.Size) {
		vm.Size = profile.Size
	}
	if vm.Tags == nil {
		vm.Tags = map[string]string{}
	}
	seen := 0
	for _, s := range answer.Properties.InstanceView.Statuses {
		state, ok := strings.CutPrefix(strings.ToLower(s.Code), "powerstate/")
		if !ok {
			continue
		}
		if seen++; seen > 1 {
			vm.Power = Unknown // two power states are none
			break
		}
		vm.Power = powerOf(state)
	}
	return vm, nil
}

// powerOf names a power state of the instance view.
// https://learn.microsoft.com/en-us/azure/virtual-machines/states-billing#power-states-and-billing
func powerOf(state string) Power {
	switch state {
	case "running":
		return Running
	case "starting":
		return Starting
	case "stopping", "deallocating":
		return Stopping
	case "deallocated":
		return Deallocated
	case "stopped":
		return Stopped
	}
	return Unknown
}

// Start asks Azure to start the VM. nil means accepted, not done: confirm
// with Read. If non-nil, dispatched runs synchronously just before the first
// management POST, even if that request fails or gets a 401.
func (c *Client) Start(ctx context.Context, vmID string, dispatched func()) error {
	return orNil(c.do(ctx, opStart, vmID, nil, dispatched))
}

// orNil keeps a nil *Error from becoming an error that is not nil.
func orNil(err *Error) error {
	if err == nil {
		return nil
	}
	return err
}

var vmRE = regexp.MustCompile(`(?i)^/subscriptions/([^/]+)/resourceGroups/([^/]+)/providers/Microsoft\.Compute/virtualMachines/([^/]+)$`)

// ValidVMID reports whether id names one VM that this package can ask about.
func ValidVMID(id string) bool { return validVMID(id) }

// validVMID reports whether id is the full resource id of one VM and safe as
// a URL path: nothing after the name, so no other resource and no action.
func validVMID(id string) bool {
	m := vmRE.FindStringSubmatch(id)
	// (?i) also takes the long s for an s.
	return m != nil && !strings.ContainsFunc(id, func(r rune) bool { return r > unicode.MaxASCII }) && uuidRE.MatchString(m[1]) && validSegment(m[2], 90) && validSegment(m[3], 64)
}

// validSegment reports whether s is safe as one part of a URL path.
func validSegment(s string, longest int) bool {
	return s != "" && len(s) <= longest && s != "." && s != ".." &&
		strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_.()") == ""
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
