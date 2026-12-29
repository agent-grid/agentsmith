package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

// soundEnv is a server with a fake clock, a fake Telegram and alerts that the
// test makes up. Each round is one minute.
type soundEnv struct {
	*testEnv
	alerts []mcp.AttentionItem
	fault  error // of reading the alerts
	blind  bool  // the scaler's alerts could not be worked out
	unsure []mcp.Unjudged
	fleet  map[string]bool // alarmFleet.stopped; nil: not said
	down   int             // so many messages fail
	got    []string
	sent   func()   // called when a message was taken
	other  []string // methods that would change or remove a message
}

func newSoundEnv(t *testing.T) *soundEnv {
	e := &soundEnv{testEnv: newTestEnv(t)}
	e.freeze()
	e.ok(e.st.PutSecret(t.Context(), store.SecretTelegram, alarmToken))
	e.ok(e.st.PutSetting(t.Context(), store.SettingAlarms, alarmSettings{Enabled: true, BotID: 5, Bot: "fake_bot", Address: "-100", Group: "CI"}))
	e.restart()
	e.advance(alarmLearnStart)
	return e
}

func (e *soundEnv) ok(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

// restart is a new server process on the same database.
func (e *soundEnv) restart() {
	e.t.Helper()
	srv, err := New(e.srv.Cfg, e.st, e.srv.Log)
	e.ok(err)
	srv.Now = e.now
	srv.alarms.rt, srv.alarms.pause, srv.alarms.began = e, func(context.Context) {}, e.now()
	srv.alarms.read = func(context.Context) (mcp.Attention, error) {
		unsure := slices.Clone(e.unsure)
		if e.blind {
			unsure = append(unsure, mcp.Unjudged{Code: mcp.KindScaler})
		}
		if slices.ContainsFunc(e.alerts, func(it mcp.AttentionItem) bool { return it.Evidence.ScalerCode == azureSignIn }) {
			unsure = append(unsure, mcp.Unjudged{Code: alarmGuard}) // as guardAlerts says it for each machine
		}
		return mcp.Attention{Items: e.alerts, Unjudged: unsure}, e.fault
	}
	srv.alarms.fleet = func(ctx context.Context, set alarmSettings) (alarmFleet, error) {
		f, err := srv.alarmFleet(ctx, set)
		f.stopped = e.fleet
		return f, err
	}
	e.srv = srv
	if got := e.round(); len(got) > 0 {
		e.t.Fatalf("sent before the machines could report: %q", got)
	}
	e.advance(alarmQuietStart - alarmLookEvery)
}

// round is the next look, a minute later, and returns what arrived.
func (e *soundEnv) round(alerts ...mcp.AttentionItem) []string {
	e.advance(alarmLookEvery)
	e.alerts, e.got = alerts, nil
	e.srv.alarmRound(e.t.Context())
	return e.got
}

// rounds are n looks at the same alerts.
func (e *soundEnv) rounds(n int, alerts ...mcp.AttentionItem) (all []string) {
	for range n {
		all = append(all, e.round(alerts...)...)
	}
	return all
}

// want compares what arrived with one "sound|part" or "silent|part" each.
func (e *soundEnv) want(step string, got []string, want ...string) {
	e.t.Helper()
	same := len(got) == len(want)
	for i := 0; same && i < len(want); i++ {
		sound, part, _ := strings.Cut(want[i], "|")
		same = strings.HasPrefix(got[i], sound+"|") && strings.Contains(got[i], part)
	}
	if !same {
		e.t.Fatalf("%s: got %q, want %q", step, got, want)
	}
	if len(e.other) > 0 {
		e.t.Fatalf("%s: asked for %v", step, e.other)
	}
}

func (e *soundEnv) RoundTrip(r *http.Request) (*http.Response, error) {
	give := func(status int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}
	switch method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]; method {
	case "getMe":
		return give(200, `{"ok":true,"result":{"id":5,"username":"fake_bot","can_join_groups":true}}`)
	case "getChatMember":
		return give(200, `{"ok":true,"result":{"status":"member"}}`)
	case "getChat":
		return give(200, `{"ok":true,"result":{"permissions":{"can_send_messages":true}}}`)
	case "sendMessage":
		if e.down > 0 {
			e.down--
			return give(502, "bad gateway")
		}
		var m struct {
			Text   string `json:"text"`
			Silent bool   `json:"disable_notification"`
		}
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			return nil, err
		}
		e.got = append(e.got, map[bool]string{true: "silent|", false: "sound|"}[m.Silent]+m.Text)
		if e.sent != nil {
			e.sent()
		}
		return give(200, `{"ok":true,"result":{"message_id":1,"chat":{"id":-100}}}`)
	default:
		e.other = append(e.other, method)
		return give(400, `{"ok":false}`)
	}
}

func scalerItem(code, severity string, machines ...string) mcp.AttentionItem {
	return mcp.AttentionItem{ID: mcp.KindScaler + ":" + code + ":" + strings.Join(machines, ""), Kind: mcp.KindScaler, Severity: severity, Evidence: mcp.Evidence{ScalerCode: code}, Machines: machines,
		Summary: "outside text with acme/web"}
}

func machineItem(kind, severity, id string) mcp.AttentionItem {
	return mcp.AttentionItem{ID: kind + ":" + id, Kind: kind, Severity: severity, Subject: mcp.Subject{Machine: &mcp.MachineRef{ID: id, Name: "outside name"}}, Summary: "outside text"}
}

func dueItem(due time.Time) mcp.AttentionItem {
	it := scalerItem("guard_ends", mcp.SeverityCritical, "m_1")
	it.DueAt = due
	return it
}

const (
	crit, warn = mcp.SeverityCritical, mcp.SeverityWarning
	guardEnded = "The alarm about shutdown times is no longer raised."
)

// The end of every alarm to act on goes out in the first round that doesn't
// show it, with sound and as a message of its own (#860).
func TestAlarmEndIsPrompt(t *testing.T) {
	for name, c := range map[string]struct {
		alert mcp.AttentionItem
		ended string
	}{
		"guard_silent": {scalerItem("guard_silent", crit, "m_1"), guardEnded},
		"guard_ends":   {scalerItem("guard_ends", crit, "m_1"), guardEnded},
		"disk_full":    {machineItem(mcp.KindDiskFull, crit, "m_1"), "no longer raised: “A disk is almost full, and jobs there will fail.”"},
		"stop_slow":    {scalerItem("stop_slow", warn, "m_1"), "no longer raised: “It was asked to turn off and hasn't confirmed it.”"},
	} {
		alert, ended := c.alert, "sound|"+c.ended
		raised := func(t *testing.T) *soundEnv {
			e := newSoundEnv(t)
			e.want("raised", e.round(alert), "sound|ACT NOW · No. 1\n")
			return e
		}
		t.Run(name+"/next round", func(t *testing.T) {
			e := raised(t)
			got := e.round()
			e.want("gone", got, ended)
			if !strings.HasPrefix(got[0], "sound|ALARM ENDED (") || !strings.HasSuffix(got[0], c.ended) {
				t.Errorf("it says more: %q", got[0])
			}
			e.want("later", e.rounds(90))
		})
		t.Run(name+"/first delivery fails", func(t *testing.T) {
			e := raised(t)
			e.down = 1
			e.want("fails", e.round())
			e.want("again", e.round(), ended)
			e.want("once", e.rounds(3))
		})
		t.Run(name+"/back again", func(t *testing.T) {
			e := raised(t)
			e.want("gone", e.round(), ended)
			e.want("back", e.round(alert), "sound|ACT NOW · No. 2")
			e.want("gone again", e.round(), "sound|No. 2\n")
		})
		t.Run(name+"/back while the end waits", func(t *testing.T) {
			e := raised(t)
			e.down = 1
			e.want("fails", e.round())
			e.want("both, in order", e.round(alert), ended, "sound|ACT NOW · No. 2")
		})
		t.Run(name+"/restart", func(t *testing.T) {
			e := raised(t)
			e.restart()
			// Its first look is 4 minutes after the start. What the guard goes by is
			// stored; anything else may only not be known yet for 10 minutes.
			if !strings.HasPrefix(name, "guard") {
				e.want("too soon", e.rounds(6))
			}
			e.want("then at once", e.round(), ended)
			e.restart()
			e.want("once, also after another", e.rounds(20))
		})
		t.Run(name+"/restart while the end waits", func(t *testing.T) {
			e := raised(t)
			e.down = 1
			e.want("fails", e.round())
			e.restart()
			e.want("first look", e.round(), ended)
			e.want("once", e.rounds(3))
		})
		t.Run(name+"/an error is not gone", func(t *testing.T) {
			e := raised(t)
			e.fault = errors.New("no store")
			e.want("no alerts", e.rounds(3))
			e.fault = nil
			e.want("still there", e.round(alert))
			e.want("gone", e.round(), ended)
		})
		t.Run(name+"/never delivered", func(t *testing.T) {
			e := newSoundEnv(t)
			e.down = 1
			e.want("fails", e.round(alert))
			e.want("the alarm first", e.round(), "sound|ACT NOW · No. 1")
			e.want("then its end", e.round(), ended)
		})
	}
	t.Run("the scaler's alerts can't be worked out", func(t *testing.T) {
		e := newSoundEnv(t)
		alert := scalerItem("guard_silent", crit, "m_1")
		e.want("raised", e.round(alert), "sound|ACT NOW")
		e.blind = true
		e.want("blind", e.rounds(3))
		e.blind = false
		e.want("gone", e.round(), "sound|"+guardEnded)
	})
}

