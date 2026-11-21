package config

import (
	"encoding/json"
	"errors"
	"time"
)

// Drain instructions as stored (api.DesiredServe, api.DesiredDrain).
const (
	DesiredServe = "serve"
	DesiredDrain = "drain"
)

// DrainState is agent.json "drain" (SPEC.md §3.4): the instruction last
// taken from the server, the local undrain mark and the stop reservations.
// #107's upgrade guard reads desired and override from it (Draining).
type DrainState struct {
	Desired  string `json:"desired"`
	Rev      int64  `json:"rev"`
	Override bool   `json:"override,omitempty"` // agentsmith agent undrain
	// MachineID is the enrollment the instruction belongs to.
	MachineID string            `json:"machine_id,omitempty"`
	Stops     []StopReservation `json:"stops,omitempty"`
}

// StopReservation is written before the one SIGINT of a drain and marked
// Sent after it. A reservation, sent or not, rules out another signal for
// that rev and runner. One found not Sent is an uncertain stop.
type StopReservation struct {
	Rev         int64     `json:"rev"`
	Runner      string    `json:"runner"` // managed runner name
	PID         int       `json:"pid"`    // the verified wrapper group
	Start       int64     `json:"start"`  // its leader's start time
	At          time.Time `json:"at"`
	LogSize     int64     `json:"log_size"` // agentsmith-run.log size at the reservation
	Sent        bool      `json:"sent,omitempty"`
	Interrupted bool      `json:"interrupted,omitempty"`
	// RootHash names the runner to the server; Recorded is set once the
	// server acknowledged storing the stop. A stop of an earlier rev is kept
	// until then.
	RootHash string `json:"root_hash,omitempty"`
	Recorded bool   `json:"recorded,omitempty"`
}

// Holds reports whether the machine is held out of service: desired drain
// without a local override.
func (d DrainState) Holds() bool { return d.Desired == DesiredDrain && !d.Override }

// Reservation returns the stop reservation for rev and runner, or nil.
func (d *DrainState) Reservation(rev int64, runner string) *StopReservation {
	for i := range d.Stops {
		if d.Stops[i].Rev == rev && d.Stops[i].Runner == runner {
			return &d.Stops[i]
		}
	}
	return nil
}

// DrainState decodes the stored drain. ok is false when none is stored. A
// value that cannot be read is an error; callers fail closed (Draining).
func (c Config) DrainState() (DrainState, bool, error) {
	var d DrainState
	if len(c.Drain) == 0 || string(c.Drain) == "null" {
		return d, false, nil
	}
	if err := json.Unmarshal(c.Drain, &d); err != nil {
		return DrainState{}, false, errors.New("invalid drain in agent.json")
	}
	return d, true, nil
}

// SetDrainState stores d.
func (c *Config) SetDrainState(d DrainState) error {
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	c.Drain = raw
	return nil
}
