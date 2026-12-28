package pause

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"path"
	"regexp"

	"github.com/agent-grid/agentsmith/internal/agent/provision"
)

// owner is the file allow-pause.json. The owner of the machine writes it.
// Without it, or in any doubt about it, no pause begins. A pause keeps the
// copy that was valid when it began and is ended with that.
type owner struct {
	V         int      `json:"v"`
	Host      string   `json:"host"`       // what requests must call this machine
	AgentUser string   `json:"agent_user"` // the account the agent runs as
	Scaler    signer   `json:"scaler"`     // may ask for pause, seal and thaw
	Operators []signer `json:"operators"`  // may release a pause by hand, nothing else
	Gate      string   `json:"gate"`       // the owner's program that blocks and allows local work
	Runners   []listed `json:"runners"`

	// What the owner has read and found harmless, for the audit. Not omitempty:
	// an empty list must come back from the state as it is in the file.
	Reviewed []reviewed `json:"reviewed"`
}

type signer struct {
	Name string `json:"name"`
	Key  []byte `json:"key"` // Ed25519 public key, in base64
}

type listed struct {
	Service string `json:"service"`
	ID      int64  `json:"id"`    // GitHub's id of the runner
	Scope   string `json:"scope"` // owner or owner/repo
}

// reviewed is a file of root's that the owner answers for, as it was then.
type reviewed struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	// Metadata says that it keeps the runners' accounts from the cloud's
	// metadata endpoint, such as the rules of a firewall.
	Metadata bool `json:"metadata"`
}

const (
	maxOwnerFile = 64 << 10
	maxRunners   = 64
)

var (
	nameRE    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	accountRE = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	serviceRE = regexp.MustCompile(`^actions\.runner\.[A-Za-z0-9_.@:\\-]{1,220}\.service$`)
	sumRE     = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func parseOwner(data []byte) (owner, error) {
	var o owner
	if err := strict(data, &o); err != nil {
		return owner{}, err
	}
	if err := o.valid(); err != nil {
		return owner{}, err
	}
	return o, nil
}

// services are those of the listed runners.
func (o owner) services() (names []string) {
	for _, r := range o.Runners {
		names = append(names, r.Service)
	}
	return names
}

func (o owner) valid() error {
	switch {
	case o.V != 1:
		return errors.New("v must be 1")
	case !nameRE.MatchString(o.Host):
		return errors.New("host must be the machine's id: letters, digits, dot, dash and underscore")
	case !accountRE.MatchString(o.AgentUser) || o.AgentUser == "root":
		return errors.New("agent_user must be the account the agent runs as, and not root")
	case !path.IsAbs(o.Gate) || path.Clean(o.Gate) != o.Gate:
		return errors.New("gate must be the full path of a program")
	case len(o.Operators) == 0:
		return errors.New("operators must name a key: without one, nobody could end a pause by hand")
	case len(o.Runners) == 0 || len(o.Runners) > maxRunners:
		return fmt.Errorf("runners must name 1 to %d runners", maxRunners)
	}
	names, keys := map[string]bool{}, map[string]bool{}
	for _, s := range append([]signer{o.Scaler}, o.Operators...) {
		if !nameRE.MatchString(s.Name) || len(s.Key) != ed25519.PublicKeySize {
			return errors.New("scaler and every operator need a name and an Ed25519 public key in base64")
		}
		if names[s.Name] || keys[string(s.Key)] {
			return errors.New("scaler and operators need a name and a key of their own each")
		}
		names[s.Name], keys[string(s.Key)] = true, true
	}
	services, ids := map[string]bool{}, map[int64]bool{}
	for _, r := range o.Runners {
		if !serviceRE.MatchString(r.Service) || r.ID < 1 || !provision.ValidEntry(r.Scope) {
			return errors.New("every runner needs its service (actions.runner.….service), its id at GitHub and its scope")
		}
		if services[r.Service] || ids[r.ID] {
			return errors.New("a runner is named twice")
		}
		services[r.Service], ids[r.ID] = true, true
	}
	for _, r := range o.Reviewed {
		if !path.IsAbs(r.Path) || path.Clean(r.Path) != r.Path || !sumRE.MatchString(r.SHA256) {
			return errors.New("reviewed must give the full path of each file and its SHA-256 in small hex digits")
		}
	}
	return nil
}
