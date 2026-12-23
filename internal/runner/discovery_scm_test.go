package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
)

func TestWindowsServiceRunnerSnapshot(t *testing.T) {
	home := t.TempDir()
	alpha := filepath.Join(home, "alpha")
	beta := filepath.Join(home, "beta")
	offline := filepath.Join(home, "offline")
	configured := filepath.Join(home, "configured")
	if err := os.Mkdir(beta, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beta, ".runner"), []byte(`{"agentId":43,"agentName":"from-file","gitHubUrl":"https://github.com/acme/build"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Observe: []config.Observed{
		{Root: alpha, Name: "from-observe", Repo: "acme/web", ID: 42},
		{Root: beta, Name: "overridden", Repo: "acme/old", ID: 9},
		{Root: configured, Name: "unregistered", Repo: "acme/web", ID: 44},
	}}
	services := []windowsRunnerService{
		{name: "actions.runner.acme-web.alpha", root: alpha, pid: 10, queriedAt: 500},
		{name: "actions.runner.acme-build.beta", root: beta, pid: 20, queriedAt: 500},
		{name: "Actions.Runner.Acme-App.Web.Offline-V2", root: offline}, // acme/app.web
	}
	table := []windowsProcess{
		{pid: 10, image: "RunnerService.exe", created: 100},
		{pid: 11, ppid: 10, image: "Runner.Listener.exe", created: 200},
		{pid: 13, ppid: 11, image: "RUNNER.WORKER.EXE", created: 400},
		{pid: 20, image: "RunnerService.exe", created: 100},
		{pid: 21, ppid: 20, image: "helper.exe", created: 200},
		{pid: 22, ppid: 21, image: "Runner.Listener.exe", created: 300},
	}

	scan, err := scanWindowsRunners(t.Context(),
		func(context.Context) ([]windowsRunnerService, error) { return services, nil },
		func(context.Context) ([]windowsProcess, error) { return table, nil },
	)
	if err != nil || !Visible(scan, nil, nil) {
		t.Fatalf("expected a fully visible scan, error = %v", err)
	}
	got := snapshot(home, cfg, scan.Processes, nil)
	if len(got) != 4 {
		t.Fatalf("got %d roots, want 4", len(got))
	}
	if a := got[0]; a.Root != alpha || !a.Listener || !a.Busy || a.Managed ||
		a.Name != "from-observe" || a.Scope != "acme/web" || a.GitHubRunnerID != 42 || a.IdentitySource != api.RunnerIdentityObserve || a.ServiceScopeHint != "" {
		t.Error("first service should report its live busy listener with observe-entry identity")
	}
	if b := got[1]; b.Root != beta || !b.Listener || b.Busy || b.Managed ||
		b.Name != "from-file" || b.Scope != "acme/build" || b.GitHubRunnerID != 43 || b.IdentitySource != api.RunnerIdentityConfig || b.ServiceScopeHint != "" {
		t.Error("second service should report its idle listener with .runner identity")
	}
	if c := got[2]; c.Root != configured || c.Listener || c.Busy || c.Managed ||
		c.Name != "unregistered" || c.Scope != "acme/web" || c.GitHubRunnerID != 44 || c.IdentitySource != api.RunnerIdentityObserve || c.ServiceScopeHint != "" {
		t.Error("an observe entry without a service should remain offline")
	}
	if o := got[3]; o.Root != offline || o.Listener || o.Busy || o.Managed ||
		o.Name != "Offline-V2" || o.Scope != "" || o.GitHubRunnerID != 0 ||
		o.IdentitySource != api.RunnerIdentityService || o.ServiceScopeHint != "Acme-App.Web" {
		t.Error("the stopped service should keep its exact name and publish only an opaque scope hint")
	}
	data, err := json.Marshal(got[3].RunnerState)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["identity_source"] != "service" || fields["service_scope_hint"] != "Acme-App.Web" ||
		fields["name"] != "Offline-V2" || fields["scope"] != nil || fields["github_runner_id"] != nil {
		t.Fatalf("unexpected service identity on the wire: %s", data)
	}
}

func TestWindowsRunnerRejectsUnverifiedAncestry(t *testing.T) {
	tests := []struct {
		name    string
		service windowsRunnerService
		table   []windowsProcess
	}{
		{
			name:    "reused service PID after SCM query",
			service: windowsRunnerService{pid: 10, queriedAt: 50},
			table: []windowsProcess{
				{pid: 10, image: "RunnerService.exe", created: 60},
				{pid: 11, ppid: 10, image: "Runner.Listener.exe", created: 100},
			},
		},
		{
			name:    "reused intermediate PID after child creation",
			service: windowsRunnerService{pid: 10, queriedAt: 200},
			table: []windowsProcess{
				{pid: 10, image: "RunnerService.exe", created: 50},
				{pid: 11, ppid: 10, image: "helper.exe", created: 150},
				{pid: 12, ppid: 11, image: "Runner.Listener.exe", created: 100},
			},
		},
		{
			name:    "reused service PID with different image",
			service: windowsRunnerService{pid: 10, queriedAt: 100},
			table: []windowsProcess{
				{pid: 10, image: "helper.exe", created: 50},
				{pid: 11, ppid: 10, image: "Runner.Listener.exe", created: 100},
			},
		},
		{
			name:    "missing service process",
			service: windowsRunnerService{pid: 10, queriedAt: 100},
			table:   []windowsProcess{{pid: 11, ppid: 10, image: "Runner.Listener.exe", created: 100}},
		},
		{
			name: "service missing from SCM",
			table: []windowsProcess{
				{pid: 10, image: "RunnerService.exe", created: 50},
				{pid: 11, ppid: 10, image: "Runner.Listener.exe", created: 100},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var services []windowsRunnerService
			if tt.service.pid != 0 {
				tt.service.name = "actions.runner.acme-web.build"
				tt.service.root = t.TempDir()
				services = []windowsRunnerService{tt.service}
			}
			scan := matchWindowsRunners(tt.table, services)
			if scan.Incomplete || !Visible(scan, nil, nil) {
				t.Fatal("odd sightings must be complete")
			}
			for _, p := range scan.Processes {
				if KnownRoot(p.Root) && !p.registration {
					t.Fatal("unverified ancestry attributed to root")
				}
			}
		})
	}
}

func TestWindowsRunnerVisibilityOnReadFailure(t *testing.T) {
	failure := errors.New("query failed")
	for _, source := range []string{"SCM", "process table"} {
		t.Run(source, func(t *testing.T) {
			scan, err := scanWindowsRunners(t.Context(),
				func(context.Context) ([]windowsRunnerService, error) {
					if source == "SCM" {
						return nil, failure
					}
					return nil, nil
				},
				func(context.Context) ([]windowsProcess, error) { return nil, failure },
			)
			if !errors.Is(err, failure) || !scan.Incomplete || Visible(scan, nil, nil) {
				t.Fatal("failed discovery should propagate the error and have limited visibility")
			}
		})
	}
}

func TestWindowsImagePathTakesPrecedenceOverServiceAncestry(t *testing.T) {
	home := t.TempDir()
	serviceRoot := filepath.Join(home, "service")
	imageRoot := filepath.Join(home, "image")
	scan := matchWindowsRunners([]windowsProcess{
		{pid: 10, image: "RunnerService.exe", created: 10},
		{pid: 11, ppid: 10, image: "Runner.Listener.exe", root: imageRoot, created: 20},
		{pid: 12, ppid: 11, image: "helper.exe", created: 25},
		{pid: 13, ppid: 12, image: "Runner.Worker.exe", root: imageRoot, created: 30},
	}, []windowsRunnerService{
		{name: "actions.runner.acme-web.build", root: serviceRoot, pid: 10, queriedAt: 15},
	})
	got := Snapshot(home, config.Config{}, scan.Processes)
	if len(got) != 2 || got[0].Root != imageRoot || !got[0].Listener || got[0].Busy ||
		got[1].Root != serviceRoot || got[1].Listener {
		t.Fatal("image path should identify the listener and an indirect worker should not mark it busy")
	}
	if Visible(scan, nil, nil) {
		t.Error("the unassociated worker should limit visibility")
	}
}

func TestWindowsDeniedServiceUsesImagePathWithoutServiceIdentity(t *testing.T) {
	root := t.TempDir()
	scan := matchWindowsRunners([]windowsProcess{
		{pid: 10, image: "RunnerService.exe", root: root, created: 10},
		{pid: 11, ppid: 10, image: "Runner.Listener.exe", root: root, created: 20},
		{pid: 12, ppid: 11, image: "Runner.Worker.exe", root: root, created: 21},
	}, []windowsRunnerService{{name: "actions.runner.acme-web.build", restricted: true}})
	got := Snapshot(root, config.Config{}, scan.Processes)
	if len(got) != 3 || got[2].Root != root || !got[2].Listener || !got[2].Busy || got[2].Name != "" || got[2].Managed {
		t.Fatal("the known image path should report an unnamed observed runner")
	}
	if !Visible(scan, nil, nil) {
		t.Error("a denied service query should remain complete")
	}
}

// What a denied service looks like to the server, which must not take the
// named runner's missing worker for an idle runner (SPEC.md §3.1 "Probably
// finished"; internal/store, TestProbablyFinished sends the same runners).
func TestWindowsDeniedServiceOnTheWire(t *testing.T) {
	unknown := []string{api.ExposedUnknown}
	for name, readable := range map[string]bool{"image path readable": true, "image path denied": false} {
		t.Run(name, func(t *testing.T) {
			root, exposed := t.TempDir(), []string(nil)
			listener := windowsProcess{pid: 11, ppid: 10, image: "Runner.Listener.exe", root: root, imageRead: true, created: 20}
			if !readable {
				listener.root, listener.imageRead, exposed = "", false, unknown
			}
			scan := matchWindowsRunners([]windowsProcess{
				{pid: 10, image: runnerServiceImage, created: 10}, listener,
				{pid: 12, ppid: 11, image: "Runner.Worker.exe", created: 21},
			}, []windowsRunnerService{{name: "actions.runner.acme-web.build-1-a", restricted: true}})
			if scan.Incomplete {
				t.Fatal("the scan is incomplete, so the server gets no runners")
			}
			var named, host, real int
			got := snapshot(root, config.Config{}, scan.Processes, func(string) []string { return nil })
			for _, r := range got {
				state := r.RunnerState
				state.RootHash = ""
				switch {
				case reflect.DeepEqual(state, api.RunnerState{Name: "build-1-a", IdentitySource: api.RunnerIdentityService, ServiceScopeHint: "acme-web", Exposed: unknown, Listener: true}):
					named++
				case reflect.DeepEqual(state, api.RunnerState{Exposed: unknown, Listener: true}):
					host++
				case reflect.DeepEqual(state, api.RunnerState{Exposed: exposed, Listener: true, Busy: true}):
					real++
				}
			}
			if len(got) != 3 || named != 1 || host != 1 || real != 1 {
				t.Fatalf("runners %+v", got)
			}
		})
	}
}

func TestWindowsServiceIdentityParsesFromTheEnds(t *testing.T) {
	for _, tt := range []struct {
		service, hint, name string
	}{
		{"actions.runner.acme-web.build-1", "acme-web", "build-1"},
		{"actions.runner.acme-web.app.r1", "acme-web.app", "r1"}, // acme/web.app
		{"ACTIONS.RUNNER.acme-site.github.io.WIN-BUILD", "acme-site.github.io", "WIN-BUILD"},
		{"actions.runner.acme.r1", "acme", "r1"}, // an organization runner
		{"actions.runner.acme-web", "", ""},
		{"actions.runner.acme-web.", "", ""},
		{"actions.runner..r1", "", ""},
		{"actions.runnerx.acme-web.r1", "", ""},
	} {
		got := windowsServiceIdentity(tt.service)
		if got.scopeHint != tt.hint || got.name != tt.name {
			t.Errorf("%s: hint %q name %q, want %q %q", tt.service, got.scopeHint, got.name, tt.hint, tt.name)
		}
	}
}

// Every fallback coexists with known observed and managed roots. Synthetic
// identities survive process replacement, without borrowing either root.
func TestWindowsFlaggedSightings(t *testing.T) {
	for _, tc := range []struct {
		name      string
		processes []windowsProcess
		services  []windowsRunnerService
		listening bool
	}{
		{"unreadable listener", []windowsProcess{{pid: 30, image: "Runner.Listener.exe", created: 30}}, nil, true},
		{"outside bin listener", []windowsProcess{{pid: 30, image: "Runner.Listener.exe", imageRead: true, created: 30}}, nil, true},
		{"stopped odd service", nil, []windowsRunnerService{{name: "actions.runner.acme-web.odd"}}, false},
		{"running odd service", []windowsProcess{{pid: 30, image: runnerServiceImage, created: 30}}, []windowsRunnerService{{name: "actions.runner.acme-web.odd", pid: 30, queriedAt: 100}}, true},
		{"pending service", nil, []windowsRunnerService{{name: "actions.runner.acme-web.odd", active: true}}, true},
		{"denied service", nil, []windowsRunnerService{{name: "actions.runner.acme-web.odd", restricted: true}}, true},
		{"unlisted host", []windowsProcess{{pid: 30, image: "RunnerService.exe", created: 30}}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			observed := filepath.Join(home, "observed")
			managed := ManagedRoot(home, "build-1-abcd")
			cfg := config.Config{Managed: []config.Managed{{Name: "build-1-abcd"}}}
			var previous string
			for tick := 0; tick < 2; tick++ {
				table := []windowsProcess{{pid: 10, root: observed, image: "Runner.Listener.exe", created: 10}, {pid: 20, root: managed, image: "Runner.Listener.exe", created: 20}}
				for _, p := range tc.processes {
					if tc.name != "running odd service" {
						p.pid += tick
					}
					p.created += int64(tick)
					table = append(table, p)
				}
				scan := matchWindowsRunners(table, tc.services)
				if scan.Incomplete || !Visible(scan, nil, nil) {
					t.Fatal("fallback limited the scan")
				}
				got := snapshot(home, cfg, scan.Processes, func(root string) []string {
					if !KnownRoot(root) {
						t.Fatal("probed unknown root")
					}
					return nil
				})
				wantCount := 3
				if len(got) != wantCount {
					t.Fatalf("got %d runners", len(got))
				}
				var flagged *Local
				for i := range got {
					if len(got[i].Exposed) != 0 {
						if got[i].Root == unknownRootPrefix+"service-hosts" && tc.name == "running odd service" {
							continue
						}
						flagged = &got[i]
					}
				}
				if flagged == nil || flagged.Managed || KnownRoot(flagged.Root) || flagged.Listener != tc.listening || len(flagged.Exposed) != 1 || flagged.Exposed[0] != api.ExposedUnknown {
					t.Fatalf("bad fallback: %+v", flagged)
				}
				if previous != "" && flagged.RootHash != previous {
					t.Fatal("identity changed across ticks")
				}
				previous = flagged.RootHash
				for _, r := range got {
					if KnownRoot(r.Root) && r.RootHash == previous {
						t.Fatal("identity collided with real root")
					}
				}
			}
		})
	}
}

func TestWindowsUnknownListenerWorker(t *testing.T) {
	table := []windowsProcess{{pid: 10, image: "Runner.Listener.exe", created: 10}, {pid: 11, ppid: 10, image: "Runner.Worker.exe", created: 20}}
	scan := matchWindowsRunners(table, nil)
	got := snapshot(t.TempDir(), config.Config{}, scan.Processes, nil)
	if scan.Incomplete || len(got) != 1 || !got[0].Busy || !got[0].Listener {
		t.Fatal("unknown listener lost its worker")
	}
	scan = matchWindowsRunners(table[1:], nil)
	if !scan.Incomplete {
		t.Fatal("stray worker must leave scan incomplete")
	}
}

func TestWindowsFlaggedIdentityNamespace(t *testing.T) {
	home := t.TempDir()
	processes := []Process{
		{PID: 10, unknownKey: "listeners", created: 10},
		{PID: 11, unknownKey: "listeners", created: 20},
		{PID: 12, unknownKey: "service-hosts", created: 30},
		{unknownKey: "service:actions.runner.acme-web.odd", registration: true},
		{Root: filepath.Join(home, "listeners")},
	}
	got := snapshot(home, config.Config{}, processes, func(string) []string { return nil })
	if len(got) != 4 {
		t.Fatalf("expected aggregation plus separate namespaces, got %d", len(got))
	}
	hashes := make(map[string]bool)
	for _, local := range got {
		if hashes[local.RootHash] {
			t.Fatal("identity namespace collision")
		}
		hashes[local.RootHash] = true

	}
}

func TestWindowsOddImageDoesNotBorrowServiceRoot(t *testing.T) {
	root := t.TempDir()
	table := []windowsProcess{
		{pid: 10, image: runnerServiceImage, created: 10},
		{pid: 11, ppid: 10, image: "Runner.Listener.exe", imageRead: true, created: 20},
	}
	scan := matchWindowsRunners(table, []windowsRunnerService{{name: "actions.runner.acme-web.build", root: root, pid: 10, queriedAt: 15}})
	got := snapshot(root, config.Config{}, scan.Processes, func(string) []string { return nil })
	if scan.Incomplete || len(got) != 2 {
		t.Fatalf("bad scan: %+v", scan)
	}
	for _, r := range got {
		if r.Root == root && r.Listener {
			t.Fatal("odd image borrowed the service root")
		}
		if !KnownRoot(r.Root) && (!r.Listener || len(r.Exposed) != 1) {
			t.Fatal("odd image not flagged")
		}
	}
}

func TestWindowsFlaggedServiceSnapshotIdentity(t *testing.T) {
	var previous string
	for _, state := range []windowsRunnerService{
		{name: "actions.runner.acme-web.odd"},
		{name: "ACTIONS.RUNNER.acme-web.odd", pid: 30},
		{name: "actions.runner.acme-web.odd", active: true},
		{name: "actions.runner.acme-web.odd", restricted: true},
	} {
		scan := matchWindowsRunners(nil, []windowsRunnerService{state})
		got := snapshot(t.TempDir(), config.Config{}, scan.Processes, nil)
		if len(got) != 1 {
			t.Fatalf("got %+v", got)
		}
		r := got[0]
		if previous != "" && previous != r.RootHash {
			t.Fatal("state changed identity")
		}
		previous = r.RootHash
		data, err := json.Marshal(r.RunnerState)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]any
		if err := json.Unmarshal(data, &fields); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"identity_source": "service", "service_scope_hint": "acme-web", "root_hash": r.RootHash, "name": "odd", "listener": state.pid != 0 || state.active || state.restricted, "busy": false, "managed": false, "exposed": []any{"unknown"}}
		if !reflect.DeepEqual(fields, want) {
			t.Fatalf("wire snapshot %s, want %+v", data, want)
		}
	}
}

func TestWindowsUnknownMarkersAndEvidence(t *testing.T) {
	scan := matchWindowsRunners([]windowsProcess{{pid: 10, image: "Runner.Listener.exe", created: 100}, {pid: 11, ppid: 10, image: "Runner.Worker.exe", created: 200}}, nil)
	if len(scan.Processes) != 2 {
		t.Fatal("lost sightings")
	}
	for _, p := range scan.Processes {
		if KnownRoot(p.Root) || !strings.ContainsRune(p.Root, 0) || physicalRoot(p.Root) != p.Root || resolveRoot(p.Root) != p.Root {
			t.Fatal("marker resolved as a path")
		}
	}
	p := scan.Processes[0]
	if p.PID != 10 || p.created != 100 || !p.imageUnreadable {
		t.Fatal("lost teardown evidence")
	}
	got := Snapshot(t.TempDir(), config.Config{}, scan.Processes)
	if len(got) != 1 || !got[0].Busy {
		t.Fatal("worker lost unknown identity")
	}
	var out bytes.Buffer
	printTable(&out, got, nil)
	if !strings.Contains(out.String(), "observed (flagged)") || !strings.Contains(out.String(), "(unknown root)") || strings.ContainsRune(out.String(), 0) {
		t.Fatalf("bad list: %s", out.String())
	}
}

func TestWindowsQueryErrorLogging(t *testing.T) {
	var out bytes.Buffer
	old := log.Writer()
	log.SetOutput(&out)
	defer log.SetOutput(old)
	runnerServiceQueryErrors = sync.Map{}
	for _, code := range []syscall.Errno{5, 5, 87, 87} {
		logRunnerServiceQueryError(fmt.Errorf("private service path: %w", code))
	}
	if strings.Count(out.String(), "error code 5") != 1 || strings.Count(out.String(), "error code 87") != 1 || strings.Contains(out.String(), "private") {
		t.Fatalf("unsafe or duplicate diagnostic: %s", out.String())
	}
}

func TestWindowsDuplicateServicePIDCannotIdentifyListener(t *testing.T) {
	root := t.TempDir()
	scan := matchWindowsRunners([]windowsProcess{{pid: 10, image: runnerServiceImage, created: 10}, {pid: 11, ppid: 10, image: "Runner.Listener.exe", created: 20}}, []windowsRunnerService{
		{name: "actions.runner.acme-web.a", root: root, pid: 10, queriedAt: 15},
		{name: "actions.runner.acme-web.b", root: root, pid: 10, queriedAt: 15},
	})
	if scan.Incomplete {
		t.Fatal("duplicate PID made scan incomplete")
	}
	var hosts, listeners int
	for _, p := range scan.Processes {
		if !p.registration && KnownRoot(p.Root) {
			t.Fatal("ambiguous service PID conferred a root")
		}
		if p.unknownKey == "service-hosts" {
			hosts++
		}
		if p.unknownKey == "listeners" {
			listeners++
		}
	}
	if hosts != 1 || listeners != 1 {
		t.Fatal("ambiguous sightings were not flagged")
	}
}

func TestWindowsRootlessServiceAssociation(t *testing.T) {
	service := windowsRunnerService{name: "actions.runner.acme-web.odd", pid: 30, queriedAt: 100}
	host := windowsProcess{pid: 30, image: runnerServiceImage, created: 30}
	child := windowsProcess{pid: 31, ppid: 30, image: "Runner.Listener.exe", created: 40}
	for _, tc := range []struct {
		name     string
		services []windowsRunnerService
		table    []windowsProcess
		count    int
	}{
		{"stopped", []windowsRunnerService{{name: service.name}}, nil, 1},
		{"verified host", []windowsRunnerService{service}, []windowsProcess{host}, 1},
		{"unreadable child", []windowsRunnerService{service}, []windowsProcess{host, child}, 1},
		{"wrong PID", []windowsRunnerService{service}, []windowsProcess{{pid: 32, image: runnerServiceImage, created: 30}}, 2},
		{"reused PID", []windowsRunnerService{service}, []windowsProcess{{pid: 30, image: runnerServiceImage, created: 101}}, 2},
		{"two services", []windowsRunnerService{service, {name: "actions.runner.acme-web.other", pid: 50, queriedAt: 100}}, []windowsProcess{host, child, {pid: 50, image: runnerServiceImage, created: 20}, {pid: 51, ppid: 50, image: "Runner.Listener.exe", created: 40}}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scan := matchWindowsRunners(tc.table, tc.services)
			got := Snapshot(t.TempDir(), config.Config{}, scan.Processes)
			if scan.Incomplete || len(got) != tc.count {
				t.Fatalf("expected %d rows on complete scan, got %+v", tc.count, got)
			}
			if tc.count == 1 && (got[0].Name != "odd" || len(got[0].Exposed) != 1) {
				t.Fatal("lost flagged service identity")
			}
			if tc.name == "unreadable child" && !got[0].Listener {
				t.Fatal("child not attributed")
			}
		})
	}
}
