package keeper

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"time"
)

// Azure turns each on-demand VM off at a time of day: the guard for when the
// server is gone. The keeper moves that time on while the server decides
// (SPEC.md §3.12). It never makes, enables or disables a schedule.

const (
	// renewEvery is the pause after a confirmed renewal, retryEvery after
	// one that failed.
	renewEvery = 15 * time.Minute
	retryEvery = time.Minute
	// maxDecisionAge: a server that has not decided for longer renews nothing.
	maxDecisionAge = 15 * time.Minute
	// closeEnough: a time this near to the wanted one is not written again.
	closeEnough = 5 * time.Minute
)

// shutdownClient reads and writes the shutdown schedule of a VM, nothing else.
type shutdownClient struct {
	base  string
	token func(ctx context.Context, refused string) (string, error)
	http  *http.Client
	used  string // the token of the last request
}

var errAzure = errors.New("Azure gave no usable answer")

// read is the schedule as Azure has it, and its time of day. ok is false when
// it is not a daily shutdown of this VM in UTC that is on.
func (c *shutdownClient) read(ctx context.Context, vmID string) (raw []byte, clock string, ok bool, err error) {
	raw, err = c.send(ctx, http.MethodGet, vmID, nil)
	if status := (statusError{}); errors.As(err, &status) && status.status == http.StatusNotFound {
		return nil, "", false, nil
	}
	if err != nil {
		return nil, "", false, err
	}
	// With a field twice, what is checked here and what move sends could differ.
	var doc map[string]json.RawMessage
	if decode(raw, &doc) != nil {
		return nil, "", false, errAzure
	}
	clock, ok, err = shutdownClock(vmID, raw)
	if err != nil {
		return nil, "", false, errAzure
	}
	return raw, clock, ok, nil
}

// move writes raw back with another time and nothing else changed. An error
// does not say that nothing happened: read before the next try.
// https://learn.microsoft.com/en-us/rest/api/dtl/global-schedules/create-or-update?view=rest-dtl-2018-09-15
func (c *shutdownClient) move(ctx context.Context, vmID string, raw []byte, clock string) error {
	body, err := withClock(raw, clock)
	if err != nil {
		return err
	}
	_, err = c.send(ctx, http.MethodPut, vmID, body)
	return err
}

// withClock is the document to send: the PUT replaces the whole schedule, so
// all of it goes back but what Azure sets itself.
func withClock(raw []byte, clock string) ([]byte, error) {
	var doc, properties, daily map[string]json.RawMessage
	if json.Unmarshal(raw, &doc) != nil || json.Unmarshal(doc["properties"], &properties) != nil ||
		json.Unmarshal(properties["dailyRecurrence"], &daily) != nil || daily["time"] == nil {
		return nil, errAzure
	}
	for _, k := range []string{"id", "name", "type", "systemData"} {
		delete(doc, k)
	}
	for _, k := range []string{"createdDate", "provisioningState", "uniqueIdentifier"} {
		delete(properties, k)
	}
	var err error
	if daily["time"], err = json.Marshal(clock); err != nil {
		return nil, err
	}
	if properties["dailyRecurrence"], err = json.Marshal(daily); err != nil {
		return nil, err
	}
	if doc["properties"], err = json.Marshal(properties); err != nil {
		return nil, err
	}
	return json.Marshal(doc)
}

