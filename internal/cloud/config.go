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
	StorageBudgetBytes, TXBudgetBytes                                          int64
	Origin, Listen, DataDir                                                    string
	RailwayIngress                                                             bool
	AgentGridIssuer, AgentGridClientID, AgentGridClientSecret                  string
	GoogleClientID, GoogleClientSecret                                         string
	GitHubClientID, GitHubClientSecret                                         string
	AppClientID, AppClientSecret, AppID, AppSlug, AppPrivateKey, WebhookSecret string
}

type fileConfig struct {
	StorageBudgetBytes    int64  `json:"storage_budget_bytes"`
	TXBudgetBytes         int64  `json:"tx_budget_bytes"`
	Origin                string `json:"origin"`
	Listen                string `json:"listen"`
	DataDir               string `json:"data_dir"`
	RailwayIngress        bool   `json:"railway_ingress"`
	AgentGridIssuer       string `json:"agentgrid_issuer"`
	AgentGridClientID     string `json:"agentgrid_client_id"`
	AgentGridClientSecret string `json:"agentgrid_client_secret_file"`
	GoogleClientID        string `json:"google_client_id"`
	GoogleClientSecret    string `json:"google_client_secret_file"`
	GitHubClientID        string `json:"github_client_id"`
	GitHubClientSecret    string `json:"github_client_secret_file"`
	AppClientID           string `json:"app_client_id"`
	AppClientSecret       string `json:"app_client_secret_file"`
	AppID                 string `json:"app_id"`
	AppSlug               string `json:"app_slug"`
	AppPrivateKey         string `json:"app_private_key_file"`
	WebhookSecret         string `json:"webhook_secret_file"`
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

// Partial OIDC configuration must never fall back to the direct providers.
func (c Config) agentGridMode() bool {
	return c.AgentGridIssuer != "" || c.AgentGridClientID != "" || c.AgentGridClientSecret != ""
}

func (c Config) validLogin() bool {
	if c.agentGridMode() {
		return validOrigin(c.AgentGridIssuer) && validOrigin(c.Origin) &&
			c.AgentGridClientID != "" && !strings.Contains(c.AgentGridClientID, ":") && strings.TrimSpace(c.AgentGridClientID) == c.AgentGridClientID &&
			c.AgentGridClientID != c.AppClientID && strings.TrimSpace(c.AgentGridClientSecret) != "" &&
			c.GoogleClientID == "" && c.GoogleClientSecret == "" && c.GitHubClientID == "" && c.GitHubClientSecret == ""
	}
	return c.GoogleClientID != "" && c.GoogleClientSecret != "" &&
		c.GitHubClientID != "" && c.GitHubClientSecret != "" && c.GitHubClientID != c.AppClientID
}

func protectedFile(path string) ([]byte, error) {
	if !filepath.IsAbs(path) {
		return nil, errConfig
	}
	st, err := os.Lstat(filepath.Dir(path))
	if err != nil || !st.IsDir() || st.Mode().Perm()&0077 != 0 || !trustedParent(path) || !privateObject(filepath.Dir(path), st) {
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
	if err != nil || !os.SameFile(info, st) || info.Mode().Perm()&0077 != 0 || !privateObject(path, info) {
		return nil, errConfig
	}
	b, err := io.ReadAll(io.LimitReader(f, 65537))
	if err != nil || len(b) > 65536 || len(bytes.TrimSpace(b)) == 0 {
		return nil, errConfig
	}
	return bytes.TrimSpace(b), nil
}

func loadConfig(path string) (Config, error) {
	b, err := protectedFile(path)
	if err != nil {
		return Config{}, errConfig
	}
	return resolveConfig(b, protectedFile)
}

func resolveConfig(b []byte, readSecret func(string) ([]byte, error)) (Config, error) {
	var f fileConfig
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if !authObject(b, &f) || d.Decode(&f) != nil || !validOrigin(f.Origin) || !filepath.IsAbs(f.DataDir) || f.DataDir != filepath.Clean(f.DataDir) || filepath.Dir(f.DataDir) == f.DataDir {
		return Config{}, errConfig
	}
	if _, port, e := net.SplitHostPort(f.Listen); e != nil || port == "" {
		return Config{}, errConfig
	}
	appID, err := strconv.ParseUint(f.AppID, 10, 63)
	if err != nil || appID == 0 || strconv.FormatUint(appID, 10) != f.AppID || !ghSlug.MatchString(f.AppSlug) {
		return Config{}, errConfig
	}
	if f.AppClientID == "" {
		return Config{}, errConfig
	}
	if f.StorageBudgetBytes < 0 || f.TXBudgetBytes < 0 || f.RailwayIngress && (f.StorageBudgetBytes == 0 || f.TXBudgetBytes == 0) {
		return Config{}, errConfig
	}
	c := Config{
		StorageBudgetBytes: f.StorageBudgetBytes, TXBudgetBytes: f.TXBudgetBytes,
		Origin: f.Origin, Listen: f.Listen, DataDir: f.DataDir, RailwayIngress: f.RailwayIngress,
		AgentGridIssuer: f.AgentGridIssuer, AgentGridClientID: f.AgentGridClientID,
		GoogleClientID: f.GoogleClientID, GitHubClientID: f.GitHubClientID,
		AppClientID: f.AppClientID, AppID: f.AppID, AppSlug: f.AppSlug,
	}
	files := map[*string]string{
		&c.AppClientSecret: f.AppClientSecret, &c.AppPrivateKey: f.AppPrivateKey, &c.WebhookSecret: f.WebhookSecret,
	}
	if c.agentGridMode() || f.AgentGridClientSecret != "" {
		if f.GoogleClientSecret != "" || f.GitHubClientSecret != "" {
			return Config{}, errConfig
		}
		files[&c.AgentGridClientSecret] = f.AgentGridClientSecret
	} else {
		files[&c.GoogleClientSecret] = f.GoogleClientSecret
		files[&c.GitHubClientSecret] = f.GitHubClientSecret
	}
	seen := make(map[string]bool)
	for dest, p := range files {
		v, err := readSecret(p)
		if err != nil || seen[string(v)] {
			return Config{}, errConfig
		}
		*dest = string(v)
		seen[*dest] = true
	}
	// A missing or malformed key must fail startup, before we signal readiness.
	if _, err := (&Server{Config: c, Now: time.Now}).ghJWT(); err != nil {
		return Config{}, errConfig
	}
	if !c.validLogin() || len(c.WebhookSecret) < 32 {
		return Config{}, errConfig
	}
	return c, nil
}
