//go:build !windows

package runner

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/agent/config"
	"github.com/agent-grid/agentsmith/internal/api"
	"github.com/agent-grid/agentsmith/internal/cliutil"
	"github.com/agent-grid/agentsmith/internal/runnername"
	"github.com/agent-grid/agentsmith/internal/scaler"
)

// argsScript is a stand-in for config.sh that writes down its arguments.
const argsScript = "#!/bin/sh\nprintf '%s\\n' \"$@\" > args\n: > .runner\n"

// addWith installs count runners as `runner add` does once the archive is
// there, and returns what it printed and config.sh's arguments by runner.
func addWith(t *testing.T, home string, spec api.RunnerSpec, count int) (string, []api.AddedRunner, [][]string) {
	t.Helper()
	archive, _ := makeArchive(t, []archiveEntry{{tar.TypeReg, "config.sh", argsScript, 0700}})
	var out bytes.Buffer
	added, err := installAll(t.Context(), home, archive, "1.2.3", spec, nil, count, "linux-x64", "TEST_REGISTRATION_TOKEN", &out)
	if err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	var args [][]string
	for _, a := range added {
		data, err := os.ReadFile(filepath.Join(ManagedRoot(home, a.Name), "args"))
		if err != nil {
			t.Fatal(err)
		}
		args = append(args, strings.Split(strings.TrimSpace(string(data)), "\n"))
	}
	return out.String(), added, args
}

// `runner add --no-default-labels` hands the option to config.sh, with the
// labels it was given and no others, and the saved record says so.
func TestAddWithoutDefaultLabels(t *testing.T) {
	home, _ := capHome(t)
	labels := []string{"size-s", "as-gpu"}
	out, added, args := addWith(t, home, api.RunnerSpec{Repo: "acme/web", Labels: labels, NoDefaultLabels: true}, 2)
	if len(added) != 2 {
		t.Fatalf("added %+v", added)
	}
	for i, got := range args {
		want := []string{"--unattended", "--url", "https://github.com/acme/web", "--name", added[i].Name, "--work", "_work", "--no-default-labels", "--labels", "size-s,as-gpu"}
		if !slices.Equal(got, want) {
			t.Errorf("config.sh arguments %q\nwant %q", got, want)
		}
		if !slices.Equal(added[i].Labels, labels) || !added[i].NoDefaultLabels {
			t.Errorf("added %+v", added[i])
		}
	}
	cfg, err := config.Load(home)
	if err != nil || len(cfg.Managed) != 2 {
		t.Fatalf("%+v, %v", cfg.Managed, err)
	}
	for _, m := range cfg.Managed {
		if !m.NoDefaultLabels || !slices.Equal(m.Labels, labels) {
			t.Errorf("record %+v", m)
		}
	}
	// It says once which labels they have and which jobs that leaves.
	if strings.Count(out, "size-s, as-gpu") != 1 || strings.Count(out, "self-hosted") != 1 {
		t.Errorf("printed:\n%s", out)
	}
}

// Without the option not a single argument, record or line is different.
func TestAddKeepsDefaultLabels(t *testing.T) {
	home, _ := capHome(t)
	out, _, args := addWith(t, home, api.RunnerSpec{Repo: "acme/web", Labels: []string{"size-s"}}, 1)
	want := []string{"--unattended", "--url", "https://github.com/acme/web", "--name", "linux-x64-1", "--work", "_work", "--labels", "size-s"}
	if len(args) != 1 || !slices.Equal(args[0], want) {
		t.Errorf("config.sh arguments %q", args)
	}
	if out != "Managed runner added: linux-x64-1\n" {
		t.Errorf("printed %q", out)
	}
	data, err := os.ReadFile(filepath.Join(home, "agent.json"))
	if err != nil || bytes.Contains(data, []byte("no_default_labels")) {
		t.Errorf("agent.json: %s, %v", data, err)
	}
}

