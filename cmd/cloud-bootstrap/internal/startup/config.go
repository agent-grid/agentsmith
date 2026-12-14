// Package startup translates the image's runtime inputs to cloud serve files.
// The server remains responsible for validating the actual registrations.
package startup

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	DataDir  = "/data/private"
	TempName = "agentsmith-cloud"
)

var invalid = errors.New("invalid cloud runtime settings")

// Only the fixed file names below may carry credential values.
var settings = []struct {
	env, key, file string
}{
	{"CLOUD_ORIGIN", "origin", ""},
	{"AGENTGRID_ISSUER", "agentgrid_issuer", ""},
	{"AGENTGRID_CLIENT_ID", "agentgrid_client_id", ""},
	{"AGENTGRID_CLIENT_SECRET", "agentgrid_client_secret_file", "agentgrid"},
	{"GITHUB_APP_ID", "app_id", ""},
	{"GITHUB_APP_SLUG", "app_slug", ""},
	{"GITHUB_APP_CLIENT_ID", "app_client_id", ""},
	{"GITHUB_APP_CLIENT_SECRET", "app_client_secret_file", "github-app"},
	{"GITHUB_APP_PRIVATE_KEY", "app_private_key_file", "app.pem"},
	{"GITHUB_WEBHOOK_SECRET", "webhook_secret_file", "webhook"},
	{"PORT", "listen", ""},
}

type Config struct {
	fields map[string]any
	files  map[string]string
}

// Read returns nil only for file mode. Partial input, including an explicitly
// empty variable, must never fall back to a mounted configuration.
func Read(lookup func(string) (string, bool)) (*Config, error) {
	c := &Config{fields: map[string]any{"data_dir": DataDir, "railway_ingress": true}, files: make(map[string]string)}
	count := 0
	for _, s := range settings {
		v, ok := lookup(s.env)
		if !ok {
			continue
		}
		count++
		if len(v) > 65536 || !utf8.ValidString(v) || strings.TrimSpace(v) == "" {
			return nil, invalid
		}
		if s.key == "listen" {
			port, err := strconv.ParseUint(v, 10, 16)
			if err != nil || port == 0 || strconv.FormatUint(port, 10) != v {
				return nil, invalid
			}
			v = ":" + v
		}
		if s.file != "" {
			c.files[s.file] = v
		} else {
			c.fields[s.key] = v
		}
	}
	budgetSet := false
	for _, b := range []struct {
		env, key string
		fallback int64
	}{
		{"CLOUD_STORAGE_BUDGET_BYTES", "storage_budget_bytes", 900000000},
		{"CLOUD_TX_BUDGET_BYTES", "tx_budget_bytes", 60000000000},
	} {
		n := b.fallback
		if v, ok := lookup(b.env); ok {
			budgetSet = true
			var err error
			n, err = strconv.ParseInt(v, 10, 64)
			if err != nil || n <= 0 || strconv.FormatInt(n, 10) != v {
				return nil, invalid
			}
		}
		c.fields[b.key] = n
	}
	if count == 0 && !budgetSet {
		return nil, nil
	}
	if count != len(settings) {
		return nil, invalid
	}
	return c, nil
}

// Write uses a fresh private directory. On exec success the files live only
// in the container's ephemeral storage. On any error discard the whole set.
func (c *Config) Write(tmp string) (string, error) {
	dir := filepath.Join(tmp, TempName)
	if err := os.Mkdir(dir, 0700); err != nil {
		return "", err
	}
	for _, s := range settings {
		if s.file != "" {
			path := filepath.Join(dir, s.file)
			if err := writeNew(path, []byte(c.files[s.file])); err != nil {
				RemoveFiles(dir)
				return "", err
			}
			c.fields[s.key] = path
		}
	}
	path := filepath.Join(dir, "config.json")
	data, err := json.Marshal(c.fields)
	if err == nil && len(data) > 65536 {
		err = invalid
	}
	if err == nil {
		err = writeNew(path, data)
	}
	if err != nil {
		RemoveFiles(dir)
		return "", err
	}
	return path, nil
}

// RemoveFiles only removes the five reserved names inside a verified private
// directory. Never trust paths in a previous configuration or recurse.
func RemoveFiles(dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	err = removeCredentials(root)
	if err := errors.Join(err, root.Close()); err != nil {
		return err
	}
	return os.Remove(dir)
}

func removeCredentials(root *os.Root) error {
	for _, s := range settings {
		if s.file != "" {
			if err := root.Remove(s.file); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	if err := root.Remove("config.json"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func writeNew(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Close())
}
