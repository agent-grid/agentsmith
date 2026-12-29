//go:build !windows

package server

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/mcp"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
)

// noted makes raw what the last decision knows of failed stops.
func (l *liveFixture) noted(raw string) {
	l.t.Helper()
	l.exec(`UPDATE state SET value_json = json_set(value_json, '$.unproven', json(?)) WHERE key = 'scaler'`, raw)
}

func sameUnproven(a, b unprovenStops) bool {
	return maps.EqualFunc(a, b, func(x, y unprovenStop) bool {
		return x.Since.Equal(y.Since) && x.Tried.Equal(y.Tried) && x.Why == y.Why && x.Detail == y.Detail
	})
}

// GitHub is too slow for each last look, so every hold ends without a stop. After two
// hours of that somebody is told, once. The time is kept with the decision: a restart of
// the server in between changes nothing. That the message went out is kept too: after a
// restart right behind it there is no second one. The alert stays while the machine is
// held once more, and is over as soon as the machine has work. Two holds are enough
// here: the first one is moved back by 90 minutes once it has ended.
func TestStopUnproven(t *testing.T) {
	const told = "It should be off, but for hours AgentSmith"
	h := newHeldFixture(t)
	x := listen(h.e)
	base := func(ctx context.Context) { // of the reads that are no one machine's
		c := &h.e.srv.scaler
		c.actMu.Lock()
		defer c.actMu.Unlock()
		c.base = ctx
	}
	restart := func() {
		h.e.srv = h.restart()
		h.e.srv.renewAppToken(t.Context())
		a := &h.e.srv.alarms
		a.rt, a.pause, a.began = x, func(context.Context) {}, h.e.now()
	}
	var messages []string
	var earlier, restarted bool
	for n, seen := 1, 0; seen < 36; n++ {
		if n > 120 {
			t.Fatal("nobody is told")
		}
		if n%30 == 0 {
			h.e.srv.renewAppToken(t.Context())
		}
		look := h.endsAt("/actions/runs", func() { base(context.Background()) })
		h.atLook(func() { base(look) })
		h.minute()
		base(context.Background()) // the read of each minute has its time
		h.hub(func() { h.gh.slow = nil })
		h.az.set(func() { h.az.during = nil })
		var holds, first, last int64 // when the first hold was asked for, and when the last one ended
		if err := h.e.st.DB.QueryRow(`SELECT COUNT(*), COALESCE(MIN(since), 0), COALESCE(MAX(release_at), 0) FROM scaler_holds`).Scan(&holds, &first, &last); err != nil {
			t.Fatal(err)
		}
		all, err := h.e.srv.scalerAlerts(t.Context(), h.e.now())
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(all, func(a api.ScalerAlert) bool { return a.Code == "stop_unproven" })
		if there := i >= 0; there != (last-first >= 2*60*60) {
			t.Fatalf("minute %d, held from %d to %d: the alert is there %v", n, first, last, there)
		}
		if i >= 0 {
			if seen++; all[i].Since == nil || all[i].Since.Unix() != first {
				t.Fatalf("minute %d: since %v, want %d", n, all[i].Since, first)
			}
			if h.e.now().Sub(h.e.srv.alarms.began) >= alarmQuietStart {
				messages = append(messages, x.hear(told)...)
			}
		}
		switch {
		case last != 0 && !earlier: // the first hold is moved back, as if others had ended like it since
			earlier = true
			if got := h.e.srv.scaler.holds.tried[h.id[0]]; got.slow || got.other.IsZero() {
				t.Errorf("a slow GitHub counts against the machine: %+v", got)
			}
			one := h.last().Unproven[h.id[0]]
			one.Since = one.Since.Add(-90 * time.Minute)
			raw, err := json.Marshal(unprovenStops{h.id[0]: one})
			if err != nil {
				t.Fatal(err)
			}
			h.noted(string(raw))
			h.exec(`UPDATE scaler_holds SET since = since - 90 * 60`)
			h.exec(`UPDATE runners SET quiet_since = quiet_since - 90 * 60`) // idle all the time
		case holds == 2 && !restarted: // while the machine is held
			restarted = true
			restart()
		case seen == 1:
			if want := "build-1 should be off, but for 2 hours AgentSmith couldn't prove that its runners have no job. It stays on and costs money. " +
				"GitHub answered too slowly: each check needs at least 9 answers, the last one within 14 seconds (1 repository may use its runners). AgentSmith keeps trying. " +
				"If you turn it off yourself, stop its runners first: one could get a job at any moment."; all[i].Text != want {
				t.Errorf("the text is\n%s\nwant\n%s", all[i].Text, want)
			}
			restart()
		}
		h.follow()
		h.keeper()
	}
	x.want("in all", messages, "silent|build-1: "+told)

	h.hub(func() { h.runner[0].Busy, h.agent[0] = true, true })
	h.minute()
	if card, att := h.alertsOf("stop_unproven"); len(card)+len(att) != 0 || len(h.last().Unproven) != 0 {
		t.Errorf("at work: card %q, attention %q, noted %+v", card, att, h.last().Unproven)
	}
	x.want("at work", x.hear(told))
	h.wantSent()
}

