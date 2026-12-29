package server

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/burst"
	"github.com/agent-grid/agentsmith/internal/store"
)

const (
	testUUID  = "00000000-0000-0000-0000-000000000000"
	otherUUID = "00000000-0000-0000-0000-00000000000a"
)

func testAzure() *api.AzureSettings {
	group := "/subscriptions/" + testUUID + "/resourceGroups/burst-rg/providers/"
	return &api.AzureSettings{SubscriptionID: testUUID, TenantID: testUUID, ClientID: testUUID, ResourceGroup: "burst-rg", Region: "westeurope",
		SubnetID: group + "Microsoft.Network/virtualNetworks/burst/subnets/vms",
		ImageID:  group + "Microsoft.Compute/galleries/burst/images/ubuntu/versions/1.0.0", VMSize: "Standard_D8ads_v6"}
}

// burstEnv is a server with stored burst settings.
type burstEnv struct {
	*testEnv
	t *testing.T
}

func newBurstEnv(t *testing.T, mode string) *burstEnv {
	e := &burstEnv{newTestEnv(t), t}
	e.login()
	b := burstDryRun()
	b.Azure = testAzure()
	b, err := cleanBurstSettings(b)
	if err != nil {
		t.Fatal(err)
	}
	b.Mode = mode
	if err := e.st.PutSetting(t.Context(), store.SettingBurst, b); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *burstEnv) stored() api.BurstSettings {
	e.t.Helper()
	b, err := e.st.BurstSettings(e.t.Context())
	if err != nil {
		e.t.Fatal(err)
	}
	return b
}

// addVM adds a row in the state.
func (e *burstEnv) addVM(state burst.State) {
	e.t.Helper()
	if err := e.st.InsertBurstVM(e.t.Context(), burst.Row{ID: "a", Name: "asb-a", Org: "acme", State: state}); err != nil {
		e.t.Fatal(err)
	}
}

// hideVMs makes the rows unreadable.
func (e *burstEnv) hideVMs() {
	e.t.Helper()
	if _, err := e.st.DB.Exec(`ALTER TABLE burst_vms RENAME TO hidden`); err != nil {
		e.t.Fatal(err)
	}
}

// fields is the stored object as a page would send it, edited; a nil value
// leaves the field out.
func (e *burstEnv) fields(edit map[string]any) map[string]any {
	e.t.Helper()
	raw, err := json.Marshal(e.stored())
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		e.t.Fatal(err)
	}
	maps.Copy(out, edit)
	maps.DeleteFunc(out, func(_ string, v any) bool { return v == nil })
	return out
}

// patch sends burst with top beside it and returns the status and error code.
// A refusal must leave everything as it was.
func (e *burstEnv) patch(b any, top map[string]any) (int, string) {
	e.t.Helper()
	before, err := e.st.Settings(e.t.Context())
	if err != nil {
		e.t.Fatal(err)
	}
	audits := e.audits()
	body := map[string]any{"burst": b, "merges_per_day_target": 7}
	maps.Copy(body, top)
	resp, out := e.do("PATCH", "/api/ui/settings", body)
	if resp.StatusCode == http.StatusOK {
		return resp.StatusCode, ""
	}
	st, err := e.st.Settings(e.t.Context())
	if err != nil || !reflect.DeepEqual(st, before) || len(e.audits()) != len(audits) {
		e.t.Errorf("a refused change saved something: %+v, %v", st, err)
	}
	return resp.StatusCode, decode[api.ErrorResponse](e.t, out).Error.Code
}

func (e *burstEnv) audits() []store.AuditRow {
	e.t.Helper()
	rows, err := e.st.AuditLog(e.t.Context(), "")
	if err != nil {
		e.t.Fatal(err)
	}
	return rows
}

