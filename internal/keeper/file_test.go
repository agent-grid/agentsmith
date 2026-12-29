package keeper

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const testAzure = "/subscriptions/00000000-0000-4000-8000-000000000001/resourceGroups/ci/providers/Microsoft.Compute/virtualMachines/"

const goodFile = `{
 "alarm_url_file": "/var/lib/agentsmith-keeper/alarm",
 "server": {"url": "https://ci.example.com", "token_file": "/var/lib/agentsmith-keeper/token"},
 "github": {"app_id": "123", "installation_id": 456, "vault_key_id": "https://example-vault.vault.azure.net/keys/app/0123456789abcdef0123456789abcdef"},
 "azure": {"tenant_id": "00000000-0000-4000-8000-000000000002", "client_id": "00000000-0000-4000-8000-000000000003",
  "cert_file": "/var/lib/agentsmith-keeper/cert.pem", "key_file": "/var/lib/agentsmith-keeper/key.pem"},
 "hold_label": "stop-hold", "max_held": 1, "lead_s": 7200,
 "machines": [
  {"machine_id": "m1", "azure_id": "` + testAzure + `build-1", "runners": [
   {"github_id": 11, "name": "build-1-a", "scope": "acme", "labels": ["linux", "x64"]},
   {"github_id": 12, "name": "build-1-b", "scope": "acme", "labels": ["linux"]}]},
  {"machine_id": "m2", "azure_id": "` + testAzure + `build-2", "runners": [
   {"github_id": 21, "name": "build-2-a", "scope": "acme", "labels": ["linux", "x64"]}]}
 ]}`

func TestParse(t *testing.T) {
	f, err := parse([]byte(goodFile))
	if err != nil {
		t.Fatal(err)
	}
	if f.Act {
		t.Fatal("on without being switched on")
	}
	if len(f.Machines) != 2 || len(f.Machines[0].Runners) != 2 || f.Machines[0].Runners[1].GitHubID != 12 {
		t.Fatalf("read %+v", f)
	}
	for name, change := range map[string][2]string{
		"unknown field":          {`"max_held": 1`, `"max_held": 1, "max_hold": 2`},
		"unknown runner field":   {`"github_id": 11`, `"github_id": 11, "id": 3`},
		"max_held twice":         {`"max_held": 1`, `"max_held": 1, "max_held": 2`},
		"max_held in capitals":   {`"max_held": 1`, `"max_held": 1, "MAX_HELD": 2`},
		"long s in a key":        {`"scope": "acme"`, `"scope": "acme", "\u017fcope": "other"`},
		"the same, escaped":      {`"max_held": 1`, `"max_held": 1, "lead_\u017f": 7200`},
		"long s in a VM":         {"/subscriptions/00000000-0000-4000-8000-000000000001/resourceGroups/ci/providers/Microsoft.Compute/virtualMachines/build-2", "/sub\u017fcriptions/00000000-0000-4000-8000-000000000001/resourceGroups/ci/providers/Microsoft.Compute/virtualMachines/build-1"},
		"the hold label again":   {`"labels": ["linux"]`, `"labels": ["\u017ftop-hold"]`},
		"half a character":       {`"stop-hold"`, `"stop\ud800"`},
		"not UTF-8":              {`"stop-hold"`, "\"stop\xff\""},
		"no outside alarm":       {` "alarm_url_file": "/var/lib/agentsmith-keeper/alarm",`, ``},
		"runner id twice in one": {`"github_id": 11`, `"github_id": 13, "github_id": 11`},
		"max_held too big":       {`"max_held": 1`, `"max_held": 201`},
		"no hold label":          {`"hold_label": "stop-hold"`, `"hold_label": ""`},
		"hold label with comma":  {`"hold_label": "stop-hold"`, `"hold_label": "a,b"`},
		"another hold label":     {`"hold_label": "stop-hold"`, `"hold_label": "manual"`},
		"hold label in capitals": {`"hold_label": "stop-hold"`, `"hold_label": "Stop-Hold"`},
		"max_held missing":       {`"max_held": 1, `, ``},
		"max_held negative":      {`"max_held": 1`, `"max_held": -1`},
		"lead_s missing":         {`, "lead_s": 7200`, ``},
		"lead_s too short":       {`"lead_s": 7200`, `"lead_s": 5399`},
		"lead_s too long":        {`"lead_s": 7200`, `"lead_s": 43201`},
		"no machine id":          {`"machine_id": "m1"`, `"machine_id": ""`},
		"machine id none":        {`"machine_id": "m1"`, `"machine_id": "None"`},
		"machine twice":          {`"machine_id": "m2"`, `"machine_id": "m1"`},
		"cloud id twice":         {`build-2", "runners"`, `BUILD-1", "runners"`},
		"not one VM":             {`build-1", "runners"`, `build-1/start", "runners"`},
		"runner id twice":        {`"github_id": 21`, `"github_id": 11`},
		"runner name twice":      {`"build-2-a"`, `"BUILD-1-A"`},
		"no runner id":           {`"github_id": 11`, `"github_id": 0`},
		"no runner name":         {`"name": "build-1-a"`, `"name": ""`},
		"repository scope":       {`"scope": "acme", "labels": ["linux"]`, `"scope": "acme/web", "labels": ["linux"]`},
		"no labels":              {`"labels": ["linux"]`, `"labels": []`},
		"label twice":            {`"labels": ["linux"]`, `"labels": ["linux", "Linux"]`},
		"label with space":       {`"labels": ["linux"]`, `"labels": ["a b"]`},
		"machine without runner": {`{"github_id": 21, "name": "build-2-a", "scope": "acme", "labels": ["linux", "x64"]}`, ``},
		"another organization":   {`"name": "build-2-a", "scope": "acme"`, `"name": "build-2-a", "scope": "other"`},
		"plain http":             {`https://ci.example.com`, `http://ci.example.com`},
		"token file, not UTF-8":  {`agentsmith-keeper/token`, "agentsmith-keeper/token\xff"},
		"address, not UTF-8":     {`https://ci.example.com`, "https://ci.example.com/\xff"},
		"half a letter, escaped": {`agentsmith-keeper/cert`, `agentsmith-keeper/\udc00cert`},
		"the same in the url":    {`https://ci.example.com`, `https://ci.example.com/\udc00`},
		"relative token file":    {`"token_file": "/var`, `"token_file": "var`},
		"relative key file":      {`"key_file": "/var`, `"key_file": "var`},
		"no installation":        {`"installation_id": 456`, `"installation_id": 0`},
		"another vault host":     {`example-vault.vault.azure.net`, `example.com`},
		"key without version":    {`/0123456789abcdef0123456789abcdef`, ``},
		"no tenant":              {`00000000-0000-4000-8000-000000000002`, `x`},
		"something after it":     {"\n ]}", "\n ]} {}"},
	} {
		t.Run(name, func(t *testing.T) {
			changed := strings.Replace(goodFile, change[0], change[1], 1)
			if changed == goodFile {
				t.Fatal("the test changes nothing")
			}
			if f, err := parse([]byte(changed)); err == nil || len(f.Machines) != 0 {
				t.Fatalf("accepted: %+v, %v", f, err)
			}
		})
	}
}