// New alarms at once go out as one message, but never the guard's, and every
// end is one of its own.
func TestAlarmsBundled(t *testing.T) {
	e := newSoundEnv(t)
	guard := scalerItem("guard_ends", crit, "m_1")
	all := []mcp.AttentionItem{guard}
	for i := range 5 {
		all = append(all, machineItem(mcp.KindDiskFull, crit, fmt.Sprint("m_", i)))
	}
	e.want("many", e.round(all...), "sound|Shutdown times", "sound|5 messages at once")
	e.want("ends", e.round(all[1:4]...), "sound|"+guardEnded, "sound|ALARM ENDED", "sound|ALARM ENDED")
}

// What changes inside the guard's event, and what keeps it open (#860).
func TestGuardIsOneEvent(t *testing.T) {
	type items = []mcp.AttentionItem
	silent, ends, unread := scalerItem("guard_silent", crit, "m_1"), scalerItem("guard_ends", crit, "m_1"), scalerItem("guard_unread", crit, "m_1")
	unsent, signIn := scalerItem("guard_unread", warn, "m_1"), scalerItem(azureSignIn, crit)
	for name, steps := range map[string][]struct {
		alerts items
		want   []string
	}{
		"up, down, gone": {{items{silent}, []string{"sound|ACT NOW · No. 1\nShutdown times aren't being renewed or are missing"}},
			{items{ends}, []string{"sound|ACT NOW · No. 1\nShutdown times aren't being renewed, or are too close"}},
			{items{silent}, nil}, {items{ends}, nil}, {nil, []string{"sound|" + guardEnded}}},
		"unread to ends": {{items{unread}, []string{"sound|can't be checked"}}, {items{ends}, []string{"sound|too close"}}},
		"a warning keeps it open": {{items{unread}, []string{"sound|can't be checked"}},
			{items{unsent}, nil}, {items{unread}, nil}, {nil, []string{"sound|" + guardEnded}}},
		"a warning alone": {{items{unsent}, nil}, {nil, nil}},
		"a machine is added": {{items{silent}, []string{"sound|Affected: a removed machine. "}},
			{items{scalerItem("guard_silent", crit, "m_1", "m_2")}, []string{"sound|Affected: 2 removed machines. "}}},
		"missing is another event": {{items{silent}, []string{"sound|Shutdown times"}},
			{items{silent, scalerItem("guard_missing", crit, "m_1")}, []string{"sound|Machines have no working shutdown time in Azure"}},
			{items{silent, scalerItem("guard_missing", warn, "m_1")}, nil}, {items{silent}, []string{"sound|no longer raised: “Machines have no working"}}},
		// While the sign-in fails nobody can say that the guard is well.
		"the sign-in keeps it open": {{items{unread}, []string{"sound|can't be checked"}},
			{items{signIn}, []string{"sound|sign-in to Azure fails"}}, {nil, []string{"sound|sign-in to Azure fails", "sound|" + guardEnded}}},
	} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/restart %v", name, restart), func(t *testing.T) {
				e := newSoundEnv(t)
				for i, s := range steps {
					if restart && i > 0 {
						e.restart()
						e.advance(alarmLearnStart)
					}
					e.want(fmt.Sprint("step ", i), e.round(s.alerts...), s.want...)
				}
			})
		}
	}
}

// While the sign-in to Azure fails, only the repeats of guard_unread and
// guard_silent are left out.
func TestGuardWhileSignInFails(t *testing.T) {
	signIn := scalerItem(azureSignIn, crit)
	silent, ends, unread := scalerItem("guard_silent", crit, "m_1"), scalerItem("guard_ends", crit, "m_1"), scalerItem("guard_unread", crit, "m_1")
	guard := func(got []string) []string {
		return slices.DeleteFunc(got, func(m string) bool { return strings.Contains(m, "sign-in to Azure fails") })
	}
	for name, c := range map[string]struct {
		alert mcp.AttentionItem
		want  []string
	}{
		"unread: no repeat": {unread, nil}, "silent: no repeat": {silent, nil}, "ends: repeated": {ends, []string{"sound|STILL OPEN", "sound|STILL OPEN"}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSoundEnv(t)
			e.want("first", guard(e.round(signIn, c.alert)), "sound|ACT NOW")
			e.want("two hours", guard(e.rounds(125, signIn, c.alert)), c.want...)
		})
		t.Run(name+", also unseen", func(t *testing.T) {
			e := newSoundEnv(t)
			e.want("first", e.round(c.alert), "sound|ACT NOW")
			e.want("two hours", guard(e.rounds(125, signIn)), c.want...)
		})
	}
	t.Run("rises", func(t *testing.T) {
		e := newSoundEnv(t)
		e.want("unread", guard(e.round(signIn, unread)), "sound|can't be checked")
		e.want("silent", guard(e.round(signIn, silent)), "sound|are missing")
		e.want("ends", guard(e.round(signIn, ends)), "sound|too close")
	})
	t.Run("a due time", func(t *testing.T) {
		e := newSoundEnv(t)
		due := dueItem(e.now().Add(30 * time.Minute))
		e.want("first", guard(e.round(signIn, due)), "sound|too close")
		e.want("before it, unseen", guard(e.rounds(40, signIn)), "sound|Azure turns off those that are on")
	})
	t.Run("an end that waits", func(t *testing.T) {
		e := newSoundEnv(t)
		e.want("raised", e.round(silent), "sound|ACT NOW")
		e.down = 1
		e.want("fails", e.round())
		e.want("goes out", guard(e.round(signIn)), "sound|"+guardEnded)
	})
}

// An open alarm is repeated once an hour, also while nobody can look, and an
// information is told once, silently.
func TestAlarmRepeats(t *testing.T) {
	e := newSoundEnv(t)
	alert, info := scalerItem("stop_slow", warn, "m_1"), scalerItem("vm_gone", warn, "m_1")
	e.want("raised", e.round(alert, info), "sound|ACT NOW · No. 1", "silent|FOR INFORMATION · No. 2")
	e.want("two hours", e.rounds(121, alert, info), "sound|STILL OPEN since", "sound|STILL OPEN since")
	e.fault = errors.New("no store")
	e.want("an hour without a look", e.rounds(60), "sound|STILL OPEN since")
	e.fault = nil
	e.want("the information goes without a word", e.rounds(90, alert), "sound|STILL OPEN since")
	e.want("and comes back", e.round(alert, info), "silent|No. 3")
}

