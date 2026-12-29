package startup

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

type inputs map[string]string

func (in inputs) lookup(name string) (string, bool) {
	v, ok := in[name]
	return v, ok
}

func example() inputs {
	return inputs{
		"CLOUD_ORIGIN":             "https://example.com",
		"AGENTGRID_ISSUER":         "https://example.com/issuer",
		"AGENTGRID_CLIENT_ID":      "example-login",
		"AGENTGRID_CLIENT_SECRET":  "fake login value",
		"GITHUB_APP_ID":            "123",
		"GITHUB_APP_SLUG":          "example-ci",
		"GITHUB_APP_CLIENT_ID":     "example-app",
		"GITHUB_APP_CLIENT_SECRET": "fake app value",
		"GITHUB_APP_PRIVATE_KEY":   "fake first line\nsecond line\n",
		"GITHUB_WEBHOOK_SECRET":    "fake webhook value",
		"PORT":                     "8090",
	}
}

func TestRuntimeSelection(t *testing.T) {
	if c, err := Read(inputs{"OTHER": "ignored"}.lookup); err != nil || c != nil {
		t.Fatal("expected file mode")
	}
	if c, err := Read(inputs{"CLOUD_ORIGIN": ""}.lookup); err != invalid || c != nil {
		t.Fatal("empty input selected file mode")
	}
	for name := range example() {
		in := example()
		delete(in, name)
		if c, err := Read(in.lookup); err != invalid || c != nil {
			t.Fatalf("missing %s accepted", name)
		}
		for _, v := range []string{"", " \n", "\xff", strings.Repeat("X", 65537)} {
			in[name] = v
			if c, err := Read(in.lookup); err != invalid || c != nil {
				t.Fatalf("unsafe %s accepted", name)
			}
		}
	}
	for _, port := range []string{"0", "080", "-1", "65536", " 80", ":80", "80\n", "80/extra", "https"} {
		in := example()
		in["PORT"] = port
		if c, err := Read(in.lookup); err != invalid || c != nil {
			t.Fatal("invalid port accepted")
		}
	}
}

func TestBudgets(t *testing.T) {
	for _, name := range []string{"CLOUD_STORAGE_BUDGET_BYTES", "CLOUD_TX_BUDGET_BYTES"} {
		if _, err := Read(inputs{name: "1"}.lookup); err != invalid {
			t.Fatal("budget without settings selected file mode")
		}
		in := example()
		for _, v := range []string{"", "0", "-1", "+1", "01", " 1", "1.5", "1e6", "9223372036854775808"} {
			in[name] = v
			if _, err := Read(in.lookup); err != invalid {
				t.Fatal("invalid budget accepted")
			}
		}
	}
	in := example()
	in["CLOUD_STORAGE_BUDGET_BYTES"] = "123456789"
	in["CLOUD_TX_BUDGET_BYTES"] = "9999999999"
	c, err := Read(in.lookup)
	if err != nil || c.fields["storage_budget_bytes"] != int64(123456789) || c.fields["tx_budget_bytes"] != int64(9999999999) {
		t.Fatal("budget override lost")
	}
}

func TestRuntimeFiles(t *testing.T) {
	in := example()
	in["UNRELATED"] = "ignored"
	c, err := Read(in.lookup)
	if err != nil {
		t.Fatal("invalid fixture")
	}
	tmp := t.TempDir()
	path, err := c.Write(tmp)
	if err != nil {
		t.Fatal("could not create configuration")
	}
	dir := filepath.Dir(path)
	if filepath.Dir(dir) != tmp {
		t.Fatal("unexpected config directory")
	}
	check := func(path string, mode os.FileMode) {
		t.Helper()
		st, err := os.Lstat(path)
		if err != nil || st.Mode().Type() != mode.Type() || (runtime.GOOS != "windows" && st.Mode().Perm() != mode.Perm()) {
			t.Fatal("wrong file type or permissions")
		}
	}
	check(dir, os.ModeDir|0700)
	check(path, 0600)
	want := map[string]any{
		"storage_budget_bytes": float64(900000000), "tx_budget_bytes": float64(60000000000),
		"origin": in["CLOUD_ORIGIN"], "data_dir": "/data/private", "listen": ":8090", "railway_ingress": true,
		"agentgrid_issuer": in["AGENTGRID_ISSUER"], "agentgrid_client_id": in["AGENTGRID_CLIENT_ID"],
		"app_id": "123", "app_slug": "example-ci", "app_client_id": "example-app",
	}
	for key, pair := range map[string][2]string{
		"agentgrid_client_secret_file": {"agentgrid", "AGENTGRID_CLIENT_SECRET"},
		"app_client_secret_file":       {"github-app", "GITHUB_APP_CLIENT_SECRET"},
		"app_private_key_file":         {"app.pem", "GITHUB_APP_PRIVATE_KEY"},
		"webhook_secret_file":          {"webhook", "GITHUB_WEBHOOK_SECRET"},
	} {
		file := filepath.Join(dir, pair[0])
		want[key] = file
		check(file, 0600)
		if err := writeNew(file, []byte("replacement")); err == nil {
			t.Fatal("overwrote credential")
		}
		if b, err := os.ReadFile(file); err != nil || string(b) != in[pair[1]] {
			t.Fatal("credential bytes changed")
		}
	}
	var got map[string]any
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &got) != nil || !reflect.DeepEqual(want, got) {
		t.Fatal("unexpected configuration keys or values")
	}
	if children, err := os.ReadDir(dir); err != nil || len(children) != 5 {
		t.Fatal("unexpected files")
	}
	if _, err := c.Write(tmp); err == nil {
		t.Fatal("reused an existing credential directory")
	}
	if RemoveFiles(dir) != nil {
		t.Fatal("could not remove generated files")
	}
	if _, err := c.Write(tmp); err != nil {
		t.Fatal("failed to restart with fresh files")
	}
}

func TestIncompleteFilesRemoved(t *testing.T) {
	in := example()
	in["CLOUD_ORIGIN"] = strings.Repeat("x", 65536)
	c, err := Read(in.lookup)
	if err != nil {
		t.Fatal("invalid fixture")
	}
	tmp := t.TempDir()
	if _, err := c.Write(tmp); err != invalid {
		t.Fatal("accepted oversized config")
	}
	if entries, err := os.ReadDir(tmp); err != nil || len(entries) != 0 {
		t.Fatal("left partial credentials")
	}
}
