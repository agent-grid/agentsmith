// Package cloud implements the hosted gateway. It never mounts the private
// server's administrative API, installer, or runner management endpoints.
package cloud

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/agent-grid/agentsmith/internal/platform"
)

// Config contains resolved values. It must never be serialized or logged.
type Config struct {
	Origin, Listen, DataDir                                                    string
	GoogleClientID, GoogleClientSecret                                         string
	GitHubClientID, GitHubClientSecret                                         string
	AppClientID, AppClientSecret, AppID, AppSlug, AppPrivateKey, WebhookSecret string
}

type fileConfig struct {
	Origin             string `json:"origin"`
	Listen             string `json:"listen"`
	DataDir            string `json:"data_dir"`
	GoogleClientID     string `json:"google_client_id"`
	GoogleClientSecret string `json:"google_client_secret_file"`
	GitHubClientID     string `json:"github_client_id"`
	GitHubClientSecret string `json:"github_client_secret_file"`
	AppClientID        string `json:"app_client_id"`
	AppClientSecret    string `json:"app_client_secret_file"`
	AppID              string `json:"app_id"`
	AppSlug            string `json:"app_slug"`
	AppPrivateKey      string `json:"app_private_key_file"`
	WebhookSecret      string `json:"webhook_secret_file"`
}

var errConfig = errors.New("invalid cloud configuration or unsafe file permissions")
var originName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*[a-z0-9]$`)

func validOrigin(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || raw != "https://"+u.Host || u.User != nil || !originName.MatchString(u.Hostname()) || strings.Contains(u.Host, "..") || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if u.Port() != "" {
		p, err := strconv.ParseUint(u.Port(), 10, 16)
		return err == nil && p > 0 && p != 443 && strconv.FormatUint(p, 10) == u.Port()
	}
	return true
}

func protectedFile(path string) ([]byte, error) {
	if !filepath.IsAbs(path) {
		return nil, errConfig
	}
	st, err := os.Lstat(filepath.Dir(path))
	if err != nil || !st.IsDir() || st.Mode().Perm()&0077 != 0 {
		return nil, errConfig
	}
	st, err = os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Size() > 65536 {
		return nil, errConfig
	}
	f, err := platform.OpenNoFollow(path, os.O_RDONLY, 0)
	if err != nil {
		return nil, errConfig
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !os.SameFile(info, st) || info.Mode().Perm()&0077 != 0 {
		return nil, errConfig
	}
	b, err := io.ReadAll(io.LimitReader(f, 65537))
	if err != nil || len(b) > 65536 || len(bytes.TrimSpace(b)) == 0 {
		return nil, errConfig
	}
	return bytes.TrimSpace(b), nil
}

func loadConfig(path string) (Config, error) {
	var f fileConfig
	b, err := protectedFile(path)
	if err != nil {
		return Config{}, errConfig
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if d.Decode(&f) != nil || d.Decode(new(any)) != io.EOF || !validOrigin(f.Origin) || !filepath.IsAbs(f.DataDir) || f.DataDir != filepath.Clean(f.DataDir) || filepath.Dir(f.DataDir) == f.DataDir {
		return Config{}, errConfig
	}
	if _, port, e := net.SplitHostPort(f.Listen); e != nil || port == "" {
		return Config{}, errConfig
	}
	appID, err := strconv.ParseUint(f.AppID, 10, 63)
	if err != nil || appID == 0 || strconv.FormatUint(appID, 10) != f.AppID || !ghSlug.MatchString(f.AppSlug) {
		return Config{}, errConfig
	}
	if f.GoogleClientID == "" || f.GitHubClientID == "" || f.AppClientID == "" || f.AppClientID == f.GitHubClientID {
		return Config{}, errConfig
	}
	c := Config{Origin: f.Origin, Listen: f.Listen, DataDir: f.DataDir, GoogleClientID: f.GoogleClientID, GitHubClientID: f.GitHubClientID, AppClientID: f.AppClientID, AppID: f.AppID, AppSlug: f.AppSlug}
	for dest, p := range map[*string]string{&c.GoogleClientSecret: f.GoogleClientSecret, &c.GitHubClientSecret: f.GitHubClientSecret, &c.AppClientSecret: f.AppClientSecret, &c.AppPrivateKey: f.AppPrivateKey, &c.WebhookSecret: f.WebhookSecret} {
		v, err := protectedFile(p)
		if err != nil {
			return Config{}, errConfig
		}
		*dest = string(v)
	}
	// A missing or malformed key must fail startup, before we signal readiness.
	if _, err := (&Server{Config: c, Now: time.Now}).ghJWT(); err != nil {
		return Config{}, errConfig
	}
	seen := make(map[string]bool)
	for _, value := range []string{c.GitHubClientSecret, c.GoogleClientSecret, c.AppClientSecret, c.WebhookSecret, c.AppPrivateKey} {
		if seen[value] {
			return Config{}, errConfig
		}
		seen[value] = true
	}
	if len(c.WebhookSecret) < 32 {
		return Config{}, errConfig
	}
	return c, nil
}