// limited is an alarm that has just come for the fourth time in an hour.
func limited(t *testing.T, alert mcp.AttentionItem) *soundEnv {
	e := newSoundEnv(t)
	for i := range alarmPairs {
		e.want("up", e.round(alert), fmt.Sprintf("sound|No. %d\n", i+1))
		e.want("down", e.round(), "sound|ALARM ENDED")
	}
	e.want("the fourth", e.round(alert), "sound|It keeps coming and going")
	return e
}

func TestFlappingAlarm(t *testing.T) {
	silent, ends := scalerItem("guard_silent", crit, "m_1"), scalerItem("guard_ends", crit, "m_1")
	for _, restart := range []bool{false, true} {
		step := func(t *testing.T) (*soundEnv, func()) {
			e := limited(t, silent)
			return e, func() {
				if restart {
					e.restart()
				}
			}
		}
		t.Run(fmt.Sprintf("held/restart %v", restart), func(t *testing.T) {
			e, again := step(t)
			for range 5 {
				e.want("down", e.round())
				again()
				e.want("up", e.round(silent))
				again()
			}
		})
		t.Run(fmt.Sprintf("ends over/restart %v", restart), func(t *testing.T) {
			e, again := step(t)
			e.want("down", e.rounds(5))
			e.want("up", e.round(silent))
			e.want("down", e.round())
			again()
			e.want("two hours", e.rounds(120), "sound|It isn't raised right now", "sound|"+guardEnded)
			e.want("a new hour", e.round(silent), "sound|ACT NOW")
			e.want("and its end", e.round(), "sound|"+guardEnded)
		})
		t.Run(fmt.Sprintf("ends open/restart %v", restart), func(t *testing.T) {
			e, again := step(t)
			e.want("down", e.round())
			again()
			e.want("up for an hour", e.rounds(60, silent), "sound|It is raised right now")
			again()
			e.want("then as any other", e.rounds(60, silent), "sound|STILL OPEN since")
			e.want("with a prompt end", e.round(), "sound|"+guardEnded)
		})
		t.Run(fmt.Sprintf("a rise/restart %v", restart), func(t *testing.T) {
			e, again := step(t)
			e.want("rank", e.round(ends), "sound|too close")
			e.want("down", e.round())
			again()
			e.want("no rise", e.round(ends))
			e.want("machine", e.round(scalerItem("guard_silent", crit, "m_1", "m_2")), "sound|2 removed machines")
		})
	}
	t.Run("a due time that moved", func(t *testing.T) {
		at := time.Now().Add(100 * time.Hour)
		e := limited(t, dueItem(at))
		e.want("down", e.round())
		e.want("the same", e.round(dueItem(at)))
		e.want("down", e.round())
		e.want("another", e.round(dueItem(at.Add(time.Hour))), "sound|ACT NOW")
	})
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("a due time that moved, not confirmed/restart %v", restart), func(t *testing.T) {
			at := time.Now().Add(100 * time.Hour)
			e := limited(t, dueItem(at))
			moved := dueItem(at.Add(time.Hour))
			e.want("down", e.round())
			e.down = 3
			e.want("three fail", e.rounds(3, moved))
			if restart {
				e.restart()
			}
			e.want("then it arrives", e.round(moved), "sound|ACT NOW")
			e.want("once", e.rounds(30, moved))
		})
	}
	t.Run("not another event", func(t *testing.T) {
		e := limited(t, machineItem(mcp.KindDiskFull, crit, "m_1"))
		both := []mcp.AttentionItem{machineItem(mcp.KindDiskFull, crit, "m_2"), silent}
		e.want("first ones", e.round(both...), "sound|"+"Shutdown times", "sound|A disk is almost full")
		e.want("with prompt ends", e.round(), "sound|ALARM ENDED", "sound|ALARM ENDED")
	})
}

// One more message 20 minutes before Azure turns machines off: one for each
// time, and none that is guessed.
func TestAlarmBeforeDue(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprint("restart ", restart), func(t *testing.T) {
			e := newSoundEnv(t)
			at := e.now().Add(40 * time.Minute)
			again := func() {
				if restart {
					e.restart()
				}
			}
			e.want("raised", e.round(dueItem(at)), "sound|ACT NOW")
			again()
			e.want("not yet", e.rounds(int(at.Add(-alarmDueBefore).Sub(e.now())/time.Minute)-1, dueItem(at)))
			e.want("20 minutes before", e.round(dueItem(at)), "sound|At "+at.UTC().Format("15:04")+" UTC Azure turns off those that are on, with their jobs. Affected: ")
			again()
			e.want("once", e.rounds(5, dueItem(at)))
			at = at.Add(15 * time.Minute)
			e.want("moved", e.rounds(12, dueItem(at)), "sound|At "+at.UTC().Format("15:04"))
		})
	}
	t.Run("first delivery fails", func(t *testing.T) {
		e := newSoundEnv(t)
		at := e.now().Add(22 * time.Minute)
		e.want("raised", e.round(dueItem(at)), "sound|ACT NOW")
		e.down = 1
		e.want("fails", e.round(dueItem(at)))
		e.want("again", e.rounds(5, dueItem(at)), "sound|Azure turns off")
	})
	t.Run("it passed meanwhile", func(t *testing.T) {
		e := newSoundEnv(t)
		at := e.now().Add(22 * time.Minute)
		e.want("raised", e.round(dueItem(at)), "sound|ACT NOW")
		e.down = 30
		e.want("fails", e.rounds(30, dueItem(at)))
		e.down = 0
		e.want("nothing", e.rounds(10, dueItem(at)))
	})
	t.Run("over, and back with the same time", func(t *testing.T) {
		e := newSoundEnv(t)
		at := e.now().Add(20 * time.Minute)
		e.want("raised", e.round(dueItem(at)), "sound|ACT NOW")
		e.want("near", e.round(dueItem(at)), "sound|Azure turns off")
		e.want("over", e.round(), "sound|"+guardEnded)
		e.want("back", e.rounds(5, dueItem(at)), "sound|ACT NOW")
		e.want("over again", e.rounds(20), "sound|"+guardEnded)
	})
	t.Run("no time", func(t *testing.T) {
		e := newSoundEnv(t)
		e.want("raised", e.rounds(50, dueItem(time.Time{})), "sound|ACT NOW")
	})
}

// An answer that confirms nothing: the same message goes again, with its number.
func TestAlarmSentUntilConfirmed(t *testing.T) {
	e := newSoundEnv(t)
	alert := scalerItem("stop_slow", warn, "m_1")
	e.down = 3
	e.want("fails", e.rounds(3, alert))
	rows, err := e.st.Alarms(t.Context(), e.now())
	if err != nil || len(rows) != 1 || rows[0].Tries != 3 || rows[0].Pending != store.AlarmNew || !rows[0].LastSent.IsZero() {
		t.Fatalf("%+v %v", rows, err)
	}
	e.restart()
	e.want("again", e.rounds(5, alert), "sound|ACT NOW · No. 1\n")
}

// A critical alert that the table lacks still sounds.
func TestUnknownAlertSounds(t *testing.T) {
	e := newSoundEnv(t)
	e.want("critical", e.round(scalerItem("made_up", crit), scalerItem("made_up_too", warn)), "sound|Something needs a person now.")
}

