package cloud

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"maps"
	"path/filepath"
	"strings"
	"testing"
)

func TestCloudLoginConfig(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal("generate test key")
	}
	files := map[string][]byte{
		"app": []byte("TEST_APP"), "hook": []byte(strings.Repeat("TEST", 10)),
		"key":   pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}),
		"login": []byte("TEST_LOGIN"), "github": []byte("TEST_GITHUB"), "google": []byte("TEST_GOOGLE"),
	}
	read := func(name string) ([]byte, error) {
		b, ok := files[name]
		if !ok {
			return nil, errConfig
		}
		return b, nil
	}
	base := map[string]any{
		"origin": "https://example.com", "listen": ":8080", "data_dir": filepath.Join(t.TempDir(), "storage"),
		"storage_budget_bytes": 900000000, "tx_budget_bytes": 60000000000,
		"railway_ingress": true, "app_id": "123", "app_client_id": "example-app", "app_slug": "example",
		"app_client_secret_file": "app", "app_private_key_file": "key", "webhook_secret_file": "hook",
	}
	oidc := maps.Clone(base)
	oidc["agentgrid_issuer"] = "https://id.example.com"
	oidc["agentgrid_client_id"] = "example-client"
	oidc["agentgrid_client_secret_file"] = "login"
	direct := maps.Clone(base)
	direct["github_client_id"] = "example-github"
	direct["google_client_id"] = "example-google"
	direct["github_client_secret_file"] = "github"
	direct["google_client_secret_file"] = "google"
	resolve := func(v map[string]any) (Config, error) {
		return resolveConfig([]byte(authTestJSON(t, v)), read)
	}
	c, err := resolve(oidc)
	if err != nil || c.AgentGridIssuer != oidc["agentgrid_issuer"] || c.AgentGridClientID != oidc["agentgrid_client_id"] ||
		c.AgentGridClientSecret != "TEST_LOGIN" || c.GitHubClientSecret != "" || c.GoogleClientSecret != "" ||
		c.AppClientSecret != "TEST_APP" || !c.RailwayIngress || c.StorageBudgetBytes != 900000000 || c.TXBudgetBytes != 60000000000 {
		t.Fatal("invalid OIDC configuration")
	}
	c, err = resolve(direct)
	if err != nil || c.agentGridMode() || c.GoogleClientSecret != "TEST_GOOGLE" || c.GitHubClientSecret != "TEST_GITHUB" {
		t.Fatal("invalid direct configuration")
	}
	reject := func(v map[string]any) {
		t.Helper()
		if c, err := resolve(v); err != errConfig || c != (Config{}) {
			t.Fatal("unsafe configuration accepted")
		}
	}
	reject(base)
	badClient := maps.Clone(oidc)
	badClient["agentgrid_client_id"] = "example:invalid"
	reject(badClient)
	for field, value := range oidc {
		if !strings.HasPrefix(field, "agentgrid_") {
			continue
		}
		bad := maps.Clone(oidc)
		delete(bad, field)
		reject(bad)
		bad = maps.Clone(direct)
		bad[field] = value
		reject(bad)
	}
	for field, value := range direct {
		if !strings.HasPrefix(field, "google_") && !strings.HasPrefix(field, "github_") {
			continue
		}
		bad := maps.Clone(oidc)
		bad[field] = value
		reject(bad)
	}
	for _, issuer := range []string{"http://id.example.com", "https://id.example.com/", "https://id.example.com/other", "https://id.example.com?q", "https://id.example.com#fragment", "https://@id.example.com"} {
		bad := maps.Clone(oidc)
		bad["agentgrid_issuer"] = issuer
		reject(bad)
	}
	for field, value := range map[string]any{
		"storage_budget_bytes": -1, "tx_budget_bytes": 0,
		"agentgrid_client_secret_file": "app", "agentgrid_client_id": "example-app",
		"agentgrid_client_secret": "TESTONLY", "origin": "http://example.com", "app_private_key_file": "missing",
	} {
		bad := maps.Clone(oidc)
		bad[field] = value
		reject(bad)
	}
}
