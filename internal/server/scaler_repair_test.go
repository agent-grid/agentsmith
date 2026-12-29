//go:build !windows

package server

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/store"
)

// certPower is a client that signs in with the certificate that lay in the files
// when it was made. An old one is refused once the files were replaced.
type certPower struct {
	*fakePower
	c    *certs
	made int
}

type certs struct {
	mu       sync.Mutex
	made     int // clients
	replaced int // clients made up to this one are refused
	refusals int
}

func (l *liveFixture) certs() *certs {
	c := &certs{}
	l.e.srv.scaler.powerMu.Lock()
	defer l.e.srv.scaler.powerMu.Unlock()
	l.e.srv.scaler.power = nil
	l.e.srv.scaler.newPower = func(api.ScalerAzure) (machinePower, error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.made++
		return &certPower{l.az, c, c.made}, nil
	}
	return c
}

// expire: Azure refuses every client that was made up to now.
func (c *certs) expire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.replaced = c.made
}

func (c *certs) counts() (made, refusals int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.made, c.refusals
}

func (p *certPower) signIn() error {
	p.c.mu.Lock()
	defer p.c.mu.Unlock()
	if p.made <= p.c.replaced {
		p.c.refusals++
		return &azureError{Code: azureCredential, Definite: true}
	}
	return nil
}

func (p *certPower) Read(ctx context.Context, id string) (azureVM, error) {
	if err := p.signIn(); err != nil {
		return azureVM{}, err
	}
	return p.fakePower.Read(ctx, id)
}

func (p *certPower) Schedule(ctx context.Context, id string) (azureSchedule, error) {
	if err := p.signIn(); err != nil {
		return azureSchedule{}, err
	}
	return p.fakePower.Schedule(ctx, id)
}

func (p *certPower) Operation(ctx context.Context, id, ref string) (azureOperation, time.Time, error) {
	if err := p.signIn(); err != nil {
		return "", time.Time{}, err
	}
	return p.fakePower.Operation(ctx, id, ref)
}

// A new certificate at the same paths is used by the look after the one that was
// refused, whatever that look asked Azure for. Nothing is sent again.
func TestCertificateIsRenewedInPlace(t *testing.T) {
	for name, open := range map[string]func(t *testing.T) (*liveFixture, *certs, string){
		"a start that polls its operation": func(t *testing.T) (*liveFixture, *certs, string) {
			l := waiting(t)
			l.inventory()
			c := l.certs()
			l.az.set(func() { l.az.operation, l.az.state = "/op?1", azureOperationOpen })
			l.scalerFixture.minute()
			l.e.srv.Wait()
			return l, c, "start 1"
		},
		"a confirmed start": func(t *testing.T) (*liveFixture, *certs, string) {
			l := waiting(t)
			l.inventory()
			c := l.certs()
			l.scalerFixture.minute()
			l.e.srv.Wait()
			l.look()
			if a := l.auto()[0]; a.ConfirmedAt == nil {
				t.Fatalf("not confirmed: %+v", a)
			}
			return l, c, "start 1"
		},
		"a stop that polls its operation": func(t *testing.T) (*liveFixture, *certs, string) {
			l := idling(t)
			c := l.certs()
			l.az.set(func() { l.az.quiet, l.az.operation, l.az.state = true, "/op?1", azureOperationOpen })
			l.untilSent("deallocate 1")
			return l, c, "deallocate 1"
		},
		"no action, only the shutdown times": func(t *testing.T) (*liveFixture, *certs, string) {
			l := guarded(t)
			l.set(func(s *api.ScalerSettings) { l.setUp(s); s.GuardLeadS = 3600 })
			c := l.certs()
			l.e.srv.readGuards(t.Context())
			return l, c, ""
		},
	} {
		t.Run(name, func(t *testing.T) {
			l, c, sent := open(t)
			look := l.look
			if sent == "" {
				look = func() { l.e.srv.readGuards(t.Context()) }
			}
			c.expire()
			made, _ := c.counts()
			l.e.advance(time.Minute)
			look()
			if _, refused := c.counts(); refused == 0 {
				t.Fatal("Azure refused nothing")
			}
			l.e.advance(time.Minute)
			look()
			_, before := c.counts()
			l.e.advance(time.Minute)
			look()
			if now, refused := c.counts(); now != made+1 || refused != before {
				t.Errorf("%d clients made, want one new; refused %d, then %d", now-made, before, refused)
			}
			if sent == "" {
				l.wantSent()
			} else {
				l.wantSent(sent)
			}
		})
	}
}