// The count goes on while the scaler wants the machine off, and while it can't say. It is
// over when the machine is off, at work, somebody else's or needed, and with a stop or a
// start of it.
func TestUnprovenGoesOn(t *testing.T) {
	s, now := newTestEnv(t).srv, time.Now().UTC().Truncate(time.Second)
	var in scaler.Input
	var d scaler.Decision
	var m, other *scaler.Machine
	refused := func(why string) { d.Refusals = []scaler.Refusal{{Machine: "m", Stop: true, Reason: why}} }
	open := func(o scaler.Open) { in.Open = []scaler.Open{o} }
	anew := func() {
		in = scaler.Input{Now: now, Settings: scaler.Settings{Stops: true, Idle: 10 * time.Minute}, Machines: []scaler.Machine{
			{ID: "m", Listed: true, Power: scaler.On, Busy: scaler.Idle, IdleFrom: now.Add(-3 * time.Hour)},
			{ID: "other", Listed: true, Power: scaler.On, Busy: scaler.Working}}}
		d, m, other = scaler.Decision{}, &in.Machines[0], &in.Machines[1]
	}
	last := scalerLast{At: now.Add(-time.Minute), Unproven: unprovenStops{"m": {Since: now.Add(-2 * time.Hour), Tried: now.Add(-time.Hour), Why: holdReadFailed, Detail: holdWeb}}}
	for name, c := range map[string]struct {
		with func()
		over bool
	}{
		"nothing new":                       {func() {}, false},
		"its power is not known":            {func() { m.Power = scaler.PowerNotKnown }, false},
		"nor whether it works":              {func() { m.Busy, m.IdleFrom = scaler.BusyNotKnown, time.Time{} }, false},
		"nor what it offers":                {func() { m.OffersUnknown = true }, false},
		"nor whose it is":                   {func() { m.HandsOff, in.Incomplete = true, true }, false},
		"needed, but not all was read":      {func() { refused(scaler.MinOn); in.Incomplete = true }, false},
		"needed, but stops are held":        {func() { refused(scaler.LastOn); in.StopsHeld = "budget" }, false},
		"needed while another one is held":  {func() { refused(scaler.MinOn); other.Leaving = true }, false},
		"needed until the other is let go":  {func() { refused(scaler.LastOn); other.HoldOpen = true }, false},
		"needed while the other goes first": {func() { refused(scaler.MinOn); d.Actions = []scaler.Action{{Machine: "other", Stop: true}} }, false},
		"refused for something else":        {func() { refused(refusedNoHold) }, false},
		"a stop in a dry run":               {func() { open(scaler.Open{Machine: "m", Stop: true, DryRun: true}) }, false},
		"a start that failed":               {func() { open(scaler.Open{Machine: "m", Failed: true}) }, false},
		"a stop of the other one":           {func() { open(scaler.Open{Machine: "other", Stop: true}) }, false},
		"off":                               {func() { m.Power = scaler.Off }, true},
		"not known, but seen off":           {func() { m.Power, m.OffAt = scaler.PowerNotKnown, now.Add(-time.Minute) }, true},
		"at work":                           {func() { m.Busy = scaler.Working }, true},
		"at work since":                     {func() { m.IdleFrom = now.Add(-time.Hour) }, true},
		"not idle for long enough":          {func() { m.IdleFrom = now.Add(-time.Minute) }, true},
		"held by its owner":                 {func() { m.Hold = "keep-off" }, true},
		"reserved":                          {func() { m.Reserved = true }, true},
		"draining":                          {func() { m.Draining = true }, true},
		"not AgentSmith's":                  {func() { m.HandsOff = true }, true},
		"not listed":                        {func() { m.Listed = false }, true},
		"gone":                              {func() { in.Machines = in.Machines[1:] }, true},
		"needed":                            {func() { refused(scaler.MinOn) }, true},
		"the last one":                      {func() { refused(scaler.LastOn) }, true},
		"needed while it is held":           {func() { refused(scaler.MinOn); m.Leaving = true }, true},
		"a stop":                            {func() { open(scaler.Open{Machine: "m", Stop: true}) }, true},
		"a stop that failed":                {func() { open(scaler.Open{Machine: "m", Stop: true, Failed: true}) }, true},
		"a start":                           {func() { open(scaler.Open{Machine: "m"}) }, true},
	} {
		anew()
		c.with()
		want := last.Unproven
		if c.over {
			want = nil
		}
		if got := s.stillUnproven(t.Context(), last, now, in, d, nil); !sameUnproven(got, want) {
			t.Errorf("%s: %+v, want %+v", name, got, want)
		}
		if got := s.stillUnproven(t.Context(), scalerLast{At: last.At}, now, in, d, nil); len(got) != 0 {
			t.Errorf("%s, and no try failed before: %+v", name, got)
		}
	}

	// Without a decision for over an hour nobody knows whether it was wanted off all the
	// time. Times that lie ahead are from before the clock was set back.
	anew()
	for ago, want := range map[time.Duration]int{unprovenGap: 1, unprovenGap + time.Second: 0} {
		last.At = now.Add(-ago)
		if got := s.stillUnproven(t.Context(), last, now, in, d, nil); len(got) != want {
			t.Errorf("the last decision is %v old: %+v", ago, got)
		}
	}
	last.At, last.Unproven = now.Add(2*time.Hour), unprovenStops{"m": {Since: now.Add(time.Hour), Tried: now.Add(2 * time.Hour), Why: holdReadGap}}
	if got := s.stillUnproven(t.Context(), last, now, in, d, nil); !sameUnproven(got, unprovenStops{"m": {Since: now, Tried: now, Why: holdReadGap}}) {
		t.Errorf("after the clock was set back: %+v, now it is %v", got, now)
	}
}

