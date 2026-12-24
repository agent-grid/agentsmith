//go:build !windows

package azurepower

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// wantRefused fails the test unless New refuses cfg in exactly these words,
// which name the setting and hold no path and nothing of a file.
func wantRefused(t *testing.T, cfg Config, want string) {
	t.Helper()
	c, err := New(cfg)
	if err == nil || c != nil {
		t.Fatalf("accepted, want %q", want)
	}
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
}

func TestNewAccepts(t *testing.T) {
	c, err := New(testFiles(t))
	if err != nil {
		t.Fatal(err)
	}
	if c.login != "https://login.microsoftonline.com" || c.management != "https://management.azure.com" {
		t.Fatal("the two hosts are not Azure's")
	}
	if c.http.CheckRedirect == nil || c.http.Timeout <= 0 {
		t.Fatal("the HTTP client follows redirects or waits forever")
	}
}

func TestNewAcceptsPKCS1Key(t *testing.T) {
	cfg := testFiles(t)
	der := x509.MarshalPKCS1PrivateKey(testKeys()[0])
	write(t, cfg.KeyFile, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: der}), 0o600)
	if _, err := New(cfg); err != nil {
		t.Fatal(err)
	}
}

func TestNewAcceptsReadOnlyKey(t *testing.T) {
	cfg := testFiles(t)
	if err := os.Chmod(cfg.KeyFile, 0o400); err != nil {
		t.Fatal(err)
	}
	if _, err := New(cfg); err != nil {
		t.Fatal(err)
	}
}

func TestNewRefusesIDs(t *testing.T) {
	for _, bad := range []string{"", "example", testTenant + "/x", "../" + testTenant, "common"} {
		cfg := testFiles(t)
		cfg.TenantID = bad
		wantRefused(t, cfg, "azurepower: invalid tenant_id")
		cfg = testFiles(t)
		cfg.ClientID = bad
		wantRefused(t, cfg, "azurepower: invalid client_id")
	}
}

func TestNewRefusesCertNotSet(t *testing.T) {
	cfg := testFiles(t)
	cfg.CertFile = ""
	wantRefused(t, cfg, "azurepower: cert_file: not set")
}

func TestNewRefusesCertMissing(t *testing.T) {
	cfg := testFiles(t)
	cfg.CertFile += ".missing"
	wantRefused(t, cfg, "azurepower: cert_file: can't be opened")
}

func TestNewRefusesCertThatIsADirectory(t *testing.T) {
	cfg := testFiles(t)
	cfg.CertFile = filepath.Dir(cfg.CertFile)
	wantRefused(t, cfg, "azurepower: cert_file: is not a regular file")
}

func TestNewRefusesCertWithoutPEM(t *testing.T) {
	cfg := testFiles(t)
	write(t, cfg.CertFile, []byte("FAKE-NOT-A-CERTIFICATE"), 0o644)
	wantRefused(t, cfg, "azurepower: cert_file: holds no PEM certificate")
}

func TestNewRefusesCertThatIsAKey(t *testing.T) {
	cfg := testFiles(t)
	write(t, cfg.CertFile, keyPEM(t, testKeys()[0]), 0o644)
	wantRefused(t, cfg, "azurepower: cert_file: holds no PEM certificate")
}

func TestNewRefusesBrokenCert(t *testing.T) {
	cfg := testFiles(t)
	write(t, cfg.CertFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("FAKE")}), 0o644)
	wantRefused(t, cfg, "azurepower: cert_file: holds no PEM certificate")
}

func TestNewRefusesTooBigCert(t *testing.T) {
	cfg := testFiles(t)
	write(t, cfg.CertFile, make([]byte, maxFile+1), 0o644)
	wantRefused(t, cfg, "azurepower: cert_file: is too big")
}