// send is one request. A read that gets a 401 is sent once more with a new token.
// A write goes with the token of the read right before it, and once: signing in
// now would make that read old.
func (c *shutdownClient) send(ctx context.Context, method, vmID string, body []byte) ([]byte, error) {
	refused := ""
	for range 2 {
		if method == http.MethodGet {
			var err error
			if c.used, err = c.token(ctx, refused); err != nil {
				return nil, errors.New("no sign-in for Azure")
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, c.base+scheduleURL(vmID), bytes.NewReader(body))
		if err != nil {
			return nil, errors.New("no request for Azure")
		}
		req.Header.Set("Authorization", "Bearer "+c.used)
		req.Header.Set("Accept", "application/json")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		status, _, answer, err := fetch(c.http, req)
		if err != nil {
			return nil, errAzure
		}
		if status == http.StatusUnauthorized && method == http.MethodGet {
			refused = c.used
			continue
		}
		// 201 is no success: it says that the write made a schedule.
		if status != http.StatusOK {
			return nil, statusError{"Azure", status}
		}
		return answer, nil
	}
	return nil, statusError{"Azure", http.StatusUnauthorized}
}

// nextAt is when a daily clock, "HHMM" in UTC, comes next after now.
func nextAt(clock string, now time.Time) time.Time {
	at, err := time.Parse("1504", clock)
	if err != nil {
		return time.Time{}
	}
	now = now.UTC()
	next := time.Date(now.Year(), now.Month(), now.Day(), at.Hour(), at.Minute(), 0, 0, time.UTC)
	if !next.After(now) {
		next = next.AddDate(0, 0, 1)
	}
	return next
}

// renewal is what became of the last try for one VM. It may be lost: the time
// is read again before anything is written.
type renewal struct {
	due       time.Time
	confirmed time.Time
	code      string // "" when it went well
}

// deciding reports whether the scaler decided lately, by the server's clock and
// by ours. When it has not, Azure's own shutdown is to do its work.
func (in Input) deciding(now time.Time) bool {
	h := in.Holds
	return !h.LastDecisionAt.IsZero() && !h.LastDecisionAt.After(h.AsOf) &&
		h.AsOf.Sub(h.LastDecisionAt)+in.age(now) <= maxDecisionAge && now.Sub(h.LastDecisionAt) <= maxDecisionAge
}

// renewer moves the shutdown times on, in rounds of its own, whatever the
// machines do and however slow GitHub is.
type renewer struct {
	common
	shutdown *shutdownClient
	retries  bool // the next round begins with one that failed

	mu   sync.Mutex         // for the round that reports them
	last map[string]renewal // by cloud id
	why  string             // why none that is due may be moved, or ""
}

func (r *renewer) of(m Machine) renewal {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last[m.AzureID]
}

// list is the list as it is now, or why nothing may be done with it. A wait that
// does not fit it any more ends.
func (r *renewer) list() (f File, why string) {
	f, err := r.load()
	if why = r.refused(f, err); why != "" {
		r.waits.again()
	} else {
		r.waits.keep(f)
	}
	return f, why
}

// round moves on what is due, as far as its time goes.
func (r *renewer) round(ctx context.Context) {
	defer r.roundOver()
	f, why := r.list()
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.why = why
	}()
	if why != "" {
		return
	}
	r.forget(f)
	due := r.due(f)
	if len(due) == 0 {
		return
	}
	in := Input{File: f}
	r.ask(ctx, &in)
	r.waits.hear(in)
	if why = in.unusable(); why == "" && !in.deciding(in.Now) {
		why = NoDecision
	}
	if why != "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, r.limits.renew)
	defer cancel()
	began := r.now()
	for i, m := range due {
		// Who can't get all of his time stays due, and keeps his turn.
		if i > 0 && elapsed(began, r.now()) > r.limits.renew-r.limits.renewOne {
			break
		}
		// All counts from before the try: a host that slept in it is late already.
		now := r.now()
		code, over := r.renewOne(ctx, in, m)
		if over && i > 0 {
			break // no fault of this machine, but the first had all of the round
		}
		x := renewal{due: now.Add(renewEvery), confirmed: now}
		if code != "" {
			x = renewal{due: now.Add(retryEvery), confirmed: r.of(m).confirmed, code: code}
		}
		r.mu.Lock()
		if r.last == nil {
			r.last = map[string]renewal{}
		}
		r.last[m.AzureID] = x
		r.mu.Unlock()
		if over {
			break
		}
	}
}

