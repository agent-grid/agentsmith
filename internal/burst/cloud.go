package burst

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

// Cloud makes and removes burst VMs (SPEC.md §3.8 "Provider interface"). It
// holds no policy: caps, waits and state live above it. It touches only what
// carries its installation id. Every error it returns is a *CloudError.
type Cloud interface {
	// Create asks for one VM. nil: the cloud accepted it (it may still fail
	// to start). An error whose Definite is false may have created it all the
	// same: look with Get. It never repeats a create.
	Create(ctx context.Context, vm VMSpec) error
	// Get reads one VM by name. CloudNotFound only when the cloud itself
	// says this VM does not exist, never for a failed read.
	Get(ctx context.Context, name string) (VM, error)
	// Delete asks for a VM to be deleted. nil: accepted, or already gone.
	// Only Get's CloudNotFound says that it is gone.
	Delete(ctx context.Context, name string) error
	// List is every VM of this installation: all of them, or an error.
	List(ctx context.Context) ([]VM, error)
	// Sweep deletes leftover network interfaces, addresses and disks of this
	// installation. It lists them first and calls live, the names of VMs
	// that still have a live row, only then: a VM started meanwhile is safe.
	// left names every part it found without a live row, the same way each
	// time, whatever became of its delete: an accepted one may still not
	// happen. complete says that left lacks none, because everything could be
	// read. It says nothing about the deletes: err is set when one failed.
	Sweep(ctx context.Context, live func(context.Context) (map[string]bool, error)) (left []string, complete bool, err error)
	// Check says whether the credential works and the image and the VM list
	// can be read. It writes nothing.
	Check(ctx context.Context) error
}

// VMSpec is one VM to create. Size, image and network are the provider's
// own settings.
type VMSpec struct {
	Name    string    // VMName
	Expires time.Time // when it must be gone; also when it powers itself off
	// JITConfig is the runner's single-use config, a secret: never logged,
	// never in an error, passed to the VM in a way only its root can read.
	JITConfig Secret
}

// Secret keeps a value out of every log line and JSON document. fmt ignores
// the methods of an unexported field and prints what is in it, so the value
// sits in a closure, of which fmt can print only an address.
type Secret struct{ get func() string }

func NewSecret(s string) Secret { return Secret{func() string { return s }} }

// Reveal is the value, "" for the zero Secret.
func (s Secret) Reveal() string {
	if s.get == nil {
		return ""
	}
	return s.get()
}

// VM is one VM as the cloud reports it.
type VM struct {
	Name    string
	State   VMState
	Expires time.Time // zero when it has no readable tag
}

// VMState is the cloud's side of a VM's life, not the ledger's (State).
type VMState string

const (
	VMStarting VMState = "starting"
	VMRunning  VMState = "running"
	VMFailed   VMState = "failed"   // the cloud could not start it
	VMDeleting VMState = "deleting" // a delete was accepted
)

// CloudError is a provider's error as a fixed code. Its text never holds
// what the cloud answered: that can repeat what was sent.
type CloudError struct {
	Code string
	// Definite: what was asked was not done, because the cloud said no or
	// the request was never sent (no token, a spec it can't take). False
	// when that is unknown: a timeout, a server error, a broken answer.
	Definite bool
}

func (e *CloudError) Error() string { return "cloud: " + e.Code }

// CloudError codes.
const (
	CloudNotFound    = "not_found"
	CloudCredential  = "credential"   // refused: wrong, expired, or missing a permission
	CloudQuota       = "quota"        // the subscription's limit, or no capacity left for the size
	CloudRefused     = "refused"      // any other definite no
	CloudRateLimited = "rate_limited" // definite too: nothing was done
	CloudUnavailable = "unavailable"  // no usable answer
)

// CloudCode is err's code: "" for nil, CloudUnavailable for anything that is
// not a CloudError.
func CloudCode(err error) string {
	if err == nil {
		return ""
	}
	var ce *CloudError
	if errors.As(err, &ce) {
		return ce.Code
	}
	return CloudUnavailable
}

// Names. GitHub allows 64 characters for a runner name; Azure allows letters,
// digits and hyphens. A VM and its runner share one name:
// asb-<installation id>-<row id>.
const (
	namePrefix     = "asb-"
	installIDBytes = 5
	rowIDBytes     = 6
)

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // never fails (crypto/rand)
	return hex.EncodeToString(b)
}

// NewInstallID is a random id for one installation.
func NewInstallID() string { return randomHex(installIDBytes) }

// NewRowID is a random id for one VM.
func NewRowID() string { return randomHex(rowIDBytes) }

// VMName is the name of a VM and of its runner.
func VMName(installID, rowID string) string { return namePrefix + installID + "-" + rowID }

// ParseVMName returns the row id of a name of this installation; ok is false
// for any other name, one that merely starts like ours included.
func ParseVMName(installID, name string) (rowID string, ok bool) {
	rowID, ok = strings.CutPrefix(name, namePrefix+installID+"-")
	if !ok || !isHex(installID, installIDBytes) || !isHex(rowID, rowIDBytes) {
		return "", false
	}
	return rowID, true
}

func isHex(s string, n int) bool {
	return len(s) == 2*n && strings.Trim(s, "0123456789abcdef") == ""
}
