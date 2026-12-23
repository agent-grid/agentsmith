package azure

import (
	"strings"
	"testing"

	"github.com/agent-grid/agentsmith/internal/burst"
)

func TestNewRefusesBadSettings(t *testing.T) {
	for name, change := range map[string]func(*Config){
		"install id":            func(c *Config) { c.InstallID = "" },
		"subscription":          func(c *Config) { c.SubscriptionID = "../x" },
		"tenant":                func(c *Config) { c.TenantID = "common" },
		"client":                func(c *Config) { c.ClientID = "" },
		"group":                 func(c *Config) { c.ResourceGroup = ".." },
		"region":                func(c *Config) { c.Region = "" },
		"size":                  func(c *Config) { c.VMSize = "a b" },
		"subnet in other group": func(c *Config) { c.SubnetID = strings.Replace(c.SubnetID, "example", "other", 1) },
		"subnet is a network":   func(c *Config) { c.SubnetID = strings.TrimSuffix(c.SubnetID, "/subnets/default") },
		"image without version": func(c *Config) { c.ImageID = strings.TrimSuffix(c.ImageID, "/versions/1.0.0") },
		"image with a query":    func(c *Config) { c.ImageID += "?x=1" },
		"image climbs":          func(c *Config) { c.ImageID = strings.Replace(c.ImageID, "runner", "..", 1) },
	} {
		c := testConfig()
		change(&c)
		if p, err := New(c, testSecret); err == nil || p != nil {
			t.Errorf("%s: accepted", name)
		} else {
			noSecret(t, err)
		}
	}
	if _, err := New(testConfig(), ""); err == nil {
		t.Error("accepted an empty secret")
	}
	c := testConfig()
	c.ImageID = strings.Replace(c.ImageID, "resourceGroups", "resourcegroups", 1) // Azure itself writes both
	if _, err := New(c, testSecret); err != nil {
		t.Error(err)
	}
}

func TestNewTalksToAzureOnly(t *testing.T) {
	p, err := New(testConfig(), testSecret)
	if err != nil {
		t.Fatal(err)
	}
	if p.login != "https://login.microsoftonline.com" || p.management != "https://management.azure.com" || p.http.Timeout <= 0 {
		t.Errorf("login %s, management %s, timeout %s", p.login, p.management, p.http.Timeout)
	}
}

// wantErr runs noSecret on every error of every other test.
func TestNoStructShowsASecret(t *testing.T) {
	f, p := newFake(t)
	f.on("PUT", vmsPath+"/"+testName, reply(201, "{}"))
	wantErr(t, p.Create(t.Context(), testSpec), "", false)
	if p.cached.value.Reveal() != testToken {
		t.Fatal("no token is cached, so this test proves nothing")
	}
	noSecret(t, p)
	noSecret(t, *p)
	noSecret(t, p.cached)
	noSecret(t, p.secret)
	noSecret(t, p.cfg)
	noSecret(t, []any{p.secret, struct{ s burst.Secret }{p.secret}, struct{ spec burst.VMSpec }{testSpec}})
}

// Every request names the version it was written for: the values themselves,
// so that a changed constant is a changed test.
func TestAPIVersions(t *testing.T) {
	f, p := newFake(t)
	vm := vmsPath + "/" + testName
	f.on("PUT", vm, reply(201, "{}"))
	f.on("GET", vm, reply(200, vmBody(testName, "Succeeded")))
	f.on("DELETE", vm, reply(202, ""))
	f.on("GET", vmsPath, reply(200, page("")))
	f.on("GET", imagePath, reply(200, "{}"))
	f.parts(page("", untagged(testName+"-nic")), page("", untagged(testName+"-ip")), page("", untagged(testName+"-os")))
	for _, path := range []string{nicsPath + "/" + testName + "-nic", addrsPath + "/" + testName + "-ip", disksPath + "/" + testName + "-os"} {
		f.on("DELETE", path, reply(202, ""))
	}
	wantErr(t, p.Create(t.Context(), testSpec), "", false)
	wantErr(t, getVM(t.Context(), p), "", false)
	wantErr(t, p.Delete(t.Context(), testName), "", false)
	wantErr(t, p.Check(t.Context()), "", false)
	wantErr(t, p.Sweep(t.Context(), noneLive), "", false)
	n := 0
	for _, method := range []string{"PUT", "GET", "DELETE"} {
		for _, r := range f.sent(method) {
			n++
			for prefix, version := range map[string]string{vmsPath: "2025-04-01", nicsPath: "2026-03-01", addrsPath: "2026-03-01", disksPath: "2025-01-02", imagePath: "2024-03-03"} {
				if strings.HasPrefix(r.Path, prefix) && r.Query != "api-version="+version {
					t.Errorf("%s %s has %s, want %s", method, r.Path, r.Query, version)
				}
			}
		}
	}
	if n != 11 {
		t.Errorf("%d requests, want 11", n)
	}
}
