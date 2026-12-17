package cloud

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http/httptest"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// Hold the real workspace shard until this confirmation has finished its
// lookup and entered fleet. No other request is running at the barrier.
func queueConfirmation(t *testing.T, d *deviceFixture, proof string, confirm api.ReportConfirm, whileQueued func()) *httptest.ResponseRecorder {
	t.Helper()
	result := make(chan *httptest.ResponseRecorder, 1)
	func() {
		lock := &d.s.locks[sha256.Sum256([]byte(d.wid))[0]]
		lock.Lock()
		defer lock.Unlock()
		go func() { result <- d.request("POST", deviceConfirmPath, proof, confirm) }()
		buf := make([]byte, 256<<10)
		deadline := time.Now().Add(2 * time.Second)
		for !bytes.Contains(buf[:runtime.Stack(buf, true)], []byte("(*Server).fleet(")) {
			if time.Now().After(deadline) {
				t.Fatal("confirmation did not queue at the fleet lock")
			}
			runtime.Gosched()
		}
		whileQueued()
	}()
	return <-result
}

func TestPlanQueuedRefresh(t *testing.T) {
	for _, change := range []string{"downgrade", "unverified", "below_free", "other_account", "logout"} {
		t.Run(change, func(t *testing.T) {
			f := newDeviceFixture(t)
			_, _, other := f.owner()
			var refreshed atomic.Bool
			f.s.planResolver = func(_ context.Context, uid string, force bool) (bool, bool, bool) {
				if !force {
					t.Error("expected a fresh lookup")
				}
				if !refreshed.Load() {
					return true, true, false
				}
				if change == "unverified" || change == "below_free" {
					return true, false, false
				}
				return false, true, false
			}
			if change != "below_free" {
				for range freeDeviceLimit {
					f.pair("ci")
				}
			}
			proof, confirm := f.approved("personal")
			w := queueConfirmation(t, f, proof, confirm, func() {
				if change == "logout" {
					f.exec("DELETE FROM sessions WHERE user_id=?", f.uid)
					return
				}
				refreshed.Store(true)
				cookie := f.cookie
				if change == "other_account" {
					cookie = other
				}
				if p := readAccountPlan(t, f, cookie, true); p.Plan != "free" {
					t.Fatal("unexpected refresh")
				}
			})
			switch change {
			case "below_free", "other_account":
				f.check(w, 200, nil)
			case "logout":
				f.check(w, 410, nil)
			default:
				expectDeviceLimit(t, w)
			}
			if len(f.s.plans.pending) != 0 {
				t.Fatal("completed admissions retained account state")
			}
		})
	}
}

func TestPlanQueuedDowngrade(t *testing.T) {
	for _, next := range []string{"free", "unknown", "pro"} {
		t.Run(next, func(t *testing.T) {
			f := setupOIDC(t)
			session := f.login()
			d := &deviceFixture{t: t, s: f.s, h: f.mux, now: f.now, uid: f.account(session).ID, cookie: session.Value}
			if f.s.DB.QueryRow("SELECT workspace_id FROM members WHERE user_id=?", d.uid).Scan(&d.wid) != nil {
				t.Fatal("missing workspace")
			}
			d.exec("UPDATE workspaces SET name='Example' WHERE id=?", d.wid)
			var changed atomic.Bool
			f.mockPlans(f.sub, func() (int, string) {
				plan := "pro"
				if changed.Load() {
					plan = next
				}
				return 200, fmt.Sprintf(`{"plan":%q,"checkedAt":%d}`, plan, f.now.Unix())
			})
			for range freeDeviceLimit {
				d.pair("ci")
			}
			proof, confirm := d.approved("personal")
			other := *d
			other.wid = extraWorkspace(d)
			for sha256.Sum256([]byte(other.wid))[0] == sha256.Sum256([]byte(d.wid))[0] {
				other.wid = extraWorkspace(d)
			}
			p2, c2 := other.approved("ci")
			w := queueConfirmation(t, d, proof, confirm, func() {
				// Even a same-second decision for another workspace must
				// take effect before the first workspace can publish.
				changed.Store(true)
				response := other.request("POST", deviceConfirmPath, p2, c2)
				if next == "pro" {
					d.check(response, 200, nil)
				} else {
					expectDeviceLimit(t, response)
				}
			})
			want := freeDeviceLimit
			if next == "pro" {
				d.check(w, 200, nil)
				want += 2
			} else {
				expectDeviceLimit(t, w)
			}
			d.post(deviceConfirmPath, proof, confirm, 401, nil)
			pressureCount(t, d.s.DB, want, "SELECT count(*) FROM device_credentials")
		})
	}
}
