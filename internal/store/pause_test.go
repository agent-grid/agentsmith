package store

import (
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

const (
	bootA, bootB, bootC = "aaaaaaaaaaaa", "bbbbbbbbbbbb", "cccccccccccc"
	pause1, pause2      = "11111111111111111111111111111111", "22222222222222222222222222222222"
)

// pauseStore is a database from right before machine_pause, with machines in
// it, upgraded. The migration is found by what it does, not by its number.
func pauseStore(t *testing.T) *Store {
	t.Helper()
	all := migrations
	at := slices.IndexFunc(all, func(m string) bool { return strings.Contains(m, "CREATE TABLE machine_pause ") })
	if at < 0 {
		t.Fatal("no migration makes machine_pause")
	}
	defer func() { migrations = all }()
	path := filepath.Join(t.TempDir(), "before.db")
	migrations = all[:at]
	old, err := Open(path)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.DB.Exec(`INSERT INTO machines (id, display_name, token_hash, created_at) VALUES ('m_1', 'build-1', 'x', 1), ('m_2', 'build-2', 'y', 1)`); err != nil {
		t.Fatal(err)
	}
	old.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if got := schemaVersion(t, s); got != len(all) {
		t.Fatalf("schema v%d", got)
	}
	return s
}

type pauseBeats struct {
	t   *testing.T
	s   *Store
	now time.Time
}

func newPauseBeats(t *testing.T, s *Store) *pauseBeats {
	b := &pauseBeats{t: t, s: s, now: time.Unix(1_800_000_000, 0).UTC()}
	s.Clock = func() time.Time { return b.now }
	return b
}

func (b *pauseBeats) beat(look *api.PauseLook) {
	b.t.Helper()
	b.now = b.now.Add(10 * time.Second)
	b.beatAt(b.now, b.now, look)
}

func (b *pauseBeats) beatAt(now, sent time.Time, look *api.PauseLook) {
	b.t.Helper()
	if _, err := b.s.ApplyHeartbeat(b.t.Context(), "m_1", now, api.Heartbeat{SentAt: sent, Host: api.Host{Hostname: "build-1"}, Pause: look}); err != nil {
		b.t.Fatal(err)
	}
}

func (b *pauseBeats) look(state, boot string, uptime int64, id string) *api.PauseLook {
	return &api.PauseLook{State: state, Boot: boot, UptimeS: uptime, ID: id, At: b.now.Add(10 * time.Second)}
}

// want checks the state, the last look's id and uptime, and the last open pause.
func (b *pauseBeats) want(step, state string, uptime int64, open string, ended bool) api.MachinePause {
	b.t.Helper()
	got, err := b.s.MachinePause(b.t.Context(), "m_1")
	if err != nil {
		b.t.Fatal(err)
	}
	id := ""
	if got.LastOpen != nil {
		id = got.LastOpen.ID
	}
	if got.State != state || got.Last == nil || got.Last.UptimeS != uptime || id != open || (got.LastOpenEndedAt != nil) != ended {
		b.t.Fatalf("%s: %s last %+v open %+v ended %v", step, got.State, got.Last, got.LastOpen, got.LastOpenEndedAt)
	}
	return got
}

func TestPauseUpgradeAndOldAgent(t *testing.T) {
	s := pauseStore(t)
	b := newPauseBeats(t, s)
	none := func(step string) {
		t.Helper()
		got, err := s.MachinePause(t.Context(), "m_1")
		if err != nil || !reflect.DeepEqual(got, api.MachinePause{State: api.PauseNotReported}) {
			t.Fatalf("%s: %+v, %v", step, got, err)
		}
	}
	none("after the upgrade")
	b.beat(nil)
	none("an old agent reports nothing")

	paused := b.look(api.PausePaused, bootA, 100, pause1)
	paused.FrozenFor, paused.Code = 61, "thaw_failed"
	b.beat(paused)
	got := b.want("a new agent", api.PausePaused, 100, pause1, false)
	if got.Last.FrozenFor != 61 || got.Last.Code != "thaw_failed" || got.Last.Boot != bootA || !got.Last.At.Equal(b.now) || *got.LastOpen != *got.Last {
		t.Fatalf("%+v", got.Last)
	}
	b.beat(nil)
	b.want("the old agent again", api.PauseNotReported, 100, pause1, false)
	if other, err := s.MachinePause(t.Context(), "m_2"); err != nil || other.State != api.PauseNotReported || other.LastOpen != nil {
		t.Fatalf("another machine: %+v, %v", other, err)
	}
}

// Only a look that shows idle settles an open pause.
func TestPauseStaysOpenUntilIdle(t *testing.T) {
	b := newPauseBeats(t, pauseStore(t))
	b.beat(b.look(api.PauseSealed, bootA, 100, pause1))
	unknown := b.look(api.PauseUnknown, bootA, 110, "")
	unknown.Reason = api.PauseTimeout
	b.beat(unknown)
	if got := b.want("no answer", api.PauseUnknown, 110, pause1, false); got.Reason != api.PauseTimeout {
		t.Fatalf("reason %q", got.Reason)
	}
	b.beat(b.look(api.PauseNoCommand, bootA, 120, ""))
	b.want("the command is gone", api.PauseNoCommand, 120, pause1, false)
	b.beat(b.look(api.PauseIdle, bootA, 130, pause1))
	got := b.want("over", api.PauseIdle, 130, pause1, true)
	if !got.LastOpenEndedAt.Equal(b.now) {
		t.Fatalf("ended at %v", got.LastOpenEndedAt)
	}
	ended := b.now
	b.beat(b.look(api.PauseIdle, bootA, 140, pause1))
	if got := b.want("still over", api.PauseIdle, 140, pause1, true); !got.LastOpenEndedAt.Equal(ended) {
		t.Fatalf("ended again at %v", got.LastOpenEndedAt)
	}
	b.beat(b.look(api.PausePaused, bootA, 150, pause2))
	b.want("a second pause", api.PausePaused, 150, pause2, false)
}

func TestPauseOlderLookChangesNothing(t *testing.T) {
	b := newPauseBeats(t, pauseStore(t))
	b.beat(b.look(api.PausePaused, bootA, 100, pause1))
	b.beat(b.look(api.PauseIdle, bootA, 90, "")) // received later, but older
	b.want("earlier in this boot", api.PausePaused, 100, pause1, false)

	b.beat(b.look(api.PausePaused, bootB, 5, pause1))
	b.want("a new boot counts from the start", api.PausePaused, 5, pause1, false)
	b.beat(b.look(api.PauseIdle, bootA, 999, ""))
	b.want("from the boot before", api.PausePaused, 5, pause1, false)

	// Without a boot there is no order but that of receipt.
	late := b.look(api.PauseNoCommand, "", 0, "")
	b.beatAt(b.now.Add(-time.Second), b.now, late)
	b.want("received before", api.PausePaused, 5, pause1, false)
	b.beatAt(b.now.Add(-time.Second), b.now, nil)
	b.want("silence received before", api.PausePaused, 5, pause1, false)
	b.beat(late)
	b.want("received after", api.PauseNoCommand, 0, pause1, false)
	b.beat(b.look(api.PauseIdle, bootB, 4, ""))
	b.want("the order is kept", api.PauseNoCommand, 0, pause1, false)
	b.beat(b.look(api.PauseIdle, bootC, 3, ""))
	b.want("a third boot", api.PauseIdle, 3, pause1, true)
}

// The agent's clock decides nothing: it may be wrong, and it may be set back.
func TestPauseTimeIsTheServers(t *testing.T) {
	b := newPauseBeats(t, pauseStore(t))
	send := func(uptime int64, sent time.Time, ago time.Duration, want time.Time) {
		t.Helper()
		l := b.look(api.PausePaused, bootA, uptime, pause1)
		l.At = sent.Add(-ago)
		b.now = b.now.Add(10 * time.Second)
		b.beatAt(b.now, sent, l)
		if got := b.want("look", api.PausePaused, uptime, pause1, false); !got.Last.At.Equal(want) {
			t.Fatalf("at %v, want %v", got.Last.At, want)
		}
	}
	at := func(ago time.Duration) time.Time { return b.now.Add(10*time.Second - ago) }
	send(100, b.now.Add(3*time.Hour), 7*time.Second, at(7*time.Second))
	send(110, b.now.Add(-5*time.Hour), 2*time.Second, at(2*time.Second)) // set back
	send(120, b.now, -time.Minute, at(0))                                // never in the future
	send(130, time.Time{}, 0, at(0))
}

// record is the one record of a pause.
func (b *pauseBeats) record(step, id string) api.PauseRecord {
	b.t.Helper()
	got, err := b.s.MachinePause(b.t.Context(), "m_1")
	if err != nil {
		b.t.Fatal(err)
	}
	var found []api.PauseRecord
	for _, r := range got.Recent {
		if r.ID == id {
			found = append(found, r)
		}
	}
	if len(found) != 1 {
		b.t.Fatalf("%s: %d records of the pause: %+v", step, len(found), got.Recent)
	}
	return found[0]
}

// wantTime compares a time, in seconds before now; -1 is one that is absent.
func (b *pauseBeats) wantTime(step string, got api.PauseTime, at, notBefore, notAfter int) {
	b.t.Helper()
	rel := func(p *time.Time) int {
		if p == nil {
			return -1
		}
		return int(b.now.Sub(*p).Seconds())
	}
	if rel(got.At) != at || rel(got.NotBefore) != notBefore || rel(got.NotAfter) != notAfter {
		b.t.Fatalf("%s: %d, not before %d, not after %d; want %d, %d, %d", step, rel(got.At), rel(got.NotBefore), rel(got.NotAfter), at, notBefore, notAfter)
	}
}

func ended(id string, change func(*api.PauseEnded)) *api.PauseEnded {
	e := &api.PauseEnded{How: "timer", ID: id, Boot: bootA, Runners: []int64{101, 102}, EndedAgo: 12, Killed: api.PauseKilledYes, KilledAgo: 35,
		EndedAtUnreliable: time.Unix(5, 0).UTC(), KilledAtUnreliable: time.Unix(4, 0).UTC()}
	if change != nil {
		change(e)
	}
	return e
}

const slack = int(reportSlack / time.Second)

// A pause that began and ended between two looks is recorded once, by its id.
func TestPauseBetweenTwoLooks(t *testing.T) {
	b := newPauseBeats(t, pauseStore(t))
	idle := func(last *api.PauseEnded) {
		t.Helper()
		l := b.look(api.PauseIdle, bootA, b.now.Unix()-1_799_999_000, "")
		l.Last = last
		b.beat(l)
	}
	idle(&api.PauseEnded{How: api.PauseHowNone, Killed: api.PauseKilledNo})
	idle(ended(pause1, nil))
	r := b.record("first seen", pause1)
	if r.Open || r.How != "timer" || r.Boot != bootA || !slices.Equal(r.Runners, []int64{101, 102}) || r.Killed != api.PauseKilledYes || r.KilledAtUnreliable.Unix() != 4 || r.EndedAtUnreliable.Unix() != 5 {
		t.Fatalf("%+v", r)
	}
	b.wantTime("paused", r.PausedAt, -1, 10+slack, 0)
	b.wantTime("runners ended", r.KilledAt, 35, 10+slack, 0)
	b.wantTime("over", r.EndedAt, 12, 10+slack, 0)

	// The same again adds nothing and moves nothing.
	idle(ended(pause1, func(e *api.PauseEnded) { e.EndedAgo, e.KilledAgo, e.How = 99, 99, "thaw" }))
	if again := b.record("again", pause1); !reflect.DeepEqual(again, r) {
		t.Fatalf("changed:\n%+v\n%+v", again, r)
	}
	// Nor does one that knows less.
	idle(&api.PauseEnded{How: api.PauseHowUnknown, ID: pause1, Killed: api.PauseKilledUnknown})
	if again := b.record("less", pause1); !reflect.DeepEqual(again, r) {
		t.Fatalf("changed:\n%+v\n%+v", again, r)
	}
	// A "no" stays too: it is what the command knew.
	idle(ended(pause2, func(e *api.PauseEnded) {
		e.Killed, e.KilledAgo, e.KilledAtUnreliable = api.PauseKilledNo, 0, time.Time{}
	}))
	r = b.record("not ended", pause2)
	idle(&api.PauseEnded{How: api.PauseHowUnknown, ID: pause2, Killed: api.PauseKilledUnknown})
	if again := b.record("less about it", pause2); again.Killed != api.PauseKilledNo || !reflect.DeepEqual(again, r) {
		t.Fatalf("changed:\n%+v\n%+v", again, r)
	}
}

// After a restart there are no seconds. The machine's own time is kept to be
// shown, and only the bounds say when it was. An unclear look moves no bound.
func TestPauseBoundsWithoutSeconds(t *testing.T) {
	b := newPauseBeats(t, pauseStore(t))
	none := &api.PauseEnded{How: api.PauseHowNone, Killed: api.PauseKilledNo}
	first := b.look(api.PauseIdle, bootA, 100, "")
	first.Last = none
	b.beat(first)
	paused := b.look(api.PausePaused, bootA, 110, pause1)
	paused.FrozenFor, paused.Killed, paused.Last = 3, api.PauseKilledNo, none
	b.beat(paused)
	b.wantTime("paused", b.record("paused", pause1).PausedAt, 3, 10+slack, 0)
	unknown := b.look(api.PauseUnknown, bootA, 120, "")
	unknown.Reason = api.PauseTimeout
	b.beat(unknown)
	b.beat(nil)
	after := b.look(api.PauseIdle, bootB, 5, pause1)
	after.Last = ended(pause1, func(e *api.PauseEnded) { e.EndedAgo, e.KilledAgo = 0, 0 })
	b.beat(after)
	r := b.record("after the restart", pause1)
	b.wantTime("runners ended", r.KilledAt, -1, 30+slack, 0)
	b.wantTime("over", r.EndedAt, -1, 30+slack, 0)
	b.wantTime("paused", r.PausedAt, 33, 40+slack, 30)
}

// The three times of one pause that the server saw from start to end.
func TestPauseThreeTimes(t *testing.T) {
	b := newPauseBeats(t, pauseStore(t))
	step := func(state string, uptime int64, killed string, frozen, ago int64) api.PauseRecord {
		t.Helper()
		l := b.look(state, bootA, uptime, pause1)
		l.Killed, l.FrozenFor, l.KilledAgo = killed, frozen, ago
		b.beat(l)
		return b.record(state, pause1)
	}
	r := step(api.PausePaused, 100, api.PauseKilledNo, 4, 0)
	b.wantTime("never seen before", r.PausedAt, 4, -1, 0)
	if !r.Open || r.Killed != api.PauseKilledNo || r.How != "" {
		t.Fatalf("%+v", r)
	}
	r = step(api.PauseSealed, 110, api.PauseKilledUnknown, 0, 0)
	b.wantTime("perhaps", r.KilledAt, -1, 10+slack, -1)
	r = step(api.PauseSealed, 120, api.PauseKilledYes, 0, 6)
	b.wantTime("sealed", r.KilledAt, 6, 20+slack, 0)
	r = step(api.PauseUndoing, 130, api.PauseKilledUnknown, 0, 0)
	if r.Killed != api.PauseKilledYes {
		t.Fatalf("a yes was taken back: %+v", r)
	}
	over := b.look(api.PauseIdle, bootA, 140, pause1)
	over.Last = ended(pause1, func(e *api.PauseEnded) { e.EndedAgo, e.Outcome, e.How = 2, "failed", "thaw" })
	b.beat(over)
	r = b.record("over", pause1)
	b.wantTime("paused", r.PausedAt, 44, -1, 40)
	b.wantTime("runners ended", r.KilledAt, 26, 40+slack, 20)
	b.wantTime("over", r.EndedAt, 2, 10+slack, 0)
	if r.Open || r.How != "thaw" || r.Outcome != "failed" {
		t.Fatalf("%+v", r)
	}
}

// A command that doesn't name the last pause yet: whatever isn't known is
// unknown, and no bound is narrower than what was seen.
func TestPauseOlderCommand(t *testing.T) {
	b := newPauseBeats(t, pauseStore(t))
	b.beat(b.look(api.PauseIdle, bootA, 100, pause1)) // over before anybody looked
	r := b.record("idle", pause1)
	b.wantTime("over", r.EndedAt, -1, -1, 0)
	if r.Open || r.How != api.PauseHowUnknown || r.Killed != api.PauseKilledUnknown || r.Runners != nil {
		t.Fatalf("%+v", r)
	}
	paused := b.look(api.PausePaused, bootA, 110, pause2)
	paused.Killed = api.PauseKilledUnknown
	b.beat(paused)
	b.beat(b.look(api.PauseIdle, bootA, 120, pause2))
	r = b.record("the second", pause2)
	b.wantTime("over", r.EndedAt, -1, 10+slack, 0)
	b.wantTime("perhaps ended", r.KilledAt, -1, 20+slack, 0) // the search must be the wider one
	if r.Killed != api.PauseKilledUnknown {
		t.Fatalf("%+v", r)
	}
	// Once the command says more, that is filled in.
	more := b.look(api.PauseIdle, bootA, 130, "")
	more.Last = ended(pause2, func(e *api.PauseEnded) {
		e.Killed, e.KilledAgo, e.KilledAtUnreliable = api.PauseKilledNo, 0, time.Time{}
	})
	b.beat(more)
	r = b.record("more", pause2)
	b.wantTime("not ended after all", r.KilledAt, -1, -1, -1)
	b.wantTime("over", r.EndedAt, 12, 20+slack, 10)
	if r.How != "timer" || r.Killed != api.PauseKilledNo {
		t.Fatalf("%+v", r)
	}
}

// Another pause is open: the one before is over, though nobody saw how, and it
// may have been sealed since the last look.
func TestPauseEndedUnseen(t *testing.T) {
	b := newPauseBeats(t, pauseStore(t))
	one := b.look(api.PausePaused, bootA, 100, pause1)
	one.Killed = api.PauseKilledNo
	b.beat(one)
	two := b.look(api.PausePaused, bootA, 110, pause2)
	two.Killed = api.PauseKilledNo
	b.beat(two)
	r := b.record("the first", pause1)
	if r.Open || r.How != api.PauseHowUnknown || r.Killed != api.PauseKilledUnknown {
		t.Fatalf("%+v", r)
	}
	b.wantTime("perhaps ended", r.KilledAt, -1, 10+slack, 0)
	// The look before named no last pause, so the second may be older than it.
	b.wantTime("the second", b.record("the second", pause2).PausedAt, -1, -1, 0)
}

func TestPauseRecordsAreBounded(t *testing.T) {
	b := newPauseBeats(t, pauseStore(t))
	for i := range keptPauses + 3 {
		l := b.look(api.PauseIdle, bootA, int64(100+i), "")
		l.Last = ended(fmt.Sprintf("%032x", i), nil)
		b.beat(l)
	}
	var n int
	if err := b.s.DB.QueryRow(`SELECT COUNT(*) FROM machine_pauses`).Scan(&n); err != nil || n != keptPauses {
		t.Fatalf("%d records, %v", n, err)
	}
	got, err := b.s.MachinePause(t.Context(), "m_1")
	if err != nil || len(got.Recent) != recentPauses || got.Recent[0].ID != fmt.Sprintf("%032x", keptPauses+2) {
		t.Fatalf("%+v, %v", got.Recent, err)
	}
}
