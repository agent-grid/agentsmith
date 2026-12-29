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
	alarmMany       = 3                // more new alarms than this go out as one message
	alarmOnceKept   = 48 * time.Hour   // what happened once is known for longer than its alert is listed, a day
	alarmRoundMax   = 15               // messages; Telegram takes 20 a minute in a group
	alarmSetupFor   = 10 * time.Minute
	alarmSetupEvery = 3 * time.Second
	alarmTestLimit  = time.Minute // of a test message with its check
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
	Names   map[string]string `json:"names,omitempty"` // short ones, by machine id
	BotID   int64             `json:"bot_id,omitempty"`
	Bot     string            `json:"bot,omitempty"`
	Address string            `json:"address,omitempty"`
	Group   string            `json:"group,omitempty"`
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
	pause func(context.Context) // between two messages
	wake  chan struct{}
	began time.Time // the server's start

	mu     sync.Mutex   // one round, request or change of the settings at a time
	shown  sync.RWMutex // for the status: the settings and the link change together, never while Telegram is asked
	setup  atomic.Pointer[alarmSetup]
	lookAt atomic.Pointer[time.Time] // when the alerts were last read
	// Telegram's time to wait for a bot whose token was not stored.
	waitBot   string
	waitUntil time.Time
}

func (s *Server) initAlarms() {
	s.alarms.read, s.alarms.wake, s.alarms.began = s.attention, make(chan struct{}, 1), s.Now()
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
	set, _, _, ready, err := s.alarmConfig(ctx)
	if err != nil || !ready {
		s.logAlarms(ctx, "read the settings", err)
		return
	}
	a, now := &s.alarms, s.Now()
	var look mcp.Attention
	looked := set.Enabled && now.Sub(a.began) >= alarmQuietStart
	if looked { // takes seconds in a large fleet: not under the lock
		look, err = a.read(ctx)
		s.logAlarms(ctx, "read the alerts", err)
	}
	failed := err != nil

	a.mu.Lock()
	defer a.mu.Unlock()
	set, st, token, ready, err := s.alarmConfig(ctx) // it may have changed meanwhile
	if err != nil || !ready || ctx.Err() != nil {
		s.logAlarms(ctx, "read the settings", err)
		return
	}
	ch := s.alarmChannel(token, set)
	if c := st.Check; c == nil || now.Sub(c.At) >= alarmCheckEvery || c.At.After(now) {
		s.checkAlarms(ctx, ch, &set, &st)
	}
	if !looked || !set.Enabled {
		return
	}
	if !failed {
		a.lookAt.Store(&now)
	}
	rows, err := s.Store.Alarms(ctx, now.Add(-alarmOnceKept))
	if err != nil {
		s.logAlarms(ctx, "read the open alarms", err)
		return
	}
	seen := alarmsSeen(look.Items)
	rows = stepAlarms(rows, seen, func(event string) alarmAbsence {
		switch {
		case failed || len(look.Items) >= attnMaxItems || !alarmLooked(look, event):
			return absentUnknown
		case event == alarmGuard && signInFails(seen):
			return absentHeld
		case event != alarmGuard && now.Sub(a.began) < alarmLearnStart: // what the guard goes by is stored
			return absentHeld
		}
		return absentGone
	}, now)
	if err := s.Store.SaveAlarms(ctx, rows); err != nil {
		s.logAlarms(ctx, "store the alarms", err)
		return
	}
	s.sendAlarms(ctx, ch, &set, &st, rows, seen)
}

// alarmLooked: the alerts that event comes from could be read.
func alarmLooked(look mcp.Attention, event string) bool {
	kind := event
	if !slices.Contains(mcp.AttentionKinds, event) {
		kind = mcp.KindScaler
	}
	if kind != mcp.KindScaler && !strings.HasPrefix(kind, "burst_") {
		return true // reading any other fails as a whole
	}
	return slices.ContainsFunc(look.Checked, func(c mcp.Checked) bool { return c.Kind == kind && c.DataAt != nil })
}

type alarmKey struct {
	event, machine string
	occurrence     string // of a rule with once
}

func keyOf(a *store.Alarm) alarmKey { return alarmKey{a.Event, a.MachineID, a.Occurrence} }