// A bad field of azure is refused by name, and never repeated.
func TestBurstAzureFields(t *testing.T) {
	e := newBurstEnv(t, api.BurstDryRun)
	for field, bad := range map[string][]string{
		"subscription_id": {"", "x", otherUUID}, // the last: subnet_id is in another subscription
		"tenant_id":       {"", "example.com"},
		"client_id":       {"", testUUID + "0"},
		"resource_group":  {"", "..", "a/b", "other-rg"},
		"region":          {"", "west europe", "a/b"},
		"subnet_id":       {"", "burst", testAzure().ImageID, strings.Replace(testAzure().SubnetID, "burst-rg", "other-rg", 1)},
		"image_id":        {"", testAzure().SubnetID, testAzure().ImageID + "/x"},
		"vm_size":         {"Standard D8", "../x"},
	} {
		for _, v := range bad {
			a := map[string]any{}
			raw, _ := json.Marshal(testAzure())
			_ = json.Unmarshal(raw, &a)
			a[field] = v
			if status, _ := e.patch(e.fields(map[string]any{"azure": a}), nil); status != http.StatusBadRequest {
				t.Errorf("%s = %q: status %d", field, v, status)
			}
		}
	}
	for _, v := range []any{"x", 1, []any{}, map[string]any{}} {
		if status, _ := e.patch(e.fields(map[string]any{"azure": v}), nil); status != http.StatusBadRequest {
			t.Errorf("azure = %v: status %d", v, status)
		}
	}
	a := testAzure()
	a.TenantID = "TEST-not-an-id"
	_, out := e.do("PATCH", "/api/ui/settings", map[string]any{"burst": e.fields(map[string]any{"azure": a})})
	if !strings.Contains(string(out), "azure.tenant_id") || strings.Contains(string(out), a.TenantID) {
		t.Errorf("the refusal: %s", out)
	}
	// Spaces around a value go, and the size has a default.
	a = testAzure()
	a.Region, a.VMSize = " northeurope ", ""
	if status, _ := e.patch(e.fields(map[string]any{"azure": a}), nil); status != http.StatusOK {
		t.Fatalf("status %d", status)
	}
	if got := e.stored().Azure; got.Region != "northeurope" || got.VMSize != "Standard_D8ads_v6" {
		t.Errorf("saved %+v", got)
	}
}

// What may change in azure while a VM is not deleted.
func TestBurstAzureChangesWhileVMsExist(t *testing.T) {
	group := func(a *api.AzureSettings, sub, rg string) {
		a.SubnetID = strings.NewReplacer(a.SubscriptionID, sub, a.ResourceGroup, rg).Replace(a.SubnetID)
		a.ImageID = strings.NewReplacer(a.SubscriptionID, sub, a.ResourceGroup, rg).Replace(a.ImageID)
		a.SubscriptionID, a.ResourceGroup = sub, rg
	}
	for _, tc := range []struct {
		name string
		edit func(*api.AzureSettings)
		id   bool
	}{
		{"subscription", func(a *api.AzureSettings) { group(a, otherUUID, a.ResourceGroup) }, true},
		{"tenant", func(a *api.AzureSettings) { a.TenantID = otherUUID }, true},
		{"client", func(a *api.AzureSettings) { a.ClientID = otherUUID }, true},
		{"resource group", func(a *api.AzureSettings) { group(a, a.SubscriptionID, "other-rg") }, true},
		{"the group in capitals", func(a *api.AzureSettings) { a.ResourceGroup = "BURST-RG" }, false},
		{"region", func(a *api.AzureSettings) { a.Region = "northeurope" }, false},
		{"subnet", func(a *api.AzureSettings) { a.SubnetID += "2" }, false},
		{"image", func(a *api.AzureSettings) { a.ImageID = strings.Replace(a.ImageID, "1.0.0", "1.0.1", 1) }, false},
		{"size", func(a *api.AzureSettings) { a.VMSize = "Standard_D4ads_v6" }, false},
		{"removed", nil, true},
	} {
		for _, vms := range []string{"none", "deleted", "unreadable", "planned", "creating", "booting", "idle", "busy", "deleting"} {
			t.Run(tc.name+"/"+vms, func(t *testing.T) {
				t.Parallel()
				e := newBurstEnv(t, api.BurstDryRun)
				want, code := http.StatusOK, ""
				switch vms {
				case "none":
				case "unreadable":
					e.hideVMs()
					if tc.id {
						want, code = http.StatusInternalServerError, "internal"
					}
				default:
					e.addVM(burst.State(vms))
					if tc.id && vms != "deleted" {
						want, code = http.StatusConflict, "burst_vms_exist"
					}
				}
				body := e.fields(nil)
				var next *api.AzureSettings
				if tc.edit != nil {
					next = testAzure()
					tc.edit(next)
					body["azure"] = next
				} else {
					body["azure"] = json.RawMessage("null")
				}
				status, got := e.patch(body, nil)
				if status != want || got != code {
					t.Fatalf("%d %q, want %d %q", status, got, want, code)
				}
				if status == http.StatusOK && !reflect.DeepEqual(e.stored().Azure, next) {
					t.Errorf("stored %+v, want %+v", e.stored().Azure, next)
				}
			})
		}
	}
	// It can't be set for the first time either: the VMs are somewhere else.
	e := newBurstEnv(t, api.BurstDryRun)
	if status, _ := e.patch(e.fields(map[string]any{"azure": json.RawMessage("null")}), nil); status != http.StatusOK {
		t.Fatal(status)
	}
	e.addVM(burst.Idle)
	if status, code := e.patch(e.fields(map[string]any{"azure": testAzure()}), nil); code != "burst_vms_exist" {
		t.Errorf("set with a VM: %d %s", status, code)
	}
}

