package store

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agent-grid/agentsmith/internal/api"
)

// lostJobMigration adds the machine to dropped_runners.
const lostJobMigration = 47

// Runners dropped before the migration are on no machine.
func TestDroppedRunnersMachineMigration(t *testing.T) {
	if len(migrations) < lostJobMigration || !strings.Contains(migrations[lostJobMigration-1], "ALTER TABLE dropped_runners ADD COLUMN machine_id ") {
		t.Fatalf("the machine of dropped_runners must be migration v%d, among %d", lostJobMigration, len(migrations))
	}
	all := migrations
	defer func() { migrations = all }()
	path := filepath.Join(t.TempDir(), "old.db")
	migrations = all[:lostJobMigration-1]
	old, err := Open(path)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.DB.Exec(`INSERT INTO dropped_runners VALUES ('build-1-a', 'acme/web', 101, 5)`); err != nil {
		t.Fatal(err)
	}
	old.Close()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var machine string
	var at int64
	if err := s.DB.QueryRow(`SELECT machine_id, dropped_at FROM dropped_runners`).Scan(&machine, &at); err != nil || machine != "" || at != 5 {
		t.Fatalf("machine %q at %d, %v", machine, at, err)
	}
}

// A job that came in after its machine was removed is the stop's only when
// nothing else can have run it. m_1 stops at 0 (decided), 60 (last look at
// GitHub) and 120 (off); the job began at 70.
func TestLostJobOfADroppedRunner(t *testing.T) {
	const later = 2 * 60 * 60
	for _, c := range []struct {
		name string
		then string // what a machine reports: name#id and scope ("?": none), "none" or "removed"; "job": its machine or #id, "synced": the machine it is found to be on; "@n": the time
		want string
	}{
		{"removed", "m_1 a#101 acme/web; @130 m_1 removed", "acme/web#7"},
		{"removed hours later", "m_1 a#101 acme/web; @7000 m_1 removed", "acme/web#7"},
		{"removed while the stop was on its way", "m_1 a#101 acme/web; @10 m_1 removed", "acme/web#7"},
		{"an organization's runner", "m_1 a#101 Acme; @130 m_1 removed", "acme/web#7"},
		{"another repository's", "m_1 a#101 acme/api; @130 m_1 removed", ""},
		{"another organization's", "m_1 a#101 other; @130 m_1 removed", ""},
		{"no id was reported", "m_1 a#0 acme/web; @130 m_1 removed", ""},
		{"another id", "m_1 a#102 acme/web; @130 m_1 removed", ""},
		{"another name", "m_1 b#101 acme/web; @130 m_1 removed", ""},
		{"dropped before the stop was decided", "@-50 m_1 a#101 acme/web; @-10 m_1 b#102 acme/web; @130 m_1 removed", ""},
		{"gone and back on the same machine", "@-50 m_1 a#101 acme/web; @-40 m_1 none; @-30 m_1 a#101 acme/web; @130 m_1 removed", "acme/web#7"},
		{"back on the same machine after the stop", "m_1 a#101 acme/web; @130 m_1 none; @140 m_1 a#101 acme/web", "acme/web#7"},
		{"its id was known only later", "@-50 m_1 a#0 acme/web; @-40 m_1 none; @-30 m_1 a#101 acme/web; @130 m_1 removed", "acme/web#7"},
		{"on another machine since", "m_1 a#101 acme/web; @130 m_1 removed; @140 m_2 a#101 acme/web", ""},
		{"on another machine since, without an id", "m_1 a#101 acme/web; @130 m_1 removed; @140 m_2 a#0 acme/web", ""},
		{"another machine's by name alone", "m_1 a#101 acme/web; @130 m_1 removed; @140 m_2 a#105 acme/web", "acme/web#7"},
		{"another machine had it before", "@-50 m_2 a#101 acme/web; @-40 m_2 none; @-30 m_1 a#101 acme/web; @130 m_1 removed", ""},
		{"another machine had it under its owner", "@-50 m_2 a#101 acme; @-40 m_2 none; @-30 m_1 a#101 acme/web; @130 m_1 removed", ""},
		{"another machine has one of another owner", "m_1 a#101 acme/web; @130 m_1 removed; @140 m_2 a#101 other/web", "acme/web#7"},
		{"dropped in the second of the decision", "m_1 a#101 acme/web; @0 m_1 removed", "acme/web#7"},
		{"the job is another machine's", "m_1 a#101 acme/web; @130 m_1 removed; job m_2", ""},
		{"the job has no id, nor had the runner", "m_1 a#0 acme/web; @130 m_1 removed; job #0", ""},
		{"another machine had it before, without an id", "@-50 m_2 a#0 acme/web; @-40 m_2 none; @-30 m_1 a#101 acme/web; @130 m_1 removed", ""},
		{"another machine had it since", "m_1 a#101 acme/web; @130 m_1 removed; @140 m_2 a#101 acme/web; @150 m_2 none", ""},
		{"another machine has one, scope unknown", "m_1 a#101 acme/web; @130 m_1 removed; @140 m_2 a#101 ?", ""},
		{"another machine had one, scope unknown", "m_1 a#101 acme/web; @130 m_1 removed; @140 m_2 a#101 ?; @150 m_2 none", ""},
		{"another machine has one, name unknown", "m_1 a#101 acme/web; @130 m_1 removed; @140 m_2 #101 acme/web", ""},
		{"another machine had one, name unknown", "m_1 a#101 acme/web; @130 m_1 removed; @140 m_2 #101 acme/web; @150 m_2 none", ""},
		{"another machine has one, only its name known", "m_1 a#101 acme/web; @130 m_1 removed; @140 m_2 a#0 ?", ""},
		{"another machine has one, scope flattened", "m_1 a#101 acme/web; @130 m_1 removed; @140 m_2 a#101 Acme-web", ""},
		{"another machine has another one, name unknown", "m_1 a#101 acme/web; @130 m_1 removed; @140 m_2 #105 acme/web", "acme/web#7"},
		{"another machine has another one, scope unknown", "m_1 a#101 acme/web; @130 m_1 removed; @140 m_2 a#105 ?", "acme/web#7"},
		{"still there", "m_1 A#101 acme/web", "acme/web#7"},
		{"still there, tied to the job", "m_1 b#102 acme/web; job m_1", "acme/web#7"},
		{"still there, no id was reported", "m_1 a#0 acme/web", "acme/web#7"},
		{"still there, the job has no id", "m_1 a#101 acme/web; job #0", "acme/web#7"},
		{"still there, another id", "m_1 a#102 acme/web", ""},
		{"still there, another repository's", "m_1 a#0 acme/api", ""},
		{"still there, another machine reports the same id", "m_1 a#101 acme/web; m_2 a#101 acme/web", ""},
		{"still there, no ids, another machine's is its owner's", "m_1 a#0 acme/web; m_2 a#0 acme", ""},
		{"still there, no ids, another machine's is the repository's", "m_1 a#0 acme; m_2 a#0 acme/web", ""},
		{"still there, another machine has one, scope unknown", "m_1 a#101 acme/web; m_2 a#101 ?", ""},
		{"still there, another machine has one, name unknown", "m_1 a#101 acme/web; m_2 #101 acme/web", ""},
		{"still there, another machine with the same id was removed", "m_1 a#101 acme/web; m_2 a#101 acme/web; @130 m_2 removed", ""},
		{"still there, the job has no id, another machine has one of its name", "m_1 a#101 acme; m_2 a#105 acme/web; job #0", ""},
		{"still there, another machine has another id", "m_1 a#101 acme/web; m_2 a#105 acme/web", "acme/web#7"},
		{"still there, tied to the job, another machine reports the same id", "m_1 a#101 acme/web; m_2 a#101 acme/web; job m_1", "acme/web#7"},
		{"tied by the name alone", "m_1 a#0 acme/web; job synced m_1", "acme/web#7"},
		{"tied by the name alone, another machine had it", "m_1 a#0 acme/web; m_2 a#101 acme/web; @130 m_2 removed; job synced m_1", ""},
		{"tied by its owner's name alone, another machine had it", "m_1 a#0 acme; m_2 a#101 acme/web; @130 m_2 removed; job synced m_1", ""},
		{"tied by the name alone, another machine has it, scope flattened", "m_1 a#0 acme/web; m_2 a#101 acme-web; job synced m_1", ""},
		{"tied by the id, another machine has one without an id", "m_1 a#101 acme/web; m_2 a#0 acme/web; job synced m_1", "acme/web#7"},
		{"tied by the id, another machine reports it too, scope unknown", "m_1 a#101 acme/web; m_2 a#101 ?; job synced m_1", "acme/web#7"}, // a limit (SPEC.md §3.10)
		{"tied by the id, then removed", "m_1 a#101 acme/web; m_2 a#0 acme/web; job synced m_1; @130 m_1 removed", "acme/web#7"},
		{"tied, but dropped before the stop was decided", "@-50 m_1 a#101 acme/web; @-40 m_1 none; m_2 a#0 acme/web; job m_1", ""},
		{"tied, but its id is another repository's", "m_1 a#101 acme/api; m_2 a#101 acme/web; job m_1", ""},
		{"tied, but its id is another name's", "m_1 b#101 acme/web; m_2 a#101 acme/web; job m_1", ""},
		{"still there, the job is another machine's", "m_1 a#101 acme/web; @70 m_2 a#205 acme/web; job m_2", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, err := Open(filepath.Join(t.TempDir(), "test.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			at := func(n int) time.Time { return time.Unix(1_800_000_000+int64(n), 0) }
			s.Clock = func() time.Time { return at(later) }
			if _, err := s.DB.Exec(`INSERT INTO machines (id, display_name, os, token_hash, created_at) VALUES ('m_1', 'build-1', 'linux', 'x', 1), ('m_2', 'build-2', 'linux', 'y', 1);
				INSERT INTO scaler_actions (at, machine_id, action, kind, tried_at, ended_at, ended) VALUES (?1, 'm_1', 'stop', 'auto', ?1 + 60, ?1 + 120, 'off');
				INSERT INTO jobs (id, run_id, repo, name, status, created_at, started_at, runner_id, runner_name) VALUES (7, 1, 'acme/web', 'build', 'in_progress', ?1, ?1 + 70, 101, 'a')`, at(0).Unix()); err != nil {
				t.Fatal(err)
			}
			now, tied := -100, ""
			for _, step := range strings.Split(c.then, "; ") {
				f := strings.Fields(step)
				if n, ok := strings.CutPrefix(f[0], "@"); ok {
					d, err := time.ParseDuration(n + "s")
					if err != nil {
						t.Fatal(err)
					}
					now, f = int(d/time.Second), f[1:]
				}
				if f[0] == "job" {
					if f[1] == "synced" {
						tied = f[2]
						if err := attributeJobs(t.Context(), s.DB, "run_id=?", 1, at(now)); err != nil {
							t.Fatal(err)
						}
						continue
					}
					set, to := "machine_id", f[1]
					if id, ok := strings.CutPrefix(to, "#"); ok {
						set, to = "runner_id", id
					} else {
						tied = to
					}
					if _, err := s.DB.Exec(`UPDATE jobs SET `+set+` = ?`, to); err != nil {
						t.Fatal(err)
					}
					continue
				}
				if f[1] == "removed" {
					if err := s.RevokeMachine(t.Context(), f[0], at(now)); err != nil {
						t.Fatal(err)
					}
					continue
				}
				hb := api.Heartbeat{SentAt: at(now), Host: api.Host{OS: "linux"}, RunnersOK: true}
				if name, id, ok := strings.Cut(f[1], "#"); ok {
					r := api.RunnerState{RootHash: "a00000000001", Name: name, Scope: strings.TrimPrefix(f[2], "?"), Listener: true}
					if id != "0" {
						r.GitHubRunnerID = map[string]int64{"101": 101, "102": 102, "105": 105, "205": 205}[id]
					}
					hb.Runners = append(hb.Runners, r)
				}
				if _, err := s.ApplyHeartbeat(t.Context(), f[0], at(now), hb); err != nil {
					t.Fatal(err)
				}
			}
			// The clean-up keeps them for as long as a lost job is looked for.
			if _, err := s.Janitor(t.Context(), at(120).Add(ScalerLostWindow)); err != nil {
				t.Fatal(err)
			}
			if _, err := s.MarkScalerLostJobs(t.Context(), at(120).Add(ScalerLostWindow)); err != nil {
				t.Fatal(err)
			}
			var got, machine string
			if err := s.DB.QueryRow(`SELECT lost_job, (SELECT COALESCE(machine_id, '') FROM jobs) FROM scaler_actions`).Scan(&got, &machine); err != nil || got != c.want || machine != tied {
				t.Errorf("lost job %q, want %q (its machine %q, %v)", got, c.want, machine, err)
			}
		})
	}
}