// alarmSeen is one event as the alerts show it now, by the worst of its codes.
type alarmSeen struct {
	code     string
	rule     alarmRule
	machines []string
	due      time.Time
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

func alarmsSeen(items []mcp.AttentionItem) map[alarmKey]*alarmSeen {
	out := map[alarmKey]*alarmSeen{}
	for _, it := range items {
		x, machine := &alarmSeen{code: it.Kind, machines: it.Machines, due: it.DueAt.Truncate(time.Second)}, ""
		if it.Kind == mcp.KindScaler {
			x.code = it.Evidence.ScalerCode
		}
		if m := it.Subject.Machine; m != nil {
			machine = m.ID
			if x.machines == nil {
				x.machines = []string{m.ID}
			}
		}
		if x.rule = ruleOf(x.code, it.Severity); x.rule.fleet {
			machine = ""
		}
		key := alarmKey{event: x.rule.event, machine: machine}
		if x.rule.once {
			key.occurrence = it.Occurrence
		}
		if y := out[key]; y != nil {
			if y.rule.rank >= x.rule.rank {
				x, y = y, x
			}
			if y.rule.level == x.rule.level { // not those of a warning beside an alarm
				x.machines = joinIDs(x.machines, y.machines)
			}
		}
		out[key] = x
	}
	return out
}

// joinIDs is a and what b adds to it, in order.
func joinIDs(a, b []string) []string {
	out := slices.Clone(a)
	for _, id := range b {
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// alarmAbsence is what it means that an open event is not among the alerts.
type alarmAbsence int

const (
	absentGone    alarmAbsence = iota
	absentHeld                 // it may still be so, and something else says more
	absentUnknown              // nobody could look: it goes on as before
)

// stepAlarms brings the open rows up to what is seen now, says in Pending what
// is due about each, and returns them with the new ones.
func stepAlarms(rows []*store.Alarm, seen map[alarmKey]*alarmSeen, absent func(event string) alarmAbsence, now time.Time) []*store.Alarm {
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
		x, why := seen[key], absentGone
		if x == nil {
			why = absent(a.Event)
		}
		stepAlarm(a, x, why, signIn, now)
	}
	for key, x := range seen {
		if x.rule.level == alarmNotSent || open[key] {
			continue
		}
		a := &store.Alarm{Event: key.event, MachineID: key.machine, Occurrence: key.occurrence, Code: x.code, Rank: x.rule.rank, Act: x.rule.level == alarmAct, Machines: x.machines,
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

// stepAlarm does it for one open row. x is nil when the event isn't seen, and
// why says what that means.
func stepAlarm(a *store.Alarm, x *alarmSeen, why alarmAbsence, signIn bool, now time.Time) {
	act, told := x != nil && x.rule.level == alarmAct, !a.LastSent.IsZero()
	back := x != nil && a.Gone
	switch {
	case back || x == nil && why == absentGone && !a.Gone:
		a.Gone, a.Changed = !a.Gone, now
	case a.Gone && why != absentGone, a.Changed.After(now): // what nobody saw is no quiet
		a.Changed = now
	}
	lasted := now.Sub(a.Changed)
	if !a.Gone && x != nil && lasted >= alarmRepeat {
		a.Flapping = false
	}

	worse := act && told && (x.rule.rank > a.Rank || len(joinIDs(a.Machines, x.machines)) > len(a.Machines) || back && !x.due.IsZero() && !x.due.Equal(a.DueAt))
	if act {
		a.DueAt = x.due
	}
	if x != nil && !told && x.rule.level != alarmNotSent && (act || !a.Act) {
		a.Code, a.Rank, a.Act, a.Machines = x.code, x.rule.rank, act, x.machines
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
	case signIn && a.Event == alarmGuard && toldAs(cmp.Or(codeOf(x, act), a.Code), true).azure:
	case act, a.Gone, why == absentUnknown, why == absentHeld && a.Event == alarmGuard:
		if x == nil || act { // not while only an unsent warning is left of it
			next = store.AlarmRepeat
		}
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
func (s *Server) sendAlarms(ctx context.Context, ch alarmChannel, set *alarmSettings, st *alarmChannelState, rows []*store.Alarm, seen map[alarmKey]*alarmSeen) {
	names, err := s.alarmNames(ctx, *set)
	if err != nil {
		s.logAlarms(ctx, "read the names", err)
		return
	}
	// A message says what is so now, else what was told before.
	current := func(a *store.Alarm) *alarmSeen {
		if x := seen[keyOf(a)]; x != nil && a.OverAt.IsZero() && (x.rule.level == alarmAct || x.rule.level == alarmInfo && !a.Act) {
			return x
		}
		return &alarmSeen{code: a.Code, machines: a.Machines, rule: alarmRule{rank: a.Rank, level: map[bool]int{true: alarmAct, false: alarmInfo}[a.Act]}}
	}
	left := alarmRoundMax
	send := func(silent bool, batch ...*store.Alarm) bool {
		if len(batch) == 0 {
			return true
		}
		if left--; left < 0 {
			return false
		}
		var texts []string
		together := map[string][]*store.Alarm{}
		for _, a := range batch {
			if x := current(a); a.Occurrence != "" && toldAs(x.code, a.Act).several != "" {
				together[x.code] = append(together[x.code], a)
			}
		}
		for _, a := range batch {
			a.Tries++
			x := current(a)
			short := func(a *store.Alarm) (out []string) {
				for _, id := range current(a).machines {
					out = append(out, cmp.Or(names[id].Short, alarmName(id, ""))) // it may be removed meanwhile
				}
				return out
			}
			if same := together[x.code]; a.Occurrence != "" && len(same) > 1 {
				if a == same[0] {
					var machines []string
					for _, b := range same {
						machines = append(machines, short(b)...)
					}
					texts = append(texts, alarmSeveral(same, x.code, machines))
				}
				continue
			}
			b := *a
			b.Act = x.rule.level == alarmAct
			texts = append(texts, alarmText(&b, x.code, short(a)))
		}
		if err := s.Store.SaveAlarms(ctx, batch); err != nil {
			s.logAlarms(ctx, "store the alarms", err)
			return false
		}
		if !s.sendAlarm(ctx, ch, set, st, alarmSummary(texts), silent) {
			return false
		}
		for _, a := range batch {
			x := current(a)
			switch a.Pending {
			case store.AlarmRepeat: // from here on a rise is counted anew
				a.Rank, a.Machines = x.rule.rank, x.machines
			case store.AlarmDue:
				a.DueTold = a.DueAt
			case store.AlarmNew:
				a.Rank, a.Machines = max(a.Rank, x.rule.rank), joinIDs(a.Machines, x.machines)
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
