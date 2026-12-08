package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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
			if !scan.Incomplete || Visible(scan, nil, nil) {
				t.Error("unmatched runner processes should report limited visibility")
			}
			if len(scan.Processes) != len(services) {
				t.Fatal("unverified trees should contribute only their SCM registrations")
			}
			for _, p := range scan.Processes {
				if p.PID != 0 || !p.registration {
					t.Error("unverified process was attributed to a service")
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
	if len(got) != 1 || got[0].Root != root || !got[0].Listener || !got[0].Busy || got[0].Name != "" || got[0].Managed {
		t.Fatal("the known image path should report an unnamed observed runner")
	}
	if Visible(scan, nil, nil) {
		t.Error("a denied service query should limit visibility")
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
