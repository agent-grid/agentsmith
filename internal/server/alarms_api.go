package server

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/telegram"
)

// Settings → Alarms (SPEC.md §3.11). Every answer is an AlarmStatus.

func (s *Server) initAlarmsAPI() {
	write := func(f func(http.ResponseWriter, *http.Request) bool) http.HandlerFunc {
		return s.requireSession(func(w http.ResponseWriter, r *http.Request) {
			if s.alarmsOff() {
				writeError(w, http.StatusForbidden, "forbidden", "A demo or development server sends no alarms.")
				return
			}
			if f(w, r) {
				s.handleAlarms(w, r)
			}
		})
	}
	s.mux.HandleFunc("GET /api/ui/alarms", s.requireSession(s.handleAlarms))
	s.mux.HandleFunc("PATCH /api/ui/alarms", write(s.patchAlarms))
	s.mux.HandleFunc("PUT /api/ui/alarms/token", write(s.putAlarmToken))
	s.mux.HandleFunc("DELETE /api/ui/alarms/token", write(s.deleteAlarmToken))
	s.mux.HandleFunc("POST /api/ui/alarms/group", write(s.openAlarmSetup))
	s.mux.HandleFunc("POST /api/ui/alarms/test", write(s.testAlarms))
}

func (s *Server) handleAlarms(w http.ResponseWriter, r *http.Request) {
	out, err := s.alarmStatus(r.Context())
	if err != nil {
		s.internalError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store") // the link holds the code
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) alarmStatus(ctx context.Context) (api.AlarmStatus, error) {
	// Without mu, which is held while Telegram is asked.
	s.alarms.shown.RLock()
	x := s.alarms.setup.Load()
	set, st, token, ready, err := s.alarmConfig(ctx)
	s.alarms.shown.RUnlock()
	if err != nil {
		return api.AlarmStatus{}, err
	}
	out := api.AlarmStatus{Available: !s.alarmsOff(), Enabled: set.Enabled, Missing: alarmMissing(set, st, token), Machines: []api.AlarmMachine{}, Bot: set.Bot, Group: set.Group, Public: st.Public, LastCheck: st.Check, LastFailure: st.Failure}
	if l := s.alarms.looked.Load(); l != nil && !l.at.IsZero() {
		out.LastLookAt = &l.at
	}
	if out.Available && ready && set.Enabled {
		out.LookProblem = s.alarmLate()
	}
	if !st.GroupAt.IsZero() {
		out.GroupAt = &st.GroupAt
	}
	if !st.MovedAt.IsZero() {
		out.MovedAt = &st.MovedAt
	}
	if !st.SentAt.IsZero() {
		out.LastSentAt = &st.SentAt
	}
	if x != nil {
		out.Setup = &api.AlarmSetup{ExpiresAt: x.expires, Problem: x.problem}
		if !x.ended && s.Now().Before(x.expires) {
			out.Setup.Link = telegram.GroupLink(set.Bot, x.code)
		} else if !x.ended {
			out.Setup.Problem = alarmExpired
		}
	}
	rows, err := s.Store.Alarms(ctx, s.Now())
	if err != nil {
		return out, err
	}
	for _, a := range rows {
		if a.OverAt.IsZero() {
			out.Open++
		}
		if a.Pending != "" {
			out.Waiting++
		}
	}
	fleet, err := s.alarmFleet(ctx, set)
	if err != nil {
		return out, err
	}
	for _, m := range fleet.names {
		out.Machines = append(out.Machines, m)
	}
	slices.SortFunc(out.Machines, func(a, b api.AlarmMachine) int { return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID)) })
	return out, nil
}

func alarmMissing(set alarmSettings, st alarmChannelState, token string) string {
	switch {
	case token == "":
		return "token"
	case set.Address == "":
		return "group"
	case st.Check == nil || st.Check.Problem != "":
		return "check"
	case st.SentAt.IsZero() || st.Failure != nil: // the newest message counts
		return "test"
	case !set.Enabled:
		return "enable"
	}
	return ""
}