func TestNewRefusesCertOfAnotherKind(t *testing.T) {
	cfg := testFiles(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	write(t, cfg.CertFile, certPEM(t, &key.PublicKey, key), 0o644)
	wantRefused(t, cfg, "azurepower: cert_file: needs an RSA key of 2048 bits or more")
}

func TestNewRefusesKeyNotSet(t *testing.T) {
	cfg := testFiles(t)
	cfg.KeyFile = ""
	wantRefused(t, cfg, "azurepower: key_file: not set")
}

func TestNewRefusesKeyMissing(t *testing.T) {
	cfg := testFiles(t)
	cfg.KeyFile += ".missing"
	wantRefused(t, cfg, "azurepower: key_file: can't be opened")
}

func TestNewRefusesKeyOpenToGroupOrOthers(t *testing.T) {
	for _, mode := range []os.FileMode{0o640, 0o604, 0o620, 0o602, 0o610, 0o601, 0o644, 0o666} {
		cfg := testFiles(t)
		if err := os.Chmod(cfg.KeyFile, mode); err != nil {
			t.Fatal(err)
		}
		wantRefused(t, cfg, "azurepower: key_file: is open to group or others (want mode 0600)")
	}
}

func TestNewRefusesKeyInWritableDirectory(t *testing.T) {
	for _, mode := range []os.FileMode{0o770, 0o707, 0o720, 0o702, os.ModeSticky | 0o777} {
		cfg := testFiles(t)
		dir := filepath.Dir(cfg.KeyFile)
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		wantRefused(t, cfg, "azurepower: key_file: its directory is writable by group or others")
	}
}

func TestNewAcceptsKeyInReadableDirectory(t *testing.T) {
	cfg := testFiles(t)
	if err := os.Chmod(filepath.Dir(cfg.KeyFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := New(cfg); err != nil {
		t.Fatal(err)
	}
}

func TestNewRefusesKeyThatIsASymlink(t *testing.T) {
	cfg := testFiles(t)
	link := filepath.Join(filepath.Dir(cfg.KeyFile), "link.pem")
	if err := os.Symlink(cfg.KeyFile, link); err != nil {
		t.Fatal(err)
	}
	cfg.KeyFile = link
	wantRefused(t, cfg, "azurepower: key_file: is not a regular file")
}

func TestNewRefusesKeyThatIsADirectory(t *testing.T) {
	cfg := testFiles(t)
	sub := filepath.Join(filepath.Dir(cfg.KeyFile), "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg.KeyFile = sub
	wantRefused(t, cfg, "azurepower: key_file: is not a regular file")
}

func TestNewRefusesKeyThatIsAPipe(t *testing.T) {
	cfg := testFiles(t)
	pipe := filepath.Join(filepath.Dir(cfg.KeyFile), "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Skip("no named pipes here")
	}
	cfg.KeyFile = pipe
	wantRefused(t, cfg, "azurepower: key_file: is not a regular file") // and it does not hang
}

// owners makes the key's directory and the key file look owned by these
// users: a test can't give a file away without being root.
func owners(t *testing.T, dir, file uint32) {
	t.Helper()
	before := ownerOf
	ownerOf = func(fi os.FileInfo) (uint32, bool) {
		if fi.IsDir() {
			return dir, true
		}
		return file, true
	}
	t.Cleanup(func() { ownerOf = before })
}

func TestNewRefusesKeyOfAnotherUser(t *testing.T) {
	cfg := testFiles(t)
	self := uint32(os.Geteuid())
	owners(t, self, self+1)
	wantRefused(t, cfg, "azurepower: key_file: is not owned by the user this runs as")
}

func TestNewRefusesKeyOfRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("runs as root")
	}
	cfg := testFiles(t)
	owners(t, uint32(os.Geteuid()), 0)
	wantRefused(t, cfg, "azurepower: key_file: is not owned by the user this runs as")
}

func TestNewRefusesKeyInDirectoryOfAnotherUser(t *testing.T) {
	cfg := testFiles(t)
	self := uint32(os.Geteuid())
	owners(t, self+1, self)
	wantRefused(t, cfg, "azurepower: key_file: its directory is not owned by the user this runs as, or root")
}

func TestNewAcceptsKeyInDirectoryOfRoot(t *testing.T) {
	cfg := testFiles(t)
	owners(t, 0, uint32(os.Geteuid()))
	if _, err := New(cfg); err != nil {
		t.Fatal(err)
	}
}

func TestNewRefusesKeyWhoseOwnerCantBeRead(t *testing.T) {
	cfg := testFiles(t)
	before := ownerOf
	ownerOf = func(os.FileInfo) (uint32, bool) { return 0, false }
	t.Cleanup(func() { ownerOf = before })
	wantRefused(t, cfg, "azurepower: key_file: its directory is not owned by the user this runs as, or root")
}

func TestNewRefusesKeyThatDoesNotMatch(t *testing.T) {
	cfg := testFiles(t)
	write(t, cfg.KeyFile, keyPEM(t, testKeys()[1]), 0o600)
	wantRefused(t, cfg, "azurepower: key_file: does not match cert_file")
}

func TestNewRefusesKeyWithoutPEM(t *testing.T) {
	cfg := testFiles(t)
	write(t, cfg.KeyFile, []byte("FAKE-NOT-A-KEY"), 0o600)
	wantRefused(t, cfg, "azurepower: key_file: holds no unencrypted RSA private key in PEM")
}

func TestNewRefusesKeyThatIsACertificate(t *testing.T) {
	cfg := testFiles(t)
	raw, _ := os.ReadFile(cfg.CertFile)
	write(t, cfg.KeyFile, raw, 0o600)
	wantRefused(t, cfg, "azurepower: key_file: holds no unencrypted RSA private key in PEM")
}

func TestNewRefusesEncryptedKey(t *testing.T) {
	cfg := testFiles(t)
	write(t, cfg.KeyFile, pem.EncodeToMemory(&pem.Block{Type: "ENCRYPTED PRIVATE KEY", Bytes: []byte("FAKE")}), 0o600)
	wantRefused(t, cfg, "azurepower: key_file: holds no unencrypted RSA private key in PEM")
}

func TestNewRefusesKeyOfAnotherKind(t *testing.T) {
	cfg := testFiles(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	write(t, cfg.KeyFile, keyPEM(t, key), 0o600)
	wantRefused(t, cfg, "azurepower: key_file: holds no unencrypted RSA private key in PEM")
}

func TestNewRefusesTooBigKey(t *testing.T) {
	cfg := testFiles(t)
	write(t, cfg.KeyFile, make([]byte, maxFile+1), 0o600)
	wantRefused(t, cfg, "azurepower: key_file: is too big")
}

// TestNewErrorsHoldNoPath: wantRefused compares whole messages; this one
// says why, for whoever adds a new one.
func TestNewErrorsHoldNoPath(t *testing.T) {
	cfg := testFiles(t)
	dir := filepath.Dir(cfg.KeyFile)
	cfg.KeyFile += ".missing"
	if _, err := New(cfg); err == nil || strings.Contains(err.Error(), dir) || strings.Contains(err.Error(), "missing") {
		t.Fatalf("error = %v", err)
	}
}