// A page that does not know azure saves burst: azure stays.
func TestBurstSavedWithoutAzure(t *testing.T) {
	e := newBurstEnv(t, api.BurstDryRun)
	e.addVM(burst.Idle)
	if status, code := e.patch(e.fields(map[string]any{"azure": nil, "max_vms": 4}), nil); status != http.StatusOK {
		t.Fatalf("%d %s", status, code)
	}
	if b := e.stored(); b.MaxVMs != 4 || !reflect.DeepEqual(b.Azure, testAzure()) {
		t.Errorf("stored %+v, azure %+v", b, b.Azure)
	}
}

// Which change needs the password, by saved and new mode.
func TestBurstPassword(t *testing.T) {
	confirm := map[string]any{"confirm_limits": true}
	for _, tc := range []struct {
		name  string
		saved string
		edit  map[string]any
		need  bool // else saved without one
		right int  // the status with the right password
		code  string
	}{
		{"off to dry run", api.BurstOff, map[string]any{"mode": "dry_run"}, false, 200, ""},
		{"dry run to off", api.BurstDryRun, map[string]any{"mode": "off"}, false, 200, ""},
		{"dry run, other limits", api.BurstDryRun, map[string]any{"max_vms": 9}, false, 200, ""},
		{"off, another account", api.BurstOff, map[string]any{"azure": json.RawMessage("null")}, false, 200, ""},
		{"off to on", api.BurstOff, map[string]any{"mode": "on"}, true, 409, "burst_unavailable"},
		{"dry run to on", api.BurstDryRun, map[string]any{"mode": "on"}, true, 409, "burst_unavailable"},
		{"on, other limits", api.BurstOn, map[string]any{"max_vms": 9}, true, 409, "burst_unavailable"},
		{"on to off", api.BurstOn, map[string]any{"mode": "off"}, false, 200, ""},
		{"on to dry run", api.BurstOn, map[string]any{"mode": "dry_run"}, false, 200, ""},
		{"on to off from an old page", api.BurstOn, map[string]any{"mode": "off", "azure": nil}, false, 200, ""},
		{"on to off and a limit", api.BurstOn, map[string]any{"mode": "off", "max_vms": 9}, true, 200, ""},
		{"on to dry run and a pool", api.BurstOn, map[string]any{"mode": "dry_run", "pools": []any{}}, true, 200, ""},
		{"on to off and azure removed", api.BurstOn, map[string]any{"mode": "off", "azure": json.RawMessage("null")}, true, 200, ""},
	} {
		for _, pw := range []string{"", "wrong-password", testPassword} {
			t.Run(tc.name+"/"+pw, func(t *testing.T) {
				e := newBurstEnv(t, tc.saved)
				logs := e.captureLogs()
				want, code := tc.right, tc.code
				if tc.need && pw != testPassword {
					want, code = http.StatusUnauthorized, "wrong_password"
				}
				top := maps.Clone(confirm)
				if pw != "" {
					top["password"] = pw
				}
				if status, got := e.patch(e.fields(tc.edit), top); status != want || got != code {
					t.Errorf("%d %q, want %d %q", status, got, want, code)
				}
				if pw != "" && strings.Contains(logs.String()+fmt.Sprint(e.audits()), pw) {
					t.Error("the password was logged")
				}
			})
		}
	}
	// {mode} alone stops burst, whatever the page last read.
	for _, mode := range []string{api.BurstOff, api.BurstDryRun} {
		e := newBurstEnv(t, api.BurstOn)
		e.hideVMs()
		want := e.stored()
		want.Mode = mode
		if status, code := e.patch(map[string]any{"mode": mode}, nil); status != http.StatusOK || !reflect.DeepEqual(e.stored(), want) {
			t.Errorf("mode alone: %d %s, stored %+v", status, code, e.stored())
		}
	}
}

