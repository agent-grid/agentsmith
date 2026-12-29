package server

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

func TestScalerSettings(t *testing.T) {
	e := newTestEnv(t)
	id := e.mustEnroll().MachineID
	get := func() api.ScalerSettings {
		return decode[api.Settings](t, e.mustStatus(200, "GET", "/api/ui/settings", nil)).Scaler
	}
	if s := get(); s.Mode != "off" || s.StopEnabled || s.StartEnabled || s.MaxOn != 0 || s.Step != 2 || s.AssumedStart != 0 || s.MaxHeld != 1 || len(s.Machines) != 0 {
		t.Errorf("defaults %+v", s)
	}
	patch := func(want int, scaler string) string {
		t.Helper()
		return string(e.mustStatus(want, "PATCH", "/api/ui/settings", `{"scaler":`+scaler+`}`))
	}
	patch(200, `{"mode":"dry_run","max_on":5,"machines":[{"machine_id":"`+id+`","region":"north","os":"Linux"}],"hold_labels":["keep-off","KEEP-OFF"],"min_on":[{"labels":["linux"],"on":1}]}`)
	patch(200, `{"wait_s":90}`) // the rest stays
	s := get()
	if s.Mode != "dry_run" || s.MaxOn != 5 || s.WaitS != 90 || len(s.Machines) != 1 || s.Machines[0].OS != "linux" || len(s.HoldLabels) != 1 || s.MinOn[0].On != 1 {
		t.Errorf("saved %+v", s)
	}
	patch(200, `{"machines":[{"machine_id":"`+id+`"}]}`) // a list is replaced, not merged
	if m := get().Machines[0]; m.Region != "" {
		t.Errorf("merged %+v", m)
	}
	for _, bad := range []string{`{}`, `[]`, `{"mode":"yes"}`, `{"max_onn":3}`, `{"wait_s":29}`, `{"idle_s":60}`, `{"max_on":201}`, `{"step":0}`, `{"step":"2"}`,
		`{"machines":[{"machine_id":"m_nope"}]}`, `{"machines":[{"machine_id":"` + id + `"},{"machine_id":"` + id + `"}]}`, `{"machines":[{"machine_id":"` + id + `","os":"beos"}]}`,
		`{"hold_labels":["a b"]}`, `{"min_on":[{"labels":[],"on":1}]}`, `{"min_on":[{"labels":["a"],"on":0}]}`, `{"assumed_start_s":-1}`, `{"guard_lead_s":2699}`, `{"guard_lead_s":72001}`, `{"guard_lead_s":-1}`, `{"max_held":0}`, `{"max_held":21}`} {
		patch(400, bad)
	}
	// "on" is no mode, and mode off starts and stops nothing.
	patch(400, `{"mode":"on"}`)
	patch(400, `{"mode":"off","stop_enabled":true}`)
	for _, bad := range []string{`{"azure":{"tenant_id":"acme"}}`, `{"azure":{"key_file":"key.pem"}}`, `{"azure":{"secret":"x"}}`,
		`{"machines":[{"machine_id":"` + id + `","azure_id":"vm-1"}]}`, `{"machines":[{"machine_id":"` + id + `","azure_id":"` + testVM(1) + `/extensions/x"}]}`,
		`{"machines":[{"machine_id":"` + id + `","azure_id":"` + strings.Replace(testVM(1), "subscriptions", "ſubscriptions", 1) + `"}]}`} { // a long s, which is no s to Azure
		patch(400, bad)
	}
	// Turning on needs the password.
	for _, on := range []string{`{"stop_enabled":true}`, `{"start_enabled":true}`} {
		if body := patch(http.StatusUnauthorized, on); !strings.Contains(body, "wrong_password") {
			t.Errorf("%s: %s", on, body)
		}
	}
	e.mustStatus(400, "PATCH", "/api/ui/settings", `{"poll_interval_s":120,"scaler":{"wait_s":300}}`)
	e.mustStatus(400, "PATCH", "/api/ui/settings", `{"burst":{"mode":"off"},"scaler":{"wait_s":300}}`)
	// A PUT ignores it.
	all := decode[api.Settings](t, e.mustStatus(200, "GET", "/api/ui/settings", nil))
	all.Scaler.WaitS = 300
	e.mustStatus(200, "PUT", "/api/ui/settings", all)
	if s := get(); s.WaitS != 90 || s.StopEnabled || s.StartEnabled {
		t.Errorf("after refusals %+v", s)
	}
	rows, err := e.st.AuditLog(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range rows {
		if r.Action == store.AuditScalerSettings {
			n++
		}
	}
	if n != 3 {
		t.Errorf("%d audit rows, want one per change: 3", n)
	}
	e.client.Jar = nil
	patch(http.StatusUnauthorized, `{"mode":"off"}`)
	e.mustStatus(http.StatusUnauthorized, "GET", "/api/ui/scaler", nil)
}

func TestScalerCLI(t *testing.T) {
	dir := initForTest(t)
	run := func(stdin string, args ...string) (string, error) {
		c := newTestCLI(stdin)
		err := c.main(append([]string{"scaler", "set", "--data-dir", dir}, args...))
		return c.out.String(), err
	}
	out, err := run(`{"mode":"dry_run","max_on":3}`)
	if err != nil || out != "Saved. Mode dry_run, machines: 0, at most on: 3.\n" {
		t.Errorf("%q, %v", out, err)
	}
	for _, bad := range []string{"", "{", `{"stop_enabled":true}`, `{"mode":"dry_run","start_enabled":true}`, `{"max_onn":1}`} {
		if _, err := run(bad); err == nil {
			t.Errorf("%q was saved", bad)
		}
	}
	if _, err := run(`{"max_on":4}`, "extra"); err == nil {
		t.Error("an extra argument was ignored")
	}
	st, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s, err := st.ScalerSettings(t.Context())
	if err != nil || s.Mode != "dry_run" || s.MaxOn != 3 {
		t.Errorf("%+v, %v", s, err)
	}
	rows, _ := st.AuditLog(t.Context(), "")
	if !slices.ContainsFunc(rows, func(r store.AuditRow) bool { return r.Action == store.AuditScalerSettings && r.Actor == store.ActorCLI }) {
		t.Error("no audit row")
	}
}

func testVM(i int) string {
	return fmt.Sprintf("/subscriptions/00000000-0000-0000-0000-000000000001/resourceGroups/ci/providers/Microsoft.Compute/virtualMachines/vm-%d", i+1)
}