// Which ends of a hold, and which refusals of one, say that nobody could prove the runners
// free of jobs. A job that needs the machine, or a stop, begins the count anew. What is
// about neither, such as another machine's turn, changes nothing.
func TestUnprovenTries(t *testing.T) {
	const minute = time.Minute
	l := newLiveFixture(t)
	s, id, now := l.e.srv, l.id[0], l.e.now().UTC()
	hold := l.ask(0)
	in := scaler.Input{Now: now, Settings: scaler.Settings{Stops: true}, Machines: []scaler.Machine{{ID: id, Listed: true, Power: scaler.On, Busy: scaler.Idle, IdleFrom: now.Add(-3 * time.Hour)}}}
	var refused map[refusedKey]refusedTry
	var try unprovenStop
	row := func(phase string, ago time.Duration, why string) {
		l.exec(`UPDATE scaler_holds SET phase = ?, since = ?, release_at = ?, reason = ? WHERE id = ?`, phase, now.Add(-17*minute).Unix(), now.Add(-ago).Unix(), why, hold)
	}
	ends := func(ago time.Duration, why holdReason) { // a hold of 17 minutes ago
		try = unprovenStop{Since: now.Add(-17 * minute), Tried: now.Add(-ago)}
		row(store.HoldRelease, ago, why.String())
	}
	refuse := func(ago time.Duration, why holdWhy) { // to ask for one
		try = unprovenStop{Since: now.Add(-ago), Tried: now.Add(-ago)}
		s.scaler.holds.refused[id] = holdRefused{at: try.Tried, why: why}
	}
	check := func(ago time.Duration) { // the last one before the stop
		refused = map[refusedKey]refusedTry{{id, true}: {at: now.Add(-ago), why: scaler.Refusal{Machine: id, Stop: true, Reason: refusedGitHub}}}
	}
	for name, c := range map[string]struct {
		with func()
		want holdWhy // Why "" for a try that does not count
		work bool    // it begins the count anew
	}{
		"GitHub failed":                   {func() { ends(minute, holdReason{Why: holdTooLong, Detail: holdReadFailed, Of: holdWeb}) }, holdWhy{holdReadFailed, holdWeb}, false},
		"GitHub was too slow":             {func() { ends(minute, holdReason{Why: holdTooLong, Detail: holdTooSlow, Of: "9/300/1/0"}) }, holdWhy{holdTooSlow, "9/300/1/0"}, false},
		"from an older server":            {func() { ends(minute, holdReason{Why: holdTooLong, Detail: holdReadFailed}) }, holdWhy{holdReadFailed, ""}, false},
		"an approval is missing":          {func() { ends(minute, holdReason{Why: holdApproval, Detail: holdWeb}) }, holdWhy{holdApproval, holdWeb}, false},
		"a run was deleted":               {func() { ends(minute, holdReason{Why: holdRunDeleted, Detail: holdWeb}) }, holdWhy{holdRunDeleted, holdWeb}, false},
		"the last check failed":           {func() { ends(minute, holdReason{Why: holdTooLong}); check(2 * minute) }, holdWhy{refusedGitHub, ""}, false},
		"one of before that hold failed":  {func() { ends(minute, holdReason{Why: holdTooLong}); check(18 * minute) }, holdWhy{}, false},
		"no hold was asked for":           {func() { refuse(minute, holdWhy{holdTooBig, "318/300/45/1"}) }, holdWhy{holdTooBig, "318/300/45/1"}, false},
		"the later one says it":           {func() { ends(minute, holdReason{Why: holdStopped}); refuse(minute/2, holdWhy{holdOwnLabels, "a"}) }, holdWhy{holdOwnLabels, "a"}, false},
		"a hold that ended later says it": {func() { refuse(minute, holdWhy{holdOwnLabels, "a"}); ends(minute/2, holdReason{Why: holdRestarted}) }, holdWhy{holdRestarted, ""}, false},
		"it was stopped":                  {func() { ends(minute, holdReason{Why: holdStopped}) }, holdWhy{}, true},
		"a job waited for it":             {func() { ends(minute, holdReason{Why: holdJobWaits, Detail: holdWeb}) }, holdWhy{}, true},
		"a job was given up":              {func() { ends(minute, holdReason{Why: holdJobEnded, Detail: holdWeb}) }, holdWhy{}, true},
		"it had a job":                    {func() { ends(minute, holdReason{Why: holdRunnerBusy, Detail: "a"}) }, holdWhy{}, true},
		"a job was there before the hold": {func() { refuse(minute, holdWhy{holdJobWaits, holdWeb}) }, holdWhy{}, true},
		"its labels stayed on":            {func() { ends(minute, holdReason{Why: holdTooLong, Detail: holdLabelsOn, Of: "a"}) }, holdWhy{}, false},
		"stops were switched off":         {func() { ends(minute, holdReason{Why: holdSwitchedOff}) }, holdWhy{}, false},
		"it was not wanted":               {func() { ends(minute, holdReason{Why: holdNotWanted, Detail: scaler.MinOn}) }, holdWhy{}, false},
		"another one's turn":              {func() { refuse(minute, holdWhy{holdEnough, ""}) }, holdWhy{}, false},
		"before the last decision":        {func() { ends(2*minute+time.Second, holdReason{Why: holdRestarted}) }, holdWhy{}, false},
		"refused before it":               {func() { refuse(2*minute+time.Second, holdWhy{holdRestarted, ""}) }, holdWhy{}, false},
		"later than now":                  {func() { ends(-time.Second, holdReason{Why: holdRestarted}) }, holdWhy{}, false},
		"refused later than now":          {func() { refuse(-time.Second, holdWhy{holdRestarted, ""}) }, holdWhy{}, false},
	} {
		clear(s.scaler.holds.refused)
		refused = nil
		row(store.HoldWanted, 0, "")
		c.with()
		for _, before := range []unprovenStops{nil, {id: {Since: now.Add(-2 * time.Hour), Tried: now.Add(-time.Hour), Why: holdReadGap}}} {
			want := before
			if c.work {
				want = nil
			}
			if c.want.Why != "" {
				one := unprovenStop{Since: try.Since, Tried: try.Tried, Why: c.want.Why, Detail: c.want.Detail}
				if before != nil { // the first one counts from when it began
					one.Since = before[id].Since
				}
				want = unprovenStops{id: one}
			}
			if got := s.stillUnproven(t.Context(), scalerLast{At: now.Add(-2 * minute), Unproven: before}, now, in, scaler.Decision{}, refused); !sameUnproven(got, want) {
				t.Errorf("%s, after %+v: %+v, want %+v", name, before, got, want)
			}
		}
	}
}

