//go:build !windows

package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/burst"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/store"
)

// These tests use the server's own list of alerts, not one that is made up: an
// alarm ends only when current data shows that the problem is gone (SPEC.md §3.11).

// listen switches the alarms of e's server on, long after its start.
func listen(e *testEnv) *soundEnv {
	x := &soundEnv{testEnv: e}
	x.ok(e.st.PutSecret(e.t.Context(), store.SecretTelegram, alarmToken))
	x.ok(e.st.PutSetting(e.t.Context(), store.SettingAlarms, alarmSettings{Enabled: true, BotID: 5, Bot: "fake_bot", Address: "-100", Group: "CI", NamesSince: e.now().Add(-time.Hour)}))
	e.srv.alarms.rt, e.srv.alarms.pause, e.srv.alarms.began = x, func(context.Context) {}, e.now().Add(-time.Hour)
	return x
}

// hear is a look now, and what arrives of it with one of the words in it.
func (e *soundEnv) hear(words ...string) []string {
	e.t.Helper()
	e.got = nil
	e.srv.alarmRound(e.t.Context())
	if p := e.srv.alarms.looked.Load(); p == nil || p.fault != "" {
		e.t.Fatalf("the look failed: %+v", p)
	}
	return slices.DeleteFunc(e.got, func(m string) bool {
		return !slices.ContainsFunc(words, func(w string) bool { return strings.Contains(m, w) })
	})
}

const unseen = "can't be checked right now"

// machineBeat is a report with samples, each a minute after the one before, up to now.
func (e *soundEnv) machineBeat(er api.EnrollResponse, samples ...api.Sample) {
	e.t.Helper()
	for i := range samples {
		samples[i].T = e.now().Add(-time.Duration(len(samples)-1-i) * time.Minute)
		if samples[i].DiskTotal == 0 {
			samples[i].DiskTotal, samples[i].DiskUsed = 100*gib, 10*gib
		}
	}
	h := testHost("build-1")
	h.MemTotal = 16 * gib
	if code, out := e.heartbeat(er.AgentToken, api.Heartbeat{SentAt: e.now(), Host: h, RunnersOK: true, Samples: samples}); code != http.StatusOK {
		e.t.Fatalf("heartbeat: %d %s", code, out)
	}
}

func TestDiskAlarmEnds(t *testing.T) {
	const disk = "A disk is almost full"
	disks := func(used uint64) api.Sample {
		return api.Sample{Disks: []api.DiskMount{{Mount: "/", Total: 100 * gib, Used: 10 * gib}, {Mount: "/mnt/data", Total: 1000 * gib, Used: used * gib}}}
	}
	raised := func(t *testing.T) (*soundEnv, api.EnrollResponse) {
		e := newTestEnv(t)
		e.freeze()
		x, er := listen(e), e.mustEnroll()
		x.machineBeat(er, disks(970))
		x.want("full", x.hear(disk), "sound|ACT NOW")
		return x, er
	}
	t.Run("a disk that doesn't answer", func(t *testing.T) {
		e, er := raised(t)
		for range 61 { // the agent then gives no list, only its own volume
			e.advance(time.Minute)
			e.machineBeat(er, api.Sample{})
			if got := e.hear(disk); len(got) > 0 {
				e.want("no list", got, "sound|STILL OPEN")
				if !strings.Contains(got[0], unseen) {
					t.Fatalf("%q", got)
				}
			}
		}
		e.advance(time.Minute)
		e.machineBeat(er, disks(500))
		e.want("space", e.hear(disk), "sound|ALARM ENDED")
	})
	t.Run("a machine that is silent", func(t *testing.T) {
		e, er := raised(t)
		e.advance(10 * time.Minute)
		e.want("silent", e.hear(disk))
		e.advance(50 * time.Minute)
		e.want("an hour", e.hear(disk), "sound|STILL OPEN")
		if !strings.Contains(e.got[0], unseen) {
			t.Errorf("%q", e.got)
		}
		e.machineBeat(er, disks(500))
		e.want("space", e.hear(disk), "sound|ALARM ENDED")
	})
	for _, how := range []string{"shut down", "removed"} {
		t.Run(how, func(t *testing.T) {
			e, er := raised(t)
			e.advance(10 * time.Minute)
			if how == "removed" {
				e.ok(e.st.RevokeMachine(t.Context(), er.MachineID, e.now()))
			} else {
				e.ok(e.st.SetMachineStopped(t.Context(), er.MachineID, "user", e.now().Unix()))
			}
			e.want("ends", e.hear(disk), "sound|ALARM ENDED")
			if !strings.Contains(e.got[0], alarmNoteLeft) {
				t.Errorf("%q", e.got)
			}
			e.advance(2 * time.Hour)
			e.want("and nothing repeats", e.hear("ACT", "STILL"))
		})
	}
}

func TestMemoryAlarmEnds(t *testing.T) {
	const memory = "short of memory"
	e := newTestEnv(t)
	e.freeze()
	x, er := listen(e), e.mustEnroll()
	var short []api.Sample
	for range 75 {
		short = append(short, api.Sample{MemUsed: 16*gib - 1<<20, SwapUsed: 35 * gib})
	}
	x.machineBeat(er, short...)
	x.want("short", x.hear(memory), "sound|ACT NOW")
	e.advance(10 * time.Minute)
	x.want("silent", x.hear(memory))
	x.machineBeat(er, api.Sample{MemUsed: gib})
	x.want("calm", x.hear(memory), "sound|ALARM ENDED")
}