// Every alert in this package has a level in the table. The codes come from the
// source, so that a new one can't be forgotten.
func TestEveryAlertHasALevel(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset, consts := token.NewFileSet(), map[string]string{"newExclusion": newExclusion, "lastOnBudget": lastOnBudget}
	found := map[alarmCode]bool{}
	note := func(where ast.Node, code, sev ast.Expr) {
		var name string
		switch c := code.(type) {
		case *ast.BasicLit:
			name, _ = strconv.Unquote(c.Value)
		case *ast.Ident:
			name = consts[c.Name]
		case *ast.SelectorExpr: // mcp.KindDiskFull
			for _, kind := range mcp.AttentionKinds {
				if "Kind"+strings.ReplaceAll(kind, "_", "") == "Kind"+strings.ToLower(strings.TrimPrefix(c.Sel.Name, "Kind")) {
					name = kind
				}
			}
		}
		if name == "" || name == mcp.KindScaler {
			return
		}
		severity := warn // of a variable: at least this one
		switch v := sev.(type) {
		case *ast.SelectorExpr:
			severity = map[string]string{"SeverityCritical": crit, "SeverityWarning": warn, "SeverityInfo": mcp.SeverityInfo}[v.Sel.Name]
		case *ast.BasicLit:
			severity, _ = strconv.Unquote(v.Value)
		}
		key := alarmCode{name, severity}
		found[key] = true
		if _, ok := alarmRules[key]; !ok && severity != mcp.SeverityInfo {
			t.Errorf("%s: alert %s as %s has no level in alarmRules", fset.Position(where.Pos()), name, severity)
		}
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") || f == "alarm_words.go" {
			continue
		}
		tree, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(tree, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "add" && len(n.Args) >= 5 {
					note(n, n.Args[0], n.Args[1])
				}
			case *ast.CompositeLit:
				var code, kind, sev ast.Expr
				for _, x := range n.Elts {
					if kv, ok := x.(*ast.KeyValueExpr); ok {
						switch fmt.Sprint(kv.Key) {
						case "Code":
							code = kv.Value
						case "Kind":
							kind = kv.Value
						case "Severity":
							sev = kv.Value
						}
					}
				}
				if sev != nil && code != nil {
					note(n, code, sev)
				} else if sev != nil && kind != nil {
					note(n, kind, sev)
				}
			}
			return true
		})
	}
	// That it looks in the right places.
	for _, key := range []alarmCode{{"job_lost", crit}, {"guard_missing", warn}, {lastOnBudget, warn}, {newExclusion, warn}, {mcp.KindAgentBehind, crit}, {mcp.KindMachineOffline, warn}, {mcp.KindCostLimit, warn}} {
		if !found[key] {
			t.Errorf("%v was not found in the source", key)
		}
	}
	for _, kind := range mcp.AttentionKinds {
		if _, c := alarmRules[alarmCode{kind, crit}]; !c && kind != mcp.KindScaler {
			if _, w := alarmRules[alarmCode{kind, warn}]; !w {
				t.Errorf("%s has no level", kind)
			}
		}
	}
}

// No text can hold what it must not: nothing but the table's words, short names
// and numbers gets in, whatever a machine is called.
func TestAlarmWords(t *testing.T) {
	bad := regexp.MustCompile(`(?i)https?:|www\.|/[a-z]+/|\\|@|\b\d+\.\d+\.\d+\.\d+|_[A-Z]{4}|asa_|ghp_|\x{202e}|[<>*]|acme|outside`)
	names := map[string]string{}
	for i, n := range []string{"build-1", "192.0.2.10", "192-0-2-10", "fe80::1", "00:00:5e:00:53:01", "00-00-5e-00-53-01", "/home/runner/work", `C:\runner`, "runner@build-2", "build-3.example.com",
		"https://example.com/x", "asa_TESTTOKEN", "ghp_" + strings.Repeat("a", 36), "\u202eabc", "<b>x</b>", "", "  ", "12345", strings.Repeat("x", 300), "機械", "a\nACT NOW",
		"machine-198-51-100-123", "runner-00-00-5e-00-53-01", "build-192.0.2.10", "build-fe80::1", "build-0000.5e00.5301"} {
		id := fmt.Sprint("m_", i)
		if names[id] = alarmName(id, n); len(names[id]) == 0 || len(names[id]) > alarmNameMax || bad.MatchString(names[id]) || strings.ContainsAny(names[id], "\n.:/") {
			t.Errorf("%q becomes %q", n, names[id])
		}
	}
	for i := 21; i < len(names); i++ { // an address is seen before the name is cut
		if id := fmt.Sprint("m_", i); names[id] != alarmName(id, "") {
			t.Errorf("%s keeps a part of an address: %q", id, names[id])
		}
	}
	for id, want := range map[string]string{"m_0": "build-1", "m_8": "build-2", "m_9": "build-3", "m_18": strings.Repeat("x", alarmNameMax)} {
		if names[id] != want {
			t.Errorf("%s is %q, want %q", id, names[id], want)
		}
	}
	for key, r := range alarmRules {
		if r.level == alarmNotSent {
			continue
		}
		// Each goes out in its own words, a warning to act on too.
		words, _, _ := strings.Cut(r.text, ". ")
		if text := alarmText(&store.Alarm{ID: 12, Act: r.level == alarmAct, Pending: store.AlarmNew}, key.code, alarmWho{}, 1, ""); !strings.Contains(text, words) {
			t.Errorf("%v goes out as %q", key, text)
		}
		var all []string
		for i := range 20 {
			all = append(all, strings.Repeat("x", 18)+fmt.Sprint(10+i))
		}
		for _, machines := range [][]string{nil, {"build-1"}, all} {
			for _, pending := range []string{store.AlarmNew, store.AlarmRepeat, store.AlarmDue, store.AlarmOver} {
				a := &store.Alarm{ID: 12, Event: key.code, MachineID: "m_1", Act: r.level == alarmAct, Pending: pending, FirstSeen: time.Unix(0, 0), OverAt: time.Unix(60, 0), DueAt: time.Unix(60, 0), Flapping: true}
				for n, note := range []string{"", alarmNoteLeft, alarmNoteUnseen} {
					text := alarmText(a, key.code, alarmWho{names: machines, removed: n == 1}, n+1, note)
					if bad.MatchString(text) || strings.ContainsAny(text, "{}") || len(text) > 700 || !strings.Contains(text, "No. 12\n") {
						t.Errorf("%v, %s: %q", key, pending, text)
					}
					if said := strings.Contains(text, fmt.Sprint(n+1)+" "); pending == store.AlarmNew && !r.once && !r.fleet && n > 0 && !said {
						t.Errorf("%v: %q doesn't say that there are %d", key, text, n+1)
					}
				}
			}
			if r.once && r.several != "" {
				a := &store.Alarm{ID: 12, Act: r.level == alarmAct}
				if text := alarmSeveral([]*store.Alarm{a, a}, key.code, alarmWho{names: machines}); bad.MatchString(text) || strings.ContainsAny(text, "{}") || len(text) > 700 || !strings.Contains(text, "No. 12, 12\n") || !strings.Contains(text, "2 ") {
					t.Errorf("%v, several: %q", key, text)
				}
			}
		}
	}
	if long, fit := alarmSummary(slices.Repeat([]string{strings.Repeat("é", 500)}, 30)); len([]rune(long)) > 4000 || fit != 7 || !strings.HasSuffix(long, "The other 23 come next.") {
		t.Errorf("%d fit, %d characters: …%s", fit, len([]rune(long)), long[len(long)-60:])
	}
}

// Off until switched on; then all that is open comes as one message.
func TestAlarmSwitch(t *testing.T) {
	e := newAlarmEnv(t, nil)
	var alerts []mcp.AttentionItem
	e.srv.alarms.pause = func(context.Context) {}
	e.srv.alarms.read = func(context.Context) (mcp.Attention, error) { return mcp.Attention{Items: alerts}, nil }
	e.machines("m_0", "m_1")
	on, off := true, false
	e.login()
	e.mustStatus(http.StatusBadRequest, "PATCH", "/api/ui/alarms", api.AlarmPatch{Enabled: &on})
	e.connect()
	e.mustStatus(http.StatusBadRequest, "PATCH", "/api/ui/alarms", api.AlarmPatch{Enabled: &on})
	if st := e.call("POST", "/test", nil); st.Missing != "enable" || st.Enabled {
		t.Fatalf("before: %+v", st)
	}
	for i := range 2 {
		alerts = append(alerts, machineItem(mcp.KindDiskFull, crit, fmt.Sprint("m_", i)))
	}
	alerts = append(alerts, scalerItem("vm_gone", warn, "m_1"))
	e.bodies = nil
	e.round(time.Hour)
	if len(e.bodies) > 0 {
		t.Fatalf("sent while off: %q", e.bodies)
	}
	if st := e.call("PATCH", "", api.AlarmPatch{Enabled: &on}); !st.Enabled || st.Missing != "" {
		t.Fatalf("on: %+v", st)
	}
	e.round(time.Minute)
	if len(e.bodies) != 1 || !strings.Contains(e.bodies[0], "3 messages at once") || !strings.Contains(e.bodies[0], `"disable_notification":false`) {
		t.Fatalf("switched on: %q", e.bodies)
	}
	if st := e.call("GET", "", nil); st.Open != 3 || st.Waiting != 0 || st.LastLookAt == nil {
		t.Fatalf("status: %+v", st)
	}

	e.mustStatus(http.StatusUnauthorized, "PATCH", "/api/ui/alarms", api.AlarmPatch{Enabled: &off, Password: "wrong"})
	if st := e.call("PATCH", "", api.AlarmPatch{Enabled: &off, Password: testPassword}); st.Enabled || st.Open != 0 {
		t.Fatalf("off: %+v", st)
	}
	e.bodies = nil
	e.round(2 * time.Hour)
	if len(e.bodies) > 0 {
		t.Fatalf("sent after switching off: %q", e.bodies)
	}
}

