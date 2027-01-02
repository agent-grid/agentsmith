package serverupdate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"time"

	"github.com/agent-grid/agentsmith/internal/upgrade"
)

// Files in the updater's folder.
const (
	stateFile    = "state.json"
	settingsFile = "settings.json"
	journalFile  = "round.json"
	resultFile   = "result.json"
	ownProgram   = "agentsmith"
	oldProgram   = "old-agentsmith"
	releaseDir   = "release-"
)

// Settings are the operator's. They are not in server.json, which the server's
// account can write: it could shorten the delay.
type Settings struct {
	DelayS *int64 `json:"delay_s"` // nil: 12 hours
	// NoMessageNeeded lets the delay begin although nobody was told.
	NoMessageNeeded bool `json:"no_message_needed"`
}

const maxDelayS = 30 * 24 * 60 * 60

// check must come before delay, which would overflow.
func (s Settings) check() error {
	if s.DelayS != nil && (*s.DelayS < 0 || *s.DelayS > maxDelayS) {
		return errors.New("delay_s in settings.json must be between 0 and 2592000 (30 days)")
	}
	return nil
}

func readSettings(open func(string) (*os.File, error)) (s Settings, err error) {
	if err := readJSON(open, settingsFile, &s); err != nil {
		return Settings{}, err
	}
	if err := s.check(); err != nil {
		return Settings{}, err
	}
	return s, nil
}

func (s Settings) delay() time.Duration {
	if s.DelayS == nil {
		return defaultDelay
	}
	return time.Duration(*s.DelayS) * time.Second
}

// seen is a release that this server has seen with a good signature.
type seen struct {
	Version   string  `json:"version"`
	Sum       string  `json:"checksums_sha256"`
	Commit    string  `json:"commit"`
	Delivered bool    `json:"delivered"` // somebody was told
	Changed   bool    `json:"changed"`   // it came with other files before
	Waited    counted `json:"waited"`
	FirstSeen string  `json:"first_seen"` // by the clock, for people only
}

// state is what the updater remembers between rounds.
type state struct {
	Seen []seen            `json:"seen"`
	Bad  map[string]string `json:"bad"` // version and why it was taken back
	// Own is the digest of the program that was accepted last. The updater's
	// own copy must have it.
	Own     string   `json:"own_sha256"`
	Blocked *counted `json:"blocked,omitempty"`  // since when a ready release waits
	BackOff *counted `json:"back_off,omitempty"` // since a stop that installed nothing
	Clock   struct { // to notice a clock that was set
		Wall int64         `json:"wall"`
		Boot string        `json:"boot"`
		Up   time.Duration `json:"up_ns"`
	} `json:"clock"`
}

// Outcomes of a round.
const (
	Nothing     = "nothing"
	Waiting     = "waiting"
	Failed      = "failed"
	Updated     = "updated"
	WentBack    = "went_back"
	NeedsPerson = "needs_person"
)

// Result is what a round did, for people and for the dashboard.
type Result struct {
	At      string   `json:"at"`
	Outcome string   `json:"outcome"`
	From    string   `json:"from,omitempty"`
	To      string   `json:"to,omitempty"`
	Reason  string   `json:"reason,omitempty"`
	Notes   []string `json:"notes,omitempty"`
	// WaitingLong: a release is ready for more than 24 hours and can't go in.
	WaitingLong bool `json:"waiting_long,omitempty"`
	// Last is the last round that changed the server, or tried to.
	Last *Result `json:"last,omitempty"`
}

// Code is the exit code.
func (r Result) Code() int {
	switch r.Outcome {
	case Failed:
		return CodeFailed
	case WentBack:
		return CodeWentBack
	case NeedsPerson:
		return CodeNeedsPerson
	}
	return CodeOK
}

func readJSON(open func(string) (*os.File, error), name string, to any) error {
	f, err := open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	d := json.NewDecoder(io.LimitReader(f, 4<<20))
	d.DisallowUnknownFields()
	if err := d.Decode(to); err != nil {
		return fmt.Errorf("%s can't be read: %w", name, err)
	}
	return nil
}

func writeJSON(f *upgrade.Folder, name string, mode fs.FileMode, v any) error {
	return f.WriteFile(name, mode, func(w io.Writer) error {
		e := json.NewEncoder(w)
		e.SetIndent("", "  ")
		return e.Encode(v)
	})
}

func (s *state) find(version string) *seen {
	i := slices.IndexFunc(s.Seen, func(x seen) bool { return x.Version == version })
	if i < 0 {
		return nil
	}
	return &s.Seen[i]
}

func releaseFolder(version string) string { return releaseDir + version }
