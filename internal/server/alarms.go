package server

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/telegram"
)

// The alarms that go to a person (SPEC.md §3.11): the channel, a check of it
// every 10 minutes, and once a minute what_needs_attention's list, kept as
// events in the alarms table and sent until the channel confirms it.

const (
	alarmCheckEvery = 10 * time.Minute
	alarmLookEvery  = time.Minute // whether something is due
	alarmRepeat     = time.Hour
	alarmPairs      = 3                // ends told in an hour; after them an end waits for an hour of quiet
	alarmSettle     = 5 * time.Minute  // an information is gone for so long before it is closed
	alarmDueBefore  = 20 * time.Minute // the extra message before a due time
	alarmQuietStart = 3 * time.Minute  // the machines report first
	alarmLearnStart = 10 * time.Minute // what is not seen so soon after a start is not gone
	alarmLookLate   = 5 * time.Minute  // without a whole look, alarms may be missing
	alarmMany       = 3                // more new alarms than this go out as one message
	alarmOnceKept   = 48 * time.Hour   // what happened once is known for longer than its alert is listed, a day
	alarmRoundMax   = 15               // messages; Telegram takes 20 a minute in a group
	alarmSetupFor   = 10 * time.Minute
	alarmSetupEvery = 3 * time.Second
	alarmSilent     = 24 * time.Hour // of a machine: the alarms about its state aren't repeated any more
	alarmTestLimit  = time.Minute    // of a test message with its check
)

// alarmChannel brings messages to a person. nil means that it was confirmed.
type alarmChannel interface {
	Send(ctx context.Context, text string, silent bool) error
	// Check says whether Send would work, and whether anyone can read along. It
	// posts nothing.
	Check(ctx context.Context) (public bool, err error)
	// Address is where messages go. It can change with a call.
	Address() string
}

// alarmSettings is store.SettingAlarms. The token is store.SecretTelegram. The
// address of the group never leaves the server.
type alarmSettings struct {
	Enabled bool              `json:"enabled,omitempty"`
	Names   map[string]string `json:"names,omitempty"` // short ones, by machine id, also of removed machines
	// NamesSince is since when Names keeps those of removed machines. One that was
	// removed before may have had a name that is forgotten now. Zero: not known.
	NamesSince time.Time `json:"names_since,omitzero"`
	BotID      int64     `json:"bot_id,omitempty"`
	Bot        string    `json:"bot,omitempty"`
	Address    string    `json:"address,omitempty"`
	Group      string    `json:"group,omitempty"`
}

// alarmChannelState is what is known of the channel, in the state table.
type alarmChannelState struct {
	Summary bool             `json:"summary,omitempty"` // just switched on: one message for all that is open
	Check   *api.AlarmResult `json:"check,omitempty"`
	Failure *api.AlarmResult `json:"failure,omitempty"`
	Public  bool             `json:"public,omitempty"`
	GroupAt time.Time        `json:"group_at,omitzero"` // the group was found
	MovedAt time.Time        `json:"moved_at,omitzero"` // it got a new address
	SentAt  time.Time        `json:"sent_at,omitzero"`
	Until   time.Time        `json:"wait_until,omitzero"` // Telegram wants no request before
}

type alarmSetup struct {
	code    string
	expires time.Time
	offset  int64
	problem string
	ended   bool // without a group, for the reason in problem
}

type alarmState struct {
	rt    http.RoundTripper // for tests; nil is the network
	read  func(context.Context) (mcp.Attention, error)
	fleet func(context.Context, alarmSettings) (alarmFleet, error)
	pause func(context.Context) // between two messages
	wake  chan struct{}
	began time.Time // the server's start

	round  sync.Mutex   // one round at a time, with its look at the alerts; taken before mu
	mu     sync.Mutex   // one request to Telegram or change of the settings at a time
	shown  sync.RWMutex // for the status: the settings and the link change together, never while Telegram is asked
	setup  atomic.Pointer[alarmSetup]
	looked atomic.Pointer[alarmLooked]
	// Telegram's time to wait for a bot whose token was not stored.
	waitBot   string
	waitUntil time.Time
}