// Wrong passwords share the login's limit, and past it a right one is not
// told apart.
func TestBurstPasswordLimit(t *testing.T) {
	e := newBurstEnv(t, api.BurstDryRun)
	on := e.fields(map[string]any{"mode": "on"})
	last := 0
	for range 20 {
		if last, _ = e.patch(on, map[string]any{"password": "wrong"}); last != http.StatusUnauthorized {
			break
		}
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("no limit: %d", last)
	}
	if status, code := e.patch(on, map[string]any{"password": testPassword, "confirm_limits": true}); status != http.StatusTooManyRequests || code != "rate_limited" {
		t.Errorf("the right password: %d %s", status, code)
	}
	if resp, _ := e.do("POST", "/api/ui/login", api.LoginRequest{Password: testPassword}); resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("login: %d", resp.StatusCode)
	}
	// Turning it off needs no password, so it still works.
	if status, _ := e.patch(map[string]any{"mode": "off"}, nil); status != http.StatusOK {
		t.Errorf("off: %d", status)
	}
}

// The checks for a request to turn burst on, in order: each case fails every
// check from its own on. Only the last one stands for a request that is right.
func TestBurstOnOrder(t *testing.T) {
	other := testAzure()
	other.TenantID = otherUUID
	public := []api.BurstPool{{Repos: []string{"acme/docs"}, Group: "ci", Labels: []string{"big"}}}
	on := func(edit map[string]any) map[string]any {
		out := map[string]any{"mode": "on", "azure": other}
		maps.Copy(out, edit)
		return out
	}
	for _, tc := range []struct {
		name   string
		demo   bool
		edit   map[string]any
		top    map[string]any
		status int
		code   string
	}{
		{"demo", true, on(map[string]any{"wait_s": 1, "max_vms": nil}), nil, 403, "forbidden"},
		{"demo with everything right", true, map[string]any{"mode": "on"}, map[string]any{"password": testPassword, "confirm_limits": true}, 403, "forbidden"},
		{"bad field", false, on(map[string]any{"wait_s": 1, "max_vms": nil}), nil, 400, "bad_request"},
		{"bad max_vms, no max_usd_per_day", false, on(map[string]any{"max_vms": 999, "max_usd_per_day": nil}), nil, 400, "bad_request"},
		{"bad max_usd_per_day, no hours", false, on(map[string]any{"max_usd_per_day": -1, "max_vm_hours_per_day": nil}), nil, 400, "bad_request"},
		{"bad hours, no max_vms", false, on(map[string]any{"max_vm_hours_per_day": -1, "max_vms": nil}), nil, 400, "bad_request"},
		{"no password", false, on(map[string]any{"max_vms": nil}), nil, 401, "wrong_password"},
		{"no max_vms", false, on(map[string]any{"max_vms": nil}), map[string]any{"password": testPassword, "confirm_limits": true}, 409, "burst_limits"},
		{"no max_usd_per_day", false, on(map[string]any{"max_usd_per_day": nil}), map[string]any{"password": testPassword, "confirm_limits": true}, 409, "burst_limits"},
		{"null max_vm_hours_per_day", false, on(map[string]any{"max_vm_hours_per_day": json.RawMessage("null")}), map[string]any{"password": testPassword, "confirm_limits": true}, 409, "burst_limits"},
		{"not confirmed", false, on(nil), map[string]any{"password": testPassword}, 409, "burst_limits"},
		{"a public repository", false, on(map[string]any{"pools": public}), map[string]any{"password": testPassword, "confirm_limits": true}, 409, "burst_public_repo"},
		{"public, no limits", false, on(map[string]any{"pools": public, "max_vms": nil}), map[string]any{"password": testPassword, "confirm_limits": true}, 409, "burst_limits"},
		{"public, no password", false, on(map[string]any{"pools": public}), nil, 401, "wrong_password"},
		{"a VM of another account", false, on(nil), map[string]any{"password": testPassword, "confirm_limits": true}, 409, "burst_vms_exist"},
		{"all right", false, map[string]any{"mode": "on"}, map[string]any{"password": testPassword, "confirm_limits": true}, 409, "burst_unavailable"},
	} {
		for _, saved := range []string{api.BurstOff, api.BurstDryRun} {
			t.Run(tc.name+"/"+saved, func(t *testing.T) {
				e := newBurstEnv(t, saved)
				e.addVM(burst.Busy)
				if err := e.st.PutState(t.Context(), stateRepoVisibility, map[string]repoVisibility{"acme/docs": {true, e.now()}}); err != nil {
					t.Fatal(err)
				}
				e.srv.Cfg.Demo = tc.demo
				if status, code := e.patch(e.fields(tc.edit), tc.top); status != tc.status || code != tc.code {
					t.Errorf("%d %q, want %d %q", status, code, tc.status, tc.code)
				}
			})
		}
	}
	// The mode alone never turns it on: the limits have to be sent.
	e := newBurstEnv(t, api.BurstOff)
	if status, code := e.patch(map[string]any{"mode": "on"}, map[string]any{"password": testPassword, "confirm_limits": true}); code != "burst_limits" {
		t.Errorf("mode alone: %d %s", status, code)
	}
	// Saved as on, changing something else confirms no limits again.
	e = newBurstEnv(t, api.BurstOn)
	if status, code := e.patch(e.fields(map[string]any{"wait_s": 900}), map[string]any{"password": testPassword}); code != "burst_unavailable" {
		t.Errorf("still on: %d %s", status, code)
	}
	// A limit left out is refused then too.
	if status, code := e.patch(e.fields(map[string]any{"max_vms": nil}), map[string]any{"password": testPassword}); code != "burst_limits" {
		t.Errorf("still on without a limit: %d %s", status, code)
	}
}