// Without the defaults the role has to be named: no silent ci. Every other
// label rule holds as before.
func TestNoDefaultLabelsNeedsARole(t *testing.T) {
	for _, labels := range [][]string{nil, {"as-gpu"}, {runnername.Legacy}, {"size-s", "size-m"}, {"release-mac"}, {"self-hosted"}, {"size-s", "linux"}, {scaler.StopHoldLabel}, {"size-s", scaler.StopHoldLabel}} {
		if err := validateLabels(api.RunnerSpec{Repo: "acme/web", Labels: labels, NoDefaultLabels: true}); err == nil {
			t.Errorf("accepted %q", labels)
		}
	}
	for _, args := range [][]string{{}, {"--labels", "as-gpu"}} {
		err := Main(append([]string{"add", "--repo", "acme/web", "--no-default-labels"}, args...))
		if err == nil || !strings.Contains(err.Error(), "--labels size-s") || cliutil.Code(err) != cliutil.Usage {
			t.Errorf("%q: %v", args, err)
		}
	}
	if err := validateLabels(api.RunnerSpec{Repo: "acme/web", Labels: []string{"size-s", "as-gpu"}, NoDefaultLabels: true}); err != nil {
		t.Error(err)
	}
}

// One of GitHub's own labels is refused either way, but only without the option
// does every runner have it already.
func TestGitHubLabelAsRole(t *testing.T) {
	for _, l := range []string{"self-hosted", "Linux", "x64"} {
		for _, labels := range [][]string{{l}, {"size-s", l}} {
			err := validateLabels(api.RunnerSpec{Repo: "acme/web", Labels: labels, NoDefaultLabels: true})
			want := `"` + l + `" is one of GitHub's default labels, which --no-default-labels leaves out; pick a role label such as size-s`
			if err == nil || err.Error() != want {
				t.Errorf("%q with the option: %v", labels, err)
			}
		}
	}
	err := validateLabels(api.RunnerSpec{Repo: "acme/web", Labels: []string{"self-hosted"}})
	if err == nil || !strings.Contains(err.Error(), `"self-hosted" is one of GitHub's default labels, which every runner already has`) || strings.Contains(err.Error(), "--no-default-labels") {
		t.Errorf("without the option: %v", err)
	}
}

// stop-hold belongs to the hold before a stop: no new runner may have it.
func TestStopHoldIsNoRole(t *testing.T) {
	if err := validateLabels(api.RunnerSpec{Repo: "acme/web", Labels: []string{scaler.StopHoldLabel}}); err == nil {
		t.Error("accepted the hold label as a role")
	}
}

// Add is what join tokens (and orders, which can't carry the option) use: it
// refuses the option, whatever the labels, and says where it works.
func TestJoinRefusesNoDefaultLabels(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("Add refuses to run as root before it looks at the labels")
	}
	home := filepath.Join(t.TempDir(), "agent")
	_, err := Add(t.Context(), home, api.RunnerSpec{Repo: "acme/web", Labels: []string{"size-s"}, NoDefaultLabels: true}, nil, "TEST_REGISTRATION_TOKEN", "", io.Discard)
	if err == nil || !strings.Contains(err.Error(), runnername.NoDefaultLabelsRefused) {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Error("something was created")
	}
}

// `runner list` shows the labels GitHub knows: with the defaults of this
// machine for a runner that has them, without for one that has not.
func TestListShowsRealLabels(t *testing.T) {
	home, _ := capHome(t)
	cfg := config.Config{Managed: []config.Managed{
		{Name: "linux-x64-1", Repo: "acme/web", Labels: []string{"size-m"}},
		{Name: "linux-x64-2", Repo: "acme/web", Labels: []string{"size-s", "as-gpu"}, NoDefaultLabels: true},
	}, Observe: []config.Observed{{Root: "/runners/other", Name: "other"}}}
	var out bytes.Buffer
	printTable(&out, Snapshot(home, cfg, nil), nil)
	rows := map[string]string{}
	for _, line := range strings.Split(out.String(), "\n") {
		if f := strings.Fields(line); len(f) > 0 {
			rows[f[0]] = line
		}
	}
	defaults := strings.Join(runnername.GitHubLabels(runtime.GOOS, runtime.GOARCH), ",")
	if !strings.Contains(rows["NAME"], "LABELS") || !strings.Contains(rows["linux-x64-1"], " "+defaults+",size-m ") ||
		!strings.Contains(rows["linux-x64-2"], " size-s,as-gpu ") || !strings.Contains(rows["other"], " - ") {
		t.Errorf("table:\n%s", out.String())
	}
}

func TestGitHubLabels(t *testing.T) {
	if got := runnername.GitHubLabels("linux", "amd64"); !reflect.DeepEqual(got, []string{"self-hosted", "Linux", "X64"}) {
		t.Errorf("got %q", got)
	}
}