// alarmLooked is how the looks at the alerts went.
type alarmLooked struct {
	at    time.Time // the last whole one whose alarms were stored
	from  time.Time // looks are due since then; zero: since the start
	fault string    // of the newest one, api.AlarmLook*
}

// alarmLooks notes how a look ended.
func (s *Server) alarmLooks(now time.Time, fault string) {
	l := *cmp.Or(s.alarms.looked.Load(), &alarmLooked{})
	if l.fault = fault; fault == "" {
		l.at = now
	}
	s.alarms.looked.Store(&l)
}

// alarmLate is why alarms may be missing, "" while the last whole look is recent.
func (s *Server) alarmLate() string {
	l := *cmp.Or(s.alarms.looked.Load(), &alarmLooked{})
	from := s.alarms.began
	for _, t := range []time.Time{l.from, l.at} {
		if t.After(from) {
			from = t
		}
	}
	if s.Now().Sub(from) <= alarmLookLate {
		return ""
	}
	return cmp.Or(l.fault, api.AlarmLookNone)
}

func (s *Server) initAlarms() {
	s.alarms.read, s.alarms.fleet, s.alarms.wake, s.alarms.began = s.attentionAll, s.alarmFleet, make(chan struct{}, 1), s.Now()
	s.alarms.pause = func(ctx context.Context) {
		select {
		case <-ctx.Done():
		case <-time.After(1100 * time.Millisecond): // one a second in one group
		}
	}
	s.initAlarmsAPI()
}

// alarmsOff: a demo or development server never sends.
func (s *Server) alarmsOff() bool { return s.Cfg.Demo || s.Cfg.Dev }

func (s *Server) startAlarms(ctx context.Context) {
	if s.alarmsOff() {
		return
	}
	s.goBackground(func() {
		next := time.Now()
		for {
			if !time.Now().Before(next) {
				next = time.Now().Add(alarmLookEvery)
				s.alarmRound(ctx)
			}
			wait := time.Until(next)
			if s.findAlarmGroup(ctx) {
				wait = min(wait, alarmSetupEvery)
			}
			select {
			case <-ctx.Done():
				return
			case <-s.alarms.wake:
			case <-time.After(wait):
			}
		}
	})
}

// alarmConfig reads the settings. ready: there is a token and a group.
func (s *Server) alarmConfig(ctx context.Context) (set alarmSettings, st alarmChannelState, token string, ready bool, err error) {
	if _, err = s.Store.GetSetting(ctx, store.SettingAlarms, &set); err != nil {
		return
	}
	if _, err = s.Store.GetState(ctx, store.StateAlarms, &st); err != nil {
		return
	}
	token, _, err = s.Store.GetSecret(ctx, store.SecretTelegram)
	return set, st, token, token != "" && set.Address != "", err
}

