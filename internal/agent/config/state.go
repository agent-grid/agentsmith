package config

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/agent-grid/agentsmith/internal/platform"
)

// Server states in agent.state (SPEC.md §9.1). StateStarting is written once
// at start, before the first heartbeat has an answer.
const (
	StateStarting        = "starting"
	StateOK              = "ok"
	StateUnreachable     = "unreachable"
	StateUpgradeRequired = "upgrade_required"
	StateRevoked         = "revoked"
)

// AgentState is <home>/agent.state: what the running agent loop says about
// itself. It shows that the loop started; it is never the source of a version
// for a decision (the installed binary is asked instead).
type AgentState struct {
	PID             int         `json:"pid"`
	Version         string      `json:"version"`
	ProtocolVersion int         `json:"protocol_version"`
	StartedAt       time.Time   `json:"started_at"`
	Server          ServerState `json:"server"`
}

// ServerState is the agent's view of its server. Reason and Version come from
// a server reply and are checked before they are stored.
type ServerState struct {
	State       string    `json:"state"`
	Since       time.Time `json:"since"`
	Reason      string    `json:"reason,omitempty"`  // upgrade_required: agent_too_old | agent_too_new | unknown
	Version     string    `json:"version,omitempty"` // the server's build version, checked with version.Untrusted
	ProtocolMin int       `json:"protocol_min,omitempty"`
	ProtocolMax int       `json:"protocol_version,omitempty"`
}

const stateFile = "agent.state"

// maxStateSize bounds agent.state on read.
const maxStateSize = 4 << 10

// WriteState replaces agent.state atomically: a 0600 temp file in the home,
// fsync, rename.
func WriteState(home string, state AgentState) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(home, ".agent-state-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if err := file.Chmod(0600); err != nil {
		file.Close()
		return err
	}
	if _, err := file.Write(append(data, '\n')); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(home, stateFile))
}

// ReadState reads agent.state as untrusted input: no links followed, never
// blocking on a FIFO, a regular file of at most 4 KiB. It returns the file's
// owner so a privileged caller can require the service account.
func ReadState(home string) (AgentState, uint32, error) {
	var state AgentState
	file, err := platform.OpenNoFollow(filepath.Join(home, stateFile), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return state, 0, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return state, 0, err
	}
	uid, ok := platform.FileUID(info)
	if !info.Mode().IsRegular() || !ok || info.Size() > maxStateSize {
		return state, 0, errors.New("agent.state must be a regular file of at most 4 KiB")
	}
	if err := json.NewDecoder(io.LimitReader(file, maxStateSize)).Decode(&state); err != nil {
		return AgentState{}, 0, errors.New("invalid agent.state")
	}
	return state, uid, nil
}