// After a day of silence the first fresh reading still shows the problem, and no
// alert can say so yet, or it says so at once.
func TestStillSoIsNotOver(t *testing.T) {
	const memory, disk, runner = "short of memory", "A disk is almost full", "A runner keeps failing"
	short := api.Sample{MemUsed: 16*gib - 1<<20, SwapUsed: 35 * gib, DiskTotal: 100 * gib, DiskUsed: 97 * gib}
	t.Run("memory and disk", func(t *testing.T) {
		e := newTestEnv(t)
		e.freeze()
		x, er := listen(e), e.mustEnroll()
		x.machineBeat(er, slices.Repeat([]api.Sample{short}, 75)...)
		x.want("full and short", x.hear(memory, disk), "sound|ACT NOW", "sound|ACT NOW")
		e.advance(25 * time.Hour)
		for i := range 3 {
			x.machineBeat(er, short)
			got := x.hear(memory, disk)
			e.advance(time.Minute)
			if i > 0 {
				x.want("nothing new", got)
				continue
			}
			x.want("back, and as before", got, "sound|STILL OPEN", "sound|STILL OPEN")
			if all := strings.Join(got, ""); strings.Contains(all, unseen) {
				t.Errorf("it was read: %q", all)
			}
		}
		x.machineBeat(er, api.Sample{MemUsed: gib})
		x.want("well", x.hear(memory, disk), "sound|ALARM ENDED", "sound|ALARM ENDED")
	})
	t.Run("a runner after its agent started anew", func(t *testing.T) {
		e := newTestEnv(t)
		e.freeze()
		x, er := listen(e), e.mustEnroll()
		beat := func(failing, listener bool) {
			r := api.RunnerState{RootHash: "0123456789ab", Name: "build-1-a", Scope: "acme/web", Managed: true, Failing: failing, Listener: listener}
			if code, out := e.heartbeat(er.AgentToken, api.Heartbeat{SentAt: e.now(), Host: testHost("build-1"), RunnersOK: true, Runners: []api.RunnerState{r}}); code != http.StatusOK {
				t.Fatalf("%d %s", code, out)
			}
		}
		beat(true, false)
		x.want("fails", x.hear(runner), "sound|ACT NOW")
		beat(false, false)
		x.want("it isn't running", x.hear(runner))
		e.advance(time.Hour)
		beat(false, false)
		x.want("an hour later", x.hear(runner), "sound|STILL OPEN")
		if strings.Contains(x.got[0], unseen) {
			t.Errorf("its agent says so: %q", x.got)
		}
		e.advance(time.Hour)
		x.want("the agent is silent", x.hear(runner), "sound|STILL OPEN")
		if !strings.Contains(x.got[0], unseen) {
			t.Errorf("nobody can tell: %q", x.got)
		}
		beat(false, false)
		e.advance(time.Hour)
		// It reports, but could not look at its runners.
		if code, out := e.heartbeat(er.AgentToken, api.Heartbeat{SentAt: e.now(), Host: testHost("build-1")}); code != http.StatusOK {
			t.Fatalf("%d %s", code, out)
		}
		x.want("its scan failed", x.hear(runner), "sound|STILL OPEN")
		if !strings.Contains(x.got[0], unseen) {
			t.Errorf("what it said before the scan failed: %q", x.got)
		}
		beat(false, true)
		x.want("it runs", x.hear(runner), "sound|ALARM ENDED")
		beat(true, false)
		x.want("fails again", x.hear(runner), "sound|ACT NOW")
		e.login()
		e.mustStatus(http.StatusOK, "PUT", "/api/ui/machines/"+er.MachineID+"/drain", api.DrainRequest{Until: api.UntilUndrain})
		beat(false, false)
		x.want("drained, nobody starts it", x.hear(runner), "sound|ALARM ENDED")
	})
}

// A machine that is silent for a day is told no more, whatever was wrong with it.
func TestSilentMachineGoesQuiet(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	x, er := listen(e), e.mustEnroll()
	bad := api.Sample{MemUsed: 16*gib - 1<<20, SwapUsed: 35 * gib, DiskTotal: 100 * gib, DiskUsed: 97 * gib}
	x.machineBeat(er, slices.Repeat([]api.Sample{bad}, 75)...)
	x.want("bad", x.hear("ACT NOW"), "sound|", "sound|")
	told := 0
	for hour := 1; hour <= 72; hour++ {
		e.advance(time.Hour)
		got := x.hear("disk", "memory")
		if hour < 24 {
			told += len(got)
		} else if len(got) > 0 {
			t.Fatalf("hour %d: %q", hour, got)
		}
	}
	if told != 2*23 {
		t.Errorf("%d messages in the first day", told)
	}
	x.machineBeat(er, bad)
	x.want("it is back", x.hear("disk", "memory"), "sound|STILL OPEN", "sound|STILL OPEN")
	x.ok(e.st.RevokeMachine(t.Context(), er.MachineID, e.now()))
	x.want("removed", x.hear("disk", "memory"), "sound|"+alarmNoteLeft, "sound|"+alarmNoteLeft)
}