// alarmRound checks the channel when it is time, looks at the alerts and sends
// what is due.
func (s *Server) alarmRound(ctx context.Context) {
	a := &s.alarms
	a.round.Lock()
	defer a.round.Unlock()
	failed := func(fault, what string, err error) bool {
		if err != nil && ctx.Err() == nil {
			s.alarmLooks(s.Now(), fault)
			s.logAlarms(ctx, what, err)
		}
		return err != nil || ctx.Err() != nil
	}
	set, _, _, ready, err := s.alarmConfig(ctx)
	if failed(api.AlarmLookStore, "read the settings", err) {
		return
	}
	if !ready || !set.Enabled {
		a.looked.Store(&alarmLooked{from: s.Now()})
	}
	if !ready {
		return
	}
	var judge alarmJudge
	looked := set.Enabled && s.Now().Sub(a.began) >= alarmQuietStart
	if looked { // takes seconds in a large fleet: not under mu
		judge.look, err = a.read(ctx)
		judge.failed = failed(api.AlarmLookAlerts, "read the alerts", err)
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	now := s.Now()
	set, st, token, ready, err := s.alarmConfig(ctx) // it may have changed meanwhile
	if failed(api.AlarmLookStore, "read the settings", err) || !ready {
		return
	}
	if set.NamesSince.IsZero() {
		set.NamesSince = now
		if err := s.Store.PutSetting(ctx, store.SettingAlarms, set); err != nil {
			set.NamesSince = time.Time{} // no real name of a removed machine is said
			s.logAlarms(ctx, "keep the names of removed machines", err)
		}
	}
	ch := s.alarmChannel(token, set)
	if c := st.Check; c == nil || now.Sub(c.At) >= alarmCheckEvery || c.At.After(now) {
		s.checkAlarms(ctx, ch, &set, &st)
	}
	if !looked || !set.Enabled {
		return
	}
	if judge.fleet, err = a.fleet(ctx, set); failed(api.AlarmLookStore, "read the machines", err) {
		return
	}
	rows, err := s.Store.Alarms(ctx, now.Add(-alarmOnceKept))
	if failed(api.AlarmLookStore, "read the open alarms", err) {
		return
	}
	judge.learning = now.Sub(a.began) < alarmLearnStart
	seen := alarmsSeen(judge.look, judge.fleet)
	rows = stepAlarms(rows, seen, judge, now)
	// Without a memory of what was sent, nothing is.
	if failed(api.AlarmLookStore, "store the alarms", s.Store.SaveAlarms(ctx, rows)) {
		return
	}
	switch {
	case judge.failed:
	case slices.Contains(judge.look.Unjudged, mcp.Unjudged{Code: mcp.KindScaler}):
		s.alarmLooks(now, api.AlarmLookMachines)
	default:
		s.alarmLooks(now, "")
	}
	var gone []string
	for _, r := range rows {
		for _, it := range r.Items {
			if _, there := judge.fleet.names[it.Machine]; r.Pending != "" && it.Machine != "" && !there {
				gone = append(gone, it.Machine)
			}
		}
	}
	// Without the names the messages go out all the same.
	left, err := s.Store.RemovedMachines(ctx, gone)
	s.logAlarms(ctx, "read the names of removed machines", err)
	judge.fleet.removed = map[string]string{}
	for id, m := range left {
		name := set.Names[id]
		// Its real name only where no other one can have been forgotten.
		if since := set.NamesSince; name == "" && !since.IsZero() && m.At.After(since) && !m.At.After(now) {
			name = alarmShort(m.Name)
		}
		judge.fleet.removed[id] = name
	}
	s.sendAlarms(ctx, ch, &set, &st, rows, seen, judge)
}

// alarmFleet is what the alarms know of the machines. It is read by itself, not
// with the alerts, which may fail as a whole.
type alarmFleet struct {
	names   map[string]api.AlarmMachine // the machines that there are
	stopped map[string]bool             // the same, true for one shut down on purpose; nil: not said
	silent  map[string]bool             // nothing was heard of it for alarmSilent
	removed map[string]string           // short names of removed ones, "" when it can't be said
}

// alarmJudge says what it means that an alert is not among those of a look.
type alarmJudge struct {
	look     mcp.Attention
	fleet    alarmFleet
	failed   bool // there was none
	learning bool // the server has just started
}

// machineKinds are about the state of a machine, by what it reports itself. One
// that was removed or shut down on purpose has none of these problems, and one
// that is silent for a day is told no more. Every other alert outlives its
// machine: it says what happened, or what can still cost money or cut off work.
var machineKinds = []string{mcp.KindMachineOffline, mcp.KindRunnerFailing, mcp.KindAgentBehind, mcp.KindDiskFull, mcp.KindMemoryPressure}

// left: the machine was removed or shut down on purpose, which ends what an
// alert with this code says of its state.
func (f alarmFleet) left(code, machine string) bool {
	stopped, there := f.stopped[machine]
	return machine != "" && f.stopped != nil && (!there || stopped) && slices.Contains(machineKinds, code)
}

// absent is about one thing that an open alarm is about. Only what the look
// could judge is over (SPEC.md §3.11).
func (j alarmJudge) absent(event string, it store.AlarmItem) alarmAbsence {
	if j.fleet.left(it.Code, it.Machine) { // known also when the alerts can't be read
		return absentGone
	}
	if j.failed {
		return absentUnknown
	}
	for _, u := range j.look.Unjudged {
		if (u.Code == it.Code || u.Code == event || u.Code == mcp.KindScaler && !slices.Contains(mcp.AttentionKinds, it.Code)) &&
			(u.Subject == "" || u.Subject == it.Machine || u.Subject == it.ID) {
			if u.Still {
				return absentStill
			}
			return absentUnknown
		}
	}
	if j.learning && event != alarmGuard { // what the guard goes by is stored
		return absentHeld
	}
	return absentGone
}

type alarmKey struct {
	event, machine string
	occurrence     string // of a rule with once
}

func keyOf(a *store.Alarm) alarmKey { return alarmKey{a.Event, a.MachineID, a.Occurrence} }

// alarmSeen is one event as the alerts show it now, by the worst of its codes.
type alarmSeen struct {
	code  string
	rule  alarmRule
	items []store.AlarmItem
	less  []string // ids of items at a lower level: they are still there, and not said
	due   time.Time
}

// has: the alerts show the item, at whatever level.
func (x *alarmSeen) has(id string) bool {
	return x != nil && (slices.Contains(x.less, id) || x.says(id))
}

func (x *alarmSeen) says(id string) bool {
	return x != nil && slices.ContainsFunc(x.items, func(it store.AlarmItem) bool { return it.ID == id })
}

// alertMachines are the ids of the machines that an alert is about, never taken
// from its text.
func alertMachines(a api.ScalerAlert) (ids []string) {
	for _, m := range a.Machines {
		ids = append(ids, m.ID)
	}
	if ids == nil && a.MachineID != "" {
		ids = []string{a.MachineID}
	}
	return ids
}

// alertDue is when Azure turns machines off, zero when the alert doesn't say.
func alertDue(a api.ScalerAlert) (due time.Time) {
	if a.DueAt != nil {
		due = *a.DueAt
	}
	return due
}

// alertOccurrence tells one start, stop or emergency release from the next, ""
// when the alert is about none.
func alertOccurrence(a api.ScalerAlert) string {
	switch {
	case a.ActionID != 0:
		return strconv.FormatInt(a.ActionID, 10)
	case strings.HasPrefix(a.EventID, "active-"): // it lasts
		return ""
	}
	return a.EventID
}

// signInFails: azure_sign_in is raised, not only the certificate of its event.
func signInFails(seen map[alarmKey]*alarmSeen) bool {
	x := seen[alarmKey{event: azureSignIn}]
	return x != nil && x.code == azureSignIn
}

// alarmsSeen sorts the alerts into events, but for those that were ended on
// purpose, as by shutting their machine down.
func alarmsSeen(look mcp.Attention, fleet alarmFleet) map[alarmKey]*alarmSeen {
	out := map[alarmKey]*alarmSeen{}
	for _, it := range look.Items {
		x, machine := &alarmSeen{code: it.Kind, due: it.DueAt.Truncate(time.Second)}, ""
		if it.Kind == mcp.KindScaler {
			x.code = it.Evidence.ScalerCode
		}
		if m := it.Subject.Machine; m != nil {
			machine = m.ID
		}
		if it.Ended || it.Silent || fleet.left(x.code, machine) {
			continue
		}
		x.rule = ruleOf(x.code, it.Severity)
		x.items = alarmItems(it, x, machine)
		if x.rule.fleet {
			machine = ""
		}
		key := alarmKey{event: x.rule.event, machine: machine}
		if x.rule.once {
			key.occurrence = it.Occurrence
		}
		if x.rule.level == alarmNotSent {
			x.items, x.less = nil, itemIDs(x.items)
		}
		if y := out[key]; y != nil {
			if y.rule.rank >= x.rule.rank {
				x, y = y, x
			}
			for _, it := range y.items {
				if y.rule.level != x.rule.level { // a warning beside an alarm
					x.less = append(x.less, it.ID)
				} else if !x.says(it.ID) {
					x.items = append(x.items, it)
				}
			}
			x.less = append(x.less, y.less...)
		}
		out[key] = x
	}
	return out
}

// alarmItems is what the alert counts as. An alert that names several machines
// changes its id with their number, so there it is the machines.
func alarmItems(a mcp.AttentionItem, x *alarmSeen, machine string) (out []store.AlarmItem) {
	switch {
	case x.rule.event == azureSignIn: // one thing, whichever code says it
		return []store.AlarmItem{{ID: azureSignIn, Code: x.code}}
	case x.rule.fleet:
		for _, id := range a.Machines {
			out = append(out, store.AlarmItem{ID: id, Code: x.code, Machine: id})
		}
		if out == nil {
			out = []store.AlarmItem{{ID: x.rule.event, Code: x.code}}
		}
		return out
	case machine == "" && len(a.Machines) > 0:
		machine = a.Machines[0]
	}
	return []store.AlarmItem{{ID: cmp.Or(a.ID, x.code+":"+machine), Code: x.code, Machine: machine}}
}

func itemIDs(items []store.AlarmItem) (ids []string) {
	for _, it := range items {
		ids = append(ids, it.ID)
	}
	return ids
}

// alarmAbsence is what it means that something is not among the alerts.
type alarmAbsence int

const (
	absentGone    alarmAbsence = iota
	absentHeld                 // too soon to say
	absentUnknown              // nobody could tell: it goes on as before
	absentStill                // the newest reading still shows it: so does it
)

// stepAlarms brings the open rows up to what is seen now, says in Pending what
// is due about each, and returns them with the new ones.
func stepAlarms(rows []*store.Alarm, seen map[alarmKey]*alarmSeen, judge alarmJudge, now time.Time) []*store.Alarm {
	open, ended, last := map[alarmKey]bool{}, map[alarmKey]int{}, map[alarmKey]*store.Alarm{}
	signIn := signInFails(seen)
	for _, a := range rows {
		key := keyOf(a)
		if a.Occurrence != "" { // told once, or still to be told
			open[key] = true
			continue
		}
		if !a.OverAt.IsZero() {
			if last[key] = a; a.Act && now.Sub(a.OverAt) < alarmRepeat {
				ended[key]++
			}
			continue
		}
		open[key] = true
		stepAlarm(a, seen[key], judge, signIn, now)
	}
	for key, x := range seen {
		if x.rule.level == alarmNotSent || open[key] {
			continue
		}
		a := &store.Alarm{Event: key.event, MachineID: key.machine, Occurrence: key.occurrence, Code: x.code, Rank: x.rule.rank, Act: x.rule.level == alarmAct, Items: slices.Clone(x.items),
			Pending: store.AlarmNew, FirstSeen: now, Changed: now, DueAt: x.due}
		a.Flapping = a.Act && ended[key] >= alarmPairs
		if l := last[key]; l != nil {
			a.DueTold = l.DueTold
		}
		rows = append(rows, a)
	}
	slices.SortStableFunc(rows, func(a, b *store.Alarm) int {
		return cmp.Or(b.Rank-a.Rank, cmp.Compare(a.Event, b.Event), cmp.Compare(a.MachineID, b.MachineID))
	})
	return rows
}

// stepAlarm does it for one open row. x is nil when the event isn't seen.
func stepAlarm(a *store.Alarm, x *alarmSeen, judge alarmJudge, signIn bool, now time.Time) {
	act, told := x != nil && x.rule.level == alarmAct, !a.LastSent.IsZero()
	// It is over once each thing that it is about is.
	open, unknown, blind := false, false, false
	for i := range a.Items {
		it := &a.Items[i]
		if x.has(it.ID) {
			it.Gone, open = false, true
			continue
		}
		why := judge.absent(a.Event, *it)
		it.Gone = it.Gone || why == absentGone
		blind = blind || why != absentGone
		unknown = unknown || why >= absentUnknown && !it.Gone
		open = open || !it.Gone
	}
	// Back with another due time: that must be told, however often it takes.
	moved := act && told && a.Gone && !x.due.IsZero() && !x.due.Equal(a.DueAt)
	news := false // something that was not told
	if x != nil && (act || !a.Act) {
		for _, it := range x.items {
			i := slices.IndexFunc(a.Items, func(old store.AlarmItem) bool { return old.ID == it.ID })
			if i < 0 {
				i, a.Items = len(a.Items), append(a.Items, it)
			}
			a.Items[i].Code, open = it.Code, true
			a.Items[i].Told = a.Items[i].Told && !moved
			news = news || !a.Items[i].Told
		}
	}
	if open { // else the message that waits still has to name them
		a.Items = slices.DeleteFunc(a.Items, func(it store.AlarmItem) bool { return it.Gone && !it.Told })
	}
	switch {
	case open == a.Gone:
		a.Gone, a.Changed = !a.Gone, now
	case a.Gone && blind, a.Changed.After(now): // what nobody saw is no quiet
		a.Changed = now
	}
	lasted := now.Sub(a.Changed)
	if !a.Gone && x != nil && lasted >= alarmRepeat {
		a.Flapping = false
	}

	worse := act && told && (x.rule.rank > a.Rank || news)
	if act {
		a.DueAt = x.due
	}
	if x != nil && !told && x.rule.level != alarmNotSent && (act || !a.Act) {
		a.Code, a.Rank, a.Act = x.code, x.rule.rank, act
	}
	near := a.Act && !a.Gone && !a.DueAt.IsZero() && !a.DueAt.Equal(a.DueTold) && now.Before(a.DueAt) && a.DueAt.Sub(now) <= alarmDueBefore

	next := ""
	switch {
	case !told || worse:
		next = store.AlarmNew
	case a.Gone && !a.Act:
		if lasted >= alarmSettle && now.Sub(a.LastSent) >= alarmRepeat {
			a.OverAt = a.Changed // nobody is told
		}
	case a.Gone && (!a.Flapping || lasted >= alarmRepeat):
		a.OverAt, next = now, store.AlarmOver
	case near:
		next = store.AlarmDue
	case !a.Act || now.Sub(a.LastSent) < alarmRepeat && !a.LastSent.After(now):
	case judge.fleet.silent[a.MachineID] && slices.Contains(machineKinds, a.Event):
	case signIn && a.Event == alarmGuard && toldAs(cmp.Or(codeOf(x, act), a.Code), true).azure:
	case act, a.Gone, unknown: // not while only an unsent warning is left of it
		next = store.AlarmRepeat
	}
	if next != a.Pending {
		a.Pending, a.Tries = next, 0
	}
}

func codeOf(x *alarmSeen, act bool) string {
	if !act {
		return ""
	}
	return x.code
}

// sendAlarms sends what is due, what sounds first. It stops at the first
// message that is not confirmed.
func (s *Server) sendAlarms(ctx context.Context, ch alarmChannel, set *alarmSettings, st *alarmChannelState, rows []*store.Alarm, seen map[alarmKey]*alarmSeen, judge alarmJudge) {
	// A message says what is so now, else what was told before.
	current := func(a *store.Alarm) *alarmSeen {
		if x := seen[keyOf(a)]; x != nil && a.OverAt.IsZero() && (x.rule.level == alarmAct || x.rule.level == alarmInfo && !a.Act) {
			return x
		}
		return &alarmSeen{code: a.Code, rule: alarmRule{rank: a.Rank, level: map[bool]int{true: alarmAct, false: alarmInfo}[a.Act]}}
	}
	// What the message counts and names: what is open, else all that it was about.
	about := func(a *store.Alarm) []store.AlarmItem {
		x := seen[keyOf(a)]
		open := slices.DeleteFunc(slices.Clone(a.Items), func(it store.AlarmItem) bool {
			return it.Gone || x != nil && slices.Contains(x.less, it.ID) && !x.says(it.ID)
		})
		if len(open) == 0 || !a.OverAt.IsZero() {
			return a.Items
		}
		return open
	}
	note := func(a *store.Alarm) string {
		switch x := seen[keyOf(a)]; {
		case a.Pending == store.AlarmOver && judge.fleet.left(a.Code, a.MachineID):
			return alarmNoteLeft
		case a.Pending == store.AlarmRepeat && !a.Gone && !slices.ContainsFunc(about(a), func(it store.AlarmItem) bool {
			return x.says(it.ID) || judge.absent(a.Event, it) == absentStill
		}):
			return alarmNoteUnseen
		}
		return ""
	}
	left := alarmRoundMax
	send := func(silent bool, batch ...*store.Alarm) bool {
		if len(batch) == 0 {
			return true
		}
		if left--; left < 0 {
			return false
		}
		// One text for each alarm, or for all that happened once and are alike.
		var texts []string
		var told [][]*store.Alarm
		for _, a := range batch {
			x := current(a)
			if a.Occurrence != "" && toldAs(x.code, a.Act).several != "" {
				same := func(b []*store.Alarm) bool { return b[0].Occurrence != "" && current(b[0]).code == x.code }
				if i := slices.IndexFunc(told, same); i >= 0 {
					told[i] = append(told[i], a)
					continue
				}
			}
			told, texts = append(told, []*store.Alarm{a}), append(texts, "")
		}
		for i, list := range told {
			a := list[0]
			x := current(a)
			if len(list) > 1 {
				var items []store.AlarmItem
				for _, b := range list {
					items = append(items, about(b)...)
				}
				texts[i] = alarmSeveral(list, x.code, judge.fleet.affected(items, true))
				continue
			}
			b, items := *a, about(a)
			b.Act = x.rule.level == alarmAct
			texts[i] = alarmText(&b, x.code, judge.fleet.affected(items, false), len(items), note(a))
		}
		// What doesn't fit stays due, for the next round.
		text, fit := alarmSummary(texts)
		batch = slices.Concat(told[:fit]...)
		for _, a := range batch {
			a.Tries++
		}
		if err := s.Store.SaveAlarms(ctx, batch); err != nil {
			s.logAlarms(ctx, "store the alarms", err)
			return false
		}
		if !s.sendAlarm(ctx, ch, set, st, text, silent) {
			return false
		}
		for _, a := range batch {
			x := current(a)
			for _, it := range about(a) {
				a.Items[slices.IndexFunc(a.Items, func(old store.AlarmItem) bool { return old.ID == it.ID })].Told = true
			}
			switch a.Pending {
			case store.AlarmRepeat: // from here on a rise is counted anew
				a.Rank = x.rule.rank
				if !a.Gone {
					a.Items = slices.DeleteFunc(a.Items, func(it store.AlarmItem) bool { return it.Gone })
				}
			case store.AlarmDue:
				a.DueTold = a.DueAt
			case store.AlarmNew:
				a.Rank = max(a.Rank, x.rule.rank)
			}
			a.Code, a.Act = x.code, x.rule.level == alarmAct
			a.Pending, a.Tries, a.LastSent = "", 0, s.Now()
			if a.Occurrence != "" {
				a.OverAt = a.LastSent // it happened, and that is all
			}
		}
		// Confirmed: this must be kept also when the server is stopping.
		err := s.Store.SaveAlarms(context.WithoutCancel(ctx), batch)
		s.logAlarms(ctx, "store the alarms", err)
		s.alarms.pause(ctx)
		return err == nil && ctx.Err() == nil
	}

	again := map[alarmKey]bool{} // it is back before its end was told
	for _, a := range rows {
		if a.OverAt.IsZero() {
			again[keyOf(a)] = true
		}
	}
	var first, alone, once, loud, over, quietOnce, quiet []*store.Alarm
	for _, a := range rows {
		x := current(a)
		switch {
		case a.Pending == "":
		case a.Pending == store.AlarmOver && again[keyOf(a)]:
			first = append(first, a)
		case a.Pending == store.AlarmOver:
			over = append(over, a)
		case a.Occurrence != "" && a.Act:
			once = append(once, a)
		case a.Occurrence != "":
			quietOnce = append(quietOnce, a)
		case x.rule.level != alarmAct:
			quiet = append(quiet, a)
		case toldAs(x.code, true).alone:
			alone = append(alone, a)
		default:
			loud = append(loud, a)
		}
	}
	one := func(silent bool, list []*store.Alarm) bool {
		for _, a := range list {
			if !send(silent, a) {
				return false
			}
		}
		return true
	}
	many := func(silent bool, list []*store.Alarm) bool {
		if len(list) > alarmMany {
			return send(silent, list...)
		}
		return one(silent, list)
	}
	if !one(false, first) || !one(false, alone) {
		return
	}
	if st.Summary {
		if send(len(once)+len(loud) == 0, slices.Concat(once, loud, quietOnce, quiet)...) {
			st.Summary = false
			s.logAlarms(ctx, "store the state", s.Store.PutState(context.WithoutCancel(ctx), store.StateAlarms, st))
		}
		return
	}
	_ = send(false, once...) && many(false, loud) && one(false, over) && send(true, quietOnce...) && many(true, quiet)
}

// sendAlarm sends one message and keeps how it ended. false: not confirmed.
func (s *Server) sendAlarm(ctx context.Context, ch alarmChannel, set *alarmSettings, st *alarmChannelState, text string, silent bool) bool {
	send := func() error {
		err := ch.Send(ctx, text, silent)
		if err != nil && ctx.Err() != nil {
			return &telegram.Error{Problem: telegram.Unclear} // cut off: it may have arrived
		}
		return err
	}
	return s.askAlarms(ctx, ch, set, st, send, func(r *api.AlarmResult) {
		if st.Failure = r; r.Problem == "" {
			st.Failure, st.SentAt = nil, r.At
		}
	})
}

func (s *Server) checkAlarms(ctx context.Context, ch alarmChannel, set *alarmSettings, st *alarmChannelState) bool {
	return s.askAlarms(ctx, ch, set, st, func() error {
		public, err := ch.Check(ctx)
		if err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil || public {
			st.Public = public
		}
		return err
	}, func(r *api.AlarmResult) { st.Check = r })
}

// askAlarms runs one request, unless Telegram wants none yet, and stores its
// result, the time to wait and a new address of the group.
func (s *Server) askAlarms(ctx context.Context, ch alarmChannel, set *alarmSettings, st *alarmChannelState, ask func() error, keep func(*api.AlarmResult)) bool {
	if s.Now().Before(st.Until) {
		return false
	}
	err := ask()
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false // a check that was cut off says nothing of the channel
	}
	now, problem := s.Now().UTC(), string(telegram.ProblemOf(err))
	// At a new address nothing is confirmed but what this request confirms.
	to := ch.Address()
	moved := to != set.Address
	if moved {
		st.Check, st.SentAt, st.MovedAt = nil, time.Time{}, now
	}
	keep(&api.AlarmResult{At: now, Problem: problem})
	st.Until = time.Time{}
	var e *telegram.Error
	if errors.As(err, &e) && e.RetryAfter > 0 {
		st.Until = now.Add(e.RetryAfter)
	}
	if err != nil {
		s.Log.Warn("the alarm channel failed", "problem", problem)
	}
	// What came of it is kept also when the server is stopping.
	kept := context.WithoutCancel(ctx)
	if moved {
		set.Address = to
		token, _, err := s.Store.GetSecret(kept, store.SecretTelegram)
		if err == nil {
			s.alarms.shown.Lock()
			err = s.Store.PutAlarmChannel(kept, token, set, st, false)
			s.alarms.shown.Unlock()
		}
		s.logAlarms(kept, "store the group", err)
	} else {
		s.logAlarms(kept, "store the state", s.Store.PutState(kept, store.StateAlarms, st))
	}
	return err == nil
}

func (s *Server) alarmChannel(token string, set alarmSettings) alarmChannel {
	return telegram.New(token, s.alarms.rt).Group(set.BotID, set.Address)
}

func (s *Server) logAlarms(ctx context.Context, what string, err error) {
	if err != nil && ctx.Err() == nil {
		s.Log.Warn("alarms: could not "+what, "err", err)
	}
}
