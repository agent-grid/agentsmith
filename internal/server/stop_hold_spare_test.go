//go:build !windows

package server

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// What a request made now can cost the fast read and the starts: it counts for 61
// minutes in our own hour, and until the reset in GitHub's. Until then every read
// of 42 has to fit in, and 150 for starts, besides what still counts.
func TestFastSpare(t *testing.T) {
	now := jobTestNow.Truncate(time.Minute).Add(20 * time.Second)
	for name, c := range map[string]struct {
		used    map[int]int // so many minutes ago, so many requests
		left    int         // above the floor at GitHub, -1: not known
		reset   time.Duration
		perRead int
		every   time.Duration
		want    int
	}{
		"nothing used":                {nil, -1, 0, 42, time.Minute, 3000 - 150 - 61*42},
		"used just now":               {map[int]int{0: 50}, -1, 0, 42, time.Minute, 238},
		"none is left":                {map[int]int{0: 288}, -1, 0, 42, time.Minute, 0},
		"used half an hour ago":       {map[int]int{30: 1400}, -1, 0, 42, time.Minute, 2850 - 31*42 - 1400},
		"used since half an hour ago": {map[int]int{30: 1300, 10: 100, 0: 3}, -1, 0, 42, time.Minute, 2850 - 31*42 - 1403},
		"over in a minute":            {map[int]int{60: 2750}, -1, 0, 42, time.Minute, 2850 - 42 - 2750},
		"over":                        {map[int]int{61: 3000}, -1, 0, 42, time.Minute, 288},
		"the clock was set back":      {map[int]int{-1: 8}, -1, 0, 42, time.Minute, 2850 - 62*42 - 8},
		"GitHub has less":             {nil, 2905, 59 * time.Minute, 42, time.Minute, 2905 - 150 - 60*42},
		"GitHub has less for a while": {nil, 700, 10 * time.Minute, 42, time.Minute, 700 - 150 - 11*42},
		"GitHub's hour is over":       {nil, 0, -time.Second, 42, time.Minute, 288},
		"reads every 90 seconds":      {nil, -1, 0, 63, 90 * time.Second, 2850 - 41*63},
		"reads that take the hour":    {nil, -1, 0, 50, time.Minute, 2850 - 61*50},
	} {
		b := githubBudget{FastMinutes: map[int64]int{}}
		for ago, n := range c.used {
			b.FastMinutes[now.Add(-time.Duration(ago)*time.Minute).Truncate(time.Minute).Unix()] = n
		}
		if c.left >= 0 {
			left := 1600 + c.left
			b.Remaining, b.Reset = &left, now.Add(c.reset)
		}
		if got := b.fastSpare(now, 3000, 1600, c.perRead, c.every); got != c.want {
			t.Errorf("%s: %d requests can be spared, want %d", name, got, c.want)
		}
	}
}

