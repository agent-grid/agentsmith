//go:build !windows

package server

import (
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// What a request made now can cost the fast read and the starts. In our own hour
// it counts for 61 minutes: until then every read of 45 has to fit in, and 200 for
// starts, besides what was made before and still counts. In GitHub's it counts
// until the reset: until then 50 a minute stay free, a read and a full sync.
func TestFastSpare(t *testing.T) {
	now := jobTestNow.Truncate(time.Minute).Add(20 * time.Second)
	type made map[int]int // so many minutes ago, so many requests
	for name, c := range map[string]struct {
		fast, syncs made
		left        int // above the floor at GitHub, -1: not known
		reset       time.Duration
		perRead     int
		every       time.Duration
		want        int
	}{
		"nothing used":                    {nil, nil, -1, 0, 45, time.Minute, 3000 - 200 - 61*45},
		"used just now":                   {made{0: 50}, nil, -1, 0, 45, time.Minute, 5},
		"none is left":                    {made{0: 55}, nil, -1, 0, 45, time.Minute, 0},
		"used half an hour ago":           {made{30: 1400}, nil, -1, 0, 45, time.Minute, 2800 - 31*45 - 1400},
		"used since half an hour ago":     {made{30: 1300, 10: 100, 0: 3}, nil, -1, 0, 45, time.Minute, 2800 - 31*45 - 1403},
		"over in a minute":                {made{60: 2750}, nil, -1, 0, 45, time.Minute, 2800 - 45 - 2750},
		"over":                            {made{61: 3000}, nil, -1, 0, 45, time.Minute, 55},
		"the clock was set back":          {made{-1: 8}, nil, -1, 0, 45, time.Minute, 2800 - 62*45 - 8},
		"GitHub has less":                 {nil, nil, 3000, 59 * time.Minute, 45, time.Minute, 3000 - 2950 - 45},
		"GitHub has less for a while":     {nil, nil, 550, 10 * time.Minute, 45, time.Minute, 550 - 500 - 45},
		"right before GitHub's reset":     {nil, nil, 80, 30 * time.Second, 45, time.Minute, 80 - 25 - 45},
		"GitHub's hour is over":           {nil, nil, 0, -time.Second, 45, time.Minute, 55},
		"the largest of the syncs":        {nil, made{5: 60, 30: 90, 60: 70}, 640, 10 * time.Minute, 45, time.Minute, 640 - 500 - 45 - 90},
		"a sync of more than an hour ago": {nil, made{61: 500}, 550, 10 * time.Minute, 45, time.Minute, 550 - 500 - 45},
		"reads every 90 seconds":          {nil, nil, -1, 0, 67, 90 * time.Second, 2800 - 41*67},
		"reads that take the hour":        {nil, nil, -1, 0, 50, time.Minute, 2800 - 61*50},
	} {
		at := func(of made) map[int64]int {
			minutes := map[int64]int{}
			for ago, n := range of {
				minutes[now.Add(-time.Duration(ago)*time.Minute).Truncate(time.Minute).Unix()] = n
			}
			return minutes
		}
		b := githubBudget{FastMinutes: at(c.fast), Minutes: at(c.syncs)}
		if c.left >= 0 {
			left := 1600 + c.left
			b.Remaining, b.Reset = &left, now.Add(c.reset)
		}
		if got := b.fastSpare(now, 3000, 1600, c.perRead, c.every); got != c.want {
			t.Errorf("%s: %d requests can be spared, want %d", name, got, c.want)
		}
	}
}

// sharedHours are five hours of the App's requests, minute by minute, as the fast
// read, the full sync, a start every 3 minutes and one hold after another share
// them. The fast read makes what load says, a full sync what sync says, planned
// like the server's. The holds, if any, take all that they may.
type sharedHours struct {
	load, sync       func(i int) int // of minute i, of sync i
	start            int             // what one takes
	holds, holdsLast bool
}

// run returns for how many minutes the fast read was paused, how many starts did
// not get what they need, what the holds got, and the most that counted at once.
func (c sharedHours) run() (paused, late, got, most int) {
	const limit, floor = queueRequestsOwn, syncNowFloor
	left, next, syncs := 5000, jobTestNow, 0
	b := githubBudget{rateReading: rateReading{Remaining: &left, Reset: jobTestNow.Add(25 * time.Minute)}, FastMinutes: map[int64]int{}, Minutes: map[int64]int{}}
	for m := range 5 * 60 {
		now := jobTestNow.Add(time.Duration(m)*time.Minute + 20*time.Second)
		if !b.Reset.After(now) {
			left, b.Reset = 5000, b.Reset.Add(time.Hour)
		}
		request := func(n int) (made int) {
			for ; made < n && b.fastPause(now, limit, floor) == nil; made++ {
				b.FastMinutes[now.Truncate(time.Minute).Unix()]++
				left--
			}
			return made
		}
		hold := func() { got += request(b.fastSpare(now, limit, floor, 45, time.Minute)) }
		if c.holds && !c.holdsLast {
			hold()
		}
		if m%3 == 1 && request(c.start) < c.start {
			late++
		}
		if want := c.load(m); request(want) < want {
			paused++
		}
		if !now.Before(next) {
			n := c.sync(syncs)
			b.Minutes[now.Truncate(time.Minute).Unix()] += n
			left -= n
			syncs++
			next = now.Add(max(6*time.Minute, queueRoomDelay(n, b, limit, floor, now)))
		}
		if c.holds && c.holdsLast {
			hold()
		}
		most = max(most, b.fastUsed(now))
	}
	return paused, late, got, most
}

// One hold after another pauses the fast read no longer than none does, and lets
// no start wait, however the load rises and with 200 requests an hour for starts.
// The margin is for a full sync that takes more than any in the hour before, here
// 250 requests instead of 100: it was planned for as many as the last one, so it
// can take the last read before GitHub's reset, a minute in five hours.
func TestHoldsDontPauseTheQueueRead(t *testing.T) {
	always := func(n int) func(int) int { return func(int) int { return n } }
	for name, load := range map[string]func(int) int{
		"busy": always(30), "at its cap": always(45),
		"rising":                 func(m int) int { return min(45, 6+max(0, m-60)/2) },
		"quiet, then at its cap": func(m int) int { return 6 + 39*min(1, m/90) },
		"up and down":            func(m int) int { return 5 + 40*(m/30%2) },
	} {
		for _, c := range []struct {
			start, margin int
			sync          func(int) int
		}{{0, 0, always(100)}, {10, 0, always(100)}, {10, 1, func(i int) int { return 100 + 150*(i%5/4) }}} {
			for _, last := range []bool{false, true} {
				h := sharedHours{load: load, sync: c.sync, start: c.start, holdsLast: last}
				paused, late, _, _ := h.run()
				h.holds = true
				p, l, got, most := h.run()
				if p > paused+c.margin || l > late || got == 0 || most > 3000 {
					t.Errorf("%s, %d a start, holds last %v: paused for %d minutes instead of %d, %d starts late instead of %d, %d requests for holds, at most %d in an hour",
						name, c.start, last, p, paused, l, late, got, most)
				}
			}
		}
	}
}

// shares is what is known of the requests: how many of the fast read's hour are
// used, and how many it can spare now.
func (h *heldFixture) shares() (used, spare int) {
	h.t.Helper()
	cred, ok, err := h.e.srv.scalerCredential(h.t.Context())
	if err != nil || !ok {
		h.t.Fatal(ok, err)
	}
	b, err := h.e.srv.readGitHubBudget(h.t.Context(), cred.BudgetKey)
	if err != nil {
		h.t.Fatal(err)
	}
	return b.fastUsed(h.e.now()), b.fastSpare(h.e.now(), queueRequestsOwn, cred.queueFloor(), 45, time.Minute)
}

// A read for the holds makes only requests that can be spared, out of our own hour
// and out of what GitHub has left. One that isn't whole for that is none: the wait
// begins again, and the reason says it. The runner list that decisions and starts
// share then stays as it was. Under a low cap nothing is ever left.
func TestHoldReadsTakeWhatCanBeSpared(t *testing.T) {
	for _, c := range []struct {
		cap, used, left int // cap 0: the default; left -1: GitHub says nothing of it
		whole           bool
	}{{0, 30, -1, true}, {0, 55, -1, false}, {0, 0, 3100, true}, {0, 0, 3045, false}, {1000, 0, -1, true}, {500, 0, -1, false}} {
		t.Run(fmt.Sprintf("cap %d, %d used, %d left", c.cap, c.used, c.left), func(t *testing.T) {
			h := newHeldFixture(t)
			h.held()
			if err := h.e.st.PutSetting(t.Context(), store.SettingGitHubAppRequestsPerHour, c.cap); err != nil {
				t.Fatal(err)
			}
			h.minute()
			h.spent(c.used, c.left, time.Hour)
			list := h.e.srv.scaler.lists["acme"]
			sent, _ := h.cost(h.follow)
			why, off := h.waits()
			if c.whole && (sent == 0 || why.Why != "" || off.IsZero()) ||
				!c.whole && (sent != 0 || why != (holdWhy{refusedTooMuch, ""}) || !off.IsZero() || h.e.srv.scaler.lists["acme"] != list) {
				t.Errorf("%d requests, waits for %+v, off since %v", sent, why, off)
			}
		})
	}
}

// A single read can't take more either, however much there is to read. What it did
// not get to proves nothing.
func TestHoldReadEndsWithTheSpareRequests(t *testing.T) {
	h := newHeldFixture(t)
	h.held()
	for i := range 300 { // GitHub lists 100 on a page
		h.q.add(holdWeb, int64(1000+i), h.e.now().Add(-24*time.Hour), []string{"queued", "in_progress", "waiting"}[i%3], []string{"docs"}, "queued")
	}
	h.quiet(holdEvery)
	_, before := h.shares()
	_, counted := h.cost(h.follow)
	if _, left := h.shares(); counted < before || left > 0 || left < -1 { // two are made at once
		t.Errorf("%d requests, %d could be spared before and %d now", counted, before, left)
	}
	if why, off := h.waits(); why != (holdWhy{refusedTooMuch, ""}) || !off.IsZero() {
		t.Errorf("it waits for %+v, off since %v", why, off)
	}
}

// A hold is closed although no request can be spared, for its machine can't be
// started before. The hour's 3,000 are the end for that read too. The other holds
// get nothing of it.
func TestHoldIsClosedWithNothingToSpare(t *testing.T) {
	h := newHeldFixtureN(t, 3)
	for range 4 {
		h.turn()
	}
	h.hub(func() { h.labels[0], h.labels[1] = stopHeld, stopHeld })
	h.turn()
	holds, err := h.e.st.ScalerHolds(t.Context())
	if err != nil || len(holds) != 2 {
		t.Fatalf("%+v, %v", holds, err)
	}
	if holds[0].MachineID != h.id[0] {
		holds[0], holds[1] = holds[1], holds[0]
	}
	if err := h.e.srv.endHold(t.Context(), &holds[0], holdWhy{holdNotWanted, ""}); err != nil {
		t.Fatal(err)
	}
	h.relabels(customS)
	h.turn()
	h.wantHold(store.HoldRelease, holdWhy{holdNotWanted, ""}) // it ended less than 2 minutes ago
	for _, c := range []struct {
		used, sent int
		phase      string
		other      holdWhy
	}{
		{3000, 0, store.HoldRelease, holdWhy{refusedTooMuch, ""}},
		{2999, 1, store.HoldClosed, holdWhy{refusedTooMuch, ""}},
	} {
		h.minute()
		h.spent(c.used, -1, time.Hour)
		sent, _ := h.cost(h.follow)
		h.wantHold(c.phase, holdWhy{holdNotWanted, ""})
		if other := h.e.srv.holdWaitsFor(holds[1].ID, h.e.now()); sent != c.sent || other != c.other {
			t.Errorf("%d used: %d requests, the other hold waits for %+v", c.used, sent, other)
		}
		if used, _ := h.shares(); used != 3000 {
			t.Errorf("%d used: %d after it", c.used, used)
		}
	}
}

// Only the lists of the runners that wait for their labels are read in any case.
func TestHoldReadsClosingListsOnly(t *testing.T) {
	h := newHeldFixture(t)
	h.spent(56, -1, time.Hour)
	at := func(phase, scope string) heldMachine {
		return heldMachine{ScalerHold: store.ScalerHold{ID: 1, Phase: phase, Since: h.e.now(), Roster: []scaler.Listener{{Scope: scope, ID: 101, Name: "build-1-a"}}}}
	}
	r := h.e.srv.readHolds(t.Context(), h.client(), 2, []heldMachine{at(store.HoldRelease, "acme"), at(store.HoldWanted, holdWeb)}, nil)
	if _, read := r.runners["acme"]; !read || len(r.runners) != 1 || !maps.Equal(r.failed, map[string]holdWhy{holdWeb: {refusedTooMuch, ""}}) {
		t.Errorf("read %v, failed %v", r.runners, r.failed)
	}
}
