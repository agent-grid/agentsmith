package keeper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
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
	// Labels come first: at most so many renewals, and so long, in a round.
	renewAtOnce = 5
	renewFor    = 20 * time.Second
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
		if status != http.StatusOK && status != http.StatusCreated {
			return nil, statusError{"Azure", status}
		}
		return answer, nil
	}
	return nil, statusError{"Azure", http.StatusUnauthorized}
}

// nextAt is when a daily clock, "HHMM" in UTC, comes next. The minute that is
// running counts as next.
func nextAt(clock string, now time.Time) time.Time {
	at, err := time.Parse("1504", clock)
	if err != nil {
		return time.Time{}
	}
	now = now.UTC().Truncate(time.Minute)
	next := time.Date(now.Year(), now.Month(), now.Day(), at.Hour(), at.Minute(), 0, 0, time.UTC)
	if next.Before(now) {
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
func (h *Holds) deciding(now time.Time) bool {
	return !h.LastDecisionAt.IsZero() && !h.LastDecisionAt.After(h.AsOf) &&
		h.AsOf.Sub(h.LastDecisionAt) <= maxDecisionAge && now.Sub(h.LastDecisionAt) <= maxDecisionAge
}

// renew moves the shutdown times on that are due, whatever the machine does.
// Decide found nothing wrong with in.Holds. It reports whether every machine has
// a time that was confirmed lately.
func (k *keeper) renew(ctx context.Context, in Input) (bool, []Report) {
	f := in.File
	was := k.renewals
	k.renewals = map[string]renewal{}
	for _, m := range f.Machines {
		k.renewals[m.AzureID] = was[m.AzureID]
	}
	if !in.Holds.deciding(k.now()) {
		return false, []Report{{"", NoDecision}}
	}
	ctx, cancel := context.WithTimeout(ctx, renewFor)
	defer cancel()
	due := slices.DeleteFunc(slices.Clone(f.Machines), func(m Machine) bool { return k.now().Before(k.renewals[m.AzureID].due) })
	slices.SortStableFunc(due, func(a, b Machine) int {
		return k.renewals[a.AzureID].due.Compare(k.renewals[b.AzureID].due)
	})
	for _, m := range due[:min(len(due), renewAtOnce)] {
		r := k.renewals[m.AzureID]
		if r.code = k.renewOne(ctx, in, m); r.code == "" {
			r.confirmed = k.now()
			r.due = r.confirmed.Add(renewEvery)
		} else {
			r.due = k.now().Add(retryEvery)
		}
		k.renewals[m.AzureID] = r
	}
	ok := true
	var reports []Report
	for _, m := range f.Machines {
		r := k.renewals[m.AzureID]
		if r.code != "" {
			reports = append(reports, Report{m.ID, r.code})
		}
		ok = ok && !r.confirmed.IsZero() && k.now().Sub(r.confirmed) <= 2*renewEvery
	}
	return ok, reports
}

func (k *keeper) renewOne(ctx context.Context, in Input, m Machine) (code string) {
	raw, clock, ok, err := k.shutdown.read(ctx, m.AzureID)
	if err != nil {
		k.tell("shutdown time not read", "machine_id", m.ID, "error", err)
		return ShutdownFailed
	}
	if !ok {
		return ShutdownUnfit
	}
	now := k.now()
	want := now.UTC().Add(time.Duration(in.File.LeadS) * time.Second).Truncate(time.Minute)
	// Only ever later. The minutes spare a write after a restart or a retry.
	if !want.After(nextAt(clock, now).Add(closeEnough)) {
		return ""
	}
	to := want.Format("1504")
	if !k.act {
		k.log.Info("would move the shutdown time", "machine_id", m.ID, "from", clock, "to", to)
		return ""
	}
	if f, err := k.load(); err != nil || !reflect.DeepEqual(f, in.File) || !in.Holds.recent(k.now()) || !in.Holds.deciding(k.now()) {
		k.tell("the list changed or the server's answer is too old: a later round moves the shutdown time", "machine_id", m.ID)
		return ShutdownFailed
	}
	if err := k.shutdown.move(ctx, m.AzureID, raw, to); err != nil {
		k.tell("shutdown time not confirmed", "machine_id", m.ID, "error", err)
		return ShutdownFailed
	}
	if _, got, ok, err := k.shutdown.read(ctx, m.AzureID); err != nil || !ok || got != to {
		k.tell("shutdown time not confirmed", "machine_id", m.ID, "error", err)
		return ShutdownFailed
	}
	k.log.Info("shutdown time moved", "machine_id", m.ID, "from", clock, "to", to)
	return ""
}
