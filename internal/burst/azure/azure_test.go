package azure

import (
	"strings"
	"testing"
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
	if p.cached.value.reveal() != testToken {
		t.Fatal("no token is cached, so this test proves nothing")
	}
	noSecret(t, p)
	noSecret(t, *p)
	noSecret(t, p.cached)
	noSecret(t, p.secret)
	noSecret(t, p.cfg)
	noSecret(t, []any{p.secret, struct{ s secret }{p.secret}, map[string]secret{"x": p.secret}})
}