// An agent that calls and is refused isn't silent.
func TestRefusedAgentIsNotSilent(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	x, er := listen(e), e.mustEnroll()
	x.machineBeat(er, api.Sample{})
	x.want("well", x.hear("agent"))
	for hour := range 30 {
		e.advance(time.Hour)
		if code, _ := e.heartbeat(er.AgentToken, map[string]any{"protocol_version": 99, "sent_at": e.now()}); code != http.StatusUpgradeRequired {
			t.Fatal(code)
		}
		x.want(fmt.Sprint("hour ", hour), x.hear("refuses its agent"), "sound|")
	}
	e.advance(25 * time.Hour)
	x.want("silent", x.hear("refuses its agent"))
}

// What happened, or can still cost money or cut off work, is told also when its
// machine was removed before the first look, and ends by its own proof.
func TestAlarmsOutliveTheirMachine(t *testing.T) {
	for name, c := range map[string]struct{ set, want, end string }{
		"job_lost":         {"action = 'stop', ended = 'off', ended_at = :now, lost_job = 'acme/web#1'", "sound|build-1 (removed): At least one job was lost", ""},
		"no_effect":        {"ended = 'failed', ended_at = :now", "silent|build-1 (removed): Its start or stop had no effect", ""},
		"listeners_short":  {"ended = 'on', error = 'listeners_short', ended_at = :now", "silent|build-1 (removed): It started, but not all", ""},
		"stop_slow":        {"action = 'stop', stage = 'stopping', confirmed_at = 0, sent_at = :now - 7200", "sound|build-1 (removed): It was asked to turn off", "ended = 'off', ended_at = :now"},
		"start_unresolved": {"start_power = 'stopped', start_power_since = :now", "sound|build-1 (removed): It isn't known how its start ended", "ended = 'on', ended_at = :now"},
	} {
		t.Run(name, func(t *testing.T) {
			l := waiting(t)
			l.minute()
			l.wantSent("start 1")
			row := func(set string) {
				l.exec(strings.ReplaceAll(`UPDATE scaler_actions SET `+set+` WHERE action IN ('start', 'stop') AND kind = 'auto'`, ":now", fmt.Sprint(l.e.now().Unix())))
			}
			row(c.set)
			x := listen(l.e)
			x.ok(l.e.st.RevokeMachine(t.Context(), l.id[0], l.e.now()))
			x.want("told", x.hear("(removed)"), c.want)
			// The dashboard names it too.
			if all, err := l.e.srv.scalerAlerts(t.Context(), l.e.now()); err != nil || !slices.ContainsFunc(all, func(a api.ScalerAlert) bool {
				return a.Code == name && a.Machine == "build-1 (removed)" && (!strings.Contains(a.Text, "removed machine"))
			}) {
				t.Errorf("%+v %v", all, err)
			}
			if all, _ := l.e.srv.scalerAlerts(t.Context(), l.e.now()); name == "job_lost" && !slices.ContainsFunc(all, func(a api.ScalerAlert) bool { return strings.Contains(a.Text, "gave build-1 (removed) job") }) {
				t.Errorf("not in its text: %+v", all)
			}
			l.e.advance(time.Minute)
			x.want("once", x.hear("(removed)"))
			if c.end != "" {
				row(c.end)
				x.want("Azure answered", x.hear("(removed)"), "sound|ALARM ENDED")
				if strings.Contains(x.got[0], alarmNoteLeft) {
					t.Errorf("%q", x.got)
				}
			}
		})
	}
	t.Run("emergency release", func(t *testing.T) {
		l := waiting(t)
		p := l.inventory()
		p.Machines[0].HandsOff, p.Machines[0].Reason = true, "maintenance"
		p.Machines[1].HandsOff, p.Machines[1].Reason = true, "maintenance"
		l.publish(&p)
		l.releaseExample(&p, 1)
		l.exec(`UPDATE scaler_exclusions SET ending = 'emergency'`)
		x := listen(l.e)
		x.ok(l.e.st.RevokeMachine(t.Context(), l.id[1], l.e.now()))
		x.ok(l.e.st.RevokeMachine(t.Context(), l.id[0], l.e.now()))
		x.want("told", x.hear("build-2 (removed): It is or was set aside"), "silent|FOR INFORMATION")
		var set api.ScalerSettings
		_, err := l.e.st.GetSetting(t.Context(), store.SettingScaler, &set)
		x.ok(err)
		owner, err := l.e.st.HandsOff(t.Context())
		x.ok(err)
		all := l.e.srv.handsOffAlerts(t.Context(), set, owner, nil, true) // the page: it lists also what is no warning
		for _, want := range []string{"build-1 (removed): Set aside", "build-2 (removed): Emergency release"} {
			if !slices.ContainsFunc(all, func(a api.ScalerAlert) bool {
				return a.Code == "hands_off" && strings.HasPrefix(a.Machine+": "+a.Text, want)
			}) {
				t.Errorf("no %q in %+v", want, all)
			}
		}
	})
	t.Run("guard_ends", func(t *testing.T) {
		w := newWatch(t, "live", 180, 3600)
		w.run(30)
		w.skip[0] = true
		for range 40 {
			if w.run(5); w.says() == "guard_ends! 1" {
				break
			}
		}
		w.want("not renewed", "guard_ends! 1")
		x := listen(w.e)
		x.ok(w.e.st.RevokeMachine(t.Context(), w.id[0], w.e.now()))
		x.want("told", x.hear("hutdown times"), "sound|ACT NOW")
		if !strings.Contains(x.got[0], "Affected: build-1 (removed). Azure turns off") {
			t.Errorf("%q", x.got)
		}
		if !strings.HasSuffix(x.got[0], "Once a removed machine is off in Azure, take it off the scaler's list.") {
			t.Errorf("not how it ends: %q", x.got)
		}
		w.move(0, 180)
		w.look()
		x.want("renewed", x.hear("hutdown times"), "sound|"+guardEnded)
	})
	for display, want := range map[string]string{"192.0.2.10": "A removed machine: ", "": "A removed machine: ", "build-7.example.com": "build-7 (removed): "} {
		t.Run("called "+display, func(t *testing.T) {
			l := waiting(t)
			l.minute()
			l.exec(`UPDATE scaler_actions SET start_power = 'stopped', start_power_since = ?`, l.e.now().Unix())
			l.exec(`UPDATE machines SET display_name = ? WHERE id = ?`, display, l.id[0])
			x := listen(l.e)
			x.ok(l.e.st.RevokeMachine(t.Context(), l.id[0], l.e.now()))
			x.want("told", x.hear("how its start ended"), "sound|"+want)
		})
	}
}