// Off is off at once, without a password and whatever became of what was sent.
func TestScalerSwitchesOffAtOnce(t *testing.T) {
	for name, code := range map[string]string{"readable": "", "sign-in refused": azureCredential, "no answer": azureUnavailable} {
		for _, body := range []string{`{"mode":"off"}`, `{"start_enabled":false,"stop_enabled":false}`} {
			t.Run(name+" "+body, func(t *testing.T) {
				l := waiting(t)
				l.inventory()
				l.scalerFixture.minute()
				l.e.srv.Wait()
				l.look()
				if code != "" {
					l.az.set(func() { l.az.fail["read"] = &azureError{Code: code} })
					l.look()
				}
				l.e.mustStatus(200, "PATCH", "/api/ui/settings", `{"scaler":`+body+`}`)
				set, err := l.e.st.ScalerSettings(t.Context())
				if err != nil || scalerLive(set) {
					t.Fatalf("still on: %+v, %v", set, err)
				}
				l.az.set(func() { l.az.fail = map[string]error{} })
				l.job("queued", "", time.Hour)
				for range 15 {
					l.minute()
				}
				l.wantSent("start 1")
			})
		}
	}
}

// A call that began with the old client is refused after another one already
// brought the new one: the new one stays.
func TestOldRefusalKeepsTheNewClient(t *testing.T) {
	l := idling(t)
	c := l.certs()
	set, err := l.e.st.ScalerSettings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	get := func() machinePower {
		p, err := l.e.srv.scaler.azurePower(set.Azure, l.e.now())
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	old := get()
	c.expire()
	if _, err := old.Read(t.Context(), testVM(0)); err == nil {
		t.Fatal("not refused")
	}
	fresh := get()
	if _, _, err := old.Operation(t.Context(), testVM(0), "/op?1"); err == nil || fresh == old || get() != fresh {
		t.Errorf("%v; kept %v", err, get() == fresh)
	}
	// No other failure makes a new client.
	l.az.set(func() { l.az.fail["read"] = &azureError{Code: azureForbidden} })
	if _, err := fresh.Read(t.Context(), testVM(0)); err == nil || get() != fresh {
		t.Errorf("%v; kept %v", err, get() == fresh)
	}
}

// A certificate that was renewed before the old one ends is used, and the
// warning goes away, without a refusal and without a restart. Files that can't
// be used yet change nothing.
func TestCertificateIsRenewedEarly(t *testing.T) {
	l := idling(t)
	now := l.e.now()
	old, fresh := &fakePower{ends: now.Add(24 * time.Hour)}, &fakePower{ends: now.Add(90 * 24 * time.Hour)}
	var next *fakePower
	made := 0
	l.e.srv.scaler.power = nil
	l.e.srv.scaler.newPower = func(api.ScalerAzure) (machinePower, error) {
		if made++; next == nil {
			return nil, errors.New("azurepower: key_file does not belong to cert_file")
		}
		return next, nil
	}
	next = old
	text := ""
	alerts := func() (n int) {
		for _, a := range l.read().Alerts {
			if a.Code == "certificate" {
				n++
				text = a.Text
			}
		}
		return n
	}
	if alerts() != 1 || strings.Contains(text, "can't be used") {
		t.Fatal("no warning")
	}
	next = nil // one file is replaced, the other is not yet
	if alerts() != 1 || !strings.Contains(text, "key_file does not belong") {
		t.Fatalf("while the files don't fit: %q", text)
	}
	next = old // put back
	if alerts() != 1 || strings.Contains(text, "can't be used") {
		t.Fatalf("with the old files back: %q", text)
	}
	next = &fakePower{ends: now.Add(time.Hour)} // one that ends sooner is no renewal
	if alerts() != 1 || l.e.srv.scaler.power.CertExpires() != old.ends {
		t.Fatal("an older certificate replaced the one in use")
	}
	next = &fakePower{starts: now.Add(time.Hour), ends: fresh.ends} // not valid yet
	if alerts() != 1 || l.e.srv.scaler.power.CertExpires() != old.ends {
		t.Fatal("a certificate that is not valid yet replaced the one in use")
	}
	if !strings.Contains(text, "not valid before "+now.Add(time.Hour).UTC().Format("2006-01-02 15:04")+" UTC") {
		t.Fatalf("with one that is not valid yet: %q", text)
	}
	// Any use takes it up, not only the warning.
	next = fresh
	if set, err := l.e.st.ScalerSettings(t.Context()); err != nil {
		t.Fatal(err)
	} else if p, err := l.e.srv.scaler.azurePower(set.Azure, l.e.now()); err != nil || p.CertExpires() != fresh.ends {
		t.Fatalf("not taken up: %v", err)
	}
	if alerts() != 0 {
		t.Fatal("still a warning")
	}
	if before := made; alerts() != 0 || made != before {
		t.Errorf("the files were read %d more times", made-before)
	}
}

// While the VM of a confirmed start can't be read, its sign-in and its id can be
// repaired before the start is late, and nothing else.
func TestStartReadRepair(t *testing.T) {
	const (
		azure  = `"azure":{"tenant_id":"00000000-0000-0000-0000-000000000009","client_id":"00000000-0000-0000-0000-000000000003","cert_file":"/srv/new.pem","key_file":"/srv/new.key"}`
		labels = `"linux_wake_labels":["size-s"]`
	)
	for _, tc := range []struct {
		name  string
		codes []string // of the looks at the VM, in order
		body  func(l *liveFixture) string
		setUp func(l *liveFixture)
		want  int
	}{
		{"sign-in", []string{azureCredential}, func(l *liveFixture) string { return azure }, nil, 200},
		{"sign-in, no answer", []string{azureUnavailable}, func(l *liveFixture) string { return azure }, nil, 200},
		{"id", []string{azureNotFound}, func(l *liveFixture) string { return l.machine(0, testVM(7), labels) }, nil, 200},
		{"readable", nil, func(l *liveFixture) string { return azure }, nil, 409},
		{"readable, id", nil, func(l *liveFixture) string { return l.machine(0, testVM(7), labels) }, nil, 409},
		{"readable again", []string{azureCredential, ""}, func(l *liveFixture) string { return azure }, nil, 409},
		{"wider labels", []string{azureCredential}, func(l *liveFixture) string { return l.machine(0, testVM(0), `"linux_wake_labels":["size-l","size-s"]`) }, nil, 409},
		{"no labels, with the sign-in", []string{azureCredential}, func(l *liveFixture) string { return azure + "," + l.machine(0, testVM(0), "") }, nil, 409},
		{"added again", []string{azureCredential}, func(l *liveFixture) string { return l.machine(0, testVM(0), labels) },
			func(l *liveFixture) { l.e.mustStatus(200, "PATCH", "/api/ui/settings", `{"scaler":{"machines":[]}}`) }, 409},
		{"added again with another id", []string{azureCredential}, func(l *liveFixture) string { return l.machine(0, testVM(7), labels) },
			func(l *liveFixture) { l.e.mustStatus(200, "PATCH", "/api/ui/settings", `{"scaler":{"machines":[]}}`) }, 409},
		{"a row from before the reason was kept", []string{azureCredential}, func(l *liveFixture) string { return azure },
			func(l *liveFixture) { l.exec(`UPDATE scaler_actions SET start_read_error=NULL`) }, 409},
		{"another start is readable", []string{azureCredential}, func(l *liveFixture) string { return azure }, func(l *liveFixture) {
			l.exec(`INSERT INTO scaler_actions (at,machine_id,action,kind,requires,demand_json,takes_json,steps_json,waited_s,idle_s,stage,sent_at,tried_at,confirmed_at,tries,azure_id,start_request,start_state,start_power,start_power_since,start_read_error)
				SELECT at,?,action,kind,requires,demand_json,'[]',steps_json,waited_s,idle_s,stage,sent_at,tried_at,confirmed_at,tries,?,'other',start_state,'running',start_power_since,'' FROM scaler_actions`, l.id[1], testVM(1))
		}, 409},
		{"switched on, without the password", []string{azureCredential}, func(l *liveFixture) string { return azure }, nil, 401},
	} {
		start := func(t *testing.T) *liveFixture {
			l := waiting(t)
			l.inventory()
			switches := func(start, stop bool) {
				l.set(func(s *api.ScalerSettings) {
					l.liveSet(s)
					s.StartEnabled, s.StopEnabled, s.Machines[0].LinuxWakeLabels = start, stop, []string{"size-s"}
				})
			}
			switches(true, true)
			l.scalerFixture.minute()
			l.e.srv.Wait()
			l.look()
			switches(tc.want == 401, false)
			for _, code := range tc.codes {
				l.az.set(func() {
					delete(l.az.fail, "read")
					if code != "" {
						l.az.fail["read"] = &azureError{Code: code}
					}
				})
				l.look()
			}
			if a := l.auto(); len(a) != 1 || a[0].ConfirmedAt == nil || a[0].Error != "" || slowAction(a[0], l.e.now()) {
				t.Fatalf("not a confirmed start in time: %+v", a)
			}
			if tc.setUp != nil {
				tc.setUp(l)
			}
			return l
		}
		after := func(t *testing.T, l *liveFixture) {
			t.Helper()
			if tc.want == 200 { // the start is still looked up by the id it was sent with
				l.az.set(func() { clear(l.az.fail) })
				l.az.power(0, vmDeallocated)
				l.look()
				if a := l.auto()[0]; a.Ended != "failed" {
					t.Errorf("row %+v", a)
				}
			}
			l.wantSent("start 1")
		}
		t.Run(tc.name, func(t *testing.T) {
			l := start(t)
			body := `{"scaler":{` + tc.body(l) + `}`
			got := string(l.e.mustStatus(tc.want, "PATCH", "/api/ui/settings", body+"}"))
			if tc.want == 409 && !strings.Contains(got, "scaler_action_open") {
				t.Error(got)
			}
			if tc.want == 401 { // the password alone is not enough either: the new settings must work
				body += `,"password":"` + testPassword + `"}`
				if got := string(l.e.mustStatus(409, "PATCH", "/api/ui/settings", body)); !strings.Contains(got, "scaler_azure_read") {
					t.Error(got)
				}
				l.az.set(func() { clear(l.az.fail) })
				l.e.mustStatus(200, "PATCH", "/api/ui/settings", body)
			}
			after(t, l)
		})
		t.Run(tc.name+", on the command line", func(t *testing.T) {
			l := start(t)
			before, err := l.e.st.ScalerSettings(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			_, err = changeScaler(t.Context(), l.e.st, "", store.ActorCLI, l.e.now(), []byte(`{`+tc.body(l)+`}`), nil)
			var conflict *conflictError
			switch {
			case tc.want == 200 && err != nil, tc.want == 401 && !errors.Is(err, errScalerConfirm),
				tc.want == 409 && !(errors.As(err, &conflict) && conflict.code == "scaler_action_open"):
				t.Errorf("want %d, got %v", tc.want, err)
			}
			now, err := l.e.st.ScalerSettings(t.Context())
			if err != nil || reflect.DeepEqual(before, now) != (tc.want != 200) {
				t.Errorf("want %d, changed %v, %v", tc.want, !reflect.DeepEqual(before, now), err)
			}
			after(t, l)
		})
	}
}

// machine is the setting machines with only machine i, by the VM id and more fields.
func (l *liveFixture) machine(i int, vm, more string) string {
	if more != "" {
		more = "," + more
	}
	return `"machines":[{"machine_id":"` + l.id[i] + `","os":"linux","azure_id":"` + vm + `"` + more + `}]`
}

// A sign-in refused to any call lets the client go, and the call is not
// repeated. Starts: TestRefusedStartLetsTheClientGo.
func TestEveryCallLetsARefusedClientGo(t *testing.T) {
	refused := &azureError{Code: azureCredential, Definite: true}
	yes := func() bool { return true }
	for name, call := range map[string]func(p machinePower) string{
		"read":      func(p machinePower) string { _, err := p.Read(t.Context(), testVM(0)); return powerCode(err) },
		"schedule":  func(p machinePower) string { _, err := p.Schedule(t.Context(), testVM(0)); return powerCode(err) },
		"stop once": func(p machinePower) string { return p.DeallocateOnce(t.Context(), testVM(0), "r", yes).Code },
	} {
		made := 0
		cfg := api.ScalerAzure{TenantID: "t", ClientID: "c", CertFile: "/srv/cert.pem", KeyFile: "/srv/key.pem"}
		az := &fakePower{vm: map[string]azureVM{}, beforePost: func() error { return refused },
			fail: map[string]error{"read": refused, "schedule": refused, "deallocate": refused}}
		c := &scalerState{newPower: func(api.ScalerAzure) (machinePower, error) { made++; return az, nil }}
		p, err := c.azurePower(cfg, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if code := call(p); code != azureCredential || made != 1 || len(az.calls()) > 1 {
			t.Errorf("%s: %q, %d clients, calls %q", name, code, made, az.calls())
		}
		if next, err := c.azurePower(cfg, time.Now()); err != nil || next == p || made != 2 {
			t.Errorf("%s: %v, %d clients", name, err, made)
		}
	}
}

// The VM was read, and then the sign-in is refused to the start itself.
func TestRefusedStartLetsTheClientGo(t *testing.T) {
	for name, enrolled := range map[string]bool{"start": false, "start once": true} {
		l := waiting(t)
		if enrolled {
			l.inventory()
		}
		c := l.certs()
		refused := 0
		l.az.set(func() {
			l.az.beforePost = func() error { refused++; return &azureError{Code: azureCredential, Definite: true} }
		})
		for i := 0; i < 5 && refused == 0; i++ {
			l.minute()
		}
		l.e.srv.scaler.powerMu.Lock()
		kept := l.e.srv.scaler.power
		l.e.srv.scaler.powerMu.Unlock()
		if made, _ := c.counts(); refused != 1 || made == 1 && kept != nil { // the next look may have made the new one
			t.Errorf("%s: refused %d times, %d clients, kept %v", name, refused, made, kept != nil)
		}
		l.wantSent()
	}
}