// alarmFleet reads the machines, and what a message calls them.
func (s *Server) alarmFleet(ctx context.Context, set alarmSettings) (f alarmFleet, err error) {
	machines, err := s.Store.ListMachines(ctx)
	if err != nil {
		return f, err
	}
	now := s.Now()
	f.names, f.stopped, f.silent = map[string]api.AlarmMachine{}, map[string]bool{}, map[string]bool{}
	for _, m := range machines {
		own, usual := set.Names[m.ID], alarmName(m.ID, m.DisplayName)
		f.names[m.ID] = api.AlarmMachine{ID: m.ID, Name: m.DisplayName, Short: cmp.Or(own, usual), Default: usual, Custom: own != ""}
		f.stopped[m.ID] = m.StopMark(now) != nil
		if heard := m.LastSeenAt; heard != nil {
			if r := m.Rejected; r != nil && r.LastAt.After(*heard) {
				heard = &r.LastAt // it calls, and is refused
			}
			f.silent[m.ID] = now.Sub(*heard) >= alarmSilent
		}
	}
	return f, nil
}

// patchAlarms switches the alarms on or off and sets short names.
func (s *Server) patchAlarms(w http.ResponseWriter, r *http.Request) bool {
	var req api.AlarmPatch
	if !readObject(w, r, &req, maxJSONBody) {
		return false
	}
	if req.Enabled != nil && !*req.Enabled && !s.checkPassword(w, r, nil, func() string { return req.Password }, "alarms off") {
		return false
	}
	return s.changeAlarms(w, r, func(set *alarmSettings, st *alarmChannelState, token *string) error {
		fleet, err := s.alarmFleet(r.Context(), *set)
		if err != nil {
			return err
		}
		known := fleet.names
		// Those of removed machines stay: a message may still be about one.
		names := maps.Clone(set.Names)
		if names == nil {
			names = map[string]string{}
		}
		for id, name := range req.Names {
			name = strings.TrimSpace(name)
			if _, ok := known[id]; !ok {
				continue // removed meanwhile, which must not stop the others
			}
			if delete(names, id); name == "" {
				continue
			}
			if !alarmNameRE.MatchString(name) || addressRE.MatchString(name) {
				return inputErrorf("a name has 1 to %d letters, digits, spaces, - or _, and is no address", alarmNameMax)
			}
			names[id] = name
		}
		set.Names = names
		if req.Enabled == nil || *req.Enabled == set.Enabled {
			return nil
		}
		if missing := alarmMissing(*set, *st, *token); *req.Enabled && missing != "enable" {
			return inputErrorf("alarms can't be switched on yet: %s is missing", missing)
		}
		set.Enabled, st.Summary = *req.Enabled, *req.Enabled
		s.Log.Info("alarms switched", "enabled", set.Enabled)
		return nil
	})
}

const (
	alarmExpired = "expired"
	alarmUnsaved = "unsaved" // the server's own write failed
)

// changeAlarms reads the settings, lets f change them and stores them, all or
// nothing. It answers the request itself when that fails.
func (s *Server) changeAlarms(w http.ResponseWriter, r *http.Request, f func(set *alarmSettings, st *alarmChannelState, token *string) error) bool {
	s.alarms.mu.Lock()
	defer s.alarms.mu.Unlock()
	err := func() error {
		s.alarms.shown.Lock()
		defer s.alarms.shown.Unlock()
		link := s.alarms.setup.Load()
		set, st, token, _, err := s.alarmConfig(r.Context())
		was := set.Enabled
		if err == nil {
			err = f(&set, &st, &token)
		}
		if err == nil {
			err = s.Store.PutAlarmChannel(r.Context(), token, set, st, set.Enabled != was)
		}
		if err != nil {
			s.alarms.setup.Store(link)
		}
		return err
	}()
	if err != nil {
		s.writeInputOrInternal(w, r, err)
	}
	return err == nil
}

// alarmPassword asks for the admin password once there is a group: a signed-in
// browser alone must not turn the alarms away from it. free: there is none yet.
func (s *Server) alarmPassword(w http.ResponseWriter, r *http.Request, password, what string) (free, ok bool) {
	set, _, _, _, err := s.alarmConfig(r.Context())
	if err != nil {
		s.internalError(w, r, err)
		return false, false
	}
	if set.Address == "" {
		return true, true
	}
	return false, s.checkPassword(w, r, nil, func() string { return password }, what)
}

var errAlarmGroupNow = inputErrorf("a group was set meanwhile: try again")

// alarmWait answers for a request that Telegram doesn't want before until.
func (s *Server) alarmWait(w http.ResponseWriter, until time.Time) bool {
	left := until.Sub(s.Now())
	if left <= 0 {
		return false
	}
	w.Header().Set("Retry-After", strconv.Itoa(int(left.Seconds())+1))
	writeError(w, http.StatusTooManyRequests, "telegram_wait", fmt.Sprintf("Telegram asked for a pause. Try again in %d min.", int(left.Minutes())+1))
	return true
}

