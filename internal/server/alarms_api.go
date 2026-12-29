package server

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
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
	s.alarms.mu.Lock()
	defer s.alarms.mu.Unlock()
	set, st, token, _, err := s.alarmConfig(ctx)
	if err != nil {
		return api.AlarmStatus{}, err
	}
	out := api.AlarmStatus{Available: !s.alarmsOff(), Bot: set.Bot, Group: set.Group, Public: st.Public, LastCheck: st.Check, LastFailure: st.Failure}
	switch {
	case token == "":
		out.Missing = "token"
	case set.Address == "":
		out.Missing = "group"
	case st.Check == nil || st.Check.Problem != "":
		out.Missing = "check"
	case st.SentAt.IsZero():
		out.Missing = "test"
	}
	if !st.MovedAt.IsZero() {
		out.MovedAt = &st.MovedAt
	}
	if !st.SentAt.IsZero() {
		out.LastSentAt = &st.SentAt
	}
	if x := s.alarms.setup; x != nil && s.Now().Before(x.expires) {
		out.Setup = &api.AlarmSetup{Link: telegram.GroupLink(set.Bot, x.code), ExpiresAt: x.expires, Problem: x.problem}
	}
	return out, nil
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
		s.alarms.setup = nil
		s.Log.Info("alarm bot set")
		if set.BotID != bot.ID {
			*set, *st = alarmSettings{BotID: bot.ID}, alarmChannelState{}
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
		s.alarms.setup = nil
		s.Log.Info("alarm bot removed")
		*set, *st = alarmSettings{}, alarmChannelState{}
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
		s.alarms.setup = &alarmSetup{code: rand.Text(), expires: s.Now().UTC().Add(alarmSetupFor)}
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
	x := a.setup
	if x == nil {
		return false
	}
	set, st, token, _, err := s.alarmConfig(ctx)
	if err != nil || token == "" || !s.Now().Before(x.expires) {
		a.setup = nil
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
		return true
	}
	a.setup = nil // the code is used up
	set.Address, set.Group = address, clipRunes(mcp.Clean(title), 60)
	st = alarmChannelState{}
	if err := s.storeAlarms(ctx, set, st); err != nil {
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
	s.sendAlarm(ctx, ch, &set, &st, "TEST\nThis is a test from AgentSmith. It sends no alarms yet. Nothing to do.", false)
	s.checkAlarms(ctx, ch, &set, &st)
	return true
}
