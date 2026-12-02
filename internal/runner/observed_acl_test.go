package runner

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/agent-grid/agentsmith/internal/agent/config"
)

func TestObservedRunnerExposureTargets(t *testing.T) {
	const agentSID = "S-1-5-21-1-2-3-1001"
	root := t.TempDir()
	targets := []string{".runner", ".credentials", ".credentials_rsaparams", ".Credentials_RSA", "bin", "bin.2.1", "_work", ""}
	listed := []string{".Credentials_RSA", "bin.2.1", ".env", "unrelated"}
	for _, target := range targets {
		for _, sid := range append(broadRunnerSIDs[:], agentSID) {
			want := runnerACLWrite
			if target == ".Credentials_RSA" || target == ".credentials" || target == ".credentials_rsaparams" {
				want = runnerACLRead
			}
			visited := map[string]bool{}
			exposed := observedRunnerExposed(root, agentSID,
				func(string) []string { return listed },
				func(path string) (runnerACL, error) {
					visited[path] = true
					if path == filepath.Join(root, target) {
						return runnerACL{entries: []runnerACE{{sid: sid, access: want}}}, nil
					}
					return runnerACL{}, os.ErrPermission
				},
			)
			if !exposed || len(visited) != len(targets) {
				t.Errorf("target %q should be flagged and every relevant ACL inspected", target)
			}
			if visited[filepath.Join(root, ".env")] || visited[filepath.Join(root, "unrelated")] {
				t.Error("unrelated files should be left alone")
			}
		}
	}
}

func TestObservedRunnerACLGrants(t *testing.T) {
	const users = "S-1-5-32-545"
	const admin = "S-1-5-32-544"
	const writeData runnerACLAccess = 0x2
	const writeAttrib runnerACLAccess = 0x100
	for _, tt := range []struct {
		name string
		acl  runnerACL
		want bool
	}{
		{"null DACL", runnerACL{unrestricted: true}, true},
		{"read-only on non-credential target", runnerACL{entries: []runnerACE{{users, runnerACLRead, false}}}, false},
		{"admins only", runnerACL{entries: []runnerACE{{admin, runnerACLWrite, false}}}, false},
		{"denied write", runnerACL{entries: []runnerACE{{users, writeData, true}, {users, writeData, false}}}, false},
		{"everyone denied", runnerACL{entries: []runnerACE{{everyoneSID, writeData, true}, {users, writeData, false}}}, false},
		{"denied one write right and granted another", runnerACL{entries: []runnerACE{{users, writeAttrib, true}, {users, writeData, false}}}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.acl.exposes(runnerACLWrite, "") != tt.want {
				t.Fatalf("exposure should be %v", tt.want)
			}
		})
	}
}

func TestObservedACLSnapshotDoesNotReadRunnerIdentity(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".runner"), []byte(`{"agentId":99,"agentName":"must-not-read"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := errors.New("unreadable")
	local := snapshot(root, config.Config{}, []Process{
		{Root: root, registration: true, serviceName: "actions.runner.acme-web.from-service"},
		{PID: 11, Root: root},
	}, func(dir string) bool {
		return observedRunnerExposed(dir, "", func(string) []string { return nil }, func(path string) (runnerACL, error) {
			if path == dir {
				return runnerACL{unrestricted: true}, nil
			}
			return runnerACL{}, missing
		})
	})
	if len(local) != 1 || local[0].Name != "from-service" || local[0].GitHubRunnerID != 0 ||
		!local[0].ObservedRunnerExposed || len(local[0].RootHash) != 12 {
		t.Fatal("snapshot should keep the service identity and add the ACL warning")
	}
}