// putAlarmToken stores the token once Telegram has said whose it is. Another
// bot isn't in the group, so that is asked for anew.
func (s *Server) putAlarmToken(w http.ResponseWriter, r *http.Request) bool {
	var req api.AlarmToken
	if !readObject(w, r, &req, maxJSONBody) {
		return false
	}
	token := strings.TrimSpace(req.Token)
	if !telegram.ValidToken(token) {
		badRequest(w, "That is not a bot token. Copy only the token from @BotFather's message.")
		return false
	}
	free, ok := s.alarmPassword(w, r, req.Password, "alarm token replace")
	if !ok {
		return false
	}
	bot, answered, err := s.askAlarmBot(w, r, token)
	if answered {
		return false
	}
	switch p := telegram.ProblemOf(err); {
	case p == telegram.Token:
		badRequest(w, "Telegram doesn't know this token. Copy it again from @BotFather.")
		return false
	case p != "":
		writeError(w, http.StatusBadGateway, "telegram_"+string(p), "Telegram could not confirm the token, so it was not stored. Try again.")
		return false
	case !bot.CanJoinGroups:
		badRequest(w, "This bot may not join groups. Send /setjoingroups to @BotFather, choose the bot, then Enable.")
		return false
	}
	if !s.changeAlarms(w, r, func(set *alarmSettings, st *alarmChannelState, stored *string) error {
		if free && set.Address != "" {
			return errAlarmGroupNow
		}
		s.alarms.setup.Store(nil)
		*stored = token
		if set.BotID != bot.ID {
			// They stay on: the next group hears all that is open.
			*set, *st = alarmSettings{BotID: bot.ID, Enabled: set.Enabled, Names: set.Names, NamesSince: set.NamesSince}, alarmChannelState{}
		}
		set.Bot, st.Check = bot.Username, nil // the group counts again once a check passed
		return nil
	}) {
		return false
	}
	s.Log.Info("alarm bot set")
	s.alarmRound(r.Context())
	return true
}

// askAlarmBot asks whose token it is, unless Telegram wants no request for that
// bot yet; it has answered then. A token starts with its bot's number.
func (s *Server) askAlarmBot(w http.ResponseWriter, r *http.Request, token string) (bot telegram.Bot, answered bool, err error) {
	a := &s.alarms
	a.mu.Lock()
	defer a.mu.Unlock()
	set, st, _, _, err := s.alarmConfig(r.Context())
	if err != nil {
		s.internalError(w, r, err)
		return bot, true, nil
	}
	id, _, _ := strings.Cut(token, ":")
	same := id == strconv.FormatInt(set.BotID, 10)
	if same && s.alarmWait(w, st.Until) || id == a.waitBot && s.alarmWait(w, a.waitUntil) {
		return bot, true, nil
	}
	bot, err = telegram.New(token, a.rt).Me(r.Context())
	var e *telegram.Error
	if errors.As(err, &e) && e.RetryAfter > 0 {
		a.waitBot, a.waitUntil = id, s.Now().UTC().Add(e.RetryAfter)
		if same {
			st.Until = a.waitUntil
			kept := context.WithoutCancel(r.Context())
			s.logAlarms(kept, "store the state", s.Store.PutState(kept, store.StateAlarms, st))
		}
		return bot, s.alarmWait(w, a.waitUntil), nil
	}
	return bot, false, err
}

func (s *Server) deleteAlarmToken(w http.ResponseWriter, r *http.Request) bool {
	var req api.ClearTokenRequest
	if !s.passwordConfirmed(w, r, &req, func() string { return req.Password }, "alarm token remove") {
		return false
	}
	if !s.changeAlarms(w, r, func(set *alarmSettings, st *alarmChannelState, token *string) error {
		s.alarms.setup.Store(nil)
		*token, *set, *st = "", alarmSettings{Names: set.Names, NamesSince: set.NamesSince}, alarmChannelState{}
		return nil
	}) {
		return false
	}
	s.Log.Info("alarm bot removed")
	return true
}