// Another group hears all that is open, in one message, without a new switch.
func TestAlarmsStayOnInAnotherGroup(t *testing.T) {
	e := newAlarmEnv(t, nil)
	e.srv.alarms.pause = func(context.Context) {}
	e.srv.alarms.read = func(context.Context) (mcp.Attention, error) {
		return mcp.Attention{Items: []mcp.AttentionItem{machineItem(mcp.KindDiskFull, crit, "m_1")}}, nil
	}
	e.machines("m_1")
	e.connect()
	e.call("POST", "/test", nil)
	e.call("PATCH", "", api.AlarmPatch{Enabled: new(true)})
	e.round(time.Hour)
	e.update("/start "+e.code(), "group")
	e.srv.findAlarmGroup(t.Context())
	e.bodies = nil
	e.round(time.Minute)
	if len(e.bodies) != 1 || !strings.Contains(e.bodies[0], "ACT NOW") || !e.settings().Enabled {
		t.Fatalf("sent %q", e.bodies)
	}
}

func TestAlarmNames(t *testing.T) {
	e := newAlarmEnv(t, nil)
	id := e.mustEnroll().MachineID
	set := func(want int, name string) []byte {
		return e.mustStatus(want, "PATCH", "/api/ui/alarms", api.AlarmPatch{Names: map[string]string{id: name}})
	}
	e.login()
	own := e.call("GET", "", nil).Machines[0].Short
	if m := decode[api.AlarmStatus](t, set(200, " Big one ")).Machines[0]; m.Short != "Big one" || !m.Custom {
		t.Fatalf("%+v", m)
	}
	for _, name := range []string{strings.Repeat("x", 21), "192-0-2-10", "a/b", "a\nb", "https://example.com"} {
		set(400, name)
	}
	if m := decode[api.AlarmStatus](t, set(200, "")).Machines[0]; m.Short != own || m.Custom {
		t.Fatalf("%+v", m)
	}
	// A machine that was removed meanwhile stops no other, and the answer lacks it.
	m := e.call("PATCH", "", api.AlarmPatch{Names: map[string]string{"m_none": "x", id: "Kept"}}).Machines
	if len(m) != 1 || m[0].Short != "Kept" || m[0].Default != own {
		t.Fatalf("%+v", m)
	}
	if len(e.settings().Names) != 1 {
		t.Fatalf("%v", e.settings().Names)
	}
}

// Machines are named once, removed ones as such, and counted where each of the
// messages is about one of them.
func TestAffectedMachines(t *testing.T) {
	f := alarmFleet{names: map[string]api.AlarmMachine{"m_1": {Short: "build-1"}, "m_2": {Short: "build-2"}, "m_7": {Short: "build-1"}},
		removed: map[string]string{"m_3": "build-3", "m_4": "", "m_5": "", "m_6": "build-3", "m_9": "build-1"}}
	for ids, want := range map[string][2]string{
		"m_2 m_1 m_1": {"build-1, build-2", "build-1 (2), build-2"},
		"m_3 m_3 m_1": {"build-1, build-3 (removed)", "build-1, build-3 (removed, 2)"},
		"m_6 m_3 m_3": {"build-3 (2 removed machines)", "build-3 (2 removed machines, 3 alerts)"},
		"m_6 m_3":     {"build-3 (2 removed machines)", "build-3 (2 removed machines)"},
		"m_7 m_1 m_2": {"build-1 (2 machines), build-2", "build-1 (2 machines), build-2"},
		"m_7 m_1 m_1": {"build-1 (2 machines)", "build-1 (2 machines, 3 alerts)"},
		"m_7 m_1 m_9": {"build-1 (2 machines), build-1 (removed)", "build-1 (2 machines), build-1 (removed)"},
		"m_4 m_4":     {"a removed machine", "a removed machine (2)"},
		"m_4 m_5":     {"2 removed machines", "2 removed machines"},
		"m_4 m_5 m_5": {"2 removed machines", "2 removed machines (3 alerts)"},
	} {
		var items []store.AlarmItem
		for _, id := range strings.Fields(ids) {
			items = append(items, store.AlarmItem{ID: id, Machine: id})
		}
		for i, count := range []bool{false, true} {
			who := f.affected(items, count)
			if got := who.text(); got != want[i] || who.removed != strings.Contains(got, "removed") {
				t.Errorf("%s, counted %v: %q %v, want %q", ids, count, got, who.removed, want[i])
			}
		}
	}
	// What doesn't fit is told by the number of machines, not of names.
	f.names = map[string]api.AlarmMachine{}
	var many []store.AlarmItem
	for i := range 14 {
		id, short := fmt.Sprintf("m_%d", i), "web"
		if i < 9 {
			short = fmt.Sprintf("a-%d", i)
		}
		f.names[id] = api.AlarmMachine{Short: short}
		many = append(many, store.AlarmItem{ID: id, Machine: id})
	}
	if got, want := f.affected(many, false).text(), "a-0, a-1, a-2, a-3, a-4, a-5, a-6, a-7 and 6 more"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	guard := func(who alarmWho) string {
		return alarmText(&store.Alarm{ID: 1, Act: true, Pending: store.AlarmNew}, "guard_missing", who, 1, "")
	}
	// Each of the shutdown times says when a removed machine leaves the list, but its end doesn't.
	const leave = " Once a removed machine is off in Azure, take it off the scaler's list."
	for code, r := range alarmRules {
		if !r.fleet || r.level != alarmAct {
			continue
		}
		for _, pending := range []string{store.AlarmNew, store.AlarmRepeat, store.AlarmDue, store.AlarmOver} {
			for _, removed := range []bool{false, true} {
				text := alarmText(&store.Alarm{ID: 1, Act: true, Pending: pending}, code.code, alarmWho{names: []string{"build-1"}, removed: removed}, 1, "")
				if said := strings.HasSuffix(text, leave); said != (removed && pending != store.AlarmOver) {
					t.Errorf("%s, removed %v: %q", pending, removed, text)
				}
			}
		}
	}
	if got := guard(alarmWho{names: []string{"build-1"}}); !strings.HasSuffix(got, "Affected: build-1. Set one in Azure for each.") {
		t.Errorf("%q", got)
	}
}

func TestAlertMachines(t *testing.T) {
	if got := alertMachines(api.ScalerAlert{MachineID: "m_1", Text: "m_2"}); !slices.Equal(got, []string{"m_1"}) {
		t.Error(got)
	}
	if got := alertMachines(api.ScalerAlert{Text: "machine build-1 is on"}); got != nil {
		t.Error(got)
	}
	both := []api.ScalerAlertMachine{{ID: "m_2", Name: "b"}, {ID: "m_1", Name: "a"}}
	if got := alertMachines(api.ScalerAlert{Machines: both}); !slices.Equal(got, []string{"m_2", "m_1"}) {
		t.Error(got)
	}
}

// An ended certificate that Azure then refuses got worse; it isn't over.
func TestCertificateThenSignIn(t *testing.T) {
	e := newSoundEnv(t)
	ended, refused := scalerItem("certificate", crit), scalerItem(azureSignIn, crit)
	e.want("ended", e.round(ended), "sound|certificate for Azure has ended")
	e.want("refused", e.round(refused), "sound|sign-in to Azure fails")
	e.want("over", e.round(), "sound|no longer raised: “The sign-in to Azure fails.”")
}

