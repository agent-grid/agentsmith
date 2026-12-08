package agent

import (
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/runner"
)

func TestRunnerForWireSendsServiceIdentityExactlyOrNotAtAll(t *testing.T) {
	service := func(name, hint string) runner.Local {
		return runner.Local{RunnerState: api.RunnerState{RootHash: "aaaaaaaaaaaa", Name: name,
			IdentitySource: api.RunnerIdentityService, ServiceScopeHint: hint}}
	}
	exact := strings.Repeat("界", 85) // 255 bytes
	if got := runnerForWire(service(exact, "Acme-App-Web")); got.Name != exact ||
		got.IdentitySource != api.RunnerIdentityService || got.ServiceScopeHint != "Acme-App-Web" {
		t.Fatalf("a service identity within the limit changed: %+v", got)
	}
	for _, r := range []runner.Local{
		service(exact+"界", "Acme-App-Web"),
		service("build-1", strings.Repeat("a", 257)),
		service("build-\xff", "Acme-App-Web"),
	} {
		got := runnerForWire(r)
		if got.Name != "" || got.IdentitySource != "" || got.ServiceScopeHint != "" || got.RootHash != r.RootHash {
			t.Fatalf("an unsendable service identity was not dropped: %+v", got)
		}
	}
	config := runner.Local{RunnerState: api.RunnerState{RootHash: "bbbbbbbbbbbb", Name: strings.Repeat("n", 300),
		IdentitySource: api.RunnerIdentityConfig}}
	if got := runnerForWire(config); len(got.Name) != 256 || got.IdentitySource != api.RunnerIdentityConfig {
		t.Fatalf("a configured name is cut to 256 bytes: %d %q", len(got.Name), got.IdentitySource)
	}
}
