package runner

import (
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/api"
)

func TestRejectUnsafeLabels(t *testing.T) {
	for _, label := range []string{"-help", "two words", "qa\tci", "qa\u00a0ci", "qa,ci", "ci.fast", "_test", "Overflow-CI",
		"release-mac", "signer", "deploy-1", "publish", "self-hosted", "linux", "ARM64", "macos", "x64"} {
		spec := api.RunnerSpec{Repo: "acme/web", Labels: []string{label}}
		if err := validateLabels(spec); err == nil {
			t.Errorf("provisioning accepted label %q", label)
		}
		if !strings.Contains(label, ",") {
			if err := Main([]string{"add", "--repo", "acme/web", "--labels", label}); err == nil || !strings.Contains(err.Error(), "label") {
				t.Errorf("CLI accepted label %q: %v", label, err)
			}
		}
	}
	if err := validateLabels(api.RunnerSpec{Labels: []string{"overflow-ci", "spare-ci"}}); err == nil {
		t.Error("accepted two extra labels")
	}
	if err := validateLabels(api.RunnerSpec{NoDefaultLabels: true, Labels: []string{"as-gpu"}}); err == nil {
		t.Error("accepted --no-default-labels without a role")
	}
	labels := splitLabels(" as-gpu, overflow-ci, agentsmith ")
	if strings.Join(labels, ",") != "as-gpu,overflow-ci,agentsmith" {
		t.Fatal("CLI did not trim each label")
	}
	if err := validateLabels(api.RunnerSpec{Labels: labels}); err != nil {
		t.Fatal(err)
	}
}
