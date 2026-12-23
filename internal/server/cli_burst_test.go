package server

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/burst"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/store"
)

func TestBurstCredentialCLI(t *testing.T) {
	for name, key := range map[string]string{"azure": store.SecretBurstAzure, "github": store.SecretBurstGitHub} {
		t.Run(name, func(t *testing.T) {
			dir := initForTest(t)
			secret := func() string {
				t.Helper()
				st, err := openStore(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer st.Close()
				v, _, err := st.GetSecret(t.Context(), key)
				if err != nil {
					t.Fatal(err)
				}
				rows, err := st.AuditLog(t.Context(), "")
				if err != nil || strings.Contains(fmt.Sprint(rows), "TESTTOKEN") {
					t.Fatalf("audit rows: %v, %v", rows, err)
				}
				return v
			}
			// audited fails unless exactly these credential rows exist.
			audited := func(want ...string) {
				t.Helper()
				st, err := openStore(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer st.Close()
				rows, err := st.AuditLog(t.Context(), "")
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, r := range rows {
					if !strings.HasPrefix(r.Action, "burst_") {
						continue
					}
					got = append(got, r.Action)
					if r.Actor != store.ActorCLI || r.MachineID != "" || r.Detail != `{"credential":"`+key+`"}` {
						t.Errorf("audit row %+v", r)
					}
				}
				slices.Sort(got)
				slices.Sort(want)
				if !slices.Equal(got, want) {
					t.Errorf("audit rows %v, want %v", got, want)
				}
			}
			const set, cleared = store.AuditBurstCredentialSet, store.AuditBurstCredentialClear
			exec := func(sql string) {
				t.Helper()
				st, err := openStore(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer st.Close()
				if _, err := st.DB.Exec(sql); err != nil {
					t.Fatal(err)
				}
			}
			// run returns the error and fails when any output repeats a value.
			run := func(verb, stdin string) error {
				t.Helper()
				c := newTestCLI(stdin)
				err := c.main([]string{"burst", verb, name, "--data-dir", dir})
				if all := c.out.String() + c.errOut.String() + fmt.Sprintf("%v %+v", err, err); strings.Contains(all, "TESTTOKEN") {
					t.Fatalf("%s printed the credential: %s", verb, all)
				}
				return err
			}

			if err := run("clear-credential", ""); err != nil {
				t.Fatalf("clear with none stored: %v", err)
			}
			audited()
			for _, v := range []string{"TESTTOKEN-1", "TESTTOKEN~2._"} {
				if err := run("set-credential", " "+v+"\r\n"); err != nil || secret() != v {
					t.Fatalf("set: %v", err)
				}
			}
			audited(set, set)
			const kept = "TESTTOKEN~2._"
			for what, in := range map[string]string{
				"empty": "", "blank": " \n", "too long": strings.Repeat("TESTTOKEN", 60), "over the read limit": strings.Repeat("TESTTOKEN", 600),
				"two lines": "TESTTOKEN\nTESTTOKEN", "carriage return": "TESTTOKEN\rTESTTOKEN", "a space": "TESTTOKEN x", "not ASCII": "TESTTOKENé", "a NUL": "TESTTOKEN\x00x",
			} {
				if err := run("set-credential", in); cliutil.Code(err) != cliutil.Usage {
					t.Errorf("%s: %v", what, err)
				}
				if secret() != kept {
					t.Fatalf("%s replaced the stored one", what)
				}
			}
			c := newTestCLI("TESTTOKEN")
			c.stdinTTY = func() bool { return true }
			if err := c.main([]string{"burst", "set-credential", name, "--data-dir", dir}); cliutil.Code(err) != cliutil.Usage {
				t.Errorf("a terminal: %v", err)
			}

			audited(set, set) // a refused one adds none

			// Clearing waits for the VMs; replacing does not.
			exec(`INSERT INTO burst_vms (id, name, org, repo, labels_json, runner_group, state, state_at, created_at, expires_at) VALUES ('a', 'asb-a', 'acme', '', 'null', '', 'planned', 0, 0, 0)`)
			for _, state := range []burst.State{burst.Planned, burst.Creating, burst.Booting, burst.Idle, burst.Busy, burst.Deleting} {
				exec(`UPDATE burst_vms SET state = '` + string(state) + `'`)
				if err := run("clear-credential", ""); err == nil || secret() != kept {
					t.Errorf("cleared with a VM %s: %v", state, err)
				}
			}
			if err := run("set-credential", kept); err != nil {
				t.Errorf("replacing with a VM: %v", err)
			}
			audited(set, set, set) // also for the same value
			exec(`UPDATE burst_vms SET state = 'deleted'`)
			exec(`ALTER TABLE burst_vms RENAME TO hidden`)
			if err := run("clear-credential", ""); err == nil || secret() != kept {
				t.Errorf("cleared with rows that can't be read: %v", err)
			}
			exec(`ALTER TABLE hidden RENAME TO burst_vms`)
			if err := run("clear-credential", ""); err != nil || secret() != "" {
				t.Errorf("clear: %v", err)
			}
			audited(set, set, set, cleared)
		})
	}
	for _, args := range [][]string{nil, {"set-credential"}, {"clear-credential"}, {"clear-credential", "aws"}, {"clear-credential", "azure", "github"}} {
		if err := newTestCLI("").main(append([]string{"burst"}, args...)); cliutil.Code(err) != cliutil.Usage {
			t.Errorf("%v: %v", args, err)
		}
	}
}