// A new kind of alarm is one alert and one row in the table: loud, at once,
// every hour, and with a prompt end.
func TestNewAlarmIsOneRow(t *testing.T) {
	key := alarmCode{"made_up", crit}
	alarmRules[key] = alarmRule{level: alarmAct, text: "Something new is wrong. Look at it."}
	t.Cleanup(func() { delete(alarmRules, key) })
	e := newSoundEnv(t)
	alert := machineItem(mcp.KindScaler, crit, "m_1")
	alert.Evidence.ScalerCode = key.code
	e.want("at once", e.round(alert), "sound|ACT NOW · No. 1\nA removed machine: ")
	e.want("every hour", e.rounds(120, alert), "sound|Something new is wrong. Look at it.", "sound|STILL OPEN")
	e.want("over", e.round(), "sound|no longer raised: “Something new is wrong.”")
}

func onceItem(code, severity, machine, occurrence string) mcp.AttentionItem {
	it := scalerItem(code, severity, machine)
	it.Subject.Machine = &mcp.MachineRef{ID: machine, Name: "outside name"}
	it.Occurrence = occurrence
	return it
}

func lostJob(machine, stop string) mcp.AttentionItem {
	return onceItem("job_lost", crit, machine, stop)
}

// A lost job happened, and doesn't last: each sounds once and never again,
// however long the dashboard lists it.
func TestLostJobSoundsOnce(t *testing.T) {
	const lost = "sound|At least one job was lost when the machine was stopped. Find it on the dashboard, look for others on that machine"
	first, second := lostJob("m_1", "1"), lostJob("m_1", "2")
	t.Run("a second one on the same machine", func(t *testing.T) {
		e := newSoundEnv(t)
		e.want("first", e.round(first), lost)
		e.want("two hours", e.rounds(125, first))
		e.want("second, the first still listed", e.round(first, second), lost)
		e.want("again two hours", e.rounds(125, first, second))
		e.want("no end", e.rounds(70))
		e.want("listed again", e.rounds(5, first, second))
	})
	t.Run("restart", func(t *testing.T) {
		e := newSoundEnv(t)
		e.want("first", e.round(first), lost)
		e.advance(23 * time.Hour)
		e.restart()
		e.want("the same", e.rounds(70, first))
		e.want("another", e.round(first, second), lost)
	})
	t.Run("another group or switched on again", func(t *testing.T) {
		e := newSoundEnv(t)
		e.want("first", e.round(first), lost)
		set, st, token, _, err := e.srv.alarmConfig(t.Context())
		e.ok(err)
		st.Summary = true
		e.ok(e.st.PutAlarmChannel(t.Context(), token, set, st, true))
		e.want("the same", e.rounds(5, first))
	})
	t.Run("no limit", func(t *testing.T) {
		e := newSoundEnv(t)
		var listed []mcp.AttentionItem
		for i := range 8 {
			listed = append(listed, lostJob("m_1", fmt.Sprint(i)))
			e.want(fmt.Sprint("job ", i), e.round(listed...), lost)
			e.want("gone for a look", e.round())
		}
	})
	t.Run("several in one look", func(t *testing.T) {
		e := newSoundEnv(t)
		other := []mcp.AttentionItem{first, second, lostJob("m_2", "3")}
		for i := range 5 {
			other = append(other, machineItem(mcp.KindDiskFull, crit, fmt.Sprint("m_", i)))
		}
		got := e.round(other...)
		e.want("one message", got, "sound|ACT NOW · No. ", "sound|5 messages at once")
		if want := "\nAt least 3 jobs were lost when machines were stopped: 2 removed machines (3 alerts). Find them"; !strings.Contains(got[0], want) {
			t.Errorf("%q, want %q", got[0], want)
		}
		e.want("once", e.rounds(30, other...))
	})
	t.Run("not confirmed", func(t *testing.T) {
		e := newSoundEnv(t)
		e.down = 3
		e.want("fails", e.rounds(2, first))
		e.want("fails after it is no longer listed", e.round())
		e.want("told all the same", e.round(), "sound|ACT NOW · No. 1\n")
		e.want("once", e.rounds(70, first))
	})
	t.Run("switched on with one listed", func(t *testing.T) {
		e := newSoundEnv(t)
		e.ok(e.st.PutState(t.Context(), store.StateAlarms, alarmChannelState{Summary: true}))
		e.want("in the summary", e.round(first, second, machineItem(mcp.KindDiskFull, crit, "m_1")), "sound|2 messages at once:\n\nACT NOW · No. ")
		e.want("once", e.rounds(30, first, second, machineItem(mcp.KindDiskFull, crit, "m_1")))
	})
}

// The informations that happen once: a new one is told, silently, though the
// one before is listed. What lasts isn't told anew.
func TestInformationOnce(t *testing.T) {
	for code, once := range map[string]bool{"no_effect": true, "listeners_short": true, "hands_off": true, "vm_gone": false} {
		t.Run(code, func(t *testing.T) {
			e := newSoundEnv(t)
			first, second := onceItem(code, warn, "m_1", "1"), onceItem(code, warn, "m_1", "2")
			e.want("first", e.round(first), "silent|FOR INFORMATION")
			if got := e.rounds(125, first, second); once {
				e.want("second", got, "silent|FOR INFORMATION")
			} else {
				e.want("second", got)
			}
		})
	}
	for want, a := range map[string]api.ScalerAlert{"7": {ActionID: 7}, "abc": {EventID: "abc"}, "": {EventID: "active-abc"}} {
		if got := alertOccurrence(a); got != want {
			t.Errorf("%+v: %q", a, got)
		}
	}
}

// What nobody could judge isn't over: a kind, a machine, one alert or all that
// the scaler tells. It is still repeated, and that says why.
func TestUnjudgedIsNotOver(t *testing.T) {
	disk, other := machineItem(mcp.KindDiskFull, crit, "m_1"), scalerItem("stop_slow", warn, "m_1")
	for name, c := range map[string]struct {
		alert  mcp.AttentionItem
		unsure mcp.Unjudged
		over   bool
	}{
		"kind":         {disk, mcp.Unjudged{Code: mcp.KindDiskFull}, false},
		"machine":      {disk, mcp.Unjudged{Code: mcp.KindDiskFull, Subject: "m_1"}, false},
		"alert":        {disk, mcp.Unjudged{Code: mcp.KindDiskFull, Subject: disk.ID}, false},
		"scaler":       {other, mcp.Unjudged{Code: mcp.KindScaler}, false},
		"other kind":   {disk, mcp.Unjudged{Code: mcp.KindMemoryPressure}, true},
		"other alert":  {disk, mcp.Unjudged{Code: mcp.KindDiskFull, Subject: "m_2"}, true},
		"not a scaler": {disk, mcp.Unjudged{Code: mcp.KindScaler}, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSoundEnv(t)
			e.want("raised", e.round(c.alert), "sound|ACT NOW")
			if e.unsure = []mcp.Unjudged{c.unsure}; c.over {
				e.want("over", e.round(), "sound|ALARM ENDED")
				return
			}
			got := e.rounds(65)
			e.want("an hour", got, "sound|STILL OPEN")
			if !strings.HasSuffix(got[0], alarmNoteUnseen) {
				t.Errorf("%q", got)
			}
			e.unsure = nil
			e.want("judged again", e.round(), "sound|ALARM ENDED")
		})
	}
	t.Run("no quiet for one that keeps coming and going", func(t *testing.T) {
		e := limited(t, disk)
		e.want("down", e.rounds(50))
		e.unsure = []mcp.Unjudged{{Code: mcp.KindDiskFull}}
		e.want("nobody can tell", e.rounds(5))
		e.unsure = nil
		e.want("the hour begins anew", e.rounds(59), "sound|It isn't raised right now")
		e.want("quiet", e.rounds(3), "sound|ALARM ENDED")
	})
}

