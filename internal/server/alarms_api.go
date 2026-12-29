package server

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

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
	set, st, token, _, err := s.alarmConfig(ctx) // without the lock: a round can hold it for long
	if err != nil {
		return api.AlarmStatus{}, err
	}
	out := api.AlarmStatus{Available: !s.alarmsOff(), Enabled: set.Enabled, Missing: alarmMissing(set, st, token), LastLookAt: s.alarms.lookAt.Load(), Machines: []api.AlarmMachine{}, Bot: set.Bot, Group: set.Group, Public: st.Public, LastCheck: st.Check, LastFailure: st.Failure}
	if !st.MovedAt.IsZero() {
		out.MovedAt = &st.MovedAt
	}
	if !st.SentAt.IsZero() {
		out.LastSentAt = &st.SentAt
	}
	if x := s.alarms.setup.Load(); x != nil && s.Now().Before(x.expires) {
		out.Setup = &api.AlarmSetup{Link: telegram.GroupLink(set.Bot, x.code), ExpiresAt: x.expires, Problem: x.problem}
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
	names, err := s.alarmNames(ctx, set)
	if err != nil {
		return out, err
	}
	for _, m := range names {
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
	case st.SentAt.IsZero():
		return "test"
	case !set.Enabled:
		return "enable"
	}
	return ""
}

