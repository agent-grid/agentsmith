package keeper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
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
	// Labels come first: at most so many renewals in a round.
	renewAtOnce = 5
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

// renew moves the shutdown times on that are due, whatever the machine does.
// Decide found nothing wrong with in.Holds. The code says why none may be moved.
func (k *keeper) renew(ctx context.Context, in Input) string {
	due := slices.DeleteFunc(slices.Clone(in.File.Machines), func(m Machine) bool { return elapsed(k.renewals[m.AzureID].due, k.now()) < 0 })
	if len(due) > 0 && in.expired(k.now()) { // the labels took that long
		if code := k.askAgain(ctx, &in); code != "" {
			return code
		}
	}
	if !in.deciding(k.now()) {
		return NoDecision
	}
	if k.renewals == nil {
		k.renewals = map[string]renewal{}
	}
	ctx, cancel := context.WithTimeout(ctx, k.limits.renew)
	defer cancel()
	end, _ := ctx.Deadline()
	slices.SortStableFunc(due, func(a, b Machine) int {
		return k.renewals[a.AzureID].due.Compare(k.renewals[b.AzureID].due)
	})
	for i, m := range due[:min(len(due), renewAtOnce)] {
		// Who can't get all of his time stays due, and comes before those that
		// were tried.
		if i > 0 && (time.Until(end) < k.limits.renewOne || in.expired(k.now())) {
			break
		}
		r := k.renewals[m.AzureID]
		var over bool
		r.code, over = k.renewOne(ctx, in, m)
		if over && i > 0 {
			break // no fault of this machine, but the first had all of the round
		}
		if r.code == "" {
			r.confirmed = k.now()
			r.due = r.confirmed.Add(renewEvery)
		} else {
			r.due = k.now().Add(retryEvery)
		}
		k.renewals[m.AzureID] = r
		if over {
			break
		}
	}
	return ""
}

// askAgain gets a new answer of the server into in, or says what is wrong with it.
func (k *keeper) askAgain(ctx context.Context, in *Input) string {
	var err error
	in.Asked = k.now()
	in.Holds, err = k.askHolds(ctx)
	in.Now = k.now()
	switch {
	case err != nil:
		k.tell("holds not read", "error", err)
		if errors.Is(err, errUnfit) {
			return BadAnswer
		}
		return NoAnswer
	case !in.Holds.recent(in.Now) || in.expired(in.Now):
		return NoAnswer
	case !in.Holds.understood():
		return BadAnswer
	case in.Holds.HoldLabel != in.File.HoldLabel:
		return HoldLabel
	}
	return ""
}

// renewed reports whether every machine has a time that was confirmed lately and
// none failed since. What the last try found stays true until the next one, also
// while nothing may be renewed.
func (k *keeper) renewed(f File) (bool, []Report) {
	ok := true
	var reports []Report
	listed := map[string]bool{}
	for _, m := range f.Machines {
		listed[m.AzureID] = true
		r := k.renewals[m.AzureID]
		if r.code != "" {
			reports = append(reports, Report{m.ID, r.code})
		}
		ok = ok && r.code == "" && elapsed(r.confirmed, k.now()) <= 2*renewEvery
	}
	maps.DeleteFunc(k.renewals, func(id string, _ renewal) bool { return !listed[id] })
	return ok, reports
}

// renewOne moves one shutdown time on, or says why not, and whether the round
// ends with that.
func (k *keeper) renewOne(ctx context.Context, in Input, m Machine) (code string, over bool) {
	ctx, cancel := context.WithTimeout(ctx, k.limits.renewOne)
	defer cancel()
	raw, clock, ok, err := k.shutdown.read(ctx, m.AzureID)
	if err != nil {
		k.tell("shutdown time not read", "machine_id", m.ID, "error", err)
		return ShutdownFailed, false
	}
	if !ok {
		return ShutdownUnfit, false
	}
	if _, same := k.stillListed(in.File); !same {
		k.tell("the list changed: a later round moves the shutdown time", "machine_id", m.ID)
		return ShutdownFailed, true
	}
	// Nothing takes time from here to the write.
	now := k.now()
	want := now.UTC().Add(time.Duration(in.File.LeadS) * time.Second).Truncate(time.Minute)
	// Only ever later. The minutes spare a write after a restart or a retry.
	if !want.After(nextAt(clock, now).Add(closeEnough)) {
		return "", false
	}
	if in.expired(now) || !in.deciding(now) {
		k.tell("the server's answer is too old: a later round moves the shutdown time", "machine_id", m.ID)
		return ShutdownFailed, true
	}
	to := want.Format("1504")
	if !k.act {
		k.log.Info("would move the shutdown time", "machine_id", m.ID, "from", clock, "to", to)
		return "", false
	}
	if err := k.shutdown.move(ctx, m.AzureID, raw, to); err != nil {
		k.tell("shutdown time not confirmed", "machine_id", m.ID, "error", err)
		return ShutdownFailed, false
	}
	if _, got, ok, err := k.shutdown.read(ctx, m.AzureID); err != nil || !ok || got != to {
		k.tell("shutdown time not confirmed", "machine_id", m.ID, "error", err)
		return ShutdownFailed, false
	}
	k.log.Info("shutdown time moved", "machine_id", m.ID, "from", clock, "to", to)
	return "", false
}