// A machine that was removed or shut down on purpose ends what is judged from
// its own reports, whether the alert is still listed or nobody could judge it.
func TestMachineLeft(t *testing.T) {
	for _, kind := range machineKinds {
		for _, listed := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, listed %v", kind, listed), func(t *testing.T) {
				e := newSoundEnv(t)
				alert, now := machineItem(kind, crit, "m_1"), []mcp.AttentionItem(nil)
				if listed {
					now = append(now, alert)
				}
				e.fleet = map[string]bool{"m_1": false}
				e.want("raised", e.round(alert), "sound|ACT NOW")
				e.fleet, e.unsure = map[string]bool{"m_1": true}, []mcp.Unjudged{{Code: kind}}
				e.want("shut down", e.round(now...), "sound|"+alarmNoteLeft)
				e.want("silence", e.rounds(130, now...))
				e.fleet = map[string]bool{"m_1": false}
				e.want("started, and still so", e.round(alert), "sound|ACT NOW · No. 2")
				e.fleet = map[string]bool{}
				e.want("removed", e.round(), "sound|"+alarmNoteLeft)
			})
		}
	}
	e := newSoundEnv(t)
	stop := scalerItem("stop_slow", warn, "m_1")
	stop.Subject.Machine = &mcp.MachineRef{ID: "m_1"}
	e.fleet = map[string]bool{"m_1": true}
	e.want("Azure's answer is another matter", e.round(stop), "sound|ACT NOW")
}

// Every kind that is sent, with a machine that was removed before the first look:
// only what is about the machine's state goes with it. A new kind has to be
// decided here.
func TestRemovedMachine(t *testing.T) {
	const ends, sounds = false, true
	decided := map[string]bool{
		mcp.KindMachineOffline: ends, mcp.KindRunnerFailing: ends, mcp.KindAgentBehind: ends, mcp.KindDiskFull: ends, mcp.KindMemoryPressure: ends,

		// It happened.
		"job_lost": sounds, jobNotTaken: sounds, "no_effect": sounds, "listeners_short": sounds, "hands_off": sounds,
		// It can still cost money, or cut off work.
		"stop_slow": sounds, "start_unresolved": sounds, "guard_ends": sounds, "guard_silent": sounds, "guard_unread": sounds, "guard_missing": sounds,
		"hands_off_wait": sounds, "start_slow": sounds, "stop_late": sounds, "power_unknown": sounds, "stop_check_slow": sounds, "stop_unproven": sounds, "labels_not_back": sounds, "hold_not_set": sounds, lastOnBudget: sounds, "vm_gone": sounds, "cant_read": sounds, "runners_stale": sounds,
		// It is about no machine.
		mcp.KindReleaseJobWaiting: sounds, mcp.KindReleaseJobRefused: sounds,
		mcp.KindQueueRising: sounds, mcp.KindLoadHigh: sounds, mcp.KindRepoExposed: sounds, mcp.KindGitHubTokenSource: sounds, mcp.KindCostLimit: sounds,
		mcp.KindBurstUnknown: sounds, mcp.KindBurstPaused: sounds, mcp.KindBurstUnreachable: sounds, mcp.KindBurstCleanup: sounds,
		azureSignIn: sounds, "certificate": sounds, "limit_reached": sounds, "jobs_stale": sounds, "queue_not_read": sounds, "starts_held": sounds,
	}
	for key, r := range alarmRules {
		if r.level == alarmNotSent {
			continue
		}
		t.Run(key.code+" "+key.severity, func(t *testing.T) {
			sounds, known := decided[key.code]
			if !known {
				t.Fatal("what happens to this alarm when its machine is removed?")
			}
			e := newSoundEnv(t)
			alert := onceItem(key.code, key.severity, "m_1", "")
			if slices.Contains(mcp.AttentionKinds, key.code) {
				alert = machineItem(key.code, key.severity, "m_1")
			}
			if r.once {
				alert.Occurrence = "7"
			}
			e.fleet = map[string]bool{"m_2": false}
			got := e.round(alert)
			if !sounds {
				e.want("it goes with its machine", got)
				return
			}
			how := map[bool]string{true: "sound|ACT NOW", false: "silent|FOR INFORMATION"}[r.level == alarmAct]
			e.want("it outlives its machine", got, how)
			if !strings.Contains(got[0], "removed machine") && !r.fleet && ruleOf(key.code, key.severity).event != azureSignIn {
				t.Errorf("%q", got)
			}
			if r.once || r.level != alarmAct {
				return
			}
			e.unsure = []mcp.Unjudged{{Code: key.code}}
			e.want("no proof", e.rounds(5))
			e.unsure = nil
			e.want("its own proof", e.round(), "sound|ALARM ENDED")
			if strings.Contains(e.got[0], alarmNoteLeft) {
				t.Errorf("%q", e.got)
			}
		})
	}
}

// A second problem of a kind that is open already sounds at once, with the
// number. One that comes and goes does so at most once an hour.
func TestSecondProblemSounds(t *testing.T) {
	exposed := func(repo string) mcp.AttentionItem {
		return mcp.AttentionItem{ID: mcp.KindRepoExposed + ":" + repo, Kind: mcp.KindRepoExposed, Severity: crit, Subject: mcp.Subject{Repo: repo}}
	}
	a, b, c, d := exposed("acme/web"), exposed("acme/api"), exposed("acme/cli"), exposed("acme/old")
	e := newSoundEnv(t)
	e.want("one", e.round(a), "sound|through an open repository. Drain those machines; see the dashboard.")
	e.want("another", e.round(a, b), "sound|ACT NOW · No. 1\nCode from strangers can reach machines of the fleet through 2 open repositories.")
	e.want("two more in one look", e.round(a, b, c, d), "sound|through 4 open repositories")
	e.want("one is gone, and back", e.round(a, b, c), nil...)
	e.want("back", e.rounds(20, a, b, c, d))
	e.want("the hour's message has the number of now", e.rounds(45, a, b), "sound|through 2 open repositories")
	e.want("one of those that were gone then", e.round(a, b, c), "sound|through 3 open repositories")
	e.want("nobody can tell about one", func() []string {
		e.unsure = []mcp.Unjudged{{Code: mcp.KindRepoExposed, Subject: a.ID}}
		return e.rounds(61, b)
	}(), "sound|through 2 open repositories")
	e.unsure = nil
	low := b
	low.Severity = warn
	e.want("a warning is no more than that", e.rounds(61, a, low), "sound|through an open repository")
	e.want("and keeps it open", e.rounds(70, low))
	e.want("over", e.round(), "sound|ALARM ENDED")

	e = newSoundEnv(t)
	e.down = 1
	e.want("fails", e.round(a))
	e.want("the first message has both", e.round(a, b), "sound|through 2 open repositories")
	e.want("once", e.rounds(5, a, b))

	e = newSoundEnv(t)
	e.want("informations stay silent", e.round(onceless("a")), "silent|FOR INFORMATION")
	e.want("a second one too", e.rounds(70, onceless("a"), onceless("b")))
}

// onceless is an information that lasts, with an id of its own.
func onceless(id string) mcp.AttentionItem {
	it := scalerItem("cant_read", warn, "m_1")
	it.ID = id
	return it
}

// What a message had no room for isn't told, and comes in the next one.
func TestCutSummaryIsNotTold(t *testing.T) {
	e := newSoundEnv(t)
	var alerts []mcp.AttentionItem
	for i := range 60 {
		alerts = append(alerts, machineItem(mcp.KindDiskFull, crit, fmt.Sprint("m_", i)))
	}
	told := regexp.MustCompile(`No\. (\d+)\n`)
	seen := map[string]int{}
	for range 10 {
		for _, m := range e.round(alerts...) {
			for _, x := range told.FindAllStringSubmatch(m, -1) {
				seen[x[1]]++
			}
		}
	}
	if len(seen) != len(alerts) {
		t.Fatalf("%d of %d were told", len(seen), len(alerts))
	}
	for id, n := range seen {
		if n != 1 {
			t.Errorf("No. %s came %d times", id, n)
		}
	}
}

