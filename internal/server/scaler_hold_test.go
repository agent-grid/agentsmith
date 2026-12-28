//go:build !windows

package server

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/github"
	"github.com/agent-grid/agentsmith/internal/scaler"
	"github.com/agent-grid/agentsmith/internal/store"
	"github.com/agent-grid/agentsmith/internal/testutil"
)

// Without a hold on new jobs of that machine Azure is not asked to stop it. A
// hold of another machine, a released one and one from too long ago are none.
func TestScalerStopNeedsHold(t *testing.T) {
	l := idling(t)
	st := l.e.st
	l.e.srv.scaler.holdOf = l.e.srv.openHold
	roster := []scaler.Listener{{Scope: "acme", ID: 101, Name: "build"}}
	refused := func(when string) {
		t.Helper()
		l.minute()
		if calls := l.az.calls(); len(calls) != 0 {
			t.Fatalf("%s: %q was sent", when, calls)
		}
		if !slices.ContainsFunc(l.read().Refusals, func(r api.ScalerRefusal) bool {
			return r.MachineID == l.id[0] && r.Action == "stop" && r.Reason == refusedNoHold
		}) {
			t.Fatalf("%s: refusals %+v", when, l.read().Refusals)
		}
	}
	ask := func(i int, at time.Time) store.ScalerHold {
		t.Helper()
		h, err := st.AskHold(t.Context(), l.id[i], roster, at)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	for range 4 { // the first stop is decided, refused, and tried again after a pause
		l.minute()
	}
	refused("no hold")
	ask(1, l.e.srv.Now())
	for range 3 {
		refused("another machine's hold")
	}
	old := ask(0, l.e.srv.Now().Add(-store.HoldSendFor))
	for range 3 {
		refused("an old hold")
	}
	if err := st.ReleaseHold(t.Context(), old.ID, l.e.srv.Now(), "old"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		refused("a released hold")
	}
	if err := st.CloseHold(t.Context(), old.ID, l.e.srv.Now()); err != nil {
		t.Fatal(err)
	}
	h := ask(0, l.e.srv.Now())
	l.untilSent("deallocate 1")
	holds, err := st.ScalerHolds(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if i := slices.IndexFunc(holds, func(x store.ScalerHold) bool { return x.ID == h.ID }); i < 0 || holds[i].ActionID == 0 {
		t.Fatalf("the stop is not tied to its hold: %+v", holds)
	}
}

// GitHub's own labels are told from custom ones by what GitHub says, and one it
// says nothing of makes the runner's labels unknown.
func TestScalerLabelKinds(t *testing.T) {
	const own, custom = `{"name":"Linux","type":"read-only"}`, `{"name":"ci","type":"custom"}`
	for _, tc := range []struct {
		labels string
		known  bool
	}{
		{own + "," + custom, true},
		{own + "," + custom + `,{"name":"x"}`, false},
		{own + "," + custom + `,{"name":"x","type":"new"}`, false},
	} {
		ts := testutil.NewServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"total_count":1,"runners":[{"id":7,"name":"build","status":"online","busy":false,"labels":[` + tc.labels + `]}]}`))
		}))
		client, err := github.New(ts.URL, "TESTTOKEN", "test")
		if err != nil {
			t.Fatal(err)
		}
		list, err := listRunners(t.Context(), client, "acme")
		ts.Close()
		if err != nil || len(list) != 1 || list[0].kindsKnown != tc.known || !slices.Equal(list[0].custom, []string{"ci"}) {
			t.Errorf("%s: %+v, %v", tc.labels, list, err)
		}
	}
}