// The machines are read by themselves: while the alerts can't be read, one that
// is silent for long stays quiet, and nothing says that a machine was removed.
func TestAlertsUnreadMachinesKnown(t *testing.T) {
	bad := api.Sample{DiskTotal: 100 * gib, DiskUsed: 97 * gib}
	start := func(t *testing.T) (*soundEnv, api.EnrollResponse, func()) {
		e := newTestEnv(t)
		e.freeze()
		x, er := listen(e), e.mustEnroll()
		x.machineBeat(er, bad)
		x.want("full", x.hear("disk"), "sound|ACT NOW")
		return x, er, func() {
			_, err := e.st.DB.Exec(`ALTER TABLE runners RENAME TO hidden`)
			x.ok(err)
		}
	}
	blind := func(x *soundEnv) []string {
		x.got = nil
		x.srv.alarmRound(x.t.Context())
		if f := x.srv.alarms.looked.Load().fault; f != api.AlarmLookAlerts {
			x.t.Fatalf("the look didn't fail: %q", f)
		}
		return x.got
	}
	t.Run("silent for long", func(t *testing.T) {
		x, _, hide := start(t)
		x.advance(30 * time.Hour)
		x.want("quiet", x.hear("disk"))
		hide()
		for range 3 {
			x.want("still quiet", blind(x))
			x.advance(time.Hour)
		}
	})
	t.Run("removed or shut down meanwhile", func(t *testing.T) {
		for name, leave := range map[string]func(x *soundEnv, id string){
			"removed": func(x *soundEnv, id string) { x.ok(x.st.RevokeMachine(t.Context(), id, x.now())) },
			"shut down": func(x *soundEnv, id string) {
				_, err := x.st.DB.Exec(`UPDATE machines SET stopped_at = ?, stopped_by = 'user' WHERE id = ?`, x.now().Unix(), id)
				x.ok(err)
			},
		} {
			for _, hours := range []int{0, 30} { // 30: it was quiet
				t.Run(fmt.Sprintf("%s after %d hours", name, hours), func(t *testing.T) {
					x, er, hide := start(t)
					x.advance(time.Duration(hours)*time.Hour + time.Minute)
					if hours > 0 {
						x.want("quiet", x.hear("disk"))
					}
					leave(x, er.MachineID)
					hide()
					x.want("it ends at once", blind(x), "sound|ALARM ENDED")
					if !strings.Contains(x.got[0], alarmNoteLeft) {
						t.Errorf("%q", x.got)
					}
					for range 3 {
						x.advance(time.Hour)
						x.want("and is over", blind(x))
					}
				})
			}
		}
	})
	t.Run("an end that waits", func(t *testing.T) {
		x, er, hide := start(t)
		x.advance(time.Minute)
		x.machineBeat(er, api.Sample{})
		x.down = 1
		x.want("not confirmed", x.hear("disk"))
		hide()
		got := blind(x)
		x.want("it ended", got, "sound|ALARM ENDED")
		if strings.Contains(got[0], alarmNoteLeft) {
			t.Errorf("%q", got)
		}
	})
}

func TestQueueAlarmEnds(t *testing.T) {
	const waits = "waited over 30 minutes"
	e := newTestEnv(t)
	e.freeze()
	e.watch("acme/web")
	x, created := listen(e), e.now().Add(-40*time.Minute)
	poll := func(repo string, id int64, label, status string) {
		run := github.Run{ID: id, Name: "CI", Event: "push", Created: created, Updated: created, Status: "queued", Attempt: 1}
		job := github.Job{ID: 10 * id, Name: "build", Created: created, Status: status, Labels: []string{"self-hosted", label}}
		if status != "queued" {
			job.Started = ptr(e.now())
		}
		seedRun(t, e.srv, repo, run, job)
	}
	poll("acme/web", 1, "linux", "queued")
	x.want("waits", x.hear(waits), "sound|Jobs have waited over 30 minutes")
	poll("acme/web", 2, "arm64", "queued")
	x.want("another queue sounds at once", x.hear(waits), "sound|Jobs in 2 queues have waited")
	poll("acme/web", 1, "linux", "in_progress")
	poll("acme/web", 2, "arm64", "queued")
	x.want("one of two moves on", x.hear(waits))
	e.advance(60 * time.Minute)
	poll("acme/web", 2, "arm64", "queued")
	x.want("the count is of now", x.hear(waits), "sound|\nJobs have waited over 30 minutes")

	// The next syncs work and don't read that job.
	e.advance(20 * time.Minute)
	poll("acme/web", 3, "linux", "in_progress")
	x.want("not read", x.hear(waits))
	e.advance(20 * time.Minute) // and then there are none
	x.want("no sync", x.hear(waits))
	poll("acme/web", 2, "arm64", "in_progress")
	x.want("it runs", x.hear(waits), "sound|ALARM ENDED")
}