// openAlarmSetup makes the one-time code. Only while it is valid does the
// server read the bot's updates, and it only looks for the code.
func (s *Server) openAlarmSetup(w http.ResponseWriter, r *http.Request) bool {
	var req api.AlarmConfirm
	if !readObject(w, r, &req, maxJSONBody) {
		return false
	}
	free, ok := s.alarmPassword(w, r, req.Password, "alarm group change")
	if !ok {
		return false
	}
	return s.changeAlarms(w, r, func(set *alarmSettings, _ *alarmChannelState, token *string) error {
		if *token == "" {
			return inputErrorf("store the bot's token first")
		}
		if free && set.Address != "" {
			return errAlarmGroupNow
		}
		s.alarms.setup.Store(&alarmSetup{code: rand.Text(), expires: s.Now().UTC().Add(alarmSetupFor)})
		select {
		case s.alarms.wake <- struct{}{}:
		default:
		}
		return nil
	})
}

// findAlarmGroup looks once for the group with the code. It is false when none
// is looked for any more.
func (s *Server) findAlarmGroup(ctx context.Context) bool {
	a := &s.alarms
	a.mu.Lock()
	defer a.mu.Unlock()
	old := a.setup.Load()
	if old == nil || old.ended {
		return false
	}
	x := *old
	defer func() { // the status reads it without the lock
		if a.setup.Load() == old {
			a.setup.Store(&x)
		}
	}()
	if !s.Now().Before(x.expires) {
		x.ended, x.problem = true, alarmExpired
		return false
	}
	set, st, token, _, err := s.alarmConfig(ctx)
	if err != nil || token == "" {
		s.logAlarms(ctx, "read the settings", err)
		return err != nil
	}
	if s.Now().Before(st.Until) {
		return true
	}
	var address, title string
	c := telegram.New(token, a.rt)
	find, stop := context.WithTimeout(ctx, x.expires.Sub(s.Now()))
	address, title, x.offset, err = c.FindGroup(find, set.Bot, x.code, x.offset)
	stop()
	p := telegram.ProblemOf(err)
	x.problem = string(p)
	var e *telegram.Error
	if errors.As(err, &e) && e.RetryAfter > 0 {
		st.Until = s.Now().UTC().Add(e.RetryAfter)
		s.logAlarms(ctx, "store the state", s.Store.PutState(ctx, store.StateAlarms, st))
	}
	if !s.Now().Before(x.expires) { // also with a group: the answer came too late
		x.ended, x.problem = true, alarmExpired
		return false
	}
	if p == telegram.Channel || p == telegram.Seen {
		x.ended = true // others may know the code now
		return false
	}
	if address == "" {
		return true
	}
	set.Address, set.Group = address, clipRunes(mcp.Clean(title), 60)
	st = alarmChannelState{Summary: true, GroupAt: s.Now().UTC()}
	var after *alarmSetup // none: the code is used up
	a.shown.Lock()
	if err = s.Store.PutAlarmChannel(ctx, token, set, st, true); err != nil {
		after = &alarmSetup{expires: x.expires, ended: true, problem: alarmUnsaved}
	}
	a.setup.Store(after)
	a.shown.Unlock()
	if err != nil {
		s.logAlarms(ctx, "store the group", err)
		return false
	}
	s.Log.Info("alarm group set")
	s.checkAlarms(ctx, c.Group(set.BotID, address), &set, &st)
	return false
}

func clipRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

func (s *Server) testAlarms(w http.ResponseWriter, r *http.Request) bool {
	// Only once the body is read does the server notice that the browser left.
	if _, err := io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, maxJSONBody)); err != nil {
		badRequest(w, "The request could not be read.")
		return false
	}
	s.alarms.mu.Lock()
	defer s.alarms.mu.Unlock()
	if r.Context().Err() != nil {
		return false // left while it waited: nothing was sent
	}
	// Once it is sent, its result is kept, also when the browser has left.
	ctx, stop := context.WithTimeout(context.WithoutCancel(r.Context()), alarmTestLimit)
	defer stop()
	set, st, token, ready, err := s.alarmConfig(ctx)
	if err != nil {
		s.internalError(w, r, err)
		return false
	}
	if !ready {
		badRequest(w, "Add the bot to a group first.")
		return false
	}
	if s.alarmWait(w, st.Until) {
		return false
	}
	ch := s.alarmChannel(token, set)
	// How it ended is in the status: last_sent_at or last_failure.
	s.sendAlarm(ctx, ch, &set, &st, "TEST\nThis is a test from AgentSmith. Alarms arrive here. Nothing to do.", false)
	s.checkAlarms(ctx, ch, &set, &st)
	return true
}