// The wait goes well each time, and so does the last look. Only the list of the runners
// right after it can't be read. Such a hold isn't ended for that, and has no reason of its
// own when its time is over: what refused the stop counts.
func TestUnprovenAtTheLastCheck(t *testing.T) {
	h := newHeldFixture(t)
	h.due()
	for range 12 {
		lists := 0 // of runs, in the last look
		h.q.edit(func() {
			h.q.tick = func(string) { // the lock of what GitHub answers is held
				// The look has read the runners too: that list must be older, to be read again.
				h.e.advance(time.Millisecond)
				if lists++; lists == len(github.ListsForHold)+1 {
					h.gh.down = true
				}
			}
		})
		h.minute()
		h.q.edit(func() { h.q.tick = nil })
		h.hub(func() { h.gh.down = false })
		h.e.advance(time.Second) // the next read doesn't share the list that failed
		h.follow()
		if _, phase, _ := h.hold(); phase != store.HoldWanted {
			break
		}
	}
	h.wantHold(store.HoldRelease, holdWhy{holdTooLong, ""})
	h.minute()
	var since int64
	if err := h.e.st.DB.QueryRow(`SELECT since FROM scaler_holds`).Scan(&since); err != nil {
		t.Fatal(err)
	}
	if got := h.last().Unproven[h.id[0]]; got.Why != refusedGitHub || got.Since.Unix() != since {
		t.Errorf("noted %+v, the hold is from %v", got, time.Unix(since, 0).UTC())
	}
	h.wantSent()
}