// Whoever takes the repository off the list, or GitHub away, ends the alarm.
func TestQueueAlarmEndsOnPurpose(t *testing.T) {
	for _, how := range []string{"repository", "credential"} {
		t.Run(how, func(t *testing.T) {
			e := newTestEnv(t)
			e.freeze()
			e.watch("acme/web", "acme/api")
			x, created := listen(e), e.now().Add(-40*time.Minute)
			seedRun(t, e.srv, "acme/web", github.Run{ID: 1, Name: "CI", Event: "push", Created: created, Updated: created, Status: "queued", Attempt: 1},
				github.Job{ID: 10, Name: "build", Created: created, Status: "queued", Labels: []string{"self-hosted"}})
			x.want("waits", x.hear("30 minutes"), "sound|ACT NOW")
			if how == "repository" {
				e.watch("acme/api")
			} else {
				_, err := e.st.DB.Exec(`DELETE FROM secrets WHERE key = ?`, store.SecretGitHubToken)
				x.ok(err)
			}
			for range 3 {
				e.advance(time.Hour)
				now := e.now().UTC()
				if how == "repository" {
					x.ok(e.st.PutState(t.Context(), "github_status", api.GitHubStatus{Configured: true, WatchedRepos: 1, LastSuccessAt: &now}))
				}
				if got := x.hear("ALARM ENDED"); len(got) > 0 {
					return
				}
			}
			t.Fatal("it repeats for ever")
		})
	}
}

// The alarms read the whole list; the cut is of the answer for MCP.
func TestAlarmsReadTheWholeList(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	x, er := listen(e), e.mustEnroll()
	beat := func(failing int) {
		var rs []api.RunnerState
		for i := range 120 {
			rs = append(rs, api.RunnerState{RootHash: fmt.Sprintf("%012x", i), Name: fmt.Sprint("build-1-r", i), Scope: "acme/web", Managed: true, Listener: true, Failing: i < failing})
		}
		if code, out := e.heartbeat(er.AgentToken, api.Heartbeat{SentAt: e.now(), Host: testHost("build-1"), RunnersOK: true, Runners: rs}); code != http.StatusOK {
			t.Fatalf("%d %s", code, out)
		}
	}
	beat(1)
	x.want("one", x.hear("runner"), "sound|: A runner keeps failing")
	beat(2)
	x.want("a second one sounds at once", x.hear("runner"), "sound|: 2 runners keep failing")
	beat(120)
	x.want("all", x.hear("runner"), "sound|: 120 runners keep failing")
	if got, err := e.srv.attention(t.Context()); err != nil || len(got.Items) != attnMaxItems {
		t.Fatalf("%d items %v", len(got.Items), err)
	}
	beat(101) // still cut in MCP, but nothing here is unknown
	x.want("fewer", x.hear("runner"))
	beat(0)
	x.want("none", x.hear("runner"), "sound|ALARM ENDED")
}

