package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/agent-grid/agentsmith/internal/cliutil"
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
		return cliutil.Usagef("the listen address must be host:port")
	}
	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
		return cliutil.Usagef("the listen address has an invalid port")
	}
	if host != "" && host != "localhost" && net.ParseIP(host) == nil {
		return cliutil.Usagef("the listen address must use an IP address or localhost")
	}
	return nil
}

// publicURLRE keeps public_url safe to paste into shell commands and the
// installer: scheme, host and optional port only.
var publicURLRE = regexp.MustCompile(`^https?://([A-Za-z0-9.-]+|\[[0-9A-Fa-f:.]+\])(:[0-9]{1,5})?$`)

var dottedQuadRE = regexp.MustCompile(`^[0-9.]+$`)

// normalizePublicURL trims a trailing slash and validates the result: the
// shape above, a port in 1–65535, a bracketed host that parses as IPv6 and a
// numeric host that parses as IPv4. Errors never repeat the URL: it may carry
// a user and password.
func normalizePublicURL(raw string) (string, error) {
	u := strings.TrimRight(strings.TrimSpace(raw), "/")
	if strings.Contains(u, "@") {
		return "", errors.New("the public URL must not contain a user or password; give http(s)://host[:port]")
	}
	bad := errors.New("the public URL must look like http(s)://host[:port] with no path, query or user")
	if !publicURLRE.MatchString(u) {
		return "", bad
	}
	pu, err := url.Parse(u)
	if err != nil {
		return "", bad
	}
	if p := pu.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return "", errors.New("the public URL has an invalid port")
		}
		// Store the canonical port (":08960" → ":8960"): browsers send it that
		// way in Host and Origin, and both are compared with public_url.
		u = strings.TrimSuffix(u, ":"+p) + ":" + strconv.Itoa(n)
	}
	host := pu.Hostname()
	switch {
	case strings.HasPrefix(pu.Host, "["):
		if ip := net.ParseIP(host); ip == nil || ip.To4() != nil {
			return "", errors.New("the public URL has an invalid IPv6 address")
		}
		// Store the canonical form ([0:0:0:0:0:0:0:1] → [::1]): browsers send
		// it that way in Host and Origin, and both are compared with public_url.
		canon := netip.MustParseAddr(host).String()
		u = strings.Replace(u, "["+host+"]", "["+canon+"]", 1)
	case dottedQuadRE.MatchString(host):
		if ip := net.ParseIP(host); ip == nil || ip.To4() == nil {
			return "", errors.New("the public URL has an invalid IPv4 address")
		}
	}
	return u, nil
}

// plainHTTPPublic reports whether the public URL is plain http to a host
// that is not loopback.
func (c Config) plainHTTPPublic() bool {
	u, err := url.Parse(c.PublicURL)
	return err == nil && u.Scheme == "http" && !isLoopbackHost(u.Hostname())
}

// transportProblem describes where plain HTTP would cross the network with
// this effective configuration (listener, TLS and advertised URL), or "".
func (c Config) transportProblem() string {
	if c.TLSCert == "" && !isLoopbackListen(c.Listen) {
		return "the server would listen on " + c.Listen + " without TLS"
	}
	if c.plainHTTPPublic() {
		return "public_url " + c.PublicURL + " is plain HTTP to a non-loopback host"
	}
	return ""
}

// transportRefused reports whether plain HTTP would cross the network and the
// admin has not allowed it. `server run` refuses to start and join tokens are
// refused (UI and CLI) when it is true.
func (c Config) transportRefused() bool {
	return c.transportProblem() != "" && !c.PlainHTTPOK
}

// httpsPublicURL turns an http public_url into https, for a TLS listener.
func httpsPublicURL(u string) string {
	if rest, ok := strings.CutPrefix(u, "http://"); ok {
		return "https://" + rest
	}
	return u
}

func configPath(dataDir string) string { return filepath.Join(dataDir, configFileName) }

// loadConfig reads <dataDir>/server.json.
func loadConfig(dataDir string) (Config, error) {
	var cfg Config
	b, err := os.ReadFile(configPath(dataDir))
	if errors.Is(err, os.ErrNotExist) {
		return cfg, cliutil.Errorf(cliutil.NotConfigured, "no %s in %s: run `agentsmith server init` first (or pass --data-dir)", configFileName, dataDir)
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
	if err := validateGitHubApp(cfg.GitHubAppClientID, cfg.GitHubAppSlug); err != nil {
		return cfg, fmt.Errorf("%s: %w", configPath(dataDir), err)
	}
	if err := cfg.tokenSource().validate(); err != nil {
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

// Both doctor and normal opens check these files when present.
var serverDataFiles = [...]string{configFileName, dbFileName, dbFileName + "-wal", dbFileName + "-shm", dbFileName + ".handsoff"}

// securePaths tightens an existing data dir to 0700 and its private
// files to 0600. It refuses a dir owned by another user unless
// running as root, and refuses a symlinked dir.
func securePaths(dir string) error {
	fi, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return cliutil.Errorf(cliutil.NotConfigured, "no %s in %s: run `agentsmith server init` first (or pass --data-dir)", configFileName, dir)
	}
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("%s must be a directory, not a symlink", dir)
	}
	if uid, ok := ownerUID(fi); ok && uid != os.Geteuid() && os.Geteuid() != 0 {
		return fmt.Errorf("%s is owned by another user; run as that user", dir)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	for _, name := range serverDataFiles {
		p := filepath.Join(dir, name)
		fi, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("%s must be a regular file", p)
		}
		if err := os.Chmod(p, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// openStore opens <dataDir>/agentsmith.db.
func openStore(dataDir string) (*store.Store, error) {
	return store.Open(filepath.Join(dataDir, dbFileName))
}