// Whatever ends a hold or keeps one from being asked for has words that say what helps,
// unless it means that the machine is needed or says nothing of the proof.
func TestUnprovenKnowsEveryReason(t *testing.T) {
	codes := []string{refusedTooMuch, refusedGitHub}
	for _, file := range []string{"stop_hold_judge.go", "../scaler/hold.go"} {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range regexp.MustCompile(`(?m)^\t(?:hold|Labels|Job|Held|No)[A-Z]\w*\s+= "([a-z_]+)"`).FindAllStringSubmatch(string(src), -1) {
			codes = append(codes, m[1])
		}
	}
	if len(codes) < 35 {
		t.Fatalf("only %q", codes)
	}
	none := []string{holdStopped, holdJobWaits, holdJobEnded, holdRunnerBusy, holdLabelsOn, holdNoLabel, holdEnough, holdTooLong, holdSwitchedOff, holdNotWanted}
	good := regexp.MustCompile(`^[A-Z][^%]+\. [A-Z][^%]+\.$`)
	for _, code := range codes {
		for _, detail := range []string{"", holdWeb, "318/300/45/1"} {
			words := unprovenWords(code, detail)
			if slices.Contains(none, code) != (words == "") || words != "" && (!good.MatchString(words) || strings.Contains(words, code)) {
				t.Errorf("%s %q: %q", code, detail, words)
			}
		}
	}
	for why, want := range map[holdWhy]string{
		{holdTooBig, "318/300/45/1"}:   "Its last check needs at least 318 requests to GitHub in one go, and at most 300 can ever be spared: 45 repositories may use its runners. Let fewer repositories use its runner group.",
		{holdTooBig, "316/300/2/300"}:  "Its last check needs at least 316 requests to GitHub in one go, and at most 300 can ever be spared: 300 runs are open in its 2 repositories. It can be stopped once fewer are open.",
		{holdTooBig, "310/300/1/301"}:  "Its last check needs at least 310 requests to GitHub in one go, and at most 300 can ever be spared: 301 runs are open in its repository. It can be stopped once fewer are open.",
		{holdTooBig, "2/0/0/0"}:        "Its last check needs GitHub, and the limit on requests an hour leaves none for it. Raise that in Settings.",
		{holdTooBig, ""}:               "Its last check needs more requests to GitHub in one go than can ever be spared. Let fewer repositories use its runner group.",
		{holdTooSlow, "283/300/40/1"}:  "GitHub answered too slowly: each check needs at least 283 answers, the last one within 14 seconds (40 repositories may use its runners). Fewer repositories in its runner group would help.",
		{holdTooSlow, "209/300/2/193"}: "GitHub answered too slowly: each check needs at least 209 answers, the last one within 14 seconds (193 runs are open in its 2 repositories). AgentSmith keeps trying.",
		{holdTooSlow, ""}:              "GitHub answered too slowly. AgentSmith keeps trying.",
		{refusedTooMuch, ""}:           "Its last check needs many requests to GitHub in one go, and too few were left for it. AgentSmith keeps trying; a quieter hour or fewer repositories in its runner group would help.",
		{holdReadFailed, "acme:7"}:     "GitHub could not be read whole for acme. AgentSmith keeps trying.",
		{holdOwnLabels, "build-1-a"}:   "Runner build-1-a has GitHub's own labels, which can't be taken off; register it again without them. It stays on until somebody changes that.",
		{holdApproval, holdWeb}:        "A job in acme/web that it could run waits for approval. Approve or reject it.",
	} {
		if got := unprovenWords(why.Why, why.Detail); got != want {
			t.Errorf("%+v:\n%s\nwant\n%s", why, got, want)
		}
	}
}