func TestScalerAlarmsEnd(t *testing.T) {
	t.Run("hands_off_wait", func(t *testing.T) {
		const wait = "which was set aside, and no other fits"
		l := waiting(t)
		x := listen(l.e)
		p := l.inventory()
		for i := range p.Machines {
			p.Machines[i].HandsOff, p.Machines[i].Reason = true, "maintenance"
		}
		l.publish(&p)
		l.minute()
		x.want("waits", x.hear(wait), "sound|: Jobs wait", "sound|: Jobs wait")
		l.releaseExample(&p, 1)
		x.want("the last decision was made before", x.hear(wait))
		l.minute()
		x.want("another starts", x.hear("ALARM ENDED"), "sound|Jobs wait for this machine", "sound|Jobs wait for this machine")
	})
	t.Run("azure_sign_in", func(t *testing.T) {
		const signIn = "sign-in to Azure"
		l := waiting(t)
		x := listen(l.e)
		l.az.set(func() { l.az.fail["read"] = &azureError{Code: azureCredential, Definite: true} })
		l.minute()
		l.minute()
		x.want("refused", x.hear(signIn), "sound|ACT NOW")
		l.az.set(func() { delete(l.az.fail, "read") })
		l.exec(`UPDATE jobs SET status = 'completed'`) // nothing asks Azure any more
		l.minute()
		x.want("nobody tried again", x.hear(signIn))
		power, err := l.e.srv.scaler.azurePower(l.azure(), l.e.now())
		x.ok(err)
		_, err = power.Read(t.Context(), testVM(0))
		x.ok(err)
		x.want("it works", x.hear(signIn), "sound|ALARM ENDED")
	})
	t.Run("stop_slow", func(t *testing.T) {
		const slow = "hasn't confirmed it"
		l := idling(t)
		x := listen(l.e)
		l.az.set(func() { l.az.quiet = true })
		l.untilSent("deallocate 1")
		l.az.power(0, vmStopping)
		for range 16 {
			l.minute()
		}
		x.want("slow", x.hear(slow), "sound|ACT NOW")
		l.az.power(0, vmDeallocated)
		l.minute()
		x.want("off", x.hear(slow), "sound|ALARM ENDED")
	})
	t.Run("start_unresolved", func(t *testing.T) {
		const start = "how its start ended"
		l := waiting(t)
		x := listen(l.e)
		l.minute()
		l.wantSent("start 1")
		power := func(state azurePowerState) {
			l.exec(`UPDATE scaler_actions SET start_power = ?, start_power_since = ? WHERE action = 'start'`, string(state), l.e.now().Unix())
		}
		power(vmStopped)
		x.want("stopped", x.hear(start), "sound|ACT NOW")
		l.exec(`UPDATE scaler_actions SET start_request = 'fake' WHERE action = 'start'`)
		power(vmStarting) // no alert for some minutes, and not on either
		x.want("on its way", x.hear(start))
		power(vmRunning)
		x.want("on", x.hear(start), "sound|ALARM ENDED")
	})
	t.Run("limit_reached", func(t *testing.T) {
		const limit = "daily cost limit is reached"
		l := waiting(t)
		x := listen(l.e)
		l.limit(0.001)
		l.minute()
		x.want("reached", x.hear(limit), "sound|ACT NOW")
		l.e.advance(10 * time.Minute) // no decision: the last one still counts
		x.want("no decision", x.hear(limit))
		l.limit(100)
		l.e.srv.renewAppToken(t.Context())
		l.minute()
		x.want("raised", x.hear(limit), "sound|ALARM ENDED")
	})
	t.Run("the alerts can't be worked out", func(t *testing.T) {
		l := waiting(t)
		x := listen(l.e)
		l.limit(0.001)
		l.minute()
		x.want("reached", x.hear("daily cost limit"), "sound|ACT NOW")
		l.exec(`ALTER TABLE scaler_actions RENAME TO hidden`)
		x.got = nil
		l.e.srv.alarmRound(t.Context())
		x.want("not over", x.got)
		if f := l.e.srv.alarms.looked.Load().fault; f != api.AlarmLookMachines {
			t.Errorf("the look counts: %q", f)
		}
	})
}

func (l *liveFixture) azure() (cfg api.ScalerAzure) {
	l.t.Helper()
	set, err := l.e.st.ScalerSettings(l.t.Context())
	if err != nil {
		l.t.Fatal(err)
	}
	return set.Azure
}

func TestGuardAlarmEnds(t *testing.T) {
	w := newWatch(t, "live", 180, 3600)
	x := listen(w.e)
	const guard = "hutdown times"
	w.run(30)
	x.want("well", x.hear(guard))
	w.blind = true
	w.run(120)
	x.want("not read", x.hear(guard), "sound|can't be checked")
	w.restart() // since when nobody read is not stored
	x.want("the server started again", x.hear(guard))
	w.blind = false
	w.run(20)
	x.want("renewed", x.hear(guard), "sound|"+guardEnded)
}

// Set aside, its shutdown time could not be read, and now the sign-in fails:
// that alarm says why, and this one isn't over.
func TestGuardAlarmOfAMachineSetAside(t *testing.T) {
	w, p := ownedWatch(t, 180, 3600)
	x := listen(w.e)
	const guard = "hutdown times"
	w.aside(p, 0, 1)
	w.run(30)
	w.failing(azureForbidden)
	w.run(60)
	x.want("not read", x.hear(guard), "sound|ACT NOW")
	w.failing(azureCredential)
	w.run(6)
	x.want("nor now", x.hear("ALARM ENDED"))
	w.failing("")
	w.run(20)
	x.want("read", x.hear("ALARM ENDED"), "sound|sign-in to Azure", "sound|"+guardEnded)
}

func TestTokenAlarmEnds(t *testing.T) {
	const token = "access to GitHub can't be renewed"
	e, f, _ := appEnv(t, false)
	x := listen(e)
	f.set(signerDown)
	e.cycle()
	x.want("down", x.hear(token), "sound|ACT NOW")
	e.srv.tokens.failure = "" // as after a restart: nobody has asked yet
	x.want("not asked", x.hear(token))
	f.set(nil)
	e.advance(time.Hour)
	e.cycle()
	x.want("renewed", x.hear(token), "sound|ALARM ENDED")
}

