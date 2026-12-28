package store

import (
	"path/filepath"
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
		if err != nil || got != (api.MachinePause{State: api.PauseNotReported}) {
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
