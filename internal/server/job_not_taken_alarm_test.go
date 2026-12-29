//go:build !windows

package server

import (
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/mcp"
)

// Each such job sounds once, several in one look are one message, and none is
// said to have been lost at a stop.
func TestJobNotTakenAlarm(t *testing.T) {
	e := newNotTakenEnv(t)
	e.job(1, time.Minute, notes(gaveUp))
	e.sync()
	x := listen(e.testEnv)
	const word = "GitHub gave up"
	x.want("one", x.hear(word), "sound|ACT NOW · No. 1\nGitHub gave up on a job because no runner took it. Run it again.")
	e.advance(2 * time.Hour)
	x.want("not again", x.hear(word))
	for id := int64(2); id <= 4; id++ {
		e.job(id, time.Minute, notes(gaveUp))
	}
	e.sync()
	x.want("three more", x.hear(word), "sound|ACT NOW · No. 2, 3, 4\nGitHub gave up on 3 jobs because no runner took them. Run them again.")
	e.advance(23 * time.Hour)
	x.want("no end", x.hear(word, "ENDED", "lost"))
}

// It is about no machine, so it outlives every one: also when they are removed
// before its message arrived.
func TestJobNotTakenOutlivesMachines(t *testing.T) {
	e := newNotTakenEnv(t)
	er := e.mustEnroll()
	e.job(1, time.Minute, notes(gaveUp))
	e.sync()
	x := listen(e.testEnv)
	x.down = 100
	x.want("Telegram is down", x.hear("GitHub gave up"))
	x.ok(e.st.RevokeMachine(t.Context(), er.MachineID, e.now()))
	x.down = 0
	e.advance(10 * time.Minute)
	x.want("told", x.hear("GitHub gave up", "ENDED", "removed"), "sound|ACT NOW · No. 1\nGitHub gave up on a job because no runner took it. Run it again.")
}

// A job that is found over an hour after it ended is listed, and never sounds.
// The age is the job's, not that of the find.
func TestJobNotTakenLateIsSilent(t *testing.T) {
	const word = "GitHub gave up"
	for name, c := range map[string]struct {
		ago  time.Duration
		want []string
	}{
		"an hour":  {time.Hour, []string{"sound|ACT NOW"}},
		"a second": {time.Hour + time.Second, nil},
	} {
		t.Run(name, func(t *testing.T) {
			e := newNotTakenEnv(t)
			e.job(1, c.ago, notes(gaveUp))
			e.wantAsked("found", 1)
			e.wantTold("listed", 1)
			x := listen(e.testEnv)
			x.want("the first look", x.hear(word), c.want...)
			for range 3 {
				e.advance(30 * time.Minute)
				e.sync()
				x.want("later", x.hear(word))
			}
			e.wantTold("still listed", 1)

			// The same data after a restart.
			srv, err := New(e.srv.Cfg, e.st, e.srv.Log)
			x.ok(err)
			srv.Now = e.now
			e.srv = srv
			x = listen(e.testEnv)
			x.want("after a restart", x.hear(word))
			e.wantTold("listed after a restart", 1)
		})
	}
}

// A job whose run was started again asks for nothing, and sounds no alarm,
// whether the newer attempt was there first or came after the find.
func TestJobNotTakenStartedAgain(t *testing.T) {
	const word = "GitHub gave up"
	check := func(t *testing.T, e *notTakenEnv) {
		t.Helper()
		alerts, err := e.srv.scalerAlerts(t.Context(), e.now())
		if err != nil || len(alerts) != 1 || alerts[0].Severity != mcp.SeverityWarning ||
			alerts[0].Text != "GitHub gave up on a job because no runner took it. The run was started again afterwards." {
			t.Errorf("%+v, %v", alerts, err)
		}
	}
	t.Run("before the find", func(t *testing.T) {
		e := newNotTakenEnv(t)
		e.job(1, time.Minute, notes(gaveUp))
		e.again(2)
		e.wantAsked("found", 1)
		x := listen(e.testEnv)
		x.want("silent", x.hear(word))
		check(t, e)
	})
	t.Run("after the find, before the alarm", func(t *testing.T) {
		e := newNotTakenEnv(t)
		e.job(1, time.Minute, notes(gaveUp))
		e.wantAsked("found", 1)
		e.again(2)
		e.advance(time.Minute)
		e.sync()
		x := listen(e.testEnv)
		x.want("silent", x.hear(word))
		check(t, e)
	})
	t.Run("after the alarm", func(t *testing.T) {
		e := newNotTakenEnv(t)
		e.job(1, time.Minute, notes(gaveUp))
		e.wantAsked("found", 1)
		x := listen(e.testEnv)
		x.want("it sounds", x.hear(word), "sound|ACT NOW")
		e.again(2)
		for range 3 {
			e.advance(30 * time.Minute)
			e.sync()
			x.want("and no more", x.hear(word))
		}
		check(t, e)
	})
}