func TestBurstAlarmsEnd(t *testing.T) {
	t.Run("cleanup", func(t *testing.T) {
		const left = "On-demand machines that should be gone"
		e := newLoopEnv(t, api.BurstOn)
		x := listen(e.testEnv)
		e.later(0)
		e.ok(e.st.BurstVMsListed(t.Context(), 1, e.now()))
		b := e.srv.burst
		e.trouble(burst.KindVMDelete)
		b.reaped = true
		x.want("left", x.hear(left), "sound|may still cost money. Check")
		e.trouble(burst.KindVMDelete, burst.KindVMList) // the list explains the delete
		x.want("another reason", x.hear(left), "sound|for 2 reasons")
		b.attention, b.reaped = nil, false
		x.want("restart", x.hear(left))
		b.reaped, b.young = true, []burst.Trouble{{Kind: burst.KindVMList}, {Kind: burst.KindVMDelete}}
		x.want("it fails again, for a short time", x.hear(left))
		b.young = nil
		x.want("a clean run", x.hear(left), "sound|ALARM ENDED")
	})
	t.Run("paused and unknown", func(t *testing.T) {
		const paused = "a stored credential was refused"
		e := newLoopEnv(t, api.BurstOn)
		x := listen(e.testEnv)
		e.srv.burst.reaped = true
		e.pauseFor(burst.PauseCredential)
		e.later(0)
		x.want("paused", x.hear(paused), "sound|ACT NOW")
		_, err := e.st.DB.Exec(`ALTER TABLE burst_pause RENAME TO hidden`)
		e.ok(err)
		x.want("unread", x.hear(paused))
		_, err = e.st.DB.Exec(`ALTER TABLE hidden RENAME TO burst_pause`)
		e.ok(err)
		_, err = e.st.DB.Exec(`UPDATE burst_pause SET reason = ''`)
		e.ok(err)
		x.want("resumed", x.hear(paused), "sound|ALARM ENDED")
	})
}

// What no alarm above shows to be unknown: the load that nobody can work out.
func TestLoadIsNotJudged(t *testing.T) {
	e := newTestEnv(t)
	e.freeze()
	e.watch("acme/web")
	e.mustEnroll()
	connectGitHub(t, e.st)
	want := mcp.Unjudged{Code: mcp.KindLoadHigh, Subject: mcp.KindLoadHigh + ":" + shortHash("fleet")}
	look, err := e.srv.attentionAll(t.Context())
	if err != nil || !slices.Contains(look.Unjudged, want) {
		t.Fatalf("%v %v", look.Unjudged, err)
	}
	e.watch()
	if look, err = e.srv.attentionAll(t.Context()); err != nil || slices.Contains(look.Unjudged, want) {
		t.Fatalf("with nothing to watch: %v %v", look.Unjudged, err)
	}
}

// Machines that can't be read are not removed ones: their alarms stay open,
// and what came up meanwhile is sent once they can be read again.
func TestAlarmsMachinesUnread(t *testing.T) {
	bad := api.Sample{DiskTotal: 100 * gib, DiskUsed: 97 * gib}
	e := newTestEnv(t)
	e.freeze()
	x, one := listen(e), e.mustEnroll()
	two, read := e.mustEnroll(), x.srv.alarms.fleet
	unread := func() {
		x.srv.alarms.fleet = func(context.Context, alarmSettings) (alarmFleet, error) { return alarmFleet{}, errors.New("locked") }
	}
	look := func() []string {
		x.advance(alarmLookEvery)
		x.got = nil
		x.machineBeat(one, bad)
		x.machineBeat(two, bad)
		x.srv.alarmRound(t.Context())
		return x.got
	}
	open := func() (n int) {
		rows, err := x.st.Alarms(t.Context(), x.now())
		x.ok(err)
		for _, r := range rows {
			if r.Event == ruleOf(mcp.KindDiskFull, crit).event && r.OverAt.IsZero() {
				n += len(r.Items)
			}
		}
		return n
	}
	x.machineBeat(one, bad)
	x.want("the first", x.hear("disk"), "sound|ACT NOW")
	unread()
	for range 3 {
		x.want("unread", look())
		if f := x.srv.alarms.looked.Load().fault; f != api.AlarmLookStore {
			t.Fatalf("fault %q", f)
		}
		if n := open(); n != 1 {
			t.Fatalf("%d open", n)
		}
	}
	x.srv.alarms.fleet = read
	x.want("read again", look(), "sound|ACT NOW")
	if n := open(); n != 2 {
		t.Errorf("%d open", n)
	}
}