// due is who gets a turn now, the longest due first. Those that failed and the
// others take turns: many of one kind keep nobody of the other waiting, also
// when a round has time for only one.
func (r *renewer) due(f File) []Machine {
	now := r.now()
	// By the clock that went further: a host that slept is late with all of them.
	late := func(m Machine) time.Duration { return elapsed(r.of(m).due, now) }
	var kinds [2][]Machine
	for _, m := range f.Machines {
		if late(m) < 0 {
			continue
		}
		i := 0
		if (r.of(m).code != "") != r.retries {
			i = 1
		}
		kinds[i] = append(kinds[i], m)
	}
	r.retries = !r.retries
	var out []Machine
	for i := range kinds {
		slices.SortStableFunc(kinds[i], func(a, b Machine) int { return cmp.Compare(late(b), late(a)) })
	}
	for i := range max(len(kinds[0]), len(kinds[1])) {
		for _, kind := range kinds {
			if i < len(kind) {
				out = append(out, kind[i])
			}
		}
	}
	return out
}

// forget drops what is not in the list any more.
func (r *renewer) forget(f File) {
	listed := map[string]bool{}
	for _, m := range f.Machines {
		listed[m.AzureID] = true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	maps.DeleteFunc(r.last, func(id string, _ renewal) bool { return !listed[id] })
}

// renewed reports whether every machine has a time that was confirmed lately and
// none failed since. What the last try found stays true until the next one, also
// while nothing may be renewed.
func (r *renewer) renewed(f File) (bool, []Report) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ok := r.why == ""
	var reports []Report
	if !ok {
		reports = append(reports, Report{"", r.why})
	}
	for _, m := range f.Machines {
		x := r.last[m.AzureID]
		if x.code != "" {
			reports = append(reports, Report{m.ID, x.code})
		}
		ok = ok && x.code == "" && elapsed(x.confirmed, r.now()) <= 2*renewEvery
	}
	return ok, reports
}

// renewOne moves one shutdown time on, or says why not, and whether the round
// ends with that.
func (r *renewer) renewOne(ctx context.Context, in Input, m Machine) (code string, over bool) {
	ctx, cancel := context.WithTimeout(ctx, r.limits.renewOne)
	defer cancel()
	raw, clock, ok, err := r.shutdown.read(ctx, m.AzureID)
	if err != nil {
		r.tell("shutdown time not read", "machine_id", m.ID, "error", err)
		return ShutdownFailed, false
	}
	if !ok {
		return ShutdownUnfit, false
	}
	if f, why := r.list(); why != "" || !reflect.DeepEqual(f, in.File) {
		r.tell("the list changed: a later round moves the shutdown time", "machine_id", m.ID)
		return ShutdownFailed, true
	}
	// Nothing takes time from here to the write.
	now := r.now()
	want := now.UTC().Add(time.Duration(in.File.LeadS) * time.Second).Truncate(time.Minute)
	// Only ever later. The minutes spare a write after a restart or a retry.
	if !want.After(nextAt(clock, now).Add(closeEnough)) {
		return "", false
	}
	if in.expired(now) || !in.deciding(now) {
		r.tell("the server's answer is too old: a later round moves the shutdown time", "machine_id", m.ID)
		return ShutdownFailed, true
	}
	to := want.Format("1504")
	if !r.act {
		r.log.Info("would move the shutdown time", "machine_id", m.ID, "from", clock, "to", to)
		return "", false
	}
	if err := r.shutdown.move(ctx, m.AzureID, raw, to); err != nil {
		r.tell("shutdown time not confirmed", "machine_id", m.ID, "error", err)
		return ShutdownFailed, false
	}
	if _, got, ok, err := r.shutdown.read(ctx, m.AzureID); err != nil || !ok || got != to {
		r.tell("shutdown time not confirmed", "machine_id", m.ID, "error", err)
		return ShutdownFailed, false
	}
	r.log.Info("shutdown time moved", "machine_id", m.ID, "from", clock, "to", to)
	return "", false
}