// From two hours on it is an alert, with the cause on the page and fixed words without a
// name for MCP. While stops are off there is none, and nothing is counted.
func TestStopUnprovenText(t *testing.T) {
	l := idling(t)
	lasts := func(d time.Duration) {
		tried := l.last().At
		raw, err := json.Marshal(unprovenStops{l.id[0]: {Since: tried.Add(-d), Tried: tried, Why: holdOwnLabels, Detail: "build-1-a"}})
		if err != nil {
			t.Fatal(err)
		}
		l.noted(string(raw))
	}
	lasts(scalerUnproven - time.Second)
	l.wantAlerts()
	lasts(scalerUnproven)
	l.wantAlerts("stop_unproven 1")
	lasts(3 * time.Hour)
	card, att := l.alertsOf("stop_unproven")
	if want := "build-1 should be off, but for 3 hours AgentSmith couldn't prove that its runners have no job. It stays on and costs money. " +
		"Runner build-1-a has GitHub's own labels, which can't be taken off; register it again without them. It stays on until somebody changes that. " +
		"If you turn it off yourself, stop its runners first: one could get a job at any moment."; !slices.Equal(card, []string{want}) {
		t.Errorf("the card says %q\nwant %q", card, want)
	}
	if len(att) != 1 || len(att[0]) > mcp.MaxText || strings.Contains(att[0], "build-1") || !strings.HasSuffix(att[0], ".") {
		t.Errorf("MCP says %q", att)
	}
	l.live(false, true)
	l.wantAlerts()
	lasts(time.Minute) // it was idle then
	if l.minute(); len(l.last().Unproven) != 0 {
		t.Errorf("stops are off, and still noted: %+v", l.last().Unproven)
	}
}

