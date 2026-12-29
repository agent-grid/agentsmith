package api

import "time"

// The alarms that go to a person (SPEC.md §3.11).

// AlarmStatus is the answer of every /api/ui/alarms request. It never holds the
// token or the address of the group.
type AlarmStatus struct {
	Available bool `json:"available"` // false: a demo or development server, which never sends
	Enabled   bool `json:"enabled"`
	// Missing is the one thing to do next: token, group, check (the last check of
	// the group did not pass, or none was made yet), test (the last message was
	// not confirmed, or none was sent yet) or enable; "" when nothing is.
	Missing string `json:"missing"`
	Bot     string `json:"bot,omitempty"`
	Group   string `json:"group,omitempty"`
	Public  bool   `json:"public,omitempty"` // anyone can read the group
	// GroupAt is when this group was found: a search that ends without a new time
	// found none.
	GroupAt *time.Time `json:"group_at,omitempty"`
	// MovedAt is when Telegram named a new id for this group, as it does when the
	// group becomes a supergroup. What was confirmed before then no longer counts.
	MovedAt *time.Time  `json:"moved_at,omitempty"`
	Setup   *AlarmSetup `json:"setup,omitempty"` // a group is looked for, or was in vain
	// LastCheck asks every 10 minutes, without posting, whether a message could
	// be sent. LastSentAt is the last confirmed message, LastFailure a later one
	// that was not confirmed.
	LastCheck   *AlarmResult `json:"last_check,omitempty"`
	LastSentAt  *time.Time   `json:"last_sent_at,omitempty"`
	LastFailure *AlarmResult `json:"last_failure,omitempty"`
	// LastLookAt is when the alerts were last read as a whole and the alarms of
	// them stored. LookProblem says that this is more than 5 minutes ago, or that
	// long after the start or the switch, so that alarms may be missing: an
	// AlarmLook* value. "" while looks work, and while alarms are off.
	LastLookAt  *time.Time `json:"last_look_at,omitempty"`
	LookProblem string     `json:"look_problem,omitempty"`
	Open        int        `json:"open"`
	Waiting     int        `json:"waiting"` // alarms with a message that is not confirmed yet
	// Machines are the names that messages use.
	Machines []AlarmMachine `json:"machines"`
}

// AlarmStatus.LookProblem: why the last looks at the alerts didn't count.
const (
	AlarmLookAlerts   = "alerts"   // the alerts could not be read
	AlarmLookMachines = "machines" // those about starting and stopping machines could not
	AlarmLookStore    = "store"    // the server's database can't be read or written, so nothing is sent
	AlarmLookNone     = "none"     // no look ended
)

// AlarmSetup is the search for a group. Link holds the one-time code. Without
// it the search has ended with no group, and Problem says why: expired, channel
// (the code was seen in one), seen (elsewhere, not as the link sends it) or
// unsaved (the group was found, and the server could not store it).
type AlarmSetup struct {
	Link      string    `json:"link,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
	Problem   string    `json:"problem,omitempty"` // with a link: of the last look, as AlarmResult's
}

// AlarmToken is the body of PUT /api/ui/alarms/token, and AlarmConfirm that of
// POST /api/ui/alarms/group. The admin password is needed once there is a group.
type AlarmToken struct {
	Token    string `json:"token"`
	Password string `json:"password,omitempty"`
}

type AlarmConfirm struct {
	Password string `json:"password,omitempty"`
}

// AlarmResult is how a check or a message ended. Problem is "" when it worked,
// else token, group, no_write, busy, wait, refused, unreachable or unclear.
type AlarmResult struct {
	At      time.Time `json:"at"`
	Problem string    `json:"problem"`
}

type AlarmMachine struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Short   string `json:"short"`
	Default string `json:"default"` // Short without a name of the operator's
	Custom  bool   `json:"custom"`  // short was set by the operator
}

// AlarmPatch is the body of PATCH /api/ui/alarms. Names is by machine id; ""
// goes back to the default name. An id that isn't there any more is left out, and
// is not among the answer's machines. Password is needed to switch the alarms off.
type AlarmPatch struct {
	Enabled  *bool             `json:"enabled,omitempty"`
	Names    map[string]string `json:"names,omitempty"`
	Password string            `json:"password,omitempty"`
}