func TestParseKeepsTheLimits(t *testing.T) {
	f, err := parse([]byte(goodFile))
	if err != nil {
		t.Fatal(err)
	}
	machines, runners := f, f
	for i := range maxMachines {
		machines.Machines = append(machines.Machines, Machine{ID: fmt.Sprint("x", i), AzureID: testAzure + fmt.Sprint("x", i),
			Runners: []Runner{{GitHubID: int64(1000 + i), Name: fmt.Sprint("x", i), Scope: "acme", Labels: []string{"linux"}}}})
	}
	if err := machines.validate(); err == nil {
		t.Errorf("%d machines", len(machines.Machines))
	}
	machines.Machines = machines.Machines[2:]
	if err := machines.validate(); err != nil {
		t.Errorf("%d machines: %v", len(machines.Machines), err)
	}
	many := Machine{ID: "m1", AzureID: testAzure + "build-1"}
	for i := range maxRunners + 1 {
		many.Runners = append(many.Runners, Runner{GitHubID: int64(1 + i), Name: fmt.Sprint("x", i), Scope: "acme", Labels: []string{"linux"}})
	}
	runners.Machines = []Machine{many}
	if err := runners.validate(); err == nil {
		t.Errorf("%d runners", len(many.Runners))
	}
}

// The file is worth something only when the account of the keeper can't write
// it, nor put another in its place.
func TestLoadNeedsTheRootRule(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keeper.json")
	if err := os.WriteFile(path, []byte(goodFile), 0o644); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		// The real rule: this file and its folder belong to the test's account.
		if f, err := Load(path); err == nil || len(f.Machines) != 0 {
			t.Fatalf("a file of the own account was taken: %v", err)
		}
	}
	old := checkPath
	t.Cleanup(func() { checkPath = old })
	checked := ""
	checkPath = func(p string) error { checked = p; return nil }
	if _, err := Load(path); err != nil || checked != path {
		t.Fatalf("checked %q: %v", checked, err)
	}
	checkPath = func(string) error { return errors.New("writable by group") }
	if _, err := Load(path); err == nil {
		t.Fatal("read a file that fails the root rule")
	}
	checkPath = func(string) error { return nil }
	if _, err := Load(path + ".none"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a missing file: %v", err)
	}
	if _, err := Load(filepath.Dir(path)); err == nil {
		t.Fatal("read a folder")
	}
	if err := os.WriteFile(path, []byte(goodFile+strings.Repeat(" ", maxFileSize)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("read a file over the size limit")
	}
}