// alarmNames are the machines by id with the names that messages use.
func (s *Server) alarmNames(ctx context.Context, set alarmSettings) (map[string]api.AlarmMachine, error) {
	machines, err := s.Store.ListMachines(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]api.AlarmMachine{}
	for _, m := range machines {
		own := set.Names[m.ID]
		out[m.ID] = api.AlarmMachine{ID: m.ID, Name: m.DisplayName, Short: cmp.Or(own, alarmName(m.ID, m.DisplayName)), Custom: own != ""}
	}
	return out, nil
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
	return s.changeAlarms(w, r, func(set *alarmSettings, st *alarmChannelState, token string) error {
		known, err := s.alarmNames(r.Context(), *set)
		if err != nil {
			return err
		}
		names := map[string]string{}
		for id, name := range set.Names {
			if _, ok := known[id]; ok {
				names[id] = name
			}
		}
		for id, name := range req.Names {
			name = strings.TrimSpace(name)
			if _, ok := known[id]; !ok {
				return inputErrorf("there is no such machine")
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
		if missing := alarmMissing(*set, *st, token); *req.Enabled && missing != "enable" {
			return inputErrorf("alarms can't be switched on yet: %s is missing", missing)
		}
		set.Enabled, st.Summary = *req.Enabled, *req.Enabled
		s.Log.Info("alarms switched", "enabled", set.Enabled)
		return s.Store.ForgetAlarms(r.Context())
	})
}

// changeAlarms reads the settings, lets f change them and stores them. It
// answers the request itself when that fails.
func (s *Server) changeAlarms(w http.ResponseWriter, r *http.Request, f func(set *alarmSettings, st *alarmChannelState, token string) error) bool {
	s.alarms.mu.Lock()
	defer s.alarms.mu.Unlock()
	set, st, token, _, err := s.alarmConfig(r.Context())
	if err == nil {
		err = f(&set, &st, token)
	}
	if err == nil {
		err = s.storeAlarms(r.Context(), set, st)
	}
	if err != nil {
		s.writeInputOrInternal(w, r, err)
	}
	return err == nil
}

func (s *Server) storeAlarms(ctx context.Context, set alarmSettings, st alarmChannelState) error {
	if err := s.Store.PutSetting(ctx, store.SettingAlarms, set); err != nil {
		return err
	}
	return s.Store.PutState(ctx, stateAlarms, st)
}

// putAlarmToken stores the token once Telegram has said whose it is. Another
// bot isn't in the group, so that is asked for anew.
func (s *Server) putAlarmToken(w http.ResponseWriter, r *http.Request) bool {
	var req api.SetTokenRequest
	if !readObject(w, r, &req, maxJSONBody) {
		return false
	}
	token := strings.TrimSpace(req.Token)
	if !telegram.ValidToken(token) {
		badRequest(w, "That is not a bot token. Copy only the token from @BotFather's message.")
		return false
	}
	bot, err := telegram.New(token, s.alarms.rt).Me(r.Context())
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
	if !s.changeAlarms(w, r, func(set *alarmSettings, st *alarmChannelState, _ string) error {
		if err := s.Store.PutSecret(r.Context(), store.SecretTelegram, token); err != nil {
			return err
		}
		s.alarms.setup.Store(nil)
		s.Log.Info("alarm bot set")
		if set.BotID != bot.ID {
			// They stay on: the next group hears all that is open.
			*set, *st = alarmSettings{BotID: bot.ID, Enabled: set.Enabled, Names: set.Names}, alarmChannelState{}
		}
		set.Bot, st.Check = bot.Username, nil // the group counts again once a check passed
		return nil
	}) {
		return false
	}
	s.alarmRound(r.Context())
	return true
}

func (s *Server) deleteAlarmToken(w http.ResponseWriter, r *http.Request) bool {
	var req api.ClearTokenRequest
	if !s.passwordConfirmed(w, r, &req, func() string { return req.Password }, "alarm token remove") {
		return false
	}
	return s.changeAlarms(w, r, func(set *alarmSettings, st *alarmChannelState, _ string) error {
		if err := s.Store.DeleteSecret(r.Context(), store.SecretTelegram); err != nil {
			return err
		}
		s.alarms.setup.Store(nil)
		s.Log.Info("alarm bot removed")
		*set, *st = alarmSettings{Names: set.Names}, alarmChannelState{}
		return nil
	})
}

// openAlarmSetup makes the one-time code. Only while it is valid does the
// server read the bot's updates, and it only looks for the code.
func (s *Server) openAlarmSetup(w http.ResponseWriter, r *http.Request) bool {
	return s.changeAlarms(w, r, func(_ *alarmSettings, _ *alarmChannelState, token string) error {
		if token == "" {
			return inputErrorf("store the bot's token first")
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
	if old == nil {
		return false
	}
	x := *old
	set, st, token, _, err := s.alarmConfig(ctx)
	if err != nil || token == "" || !s.Now().Before(x.expires) {
		a.setup.Store(nil)
		s.logAlarms(ctx, "read the settings", err)
		return false
	}
	if s.Now().Before(st.Until) {
		return true
	}
	var address, title string
	c := telegram.New(token, a.rt)
	address, title, x.offset, err = c.FindGroup(ctx, set.Bot, x.code, x.offset)
	if err != nil || x.problem != string(telegram.Channel) { // that one stays, for the page to show
		x.problem = string(telegram.ProblemOf(err))
	}
	var e *telegram.Error
	if errors.As(err, &e) && e.RetryAfter > 0 {
		st.Until = s.Now().UTC().Add(e.RetryAfter)
		s.logAlarms(ctx, "store the state", s.Store.PutState(ctx, stateAlarms, st))
	}
	if address == "" {
		a.setup.Store(&x)
		return true
	}
	a.setup.Store(nil) // the code is used up
	set.Address, set.Group = address, clipRunes(mcp.Clean(title), 60)
	st = alarmChannelState{Summary: true}
	if err := errors.Join(s.Store.ForgetAlarms(ctx), s.storeAlarms(ctx, set, st)); err != nil {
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
	ctx := r.Context()
	s.alarms.mu.Lock()
	defer s.alarms.mu.Unlock()
	set, st, token, ready, err := s.alarmConfig(ctx)
	if err != nil {
		s.internalError(w, r, err)
		return false
	}
	if !ready {
		badRequest(w, "Add the bot to a group first.")
		return false
	}
	if s.Now().Before(st.Until) {
		left := st.Until.Sub(s.Now())
		w.Header().Set("Retry-After", strconv.Itoa(int(left.Seconds())+1))
		writeError(w, http.StatusTooManyRequests, "telegram_wait", fmt.Sprintf("Telegram asked for a pause. Try again in %d min.", int(left.Minutes())+1))
		return false
	}
	ch := s.alarmChannel(token, set)
	// How it ended is in the status: last_sent_at or last_failure.
	s.sendAlarm(ctx, ch, &set, &st, "TEST\nThis is a test from AgentSmith. Alarms arrive here. Nothing to do.", false)
	s.checkAlarms(ctx, ch, &set, &st)
	return true
}
