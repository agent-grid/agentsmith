package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/agent-grid/agentsmith/internal/store"
)

const (
	defaultPort    = 7878
	defaultListen  = "127.0.0.1:7878"
	configFileName = "server.json"
	dbFileName     = "agentsmith.db"
)

// defaultDataDir is $AGENTSMITH_HOME/server, else /var/lib/agentsmith as
// root, else ~/.agentsmith/server.
func defaultDataDir() (string, error) {
	if h := os.Getenv("AGENTSMITH_HOME"); h != "" {
		return filepath.Join(h, "server"), nil
	}
	if os.Geteuid() == 0 {
		return "/var/lib/agentsmith", nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot find the home directory; pass --data-dir: %w", err)
	}
	return filepath.Join(home, ".agentsmith", "server"), nil
}

func resolveDataDir(flagValue string) (string, error) {
	if flagValue == "" {
		d, err := defaultDataDir()
		if err != nil {
			return "", err
		}
		flagValue = d
	}
	return filepath.Abs(flagValue)
}

// isLoopbackHost reports whether host (no port) is localhost or a loopback IP.
func isLoopbackHost(host string) bool {
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// isLoopbackListen reports whether a host:port listen address is loopback.
func isLoopbackListen(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	return err == nil && isLoopbackHost(host)
}

func validListen(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("listen address %q must be host:port", addr)
	}
	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
		return fmt.Errorf("listen address %q has an invalid port", addr)
	}
	if host != "" && host != "localhost" && net.ParseIP(host) == nil {
		return fmt.Errorf("listen address %q must use an IP address or localhost", addr)
	}
	return nil
}

// publicURLRE keeps public_url safe to paste into shell commands and the
// installer: scheme, host and optional port only.
var publicURLRE = regexp.MustCompile(`^https?://([A-Za-z0-9.-]+|\[[0-9A-Fa-f:.]+\])(:[0-9]{1,5})?$`)

// normalizePublicURL trims a trailing slash and validates the result.
func normalizePublicURL(raw string) (string, error) {
	u := strings.TrimRight(strings.TrimSpace(raw), "/")
	if !publicURLRE.MatchString(u) {
		return "", fmt.Errorf("public URL %q must look like http(s)://host[:port] with no path", raw)
	}
	return u, nil
}

// plainHTTPPublic reports whether the public URL is plain http to a host
// that is not loopback.
func (c Config) plainHTTPPublic() bool {
	u, err := url.Parse(c.PublicURL)
	return err == nil && u.Scheme == "http" && !isLoopbackHost(u.Hostname())
}

// plainHTTPRefused reports whether join tokens must be refused: agents would
// talk plain HTTP across the network and the admin never allowed that.
func (c Config) plainHTTPRefused() bool {
	return c.plainHTTPPublic() && !c.PlainHTTPOK
}

func configPath(dataDir string) string { return filepath.Join(dataDir, configFileName) }

// loadConfig reads <dataDir>/server.json.
func loadConfig(dataDir string) (Config, error) {
	var cfg Config
	b, err := os.ReadFile(configPath(dataDir))
	if errors.Is(err, os.ErrNotExist) {
		return cfg, fmt.Errorf("no %s in %s: run `agentsmith server init` first (or pass --data-dir)", configFileName, dataDir)
	}
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return cfg, fmt.Errorf("%s: %w", configPath(dataDir), err)
	}
	cfg.DataDir = dataDir
	if cfg.Listen == "" {
		cfg.Listen = defaultListen
	}
	if cfg.PublicURL, err = normalizePublicURL(cfg.PublicURL); err != nil {
		return cfg, fmt.Errorf("%s: %w", configPath(dataDir), err)
	}
	return cfg, nil
}

// saveConfig writes server.json 0600 in a 0700 dir, atomically.
func saveConfig(cfg Config) error {
	if err := ensurePrivateDir(cfg.DataDir); err != nil {
		return err
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(cfg.DataDir, ".server-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), configPath(cfg.DataDir))
}

func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.Chmod(dir, 0o700)
}

// openStore opens <dataDir>/agentsmith.db.
func openStore(dataDir string) (*store.Store, error) {
	return store.Open(filepath.Join(dataDir, dbFileName))
}