// At most 15 messages in a round: Telegram takes 20 a minute.
func TestAlarmRoundIsLimited(t *testing.T) {
	e := newSoundEnv(t)
	var alerts []mcp.AttentionItem
	for i := range alarmRoundMax + 3 {
		alerts = append(alerts, machineItem(mcp.KindDiskFull, crit, fmt.Sprint("m_", i)))
	}
	if got := e.round(alerts...); len(got) != 1 {
		t.Fatalf("%q", got)
	}
	if got := e.round(); len(got) != alarmRoundMax {
		t.Fatalf("%d ends in one round", len(got))
	}
	if got := e.round(); len(got) != 3 {
		t.Fatalf("%d ends in the next", len(got))
	}
}

// Stopped right after Telegram confirmed: a lost job isn't told again.
func TestConfirmedIsKeptWhileStopping(t *testing.T) {
	e := newSoundEnv(t)
	e.alerts, e.got = []mcp.AttentionItem{lostJob("m_1", "1")}, nil
	ctx, stop := context.WithCancel(t.Context())
	e.sent = stop
	e.advance(alarmLookEvery)
	e.srv.alarmRound(ctx)
	e.sent = nil
	e.want("told", e.got, "sound|At least one job was lost")
	e.restart()
	e.want("once", e.rounds(20, lostJob("m_1", "1")))
}

// The server's clock was set back: neither the hour nor the quiet stands still
// until the old time is reached again.
func TestAlarmClockSetBack(t *testing.T) {
	alert := scalerItem("stop_slow", warn, "m_1")
	e := newSoundEnv(t)
	e.want("raised", e.round(alert), "sound|ACT NOW")
	e.advance(-5 * time.Hour)
	e.srv.alarms.began = e.now().Add(-time.Hour)
	e.want("repeated", e.round(alert), "sound|STILL OPEN")
	e.want("then every hour", e.rounds(121, alert), "sound|STILL OPEN", "sound|STILL OPEN")

	e = limited(t, alert)
	e.want("down", e.round())
	e.advance(-5 * time.Hour)
	e.srv.alarms.began = e.now().Add(-time.Hour)
	if got := e.rounds(65); len(got) == 0 || !strings.Contains(got[len(got)-1], "ALARM ENDED") {
		t.Fatalf("no end after an hour of quiet: %q", got)
	}
}

// An information that is back within 5 minutes, or within an hour of its
// message, is not told again.
func TestInformationSettles(t *testing.T) {
	info := scalerItem("vm_gone", warn, "m_1")
	e := newSoundEnv(t)
	e.want("told", e.round(info), "silent|No. 1")
	e.want("away, within the hour", e.rounds(30))
	e.want("back", e.rounds(60, info))
	e.want("away for 4 minutes", e.rounds(4))
	e.want("back", e.rounds(5, info))
	e.want("away for longer", e.rounds(7))
	e.want("a new one", e.round(info), "silent|No. 2")
}

// Switched off while the alerts were read: nothing goes out.
func TestSwitchedOffDuringTheLook(t *testing.T) {
	e := newSoundEnv(t)
	read := e.srv.alarms.read
	e.srv.alarms.read = func(ctx context.Context) (mcp.Attention, error) {
		set, st, token, _, err := e.srv.alarmConfig(ctx)
		e.ok(err)
		set.Enabled = false
		e.ok(e.st.PutAlarmChannel(ctx, token, set, st, true))
		return read(ctx)
	}
	e.want("off", e.round(machineItem(mcp.KindDiskFull, crit, "m_1")))
	if rows, err := e.st.Alarms(t.Context(), e.now()); err != nil || len(rows) > 0 {
		t.Fatalf("%v %v", rows, err)
	}
}

// Whole looks that are missing show, with the reason, and a look counts only
// once its alarms are stored.
func TestAlarmLookProblem(t *testing.T) {
	alert := machineItem(mcp.KindDiskFull, crit, "m_1")
	status := func(e *soundEnv) api.AlarmStatus {
		t.Helper()
		out, err := e.srv.alarmStatus(t.Context())
		e.ok(err)
		return out
	}
	for want, c := range map[string]struct{ on, off func(*soundEnv) }{
		api.AlarmLookAlerts:   {func(e *soundEnv) { e.fault = errors.New("no store") }, func(e *soundEnv) { e.fault = nil }},
		api.AlarmLookMachines: {func(e *soundEnv) { e.blind = true }, func(e *soundEnv) { e.blind = false }},
		api.AlarmLookStore: {func(e *soundEnv) {
			_, err := e.st.DB.Exec(`CREATE TRIGGER full BEFORE INSERT ON alarms BEGIN SELECT RAISE(FAIL, 'disk full'); END`)
			e.ok(err)
		}, func(e *soundEnv) { _, err := e.st.DB.Exec(`DROP TRIGGER full`); e.ok(err) }},
	} {
		t.Run(want, func(t *testing.T) {
			e := newSoundEnv(t)
			e.round()
			last := status(e)
			if last.LastLookAt == nil || !last.LastLookAt.Equal(e.now()) || last.LookProblem != "" {
				t.Fatalf("well: %+v", last)
			}
			c.on(e)
			got := e.rounds(5, alert)
			if want == api.AlarmLookStore && len(got) > 0 {
				t.Fatalf("sent without a memory of it: %q", got)
			}
			if st := status(e); st.LookProblem != "" || !st.LastLookAt.Equal(*last.LastLookAt) {
				t.Fatalf("after 5 minutes: %+v", st)
			}
			e.round(alert)
			if st := status(e); st.LookProblem != want || !st.LastLookAt.Equal(*last.LastLookAt) {
				t.Fatalf("after 6 minutes: %+v", st)
			}
			c.off(e)
			e.round(alert)
			if st := status(e); st.LookProblem != "" || !st.LastLookAt.Equal(e.now()) {
				t.Fatalf("well again: %+v", st)
			}
		})
	}
	t.Run("no look at all", func(t *testing.T) {
		e := newSoundEnv(t)
		e.restart()
		e.srv.alarms.looked.Store(nil)
		e.srv.alarms.began = e.now().Add(-alarmLookLate)
		if st := status(e); st.LookProblem != "" || st.LastLookAt != nil {
			t.Fatalf("5 minutes after the start: %+v", st)
		}
		e.advance(time.Second)
		if st := status(e); st.LookProblem != api.AlarmLookNone {
			t.Fatalf("later: %+v", st)
		}
		// Off, nothing is missing. Switched on again, the time counts from there.
		set, ch, token, _, err := e.srv.alarmConfig(t.Context())
		e.ok(err)
		for _, on := range []bool{false, true} {
			set.Enabled = on
			e.ok(e.st.PutAlarmChannel(t.Context(), token, set, ch, true))
			if !on {
				e.round()
			}
			if st := status(e); st.LookProblem != "" {
				t.Fatalf("on %v: %+v", on, st)
			}
		}
	})
}

// One round at a time, its look included: another waits, and takes its time and
// its list only then.
func TestOneAlarmRoundAtATime(t *testing.T) {
	e := newSoundEnv(t)
	disk := machineItem(mcp.KindDiskFull, crit, "m_1")
	reading, goOn, second := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var looks []string
	e.srv.alarms.read = func(context.Context) (mcp.Attention, error) {
		if looks = append(looks, "in"); len(looks) == 1 {
			close(reading)
			<-goOn // an old list, in the hands of the first round
			looks = append(looks, "out")
			return mcp.Attention{}, nil
		}
		looks = append(looks, "out")
		return mcp.Attention{Items: []mcp.AttentionItem{disk}}, nil
	}
	first := make(chan struct{})
	go func() { defer close(first); e.srv.alarmRound(t.Context()) }()
	<-reading
	if st, err := e.srv.alarmStatus(t.Context()); err != nil || !st.Enabled {
		t.Errorf("the status waits for the look: %v", err)
	}
	go func() { defer close(second); e.srv.alarmRound(t.Context()) }()
	time.Sleep(50 * time.Millisecond) // time enough to go wrong
	close(goOn)
	<-first
	<-second
	if !slices.Equal(looks, []string{"in", "out", "in", "out"}) {
		t.Errorf("looks %v", looks)
	}
	e.want("the newer list counts", e.got, "sound|ACT NOW")
}