// How many requests a last look can ever get, worked out by hand, and for how many
// repositories in one group that is enough: it takes 7 for each, and 2 for the group. At
// 3,000 an hour a read of the queue may take 42, and starts 150. What is asked at the end
// of a minute counts until 61 more reads are made, so 3000-61*42-150 = 288 can be spared.
// In the next minute that takes 60 more: 3000-60*42-150 = 330 in all, and one read makes
// no more than 300. The same is found by trying: a look begins at any time of a minute and
// asks for as long as something can be spared, each request counting at once.
func TestMostOfALook(t *testing.T) {
	const step = time.Second / 2
	h := newHeldFixture(t)
	m := heldMachine{agent: []routeRunner{{scope: "acme", githubID: 101, group: "acme:7"}}}
	m.Roster = toHold(m.agent)
	for _, c := range []struct{ limit, every, most, repos int }{
		{3000, 60, 300, 42}, {2000, 60, 220, 31}, {1000, 60, 110, 15}, {500, 60, 0, 0},
		{3000, 30, 300, 42}, {2000, 30, 220, 31}, {1000, 30, 0, 0},
		{2000, 37, 251, 35}, // one read less, but only from 11 seconds into the next minute on
		{2000, 70, 184, 26}, // not one read less within 14 seconds
	} {
		h.queueEvery(time.Duration(c.every) * time.Second)
		if err := h.e.st.PutSetting(t.Context(), store.SettingGitHubAppRequestsPerHour, c.limit); err != nil {
			t.Fatal(err)
		}
		spare, _, most := h.e.srv.spareForHolds(t.Context())
		best := 0
		for start := time.Duration(0); start < time.Minute; start += step {
			b, got := githubBudget{FastMinutes: map[int64]int{}}, 0
			for at := start; at < start+holdLookTime; at += step {
				now := time.Unix(0, 0).Add(at)
				for got < holdReads && spare(b, now) == nil {
					b.FastMinutes[now.Truncate(time.Minute).Unix()]++
					got++
				}
			}
			best = max(best, got)
		}
		if most != c.most || best != c.most {
			t.Errorf("%d an hour, read every %d s: a look can get %d, and by trying %d; want %d", c.limit, c.every, most, best, c.most)
		}
		fits := func(repos int) bool {
			r := &holdRead{most: most, access: map[string][]string{"acme:7": acmeRepos(repos)}}
			return !r.lookSize(m).tooBig()
		}
		if c.repos > 0 && !fits(c.repos) || fits(c.repos+1) {
			t.Errorf("%d an hour, read every %d s: want room for %d repositories, and not for one more", c.limit, c.every, c.repos)
		}
	}

	// Without the settings nobody knows: then no look is said to need too much.
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if spare, _, most := h.e.srv.spareForHolds(gone); most != holdReads || spare(githubBudget{}, h.e.now()) == nil {
		t.Errorf("without the settings a look can get %d", most)
	}
}

// sharedHours are five hours of the App's requests, minute by minute, as the fast
// read, the full sync, a start of 10 requests every so many minutes and one hold
// after another share them. The fast read makes what load says, a full sync what
// sync says, planned like the server's. The holds, if any, take all that they may.
type sharedHours struct {
	load, sync       func(i int) int // of minute i, of sync i
	github           int             // what it gives an hour
	every            int             // minutes from one start to the next, 0: there is none
	holds, holdsLast bool
}