// PUT ignores every burst; watch and burst don't go in one PATCH, since
// either can be refused after the other is written.
func TestBurstOtherWrites(t *testing.T) {
	e := newBurstEnv(t, api.BurstDryRun)
	before := e.stored()
	for _, b := range []string{`null`, `{}`, `{"mode":"on"}`, `{"mode":"off","azure":null}`, `{"azure":{"tenant_id":"x"}}`} {
		e.mustStatus(http.StatusOK, "PUT", "/api/ui/settings", fmt.Sprintf(`{"watched_repos":["acme/web"],"backfill_hours":48,"password":%q,"confirm_limits":true,"burst":%s}`, testPassword, b))
		if !reflect.DeepEqual(e.stored(), before) {
			t.Fatalf("PUT burst %s changed it: %+v", b, e.stored())
		}
	}
	if status, _ := e.patch(e.fields(map[string]any{"mode": "off"}), map[string]any{"watch": map[string]any{"repo": "acme/web", "watch": false}}); status != http.StatusBadRequest {
		t.Errorf("watch and burst: %d", status)
	}
	if status, _ := e.patch(json.RawMessage("null"), map[string]any{"merges_per_day_target": nil, "password": testPassword}); status != http.StatusBadRequest {
		t.Errorf("a password alone: %d", status)
	}
}

// One audit row for each change, none for a save that changes nothing; and the
// API says only whether a credential is stored.
func TestBurstAuditAndCredentialFlags(t *testing.T) {
	e := newBurstEnv(t, api.BurstDryRun)
	e.freeze()
	logs := e.captureLogs()
	flags := func() (bool, bool) {
		out := e.mustStatus(http.StatusOK, "GET", "/api/ui/settings", nil)
		if strings.Contains(string(out), "TESTTOKEN") {
			t.Fatalf("a credential in the answer: %s", out)
		}
		st := decode[api.Settings](t, out)
		return st.BurstAzureSecretSet, st.BurstGitHubTokenSet
	}
	if a, g := flags(); a || g {
		t.Fatal("set at first")
	}
	if err := e.st.SetBurstCredential(t.Context(), store.SecretBurstAzure, "TESTTOKEN-azure", store.ActorCLI, e.now()); err != nil {
		t.Fatal(err)
	}
	if a, g := flags(); !a || g {
		t.Fatalf("after azure: %v, %v", a, g)
	}
	if err := e.st.SetBurstCredential(t.Context(), store.SecretBurstGitHub, "TESTTOKEN-github", store.ActorCLI, e.now()); err != nil {
		t.Fatal(err)
	}
	if a, g := flags(); !a || !g {
		t.Fatalf("after both: %v, %v", a, g)
	}
	n := len(e.audits())
	for _, want := range []int{1, 1} { // the second save changes nothing
		if status, _ := e.patch(e.fields(map[string]any{"mode": "off"}), map[string]any{"password": testPassword}); status != http.StatusOK {
			t.Fatal(status)
		}
		if got := len(e.audits()) - n; got != want {
			t.Fatalf("%d audit rows, want %d", got, want)
		}
	}
	row := e.audits()[n]
	var detail struct{ Old, New api.BurstSettings }
	if err := json.Unmarshal([]byte(row.Detail), &detail); err != nil {
		t.Fatal(err)
	}
	if row.Action != store.AuditBurstSettings || row.Actor != store.ActorDashboard || row.MachineID != "" || !row.At.Equal(e.now()) ||
		detail.Old.Mode != api.BurstDryRun || detail.New.Mode != api.BurstOff {
		t.Errorf("audit row %+v", row)
	}
	if all := logs.String() + fmt.Sprintf("%+v", e.audits()); strings.Contains(all, "TESTTOKEN") || strings.Contains(all, testPassword) {
		t.Error("a credential in the log or the audit rows")
	}
}