// An entry that can't be read, such as one of a newer version, is none. The rest of the
// decision is read as ever, and a machine is stopped or started as without the entry.
func TestUnprovenUnreadable(t *testing.T) {
	const good = `{"since":"2026-01-02T03:04:05Z","tried":"2026-01-02T03:05:05Z","why":"read_gap"}`
	entries := func(want int, raws ...string) {
		t.Helper()
		for _, raw := range raws {
			var last scalerLast
			if err := json.Unmarshal([]byte(`{"unproven":`+raw+`,"on":3}`), &last); err != nil || last.On != 3 || len(last.Unproven) != want {
				t.Errorf("%s: %+v, %d on, %v", raw, last.Unproven, last.On, err)
			}
		}
	}
	entries(0, `null`, `"x"`, `5`, `[]`, `{}`, `{"m":null}`, `{"m":5}`, `{"m":[]}`, `{"m":{}}`,
		`{"m":{"since":7,"tried":7,"why":"read_gap"}}`, `{"m":`+strings.Replace(good, "read_gap", "newer", 1)+`}`,
		`{"m":{"tried":"2026-01-02T03:05:05Z","why":"read_gap"}}`, `{"m":{"since":"2026-01-02T03:04:05Z","why":"read_gap","tried":7}}`)
	entries(1, `{"m":`+good+`}`, `{"m":[],"other":`+good+`,"third":{"since":"yesterday"}}`)
	for call, begin := range map[string]func(*testing.T) *liveFixture{"deallocate 1": idling, "start 1": waiting} {
		l := begin(t)
		for i := 0; i < 5 && len(l.az.calls()) == 0; i++ {
			l.noted(`{"` + l.id[0] + `":{"since":7}}`)
			l.minute()
		}
		l.wantSent(call)
	}
}

// What is noted is about machines that are to be stopped now. The others, also those that
// there are no more, are gone with the next decision, so it never grows.
func TestUnprovenEntriesGo(t *testing.T) {
	h := newHeldFixtureN(t, 3)
	h.asks()
	noted, at := unprovenStops{}, h.e.now().Add(-5*time.Minute).UTC()
	for _, id := range append([]string{"gone"}, h.id...) {
		noted[id] = unprovenStop{Since: at, Tried: at, Why: holdReadGap}
	}
	raw, err := json.Marshal(noted)
	if err != nil {
		t.Fatal(err)
	}
	h.noted(string(raw))
	h.minute()
	delete(noted, "gone")
	delete(noted, h.id[2]) // its owner holds it
	if got := h.last().Unproven; !sameUnproven(got, noted) {
		t.Errorf("noted %+v, want %+v", got, noted)
	}
	h.hub(func() { h.runner[0].Busy, h.agent[0] = true, true })
	h.set(func(s *api.ScalerSettings) { h.liveSet(s); s.Machines = slices.Delete(s.Machines, 1, 2) })
	h.minute()
	if got := h.last().Unproven; len(got) != 0 {
		t.Errorf("one is at work and one is off the list: %+v", got)
	}
}
