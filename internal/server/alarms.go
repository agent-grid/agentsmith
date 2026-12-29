package server

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/telegram"
)

// The channel for alarms (SPEC.md §3.11): its setup, a test message, and a
// check every 10 minutes. No alert is sent through it yet.

const (
	alarmCheckEvery = 10 * time.Minute
	alarmLookEvery  = time.Minute // whether something is due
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
	BotID   int64  `json:"bot_id,omitempty"`
	Bot     string `json:"bot,omitempty"`
	Address string `json:"address,omitempty"`
	Group   string `json:"group,omitempty"`
}

// alarmChannelState is what is known of the channel, in the state table.
type alarmChannelState struct {
	Check   *api.AlarmResult `json:"check,omitempty"`
	Failure *api.AlarmResult `json:"failure,omitempty"`
	Public  bool             `json:"public,omitempty"`
	MovedAt time.Time        `json:"moved_at,omitzero"` // the group got a new address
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
	rt   http.RoundTripper // for tests; nil is the network
	wake chan struct{}

	mu    sync.Mutex // one request or change of the settings at a time
	setup atomic.Pointer[alarmSetup]
	// Telegram's time to wait for a bot whose token was not stored.
	waitBot   string
	waitUntil time.Time
}

func (s *Server) initAlarms() {
	s.alarms.wake = make(chan struct{}, 1)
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

// alarmRound checks the channel when it is time.
func (s *Server) alarmRound(ctx context.Context) {
	s.alarms.mu.Lock()
	defer s.alarms.mu.Unlock()
	set, st, token, ready, err := s.alarmConfig(ctx)
	if err != nil || !ready {
		s.logAlarms(ctx, "read the settings", err)
		return
	}
	if now, c := s.Now(), st.Check; c == nil || now.Sub(c.At) >= alarmCheckEvery || c.At.After(now) {
		s.checkAlarms(ctx, s.alarmChannel(token, set), &set, &st)
	}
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
			err = s.Store.PutAlarmChannel(kept, token, set, st)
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