// run returns for how many minutes the fast read was paused, how many starts did
// not get what they need, what the holds got, and the most that counted at once.
func (c sharedHours) run() (paused, late, got, most int) {
	const limit, floor = queueRequestsOwn, syncNowFloor
	left, next, syncs := c.github, jobTestNow, 0
	b := githubBudget{rateReading: rateReading{Remaining: &left, Reset: jobTestNow.Add(25 * time.Minute)}, FastMinutes: map[int64]int{}}
	for m := range 5 * 60 {
		now := jobTestNow.Add(time.Duration(m)*time.Minute + 20*time.Second)
		if !b.Reset.After(now) {
			left, b.Reset = c.github, b.Reset.Add(time.Hour)
		}
		request := func(n int) (made int) {
			for ; made < n && b.fastPause(now, limit, floor) == nil; made++ {
				b.FastMinutes[now.Truncate(time.Minute).Unix()]++
				left--
			}
			return made
		}
		hold := func() { got += request(b.fastSpare(now, limit, floor, 42, time.Minute)) }
		if c.holds && !c.holdsLast {
			hold()
		}
		if c.every > 0 && m%c.every == 1 && request(10) < 10 {
			late++
		}
		if want := c.load(m); request(want) < want {
			paused++
		}
		if !now.Before(next) {
			n := c.sync(syncs)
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
// no start wait for it, however the load rises, with 15 starts an hour, and also
// when GitHub gives 1,000 an hour less. With 20 starts, which take 50 requests more
// than are kept for them, it is 2 minutes longer in five hours. In the last case
// every fifth full sync takes 250 requests although it was planned for 100, as many
// as the one before: that can cost 3 reads before each of GitHub's resets.
func TestHoldsDontPauseTheQueueRead(t *testing.T) {
	always := func(n int) func(int) int { return func(int) int { return n } }
	for name, load := range map[string]func(int) int{
		"busy": always(30), "at its cap": always(42),
		"rising":                 func(m int) int { return min(42, 6+max(0, m-60)/2) },
		"quiet, then at its cap": func(m int) int { return 6 + 36*min(1, m/90) },
		"up and down":            func(m int) int { return 5 + 37*(m/30%2) },
	} {
		for _, c := range []struct {
			github, every int
			sync          func(int) int
			margin        int
		}{{5000, 0, always(100), 0}, {5000, 4, always(100), 0}, {4000, 4, always(100), 0}, {5000, 3, always(100), 2}, {5000, 0, func(i int) int { return 100 + 150*(i%5/4) }, 8}} {
			for _, last := range []bool{false, true} {
				h := sharedHours{load: load, sync: c.sync, github: c.github, every: c.every, holdsLast: last}
				paused, late, _, _ := h.run()
				h.holds = true
				p, l, got, most := h.run()
				if p > paused+c.margin || l > late || got == 0 || most > 3000 {
					t.Errorf("%s, GitHub gives %d, a start every %d minutes, holds last %v: paused for %d minutes instead of %d, %d starts late instead of %d, %d requests for holds, at most %d in an hour",
						name, c.github, c.every, last, p, paused, l, late, got, most)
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
	return b.fastUsed(h.e.now()), b.fastSpare(h.e.now(), queueRequestsOwn, cred.queueFloor(), 42, time.Minute)
}

// A read for the holds makes only requests that can be spared, out of our own hour
// and out of what GitHub has left. One that isn't whole for that is none: the wait
// begins again, and the reason says it. The runner list that decisions and starts
// share then stays as it was. Under a low cap nothing is ever left.
func TestHoldReadsTakeWhatCanBeSpared(t *testing.T) {
	for _, c := range []struct {
		cap, used, left int // cap 0: the default; left -1: GitHub says nothing of it
		whole           bool
	}{{0, 260, -1, true}, {0, 288, -1, false}, {0, 0, 3000, true}, {0, 0, 2712, false}, {1000, 0, -1, true}, {500, 0, -1, false}} {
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

// One read has an end also in a quiet hour, however long the queue is: at most 288
// requests that count, and 300 with those that GitHub answers as not changed, which
// are free. What it did not get to proves nothing, and the reason says it.
func TestHoldReadsNoMoreThanItMay(t *testing.T) {
	h := newHeldFixture(t)
	h.held()
	for i := range holdReads { // GitHub lists 100 on a page
		h.q.add(holdWeb, int64(1000+i), h.e.now().Add(-24*time.Hour), []string{"queued", "in_progress", "waiting"}[i%3], []string{"docs"}, "queued")
	}
	most := 0
	for i := range 5 { // each knows more of them from the ones before
		h.quiet(holdEvery)
		h.spent(0, -1, time.Hour)
		sent, counted := h.cost(h.follow)
		most = max(most, sent)
		if _, left := h.shares(); i == 0 && (counted < 288 || left > 0) || counted > 288 {
			t.Errorf("read %d: %d requests, %d of them counted, %d could be spared after it", i, sent, counted, left)
		}
		if why, off := h.waits(); why != (holdWhy{refusedTooMuch, ""}) || !off.IsZero() {
			t.Errorf("read %d: it waits for %+v, off since %v", i, why, off)
		}
	}
	if most != holdReads {
		t.Errorf("%d requests in one read", most)
	}
}

// Of several requests at once no more are made than can be spared: each is checked and
// counted in one step. Here a read has one left for the runs of eight repositories, and
// asks for four of them at a time.
func TestHoldRequestsAtOnce(t *testing.T) {
	h := newHeldFixture(t)
	h.hub(func() { h.admits, h.gh.group = acmeRepos(8), map[int64]int64{101: 7} })
	client := h.client()
	client.ETags = nil // every answer counts, as in the last look
	for range 20 {
		h.e.advance(time.Millisecond)   // so the runners are read anew
		h.spent(288-3-1, -1, time.Hour) // they come first, then the groups and whom this one admits
		m := heldMachine{ScalerHold: store.ScalerHold{ID: 1, Phase: store.HoldWanted, Since: h.e.now(), Roster: []scaler.Listener{{Scope: "acme", ID: 101, Name: "build-1-a"}}}}
		sent, _ := h.cost(func() { h.e.srv.readHolds(t.Context(), client, 4, []heldMachine{m}, nil) })
		if used, left := h.shares(); sent != 4 || used != 288 || left != 0 {
			t.Fatalf("%d requests were made, %d count now and %d can be spared; want 4, 288 and 0", sent, used, left)
		}
	}
}

// A read that ends because no request can be spared was cut like one that is too
// long. From it no other machine is held while one waits, and until that one's wait
// is over none is read beside it. A hold that runs out of time for that doesn't
// count against its machine. Then the other one is read alone, and held.
func TestHoldReadCutByTheHour(t *testing.T) {
	h := newHeldFixtureN(t, 3)
	h.admit(holdWeb, "acme/api")
	h.hub(func() {
		h.gh.group = map[int64]int64{101: 8, 102: 7} // only machine 1's runner takes jobs of acme/api
		h.gh.groups = func(w http.ResponseWriter, r *http.Request) {
			group := func(id int) any {
				return map[string]any{"id": id, "name": "ci", "visibility": "selected", "inherited": false}
			}
			body := map[string]any{"total_count": 2, "runner_groups": []any{group(7), group(8)}}
			for id, repo := range map[string]string{"7": holdWeb, "8": "acme/api"} {
				if strings.HasSuffix(r.URL.Path, "/"+id+"/repositories") {
					body = map[string]any{"total_count": 1, "repositories": []any{map[string]any{"id": 1, "full_name": repo}}}
				}
			}
			testJSON(t, w, body)
		}
	})
	c := &h.e.srv.scaler.holds
	read := func(ask, used int) {
		h.wanted(h.id[0], h.id[1])
		h.e.srv.wantHold(h.id[ask], holdWanted{vm: testVM(ask)})
		h.spent(used, -1, time.Hour)
		h.follow()
	}
	read(0, 0)
	for i := range 120 { // more than can be spared then, fewer than one read may ask for
		h.q.add("acme/api", int64(1000+i), h.e.now().Add(-24*time.Hour), []string{"queued", "in_progress", "waiting"}[i%3], []string{"docs"}, "queued")
	}
	h.quiet(holdEvery)
	read(1, 183)
	if got := c.refused[h.id[1]].why; !slices.Equal(h.open(), h.id[:1]) || got != (holdWhy{refusedTooMuch, ""}) || !c.tried[h.id[1]].alone {
		t.Fatalf("after a read that was cut: held %q, refused for %+v, tried %+v", h.open(), got, c.tried)
	}
	for n := range 14 {
		h.quiet(holdEvery)
		read(1, map[bool]int{true: 289}[n > 3]) // the first ones are whole
		if got := h.open(); !slices.Equal(got, h.id[:1]) {
			t.Fatalf("read %d while machine 1 waits: held %q", n, got)
		}
	}
	h.wantHold(store.HoldRelease, holdWhy{holdTooLong, refusedTooMuch})
	if got := c.tried[h.id[0]]; got.slow || got.other.IsZero() {
		t.Errorf("a hold that no read could prove: %+v", got)
	}
	h.quiet(refusedPause)
	if read(1, 0); !slices.Contains(h.open(), h.id[1]) {
		t.Errorf("held %q, refused %+v", h.open(), c.refused)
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
		if other := h.e.srv.heldUp(holds[1].ID, h.e.now()); sent != c.sent || other != c.other {
			t.Errorf("%d used: %d requests, the other hold waits for %+v", c.used, sent, other)
		}
		if used, _ := h.shares(); used != 3000 {
			t.Errorf("%d used: %d after it", c.used, used)
		}
	}
}

// Only the lists of the runners that wait for their labels are read in any case,
// whichever other hold needs the same one.
func TestHoldReadsClosingListsOnly(t *testing.T) {
	h := newHeldFixture(t)
	h.spent(289, -1, time.Hour)
	at := func(phase, scope string) heldMachine {
		return heldMachine{ScalerHold: store.ScalerHold{ID: 1, Phase: phase, Since: h.e.now(), Roster: []scaler.Listener{{Scope: scope, ID: 101, Name: "build-1-a"}}}}
	}
	r := h.e.srv.readHolds(t.Context(), h.client(), 2, []heldMachine{at(store.HoldWanted, "acme"), at(store.HoldRelease, "acme"), at(store.HoldWanted, "acme"), at(store.HoldWanted, holdWeb)}, nil)
	if _, read := r.runners["acme"]; !read || len(r.runners) != 1 || !maps.Equal(r.failed, map[string]holdWhy{holdWeb: {refusedTooMuch, ""}}) {
		t.Errorf("read %v, failed %v", r.runners, r.failed)
	}
}
