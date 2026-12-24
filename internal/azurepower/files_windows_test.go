//go:build windows

package azurepower

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNewRefusesEveryKeyOnWindows(t *testing.T) {
	key := testKeys()[0]
	dir := t.TempDir()
	cfg := Config{TenantID: testTenant, ClientID: testClient,
		CertFile: filepath.Join(dir, "cert.pem"), KeyFile: filepath.Join(dir, "key.pem")}
	for path, data := range map[string][]byte{cfg.CertFile: certPEM(t, &key.PublicKey, key), cfg.KeyFile: keyPEM(t, key)} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c, err := New(cfg)
	if c != nil || err == nil || err.Error() != "azurepower: key_file: is not supported on Windows" {
		t.Fatalf("New = %v, %v", c, err)
	}
}