// A machine that got a short name of its own is not called by its real one once
// it was removed, whatever is changed since. In doubt it is "a removed machine".
func TestRemovedMachineKeepsItsShortName(t *testing.T) {
	type env struct {
		*soundEnv
		save func(id, name string)
		one  string // the machine that is removed
		two  string
	}
	settings := func(e env) (set alarmSettings) {
		_, err := e.st.GetSetting(e.t.Context(), store.SettingAlarms, &set)
		e.ok(err)
		return set
	}
	own, unnamed := "front (removed): ", "A removed machine: "
	for name, c := range map[string]struct {
		then func(env)
		want string
	}{
		"nothing changed":     {func(env) {}, own},
		"another is named":    {func(e env) { e.save(e.two, "back") }, own},
		"another is unnamed":  {func(e env) { e.save(e.two, "back"); e.save(e.two, "") }, own},
		"saved from old page": {func(e env) { e.save(e.one, ""); e.save(e.two, "back") }, own},
		"another is removed": {func(e env) {
			e.save(e.two, "back")
			e.ok(e.st.RevokeMachine(e.t.Context(), e.two, e.now()))
			e.save(e.one, "x")
		}, own},
		"the token is replaced": {func(e env) {
			e.mustStatus(http.StatusOK, "DELETE", "/api/ui/alarms/token", api.ClearTokenRequest{Password: testPassword})
			set := settings(e)
			set.Enabled, set.BotID, set.Bot, set.Address, set.Group = true, 5, "fake_bot", "-100", "CI"
			e.ok(e.st.PutSetting(e.t.Context(), store.SettingAlarms, set))
			e.ok(e.st.PutSecret(e.t.Context(), store.SecretTelegram, alarmToken))
		}, own},
		"the server starts anew": {func(e env) {
			e.save(e.two, "back")
			old := e.srv.alarms.rt
			srv, err := New(e.srv.Cfg, e.st, e.srv.Log)
			e.ok(err)
			srv.Now, srv.alarms.rt, srv.alarms.pause, srv.alarms.began = e.now, old, func(context.Context) {}, e.now().Add(-time.Hour)
			srv.alarms.read = e.srv.alarms.read
			e.srv = srv
		}, own},
		// An older version forgot the names of removed machines at the next save.
		"forgotten by an older version": {func(e env) {
			_, err := e.st.DB.Exec(`UPDATE settings SET value_json = json_remove(value_json, '$.names', '$.names_since') WHERE key = ?`, store.SettingAlarms)
			e.ok(err)
		}, unnamed},
	} {
		t.Run(name, func(t *testing.T) {
			l := waiting(t)
			l.minute()
			x := listen(l.e)
			l.e.login()
			e := env{x, func(id, name string) {
				l.e.mustStatus(http.StatusOK, "PATCH", "/api/ui/alarms", api.AlarmPatch{Names: map[string]string{id: name}})
			}, l.id[0], l.id[1]}
			e.save(e.one, "front")
			x.hear("start ended") // a look before it is removed
			l.e.advance(time.Minute)
			l.exec(`UPDATE scaler_actions SET start_power = 'stopped', start_power_since = ?`, l.e.now().Unix())
			x.ok(l.e.st.RevokeMachine(t.Context(), e.one, l.e.now()))
			c.then(e)
			x.want("told", x.hear("start ended"), "sound|"+c.want)
			for hour := range 2 {
				l.e.advance(time.Hour)
				for _, m := range x.hear("start ended") {
					if !strings.Contains(m, strings.TrimPrefix(c.want, "A ")) || strings.Contains(m, "build-1") {
						t.Errorf("hour %d: %q", hour, m)
					}
				}
			}
		})
	}
}

// Since when the names of removed machines are kept is stored at the first look, and
// stays when the token is removed or replaced: a real name is said only after it.
func TestNamesSinceIsKept(t *testing.T) {
	for name, change := range map[string]func(x *soundEnv){
		"nothing changed": func(x *soundEnv) {},
		"the token is removed": func(x *soundEnv) {
			x.mustStatus(http.StatusOK, "DELETE", "/api/ui/alarms/token", api.ClearTokenRequest{Password: testPassword})
		},
		"another bot": func(x *soundEnv) {
			x.mustStatus(http.StatusOK, "PUT", "/api/ui/alarms/token", api.AlarmToken{Token: alarmToken, Password: testPassword})
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := waiting(t)
			l.minute()
			x := listen(l.e)
			set := func(change func(*alarmSettings)) {
				var set alarmSettings
				_, err := x.st.GetSetting(t.Context(), store.SettingAlarms, &set)
				x.ok(err)
				change(&set)
				x.ok(x.st.PutSetting(t.Context(), store.SettingAlarms, set))
			}
			set(func(s *alarmSettings) { s.NamesSince, s.BotID = time.Time{}, 4 }) // as before this was stored; the token's bot is 5
			l.e.login()
			x.hear("start ended") // the first look
			l.e.advance(time.Minute)
			x.ok(l.e.st.RevokeMachine(t.Context(), l.id[0], l.e.now()))
			l.e.advance(time.Minute)
			change(x)
			set(func(s *alarmSettings) {
				s.Enabled, s.BotID, s.Bot, s.Address, s.Group = true, 5, "fake_bot", "-100", "CI"
			})
			x.ok(x.st.PutSecret(t.Context(), store.SecretTelegram, alarmToken))
			l.exec(`UPDATE scaler_actions SET start_power = 'stopped', start_power_since = ?`, l.e.now().Unix())
			x.want("told", x.hear("start ended"), "sound|build-1 (removed): ")
		})
	}
}

// Without the names of removed machines the messages go out all the same.
func TestAlarmNamesUnread(t *testing.T) {
	l := waiting(t)
	l.minute()
	l.exec(`UPDATE scaler_actions SET start_power = 'stopped', start_power_since = ?`, l.e.now().Unix())
	x := listen(l.e)
	x.ok(l.e.st.RevokeMachine(t.Context(), l.id[0], l.e.now()))
	x.srv.alarms.read = func(context.Context) (mcp.Attention, error) { // the list itself needs the names too
		it := scalerItem("start_unresolved", mcp.SeverityWarning)
		it.Subject.Machine = &mcp.MachineRef{ID: l.id[0], Name: "build-1"}
		return mcp.Attention{Items: []mcp.AttentionItem{it}}, nil
	}
	l.exec(`UPDATE machines SET revoked_at = 'unreadable' WHERE id = ?`, l.id[0])
	x.want("told", x.hear("start ended"), "sound|A removed machine: ")
}
